package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/archellir/infra-dashboard/internal/fleet"
	"github.com/archellir/infra-dashboard/internal/logs"
	"github.com/archellir/infra-dashboard/internal/metrics"
)

// logsPage is all that the page with the logs shows.
type logsPage struct {
	From, Server, Words, Range string
	Trouble, Noise             bool
	Sources                    []choice
	Servers, Ranges            []choice
	Lines                      []logLine
	// Problem says why there are none, and Wrong that the search cannot be read.
	Problem string
	Chart   string
	// Older leads to what was before, and Newest back to now. Before is where the lines end.
	Older, Newest string
	Before        time.Time
	Title         string
}

type choice struct {
	Value, Text string
	On          bool
}

type logLine struct {
	logs.Line
	URL string // of the page of the app
	// Short is the beginning of a very long line.
	Short string
}

const (
	pageLines = 200
	// longLine is how much of a line is shown before somebody asks for all of it.
	longLine = 400
)

// logRequest reads what a request asks for. Everything has a value that can be asked for.
func (s *site) logRequest(r *http.Request) (logs.Query, logsPage) {
	form := r.URL.Query()
	page := logsPage{
		From: form.Get("from"), Server: form.Get("server"), Words: strings.TrimSpace(form.Get("words")),
		Range: form.Get("range"), Trouble: form.Get("trouble") != "", Noise: form.Get("noise") != "",
	}
	if !slices.Contains(metrics.Ranges, page.Range) {
		page.Range = metrics.Ranges[0]
	}
	if len(page.Words) > 1000 {
		page.Words = page.Words[:1000]
	}
	query := logs.Query{Words: page.Words, Trouble: page.Trouble, Noise: page.Noise, Back: metrics.Length(page.Range), Limit: pageLines}
	states, _ := s.Fleet.States()
	apps := map[string]bool{}
	page.Servers = []choice{{Text: "all servers"}}
	for _, state := range states {
		page.Servers = append(page.Servers, choice{Value: state.Name, Text: state.Name, On: state.Name == page.Server})
		if state.Name == page.Server {
			query.Server = page.Server
		}
		for _, goal := range state.Overview.Goals {
			apps[goal.ID] = true
		}
	}
	if query.Server == "" {
		page.Server = ""
	}
	page.Sources = []choice{{Text: "everything"}, {Value: logs.Requests, Text: "requests"}, {Value: logs.System, Text: "system"}, {Value: logs.Logins, Text: "logins"}}
	names := make([]string, 0, len(apps))
	for name := range apps {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		page.Sources = append(page.Sources, choice{Value: "app:" + name, Text: name})
	}
	page.Title = "everything"
	for i, source := range page.Sources {
		if source.Value != page.From {
			continue
		}
		page.Sources[i].On, page.Title = true, source.Text
		if app, is := strings.CutPrefix(source.Value, "app:"); is {
			query.App = app
		} else {
			query.From = source.Value
		}
	}
	if query.App == "" && query.From == "" {
		page.From = ""
	}
	for _, back := range metrics.Ranges {
		page.Ranges = append(page.Ranges, choice{Value: back, Text: back, On: back == page.Range})
	}
	if before, err := time.Parse(time.RFC3339Nano, form.Get("before")); err == nil {
		query.Before, page.Before = before, before
	}
	return query, page
}

// address is the page that asks for the same, and before some time if there is one.
func (p logsPage) address(path string, before time.Time) string {
	form := url.Values{"range": {p.Range}}
	for name, value := range map[string]string{"from": p.From, "server": p.Server, "words": p.Words} {
		if value != "" {
			form.Set(name, value)
		}
	}
	for name, on := range map[string]bool{"trouble": p.Trouble, "noise": p.Noise} {
		if on {
			form.Set(name, "1")
		}
	}
	if !before.IsZero() {
		form.Set("before", before.UTC().Format(time.RFC3339Nano))
	}
	return path + "?" + form.Encode()
}

func (s *site) logs(r *http.Request) (document, <-chan struct{}, error) {
	query, page := s.logRequest(r)
	lines, err := s.lines.Get(r.Context(), page.address("", page.Before), func(ctx context.Context) ([]logs.Line, error) { return s.Logs.Lines(ctx, query) })
	doc := document{Name: "logs", Title: "logs of " + page.Title}
	var wrong *logs.WrongQuery
	switch {
	case errors.As(err, &wrong):
		page.Problem, doc.Code = err.Error(), http.StatusBadRequest
	case err != nil:
		page.Problem = "the logs are not there right now"
		s.Logger.Warn("no logs", "error", err)
	}
	page.Lines = s.viewLines(lines)
	page.Chart = page.address("/charts/logs", page.Before)
	if len(lines) == pageLines {
		page.Older = page.address("/logs", lines[len(lines)-1].At)
	}
	if page.Before.IsZero() {
		// Only the newest ones change.
		doc.Live = page.address("/live/logs", time.Time{})
	} else {
		page.Newest = page.address("/logs", time.Time{})
	}
	doc.Page = page
	_, changed := s.Fleet.States()
	return doc, changed, nil
}

