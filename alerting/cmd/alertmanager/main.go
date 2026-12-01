package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v2"
)

// Config represents the alertmanager configuration
type Config struct {
	Server struct {
		Port int `yaml:"port"`
	} `yaml:"server"`

	Prometheus struct {
		URL string `yaml:"url"`
	} `yaml:"prometheus"`

	Webhooks struct {
		Discord struct {
			URL     string `yaml:"url"`
			Enabled bool   `yaml:"enabled"`
		} `yaml:"discord"`

		Slack struct {
			URL     string `yaml:"url"`
			Enabled bool   `yaml:"enabled"`
		} `yaml:"slack"`
	} `yaml:"webhooks"`

	Rules []AlertRule `yaml:"rules"`
}

// AlertRule represents an alerting rule
type AlertRule struct {
	Name        string            `yaml:"name"`
	Query       string            `yaml:"query"`
	Threshold   float64           `yaml:"threshold"`
	Operator    string            `yaml:"operator"` // gt, lt, eq, ne
	Duration    string            `yaml:"duration"` // how long the condition must hold before the alert fires
	Severity    string            `yaml:"severity"`
	Description string            `yaml:"description"`
	Labels      map[string]string `yaml:"labels"`

	hold time.Duration // Duration, parsed when the config is loaded
}

// Alert represents an active alert
type Alert struct {
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	Severity    string            `json:"severity"`
	Description string            `json:"description"`
	Value       float64           `json:"value"`
	Threshold   float64           `json:"threshold"`
	Labels      map[string]string `json:"labels"`
	StartsAt    time.Time         `json:"starts_at"`
	EndsAt      *time.Time        `json:"ends_at,omitempty"`
}

