// Package alerts knows which alerts fire. It asks vmalert, or Prometheus, which answers the same.
package alerts

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Rule is one alert and how it is now.
type Rule struct {
	Name  string
	Group string
	// State is firing, pending or inactive.
	State    string
	Severity string
	Query    string
	// For is how long the query has to hold before it fires.
	For         time.Duration
	Summary     string
	Description string
	// Problem says why the query cannot be answered. Such an alert cannot fire.
	Problem string
	Checked time.Time
	Alerts  []Alert
}

// Alert is one thing that a rule is about, such as one server.
type Alert struct {
	State       string
	Labels      map[string]string
	Summary     string
	Description string
	Value       string
	Since       time.Time
}

// State is all rules, and why they are not known if they are not.
type State struct {
	Rules   []Rule
	SeenAt  time.Time
	Problem string
}

// Watch asks every few seconds, once for everybody who looks.
type Watch struct {
	// URL is where vmalert is, without /api/v1.
	URL    string
	Every  time.Duration
	HTTP   *http.Client
	Logger *slog.Logger

	mu    sync.Mutex
	state State
}

// Run asks until the context ends.
func (w *Watch) Run(ctx context.Context) {
	ticker := time.NewTicker(cmp.Or(w.Every, 10*time.Second))
	defer ticker.Stop()
	for {
		w.ask(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// State returns what is known.
func (w *Watch) State() State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state
}

func (w *Watch) ask(ctx context.Context) {
	asking, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rules, err := w.rules(asking)
	if ctx.Err() != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		if w.state.Problem == "" && w.Logger != nil {
			w.Logger.Warn("the alerts are not known", "error", err)
		}
		w.state.Problem = err.Error()
		return
	}
	w.state = State{Rules: rules, SeenAt: time.Now()}
}

// maxAnswer bounds what a broken server can make this process hold.
const maxAnswer = 16 << 20

func (w *Watch) rules(ctx context.Context) ([]Rule, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(w.URL, "/")+"/api/v1/rules", nil)
	if err != nil {
		return nil, err
	}
	client := w.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("ask for the alerts: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server of the alerts answered %d", response.StatusCode)
	}
	var answer struct {
		Data struct {
			Groups []struct {
				Name  string
				Rules []struct {
					Type, Name, State, Query, LastError string
					Duration                            float64
					LastEvaluation                      time.Time
					Labels, Annotations                 map[string]string
					Alerts                              []struct {
						State               string
						Labels, Annotations map[string]string
						Value               string
						ActiveAt            time.Time
					}
				}
			}
		}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxAnswer)).Decode(&answer); err != nil {
		return nil, fmt.Errorf("read the alerts: %w", err)
	}
	rules := []Rule{}
	for _, group := range answer.Data.Groups {
		for _, found := range group.Rules {
			if found.Type != "alerting" {
				continue
			}
			rule := Rule{
				Name: found.Name, Group: group.Name, State: found.State, Severity: found.Labels["severity"], Query: found.Query,
				For: time.Duration(found.Duration * float64(time.Second)), Problem: found.LastError, Checked: found.LastEvaluation,
				Summary: found.Annotations["summary"], Description: found.Annotations["description"],
			}
			for _, alert := range found.Alerts {
				if alert.State == "inactive" {
					continue
				}
				rule.Alerts = append(rule.Alerts, Alert{
					State: alert.State, Labels: alert.Labels, Value: alert.Value, Since: alert.ActiveAt,
					Summary: alert.Annotations["summary"], Description: alert.Annotations["description"],
				})
			}
			slices.SortFunc(rule.Alerts, func(a, b Alert) int { return a.Since.Compare(b.Since) })
			rules = append(rules, rule)
		}
	}
	return rules, nil
}
