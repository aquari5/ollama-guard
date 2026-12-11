package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Guard is the HTTP handler that sits in front of Ollama.
type Guard struct {
	store     *Store
	upstream  *url.URL
	proxy     *httputil.ReverseProxy
	adminHash string // SHA-256 of the dashboard password; empty disables the dashboard
	csrf      string
	metrics   *Metrics
	limiter   *rpmLimiter
	logins    *loginThrottle
	flash     *flashStore
	counters  *dayCounters
	now       func() time.Time
}

type reqInfo struct {
	key        *Key
	model      string
	method     string
	path       string
	start      time.Time
	stripUsage bool // we asked Ollama for a usage chunk the client did not ask for
}

type ctxKey struct{}

// NewGuard builds the handler. adminHash is hashToken(password) for the
// dashboard and /metrics (user "admin"); empty disables both.
func NewGuard(st *Store, upstream, adminHash string) (*Guard, error) {
	u, err := url.Parse(upstream)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream URL %q (want e.g. http://127.0.0.1:11434)", upstream)
	}
	csrf, err := randomSecret(16)
	if err != nil {
		return nil, err
	}
	g := &Guard{
		store:     st,
		upstream:  u,
		adminHash: adminHash,
		csrf:      csrf,
		metrics:   NewMetrics(),
		limiter:   &rpmLimiter{hits: map[int64][]time.Time{}},
		logins:    &loginThrottle{fails: map[string][]time.Time{}},
		flash:     &flashStore{items: map[string]flashItem{}},
		counters:  newDayCounters(st),
		now:       time.Now,
	}
	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			// Never pass our keys on to Ollama.
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Api-Key")
			// Let the transport negotiate (and transparently undo) compression,
			// so token counts can be read from the response.
			pr.Out.Header.Del("Accept-Encoding")
		},
		FlushInterval:  -1, // stream tokens as they arrive
		ModifyResponse: g.modifyResponse,
		ErrorHandler:   g.errorHandler,
	}
	return g, nil
}

func (g *Guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Normalise the path once so "//api/pull" or "/api/pull/" cannot slip
	// past the checks below, and forward exactly the path we checked.
	r.URL.Path = path.Clean("/" + r.URL.Path)
	r.URL.RawPath = ""
	pathKey := takePathKey(r)

	switch p := r.URL.Path; {
	case p == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		// Ollama's own "is it up?" check. The ollama CLI sends it before
		// every command; answering it lets the CLI go on and show the real
		// reason for a refusal instead of "something went wrong".
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "ollama-guard is running\n")
		return
	case p == "/healthz":
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "ok\n")
		return
	case p == "/metrics":
		g.requireAdmin(w, r, g.serveMetrics)
		return
	case p == "/guard/login":
		g.serveLogin(w, r)
		return
	case p == "/guard/logout":
		g.serveLogout(w, r)
		return
	case p == "/guard" || strings.HasPrefix(p, "/guard/"):
		g.requireAdmin(w, r, g.serveDashboard)
		return
	}
	if r.Method == http.MethodOptions {
		// CORS preflights carry no credentials; they cost Ollama nothing.
		g.proxy.ServeHTTP(w, r)
		return
	}

	token := extractToken(r)
	if token == "" {
		token = pathKey
	}
	if token == "" {
		msg := "missing API key: send the header 'Authorization: Bearer <key>'"
		if strings.HasPrefix(r.UserAgent(), "ollama/") {
			msg = "missing API key: put it in OLLAMA_HOST, e.g. OLLAMA_HOST=http://<host>:11435/<key>"
		}
		g.reject(w, nil, authStatus(r), "missing_key", msg)
		return
	}
	key, err := g.store.KeyByToken(token)
	if err != nil {
		log.Printf("key lookup: %v", err)
		g.reject(w, nil, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	if key == nil || key.Revoked {
		g.reject(w, nil, authStatus(r), "invalid_key", "invalid or revoked API key")
		return
	}
	if key.Expired(g.now()) {
		g.reject(w, key, authStatus(r), "expired_key", "this API key expired on "+key.ExpiresAt.UTC().Format("2006-01-02 15:04")+" UTC")
		return
	}
	if isManagementCall(r) && !key.Admin {
		g.reject(w, key, http.StatusForbidden, "admin_only", "model management (pull, push, create, copy, delete) needs an admin key")
		return
	}
	model, stripUsage, err := inspectBody(r)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			g.reject(w, key, http.StatusRequestEntityTooLarge, "body_too_large", err.Error())
			return
		}
		g.reject(w, key, http.StatusBadRequest, "bad_body", "could not read request body")
		return
	}
	if model != "" && !key.AllowsModel(model) {
		g.reject(w, key, http.StatusForbidden, "model_not_allowed", fmt.Sprintf("this key may not use model %q", model))
		return
	}
	now := g.now()
	if key.RPM > 0 && !g.limiter.Allow(key.ID, key.RPM, now) {
		w.Header().Set("Retry-After", "60")
		g.reject(w, key, http.StatusTooManyRequests, "rate_limit", fmt.Sprintf("rate limit: %d requests per minute", key.RPM))
		return
	}
	if key.RPD > 0 || key.TPD > 0 {
		code, err := g.counters.Reserve(key.ID, now, key.RPD, key.TPD)
		if err != nil {
			log.Printf("usage lookup: %v", err)
			g.reject(w, key, http.StatusInternalServerError, "internal", "internal error")
			return
		}
		switch code {
		case "daily_requests":
			w.Header().Set("Retry-After", secondsUntilReset(now))
			g.reject(w, key, http.StatusTooManyRequests, code, fmt.Sprintf("daily request limit reached (%d); resets at 00:00 UTC", key.RPD))
			return
		case "daily_tokens":
			w.Header().Set("Retry-After", secondsUntilReset(now))
			g.reject(w, key, http.StatusTooManyRequests, code, fmt.Sprintf("daily token limit reached (%d); resets at 00:00 UTC", key.TPD))
			return
		}
	}

	info := &reqInfo{key: key, model: model, method: r.Method, path: r.URL.Path, start: now, stripUsage: stripUsage}
	g.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, info)))
}

