// Package campaign runs one flakehunt run from start to finish:
//
//  1. detect: full-suite trials spread over every condition, to find flaky tests
//  2. replay: rerun each flaky test's failing seed, to see if the seed alone causes it
//  3. polluters: for seed-dependent tests, find the earlier test that breaks them
//  4. focus: for flaky tests whose cause still isn't clear, run extra trials of
//     only those tests, a batch at a time, until the cause is clear or the
//     budget runs out
//
// Results are only ever handled on the calling goroutine, so it's the only
// writer to the db and the aggregate needs no locks.
package campaign

import (
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/daphnezlin/flakehunt/internal/analysis"
	"github.com/daphnezlin/flakehunt/internal/runner"
	"github.com/daphnezlin/flakehunt/internal/store"
)

type Config struct {
	DetectTrials  int // full-suite trials
	Workers       int
	CPULevels     []float64
	LatencyLevels []int
	BaseSeed      int64
	Replays       int  // reruns per flaky test's failing seed, 0 = off
	FindPolluters bool // polluter search for seed-dependent tests
	FocusBatch    int  // trials per focus batch, 0 = no focus stage
	FocusLooks    int  // most focus batches to run
	Log           io.Writer
}

func (c Config) focusOn() bool { return c.FocusBatch > 0 && c.FocusLooks > 0 }

// Alpha is the threshold for the final verdicts. With focus on, a test can
// stop being focused at the check after detection or after any batch but the
// last, so there are FocusLooks early checks, each using analysis.InterimAlpha.
func (c Config) Alpha() float64 {
	if !c.focusOn() {
		return analysis.DefaultAlpha
	}
	return analysis.FinalAlpha(c.FocusLooks)
}

// hintP: a raw trend p-value below this counts as a hint that a test might be
// cpu or network sensitive. It's deliberately loose, since it's never used for
// a verdict, only to decide what focus trials vary and which tests are still
// worth focusing on.
const hintP = 0.5

// minFocusBatches: a test gets at least this many focus batches before it can
// be dropped for showing no hint of an effect. Right after detection there are
// only about 20 trials per cpu level, and a real but small effect often doesn't
// show yet: in simulations, dropping tests straight away lost about a third of
// the 19% vs 33% effects that a few more batches would have caught.
const minFocusBatches = 2

// harshShare is a cautious guess at the share of a test's trials that run at
// its harshest condition: a third in detection (3 cpu levels), half in focus
// batches. A smaller share makes a strong trend easier to show, so using the
// smallest one keeps tests rather than dropping them too early.
const harshShare = 1.0 / 3

// Stats is what a run cost.
type Stats struct {
	Detect, Replay, Probe, Focus int // trials per stage
	FocusBatches                 int // focus batches actually run
	TestExecutions               int // tests run across every trial, the real cost on a big suite

	// wall time per stage, to see where speeding things up would pay off.
	// Detection is one big batch of independent trials, while the polluter
	// search runs one probe at a time, so extra workers only help some stages
	DetectTime, ReplayTime, ProbeTime, FocusTime time.Duration

	Retried int           // trials that needed more than one try (see runner.WithRetries)
	Timing  runner.Timing // added up over every trial, see AvgTiming
}

// AvgTiming is where an average trial's time went.
func (s Stats) AvgTiming() runner.Timing {
	n := time.Duration(s.Trials())
	if n == 0 {
		return runner.Timing{}
	}
	t := s.Timing
	return runner.Timing{Wait: t.Wait / n, Startup: t.Startup / n, Tests: t.Tests / n, Total: t.Total / n}
}

func (s Stats) Trials() int { return s.Detect + s.Replay + s.Probe + s.Focus }

type Result struct {
	Agg       *analysis.Aggregate
	Replays   map[string]*analysis.Count
	Polluters map[string]analysis.PolluterResult
	Alpha     float64
	Stats     Stats
}

