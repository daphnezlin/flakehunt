package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// KubeRunner runs each trial in its own pod on a Kubernetes cluster, so a
// run can use more machines than one laptop has. The cluster is just a pool
// of machines: everything that decides what to run and what the results
// mean stays in flakehunt, same as with docker.
//
// A trial's pod runs pytest, then prints the junit file to its logs between
// two marker lines, and exits 0 either way. So a pod that comes back Failed
// is always the cluster's problem (evicted, out of memory, past its
// deadline), never a test failing, and the two can't get mixed up.
type KubeRunner struct {
	cs          kubernetes.Interface
	ns          string
	image       string
	env         []corev1.EnvVar
	timeout     time.Duration // pytest's time in the pod, not time waiting for a node
	testTimeout time.Duration
	cpuRequest  resource.Quantity // for trials with no cpu limit
	run         string            // labels every pod this flakehunt started, for cleanup
	poll        time.Duration

	service   *ServiceConfig // nil = no service, see servicePod
	toxiproxy string         // image

	// fetches a finished pod's logs. Swapped out in tests, since the fake
	// clientset only ever returns "fake logs"
	logs func(ctx context.Context, pod string) ([]byte, error)

	owners ownerCache
	pods   atomic.Int64 // numbers pods that aren't trials, like owner lookups
}

// KubeConfig is what NewKubeRunner needs. Kubeconfig and Context pick the
// cluster the same way kubectl does, "" for the defaults.
type KubeConfig struct {
	Kubeconfig  string
	Context     string
	Namespace   string // "" = the context's namespace
	Image       string
	Env         []string // KEY=VALUE
	Timeout     time.Duration
	TestTimeout time.Duration
	// cpu each trial with no limit asks the scheduler for. Without one, a
	// node could get more no-limit pods than it has cores
	CPURequest string

	Service        *ServiceConfig // nil = no service
	ToxiproxyImage string
}

// Labels on every pod flakehunt makes. podRun says which flakehunt process
// made it, so cleanup can find leftovers.
const (
	testsContainer = "tests"
	podLabel       = "flakehunt"
	podRun         = "flakehunt-run"
	podTrial       = "flakehunt-trial"
	junitStart     = "===flakehunt junit start==="
	junitEnd       = "===flakehunt junit end==="
	podJUnit       = "/tmp/flakehunt-junit.xml"
)

// podScript runs the command it's given ("$@", so node ids with brackets
// don't need quoting), then prints the junit file and the end of pytest's
// output, and always exits 0 (see KubeRunner).
const podScript = `if [ -n "$FLAKEHUNT_UPSTREAM" ]; then
  "$(command -v python3 || command -v python)" -c "$FLAKEHUNT_PROXY_SETUP" || exit 0
fi
"$@" > /tmp/flakehunt-pytest.txt 2>&1
echo "` + junitStart + `"
cat ` + podJUnit + ` 2>/dev/null
echo "` + junitEnd + `"
tail -n 20 /tmp/flakehunt-pytest.txt`

func NewKubeRunner(cfg KubeConfig) (*KubeRunner, error) {
	cs, ns, err := kubeClient(cfg)
	if err != nil {
		return nil, err
	}
	cfg.Namespace = ns
	return newKubeRunner(cs, cfg)
}

// kubeClient connects to the cluster the same way kubectl would.
func kubeClient(cfg KubeConfig) (kubernetes.Interface, string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if cfg.Kubeconfig != "" {
		rules.ExplicitPath = cfg.Kubeconfig
	}
	kc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: cfg.Context})
	rc, err := kc.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("load kubeconfig: %w", err)
	}
	// the defaults (5 requests a second) are for one kubectl, not dozens of
	// workers each checking on their pod
	rc.QPS, rc.Burst = 50, 100
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, "", fmt.Errorf("connect to kubernetes: %w", err)
	}
	ns := cfg.Namespace
	if ns == "" {
		if ns, _, err = kc.Namespace(); err != nil {
			return nil, "", err
		}
	}
	return cs, ns, nil
}

