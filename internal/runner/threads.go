package runner

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
)

// maxTraceback keeps one huge failure from bloating the db. The start of a
// traceback says where things went wrong and the end has the error itself,
// so a long one keeps both and drops the middle
const maxTraceback = 16000

// traceback is the failure's full text, or the error's if there's no failure
// (same choice as message).
func traceback(c junitCase) string {
	var t string
	switch {
	case c.Failure != nil:
		t = c.Failure.Text
	case c.Error != nil:
		t = c.Error.Text
	}
	t = strings.TrimSpace(colorCode.ReplaceAllString(t, ""))
	if len(t) > maxTraceback {
		half := maxTraceback / 2
		t = t[:half] + "\n\n... (cut) ...\n\n" + t[len(t)-half:]
	}
	return strings.ToValidUTF8(t, "")
}

// colorCode matches terminal color codes, which pytest adds when something
// turns color on (ipykernel's tests do). The escape character isn't allowed in
// xml, so pytest's junit writer replaces it with the text "#x1B", which is how
// they show up in the junit file. They'd break the line matching below and
// fill a lot of the size limit.
var colorCode = regexp.MustCompile(`(?:\x1b|#x1B)\[[0-9;]*m`)

// threadException is pytest's message when a background thread raised and
// nothing caught it.
func threadException(msg string) bool {
	return strings.Contains(msg, "PytestUnhandledThreadExceptionWarning")
}

// pytest names the thread like "Thread-33 (trigger_stop)": python puts the
// function the thread runs in brackets after the thread's own name
var threadName = regexp.MustCompile(`Exception in thread [^(\n]*\((\w+)\)`)

func threadFunc(msg string) string {
	if m := threadName.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	return ""
}

var (
	// pytest's own traceback style: "tests/test_embed_kernel.py:208: AttributeError"
	// for the frame that raised, "tests/test_embed_kernel.py:207: in trigger_stop"
	// for the others, or just "tests/test_embed_kernel.py:207: " with nothing
	// after it, depending on how much pytest shows. Project files show up
	// relative to the rootdir, python's own files and installed packages show
	// up as absolute paths
	pytestFrame = regexp.MustCompile(`^([^\s/:][^\s:]*\.py):(\d+):(?:\s|$)`)
	// python's style, which older pytest versions put in the warning itself:
	// File "/app/tests/test_embed_kernel.py", line 208, in trigger_stop
	pythonFrame = regexp.MustCompile(`File "([^"]+\.py)", line (\d+), in \S`)
)

// chainMarker is where pytest (8.4 and up) switches from the thread's own
// traceback to the one for the warning it turned it into
const chainMarker = "The above exception was the direct cause of the following exception"

// threadOrigin finds where in the project a background thread's code starts,
// e.g. "tests/test_embed_kernel.py:208": the outermost frame that isn't
// python itself or an installed package. That's the function the thread runs
// (or the closest project code to it), so it says who started the thread even
// when the error itself happened deeper, inside the project's own code. ""
// if there's no project frame.
//
// The thread name isn't enough to tell where it came from: in ipykernel two
// different tests both start a thread running a function called trigger_stop.
func threadOrigin(tb string) string {
	if i := strings.Index(tb, chainMarker); i >= 0 {
		tb = tb[:i]
	}
	for _, line := range strings.Split(tb, "\n") {
		// lines of the error itself start with "E" in pytest's output
		line = strings.TrimSpace(strings.TrimPrefix(line, "E"))
		if m := pytestFrame.FindStringSubmatch(line); m != nil {
			return m[1] + ":" + m[2]
		}
		if m := pythonFrame.FindStringSubmatch(line); m != nil && projectFile(m[1]) {
			return m[1] + ":" + m[2]
		}
	}
	return ""
}

// projectFile is false for python's standard library and installed packages.
func projectFile(path string) bool {
	return !strings.Contains(path, "site-packages") && !strings.Contains(path, "dist-packages") &&
		!strings.Contains(path, "/lib/python")
}

// findOwners is a python script that says which test each "path:line" is in.
// It reads the project's own source in the image, so the answer always
// matches the code that ran. The test is named the way junit names it
// ("tests.test_x::test_y", or "tests.test_x.SomeClass::test_y" for a method),
// so it matches flakehunt's test names. A line in a nested function (like the
// thread's target) belongs to the test it's defined in.
const findOwners = `
import ast, json, os, sys
out = {}
for loc in sys.argv[2:]:
    path, _, line = loc.rpartition(":")
    try:
        tree = ast.parse(open(path).read())
    except Exception:
        continue
    # realpath on both sides: on a mac /var is a link to /private/var
    module = os.path.relpath(os.path.realpath(path), os.path.realpath(os.getcwd()))[:-3].replace(os.sep, ".")
    for node in tree.body:
        if isinstance(node, ast.ClassDef):
            defs = [(node.name, n) for n in node.body]
        else:
            defs = [("", node)]
        for cls, n in defs:
            if not isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef)) or not n.name.startswith("test"):
                continue
            if n.lineno <= int(line) <= n.end_lineno:
                out[loc] = module + ("." + cls if cls else "") + "::" + n.name
json.dump(out, open(sys.argv[1], "w"))
`

// findOwnersCmd runs findOwners in the project's image, writing its answer to
// out. Some images only have python3, some only python.
func findOwnersCmd(out string, locs []string) []string {
	// stderr goes nowhere so warnings can't get mixed into the answer when
	// it's read from a pod's logs
	return append([]string{"sh", "-c", `exec 2>/dev/null; exec "$(command -v python3 || command -v python)" -c "$0" "$@"`,
		findOwners, out}, locs...)
}

// ownerCache remembers which test each thread origin is in
// ("tests/x.py:208" -> test name) for a whole run, shared by every worker, so
// the project's source only gets read the first time a line shows up.
type ownerCache struct{ m sync.Map }

// fill sets ThreadOwner on every thread failure whose origin it can place in
// a test, calling lookup for the origins it hasn't seen yet. Not finding an
// owner isn't an error: the failure just gets reported without one.
func (c *ownerCache) fill(ctx context.Context, tests []TestOutcome,
	lookup func(ctx context.Context, locs []string) (map[string]string, error)) {
	var missing []string
	for _, t := range tests {
		if t.ThreadOrigin == "" {
			continue
		}
		if _, ok := c.m.Load(t.ThreadOrigin); !ok && !contains(missing, t.ThreadOrigin) {
			missing = append(missing, t.ThreadOrigin)
		}
	}
	if len(missing) > 0 {
		found, err := lookup(ctx, missing)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: couldn't look up which test started a thread: %v\n", err)
			return // try again next time it shows up
		}
		for _, loc := range missing {
			c.m.Store(loc, found[loc]) // "" when it's not in a test, so we don't look again
		}
	}
	for i := range tests {
		if owner, ok := c.m.Load(tests[i].ThreadOrigin); ok {
			tests[i].ThreadOwner = owner.(string)
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
