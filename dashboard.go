package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type keyView struct {
	*Key
	ReqsToday   int64
	TokensToday int64
	LastUsed    time.Time
}

type newKeyView struct{ Name, Token string }

type dashboardData struct {
	Now           time.Time
	Upstream      string
	OllamaVersion string // empty when Ollama does not answer
	Installed     []string
	ExampleModel  string // a model to use in copy-paste snippets
	BaseURL       string
	CSRF          string
	Keys          []keyView
	Chart         usageChart
	Recent        []UsageRow
	NewKey        *newKeyView // shown once, right after creating a key
	Editing       string      // name of the key being edited, if any
	Saved         string      // name of a key just saved
	Error         string
	Form          map[string]string // previous form values after an error
}

func (g *Guard) dashboardData(r *http.Request, withOllama bool) (*dashboardData, error) {
	keys, err := g.store.ListKeys()
	if err != nil {
		return nil, err
	}
	last, err := g.store.LastUsed()
	if err != nil {
		return nil, err
	}
	start := dayStart(g.now())
	d := &dashboardData{Now: g.now(), Upstream: g.upstream.String(), CSRF: g.csrf, BaseURL: baseURL(r), Form: map[string]string{}}
	for _, k := range keys {
		reqs, toks, err := g.store.UsageSince(k.ID, start)
		if err != nil {
			return nil, err
		}
		d.Keys = append(d.Keys, keyView{Key: k, ReqsToday: reqs, TokensToday: toks, LastUsed: last[k.ID]})
	}
	if d.Recent, err = g.store.RecentUsage(50); err != nil {
		return nil, err
	}
	days, err := g.store.DailyUsage(g.now(), 14)
	if err != nil {
		return nil, err
	}
	d.Chart = buildChart(days, g.now())
	d.ExampleModel = "llama3.2"
	if withOllama {
		d.OllamaVersion, d.Installed = g.ollamaInfo()
		if len(d.Installed) > 0 {
			d.ExampleModel = d.Installed[0]
		}
	}
	return d, nil
}

// baseURL is how the browser reached us, used to fill in copy-paste snippets.
func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (g *Guard) ollamaInfo() (version string, models []string) {
	c := &http.Client{Timeout: 1500 * time.Millisecond}
	base := strings.TrimRight(g.upstream.String(), "/")
	resp, err := c.Get(base + "/api/version")
	if err != nil {
		return "", nil
	}
	var v struct{ Version string }
	json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	version = v.Version
	if version == "" {
		version = "?"
	}
	if resp, err = c.Get(base + "/api/tags"); err == nil {
		var t struct{ Models []struct{ Name string } }
		json.NewDecoder(resp.Body).Decode(&t)
		resp.Body.Close()
		for _, m := range t.Models {
			models = append(models, strings.TrimSuffix(m.Name, ":latest"))
		}
	}
	return version, models
}

func (g *Guard) serveDashboard(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/guard/api/usage":
		g.serveUsageJSON(w, r)
	case r.URL.Path == "/guard/keys" && r.Method == http.MethodPost:
		g.dashCreateKey(w, r)
	case r.URL.Path == "/guard/keys/edit" && r.Method == http.MethodPost:
		g.dashEditKey(w, r)
	case r.URL.Path == "/guard/keys/revoke" && r.Method == http.MethodPost:
		g.dashRevokeKey(w, r)
	case r.URL.Path == "/guard":
		q := r.URL.Query()
		d, err := g.dashboardData(r, q.Get("part") == "")
		if err != nil {
			g.dashError(w, err)
			return
		}
		d.Saved = q.Get("saved")
		if id := q.Get("created"); id != "" {
			d.NewKey = g.flash.take(id, g.now())
		}
		if name := q.Get("edit"); name != "" {
			k, err := g.store.KeyByName(name)
			if err != nil {
				g.dashError(w, err)
				return
			}
			if k != nil {
				d.Editing = k.Name
				d.Form = keyForm(k)
			}
		}
		g.renderDashboard(w, r, d)
	default:
		http.NotFound(w, r)
	}
}