func newKubeRunner(cs kubernetes.Interface, cfg KubeConfig) (*KubeRunner, error) {
	r := &KubeRunner{cs: cs, ns: cfg.Namespace, image: cfg.Image, timeout: cfg.Timeout, testTimeout: cfg.TestTimeout,
		poll: time.Second, service: cfg.Service, toxiproxy: cfg.ToxiproxyImage}
	if s := cfg.Service; s != nil && (s.Port == proxyPort || s.Port == toxiproxyAPIPort) {
		// they all share the pod's network
		return nil, fmt.Errorf("the service can't use port %d with --runner k8s, toxiproxy needs it", s.Port)
	}
	if r.ns == "" {
		r.ns = "default"
	}
	for _, kv := range cfg.Env {
		k, v, _ := strings.Cut(kv, "=")
		r.env = append(r.env, corev1.EnvVar{Name: k, Value: v})
	}
	if cfg.CPURequest != "" {
		q, err := resource.ParseQuantity(cfg.CPURequest)
		if err != nil {
			return nil, fmt.Errorf("cpu request %q: %w", cfg.CPURequest, err)
		}
		r.cpuRequest = q
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	r.run = hex.EncodeToString(b)
	r.logs = func(ctx context.Context, pod string) ([]byte, error) {
		return r.cs.CoreV1().Pods(r.ns).GetLogs(pod, &corev1.PodLogOptions{Container: testsContainer}).DoRaw(ctx)
	}
	return r, nil
}

func (r *KubeRunner) Run(ctx context.Context, t Trial) TrialResult {
	start := time.Now()
	res := TrialResult{Trial: t}
	defer func() { res.Timing.Total = time.Since(start) }()
	// the count on the end keeps names unique when a trial is retried: the
	// old pod can still be shutting down
	pod := r.pod(fmt.Sprintf("flakehunt-%s-%d-%d", r.run, t.ID, r.pods.Add(1)),
		append([]string{"sh", "-c", podScript, "sh"}, PytestArgs(t, podJUnit, r.testTimeout)...))
	pod.Labels[podTrial] = fmt.Sprint(t.ID)
	pod.Spec.Containers[0].Resources = cpuLimits(t.CPUs, r.cpuRequest)
	if r.service != nil {
		r.addService(pod, t)
	}
	out, err := r.runPod(ctx, pod)
	res.Node, res.Timing = out.node, out.timing
	switch {
	case out.timedOut:
		res.TimedOut = true
		return res
	case err != nil:
		res.Err = err
		return res
	}

	if msg, failed := setupFailed(out.logs); failed {
		res.Err = errors.New(msg)
		return res
	}
	junit, tail, ok := splitLogs(out.logs)
	if !ok || len(bytes.TrimSpace(junit)) == 0 {
		res.Err = fmt.Errorf("no results file (did pytest crash?): %s", lastLines(tail, 5))
		return res
	}
	res.Tests, res.Err = ParseJUnit(bytes.NewReader(junit))
	if res.Err == nil {
		r.owners.fill(ctx, res.Tests, r.lookupOwners)
	}
	return res
}

// cpuLimits turns a trial's cpu limit into the pod's. requests = limits, so
// the scheduler only puts a pod where that cpu is actually free and the
// limit means the same thing as docker's NanoCPUs (both are a cfs quota).
func cpuLimits(cpus float64, noLimitRequest resource.Quantity) corev1.ResourceRequirements {
	if cpus > 0 {
		q := *resource.NewMilliQuantity(int64(math.Round(cpus*1000)), resource.DecimalSI)
		list := corev1.ResourceList{corev1.ResourceCPU: q}
		return corev1.ResourceRequirements{Limits: list, Requests: list}
	}
	if noLimitRequest.IsZero() {
		return corev1.ResourceRequirements{}
	}
	return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: noLimitRequest}}
}

type podResult struct {
	logs     []byte
	node     string
	timedOut bool
	timing   Timing
}

