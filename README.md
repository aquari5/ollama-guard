# ollama-guard

**API keys, quotas and usage stats for Ollama. One binary, zero config.**

Ollama has no authentication. If it listens on anything other than localhost (`OLLAMA_HOST=0.0.0.0`, a cloud VM, a forwarded port), anyone who finds port 11434 can run your models on your GPU, and also download or **delete** models. Scanners look for that port all day.

![ollama-guard in a terminal: doctor checks that Ollama is not exposed, the first run prints an admin key and dashboard login, a request without a key is refused, a request with a key gets an answer, and a limited key is created](docs/demo.gif)

ollama-guard sits in front of Ollama:

```
apps and teammates ──► ollama-guard :11435 ──► Ollama 127.0.0.1:11434
     (API key)        keys · limits · stats
```

- **A key per person or app.** Works with the `ollama` CLI, Ollama libraries, the OpenAI SDK and Open WebUI.
- **Limits per key:** requests per day, tokens per day, requests per minute. Change them any time without changing the key, and give temporary keys an expiry date.
- **Model allowlists.** A key can be limited to `llama3*`, and its model list only shows those models.
- **Downloading and deleting models needs an admin key.**
- **A dashboard** with a login page: create, edit and revoke keys, see who uses what and a 14-day usage chart. Plus **Prometheus metrics**.
- **Built-in HTTPS** with automatic Let's Encrypt certificates (`--domain`), and **one command to run it in the background** at startup.
- **`doctor`** tells you whether your Ollama is reachable from your network right now.
- Streaming passes straight through, and token counts come from Ollama's own responses.

![The ollama-guard dashboard: a 14-day chart of tokens per day, and each key with its limits, usage today and when it was last used](docs/dashboard.jpg)

## Start in 30 seconds

```sh
curl -fsSL https://raw.githubusercontent.com/aquari5/ollama-guard/main/install.sh | sh
ollama-guard
```

Or with Homebrew: `brew install aquari5/tap/ollama-guard`.

The first start sets everything up and prints what you need, once:

```
  ollama-guard is ready. Save these now, they are shown only once:

    Dashboard        http://localhost:11435/guard
    Login            admin / c3e7-s445-qp3e
    Admin API key    og_7833d8fd688867249d205fb4b7835d0f333dc343

  Try it:   curl http://localhost:11435/api/tags -H "Authorization: Bearer og_7833…"
  Then give each person or app its own key in the dashboard.
```

Open the dashboard, create a key for each person or app, and copy the ready-made snippet. That is the whole setup.

ollama-guard also warns you at startup if Ollama itself is still reachable from the network, because then people could skip the guard. To fix that, run Ollama with `OLLAMA_HOST=127.0.0.1:11434`. That is already the default for the Ollama desktop app.

