// Package logs asks VictoriaLogs for lines. It knows the files that a4s writes: one for each
// container, and the requests of the gateway.
package logs

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Client asks for lines.
type Client struct {
	// URL is where the server is, without /select/logsql.
	URL string
	// Server and File are the names of the fields with the server and the file of a line.
	Server, File string
	// Quiet are phrases of lines that nobody wants to see all the time, such as the name of a
	// program that checks something every few seconds.
	Quiet []string
	HTTP  *http.Client
	Now   func() time.Time
}

// What lines can come from, besides an app.
const (
	System   = "system"   // the log of the machine
	Logins   = "logins"   // who logged in, or tried to
	Requests = "requests" // what the gateway was asked for
)

// Query says which lines.
type Query struct {
	// Server is one of them, or empty for all.
	Server string
	// App is a goal. From is one of the constants above. Both empty means all of them.
	App, From string
	// Words is a filter in the language of VictoriaLogs. Plain words are one.
	Words string
	// Trouble leaves only warnings, errors and failed requests.
	Trouble bool
	// Noise adds the requests that a4s makes itself to see whether a site answers, and what is
	// Quiet. There is more of it than of everything else together.
	Noise bool
	// Back is how far the lines go back from Before, which is now if it is zero.
	Back   time.Duration
	Before time.Time
	Limit  int
}

// Line is one line, ready to be shown.
type Line struct {
	At     time.Time
	Server string
	// App and Container are there for a line of an app, and From for all others.
	App, Container, From string
	// Level is error, warn, or empty.
	Level string
	Text  string
}

// ID tells a line from the others of a page.
func (l Line) ID() string {
	return strconv.FormatInt(l.At.UnixNano(), 36) + "-" + l.Server + "-" + cmp.Or(l.App+l.Container, l.From)
}

// WrongQuery says that the words cannot be read as a filter.
type WrongQuery struct{ Reason string }

func (e *WrongQuery) Error() string { return "this search cannot be read: " + e.Reason }

// What says that something is wrong. They are words and not patterns, because the server has an
// index of words: over a day this takes a fifth of a second, and a pattern took 24.
const (
	badLevels = `warn,WARN,Warn,warning,WARNING,error,ERROR,Error,err,ERR,fatal,FATAL,critical,CRITICAL,panic,PANIC`
	badWords  = `error or Error or ERROR or warn or WARN or warning or Warning or WARNING or fatal or FATAL or panic or ` +
		`failed or Failed or FAILED or exception or Exception or Traceback`
)

// probe is how a4s calls itself when it asks a site whether it answers.
const probe = `"a4s-route-probe"`

func (c *Client) filter(q Query) string {
	parts := []string{"*"}
	add := func(format string, values ...any) { parts = append(parts, fmt.Sprintf(format, values...)) }
	if q.Server != "" {
		add("%s:=%s", c.server(), strconv.Quote(q.Server))
	}
	switch {
	case q.App != "":
		add("%s:~%s", c.file(), strconv.Quote("/allocations/"+regexp.QuoteMeta(q.App)+`-[0-9]+[.]`))
	case q.From == System:
		add("%s:in(%s)", c.file(), `"/var/log/syslog","/var/log/messages"`)
	case q.From == Logins:
		add("%s:in(%s)", c.file(), `"/var/log/auth.log","/var/log/secure"`)
	case q.From == Requests:
		add("%s:~%s", c.file(), strconv.Quote("/gateway/access[.]log$"))
	}
	if q.Trouble {
		add("(level:in(%s) or status:>=500 or _msg:(%s))", badLevels, badWords)
	}
	if !q.Noise {
		phrases := []string{probe}
		for _, phrase := range c.Quiet {
			phrases = append(phrases, strconv.Quote(phrase))
		}
		all := strings.Join(phrases, " or ")
		add(`!_msg:(%s or "HEAD / HTTP") !request.headers.User-Agent:(%s)`, all, all)
	}
	if words := strings.TrimSpace(q.Words); words != "" {
		add("(%s)", words)
	}
	return strings.Join(parts, " ")
}