func (g *Guard) renderDashboard(w http.ResponseWriter, r *http.Request, d *dashboardData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store") // a new key may be on the page
	w.Header().Set("X-Frame-Options", "DENY")
	name := "page"
	if p := r.URL.Query().Get("part"); p == "keys" || p == "recent" || p == "chart" {
		name = p
	}
	if err := dashboardTmpl.ExecuteTemplate(w, name, d); err != nil {
		log.Printf("dashboard template: %v", err)
	}
}

func (g *Guard) dashError(w http.ResponseWriter, err error) {
	log.Printf("dashboard: %v", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// checkForm parses a dashboard form and rejects cross-site submissions:
// the browser sends Basic auth automatically, so a CSRF token is required.
func (g *Guard) checkForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(g.csrf)) != 1 {
		http.Error(w, "form expired, reload the page and try again", http.StatusForbidden)
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		if u, err := url.Parse(o); err != nil || u.Host != r.Host {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return false
		}
	}
	return true
}

// parseKeyForm reads the create/edit key form. Empty limits mean unlimited.
func parseKeyForm(r *http.Request, now time.Time) (Key, map[string]string, []string) {
	form := map[string]string{}
	for _, f := range []string{"name", "rpd", "tpd", "rpm", "models", "admin", "expires"} {
		form[f] = strings.TrimSpace(r.PostFormValue(f))
	}
	k := Key{Name: form["name"], Admin: form["admin"] != "", Models: splitModels(form["models"])}
	var errs []string
	for _, l := range []struct {
		field, label string
		dst          *int64
	}{{"rpd", "Requests per day", &k.RPD}, {"tpd", "Tokens per day", &k.TPD}, {"rpm", "Requests per minute", &k.RPM}} {
		v, err := parseLimit(form[l.field])
		if err != nil {
			errs = append(errs, l.label+": "+err.Error())
		}
		*l.dst = v
	}
	t, err := parseExpiry(form["expires"], now)
	if err != nil {
		errs = append(errs, "Expires: "+err.Error())
	}
	k.ExpiresAt = t
	return k, form, errs
}

func (g *Guard) dashCreateKey(w http.ResponseWriter, r *http.Request) {
	if !g.checkForm(w, r) {
		return
	}
	k, form, errs := parseKeyForm(r, g.now())
	var token string
	if len(errs) == 0 {
		var err error
		if token, err = g.store.CreateKey(k); err != nil {
			errs = append(errs, err.Error())
		}
	}
	d, err := g.dashboardData(r, true)
	if err != nil {
		g.dashError(w, err)
		return
	}
	if len(errs) > 0 {
		d.Error, d.Form = strings.Join(errs, ". "), form
		w.WriteHeader(http.StatusBadRequest)
		g.renderDashboard(w, r, d)
		return
	}
	// Redirect so reloading the page cannot create the key twice; the new
	// key is handed over once through a short-lived, single-use flash.
	id, err := g.flash.put(newKeyView{Name: k.Name, Token: token}, g.now())
	if err != nil {
		g.dashError(w, err)
		return
	}
	http.Redirect(w, r, "/guard?created="+id+"#top", http.StatusSeeOther)
}

// flashStore hands a freshly created key to the next page view, once.
type flashStore struct {
	mu    sync.Mutex
	items map[string]flashItem
}

type flashItem struct {
	key     newKeyView
	expires time.Time
}

func (f *flashStore) put(k newKeyView, now time.Time) (string, error) {
	id, err := randomSecret(12)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, it := range f.items {
		if now.After(it.expires) {
			delete(f.items, i)
		}
	}
	f.items[id] = flashItem{k, now.Add(5 * time.Minute)}
	return id, nil
}

