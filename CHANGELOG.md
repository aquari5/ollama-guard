# Changelog

## 0.4.0

- **Works with the `ollama` CLI.** It cannot send an API key, so put the key in the address: `OLLAMA_HOST=http://host:11435/og_… ollama run llama3.2`. Any app that takes a URL but no key can do the same. The key is cut from the path before checks, logging and forwarding.
- **The `ollama` CLI now says why it was refused** ("missing API key", "needs an admin key") instead of "something went wrong". For this, a missing or wrong key on Ollama's own API now gets 403; the OpenAI-compatible `/v1` API keeps 401.
- `GET /` answers `ollama-guard is running` without a key, like Ollama's own health check.
- The dashboard and `keys create` show the `ollama` CLI line for each new key.
- Homebrew: `brew install aquari5/tap/ollama-guard`.

## 0.3.0

- **Dashboard login page** with logout, sessions that survive restarts, and a lockout after five wrong passwords. Basic auth still works for Prometheus and scripts.
- **Tokens-per-day chart** for the last 14 days, with hover details and a table view.
- **Daily limits are now exact and fast.** Parallel requests can no longer overshoot a request limit, and checking a limit no longer slows down as the usage log grows: about 13,700 req/s with limits, versus 1,800 before.
- `--acme-directory` and `--acme-ca` for getting certificates from a company CA or Let's Encrypt staging.
- Creating a key in the dashboard can no longer happen twice on reload. Snippets use a model you actually have.
- Error messages show `<key>` instead of `\u003ckey\u003e`.
- CI now runs on Linux, macOS and Windows, installs the systemd service, tests the Docker image, and gets a real certificate from Pebble.

## 0.2.0

- Edit keys (dashboard and `keys edit`) without changing the key itself.
- Expiring keys: `--expires 7d` or a date.
- `install-service` / `uninstall-service`: run in the background with launchd or systemd.
- Built-in HTTPS with Let's Encrypt (`--domain`), or your own certificate (`--tls-cert`, `--tls-key`).

## 0.1.1

- Count tokens for streamed OpenAI-style requests. Ollama is asked for usage, and the extra chunk is removed unless the client asked for it.
- Revoked key names can be reused. The request log is pruned after 90 days. Graceful shutdown.
- `Retry-After` on 429. CORS preflights pass without a key. "Last used" column.

## 0.1.0

- First release: API keys, daily and per-minute limits, model allowlists, admin-only model management, dashboard, Prometheus metrics, `doctor`, zero-config first run, install script, Docker image.
