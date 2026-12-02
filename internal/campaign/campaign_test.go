package campaign

import (
	"context"
	"errors"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/daphnezlin/flakehunt/internal/analysis"
	"github.com/daphnezlin/flakehunt/internal/runner"
	"github.com/daphnezlin/flakehunt/internal/store"
)

// fakeSuite behaves like a small version of flaky-zoo:
//   - race fails more with less cpu, and its seed doesn't decide it
//   - order fails when polluter ran before it
//   - api fails with 150ms latency
//   - polluter and ok never fail
//
// Randomness comes from the trial id, so results don't depend on which
// worker finishes first.
type fakeSuite struct {
	raceRate  map[float64]float64
	aloneBump float64 // extra failure rate for race when it runs on its own
	hot       bool    // add a test that fails 90% of the time for no particular reason
	noisy     bool    // add a test that fails 30% of the time for no particular reason
	order2    bool    // add a second test that polluter breaks, right after order
	rare      bool    // add a test that fails once, in one full-suite trial at half a cpu
	skipper   bool    // add a test that skips itself, but fails first when polluter ran before it
	rareDone  bool
	salt      uint64 // makes each run of the same fake differ, for checks over many runs

	mu             sync.Mutex
	focused        [][]string // Tests of every focus trial
	focusLatencies []int
	focusCPUs      []float64
	replays        [][]string // ReplayFor of every replay trial
	replayRan      [][]string // the tests every replay trial actually ran
}

var nodes = map[string]string{
	"t.py::polluter": "m::polluter", "t.py::order": "m::order", "t.py::race": "m::race",
	"t.py::api": "m::api", "t.py::ok": "m::ok", "t.py::hot": "m::hot",
	"t.py::noisy": "m::noisy", "t.py::order2": "m::order2", "t.py::rare": "m::rare",
	"t.py::skipper": "m::skipper",
}

func (f *fakeSuite) Run(ctx context.Context, t runner.Trial) runner.TrialResult {
	order := t.Tests
	if len(order) == 0 {
		order = []string{"t.py::order", "t.py::polluter", "t.py::race", "t.py::api", "t.py::ok"}
		if t.Seed%2 == 0 {
			order[0], order[1] = order[1], order[0]
		}
		if f.order2 {
			for i, id := range order {
				if id == "t.py::order" {
					order = append(order[:i+1], append([]string{"t.py::order2"}, order[i+1:]...)...)
					break
				}
			}
		}
		if f.skipper {
			// right after order, so polluter is before it exactly when it's before order
			for i, id := range order {
				if id == "t.py::order" {
					order = append(order[:i+1], append([]string{"t.py::skipper"}, order[i+1:]...)...)
					break
				}
			}
		}
		if f.hot {
			order = append(order, "t.py::hot")
		}
		if f.noisy {
			order = append(order, "t.py::noisy")
		}
		if f.rare {
			order = append(order, "t.py::rare")
		}
	}
	if len(t.Deselect) > 0 {
		var kept []string
		for _, id := range order {
			if !contains(t.Deselect, id) {
				kept = append(kept, id)
			}
		}
		order = kept
	}
	if t.Probe == "" && len(t.ReplayFor) > 0 {
		f.mu.Lock()
		f.replays = append(f.replays, t.ReplayFor)
		f.replayRan = append(f.replayRan, order)
		f.mu.Unlock()
	}
	if t.Probe == "focus" {
		f.mu.Lock()
		f.focused = append(f.focused, t.Tests)
		f.focusLatencies = append(f.focusLatencies, t.LatencyMS)
		f.focusCPUs = append(f.focusCPUs, t.CPUs)
		f.mu.Unlock()
	}

	rng := f.rand(t.ID, 1)
	polluted := false
	var out []runner.TestOutcome
	for _, id := range order {
		failed, skip := false, false
		switch id {
		case "t.py::polluter":
			polluted = true
		case "t.py::order", "t.py::order2":
			failed = polluted
		case "t.py::skipper":
			failed, skip = polluted, !polluted
		case "t.py::race":
			rate := f.raceRate[t.CPUs]
			if len(t.Tests) == 1 {
				rate += f.aloneBump
			}
			failed = rng.Float64() < rate
		case "t.py::hot":
			// its own rng so adding it doesn't change the other tests' results
			failed = f.rand(t.ID, 2).Float64() < 0.9
		case "t.py::noisy":
			failed = f.rand(t.ID, 3).Float64() < 0.3
		case "t.py::api":
			failed = t.LatencyMS == 150 && rng.Float64() < 0.9
		case "t.py::rare":
			f.mu.Lock()
			if t.Probe == "" && len(t.ReplayFor) == 0 && t.CPUs == 0.5 && !f.rareDone {
				failed, f.rareDone = true, true
			}
			f.mu.Unlock()
		}
		out = append(out, runner.TestOutcome{Name: nodes[id], NodeID: id, Failed: failed, Skip: skip})
	}
	return runner.TrialResult{Trial: t, Tests: out}
}

