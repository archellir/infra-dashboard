// Package demo invents a few servers. It is there to look at the pages without any, and for
// the pictures in the documentation.
package demo

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"

	"github.com/archellir/infra-dashboard/internal/alerts"
	"github.com/archellir/infra-dashboard/internal/fleet"
	"github.com/archellir/infra-dashboard/internal/logs"
	"github.com/archellir/infra-dashboard/internal/metrics"
)

const (
	day      = 24 * time.Hour
	registry = "registry.example.com/"
)

type app struct {
	id, objective, image, address string
	copies, memory                int
	age                           time.Duration
	volume                        string
}

type job struct {
	id, objective, cron, after string
	next                       time.Duration
}

// server is an invented control plane. At and then one of its apps is being updated.
type server struct {
	name     string
	apps     []app
	jobs     []job
	updating string
	broken   string
	started  time.Time
}

// Servers returns two of them.
func Servers(now time.Time) []fleet.Server {
	north := &server{name: "north", started: now, updating: "shop", broken: "newsletter",
		apps: []app{
			{"assistant", "Answer questions of customers", registry + "assistant:2.4.0", "assistant.a4s.internal:8080", 1, 256, 3 * day, "assistant-data"},
			{"blog", "Serve the blog", registry + "blog:1.18.2", "https://blog.example.com", 2, 128, 9 * day, ""},
			{"database", "Keep the orders", "docker.io/library/postgres:17.6", "database.a4s.internal:5432", 1, 2048, 41 * day, "database-data"},
			{"metrics", "Measure everything", "docker.io/victoriametrics/victoria-metrics:v1.130.0", "metrics.a4s.internal:8428", 1, 1024, 12 * day, "metrics-data"},
			{"newsletter", "Send the newsletter", registry + "newsletter:0.9.1", "https://news.example.com", 1, 256, 2 * time.Hour, ""},
			{"shop", "Sell things", registry + "shop:4.2.0", "https://shop.example.com", 3, 512, 26 * time.Hour, ""},
		},
		jobs: []job{
			{"backup-dump", "Write a copy of the database", "0 2 * * *", "", day},
			{"backup-send", "Send the copy to the other server", "", "backup-dump", 0},
			{"report", "Mail the sales of the week", "30 7 * * 1", "", 4 * day},
		}}
	south := &server{name: "south", started: now,
		apps: []app{
			{"docs", "Serve the documentation", registry + "docs:3.1.0", "https://docs.example.com", 1, 64, 5 * day, ""},
			{"status", "Tell everybody how it is", registry + "status:1.0.4", "https://status.example.com", 1, 64, 30 * day, ""},
			{"store", "Keep the backups of the other server", "docker.io/restic/rest-server:0.14.0", "store.a4s.internal:8000", 1, 128, 60 * day, "store-data"},
		},
		jobs: []job{{"cleanup", "Remove old backups", "15 4 1 * *", "", 17 * day}}}
	return []fleet.Server{{Name: north.name, Source: north}, {Name: south.name, Source: south}}
}

func digest(text string) string {
	sum := fnv.New64a()
	_, _ = sum.Write([]byte(text))
	return fmt.Sprintf("sha256:%016x%016x%016x%016x", sum.Sum64(), sum.Sum64()*3, sum.Sum64()*5, sum.Sum64()*7)
}

func commit(text string) string { return digest(text)[7:47] }

// updates reports whether the app is in the middle of an update: 20 seconds of every minute.
func (s *server) updates(id string, now time.Time) bool {
	return id == s.updating && now.Sub(s.started)%time.Minute >= 40*time.Second
}

