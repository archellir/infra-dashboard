// Package metrics asks a server that speaks the query language of Prometheus, such as
// Prometheus itself or VictoriaMetrics, for the lines of the charts.
package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Client asks for charts.
type Client struct {
	// URL is where the server is, without /api/v1.
	URL string
	// Label is the one that holds the name of a server, as it is called in the settings.
	Label string
	HTTP  *http.Client
	Now   func() time.Time
}

// Chart is a set of lines with one unit.
type Chart struct {
	// Unit is percent, bytes, speed (bytes in a second), count or number.
	Unit string `json:"unit"`
	// Bars says to draw bars, for what was counted.
	Bars  bool   `json:"bars,omitempty"`
	Lines []Line `json:"lines"`
	// More is how many lines are left out.
	More int `json:"more,omitempty"`
}

// Line is one line. A point is a time in seconds and a value.
type Line struct {
	Name string `json:"name"`
	// Limit is for a line that others should stay below, and Bad for one that should be 0.
	Limit  bool         `json:"limit,omitempty"`
	Bad    bool         `json:"bad,omitempty"`
	Points [][2]float64 `json:"points"`
}

// Ranges are how far back a chart can go.
var Ranges = []string{"1h", "6h", "24h", "7d"}

// Length is how long one of the ranges is, or 0.
func Length(back string) time.Duration {
	return map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}[back]
}

const (
	// points is how many a line has at most, and maxLines how many lines a chart has.
	points   = 240
	maxLines = 20
	maxApps  = 8
)

// WrongQuery says that a query cannot be read.
type WrongQuery struct{ Reason string }

func (e *WrongQuery) Error() string { return "this query cannot be answered: " + e.Reason }

// ServerCharts are the names of the charts of a machine, and what is above them.
var ServerCharts = []struct{ Name, Title string }{
	{"load", "Processor, memory and disk"}, {"apps", "Memory of the apps"}, {"waiting", "Programs that wait for a processor"},
	{"disk", "Disk, read and written"}, {"models", "Tokens of language models, since midnight UTC"},
}

type part struct {
	name  string // of the line, or empty for the value of its label
	query string
}

// Server returns one of the charts of a machine. Most of it is what node exporter measures.
func (c *Client) Server(ctx context.Context, server, name, back string) (Chart, error) {
	at := c.Label + "=" + strconv.Quote(server)
	chart, parts := Chart{}, []part(nil)
	switch name {
	case "load":
		chart.Unit, parts = "percent", []part{
			{"processor", `100 * (1 - avg(rate(node_cpu_seconds_total{mode="idle",` + at + `}[5m])))`},
			{"memory", `100 * (1 - max(node_memory_MemAvailable_bytes{` + at + `}) / max(node_memory_MemTotal_bytes{` + at + `}))`},
			{"disk", `100 * max(1 - node_filesystem_avail_bytes{fstype=~"ext4|xfs|btrfs|zfs",` + at + `} / node_filesystem_size_bytes)`},
		}
	case "apps":
		chart.Unit, parts = "bytes", []part{{"", `sum by (allocation) (a4s_allocation_memory_bytes{` + at + `})`}}
	case "waiting":
		chart.Unit, parts = "number", []part{
			{"load", `max(node_load5{` + at + `})`}, {"processors", `count(node_cpu_seconds_total{mode="idle",` + at + `})`},
		}
	case "disk":
		chart.Unit, parts = "speed", []part{
			{"read", `sum(rate(node_disk_read_bytes_total{` + at + `}[5m]))`}, {"written", `sum(rate(node_disk_written_bytes_total{` + at + `}[5m]))`},
		}
	case "models":
		chart.Unit, parts = "count", []part{{"", `sum by (workload) (a4s_model_tokens_today{` + at + `})`}}
	default:
		return chart, fmt.Errorf("there is no chart %q", name)
	}
	err := c.fill(ctx, &chart, back, parts)
	for i, line := range chart.Lines {
		chart.Lines[i].Limit = name == "waiting" && line.Name == "processors"
	}
	if name == "apps" {
		chart.largest(maxApps)
	}
	return chart, err
}

// Goal returns the memory of the replicas of a goal, as a4s measures it, and the limit.
func (c *Client) Goal(ctx context.Context, server, goal, back string) (Chart, error) {
	// A replica is GOAL-0, and one of several containers GOAL-0.NAME.
	of := c.Label + "=" + strconv.Quote(server) + `,allocation=~` + strconv.Quote(goal+`-[0-9]+([.].*)?`)
	chart := Chart{Unit: "bytes"}
	err := c.fill(ctx, &chart, back, []part{
		{"", `sum by (allocation) (a4s_allocation_memory_bytes{` + of + `})`}, {"limit", `max(a4s_allocation_memory_limit_bytes{` + of + `})`},
	})
	for i, line := range chart.Lines {
		chart.Lines[i].Limit = line.Name == "limit"
	}
	return chart, err
}