// takePathKey accepts a key as the first part of the path, for clients that
// take a base URL but no headers. The ollama CLI is one:
// OLLAMA_HOST=http://host:11435/og_… makes it call /og_…/api/tags. The key
// is cut from the path before anything else looks at it, so the access
// checks, the usage log and Ollama only ever see /api/tags.
func takePathKey(r *http.Request) string {
	rest, ok := strings.CutPrefix(r.URL.Path, "/og_")
	if !ok {
		return ""
	}
	secret, tail, _ := strings.Cut(rest, "/")
	if len(secret) != 40 || strings.Trim(secret, "0123456789abcdefABCDEF") != "" {
		return ""
	}
	r.URL.Path = path.Clean("/" + tail)
	return "og_" + secret
}

// authStatus is the status for a missing, unknown or expired key: 401 on the
// OpenAI-compatible API, where SDKs expect it, and 403 elsewhere, because the
// ollama CLI reads any 401 as "sign in to ollama.com" and hides our message.
func authStatus(r *http.Request) int {
	if r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/") {
		return http.StatusUnauthorized
	}
	return http.StatusForbidden
}

func extractToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if scheme, tok, ok := strings.Cut(h, " "); ok && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(tok)
		}
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

// isManagementCall reports Ollama endpoints that change which models exist
// on the machine. Anyone who finds an open Ollama can call these, so they
// are reserved for admin keys.
func isManagementCall(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/pull", "/api/push", "/api/create", "/api/copy", "/api/delete":
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/api/blobs/")
}

const maxRequestBody = 64 << 20

var errBodyTooLarge = fmt.Errorf("request body larger than %d MB", maxRequestBody>>20)

