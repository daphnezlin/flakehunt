package analysis

import (
	"fmt"
	"strings"
	"testing"

	"github.com/daphnezlin/flakehunt/internal/runner"
)

func outcomes(names ...string) []runner.TestOutcome {
	out := make([]runner.TestOutcome, len(names))
	for i, n := range names {
		out[i] = runner.TestOutcome{Name: n, NodeID: "t.py::" + n}
	}
	return out
}

// fakeSuite fails the victim when every test in breaks ran before it
func fakeSuite(victim string, breaks ...string) prober {
	return func(ids []string, _ int64) (bool, bool, error) {
		if ids[len(ids)-1] != "t.py::"+victim {
			return false, false, fmt.Errorf("victim should run last")
		}
		ran := strings.Join(ids[:len(ids)-1], " ")
		for _, b := range breaks {
			if !strings.Contains(ran, "t.py::"+b) {
				return false, true, nil
			}
		}
		return len(breaks) > 0, true, nil
	}
}

func TestFindPolluter(t *testing.T) {
	before := outcomes("a", "b", "c", "d", "e", "f", "g", "polluter", "h", "i")
	victim := outcomes("victim")[0]

	res := FindPolluter(victim, before, nil, 1, 0.1, fakeSuite("victim", "polluter"))
	if res.Polluter != "polluter" || res.PolluterNode != "t.py::polluter" {
		t.Fatalf("got %+v", res)
	}
	// alone + full order + at most 2 per halving
	if res.Probes > 2+2*4 {
		t.Errorf("too many probes: %d", res.Probes)
	}
}

func TestFindPolluterTriesKnownFirst(t *testing.T) {
	// like webssh: one test breaks a whole class, so after the first search
	// every other victim should only need alone + one probe with the polluter
	before := outcomes("a", "b", "c", "d", "e", "f", "g", "polluter", "h", "i")
	res := FindPolluter(outcomes("victim")[0], before, []string{"elsewhere", "polluter"}, 1, 0.1, fakeSuite("victim", "polluter"))
	if res.Polluter != "polluter" || res.Probes != 2 {
		t.Errorf("got %+v", res)
	}
	// a known polluter that doesn't break this test falls back to the search
	res = FindPolluter(outcomes("victim")[0], before, []string{"c"}, 1, 0.1, fakeSuite("victim", "polluter"))
	if res.Polluter != "polluter" || res.Probes < 4 {
		t.Errorf("fallback: got %+v", res)
	}
}

func TestFindPolluterFailsAlone(t *testing.T) {
	// fails on its own with its seed but not another one: random data. One
	// extra seed is enough at a 10% failure rate
	onlySeed1 := func(ids []string, seed int64) (bool, bool, error) { return seed == 1, true, nil }
	res := FindPolluter(outcomes("victim")[0], outcomes("a", "b"), nil, 1, 0.1, onlySeed1)
	if !res.FailsAlone || res.AnySeed || res.Probes != 2 {
		t.Errorf("got %+v", res)
	}
}

func TestFindPolluterAnySeed(t *testing.T) {
	// like ipykernel's test_embed_kernel_func: fails on its own with every
	// seed, so it's not random data, it needs an earlier test to set it up
	alwaysFails := func(ids []string, _ int64) (bool, bool, error) { return true, true, nil }
	res := FindPolluter(outcomes("victim")[0], outcomes("a"), nil, 1, 0.55, alwaysFails)
	// 0.55^6 is the first power under 0.05, so 6 other seeds after the first run alone
	if !res.FailsAlone || !res.AnySeed || res.Probes != 7 {
		t.Errorf("got %+v", res)
	}

	// real random data: only the original seed breaks it
	onlySeed1 := func(ids []string, seed int64) (bool, bool, error) { return seed == 1, true, nil }
	res = FindPolluter(outcomes("victim")[0], outcomes("a"), nil, 1, 0.03, onlySeed1)
	if !res.FailsAlone || res.AnySeed || res.Probes != 2 {
		t.Errorf("random data: got %+v", res)
	}
}

func TestSeedRunsNeeded(t *testing.T) {
	for _, c := range []struct {
		rate float64
		want int
	}{{0, 1}, {0.03, 1}, {0.2, 2}, {0.5, 5}, {0.55, 6}, {0.9, 10}, {1, 10}} {
		if got := seedRunsNeeded(c.rate); got != c.want {
			t.Errorf("seedRunsNeeded(%v) = %d, want %d", c.rate, got, c.want)
		}
	}
	if otherSeed(5, 1) == 5 || otherSeed(5, 1) == otherSeed(5, 2) {
		t.Error("other seeds should differ from the seed and each other")
	}
}

func TestFindPolluterNeedsTwo(t *testing.T) {
	// fails only if both "a" and "h" ran first, which halving can't isolate
	res := FindPolluter(outcomes("victim")[0], outcomes("a", "b", "c", "d", "e", "f", "g", "h"), nil, 1, 0.1,
		fakeSuite("victim", "a", "h"))
	if res.Polluter != "" || !strings.Contains(res.Note, "several") {
		t.Errorf("got %+v", res)
	}
}

func TestFindPolluterCantReproduce(t *testing.T) {
	neverFails := func(ids []string, _ int64) (bool, bool, error) { return false, true, nil }
	res := FindPolluter(outcomes("victim")[0], outcomes("a", "b"), nil, 1, 0.1, neverFails)
	if res.FailsAlone || res.Polluter != "" || !res.Unreproduced || !strings.Contains(res.Note, "couldn't reproduce") {
		t.Errorf("got %+v", res)
	}
}

func TestFindPolluterNoNodeID(t *testing.T) {
	res := FindPolluter(runner.TestOutcome{Name: "victim"}, nil, nil, 1, 0.1, nil)
	if res.Note == "" || res.Probes != 0 {
		t.Errorf("got %+v", res)
	}
}