func (s *server) goals(now time.Time) []operatorapi.Goal {
	goals := []operatorapi.Goal{}
	for _, app := range s.apps {
		made := now.Add(-app.age)
		goal := operatorapi.Goal{
			ID: app.id, Objective: app.objective, State: operatorapi.StateMet, Since: made, Generation: 4, AcceptedAt: made,
			Serving: app.copies, Wanted: app.copies, Nodes: []string{s.name}, Address: app.address, Public: app.address[0] == 'h',
			Containers: []operatorapi.Container{{Name: app.id, Image: app.image + "@" + digest(app.image), CPUMillis: 500, MemoryMB: app.memory}},
			Conditions: []operatorapi.Condition{
				{Name: "accepted", Holds: true, Reason: "Driven", Since: made}, {Name: "current", Holds: true, Reason: "UpToDate", Since: made},
				{Name: "available", Holds: true, Reason: "EnoughCopies", Since: made},
			},
		}
		if app.volume != "" {
			goal.Volumes = []string{app.volume}
		}
		for i := range app.copies {
			goal.Replicas = append(goal.Replicas, operatorapi.Replica{
				ID: fmt.Sprintf("%s-%d", app.id, i), Node: s.name, Phase: "running", Ready: true, Current: true, CreatedAt: made,
			})
		}
		switch {
		case app.id == s.broken:
			goal.State, goal.Serving = operatorapi.StateNotMet, 0
			goal.Reason = "newsletter-0 does not get ready: GET /health answers 500, wanted 200"
			goal.Replicas[0].Ready, goal.Replicas[0].Restarts = false, 3
			goal.Conditions[2] = operatorapi.Condition{Name: "available", Reason: "TooFewCopies", Message: goal.Reason, Since: made}
		case s.updates(app.id, now):
			since := now.Truncate(time.Minute).Add(40 * time.Second)
			goal.State, goal.Reason, goal.Since, goal.Serving = operatorapi.StateWorking, "shop-2 is being replaced with the new version", since, app.copies-1
			goal.Replicas[2].Current = false
		}
		goals = append(goals, goal)
	}
	for _, job := range s.jobs {
		last := now.Truncate(day).Add(2 * time.Hour)
		if last.After(now) {
			last = last.Add(-day)
		}
		view := &operatorapi.Job{Cron: job.cron, After: job.after, StartedAt: last, Succeeded: last.Add(90 * time.Second)}
		if job.cron != "" {
			view.Next = last.Add(job.next)
		}
		goals = append(goals, operatorapi.Goal{
			ID: job.id, Objective: job.objective, State: operatorapi.StateMet, Since: last, Generation: 1, AcceptedAt: now.Add(-40 * day), Job: view,
			Containers: []operatorapi.Container{{Name: "main", Image: registry + "tools:1.7.0@" + digest("tools"), MemoryMB: 256}},
		})
	}
	return goals
}

func (s *server) Overview(context.Context) (operatorapi.Overview, error) {
	now := time.Now().UTC()
	change := func(ago time.Duration, subject string, goals ...string) operatorapi.Commit {
		return operatorapi.Commit{ID: commit(subject), Subject: subject, Author: "Somebody", At: now.Add(-ago).Truncate(time.Second), Goals: goals}
	}
	commits := []operatorapi.Commit{
		change(2*time.Hour, "feat(newsletter): send in the evening", "newsletter"), change(26*time.Hour, "feat(shop): gift cards", "shop"),
		change(3*day, "fix(assistant): shorter answers", "assistant"), change(9*day, "build(deps): bump blog to 1.18.2", "blog"),
		change(12*day, "build(deps): bump metrics to v1.130.0", "metrics"),
	}
	if s.name == "south" {
		commits = []operatorapi.Commit{change(5*day, "docs: how returns work", "docs"), change(30*day, "feat(status): show the history", "status")}
	}
	overview := operatorapi.Overview{
		Version: "v0.9.0", Environment: "production", At: now, Goals: s.goals(now),
		Source: &operatorapi.Source{Repository: "git.example.com/team/servers", Branch: "main", Commit: commit("feat(newsletter): send in the evening"), ReadAt: now, Commits: commits},
	}
	node := operatorapi.Node{ID: s.name, Connected: true, CPUMillis: 4000, MemoryMB: 8192}
	for _, goal := range overview.Goals {
		for _, container := range goal.Containers {
			node.RequestedCPU += 150 * max(1, goal.Wanted)
			node.RequestedMemory += container.MemoryMB * max(1, goal.Wanted) / 2
		}
	}
	overview.Nodes = []operatorapi.Node{node}
	return overview, nil
}

