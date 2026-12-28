package web

import (
	"slices"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"
)

// told makes events from the oldest to the newest, one second apart unless a time is there,
// and returns the history in the same order.
func told(generation uint64, events ...operatorapi.Event) []string {
	at := noon
	for i := range events {
		if events[i].At.IsZero() {
			at = at.Add(time.Second)
		} else {
			at = events[i].At
		}
		events[i].At = at
	}
	slices.Reverse(events)
	lines := history(events, generation)
	slices.Reverse(lines)
	var said []string
	for _, line := range lines {
		said = append(said, line.What+"|"+line.Text+"|"+line.Steps+"|"+line.Class)
	}
	return said
}

func TestHistory(t *testing.T) {
	event := func(kind, message string) operatorapi.Event {
		return operatorapi.Event{Type: kind, Actor: "git", Message: message}
	}
	later := func(event operatorapi.Event, after time.Duration) operatorapi.Event {
		event.At = noon.Add(after)
		return event
	}
	for name, test := range map[string]struct {
		events []operatorapi.Event
		want   []string
	}{
		"a deployment": {[]operatorapi.Event{
			event("goal.submitted", "Serve"), event("goal.accepted", "Serve"), event("proposal.created", "x"), event("action.dispatched", "pull_image"),
			event("action.completed", "pull_image"), event("action.completed", "create_allocation"), event("action.completed", "create_allocation"),
			event("action.completed", "fly_away"), event("observation.recorded", "allocation.ready"), event("goal.achieved", "verified"),
			event("goal.accepted", "Serve"), event("goal.achieved", "verified"),
		}, []string{"deployed|version 5, met after 9s|image pulled, created, fly away|good"}},
		"a repair": {[]operatorapi.Event{
			event("action.completed", "stop_allocation"), event("action.completed", "start_allocation"), event("goal.achieved", ""),
		}, []string{"repaired|met after 2s|stopped, started|good"}},
		"nothing to do": {[]operatorapi.Event{event("goal.accepted", ""), event("goal.achieved", ""), event("goal.accepted", ""), event("goal.achieved", "")}, nil},
		"it fails and says so once": {[]operatorapi.Event{
			event("goal.submitted", ""), event("action.completed", "pull_image"), event("goal.blocked", "no room"), event("goal.accepted", ""), event("goal.blocked", "no room"),
			event("goal.blocked", "no memory"), event("proposal.denied", "not allowed"),
		}, []string{"deployed|version 5|image pulled|", "blocked|no room||bad", "blocked|no memory||bad", "denied|not allowed||warn"}},
		"versions count up": {[]operatorapi.Event{
			event("goal.submitted", ""), event("goal.submitted", ""), {Type: "goal.submitted", Actor: "operator:ops"},
		}, []string{"deployed|version 3||", "deployed|version 4||", "deployed|version 5, by operator:ops||"}},
		"long apart": {[]operatorapi.Event{
			event("action.completed", "stop_allocation"), later(event("action.completed", "start_allocation"), time.Hour), later(event("goal.achieved", ""), 5*time.Hour),
		}, []string{"repaired||stopped|", "repaired||started|"}},
		"its end": {[]operatorapi.Event{event("goal.leaving", "its file is gone")}, []string{"leaving|its file is gone||warn"}},
	} {
		if got := told(5, test.events...); !slices.Equal(got, test.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, test.want)
		}
	}
	if got := told(0, operatorapi.Event{Type: "goal.submitted"}); len(got) != 1 {
		t.Errorf("without a version: %q", got)
	}
}
