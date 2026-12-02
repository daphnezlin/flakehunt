package analysis

import (
	"math"
	"reflect"
	"testing"

	"github.com/daphnezlin/flakehunt/internal/runner"
)

func TestWilson(t *testing.T) {
	// 1/100 should be ~0.18% to 5.45%
	low, high := Wilson(1, 100)
	if math.Abs(low-0.0018) > 0.0005 || math.Abs(high-0.0545) > 0.0005 {
		t.Errorf("Wilson(1,100) = %.4f, %.4f", low, high)
	}
	// 0 failures shouldn't mean 0 upper bound
	if _, high := Wilson(0, 50); high <= 0 {
		t.Errorf("upper bound for 0/50 should be > 0")
	}
}

func TestAggregateCounts(t *testing.T) {
	agg := NewAggregate()
	for i := 0; i < 40; i++ {
		agg.Add(runner.TrialResult{Trial: runner.Trial{ID: i + 1, Seed: int64(i)}, Tests: []runner.TestOutcome{
			{Name: "m::flaky", Failed: i%2 == 1},
			{Name: "m::stable"},
			{Name: "m::skipped", Skip: true},
		}})
	}
	agg.Add(runner.TrialResult{TimedOut: true})
	if agg.Trials != 41 || agg.Timeouts != 1 {
		t.Fatalf("trials %d timeouts %d", agg.Trials, agg.Timeouts)
	}
	if s := agg.Tests["m::flaky"]; s.Failures != 20 || !s.Flaky() || s.Failing[0].Seed != 1 {
		t.Errorf("flaky stats wrong: %+v", s)
	}
	if s := agg.Tests["m::stable"]; s.Flaky() {
		t.Errorf("stable test flagged as flaky")
	}
	if _, ok := agg.Tests["m::skipped"]; ok {
		t.Errorf("skipped tests shouldn't be counted")
	}
}

func TestAggregateSkipsCountAsPasses(t *testing.T) {
	// like ipykernel's test_pylab: it skips itself when matplotlib is missing,
	// but its fixture fails first when an earlier test broke things. Its skips
	// have to count, or it looks like it fails every run
	agg := NewAggregate()
	add := func(cpus float64, o runner.TestOutcome) {
		o.Name = "m::pylab"
		agg.Add(runner.TrialResult{Trial: runner.Trial{CPUs: cpus}, Tests: []runner.TestOutcome{o}})
	}
	add(0, runner.TestOutcome{Skip: true})
	add(0, runner.TestOutcome{Skip: true})
	add(0.5, runner.TestOutcome{Skip: true})
	add(0.5, runner.TestOutcome{Failed: true})
	add(0, runner.TestOutcome{Skip: true})

	s := agg.Tests["m::pylab"]
	if s == nil || s.Runs != 5 || s.Failures != 1 || s.Skips != 4 || !s.Flaky() {
		t.Fatalf("stats: %+v", s)
	}
	// the skips from before its first failure count under their own conditions
	if c := s.ByCPU[0]; c.Runs != 3 || c.Failures != 0 {
		t.Errorf("no limit: %+v", *c)
	}
	if c := s.ByCPU[0.5]; c.Runs != 2 || c.Failures != 1 {
		t.Errorf("half a cpu: %+v", *c)
	}
	if c := s.StrataCPU[""][0]; c.Runs != 3 {
		t.Errorf("strata: %+v", *c)
	}
}

func TestAggregateByCPU(t *testing.T) {
	agg := NewAggregate()
	add := func(cpus float64, failed bool) {
		agg.Add(runner.TrialResult{Trial: runner.Trial{CPUs: cpus}, Tests: []runner.TestOutcome{{Name: "race", Failed: failed}}})
	}
	add(0, false)
	add(0, false)
	add(0.5, true)
	add(0.5, false)

	s := agg.Tests["race"]
	if s.ByCPU[0].Failures != 0 || s.ByCPU[0].Runs != 2 || s.ByCPU[0.5].Failures != 1 {
		t.Errorf("by cpu: %+v %+v", *s.ByCPU[0], *s.ByCPU[0.5])
	}
	if got := s.CPULevels(); !reflect.DeepEqual(got, []float64{0, 0.5}) {
		t.Errorf("levels order: %v", got)
	}
}

func TestDetectionPower(t *testing.T) {
	cases := []struct {
		rate float64
		want int
	}{{0.10, 29}, {0.05, 59}, {0.02, 149}, {0.01, 299}}
	for _, c := range cases {
		n := TrialsToCatch(c.rate, 0.95)
		if n != c.want {
			t.Errorf("TrialsToCatch(%v) = %d, want %d", c.rate, n, c.want)
		}
		// n is enough, n-1 isn't
		if CatchProbability(c.rate, n) < 0.95 || CatchProbability(c.rate, n-1) >= 0.95 {
			t.Errorf("rate %v: %d isn't the smallest enough", c.rate, n)
		}
	}
	if p := CatchProbability(0.05, 45); math.Abs(p-0.90) > 0.01 {
		t.Errorf("45 runs at 5%% should catch it ~90%% of the time, got %v", p)
	}
	if r := CatchableRate(60, 0.95); math.Abs(r-0.0487) > 0.001 {
		t.Errorf("CatchableRate(60) = %v", r)
	}
	// at exactly that rate, 60 runs catch it exactly 95% of the time
	if p := CatchProbability(CatchableRate(60, 0.95), 60); math.Abs(p-0.95) > 1e-9 {
		t.Errorf("round trip gave %v", p)
	}
}

