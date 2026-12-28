package metrics

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTheLinesOfAChart(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		query := r.Form
		asked = append(asked, query.Get("query"))
		if r.URL.Path != "/api/v1/query_range" || query.Get("step") != "360" || query.Get("end") != "1700000640" || query.Get("start") != "1699914240" {
			t.Errorf("%s %v", r.URL, query)
		}
		if strings.HasPrefix(query.Get("query"), "sum") {
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[
				{"metric":{"allocation":"web-1"},"values":[[1700000000,"2.005"],[1700000360,"NaN"],[1700000720,"+Inf"]]},
				{"metric":{"allocation":"web-0"},"values":[[1700000000,"1"]]}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"metric":{},"values":[[1700000000,"4"]]}]}}`))
	}))
	defer server.Close()
	client := &Client{URL: server.URL + "/", Label: "host", Now: func() time.Time { return time.Unix(1700000700, 0) }}
	chart, err := client.Goal(t.Context(), "north", "web", "24h")
	if err != nil {
		t.Fatal(err)
	}
	lines := chart.Lines
	if len(lines) != 3 || lines[0].Name != "web-0" || lines[1].Name != "web-1" || len(lines[1].Points) != 1 || lines[2].Name != "limit" || !lines[2].Limit || lines[0].Limit {
		t.Errorf("%+v", lines)
	}
	if want := `sum by (allocation) (a4s_allocation_memory_bytes{host="north",allocation=~"web-[0-9]+([.].*)?"})`; asked[0] != want {
		t.Errorf("asked %s", asked[0])
	}
	for _, one := range ServerCharts {
		if chart, err = client.Server(t.Context(), "north", one.Name, "24h"); err != nil || len(chart.Lines) == 0 || chart.Unit == "" {
			t.Errorf("%s: %+v %v", one.Name, chart, err)
		}
	}
	if _, err = client.Server(t.Context(), "north", "none", "24h"); err == nil {
		t.Error("a chart that there is not")
	}
	chart, err = client.Query(t.Context(), "sum(x)", "24h")
	if err != nil || chart.Lines[0].Name != `{allocation="web-1"}` || chart.Lines[1].Name != `{allocation="web-0"}` {
		t.Errorf("the highest comes first: %+v %v", chart, err)
	}
}

func TestOnlyTheLargest(t *testing.T) {
	var chart Chart
	for i := range 30 {
		chart.Lines = append(chart.Lines, Line{Points: [][2]float64{{0, 100}, {1, float64(i)}}})
	}
	chart.largest(3)
	if len(chart.Lines) != 3 || chart.More != 27 || chart.Lines[0].Points[1][1] != 29 {
		t.Errorf("%+v", chart)
	}
}

func TestWords(t *testing.T) {
	for want, labels := range map[string]map[string]string{
		`up{host="a", job="b\"c"}`: {"__name__": "up", "job": `b"c`, "host": "a"}, "up": {"__name__": "up"}, "value": {},
	} {
		if got := labelsOf(labels); got != want {
			t.Errorf("%s, not %s", got, want)
		}
	}
	for value, want := range map[float64]float64{0: 0, 12345.67: 12346, 0.00012344: 0.0001234, 3.14159: 3.142, -2.71828: -2.718} {
		if got := round(value); got != want {
			t.Errorf("%v: %v", value, got)
		}
	}
}

func TestMeasurementsThatAreNotThere(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter){
		"an error": func(w http.ResponseWriter) {
			http.Error(w, `{"status":"error","error":"too many"}`, http.StatusBadRequest)
		},
		"another page": func(w http.ResponseWriter) { _, _ = w.Write([]byte("<html>")) },
		"half of it":   func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"status":"success","data":{"result":[`)) },
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answer(w) }))
		_, err := (&Client{URL: server.URL, Label: "host"}).Server(t.Context(), "north", "load", "1h")
		var wrong *WrongQuery
		if err == nil || errors.As(err, &wrong) != (name == "an error") {
			t.Errorf("%s: %v", name, err)
		}
		server.Close()
	}
	if _, err := (&Client{URL: "http://192.0.2.1", Label: "host"}).Server(t.Context(), "north", "load", "3y"); err == nil {
		t.Error("a range that there is not")
	}
}

func TestAServerWithManyApps(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var series []string
		for i := range 3 * maxApps {
			series = append(series, fmt.Sprintf(`{"metric":{"allocation":"app-%d"},"values":[[1700000000,"%d"]]}`, i, i))
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"result":[%s]}}`, strings.Join(series, ","))
	}))
	defer server.Close()
	chart, err := (&Client{URL: server.URL, Label: "host"}).Server(t.Context(), "north", "apps", "1h")
	if err != nil || len(chart.Lines) != maxApps || chart.Lines[0].Name != fmt.Sprintf("app-%d", 3*maxApps-1) {
		t.Errorf("%d lines, %v", len(chart.Lines), err)
	}
}
