package runner

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// junitWith is a one-test junit file whose failure has this message and text.
func junitWith(message, text string) string {
	var m, tb bytes.Buffer
	xml.EscapeText(&m, []byte(message))
	xml.EscapeText(&tb, []byte(text))
	return `<testsuites><testsuite name="pytest">
  <testcase classname="tests.test_debugger" name="test_debug_requests_sequential" file="tests/test_debugger.py">
    <failure message="` + m.String() + `">` + tb.String() + `</failure>
  </testcase>
</testsuite></testsuites>`
}

// cut down from ipykernel run 40: test_embed_kernel_func's thread raised
// while test_debug_requests_sequential was running
const threadMessage = "pytest.PytestUnhandledThreadExceptionWarning: Exception in thread Thread-1 (trigger_stop)\n" +
	"Enable tracemalloc to get traceback where the object was allocated."

const threadTraceback = `self = <Thread(Thread-1 (trigger_stop), stopped 281473195700608)>

    def _bootstrap_inner(self):
        try:
>               self.run()

/usr/local/lib/python3.12/threading.py:1075:
_ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _
/usr/local/lib/python3.12/threading.py:1012: in run
    self._target(*self._args, **self._kwargs)
_ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _ _

    def trigger_stop():
        time.sleep(1)
        app = IPKernelApp.instance()
>       app.io_loop.add_callback(app.io_loop.stop)
E       AttributeError: 'IPKernelApp' object has no attribute 'io_loop'. Did you mean: 'trio_loop'?

app        = <ipykernel.kernelapp.IPKernelApp object at 0xffff96129e50>

tests/test_embed_kernel.py:208: AttributeError

The above exception was the direct cause of the following exception:

cls = <class '_pytest.runner.CallInfo'>

/usr/local/lib/python3.12/site-packages/_pytest/runner.py:344:
/usr/local/lib/python3.12/site-packages/_pytest/runner.py:246: in <lambda>
    lambda: runtest_hook(item=item, **kwds), when=when, reraise=reraise
msg        = 'Exception in thread Thread-1 (trigger_stop)\n\nTraceback (most recent call last):\n  File "/usr/local/lib/python3.12/...'

/usr/local/lib/python3.12/site-packages/_pytest/threadexception.py:58: PytestUnhandledThreadExceptionWarning`

func TestParseJUnitThread(t *testing.T) {
	got, err := ParseJUnit(strings.NewReader(junitWith(threadMessage, threadTraceback)))
	if err != nil {
		t.Fatal(err)
	}
	o := got[0]
	if o.ThreadFunc != "trigger_stop" || o.ThreadOrigin != "tests/test_embed_kernel.py:208" {
		t.Errorf("thread: %q %q", o.ThreadFunc, o.ThreadOrigin)
	}
	if !strings.Contains(o.Traceback, "AttributeError: 'IPKernelApp' object has no attribute 'io_loop'") {
		t.Errorf("traceback not kept: %q", o.Traceback)
	}
	// the runner fills this in, the parser can't know it
	if o.ThreadOwner != "" {
		t.Errorf("owner: %q", o.ThreadOwner)
	}
}