// pod is the spec for a pod running cmd in the project's image. Callers add
// to it (resources, labels, a service) before runPod.
func (r *KubeRunner) pod(name string, cmd []string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{podLabel: "1", podRun: r.run}},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			// trials don't talk to the cluster
			AutomountServiceAccountToken: ptr(false),
			// nothing in a trial's pod needs a graceful shutdown. The default
			// is 30s, and a service that ignores SIGTERM (python -m
			// http.server, as the main process in its container, does) held
			// every pod for all of it after the tests were done
			TerminationGracePeriodSeconds: ptr(int64(1)),
			Containers: []corev1.Container{{
				Name: testsContainer, Image: r.image, Command: cmd, Env: append([]corev1.EnvVar{}, r.env...),
				ImagePullPolicy: pullPolicy,
			}},
		},
	}
	if r.timeout > 0 {
		pod.Spec.ActiveDeadlineSeconds = ptr(int64(math.Ceil(r.timeout.Seconds())))
	}
	return pod
}

// runPod starts a pod, waits for it to finish and returns its logs. The pod
// is deleted afterwards, whatever happened.
//
// Time spent waiting for a node doesn't count towards the timeout: with more
// workers than the cluster has room for, pods queue up, and a trial that
// waited 10 minutes for a node didn't hang. The timeout is the pod's
// activeDeadlineSeconds, which kubernetes counts from when the pod starts.
func (r *KubeRunner) runPod(ctx context.Context, pod *corev1.Pod) (podResult, error) {
	var out podResult
	name := pod.Name
	pods := r.cs.CoreV1().Pods(r.ns)
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return out, fmt.Errorf("create pod: %w", err)
	}
	// Background, so the pod still goes away when the run is cancelled
	defer pods.Delete(context.Background(), name, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))})

	for {
		p, err := pods.Get(ctx, name, metav1.GetOptions{})
		switch {
		case ctx.Err() != nil:
			return out, ctx.Err()
		case apierrors.IsNotFound(err):
			return out, fmt.Errorf("pod %s disappeared (deleted, or its node went away)", name)
		case err != nil:
			return out, fmt.Errorf("check on pod: %w", err)
		}
		out.node = p.Spec.NodeName
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			out.timing = podTiming(p)
		}
		// done as soon as the tests are: podScript exits 0 once it has
		// printed the results, so there's no need to wait for the service
		// and toxiproxy to stop as well. Anything else waits for the pod to
		// finish, so a deadline still shows up as a timeout
		if testsSucceeded(p) && p.Status.Phase != corev1.PodFailed {
			out.timing = podTiming(p)
			out.logs, err = r.logs(ctx, name)
			if err != nil {
				return out, fmt.Errorf("read pod logs: %w", err)
			}
			return out, nil
		}
		switch p.Status.Phase {
		case corev1.PodSucceeded:
			out.logs, err = r.logs(ctx, name)
			if err != nil {
				return out, fmt.Errorf("read pod logs: %w", err)
			}
			return out, nil
		case corev1.PodFailed:
			if p.Status.Reason == "DeadlineExceeded" {
				if !testsStarted(p) {
					// the clock started before the service was ready, so
					// this isn't a hung test
					return out, errors.New("the service or toxiproxy never became ready")
				}
				out.timedOut = true
				return out, nil
			}
			return out, podFailure(p)
		case corev1.PodPending:
			if err := stuckPending(p); err != nil {
				return out, err
			}
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(r.poll):
		}
	}
}

// podFailure says why a pod failed. podScript always exits 0, so this is
// the cluster's doing, not the tests'.
func podFailure(p *corev1.Pod) error {
	for _, c := range p.Status.ContainerStatuses {
		if t := c.State.Terminated; t != nil && t.Reason == "OOMKilled" {
			return errors.New("pod ran out of memory and was killed")
		}
	}
	why := p.Status.Reason
	if why == "" {
		why = "unknown reason"
	}
	if p.Status.Message != "" {
		why += ": " + p.Status.Message
	}
	return fmt.Errorf("pod failed (%s)", why)
}