// rand is a random source for one trial, so results don't depend on which
// worker finishes first. The id is scrambled first (splitmix64) because
// math/rand's first values for nearby seeds are related: seeding with id*131+3
// made a 30% test fail 3 trials in a row 18% of the time instead of 2.7%, so
// back-to-back replays weren't independent like real reruns are.
func (f *fakeSuite) rand(id int, stream uint64) *rand.Rand {
	z := uint64(id)*0x9e3779b97f4a7c15 + stream + f.salt*0xd1b54a32d192ed03
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	z ^= z >> 31
	return rand.New(rand.NewSource(int64(z >> 1)))
}

func newRun(t *testing.T, cfg Config) (*store.Store, int64) {
	db, err := store.OpenStore(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	runID, err := db.CreateRun(store.RunInfo{StartedAt: time.Now(), Image: "fake", Alpha: cfg.Alpha()})
	if err != nil {
		t.Fatal(err)
	}
	return db, runID
}

func baseConfig() Config {
	return Config{
		DetectTrials: 45, Workers: 4, BaseSeed: 1,
		CPULevels: []float64{0, 1, 0.5}, LatencyLevels: []int{0, 50, 150},
		Replays: 5, FindPolluters: true, FocusBatch: 36, FocusLooks: 3,
	}
}

func labels(res Result) map[string]analysis.Cause {
	out := map[string]analysis.Cause{}
	for _, c := range res.Causes() {
		out[c.Test] = c
	}
	return out
}

func TestCampaignFocusesOnlyUnclearTests(t *testing.T) {
	// a weak cpu effect: not enough evidence after 45 trials, so focus has to
	// kick in. race also fails more when it runs alone, like the real zoo did
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.15, 1: 0.2, 0.5: 0.45}, aloneBump: 0.25}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)

	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := labels(res)
	if got["m::race"].Label != "timing" {
		t.Errorf("race: %+v", got["m::race"])
	}
	if got["m::order"].Label != "order-dependent" || got["m::order"].Polluter.Polluter != "m::polluter" {
		t.Errorf("order: %+v", got["m::order"])
	}
	if got["m::api"].Label != "network" {
		t.Errorf("api: %+v", got["m::api"])
	}
	if _, flaky := got["m::ok"]; flaky {
		t.Error("ok shouldn't be flaky")
	}

	if res.Stats.Focus == 0 {
		t.Fatal("expected focus trials for the weak race effect")
	}
	for _, tests := range suite.focused {
		if len(tests) != 1 || tests[0] != "t.py::race" {
			t.Fatalf("focus trials should only run the race test, got %v", tests)
		}
	}
	// race shows no sign of a network effect, so focus shouldn't vary latency
	for _, l := range suite.focusLatencies {
		if l != 0 {
			t.Fatalf("focus trial with %dms latency for a test with no network hint", l)
		}
	}
}

func TestCampaignCountsSkipsAsPasses(t *testing.T) {
	// skipper skips itself unless polluter broke it first, so it never passes,
	// it only skips or fails. It should come out as flaky with polluter as the
	// cause, not as failing every run
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.05, 1: 0.1, 0.5: 0.9}, skipper: true}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)
	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	s := res.Agg.Tests["m::skipper"]
	if s == nil || s.Runs != cfg.DetectTrials || s.Skips == 0 || !s.Flaky() {
		t.Fatalf("skipper stats: %+v", s)
	}
	got := labels(res)
	c := got["m::skipper"]
	if c.Label != "order-dependent" || c.Polluter == nil || c.Polluter.Polluter != "m::polluter" || c.Polluter.FailsAlone {
		t.Errorf("skipper: %+v", c)
	}
	if c.Skips != s.Skips {
		t.Errorf("cause should carry the skips for the report, got %d want %d", c.Skips, s.Skips)
	}
}

