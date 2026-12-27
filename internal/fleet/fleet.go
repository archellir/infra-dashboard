// Package fleet knows how the servers are. It asks each control plane every few seconds, once
// for everybody who looks, and keeps the last answer.
package fleet

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"
)

// Source is one control plane. An operatorapi.Client is one.
type Source interface {
	Overview(ctx context.Context) (operatorapi.Overview, error)
	Goal(ctx context.Context, id string) (operatorapi.Detail, error)
}

// Server is a control plane and the name it has on the page.
type Server struct {
	Name   string
	Source Source
}

// ServerState is what is known about a server.
type ServerState struct {
	Name string
	// Overview is its last answer. It is empty before the first one, and stays when the server
	// does not answer any more.
	Overview operatorapi.Overview
	// SeenAt is when that answer came. It is zero before the first one.
	SeenAt time.Time
	// Problem says why the last question got no answer, and Since when that began.
	Problem string
	Since   time.Time
}

// Goal returns a goal of the server.
func (s ServerState) Goal(id string) (operatorapi.Goal, bool) {
	for _, goal := range s.Overview.Goals {
		if goal.ID == id {
			return goal, true
		}
	}
	return operatorapi.Goal{}, false
}

// Fleet is all of the servers.
type Fleet struct {
	servers []Server
	every   time.Duration
	logger  *slog.Logger
	now     func() time.Time

	mu      sync.Mutex
	states  []ServerState
	changed chan struct{}
	details map[string]*detail
}

// detail is an answer about one goal that is given again for a moment, so that many who look
// at the same page ask the server once. The rest of it is there when done is closed.
type detail struct {
	asked time.Time
	done  chan struct{}
	value operatorapi.Detail
	err   error
}

const (
	// detailAge is how old such an answer may be.
	detailAge = 5 * time.Second
	// patience is how long a server may take.
	patience = 10 * time.Second
)

// New returns a fleet that has asked nobody yet.
func New(servers []Server, every time.Duration, logger *slog.Logger) *Fleet {
	fleet := &Fleet{
		servers: servers, every: every, logger: logger, now: time.Now,
		changed: make(chan struct{}), details: make(map[string]*detail),
	}
	for _, server := range servers {
		fleet.states = append(fleet.states, ServerState{Name: server.Name})
	}
	return fleet
}

// Run asks every server until the context ends. One that hangs does not hold up the others.
func (f *Fleet) Run(ctx context.Context) {
	var all sync.WaitGroup
	for i := range f.servers {
		all.Go(func() {
			ticker := time.NewTicker(f.every)
			defer ticker.Stop()
			for {
				f.ask(ctx, i)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	all.Wait()
}

func (f *Fleet) ask(ctx context.Context, i int) {
	asking, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	overview, err := f.servers[i].Source.Overview(asking)
	if ctx.Err() != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	state := f.states[i]
	was := state.Problem
	if err != nil {
		state.Problem = err.Error()
		if was == "" {
			state.Since = f.now()
			f.logger.Warn("a server does not answer", "server", state.Name, "error", err)
		}
	} else {
		state.Overview, state.SeenAt, state.Problem, state.Since = overview, f.now(), "", time.Time{}
		if was != "" {
			f.logger.Info("a server answers again", "server", state.Name)
		}
	}
	f.states[i] = state
	close(f.changed)
	f.changed = make(chan struct{})
}

// States returns what is known about every server, in the order of the settings, and a channel
// that is closed when there is something newer.
func (f *Fleet) States() ([]ServerState, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.states), f.changed
}

// Known reports whether there is such a goal. Only those are asked for.
func (f *Fleet) Known(server, goal string) bool {
	states, _ := f.States()
	for _, state := range states {
		if state.Name == server {
			_, known := state.Goal(goal)
			return known
		}
	}
	return false
}

// Detail returns a goal with its history.
func (f *Fleet) Detail(ctx context.Context, server, goal string) (operatorapi.Detail, error) {
	i := slices.IndexFunc(f.servers, func(s Server) bool { return s.Name == server })
	if i < 0 {
		return operatorapi.Detail{}, &operatorapi.StatusError{Code: 404, Message: "there is no such server"}
	}
	key := server + "/" + goal
	f.mu.Lock()
	kept := f.details[key]
	if kept == nil || f.now().Sub(kept.asked) >= detailAge && kept.ended() {
		// Only goals that exist get here, so this holds as many as there ever were.
		kept = &detail{asked: f.now(), done: make(chan struct{})}
		f.details[key] = kept
		// Whoever asked first may go away, and the others still want the answer.
		go func(ctx context.Context) {
			defer close(kept.done)
			ctx, cancel := context.WithTimeout(ctx, patience)
			defer cancel()
			kept.value, kept.err = f.servers[i].Source.Goal(ctx, goal)
		}(context.WithoutCancel(ctx))
	}
	f.mu.Unlock()
	select {
	case <-kept.done:
		return kept.value, kept.err
	case <-ctx.Done():
		return operatorapi.Detail{}, ctx.Err()
	}
}

func (d *detail) ended() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}
