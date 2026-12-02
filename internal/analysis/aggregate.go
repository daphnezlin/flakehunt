package analysis

import (
	"github.com/daphnezlin/flakehunt/internal/runner"
	"sort"
)

type Count struct {
	Runs     int
	Failures int
}

func (c Count) Rate() float64 {
	if c.Runs == 0 {
		return 0
	}
	return float64(c.Failures) / float64(c.Runs)
}

type TestStats struct {
	Name string
	Count
	ByCPU     map[float64]*Count
	ByLatency map[float64]*Count // keyed by latency ms

	// the same counts split by kind of trial: "" for full-suite trials,
	// "focus" for trials of just a few tests. the trend test compares
	// conditions within each kind
	StrataCPU     map[string]map[float64]*Count
	StrataLatency map[string]map[float64]*Count
	Failing       []runner.Trial // trials where it failed, for repro commands
	Hangs         int            // failures that were the per-test timeout
	Skips         int            // runs where it skipped, counted as passes
	// failures that were an exception in a background thread (see threadException)
	ThreadExceptions int
	Unraisables      int                    // failures from an unraisable exception (see unraisable)
	errors           map[string]*ErrorGroup // keyed by errorKey
	threadOwners     map[string]int         // see addThread
	threadWhere      string
	threadCode       map[string]int // where each thread's code is, for threads no test owns

	// every test's result from the first failing trial, in the order they ran.
	// the polluter search needs to know what ran before it
	FirstFailure []runner.TestOutcome
}

// passed and failed on the same code
func (s TestStats) Flaky() bool { return s.Failures > 0 && s.Failures < s.Runs }

// Aggregate is only touched by one goroutine, so no locks.
type Aggregate struct {
	Tests      map[string]*TestStats
	Trials     int
	InfraFails int
	Timeouts   int

	// trials where a test skipped before it ever passed or failed. A skip
	// counts as a run that didn't fail, but a test that skips every run tells
	// us nothing, so it only gets stats once it actually runs
	skipped map[string][]runner.Trial
}

func NewAggregate() *Aggregate {
	return &Aggregate{Tests: map[string]*TestStats{}, skipped: map[string][]runner.Trial{}}
}

func (a *Aggregate) Add(res runner.TrialResult) {
	a.Trials++
	switch {
	case res.TimedOut:
		a.Timeouts++
		return
	case res.Err != nil:
		a.InfraFails++
		return
	}
	for _, o := range res.Tests {
		s := a.Tests[o.Name]
		if s == nil {
			if o.Skip {
				a.skipped[o.Name] = append(a.skipped[o.Name], res.Trial)
				continue
			}
			s = &TestStats{Name: o.Name, ByCPU: map[float64]*Count{}, ByLatency: map[float64]*Count{},
				StrataCPU: map[string]map[float64]*Count{}, StrataLatency: map[string]map[float64]*Count{}}
			a.Tests[o.Name] = s
			// it skipped in earlier trials, which count as passes now that it ran
			for _, t := range a.skipped[o.Name] {
				s.count(t, false)
				s.Skips++
			}
			delete(a.skipped, o.Name)
		}
		// A skip counts as a pass, the same as in CI. A test that skips itself
		// can still fail before it gets there, e.g. in a fixture an earlier
		// test broke. Dropping the skips would make it look like it always fails
		s.count(res.Trial, o.Failed)
		if o.Skip {
			s.Skips++
		}
		if o.Failed {
			if o.Hung {
				s.Hangs++
			}
			s.addError(o)
			s.Failing = append(s.Failing, res.Trial)
			if s.FirstFailure == nil {
				s.FirstFailure = res.Tests
			}
		}
	}
}

// count adds one run of the test under the trial's conditions.
func (s *TestStats) count(t runner.Trial, failed bool) {
	counts := []*Count{
		&s.Count,
		countFor(s.ByCPU, t.CPUs),
		countFor(s.ByLatency, float64(t.LatencyMS)),
		countFor(stratum(s.StrataCPU, t.Probe), t.CPUs),
		countFor(stratum(s.StrataLatency, t.Probe), float64(t.LatencyMS)),
	}
	for _, c := range counts {
		c.Runs++
		if failed {
			c.Failures++
		}
	}
}

// Sorted: highest failure rate first.
func (a *Aggregate) Sorted() []*TestStats {
	out := make([]*TestStats, 0, len(a.Tests))
	for _, s := range a.Tests {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Rate() != out[j].Rate() {
			return out[i].Rate() > out[j].Rate()
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// CPULevels returns the levels seen for a test, unlimited first then highest to lowest.
func (s TestStats) CPULevels() []float64 {
	levels := make([]float64, 0, len(s.ByCPU))
	for l := range s.ByCPU {
		levels = append(levels, l)
	}
	sort.Slice(levels, func(i, j int) bool {
		if levels[i] == 0 || levels[j] == 0 {
			return levels[i] == 0 && levels[j] != 0
		}
		return levels[i] > levels[j]
	})
	return levels
}

// LatencyLevels returns the latencies seen for a test, lowest (best) first.
func (s TestStats) LatencyLevels() []float64 {
	levels := make([]float64, 0, len(s.ByLatency))
	for l := range s.ByLatency {
		levels = append(levels, l)
	}
	sort.Float64s(levels)
	return levels
}

func countFor(m map[float64]*Count, level float64) *Count {
	c := m[level]
	if c == nil {
		c = &Count{}
		m[level] = c
	}
	return c
}

func stratum(m map[string]map[float64]*Count, name string) map[float64]*Count {
	by := m[name]
	if by == nil {
		by = map[float64]*Count{}
		m[name] = by
	}
	return by
}

// StableRuns is the fewest runs any never-failing test had, i.e. how hard the
// "stable" verdicts were tested. 0 if no test passed every run.
func (a *Aggregate) StableRuns() int {
	min := 0
	for _, s := range a.Tests {
		if s.Failures == 0 && (min == 0 || s.Runs < min) {
			min = s.Runs
		}
	}
	return min
}

// FullSuiteRate is how often the test failed in full-suite trials. Focused
// trials run it alone, which can change its rate, so they're left out.
func (s TestStats) FullSuiteRate() float64 {
	var c Count
	for _, n := range s.StrataCPU[""] {
		c.Runs += n.Runs
		c.Failures += n.Failures
	}
	if c.Runs == 0 {
		return s.Rate()
	}
	return c.Rate()
}
