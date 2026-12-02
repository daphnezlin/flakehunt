package analysis

import (
	"github.com/daphnezlin/flakehunt/internal/runner"
	"regexp"
	"sort"
	"strings"
)

// ErrorGroup is one kind of failure a test had. Messages that only differ in
// numbers count as the same error, so "Thread-65" and "Thread-71", or two
// different memory addresses, don't split one problem into two.
type ErrorGroup struct {
	Example   string // the first message seen, as pytest wrote it
	Traceback string // that failure's whole traceback, "" for runs from before they were saved
	Count     int
}

var (
	hexNumber = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	number    = regexp.MustCompile(`[0-9]+(\.[0-9]+)?`)
	// tempfile names like /tmp/tmpk3j_9x2a
	tempName = regexp.MustCompile(`tmp[a-z0-9_]{6,}`)
)

func errorKey(msg string) string {
	k := hexNumber.ReplaceAllString(msg, "0x?")
	k = tempName.ReplaceAllString(k, "tmp?")
	return number.ReplaceAllString(k, "N")
}

// threadException is pytest's message when a background thread raised and
// nothing caught it. pytest blames it on whatever test was running when the
// thread died, which isn't always the test that started the thread
func threadException(msg string) bool {
	return strings.Contains(msg, "PytestUnhandledThreadExceptionWarning")
}

// unraisable is pytest's message when an exception happened somewhere nothing
// could catch it, like a __del__ method or a callback after an object was
// garbage collected. Like a thread exception, it's blamed on whatever test is
// running at the time. Several at once come as one ExceptionGroup
func unraisable(msg string) bool {
	return strings.Contains(msg, "PytestUnraisableExceptionWarning") ||
		strings.Contains(msg, "unraisable exception warnings")
}

func (s *TestStats) addError(o runner.TestOutcome) {
	msg := o.Message
	if msg == "" {
		return // runs from before messages were saved
	}
	switch {
	case threadException(msg):
		s.ThreadExceptions++
		s.addThread(o)
	case unraisable(msg):
		s.Unraisables++
	}
	if s.errors == nil {
		s.errors = map[string]*ErrorGroup{}
	}
	k := errorKey(msg)
	if g := s.errors[k]; g != nil {
		g.Count++
		return
	}
	s.errors[k] = &ErrorGroup{Example: msg, Traceback: o.Traceback, Count: 1}
}

// addThread counts which test started the thread behind a thread failure.
// "" counts the ones that couldn't be placed.
func (s *TestStats) addThread(o runner.TestOutcome) {
	if s.threadOwners == nil {
		s.threadOwners = map[string]int{}
	}
	s.threadOwners[o.ThreadOwner]++
	if o.ThreadOwner == "" {
		if s.threadCode == nil {
			s.threadCode = map[string]int{}
		}
		s.threadCode[where(o)]++
	}
	if o.ThreadOwner != "" && s.threadWhere == "" {
		s.threadWhere = o.ThreadOrigin
		if o.ThreadFunc != "" {
			s.threadWhere = o.ThreadFunc + " at " + o.ThreadOrigin
		}
	}
}

// where is "Heartbeat at ipykernel/heartbeat.py:117", or "" if the
// traceback didn't say.
func where(o runner.TestOutcome) string {
	if o.ThreadOrigin == "" || o.ThreadFunc == "" {
		return o.ThreadOrigin
	}
	return o.ThreadFunc + " at " + o.ThreadOrigin
}

// ThreadCode is where the code is for a thread no test owns, when every one
// of this test's thread failures was that same thread running the project's
// own code, like ipykernel's heartbeat thread at ipykernel/heartbeat.py:117.
// The bug is in that code, not in a test. "" if the threads were a test's,
// differ, or the traceback didn't say, or if the code is in a test file
// (then it's a test's thread whose owner couldn't be looked up).
func (s TestStats) ThreadCode() string {
	if len(s.threadCode) != 1 || len(s.threadOwners) != 1 {
		return ""
	}
	for w := range s.threadCode {
		if w == "" || inTests(w) {
			return ""
		}
		return w
	}
	return ""
}

// inTests guesses whether code is in a test file from its path.
func inTests(where string) bool {
	path := where[strings.LastIndex(where, " ")+1:]
	base := path[strings.LastIndex(path, "/")+1:]
	return strings.HasPrefix(path, "tests/") || strings.Contains(path, "/tests/") || strings.HasPrefix(path, "test/") ||
		strings.HasPrefix(base, "test_") || strings.Contains(base, "_test.py") || strings.HasPrefix(base, "conftest.py")
}

// ThreadSource is the test that started the background thread behind every
// one of this test's thread failures, and where the thread's code is
// ("trigger_stop at tests/test_embed_kernel.py:208"). "" if it had none, if
// any couldn't be placed in a test, or if they came from more than one test.
func (s TestStats) ThreadSource() (owner, where string) {
	if len(s.threadOwners) != 1 {
		return "", ""
	}
	for owner := range s.threadOwners {
		if owner != "" {
			return owner, s.threadWhere
		}
	}
	return "", ""
}

// Errors is every kind of failure the test had, most common first. Empty for
// runs from before messages were saved.
func (s *TestStats) Errors() []ErrorGroup {
	out := make([]ErrorGroup, 0, len(s.errors))
	for _, g := range s.errors {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Example < out[j].Example
	})
	return out
}
