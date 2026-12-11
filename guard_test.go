package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
		io.WriteString(w, `{"models":[{"name":"llama3.2:latest","model":"llama3.2:latest"},{"name":"qwen2.5:7b","model":"qwen2.5:7b"}]}`)
	case "/v1/models":
		io.WriteString(w, `{"object":"list","data":[{"id":"llama3.2:latest","object":"model"},{"id":"qwen2.5:7b","object":"model"}]}`)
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
		// Like Ollama: the usage chunk is only sent when the client asks for it.
		var req struct {
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")
		fl.Flush()
		if req.StreamOptions.IncludeUsage {
			io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":2,\"total_tokens\":42}}\n\n")
		}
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
	g, err := NewGuard(st, up.URL, hashToken("s3cret"))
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
	if code, _ := h.do("GET", "/api/tags", "", ""); code != 403 {
		t.Fatalf("no key: got %d, want 403", code)
	}
	if code, _ := h.do("GET", "/api/tags", "og_nope", ""); code != 403 {
		t.Fatalf("bad key: got %d, want 403", code)
	}
	tok := h.key(Key{Name: "bob"})
	h.store.RevokeKey("bob")
	if code, _ := h.do("GET", "/api/tags", tok, ""); code != 403 {
		t.Fatalf("revoked key: got %d, want 403", code)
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
	// The client did not ask for usage: the guard asks Ollama for it (to count
	// tokens) and removes the extra chunk before the client sees it.
	code, body := h.do("POST", "/v1/chat/completions", tok, `{"model":"llama3.2","stream":true}`)
	if code != 200 || !strings.Contains(body, "[DONE]") || !strings.Contains(body, `"content":"Hi"`) || strings.Contains(body, "usage") {
		t.Fatalf("openai stream: %d %s", code, body)
	}
	if u := h.lastUsage(); u.PromptTokens != 40 || u.CompletionTokens != 2 || u.Path != "/v1/chat/completions" {
		t.Fatalf("openai usage: %+v", u)
	}
	// A client that asks for usage gets it.
	_, body = h.do("POST", "/v1/chat/completions", tok, `{"model":"llama3.2","stream":true,"stream_options":{"include_usage":true}}`)
	if !strings.Contains(body, `"usage"`) {
		t.Fatalf("client asked for usage but did not get it: %s", body)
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
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for p, want := range map[string]int{"/guard": 303, "/metrics": 401, "/guard/api/usage": 401} {
		resp, err := noRedirect.Get(h.srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s without password: %d, want %d", p, resp.StatusCode, want)
		}
		// a normal API key must not open the dashboard either
		req, _ := http.NewRequest("GET", h.srv.URL+p, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, _ = noRedirect.Do(req)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s with API key: %d", p, resp.StatusCode)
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

func TestModelListsAreFiltered(t *testing.T) {
	h := newHarness(t)
	limited := h.key(Key{Name: "kid", Models: []string{"llama3*"}})
	open := h.key(Key{Name: "dad"})
	_, body := h.do("GET", "/api/tags", limited, "")
	if !strings.Contains(body, "llama3.2") || strings.Contains(body, "qwen") {
		t.Fatalf("/api/tags for limited key: %s", body)
	}
	_, body = h.do("GET", "/v1/models", limited, "")
	if !strings.Contains(body, "llama3.2") || strings.Contains(body, "qwen") || !strings.Contains(body, `"object":"list"`) {
		t.Fatalf("/v1/models for limited key: %s", body)
	}
	if _, body = h.do("GET", "/api/tags", open, ""); !strings.Contains(body, "qwen") {
		t.Fatalf("unrestricted key should see all models: %s", body)
	}
}

func TestBootstrapCreatesAdminKeyAndPasswordOnce(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fr, err := bootstrap(st, "")
	if err != nil || !strings.HasPrefix(fr.AdminKey, "og_") || len(fr.Password) != 14 {
		t.Fatalf("first run: %+v %v", fr, err)
	}
	k, _ := st.KeyByToken(fr.AdminKey)
	if k == nil || !k.Admin {
		t.Fatal("first key should be an admin key")
	}
	if h, _ := st.Setting(settingAdminHash); h != hashToken(fr.Password) {
		t.Fatal("password hash not stored")
	}
	again, err := bootstrap(st, "")
	if err != nil || again.AdminKey != "" || again.Password != "" {
		t.Fatalf("second run must not create secrets: %+v", again)
	}
	st.RevokeKey("admin")
	if again, _ = bootstrap(st, ""); again.AdminKey != "" {
		t.Fatal("revoking every key must not silently mint a new admin key")
	}
}

func TestDashboardUsesStoredPassword(t *testing.T) {
	h := newHarness(t)
	h.guard.adminHash = "" // fall back to the password stored by bootstrap/reset-password
	h.store.SetSetting(settingAdminHash, hashToken("from-db"))
	req, _ := http.NewRequest("GET", h.srv.URL+"/guard", nil)
	req.SetBasicAuth("admin", "from-db")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("stored password: %d", resp.StatusCode)
	}
}

func (h *harness) adminForm(path string, vals url.Values, origin string) (int, string) {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.srv.URL+path, strings.NewReader(vals.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("admin", "s3cret")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestDashboardCreatesAndRevokesKeys(t *testing.T) {
	h := newHarness(t)
	vals := url.Values{"csrf": {h.guard.csrf}, "name": {"alice"}, "rpd": {"1,000"}, "tpd": {"200k"}, "models": {"llama3*, qwen2.5:7b"}}
	code, _ := h.adminForm("/guard/keys", vals, "")
	if code != 303 {
		t.Fatalf("create should redirect: %d", code)
	}
	page := h.adminCreate(vals)
	if !strings.Contains(page, "Copy it now") {
		t.Fatal("created key not shown after redirect")
	}
	i := strings.Index(page, `id="tok">`)
	token := page[i+len(`id="tok">`) : i+len(`id="tok">`)+43]
	k, _ := h.store.KeyByToken(token)
	if k == nil || k.RPD != 1000 || k.TPD != 200000 || len(k.Models) != 2 || k.Admin {
		t.Fatalf("created key: %+v (token %q)", k, token)
	}
	if code, _ := h.do("GET", "/api/tags", token, ""); code != 200 {
		t.Fatal("new key should work right away")
	}
	if code, _ := h.adminForm("/guard/keys/revoke", url.Values{"csrf": {h.guard.csrf}, "name": {"alice-2"}}, ""); code != 303 {
		t.Fatalf("revoke: %d", code)
	}
	if code, _ := h.do("GET", "/api/tags", token, ""); code != 403 {
		t.Fatal("revoked key should stop working")
	}
}

func TestDashboardFormsRejectCSRF(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.adminForm("/guard/keys", url.Values{"name": {"evil"}}, ""); code != 403 {
		t.Fatalf("missing csrf token: %d", code)
	}
	if code, _ := h.adminForm("/guard/keys", url.Values{"csrf": {h.guard.csrf}, "name": {"evil"}}, "https://evil.example"); code != 403 {
		t.Fatalf("foreign origin: %d", code)
	}
	if n, _ := h.store.TotalKeys(); n != 0 {
		t.Fatal("no key should have been created")
	}
	code, page := h.adminForm("/guard/keys", url.Values{"csrf": {h.guard.csrf}, "name": {"bob"}, "rpd": {"lots"}}, "")
	if code != 400 || !strings.Contains(page, "Requests per day") || !strings.Contains(page, `value="bob"`) {
		t.Fatalf("bad limit should re-show the form with an error: %d", code)
	}
}

func TestParseLimit(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "500": 500, "1,000": 1000, "200k": 200000, "1.5m": 1500000, " 20 K ": 20000} {
		if got, err := parseLimit(in); err != nil || got != want {
			t.Errorf("%q: %d %v", in, got, err)
		}
	}
	if _, err := parseLimit("-5"); err == nil {
		t.Error("negative should fail")
	}
}

func TestRevokedNameCanBeReused(t *testing.T) {
	h := newHarness(t)
	old := h.key(Key{Name: "alice"})
	h.do("GET", "/api/tags", old, "")
	h.lastUsage()
	h.store.RevokeKey("alice")
	fresh := h.key(Key{Name: "alice"}) // must not fail with "already exists"
	if code, _ := h.do("GET", "/api/tags", fresh, ""); code != 200 {
		t.Fatal("new alice key should work")
	}
	if code, _ := h.do("GET", "/api/tags", old, ""); code != 403 {
		t.Fatal("old alice key must stay revoked")
	}
	if _, err := h.store.CreateKey(Key{Name: "alice"}); err != ErrKeyExists {
		t.Fatalf("an active name is still unique: %v", err)
	}
}

func TestPruneUsage(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "p"})
	h.do("GET", "/api/tags", tok, "")
	h.lastUsage()
	h.store.LogUsage(UsageRow{TS: time.Now().AddDate(0, 0, -100), KeyID: 1, Method: "GET", Path: "/api/tags"})
	n, err := h.store.PruneUsage(time.Now().AddDate(0, 0, -90))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if rows, _ := h.store.RecentUsage(10); len(rows) != 1 {
		t.Fatalf("recent row should survive, have %d", len(rows))
	}
}

func TestOptionsPreflightNeedsNoKey(t *testing.T) {
	h := newHarness(t)
	if code, _ := h.do("OPTIONS", "/api/chat", "", ""); code == 401 {
		t.Fatal("CORS preflight must not need a key")
	}
}

func TestRetryAfterOnLimits(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "r", RPM: 1})
	h.do("GET", "/api/tags", tok, "")
	req, _ := http.NewRequest("GET", h.srv.URL+"/api/tags", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "60" {
		t.Fatalf("got %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if s := secondsUntilReset(time.Date(2026, 1, 1, 23, 59, 0, 0, time.UTC)); s != "61" {
		t.Fatalf("seconds until reset: %s", s)
	}
}

func TestSSEStripperKeepsStreaming(t *testing.T) {
	src := "data: {\"choices\":[{\"delta\":{}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1}}\n\n" +
		"data: [DONE]\n\n"
	s := &sseUsageStripper{src: io.NopCloser(&slowReader{data: []byte(src), n: 7})}
	out, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	want := "data: {\"choices\":[{\"delta\":{}}]}\n\ndata: [DONE]\n\n"
	if string(out) != want {
		t.Fatalf("got %q", out)
	}
}

func TestEditKeyKeepsTheSameSecret(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "alice", RPD: 1})
	h.do("GET", "/api/tags", tok, "")
	h.lastUsage()
	if code, _ := h.do("GET", "/api/tags", tok, ""); code != 429 {
		t.Fatal("limit of 1 should block the second request")
	}
	vals := url.Values{"csrf": {h.guard.csrf}, "name": {"alice"}, "rpd": {"100"}, "models": {"llama3*"}}
	if code, _ := h.adminForm("/guard/keys/edit", vals, ""); code != 303 {
		t.Fatalf("edit: %d", code)
	}
	if code, _ := h.do("GET", "/api/tags", tok, ""); code != 200 {
		t.Fatal("same key should work again after raising the limit")
	}
	k, _ := h.store.KeyByName("alice")
	if k.RPD != 100 || len(k.Models) != 1 {
		t.Fatalf("edited key: %+v", k)
	}
	code, page := h.adminForm("/guard/keys/edit", url.Values{"csrf": {h.guard.csrf}, "name": {"ghost"}}, "")
	if code != 400 || !strings.Contains(page, "no active key") {
		t.Fatalf("editing a missing key: %d", code)
	}
}

