package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

type Client struct {
	Provider string // "ollama" or "openai"
	BaseURL  string
	Model    string
	APIKey   string
	HTTP     *http.Client

	// Circuit breaker state. After ConsecutiveFailureLimit failures in a
	// row, the breaker "opens" and Available() reports false for
	// CooldownPeriod, instead of waiting out a full request timeout on
	// every single alert while Ollama is down or still loading a model.
	// This keeps the orchestrator fast and predictable when the LLM is
	// unavailable.
	mu                      sync.Mutex
	consecutiveFailures     int
	openedAt                time.Time
	ConsecutiveFailureLimit int
	CooldownPeriod          time.Duration
}

func NewClient(provider, baseURL, model, apiKey string) *Client {
	return &Client{
		Provider:                provider,
		BaseURL:                 baseURL,
		Model:                   model,
		APIKey:                  apiKey,
		HTTP:                    &http.Client{Timeout: 60 * time.Second},
		ConsecutiveFailureLimit: 3,
		CooldownPeriod:          2 * time.Minute,
	}
}

// Available reports whether the circuit breaker currently permits a call.
// The orchestrator checks this before attempting Complete so it can go
// straight to the fallback analyzer without waiting on a timeout.
func (c *Client) Available() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.consecutiveFailures < c.ConsecutiveFailureLimit {
		return true
	}
	if time.Since(c.openedAt) > c.CooldownPeriod {
		return true // half-open: allow one probe attempt through
	}
	return false
}

func (c *Client) recordSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consecutiveFailures = 0
}

func (c *Client) recordFailure() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consecutiveFailures++
	if c.consecutiveFailures >= c.ConsecutiveFailureLimit {
		c.openedAt = time.Now()
	}
}

// Ping does a lightweight reachability check against the LLM backend,
// used by the dashboard's health indicator and a background poller.
func (c *Client) Ping(ctx context.Context) error {
	url := c.BaseURL + "/api/tags"
	if c.Provider == "openai" {
		url = c.BaseURL + "/v1/models"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if c.Provider == "openai" && c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("llm backend returned status %d", resp.StatusCode)
	}
	return nil
}

// Complete sends a prompt and returns the model's text response.
// Ollama is the default path since this is meant to run fully on-prem
// in a banking environment with no external data egress. The OpenAI
// path exists only for teams that are permitted to use hosted GPT-4o.
func (c *Client) Complete(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	var out string
	var err error
	switch c.Provider {
	case "openai":
		out, err = c.completeOpenAI(ctx, systemPrompt, userPrompt)
	default:
		out, err = c.completeOllama(ctx, systemPrompt, userPrompt)
	}
	if err != nil {
		c.recordFailure()
		return "", err
	}
	c.recordSuccess()
	return out, nil
}

// --- Ollama (local, default) ---

type ollamaChatRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
	Stream   bool            `json:"stream"`
}

type ollamaMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ollamaChatResponse struct {
	Message ollamaMessage `json:"message"`
}

func (c *Client) completeOllama(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	reqBody := ollamaChatRequest{
		Model: c.Model,
		Messages: []ollamaMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Stream: false,
	}
	body, _ := json.Marshal(reqBody)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ollama error (%d): %s", resp.StatusCode, string(raw))
	}

	var out ollamaChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return out.Message.Content, nil
}

// --- OpenAI-compatible (optional, hosted) ---

type openAIRequest struct {
	Model    string          `json:"model"`
	Messages []ollamaMessage `json:"messages"`
}

type openAIResponse struct {
	Choices []struct {
		Message ollamaMessage `json:"message"`
	} `json:"choices"`
}

func (c *Client) completeOpenAI(ctx context.Context, systemPrompt, userPrompt string) (string, error) {
	reqBody := openAIRequest{
		Model: c.Model,
		Messages: []ollamaMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
	}
	body, _ := json.Marshal(reqBody)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("openai error (%d): %s", resp.StatusCode, string(raw))
	}

	var out openAIResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("empty response from openai-compatible endpoint")
	}
	return out.Choices[0].Message.Content, nil
}