// Query returns the lines of a query that somebody wrote, with all of their labels as a name.
func (c *Client) Query(ctx context.Context, text, back string) (Chart, error) {
	chart := Chart{Unit: "number", Lines: []Line{}}
	found, err := c.ask(ctx, text, back)
	if err != nil {
		return chart, err
	}
	for _, series := range found {
		chart.Lines = append(chart.Lines, Line{Name: labelsOf(series.labels), Points: series.points})
	}
	chart.largest(maxLines)
	return chart, nil
}

// largest leaves the lines that are the highest now.
func (c *Chart) largest(n int) {
	slices.SortStableFunc(c.Lines, func(a, b Line) int { return cmp.Compare(last(b), last(a)) })
	if more := len(c.Lines) - n; more > 0 {
		c.Lines, c.More = c.Lines[:n], more
	}
}

func last(line Line) float64 {
	if len(line.Points) == 0 {
		return math.Inf(-1)
	}
	return line.Points[len(line.Points)-1][1]
}

// labelsOf writes the labels of a series as the query language does.
func labelsOf(of map[string]string) string {
	name := of["__name__"]
	var pairs []string
	for _, key := range slices.Sorted(maps.Keys(of)) {
		if key != "__name__" {
			pairs = append(pairs, key+"="+strconv.Quote(of[key]))
		}
	}
	if len(pairs) == 0 {
		return cmp.Or(name, "value")
	}
	return name + "{" + strings.Join(pairs, ", ") + "}"
}

func (c *Client) fill(ctx context.Context, chart *Chart, back string, parts []part) error {
	chart.Lines = []Line{}
	for _, part := range parts {
		found, err := c.ask(ctx, part.query, back)
		if err != nil {
			return err
		}
		var lines []Line
		for _, series := range found {
			name := part.name
			for _, value := range series.labels {
				name = cmp.Or(name, value)
			}
			lines = append(lines, Line{Name: name, Points: series.points})
		}
		slices.SortFunc(lines, func(a, b Line) int { return strings.Compare(a.Name, b.Name) })
		chart.Lines = append(chart.Lines, lines...)
	}
	return nil
}

type series struct {
	labels map[string]string
	points [][2]float64
}

// maxAnswer bounds what a broken server can make this process hold.
const maxAnswer = 8 << 20

func (c *Client) ask(ctx context.Context, text, back string) ([]series, error) {
	length := Length(back)
	if length == 0 {
		return nil, fmt.Errorf("a chart goes back %s", strings.Join(Ranges, ", "))
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	step := length / points
	// The same steps for everybody in the same step, so that a line does not tremble.
	end := now().Truncate(step)
	form := url.Values{
		"query": {text}, "start": {strconv.FormatInt(end.Add(-length).Unix(), 10)},
		"end": {strconv.FormatInt(end.Unix(), 10)}, "step": {strconv.Itoa(int(step.Seconds()))},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+"/api/v1/query_range", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("ask for measurements: %w", err)
	}
	defer response.Body.Close()
	var answer struct {
		Status, Error string
		Data          struct {
			Result []struct {
				Metric map[string]string
				Values [][2]any
			}
		}
	}
	err = json.NewDecoder(io.LimitReader(response.Body, maxAnswer)).Decode(&answer)
	if answer.Error != "" && (response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnprocessableEntity) {
		return nil, &WrongQuery{Reason: answer.Error}
	}
	if response.StatusCode != http.StatusOK || answer.Status != "success" {
		return nil, fmt.Errorf("the server of the measurements answered %d", response.StatusCode)
	}
	if err != nil {
		return nil, fmt.Errorf("read the measurements: %w", err)
	}
	found := make([]series, 0, len(answer.Data.Result))
	for _, one := range answer.Data.Result {
		line := make([][2]float64, 0, len(one.Values))
		for _, point := range one.Values {
			at, isNumber := point[0].(float64)
			text, isText := point[1].(string)
			value, err := strconv.ParseFloat(text, 64)
			if !isNumber || !isText || err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				continue
			}
			line = append(line, [2]float64{at, round(value)})
		}
		found = append(found, series{labels: one.Metric, points: line})
	}
	return found, nil
}

// round keeps four digits, which is more than a chart can show.
func round(value float64) float64 {
	if value == 0 || math.Abs(value) >= 1000 {
		return math.Round(value)
	}
	scale := math.Pow(10, 3-math.Floor(math.Log10(math.Abs(value))))
	return math.Round(value*scale) / scale
}