func (r Result) Causes() []analysis.Cause {
	return analysis.AnalyzeAt(r.Agg, r.Replays, r.Polluters, r.Alpha)
}

type stage int

const (
	detect stage = iota
	replay
	probe
	focus
)

type Campaign struct {
	cfg    Config
	db     *store.Store
	runID  int64
	rn     runner.Runner
	lastID int // highest trial id used so far

	ran, broken int // trials that ran, and that failed to before any did (see checkBroken)
	res         Result
	// guards lastID and res while polluter searches run in parallel. Every
	// other stage records results from one goroutine
	mu  sync.Mutex
	now func() time.Time // a fake clock in tests

	focused map[string]int  // focus batches each test has been in
	dropped map[string]bool // tests no longer focused for showing no effect
}

func New(cfg Config, db *store.Store, runID int64, rn runner.Runner) *Campaign {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	return &Campaign{cfg: cfg, db: db, runID: runID, rn: rn, now: time.Now,
		focused: map[string]int{}, dropped: map[string]bool{}}
}

// Run does every stage. If ctx is cancelled it stops early and returns what
// it has; everything finished so far is already saved.
func (c *Campaign) Run(ctx context.Context) (Result, error) {
	c.res = Result{
		Agg:       analysis.NewAggregate(),
		Replays:   map[string]*analysis.Count{},
		Polluters: map[string]analysis.PolluterResult{},
		Alpha:     c.cfg.Alpha(),
	}

	trials := runner.MakeTrials(c.cfg.DetectTrials, c.cfg.CPULevels, c.cfg.LatencyLevels, c.cfg.BaseSeed)
	c.lastID = len(trials)
	st := &c.res.Stats
	start := c.now()
	err := c.runBatch(ctx, trials, detect, "trials")
	st.DetectTime = c.now().Sub(start)
	if err != nil {
		return c.res, err
	}

	type step struct {
		run  func(context.Context) error
		took *time.Duration
	}
	var steps []step
	if c.cfg.Replays > 0 {
		steps = append(steps, step{c.replay, &st.ReplayTime})
	}
	if c.cfg.FindPolluters {
		steps = append(steps, step{c.findPolluters, &st.ProbeTime})
	}
	if c.cfg.focusOn() {
		steps = append(steps, step{c.focus, &st.FocusTime})
	}
	for _, s := range steps {
		if ctx.Err() != nil {
			break
		}
		start := c.now()
		err := s.run(ctx)
		// saved before checking err so an interrupted run still shows where
		// its time went
		*s.took = c.now().Sub(start)
		if err != nil {
			return c.res, err
		}
	}
	return c.res, nil
}

// runBatch runs trials in parallel and records each result as it comes in.
func (c *Campaign) runBatch(ctx context.Context, trials []runner.Trial, st stage, what string) error {
	if len(trials) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := runner.RunAll(ctx, c.rn, trials, c.cfg.Workers)
	done := 0
	for res := range results {
		if err := c.record(res, st); err != nil {
			cancel()
			for range results { // let the workers stop
			}
			return err
		}
		if err := c.checkBroken(res); err != nil {
			fmt.Fprintln(c.cfg.Log)
			cancel()
			for range results {
			}
			return err
		}
		done++
		if res.Err != nil {
			fmt.Fprintf(c.cfg.Log, "\n  trial %d: infrastructure error: %v\n", res.Trial.ID, res.Err)
		}
		fmt.Fprintf(c.cfg.Log, "\r  %d/%d %s done", done, len(trials), what)
	}
	fmt.Fprintln(c.cfg.Log)
	return nil
}

// checkBroken stops a run whose first trials all failed for infrastructure
// reasons, like an image the cluster can't pull. Without it, every trial
// fails the same way and the run ends with "no flaky tests found", which
// looks like a result. Once any trial has run, later errors are just
// counted, since a few lost trials on a busy cluster are normal.
func (c *Campaign) checkBroken(res runner.TrialResult) error {
	switch {
	case res.Err == nil:
		c.ran++
	case c.ran == 0:
		c.broken++
		if c.broken >= max(brokenAfter, c.cfg.Workers) {
			return fmt.Errorf("the first %d trials couldn't run, stopping: %w", c.broken, res.Err)
		}
	}
	return nil
}

