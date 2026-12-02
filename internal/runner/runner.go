package runner

import "context"

// Trial is one run of the suite.
type Trial struct {
	ID        int
	Seed      int64   // pytest-randomly seed (controls order + random data)
	CPUs      float64 // cpu limit for this trial, 0 = no limit
	LatencyMS int     // network latency added to the service, 0 = none

	// set on replay and probe trials: the flaky tests this rerun is checking.
	// A replay can check several tests that failed with the same seed.
	// These trials don't count towards failure rates
	ReplayFor []string
	Probe     string   // "polluter" for polluter search runs
	Tests     []string // node ids to run in this order, empty = whole suite

	// node ids to skip. They're still collected, so test files get imported
	// exactly like in a whole-suite run, and the rest keep the same order
	Deselect []string
}

type TrialResult struct {
	Trial    Trial
	CPUSet   string // cores the trial was pinned to, "" if not pinned
	Node     string // kubernetes node the trial ran on, "" with docker
	Tests    []TestOutcome
	TimedOut bool
	Err      error // infra problem, not a test failure
}

// Runner runs a trial, in a docker container (DockerRunner) or a kubernetes
// pod (KubeRunner).
type Runner interface {
	Run(ctx context.Context, t Trial) TrialResult
}
