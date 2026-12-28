package web

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"

	"github.com/archellir/infra-dashboard/internal/alerts"
	"github.com/archellir/infra-dashboard/internal/fleet"
)

// How something is. The words are classes of the style sheet as well.
const (
	good = "good"
	busy = "busy"
	warn = "warn"
	bad  = "bad"
)

// overview is all that the first page shows.
type overview struct {
	Class   string
	Summary string
	Several bool // more than one server, so each line says which one
	Servers []serverCard
	Trouble []trouble
	Apps    []row
	Jobs    []row
	Changes []change
}

type serverCard struct {
	// Class is how what runs there is, and StateClass whether the server answers.
	Name, Class, State, StateClass string
	Version                        string
	Test                           bool
	Met, Goals                     int
	Commit                         link
	Processor, Memory              share
	Nodes                          int
	SeenAt                         time.Time
	// Stale says that all of this is from before it stopped answering.
	Stale bool
	// Unknown says that it never answered.
	Unknown bool
}

// share is how much of something is asked for.
type share struct {
	Percent int
	Text    string
}

type link struct{ Text, URL string }

type trouble struct {
	Class, Server, Name, URL, Reason string
	Since                            time.Time
}

type row struct {
	Class, State, Server, Name, URL string
	Objective                       string
	Address                         link
	Copies                          string
	Short                           bool // fewer replicas serve than it wants
	Image                           string
	More                            int // containers besides the first
	Since                           time.Time
	When                            string
	Next, Last                      time.Time
	Running                         bool
}

// change is one or more commits that say the same, and what they were for.
type change struct {
	At      time.Time
	Subject string
	Commits []link
	Goals   []chip
	More    int
}

type chip struct{ Name, URL, Class string }

const (
	// maxChanges and maxChips keep the list short enough to read.
	maxChanges, maxChips = 12, 6
	// together is how far apart commits with the same subject may be to be one change.
	together = 10 * time.Minute
	// sourcePatience is how long a repository may be silent before that is worth a word.
	sourcePatience = 10 * time.Minute
)

// class says how a goal is.
func class(goal operatorapi.Goal) string {
	switch goal.State {
	case operatorapi.StateMet:
		if goal.Held {
			return warn
		}
		return good
	case operatorapi.StateNotMet, operatorapi.StateSuspended:
		return bad
	}
	return busy
}

// order is from the best to the worst.
var order = []string{good, busy, warn, bad}

func worse(a, b string) string {
	if slices.Index(order, b) > slices.Index(order, a) {
		return b
	}
	return a
}

