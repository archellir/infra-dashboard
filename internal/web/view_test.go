package web

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"

	"github.com/archellir/infra-dashboard/internal/alerts"
	"github.com/archellir/infra-dashboard/internal/fleet"
)

var discard = slog.New(slog.DiscardHandler)

var noon = time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)

// answering is a server that answers, with these goals.
func answering(name string, goals ...operatorapi.Goal) fleet.ServerState {
	return fleet.ServerState{Name: name, SeenAt: noon, Overview: operatorapi.Overview{
		Version: "v1.0.0", Environment: "production", At: noon, Goals: goals,
		Nodes: []operatorapi.Node{{ID: name, Connected: true, CPUMillis: 4000, MemoryMB: 8192, RequestedCPU: 1500, RequestedMemory: 2048}},
	}}
}

func app(id, state string) operatorapi.Goal {
	return operatorapi.Goal{ID: id, State: state, Serving: 1, Wanted: 1}
}

func TestSummary(t *testing.T) {
	silent := answering("south", app("a", operatorapi.StateMet))
	silent.Problem, silent.Since = "no route to host", noon
	never := fleet.ServerState{Name: "south", Problem: "no route to host", Since: noon}
	held := app("a", operatorapi.StateMet)
	held.Held = true
	lost := answering("north", app("a", operatorapi.StateMet))
	lost.Overview.Nodes[0].Connected = false
	refused := answering("north", app("a", operatorapi.StateMet))
	refused.Overview.Source = &operatorapi.Source{Rejected: map[string]string{"goals/b.json": "why"}, ReadAt: noon}
	for name, test := range map[string]struct {
		states      []fleet.ServerState
		class, says string
		trouble     int
	}{
		"all is well":          {[]fleet.ServerState{answering("north", app("a", operatorapi.StateMet)), answering("south", app("b", operatorapi.StateMet))}, good, "all healthy · 2 of 2", 0},
		"one is on its way":    {[]fleet.ServerState{answering("north", app("a", operatorapi.StateMet), app("b", operatorapi.StateWorking))}, busy, "changing · 1 of 2", 1},
		"a new one":            {[]fleet.ServerState{answering("north", app("a", operatorapi.StateNew))}, busy, "changing · 0 of 1", 1},
		"one is broken":        {[]fleet.ServerState{answering("north", app("a", operatorapi.StateNotMet), app("b", operatorapi.StateWorking))}, bad, "1 problem · 0 of 2", 2},
		"suspended is broken":  {[]fleet.ServerState{answering("north", app("a", operatorapi.StateSuspended), app("b", operatorapi.StateNotMet))}, bad, "2 problems · 0 of 2", 2},
		"held":                 {[]fleet.ServerState{answering("north", held)}, warn, "1 problem · 1 of 1", 1},
		"a node is away":       {[]fleet.ServerState{lost}, bad, "1 problem · 1 of 1", 1},
		"a file was refused":   {[]fleet.ServerState{refused}, bad, "1 problem · 1 of 1", 1},
		"a server is silent":   {[]fleet.ServerState{answering("north", app("a", operatorapi.StateMet)), silent}, bad, "1 problem · 2 of 2", 1},
		"none answers":         {[]fleet.ServerState{never}, bad, "no answer", 1},
		"nothing is there yet": {[]fleet.ServerState{answering("north")}, busy, "nothing runs yet", 0},
		"nobody was asked yet": {[]fleet.ServerState{{Name: "north"}}, busy, "nothing runs yet", 0},
	} {
		page := viewOverview(test.states, alerts.State{})
		if page.Class != test.class || page.Summary != test.says || len(page.Trouble) != test.trouble {
			t.Errorf("%s: %s %q with %d, not %s %q with %d", name, page.Class, page.Summary, len(page.Trouble), test.class, test.says, test.trouble)
		}
	}
}

func TestWhatIsBrokenComesFirst(t *testing.T) {
	held := app("held", operatorapi.StateMet)
	held.Held = true
	page := viewOverview([]fleet.ServerState{answering("north", app("busy", operatorapi.StateWorking), held, app("broken", operatorapi.StateNotMet))}, alerts.State{})
	var names []string
	for _, one := range page.Trouble {
		names = append(names, one.Name)
	}
	if !slices.Equal(names, []string{"broken", "held", "busy"}) {
		t.Error(names)
	}
	if page.Servers[0].Class != bad || page.Servers[0].Met != 1 || page.Servers[0].Goals != 3 {
		t.Errorf("%+v", page.Servers[0])
	}
}

func TestARepositoryThatIsAwayForAMomentIsNoTrouble(t *testing.T) {
	state := answering("north", app("a", operatorapi.StateMet))
	state.Overview.Source = &operatorapi.Source{Problem: "timeout", ReadAt: noon.Add(-2 * time.Minute)}
	if found := serverTrouble(state); len(found) != 0 {
		t.Errorf("%+v", found)
	}
	state.Overview.Source.ReadAt = noon.Add(-11 * time.Minute)
	if found := serverTrouble(state); len(found) != 1 || found[0].Class != warn {
		t.Errorf("%+v", found)
	}
}