// brokenAfter is the fewest failed trials before giving up on a run. Running
// more workers raises it, since that many trials start at once.
const brokenAfter = 5

func (c *Campaign) record(res runner.TrialResult, st stage) error {
	if err := c.db.SaveTrial(c.runID, res); err != nil {
		return fmt.Errorf("save trial %d: %w", res.Trial.ID, err)
	}
	s := &c.res.Stats
	s.TestExecutions += len(res.Tests)
	if res.Attempts > 1 {
		s.Retried++
	}
	s.Timing.Wait += res.Timing.Wait
	s.Timing.Startup += res.Timing.Startup
	s.Timing.Tests += res.Timing.Tests
	s.Timing.Total += res.Timing.Total
	switch st {
	case detect:
		s.Detect++
		c.res.Agg.Add(res)
	case focus:
		s.Focus++
		c.res.Agg.Add(res)
	case replay:
		s.Replay++
		countReplay(c.res.Replays, res)
	case probe:
		s.Probe++
	}
	return nil
}

// countReplay counts how each target test did. Same counting as
// store.LoadReplays so live and saved reports match.
func countReplay(counts map[string]*analysis.Count, res runner.TrialResult) {
	targets := map[string]bool{}
	for _, name := range res.Trial.ReplayFor {
		targets[name] = true
	}
	for _, o := range res.Tests {
		// a skip counts as a pass, like in the detection counts
		if !targets[o.Name] {
			continue
		}
		cnt := counts[o.Name]
		if cnt == nil {
			cnt = &analysis.Count{}
			counts[o.Name] = cnt
		}
		cnt.Runs++
		if o.Failed {
			cnt.Failures++
		}
	}
}

// replayRounds is how many rounds of replays a test can get at most.
const replayRounds = 3

// replayLuck: a seed gets enough replays that a test it doesn't really cause
// has under this chance of failing all of them anyway, up to Config.Replays.
// The verdict only needs under 5% (analysis.SeedDetermined), but a streak that
// lucky would get the test mislabelled, so the bar here is much stricter. A
// test that fails 5% of the time anyway gets 3 replays, and one that fails 25%
// or more still gets 5 like before.
const replayLuck = 0.001

// replay reruns each flaky test's first failing seed with no cpu limit or
// latency. If it fails every time, the seed (test order or random data) may be
// enough to cause it. If it sometimes passes, something else is involved.
//
// "Failed every replay" only means something if the test usually passes: one
// that fails 90% of the time anyway fails 5 replays in a row 59% of the time.
// So a test that fails often gets more replays than one that rarely fails
// (see replaysFor). When every replay so far failed but that's not convincing
// yet, it gets another round, up to replayRounds. A test the seed really
// breaks keeps failing and the evidence adds up quickly.
//
// Tests whose first failure was in the same trial share its seed, so one
// replay of that seed checks all of them. On a real suite one bad test often
// breaks a whole class at once, and replaying per test would rerun the same
// seed once for every victim.
//
// Replays also stop shortly after the last test they're checking (see
// replayCut), since the rest of the suite can't affect it.
func (c *Campaign) replay(ctx context.Context) error {
	var targets []string
	for _, s := range c.res.Agg.Sorted() {
		if s.Flaky() {
			targets = append(targets, s.Name)
		}
	}

	for round := 1; round <= replayRounds && len(targets) > 0 && ctx.Err() == nil; round++ {
		var seeds []int64
		bySeed := map[int64][]string{}
		for _, name := range targets {
			seed := c.res.Agg.Tests[name].Failing[0].Seed
			if bySeed[seed] == nil {
				seeds = append(seeds, seed)
			}
			bySeed[seed] = append(bySeed[seed], name)
		}
		var trials []runner.Trial
		for _, seed := range seeds {
			names := bySeed[seed]
			// every test in the group first failed in a trial with this seed,
			// and the order only depends on the seed, so any of them will do
			cut := replayCut(c.res.Agg.Tests[names[0]].FirstFailure, names)
			for i := 0; i < c.replaysFor(names, round); i++ {
				c.lastID++
				trials = append(trials, runner.Trial{ID: c.lastID, Seed: seed, ReplayFor: names, Deselect: cut})
			}
		}
		if round == 1 {
			fmt.Fprintf(c.cfg.Log, "  replaying %d failing seed(s) for %d flaky test(s)\n", len(seeds), len(targets))
		} else {
			fmt.Fprintf(c.cfg.Log, "  more replays for %d test(s) that failed every replay but fail often anyway\n", len(targets))
		}
		if err := c.runBatch(ctx, trials, replay, "replays"); err != nil {
			return err
		}

		targets = nil
		for _, cause := range analysis.AnalyzeAt(c.res.Agg, c.res.Replays, nil, c.res.Alpha) {
			r := cause.Replays
			if r.Runs > 0 && r.Failures == r.Runs && !cause.SeedDetermined() {
				targets = append(targets, cause.Test)
			}
		}
	}
	return nil
}