func viewOverview(states []fleet.ServerState, known alerts.State) overview {
	page := overview{Class: good, Several: len(states) > 1}
	met, goals, silent := 0, 0, 0
	changes := newChanges()
	for _, state := range states {
		card := viewServer(state)
		page.Servers = append(page.Servers, card)
		met, goals = met+card.Met, goals+card.Goals
		if state.Problem != "" {
			silent++
			page.Trouble = append(page.Trouble, trouble{Class: bad, Server: state.Name, Name: "does not answer", Reason: state.Problem, Since: state.Since})
		}
		found := serverTrouble(state)
		for _, goal := range state.Overview.Goals {
			line := viewRow(state.Name, goal)
			if goal.Job != nil {
				page.Jobs = append(page.Jobs, line)
			} else {
				page.Apps = append(page.Apps, line)
			}
			if line.Class == good {
				continue
			}
			reason := cmp.Or(goal.Reason, goal.State)
			if goal.Held && goal.State == operatorapi.StateMet {
				reason = "its file is gone from the repository, and it goes on until an operator approves its end"
			}
			found = append(found, trouble{Class: line.Class, Server: state.Name, Name: goal.ID, URL: line.URL, Reason: reason, Since: goal.Since})
		}
		page.Trouble = append(page.Trouble, found...)
		changes.add(state)
	}
	page.Trouble = append(page.Trouble, alertTrouble(known, page.Trouble)...)
	for _, one := range page.Trouble {
		page.Class = worse(page.Class, one.Class)
	}
	// What is broken comes before what is only on its way.
	slices.SortStableFunc(page.Trouble, func(a, b trouble) int {
		return slices.Index(order, b.Class) - slices.Index(order, a.Class)
	})
	page.Changes = changes.list()
	switch {
	case len(states) == silent:
		page.Summary = "no answer"
	case goals == 0 && page.Class == good:
		page.Class, page.Summary = busy, "nothing runs yet"
	case page.Class == good:
		page.Summary = "all healthy"
	case page.Class == busy:
		page.Summary = "changing"
	default:
		count := 0
		for _, one := range page.Trouble {
			if one.Class != busy {
				count++
			}
		}
		page.Summary = plural(count, "problem")
	}
	if goals > 0 {
		page.Summary += fmt.Sprintf(" · %d of %d", met, goals)
	}
	return page
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// alertTrouble is what alerts say, besides what is said already.
func alertTrouble(known alerts.State, said []trouble) []trouble {
	var found []trouble
	if known.Problem != "" {
		found = append(found, trouble{Class: warn, Name: "alerts", URL: "/alerts", Reason: "nobody knows whether one fires: " + known.Problem, Since: known.SeenAt})
	}
	for _, rule := range known.Rules {
		if rule.Severity != "warning" && rule.Severity != "critical" {
			continue
		}
		for _, alert := range rule.Alerts {
			if alert.State != "firing" {
				continue
			}
			server, goal := cmp.Or(alert.Labels["host"], alert.Labels["instance"]), alert.Labels["goal"]
			if goal != "" && slices.ContainsFunc(said, func(one trouble) bool { return one.Server == server && one.Name == goal }) {
				continue
			}
			one := trouble{Class: warn, Server: server, Name: rule.Name, URL: alertURL(rule.Name), Reason: cmp.Or(alert.Summary, alert.Description), Since: alert.Since}
			if rule.Severity == "critical" {
				one.Class = bad
			}
			found = append(found, one)
		}
	}
	return found
}

// serverTrouble is what is wrong with a server that answers, besides its goals.
func serverTrouble(state fleet.ServerState) []trouble {
	var found []trouble
	add := func(class, name, reason string, since time.Time) {
		found = append(found, trouble{Class: class, Server: state.Name, Name: name, Reason: reason, Since: since})
	}
	for _, node := range state.Overview.Nodes {
		switch {
		case !node.Connected:
			add(bad, "node "+node.ID, "it is not connected to its control plane. What runs there goes on, and nobody repairs it", time.Time{})
		case node.Cordoned:
			add(warn, "node "+node.ID, "it is cordoned and gets nothing new", time.Time{})
		}
	}
	source := state.Overview.Source
	if source == nil {
		return found
	}
	if source.Problem != "" && state.Overview.At.Sub(source.ReadAt) > sourcePatience {
		add(warn, "repository", source.Problem, source.ReadAt)
	}
	files := make([]string, 0, len(source.Rejected))
	for file := range source.Rejected {
		files = append(files, file)
	}
	slices.Sort(files)
	for _, file := range files {
		add(bad, file, "refused: "+source.Rejected[file], time.Time{})
	}
	return found
}

func viewServer(state fleet.ServerState) serverCard {
	seen := state.Overview
	card := serverCard{
		Name: state.Name, Class: good, State: "online", StateClass: good, Version: release(seen.Version), Test: seen.Environment == "test",
		Goals: len(seen.Goals), Nodes: len(seen.Nodes), SeenAt: state.SeenAt, Unknown: state.SeenAt.IsZero(), Stale: state.Problem != "" && !state.SeenAt.IsZero(),
	}
	for _, goal := range seen.Goals {
		if goal.State == operatorapi.StateMet {
			card.Met++
		}
		card.Class = worse(card.Class, class(goal))
	}
	for _, one := range serverTrouble(state) {
		card.Class = worse(card.Class, one.Class)
	}
	if source := seen.Source; source != nil && source.Commit != "" {
		card.Commit = commitLink(source.Repository, source.Commit)
	}
	var cpu, cpuAll, memory, memoryAll int
	for _, node := range seen.Nodes {
		cpu, cpuAll = cpu+node.RequestedCPU, cpuAll+node.CPUMillis
		memory, memoryAll = memory+node.RequestedMemory, memoryAll+node.MemoryMB
	}
	card.Processor = share{percent(cpu, cpuAll), fmt.Sprintf("%s of %s CPU reserved", cores(cpu), cores(cpuAll))}
	card.Memory = share{percent(memory, memoryAll), fmt.Sprintf("%s of %s reserved", size(memory), size(memoryAll))}
	switch {
	case state.Problem != "":
		card.Class, card.State, card.StateClass = bad, "no answer", bad
	case state.SeenAt.IsZero():
		card.Class, card.State, card.StateClass = busy, "asking", busy
	}
	return card
}

// release is a version without the commit it was built from.
func release(version string) string {
	short, _, _ := strings.Cut(version, "+")
	return short
}

func percent(part, all int) int {
	if all <= 0 {
		return 0
	}
	return min(100, part*100/all)
}

func cores(millis int) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", float64(millis)/1000), "0"), ".")
}