func TestChangesOfSeveralServers(t *testing.T) {
	commit := func(id, subject string, ago time.Duration, goals ...string) operatorapi.Commit {
		return operatorapi.Commit{ID: id + strings.Repeat("0", 40-len(id)), Subject: subject, At: noon.Add(-ago), Goals: goals}
	}
	north, south := answering("north", app("a", operatorapi.StateMet), app("b", operatorapi.StateNotMet)), answering("south", app("c", operatorapi.StateMet))
	north.Overview.Source = &operatorapi.Source{Repository: "github.com/team/servers", Commits: []operatorapi.Commit{
		commit("3", "bump the database", time.Minute, "a"), commit("2", "bump the database", 2*time.Minute, "b"), commit("1", "first", time.Hour, "a", "old"),
	}}
	south.Overview.Source = &operatorapi.Source{Repository: "github.com/team/servers", Commits: []operatorapi.Commit{
		commit("3", "bump the database", time.Minute, "c"), commit("0", "bump the database", 5*time.Hour, "c"),
	}}
	page := viewOverview([]fleet.ServerState{north, south}, alerts.State{})
	if len(page.Changes) != 3 {
		t.Fatalf("%+v", page.Changes)
	}
	first := page.Changes[0]
	if len(first.Commits) != 2 || first.Commits[0].URL != "https://github.com/team/servers/commit/3"+strings.Repeat("0", 39) || first.Commits[0].Text != "3000000" {
		t.Errorf("%+v", first.Commits)
	}
	want := []chip{{"a", "/servers/north/a", good}, {"c", "/servers/south/c", good}, {"b", "/servers/north/b", bad}}
	if !slices.Equal(first.Goals, want) {
		t.Errorf("%+v", first.Goals)
	}
	if old := page.Changes[1].Goals[1]; old.Class != "gone" || old.URL != "" {
		t.Errorf("a goal that is gone: %+v", old)
	}
	// On the page of a goal: only its own, and without saying again whose they are.
	goal, _ := north.Goal("a")
	if mine := viewGoal(north, goal, operatorapi.Detail{Goal: goal}, nil).Changes; len(mine) != 2 || len(mine[0].Goals) != 0 || mine[1].Goals[0].Name != "old" {
		t.Errorf("%+v", mine)
	}
}

func TestTheListOfChangesStaysShort(t *testing.T) {
	state := answering("north")
	var goals []string
	for i := range 20 {
		goals = append(goals, string(rune('a'+i)))
	}
	source := &operatorapi.Source{}
	for i := range 40 {
		source.Commits = append(source.Commits, operatorapi.Commit{ID: strings.Repeat(string(rune('a'+i%26)), 5) + strings.Repeat("x", i), Subject: strings.Repeat("y", i+1), At: noon.Add(-time.Duration(i) * time.Hour), Goals: goals})
	}
	state.Overview.Source = source
	changes := viewOverview([]fleet.ServerState{state}, alerts.State{}).Changes
	if len(changes) != maxChanges || len(changes[0].Goals) != maxChips || changes[0].More != 20-maxChips {
		t.Errorf("%d changes, %d goals, %d more", len(changes), len(changes[0].Goals), changes[0].More)
	}
}

func TestLinks(t *testing.T) {
	for repository, want := range map[string]string{
		"github.com/team/servers":        "https://github.com/team/servers/commit/abcdef0123",
		"gitlab.com/group/team/servers":  "https://gitlab.com/group/team/servers/-/commit/abcdef0123",
		"git.example.com/team/servers":   "",
		"/srv/git/servers":               "",
		"github.com":                     "",
		`github.com/x"><script>/servers`: "https://github.com/x%22%3E%3Cscript%3E/servers/commit/abcdef0123",
	} {
		if got := commitLink(repository, "abcdef0123"); got.URL != want || got.Text != "abcdef0" {
			t.Errorf("%s: %+v", repository, got)
		}
	}
	for text, want := range map[string]link{
		"https://example.com/overview": {"example.com/overview", "https://example.com/overview"},
		"http://192.0.2.1/x/":          {"192.0.2.1/x", "http://192.0.2.1/x/"},
		"web.a4s.internal:80":          {"web.a4s.internal:80", ""},
		"javascript:alert(1)":          {"javascript:alert(1)", ""},
		"":                             {},
	} {
		if got := address(operatorapi.Goal{Address: text}); got != want {
			t.Errorf("%s: %+v", text, got)
		}
	}
}

func TestWords(t *testing.T) {
	for image, want := range map[string]string{
		"docker.io/library/postgres:17.6@sha256:abcdef0123456": "postgres 17.6",
		"ghcr.io/team/web@sha256:abcdef0123456":                "web abcdef0",
		"registry.example.com:5000/web:1.0":                    "web 1.0",
		"registry.example.com:5000/web":                        "web",
		"":                                                     "",
	} {
		if got := imageName(image); got != want {
			t.Errorf("%s: %q", image, got)
		}
	}
	for text, want := range map[string]string{
		"30 3 * * *": "daily 03:30", "0 12 * * 0": "Sunday 12:00", "5 4 1 * *": "monthly on 1, 04:05", "7 * * * *": "hourly at :07",
		"*/5 * * * *": "every 5 minutes", "0 1-5 * * *": "0 1-5 * * *", "0 0 1 1 *": "0 0 1 1 *", "15 2 * * 1-6": "15 2 * * 1-6", "x": "x", "": "",
	} {
		if got := cron(text); got != want {
			t.Errorf("%q: %q, not %q", text, got, want)
		}
	}
	for mb, want := range map[int]string{0: "0 MB", 512: "512 MB", 1024: "1 GB", 7168: "7 GB", 1536: "1.5 GB"} {
		if got := size(mb); got != want {
			t.Errorf("%d: %s", mb, got)
		}
	}
	for version, want := range map[string]string{"0.9.0+807bf8b880d2": "0.9.0", "v0.9.0": "v0.9.0", "": ""} {
		if got := release(version); got != want {
			t.Errorf("%s: %s", version, got)
		}
	}
	for millis, want := range map[int]string{0: "0", 50: "0.05", 500: "0.5", 1000: "1", 10000: "10", 2260: "2.26"} {
		if got := cores(millis); got != want {
			t.Errorf("%d: %s", millis, got)
		}
	}
}