// inspectBody reads the JSON body (and puts it back) to find which model the
// request is for: Ollama uses "model", some older endpoints "name".
//
// For streaming OpenAI-style requests it also asks Ollama to append a usage
// chunk (stream_options.include_usage), because without it streamed answers
// carry no token counts. stripUsage reports that the client did not ask for
// that chunk, so it is removed again before the response reaches the client.
func inspectBody(r *http.Request) (model string, stripUsage bool, err error) {
	if r.Body == nil || r.Body == http.NoBody || r.Method == http.MethodGet || r.Method == http.MethodHead ||
		strings.HasPrefix(r.URL.Path, "/api/blobs/") {
		return "", false, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	r.Body.Close()
	if err != nil {
		return "", false, err
	}
	if len(data) > maxRequestBody {
		return "", false, errBodyTooLarge
	}
	defer func() {
		r.Body = io.NopCloser(bytes.NewReader(data))
		r.ContentLength = int64(len(data))
	}()
	var m struct {
		Model         string `json:"model"`
		Name          string `json:"name"`
		Stream        bool   `json:"stream"`
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if json.Unmarshal(data, &m) != nil {
		return "", false, nil
	}
	model = m.Model
	if model == "" {
		model = m.Name
	}
	if m.Stream && (m.StreamOptions == nil || !m.StreamOptions.IncludeUsage) &&
		(r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/completions") {
		var doc map[string]json.RawMessage
		if json.Unmarshal(data, &doc) == nil {
			doc["stream_options"] = json.RawMessage(`{"include_usage":true}`)
			if b, err := json.Marshal(doc); err == nil {
				data, stripUsage = b, true
			}
		}
	}
	return model, stripUsage, nil
}

// secondsUntilReset is the Retry-After value for daily limits.
func secondsUntilReset(now time.Time) string {
	return strconv.Itoa(int(dayStart(now).Add(24*time.Hour).Sub(now).Seconds()) + 1)
}

func (g *Guard) modifyResponse(resp *http.Response) error {
	info, _ := resp.Request.Context().Value(ctxKey{}).(*reqInfo)
	if info == nil {
		return nil
	}
	if len(info.key.Models) > 0 && resp.StatusCode == http.StatusOK &&
		(info.path == "/api/tags" || info.path == "/api/ps" || info.path == "/v1/models") {
		if err := filterModelList(resp, info.key); err != nil {
			log.Printf("filter model list: %v", err)
		}
	}
	status := resp.StatusCode
	var body io.ReadCloser = newUsageBody(resp.Body, func(u tokenUsage) { g.record(info, status, u) })
	if info.stripUsage {
		body = &sseUsageStripper{src: body}
	}
	resp.Body = body
	return nil
}

// filterModelList hides models a key may not use from Ollama's model lists
// (/api/tags, /api/ps) and the OpenAI-style /v1/models, so apps such as
// Open WebUI only offer what will actually work.
func filterModelList(resp *http.Response, k *Key) error {
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	resp.Body.Close()
	out := data
	defer func() {
		resp.Body = io.NopCloser(bytes.NewReader(out))
		resp.ContentLength = int64(len(out))
		resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	}()
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	changed := false
	for _, field := range []string{"models", "data"} {
		raw, ok := doc[field]
		if !ok {
			continue
		}
		var items []map[string]json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			continue
		}
		kept := make([]map[string]json.RawMessage, 0, len(items))
		for _, it := range items {
			name := ""
			for _, f := range []string{"name", "model", "id"} {
				var s string
				if v, ok := it[f]; ok && json.Unmarshal(v, &s) == nil && s != "" {
					name = s
					break
				}
			}
			if name == "" || k.AllowsModel(name) {
				kept = append(kept, it)
			}
		}
		if doc[field], err = json.Marshal(kept); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		if b, err := json.Marshal(doc); err == nil {
			out = b
		}
	}
	return nil
}

func (g *Guard) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	info, _ := r.Context().Value(ctxKey{}).(*reqInfo)
	if errors.Is(err, context.Canceled) {
		if info != nil {
			g.record(info, 499, tokenUsage{}) // client went away
		}
		return
	}
	log.Printf("upstream error: %v", err)
	if info != nil {
		g.record(info, http.StatusBadGateway, tokenUsage{})
	}
	writeJSONError(w, http.StatusBadGateway, "upstream_unreachable", "Ollama is not reachable at "+g.upstream.String())
}

func (g *Guard) record(info *reqInfo, status int, u tokenUsage) {
	dur := g.now().Sub(info.start)
	if err := g.store.LogUsage(UsageRow{
		TS: info.start, KeyID: info.key.ID, Method: info.method, Path: info.path, Model: info.model,
		Status: status, PromptTokens: u.Prompt, CompletionTokens: u.Completion, DurationMS: dur.Milliseconds(),
	}); err != nil {
		log.Printf("usage log: %v", err)
	}
	g.counters.AddTokens(info.key.ID, info.start, u.Prompt+u.Completion)
	g.metrics.Observe(info.key.Name, info.model, status, u, dur)
}

func (g *Guard) reject(w http.ResponseWriter, key *Key, status int, code, msg string) {
	name := ""
	if key != nil {
		name = key.Name
	}
	g.metrics.Reject(name, code)
	writeJSONError(w, status, code, msg)
}

// writeJSONError uses Ollama's error shape ({"error": "..."}) so existing
// Ollama clients show the message.
func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // show "<key>", not "\u003ckey\u003e", in terminals
	enc.Encode(map[string]string{"error": msg, "code": code})
}

// rpmLimiter is a sliding one-minute window per key, kept in memory.
type rpmLimiter struct {
	mu   sync.Mutex
	hits map[int64][]time.Time
}

func (l *rpmLimiter) Allow(id, limit int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-time.Minute)
	h := l.hits[id]
	i := 0
	for i < len(h) && !h[i].After(cut) {
		i++
	}
	h = h[i:]
	if int64(len(h)) >= limit {
		l.hits[id] = h
		return false
	}
	l.hits[id] = append(h, now)
	return true
}