func TestCampaignSharesWorkBetweenVictims(t *testing.T) {
	// two tests broken by the same polluter fail in the same trials, so one set
	// of replays should cover both, and the second polluter search should only
	// need to try the polluter the first one found
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.05, 1: 0.1, 0.5: 0.9}, order2: true}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)
	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// which trial counts as a test's first failure depends on which worker
	// finishes first, so other tests may or may not share the seed too. Only
	// check the two victims
	// they fail about half the time anyway, so they get the full 5
	want := cfg.Replays
	victimReplays := 0
	for _, targets := range suite.replays {
		if contains(targets, "m::order") != contains(targets, "m::order2") {
			t.Fatalf("a replay checked only one of the two victims: %v", targets)
		}
		if contains(targets, "m::order") {
			victimReplays++
		}
	}
	if victimReplays != want {
		t.Errorf("the two victims got %d replays, want %d shared", victimReplays, want)
	}

	got := labels(res)
	for _, name := range []string{"m::order", "m::order2"} {
		if got[name].Label != "order-dependent" || got[name].Polluter.Polluter != "m::polluter" {
			t.Errorf("%s: %+v", name, got[name])
		}
	}
	// order is searched first (sorted by name). order2 has polluter and order
	// before it, so a full search takes 3 probes, reusing the polluter takes 2
	if p := res.Polluters["m::order2"].Probes; p != 2 {
		t.Errorf("order2 should take 2 probes (alone, then the known polluter), got %d", p)
	}

	// saved replays should count for both victims too
	saved, err := db.LoadReplays(runID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"m::order", "m::order2"} {
		if saved[name] == nil || saved[name].Runs != want {
			t.Errorf("saved replays for %s: %+v", name, saved[name])
		}
	}
}

func TestCampaignDropsTestsThatFailTooRarely(t *testing.T) {
	// rare fails once at half a cpu, which is a hint of a cpu effect, so the
	// no-hint rule keeps it. But with one failure in over 100 trials it can't
	// reach significance in the batches left, so it should go after the
	// minimum 2 batches instead of using all 3
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.05, 1: 0.1, 0.5: 0.9}, rare: true}
	cfg := baseConfig()
	var log strings.Builder
	cfg.Log = &log
	db, runID := newRun(t, cfg)
	if _, err := New(cfg, db, runID, suite).Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	batches := 0
	for _, tests := range suite.focused {
		if contains(tests, "t.py::rare") {
			batches++
		}
	}
	if batches != minFocusBatches*cfg.FocusBatch {
		t.Errorf("rare was in %d focus trials, want %d (%d batches)", batches, minFocusBatches*cfg.FocusBatch, minFocusBatches)
	}
	if !strings.Contains(log.String(), "fails too rarely") {
		t.Errorf("log doesn't say why rare was dropped:\n%s", log.String())
	}
}

// tickingSuite moves a fake clock forward a second for every trial it runs,
// so a stage's time should be exactly its trial count in seconds, however the
// workers interleave.
type tickingSuite struct {
	runner.Runner
	mu  sync.Mutex
	now time.Time
}

func (s *tickingSuite) Run(ctx context.Context, t runner.Trial) runner.TrialResult {
	s.mu.Lock()
	s.now = s.now.Add(time.Second)
	s.mu.Unlock()
	return s.Runner.Run(ctx, t)
}

func (s *tickingSuite) clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

func TestCampaignTimesEachStage(t *testing.T) {
	// weak cpu effect plus a polluter, so every stage runs
	suite := &tickingSuite{Runner: &fakeSuite{raceRate: map[float64]float64{0: 0.15, 1: 0.2, 0.5: 0.45}}}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)
	c := New(cfg, db, runID, suite)
	c.now = suite.clock
	res, err := c.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	st := res.Stats
	stages := []struct {
		name   string
		trials int
		took   time.Duration
	}{
		{"detect", st.Detect, st.DetectTime},
		{"replay", st.Replay, st.ReplayTime},
		{"polluter search", st.Probe, st.ProbeTime},
		{"focus", st.Focus, st.FocusTime},
	}
	for _, s := range stages {
		if s.trials == 0 {
			t.Errorf("%s ran no trials, the test needs every stage", s.name)
		}
		if want := time.Duration(s.trials) * time.Second; s.took != want {
			t.Errorf("%s: took %s, want %s for %d trials", s.name, s.took, want, s.trials)
		}
	}
}