func TestAggregateGroupsErrors(t *testing.T) {
	agg := NewAggregate()
	msgs := []string{
		"pytest.PytestUnhandledThreadExceptionWarning: Exception in thread Thread-65 (trigger_stop)",
		"OSError: Couldn't find profile 'default'",
		"pytest.PytestUnhandledThreadExceptionWarning: Exception in thread Thread-71 (trigger_stop)",
		"", // a run from before messages were saved
		"pytest.PytestUnhandledThreadExceptionWarning: Exception in thread Thread-80 (trigger_stop)",
	}
	for i, m := range msgs {
		agg.Add(runner.TrialResult{Trial: runner.Trial{ID: i}, Tests: []runner.TestOutcome{{Name: "x", Failed: true, Message: m}}})
	}
	agg.Add(runner.TrialResult{Trial: runner.Trial{ID: 9}, Tests: []runner.TestOutcome{{Name: "x"}}})

	s := agg.Tests["x"]
	errs := s.Errors()
	// thread numbers differ but it's the same error
	if len(errs) != 2 || errs[0].Count != 3 || errs[0].Example != msgs[0] || errs[1].Count != 1 {
		t.Fatalf("errors: %+v", errs)
	}
	if s.ThreadExceptions != 3 || s.Failures != 5 {
		t.Errorf("thread exceptions %d of %d failures", s.ThreadExceptions, s.Failures)
	}
	if errs := (&TestStats{}).Errors(); len(errs) != 0 {
		t.Errorf("no messages should mean no errors, got %+v", errs)
	}
}

func TestErrorKey(t *testing.T) {
	same := [][2]string{
		{"object at 0x7f3a2c1b", "object at 0x10ff00"},
		{"Failed: Timeout (>60.0s) from pytest-timeout.", "Failed: Timeout (>2.0s) from pytest-timeout."},
		{"No such file: /tmp/tmpk3j_9x2a/kernel.json", "No such file: /tmp/tmpzz81qq0p/kernel.json"},
	}
	for _, p := range same {
		if errorKey(p[0]) != errorKey(p[1]) {
			t.Errorf("%q and %q should group together", p[0], p[1])
		}
	}
	if errorKey("KeyError: 'a'") == errorKey("ValueError: 'a'") {
		t.Error("different exceptions shouldn't group")
	}
}

func TestAggregateCountsUnraisables(t *testing.T) {
	agg := NewAggregate()
	// both real messages from ipykernel run 38 and pytest 9
	for i, m := range []string{
		"ExceptionGroup: multiple unraisable exception warnings (4 sub-exceptions)",
		"pytest.PytestUnraisableExceptionWarning: Exception ignored in: <function Kernel.__del__ at 0x7f3a>",
		"pytest.PytestUnhandledThreadExceptionWarning: Exception in thread Heartbeat",
		"AssertionError: assert 1 == 2",
	} {
		agg.Add(runner.TrialResult{Trial: runner.Trial{ID: i}, Tests: []runner.TestOutcome{{Name: "x", Failed: true, Message: m}}})
	}
	s := agg.Tests["x"]
	if s.Unraisables != 2 || s.ThreadExceptions != 1 {
		t.Errorf("unraisables %d, thread exceptions %d", s.Unraisables, s.ThreadExceptions)
	}
}

// on a cluster, cpu levels are only compared between trials on the same node
func TestNodeStrata(t *testing.T) {
	agg := NewAggregate()
	add := func(id int, node string, cpus float64, failed bool) {
		agg.Add(runner.TrialResult{Trial: runner.Trial{ID: id, CPUs: cpus}, Node: node,
			Tests: []runner.TestOutcome{{Name: "x", Failed: failed}}})
	}
	add(1, "node-a", 0.5, true)
	add(2, "node-b", 0.5, false)
	add(3, "node-a", 1, false)
	add(4, "", 1, false) // docker
	s := agg.Tests["x"]
	if len(s.StrataCPU) != 3 || s.StrataCPU["@node-a"][0.5].Failures != 1 || s.StrataCPU["@node-a"][1].Runs != 1 ||
		s.StrataCPU["@node-b"][0.5].Runs != 1 || s.StrataCPU[""][1].Runs != 1 {
		t.Errorf("strata %v", s.StrataCPU)
	}
	// the overall counts don't change
	if s.ByCPU[0.5].Runs != 2 || s.Runs != 4 {
		t.Errorf("by cpu %v", s.ByCPU)
	}
}
