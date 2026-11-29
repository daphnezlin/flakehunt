package analysis

import (
	"fmt"
	"math"

	"github.com/daphnezlin/flakehunt/internal/runner"
)

// PolluterResult is what the polluter search found for one seed-dependent test.
type PolluterResult struct {
	FailsAlone   bool   // fails with only itself run, so it's not other tests
	AnySeed      bool   // also fails alone with other seeds, so it's not the seed's random data
	Polluter     string // test name, "" if none found
	PolluterNode string
	VictimNode   string
	Note         string // why the search stopped early, if it did
	Unreproduced bool   // passed when rerun in the exact failing order
	Probes       int    // pytest runs used
}

// prober runs exactly these tests in this order with this seed and reports
// whether the victim failed. ran is false if the victim had no result.
type prober func(nodeIDs []string, seed int64) (failed, ran bool, err error)

// FindPolluter works out why victim fails with seed. before is every test
// that ran before it in the failing run, in order. known is polluters already
// found for other tests in this run. baseRate is how often it fails anyway.
//
//  1. run the victim alone. failing here means other tests aren't the cause.
//     Then run it alone with other seeds: if one passes, it's the random
//     values this seed produces. If it fails whatever the seed, it never
//     passes on its own and needs an earlier test to set something up
//  2. if a known polluter ran before it, run just that + victim. one test
//     often breaks many, so this usually settles it in one probe
//  3. run everything before it + victim, to make sure the failure reproduces
//  4. binary search: keep whichever half of the earlier tests still makes it fail
//
// Assumes one test is enough to pollute. If neither half fails on its own,
// it needs several tests together and we stop and say so.
func FindPolluter(victim runner.TestOutcome, before []runner.TestOutcome, known []string,
	seed int64, baseRate float64, probe prober) PolluterResult {
	res := PolluterResult{VictimNode: victim.NodeID}
	if victim.NodeID == "" {
		res.Note = "no file path in results, can't rerun single tests"
		return res
	}

	runSeed := func(tests []runner.TestOutcome, seed int64) (bool, bool) {
		ids := make([]string, 0, len(tests)+1)
		for _, t := range tests {
			ids = append(ids, t.NodeID)
		}
		ids = append(ids, victim.NodeID)
		res.Probes++
		failed, ran, err := probe(ids, seed)
		if err != nil {
			res.Note = fmt.Sprintf("probe run failed: %v", err)
			return false, false
		}
		if !ran {
			res.Note = "test didn't run in a probe, can't continue"
		}
		return failed, ran
	}
	run := func(tests []runner.TestOutcome) (bool, bool) { return runSeed(tests, seed) }

	failed, ok := run(nil)
	if !ok {
		return res
	}
	if failed {
		res.FailsAlone = true
		// failing every other seed only counts if it's unlikely for a test
		// that fails this often anyway, same as the replay check
		for i := 1; i <= seedRunsNeeded(baseRate); i++ {
			failed, ok := runSeed(nil, otherSeed(seed, i))
			if !ok || !failed {
				return res
			}
		}
		res.AnySeed = true
		return res
	}

	var cands []runner.TestOutcome
	for _, t := range before {
		if t.NodeID != "" {
			cands = append(cands, t)
		}
	}
	if len(cands) == 0 {
		res.Note = "passes alone but nothing ran before it"
		return res
	}

	for _, name := range known {
		for _, t := range cands {
			if t.Name != name {
				continue
			}
			failed, ok = run([]runner.TestOutcome{t})
			if !ok {
				return res
			}
			if failed {
				res.Polluter, res.PolluterNode = t.Name, t.NodeID
				return res
			}
		}
	}

	failed, ok = run(cands)
	if !ok {
		return res
	}
	if !failed {
		res.Note = "passed when rerun in the same order, couldn't reproduce"
		res.Unreproduced = true
		return res
	}

	for len(cands) > 1 {
		half := len(cands) / 2
		first, second := cands[:half], cands[half:]
		if failed, ok = run(first); !ok {
			return res
		} else if failed {
			cands = first
			continue
		}
		if failed, ok = run(second); !ok {
			return res
		} else if failed {
			cands = second
			continue
		}
		res.Note = "fails only when several earlier tests run together"
		return res
	}

	res.Polluter = cands[0].Name
	res.PolluterNode = cands[0].NodeID
	return res
}

// seedRunsNeeded is how many other seeds a test has to fail alone with before
// that's convincing: the smallest n with baseRate^n < 0.05, at most 10.
func seedRunsNeeded(baseRate float64) int {
	if baseRate <= 0 {
		return 1
	}
	if baseRate >= 1 {
		return 10
	}
	n := int(math.Floor(math.Log(0.05)/math.Log(baseRate))) + 1
	return min(max(n, 1), 10)
}

// otherSeed is the ith seed that isn't seed, kept in pytest-randomly's range.
func otherSeed(seed int64, i int) int64 {
	s := (seed + int64(i)*104729) & 0x7fffffff
	if s == seed {
		s = (s + 1) & 0x7fffffff
	}
	return s
}
