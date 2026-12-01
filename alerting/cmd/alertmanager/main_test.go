package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// summarizerDownRule is the watchdog rule as it is written in config.yaml; %s
// is how long the condition must hold before the alert fires.
const summarizerDownRule = `rules:
  - name: "summarizer_down"
    query: "up{job=\"llama-granite\"} < 1"
    threshold: 1
    operator: "lt"
    duration: "%s"
    severity: "critical"
    description: "Summarizer is not answering"
`

var outageStart = time.Date(2026, 11, 29, 2, 42, 0, 0, time.UTC)

// fakePrometheus answers /api/v1/query the way Prometheus does: a vector with
// one series per configured sample, or an HTTP error while it is unavailable.
type fakePrometheus struct {
	*httptest.Server
	mu      sync.Mutex
	samples []string
	status  int
	queries []string
}

func newFakePrometheus(t *testing.T) *fakePrometheus {
	t.Helper()
	p := &fakePrometheus{status: http.StatusOK}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.queries = append(p.queries, r.URL.Query().Get("query"))
		if p.status != http.StatusOK {
			http.Error(w, "Service Unavailable", p.status)
			return
		}
		result := make([]map[string]interface{}, 0, len(p.samples))
		for _, sample := range p.samples {
			result = append(result, map[string]interface{}{
				"metric": map[string]string{"job": "llama-granite"},
				"value":  []interface{}{1764384150.0, sample},
			})
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "success",
			"data":   map[string]interface{}{"resultType": "vector", "result": result},
		})
	}))
	t.Cleanup(p.Close)
	return p
}

// returns makes later queries answer with these sample values. No samples is
// the empty result a filtering query (`... < 1`) gives while all is well.
func (p *fakePrometheus) returns(samples ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.samples, p.status = samples, http.StatusOK
}

func (p *fakePrometheus) failsWith(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status = status
}

func (p *fakePrometheus) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.queries...)
}

// fakeDiscord records every webhook message as "<alert name> <status>".
type fakeDiscord struct {
	*httptest.Server
	mu       sync.Mutex
	messages []string
}

func newFakeDiscord(t *testing.T) *fakeDiscord {
	t.Helper()
	d := &fakeDiscord{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Embeds []struct {
				Title  string `json:"title"`
				Fields []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"fields"`
			} `json:"embeds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Embeds) != 1 {
			http.Error(w, "unexpected payload", http.StatusBadRequest)
			return
		}
		status := ""
		for _, field := range payload.Embeds[0].Fields {
			if field.Name == "Status" {
				status = field.Value
			}
		}
		d.mu.Lock()
		d.messages = append(d.messages, strings.TrimPrefix(payload.Embeds[0].Title, "Alert: ")+" "+status)
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(d.Close)
	return d
}

func (d *fakeDiscord) expect(t *testing.T, want ...string) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if fmt.Sprint(d.messages) != fmt.Sprint(want) {
		t.Fatalf("webhook messages:\n got %q\nwant %q", d.messages, want)
	}
}

// newWatchdog wires the service to a fake Prometheus and a fake Discord and
// returns its single rule, which must hold for duration before it fires.
func newWatchdog(t *testing.T, duration string) (*AlertManager, AlertRule, *fakePrometheus, *fakeDiscord) {
	t.Helper()
	config, err := parseConfig([]byte(fmt.Sprintf(summarizerDownRule, duration)))
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	prometheus, discord := newFakePrometheus(t), newFakeDiscord(t)
	config.Prometheus.URL = prometheus.URL
	config.Webhooks.Discord.URL = discord.URL
	config.Webhooks.Discord.Enabled = true
	am := newAlertManager(*config)
	return am, am.config.Rules[0], prometheus, discord
}

func firingAlerts(t *testing.T, am *AlertManager) int {
	t.Helper()
	recorder := httptest.NewRecorder()
	am.alertsHandler(recorder, httptest.NewRequest(http.MethodGet, "/alerts", nil))
	var body struct {
		Count int `json:"count"`
	}
	if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
		t.Fatalf("decode /alerts: %v", err)
	}
	return body.Count
}

