package web

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"

	"github.com/archellir/infra-dashboard/internal/alerts"
	"github.com/archellir/infra-dashboard/internal/fleet"
	"github.com/archellir/infra-dashboard/internal/logs"
	"github.com/archellir/infra-dashboard/internal/metrics"
)

// control is a control plane that says what a test wants.
type control struct {
	mu    sync.Mutex
	goals []operatorapi.Goal
	err   error
	asked int
}

func (c *control) set(goals ...operatorapi.Goal) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.goals = goals
}

func (c *control) Overview(context.Context) (operatorapi.Overview, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return operatorapi.Overview{Version: "v1.0.0", At: time.Now(), Goals: c.goals}, c.err
}

func (c *control) Goal(_ context.Context, id string) (operatorapi.Detail, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	for _, goal := range c.goals {
		if goal.ID == id {
			return operatorapi.Detail{Goal: goal, Events: []operatorapi.Event{{Type: "goal.blocked", Message: "<b>done</b>", At: noon}}}, c.err
		}
	}
	return operatorapi.Detail{}, &operatorapi.StatusError{Code: http.StatusNotFound}
}

// fakes stands in for the servers of the measurements, the logs and the alerts.
type fakes struct {
	mu    sync.Mutex
	err   error
	lines []logs.Line
	asked []logs.Query
	state alerts.State
}

func (f *fakes) Server(context.Context, string, string, string) (metrics.Chart, error) {
	return metrics.Chart{Unit: "percent", Lines: []metrics.Line{}}, f.err
}

func (f *fakes) Goal(context.Context, string, string, string) (metrics.Chart, error) {
	return metrics.Chart{Unit: "bytes", Lines: []metrics.Line{}}, f.err
}

func (f *fakes) Query(_ context.Context, text, _ string) (metrics.Chart, error) {
	if text == "wrong(" {
		return metrics.Chart{}, &metrics.WrongQuery{Reason: "unexpected end"}
	}
	return metrics.Chart{Lines: []metrics.Line{{Name: text + `{a="<b>"}`, Points: [][2]float64{{1, 42}}}}, More: 3}, f.err
}

func (f *fakes) Lines(_ context.Context, q logs.Query) ([]logs.Line, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, q)
	if q.Words == "wrong(" {
		return nil, &logs.WrongQuery{Reason: "missing )"}
	}
	return f.lines, f.err
}

func (f *fakes) Counts(_ context.Context, q logs.Query, _ int) ([]logs.Count, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, q)
	return []logs.Count{{At: noon, N: 7}}, f.err
}

func (f *fakes) State() alerts.State { return f.state }

func serve(t *testing.T, control *control, all *fakes) (*httptest.Server, context.CancelFunc) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	servers := fleet.New([]fleet.Server{{Name: "north", Source: control}}, 10*time.Millisecond, discard)
	go servers.Run(ctx)
	config := Config{Title: "Test", Fleet: servers}
	if all != nil {
		config.Charts, config.Logs, config.Alerts = all, all, all
	}
	handler, err := New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(func() { stop(); server.Close() })
	for range 200 {
		if states, _ := servers.States(); !states[0].SeenAt.IsZero() || states[0].Problem != "" {
			return server, stop
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the server was not asked")
	return nil, nil
}

func get(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	response, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(body)
}

func TestEveryAnswerIsGuarded(t *testing.T) {
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, &fakes{})
	for path, code := range map[string]int{
		"/": 200, "/servers/north/web": 200, "/servers/north/none": 404, "/servers/none/web": 404, "/none": 404, "/healthz": 200, "/robots.txt": 200,
		"/static/app.css": 200, "/static/none.css": 404, "/static/licenses/htmx.txt": 404, "/static/..%2fpages/layout.html": 404,
		"/charts/servers/north/load?range=24h": 200, "/charts/memory/north/web?range=1h": 200, "/charts/servers/none/load?range=1h": 404, "/charts/servers/north/none?range=1h": 404,
		"/charts/memory/north/none?range=1h": 404, "/charts/servers/north/load?range=2y": 400, "/charts/logs?range=1h": 200, "/charts/requests/north/web?range=1h": 404,
		"/servers/north": 200, "/servers/none": 404, "/logs": 200, "/logs?words=wrong(": 400, "/alerts": 200, "/alerts/None": 404, "/query": 200, "/query?q=up": 200, "/query?q=wrong(": 400,
	} {
		response, _ := get(t, server.URL+path)
		if response.StatusCode != code {
			t.Errorf("%s: %d, not %d", path, response.StatusCode, code)
		}
		if response.Header.Get("Content-Security-Policy") != policy || response.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s is not guarded", path)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		request, _ := http.NewRequest(method, server.URL+"/", nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d", method, response.StatusCode)
		}
	}
}