func (c *Client) server() string { return cmp.Or(c.Server, "node") }
func (c *Client) file() string   { return cmp.Or(c.File, "file") }

func (c *Client) window(q Query) (from, to time.Time) {
	to = q.Before
	if to.IsZero() {
		to = time.Now()
		if c.Now != nil {
			to = c.Now()
		}
	}
	return to.Add(-q.Back), to
}

// maxAnswer bounds what a broken server can make this process hold.
const maxAnswer = 16 << 20

func (c *Client) ask(ctx context.Context, path string, form url.Values) ([]byte, error) {
	form.Set("timeout", "10s")
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+"/select/logsql/"+path, strings.NewReader(form.Encode()))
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
		return nil, fmt.Errorf("ask for logs: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err != nil {
		return nil, fmt.Errorf("read the logs: %w", err)
	}
	if response.StatusCode == http.StatusBadRequest {
		// It repeats the whole query, which has more than what somebody wrote.
		reason := strings.TrimSpace(string(body))
		if _, after, found := strings.Cut(reason, "]: "); found {
			reason = after
		}
		reason, _, _ = strings.Cut(reason, "; context")
		return nil, &WrongQuery{Reason: reason}
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server of the logs answered %d", response.StatusCode)
	}
	return body, nil
}

// Lines returns the newest lines, the newest first.
func (c *Client) Lines(ctx context.Context, q Query) ([]Line, error) {
	from, to := c.window(q)
	form := url.Values{"query": {c.filter(q)}, "limit": {strconv.Itoa(cmp.Or(q.Limit, 100))}, "start": {from.UTC().Format(time.RFC3339Nano)}, "end": {to.UTC().Format(time.RFC3339Nano)}}
	body, err := c.ask(ctx, "query", form)
	if err != nil {
		return nil, err
	}
	var lines []Line
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	scanner.Buffer(nil, 4<<20)
	for scanner.Scan() {
		var fields map[string]string
		if json.Unmarshal(scanner.Bytes(), &fields) != nil {
			continue
		}
		lines = append(lines, c.line(fields))
	}
	slices.SortStableFunc(lines, func(a, b Line) int { return b.At.Compare(a.At) })
	return lines, errors.Join(scanner.Err())
}

// Count is how many lines there were from At on, for one step.
type Count struct {
	At time.Time
	N  int
}

// Counts returns how many lines there are over the time of the query, in about so many steps.
func (c *Client) Counts(ctx context.Context, q Query, steps int) ([]Count, error) {
	from, to := c.window(q)
	step := max(time.Second, (q.Back / time.Duration(steps)).Round(time.Second))
	form := url.Values{"query": {c.filter(q)}, "step": {strconv.Itoa(int(step.Seconds())) + "s"}, "start": {from.UTC().Format(time.RFC3339Nano)}, "end": {to.UTC().Format(time.RFC3339Nano)}}
	body, err := c.ask(ctx, "hits", form)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Hits []struct {
			Timestamps []time.Time
			Values     []int
		}
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("read the number of lines: %w", err)
	}
	// Steps without a line are not in the answer, and a chart needs them.
	found := make(map[int64]int)
	for _, hits := range answer.Hits {
		for i, at := range hits.Timestamps {
			if i < len(hits.Values) {
				found[at.Unix()] += hits.Values[i]
			}
		}
	}
	var counts []Count
	for at := from.Truncate(step); at.Before(to); at = at.Add(step) {
		counts = append(counts, Count{At: at, N: found[at.Unix()]})
	}
	return counts, nil
}