// stuckPending is an error when a pending pod is never going to start, like
// when its image can't be pulled. Waiting for a free node is fine.
func stuckPending(p *corev1.Pod) error {
	for _, c := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		w := c.State.Waiting
		if w == nil {
			continue
		}
		switch w.Reason {
		case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError",
			"CreateContainerError":
			// retrying won't fix these, see errCantStart
			return fmt.Errorf("pod %w (%s in %s): %s", errCantStart, w.Reason, c.Name, w.Message)
		case "CrashLoopBackOff":
			// a sidecar that keeps exiting: the service is broken, not the tests
			return fmt.Errorf("%s keeps crashing: %s", c.Name, w.Message)
		}
	}
	return nil
}

// podTiming splits a finished pod's time into waiting for a node, starting
// up (sidecars and their health checks included) and running the tests, from
// the timestamps kubernetes records. They're only to the second, so for a
// single trial these are rough; averaged over a run they show the overhead.
func podTiming(p *corev1.Pod) Timing {
	var t Timing
	created := p.CreationTimestamp.Time
	var scheduled, started, finished time.Time
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue {
			scheduled = c.LastTransitionTime.Time
		}
	}
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == testsContainer && c.State.Terminated != nil {
			started, finished = c.State.Terminated.StartedAt.Time, c.State.Terminated.FinishedAt.Time
		}
	}
	between := func(a, b time.Time) time.Duration {
		if a.IsZero() || b.IsZero() || b.Before(a) {
			return 0
		}
		return b.Sub(a)
	}
	t.Wait = between(created, scheduled)
	t.Startup = between(scheduled, started)
	t.Tests = between(started, finished)
	return t
}

// splitLogs pulls the junit file out of a trial pod's logs (see podScript).
// tail is pytest's last lines, for when there's no junit file.
func splitLogs(logs []byte) (junit, tail []byte, ok bool) {
	_, rest, ok := bytes.Cut(logs, []byte(junitStart+"\n"))
	if !ok {
		return nil, logs, false
	}
	junit, tail, ok = bytes.Cut(rest, []byte(junitEnd+"\n"))
	if !ok {
		// the end marker is the last thing before tail's output, so it can
		// only be missing if the logs got cut short
		return nil, rest, false
	}
	return junit, tail, true
}

func lastLines(b []byte, n int) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " / ")
}

// lookupOwners runs findOwners in its own small pod, see ownerCache.
func (r *KubeRunner) lookupOwners(ctx context.Context, locs []string) (map[string]string, error) {
	name := fmt.Sprintf("flakehunt-%s-owners-%d", r.run, r.pods.Add(1))
	out, err := r.runPod(ctx, r.pod(name, findOwnersCmd("/dev/stdout", locs)))
	if err == nil && out.timedOut {
		err = errors.New("timed out")
	}
	if err != nil {
		return nil, err
	}
	found := map[string]string{}
	return found, json.NewDecoder(io.LimitReader(bytes.NewReader(out.logs), 1<<20)).Decode(&found)
}

// CleanupAll deletes every flakehunt pod in the namespace, from any run, for
// when flakehunt was killed and couldn't clean up after itself. Don't run it
// while another flakehunt is using the same namespace.
func CleanupAll(ctx context.Context, cfg KubeConfig) (int, error) {
	cs, ns, err := kubeClient(cfg)
	if err != nil {
		return 0, err
	}
	return deletePods(ctx, cs, ns, podLabel+"=1")
}

// Cleanup deletes every pod this runner started that's still around, for
// when a run is interrupted, and says how many there were.
func (r *KubeRunner) Cleanup(ctx context.Context) (int, error) {
	return deletePods(ctx, r.cs, r.ns, podRun+"="+r.run)
}

func deletePods(ctx context.Context, cs kubernetes.Interface, ns, selector string) (int, error) {
	pods := cs.CoreV1().Pods(ns)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range list.Items {
		err := pods.Delete(ctx, p.Name, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))})
		if err != nil && !apierrors.IsNotFound(err) {
			return n, err
		}
		n++
	}
	return n, nil
}

func ptr[T any](v T) *T { return &v }

// pullPolicy uses an image the node already has, and pulls it otherwise.
// Kubernetes' default for an image with no tag or :latest is to always pull,
// which fails for an image that was only loaded into the cluster (like with
// `kind load docker-image`), and slows every trial down for one that wasn't.
const pullPolicy = corev1.PullIfNotPresent