func size(mb int) string {
	if mb < 1024 {
		return fmt.Sprintf("%d MB", mb)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(mb)/1024), ".0") + " GB"
}

func goalURL(server, goal string) string {
	return "/servers/" + url.PathEscape(server) + "/" + url.PathEscape(goal)
}

func viewRow(server string, goal operatorapi.Goal) row {
	line := row{
		Class: class(goal), State: goal.State, Server: server, Name: goal.ID, URL: goalURL(server, goal.ID),
		Objective: goal.Objective, Copies: fmt.Sprintf("%d/%d", goal.Serving, goal.Wanted), Short: goal.Serving < goal.Wanted, Address: address(goal),
	}
	if len(goal.Containers) > 0 {
		line.Image, line.More = imageName(goal.Containers[0].Image), len(goal.Containers)-1
	}
	// Since when the newest replica runs, which is when it was last deployed.
	for _, replica := range goal.Replicas {
		if replica.CreatedAt.After(line.Since) {
			line.Since = replica.CreatedAt
		}
	}
	if job := goal.Job; job != nil {
		line.When, line.Next, line.Last, line.Running = when(job), job.Next, job.Succeeded, job.Running
	}
	return line
}

func when(job *operatorapi.Job) string {
	switch {
	case job.After != "":
		return "after " + job.After
	case job.Once:
		return "once"
	}
	return cron(job.Cron)
}

// cron says the usual schedules in words, and leaves the others as they are.
func cron(text string) string {
	fields := strings.Fields(text)
	if len(fields) != 5 {
		return text
	}
	minute, hour, day, month, weekday := fields[0], fields[1], fields[2], fields[3], fields[4]
	number := func(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }
	at := ""
	if number(minute) && number(hour) {
		at = fmt.Sprintf("%s:%s", minuteOf(hour), minuteOf(minute))
	}
	days := []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	switch {
	case at != "" && day == "*" && month == "*" && weekday == "*":
		return "daily " + at
	case at != "" && day == "*" && month == "*" && len(weekday) == 1 && weekday >= "0" && weekday <= "6":
		return days[weekday[0]-'0'] + " " + at
	case at != "" && number(day) && month == "*" && weekday == "*":
		return "monthly on " + day + ", " + at
	case number(minute) && hour == "*" && day == "*" && month == "*" && weekday == "*":
		return "hourly at :" + minuteOf(minute)
	case strings.HasPrefix(minute, "*/") && number(minute[2:]) && hour == "*" && day == "*" && month == "*" && weekday == "*":
		return "every " + minute[2:] + " minutes"
	}
	return text
}

func minuteOf(number string) string {
	if len(number) == 1 {
		return "0" + number
	}
	return number
}

// address is a link only for what a browser can open.
func address(goal operatorapi.Goal) link {
	if strings.HasPrefix(goal.Address, "https://") || strings.HasPrefix(goal.Address, "http://") {
		text := goal.Address[strings.Index(goal.Address, "://")+3:]
		return link{Text: strings.TrimSuffix(text, "/"), URL: goal.Address}
	}
	return link{Text: goal.Address}
}

// imageName is the last part of an image and its version, or the start of its digest.
func imageName(image string) string {
	name, digest, _ := strings.Cut(image, "@")
	name = name[strings.LastIndex(name, "/")+1:]
	name, version, tagged := strings.Cut(name, ":")
	if !tagged {
		version = shortDigest(digest)
	}
	return strings.TrimSpace(name + " " + version)
}

func shortDigest(digest string) string {
	_, hash, _ := strings.Cut(digest, ":")
	return hash[:min(len(hash), 7)]
}

// commitLink leads to a commit where the address of the repository says how.
func commitLink(repository, commit string) link {
	short := link{Text: commit[:min(len(commit), 7)]}
	host, path, _ := strings.Cut(repository, "/")
	between := map[string]string{"github.com": "/commit/", "codeberg.org": "/commit/", "gitlab.com": "/-/commit/", "bitbucket.org": "/commits/"}[host]
	if between != "" && path != "" {
		short.URL = (&url.URL{Scheme: "https", Host: host, Path: "/" + path + between + commit}).String()
	}
	return short
}