func (s *site) viewLines(lines []logs.Line) []logLine {
	states, _ := s.Fleet.States()
	views := make([]logLine, 0, len(lines))
	for _, line := range lines {
		view := logLine{Line: line}
		for _, state := range states {
			if _, there := state.Goal(line.App); there && state.Name == line.Server {
				view.URL = goalURL(state.Name, line.App)
			}
		}
		if letters := []rune(line.Text); len(letters) > longLine {
			view.Short = string(letters[:longLine])
		}
		views = append(views, view)
	}
	return views
}

func logURL(server, goal string) string {
	return logsPage{From: "app:" + goal, Server: server, Range: "24h"}.address("/logs", time.Time{})
}

// goalLog is the end of the log of a goal.
func (s *site) goalLog(ctx context.Context, server, goal string) ([]logLine, string) {
	lines, err := s.lines.Get(ctx, "goal "+server+"/"+goal, func(ctx context.Context) ([]logs.Line, error) {
		return s.Logs.Lines(ctx, logs.Query{Server: server, App: goal, Back: 7 * 24 * time.Hour, Limit: goalLines})
	})
	if err != nil {
		s.Logger.Warn("no logs", "goal", goal, "error", err)
		return nil, "the logs are not there right now"
	}
	return s.viewLines(lines), ""
}

const bars = 80

// countLines draws how many lines there were, and how many of them tell of trouble.
func (s *site) countLines(r *http.Request, _ string) (string, func(context.Context) (metrics.Chart, error), error) {
	query, page := s.logRequest(r)
	return page.address("", page.Before), func(ctx context.Context) (metrics.Chart, error) {
		if query.Trouble {
			return s.count(ctx, map[string]logs.Query{"trouble": query})
		}
		trouble := query
		trouble.Trouble = true
		return s.count(ctx, map[string]logs.Query{"lines": query, "trouble": trouble})
	}, nil
}

// countRequests draws how often the address of a goal was asked for, and how often that failed.
func (s *site) countRequests(r *http.Request, back string) (string, func(context.Context) (metrics.Chart, error), error) {
	server, id, err := s.known(r)
	if err != nil {
		return "", nil, err
	}
	states, _ := s.Fleet.States()
	i := slices.IndexFunc(states, func(state fleet.ServerState) bool { return state.Name == server })
	goal, _ := states[i].Goal(id)
	at, err := url.Parse(goal.Address)
	if err != nil || at.Host == "" || at.Scheme == "" {
		return "", nil, errNotFound
	}
	words := fmt.Sprintf("request.host:=%q", at.Host)
	if path := strings.TrimSuffix(at.Path, "/"); path != "" {
		words += fmt.Sprintf(" request.uri:=%q*", path)
	}
	all := logs.Query{Server: server, From: logs.Requests, Words: words, Back: metrics.Length(back)}
	failed := all
	failed.Words += " status:>=500"
	return "", func(ctx context.Context) (metrics.Chart, error) {
		return s.count(ctx, map[string]logs.Query{"requests": all, "failed": failed})
	}, nil
}

func (s *site) count(ctx context.Context, queries map[string]logs.Query) (metrics.Chart, error) {
	chart := metrics.Chart{Unit: "count", Bars: true, Lines: []metrics.Line{}}
	for _, name := range []string{"lines", "requests", "trouble", "failed"} {
		query, wanted := queries[name]
		if !wanted {
			continue
		}
		counts, err := s.Logs.Counts(ctx, query, bars)
		if err != nil {
			return chart, err
		}
		line := metrics.Line{Name: name, Bad: name == "trouble" || name == "failed", Points: make([][2]float64, 0, len(counts))}
		for _, count := range counts {
			line.Points = append(line.Points, [2]float64{float64(count.At.Unix()), float64(count.N)})
		}
		chart.Lines = append(chart.Lines, line)
	}
	return chart, nil
}

// source is what a line is from, in the words of the page.
func (l logLine) Source() string {
	if l.App != "" && l.Container != "" && l.Container != l.App {
		return l.App + "/" + l.Container
	}
	return cmp.Or(l.App, l.From)
}
