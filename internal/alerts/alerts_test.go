package alerts

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const answer = `{"status":"success","data":{"groups":[{"name":"apps","rules":[
	{"type":"alerting","name":"Down","state":"firing","query":"up == 0","duration":600,"labels":{"severity":"critical"},"annotations":{"summary":"{{ $labels.host }} is down"},"lastError":"","lastEvaluation":"2026-05-04T12:00:00Z",
	 "alerts":[{"state":"firing","value":"0","labels":{"host":"south"},"annotations":{"summary":"south is down"},"activeAt":"2026-05-04T11:00:00Z"},
	           {"state":"pending","value":"0","labels":{"host":"north"},"annotations":{},"activeAt":"2026-05-04T10:00:00Z"},{"state":"inactive","labels":{}}]},
	{"type":"alerting","name":"Broken","state":"inactive","query":"x(","lastError":"cannot parse"},
	{"type":"recording","name":"a:b","query":"sum(a)"}]}]}}`

func TestWatch(t *testing.T) {
	var away atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if away.Load() || r.URL.Path != "/api/v1/rules" {
			http.Error(w, "away", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(answer))
	}))
	defer server.Close()
	watch := &Watch{URL: server.URL + "/"}
	watch.ask(t.Context())
	state := watch.State()
	if state.Problem != "" || len(state.Rules) != 2 || state.SeenAt.IsZero() {
		t.Fatalf("%+v", state)
	}
	down := state.Rules[0]
	if down.For != 10*time.Minute || down.Severity != "critical" || down.Group != "apps" || len(down.Alerts) != 2 || down.Alerts[0].Labels["host"] != "north" || down.Alerts[1].Summary != "south is down" {
		t.Errorf("%+v", down)
	}
	if state.Rules[1].Problem != "cannot parse" {
		t.Errorf("%+v", state.Rules[1])
	}
	// What was known stays, and says that it is old.
	away.Store(true)
	watch.ask(t.Context())
	if later := watch.State(); later.Problem == "" || len(later.Rules) != 2 || !later.SeenAt.Equal(state.SeenAt) {
		t.Errorf("%+v", later)
	}
	away.Store(false)
	watch.ask(t.Context())
	if watch.State().Problem != "" {
		t.Error("the problem stays")
	}
}
