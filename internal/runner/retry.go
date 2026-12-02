package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// errCantStart marks infrastructure errors that would happen again on a
// retry, like an image that doesn't exist. Retrying those just wastes time.
var errCantStart = errors.New("can't start")

// retrying is a Runner that reruns a trial with the same seed when it hits an
// infrastructure error, see WithRetries.
type retrying struct {
	r        Runner
	attempts int
	log      io.Writer
}

// WithRetries reruns a trial up to attempts times in total when it fails for
// a reason that isn't the tests', like a pod getting evicted or a node going
// away. On a cluster that's normal, and without retries each one would be a
// lost trial: the run would have fewer results, so less chance of catching a
// rare flaky test. Timeouts aren't retried, since a hang is a result.
//
// Timing.Total is the whole trial including retries, the cost a run paid.
func WithRetries(r Runner, attempts int, log io.Writer) Runner {
	if attempts < 1 {
		attempts = 1
	}
	if log == nil {
		log = io.Discard
	}
	return &retrying{r: r, attempts: attempts, log: log}
}

func (w *retrying) Run(ctx context.Context, t Trial) TrialResult {
	start := time.Now()
	for i := 1; ; i++ {
		res := w.r.Run(ctx, t)
		res.Attempts = i
		res.Timing.Total = time.Since(start)
		if res.Err == nil || i >= w.attempts || ctx.Err() != nil || errors.Is(res.Err, errCantStart) {
			return res
		}
		fmt.Fprintf(w.log, "\n  trial %d: retrying after an infrastructure error: %v\n", t.ID, res.Err)
	}
}
