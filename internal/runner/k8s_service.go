package runner

import (
	"bytes"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Ports toxiproxy uses inside a trial's pod. Everything in a pod shares one
// network, so the service can't use these.
const (
	proxyPort        = 8666
	toxiproxyAPIPort = 8474
	setupFailedMark  = "flakehunt: toxiproxy setup failed:"
)

// proxySetup runs in the test container before pytest (see podScript) and
// sets up toxiproxy the same way the docker runner does from outside. On a
// cluster, flakehunt can't reach a pod's ports, but the test container can:
// it shares localhost with toxiproxy. Every image flakehunt can test has
// python, since it runs pytest.
var proxySetup = `
import json, os, sys, urllib.request
api = os.environ.get("FLAKEHUNT_TOXIPROXY", "http://localhost:` + strconv.Itoa(toxiproxyAPIPort) + `")
def post(path, body):
    req = urllib.request.Request(api + path, data=json.dumps(body).encode(),
                                 headers={"Content-Type": "application/json"}, method="POST")
    urllib.request.urlopen(req, timeout=10).read()
try:
    post("/proxies", {"name": "service", "listen": "0.0.0.0:` + strconv.Itoa(proxyPort) + `",
                      "upstream": os.environ["FLAKEHUNT_UPSTREAM"], "enabled": True})
    latency = int(os.environ.get("FLAKEHUNT_LATENCY", "0"))
    if latency > 0:
        post("/proxies/service/toxics", {"name": "latency", "type": "latency", "stream": "downstream",
             "toxicity": 1.0, "attributes": {"latency": latency, "jitter": int(os.environ["FLAKEHUNT_JITTER"])}})
except Exception as e:
    print("` + setupFailedMark + `", e)
    sys.exit(1)
`

// addService puts the service (and toxiproxy, when the run adds latency) in
// the trial's pod as native sidecars: init containers that keep running.
// Kubernetes starts them first and only starts the tests once their startup
// probes pass, which does what waitHealthy does for docker. They share the
// pod's network, so the tests reach them on localhost, and they stop when
// the tests finish.
//
// Like with docker, the service and toxiproxy aren't cpu limited: only the
// test container is what a trial varies.
func (r *KubeRunner) addService(pod *corev1.Pod, t Trial) {
	s := r.service
	svc := corev1.Container{Name: "service", Image: s.Image, Args: s.Cmd, ImagePullPolicy: pullPolicy,
		RestartPolicy: ptr(corev1.ContainerRestartPolicyAlways)}
	if s.Health != "" {
		svc.StartupProbe = &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"sh", "-c", s.Health}}},
			PeriodSeconds: 1, TimeoutSeconds: 2, FailureThreshold: 120,
		}
	}
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, svc)

	tests := &pod.Spec.Containers[0]
	upstream := "localhost:" + strconv.Itoa(s.Port)
	addr := upstream
	// same rule as docker: toxiproxy in every trial of a run that adds
	// latency, so the proxy isn't a difference between levels (see ServiceConfig)
	if s.Proxy || t.LatencyMS > 0 {
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
			Name: "toxiproxy", Image: r.toxiproxy, ImagePullPolicy: pullPolicy,
			RestartPolicy: ptr(corev1.ContainerRestartPolicyAlways),
			StartupProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
					Path: "/version", Port: intstr.FromInt32(toxiproxyAPIPort)}},
				PeriodSeconds: 1, FailureThreshold: 60,
			},
		})
		addr = "localhost:" + strconv.Itoa(proxyPort)
		tests.Env = append(tests.Env,
			corev1.EnvVar{Name: "FLAKEHUNT_UPSTREAM", Value: upstream},
			corev1.EnvVar{Name: "FLAKEHUNT_LATENCY", Value: strconv.Itoa(t.LatencyMS)},
			corev1.EnvVar{Name: "FLAKEHUNT_JITTER", Value: strconv.Itoa(Jitter(t.LatencyMS))},
			corev1.EnvVar{Name: "FLAKEHUNT_PROXY_SETUP", Value: proxySetup})
	}
	for _, kv := range ServiceEnv(s.Env, addr) {
		k, v, _ := strings.Cut(kv, "=")
		tests.Env = append(tests.Env, corev1.EnvVar{Name: k, Value: v})
	}
}

// testsSucceeded is whether the test container exited 0, which podScript
// does once it has printed the results.
func testsSucceeded(p *corev1.Pod) bool {
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == testsContainer && c.State.Terminated != nil && c.State.Terminated.ExitCode == 0 {
			return true
		}
	}
	return false
}

// testsStarted is whether the test container ever ran. When it didn't, a
// pod past its deadline was stuck waiting for its sidecars, not a hung test.
func testsStarted(p *corev1.Pod) bool {
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == testsContainer && (c.State.Running != nil || c.State.Terminated != nil ||
			c.LastTerminationState.Terminated != nil) {
			return true
		}
	}
	return false
}

// setupFailed finds proxySetup's error in a trial's logs.
func setupFailed(logs []byte) (string, bool) {
	_, rest, ok := bytes.Cut(logs, []byte(setupFailedMark))
	if !ok {
		return "", false
	}
	line, _, _ := bytes.Cut(rest, []byte("\n"))
	return "toxiproxy setup failed:" + string(line), true
}
