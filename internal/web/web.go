// Package web serves the pages. They are made here and are complete without a script. A small
// one keeps them up to date and draws the charts.
package web

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"

	"github.com/archellir/infra-dashboard/internal/alerts"
	"github.com/archellir/infra-dashboard/internal/fleet"
	"github.com/archellir/infra-dashboard/internal/logs"
	"github.com/archellir/infra-dashboard/internal/metrics"
	"github.com/archellir/infra-dashboard/internal/shared"
)

//go:embed pages static
var files embed.FS

// Charts is where measurements come from. A metrics.Client is one.
type Charts interface {
	Server(ctx context.Context, server, name, back string) (metrics.Chart, error)
	Goal(ctx context.Context, server, goal, back string) (metrics.Chart, error)
	Query(ctx context.Context, text, back string) (metrics.Chart, error)
}

// Logs is where lines come from. A logs.Client is one.
type Logs interface {
	Lines(ctx context.Context, q logs.Query) ([]logs.Line, error)
	Counts(ctx context.Context, q logs.Query, steps int) ([]logs.Count, error)
}

// Alerts is where the alerts come from. An alerts.Watch is one.
type Alerts interface{ State() alerts.State }

// Config is what the pages need. Charts, Logs and Alerts are nil where there are none, and the
// pages are without them then.
type Config struct {
	Title  string
	Fleet  *fleet.Fleet
	Charts Charts
	Logs   Logs
	Alerts Alerts
	Logger *slog.Logger
	// Address is the one that all others lead to, such as https://servers.example.com. Empty
	// means that every name is as good.
	Address string
}

const (
	// maxStreams is how many pages can be kept up to date at a time.
	maxStreams = 64
	// heartbeat keeps a connection open through proxies that end a silent one.
	heartbeat = 20 * time.Second
	// refresh is how often the history on the page of a goal is asked for without a change.
	refresh = 15 * time.Second
	// writeTimeout is how long a browser may take to accept something.
	writeTimeout = 15 * time.Second
	// patience is how long logs and measurements may take.
	patience = 12 * time.Second
	// goalLines is how much of its log the page of a goal has.
	goalLines = 40
)

type site struct {
	Config
	pages   *template.Template
	assets  map[string]asset
	streams atomic.Int64
	lines   shared.Answers[[]logs.Line]
	drawn   shared.Answers[metrics.Chart]
	// ended is closed when the server stops, so that no stream holds it up.
	ended <-chan struct{}
}

type asset struct {
	content []byte
	kind    string
	version string
}

// New returns the handler for everything. Streams end when the context does.
func New(ctx context.Context, config Config) (http.Handler, error) {
	s := &site{
		Config: config, assets: make(map[string]asset), ended: ctx.Done(),
		lines: shared.Answers[[]logs.Line]{Age: 2 * time.Second, Patience: patience, Max: 200},
		drawn: shared.Answers[metrics.Chart]{Age: 10 * time.Second, Patience: patience, Max: 200},
	}
	if s.Logger == nil {
		s.Logger = slog.New(slog.DiscardHandler)
	}
	if err := s.loadAssets(); err != nil {
		return nil, err
	}
	pages, err := template.New("").Funcs(template.FuncMap{
		"asset": func(name string) (string, error) {
			found, there := s.assets[name]
			if !there {
				return "", errors.New("there is no " + name)
			}
			return "/static/" + name + "?v=" + found.version, nil
		},
		"iso":   func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"nano":  func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) },
		"clock": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") + " UTC" },
		"path":  url.PathEscape,
	}).ParseFS(files, "pages/*.html")
	if err != nil {
		return nil, err
	}
	s.pages = pages

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page(s.overview))
	mux.HandleFunc("GET /servers/{server}", s.page(s.server))
	mux.HandleFunc("GET /servers/{server}/{goal}", s.page(s.goal))
	mux.HandleFunc("GET /live/{$}", s.stream(s.overview))
	mux.HandleFunc("GET /live/servers/{server}", s.stream(s.server))
	mux.HandleFunc("GET /live/servers/{server}/{goal}", s.stream(s.goal))
	if s.Logs != nil {
		mux.HandleFunc("GET /logs", s.page(s.logs))
		mux.HandleFunc("GET /live/logs", s.stream(s.logs))
		mux.HandleFunc("GET /charts/logs", s.chart(s.countLines))
		mux.HandleFunc("GET /charts/requests/{server}/{goal}", s.chart(s.countRequests))
	}
	if s.Alerts != nil {
		mux.HandleFunc("GET /alerts", s.page(s.alerts))
		mux.HandleFunc("GET /alerts/{name}", s.page(s.alert))
		mux.HandleFunc("GET /live/alerts", s.stream(s.alerts))
		mux.HandleFunc("GET /live/alerts/{name}", s.stream(s.alert))
	}
	if s.Charts != nil {
		mux.HandleFunc("GET /query", s.page(s.query))
		mux.HandleFunc("GET /charts/query", s.chart(s.queryChart))
		mux.HandleFunc("GET /charts/servers/{server}/{name}", s.chart(s.serverChart))
		mux.HandleFunc("GET /charts/memory/{server}/{goal}", s.chart(s.goalChart))
	}
	mux.HandleFunc("GET /static/{name...}", s.static)
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	return s.guarded(mux), nil
}

