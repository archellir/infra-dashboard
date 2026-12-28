package logs

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 5, 4, 12, 0, 30, 0, time.UTC)

// serve answers every question with a text, and keeps what was asked.
func serve(t *testing.T, code int, answer string) (*Client, *http.Request) {
	t.Helper()
	asked := new(http.Request)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		*asked = *r
		w.WriteHeader(code)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	return &Client{URL: server.URL + "/", Quiet: []string{`Some"Exporter`}, Now: func() time.Time { return now }}, asked
}

func TestWhatIsAskedFor(t *testing.T) {
	const quiet = ` !_msg:("a4s-route-probe" or "Some\"Exporter" or "HEAD / HTTP") !request.headers.User-Agent:("a4s-route-probe" or "Some\"Exporter")`
	for name, test := range map[string]struct {
		query Query
		want  string
	}{
		"everything": {Query{Noise: true}, `*`},
		"no noise":   {Query{}, `*` + quiet},
		"an app":     {Query{Server: "north", App: "shop", Noise: true}, `* node:="north" file:~"/allocations/shop-[0-9]+[.]"`},
		"requests":   {Query{From: Requests, Noise: true}, `* file:~"/gateway/access[.]log$"`},
		"the system": {Query{From: System, Noise: true}, `* file:in("/var/log/syslog","/var/log/messages")`},
		"words":      {Query{Words: ` a "b c" `, Noise: true}, `* (a "b c")`},
	} {
		client, asked := serve(t, 200, "")
		test.query.Back = time.Hour
		if _, err := client.Lines(t.Context(), test.query); err != nil {
			t.Fatal(err)
		}
		if got := asked.Form.Get("query"); got != test.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, test.want)
		}
		if asked.URL.Path != "/select/logsql/query" || asked.Form.Get("end") != "2026-05-04T12:00:30Z" || asked.Form.Get("start") != "2026-05-04T11:00:30Z" || asked.Form.Get("limit") != "100" {
			t.Errorf("%s: %s %v", name, asked.URL.Path, asked.Form)
		}
	}
	client, asked := serve(t, 200, "")
	before := now.Add(-24 * time.Hour)
	_, _ = client.Lines(t.Context(), Query{Trouble: true, Back: time.Hour, Before: before, Limit: 7, Noise: true})
	if query := asked.Form.Get("query"); !strings.Contains(query, "status:>=500") || strings.Contains(query, "~") || asked.Form.Get("end") != "2026-05-03T12:00:30Z" || asked.Form.Get("limit") != "7" {
		t.Errorf("%v", asked.Form)
	}
}

func TestLines(t *testing.T) {
	client, _ := serve(t, 200, strings.Join([]string{
		`{"_time":"2026-05-04T12:00:01Z","_msg":"\u001b[31mserving\u001b[0m","file":"/var/log/a4s/allocations/big-shop-0.web.log","node":"north","level":"INFO","port":"80","collector":"x"}`,
		`{"_time":"2026-05-04T12:00:03Z","_msg":"no such file","file":"/var/log/a4s/allocations/shop-12.log","node":"north","level":"Error"}`,
		`not json`,
		`{"_time":"2026-05-04T12:00:02Z","_msg":"2026-05-04T12:00:02.5+00:00 north sshd[1]: Accepted","file":"/var/log/auth.log","node":"north"}`,
		`{"_time":"2026-05-04T12:00:05Z","_msg":"handled request","file":"/var/log/a4s/gateway/access.log","node":"south","request.host":"example.com","request.uri":"/x?y=1","request.method":"GET","status":"502","duration":"0.0123","request.client_ip":"192.0.2.1","request.headers.User-Agent":"[\"curl/8\"]"}`,
		`{"_time":"2026-05-04T12:00:04Z","_msg":"job failed again","file":"/var/log/syslog","node":"north"}`,
	}, "\n"))
	lines, err := client.Lines(t.Context(), Query{Back: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, line := range lines {
		said = append(said, strings.Join([]string{line.At.Format("05"), line.Server, line.App, line.Container, line.From, line.Level, line.Text}, "|"))
	}
	want := []string{
		"05|south|||requests|error|502 GET example.com/x?y=1 12ms 192.0.2.1 curl/8",
		"04|north|||system|warn|job failed again",
		"03|north|shop|||error|no such file",
		"02|north|||logins||sshd[1]: Accepted",
		"01|north|big-shop|web|||serving port=80",
	}
	if got := strings.Join(said, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	seen := map[string]bool{}
	for _, line := range lines {
		if seen[line.ID()] {
			t.Errorf("%s twice", line.ID())
		}
		seen[line.ID()] = true
	}
}

func TestJSONInALine(t *testing.T) {
	for text, want := range map[string][2]string{
		`caddy[8]: {"level":"warn","ts":1.5,"msg":"gone","request":{"uri":"/x"},"b":2.5,"a":"y"}`: {`caddy[8]: gone a=y b=2.5 request={"uri":"/x"}`, "warn"},
		`{"message":"hello"}`: {"hello", ""}, `x {"a":1}`: {`x {"a":1}`, ""}, `x {y} {"msg":"z"}`: {`x {y} {"msg":"z"}`, ""}, `{"msg":5}`: {`{"msg":5}`, ""}, "plain": {"plain", ""},
	} {
		if line, level := unfold(text); line != want[0] || level != want[1] {
			t.Errorf("%s: %q %q", text, line, level)
		}
	}
	client := &Client{}
	if got := client.line(map[string]string{"file": "/var/log/syslog", "_msg": `2026-05-04T12:00:00Z north caddy[8]: {"level":"info","msg":"no error"}`}); got.Level != "" || got.Text != "caddy[8]: no error" {
		t.Errorf("%+v", got)
	}
}

func TestCountsHaveNoGaps(t *testing.T) {
	client, asked := serve(t, 200, `{"hits":[{"timestamps":["2026-05-04T11:01:00Z","2026-05-04T11:03:00Z"],"values":[5,2]},{"timestamps":["2026-05-04T11:01:00Z"],"values":[1]}]}`)
	counts, err := client.Counts(t.Context(), Query{Back: time.Hour}, 60)
	if err != nil || len(counts) != 61 || asked.Form.Get("step") != "60s" {
		t.Fatalf("%v, %d counts, step %s", err, len(counts), asked.Form.Get("step"))
	}
	if counts[1].N != 6 || counts[2].N != 0 || counts[3].N != 2 || !counts[0].At.Equal(now.Add(-time.Hour).Truncate(time.Minute)) {
		t.Errorf("%+v", counts[:4])
	}
}

func TestWhatCannotBeAnswered(t *testing.T) {
	client, _ := serve(t, 400, "cannot parse `query` arg [* (foo) )]: unexpected unparsed tail after [* foo]; context: [x]; tail: [)]")
	var wrong *WrongQuery
	if _, err := client.Lines(t.Context(), Query{Words: "foo) ("}); !errors.As(err, &wrong) || wrong.Reason != "unexpected unparsed tail after [* foo]" {
		t.Errorf("%v", err)
	}
	client, _ = serve(t, 503, "busy")
	if _, err := client.Counts(t.Context(), Query{Back: time.Hour}, 10); err == nil || errors.As(err, &wrong) {
		t.Errorf("%v", err)
	}
}
