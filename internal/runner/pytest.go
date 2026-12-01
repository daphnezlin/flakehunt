package runner

import (
	"strconv"
	"strings"
	"time"
)

// PytestArgs builds the pytest command for a trial. Shared by every runner so
// docker and (later) k8s run tests exactly the same way.
//
// testTimeout > 0 sets a per-test timeout through pytest-timeout, so one hung
// test fails on its own instead of stalling the whole trial. It's passed as ini
// options (-o), which pytest only warns about if the plugin isn't installed, so
// projects without it still run. The signal method fails just the test; the
// thread method would kill the whole pytest process.
func PytestArgs(t Trial, junitPath string, testTimeout time.Duration) []string {
	args := []string{
		"pytest", "-q", "-p", "no:cacheprovider",
		"--randomly-seed=" + strconv.FormatInt(t.Seed, 10),
		// xunit1 adds the file path to each test, needed to build node ids
		"-o", "junit_family=xunit1",
		"--junitxml=" + junitPath,
	}
	args = append(args, TimeoutArgs(testTimeout)...)
	for _, id := range t.Deselect {
		args = append(args, "--deselect="+id)
	}
	if len(t.Tests) > 0 {
		// run exactly these tests in exactly this order. the seed still
		// reseeds random per test, so random data matches the original run
		args = append(args, "--randomly-dont-reorganize")
		args = append(args, t.Tests...)
	}
	return args
}

// TimeoutArgs is the per-test timeout part of the pytest command, nil when
// it's off. Repro commands use it too, so they run tests with the same timeout
// as the trial did instead of the project's own.
func TimeoutArgs(testTimeout time.Duration) []string {
	if testTimeout <= 0 {
		return nil
	}
	return []string{"-o", "timeout=" + strconv.FormatFloat(testTimeout.Seconds(), 'f', -1, 64),
		"-o", "timeout_method=signal"}
}

// NodeID turns junit attributes into a pytest node id, e.g.
// file "tests/test_db.py", classname "tests.test_db.TestUsers", name "test_add"
// -> "tests/test_db.py::TestUsers::test_add". Returns "" without a file.
func NodeID(file, classname, name string) string {
	if file == "" {
		return ""
	}
	module := strings.ReplaceAll(strings.TrimSuffix(file, ".py"), "/", ".")
	id := file
	if rest, ok := strings.CutPrefix(classname, module+"."); ok && rest != "" {
		id += "::" + strings.ReplaceAll(rest, ".", "::")
	}
	return id + "::" + name
}