**Windows:** download the zip from [Releases](https://github.com/aquari5/ollama-guard/releases). **Go users:** `go install github.com/aquari5/ollama-guard@latest`.

### Keep it running

```sh
ollama-guard install-service
```

ollama-guard now runs in the background and starts with your computer (launchd on macOS, systemd on Linux; as root on Linux it becomes a system service). Pass the same flags as for `serve`, e.g. `--listen` or `--domain`. Undo with `ollama-guard uninstall-service`, which keeps your keys and data.

### HTTPS on your own domain

Point a DNS record (e.g. `ai.example.com`) at the machine, open ports 80 and 443, and run:

```sh
sudo ollama-guard install-service --domain ai.example.com     # Linux server
ollama-guard install-service --domain ai.example.com          # macOS (no sudo)
```

ollama-guard gets a certificate from Let's Encrypt, renews it on its own, and redirects plain HTTP to HTTPS. Apps then use `https://ai.example.com/v1`. Using `--domain` means you accept the [Let's Encrypt terms](https://letsencrypt.org/repository/). Have your own certificate? Use `--tls-cert cert.pem --tls-key key.pem` instead. Using a company CA that speaks ACME (step-ca, Let's Encrypt staging)? Add `--acme-directory https://ca.internal/acme/directory` and, if its root is not trusted system-wide, `--acme-ca root.pem`.

### With Docker

```sh
curl -fsSLO https://raw.githubusercontent.com/aquari5/ollama-guard/main/docker-compose.yml
docker compose up -d
docker compose logs guard        # your admin key and dashboard login
```

This runs Ollama with no published port, so the only way in is through the guard on `:11435`.

## Connect your apps

The `ollama` CLI cannot send an API key, so put the key in `OLLAMA_HOST`:

```sh
export OLLAMA_HOST=http://your-host:11435/og_…
ollama run llama3.2
```

The same works for any app that takes a URL but has no API key field: put the key after the host, e.g. `http://your-host:11435/og_…/v1`. Where an app does have a key field, use it, because URLs end up in logs more easily.

```sh
curl http://your-host:11435/api/chat -H "Authorization: Bearer og_…" \
  -d '{"model":"llama3.2","messages":[{"role":"user","content":"hi"}]}'
```

```python
from openai import OpenAI
client = OpenAI(base_url="http://your-host:11435/v1", api_key="og_…")

import ollama
client = ollama.Client(host="http://your-host:11435", headers={"Authorization": "Bearer og_…"})
```

**Open WebUI**, LibreChat, Continue and similar tools: add an OpenAI-compatible connection with URL `http://your-host:11435/v1` and your key.

## Is my Ollama exposed?

```console
$ ollama-guard doctor
  ✓  Ollama 0.40.21 is running at http://127.0.0.1:11434
  ✗  PUBLIC address 203.0.113.7:11434 answers as Ollama: anyone on the internet can use (and delete) your models, no password needed
```

The exit code is 1 if Ollama answers on any non-loopback address, so you can use it in scripts and CI.

## Why limit tokens?

Tokens are the pieces of text a model reads and writes, and they are what keeps your GPU busy. One request can be "hi" or "summarise this 200-page PDF", so a request limit alone cannot stop one person or a runaway script from taking the machine all day. A daily token limit can. All limits are optional, and keys have no limits by default.

## When a request is refused

```json
{"error": "daily token limit reached (200000); resets at 00:00 UTC", "code": "daily_tokens"}
```

Requests refused for a limit come with status 429 and a `Retry-After` header, so well-behaved clients wait and retry on their own.

| Code | Status | When |
|---|---|---|
| `missing_key` / `invalid_key` / `expired_key` | 403 (401 on `/v1`) | no key, unknown or revoked key, key past its expiry date |
| `admin_only` | 403 | pull/push/create/copy/delete with a non-admin key |
| `model_not_allowed` | 403 | the model is not on the key's allowlist |
| `daily_requests` / `daily_tokens` / `rate_limit` | 429 | over a limit |
| `upstream_unreachable` | 502 | Ollama is not running |

A missing or wrong key gets 403 on Ollama's own API, because the `ollama` CLI reads any 401 as "sign in to ollama.com" and would hide the real message. The OpenAI-compatible `/v1` API answers 401, as OpenAI SDKs expect. `GET /` answers `ollama-guard is running` without a key, for health checks and the CLI's startup check.

## Command line

Everything in the dashboard also works from a terminal:

```
ollama-guard                         start (same as "serve")
ollama-guard keys create alice --rpd 500 --tpd 200k --models "llama3*"
ollama-guard keys create guest --expires 7d       # stops working in a week
ollama-guard keys edit alice --tpd 1m             # same key, new limit
ollama-guard keys list
ollama-guard keys revoke alice
ollama-guard reset-password          new dashboard password
ollama-guard install-service         run in the background, start with the computer
ollama-guard uninstall-service
ollama-guard doctor
```

`serve` flags: `--listen :11435`, `--upstream http://127.0.0.1:11434`, `--admin-password` (fixed password instead of a generated one), `--keep-days 90` (how long the request log is kept; 0 = forever), `--domain` and `--email` (HTTPS via Let's Encrypt), `--acme-directory`/`--acme-ca` (another ACME server), `--tls-cert`/`--tls-key` (your own certificate), `--db PATH`. Environment variables: `OLLAMA_GUARD_LISTEN`, `OLLAMA_GUARD_UPSTREAM`, `OLLAMA_GUARD_ADMIN_PASSWORD`, `OLLAMA_GUARD_KEEP_DAYS`, `OLLAMA_GUARD_DOMAIN`, `OLLAMA_GUARD_EMAIL`, `OLLAMA_GUARD_DB`.

The dashboard is at `/guard` with a login page (user `admin`). `/metrics` and `/guard/api/usage` also accept HTTP Basic auth, for Prometheus and scripts. Forgot the password? `ollama-guard reset-password` prints a new one and logs every browser out.

Data lives in one SQLite file in your user config directory (`~/Library/Application Support/ollama-guard/` on macOS, `~/.config/ollama-guard/` on Linux). Keys and the password are stored only as SHA-256 hashes.

## Prometheus

```yaml
scrape_configs:
  - job_name: ollama-guard
    basic_auth: { username: admin, password: <dashboard password> }
    static_configs: [{ targets: ["your-host:11435"] }]
```

Metrics: `ollama_guard_requests_total{key,model,status}`, `ollama_guard_tokens_total{key,model,type}`, `ollama_guard_request_duration_seconds`, `ollama_guard_rejected_total{key,reason}`.

## Good to know

- Request limits are exact even under parallel load. Token limits are checked when a request starts, so one long answer can take a key slightly over its token limit.
- Overhead is small: in a local load test ollama-guard handled about 13,700 requests per second with limits on, far more than any GPU can answer.
- Per-minute counters live in memory, while daily usage is stored in SQLite and survives restarts.
- Streamed OpenAI-style answers only carry token counts if the client asks for them. ollama-guard asks Ollama on the client's behalf, counts the tokens, and removes that extra chunk before the client sees it, unless the client asked for it too.
- Revoking a key frees its name, so you can create a new "alice" while the old key's history stays in the log.
- If keys travel over the internet, use HTTPS: `--domain` (built in), or your own proxy or tunnel (Caddy, nginx, Cloudflare Tunnel, Tailscale).
- Need SSO, many providers or cost tracking for hosted APIs? [LiteLLM](https://github.com/BerriAI/litellm) does much more. ollama-guard is for people who want one small thing in front of Ollama that just works.

## Using it at work?

We are planning a Team edition: login with Google or Microsoft, one gateway for several Ollama servers, audit-log export, alerts and team budgets. [Tell us what you need](https://github.com/aquari5/ollama-guard/issues/new?template=team.yml); it decides what gets built first. The core stays free and MIT-licensed.

## Security

Found a vulnerability? Please report it privately, see [SECURITY.md](SECURITY.md). Changes are listed in [CHANGELOG.md](CHANGELOG.md).

## License

MIT