func (f *flashStore) take(id string, now time.Time) *newKeyView {
	f.mu.Lock()
	defer f.mu.Unlock()
	it, ok := f.items[id]
	delete(f.items, id)
	if !ok || now.After(it.expires) {
		return nil
	}
	return &it.key
}

func (g *Guard) dashEditKey(w http.ResponseWriter, r *http.Request) {
	if !g.checkForm(w, r) {
		return
	}
	k, form, errs := parseKeyForm(r, g.now())
	if len(errs) == 0 {
		if err := g.store.UpdateKey(k); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) == 0 {
		http.Redirect(w, r, "/guard?saved="+url.QueryEscape(k.Name), http.StatusSeeOther)
		return
	}
	d, err := g.dashboardData(r, true)
	if err != nil {
		g.dashError(w, err)
		return
	}
	d.Error, d.Form, d.Editing = strings.Join(errs, ". "), form, k.Name
	w.WriteHeader(http.StatusBadRequest)
	g.renderDashboard(w, r, d)
}

func (g *Guard) dashRevokeKey(w http.ResponseWriter, r *http.Request) {
	if !g.checkForm(w, r) {
		return
	}
	if err := g.store.RevokeKey(r.PostFormValue("name")); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/guard", http.StatusSeeOther)
}

// keyForm turns a key into form values for the edit form.
func keyForm(k *Key) map[string]string {
	lim := func(n int64) string {
		if n == 0 {
			return ""
		}
		return strconv.FormatInt(n, 10)
	}
	f := map[string]string{"name": k.Name, "rpd": lim(k.RPD), "tpd": lim(k.TPD), "rpm": lim(k.RPM), "models": strings.Join(k.Models, ", ")}
	if k.Admin {
		f["admin"] = "on"
	}
	if !k.ExpiresAt.IsZero() {
		f["expires"] = k.ExpiresAt.UTC().Format("2006-01-02")
	}
	return f
}

// parseLimit accepts "", "500", "1,000", "200k", "1.5m". Empty means unlimited.
func parseLimit(s string) (int64, error) {
	s = strings.ToLower(strings.NewReplacer(",", "", "_", "", " ", "").Replace(s))
	if s == "" || s == "0" || s == "unlimited" || s == "∞" {
		return 0, nil
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		mult, s = 1e3, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult, s = 1e6, strings.TrimSuffix(s, "m")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, errors.New("use a whole number like 500, 20k or 1m, or leave it empty for unlimited")
	}
	return int64(f * mult), nil
}

func (g *Guard) serveUsageJSON(w http.ResponseWriter, r *http.Request) {
	d, err := g.dashboardData(r, false)
	if err != nil {
		g.dashError(w, err)
		return
	}
	type keyJSON struct {
		Name        string   `json:"name"`
		Prefix      string   `json:"prefix"`
		Revoked     bool     `json:"revoked"`
		Admin       bool     `json:"admin"`
		Models      []string `json:"models"`
		RPD         int64    `json:"requests_per_day"`
		TPD         int64    `json:"tokens_per_day"`
		RPM         int64    `json:"requests_per_minute"`
		ReqsToday   int64    `json:"requests_today"`
		TokensToday int64    `json:"tokens_today"`
	}
	out := []keyJSON{}
	for _, k := range d.Keys {
		out = append(out, keyJSON{k.Name, k.Prefix, k.Revoked, k.Admin, k.Models, k.RPD, k.TPD, k.RPM, k.ReqsToday, k.TokensToday})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"keys": out})
}

// fmtInt formats 1234567 as "1,234,567".
func fmtInt(n int64) string {
	digits := strconv.FormatInt(n, 10)
	sign := ""
	if n < 0 {
		sign, digits = "-", digits[1:]
	}
	var b strings.Builder
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return sign + b.String()
}