// PrometheusResponse represents Prometheus query response
type PrometheusResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []interface{}     `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// AlertManager manages alerting rules and notifications
type AlertManager struct {
	config       Config
	mu           sync.RWMutex
	activeAlerts map[string]*Alert
	pendingSince map[string]time.Time // when the condition of a rule that is not firing yet was first seen
	httpClient   *http.Client
}

func newAlertManager(config Config) *AlertManager {
	return &AlertManager{
		config:       config,
		activeAlerts: make(map[string]*Alert),
		pendingSince: make(map[string]time.Time),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func main() {
	// Load configuration
	configFile := getEnv("CONFIG_FILE", "config.yaml")
	config, err := loadConfig(configFile)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Override config with environment variables
	if discordURL := os.Getenv("DISCORD_WEBHOOK_URL"); discordURL != "" {
		config.Webhooks.Discord.URL = discordURL
		config.Webhooks.Discord.Enabled = true
	}

	if slackURL := os.Getenv("SLACK_WEBHOOK_URL"); slackURL != "" {
		config.Webhooks.Slack.URL = slackURL
		config.Webhooks.Slack.Enabled = true
	}

	if promURL := os.Getenv("PROMETHEUS_URL"); promURL != "" {
		config.Prometheus.URL = promURL
	}

	// Create alert manager
	am := newAlertManager(*config)

	// Start HTTP server for health checks and status
	mux := http.NewServeMux()
	mux.HandleFunc("/health", am.healthHandler)
	mux.HandleFunc("/alerts", am.alertsHandler)
	mux.HandleFunc("/status", am.statusHandler)

	server := &http.Server{
		Addr:    fmt.Sprintf(":%d", config.Server.Port),
		Handler: mux,
	}

	// Start server in goroutine
	go func() {
		log.Printf("Starting alertmanager on port %d", config.Server.Port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server failed: %v", err)
		}
	}()

	// Start rule evaluation loop
	ctx, cancel := context.WithCancel(context.Background())
	go am.evaluateRules(ctx)

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down alertmanager...")
	cancel()

	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server.Shutdown(ctx)
}

func loadConfig(filename string) (*Config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	return parseConfig(data)
}

func parseConfig(data []byte) (*Config, error) {
	var config Config
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, err
	}

	// Set defaults
	if config.Server.Port == 0 {
		config.Server.Port = 9093
	}
	if config.Prometheus.URL == "" {
		config.Prometheus.URL = "http://prometheus:9090"
	}

	for i := range config.Rules {
		rule := &config.Rules[i]
		if rule.Duration == "" {
			continue
		}
		hold, err := time.ParseDuration(rule.Duration)
		if err != nil {
			return nil, fmt.Errorf("rule %s: duration: %w", rule.Name, err)
		}
		rule.hold = hold
	}

	return &config, nil
}

func (am *AlertManager) evaluateRules(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, rule := range am.config.Rules {
				am.evaluateRule(rule, time.Now())
			}
		}
	}
}

// evaluateRule moves one rule through its states. The condition has to hold for
// the rule's duration before the alert fires, and the alert resolves as soon as
// the condition clears. A failed query changes nothing: not being able to ask
// Prometheus says nothing about the system being watched.
func (am *AlertManager) evaluateRule(rule AlertRule, now time.Time) {
	value, breached, err := am.queryRule(rule)
	if err != nil {
		log.Printf("Failed to evaluate rule %s: %v", rule.Name, err)
		return
	}

	var notify *Alert
	am.mu.Lock()
	alert, firing := am.activeAlerts[rule.Name]
	switch {
	case breached && !firing:
		since, pending := am.pendingSince[rule.Name]
		if !pending {
			since = now
			am.pendingSince[rule.Name] = since
		}
		if now.Sub(since) >= rule.hold {
			delete(am.pendingSince, rule.Name)
			notify = &Alert{
				Name:        rule.Name,
				Status:      "firing",
				Severity:    rule.Severity,
				Description: rule.Description,
				Value:       value,
				Threshold:   rule.Threshold,
				Labels:      rule.Labels,
				StartsAt:    since,
			}
			am.activeAlerts[rule.Name] = notify
		}
	case !breached:
		delete(am.pendingSince, rule.Name)
		if firing {
			delete(am.activeAlerts, rule.Name)
			alert.EndsAt = &now
			alert.Status = "resolved"
			notify = alert
		}
	}
	am.mu.Unlock()

	if notify == nil {
		return
	}
	am.sendAlert(notify)
	if notify.Status == "firing" {
		log.Printf("Alert fired: %s (value: %f, threshold: %f)", rule.Name, value, rule.Threshold)
	} else {
		log.Printf("Alert resolved: %s", rule.Name)
	}
}

// queryRule runs the rule's query and reports whether any returned series
// crosses the threshold, along with that series' value. No series means the
// condition does not hold: the shipped rules filter in PromQL (`... > 0.1`), so
// a healthy system returns an empty result.
func (am *AlertManager) queryRule(rule AlertRule) (float64, bool, error) {
	endpoint := am.config.Prometheus.URL + "/api/v1/query?" + url.Values{"query": {rule.Query}}.Encode()
	resp, err := am.httpClient.Get(endpoint)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, false, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("prometheus returned %s: %.200s", resp.Status, body)
	}

	var promResp PrometheusResponse
	if err := json.Unmarshal(body, &promResp); err != nil {
		return 0, false, fmt.Errorf("parse prometheus response: %w", err)
	}
	if promResp.Status != "success" {
		return 0, false, fmt.Errorf("prometheus query status %q", promResp.Status)
	}

	for _, result := range promResp.Data.Result {
		if len(result.Value) < 2 {
			continue
		}
		text, ok := result.Value[1].(string)
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(text, 64)
		if err != nil {
			continue
		}
		if crossesThreshold(rule.Operator, value, rule.Threshold) {
			return value, true, nil
		}
	}
	return 0, false, nil
}

func crossesThreshold(operator string, value, threshold float64) bool {
	switch operator {
	case "gt":
		return value > threshold
	case "lt":
		return value < threshold
	case "eq":
		return value == threshold
	case "ne":
		return value != threshold
	}
	return false
}

func (am *AlertManager) sendAlert(alert *Alert) {
	if am.config.Webhooks.Discord.Enabled && am.config.Webhooks.Discord.URL != "" {
		am.sendDiscordAlert(alert)
	}

	if am.config.Webhooks.Slack.Enabled && am.config.Webhooks.Slack.URL != "" {
		am.sendSlackAlert(alert)
	}
}

func (am *AlertManager) sendDiscordAlert(alert *Alert) {
	color := 15158332 // Red for firing
	if alert.Status == "resolved" {
		color = 3066993 // Green for resolved
	}

	payload := map[string]interface{}{
		"embeds": []map[string]interface{}{
			{
				"title":       fmt.Sprintf("Alert: %s", alert.Name),
				"description": alert.Description,
				"color":       color,
				"fields": []map[string]interface{}{
					{"name": "Status", "value": alert.Status, "inline": true},
					{"name": "Severity", "value": alert.Severity, "inline": true},
					{"name": "Value", "value": fmt.Sprintf("%.2f", alert.Value), "inline": true},
					{"name": "Threshold", "value": fmt.Sprintf("%.2f", alert.Threshold), "inline": true},
				},
				"timestamp": alert.StartsAt.Format(time.RFC3339),
			},
		},
	}

	am.sendWebhook(am.config.Webhooks.Discord.URL, payload)
}

func (am *AlertManager) sendSlackAlert(alert *Alert) {
	color := "danger"
	if alert.Status == "resolved" {
		color = "good"
	}

	payload := map[string]interface{}{
		"attachments": []map[string]interface{}{
			{
				"title": fmt.Sprintf("Alert: %s", alert.Name),
				"text":  alert.Description,
				"color": color,
				"fields": []map[string]interface{}{
					{"title": "Status", "value": alert.Status, "short": true},
					{"title": "Severity", "value": alert.Severity, "short": true},
					{"title": "Value", "value": fmt.Sprintf("%.2f", alert.Value), "short": true},
					{"title": "Threshold", "value": fmt.Sprintf("%.2f", alert.Threshold), "short": true},
				},
				"ts": alert.StartsAt.Unix(),
			},
		},
	}

	am.sendWebhook(am.config.Webhooks.Slack.URL, payload)
}

func (am *AlertManager) sendWebhook(url string, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("Failed to marshal webhook payload: %v", err)
		return
	}

	resp, err := am.httpClient.Post(url, "application/json", bytes.NewBuffer(data))
	if err != nil {
		log.Printf("Failed to send webhook: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		log.Printf("Webhook returned error status: %d", resp.StatusCode)
	}
}

func (am *AlertManager) healthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":    "healthy",
		"timestamp": time.Now().Format(time.RFC3339),
	})
}

func (am *AlertManager) alertsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	am.mu.RLock()
	alerts := make([]*Alert, 0, len(am.activeAlerts))
	for _, alert := range am.activeAlerts {
		alerts = append(alerts, alert)
	}
	am.mu.RUnlock()

	json.NewEncoder(w).Encode(map[string]interface{}{
		"alerts": alerts,
		"count":  len(alerts),
	})
}

func (am *AlertManager) statusHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	am.mu.RLock()
	alertCount := len(am.activeAlerts)
	am.mu.RUnlock()

	json.NewEncoder(w).Encode(map[string]interface{}{
		"active_alerts": alertCount,
		"rules_count":   len(am.config.Rules),
		"webhooks": map[string]bool{
			"discord": am.config.Webhooks.Discord.Enabled,
			"slack":   am.config.Webhooks.Slack.Enabled,
		},
	})
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}