func TestExpiredKeyIsRefused(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "temp", ExpiresAt: time.Now().Add(time.Hour)})
	if code, _ := h.do("GET", "/api/tags", tok, ""); code != 200 {
		t.Fatal("key should work before it expires")
	}
	h.lastUsage() // let the first request finish before changing the clock
	time.Sleep(20 * time.Millisecond)
	h.guard.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	code, body := h.do("GET", "/api/tags", tok, "")
	if code != 403 || !strings.Contains(body, "expired") {
		t.Fatalf("after expiry: %d %s", code, body)
	}
}

func TestParseExpiry(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Time{
		"":           {},
		"never":      {},
		"12h":        now.Add(12 * time.Hour),
		"7d":         now.AddDate(0, 0, 7),
		"2w":         now.AddDate(0, 0, 14),
		"2027-01-31": time.Date(2027, 1, 31, 23, 59, 59, 0, time.UTC),
	}
	for in, want := range cases {
		if got, err := parseExpiry(in, now); err != nil || !got.Equal(want) {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	if _, err := parseExpiry("soon", now); err == nil {
		t.Error("garbage should fail")
	}
}

func TestOldDatabaseIsUpgraded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// the v0.1 keys table, without expires_at
	if _, err := db.Exec(`CREATE TABLE keys (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, prefix TEXT NOT NULL,
		hash TEXT NOT NULL UNIQUE, rpd INTEGER NOT NULL DEFAULT 0, tpd INTEGER NOT NULL DEFAULT 0, rpm INTEGER NOT NULL DEFAULT 0,
		models TEXT NOT NULL DEFAULT '', admin INTEGER NOT NULL DEFAULT 0, revoked INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
		INSERT INTO keys (name, prefix, hash, created_at) VALUES ('old', 'og_x', '` + hashToken("og_old") + `', 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	k, err := st.KeyByToken("og_old")
	if err != nil || k == nil || !k.ExpiresAt.IsZero() {
		t.Fatalf("old key after upgrade: %+v %v", k, err)
	}
}

// adminCreate posts the create form and follows the redirect like a
// browser, returning the page that shows the new key. A second visit to the
// same page must not show the key again.
func (h *harness) adminCreate(vals url.Values) string {
	h.t.Helper()
	v := url.Values{}
	for k, vs := range vals {
		v[k] = vs
	}
	v.Set("name", vals.Get("name")+"-2")
	req, _ := http.NewRequest("POST", h.srv.URL+"/guard/keys", strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("admin", "s3cret")
	client := &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		r.SetBasicAuth("admin", "s3cret")
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	again, _ := http.NewRequest("GET", resp.Request.URL.String(), nil)
	again.SetBasicAuth("admin", "s3cret")
	resp2, err := http.DefaultClient.Do(again)
	if err != nil {
		h.t.Fatal(err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if strings.Contains(string(b2), "Copy it now") {
		h.t.Fatal("the new key must be shown only once")
	}
	return string(b)
}

func TestErrorsAreReadableInTerminals(t *testing.T) {
	h := newHarness(t)
	_, body := h.do("GET", "/api/tags", "", "")
	if !strings.Contains(body, "Bearer <key>") {
		t.Fatalf("error should show <key> literally: %s", body)
	}
}

func TestKeyInPathForOllamaCLI(t *testing.T) {
	h := newHarness(t)
	tok := h.key(Key{Name: "cli"})
	code, body := h.do("GET", "/"+tok+"/api/tags", "", "")
	if code != 200 || !strings.Contains(body, "llama3.2") {
		t.Fatalf("key in path: %d %s", code, body)
	}
	h.fake.mu.Lock()
	seen := h.fake.calls[len(h.fake.calls)-1]
	h.fake.mu.Unlock()
	if seen != "GET /api/tags" {
		t.Fatalf("Ollama saw %q, the key must be cut from the path", seen)
	}
	if u := h.lastUsage(); u.Path != "/api/tags" || u.KeyName != "cli" {
		t.Fatalf("usage log: %+v", u)
	}
	// The key is cut before the admin-only check, so it cannot hide the path.
	if code, body := h.do("DELETE", "/"+tok+"/api/delete", "", `{"model":"llama3.2"}`); code != 403 || !strings.Contains(body, "admin") {
		t.Fatalf("delete with a normal key in the path: %d %s", code, body)
	}
	if code, body := h.do("GET", "/"+tok+"/api/../api/delete", "", ""); code != 403 || !strings.Contains(body, "admin") {
		t.Fatalf("dot segments after the key: %d %s", code, body)
	}
	// The CLI's heartbeat goes to /<key>/.
	if code, _ := h.do("HEAD", "/"+tok+"/", "", ""); code != 200 {
		t.Fatalf("heartbeat with key in path: %d", code)
	}
	// A wrong key in the path is refused, not ignored.
	if code, body := h.do("GET", "/og_"+strings.Repeat("0", 40)+"/api/tags", "", ""); code != 403 || !strings.Contains(body, "invalid") {
		t.Fatalf("unknown key in path: %d %s", code, body)
	}
	// Something that only starts like a key is left alone.
	if code, body := h.do("GET", "/og_x/api/tags", "", ""); code != 403 || !strings.Contains(body, "missing") {
		t.Fatalf("not a key: %d %s", code, body)
	}
}

func TestOllamaCLISeesWhyItWasRefused(t *testing.T) {
	h := newHarness(t)
	// The CLI's heartbeat must pass without a key...
	for _, m := range []string{"HEAD", "GET"} {
		if code, _ := h.do(m, "/", "", ""); code != 200 {
			t.Fatalf("%s / without key: %d", m, code)
		}
	}
	// ...so its next call can show this. A 401 would make it say "sign in".
	req, _ := http.NewRequest("POST", h.srv.URL+"/api/show", strings.NewReader(`{"model":"llama3.2"}`))
	req.Header.Set("User-Agent", "ollama/0.40.21 (arm64 darwin) Go/go1.25.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 || !strings.Contains(string(b), "OLLAMA_HOST") {
		t.Fatalf("ollama CLI without key: %d %s", resp.StatusCode, b)
	}
	// OpenAI SDKs expect a 401 for a missing key.
	if code, _ := h.do("GET", "/v1/models", "", ""); code != 401 {
		t.Fatalf("/v1 without key: got %d, want 401", code)
	}
	if n := len(h.fake.calls); n != 0 {
		t.Fatalf("Ollama was called %d times", n)
	}
}
