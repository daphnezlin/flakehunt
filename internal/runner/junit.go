package runner

import (
	"encoding/xml"
	"fmt"
	"io"
	"strings"
)

type TestOutcome struct {
	Name   string // classname::name
	NodeID string // pytest node id, "" if the xml has no file path
	Failed bool   // failure or error
	Hung   bool   // failed because it hit the per-test timeout
	Skip   bool
	// what pytest said went wrong, e.g. "OSError: Couldn't find profile
	// 'default'". First line only, "" if it didn't fail or the xml has none
	Message string
	// the whole failure as pytest printed it, cut down to maxTraceback
	Traceback string

	// set when the failure was an exception in a background thread (see
	// threadOrigin): the function the thread ran and where in the project it
	// starts, e.g. "trigger_stop" and "tests/test_embed_kernel.py:208".
	ThreadFunc   string
	ThreadOrigin string
	// the test that line is in, e.g. "tests.test_embed_kernel::test_embed_kernel_func",
	// filled in by the runner since it needs the project's source. "" if the
	// line isn't in a test (a fixture or helper) or it couldn't be looked up
	ThreadOwner string
}

// maxMessage keeps one huge assert diff from bloating the db
const maxMessage = 300

// junitProblem is a <failure> or <error> element. pytest-timeout's message
// looks like "Failed: Timeout (>2.0s) from pytest-timeout."
type junitProblem struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

func (p *junitProblem) hung() bool {
	return p != nil && strings.Contains(p.Message, "Timeout") && strings.Contains(p.Message, "pytest-timeout")
}

// message is the failure's message, or the error's if there's no failure.
// An error is usually setup or teardown going wrong, so the failure in the
// test itself says more when there are both.
func message(c junitCase) string {
	var m string
	switch {
	case c.Failure != nil:
		m = c.Failure.Message
	case c.Error != nil:
		m = c.Error.Message
	}
	return firstLine(m)
}

// firstLine is the error line out of a junit message
func firstLine(m string) string {
	lines := strings.Split(strings.TrimSpace(m), "\n")
	m = strings.TrimSpace(lines[0])
	// setup errors start with where it happened ("failed on setup with "file
	// x.py, line 12") and put the actual error on a line starting with E
	for _, l := range lines {
		if strings.HasPrefix(l, "E ") {
			m = strings.TrimSpace(l[1:])
			break
		}
	}
	if r := []rune(m); len(r) > maxMessage {
		m = string(r[:maxMessage]) + "..."
	}
	return m
}

type junitCase struct {
	ClassName string        `xml:"classname,attr"`
	Name      string        `xml:"name,attr"`
	File      string        `xml:"file,attr"`
	Failure   *junitProblem `xml:"failure"`
	Error     *junitProblem `xml:"error"`
	Skipped   *struct{}     `xml:"skipped"`
}

type junitSuite struct {
	Cases  []junitCase  `xml:"testcase"`
	Suites []junitSuite `xml:"testsuite"`
}

// ParseJUnit handles <testsuites> or <testsuite> roots, including nested suites.
func ParseJUnit(r io.Reader) ([]TestOutcome, error) {
	var root junitSuite
	if err := xml.NewDecoder(r).Decode(&root); err != nil {
		return nil, fmt.Errorf("parse junit xml: %w", err)
	}
	var out []TestOutcome
	var walk func(s junitSuite)
	walk = func(s junitSuite) {
		for _, c := range s.Cases {
			o := TestOutcome{
				Name:   c.ClassName + "::" + c.Name,
				NodeID: NodeID(c.File, c.ClassName, c.Name),
				Failed: c.Failure != nil || c.Error != nil,
				Hung:   c.Failure.hung() || c.Error.hung(),
				Skip:   c.Skipped != nil,

				Message:   message(c),
				Traceback: traceback(c),
			}
			if threadException(o.Message) {
				o.ThreadFunc = threadFunc(o.Message)
				o.ThreadOrigin = threadOrigin(o.Traceback)
			}
			out = append(out, o)
		}
		for _, child := range s.Suites {
			walk(child)
		}
	}
	walk(root)
	return out, nil
}