func TestWhatAGoalSaysIsOnlyText(t *testing.T) {
	const evil = `"><script>alert(1)</script>`
	goal := operatorapi.Goal{
		ID: "web", State: operatorapi.StateNotMet, Objective: evil, Reason: evil, Address: "https://example.com/" + evil,
		Containers: []operatorapi.Container{{Name: evil, Image: evil}}, Volumes: []string{evil}, Nodes: []string{evil},
		Conditions: []operatorapi.Condition{{Name: evil, Reason: evil, Message: evil}}, Replicas: []operatorapi.Replica{{ID: evil, Phase: evil}},
		Job: &operatorapi.Job{Cron: evil, Problem: evil, Protects: []string{evil}},
	}
	server, _ := serve(t, &control{goals: []operatorapi.Goal{goal}}, nil)
	for _, path := range []string{"/", "/servers/north/web"} {
		if _, body := get(t, server.URL+path); strings.Contains(body, "<script>alert") || strings.Contains(body, "<b>done") {
			t.Errorf("%s runs what a goal says", path)
		}
	}
}

func TestThePagesNeedNothingInline(t *testing.T) {
	// The policy would block it, and nobody would see why something looks wrong.
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, &fakes{})
	for _, path := range []string{"/", "/servers/north/web", "/servers/north/none"} {
		_, body := get(t, server.URL+path)
		for _, part := range []string{" style=", " onclick=", "<style", "<script>", "http://", "https://"} {
			if strings.Contains(body, part) {
				t.Errorf("%s has %q", path, part)
			}
		}
	}
}

func TestAssetsStayUntilTheyChange(t *testing.T) {
	server, _ := serve(t, &control{}, nil)
	_, body := get(t, server.URL+"/")
	at := strings.Index(body, "/static/app.css?v=")
	if at < 0 {
		t.Fatal("no style sheet")
	}
	path, _, _ := strings.Cut(body[at:], `"`)
	if response, _ := get(t, server.URL+path); !strings.Contains(response.Header.Get("Cache-Control"), "immutable") {
		t.Error(response.Header)
	}
	if response, _ := get(t, server.URL+"/static/app.css?v=old"); strings.Contains(response.Header.Get("Cache-Control"), "immutable") {
		t.Error("another version is kept forever")
	}
	font := regexp.MustCompile(`/static/(plex-mono-400\.woff2\?v=[0-9a-f]+)`).FindStringSubmatch(body)
	if _, style := get(t, server.URL+path); font == nil || !strings.Contains(style, `url("`+font[1]+`")`) || strings.Contains(style, `.woff2")`) {
		t.Errorf("the style sheet names another font than the page: %v", font)
	}
	if script, code := get(t, server.URL+"/static/htmx.js"); script.StatusCode != http.StatusOK || !strings.Contains(code, `registerExtension("sse"`) || strings.Count(body, "htmx") != strings.Count(body, "htmx.js")+strings.Count(body, "htmx-config") {
		t.Error("htmx and its part for streams have to come in one file")
	}
	if strings.Contains(body, "echarts") {
		t.Error("the library for charts is named without measurements")
	}
}

// follow opens a stream and returns its messages.
func follow(t *testing.T, url string) (<-chan string, *http.Response) {
	t.Helper()
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	messages := make(chan string)
	go func() {
		defer close(messages)
		lines := bufio.NewScanner(response.Body)
		lines.Buffer(nil, 1<<20)
		var message strings.Builder
		for lines.Scan() {
			if lines.Text() != "" {
				message.WriteString(lines.Text() + "\n")
				continue
			}
			select {
			case messages <- message.String():
			case <-t.Context().Done():
				return
			}
			message.Reset()
		}
	}()
	return messages, response
}

