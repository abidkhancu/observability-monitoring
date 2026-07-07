package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/abidalicu/ai-incident-agent/internal/alertmanager"
	"github.com/abidalicu/ai-incident-agent/internal/config"
	"github.com/abidalicu/ai-incident-agent/internal/dashboard"
	"github.com/abidalicu/ai-incident-agent/internal/orchestrator"
	"github.com/abidalicu/ai-incident-agent/internal/store"
)

func main() {
	cfgPath := os.Getenv("CONFIG_PATH")
	if cfgPath == "" {
		cfgPath = "config.json"
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("failed to load config from %s: %v", cfgPath, err)
	}

	dataPath := os.Getenv("DATA_PATH")
	if dataPath == "" {
		dataPath = "incidents.json"
	}
	st := store.New(dataPath, 2000)

	orch := orchestrator.New(cfg, st)

	mux := http.NewServeMux()

	// --- Dashboard (embedded static files) ---
	staticFS, err := fs.Sub(dashboard.Static, "static")
	if err != nil {
		log.Fatalf("failed to mount dashboard assets: %v", err)
	}
	mux.Handle("/", http.FileServer(http.FS(staticFS)))

	// --- Health / readiness ---
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})

	// --- Prometheus self-monitoring metrics ---
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		s := st.Stats()
		llmUp := 0
		if orch.LLMHealthy() {
			llmUp = 1
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "# HELP ai_incident_agent_llm_up 1 if the LLM backend circuit breaker is closed\n")
		fmt.Fprintf(w, "# TYPE ai_incident_agent_llm_up gauge\nai_incident_agent_llm_up %d\n", llmUp)
		fmt.Fprintf(w, "# HELP ai_incident_agent_incidents_24h total investigations in the last 24h\n")
		fmt.Fprintf(w, "# TYPE ai_incident_agent_incidents_24h gauge\nai_incident_agent_incidents_24h %d\n", s.Total24h)
		fmt.Fprintf(w, "# HELP ai_incident_agent_firing currently firing incidents\n")
		fmt.Fprintf(w, "# TYPE ai_incident_agent_firing gauge\nai_incident_agent_firing %d\n", s.Firing)
		fmt.Fprintf(w, "# HELP ai_incident_agent_avg_duration_ms average investigation duration in ms (24h)\n")
		fmt.Fprintf(w, "# TYPE ai_incident_agent_avg_duration_ms gauge\nai_incident_agent_avg_duration_ms %d\n", s.AvgDurationMS)
		fmt.Fprintf(w, "# HELP ai_incident_agent_fallback_ratio_24h fraction of investigations that used the fallback analyzer\n")
		fmt.Fprintf(w, "# TYPE ai_incident_agent_fallback_ratio_24h gauge\nai_incident_agent_fallback_ratio_24h %f\n", s.FallbackRatio24h)
		fmt.Fprintf(w, "# HELP ai_incident_agent_pending_approval incidents awaiting human approval\n")
		fmt.Fprintf(w, "# TYPE ai_incident_agent_pending_approval gauge\nai_incident_agent_pending_approval %d\n", s.PendingApproval)
	})

	// --- Dashboard JSON API ---
	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, st.Stats())
	})

	mux.HandleFunc("/api/incidents", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, st.List(200))
	})

	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{
			"llm_healthy": orch.LLMHealthy(),
			"model":       cfg.LLM.Model,
			"provider":    cfg.LLM.Provider,
		})
	})

	// POST /api/incidents/{id}/approve
	mux.HandleFunc("/api/incidents/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/incidents/"), "/approve")
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/approve") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if ok := st.Approve(id); !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	// --- Alertmanager webhook receiver ---
	mux.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var payload alertmanager.WebhookPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			log.Printf("bad webhook payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, alert := range payload.Alerts {
			alertCopy := alert
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				if _, err := orch.Investigate(ctx, alertCopy); err != nil {
					log.Printf("investigation error: %v", err)
				}
			}()
		}
		w.WriteHeader(http.StatusAccepted)
	})

	// --- Config API (dashboard-driven config, persisted to disk) ---
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			// Return a copy of the config with sensitive fields masked
			out := *cfg
			if out.LLM.APIKey != "" {
				out.LLM.APIKey = "*****"
			}
			if out.Notify.BotToken != "" {
				out.Notify.BotToken = "*****"
			}
			writeJSON(w, out)
			return
		case http.MethodPost:
			var newCfg config.Config
			if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
				log.Printf("bad config payload: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// Preserve existing secrets if the masked placeholder was sent
			if newCfg.LLM.APIKey == "*****" || newCfg.LLM.APIKey == "" {
				newCfg.LLM.APIKey = cfg.LLM.APIKey
			}
			if newCfg.Notify.BotToken == "*****" || newCfg.Notify.BotToken == "" {
				newCfg.Notify.BotToken = cfg.Notify.BotToken
			}
			// Persist to disk
			if err := config.Save(cfgPath, &newCfg); err != nil {
				log.Printf("failed to save config: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			// Update in-memory config and recreate orchestrator clients
			cfg = &newCfg
			orch = orchestrator.New(cfg, st)
			writeJSON(w, map[string]string{"status": "ok"})
			return
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	})

	srv := &http.Server{
		Addr:         ":" + cfg.Server.Port,
		Handler:      mux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 90 * time.Second, // LLM inference can be slow on CPU
	}

	log.Printf("ai-incident-agent listening on :%s (dashboard at /)", cfg.Server.Port)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
