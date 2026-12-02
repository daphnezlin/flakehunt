package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// fakeCluster stands in for the kubelet. A fake clientset stores pods but
// never runs them, so each test says what a pod's status is the nth time
// flakehunt checks on it, and what its logs say once it's done.
type fakeCluster struct {
	cs *fake.Clientset

	mu      sync.Mutex
	checks  map[string]int
	created []*corev1.Pod
	status  func(name string, check int) corev1.PodStatus
	logs    func(name string) string
}

func newFakeCluster(t *testing.T, status func(name string, check int) corev1.PodStatus, logs func(name string) string,
	cfg KubeConfig) (*KubeRunner, *fakeCluster) {
	t.Helper()
	fc := &fakeCluster{cs: fake.NewClientset(), checks: map[string]int{}, status: status, logs: logs}
	fc.cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		fc.mu.Lock()
		fc.created = append(fc.created, a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy())
		fc.mu.Unlock()
		return false, nil, nil // let the fake store it
	})
	fc.cs.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		g := a.(k8stesting.GetAction)
		obj, err := fc.cs.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), g.GetNamespace(), g.GetName())
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		fc.mu.Lock()
		n := fc.checks[pod.Name]
		fc.checks[pod.Name]++
		fc.mu.Unlock()
		pod.Status = fc.status(pod.Name, n)
		if pod.Status.Phase != corev1.PodPending {
			pod.Spec.NodeName = "node-a"
		}
		return true, pod, nil
	})
	if cfg.Image == "" {
		cfg.Image = "project:latest"
	}
	r, err := newKubeRunner(fc.cs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.poll = time.Millisecond
	r.logs = func(ctx context.Context, pod string) ([]byte, error) { return []byte(fc.logs(pod)), nil }
	return r, fc
}