// replaysFor is how many replays a seed shared by these tests gets this
// round. The first round is enough that a test the seed doesn't cause would
// pass at least one with probability 1 - replayLuck, for the test that fails
// most often anyway, at most Config.Replays. Later rounds only happen when
// that wasn't enough for the verdict, and get the full Config.Replays.
func (c *Campaign) replaysFor(names []string, round int) int {
	if round > 1 {
		return c.cfg.Replays
	}
	n := 1
	for _, name := range names {
		rate := c.res.Agg.Tests[name].FullSuiteRate()
		k := 1
		for k < c.cfg.Replays && math.Pow(rate, float64(k)) >= replayLuck {
			k++
		}
		n = max(n, k)
	}
	return min(n, c.cfg.Replays)
}

// replayCut is the tests a replay of this order can skip: everything after
// the test that comes right after the last target. Tests that run after a
// target can't affect it. The one right after the last target is kept
// because which fixtures pytest tears down after a test depends on the next
// test, so this way the last target's teardown is the same as in the original
// run too.
//
// Skipped tests are deselected rather than left off the command line, so
// pytest still collects (imports) every test file like in the original run,
// and pytest-randomly shuffles the same tests into the same order. That's
// checked on pytest 7 and 8.
//
// --deselect matches by prefix: deselecting t.py::test_one also drops
// t.py::test_one_more. So a test isn't deselected if a test we keep starts
// with its id. It just runs in its usual place after the cut, where it can't
// affect anything. Returns nil (replay the whole suite) if any test has no
// node id.
func replayCut(order []runner.TestOutcome, targets []string) []string {
	last := -1
	for i, o := range order {
		if o.NodeID == "" {
			return nil
		}
		if contains(targets, o.Name) {
			last = i
		}
	}
	if last < 0 || last+2 >= len(order) {
		return nil
	}
	keep := order[:last+2]
	var cut []string
	for _, o := range order[last+2:] {
		clash := false
		for _, k := range keep {
			if strings.HasPrefix(k.NodeID, o.NodeID) {
				clash = true
				break
			}
		}
		if !clash {
			cut = append(cut, o.NodeID)
		}
	}
	return cut
}

