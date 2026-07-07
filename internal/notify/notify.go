package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

type Notifier struct {
	Provider   string
	WebhookURL string
	HTTP       *http.Client
}

func NewNotifier(provider, webhookURL string) *Notifier {
	return &Notifier{
		Provider:   provider,
		WebhookURL: webhookURL,
		HTTP:       &http.Client{Timeout: 10 * time.Second},
	}
}

type slackPayload struct {
	Text   string       `json:"text"`
	Blocks []slackBlock `json:"blocks,omitempty"`
}

type slackBlock struct {
	Type string     `json:"type"`
	Text *slackText `json:"text,omitempty"`
}

type slackText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// PostInvestigationResult sends a formatted incident summary.
// Works identically for Slack incoming webhooks and Mattermost
// incoming webhooks — both accept the same {"text": "..."} shape,
// and both render basic Markdown, so no branching is needed here.
func (n *Notifier) PostInvestigationResult(alertName, severity, instance, summary string, approvalRequired bool) error {
	header := fmt.Sprintf(":rotating_light: *%s* on `%s` (severity: %s)", alertName, instance, severity)
	body := fmt.Sprintf("%s\n\n%s", header, summary)
	if approvalRequired {
		body += "\n\n_Suggested remediation requires manual approval before execution._"
	}

	payload := slackPayload{Text: body}
	data, _ := json.Marshal(payload)

	resp, err := n.HTTP.Post(n.WebhookURL, "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("notify webhook returned status %d", resp.StatusCode)
	}
	return nil
}