func (fc *fakeCluster) pods(t *testing.T) []corev1.Pod {
	t.Helper()
	list, err := fc.cs.CoreV1().Pods("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func done() corev1.PodStatus { return corev1.PodStatus{Phase: corev1.PodSucceeded} }

func pending() corev1.PodStatus { return corev1.PodStatus{Phase: corev1.PodPending} }

// trialLogs is what podScript prints for a run with these junit contents.
func trialLogs(junit string) string {
	return junitStart + "\n" + junit + "\n" + junitEnd + "\n" + "1 failed, 1 passed in 0.12s\n"
}

const twoTests = `<testsuites><testsuite name="pytest">
  <testcase classname="tests.test_a" name="test_ok" file="tests/test_a.py"/>
  <testcase classname="tests.test_a" name="test_bad" file="tests/test_a.py"><failure message="assert 1 == 2">boom</failure></testcase>
</testsuite></testsuites>`

func TestKubeRunTrial(t *testing.T) {
	r, fc := newFakeCluster(t,
		func(name string, n int) corev1.PodStatus {
			if n < 3 {
				return pending() // waiting for a node, then running
			}
			return done()
		},
		func(string) string { return trialLogs(twoTests) },
		KubeConfig{Env: []string{"FOO=bar"}, Timeout: 5 * time.Minute, TestTimeout: time.Minute})

	res := r.Run(context.Background(), Trial{ID: 7, Seed: 42, CPUs: 0.5, Tests: []string{"tests/test_a.py::test_ok[x-1]"}})
	if res.Err != nil || res.TimedOut {
		t.Fatalf("err %v, timed out %v", res.Err, res.TimedOut)
	}
	if len(res.Tests) != 2 || !res.Tests[1].Failed || res.Tests[0].Failed {
		t.Errorf("tests: %+v", res.Tests)
	}
	if res.Node != "node-a" {
		t.Errorf("node %q", res.Node)
	}

	pod := fc.created[0]
	if want := fmt.Sprintf("flakehunt-%s-7-", r.run); !strings.HasPrefix(pod.Name, want) {
		t.Errorf("name %q, want %q...", pod.Name, want)
	}
	if pod.Labels[podRun] != r.run || pod.Labels[podTrial] != "7" || pod.Labels[podLabel] != "1" {
		t.Errorf("labels %v", pod.Labels)
	}
	c := pod.Spec.Containers[0]
	// requests = limits, so the scheduler reserves the cpu the limit allows
	if c.Resources.Limits.Cpu().String() != "500m" || c.Resources.Requests.Cpu().String() != "500m" {
		t.Errorf("resources %+v", c.Resources)
	}
	cmd := strings.Join(c.Command, " ")
	for _, want := range []string{"sh -c", "--randomly-seed=42", "--junitxml=" + podJUnit, "timeout=60",
		"tests/test_a.py::test_ok[x-1]"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command missing %q: %s", want, cmd)
		}
	}
	if len(c.Env) != 1 || c.Env[0].Name != "FOO" || c.Env[0].Value != "bar" {
		t.Errorf("env %v", c.Env)
	}
	if c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("pull policy %q", c.ImagePullPolicy)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever || *pod.Spec.ActiveDeadlineSeconds != 300 {
		t.Errorf("spec %+v", pod.Spec)
	}
	if left := fc.pods(t); len(left) != 0 {
		t.Errorf("%d pods left behind", len(left))
	}
}

func TestKubeNoLimitTrialAsksForCPU(t *testing.T) {
	r, fc := newFakeCluster(t, func(string, int) corev1.PodStatus { return done() },
		func(string) string { return trialLogs(twoTests) }, KubeConfig{CPURequest: "1"})
	if res := r.Run(context.Background(), Trial{ID: 1}); res.Err != nil {
		t.Fatal(res.Err)
	}
	res := fc.created[0].Spec.Containers[0].Resources
	if len(res.Limits) != 0 || !res.Requests.Cpu().Equal(resource.MustParse("1")) {
		t.Errorf("resources %+v", res)
	}
}

// what can go wrong on the cluster's side, and how each shows up
func TestKubePodProblems(t *testing.T) {
	failed := func(reason, msg string, containers ...corev1.ContainerStatus) corev1.PodStatus {
		return corev1.PodStatus{Phase: corev1.PodFailed, Reason: reason, Message: msg, ContainerStatuses: containers}
	}
	cases := []struct {
		name     string
		status   corev1.PodStatus
		logs     string
		timedOut bool
		err      string
	}{
		{name: "past its deadline", status: failed("DeadlineExceeded", "Pod was active on the node longer than the specified deadline",
			corev1.ContainerStatus{Name: testsContainer, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}}),
			timedOut: true},
		{name: "out of memory", status: failed("", "", corev1.ContainerStatus{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}}),
			err: "out of memory"},
		{name: "evicted", status: failed("Evicted", "The node was low on resource: ephemeral-storage."),
			err: "pod failed (Evicted: The node was low on resource"},
		{name: "image won't pull", status: corev1.PodStatus{Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{Name: testsContainer, State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}}}}},
			err: "pod can't start (ImagePullBackOff in tests)"},
		{name: "pytest crashed", status: done(),
			logs: junitStart + "\n" + junitEnd + "\nImportError: No module named 'pytest_randomly'\n",
			err:  "no results file (did pytest crash?): ImportError: No module named 'pytest_randomly'"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, fc := newFakeCluster(t, func(string, int) corev1.PodStatus { return c.status },
				func(string) string { return c.logs }, KubeConfig{})
			res := r.Run(context.Background(), Trial{ID: 1})
			if res.TimedOut != c.timedOut {
				t.Errorf("timed out %v", res.TimedOut)
			}
			if c.err == "" && res.Err != nil || c.err != "" && (res.Err == nil || !strings.Contains(res.Err.Error(), c.err)) {
				t.Errorf("err %v, want %q", res.Err, c.err)
			}
			if len(res.Tests) != 0 {
				t.Errorf("tests %v", res.Tests)
			}
			if left := fc.pods(t); len(left) != 0 {
				t.Errorf("%d pods left behind", len(left))
			}
		})
	}
}

