package fallback

import (
	"fmt"
	"strconv"
	"strings"
)

// Analyzer produces a heuristic, non-AI investigation summary.
// It exists so the agent degrades gracefully instead of going silent
// when Ollama (or a hosted LLM) is down, out of memory, or slow to
// load a model -- all real failure modes worth planning for up front.
type Analyzer struct {
	// Runbooks maps an alertname substring (case-insensitive) to a
	// human-authored runbook link or short procedure. This is the
	// single most useful fallback: most shops already have tribal-knowledge
	// runbooks for their top 10-20 recurring alerts.
	Runbooks map[string]string
}

func NewAnalyzer(runbooks map[string]string) *Analyzer {
	if runbooks == nil {
		runbooks = defaultRunbooks()
	}
	return &Analyzer{Runbooks: runbooks}
}

func defaultRunbooks() map[string]string {
	return map[string]string{
		"highcpu":       "Check top consuming process (`top`/`htop`), look for runaway cron jobs or GC thrashing on JVM services.",
		"highmemory":    "Check for memory leaks in long-running services; consider pod restart if OOM is imminent and no leak fix is available yet.",
		"diskfull":      "Check /var/log and application temp dirs first; rotate/compress logs; verify no core dumps accumulating.",
		"nodedown":      "Confirm via `oc get nodes` / hypervisor console whether this is a real outage or a monitoring blip; check power/network at the host level.",
		"podcrashloop":  "Run `oc logs --previous` on the pod; check recent deployments/config changes; check resource limits vs actual usage.",
		"certexpiry":    "Renew certificate via your CA process immediately; check cert-manager logs if automated renewal exists.",
		"diskiolatency": "Check for a runaway process doing heavy I/O (`iotop`); check underlying storage/SAN health.",
		"apilatency":    "Check downstream dependency latency first (DB, external API); check for a slow query or lock contention.",
	}
}

// Result mirrors the shape of an LLM analysis so callers can treat
// both paths uniformly.
type Result struct {
	Summary      string
	Confidence   string // always "low" for rule-based output -- be honest about it
	ActionNeeded bool
}

// Analyze produces a best-effort summary using threshold rules against
// the gathered Prometheus metrics text and a runbook lookup by alert name.
// metricsText/logsText are the same raw strings the LLM would have received.
func (a *Analyzer) Analyze(alertName, instance, metricsText, logsText string) Result {
	var sb strings.Builder
	sb.WriteString("AI analysis unavailable -- using rule-based fallback.\n\n")

	// 1. Threshold checks against common metrics gathered upstream.
	warnings := thresholdChecks(metricsText)
	if len(warnings) > 0 {
		sb.WriteString("Threshold observations:\n")
		for _, w := range warnings {
			sb.WriteString("- " + w + "\n")
		}
		sb.WriteString("\n")
	} else {
		sb.WriteString("No metric thresholds breached in the standard checks -- likely not a resource-exhaustion issue.\n\n")
	}

	// 2. Log keyword scan (already pre-filtered to error/exception/etc by the Loki query).
	logsUnavailable := strings.Contains(logsText, "no matching") || strings.Contains(logsText, "log query failed")
	if logsUnavailable {
		sb.WriteString("Log data unavailable for this check: " + strings.TrimSpace(logsText) + "\n\n")
	}
	if strings.TrimSpace(logsText) != "" && !logsUnavailable {
		lineCount := len(strings.Split(strings.TrimSpace(logsText), "\n"))
		sb.WriteString(fmt.Sprintf("Found %d recent error/exception log line(s) -- review manually, most recent shown below:\n", lineCount))
		firstLines := strings.Split(logsText, "\n")
		if len(firstLines) > 5 {
			firstLines = firstLines[:5]
		}
		sb.WriteString(strings.Join(firstLines, "\n") + "\n\n")
	}

	// 3. Runbook lookup.
	runbookFound := false
	lowerAlert := strings.ToLower(alertName)
	for key, procedure := range a.Runbooks {
		if strings.Contains(lowerAlert, key) {
			sb.WriteString(fmt.Sprintf("Matched runbook for '%s': %s\n", alertName, procedure))
			runbookFound = true
			break
		}
	}
	if !runbookFound {
		sb.WriteString(fmt.Sprintf("No runbook matched for '%s' -- add one to config for faster triage next time.\n", alertName))
	}

	return Result{
		Summary:      sb.String(),
		Confidence:   "low",
		ActionNeeded: len(warnings) > 0, // conservative: only flag action if a hard threshold was breached
	}
}

// thresholdChecks does simple substring/number parsing over the metrics
// text produced by orchestrator.gatherMetrics. It's intentionally crude --
// good enough to catch "disk is at 95%" without needing the LLM, not meant
// to replace real analysis.
func thresholdChecks(metricsText string) []string {
	var warnings []string
	for _, line := range strings.Split(metricsText, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		val, ok := lastNumber(line)
		switch {
		case strings.Contains(lower, "cpu_usage") && ok && val > 90:
			warnings = append(warnings, fmt.Sprintf("CPU usage very high (%.1f%%): %s", val, line))
		case strings.Contains(lower, "mem_usage_pct") && ok && val > 90:
			warnings = append(warnings, fmt.Sprintf("Memory usage critical (%.1f%%): %s", val, line))
		case strings.Contains(lower, "disk_usage_pct") && ok && val > 85:
			warnings = append(warnings, fmt.Sprintf("Disk usage high (%.1f%%): %s", val, line))
		case strings.Contains(lower, "load1") && ok && val > 8:
			warnings = append(warnings, fmt.Sprintf("Load average elevated: %s", line))
		case strings.Contains(lower, "up") && ok && val == 0:
			warnings = append(warnings, fmt.Sprintf("Target appears down (up=0): %s", line))
		}
	}
	return warnings
}

func lastNumber(line string) (float64, bool) {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSuffix(parts[len(parts)-1], "%"), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
