package shared

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestOneQuestionForManyAndANewOneLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answers := Answers[int]{Age: 5 * time.Second, Patience: 10 * time.Second, Max: 10}
		var asked atomic.Int64
		ask := func(context.Context) (int, error) {
			time.Sleep(time.Second)
			return int(asked.Add(1)), nil
		}
		for range 20 {
			go func() {
				if got, err := answers.Get(t.Context(), "a", ask); got != 1 || err != nil {
					t.Errorf("%d %v", got, err)
				}
			}()
		}
		time.Sleep(2 * time.Second)
		if got, _ := answers.Get(t.Context(), "a", ask); got != 1 {
			t.Errorf("young enough, and asked again: %d", got)
		}
		time.Sleep(5 * time.Second)
		if got, _ := answers.Get(t.Context(), "a", ask); got != 2 {
			t.Errorf("too old: %d", got)
		}
	})
}

func TestAQuestionEndsAtSomeTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answers := Answers[int]{Age: time.Second, Patience: 10 * time.Second, Max: 10}
		begun := time.Now()
		_, err := answers.Get(t.Context(), "a", func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
		if err == nil || time.Since(begun) != 10*time.Second {
			t.Errorf("%v after %s", err, time.Since(begun))
		}
	})
}

func TestOnlySoManyAreKept(t *testing.T) {
	answers := Answers[int]{Age: time.Hour, Patience: time.Second, Max: 10}
	for i := range 100 {
		if got, err := answers.Get(t.Context(), strconv.Itoa(i), func(context.Context) (int, error) { return i, nil }); got != i || err != nil {
			t.Errorf("%d %v", got, err)
		}
	}
	if len(answers.kept) > 10 {
		t.Errorf("%d are kept", len(answers.kept))
	}
}