// findPolluters runs FindPolluter for every seed-dependent test.
//
// Each search is a chain of probes where the next one depends on the last, so
// one search can't use more than one worker. Searches for different tests
// don't depend on each other though, so up to Workers of them run at once.
//
// Polluters already found are passed on to later searches. When one test
// breaks many others, every victim after the first is checked against it in
// one probe instead of a full binary search. To keep that, searches run in
// waves: every search in a wave starts with the polluters found by earlier
// waves, and tests that failed in the same trial go in different waves (see
// nextWave). It doesn't depend on which search finished first, so the same
// probe results always give the same answers.
func (c *Campaign) findPolluters(ctx context.Context) error {
	// every test whose failing seed failed every replay, even if a trend test
	// also flagged cpu or latency: a chance trend shouldn't stop us finding the
	// real cause and a minimal repro
	var todo []analysis.Cause
	for _, cause := range analysis.AnalyzeAt(c.res.Agg, c.res.Replays, nil, c.res.Alpha) {
		if cause.ThreadExplained() {
			// the traceback already says which test started the thread
			from := cause.ThreadOwner
			if from == "" {
				from = "the project's own code (" + cause.ThreadCode + ")"
			}
			fmt.Fprintf(c.cfg.Log, "  not searching for what breaks %s: its thread came from %s\n", cause.Test, from)
			continue
		}
		if cause.SeedDetermined() {
			todo = append(todo, cause)
		}
	}

	var known []string
	for len(todo) > 0 && ctx.Err() == nil {
		var wave []analysis.Cause
		wave, todo = c.nextWave(todo)
		results := make([]analysis.PolluterResult, len(wave))
		errs := make([]error, len(wave))
		var wg sync.WaitGroup
		for i, cause := range wave {
			fmt.Fprintf(c.cfg.Log, "  searching for what breaks %s\n", cause.Test)
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = c.searchPolluter(ctx, cause, known)
			}()
		}
		wg.Wait()

		// saved in order, so the db and the log don't depend on timing
		for i, cause := range wave {
			if errs[i] != nil {
				return errs[i]
			}
			result := results[i]
			if result.Polluter != "" && !contains(known, result.Polluter) {
				known = append(known, result.Polluter)
			}
			if err := c.db.SavePolluter(c.runID, cause.Test, result); err != nil {
				return err
			}
			c.res.Polluters[cause.Test] = result
		}
	}
	return nil
}

// nextWave picks up to Workers searches to run together. Tests that failed in
// the same trial were probably broken by the same test, so only the first of
// them goes in a wave and the rest wait: once its polluter is known, each of
// them takes 2 probes instead of a whole search. In ipykernel, 8 tests failed
// in the same trial after test_embed_kernel_func, and searching them together
// would have meant 8 full searches.
func (c *Campaign) nextWave(todo []analysis.Cause) (wave, rest []analysis.Cause) {
	seeds := map[int64]bool{}
	for _, cause := range todo {
		seed := c.res.Agg.Tests[cause.Test].Failing[0].Seed
		if len(wave) < max(1, c.cfg.Workers) && !seeds[seed] {
			seeds[seed] = true
			wave = append(wave, cause)
		} else {
			rest = append(rest, cause)
		}
	}
	return wave, rest
}

// searchPolluter is one test's polluter search. It runs on its own goroutine,
// so anything shared goes through c.mu.
func (c *Campaign) searchPolluter(ctx context.Context, cause analysis.Cause, known []string) (analysis.PolluterResult, error) {
	s := c.res.Agg.Tests[cause.Test]
	seed := s.Failing[0].Seed
	victim, before := splitAt(s.FirstFailure, cause.Test)

	var saveErr error
	probeFn := func(nodeIDs []string, seed int64) (bool, bool, error) {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		c.mu.Lock()
		c.lastID++
		id := c.lastID
		c.mu.Unlock()
		res := c.rn.Run(ctx, runner.Trial{ID: id, Seed: seed, ReplayFor: []string{cause.Test}, Probe: "polluter", Tests: nodeIDs})
		c.mu.Lock()
		err := c.record(res, probe)
		c.mu.Unlock()
		if err != nil {
			saveErr = err
			return false, false, err
		}
		if res.Err != nil {
			return false, false, res.Err
		}
		if res.TimedOut {
			return false, false, fmt.Errorf("timed out")
		}
		for _, o := range res.Tests {
			// a skip counts as a pass. A test that skips itself when nothing
			// broke it would otherwise never look like it passed alone
			if o.Name == cause.Test {
				return o.Failed, true, nil
			}
		}
		return false, false, nil
	}

	result := analysis.FindPolluter(victim, before, known, seed, cause.BaseRate, probeFn)
	return result, saveErr
}