// a cancelled run still deletes its pods
func TestKubeCancel(t *testing.T) {
	r, fc := newFakeCluster(t, func(string, int) corev1.PodStatus { return pending() },
		func(string) string { return "" }, KubeConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res := r.Run(ctx, Trial{ID: 1})
	if res.Err == nil {
		t.Error("no error")
	}
	if left := fc.pods(t); len(left) != 0 {
		t.Errorf("%d pods left behind", len(left))
	}
}

func TestKubeThreadOwners(t *testing.T) {
	junit := junitWith(threadMessage, threadTraceback)
	r, fc := newFakeCluster(t, func(string, int) corev1.PodStatus { return done() },
		func(name string) string {
			if strings.Contains(name, "-owners-") {
				return `{"tests/test_embed_kernel.py:208": "tests.test_embed_kernel::test_embed_kernel_func"}` + "\n"
			}
			return trialLogs(junit)
		}, KubeConfig{})
	for id := 1; id <= 2; id++ {
		res := r.Run(context.Background(), Trial{ID: id})
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		if got := res.Tests[0].ThreadOwner; got != "tests.test_embed_kernel::test_embed_kernel_func" {
			t.Errorf("trial %d owner %q", id, got)
		}
	}
	lookups := 0
	for _, p := range fc.created {
		if strings.Contains(p.Name, "-owners-") {
			lookups++
			if cmd := strings.Join(p.Spec.Containers[0].Command, " "); !strings.Contains(cmd, "tests/test_embed_kernel.py:208") {
				t.Errorf("lookup command %s", cmd)
			}
		}
	}
	if lookups != 1 {
		t.Errorf("%d owner lookups, want 1 (the second trial uses the cache)", lookups)
	}
}

func TestKubeCleanup(t *testing.T) {
	r, fc := newFakeCluster(t, nil, nil, KubeConfig{})
	pods := fc.cs.CoreV1().Pods("default")
	for _, p := range []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "mine", Labels: map[string]string{podLabel: "1", podRun: r.run}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other-run", Labels: map[string]string{podLabel: "1", podRun: "abc"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "not-ours"}},
	} {
		if _, err := pods.Create(context.Background(), &p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.Cleanup(context.Background()); err != nil || n != 1 {
		t.Fatalf("deleted %d, err %v", n, err)
	}
	var left []string
	for _, p := range fc.pods(t) {
		left = append(left, p.Name)
	}
	if strings.Join(left, ",") != "not-ours,other-run" {
		t.Errorf("left %v", left)
	}
}

func TestSplitLogs(t *testing.T) {
	junit, tail, ok := splitLogs([]byte("collecting...\n" + trialLogs("<testsuites/>")))
	if !ok || string(junit) != "<testsuites/>\n" || !strings.Contains(string(tail), "1 failed") {
		t.Errorf("%q %q %v", junit, tail, ok)
	}
	if _, _, ok := splitLogs([]byte("exec format error\n")); ok {
		t.Error("ok without markers")
	}
}

func zooService(proxy bool) *ServiceConfig {
	return &ServiceConfig{Image: "flaky-zoo", Cmd: []string{"python", "-m", "http.server", "8000"}, Port: 8000,
		Health: "python -c 'import urllib.request'", Env: []string{"ZOO_API_URL=http://{addr}"}, Proxy: proxy}
}

func envMap(c corev1.Container) map[string]string {
	m := map[string]string{}
	for _, e := range c.Env {
		m[e.Name] = e.Value
	}
	return m
}

func TestKubeService(t *testing.T) {
	cases := []struct {
		name      string
		proxy     bool
		latency   int
		addr      string
		toxiproxy bool
	}{
		// a run with no latency levels talks to the service directly, like the project's CI
		{name: "no proxy", addr: "http://localhost:8000"},
		// a run that adds latency puts toxiproxy in every trial, even ones with none added
		{name: "proxy, no latency", proxy: true, addr: "http://localhost:8666", toxiproxy: true},
		{name: "latency", proxy: true, latency: 150, addr: "http://localhost:8666", toxiproxy: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, fc := newFakeCluster(t, func(string, int) corev1.PodStatus { return done() },
				func(string) string { return trialLogs(twoTests) },
				KubeConfig{Service: zooService(c.proxy), ToxiproxyImage: "toxiproxy:2.13.0"})
			if res := r.Run(context.Background(), Trial{ID: 1, LatencyMS: c.latency, CPUs: 0.5}); res.Err != nil {
				t.Fatal(res.Err)
			}
			pod := fc.created[0]
			init := pod.Spec.InitContainers
			if len(init) == 0 || init[0].Name != "service" || init[0].Image != "flaky-zoo" ||
				strings.Join(init[0].Args, " ") != "python -m http.server 8000" {
				t.Fatalf("service sidecar %+v", init)
			}
			// native sidecars: init containers that keep running, and the
			// tests wait for their startup probes
			if *init[0].RestartPolicy != corev1.ContainerRestartPolicyAlways ||
				strings.Join(init[0].StartupProbe.Exec.Command, " ") != "sh -c python -c 'import urllib.request'" {
				t.Errorf("service sidecar %+v", init[0])
			}
			// only the tests are cpu limited
			if len(init[0].Resources.Limits) != 0 || pod.Spec.Containers[0].Resources.Limits.Cpu().String() != "500m" {
				t.Errorf("resources")
			}
			if got := len(init) == 2; got != c.toxiproxy {
				t.Fatalf("toxiproxy sidecar: %v", init)
			}
			env := envMap(pod.Spec.Containers[0])
			if env["ZOO_API_URL"] != c.addr {
				t.Errorf("ZOO_API_URL %q, want %q", env["ZOO_API_URL"], c.addr)
			}
			if c.toxiproxy {
				if init[1].Image != "toxiproxy:2.13.0" || init[1].StartupProbe.HTTPGet.Port.IntValue() != 8474 {
					t.Errorf("toxiproxy sidecar %+v", init[1])
				}
				if env["FLAKEHUNT_UPSTREAM"] != "localhost:8000" || env["FLAKEHUNT_LATENCY"] != fmt.Sprint(c.latency) ||
					env["FLAKEHUNT_JITTER"] != fmt.Sprint(c.latency/2) || env["FLAKEHUNT_PROXY_SETUP"] == "" {
					t.Errorf("proxy env %v", env)
				}
			} else if _, ok := env["FLAKEHUNT_UPSTREAM"]; ok {
				t.Errorf("proxy env without a proxy: %v", env)
			}
		})
	}
}

// problems with the service show up as the cluster's, never as a timeout
// or a test failure
func TestKubeServiceProblems(t *testing.T) {
	cases := []struct {
		name   string
		status corev1.PodStatus
		logs   string
		err    string
	}{
		{name: "never ready", err: "never became ready", status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "DeadlineExceeded",
			ContainerStatuses: []corev1.ContainerStatus{{Name: testsContainer, State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}}}}},
		{name: "keeps crashing", err: "service keeps crashing", status: corev1.PodStatus{Phase: corev1.PodPending,
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "service", State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 10s"}}}}}},
		{name: "proxy setup", err: "toxiproxy setup failed: <urlopen error [Errno 111] Connection refused>", status: done(),
			logs: setupFailedMark + " <urlopen error [Errno 111] Connection refused>\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _ := newFakeCluster(t, func(string, int) corev1.PodStatus { return c.status },
				func(string) string { return c.logs }, KubeConfig{Service: zooService(true)})
			res := r.Run(context.Background(), Trial{ID: 1})
			if res.TimedOut || res.Err == nil || !strings.Contains(res.Err.Error(), c.err) {
				t.Errorf("timed out %v, err %v, want %q", res.TimedOut, res.Err, c.err)
			}
		})
	}
}

