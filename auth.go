package main

import (
	"crypto/subtle"
	"html/template"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	sessionCookie = "og_session"
	sessionTTL    = 7 * 24 * time.Hour
	maxLoginFails = 5
	lockoutFor    = 10 * time.Minute
)

// loginThrottle slows down password guessing: after maxLoginFails wrong
// passwords from one address, that address must wait lockoutFor.
type loginThrottle struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

func (t *loginThrottle) blocked(ip string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.recent(ip, now)) >= maxLoginFails
}

func (t *loginThrottle) fail(ip string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fails[ip] = append(t.recent(ip, now), now)
}

func (t *loginThrottle) reset(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.fails, ip)
}

// recent must be called with mu held.
func (t *loginThrottle) recent(ip string, now time.Time) []time.Time {
	h := t.fails[ip]
	i := 0
	for i < len(h) && now.Sub(h[i]) > lockoutFor {
		i++
	}
	h = h[i:]
	if len(h) == 0 {
		delete(t.fails, ip)
		return nil
	}
	t.fails[ip] = h
	return h
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (g *Guard) passwordHash() string {
	if g.adminHash != "" {
		return g.adminHash
	}
	h, _ := g.store.Setting(settingAdminHash)
	return h
}

func (g *Guard) checkPassword(pass string) bool {
	h := g.passwordHash()
	return h != "" && subtle.ConstantTimeCompare([]byte(hashToken(pass)), []byte(h)) == 1
}

func (g *Guard) hasSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	ok, err := g.store.SessionValid(hashToken(c.Value), g.now())
	if err != nil {
		log.Printf("session lookup: %v", err)
	}
	return ok
}

// requireAdmin lets the request through with a dashboard session (browser)
// or HTTP Basic auth as user "admin" (Prometheus, scripts).
func (g *Guard) requireAdmin(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	if g.passwordHash() == "" {
		http.Error(w, "dashboard disabled: run 'ollama-guard reset-password' to set a password", http.StatusNotFound)
		return
	}
	if g.hasSession(r) {
		next(w, r)
		return
	}
	ip := clientIP(r)
	if user, pass, ok := r.BasicAuth(); ok {
		if g.logins.blocked(ip, g.now()) {
			http.Error(w, "too many wrong passwords, try again in a few minutes", http.StatusTooManyRequests)
			return
		}
		if user == "admin" && g.checkPassword(pass) {
			g.logins.reset(ip)
			next(w, r)
			return
		}
		g.logins.fail(ip, g.now())
	}
	// Browsers opening the dashboard get the login page; everything else
	// (metrics, JSON, background refresh) gets a plain 401.
	if r.Method == http.MethodGet && r.URL.Path == "/guard" && r.URL.Query().Get("part") == "" {
		http.Redirect(w, r, "/guard/login", http.StatusSeeOther)
		return
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="ollama-guard"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func (g *Guard) serveLogin(w http.ResponseWriter, r *http.Request) {
	if g.passwordHash() == "" {
		http.Error(w, "dashboard disabled: run 'ollama-guard reset-password' to set a password", http.StatusNotFound)
		return
	}
	data := struct{ CSRF, Error string }{CSRF: g.csrf}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		ip := clientIP(r)
		switch {
		case !g.checkForm(w, r):
			return
		case g.logins.blocked(ip, g.now()):
			data.Error, status = "Too many wrong passwords. Wait a few minutes and try again.", http.StatusTooManyRequests
		case !g.checkPassword(r.PostFormValue("password")):
			g.logins.fail(ip, g.now())
			data.Error, status = "Wrong password. Forgot it? Run: ollama-guard reset-password", http.StatusUnauthorized
		default:
			g.logins.reset(ip)
			token, err := randomSecret(32)
			if err == nil {
				err = g.store.CreateSession(hashToken(token), g.now().Add(sessionTTL))
			}
			if err != nil {
				g.dashError(w, err)
				return
			}
			http.SetCookie(w, &http.Cookie{
				Name: sessionCookie, Value: token, Path: "/guard", MaxAge: int(sessionTTL.Seconds()),
				HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
			})
			http.Redirect(w, r, "/guard", http.StatusSeeOther)
			return
		}
	} else if g.hasSession(r) {
		http.Redirect(w, r, "/guard", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	loginTmpl.Execute(w, data)
}

func (g *Guard) serveLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !g.checkForm(w, r) {
		if r.Method != http.MethodPost {
			http.Error(w, "use the Log out button", http.StatusMethodNotAllowed)
		}
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		g.store.DeleteSession(hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/guard", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/guard/login", http.StatusSeeOther)
}

var loginTmpl = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>ollama-guard · log in</title>
<style>
:root{color-scheme:light dark;--fg:#1a1a1a;--muted:#6b6b6b;--line:#e6e6e6;--soft:#f6f6f4;--accent:#2f6fed;--bad:#c62828;--bg:#fff}
@media (prefers-color-scheme:dark){:root{--fg:#ececec;--muted:#9a9a9a;--line:#2e2e2e;--soft:#1c1c1c;--bg:#121212;--accent:#7aa5ff;--bad:#ff6b6b}}
body{font:14px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;color:var(--fg);background:var(--bg);margin:0;display:grid;place-items:center;min-height:100vh}
form{background:var(--soft);border:1px solid var(--line);border-radius:12px;padding:28px;width:min(340px,90vw)}
h1{font-size:20px;margin:0 0 4px}p{color:var(--muted);margin:0 0 18px}
label{display:block;font-size:12px;color:var(--muted)}
input[type=password]{width:100%;box-sizing:border-box;font:inherit;padding:8px 10px;border:1px solid var(--line);border-radius:6px;background:var(--bg);color:var(--fg);margin:4px 0 14px}
button{width:100%;font:inherit;padding:8px;border-radius:6px;border:1px solid var(--accent);background:var(--accent);color:#fff;cursor:pointer}
.err{color:var(--bad);margin:0 0 12px}
</style></head><body>
<form method="post" action="/guard/login">
<h1>ollama-guard</h1><p>Log in to the dashboard</p>
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Password<input type="password" name="password" autofocus required autocomplete="current-password"></label>
<button type="submit">Log in</button>
</form></body></html>`))