// focus runs batches of trials containing only the tests whose cause is
// still unclear, checking after each batch and stopping as soon as every one
// is explained or the batch budget runs out. Each focused trial runs 1 or 2
// tests instead of the whole suite, which is where the savings come from on a
// real project.
//
// Focused trials only use the mildest and harshest cpu limit (and latency, if
// varied). That's the most efficient way to detect a trend: the middle levels
// add trials but barely any evidence, since the difference between the ends is
// what the test picks up.
//
// Tests that still show no hint of a cpu or network effect after
// minFocusBatches are dropped, so a test that's flaky for some other reason
// doesn't use up the whole budget. So are tests that fail so rarely they
// couldn't show a trend even if every failure from here on landed at the
// harshest level (see couldShowTrend). Dropping a test early can only make a
// false "timing" or "network" less likely, so the alpha from Config.Alpha
// still holds.
//
// Order-dependent and random-data tests never get here: replays and the
// polluter search already explain them, and running them without the rest of
// the suite would hide order problems anyway.
func (c *Campaign) focus(ctx context.Context) error {
	cpus := cpuExtremes(c.cfg.CPULevels)
	for batch := 1; batch <= c.cfg.FocusLooks; batch++ {
		groups, dropped := c.focusTargets(batch)
		for _, d := range dropped {
			fmt.Fprintf(c.cfg.Log, "  stopped focusing on %s: %s after %d batches\n", d.name, d.why, c.focused[d.name])
		}
		if len(groups) == 0 || ctx.Err() != nil {
			return nil
		}

		var trials []runner.Trial
		var n, noNet int
		for gi, g := range groups {
			// each group gets a full batch, so splitting tests up doesn't
			// leave any of them with fewer trials than before
			ts := runner.MakeTrials(c.cfg.FocusBatch, cpus, g.latencies, c.cfg.BaseSeed+int64(batch)*100+int64(gi))
			for i := range ts {
				c.lastID++
				ts[i].ID = c.lastID
				ts[i].Tests = g.nodeIDs
				ts[i].Probe = "focus"
			}
			trials = append(trials, ts...)
			n += len(g.names)
			if len(g.latencies) < 2 {
				noNet += len(g.names)
			}
		}
		note := ""
		if noNet > 0 && len(c.cfg.LatencyLevels) > 1 {
			note = fmt.Sprintf(", %d without latency (no sign of a network effect)", noNet)
		}
		fmt.Fprintf(c.cfg.Log, "  focus batch %d/%d on %d unclear test(s)%s\n", batch, c.cfg.FocusLooks, n, note)
		if err := c.runBatch(ctx, trials, focus, "focused trials"); err != nil {
			return err
		}
		c.res.Stats.FocusBatches = batch
		for _, g := range groups {
			for _, name := range g.names {
				c.focused[name]++
			}
		}
	}
	return nil
}

// focusDrop is a test dropped from focus, and why.
type focusDrop struct{ name, why string }

// focusGroup is a set of tests that share focus trials.
type focusGroup struct {
	names, nodeIDs []string
	latencies      []int
}

