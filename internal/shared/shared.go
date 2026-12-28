// Package shared gives an answer to everybody who asks for the same thing at the same time.
package shared

import (
	"context"
	"sync"
	"time"
)

// Answers keeps answers for a moment. Many who look at the same page then cause one question.
type Answers[T any] struct {
	// Age is how old an answer may be, and Patience how long a question may take.
	Age, Patience time.Duration
	// Max is how many are kept. Those that are too old go first.
	Max int

	mu   sync.Mutex
	kept map[string]*answer[T]
}

// answer is complete when done is closed.
type answer[T any] struct {
	asked time.Time
	done  chan struct{}
	value T
	err   error
}

// Get returns the answer for a key, and asks if there is none that is young enough.
func (a *Answers[T]) Get(ctx context.Context, key string, ask func(ctx context.Context) (T, error)) (T, error) {
	a.mu.Lock()
	found := a.kept[key]
	if found == nil || time.Since(found.asked) >= a.Age && found.ended() {
		a.tidy()
		found = &answer[T]{asked: time.Now(), done: make(chan struct{})}
		a.kept[key] = found
		// Whoever asked first may go away, and the others still want the answer.
		go func(ctx context.Context) {
			defer close(found.done)
			ctx, cancel := context.WithTimeout(ctx, a.Patience)
			defer cancel()
			found.value, found.err = ask(ctx)
		}(context.WithoutCancel(ctx))
	}
	a.mu.Unlock()
	select {
	case <-found.done:
		return found.value, found.err
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
}

// tidy makes room. The caller holds the lock.
func (a *Answers[T]) tidy() {
	if a.kept == nil {
		a.kept = make(map[string]*answer[T])
	}
	if len(a.kept) < a.Max {
		return
	}
	for key, one := range a.kept {
		if time.Since(one.asked) >= a.Age && one.ended() {
			delete(a.kept, key)
		}
	}
	for key := range a.kept { // any of them: whoever waits for it has it in hand
		if len(a.kept) < a.Max {
			break
		}
		delete(a.kept, key)
	}
}

func (a *answer[T]) ended() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}