func next(t *testing.T, messages <-chan string) (string, bool) {
	t.Helper()
	select {
	case message, open := <-messages:
		return message, open
	case <-time.After(3 * time.Second):
		t.Fatal("nothing came")
	}
	return "", false
}

func TestAPageIsKeptUpToDate(t *testing.T) {
	source := &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}
	server, stop := serve(t, source, nil)
	messages, response := follow(t, server.URL+"/live/")
	if response.Header.Get("Content-Type") != "text/event-stream" {
		t.Error(response.Header)
	}
	if first, _ := next(t, messages); !strings.HasPrefix(first, `data: <main id="main">`) || !strings.Contains(first, "all healthy") {
		t.Error(first)
	}
	// The server is asked a hundred times a second here, and says the same.
	select {
	case message := <-messages:
		t.Errorf("without a change: %s", message)
	case <-time.After(150 * time.Millisecond):
	}
	source.set(app("web", operatorapi.StateNotMet))
	if second, _ := next(t, messages); !strings.Contains(second, "1 problem") {
		t.Error(second)
	}
	stop()
	if _, open := next(t, messages); open {
		t.Error("the stream goes on after the end")
	}
}

func TestThePageOfAGoalThatGoesAway(t *testing.T) {
	source := &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}
	server, _ := serve(t, source, nil)
	messages, _ := follow(t, server.URL+"/live/servers/north/web")
	if first, _ := next(t, messages); !strings.Contains(first, "blocked") || strings.Contains(first, "<b>") {
		t.Error(first)
	}
	source.set(app("other", operatorapi.StateMet))
	if last, _ := next(t, messages); last != "event: gone\ndata: gone\n" {
		t.Error(last)
	}
	if _, open := next(t, messages); open {
		t.Error("the stream goes on")
	}
	if response, _ := get(t, server.URL+"/live/servers/north/web"); response.StatusCode != http.StatusNotFound {
		t.Error(response.Status)
	}
}

func TestThereAreNotTooManyStreams(t *testing.T) {
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, nil)
	first, one := follow(t, server.URL+"/live/")
	next(t, first)
	for range maxStreams - 1 {
		messages, _ := follow(t, server.URL+"/live/")
		next(t, messages)
	}
	if response, _ := get(t, server.URL+"/live/"); response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		t.Error(response.Status)
	}
	if response, _ := get(t, server.URL+"/"); response.StatusCode != http.StatusOK {
		t.Error("the page itself has to be there: ", response.Status)
	}
	one.Body.Close()
	for range 100 {
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/live/", nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode == http.StatusOK {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the place of a page that was closed stays taken")
}

func TestAServerThatDoesNotAnswer(t *testing.T) {
	server, _ := serve(t, &control{err: errors.New("no route to host")}, &fakes{err: errors.New("away")})
	if _, body := get(t, server.URL+"/"); !strings.Contains(body, "does not answer") || !strings.Contains(body, "no route to host") {
		t.Error(body)
	}
	if response, body := get(t, server.URL+"/charts/servers/north/load?range=1h"); response.StatusCode != http.StatusBadGateway || strings.Contains(body, "away") {
		t.Error(response.Status, body)
	}
}

func firing(name, severity string, labels map[string]string) alerts.Rule {
	return alerts.Rule{Name: name, Group: "g", State: "firing", Severity: severity, Query: "x > 1", Summary: "{{ $labels.host }} is <b>odd", Checked: noon,
		Alerts: []alerts.Alert{{State: "firing", Labels: labels, Summary: "it is <b>odd", Since: noon, Value: "1"}}}
}