// focusTargets is every flaky test that's still "nondeterministic" or
// "unknown" at this check, that we can rerun on its own, and that's still
// worth focusing on. A cause only counts as found at an early check if it
// clears analysis.InterimAlpha.
//
// Tests with a hint of a network effect go in one group, with trials at no
// latency and the highest latency. The rest go in another with no latency at
// all, so their trials skip toxiproxy (one less container each) and all go to
// the cpu comparison. dropped is the tests dropped at this check, before batch.
func (c *Campaign) focusTargets(batch int) (groups []focusGroup, dropped []focusDrop) {
	net := focusGroup{latencies: latencyExtremes(c.cfg.LatencyLevels)}
	still := focusGroup{latencies: []int{0}}
	if len(c.cfg.LatencyLevels) == 0 {
		still.latencies = nil
	}

	causes := analysis.AnalyzeAt(c.res.Agg, c.res.Replays, c.res.Polluters, analysis.InterimAlpha)
	for _, cause := range causes {
		if cause.Label != "nondeterministic" && cause.Label != "unknown" {
			continue
		}
		if c.dropped[cause.Test] {
			continue
		}
		victim, _ := splitAt(c.res.Agg.Tests[cause.Test].FirstFailure, cause.Test)
		if victim.NodeID == "" {
			continue
		}
		cpuHint := cause.CPUTested && cause.CPUp < hintP
		netHint := cause.NetTested && cause.NetP < hintP
		why := ""
		if c.focused[cause.Test] >= minFocusBatches {
			s := c.res.Agg.Tests[cause.Test]
			remaining := (c.cfg.FocusLooks - batch + 1) * c.cfg.FocusBatch
			switch {
			case !cpuHint && !netHint:
				why = "no sign of a cpu or network effect"
			case !couldShowTrend(s.Failures, s.Runs, remaining, c.res.Alpha):
				why = "fails too rarely to ever show a cpu or network effect"
			}
		}
		if why != "" {
			c.dropped[cause.Test] = true
			dropped = append(dropped, focusDrop{cause.Test, why})
			continue
		}
		g := &still
		if len(c.cfg.LatencyLevels) > 1 && (netHint || !cause.NetTested) {
			g = &net
		}
		g.names = append(g.names, cause.Test)
		g.nodeIDs = append(g.nodeIDs, victim.NodeID)
	}
	for _, g := range []focusGroup{net, still} {
		if len(g.names) > 0 {
			groups = append(groups, g)
		}
	}
	return groups, dropped
}

// cpuExtremes is the cpu levels that slow tests down the least and the most,
// in config order. If every level is equally slow, all of them.
func cpuExtremes(levels []float64) []float64 {
	if len(levels) < 2 {
		return levels
	}
	lo, hi := levels[0], levels[0]
	for _, l := range levels {
		if analysis.Slowdown(l) < analysis.Slowdown(lo) {
			lo = l
		}
		if analysis.Slowdown(l) > analysis.Slowdown(hi) {
			hi = l
		}
	}
	if analysis.Slowdown(lo) == analysis.Slowdown(hi) {
		return levels
	}
	return []float64{lo, hi}
}

// latencyExtremes is the lowest and highest latency.
func latencyExtremes(levels []int) []int {
	if len(levels) < 2 {
		return levels
	}
	lo, hi := levels[0], levels[0]
	for _, l := range levels {
		lo, hi = min(lo, l), max(hi, l)
	}
	return []int{lo, hi}
}

func splitAt(outcomes []runner.TestOutcome, name string) (runner.TestOutcome, []runner.TestOutcome) {
	for i, o := range outcomes {
		if o.Name == name {
			return o, outcomes[:i]
		}
	}
	return runner.TestOutcome{Name: name}, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// couldShowTrend says if a test could still end up with a significant trend
// by the end of the focus budget. The strongest trend k failures can show is
// all of them at the harshest level, which a permutation test scores about
// harshShare^k. k is the failures so far plus how many more the test would
// likely have in the remaining trials at its rate so far. A test that failed
// once in 170 trials, with 250 to go, expects about 2.5 failures in total, and
// even all at the harshest level that's (1/3)^2.5 = 0.06, so it can't get
// under the final alpha of 0.04 and isn't worth the trials.
func couldShowTrend(failures, runs, remaining int, alpha float64) bool {
	if runs == 0 {
		return true
	}
	k := float64(failures) + float64(remaining)*float64(failures)/float64(runs)
	return math.Pow(harshShare, k) < alpha
}