func (s *server) Goal(_ context.Context, id string) (operatorapi.Detail, error) {
	now := time.Now().UTC()
	for _, goal := range s.goals(now) {
		if goal.ID != id {
			continue
		}
		detail := operatorapi.Detail{Goal: goal}
		if goal.State == operatorapi.StateNotMet {
			detail.Events = append(detail.Events, operatorapi.Event{Sequence: 901, At: goal.AcceptedAt.Add(5 * time.Minute), Type: "goal.blocked", Actor: "server", Message: goal.Reason})
		}
		if goal.State == operatorapi.StateNotMet {
			detail.Findings = []operatorapi.Finding{{Cause: "readiness probe fails", Detail: "GET /health answered 500 in the last 40 tries"}}
			detail.Suggestion = "read the output of the replica: a4s logs newsletter"
		}
		for i, event := range []struct{ kind, message string }{
			{"goal.achieved", ""}, {"action.completed", "start_allocation"}, {"action.completed", "attach_network"},
			{"action.completed", "create_allocation"}, {"action.completed", "pull_image"}, {"goal.submitted", goal.Objective},
		} {
			detail.Events = append(detail.Events, operatorapi.Event{
				Sequence: uint64(900 - i), At: goal.AcceptedAt.Add(-time.Duration(i) * 7 * time.Second), Type: event.kind, Actor: "server", Message: event.message, Target: goal.ID + "-0",
			})
		}
		return detail, nil
	}
	return operatorapi.Detail{}, &operatorapi.StatusError{Code: http.StatusNotFound, Message: "there is no such goal"}
}

// Charts draws lines that look like something.
type Charts struct{}

func wave(back string, base, height float64, phase string) [][2]float64 {
	length := map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": day, "7d": 7 * day}[back]
	sum := fnv.New32a()
	_, _ = sum.Write([]byte(phase))
	shift := float64(sum.Sum32()%628) / 100
	const steps = 240
	end := time.Now().Truncate(length / steps)
	line := make([][2]float64, 0, steps)
	for i := range steps {
		at := end.Add(-length + time.Duration(i+1)*length/steps)
		hours := float64(at.Unix()) / 3600
		value := base + height*(math.Sin(hours*math.Pi/12+shift)+0.35*math.Sin(hours*2.3+shift*2)+0.12*math.Sin(hours*17+shift))
		line = append(line, [2]float64{float64(at.Unix()), math.Round(math.Max(0, value)*100) / 100})
	}
	return line
}

func (Charts) Server(_ context.Context, server, name, back string) (metrics.Chart, error) {
	const mb = 1 << 20
	line := func(name string, base, height float64) metrics.Line {
		return metrics.Line{Name: name, Points: wave(back, base, height, server+name)}
	}
	switch name {
	case "apps":
		return metrics.Chart{Unit: "bytes", Lines: []metrics.Line{line("database-0", 1500*mb, 60*mb), line("metrics-0", 700*mb, 40*mb), line("shop-0", 310*mb, 25*mb), line("assistant-0", 160*mb, 30*mb)}}, nil
	case "waiting":
		limit := line("processors", 4, 0)
		limit.Limit = true
		return metrics.Chart{Unit: "number", Lines: []metrics.Line{line("load", 1.2, 0.6), limit}}, nil
	case "disk":
		return metrics.Chart{Unit: "speed", Lines: []metrics.Line{line("read", 0.4*mb, 0.4*mb), line("written", 2.1*mb, 1.1*mb)}}, nil
	case "models":
		return metrics.Chart{Unit: "count", Lines: []metrics.Line{line("assistant", 420000, 210000)}}, nil
	}
	return metrics.Chart{Unit: "percent", Lines: []metrics.Line{line("processor", 22, 9), line("memory", 48, 4), line("disk", 61, 0.4)}}, nil
}

func (Charts) Goal(_ context.Context, server, goal, back string) (metrics.Chart, error) {
	const mb = 1 << 20
	return metrics.Chart{Unit: "bytes", Lines: []metrics.Line{
		{Name: goal + "-0", Points: wave(back, 120*mb, 18*mb, server+goal)}, {Name: "limit", Limit: true, Points: wave(back, 256*mb, 0, "")},
	}}, nil
}

func (Charts) Query(_ context.Context, text, back string) (metrics.Chart, error) {
	return metrics.Chart{Unit: "number", Lines: []metrics.Line{
		{Name: `{host="north"}`, Points: wave(back, 30, 12, text)}, {Name: `{host="south"}`, Points: wave(back, 14, 5, text+"south")},
	}}, nil
}

// Logs invents lines.
type Logs struct{}