func TestCampaignReplaysStopAfterLastTarget(t *testing.T) {
	// only the victims are flaky, and they run early, so every replay should
	// skip the end of the suite. With race or api flaky too, a seed can be
	// shared with one of them and need the whole suite, depending on which
	// worker finishes first
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0, 1: 0, 0.5: 0}, order2: true}
	cfg := baseConfig()
	cfg.LatencyLevels = nil
	db, runID := newRun(t, cfg)
	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := labels(res)
	for _, name := range []string{"m::order", "m::order2"} {
		if got[name].Label != "order-dependent" || got[name].Polluter.Polluter != "m::polluter" {
			t.Errorf("%s: %+v", name, got[name])
		}
	}

	// replays stop one test after the last test they check
	for i, ran := range suite.replayRan {
		last := -1
		for _, target := range suite.replays[i] {
			pos := -1
			for j, id := range ran {
				if nodes[id] == target {
					pos = j
				}
			}
			if pos < 0 {
				t.Fatalf("a replay for %s didn't run it: %v", target, ran)
			}
			last = max(last, pos)
		}
		if len(ran) > last+2 {
			t.Errorf("replay for %v ran past the test after its last target: %v", suite.replays[i], ran)
		}
		if len(ran) == 6 { // the whole suite is 6 tests with order2
			t.Errorf("replay for %v ran the whole suite", suite.replays[i])
		}
	}
	if len(suite.replayRan) == 0 {
		t.Error("no replays")
	}
}

func TestReplaysFor(t *testing.T) {
	// one full-suite trial per run, failing tests named by rate
	rates := map[string]float64{"m::r02": 0.02, "m::r05": 0.05, "m::r10": 0.1, "m::r30": 0.3}
	agg := analysis.NewAggregate()
	for i := 0; i < 100; i++ {
		var out []runner.TestOutcome
		for name, rate := range rates {
			out = append(out, runner.TestOutcome{Name: name, Failed: float64(i) < rate*100})
		}
		agg.Add(runner.TrialResult{Trial: runner.Trial{ID: i + 1}, Tests: out})
	}
	c := &Campaign{cfg: Config{Replays: 5}, res: Result{Agg: agg}}

	cases := []struct {
		names []string
		round int
		want  int
	}{
		{[]string{"m::r02"}, 1, 2}, // 0.02^2 = 0.0004
		{[]string{"m::r05"}, 1, 3}, // 0.05^2 = 0.0025 isn't enough
		{[]string{"m::r10"}, 1, 4}, // 0.1^3 = 0.001 isn't under it
		{[]string{"m::r30"}, 1, 5}, // capped at Config.Replays
		{[]string{"m::r02", "m::r10"}, 1, 4},
		{[]string{"m::r30"}, 2, 5},
	}
	for _, tc := range cases {
		if got := c.replaysFor(tc.names, tc.round); got != tc.want {
			t.Errorf("%v round %d: got %d, want %d", tc.names, tc.round, got, tc.want)
		}
	}
}

