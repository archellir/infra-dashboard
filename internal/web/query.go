package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/archellir/infra-dashboard/internal/fleet"
	"github.com/archellir/infra-dashboard/internal/metrics"
)

// queryPage is for a question that no other page answers.
type queryPage struct {
	Text, Range string
	Ranges      []choice
	Chart       string
	Lines       []queryLine
	More        int
	Problem     string
	Examples    []link
}

type queryLine struct {
	Name, Value string
}

const maxQuery = 4000

// examples are a beginning, with what every a4s server has.
var examples = []struct{ text, query string }{
	{"memory of each app", `sum by (host, allocation) (a4s_allocation_memory_bytes)`},
	{"apps that are not as wanted", `a4s_goal_met == 0`},
	{"hours since the last good run of each job", `(time() - a4s_job_success_timestamp_seconds) / 3600`},
	{"free disk in percent", `100 * node_filesystem_avail_bytes / node_filesystem_size_bytes`},
}

func (s *site) query(r *http.Request) (document, <-chan struct{}, error) {
	form := r.URL.Query()
	page := queryPage{Text: strings.TrimSpace(form.Get("q")), Range: form.Get("range")}
	if !slices.Contains(metrics.Ranges, page.Range) {
		page.Range = "24h"
	}
	for _, back := range metrics.Ranges {
		page.Ranges = append(page.Ranges, choice{Value: back, Text: back, On: back == page.Range})
	}
	for _, example := range examples {
		page.Examples = append(page.Examples, link{Text: example.text, URL: queryURL(example.query, "24h")})
	}
	doc := document{Name: "query", Title: "query"}
	if page.Text != "" {
		chart, err := s.askQuery(r.Context(), page.Text, page.Range)
		var wrong *metrics.WrongQuery
		switch {
		case errors.As(err, &wrong):
			page.Problem, doc.Code = err.Error(), http.StatusBadRequest
		case err != nil:
			page.Problem = "the measurements are not there right now"
			s.Logger.Warn("no measurements", "error", err)
		default:
			page.Chart = "/charts/query?" + url.Values{"q": {page.Text}, "range": {page.Range}}.Encode()
			page.More = chart.More
			for _, line := range chart.Lines {
				one := queryLine{Name: line.Name, Value: "–"}
				if n := len(line.Points); n > 0 {
					one.Value = number(line.Points[n-1][1])
				}
				page.Lines = append(page.Lines, one)
			}
		}
	}
	doc.Page = page
	_, changed := s.Fleet.States()
	return doc, changed, nil
}

// number writes a value so that somebody can read it: 387 006 464 and not 3.87006464e+08.
func number(value float64) string {
	text := strconv.FormatFloat(value, 'f', -1, 64)
	whole, rest, _ := strings.Cut(text, ".")
	sign := ""
	if strings.HasPrefix(whole, "-") {
		sign, whole = "-", whole[1:]
	}
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "\u202f" + whole[i:]
	}
	if rest != "" {
		whole += "." + rest
	}
	return sign + whole
}

func (s *site) askQuery(ctx context.Context, text, back string) (metrics.Chart, error) {
	if len(text) > maxQuery {
		return metrics.Chart{}, &metrics.WrongQuery{Reason: "it is too long"}
	}
	return s.drawn.Get(ctx, "query "+back+" "+text, func(ctx context.Context) (metrics.Chart, error) { return s.Charts.Query(ctx, text, back) })
}

func (s *site) queryChart(r *http.Request, back string) (string, func(context.Context) (metrics.Chart, error), error) {
	text := strings.TrimSpace(r.URL.Query().Get("q"))
	return text, func(ctx context.Context) (metrics.Chart, error) { return s.askQuery(ctx, text, back) }, nil
}

// serverPage is one server.
type serverPage struct {
	Card       serverCard
	Trouble    []trouble
	Apps, Jobs []row
	Several    bool // for the lists, which say the server where there are several
	Charts     []link
	LogURL     string
}

func (s *site) server(r *http.Request) (document, <-chan struct{}, error) {
	name := r.PathValue("server")
	states, changed := s.Fleet.States()
	i := slices.IndexFunc(states, func(state fleet.ServerState) bool { return state.Name == name })
	if i < 0 {
		return document{}, changed, errNotFound
	}
	all := viewOverview(states[i:i+1], s.alertState())
	page := serverPage{Card: all.Servers[0], Apps: all.Apps, Jobs: all.Jobs}
	for _, one := range all.Trouble {
		if one.Server == name {
			page.Trouble = append(page.Trouble, one)
			page.Card.Class = worse(page.Card.Class, one.Class)
		}
	}
	if s.Charts != nil {
		for _, chart := range metrics.ServerCharts {
			page.Charts = append(page.Charts, link{Text: chart.Title, URL: "/charts/servers/" + url.PathEscape(name) + "/" + chart.Name})
		}
	}
	if s.Logs != nil {
		page.LogURL = "/logs?" + url.Values{"server": {name}, "range": {"1h"}}.Encode()
	}
	return document{Name: "server", Title: name, Live: "/live/servers/" + url.PathEscape(name), Page: page}, changed, nil
}
