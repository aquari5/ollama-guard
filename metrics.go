package main

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Metrics keeps Prometheus counters in memory (they reset on restart; the
// SQLite usage log is the durable record).
type Metrics struct {
	mu       sync.Mutex
	requests map[[3]string]int64 // key, model, status
	tokens   map[[3]string]int64 // key, model, type
	durSum   map[[2]string]float64
	durCount map[[2]string]int64
	rejected map[[2]string]int64 // key, reason
}

func NewMetrics() *Metrics {
	return &Metrics{
		requests: map[[3]string]int64{},
		tokens:   map[[3]string]int64{},
		durSum:   map[[2]string]float64{},
		durCount: map[[2]string]int64{},
		rejected: map[[2]string]int64{},
	}
}

func (m *Metrics) Observe(key, model string, status int, u tokenUsage, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[[3]string{key, model, strconv.Itoa(status)}]++
	if u.Prompt > 0 {
		m.tokens[[3]string{key, model, "prompt"}] += u.Prompt
	}
	if u.Completion > 0 {
		m.tokens[[3]string{key, model, "completion"}] += u.Completion
	}
	m.durSum[[2]string{key, model}] += d.Seconds()
	m.durCount[[2]string{key, model}]++
}

func (m *Metrics) Reject(key, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rejected[[2]string{key, reason}]++
}

func (m *Metrics) Write(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fmt.Fprintln(w, "# HELP ollama_guard_requests_total Requests forwarded to Ollama.")
	fmt.Fprintln(w, "# TYPE ollama_guard_requests_total counter")
	for _, k := range sortedKeys3(m.requests) {
		fmt.Fprintf(w, "ollama_guard_requests_total{key=%s,model=%s,status=%s} %d\n", q(k[0]), q(k[1]), q(k[2]), m.requests[k])
	}
	fmt.Fprintln(w, "# HELP ollama_guard_tokens_total Tokens reported by Ollama.")
	fmt.Fprintln(w, "# TYPE ollama_guard_tokens_total counter")
	for _, k := range sortedKeys3(m.tokens) {
		fmt.Fprintf(w, "ollama_guard_tokens_total{key=%s,model=%s,type=%s} %d\n", q(k[0]), q(k[1]), q(k[2]), m.tokens[k])
	}
	fmt.Fprintln(w, "# HELP ollama_guard_request_duration_seconds Time from request to end of response.")
	fmt.Fprintln(w, "# TYPE ollama_guard_request_duration_seconds summary")
	for _, k := range sortedKeys2(m.durCount) {
		fmt.Fprintf(w, "ollama_guard_request_duration_seconds_sum{key=%s,model=%s} %g\n", q(k[0]), q(k[1]), m.durSum[k])
		fmt.Fprintf(w, "ollama_guard_request_duration_seconds_count{key=%s,model=%s} %d\n", q(k[0]), q(k[1]), m.durCount[k])
	}
	fmt.Fprintln(w, "# HELP ollama_guard_rejected_total Requests refused by ollama-guard.")
	fmt.Fprintln(w, "# TYPE ollama_guard_rejected_total counter")
	for _, k := range sortedKeys2(m.rejected) {
		fmt.Fprintf(w, "ollama_guard_rejected_total{key=%s,reason=%s} %d\n", q(k[0]), q(k[1]), m.rejected[k])
	}
}

func (g *Guard) serveMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	g.metrics.Write(w)
}

func q(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}

func sortedKeys3[V any](m map[[3]string]V) [][3]string {
	out := make([][3]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return strings.Join(out[i][:], "\x00") < strings.Join(out[j][:], "\x00") })
	return out
}

func sortedKeys2[V any](m map[[2]string]V) [][2]string {
	out := make([][2]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return strings.Join(out[i][:], "\x00") < strings.Join(out[j][:], "\x00") })
	return out
}