func TestReplayCut(t *testing.T) {
	order := func(ids ...string) []runner.TestOutcome {
		var out []runner.TestOutcome
		for _, id := range ids {
			out = append(out, runner.TestOutcome{Name: "m::" + id, NodeID: "t.py::" + id})
		}
		return out
	}
	cases := []struct {
		name    string
		order   []runner.TestOutcome
		targets []string
		want    []string
	}{
		{"keeps the test after the last target", order("a", "v", "b", "c", "d"), []string{"m::v"},
			[]string{"t.py::c", "t.py::d"}},
		{"last of several targets", order("v1", "a", "v2", "b", "c"), []string{"m::v1", "m::v2"},
			[]string{"t.py::c"}},
		{"nothing worth cutting", order("a", "v", "b"), []string{"m::v"}, nil},
		{"target not in the order", order("a", "b", "c"), []string{"m::v"}, nil},
		// deselecting one would also drop the kept one_more
		{"prefix clash", order("v", "one_more", "one", "d"), []string{"m::v"}, []string{"t.py::d"}},
	}
	for _, c := range cases {
		if got := replayCut(c.order, c.targets); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	noID := order("v", "a", "b", "c")
	noID[3].NodeID = ""
	if got := replayCut(noID, []string{"m::v"}); got != nil {
		t.Errorf("a test with no node id: got %v, want the whole suite", got)
	}
}

func TestCouldShowTrend(t *testing.T) {
	for _, c := range []struct {
		failures, runs, remaining int
		want                      bool
	}{
		{0, 0, 100, true},    // nothing known yet
		{1, 60, 360, true},   // right after detection: could still get ~7
		{1, 132, 288, true},  // ~3.2 expected, (1/3)^3.2 = 0.03
		{1, 168, 252, false}, // ~2.5 expected, (1/3)^2.5 = 0.06
		{8, 60, 0, true},     // plenty already
	} {
		if got := couldShowTrend(c.failures, c.runs, c.remaining, 0.04); got != c.want {
			t.Errorf("couldShowTrend(%d, %d, %d) = %v, want %v", c.failures, c.runs, c.remaining, got, c.want)
		}
	}
}

func TestCampaignSkipsFocusWhenEverythingIsClear(t *testing.T) {
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.05, 1: 0.1, 0.5: 0.9}}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)

	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Stats.Focus != 0 || res.Stats.FocusBatches != 0 {
		t.Errorf("strong effects should be clear after detection, but ran %d focus trials", res.Stats.Focus)
	}
	if labels(res)["m::race"].Label != "timing" {
		t.Errorf("race: %+v", labels(res)["m::race"])
	}
}

func TestAdaptiveCostsLessThanFixed(t *testing.T) {
	rates := map[float64]float64{0: 0.15, 1: 0.2, 0.5: 0.45}

	adaptive := baseConfig()
	db, runID := newRun(t, adaptive)
	a, err := New(adaptive, db, runID, &fakeSuite{raceRate: rates}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	fixed := baseConfig()
	fixed.DetectTrials, fixed.FocusBatch = 135, 0
	db2, runID2 := newRun(t, fixed)
	f, err := New(fixed, db2, runID2, &fakeSuite{raceRate: rates}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if a.Stats.TestExecutions >= f.Stats.TestExecutions {
		t.Errorf("adaptive ran %d test executions, fixed ran %d", a.Stats.TestExecutions, f.Stats.TestExecutions)
	}
	t.Logf("test executions: adaptive %d (%d trials), fixed %d (%d trials)",
		a.Stats.TestExecutions, a.Stats.Trials(), f.Stats.TestExecutions, f.Stats.Trials())
}

func TestSavedRunMatchesLive(t *testing.T) {
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.15, 1: 0.2, 0.5: 0.45}}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)
	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	run, _ := db.GetRun(runID)
	agg, _ := db.LoadAggregate(runID)
	replays, _ := db.LoadReplays(runID)
	polluters, _ := db.LoadPolluters(runID)
	saved := analysis.AnalyzeAt(agg, replays, polluters, run.Alpha)

	live := res.Causes()
	if len(saved) != len(live) {
		t.Fatalf("saved %d causes, live %d", len(saved), len(live))
	}
	for i := range live {
		if live[i].Label != saved[i].Label || live[i].CPUq != saved[i].CPUq {
			t.Errorf("%s: live %q (q=%v), saved %q (q=%v)", live[i].Test, live[i].Label, live[i].CPUq, saved[i].Label, saved[i].CPUq)
		}
	}
	if run.Alpha != cfg.Alpha() {
		t.Errorf("alpha not saved: %v", run.Alpha)
	}
}

func TestAlpha(t *testing.T) {
	cfg := baseConfig()
	if got, want := cfg.Alpha(), analysis.FinalAlpha(3); got != want {
		t.Errorf("3 focus batches means 3 early checks, want %v got %v", want, got)
	}
	cfg.FocusBatch = 0
	if got := cfg.Alpha(); got != analysis.DefaultAlpha {
		t.Errorf("no focus should use the default, got %v", got)
	}
}