var dashboardTmpl = template.Must(template.New("d").Funcs(template.FuncMap{
	"limit": func(n int64) string {
		if n == 0 {
			return "no limit"
		}
		return fmtInt(n)
	},
	"n":     fmtInt,
	"join":  strings.Join,
	"clock": func(t time.Time) string { return t.Local().Format("15:04:05") },
	"pct": func(used, limit int64) int64 {
		if limit == 0 {
			return 0
		}
		p := used * 100 / limit
		if p > 100 {
			p = 100
		}
		return p
	},
	"bad": func(status int) bool { return status >= 400 },
	"expiry": func(k *Key) string {
		if k.ExpiresAt.IsZero() || k.Revoked {
			return ""
		}
		d := time.Until(k.ExpiresAt)
		switch {
		case d <= 0:
			return "expired"
		case d < time.Hour:
			return "expires in " + strconv.Itoa(int(d.Minutes())+1) + " min"
		case d < 48*time.Hour:
			return "expires in " + strconv.Itoa(int(d.Hours())) + " h"
		}
		return "expires in " + strconv.Itoa(int(math.Round(d.Hours()/24))) + " days"
	},
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Since(t)
		switch {
		case d < time.Minute:
			return "just now"
		case d < time.Hour:
			return strconv.Itoa(int(d.Minutes())) + " min ago"
		case d < 48*time.Hour:
			return strconv.Itoa(int(d.Hours())) + " h ago"
		}
		return strconv.Itoa(int(d.Hours()/24)) + " days ago"
	},
}).Parse(dashboardHTML))

