package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// Guard is the HTTP handler that sits in front of Ollama.
type Guard struct {
	store         *Store
	upstream      *url.URL
	proxy         *httputil.ReverseProxy
	adminPassword string
	metrics       *Metrics
	limiter       *rpmLimiter
	now           func() time.Time
}

type reqInfo struct {
	key    *Key
	model  string
	method string
	path   string
	start  time.Time
}

type ctxKey struct{}

func NewGuard(st *Store, upstream, adminPassword string) (*Guard, error) {
	u, err := url.Parse(upstream)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream URL %q (want e.g. http://127.0.0.1:11434)", upstream)
	}
	g := &Guard{
		store:         st,
		upstream:      u,
		adminPassword: adminPassword,
		metrics:       NewMetrics(),
		limiter:       &rpmLimiter{hits: map[int64][]time.Time{}},
		now:           time.Now,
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

	switch p := r.URL.Path; {
	case p == "/healthz":
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "ok\n")
		return
	case p == "/metrics":
		g.requireAdmin(w, r, g.serveMetrics)
		return
	case p == "/guard" || strings.HasPrefix(p, "/guard/"):
		g.requireAdmin(w, r, g.serveDashboard)
		return
	}

	token := extractToken(r)
	if token == "" {
		g.reject(w, nil, http.StatusUnauthorized, "missing_key", "missing API key: send the header 'Authorization: Bearer <key>'")
		return
	}
	key, err := g.store.KeyByToken(token)
	if err != nil {
		log.Printf("key lookup: %v", err)
		g.reject(w, nil, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	if key == nil || key.Revoked {
		g.reject(w, nil, http.StatusUnauthorized, "invalid_key", "invalid or revoked API key")
		return
	}
	if isManagementCall(r) && !key.Admin {
		g.reject(w, key, http.StatusForbidden, "admin_only", "model management (pull, push, create, copy, delete) needs an admin key")
		return
	}
	model, err := extractModel(r)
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
	if key.RPD > 0 || key.TPD > 0 {
		reqs, tokens, err := g.store.UsageSince(key.ID, dayStart(now))
		if err != nil {
			log.Printf("usage lookup: %v", err)
			g.reject(w, key, http.StatusInternalServerError, "internal", "internal error")
			return
		}
		if key.RPD > 0 && reqs >= key.RPD {
			g.reject(w, key, http.StatusTooManyRequests, "daily_requests", fmt.Sprintf("daily request limit reached (%d); resets at 00:00 UTC", key.RPD))
			return
		}
		if key.TPD > 0 && tokens >= key.TPD {
			g.reject(w, key, http.StatusTooManyRequests, "daily_tokens", fmt.Sprintf("daily token limit reached (%d); resets at 00:00 UTC", key.TPD))
			return
		}
	}
	if key.RPM > 0 && !g.limiter.Allow(key.ID, key.RPM, now) {
		g.reject(w, key, http.StatusTooManyRequests, "rate_limit", fmt.Sprintf("rate limit: %d requests per minute", key.RPM))
		return
	}

	info := &reqInfo{key: key, model: model, method: r.Method, path: r.URL.Path, start: now}
	g.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, info)))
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

// extractModel reads the JSON body (and puts it back) to find which model
// the request is for. Ollama uses "model"; some older endpoints use "name".
func extractModel(r *http.Request) (string, error) {
	if r.Body == nil || r.Body == http.NoBody || r.Method == http.MethodGet || r.Method == http.MethodHead ||
		strings.HasPrefix(r.URL.Path, "/api/blobs/") {
		return "", nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	r.Body.Close()
	if err != nil {
		return "", err
	}
	if len(data) > maxRequestBody {
		return "", errBodyTooLarge
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	r.ContentLength = int64(len(data))
	var m struct {
		Model string `json:"model"`
		Name  string `json:"name"`
	}
	if json.Unmarshal(data, &m) != nil {
		return "", nil
	}
	if m.Model != "" {
		return m.Model, nil
	}
	return m.Name, nil
}

func (g *Guard) modifyResponse(resp *http.Response) error {
	info, _ := resp.Request.Context().Value(ctxKey{}).(*reqInfo)
	if info == nil {
		return nil
	}
	status := resp.StatusCode
	resp.Body = newUsageBody(resp.Body, func(u tokenUsage) { g.record(info, status, u) })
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
	json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
}

func (g *Guard) requireAdmin(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	if g.adminPassword == "" {
		http.Error(w, "dashboard disabled: start ollama-guard with --admin-password (or OLLAMA_GUARD_ADMIN_PASSWORD)", http.StatusNotFound)
		return
	}
	user, pass, ok := r.BasicAuth()
	if !ok || user != "admin" || subtle.ConstantTimeCompare([]byte(pass), []byte(g.adminPassword)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="ollama-guard"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	next(w, r)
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