var (
	appFile = regexp.MustCompile(`/allocations/(.+)-[0-9]+(?:\.([^/]+))?\.log$`)
	// The time and the name of the machine, which the page shows anyway.
	syslogHead = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\S+ \S+ `)
	// The words of badWords, for a line that does not say its level.
	troubled = regexp.MustCompile(`\b([Ee]rror|ERROR|[Ww]arn(ing)?|WARN(ING)?|fatal|FATAL|panic|[Ff]ailed|FAILED|[Ee]xception|Traceback)\b`)
	colors   = regexp.MustCompile("\x1b\\[[0-9;]*m")
	// Fields that say nothing about the line itself.
	silent = []string{"_time", "_msg", "_stream", "_stream_id", "collector", "hostname", "level", "time", "ts", "component"}
)

func (c *Client) line(fields map[string]string) Line {
	at, _ := time.Parse(time.RFC3339Nano, fields["_time"])
	line := Line{At: at.UTC(), Server: fields[c.server()]}
	file := fields[c.file()]
	text := colors.ReplaceAllString(fields["_msg"], "")
	switch match := appFile.FindStringSubmatch(file); {
	case match != nil:
		line.App, line.Container = match[1], match[2]
	case strings.HasSuffix(file, "/gateway/access.log"):
		line.From = Requests
		if fields["request.host"] != "" {
			line.Text = request(fields)
			line.Level = statusLevel(fields["status"])
			return line
		}
	case strings.HasSuffix(file, "/auth.log"), strings.HasSuffix(file, "/secure"):
		line.From, text = Logins, syslogHead.ReplaceAllString(text, "")
	case strings.HasSuffix(file, "/syslog"), strings.HasSuffix(file, "/messages"):
		line.From, text = System, syslogHead.ReplaceAllString(text, "")
	default:
		line.From = file
	}
	text, said := unfold(text)
	var more []string
	for name, value := range fields {
		if value != "" && name != c.server() && name != c.file() && !slices.Contains(silent, name) {
			more = append(more, name+"="+value)
		}
	}
	slices.Sort(more)
	line.Text = strings.TrimSpace(strings.Join(append([]string{text}, more...), " "))
	said = cmp.Or(fields["level"], fields["severity"], said)
	line.Level = level(said)
	if said == "" && troubled.MatchString(text) {
		line.Level = "warn"
	}
	return line
}

// unfold makes a line readable that a program wrote as JSON behind its name, as Caddy does in the
// log of the system: what it says comes first, then the rest. The second word is its level.
func unfold(text string) (line, level string) {
	at := strings.IndexByte(text, '{')
	if at < 0 {
		return text, ""
	}
	var fields map[string]any
	if json.Unmarshal([]byte(text[at:]), &fields) != nil {
		return text, ""
	}
	said, _ := cmp.Or(fields["msg"], fields["message"]).(string)
	if said == "" {
		return text, ""
	}
	level, _ = fields["level"].(string)
	var near, far []string
	for name, value := range fields {
		if name == "msg" || name == "message" || slices.Contains(silent, name) {
			continue
		}
		switch value := value.(type) {
		case string:
			near = append(near, name+"="+value)
		case map[string]any, []any:
			inner, _ := json.Marshal(value)
			far = append(far, name+"="+string(inner))
		default:
			near = append(near, fmt.Sprintf("%s=%v", name, value))
		}
	}
	slices.Sort(near)
	slices.Sort(far)
	return text[:at] + strings.Join(slices.Concat([]string{said}, near, far), " "), level
}

func level(word string) string {
	word = strings.ToLower(word)
	switch {
	case strings.HasPrefix(word, "err"), strings.HasPrefix(word, "fatal"), strings.HasPrefix(word, "crit"), strings.HasPrefix(word, "panic"):
		return "error"
	case strings.HasPrefix(word, "warn"):
		return "warn"
	}
	return ""
}

func statusLevel(status string) string {
	switch {
	case strings.HasPrefix(status, "5"):
		return "error"
	case strings.HasPrefix(status, "4"):
		return "warn"
	}
	return ""
}

// request says what the gateway was asked for, as one would tell it.
func request(fields map[string]string) string {
	text := fields["status"] + " " + fields["request.method"] + " " + fields["request.host"] + fields["request.uri"]
	if seconds, err := strconv.ParseFloat(fields["duration"], 64); err == nil {
		text += " " + time.Duration(seconds*float64(time.Second)).Round(time.Millisecond).String()
	}
	for _, name := range []string{"request.client_ip", "request.headers.User-Agent"} {
		if value := strings.Trim(fields[name], `[]"`); value != "" {
			text += " " + value
		}
	}
	return strings.TrimSpace(text)
}