func TestHighRateTestIsNotBlamedOnTheSeed(t *testing.T) {
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.05, 1: 0.1, 0.5: 0.9}, hot: true}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)
	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := labels(res)
	hot := got["m::hot"]
	if hot.Label == "order-dependent" || hot.Label == "random data" || hot.Label == "seed-dependent" {
		t.Errorf("a test failing 90%% at random got blamed on the seed: %+v", hot)
	}
	// the order test still gets its real cause
	if got["m::order"].Label != "order-dependent" {
		t.Errorf("order: %+v", got["m::order"])
	}
}

func TestFocusUsesTheMildestAndHarshestCPU(t *testing.T) {
	suite := &fakeSuite{raceRate: map[float64]float64{0: 0.1, 1: 0.1, 0.5: 0.3}}
	cfg := baseConfig()
	db, runID := newRun(t, cfg)
	if _, err := New(cfg, db, runID, suite).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(suite.focusCPUs) == 0 {
		t.Fatal("expected focus trials for the weak race effect")
	}
	seen := map[float64]int{}
	for _, c := range suite.focusCPUs {
		seen[c]++
	}
	// no limit and 1 are the same speed, so the mild end is no limit (first in config)
	if len(seen) != 2 || seen[0] == 0 || seen[0.5] == 0 || seen[0] != seen[0.5] {
		t.Errorf("focus cpu levels: %v", seen)
	}
}

func TestFocusDropsTestsWithNoEffect(t *testing.T) {
	// race is clear after detection, noisy fails 30% no matter what. A test
	// with no effect still shows a "hint" (trend p < 0.5) about half the time
	// at each check, so it can keep one to the end: over 100 runs noisy used
	// the whole budget 34 times. Without the drop rule it would every time.
	// One run would pass or fail on luck, so check several
	const runs = 10
	whole := 0
	for seed := int64(1); seed <= runs; seed++ {
		suite := &fakeSuite{raceRate: map[float64]float64{0: 0.05, 1: 0.05, 0.5: 0.9}, noisy: true, salt: uint64(seed)}
		cfg := baseConfig()
		cfg.FocusLooks = 10
		cfg.BaseSeed = seed
		db, runID := newRun(t, cfg)
		res, err := New(cfg, db, runID, suite).Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := labels(res)["m::noisy"].Label; got != "nondeterministic" {
			t.Errorf("seed %d, noisy: %q", seed, got)
		}
		if res.Stats.FocusBatches < minFocusBatches {
			t.Errorf("seed %d: dropped before getting %d batches: %d", seed, minFocusBatches, res.Stats.FocusBatches)
		}
		if res.Stats.FocusBatches >= cfg.FocusLooks {
			whole++
		}
	}
	// at a 34% rate, 8 or more of 10 happens under 0.5% of the time
	if whole >= 8 {
		t.Errorf("a test with no cpu or network effect used the whole budget in %d of %d runs", whole, runs)
	}
}

func TestExtremes(t *testing.T) {
	if got := cpuExtremes([]float64{0, 1, 0.5, 0.25}); len(got) != 2 || got[0] != 0 || got[1] != 0.25 {
		t.Errorf("cpu: %v", got)
	}
	if got := cpuExtremes([]float64{0, 2}); len(got) != 2 {
		t.Errorf("all equally fast should keep every level: %v", got)
	}
	if got := latencyExtremes([]int{0, 50, 150}); len(got) != 2 || got[0] != 0 || got[1] != 150 {
		t.Errorf("latency: %v", got)
	}
}

// pairSuite has 4 victims, each broken by its own polluter: v1 fails when p1
// ran before it, and so on. The full-suite order is a shuffle by seed, so the
// victims fail in different trials and their searches can run at once.
type pairSuite struct {
	mu      sync.Mutex
	running int // polluter probes running right now
	most    int // the most that ever ran at once
}