// changes puts the commits of all servers together. Servers often read the same repository, so
// one commit can be there several times, each time with the goals of another server.
type changes struct {
	byID  map[string]*found
	order []*found
}

type found struct {
	commit operatorapi.Commit
	link   link
	goals  []chip
}

func newChanges() *changes { return &changes{byID: make(map[string]*found)} }

func (c *changes) add(state fleet.ServerState) {
	source := state.Overview.Source
	if source == nil {
		return
	}
	for _, commit := range source.Commits {
		one := c.byID[commit.ID]
		if one == nil {
			one = &found{commit: commit, link: commitLink(source.Repository, commit.ID)}
			c.byID[commit.ID] = one
			c.order = append(c.order, one)
		}
		for _, id := range commit.Goals {
			chip := chip{Name: id, Class: "gone"}
			if goal, there := state.Goal(id); there {
				chip.URL, chip.Class = goalURL(state.Name, id), class(goal)
			}
			one.goals = append(one.goals, chip)
		}
	}
}

func (c *changes) list() []change {
	// The order of the repository stays where the time is the same.
	slices.SortStableFunc(c.order, func(a, b *found) int { return b.commit.At.Compare(a.commit.At) })
	var all []change
	for _, one := range c.order {
		if last := len(all) - 1; last >= 0 && all[last].Subject == one.commit.Subject && all[last].At.Sub(one.commit.At) < together {
			all[last].take(one)
			continue
		}
		if len(all) == maxChanges {
			break
		}
		next := change{At: one.commit.At, Subject: one.commit.Subject}
		next.take(one)
		all = append(all, next)
	}
	for i := range all {
		if more := len(all[i].Goals) - maxChips; more > 0 {
			all[i].Goals, all[i].More = all[i].Goals[:maxChips], more
		}
	}
	return all
}

func (c *change) take(one *found) {
	c.Commits = append(c.Commits, one.link)
	for _, chip := range one.goals {
		if !slices.Contains(c.Goals, chip) {
			c.Goals = append(c.Goals, chip)
		}
	}
}

// goalPage is all that the page of one goal shows.
type goalPage struct {
	Server     string
	Row        row
	Goal       operatorapi.Goal
	Since      time.Time
	Containers []containerLine
	Findings   []operatorapi.Finding
	Suggestion string
	Changes    []change
	History    []entry
	// Problem says why there is no history, and Stale that the server does not answer.
	Problem string
	Stale   time.Time
	Charts  bool
	// HasLogs says that there are logs, Lines are the newest ones, and LogURL has all of them.
	HasLogs      bool
	Lines        []logLine
	LinesProblem string
	LogURL       string
}

type containerLine struct {
	Name, Image, Version, Digest string
	Processor, Memory            string
}

func viewGoal(state fleet.ServerState, goal operatorapi.Goal, detail operatorapi.Detail, problem error) goalPage {
	page := goalPage{
		Server: state.Name, Row: viewRow(state.Name, goal), Goal: goal, Since: goal.Since,
		Findings: detail.Findings, Suggestion: detail.Suggestion,
	}
	if state.Problem != "" {
		page.Stale = state.SeenAt
	}
	if problem != nil {
		page.Problem = problem.Error()
	}
	for _, container := range goal.Containers {
		name, digest, _ := strings.Cut(container.Image, "@")
		line := containerLine{Name: cmp.Or(container.Name, goal.ID), Image: name, Digest: shortDigest(digest), Processor: "no limit", Memory: "no limit"}
		if slash, colon := strings.LastIndex(name, "/"), strings.LastIndex(name, ":"); colon > slash {
			line.Image, line.Version = name[:colon], name[colon+1:]
		}
		if container.CPUMillis > 0 {
			line.Processor = cores(container.CPUMillis) + " CPU"
		}
		if container.MemoryMB > 0 {
			line.Memory = size(container.MemoryMB)
		}
		page.Containers = append(page.Containers, line)
	}
	page.History = history(detail.Events, goal.Generation)
	mine := newChanges()
	mine.add(state)
	mine.order = slices.DeleteFunc(mine.order, func(one *found) bool { return !slices.Contains(one.commit.Goals, goal.ID) })
	page.Changes = mine.list()
	for i, change := range page.Changes {
		// Whose page this is, everybody knows.
		page.Changes[i].Goals = slices.DeleteFunc(change.Goals, func(chip chip) bool { return chip.Name == goal.ID })
	}
	return page
}
