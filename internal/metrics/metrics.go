// Package metrics asks a server that speaks the query language of Prometheus, such as
// Prometheus itself or VictoriaMetrics, for the lines of the charts.
package metrics

import (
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
	Title string `json:"title"`
	// Unit is percent or bytes.
	Unit  string `json:"unit"`
	Lines []Line `json:"lines"`
}

// Line is one line. A point is a time in seconds and a value.
type Line struct {
	Name   string       `json:"name"`
	Limit  bool         `json:"limit,omitempty"`
	Points [][2]float64 `json:"points"`
}

// Ranges are how far back a chart can go.
var Ranges = []string{"1h", "6h", "24h", "7d"}

var lengths = map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}

// points is how many a line has at most.
const points = 240

type query struct{ name, text string }

// Server returns how busy a machine is, as node exporter measures it.
func (c *Client) Server(ctx context.Context, server, back string) ([]Chart, error) {
	at := c.Label + "=" + strconv.Quote(server)
	lines, err := c.lines(ctx, back, []query{
		{"processor", `100 * (1 - avg(rate(node_cpu_seconds_total{mode="idle",` + at + `}[5m])))`},
		{"memory", `100 * (1 - max(node_memory_MemAvailable_bytes{` + at + `}) / max(node_memory_MemTotal_bytes{` + at + `}))`},
		{"disk", `100 * max(1 - node_filesystem_avail_bytes{fstype=~"ext4|xfs|btrfs|zfs",` + at + `} / node_filesystem_size_bytes)`},
	})
	return []Chart{{Title: "Load", Unit: "percent", Lines: lines}}, err
}

// Goal returns the memory of the replicas of a goal, as a4s measures it, and the limit.
func (c *Client) Goal(ctx context.Context, server, goal, back string) ([]Chart, error) {
	// A replica is GOAL-0, and one of several containers GOAL-0.NAME.
	of := c.Label + "=" + strconv.Quote(server) + `,allocation=~` + strconv.Quote(goal+`-[0-9]+([.].*)?`)
	lines, err := c.lines(ctx, back, []query{
		{"", `sum by (allocation) (a4s_allocation_memory_bytes{` + of + `})`},
		{"limit", `max(a4s_allocation_memory_limit_bytes{` + of + `})`},
	})
	for i, line := range lines {
		lines[i].Limit = line.Name == "limit"
	}
	return []Chart{{Title: "Memory", Unit: "bytes", Lines: lines}}, err
}

func (c *Client) lines(ctx context.Context, back string, queries []query) ([]Line, error) {
	length, known := lengths[back]
	if !known {
		return nil, fmt.Errorf("a chart goes back %s", strings.Join(Ranges, ", "))
	}
	lines := []Line{}
	for _, query := range queries {
		found, err := c.ask(ctx, query.text, length)
		if err != nil {
			return nil, err
		}
		for _, name := range slices.Sorted(maps.Keys(found)) {
			lines = append(lines, Line{Name: query.name + name, Points: found[name]})
		}
	}
	return lines, nil
}

// maxAnswer bounds what a broken server can make this process hold.
const maxAnswer = 8 << 20

// ask returns the series of one query by the value of its label, which is empty for one
// without labels.
func (c *Client) ask(ctx context.Context, text string, length time.Duration) (map[string][][2]float64, error) {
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
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.URL, "/")+"/api/v1/query_range?"+form.Encode(), nil)
	if err != nil {
		return nil, err
	}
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
	if response.StatusCode != http.StatusOK || answer.Status != "success" {
		return nil, fmt.Errorf("the server of the measurements answered %d %s", response.StatusCode, answer.Error)
	}
	if err != nil {
		return nil, fmt.Errorf("read the measurements: %w", err)
	}
	found := make(map[string][][2]float64, len(answer.Data.Result))
	for _, series := range answer.Data.Result {
		var name string
		for _, value := range series.Metric {
			name = value
		}
		line := make([][2]float64, 0, len(series.Values))
		for _, point := range series.Values {
			at, isNumber := point[0].(float64)
			text, isText := point[1].(string)
			value, err := strconv.ParseFloat(text, 64)
			if !isNumber || !isText || err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				continue
			}
			line = append(line, [2]float64{at, math.Round(value*100) / 100})
		}
		found[name] = line
	}
	return found, nil
}