func TestThreadOrigin(t *testing.T) {
	cases := []struct{ name, tb, want string }{
		{"pytest long", threadTraceback, "tests/test_embed_kernel.py:208"},
		{"pytest short", "/usr/lib/python3.12/threading.py:1012: in run\n    self._target()\n" +
			"tests/test_kernelapp.py:64: in trigger_stop\n    app.io_loop.add_callback(app.io_loop.stop)\n" +
			"E   AttributeError: boom", "tests/test_kernelapp.py:64"},
		// older pytest put python's own traceback in the warning
		{"python style", "E   Traceback (most recent call last):\n" +
			`E     File "/usr/local/lib/python3.11/threading.py", line 1038, in _bootstrap_inner` + "\n" +
			`E       self.run()` + "\n" +
			`E     File "/app/tests/test_heartbeat.py", line 41, in run_beat` + "\n" +
			`E     File "/usr/local/lib/python3.11/site-packages/zmq/sugar/socket.py", line 302, in bind` + "\n" +
			"E   zmq.error.ContextTerminated", "/app/tests/test_heartbeat.py:41"},
		// the thread died inside ipykernel's own code, which counts: it's the
		// project, just not a test (the owner lookup leaves those blank)
		{"project code", "ipykernel/heartbeat.py:120: ContextTerminated\n\n" + chainMarker + ":\n\ntests/test_curve.py:50: in x",
			"ipykernel/heartbeat.py:120"},
		// a test's thread that crashed inside the project's code still belongs to the test
		{"test then project", "tests/test_curve.py:30: in start_beat\n    hb.start()\n" +
			"ipykernel/heartbeat.py:120: ContextTerminated", "tests/test_curve.py:30"},
		// from ipykernel run 43: a frame that isn't the last one, with nothing after the colon
		{"bare location", "def trigger_stop():\n        time.sleep(1)\n>       app = IPKernelApp.instance()\n\n\n" +
			"tests/test_embed_kernel.py:207: \n_ _ _ _ _\n\n/usr/local/lib/python3.12/site-packages/traitlets/config/configurable.py:592: MultipleInstanceError",
			"tests/test_embed_kernel.py:207"},
		{"only installed packages", "/usr/local/lib/python3.12/site-packages/zmq/x.py:3: ZMQError", ""},
	}
	for _, c := range cases {
		if got := threadOrigin(c.tb); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// from ipykernel run 41, where pytest printed in color: the junit file has
// "#x1B" where the escape character was
func TestColorCodesAreStripped(t *testing.T) {
	tb := "#x1B[1m#x1B[31m/usr/local/lib/python3.12/threading.py#x1B[0m:1012: in run\n" +
		"    #x1B[0m#x1B[96mself#x1B[39;49;00m._target()#x1B[90m#x1B[39;49;00m\n" +
		"#x1B[1m#x1B[31mtests/test_embed_kernel.py#x1B[0m:207: in trigger_stop\n" +
		"    #x1B[0mapp = IPKernelApp.instance()#x1B[90m#x1B[39;49;00m\n" +
		"#x1B[1m#x1B[31mE           traitlets.config.configurable.MultipleInstanceError: boom#x1B[0m\n" +
		"\x1b[33m" + chainMarker + ":\x1b[0m"
	got, err := ParseJUnit(strings.NewReader(junitWith(threadMessage, tb)))
	if err != nil {
		t.Fatal(err)
	}
	o := got[0]
	if o.ThreadOrigin != "tests/test_embed_kernel.py:207" {
		t.Errorf("origin: %q", o.ThreadOrigin)
	}
	if strings.Contains(o.Traceback, "#x1B") || strings.Contains(o.Traceback, "\x1b") {
		t.Errorf("color codes kept: %q", o.Traceback)
	}
}

func TestOnlyThreadFailuresGetAnOrigin(t *testing.T) {
	tb := "    def test_x():\n>       assert f() == 2\nE       assert 1 == 2\n\ntests/test_x.py:4: AssertionError"
	got, err := ParseJUnit(strings.NewReader(junitWith("assert 1 == 2", tb)))
	if err != nil {
		t.Fatal(err)
	}
	if got[0].ThreadOrigin != "" || got[0].Traceback == "" {
		t.Errorf("%+v", got[0])
	}
}

func TestLongTracebackKeepsBothEnds(t *testing.T) {
	tb := "START " + strings.Repeat("x", 3*maxTraceback) + " END"
	got := traceback(junitCase{Failure: &junitProblem{Text: tb}})
	if len(got) > maxTraceback+50 || !strings.HasPrefix(got, "START") || !strings.HasSuffix(got, "END") {
		t.Errorf("len %d, start %q, end %q", len(got), got[:10], got[len(got)-10:])
	}
}

// runs the owner lookup script on a copy of the two ipykernel tests that
// start a trigger_stop thread
func TestFindOwners(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	write := func(name, src string) {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("tests/test_embed_kernel.py", `import threading, time

def test_embed_kernel_func():
    def trigger_stop():
        time.sleep(1)
        app = IPKernelApp.instance()
        app.io_loop.add_callback(app.io_loop.stop)

    thread = threading.Thread(target=trigger_stop)
    thread.start()

def helper():
    pass
`)
	write("tests/test_manager.py", `import unittest

class ManagerTestCase(unittest.TestCase):
    def test_complete(self):
        pass
`)
	out := filepath.Join(dir, "owners.json")
	cmd := exec.Command(py, "-c", findOwners, out,
		"tests/test_embed_kernel.py:7", "tests/test_manager.py:5", "tests/test_embed_kernel.py:13",
		"tests/missing.py:1", filepath.Join(dir, "tests/test_embed_kernel.py")+":5")
	cmd.Dir = dir
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"tests/test_embed_kernel.py:7": "tests.test_embed_kernel::test_embed_kernel_func",
		"tests/test_manager.py:5":      "tests.test_manager.ManagerTestCase::test_complete",
		// absolute paths, like python's own traceback style gives
		filepath.Join(dir, "tests/test_embed_kernel.py") + ":5": "tests.test_embed_kernel::test_embed_kernel_func",
		// helper isn't a test and missing.py doesn't exist, so neither is in the answer
	}
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
}