var said = []logs.Line{
	{Server: "north", App: "shop", Container: "shop", Text: "order 48213 paid"},
	{Server: "north", From: logs.Requests, Text: "200 GET shop.example.com/cart 14ms 198.51.100.7 Mozilla/5.0"},
	{Server: "north", App: "database", Container: "database", Text: "checkpoint complete: wrote 214 buffers (1.3%)"},
	{Server: "south", From: logs.Requests, Text: "200 GET docs.example.com/returns 3ms 203.0.113.20 Mozilla/5.0"},
	{Server: "north", App: "newsletter", Container: "newsletter", Level: "error", Text: "GET /health: the mail server does not answer: dial tcp 192.0.2.25:587: i/o timeout"},
	{Server: "north", App: "assistant", Container: "assistant", Text: "answered in 2.4s model=example/small tokens=812"},
	{Server: "south", From: logs.System, Text: "systemd[1]: Finished apt-daily.service - Daily apt download activities."},
	{Server: "north", From: logs.Requests, Level: "error", Text: "502 GET news.example.com/ 1ms 198.51.100.44 Mozilla/5.0"},
	{Server: "south", From: logs.Logins, Text: "sshd[4821]: Accepted publickey for admin from 192.0.2.61 port 50112 ssh2: ED25519"},
	{Server: "north", App: "shop", Container: "shop", Level: "warn", Text: "the payment took 4.1s, which is longer than usual"},
}

func (Logs) Lines(_ context.Context, q logs.Query) ([]logs.Line, error) {
	at := q.Before
	if at.IsZero() {
		at = time.Now().Truncate(4 * time.Second)
	}
	var lines []logs.Line
	for i := range 4000 {
		at = at.Add(-4 * time.Second)
		line := said[(int(at.Unix()/4)*7+i/9)%len(said)]
		line.At = at.UTC()
		fits := (q.Server == "" || line.Server == q.Server) && (q.App == "" || line.App == q.App) && (q.From == "" || line.From == q.From) &&
			(!q.Trouble || line.Level != "") && strings.Contains(strings.ToLower(line.Text), strings.ToLower(q.Words))
		if fits {
			lines = append(lines, line)
		}
		if len(lines) == q.Limit {
			break
		}
	}
	return lines, nil
}

func (Logs) Counts(_ context.Context, q logs.Query, steps int) ([]logs.Count, error) {
	base, height := 240.0, 80.0
	if q.Trouble || strings.Contains(q.Words, "status") {
		base, height = 14, 16
	}
	step := q.Back / time.Duration(steps)
	end := time.Now().Truncate(step)
	var counts []logs.Count
	for i := range steps {
		at := end.Add(-q.Back + time.Duration(i+1)*step)
		counts = append(counts, logs.Count{At: at, N: int(math.Max(0, base+height*math.Sin(float64(at.Unix())/float64(step.Seconds())/6)+height*0.4*math.Sin(float64(i)*1.7)))})
	}
	return counts, nil
}

// Alerts invents a few, of which one fires.
type Alerts struct{}

func (Alerts) State() alerts.State {
	now := time.Now()
	return alerts.State{SeenAt: now, Rules: []alerts.Rule{
		{Name: "AppNotAsWanted", Group: "apps", State: "firing", Severity: "warning", Query: "a4s_goal_met == 0", For: 10 * time.Minute, Checked: now,
			Summary: "{{ $labels.goal }} on {{ $labels.host }} is not as its goal says", Alerts: []alerts.Alert{{
				State: "firing", Since: now.Add(-110 * time.Minute), Value: "0", Labels: map[string]string{"host": "north", "goal": "newsletter"},
				Summary: "newsletter on north is not as its goal says", Description: "The app newsletter on north is not as its goal says. Its page has the reason.",
			}}},
		{Name: "CertificateExpires", Group: "apps", State: "inactive", Severity: "warning", Query: "(probe_ssl_earliest_cert_expiry - time()) / 86400 < 14", For: time.Hour, Checked: now, Summary: "The certificate of {{ $labels.instance }} expires in less than 14 days"},
		{Name: "BackupStale", Group: "apps", State: "inactive", Severity: "critical", Query: "time() - a4s_job_success_timestamp_seconds > 129600", For: 15 * time.Minute, Checked: now, Summary: "{{ $labels.goal }} has not succeeded for 36 hours"},
		{Name: "DiskFillingUp", Group: "machines", State: "pending", Severity: "warning", Query: "node_filesystem_avail_bytes / node_filesystem_size_bytes < 0.15", For: 10 * time.Minute, Checked: now,
			Summary: "The disk of {{ $labels.host }} is filling up", Alerts: []alerts.Alert{{
				State: "pending", Since: now.Add(-4 * time.Minute), Value: "0.14", Labels: map[string]string{"host": "south"}, Summary: "The disk of south is filling up", Description: "Only 14% of the disk of south is free.",
			}}},
	}}
}
