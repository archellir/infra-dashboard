package web

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/archellir/infra-dashboard/internal/alerts"
)

// alertsPage is all that the page with the alerts shows.
type alertsPage struct {
	Class, Summary string
	Problem        string
	SeenAt         time.Time
	// Active are the ones that fire or are about to, and Broken those whose query fails.
	Active, Broken []alertRow
	Groups         []alertGroup
}

type alertGroup struct {
	Name  string
	Rules []alertRow
}

type alertRow struct {
	Class, State, Name, URL, Severity string
	Text                              string
	About                             string
	Since                             time.Time
}

// alertPage is one alert. Several rules can have the same name, such as a warning and one that
// is critical.
type alertPage struct {
	Name, Class, State string
	Rules              []alertRule
}

type alertRule struct {
	alerts.Rule
	Class, Wait string
	QueryURL    string
	Active      []alertView
}

type alertView struct {
	alerts.Alert
	Class  string
	Labels []label
	LogURL string
	Goal   link
}

type label struct{ Name, Value string }

func alertURL(name string) string { return "/alerts/" + url.PathEscape(name) }

func queryURL(text, back string) string {
	return "/query?" + url.Values{"q": {text}, "range": {back}}.Encode()
}

func (s *site) alertState() alerts.State {
	if s.Alerts == nil {
		return alerts.State{}
	}
	return s.Alerts.State()
}

func alertClass(state, severity string) string {
	switch {
	case state == "pending":
		return busy
	case state != "firing", severity == "none", severity == "info":
		return good
	case severity == "critical":
		return bad
	}
	return warn
}

// about says which one of many an alert is for.
func about(labels map[string]string) string {
	var parts []string
	for _, name := range []string{"host", "goal", "allocation", "name", "instance", "job"} {
		if value := labels[name]; value != "" && !slices.Contains(parts, value) && len(parts) < 2 {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " ")
}

func (s *site) alerts(*http.Request) (document, <-chan struct{}, error) {
	known := s.Alerts.State()
	page := alertsPage{Class: good, Problem: known.Problem, SeenAt: known.SeenAt}
	firing, waiting := 0, 0
	groups := map[string]int{}
	for _, rule := range known.Rules {
		row := alertRow{Class: good, State: cmp.Or(rule.State, "inactive"), Name: rule.Name, URL: alertURL(rule.Name), Severity: rule.Severity, Text: plainText(cmp.Or(rule.Summary, rule.Description))}
		if rule.Problem != "" {
			row.Class, row.State, row.Text = bad, "broken", rule.Problem
			page.Broken = append(page.Broken, row)
		}
		for _, alert := range rule.Alerts {
			one := alertRow{
				Class: alertClass(alert.State, rule.Severity), State: alert.State, Name: rule.Name, URL: alertURL(rule.Name), Severity: rule.Severity,
				Text: cmp.Or(alert.Summary, alert.Description), About: about(alert.Labels), Since: alert.Since,
			}
			if one.Class == good {
				continue // it always fires, or nobody is told
			}
			if alert.State == "firing" {
				firing++
			} else {
				waiting++
			}
			row.Class = worse(row.Class, one.Class)
			page.Class = worse(page.Class, one.Class)
			page.Active = append(page.Active, one)
		}
		i, there := groups[rule.Group]
		if !there {
			i = len(page.Groups)
			groups[rule.Group] = i
			page.Groups = append(page.Groups, alertGroup{Name: rule.Group})
		}
		page.Groups[i].Rules = append(page.Groups[i].Rules, row)
	}
	slices.SortStableFunc(page.Active, func(a, b alertRow) int { return slices.Index(order, b.Class) - slices.Index(order, a.Class) })
	switch {
	case known.Problem != "":
		page.Class, page.Summary = bad, "no answer"
	case known.SeenAt.IsZero():
		page.Class, page.Summary = busy, "asking"
	case len(page.Broken) > 0:
		page.Class, page.Summary = bad, plural(len(page.Broken), "alert")+" cannot fire"
	case firing > 0:
		page.Summary = plural(firing, "alert")
	case waiting > 0:
		page.Summary = fmt.Sprintf("no alerts · %d pending", waiting)
	default:
		page.Summary = "no alerts"
	}
	_, changed := s.Fleet.States()
	return document{Name: "alerts", Title: "alerts", Live: "/live/alerts", Page: page}, changed, nil
}

// plainText leaves out what the template of an alert would fill in.
func plainText(text string) string {
	for {
		before, rest, found := strings.Cut(text, "{{")
		if !found {
			return strings.Join(strings.Fields(text), " ")
		}
		_, after, closed := strings.Cut(rest, "}}")
		if !closed {
			return before
		}
		text = before + "…" + after
	}
}

func (s *site) alert(r *http.Request) (document, <-chan struct{}, error) {
	name := r.PathValue("name")
	page := alertPage{Name: name, Class: good, State: "quiet"}
	for _, rule := range s.Alerts.State().Rules {
		if rule.Name != name {
			continue
		}
		view := alertRule{Rule: rule, Class: good, Wait: "at once"}
		if rule.For > 0 {
			view.Wait = "after " + short(rule.For)
		}
		if s.Charts != nil {
			view.QueryURL = queryURL(rule.Query, "24h")
		}
		view.Summary, view.Description = plainText(rule.Summary), plainText(rule.Description)
		if rule.Problem != "" {
			view.Class, page.Class, page.State = bad, bad, "broken"
		}
		for _, alert := range rule.Alerts {
			one := alertView{Alert: alert, Class: alertClass(alert.State, rule.Severity)}
			for _, key := range slices.Sorted(maps.Keys(alert.Labels)) {
				if key != "alertname" && key != "alertgroup" && key != "severity" {
					one.Labels = append(one.Labels, label{key, alert.Labels[key]})
				}
			}
			if server, goal := alert.Labels["host"], alert.Labels["goal"]; goal != "" && s.Fleet.Known(server, goal) {
				one.Goal = link{Text: goal, URL: goalURL(server, goal)}
				if s.Logs != nil {
					one.LogURL = logURL(server, goal)
				}
			}
			view.Active = append(view.Active, one)
			view.Class = worse(view.Class, one.Class)
		}
		if view.Class != good || rule.State == "firing" {
			page.Class = worse(page.Class, view.Class)
			if page.State != "broken" && page.State != "firing" {
				page.State = rule.State
			}
		}
		page.Rules = append(page.Rules, view)
	}
	_, changed := s.Fleet.States()
	if len(page.Rules) == 0 {
		return document{}, changed, errNotFound
	}
	return document{Name: "alert", Title: name, Live: "/live" + alertURL(name), Page: page}, changed, nil
}

// short is a time without what is zero in it: 1h30m and not 1h30m0s.
func short(d time.Duration) string {
	text := d.String()
	if strings.HasSuffix(text, "m0s") {
		text = text[:len(text)-2]
	}
	if strings.HasSuffix(text, "h0m") {
		text = text[:len(text)-2]
	}
	return text
}
