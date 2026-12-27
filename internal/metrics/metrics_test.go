package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTheLinesOfAChart(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		asked = append(asked, query.Get("query"))
		if r.URL.Path != "/api/v1/query_range" || query.Get("step") != "360" || query.Get("end") != "1700000640" || query.Get("start") != "1699914240" {
			t.Errorf("%s", r.URL)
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
	charts, err := client.Goal(t.Context(), "north", "web", "24h")
	if err != nil {
		t.Fatal(err)
	}
	lines := charts[0].Lines
	if len(lines) != 3 || lines[0].Name != "web-0" || lines[1].Name != "web-1" || len(lines[1].Points) != 1 || lines[2].Name != "limit" || !lines[2].Limit || lines[0].Limit {
		t.Errorf("%+v", lines)
	}
	if want := `sum by (allocation) (a4s_allocation_memory_bytes{host="north",allocation=~"web-[0-9]+([.].*)?"})`; asked[0] != want {
		t.Errorf("asked %s", asked[0])
	}
	if charts, err = client.Server(t.Context(), "north", "24h"); err != nil || len(charts[0].Lines) != 3 || charts[0].Unit != "percent" {
		t.Errorf("%+v %v", charts, err)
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
		if _, err := (&Client{URL: server.URL, Label: "host"}).Server(t.Context(), "north", "1h"); err == nil {
			t.Errorf("%s: no error", name)
		}
		server.Close()
	}
	if _, err := (&Client{URL: "http://192.0.2.1", Label: "host"}).Server(t.Context(), "north", "3y"); err == nil {
		t.Error("a range that there is not")
	}
}
