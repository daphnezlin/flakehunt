package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
)

// flakyInfra fails with err for the first n runs of each trial, then works.
type flakyInfra struct {
	n    int
	err  error
	runs map[int]int
}

func (f *flakyInfra) Run(ctx context.Context, t Trial) TrialResult {
	f.runs[t.ID]++
	if f.runs[t.ID] <= f.n {
		return TrialResult{Trial: t, Err: f.err}
	}
	return TrialResult{Trial: t, Tests: []TestOutcome{{Name: "m::ok"}}}
}

func TestWithRetries(t *testing.T) {
	evicted := errors.New("pod failed (Evicted)")
	cases := []struct {
		name     string
		n        int
		err      error
		attempts int
		ok       bool
	}{
		{name: "works first time", n: 0, err: evicted, attempts: 1, ok: true},
		{name: "evicted once", n: 1, err: evicted, attempts: 2, ok: true},
		{name: "keeps failing", n: 5, err: evicted, attempts: 3, ok: false},
		// an image that doesn't exist won't appear on a retry
		{name: "can't start", n: 5, err: fmt.Errorf("pod %w (ErrImagePull in tests)", errCantStart), attempts: 1, ok: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inner := &flakyInfra{n: c.n, err: c.err, runs: map[int]int{}}
			res := WithRetries(inner, 3, io.Discard).Run(context.Background(), Trial{ID: 4, Seed: 9})
			if res.Attempts != c.attempts || inner.runs[4] != c.attempts || (res.Err == nil) != c.ok {
				t.Errorf("attempts %d, runs %d, err %v", res.Attempts, inner.runs[4], res.Err)
			}
			if res.Trial.Seed != 9 {
				t.Errorf("seed changed: %d", res.Trial.Seed)
			}
		})
	}
}

// a timeout is a result, not an infrastructure problem
func TestRetriesLeaveTimeoutsAlone(t *testing.T) {
	runs := 0
	r := runnerFunc(func(ctx context.Context, tr Trial) TrialResult {
		runs++
		return TrialResult{Trial: tr, TimedOut: true}
	})
	if res := WithRetries(r, 3, nil).Run(context.Background(), Trial{ID: 1}); !res.TimedOut || runs != 1 {
		t.Errorf("runs %d", runs)
	}
}

type runnerFunc func(ctx context.Context, t Trial) TrialResult

func (f runnerFunc) Run(ctx context.Context, t Trial) TrialResult { return f(ctx, t) }
