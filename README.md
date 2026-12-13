# flakehunt

[![ci](https://github.com/daphnezlin/flakehunt/actions/workflows/ci.yml/badge.svg)](https://github.com/daphnezlin/flakehunt/actions/workflows/ci.yml)

Finds flaky tests and works out why they're flaky.

It runs a test suite many times in parallel Docker containers under different
conditions (CPU limits, network latency, test order), then reports which tests
are flaky, the likely cause, and the smallest command that reproduces each one.

Supports pytest for now.

## Highlights

- Fixes sent upstream for flaky tests it found: [webssh#423](https://github.com/huashengdun/webssh/pull/423),
  [ipykernel#1608](https://github.com/ipython/ipykernel/pull/1608), and
  [ipykernel#1611](https://github.com/ipython/ipykernel/pull/1611), a race in ipykernel's own
  heartbeat thread
- On [flaky-zoo](#flaky-zoo), tests flaky on purpose: 18/18 found, 0/15 stable tests wrongly
  flagged, 17/18 causes right
- On [webssh](#webssh), against the IDoFT dataset: 27/29 known flaky tests found, the polluting test
  named for all 27, 0/60 other tests flagged
- On [ipykernel](#ipykernel): 30 or so flaky tests traced back to one test, and down to 3 with the fix
- Faster on real suites: sharing work between tests cut webssh's test executions by 68%, shorter
  replays took an ipykernel run from 72 minutes to 42, and reading thread tracebacks cut polluter
  probes by a quarter
- Runs on Kubernetes: on a 4 node cluster, 12 workers finished an ipykernel run in 22 minutes
  against 36 with 5, with detection 2.2x faster

## Example

```
Likely causes:
  tests.test_order::test_no_users_initially
    order-dependent: fails when it runs after tests.test_order::test_create_users, which leaves state behind
    CPU trend p=0.059 (adjusted 0.234), latency trend p=0.137 (adjusted 0.410), failing seed rerun 5/5 failed (3% chance at its 48% failure rate), polluter search used 10 runs
  tests.test_race::test_report_is_ready
    timing: fails more with less cpu, likely a race or a timeout that's too tight
    CPU trend p=<0.001 (adjusted <0.001), latency trend p=0.320 (adjusted 0.664), failing seed rerun 2/5 failed
  tests.test_network::test_fetch_status
    network: fails more when the service responds slowly, likely a network timeout that's too tight
    CPU trend p=0.541 (adjusted 0.699), latency trend p=<0.001 (adjusted <0.001), failing seed rerun 0/5 failed
  tests.test_deadlock::test_transfer_between_accounts
    hang: never finished in 17 of its 17 failures (hit the per-test timeout), likely a deadlock or waiting on something that doesn't come
    CPU trend p=0.952 (adjusted 1.000), latency trend p=0.424 (adjusted 0.699), failing seed rerun 1/5 failed, hit the per-test timeout in 17 of 17 failures

Reproduce:
  tests.test_order::test_no_users_initially
    docker run --rm -e FLAKY_ZOO_RACE_WAIT=0.045 flaky-zoo pytest -q -p no:cacheprovider --randomly-seed=388634590 \
      -o timeout=2 -o timeout_method=signal \
      --randomly-dont-reorganize tests/test_order.py::test_create_users tests/test_order.py::test_no_users_initially

tests marked stable passed all 60 runs, so one failing more than 4.9% of the time had a 95%
chance of being caught. Rarer flakiness can still hide (--catch-rate to look harder).
```

Each run also writes a markdown report with a section per flaky test that can be
pasted into a GitHub issue.

## Results

### flaky-zoo

On [`flaky-zoo`](flaky-zoo), a set of tests that are flaky on purpose for known reasons: a timing
race, a network timeout, an order dependency, a random data edge case, a deadlock that hangs, and
a timestamp check that breaks when a second ticks over mid-test. 3 runs each of the default
adaptive design and a fixed design (135 full-suite trials, no focus trials) on a MacBook Air:

| | Adaptive, default | Fixed, 135 trials |
|---|---|---|
| Flaky tests found | 18/18 | 18/18 |
| Stable tests wrongly flagged | 0/15 | 0/15 |
| Causes correct | 17/18 | 16/18 |
| Polluting test named correctly | 3/3 | 3/3 |
| Test executions per run | 1,173 to 1,607 | 1,857 to 1,901 |
| Wall time per run | 3m27s to 7m48s | 3m8s to 3m30s |

Every miss is the timestamp test. Its failure rate only goes from about 10% to 20% at half a CPU.
Adaptive got it in 2 of 3 runs and fixed in 1 of 3. In the adaptive miss it came out flat (15% vs
16%, roughly a 4% chance given measured timings). In the fixed misses the trend was there but too
weak to survive the correction (in one, p = 0.018, adjusted 0.074). Both called it
nondeterministic, which is the honest answer for that data.

Adaptive ran about a quarter fewer test executions and got one more cause right, since its extra
trials go to the tests that need them instead of rerunning the whole suite. It's slower in wall
time, because focus batches run one after another with a check in between, and on the zoo every
test takes milliseconds so container startup dominates. The run that needed all 10 focus batches
took 7m48s. On a real suite with hundreds of tests, a focused trial runs 1 or 2 tests instead of
all of them, so the savings should be much bigger. That still needs a real suite with timing
flakiness to check: webssh's flaky tests are all order-dependent, so it needed no focus trials.

The fixed runs also turned up a bug: in one, the deadlock test was labelled order-dependent even
though every failure was a timeout (see [Design notes](#design-notes)). The numbers above are after
the fix, re-scored from the saved runs.

### webssh

[webssh](https://github.com/huashengdun/webssh) at the commit where
[IDoFT](https://github.com/TestingResearchIllinois/idoft) found its flaky tests (setup in
[`benchmarks/webssh`](benchmarks/webssh)). IDoFT lists 29 flaky tests for it: 9 order-dependent
and 20 not order-dependent (NOD). One run with the defaults:

| | |
|---|---|
| IDoFT's flaky tests found | 27/29 |
| Labelled order-dependent, with the polluting test named | 27/27 |
| Other tests flagged flaky | 0/60 |
| Causes matching IDoFT | 9/29 |

All 27 fail together. `TestAppWithTooManyConnections` sets the global `maxconn` option to 1 and
`TestAppBasic` never sets it back. It also leaves a connection open, so when it runs first,
every Basic test that opens a connection gets "Too many live connections". The bug was still in
webssh's latest code, so I sent a one-line fix upstream:
[huashengdun/webssh#423](https://github.com/huashengdun/webssh/pull/423).

The low cause score is mostly IDoFT's labels. It calls 18 of the 27 NOD, but they don't look it:
the repro command fails every time, each test passes on its own, and none of them failed in any
other trial, including at half a CPU. So flakehunt found no sign of flakiness besides test order.
The 2 tests it missed passed all 60 trials, so if they're flaky, it's rarer than about 5%.

The first version of the run cost far more than it needed to, because it handled each of the 27
victims separately. Sharing that work (see [Design notes](#design-notes)) gave the same results
for a third of the cost:

| | Before | After |
|---|---|---|
| Replays | 135 | 5 |
| Polluter search runs | 224 | 64 |
| Test executions | 18,682 | 6,031 |
| Wall time | 8m48s | 4m15s |

### ipykernel

[ipykernel](https://github.com/ipython/ipykernel), the kernel behind Jupyter, at a recent commit
(setup in [`benchmarks/ipykernel`](benchmarks/ipykernel)). It isn't in IDoFT, so this was a search
for new flaky tests, checked by hand. One suite run takes about 100s, so a flakehunt run takes
about 40 minutes.

Three runs agreed on the main problem. `test_embed_kernel_func` failed in 52 to 60% of shuffled
runs, and when it did, 15 to 18 other tests failed after it:

- It needs a current asyncio event loop and doesn't create one, so on its own it always fails. It
  only passes when an earlier test happened to leave a loop set. `test_start_app` has the same
  problem. flakehunt labels these "fails on its own with any seed".
- When it fails, it leaves the kernel's shell singleton behind, and every later test that creates
  an in-process shell fails with `MultipleInstanceError`. flakehunt named it as the polluter for
  each of those tests.
- Fixing those showed a second polluter underneath: `test_install_kernelspec` leaves its own app
  singleton behind, which breaks `test_embed_kernel_func`. flakehunt couldn't report that one,
  since a test that fails on its own never gets a polluter search (see
  [Limitations](#limitations)).

The same cascade had already hit Debian's packagers in
[ipython/ipykernel#1302](https://github.com/ipython/ipykernel/issues/1302). I sent a fix, tests
only: [ipython/ipykernel#1608](https://github.com/ipython/ipykernel/pull/1608). Same commit, before
and after:

| | Before (3 runs) | After (1 run) |
|---|---|---|
| Tests flagged flaky | 30 to 31 | 3 |
| `test_embed_kernel_func` failure rate | 52 to 60% | 0/60 |
| Tests failing after it | 15 to 18 | 0 |
| Wall time | 53m to 1h14m | 32m |

The 3 left each failed once and aren't related to the fix.

Later runs on the same commit turned up two more things:

- When `test_embed_kernel_func` fails, the thread it starts to stop the kernel (`trigger_stop`)
  is never joined, so it raises about a second later in whatever test is running then. 15
  different tests failed that way across one run. flakehunt now reads the thread's traceback and
  names `test_embed_kernel_func` for all of them (see [Design notes](#design-notes)). #1608 joins
  the thread, which fixes those too.
- A few `test_curve` tests failed on teardown with `zmq.error.ContextTerminated` from ipykernel's
  heartbeat thread. That one is a race in ipykernel itself, not the tests: if the kernel closes
  while the heartbeat thread is still binding its socket, the thread crashes. flakehunt pointed at
  `ipykernel/heartbeat.py`, and I sent a fix with two regression tests:
  [ipython/ipykernel#1611](https://github.com/ipython/ipykernel/pull/1611).

## Install

Download the archive for your OS from [Releases](https://github.com/daphnezlin/flakehunt/releases),
unzip it, and run `./flakehunt`. Builds are there for macOS, Linux and Windows on amd64 and arm64.
The macOS builds aren't signed, so macOS blocks them the first time. Clear that with
`xattr -d com.apple.quarantine flakehunt`.

Or build it yourself with Go 1.26+:

```
go build -o flakehunt .
```

Either way it needs Docker running.

## Usage

```
./flakehunt run --image <image with your project and its tests>
```

| Command | What it does |
|---|---|
| `run` | Runs the suite, analyzes it, saves the run and writes a markdown report |
| `runs` | Lists saved runs |
| `report <id>` | Shows a saved run again (`--markdown` to write the report file) |
| `score <id>...` | Compares runs against known causes in a json file (`--min-found` and `--max-false-positives` make it fail below a bar, for CI) |
| `cleanup` | Deletes trial pods a killed run left on a Kubernetes cluster |

Useful `run` flags:

| Flag | Default | |
|---|---|---|
| `--runs` | 60 | full-suite trials. 60 catches a test that fails 5% of the time with 95% probability |
| `--catch-rate` | | set `--runs` for you, e.g. `0.01` to catch 1% flaky tests (299 trials) |
| `--cpu-levels` | `0,1,0.5` | CPU limits, 0 = no limit |
| `--latency-levels` | `0,50,150` | network latency in ms (needs a service) |
| `--focus-batch` | 36 | trials per focus batch, 0 turns focusing off |
| `--focus-batches` | 10 | most focus batches before giving up on a test |
| `--replays` | 5 | most reruns of each failing seed per round. Seeds whose tests rarely fail need fewer, and tests that fail often anyway get up to 3 rounds |
| `--test-timeout` | 1m | per-test timeout, a test that hits it counts as a hang. It replaces the project's own pytest-timeout setting, and repro commands pass it too |
| `--workers` | half your cores | trials at once |

At the end of a run it prints what the run cost: trials per stage, test executions, and how long
each stage took with its share of the total, e.g.
`time per stage: detect 30m0s (75%), replays 2m0s (5%), focus 8m0s (20%)`. That shows where
speeding things up would pay off. Detection is one big batch of independent trials, so it gains
the most from more workers or machines. Each polluter search is a chain of probes, but searches
for different tests run at the same time, up to `--workers` of them.

If the tests talk to a service (an api, a database), flakehunt can add network
latency in front of it:

```
./flakehunt run --image my-tests \
  --service-image postgres:16 --service-port 5432 \
  --service-health "pg_isready" \
  --service-env 'DATABASE_URL=postgres://postgres@{addr}/test'
```

`{addr}` becomes the address the tests should connect to, and `{host}` and `{port}` its two
parts, for tests that read them separately.

### On Kubernetes

`--runner k8s` runs each trial as a pod on a cluster instead of a container on your machine,
so a run can use more machines than one. It picks the cluster the same way `kubectl` does
(`--kubeconfig`, `--kube-context`, `--namespace` to change that). The image has to be somewhere
the cluster can pull it from, or loaded into it. On a local [kind](https://kind.sigs.k8s.io)
cluster:

```
kind create cluster --name flakehunt
docker save --platform linux/arm64 flaky-zoo ghcr.io/shopify/toxiproxy:2.13.0 -o images.tar
kind load image-archive images.tar --name flakehunt
./flaky-zoo/run.sh --runner k8s --workers 5
```

(`docker save --platform` and `kind load image-archive` instead of `kind load docker-image`,
which fails on Docker Desktop's newer image store. Use `linux/amd64` on an Intel machine.)

On a real cluster, push the image somewhere the nodes can pull it from, built for their CPU:

```
docker buildx build --platform linux/amd64 -t ghcr.io/<you>/flakehunt-ipykernel --push benchmarks/ipykernel
IMAGE=ghcr.io/<you>/flakehunt-ipykernel ./benchmarks/ipykernel/run.sh --runner k8s --workers 12
```

Everything else works the same, the service and network latency included. The run's summary
adds where an average trial's time went, e.g.
`average trial: 4.8s total, 0s waiting for a node, 2.8s starting up, 1.2s running tests`.
A pod costs a few seconds more than a container to start, so Kubernetes pays off for suites
whose trials take a while, not for ones that finish in a second.

## How it works

1. **Detect.** Full-suite trials, each in a fresh container with a pytest-randomly seed, which
   controls test order and random data. Trials get a CPU limit and a network latency, with every
   combination getting the same number of trials. A test that both passed and failed on the same
   code is flaky. Failure rates come with Wilson confidence intervals.
2. **Isolate.** Each trial is pinned to its own CPU cores. With a service, each trial gets its own
   private Docker network and its own copy of the service, with a
   [Toxiproxy](https://github.com/Shopify/toxiproxy) in front of it whenever the run adds latency,
   including the trials with none added, so the delay is the only thing that changes.
3. **Explain.** For each flaky test:
   - a one-sided permutation trend test checks if it fails more with less CPU or more latency,
     with Benjamini-Hochberg correction across every check
   - tests that hit `--test-timeout` in at least half their failures are labelled hangs, even if
     their seed seems to explain them too
   - tests whose every failure was an exception in a background thread (pytest's
     `PytestUnhandledThreadExceptionWarning`) are labelled from the thread's traceback, which says
     where the thread's code is. flakehunt looks that line up in the project's source to find the
     test that started the thread. If it's the test's own thread, it's a race inside the test. If
     it's another test's, that test left it running, so it's order-dependent and names that test,
     with no polluter search needed. When the traceback doesn't say, they're labelled thread
     exceptions, unless the seed reproduces them. Exceptions from somewhere else outside the test,
     like a `__del__` method (`PytestUnraisableExceptionWarning`), are labelled unraisable
     exceptions the same way
   - every failure's error message and full traceback are saved, and the report groups a test's
     failures by error, with one traceback for each. Messages that only differ in numbers, like
     thread names, addresses or timeouts, count as the same error
   - its failing seed is rerun with no limits. Failing every time means the seed alone causes it,
     but only if that streak is unlikely given how often the test fails anyway. If it isn't yet,
     the seed gets more reruns. Tests that first failed in the same trial share these reruns, and
     each rerun stops one test after the last test it checks
   - for those, it's run alone. Failing alone with its own seed but passing with another means
     random data. Failing alone with any seed means it only passes when an earlier test sets
     something up for it, so it's still order-dependent. Passing alone means another test
     breaks it. Polluters already found for other tests are tried first, then a binary search over
     the tests that ran before it finds which one. If rerunning the exact failing order passes, the
     seed wasn't the cause after all
4. **Focus.** Flaky tests whose cause is still unclear get extra trials running only those tests,
   in batches, at the mildest and harshest CPU limit. Latency is only varied for tests with some
   sign of a network effect. Each batch is followed by another check. Tests drop out as soon as
   their cause is clear, or after 2 batches if they show no sign of a CPU or network effect, or
   fail too rarely to ever show one in the batches left.
5. **Store.** Every trial is saved to SQLite, so any run can be re-reported or scored later.

## Kubernetes

The cluster is only a pool of machines. Everything that decides what to run and what the results
mean stays in flakehunt, which drives pods through the Kubernetes API the same way it drives
Docker containers, behind the same `Runner` interface.

- **One pod per trial.** The CPU limit becomes the pod's limit, with the request set to the same
  amount, so the scheduler only places it where that CPU is free. Both are the same kind of
  CFS quota Docker uses.
- **The service and toxiproxy are sidecars in the trial's pod.** Kubernetes starts them first
  and only starts the tests once their startup probes pass, and they share the pod's localhost,
  so there's no network to set up. Toxiproxy gets configured from inside the pod right before
  pytest, since flakehunt can't reach a pod's ports from outside.
- **Results come back in the pod's logs.** The pod runs pytest, prints the junit file between two
  marker lines, and exits 0 either way. So a failed pod always means the cluster's problem
  (evicted, out of memory, an image that won't pull), never a failing test, and the two can't
  get mixed up.
- **Infrastructure failures get retried** with the same seed (`--retries`, default 2), except
  ones a retry can't fix, like a missing image. A run whose first trials all fail to start stops
  with the error, instead of finishing with "no flaky tests found".
- **Waiting for a node isn't a timeout.** With more workers than the cluster has room for, pods
  queue up. The trial timeout is the pod's `activeDeadlineSeconds`, which only counts once it
  starts. A pod that hits it before its tests even started was stuck on its service, and is
  reported as that, not as a hang.
- **CPU levels are compared within each node.** Nodes can differ, and if the 0.5 CPU trials
  happened to land on a slower one more often, a test that's slow there would look CPU
  sensitive. Each trial saves its node, and the trend test only compares trials on the same one.

### The 30 second pods

The zoo on a local kind cluster first took 66 minutes, against 3 to 8 with Docker, with the same
results. Splitting each trial's time showed where it went (10 trials each, same settings):

| | Before | After |
|---|---|---|
| Average trial | 37.7s | 5.5s |
| Waiting for a node | 0s | 0s |
| Starting up | 2.5s | 3.8s |
| Running tests | 1.9s | 0.7s |

About 33 of the 37.7 seconds came after the tests were done. When the test container exits,
Kubernetes stops the sidecars before the pod counts as finished, and `python -m http.server` (the
zoo's service), running as the main process in its container, ignores SIGTERM. So every pod
waited out the default 30 second grace period before the service was killed. Now a trial is
done as soon as its test container exits 0, and pods get a 1 second grace period, since nothing
in them needs a clean shutdown. A whole zoo run then took 3m21s, though part of that drop is luck:
the slow run used all 10 focus batches and this one needed 2. Accuracy didn't change: both found
6/6, flagged 0/5 stable tests and got 5/6 causes, the same as Docker.

### On a real cluster

ipykernel on Oracle Cloud's managed Kubernetes (OKE): 4 nodes with 2 AMD cores (4 vCPUs) each,
and 1 CPU per trial pod, so 12 trials fit at once. The image was pulled onto every node before
either run, so neither paid for the download. Same cluster, 5 workers and then 12:

| | 5 workers | 12 workers |
|---|---|---|
| Wall time | 36m0s | 22m16s |
| Trials | 137 | 239 |
| Detect (60 full suites) | 23m40s | 10m37s |
| Replays | 8m28s (33) | 5m8s (44) |
| Polluter search | 3m51s (44 probes) | 5m53s (63 probes) |
| Focus | none needed | 38s (72 trials) |
| Overhead per trial | 0.8s | 1s |

Detection scales almost linearly, 2.2x faster with 2.4x the workers. It's 60 independent trials,
and the only loss is the last round waiting on its slowest trial. The later stages can't scale
like that, on purpose. Replays go in rounds, and each round decides whether another is needed. A
polluter search is a chain of probes where each one depends on the last, so the longest chain sets
the time no matter how many workers there are. In the 12 worker run that chain was 16 probes,
against 10 in the 5 worker run, which is why the search got slower.

The runs also didn't do the same amount of work. Each one uses its own seeds, and the 12 worker
run happened to find more to check: 11 more replays, 19 more probes, and 72 focus trials the
other didn't need. So it did 74% more trials in 38% less time, about 10.7 trials a minute against
3.8. Nothing ever waited for a node, and the results matched Docker's: both traced almost every
failure back to `test_embed_kernel_func` and named it as the source of the leaked thread.

## Layout

```
main.go             commands and flags
internal/campaign   one run end to end: detect, replays, polluter search, focus
internal/runner     running trials: docker, service + toxiproxy, pytest, junit parsing
internal/analysis   counting results, statistics, causes, polluter search, scoring
internal/store      sqlite storage and migrations
internal/report     terminal and markdown reports
flaky-zoo/          tests with known causes, used as a benchmark
benchmarks/         open source suites from IDoFT, with Dockerfiles and expected causes
```

## Design notes

- **SQLite with a pure Go driver.** It's a single process CLI, so an embedded db fits, and
  the pure Go driver keeps it a single binary with no C toolchain.
- **CPU pinning.** Without it, parallel trials slowed each other down and a race test failed
  100% of the time with 5 workers but 0% with 1. Pinning makes the CPU limit the only variable.
- **Balanced conditions.** Every CPU and latency combination gets the same number of trials, so
  the two are independent and each can be tested on its own.
- **Permutation test instead of chi-square.** Counts per level are small (10 to 50 trials), which
  is where the textbook approximations get unreliable.
- **Early stopping without extra false positives.** Checking after every focus batch and stopping
  when something looks significant gives chance more tries. The first version split the threshold
  evenly across checks (Bonferroni) and missed a real CPU effect. It now uses a Haybittle-Peto
  boundary: early checks need p < 0.001 to stop, and the final check uses 0.047, which keeps the
  overall false positive rate at 5%.
- **Stratified trend test.** A test can fail at a different base rate when it runs alone in a focus
  trial than in the full suite. Mixing the two blurred the CPU comparison, so failures are only
  shuffled within each kind of trial.
- **Seed evidence beats a chance trend.** Conditions are assigned at random, independently of seeds.
  So if a test's failing seed fails every rerun with no limits, any CPU or latency trend for it can
  only be chance. Those tests are labelled from the polluter search, with the trend as a note.
- **A hang beats seed evidence.** Timing out on most failures is seen directly, while "the seed
  causes it" is inferred from a few reruns. In a zoo run, the deadlock test's failing seed failed 5
  reruns in a row by chance (about 0.5% at its 35% failure rate), so it was labelled order-dependent
  despite timing out on all 47 of its failures. Hangs are now labelled hangs, with what the seed and
  polluter search found in the detail, so a hang caused by another test still names that test.
- **Replays are judged against the test's own failure rate.** A test that fails 90% of the time
  fails 5 reruns in a row 59% of the time, seed or no seed. So a failing-every-time streak only
  counts when its chance is under 5% (failure rate to the power of reruns), and tests that fail
  often get more reruns until it's clear either way. This came from a zoo run where a slow
  timing test was blamed on test order.
- **CPU levels are scored by slowdown.** The trend test weights each CPU limit by how much it slows
  a test down: 2 for 0.5, 1 for no limit or 1 CPU. Python test code holds the GIL, so extra
  cores don't speed it up. Scoring the levels as even steps instead let noise between no limit
  and 1 hide a real effect at 0.5.
- **Focus trials at the extremes.** For a trend, the difference between the mildest and harshest
  condition is what carries the evidence, so focus trials skip the middle levels. On a test going
  from 19% to 33% failures at 0.5 CPU, this plus slowdown scoring and more batches took the chance
  of labelling it timing from about 30% to about 80% in simulation. Tests with no sign of any
  effect are dropped early, which can only make false timing or network labels rarer.
- **Work is shared between victims.** One test that leaves state behind often breaks a whole
  class. On webssh, 27 tests failed together, and checking each one separately reran the same seed
  135 times and found the same polluter 27 times. Replays now go per failing seed instead of per
  test, and the polluter search tries polluters it already found before doing a binary search.
  That cut the run's test executions by 68% with the same results.
- **Polluter searches run side by side.** Each search has to wait on its own last probe, so one
  search only ever uses one worker, and on ipykernel the search stage took 13.5 of 46 minutes
  while the other 4 workers sat idle. Searches for different tests don't depend on each other,
  so they now run in waves of up to `--workers`. Two things keep the shortcut above: every wave
  starts with the polluters earlier waves found, and tests that failed in the same trial go in
  different waves, since one test probably broke all of them. In run 38, 8 tests failed in the
  same trial after `test_embed_kernel_func`; searched together they'd each need a full search,
  but one at a time the first finds it and the rest take 2 probes each. Waves don't depend on
  which search finishes first, so the same probe results always give the same answers.
- **Replays only as many and as long as they need to be.** On ipykernel, replays were the slowest
  stage (34 of 72 minutes): each one reran the whole suite, and every failing seed got 5. Now a
  seed gets just enough that a test it doesn't cause would pass at least one 99.9% of the time:
  3 for a test that fails 5% of the time anyway, still 5 for one that fails 25% or more. And each
  replay stops one test after the last test it checks, since later tests can't affect it. The
  one right after is kept because pytest decides which fixtures to tear down based on the next
  test. The rest are deselected instead of left off the command line, so pytest still imports
  every test file and pytest-randomly shuffles them into the same order (checked on pytest 7
  and 8). On the same ipykernel commit, replays went from 85 to 28 and from 34 minutes to 7, and
  the whole run from 72 minutes to 42. The results held up: same polluter, and every test that
  failed more than 5% of the time in either run was flagged in both.
- **Failing alone isn't always random data.** On ipykernel, `test_embed_kernel_func` failed on its
  own with its seed, so flakehunt called it random data. It actually fails on its own with any
  seed: it needs an asyncio event loop that some earlier test happens to create. Now a test that
  fails alone is also run alone with other seeds, as many as it takes to be convincing at its
  failure rate (the same rule as replays), and only counts as random data if one of them passes.
- **Thread exceptions get their own label.** In ipykernel, `test_embed_kernel_func` starts a
  thread that stops the kernel a second later. When the test failed early, the thread outlived it
  and raised during whatever test was running by then, and pytest blamed that test. So a different
  test failed each time, the seed couldn't reproduce it, and flakehunt called them nondeterministic.
  The error message says exactly what happened, so it's used as evidence the same way a timeout is
  for hangs. Run 38 showed the other half of this: `test_embed_kernel_reentrant` failed 12 times,
  every one from that same thread, and its seed reproduced it, so it was labelled order-dependent
  with "fails only when several earlier tests run together". True, but it sent you looking for the
  wrong thing. When every failure is a thread exception, the detail now says an earlier test
  started a thread that died during this one.
- **Read the thread's traceback instead of guessing.** Run 40 on ipykernel showed the thread
  name isn't enough: `test_embed_kernel_func` and `test_start_app` both start a thread running a
  function called `trigger_stop`. flakehunt saw `Thread-66 (trigger_stop)` on `test_start_app`,
  and since it failed on its own, said it "only passes when an earlier test has set something up",
  without knowing whose thread it was. flakehunt only kept the first line of each error, but the
  junit file already had the whole traceback, including the line in the project where the thread's
  code is. Now it keeps that, and looks the line up with Python's `ast` module in the image (so it
  always matches the code that ran) to find which test it's in. It turned out to be
  `test_embed_kernel_func`'s thread, not `test_start_app`'s own. Every victim of that thread now
  gets the same label (`test_embed_kernel_reentrant` and `test_embed_kernel_namespace` used to get
  different ones from the same evidence), and their polluter searches are skipped, since they were
  only guessing at what the traceback says directly. A thread running the project's own code, like
  ipykernel's heartbeat, has no test to name, so the label says where its code is instead.
  Getting this to work on real output took two more fixes the unit tests didn't catch. ipykernel's
  tests turn on pytest's colours, and since the escape character isn't allowed in xml, pytest's
  junit writer turns each one into the text `#x1B`, which broke the matching and made up over a third of
  every traceback. And pytest sometimes prints a frame as just `tests/test_embed_kernel.py:207: `
  with nothing after it. Same ipykernel commit, before and after:

  | | Run 41 | Run 44 |
  |---|---|---|
  | Flaky tests | 31 | 35 |
  | Thread victims with the test that started the thread named | 0 | 15 |
  | Polluter probes | 98 | 72 |
  | Polluter search time | 9m21s | 5m44s |
  | Wall time | 39m29s | 36m39s |

- **Skips count as passes.** ipykernel's `test_pylab` skips itself when matplotlib isn't
  installed, but its fixture runs first. In runs where `test_embed_kernel_func` broke the
  in-process kernel, the fixture failed before the test got to its skip. flakehunt used to drop
  skips, so the report said `test_pylab` failed 9 of 9 runs, when it really failed 9 of 60 and
  skipped the rest. A skip now counts as a run that didn't fail, the same as in CI, so tests like
  this get replays and a polluter search. Tests that skip every run are still left out.
- **Don't focus on tests that can't show a trend.** The strongest trend a test with k failures can
  show is all of them at the harshest CPU limit, which the permutation test scores at about
  (1/3)^k. On ipykernel, 5 tests that failed once in 60 runs used 8 of the 10 focus batches
  without failing again. A test is now dropped after 2 batches if the failures it would likely
  have by the end of the budget couldn't get under the final alpha even in that best case.
- **Honest "stable".** Passing every one of n runs only rules out failure rates above roughly 3/n,
  so every report says what rate the run could have caught.
- **Toxiproxy per trial, and in every trial or none.** A shared proxy would let one trial's latency
  affect another's. Trials with no added latency used to skip it and connect to the service
  directly, one container fewer, but that made the proxy a second difference between levels. On
  kombu, `test_sync_consumer_receives_after_brpop_health_retry` finds its own connection in
  Redis's client list by address. Behind the proxy Redis sees Toxiproxy's address instead, so the
  test failed in all 40 trials with latency and none without, and flakehunt called it a network
  problem. Now a run with any latency puts the proxy in every trial, and a run without latency
  skips it everywhere, so it still matches how the project's CI connects.
- **Migrations.** Old db files upgrade on open (`PRAGMA user_version`) instead of breaking.

## Limitations

- pytest only.
- Catching rare flakiness takes a lot of full-suite trials: 59 for a test that fails 5% of the time,
  299 for 1% (at 95% probability).
- Network faults need the tests to read the service address from config (like `DATABASE_URL`, or
  a host and port like kombu's `REDIS_HOST` and `REDIS_6379_TCP`).
- On laptops with mixed fast and slow cores and no fan, parallel trials still affect each other's
  speed even when pinned, so CPU results compare levels within a run rather than exact timings.
- The polluter search assumes one test is enough to break the victim. If it takes several together,
  it says so instead of guessing.
- A test with two separate problems, like an order dependency and a timing race, is reported as
  order-dependent, with the timing trend treated as chance. The report lists its different errors,
  so the second problem usually shows up there, but the cause is still one label.
- Error messages and tracebacks are only saved from the versions that added them, so older runs
  show fewer details.
- Finding which test started a thread only works when the thread's code is in a test function.
  For a thread running the project's own code it can only say where that code is, and a thread
  started from a fixture gets the plain thread exception label.
- A test that fails on its own with any seed is labelled as needing setup from an earlier test, but
  there's no search for which test sets it up, or for something else that also breaks it.
- Tests with no sign of a CPU or network effect after 2 focus batches stop being focused. That saves
  a lot on tests that are flaky for some other reason, but on unlucky data it occasionally gives up
  on a small real effect, which then gets reported as nondeterministic.
- Tests that fail when run twice in the same process (NIO in the IDoFT dataset) aren't detected,
  since each trial runs each test once.

## Trying it on the benchmarks

flaky-zoo:

```
cd flaky-zoo && docker build -t flaky-zoo . && cd ..
./flaky-zoo/run.sh
./flakehunt score <run id>
```

webssh:

```
docker build -t flakehunt-webssh benchmarks/webssh
./benchmarks/webssh/run.sh
./flakehunt score --expected benchmarks/webssh/expected.json <run id>
```

ipykernel (about 40 minutes per run):

```
docker build -t flakehunt-ipykernel benchmarks/ipykernel
./benchmarks/ipykernel/run.sh
```

To check a fix, build a fork's commit instead and run that image:

```
docker build --build-arg IPYKERNEL=https://github.com/<you>/ipykernel/archive/<commit>.tar.gz \
  -t flakehunt-ipykernel-fixed benchmarks/ipykernel
IMAGE=flakehunt-ipykernel-fixed ./benchmarks/ipykernel/run.sh
```

kombu's Redis integration tests, with a real Redis per trial (about an hour and a half per run,
since every Redis command waits on the added latency):

```
docker build -t flakehunt-kombu benchmarks/kombu
./benchmarks/kombu/run.sh
```

[`benchmarks/idoft_expected.py`](benchmarks/idoft_expected.py) makes an `expected.json` for any
project from IDoFT's `py-data.csv`.

## Tests

```
go test -race ./...
```

CI runs gofmt, `go vet`, the tests with the race detector, and a build on every push to main
and every pull request. The unit tests don't need Docker, so they run on a plain Linux runner.
A second job starts a kind cluster on the runner, runs the zoo with `--runner k8s`, and fails if
it finds fewer than 5 of the 6 flaky tests or flags a stable one.

Pushing a version tag (like `v0.1.0`) runs the tests again and then
[GoReleaser](https://goreleaser.com), which cross-compiles flakehunt for each OS and publishes the
archives, checksums and a changelog as a GitHub release. The SQLite driver is pure Go, so none of
the builds need a C compiler.

## Status

Done: detection, cause analysis, hang detection, polluter search, network faults, adaptive
sampling, error messages and tracebacks, finding which test started a leaked thread, markdown
reports, scoring, CI, releases, webssh scored against IDoFT, and new flaky tests found and fixed in
ipykernel.

Kubernetes: `--runner k8s` works and matches Docker's accuracy on the zoo, and CI runs the zoo on
a kind cluster on every push. On a 4 node cluster, 12 workers ran ipykernel 38% faster than 5,
with detection 2.2x faster (see [On a real cluster](#on-a-real-cluster)).

Upstream:
- [huashengdun/webssh#423](https://github.com/huashengdun/webssh/pull/423) fixes the
  order-dependent tests flakehunt found in webssh.
- [ipython/ipykernel#1608](https://github.com/ipython/ipykernel/pull/1608) fixes the event loop
  dependency and singleton leaks flakehunt found in ipykernel.
- [ipython/ipykernel#1611](https://github.com/ipython/ipykernel/pull/1611) fixes the heartbeat
  thread crashing when the kernel closes while it's starting.