# ollama-guard

**API keys, quotas and usage stats for Ollama, in one binary.**

Ollama has no authentication. If it listens on anything other than localhost (`OLLAMA_HOST=0.0.0.0`, a cloud VM, a forwarded port), anyone who finds the port can run your models on your GPU, and also pull or **delete** models. Scanners look for port 11434 all day.

ollama-guard sits in front of Ollama:

```
your apps / teammates ──► ollama-guard :11435 ──► Ollama 127.0.0.1:11434
        (API key)          keys · limits · stats
```

- **A key per person or app**: `Authorization: Bearer og_…`. Works with Ollama clients and the OpenAI SDK.
- **Limits per key**: requests per day, tokens per day, requests per minute.
- **Model allowlists**: `--models "llama3*,qwen2.5:7b"`.
- **Model management is admin-only**: pull, push, create, copy and delete need an admin key.
- **Usage you can see**: a live dashboard at `/guard`, Prometheus metrics at `/metrics`, and every request in SQLite.
- **`doctor`**: tells you whether your Ollama is reachable from your network right now.
- Streaming passes straight through. Token counts are read from Ollama's own responses.

## Check yourself first

```console
$ ollama-guard doctor
  ✓  Ollama 0.13.0 is running at http://127.0.0.1:11434
  ✗  PUBLIC address 203.0.113.7:11434 answers as Ollama: anyone on the internet can use (and delete) your models, no password needed
```

The exit code is 1 if Ollama answers on a non-loopback address, so you can use it in scripts.

## Quick start

```sh
go install github.com/aquari5/ollama-guard@latest   # needs Go 1.26+; release binaries coming soon

# 1. Keep Ollama on localhost
OLLAMA_HOST=127.0.0.1:11434 ollama serve

# 2. Create keys
ollama-guard keys create alice --rpd 500 --tpd 200000
ollama-guard keys create ci-bot --rpm 30 --models "qwen2.5-coder*"
ollama-guard keys create me --admin

# 3. Run the guard where others can reach it
ollama-guard serve --listen 0.0.0.0:11435 --admin-password "$(openssl rand -hex 12)"
```

Use it:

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

## What a refused request looks like

```json
{"error": "daily token limit reached (200000); resets at 00:00 UTC", "code": "daily_tokens"}
```

| Code | Status | When |
|---|---|---|
| `missing_key` / `invalid_key` | 401 | no key, unknown key, revoked key |
| `admin_only` | 403 | pull/push/create/copy/delete with a non-admin key |
| `model_not_allowed` | 403 | the model is not on the key's allowlist |
| `daily_requests` / `daily_tokens` / `rate_limit` | 429 | over a limit |
| `upstream_unreachable` | 502 | Ollama is down |

## Commands

```
ollama-guard serve   [--listen :11435] [--upstream http://127.0.0.1:11434] [--admin-password PASS]
ollama-guard keys create NAME [--rpd N] [--tpd N] [--rpm N] [--models "llama3*,qwen2.5:7b"] [--admin]
ollama-guard keys list
ollama-guard keys revoke NAME
ollama-guard doctor  [--upstream http://127.0.0.1:11434]
```

Environment variables: `OLLAMA_GUARD_DB`, `OLLAMA_GUARD_LISTEN`, `OLLAMA_GUARD_UPSTREAM`, `OLLAMA_GUARD_ADMIN_PASSWORD`. By default the database lives in your user config directory (`~/Library/Application Support/ollama-guard/guard.db` on macOS, `~/.config/ollama-guard/guard.db` on Linux). Keys are stored as SHA-256 hashes, and the plain key is shown once.

## Prometheus

```yaml
scrape_configs:
  - job_name: ollama-guard
    basic_auth: { username: admin, password: <admin password> }
    static_configs: [{ targets: ["your-host:11435"] }]
```

Metrics: `ollama_guard_requests_total{key,model,status}`, `ollama_guard_tokens_total{key,model,type}`, `ollama_guard_request_duration_seconds`, `ollama_guard_rejected_total{key,reason}`.

## Limits and honest notes

- Daily limits are checked when a request starts, so a long answer can take a key slightly over its token limit.
- Per-minute counters live in memory and reset on restart. Daily usage is in SQLite and survives restarts.
- Serve over HTTPS (Caddy, nginx, a tunnel) if keys travel over the internet. ollama-guard speaks plain HTTP.
- Need SSO, many providers, or cost tracking for hosted APIs? [LiteLLM](https://github.com/BerriAI/litellm) does much more. ollama-guard is for people who want one small binary in front of Ollama.

## License

MIT
