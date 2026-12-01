package runner

import (
	"net"
	"strings"
)

// ServiceConfig is a dependency the tests talk to (an api, a db...). Each trial
// gets its own copy behind its own toxiproxy, on a private docker network:
//
//	test container --> toxiproxy:8666 --(latency added here)--> service:<Port>
//
// so trials can't slow each other's network down.
//
// When a run adds latency, every trial goes through toxiproxy, even the ones
// with none added. Otherwise latency isn't the only thing that changes between
// levels: tests behind a proxy see a different address on the other end. On
// kombu, a test that looks up its own connection in redis's client list by
// address failed every trial with latency and none without, and flakehunt
// blamed the latency. Runs with no latency levels skip toxiproxy, so they
// match how the project's own CI talks to the service.
type ServiceConfig struct {
	Image  string
	Cmd    []string
	Port   int
	Health string   // shell command that succeeds once the service is up, optional
	Env    []string // set on the test container, see ServiceEnv
	Proxy  bool     // put toxiproxy in front of the service in every trial, see UsesProxy
}

// UsesProxy says whether a run with these latency levels needs toxiproxy in
// every trial: when any level adds latency, so all levels compare the same way.
func UsesProxy(latencies []int) bool {
	for _, l := range latencies {
		if l > 0 {
			return true
		}
	}
	return false
}

// ServiceEnv fills in where the service is: {addr} becomes host:port, and
// {host} and {port} the two parts, for projects that read them separately
// (kombu's tests use REDIS_HOST and REDIS_6379_TCP).
func ServiceEnv(templates []string, addr string) []string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, ""
	}
	r := strings.NewReplacer("{addr}", addr, "{host}", host, "{port}", port)
	out := make([]string, len(templates))
	for i, e := range templates {
		out[i] = r.Replace(e)
	}
	return out
}

// Jitter is how much latency varies per response. Real networks aren't
// perfectly steady, and some spread means a tight timeout fails sometimes
// rather than always.
func Jitter(latencyMS int) int { return latencyMS / 2 }
