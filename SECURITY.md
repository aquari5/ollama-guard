# Security

ollama-guard sits between the internet and your GPU, so security reports matter a lot.

## Reporting a vulnerability

Please **do not open a public issue**. Use GitHub's private reporting instead:
[Report a vulnerability](https://github.com/aquari5/ollama-guard/security/advisories/new).

Include what you found, how to reproduce it, and which version you tested (`ollama-guard version`). You will get an answer within a few days, and a fix as fast as possible, credited to you unless you prefer otherwise.

## Supported versions

Only the latest release gets security fixes. Upgrading is a matter of replacing one binary; your keys and data stay in the database.

## How ollama-guard protects keys

- API keys and the dashboard password are stored only as SHA-256 hashes. Keys are 160-bit random values, and generated passwords are about 59 bits.
- Dashboard sessions are random 256-bit tokens, stored hashed, sent in `HttpOnly`, `SameSite=Strict` cookies (also `Secure` over HTTPS).
- Every dashboard form carries a CSRF token and cross-origin submissions are refused.
- Five wrong passwords from one address lock that address out for ten minutes.
- API keys are removed before a request is forwarded to Ollama.
- Paths are normalised before access checks, so `//api/pull` or `/api/x/../delete` cannot slip past the admin-only rule.