// policy lets a page load and run only what comes from here, and nobody frame it.
const policy = "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' data:; " +
	"connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

func (s *site) guarded(next http.Handler) http.Handler {
	address, _ := url.Parse(s.Address)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Security-Policy", policy)
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("X-Robots-Tag", "noindex, nofollow")
		header.Set("Cross-Origin-Opener-Policy", "same-origin")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Cache-Control", "no-store")
		if s.Address != "" && r.Host != address.Host && r.URL.Path != "/healthz" {
			http.Redirect(w, r, s.Address+r.URL.RequestURI(), http.StatusPermanentRedirect)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *site) loadAssets() error {
	kinds := map[string]string{
		".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml", ".woff2": "font/woff2",
	}
	err := fs.WalkDir(files, "static", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		kind := kinds[path[strings.LastIndex(path, "."):]]
		if kind == "" {
			return nil // a license
		}
		content, err := files.ReadFile(path)
		if err != nil {
			return err
		}
		s.assets[strings.TrimPrefix(path, "static/")] = newAsset(content, kind)
		return nil
	})
	if err != nil {
		return err
	}
	// The style sheet names the fonts as the pages do, with their version. Without it a browser
	// would load each font twice, and ask for it again every time.
	style := s.assets["app.css"]
	for name, font := range s.assets {
		if font.kind == kinds[".woff2"] {
			style.content = bytes.ReplaceAll(style.content, []byte(`url("`+name+`")`), []byte(`url("`+name+"?v="+font.version+`")`))
		}
	}
	s.assets["app.css"] = newAsset(style.content, style.kind)
	// One file for htmx and its part for streams. htmx starts as soon as it is there, and if the
	// other one comes a moment later, the page is never kept up to date and nothing says so.
	core, streams := s.assets["htmx.js"], s.assets["htmx-sse.js"]
	delete(s.assets, "htmx-sse.js")
	s.assets["htmx.js"] = newAsset(slices.Concat(core.content, []byte("\n;"), streams.content), core.kind)
	return nil
}

func newAsset(content []byte, kind string) asset {
	sum := sha256.Sum256(content)
	return asset{content: content, kind: kind, version: hex.EncodeToString(sum[:6])}
}