// a test that's slow once it's running is still a timeout
func TestKubeTimeoutAfterStart(t *testing.T) {
	r, _ := newFakeCluster(t, func(string, int) corev1.PodStatus {
		return corev1.PodStatus{Phase: corev1.PodFailed, Reason: "DeadlineExceeded",
			ContainerStatuses: []corev1.ContainerStatus{{Name: testsContainer, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 137}}}}}
	}, func(string) string { return "" }, KubeConfig{Service: zooService(true)})
	if res := r.Run(context.Background(), Trial{ID: 1}); !res.TimedOut || res.Err != nil {
		t.Errorf("timed out %v, err %v", res.TimedOut, res.Err)
	}
}

func TestKubeServicePortClash(t *testing.T) {
	svc := zooService(true)
	svc.Port = 8474
	if _, err := newKubeRunner(fake.NewClientset(), KubeConfig{Service: svc}); err == nil {
		t.Error("no error")
	}
}

// runs proxySetup with python against a fake toxiproxy and checks it sends
// what the docker runner's toxiproxy client sends
func TestProxySetupScript(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	var mu sync.Mutex
	var reqs []string
	got := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, reqs...)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		var body map[string]any
		if err := json.Unmarshal(b, &body); err != nil {
			t.Errorf("%s: %v", req.URL.Path, err)
		}
		norm, _ := json.Marshal(body) // sorted keys
		mu.Lock()
		reqs = append(reqs, req.Method+" "+req.URL.Path+" "+string(norm))
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	run := func(latency int) error {
		cmd := exec.Command(py, "-c", proxySetup)
		cmd.Env = append(os.Environ(), "FLAKEHUNT_TOXIPROXY="+srv.URL, "FLAKEHUNT_UPSTREAM=localhost:8000",
			fmt.Sprintf("FLAKEHUNT_LATENCY=%d", latency), fmt.Sprintf("FLAKEHUNT_JITTER=%d", Jitter(latency)))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
		return nil
	}
	if err := run(150); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`POST /proxies {"enabled":true,"listen":"0.0.0.0:8666","name":"service","upstream":"localhost:8000"}`,
		`POST /proxies/service/toxics {"attributes":{"jitter":75,"latency":150},"name":"latency","stream":"downstream","toxicity":1,"type":"latency"}`,
	}
	if strings.Join(got(), "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got(), "\n"), strings.Join(want, "\n"))
	}

	// no latency: the proxy, but no toxic
	if err := run(0); err != nil {
		t.Fatal(err)
	}
	if n := len(got()); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}

	// toxiproxy not there: the error setupFailed looks for
	srv.Close()
	err = run(0)
	if err == nil || !strings.Contains(err.Error(), setupFailedMark) {
		t.Errorf("err %v", err)
	}
}