func TestRuleQueryWithPromQLOperatorsReachesPrometheusAndFires(t *testing.T) {
	// Every shipped rule contains spaces, braces and comparison operators. Sent
	// unencoded they make the request line invalid and Prometheus answers 400,
	// which is how the service stayed silent through a 66-hour outage.
	am, rule, prometheus, discord := newWatchdog(t, "0s")
	prometheus.returns("0")

	am.evaluateRule(rule, outageStart)

	if got, want := prometheus.received(), []string{`up{job="llama-granite"} < 1`}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("queries received by Prometheus:\n got %q\nwant %q", got, want)
	}
	discord.expect(t, "summarizer_down firing")
}

func TestAlertResolvesWhenTheConditionClearsAndFiresAgainOnTheNextOutage(t *testing.T) {
	am, rule, prometheus, discord := newWatchdog(t, "0s")

	prometheus.returns("0")
	am.evaluateRule(rule, outageStart)
	prometheus.returns()
	am.evaluateRule(rule, outageStart.Add(10*time.Minute))
	prometheus.returns("0")
	am.evaluateRule(rule, outageStart.Add(24*time.Hour))

	discord.expect(t, "summarizer_down firing", "summarizer_down resolved", "summarizer_down firing")
}

func TestAlertFiresOnlyAfterTheConditionHasHeldForTheRuleDuration(t *testing.T) {
	am, rule, prometheus, discord := newWatchdog(t, "5m")
	prometheus.returns("0")

	am.evaluateRule(rule, outageStart)
	am.evaluateRule(rule, outageStart.Add(4*time.Minute+30*time.Second))
	discord.expect(t)

	am.evaluateRule(rule, outageStart.Add(5*time.Minute))
	discord.expect(t, "summarizer_down firing")
}

func TestARecoveryBeforeTheDurationElapsesRestartsTheClock(t *testing.T) {
	// A summarizer restart takes it away for a few seconds. That must neither
	// alert nor count towards a later, unrelated outage.
	am, rule, prometheus, discord := newWatchdog(t, "5m")

	prometheus.returns("0")
	am.evaluateRule(rule, outageStart)
	prometheus.returns()
	am.evaluateRule(rule, outageStart.Add(2*time.Minute))
	prometheus.returns("0")
	am.evaluateRule(rule, outageStart.Add(3*time.Minute))
	am.evaluateRule(rule, outageStart.Add(7*time.Minute))
	discord.expect(t)

	am.evaluateRule(rule, outageStart.Add(8*time.Minute))
	discord.expect(t, "summarizer_down firing")
}

func TestAPrometheusErrorDoesNotResolveAFiringAlert(t *testing.T) {
	// Not being able to ask is not the same as the answer being "healthy".
	am, rule, prometheus, discord := newWatchdog(t, "0s")
	prometheus.returns("0")
	am.evaluateRule(rule, outageStart)

	prometheus.failsWith(http.StatusServiceUnavailable)
	am.evaluateRule(rule, outageStart.Add(time.Minute))

	discord.expect(t, "summarizer_down firing")
	if got := firingAlerts(t, am); got != 1 {
		t.Fatalf("alerts still firing while Prometheus is unavailable: got %d, want 1", got)
	}

	prometheus.returns()
	am.evaluateRule(rule, outageStart.Add(2*time.Minute))
	discord.expect(t, "summarizer_down firing", "summarizer_down resolved")
}

func TestConfigWithAnUnparseableDurationIsRejected(t *testing.T) {
	// A typo must stop startup rather than quietly turn into "fire immediately".
	if _, err := parseConfig([]byte(fmt.Sprintf(summarizerDownRule, "5 minutes"))); err == nil {
		t.Fatal(`duration "5 minutes" was accepted`)
	}
}