func (s *site) static(w http.ResponseWriter, r *http.Request) {
	found, there := s.assets[r.PathValue("name")]
	if !there {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", found.kind)
	if r.URL.Query().Get("v") == found.version {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Header().Set("ETag", `"`+found.version+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(found.content))
}

// document is a page and what is around it.
type document struct {
	Site, Title, Live string
	Name              string // of the template of the middle part
	Page              any
	// Charts, Logs and Alerts say what there is.
	Charts, Logs, Alerts bool
	// Code is that of the answer, if it is not 200.
	Code int
}

// errNotFound says that there is no such page.
var errNotFound = errors.New("not found")

// A maker makes the document for a request. It is asked again whenever something changed.
type maker func(r *http.Request) (document, <-chan struct{}, error)

func (s *site) overview(*http.Request) (document, <-chan struct{}, error) {
	states, changed := s.Fleet.States()
	return document{Name: "overview", Live: "/live/", Page: viewOverview(states, s.alertState())}, changed, nil
}

func (s *site) goal(r *http.Request) (document, <-chan struct{}, error) {
	server, id := r.PathValue("server"), r.PathValue("goal")
	states, changed := s.Fleet.States()
	i := slices.IndexFunc(states, func(state fleet.ServerState) bool { return state.Name == server })
	if i < 0 {
		return document{}, changed, errNotFound
	}
	goal, there := states[i].Goal(id)
	if !there {
		return document{}, changed, errNotFound
	}
	detail, err := s.Fleet.Detail(r.Context(), server, id)
	var status *operatorapi.StatusError
	if errors.As(err, &status) && status.Code == http.StatusNotFound {
		return document{}, changed, errNotFound
	}
	if err == nil {
		goal = detail.Goal
	}
	page := viewGoal(states[i], goal, detail, err)
	page.Charts, page.HasLogs = s.Charts != nil || s.Logs != nil, s.Logs != nil
	if s.Logs != nil {
		page.Lines, page.LinesProblem = s.goalLog(r.Context(), server, id)
		page.LogURL = logURL(server, id)
	}
	return document{Name: "goal", Title: id, Live: "/live" + goalURL(server, id), Page: page}, changed, nil
}

func (s *site) render(name string, doc document) ([]byte, error) {
	doc.Site, doc.Charts, doc.Logs, doc.Alerts = s.Title, s.Charts != nil, s.Logs != nil, s.Alerts != nil
	var out bytes.Buffer
	if err := s.pages.ExecuteTemplate(&out, name, doc); err != nil {
		s.Logger.Error("a page cannot be made", "page", doc.Name, "error", err)
		return nil, err
	}
	return out.Bytes(), nil
}

func (s *site) page(make maker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		doc, _, err := make(r)
		code := cmp.Or(doc.Code, http.StatusOK)
		if err != nil {
			doc, code = document{Name: "missing", Title: "not found"}, http.StatusNotFound
		}
		html, err := s.render("layout", doc)
		if err != nil {
			http.Error(w, "the page cannot be made, the log says why", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		_, _ = w.Write(html)
	}
}

// stream sends the middle part of a page again whenever it says something else.
func (s *site) stream(make maker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.streams.Add(1) > maxStreams {
			s.streams.Add(-1)
			w.Header().Set("Retry-After", "30")
			http.Error(w, "too many pages are open", http.StatusServiceUnavailable)
			return
		}
		defer s.streams.Add(-1)
		if _, _, err := make(r); err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		control := http.NewResponseController(w)
		send := func(text []byte) bool {
			_ = control.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, err := w.Write(text); err != nil {
				return false
			}
			return control.Flush() == nil
		}
		beat, again := time.NewTicker(heartbeat), time.NewTicker(refresh)
		defer beat.Stop()
		defer again.Stop()
		var sent []byte
		for {
			doc, changed, err := make(r)
			if err != nil {
				// The goal is gone. The page asks for itself again and says so.
				send([]byte("event: gone\ndata: gone\n\n"))
				return
			}
			html, err := s.render("main", doc)
			if err != nil {
				return
			}
			if !bytes.Equal(html, sent) {
				if !send(event(html)) {
					return
				}
				sent = html
			}
			for waiting := true; waiting; {
				select {
				case <-r.Context().Done():
					return
				case <-s.ended:
					return
				case <-changed:
					waiting = false
				case <-again.C:
					waiting = false
				case <-beat.C:
					if !send([]byte(": still here\n\n")) {
						return
					}
				}
			}
		}
	}
}

// event packs a text into one message of a stream.
func event(text []byte) []byte {
	var out bytes.Buffer
	for line := range bytes.Lines(text) {
		out.WriteString("data: ")
		out.Write(bytes.TrimRight(line, "\r\n"))
		out.WriteByte('\n')
	}
	out.WriteByte('\n')
	return out.Bytes()
}

// known returns the server and goal of a request, if there are such.
func (s *site) known(r *http.Request) (server, goal string, err error) {
	server, goal = r.PathValue("server"), r.PathValue("goal")
	states, _ := s.Fleet.States()
	is := slices.ContainsFunc(states, func(state fleet.ServerState) bool { return state.Name == server })
	if !is || goal != "" && !s.Fleet.Known(server, goal) {
		return "", "", errNotFound
	}
	return server, goal, nil
}

// A drawer makes a chart for a request.
type drawer func(r *http.Request, back string) (key string, draw func(ctx context.Context) (metrics.Chart, error), err error)

// chart answers with a chart. The same one is asked for once, however many look at it.
func (s *site) chart(make drawer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		back := r.URL.Query().Get("range")
		if !slices.Contains(metrics.Ranges, back) {
			http.Error(w, "range is one of "+strings.Join(metrics.Ranges, ", "), http.StatusBadRequest)
			return
		}
		key, draw, err := make(r, back)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		chart, err := s.drawn.Get(r.Context(), r.URL.Path+" "+back+" "+key, draw)
		var wrongMetrics *metrics.WrongQuery
		var wrongLogs *logs.WrongQuery
		switch {
		case errors.As(err, &wrongMetrics), errors.As(err, &wrongLogs):
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		case err != nil:
			s.Logger.Warn("a chart is not there", "chart", r.URL.Path, "error", err)
			http.Error(w, "the measurements are not there right now", http.StatusBadGateway)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(chart)
		}
	}
}

func (s *site) serverChart(r *http.Request, back string) (string, func(context.Context) (metrics.Chart, error), error) {
	server, _, err := s.known(r)
	name := r.PathValue("name")
	if !slices.ContainsFunc(metrics.ServerCharts, func(one struct{ Name, Title string }) bool { return one.Name == name }) {
		err = errNotFound
	}
	return "", func(ctx context.Context) (metrics.Chart, error) { return s.Charts.Server(ctx, server, name, back) }, err
}

func (s *site) goalChart(r *http.Request, back string) (string, func(context.Context) (metrics.Chart, error), error) {
	server, goal, err := s.known(r)
	return "", func(ctx context.Context) (metrics.Chart, error) { return s.Charts.Goal(ctx, server, goal, back) }, err
}
