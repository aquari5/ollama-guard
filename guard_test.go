package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOllama imitates the parts of the Ollama API the guard cares about and
// records the headers it receives.
type fakeOllama struct {
	mu       sync.Mutex
	lastAuth string
	calls    []string
}

func (f *fakeOllama) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.lastAuth = r.Header.Get("Authorization") + r.Header.Get("X-Api-Key")
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	switch r.URL.Path {
	case "/":
		io.WriteString(w, "Ollama is running")
	case "/api/version":
		io.WriteString(w, `{"version":"0.13.0"}`)
	case "/api/tags":
		io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
	case "/api/chat":
		var req struct {
			Model  string `json:"model"`
			Stream *bool  `json:"stream"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Stream != nil && !*req.Stream {
			io.WriteString(w, `{"model":"`+req.Model+`","message":{"role":"assistant","content":"hi"},"done":true,"prompt_eval_count":11,"eval_count":7}`)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		fl := w.(http.Flusher)
		for _, part := range []string{"Hel", "lo", "!"} {
			io.WriteString(w, `{"model":"`+req.Model+`","message":{"role":"assistant","content":"`+part+`"},"done":false}`+"\n")
			fl.Flush()
		}
		io.WriteString(w, `{"model":"`+req.Model+`","message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":26,"eval_count":3}`+"\n")
	case "/v1/chat/completions":
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":2,\"total_tokens\":42}}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	case "/api/pull", "/api/delete":
		io.WriteString(w, `{"status":"success"}`)
	default:
		http.NotFound(w, r)
	}
}

type harness struct {
	t     *testing.T
	store *Store
	guard *Guard
	fake  *fakeOllama
	srv   *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	fake := &fakeOllama{}
	up := httptest.NewServer(fake)
	t.Cleanup(up.Close)
	st, err := OpenStore(filepath.Join(t.TempDir(), "guard.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	g, err := NewGuard(st, up.URL, "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return &harness{t: t, store: st, guard: g, fake: fake, srv: srv}
}

func (h *harness) key(k Key) string {
	h.t.Helper()
	tok, err := h.store.CreateKey(k)
	if err != nil {
		h.t.Fatal(err)
	}
	return tok
}

func (h *harness) do(method, path, token, body string) (int, string) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// lastUsage waits briefly for the usage row written when the body closes.
func (h *harness) lastUsage() UsageRow {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, err := h.store.RecentUsage(1)
		if err != nil {
			h.t.Fatal(err)
		}
		if len(rows) > 0 || time.Now().After(deadline) {
			if len(rows) == 0 {
				h.t.Fatal("no usage row recorded")
			}
			return rows[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRejectsMissingAndBadKeys(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.do("GET", "/api/tags", "", ""); code != 401 {
		t.Fatalf("no key: got %d, want 401", code)
	}
	if code, _ := h.do("GET", "/api/tags", "og_nope", ""); code != 401 {
		t.Fatalf("bad key: got %d, want 401", code)
	}
	tok := h.key(Key{Name: "bob"})
	h.store.RevokeKey("bob")
	if code, _ := h.do("GET", "/api/tags", tok, ""); code != 401 {
		t.Fatalf("revoked key: got %d, want 401", code)
	}
	if n := len(h.fake.calls); n != 0 {
		t.Fatalf("rejected requests reached Ollama %d times", n)
	}
}

func TestStreamingChatPassesThroughAndCountsTokens(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "alice"})
	code, body := h.do("POST", "/api/chat", tok, `{"model":"llama3.2","messages":[{"role":"user","content":"hi"}]}`)
	if code != 200 {
		t.Fatalf("got %d: %s", code, body)
	}
	if strings.Count(body, "\n") != 4 || !strings.Contains(body, `"content":"Hel"`) {
		t.Fatalf("stream not passed through intact:\n%s", body)
	}
	u := h.lastUsage()
	if u.KeyName != "alice" || u.Model != "llama3.2" || u.PromptTokens != 26 || u.CompletionTokens != 3 || u.Status != 200 {
		t.Fatalf("unexpected usage row: %+v", u)
	}
	if h.fake.lastAuth != "" {
		t.Fatalf("API key leaked to Ollama: %q", h.fake.lastAuth)
	}
}

func TestNonStreamingAndOpenAIUsage(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "app"})
	h.do("POST", "/api/chat", tok, `{"model":"llama3.2","stream":false}`)
	if u := h.lastUsage(); u.PromptTokens != 11 || u.CompletionTokens != 7 {
		t.Fatalf("non-streaming usage: %+v", u)
	}
	code, body := h.do("POST", "/v1/chat/completions", tok, `{"model":"llama3.2","stream":true}`)
	if code != 200 || !strings.Contains(body, "[DONE]") {
		t.Fatalf("openai stream: %d %s", code, body)
	}
	if u := h.lastUsage(); u.PromptTokens != 40 || u.CompletionTokens != 2 || u.Path != "/v1/chat/completions" {
		t.Fatalf("openai usage: %+v", u)
	}
}

func TestXApiKeyHeaderWorks(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "x"})
	req, _ := http.NewRequest("GET", h.srv.URL+"/api/tags", nil)
	req.Header.Set("X-Api-Key", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("X-Api-Key: got %d", resp.StatusCode)
	}
}

func TestModelManagementNeedsAdmin(t *testing.T) {
	h := newHarness(t)
	user := h.key(Key{Name: "user"})
	admin := h.key(Key{Name: "root", Admin: true})
	for _, p := range []string{"/api/pull", "//api/pull", "/api/pull/", "/api/./pull", "/api/x/../delete"} {
		method := "POST"
		if strings.HasSuffix(p, "delete") {
			method = "DELETE"
		}
		if code, _ := h.do(method, p, user, `{"model":"llama3.2"}`); code != 403 {
			t.Fatalf("%s with user key: got %d, want 403", p, code)
		}
	}
	if code, _ := h.do("POST", "/api/pull", admin, `{"model":"llama3.2"}`); code != 200 {
		t.Fatalf("pull with admin key: got %d", code)
	}
	for _, c := range h.fake.calls {
		if strings.Contains(c, "delete") {
			t.Fatalf("delete reached Ollama: %v", h.fake.calls)
		}
	}
}

func TestModelAllowlist(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "kid", Models: []string{"llama3*", "hf.co/acme/*"}})
	cases := map[string]int{
		`{"model":"llama3.2"}`:                 200,
		`{"model":"llama3.2:1b"}`:              200,
		`{"model":"hf.co/acme/tiny:Q4"}`:       200,
		`{"model":"qwen2.5:7b"}`:               403,
		`{"name":"qwen2.5:7b"}`:                403,
		`{"model":"deepseek-r1","x":"llama3"}`: 403,
	}
	for body, want := range cases {
		if code, _ := h.do("POST", "/api/chat", tok, strings.Replace(body, "}", `,"stream":false}`, 1)); code != want {
			t.Errorf("%s: got %d, want %d", body, code, want)
		}
	}
}

func TestWildcardAndTags(t *testing.T) {
	k := &Key{Models: []string{"llama3.2"}}
	if !k.AllowsModel("llama3.2:latest") || !k.AllowsModel("llama3.2") || k.AllowsModel("llama3.2:70b") {
		t.Fatal("bare pattern should match itself and :latest only")
	}
	k = &Key{Models: []string{"llama3.2:latest"}}
	if !k.AllowsModel("llama3.2") {
		t.Fatal(":latest pattern should match the bare name")
	}
	if wildcardMatch("a*c", "ab") || !wildcardMatch("a*c", "abbc") || !wildcardMatch("*", "x/y:z") {
		t.Fatal("wildcard semantics")
	}
}

func TestDailyRequestLimit(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "limited", RPD: 2})
	for i := 0; i < 2; i++ {
		if code, _ := h.do("GET", "/api/tags", tok, ""); code != 200 {
			t.Fatalf("request %d: got %d", i+1, code)
		}
		h.lastUsage()
	}
	code, body := h.do("GET", "/api/tags", tok, "")
	if code != 429 || !strings.Contains(body, "daily request limit") {
		t.Fatalf("third request: got %d %s", code, body)
	}
}

func TestDailyTokenLimit(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "tokens", TPD: 30})
	if code, _ := h.do("POST", "/api/chat", tok, `{"model":"llama3.2"}`); code != 200 { // uses 29 tokens
		t.Fatal("first chat should pass")
	}
	h.lastUsage()
	if code, _ := h.do("POST", "/api/chat", tok, `{"model":"llama3.2","stream":false}`); code != 200 { // 29 < 30, passes, uses 18
		t.Fatal("second chat should pass: still under the limit when it started")
	}
	time.Sleep(50 * time.Millisecond)
	code, body := h.do("POST", "/api/chat", tok, `{"model":"llama3.2"}`)
	if code != 429 || !strings.Contains(body, "daily token limit") {
		t.Fatalf("third chat: got %d %s", code, body)
	}
}

func TestPerMinuteLimit(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "fast", RPM: 1})
	if code, _ := h.do("GET", "/api/tags", tok, ""); code != 200 {
		t.Fatal("first request should pass")
	}
	if code, _ := h.do("GET", "/api/tags", tok, ""); code != 429 {
		t.Fatal("second request in the same minute should be 429")
	}
	l := &rpmLimiter{hits: map[int64][]time.Time{}}
	t0 := time.Now()
	if !l.Allow(1, 1, t0) || l.Allow(1, 1, t0.Add(30*time.Second)) || !l.Allow(1, 1, t0.Add(61*time.Second)) {
		t.Fatal("sliding window")
	}
}

func TestUpstreamDown(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // nothing listens here now
	g, _ := NewGuard(st, "http://"+addr, "")
	tok, _ := st.CreateKey(Key{Name: "a"})
	req := httptest.NewRequest("GET", "/api/tags", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 502 || !strings.Contains(rec.Body.String(), "not reachable") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestDashboardAndMetricsNeedPassword(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "alice", RPD: 100})
	h.do("POST", "/api/chat", tok, `{"model":"llama3.2"}`)
	h.lastUsage()
	for _, p := range []string{"/guard", "/metrics"} {
		resp, _ := http.Get(h.srv.URL + p)
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("%s without password: %d", p, resp.StatusCode)
		}
		// a normal API key must not open the dashboard either
		if code, _ := h.do("GET", p, tok, ""); code != 401 {
			t.Fatalf("%s with API key: %d", p, code)
		}
	}
	get := func(p string) string {
		req, _ := http.NewRequest("GET", h.srv.URL+p, nil)
		req.SetBasicAuth("admin", "s3cret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
		return string(b)
	}
	if html := get("/guard"); !strings.Contains(html, "alice") || !strings.Contains(html, "llama3.2") {
		t.Fatal("dashboard missing key or model")
	}
	if m := get("/metrics"); !strings.Contains(m, `ollama_guard_tokens_total{key="alice",model="llama3.2",type="prompt"} 26`) {
		t.Fatalf("metrics:\n%s", m)
	}
	var u struct {
		Keys []struct {
			Name        string `json:"name"`
			TokensToday int64  `json:"tokens_today"`
		} `json:"keys"`
	}
	json.Unmarshal([]byte(get("/guard/api/usage")), &u)
	if len(u.Keys) != 1 || u.Keys[0].TokensToday != 29 {
		t.Fatalf("usage json: %+v", u)
	}
}

func TestUsageBodyHandlesSplitAndHugeLines(t *testing.T) {
	var got tokenUsage
	src := `{"done":false}` + "\n" + `{"done":true,"prompt_eval_count":5,"eval_count":9}`
	b := newUsageBody(io.NopCloser(&slowReader{data: []byte(src), n: 3}), func(u tokenUsage) { got = u })
	out, _ := io.ReadAll(b)
	b.Close()
	if string(out) != src || got != (tokenUsage{5, 9}) {
		t.Fatalf("split reads: out=%q usage=%+v", out, got)
	}
	huge := bytes.Repeat([]byte("x"), maxScanLine+10)
	b = newUsageBody(io.NopCloser(bytes.NewReader(append(append(huge, '\n'), []byte(`{"eval_count":4,"prompt_eval_count":1}`)...))), func(u tokenUsage) { got = u })
	io.Copy(io.Discard, b)
	b.Close()
	if got != (tokenUsage{1, 4}) {
		t.Fatalf("after huge line: %+v", got)
	}
}

type slowReader struct {
	data []byte
	n    int
}

func (s *slowReader) Read(p []byte) (int, error) {
	if len(s.data) == 0 {
		return 0, io.EOF
	}
	k := s.n
	if k > len(s.data) {
		k = len(s.data)
	}
	if k > len(p) {
		k = len(p)
	}
	copy(p, s.data[:k])
	s.data = s.data[k:]
	return k, nil
}

func TestClassifyIP(t *testing.T) {
	cases := map[string]string{"192.168.1.5": "lan", "10.0.0.2": "lan", "100.101.5.6": "vpn", "8.8.8.8": "public", "172.20.1.1": "lan"}
	for ip, want := range cases {
		if got := classifyIP(net.ParseIP(ip)); got != want {
			t.Errorf("%s: got %s want %s", ip, got, want)
		}
	}
}

func TestFmtInt(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -4200: "-4,200"} {
		if got := fmtInt(n); got != want {
			t.Errorf("%d: %s", n, got)
		}
	}
}