func TestPodTiming(t *testing.T) {
	base := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	at := func(s int) metav1.Time { return metav1.NewTime(base.Add(time.Duration(s) * time.Second)) }
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: at(0)}, Status: corev1.PodStatus{
		Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(3)}},
		ContainerStatuses: []corev1.ContainerStatus{
			{Name: "toxiproxy", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: at(4), FinishedAt: at(30)}}},
			{Name: testsContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: at(10), FinishedAt: at(12)}}},
		},
	}}
	got := podTiming(p)
	if got.Wait != 3*time.Second || got.Startup != 7*time.Second || got.Tests != 2*time.Second {
		t.Errorf("%+v", got)
	}
	// a pod that never got that far just has zeros
	if got := podTiming(&corev1.Pod{}); got != (Timing{}) {
		t.Errorf("%+v", got)
	}
}

// the results are read as soon as the tests are done, without waiting for
// the service sidecars to stop
func TestKubeDoneWhenTestsAre(t *testing.T) {
	r, fc := newFakeCluster(t, func(name string, n int) corev1.PodStatus {
		return corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
			{Name: testsContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}}
	}, func(string) string { return trialLogs(twoTests) }, KubeConfig{Service: zooService(true)})
	res := r.Run(context.Background(), Trial{ID: 1})
	if res.Err != nil || len(res.Tests) != 2 {
		t.Fatalf("err %v, tests %v", res.Err, res.Tests)
	}
	if g := fc.created[0].Spec.TerminationGracePeriodSeconds; g == nil || *g != 1 {
		t.Errorf("grace period %v", g)
	}
}

// a tests container killed at the deadline exits non-zero before the pod
// is marked failed. That has to wait for the pod, so it shows up as a timeout
func TestKubeKilledAtDeadline(t *testing.T) {
	killed := corev1.ContainerStatus{Name: testsContainer, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}}
	r, _ := newFakeCluster(t, func(name string, n int) corev1.PodStatus {
		if n < 2 {
			return corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{killed}}
		}
		return corev1.PodStatus{Phase: corev1.PodFailed, Reason: "DeadlineExceeded", ContainerStatuses: []corev1.ContainerStatus{killed}}
	}, func(string) string { return "" }, KubeConfig{})
	if res := r.Run(context.Background(), Trial{ID: 1}); !res.TimedOut || res.Err != nil {
		t.Errorf("timed out %v, err %v", res.TimedOut, res.Err)
	}
}
