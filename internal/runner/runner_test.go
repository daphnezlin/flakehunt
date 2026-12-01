package runner

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseJUnitPytest(t *testing.T) {
	xml := `<?xml version="1.0" encoding="utf-8"?>
<testsuites><testsuite name="pytest" tests="3">
  <testcase classname="tests.test_order" name="test_no_users_initially"><failure message="assert"/></testcase>
  <testcase classname="tests.test_stable" name="test_addition" file="tests/test_stable.py" line="3"/>
  <testcase classname="tests.test_stable" name="test_skip"><skipped/></testcase>
</testsuite></testsuites>`
	got, err := ParseJUnit(strings.NewReader(xml))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 cases, got %d", len(got))
	}
	if !got[0].Failed || got[0].Name != "tests.test_order::test_no_users_initially" {
		t.Errorf("bad first case: %+v", got[0])
	}
	if got[1].NodeID != "tests/test_stable.py::test_addition" || got[0].NodeID != "" {
		t.Errorf("node ids: %q %q", got[0].NodeID, got[1].NodeID)
	}
	if got[1].Failed || !got[2].Skip {
		t.Errorf("bad flags: %+v %+v", got[1], got[2])
	}
}

// fails m::flaky on odd seeds, tracks max concurrency
type fakeRunner struct{ running, peak atomic.Int32 }

