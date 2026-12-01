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
// so trials can't slow each other's network down. Trials with no added
// latency skip toxiproxy and talk to the service directly.
type ServiceConfig struct {
	Image  string
	Cmd    []string
	Port   int
	Health string   // shell command that succeeds once the service is up, optional
	Env    []string // set on the test container, see ServiceEnv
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