func TestLogsPage(t *testing.T) {
	all := &fakes{lines: []logs.Line{
		{At: noon, Server: "north", App: "web", Container: "main", Text: "<script>alert(1)</script>"},
		{At: noon.Add(-time.Second), Server: "north", App: "gone", Level: "error", Text: strings.Repeat("ä", longLine+1)},
	}}
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, all)
	_, body := get(t, server.URL+"/logs?from=app:web&server=north&range=6h&words=a+%22b%22&trouble=1")
	for _, want := range []string{
		`<option value="app:web" selected>web`, `<option value="north" selected>`, `<option selected>6h`, `value="a &#34;b&#34;"`, `name="trouble" value="1" checked`,
		`&lt;script&gt;`, `<a href="/servers/north/web">web/main</a>`, `class="error"`, "<details>", `/live/logs?from=app%3Aweb&amp;range=6h&amp;server=north&amp;trouble=1&amp;words=a&#43;%22b%22`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Contains(body, "<script>alert") || strings.Contains(body, ">older<") {
		t.Error(body)
	}
	asked := all.asked[len(all.asked)-1]
	if asked.App != "web" || asked.Server != "north" || asked.Words != `a "b"` || !asked.Trouble || asked.Noise || asked.Back != 6*time.Hour || asked.Limit != pageLines {
		t.Errorf("%+v", asked)
	}
	// What there is not is everything, and not an error.
	_, _ = get(t, server.URL+"/logs?from=app:none&server=none&range=9y")
	if asked = all.asked[len(all.asked)-1]; asked.App != "" || asked.Server != "" || asked.Back != time.Hour {
		t.Errorf("%+v", asked)
	}
}

func TestOlderLines(t *testing.T) {
	all := &fakes{}
	for i := range pageLines {
		all.lines = append(all.lines, logs.Line{At: noon.Add(-time.Duration(i) * time.Second), Text: "x"})
	}
	server, _ := serve(t, &control{}, all)
	_, body := get(t, server.URL+"/logs")
	at := strings.Index(body, `/logs?before=`)
	if at < 0 {
		t.Fatal("no way to older lines")
	}
	path, _, _ := strings.Cut(body[at:], `"`)
	_, body = get(t, server.URL+strings.ReplaceAll(path, "&amp;", "&"))
	if asked := all.asked[len(all.asked)-1]; !asked.Before.Equal(noon.Add(-(pageLines - 1) * time.Second)) {
		t.Errorf("%+v", asked)
	}
	if !strings.Contains(body, "back to now") || strings.Contains(body, "hx-sse:connect") {
		t.Error("old lines are not kept up to date, and there is a way back")
	}
}

func TestRequestsOfAGoal(t *testing.T) {
	all := &fakes{}
	goal := app("web", operatorapi.StateMet)
	goal.Address = "https://example.com/shop/"
	server, _ := serve(t, &control{goals: []operatorapi.Goal{goal}}, all)
	response, body := get(t, server.URL+"/charts/requests/north/web?range=24h")
	if response.StatusCode != http.StatusOK || !strings.Contains(body, `"bars":true`) || !strings.Contains(body, `"name":"failed","bad":true`) {
		t.Errorf("%s %s", response.Status, body)
	}
	if asked := all.asked[0]; asked.Words != `request.host:="example.com" request.uri:="/shop"*` || asked.From != logs.Requests || asked.Server != "north" {
		t.Errorf("%+v", asked)
	}
	if _, page := get(t, server.URL+"/servers/north/web"); !strings.Contains(page, "/charts/requests/north/web") || !strings.Contains(page, "all of it") {
		t.Error(page)
	}
}

func TestAlerts(t *testing.T) {
	broken := app("web", operatorapi.StateNotMet)
	broken.Reason = "no room"
	all := &fakes{state: alerts.State{SeenAt: noon, Rules: []alerts.Rule{
		firing("Watchdog", "none", nil), firing("AppBroken", "warning", map[string]string{"host": "north", "goal": "web"}),
		firing("DiskFull", "critical", map[string]string{"host": "north", "mountpoint": "/"}), {Name: "Quiet", Group: "g", State: "inactive", Severity: "warning"},
	}}}
	server, _ := serve(t, &control{goals: []operatorapi.Goal{broken}}, all)
	_, body := get(t, server.URL+"/")
	if !strings.Contains(body, "2 problems") || !strings.Contains(body, `<a href="/alerts/DiskFull">`) || strings.Contains(body, "/alerts/AppBroken") || strings.Contains(body, "Watchdog") {
		t.Error("the first page names an alert unless it says the same already:", body)
	}
	_, body = get(t, server.URL+"/alerts")
	if !strings.Contains(body, "<h1>2 alerts</h1>") || !strings.Contains(body, "Quiet") || strings.Contains(body, "<b>odd") || strings.Contains(body, "$labels") {
		t.Error(body)
	}
	if strings.Index(body, "DiskFull") > strings.Index(body, "AppBroken") {
		t.Error("what is critical comes first")
	}
	_, body = get(t, server.URL+"/alerts/AppBroken")
	for _, want := range []string{`<a href="/servers/north/web"`, `/logs?from=app%3Aweb`, `/query?q=x&#43;%3E&#43;1`, "firing"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page of an alert lacks %s", want)
		}
	}
}

