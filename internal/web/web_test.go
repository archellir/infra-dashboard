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

	"github.com/archellir/infra-dashboard/internal/fleet"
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

type noCharts struct{ err error }

func (n noCharts) Server(context.Context, string, string) ([]metrics.Chart, error) {
	return []metrics.Chart{{Title: "Load", Lines: []metrics.Line{}}}, n.err
}

func (n noCharts) Goal(context.Context, string, string, string) ([]metrics.Chart, error) {
	return []metrics.Chart{{Title: "Memory", Lines: []metrics.Line{}}}, n.err
}

func serve(t *testing.T, control *control, charts Charts) (*httptest.Server, context.CancelFunc) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	servers := fleet.New([]fleet.Server{{Name: "north", Source: control}}, 10*time.Millisecond, discard)
	go servers.Run(ctx)
	handler, err := New(ctx, Config{Title: "Test", Fleet: servers, Charts: charts})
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
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, noCharts{})
	for path, code := range map[string]int{
		"/": 200, "/servers/north/web": 200, "/servers/north/none": 404, "/servers/none/web": 404, "/none": 404, "/healthz": 200, "/robots.txt": 200,
		"/static/app.css": 200, "/static/none.css": 404, "/static/licenses/htmx.txt": 404, "/static/..%2fpages/layout.html": 404,
		"/charts/north?range=24h": 200, "/charts/north/web?range=1h": 200, "/charts/none?range=1h": 404, "/charts/north/none?range=1h": 404, "/charts/north?range=2y": 400,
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
	server, _ := serve(t, &control{goals: []operatorapi.Goal{app("web", operatorapi.StateMet)}}, noCharts{})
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
	server, _ := serve(t, &control{err: errors.New("no route to host")}, noCharts{err: errors.New("away")})
	if _, body := get(t, server.URL+"/"); !strings.Contains(body, "does not answer") || !strings.Contains(body, "no route to host") {
		t.Error(body)
	}
	if response, body := get(t, server.URL+"/charts/north?range=1h"); response.StatusCode != http.StatusBadGateway || strings.Contains(body, "away") {
		t.Error(response.Status, body)
	}
}
