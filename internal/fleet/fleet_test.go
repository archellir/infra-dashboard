package fleet

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"
)

type source struct {
	overview func(ctx context.Context) (operatorapi.Overview, error)
	asked    atomic.Int64
	wait     time.Duration
}

func (s *source) Overview(ctx context.Context) (operatorapi.Overview, error) { return s.overview(ctx) }

func (s *source) Goal(ctx context.Context, id string) (operatorapi.Detail, error) {
	s.asked.Add(1)
	select {
	case <-time.After(s.wait):
	case <-ctx.Done():
		return operatorapi.Detail{}, ctx.Err()
	}
	return operatorapi.Detail{Goal: operatorapi.Goal{ID: id}}, nil
}

func says(goals ...string) func(context.Context) (operatorapi.Overview, error) {
	return func(context.Context) (operatorapi.Overview, error) {
		var overview operatorapi.Overview
		for _, id := range goals {
			overview.Goals = append(overview.Goals, operatorapi.Goal{ID: id})
		}
		return overview, nil
	}
}

func hangs(ctx context.Context) (operatorapi.Overview, error) {
	<-ctx.Done()
	return operatorapi.Overview{}, ctx.Err()
}

func TestOneThatHangsDoesNotHoldUpTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fleet := New([]Server{{"slow", &source{overview: hangs}}, {"quick", &source{overview: says("web")}}}, time.Second, slog.New(slog.DiscardHandler))
		go fleet.Run(t.Context())
		time.Sleep(3500 * time.Millisecond)
		states, _ := fleet.States()
		if !states[0].SeenAt.IsZero() || states[0].Problem != "" || time.Since(states[1].SeenAt) > time.Second {
			t.Errorf("%+v", states)
		}
		time.Sleep(patience)
		if states, _ = fleet.States(); states[0].Problem == "" || states[0].Name != "slow" {
			t.Errorf("%+v", states[0])
		}
	})
}

func TestTheLastAnswerStays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var away atomic.Bool
		one := &source{overview: func(ctx context.Context) (operatorapi.Overview, error) {
			if away.Load() {
				return operatorapi.Overview{}, errors.New("no route")
			}
			return says("web")(ctx)
		}}
		fleet := New([]Server{{"north", one}}, time.Second, slog.New(slog.DiscardHandler))
		go fleet.Run(t.Context())
		time.Sleep(1500 * time.Millisecond)
		states, changed := fleet.States()
		seen := states[0].SeenAt
		away.Store(true)
		<-changed
		time.Sleep(5 * time.Second)
		states, _ = fleet.States()
		if _, there := states[0].Goal("web"); !there || !states[0].SeenAt.Equal(seen) || states[0].Problem != "no route" || time.Since(states[0].Since) < 4*time.Second {
			t.Errorf("%+v", states[0])
		}
		if !fleet.Known("north", "web") || fleet.Known("north", "none") || fleet.Known("none", "web") {
			t.Error("what is known")
		}
		away.Store(false)
		time.Sleep(1500 * time.Millisecond)
		if states, _ = fleet.States(); states[0].Problem != "" || !states[0].Since.IsZero() || !states[0].SeenAt.After(seen) {
			t.Errorf("%+v", states[0])
		}
	})
}

func TestManyWhoLookAskOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		one := &source{overview: says("web"), wait: time.Second}
		fleet := New([]Server{{"north", one}}, time.Second, slog.New(slog.DiscardHandler))
		// The first one goes away before the answer is there.
		impatient, leave := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer leave()
		var all sync.WaitGroup
		for i := range 20 {
			all.Go(func() {
				ctx := t.Context()
				if i == 0 {
					ctx = impatient
				} else {
					time.Sleep(10 * time.Millisecond)
				}
				begun := time.Now()
				detail, err := fleet.Detail(ctx, "north", "web")
				if i == 0 {
					if !errors.Is(err, context.DeadlineExceeded) || time.Since(begun) > 200*time.Millisecond {
						t.Errorf("who leaves waits %s: %v", time.Since(begun), err)
					}
				} else if err != nil || detail.Goal.ID != "web" {
					t.Errorf("%+v %v", detail, err)
				}
			})
		}
		all.Wait()
		if asked := one.asked.Load(); asked != 1 {
			t.Errorf("asked %d times", asked)
		}
		time.Sleep(detailAge)
		if _, err := fleet.Detail(t.Context(), "north", "web"); err != nil || one.asked.Load() != 2 {
			t.Errorf("%v, asked %d times", err, one.asked.Load())
		}
		if _, err := fleet.Detail(t.Context(), "none", "web"); err == nil {
			t.Error("a server that is not there")
		}
	})
}