func TestAlertsThatNobodyKnows(t *testing.T) {
	all := &fakes{state: alerts.State{Problem: "no route"}}
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, all)
	if _, body := get(t, server.URL+"/"); !strings.Contains(body, "nobody knows whether one fires") {
		t.Error("the first page calls it healthy")
	}
	all.state = alerts.State{SeenAt: noon, Rules: []alerts.Rule{{Name: "Odd", Severity: "warning", Problem: "cannot parse"}}}
	if _, body := get(t, server.URL+"/alerts"); !strings.Contains(body, "1 alert cannot fire") || !strings.Contains(body, "cannot parse") {
		t.Error(body)
	}
}

func TestQueryPage(t *testing.T) {
	server, _ := serve(t, &control{}, &fakes{})
	_, body := get(t, server.URL+"/query?q=up&range=1h")
	for _, want := range []string{`>up</textarea>`, "<td>42</td>", `{a=&#34;&lt;b&gt;&#34;}`, `data-chart="/charts/query?q=up&amp;range=1h"`, "and 3 more"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if response, body := get(t, server.URL+"/charts/query?q=wrong(&range=1h"); response.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "unexpected end") {
		t.Error(response.Status, body)
	}
}

func TestWithoutOtherServersThereAreNoOtherPages(t *testing.T) {
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, nil)
	_, body := get(t, server.URL+"/")
	if strings.Contains(body, `href="/logs"`) || strings.Contains(body, `href="/alerts"`) || strings.Contains(body, `href="/query"`) {
		t.Error("it names pages that are not there")
	}
	for _, path := range []string{"/logs", "/alerts", "/query", "/charts/servers/north/load?range=1h"} {
		if response, _ := get(t, server.URL+path); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s", path, response.Status)
		}
	}
}

func TestOneAddress(t *testing.T) {
	handler, err := New(t.Context(), Config{Fleet: fleet.New(nil, time.Second, discard), Address: "https://servers.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		host, path, to string
		code           int
	}{
		{"servers.example.com", "/", "", 200}, {"old.example.com", "/logs?words=a+b", "https://servers.example.com/logs?words=a+b", 308},
		{"10.0.0.1:8080", "/healthz", "", 200}, {"old.example.com", "//evil.example.com/", "https://servers.example.com//evil.example.com/", 308},
	} {
		request := httptest.NewRequest(http.MethodGet, "http://"+test.host+"/", nil)
		request.URL.Path, request.URL.RawQuery, _ = strings.Cut(test.path, "?")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != test.code || recorder.Header().Get("Location") != test.to {
			t.Errorf("%s%s: %d %s", test.host, test.path, recorder.Code, recorder.Header().Get("Location"))
		}
	}
}

func TestSmallWords(t *testing.T) {
	for value, want := range map[float64]string{387006464: "387\u202f006\u202f464", -1234.5: "-1\u202f234.5", 0.25: "0.25", 999: "999", 0: "0"} {
		if got := number(value); got != want {
			t.Errorf("%v: %q", value, got)
		}
	}
	for text, want := range map[string]string{"{{ $a }} on {{ $b }}": "… on …", "plain  text": "plain text", "odd {{ end": "odd "} {
		if got := plainText(text); got != want {
			t.Errorf("%q: %q", text, got)
		}
	}
	for d, want := range map[time.Duration]string{10 * time.Minute: "10m", 90 * time.Minute: "1h30m", 2 * time.Hour: "2h", 90 * time.Second: "1m30s"} {
		if got := short(d); got != want {
			t.Errorf("%s: %s", d, got)
		}
	}
}
