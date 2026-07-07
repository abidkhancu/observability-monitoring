package prometheus

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

type Client struct {
	Endpoints []string
	HTTP      *http.Client
}

func NewClient(endpoints []string, timeoutSeconds int) *Client {
	return &Client{
		Endpoints: endpoints,
		HTTP:      &http.Client{Timeout: time.Duration(timeoutSeconds) * time.Second},
	}
}

type queryResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []interface{}     `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// InstantQuery runs a PromQL instant query against every configured
// endpoint and returns combined results. Since each VM/cluster may run
// its own Prometheus, we fan out and merge — the caller doesn't need
// to know which Prometheus a given instance's metrics live on.
func (c *Client) InstantQuery(ctx context.Context, promql string) ([]Sample, error) {
	var all []Sample
	var lastErr error
	for _, endpoint := range c.Endpoints {
		samples, err := c.queryOne(ctx, endpoint, promql)
		if err != nil {
			lastErr = err
			continue // don't let one dead Prometheus kill the whole query
		}
		all = append(all, samples...)
	}
	if len(all) == 0 && lastErr != nil {
		return nil, fmt.Errorf("all prometheus endpoints failed, last error: %w", lastErr)
	}
	return all, nil
}

type Sample struct {
	Labels map[string]string
	Value  string
	Source string // which Prometheus endpoint this came from
}

func (c *Client) queryOne(ctx context.Context, endpoint, promql string) ([]Sample, error) {
	u := fmt.Sprintf("%s/api/v1/query?query=%s", endpoint, url.QueryEscape(promql))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var qr queryResponse
	if err := json.NewDecoder(resp.Body).Decode(&qr); err != nil {
		return nil, err
	}
	if qr.Status != "success" {
		return nil, fmt.Errorf("prometheus query failed: %s", qr.Status)
	}

	var samples []Sample
	for _, r := range qr.Data.Result {
		val := ""
		if len(r.Value) == 2 {
			val = fmt.Sprintf("%v", r.Value[1])
		}
		samples = append(samples, Sample{Labels: r.Metric, Value: val, Source: endpoint})
	}
	return samples, nil
}

// CommonInvestigationQueries returns a standard set of PromQL queries
// SREs typically run first when investigating an alert on a given instance.
func CommonInvestigationQueries(instance string) map[string]string {
	return map[string]string{
		"cpu_usage":      fmt.Sprintf(`100 - (avg by(instance) (rate(node_cpu_seconds_total{mode="idle",instance=~".*%s.*"}[5m])) * 100)`, instance),
		"mem_usage_pct":  fmt.Sprintf(`100 * (1 - ((node_memory_MemAvailable_bytes{instance=~".*%s.*"}) / node_memory_MemTotal_bytes{instance=~".*%s.*"}))`, instance, instance),
		"disk_usage_pct": fmt.Sprintf(`100 - ((node_filesystem_avail_bytes{instance=~".*%s.*",fstype!="tmpfs"} * 100) / node_filesystem_size_bytes{instance=~".*%s.*",fstype!="tmpfs"})`, instance, instance),
		"load1":          fmt.Sprintf(`node_load1{instance=~".*%s.*"}`, instance),
		"up":             fmt.Sprintf(`up{instance=~".*%s.*"}`, instance),
	}
}