const dashboardHTML = `{{define "page"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>ollama-guard</title>
<style>
:root{color-scheme:light dark;--fg:#1a1a1a;--muted:#6b6b6b;--line:#e6e6e6;--soft:#f6f6f4;--accent:#2f6fed;--bar:#2f6fed;--bad:#c62828;--ok:#1b7f3b;--bg:#fff}
@media (prefers-color-scheme:dark){:root{--fg:#ececec;--muted:#9a9a9a;--line:#2e2e2e;--soft:#1c1c1c;--bg:#121212;--accent:#7aa5ff;--bar:#6496f8;--bad:#ff6b6b;--ok:#5fd38a}}
*{box-sizing:border-box}
body{font:14px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;color:var(--fg);background:var(--bg);margin:0 auto;max-width:1040px;padding:28px 20px 60px}
h1{font-size:20px;margin:0}h2{font-size:15px;margin:32px 0 10px}
.muted{color:var(--muted)}.ok{color:var(--ok)}.bad{color:var(--bad)}
header{display:flex;align-items:baseline;gap:14px;flex-wrap:wrap}
.card{background:var(--soft);border:1px solid var(--line);border-radius:10px;padding:16px 18px;margin-top:16px}
.card.new{border-color:var(--accent)}
table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:7px 8px;border-bottom:1px solid var(--line);vertical-align:top}
th{font-weight:600;color:var(--muted);font-size:12px}td.num{text-align:right;font-variant-numeric:tabular-nums;white-space:nowrap}
.bar{height:4px;background:var(--line);border-radius:2px;margin-top:4px}.bar i{display:block;height:4px;background:var(--accent);border-radius:2px}
code,pre{font:12.5px ui-monospace,SFMono-Regular,Menlo,monospace}
pre{background:var(--bg);border:1px solid var(--line);border-radius:8px;padding:10px 12px;overflow:auto;margin:6px 0 12px;white-space:pre-wrap;word-break:break-all}
.copyrow{display:flex;gap:8px;align-items:center}.copyrow code{font-size:14px;background:var(--bg);border:1px solid var(--line);border-radius:6px;padding:6px 10px;word-break:break-all}
button,input[type=submit]{font:inherit;border:1px solid var(--line);background:var(--bg);color:var(--fg);border-radius:6px;padding:5px 12px;cursor:pointer}
button.primary,input.primary{background:var(--accent);border-color:var(--accent);color:#fff}
button.link{border:0;background:none;color:var(--bad);padding:0;font-size:13px}
form.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(180px,1fr));gap:12px;align-items:end}
label{display:block;font-size:12px;color:var(--muted)}
input[type=text]{width:100%;font:inherit;padding:6px 8px;border:1px solid var(--line);border-radius:6px;background:var(--bg);color:var(--fg);margin-top:3px}
.check{display:flex;gap:6px;align-items:center;font-size:13px;color:var(--fg)}
.hint{font-size:12px;color:var(--muted);margin-top:8px}
.chart{position:relative}.chart svg{width:100%;height:auto;display:block}
.chart .grid{stroke:var(--line);stroke-width:1}.chart .bar{fill:var(--bar)}
.chart .hit{fill:transparent}.chart .slot:hover .hit{fill:var(--line);opacity:.5}
.chart text{font:11px system-ui,-apple-system,sans-serif;fill:var(--muted)}.chart .vlab{fill:var(--fg)}
.tip{position:absolute;pointer-events:none;background:var(--fg);color:var(--bg);font-size:12px;padding:4px 8px;border-radius:6px;white-space:nowrap;transform:translate(-50%,-120%)}
details summary{cursor:pointer;font-size:12px;margin-top:6px}
.chip{display:inline-block;border:1px solid var(--line);border-radius:999px;padding:0 8px;margin:2px 4px 0 0;font-size:12px}
</style></head><body>
<header id="top"><h1>ollama-guard</h1>
{{if .OllamaVersion}}<span class="ok">● Ollama {{.OllamaVersion}} connected</span>{{else}}<span class="bad">● Ollama is not answering at {{.Upstream}}. Start it with <code>ollama serve</code></span>{{end}}
<span class="muted">Limits reset at 00:00 UTC</span>
<form method="post" action="/guard/logout" style="margin-left:auto"><input type="hidden" name="csrf" value="{{.CSRF}}"><button>Log out</button></form></header>

{{with .NewKey}}<div class="card new">
<strong>Key for “{{.Name}}” created.</strong> Copy it now, it is not shown again.
<div class="copyrow" style="margin:10px 0 14px"><code id="tok">{{.Token}}</code><button class="primary" data-copy="tok">Copy</button></div>
<div class="muted">curl</div>
<pre>curl {{$.BaseURL}}/api/chat -H "Authorization: Bearer {{.Token}}" -d '{"model":"{{$.ExampleModel}}","messages":[{"role":"user","content":"Hi"}]}'</pre>
<div class="muted">ollama CLI</div>
<pre>OLLAMA_HOST={{$.BaseURL}}/{{.Token}} ollama run {{$.ExampleModel}}</pre>
<div class="muted">Python (OpenAI SDK)</div>
<pre>from openai import OpenAI
client = OpenAI(base_url="{{$.BaseURL}}/v1", api_key="{{.Token}}")</pre>
<div class="muted">Open WebUI and other apps: add an OpenAI-compatible connection</div>
<pre>URL: {{$.BaseURL}}/v1
API key: {{.Token}}</pre>
</div>{{end}}

{{if .Error}}<div class="card" style="border-color:var(--bad)"><span class="bad">{{.Error}}</span></div>{{end}}
{{if .Saved}}<div class="card" style="border-color:var(--ok)"><span class="ok">Saved changes to “{{.Saved}}”.</span> Apps keep using the same key.</div>{{end}}

<div id="chart">{{template "chart" .}}</div>

<div id="keys">{{template "keys" .}}</div>

<h2 id="keyform">{{if .Editing}}Edit key “{{.Editing}}”{{else}}New key{{end}}</h2>
<div class="card">
<form class="grid" method="post" action="{{if .Editing}}/guard/keys/edit{{else}}/guard/keys{{end}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
{{if .Editing}}<input type="hidden" name="name" value="{{.Editing}}">
<label>Name<input type="text" value="{{.Editing}}" disabled></label>
{{else}}<label>Name (person or app)<input type="text" name="name" required placeholder="alice, ci-bot…" value="{{index .Form "name"}}"></label>{{end}}
<label>Requests per day<input type="text" name="rpd" placeholder="no limit" value="{{index .Form "rpd"}}"></label>
<label>Tokens per day<input type="text" name="tpd" placeholder="no limit, or e.g. 200k" value="{{index .Form "tpd"}}"></label>
<label>Requests per minute<input type="text" name="rpm" placeholder="no limit" value="{{index .Form "rpm"}}"></label>
<label style="grid-column:span 2">Models<input type="text" name="models" placeholder="all models, or e.g. llama3*, qwen2.5:7b" value="{{index .Form "models"}}"></label>
<label>Expires<input type="text" name="expires" placeholder="never, or 7d, 2027-01-31" value="{{index .Form "expires"}}"></label>
<label class="check"><input type="checkbox" name="admin" {{if index .Form "admin"}}checked{{end}}> Admin (may download and delete models)</label>
{{if .Editing}}<span><input class="primary" type="submit" value="Save changes"> <a href="/guard" style="margin-left:8px">Cancel</a></span>
{{else}}<input class="primary" type="submit" value="Create key">{{end}}
</form>
{{if .Installed}}<div class="hint">Installed: {{range .Installed}}<span class="chip">{{.}}</span>{{end}}</div>{{end}}
<div class="hint">Tokens are the pieces of text a model reads and writes. A token limit stops one person or script from keeping the GPU busy all day; a request limit alone cannot, because one request can be tiny or huge.</div>
</div>

<div id="recent">{{template "recent" .}}</div>

<script>
document.addEventListener('click', function (e) {
  var b = e.target.closest('[data-copy]'); if (!b) return;
  navigator.clipboard.writeText(document.getElementById(b.dataset.copy).textContent).then(function () {
    b.textContent = 'Copied'; setTimeout(function () { b.textContent = 'Copy'; }, 1500);
  });
});
document.addEventListener('mousemove', function (e) {
  var tip = document.getElementById('tip'); if (!tip) return;
  var slot = e.target.closest && e.target.closest('.slot');
  if (!slot) { tip.hidden = true; return; }
  var box = tip.parentElement.getBoundingClientRect();
  tip.textContent = slot.dataset.tip; tip.hidden = false;
  tip.style.left = (e.clientX - box.left) + 'px'; tip.style.top = (e.clientY - box.top) + 'px';
});
document.addEventListener('submit', function (e) {
  if (e.target.matches('form.revoke') && !confirm('Revoke this key? Apps using it stop working immediately.')) e.preventDefault();
});
setInterval(function () {
  if (document.hidden) return;
  ['chart', 'keys', 'recent'].forEach(function (part) {
    fetch(location.origin + '/guard?part=' + part, {credentials: 'same-origin'})
      .then(function (r) { return r.ok ? r.text() : null; })
      .then(function (h) { if (h) document.getElementById(part).innerHTML = h; });
  });
}, 10000);
</script>
</body></html>{{end}}

{{define "chart"}}{{with .Chart}}<h2>Tokens per day <span class="muted" style="font-weight:400;font-size:13px">· last 14 days, UTC · {{n .TotalTokens}} tokens, {{n .TotalReqs}} requests</span></h2>
{{if .Empty}}<div class="card muted">No requests in the last 14 days yet. Make one with a key and it shows up here.</div>{{else}}
<div class="chart"><svg viewBox="0 0 {{.W}} {{.H}}" role="img" aria-label="Tokens per day for the last 14 days, {{n .TotalTokens}} in total">
{{range .Grid}}<line x1="44" x2="720" y1="{{.Y}}" y2="{{.Y}}" class="grid"/><text x="38" y="{{.Y}}" dy="0.32em" text-anchor="end">{{.Label}}</text>
{{end}}{{range .Bars}}<g class="slot" data-tip="{{.Tip}}"><rect class="hit" x="{{.SlotX}}" y="0" width="{{.SlotW}}" height="{{$.Chart.Base}}"/>{{if .Path}}<path class="bar" d="{{.Path}}"/>{{end}}{{if .ValueLabel}}<text class="vlab" x="{{.LabelX}}" y="{{.LabelY}}" text-anchor="middle">{{.ValueLabel}}</text>{{end}}</g>
{{end}}<text x="{{.FirstLabelX}}" y="164" text-anchor="middle">{{.FirstLabel}}</text><text x="{{.LastLabelX}}" y="164" text-anchor="middle">Today</text>
</svg><div class="tip" id="tip" hidden></div></div>
<details><summary>Show as table</summary><table><tr><th>Day (UTC)</th><th class="num">Tokens</th><th class="num">Requests</th></tr>
{{range .Bars}}<tr><td>{{.DayLabel}}{{if .IsToday}} (today){{end}}</td><td class="num">{{n .Tokens}}</td><td class="num">{{n .Requests}}</td></tr>{{end}}</table></details>{{end}}{{end}}{{end}}

{{define "keys"}}<h2>Keys</h2>
<table><tr><th>Name</th><th>Key</th><th>Models</th><th class="num">Requests today</th><th class="num">Tokens today</th><th>Per minute</th><th>Last used</th><th></th></tr>
{{range .Keys}}<tr{{if .Revoked}} class="muted"{{end}}>
<td>{{.Name}}{{if .Admin}} <span class="muted">· admin</span>{{end}}{{if .Revoked}} <span class="muted">· revoked</span>{{end}}{{with expiry .Key}} <span class="{{if eq . "expired"}}bad{{else}}muted{{end}}">· {{.}}</span>{{end}}</td>
<td><code>{{.Prefix}}…</code></td>
<td>{{if .Models}}{{join .Models ", "}}{{else}}<span class="muted">all</span>{{end}}</td>
<td class="num">{{n .ReqsToday}} / {{limit .RPD}}{{if .RPD}}<div class="bar"><i style="width:{{pct .ReqsToday .RPD}}%"></i></div>{{end}}</td>
<td class="num">{{n .TokensToday}} / {{limit .TPD}}{{if .TPD}}<div class="bar"><i style="width:{{pct .TokensToday .TPD}}%"></i></div>{{end}}</td>
<td>{{limit .RPM}}</td>
<td class="muted">{{ago .LastUsed}}</td>
<td style="white-space:nowrap">{{if not .Revoked}}<a href="/guard?edit={{.Name}}#keyform" style="font-size:13px;margin-right:10px">Edit</a><form class="revoke" style="display:inline" method="post" action="/guard/keys/revoke"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="name" value="{{.Name}}"><button class="link">Revoke</button></form>{{end}}</td></tr>
{{else}}<tr><td colspan="8" class="muted">No keys yet. Create one below.</td></tr>{{end}}
</table>{{end}}

{{define "recent"}}<h2>Last 50 requests</h2>
<table><tr><th>Time</th><th>Key</th><th>Request</th><th>Model</th><th>Status</th><th class="num">Prompt tokens</th><th class="num">Output tokens</th><th class="num">ms</th></tr>
{{range .Recent}}<tr><td>{{clock .TS}}</td><td>{{.KeyName}}</td><td><code>{{.Method}} {{.Path}}</code></td><td>{{.Model}}</td>
<td{{if bad .Status}} class="bad"{{end}}>{{.Status}}</td><td class="num">{{n .PromptTokens}}</td><td class="num">{{n .CompletionTokens}}</td><td class="num">{{n .DurationMS}}</td></tr>
{{else}}<tr><td colspan="8" class="muted">No requests yet.</td></tr>{{end}}
</table>
<p class="muted" style="font-size:12px">Updated {{clock .Now}} · refreshes every 10 s</p>{{end}}`
