package store

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

// AnalysisSource records whether a summary came from the local LLM or
// the rule-based fallback engine, so the dashboard and Slack message
// can always be honest about how the conclusion was reached.
type AnalysisSource string

const (
	SourceLLM      AnalysisSource = "llm"
	SourceFallback AnalysisSource = "fallback"
	SourceNone     AnalysisSource = "none" // e.g. resolved-alert notifications
)

type Incident struct {
	ID           string         `json:"id"`
	AlertName    string         `json:"alert_name"`
	Instance     string         `json:"instance"`
	Severity     string         `json:"severity"`
	Status       string         `json:"status"` // "firing" or "resolved"
	Summary      string         `json:"summary"`
	Source       AnalysisSource `json:"source"`
	Confidence   string         `json:"confidence,omitempty"`
	ActionNeeded bool           `json:"action_needed"`
	Approved     bool           `json:"approved"`
	StartedAt    time.Time      `json:"started_at"`
	FinishedAt   time.Time      `json:"finished_at"`
	DurationMS   int64          `json:"duration_ms"`
	Error        string         `json:"error,omitempty"`
}

// Store keeps a bounded, persisted history of investigations for the
// management dashboard. Deliberately file-backed JSON rather than a
// database -- zero extra infra, and history size is small (thousands
// of incidents at most before rotation).
type Store struct {
	mu       sync.Mutex
	path     string
	maxItems int
	items    []Incident
	// dedup tracks fingerprint -> last-seen time, to avoid re-investigating
	// the same firing alert every time Alertmanager re-sends it within its
	// repeat_interval.
	dedup map[string]time.Time
}

func New(path string, maxItems int) *Store {
	s := &Store{path: path, maxItems: maxItems, dedup: make(map[string]time.Time)}
	s.load()
	return s
}

func (s *Store) load() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return // fine on first run, file doesn't exist yet
	}
	_ = json.Unmarshal(data, &s.items)
}

func (s *Store) persist() {
	data, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(s.path, data, 0o644)
}

// ShouldInvestigate returns false if this fingerprint was investigated
// within the given cooldown window, to avoid duplicate LLM calls for
// alerts Alertmanager keeps re-sending while still firing.
func (s *Store) ShouldInvestigate(fingerprint string, cooldown time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, ok := s.dedup[fingerprint]
	if ok && time.Since(last) < cooldown {
		return false
	}
	s.dedup[fingerprint] = time.Now()
	return true
}

func (s *Store) Add(inc Incident) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append([]Incident{inc}, s.items...) // newest first
	if len(s.items) > s.maxItems {
		s.items = s.items[:s.maxItems]
	}
	s.persist()
}

func (s *Store) List(limit int) []Incident {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > len(s.items) {
		limit = len(s.items)
	}
	out := make([]Incident, limit)
	copy(out, s.items[:limit])
	return out
}

// Stats is a small summary block for the dashboard header.
type Stats struct {
	Total24h         int     `json:"total_24h"`
	Firing           int     `json:"firing"`
	AvgDurationMS    int64   `json:"avg_duration_ms"`
	FallbackRatio24h float64 `json:"fallback_ratio_24h"`
	PendingApproval  int     `json:"pending_approval"`
}

func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()

	var st Stats
	cutoff := time.Now().Add(-24 * time.Hour)
	var totalDuration int64
	var fallbackCount int

	for _, inc := range s.items {
		if inc.StartedAt.After(cutoff) {
			st.Total24h++
			totalDuration += inc.DurationMS
			if inc.Source == SourceFallback {
				fallbackCount++
			}
		}
		if inc.Status == "firing" {
			st.Firing++
		}
		if inc.ActionNeeded && !inc.Approved {
			st.PendingApproval++
		}
	}
	if st.Total24h > 0 {
		st.AvgDurationMS = totalDuration / int64(st.Total24h)
		st.FallbackRatio24h = float64(fallbackCount) / float64(st.Total24h)
	}
	return st
}

// Approve marks an incident's suggested action as approved by a human.
// Returns false if no matching incident was found.
func (s *Store) Approve(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.items {
		if s.items[i].ID == id {
			s.items[i].Approved = true
			s.persist()
			return true
		}
	}
	return false
}