func (p *pairSuite) Run(ctx context.Context, t runner.Trial) runner.TrialResult {
	order := t.Tests
	if len(order) == 0 {
		order = []string{"t.py::p1", "t.py::p2", "t.py::p3", "t.py::p4", "t.py::v1", "t.py::v2", "t.py::v3", "t.py::v4"}
		rand.New(rand.NewSource(t.Seed)).Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
	}
	if len(t.Deselect) > 0 {
		var kept []string
		for _, id := range order {
			if !contains(t.Deselect, id) {
				kept = append(kept, id)
			}
		}
		order = kept
	}
	if t.Probe == "polluter" {
		p.mu.Lock()
		p.running++
		p.most = max(p.most, p.running)
		p.mu.Unlock()
		// long enough that searches running at once overlap
		time.Sleep(5 * time.Millisecond)
		defer func() {
			p.mu.Lock()
			p.running--
			p.mu.Unlock()
		}()
	}

	ran := map[string]bool{}
	var out []runner.TestOutcome
	for _, id := range order {
		name := "m::" + strings.TrimPrefix(id, "t.py::")
		failed := false
		if strings.HasPrefix(name, "m::v") {
			failed = ran["t.py::p"+name[len("m::v"):]]
		}
		ran[id] = true
		out = append(out, runner.TestOutcome{Name: name, NodeID: id, Failed: failed})
	}
	return runner.TrialResult{Trial: t, Tests: out}
}

func TestCampaignSearchesPollutersInParallel(t *testing.T) {
	run := func(workers int) (Result, int) {
		suite := &pairSuite{}
		cfg := Config{DetectTrials: 20, Workers: workers, BaseSeed: 7, CPULevels: []float64{0}, LatencyLevels: []int{0},
			Replays: 5, FindPolluters: true}
		db, runID := newRun(t, cfg)
		res, err := New(cfg, db, runID, suite).Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return res, suite.most
	}

	one, mostOne := run(1)
	four, mostFour := run(4)
	if mostOne != 1 {
		t.Errorf("one worker ran %d probes at once", mostOne)
	}
	if mostFour < 2 || mostFour > 4 {
		t.Errorf("four workers ran at most %d probes at once, want 2 to 4", mostFour)
	}
	// same answers either way
	for _, v := range []string{"m::v1", "m::v2", "m::v3", "m::v4"} {
		a, b := one.Polluters[v], four.Polluters[v]
		if a.Polluter != "m::p"+v[len("m::v"):] || a.Polluter != b.Polluter {
			t.Errorf("%s: one worker found %q, four found %q", v, a.Polluter, b.Polluter)
		}
	}
	// probe counts can differ: one at a time, each search can try the polluters
	// the earlier ones found, which here are never the right one
}

func TestNextWaveSpreadsSameTrialVictims(t *testing.T) {
	// a, b and c failed first in trial 1, d in trial 2: a and d search
	// together, and b and c wait for what a's search finds
	agg := analysis.NewAggregate()
	agg.Add(runner.TrialResult{Trial: runner.Trial{ID: 1, Seed: 10}, Tests: []runner.TestOutcome{
		{Name: "a", Failed: true}, {Name: "b", Failed: true}, {Name: "c", Failed: true}}})
	agg.Add(runner.TrialResult{Trial: runner.Trial{ID: 2, Seed: 20}, Tests: []runner.TestOutcome{{Name: "d", Failed: true}}})
	c := &Campaign{cfg: Config{Workers: 4}, res: Result{Agg: agg}}

	todo := []analysis.Cause{{Test: "a"}, {Test: "b"}, {Test: "c"}, {Test: "d"}}
	var waves [][]string
	for len(todo) > 0 {
		var wave []analysis.Cause
		wave, todo = c.nextWave(todo)
		var names []string
		for _, w := range wave {
			names = append(names, w.Test)
		}
		waves = append(waves, names)
	}
	want := [][]string{{"a", "d"}, {"b"}, {"c"}}
	if !reflect.DeepEqual(waves, want) {
		t.Errorf("waves %v, want %v", waves, want)
	}
}

// leakSuite is ipykernel's trigger_stop problem: leaker starts a thread that
// outlives it, and victim fails with that thread's exception whenever it
// runs after leaker. The traceback names leaker, so no search is needed.
type leakSuite struct {
	mu     sync.Mutex
	probes int
}

