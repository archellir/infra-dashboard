package web

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"
)

// entry is one line of the history of a goal, as a person would tell it.
type entry struct {
	At                       time.Time
	Class, What, Text, Steps string
}

// steps are the actions of a4s in short. The others are said as they are.
var steps = map[string]string{
	"pull_image": "image pulled", "create_allocation": "created", "start_allocation": "started", "stop_allocation": "stopped",
	"delete_allocation": "deleted", "attach_volume": "data attached", "detach_volume": "data detached", "mount_secret": "secrets there",
	"attach_network": "network there", "publish_route": "route open", "remove_route": "route closed", "restart_allocation": "restarted",
	"apply_policy": "network rules set", "create_volume": "place for data made", "lookup_image": "image found", "publish_zone": "names told",
}

// longGap is when what follows is no longer the same piece of work.
const longGap = 10 * time.Minute

// history puts the events of a4s together. Each step of a deployment is an event there, and
// so is each time that a goal was looked at and nothing had to be done.
func history(events []operatorapi.Event, generation uint64) []entry {
	var all []entry
	var work *entry // what is being done, until the goal is met
	var last time.Time
	// The version of the oldest event. Each new document since then counts one up.
	version := generation
	for _, event := range events {
		if event.Type == "goal.submitted" && version > 0 {
			version--
		}
	}
	finish := func() {
		if work != nil && (work.What != "" || work.Steps != "") {
			work.What = cmp.Or(work.What, "repaired")
			all = append(all, *work)
		}
		work = nil
	}
	begin := func(at time.Time) {
		if work != nil && at.Sub(last) > longGap {
			finish()
		}
		if work == nil {
			work = &entry{At: at}
		}
		last = at
	}
	add := func(event operatorapi.Event, class, what string) {
		// What repeats itself is said once, with the time it began.
		if before := len(all) - 1; work == nil && before >= 0 && all[before].What == what && all[before].Text == event.Message {
			return
		}
		finish()
		all = append(all, entry{At: event.At, Class: class, What: what, Text: event.Message})
	}
	for _, event := range slices.Backward(events) {
		switch event.Type {
		case "goal.submitted":
			version++
			finish()
			begin(event.At)
			work.What, work.Text = "deployed", fmt.Sprintf("version %d", version)
			if who, _, _ := strings.Cut(event.Actor, ":"); who == "operator" {
				work.Text += ", by " + event.Actor
			}
		case "action.completed":
			begin(event.At)
			said := cmp.Or(steps[event.Message], steps[event.Kind], strings.ReplaceAll(cmp.Or(event.Message, event.Kind), "_", " "))
			if !strings.HasSuffix(", "+work.Steps, ", "+said) {
				work.Steps = strings.TrimPrefix(work.Steps+", "+said, ", ")
			}
		case "goal.achieved":
			if work != nil && event.At.Sub(last) <= longGap {
				work.Class = good
				if took := event.At.Sub(work.At).Round(time.Second); took > 0 && work.Text != "" {
					work.Text += ", met after " + took.String()
				} else if took > 0 {
					work.Text = "met after " + took.String()
				}
			}
			finish()
		case "goal.blocked":
			add(event, bad, "blocked")
		case "proposal.denied":
			add(event, warn, "denied")
		case "goal.withdrawn", "goal.leaving":
			add(event, warn, strings.TrimPrefix(event.Type, "goal."))
		}
	}
	finish()
	slices.Reverse(all)
	return all
}