func (f *fakeRunner) Run(ctx context.Context, tr Trial) TrialResult {
	n := f.running.Add(1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	f.running.Add(-1)
	return TrialResult{Trial: tr, Tests: []TestOutcome{
		{Name: "m::flaky", Failed: tr.Seed%2 == 1},
		{Name: "m::stable"},
	}}
}

func TestRunAllRespectsWorkers(t *testing.T) {
	trials := make([]Trial, 40)
	for i := range trials {
		trials[i] = Trial{ID: i + 1, Seed: int64(i)}
	}
	fr := &fakeRunner{}
	got, flaky := 0, 0
	for res := range RunAll(context.Background(), fr, trials, 4) {
		got++
		if res.Tests[0].Failed {
			flaky++
		}
	}
	if got != 40 || flaky != 20 {
		t.Fatalf("want 40 results with 20 failures, got %d and %d", got, flaky)
	}
	if p := fr.peak.Load(); p > 4 {
		t.Errorf("peak concurrency %d exceeds 4 workers", p)
	}
}

func TestRunAllStopsOnCancel(t *testing.T) {
	trials := make([]Trial, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := 0
	for range RunAll(ctx, &fakeRunner{}, trials, 2) {
		got++
		if got == 5 {
			cancel()
		}
	}
	if got >= 1000 {
		t.Errorf("cancellation didn't stop the run")
	}
}

func TestCPUSets(t *testing.T) {
	cases := []struct {
		ncpu, workers int
		want          []string
	}{
		{8, 4, []string{"0-1", "2-3", "4-5", "6-7"}},
		{8, 3, []string{"0-1", "2-3", "4-5"}}, // leftover cores stay unused
		{4, 4, []string{"0", "1", "2", "3"}},
		{2, 5, nil}, // not enough cores to pin
	}
	for _, c := range cases {
		if got := CPUSets(c.ncpu, c.workers); !reflect.DeepEqual(got, c.want) {
			t.Errorf("CPUSets(%d, %d) = %v, want %v", c.ncpu, c.workers, got, c.want)
		}
	}
}

func TestMakeTrialsBalanced(t *testing.T) {
	trials := MakeTrials(30, []float64{0, 1, 0.5}, nil, 7)
	counts := map[float64]int{}
	for i, tr := range trials {
		counts[tr.CPUs]++
		if tr.ID != i+1 {
			t.Fatalf("ids should be 1..n, got %d at %d", tr.ID, i)
		}
	}
	for _, l := range []float64{0, 1, 0.5} {
		if counts[l] != 10 {
			t.Errorf("level %v got %d trials, want 10", l, counts[l])
		}
	}
	// same base seed, same run
	if !reflect.DeepEqual(trials, MakeTrials(30, []float64{0, 1, 0.5}, nil, 7)) {
		t.Error("MakeTrials isn't reproducible from the base seed")
	}
}

func TestMakeTrialsBalancesCombinations(t *testing.T) {
	trials := MakeTrials(90, []float64{0, 1, 0.5}, []int{0, 50, 150}, 3)
	combos := map[[2]float64]int{}
	for _, tr := range trials {
		combos[[2]float64{tr.CPUs, float64(tr.LatencyMS)}]++
	}
	if len(combos) != 9 {
		t.Fatalf("want 9 combinations, got %d", len(combos))
	}
	for k, n := range combos {
		if n != 10 {
			t.Errorf("combination %v got %d trials, want 10", k, n)
		}
	}
}

func TestNodeID(t *testing.T) {
	cases := []struct{ file, class, name, want string }{
		{"tests/test_order.py", "tests.test_order", "test_x", "tests/test_order.py::test_x"},
		{"tests/test_db.py", "tests.test_db.TestUsers", "test_add", "tests/test_db.py::TestUsers::test_add"},
		{"test_a.py", "test_a.TestOuter.TestInner", "test_b[1-2]", "test_a.py::TestOuter::TestInner::test_b[1-2]"},
		{"", "tests.test_x", "test_y", ""},
	}
	for _, c := range cases {
		if got := NodeID(c.file, c.class, c.name); got != c.want {
			t.Errorf("NodeID(%q, %q, %q) = %q, want %q", c.file, c.class, c.name, got, c.want)
		}
	}
}

func TestPytestArgs(t *testing.T) {
	whole := strings.Join(PytestArgs(Trial{Seed: 7}, "/r/j.xml", 0), " ")
	if !strings.Contains(whole, "--randomly-seed=7") || strings.Contains(whole, "dont-reorganize") {
		t.Errorf("whole suite args: %s", whole)
	}
	picked := PytestArgs(Trial{Seed: 7, Tests: []string{"a.py::x", "a.py::y"}}, "/r/j.xml", 0)
	n := len(picked)
	if picked[n-3] != "--randomly-dont-reorganize" || picked[n-2] != "a.py::x" || picked[n-1] != "a.py::y" {
		t.Errorf("picked args: %v", picked)
	}
	// deselected tests are still collected, and the rest keep their shuffled
	// order, so no dont-reorganize
	cut := strings.Join(PytestArgs(Trial{Seed: 7, Deselect: []string{"a.py::x", "b.py::y[1]"}}, "/r/j.xml", 0), " ")
	if !strings.Contains(cut, "--deselect=a.py::x --deselect=b.py::y[1]") || strings.Contains(cut, "dont-reorganize") {
		t.Errorf("deselect args: %s", cut)
	}
}

func TestPytestArgsTimeout(t *testing.T) {
	args := strings.Join(PytestArgs(Trial{Seed: 7}, "/r/j.xml", 2*time.Second), " ")
	if !strings.Contains(args, "-o timeout=2 -o timeout_method=signal") {
		t.Errorf("got %s", args)
	}
	if args := strings.Join(PytestArgs(Trial{Seed: 7}, "/r/j.xml", 0), " "); strings.Contains(args, "timeout") {
		t.Errorf("timeout off shouldn't set one: %s", args)
	}
}

func TestParseJUnitMessages(t *testing.T) {
	// messages copied from a real pytest 9 junit file
	xml := `<testsuites><testsuite>
  <testcase classname="t" name="ok" file="t.py"/>
  <testcase classname="t" name="unlucky" file="t.py"><failure message="pytest.PytestUnhandledThreadExceptionWarning: Exception in thread trigger_stop&#10;Enable tracemalloc to get traceback where the object was allocated.">...</failure></testcase>
  <testcase classname="t" name="setup" file="t.py"><error message="failed on setup with &quot;file /tmp/t.py, line 12&#10;  def test_setup(missing_fixture):&#10;E       fixture 'missing_fixture' not found&#10;&gt;       available fixtures: capfd">...</error></testcase>
  <testcase classname="t" name="both" file="t.py"><failure message="AssertionError: assert 1 == 2"/><error message="failed on teardown with &quot;ValueError: x&quot;"/></testcase>
  <testcase classname="t" name="skipped" file="t.py"><skipped message="no matplotlib"/></testcase>
</testsuite></testsuites>`
	got, err := ParseJUnit(strings.NewReader(xml))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"",
		"pytest.PytestUnhandledThreadExceptionWarning: Exception in thread trigger_stop",
		"fixture 'missing_fixture' not found",
		"AssertionError: assert 1 == 2", // the failure says more than the teardown error
		"",
	}
	for i, w := range want {
		if got[i].Message != w {
			t.Errorf("%s: got %q, want %q", got[i].Name, got[i].Message, w)
		}
	}

	long := `<testsuite><testcase classname="t" name="long"><failure message="` + strings.Repeat("x", 1000) + `"/></testcase></testsuite>`
	got, _ = ParseJUnit(strings.NewReader(long))
	if n := len(got[0].Message); n != maxMessage+3 {
		t.Errorf("long message should be cut to %d plus ..., got %d", maxMessage, n)
	}
}

func TestParseJUnitHang(t *testing.T) {
	xml := `<testsuites><testsuite>
  <testcase classname="tests.test_deadlock" name="test_transfer" file="tests/test_deadlock.py">
    <failure message="Failed: Timeout (&gt;2.0s) from pytest-timeout.">+++ Timeout +++</failure></testcase>
  <testcase classname="tests.test_x" name="test_y" file="tests/test_x.py"><failure message="assert 1 == 2"/></testcase>
</testsuite></testsuites>`
	got, err := ParseJUnit(strings.NewReader(xml))
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].Failed || !got[0].Hung {
		t.Errorf("timeout should be a hung failure: %+v", got[0])
	}
	if !got[1].Failed || got[1].Hung {
		t.Errorf("plain failure isn't a hang: %+v", got[1])
	}
}

func TestServiceEnv(t *testing.T) {
	got := ServiceEnv([]string{"API_URL=http://{addr}", "REDIS_HOST={host}", "REDIS_6379_TCP={port}"}, "toxiproxy:8666")
	want := []string{"API_URL=http://toxiproxy:8666", "REDIS_HOST=toxiproxy", "REDIS_6379_TCP=8666"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestUsesProxy(t *testing.T) {
	// any latency level means every trial goes through the proxy, so the 0 level
	// differs from the others only in the delay
	cases := map[string]struct {
		levels []int
		want   bool
	}{
		"default levels": {[]int{0, 50, 150}, true},
		"kombu's levels": {[]int{0, 10, 50}, true},
		"no latency":     {[]int{0}, false},
		"none given":     {nil, false},
	}
	for name, c := range cases {
		if got := UsesProxy(c.levels); got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}
