package analysis

import (
	"regexp"
	"sort"
	"strings"
)

// ErrorGroup is one kind of failure a test had. Messages that only differ in
// numbers count as the same error, so "Thread-65" and "Thread-71", or two
// different memory addresses, don't split one problem into two.
type ErrorGroup struct {
	Example string // the first message seen, as pytest wrote it
	Count   int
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

func (s *TestStats) addError(msg string) {
	if msg == "" {
		return // runs from before messages were saved
	}
	switch {
	case threadException(msg):
		s.ThreadExceptions++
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
	s.errors[k] = &ErrorGroup{Example: msg, Count: 1}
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
