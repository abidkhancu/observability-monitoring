package orchestrator

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/abidalicu/ai-incident-agent/internal/alertmanager"
	"github.com/abidalicu/ai-incident-agent/internal/config"
	"github.com/abidalicu/ai-incident-agent/internal/fallback"
	"github.com/abidalicu/ai-incident-agent/internal/llm"
	"github.com/abidalicu/ai-incident-agent/internal/loki"
	"github.com/abidalicu/ai-incident-agent/internal/notify"
	"github.com/abidalicu/ai-incident-agent/internal/prometheus"
	"github.com/abidalicu/ai-incident-agent/internal/store"
)

// Orchestrator runs the investigation pipeline for each incoming alert.
// This is a deliberate, explicit state machine rather than a generic
// graph framework -- for an incident-response system in a regulated
// environment, explicit and auditable beats "magic" every time.
type Orchestrator struct {
	cfg      *config.Config
	prom     *prometheus.Client
	lokiC    *loki.Client
	llmC     *llm.Client
	notif    *notify.Notifier
	analyzer *fallback.Analyzer
	Store    *store.Store
}

func New(cfg *config.Config, st *store.Store) *Orchestrator {
	return &Orchestrator{
		cfg:      cfg,
		prom:     prometheus.NewClient(cfg.Prometheus.Endpoints, cfg.Prometheus.Timeout),
		lokiC:    loki.NewClient(cfg.Loki.Endpoint, cfg.Loki.Timeout),
		llmC:     llm.NewClient(cfg.LLM.Provider, cfg.LLM.BaseURL, cfg.LLM.Model, cfg.LLM.APIKey),
		notif:    notify.NewNotifier(cfg.Notify.Provider, cfg.Notify.WebhookURL),
		analyzer: fallback.NewAnalyzer(nil),
		Store:    st,
	}
}

// LLMHealthy exposes the circuit breaker state for the dashboard.
func (o *Orchestrator) LLMHealthy() bool {
	return o.llmC.Available()
}

// Investigate runs the full pipeline for a single alert:
//  1. Dedup check (skip if already investigated recently and still firing)
//  2. Query Prometheus for a metric snapshot on the affected instance
//  3. Query Loki for recent error/exception logs on that instance
//  4. Feed everything to the LLM for root-cause analysis, OR fall back
//     to the rule-based analyzer if the LLM circuit breaker is open
//  5. Post the result to Slack/Mattermost and record it in the store
func (o *Orchestrator) Investigate(ctx context.Context, alert alertmanager.Alert) (*store.Incident, error) {
	start := time.Now()
	instance := alert.Instance()
	alertName := alert.Name()
	severity := alert.Severity()
	id := fmt.Sprintf("%s-%d", alert.Fingerprint, start.UnixNano())

	log.Printf("[investigate] starting: alert=%s instance=%s severity=%s", alertName, instance, severity)

	if alert.Status == "resolved" {
		msg := fmt.Sprintf(":white_check_mark: *%s* on `%s` has resolved.", alertName, instance)
		_ = o.notif.PostInvestigationResult(alertName, severity, instance, msg, false)
		inc := store.Incident{
			ID: id, AlertName: alertName, Instance: instance, Severity: severity,
			Status: "resolved", Summary: msg, Source: store.SourceNone,
			StartedAt: start, FinishedAt: time.Now(), DurationMS: time.Since(start).Milliseconds(),
		}
		o.Store.Add(inc)
		return &inc, nil
	}

	// Dedup: don't re-run a full investigation (and burn LLM cycles) for
	// an alert that's still firing and was already investigated recently.
	// 10 minutes is a reasonable default; tune against your Alertmanager
	// repeat_interval.
	if !o.Store.ShouldInvestigate(alert.Fingerprint, 10*time.Minute) {
		log.Printf("[investigate] skipped (deduped): alert=%s instance=%s", alertName, instance)
		return nil, nil
	}

	metricsSummary := o.gatherMetrics(ctx, instance)
	logsSummary := o.gatherLogs(ctx, instance)

	var summary string
	var source store.AnalysisSource
	var confidence string
	var actionNeeded bool
	var analysisErr error

	if o.llmC.Available() {
		s, err := o.analyze(ctx, alert, metricsSummary, logsSummary)
		if err != nil {
			log.Printf("[investigate] llm failed, using fallback: %v", err)
			analysisErr = err
			r := o.analyzer.Analyze(alertName, instance, metricsSummary, logsSummary)
			summary, source, confidence, actionNeeded = r.Summary, store.SourceFallback, r.Confidence, r.ActionNeeded
		} else {
			summary, source, confidence = s, store.SourceLLM, "see summary"
			actionNeeded = strings.Contains(strings.ToUpper(s), "REQUIRES APPROVAL")
		}
	} else {
		log.Printf("[investigate] llm circuit breaker open, using fallback directly")
		r := o.analyzer.Analyze(alertName, instance, metricsSummary, logsSummary)
		summary, source, confidence, actionNeeded = r.Summary, store.SourceFallback, r.Confidence, r.ActionNeeded
	}

	requireApproval := o.cfg.Investigation.RequireApproval && actionNeeded
	if err := o.notif.PostInvestigationResult(alertName, severity, instance, summary, requireApproval); err != nil {
		log.Printf("[investigate] notify failed: %v", err)
	}

	inc := store.Incident{
		ID: id, AlertName: alertName, Instance: instance, Severity: severity,
		Status: "firing", Summary: summary, Source: source, Confidence: confidence,
		ActionNeeded: actionNeeded,
		StartedAt:    start, FinishedAt: time.Now(), DurationMS: time.Since(start).Milliseconds(),
	}
	if analysisErr != nil {
		inc.Error = analysisErr.Error()
	}
	o.Store.Add(inc)

	log.Printf("[investigate] completed in %dms: alert=%s instance=%s source=%s", inc.DurationMS, alertName, instance, source)
	return &inc, nil
}

