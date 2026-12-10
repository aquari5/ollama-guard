package main

import (
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type keyView struct {
	*Key
	ReqsToday   int64
	TokensToday int64
}

type dashboardData struct {
	Now      time.Time
	Upstream string
	Keys     []keyView
	Recent   []UsageRow
}

func (g *Guard) dashboardData() (*dashboardData, error) {
	keys, err := g.store.ListKeys()
	if err != nil {
		return nil, err
	}
	start := dayStart(g.now())
	d := &dashboardData{Now: g.now(), Upstream: g.upstream.String()}
	for _, k := range keys {
		reqs, toks, err := g.store.UsageSince(k.ID, start)
		if err != nil {
			return nil, err
		}
		d.Keys = append(d.Keys, keyView{Key: k, ReqsToday: reqs, TokensToday: toks})
	}
	if d.Recent, err = g.store.RecentUsage(50); err != nil {
		return nil, err
	}
	return d, nil
}

func (g *Guard) serveDashboard(w http.ResponseWriter, r *http.Request) {
	d, err := g.dashboardData()
	if err != nil {
		log.Printf("dashboard: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if r.URL.Path == "/guard/api/usage" {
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
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := dashboardTmpl.Execute(w, d); err != nil {
		log.Printf("dashboard template: %v", err)
	}
}

var dashboardTmpl = template.Must(template.New("d").Funcs(template.FuncMap{
	"limit": func(n int64) string {
		if n == 0 {
			return "∞"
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
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="10"><title>ollama-guard</title>
<style>
:root{color-scheme:light dark;--fg:#1a1a1a;--muted:#6b6b6b;--line:#e4e4e4;--bar:#2f6fed;--bad:#c62828;--bg:#fff}
@media (prefers-color-scheme:dark){:root{--fg:#ececec;--muted:#9a9a9a;--line:#333;--bg:#141414;--bar:#6c9bff;--bad:#ff6b6b}}
body{font:14px/1.45 system-ui,-apple-system,sans-serif;color:var(--fg);background:var(--bg);margin:2rem auto;max-width:1000px;padding:0 1rem}
h1{font-size:20px;margin:0}h2{font-size:15px;margin:2rem 0 .5rem}.muted{color:var(--muted)}
table{border-collapse:collapse;width:100%}th,td{text-align:left;padding:.4rem .5rem;border-bottom:1px solid var(--line);vertical-align:top}
th{font-weight:600;color:var(--muted);font-size:12px}td.num{text-align:right;font-variant-numeric:tabular-nums}
.bar{height:4px;background:var(--line);border-radius:2px;margin-top:3px}.bar i{display:block;height:4px;background:var(--bar);border-radius:2px}
.bad{color:var(--bad)}code{font-size:12px}
</style></head><body>
<h1>ollama-guard</h1>
<p class="muted">Upstream {{.Upstream}} · quotas reset 00:00 UTC · refreshes every 10 s · {{clock .Now}}</p>
<h2>Keys</h2>
<table><tr><th>Name</th><th>Key</th><th>Models</th><th class="num">Requests today</th><th class="num">Tokens today</th><th>Per minute</th></tr>
{{range .Keys}}<tr{{if .Revoked}} class="muted"{{end}}>
<td>{{.Name}}{{if .Admin}} <span class="muted">(admin)</span>{{end}}{{if .Revoked}} <span class="muted">(revoked)</span>{{end}}</td>
<td><code>{{.Prefix}}…</code></td>
<td>{{if .Models}}{{join .Models ", "}}{{else}}<span class="muted">all</span>{{end}}</td>
<td class="num">{{n .ReqsToday}} / {{limit .RPD}}{{if .RPD}}<div class="bar"><i style="width:{{pct .ReqsToday .RPD}}%"></i></div>{{end}}</td>
<td class="num">{{n .TokensToday}} / {{limit .TPD}}{{if .TPD}}<div class="bar"><i style="width:{{pct .TokensToday .TPD}}%"></i></div>{{end}}</td>
<td>{{limit .RPM}}</td></tr>
{{else}}<tr><td colspan="6" class="muted">No keys yet. Create one: <code>ollama-guard keys create my-laptop</code></td></tr>{{end}}
</table>
<h2>Last 50 requests</h2>
<table><tr><th>Time</th><th>Key</th><th>Request</th><th>Model</th><th>Status</th><th class="num">Prompt</th><th class="num">Output</th><th class="num">ms</th></tr>
{{range .Recent}}<tr><td>{{clock .TS}}</td><td>{{.KeyName}}</td><td><code>{{.Method}} {{.Path}}</code></td><td>{{.Model}}</td>
<td{{if bad .Status}} class="bad"{{end}}>{{.Status}}</td><td class="num">{{n .PromptTokens}}</td><td class="num">{{n .CompletionTokens}}</td><td class="num">{{n .DurationMS}}</td></tr>
{{else}}<tr><td colspan="8" class="muted">No requests yet.</td></tr>{{end}}
</table>
</body></html>`))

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
