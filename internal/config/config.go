package config

import (
	"encoding/json"
	"os"
)

// Config holds all runtime configuration for the agent.
// Deliberately stdlib-only (encoding/json) so this binary has zero
// third-party dependencies -- important in an air-gapped banking network
// where every external module is a supply-chain review item.
type Config struct {
	Server struct {
		Port string `json:"port"`
	} `json:"server"`

	Prometheus struct {
		Endpoints []string `json:"endpoints"`
		Timeout   int      `json:"timeout_seconds"`
	} `json:"prometheus"`

	Loki struct {
		Endpoint string `json:"endpoint"`
		Timeout  int    `json:"timeout_seconds"`
	} `json:"loki"`

	LLM struct {
		Provider string `json:"provider"`
		BaseURL  string `json:"base_url"`
		Model    string `json:"model"`
		APIKey   string `json:"api_key"`
	} `json:"llm"`

	Notify struct {
		Provider   string `json:"provider"`
		WebhookURL string `json:"webhook_url"`
		BotToken   string `json:"bot_token"`
		Channel    string `json:"channel"`
	} `json:"notify"`

	Investigation struct {
		RequireApproval bool `json:"require_approval"`
		LookbackMinutes int  `json:"lookback_minutes"`
	} `json:"investigation"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	applyEnvOverrides(&cfg)
	applyDefaults(&cfg)
	return &cfg, nil
}

func applyDefaults(c *Config) {
	if c.Server.Port == "" {
		c.Server.Port = "8080"
	}
	if c.Prometheus.Timeout == 0 {
		c.Prometheus.Timeout = 10
	}
	if c.Loki.Timeout == 0 {
		c.Loki.Timeout = 10
	}
	if c.Investigation.LookbackMinutes == 0 {
		c.Investigation.LookbackMinutes = 30
	}
}

func applyEnvOverrides(c *Config) {
	if v := os.Getenv("LLM_BASE_URL"); v != "" {
		c.LLM.BaseURL = v
	}
	if v := os.Getenv("LLM_API_KEY"); v != "" {
		c.LLM.APIKey = v
	}
	if v := os.Getenv("NOTIFY_WEBHOOK_URL"); v != "" {
		c.Notify.WebhookURL = v
	}
	if v := os.Getenv("NOTIFY_BOT_TOKEN"); v != "" {
		c.Notify.BotToken = v
	}
	if v := os.Getenv("PORT"); v != "" {
		c.Server.Port = v
	}
}

// Save writes the configuration back to the given file path as indented JSON.
func Save(path string, c *Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}