func (o *Orchestrator) gatherMetrics(ctx context.Context, instance string) string {
	queries := prometheus.CommonInvestigationQueries(instance)
	var sb strings.Builder
	for name, q := range queries {
		samples, err := o.prom.InstantQuery(ctx, q)
		if err != nil {
			sb.WriteString(fmt.Sprintf("- %s: query failed (%v)\n", name, err))
			continue
		}
		if len(samples) == 0 {
			sb.WriteString(fmt.Sprintf("- %s: no data\n", name))
			continue
		}
		for _, s := range samples {
			sb.WriteString(fmt.Sprintf("- %s (%s): %s\n", name, s.Source, s.Value))
		}
	}
	return sb.String()
}

func (o *Orchestrator) gatherLogs(ctx context.Context, instance string) string {
	lookback := time.Duration(o.cfg.Investigation.LookbackMinutes) * time.Minute
	logql := loki.BuildLogQLForInstance(instance)
	lines, err := o.lokiC.QueryRange(ctx, logql, lookback, 50)
	if err != nil {
		return fmt.Sprintf("log query failed: %v", err)
	}
	if len(lines) == 0 {
		return "no matching error/exception log lines in the lookback window"
	}
	return strings.Join(lines, "\n")
}

const systemPrompt = `You are a senior Site Reliability Engineer performing incident triage.
You will be given an alert, a snapshot of relevant metrics, and recent error logs.
Follow the same process an experienced SRE follows:
1. Identify what actually broke (not just the symptom in the alert name).
2. Correlate metrics and logs to form a root-cause hypothesis.
3. State your confidence level (low/medium/high) and why.
4. Suggest a concrete, minimal-risk next action. If the action would change
   production state (restart, scale, failover), clearly label it as
   "REQUIRES APPROVAL" rather than assuming it should run automatically.
Be concise. Use plain language a banking-sector on-call engineer can act on in under a minute.`

func (o *Orchestrator) analyze(ctx context.Context, alert alertmanager.Alert, metrics, logs string) (string, error) {
	userPrompt := fmt.Sprintf(
		"ALERT: %s\nSEVERITY: %s\nINSTANCE: %s\nLABELS: %v\nANNOTATIONS: %v\n\nMETRICS SNAPSHOT:\n%s\n\nRECENT LOGS:\n%s\n",
		alert.Name(), alert.Severity(), alert.Instance(), alert.Labels, alert.Annotations, metrics, logs,
	)
	return o.llmC.Complete(ctx, systemPrompt, userPrompt)
}
