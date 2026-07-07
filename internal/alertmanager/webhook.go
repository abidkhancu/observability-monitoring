package alertmanager

import "time"

// WebhookPayload matches the JSON body Alertmanager sends to a
// generic webhook receiver. See:
// https://prometheus.io/docs/alerting/latest/configuration/#webhook_config
type WebhookPayload struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	Status            string            `json:"status"` // "firing" or "resolved"
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []Alert           `json:"alerts"`
}

type Alert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

// Instance extracts the target instance/host from common label keys.
// Falls back to "unknown" if none are present.
func (a Alert) Instance() string {
	for _, key := range []string{"instance", "host", "pod", "node"} {
		if v, ok := a.Labels[key]; ok && v != "" {
			return v
		}
	}
	return "unknown"
}

func (a Alert) Name() string {
	if v, ok := a.Labels["alertname"]; ok {
		return v
	}
	return "UnknownAlert"
}

func (a Alert) Severity() string {
	if v, ok := a.Labels["severity"]; ok {
		return v
	}
	return "unknown"
}