func (s *leakSuite) Run(ctx context.Context, t runner.Trial) runner.TrialResult {
	if t.Probe == "polluter" {
		s.mu.Lock()
		s.probes++
		s.mu.Unlock()
	}
	order := t.Tests
	if len(order) == 0 {
		order = []string{"t.py::victim", "t.py::leaker", "t.py::ok"}
		if t.Seed%2 == 0 {
			order[0], order[1] = order[1], order[0]
		}
	}
	leaked := false
	var out []runner.TestOutcome
	for _, id := range order {
		o := runner.TestOutcome{Name: "m::" + strings.TrimPrefix(id, "t.py::"), NodeID: id}
		switch id {
		case "t.py::leaker":
			leaked = true
		case "t.py::victim":
			if leaked {
				o.Failed = true
				o.Message = "pytest.PytestUnhandledThreadExceptionWarning: Exception in thread Thread-3 (trigger_stop)"
				o.ThreadFunc, o.ThreadOrigin, o.ThreadOwner = "trigger_stop", "t.py:12", "m::leaker"
			}
		}
		out = append(out, o)
	}
	return runner.TrialResult{Trial: t, Tests: out}
}

func TestCampaignTrustsTheThreadTraceback(t *testing.T) {
	cfg := Config{DetectTrials: 20, Workers: 2, BaseSeed: 7, CPULevels: []float64{0}, LatencyLevels: []int{0},
		Replays: 5, FindPolluters: true}
	db, runID := newRun(t, cfg)
	suite := &leakSuite{}
	res, err := New(cfg, db, runID, suite).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if suite.probes != 0 {
		t.Errorf("ran %d polluter probes, the traceback already says who started the thread", suite.probes)
	}
	c := analysis.CausesByName(res.Causes())["m::victim"]
	if c == nil || c.Label != "order-dependent" || !strings.Contains(c.Detail, "started by m::leaker (trigger_stop at t.py:12)") {
		t.Errorf("victim: %+v", c)
	}
}

// brokenSuite can't run at all, like a cluster that can't pull the image.
type brokenSuite struct {
	mu   sync.Mutex
	runs int
}

func (b *brokenSuite) Run(ctx context.Context, t runner.Trial) runner.TrialResult {
	b.mu.Lock()
	b.runs++
	b.mu.Unlock()
	return runner.TrialResult{Trial: t, Err: errors.New("pod can't start (ErrImagePull in tests)")}
}

func TestCampaignStopsWhenNothingRuns(t *testing.T) {
	cfg := Config{DetectTrials: 60, Workers: 2, BaseSeed: 1, CPULevels: []float64{0}, LatencyLevels: []int{0}, Replays: 5}
	db, runID := newRun(t, cfg)
	suite := &brokenSuite{}
	_, err := New(cfg, db, runID, suite).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "the first 5 trials couldn't run") || !strings.Contains(err.Error(), "ErrImagePull") {
		t.Errorf("err %v", err)
	}
	// stopped early: a few more may have been in flight, but not all 60
	if suite.runs > 10 {
		t.Errorf("%d trials ran", suite.runs)
	}
}

// once trials have run, a lost one here and there is normal on a cluster
func TestCampaignKeepsGoingAfterLaterErrors(t *testing.T) {
	cfg := Config{DetectTrials: 20, Workers: 1, BaseSeed: 1, CPULevels: []float64{0}, LatencyLevels: []int{0}}
	db, runID := newRun(t, cfg)
	n := 0
	rn := runnerFunc(func(ctx context.Context, tr runner.Trial) runner.TrialResult {
		n++
		if n > 1 {
			return runner.TrialResult{Trial: tr, Err: errors.New("pod failed (Evicted)")}
		}
		return runner.TrialResult{Trial: tr, Tests: []runner.TestOutcome{{Name: "m::ok"}}, Attempts: 2,
			Timing: runner.Timing{Wait: time.Second, Total: 4 * time.Second}}
	})
	res, err := New(cfg, db, runID, rn).Run(context.Background())
	if err != nil || res.Stats.Detect != 20 {
		t.Fatalf("err %v, %d trials", err, res.Stats.Detect)
	}
	if res.Stats.Retried != 1 || res.Stats.Timing.Wait != time.Second || res.Stats.AvgTiming().Total != 200*time.Millisecond {
		t.Errorf("stats %+v, avg %+v", res.Stats, res.Stats.AvgTiming())
	}
}

type runnerFunc func(ctx context.Context, t runner.Trial) runner.TrialResult

func (f runnerFunc) Run(ctx context.Context, t runner.Trial) runner.TrialResult { return f(ctx, t) }
