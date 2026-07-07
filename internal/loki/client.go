package loki

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

type Client struct {
	Endpoint string
	HTTP     *http.Client
}

func NewClient(endpoint string, timeoutSeconds int) *Client {
	return &Client{
		Endpoint: endpoint,
		HTTP:     &http.Client{Timeout: time.Duration(timeoutSeconds) * time.Second},
	}
}

type queryRangeResponse struct {
	Data struct {
		Result []struct {
			Stream map[string]string `json:"stream"`
			Values [][2]string       `json:"values"` // [timestamp, line]
		} `json:"result"`
	} `json:"data"`
}

// QueryRange runs a LogQL query over the given lookback window and
// returns the raw log lines, most recent first, capped at `limit`.
func (c *Client) QueryRange(ctx context.Context, logql string, lookback time.Duration, limit int) ([]string, error) {
	end := time.Now()
	start := end.Add(-lookback)

	params := url.Values{}
	params.Set("query", logql)
	params.Set("start", fmt.Sprintf("%d", start.UnixNano()))
	params.Set("end", fmt.Sprintf("%d", end.UnixNano()))
	params.Set("limit", fmt.Sprintf("%d", limit))
	params.Set("direction", "backward")

	u := fmt.Sprintf("%s/loki/api/v1/query_range?%s", c.Endpoint, params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var qr queryRangeResponse
	if err := json.NewDecoder(resp.Body).Decode(&qr); err != nil {
		return nil, err
	}

	var lines []string
	for _, stream := range qr.Data.Result {
		for _, v := range stream.Values {
			lines = append(lines, v[1])
			if len(lines) >= limit {
				return lines, nil
			}
		}
	}
	return lines, nil
}

// BuildLogQLForInstance builds a reasonable default LogQL selector for
// an instance/pod/host label. Adjust label names to match your Promtail
// or Vector pipeline configuration.
func BuildLogQLForInstance(instance string) string {
	return fmt.Sprintf(`{host=~".*%s.*"} |~ "(?i)error|exception|fail|timeout|panic"`, instance)
}
