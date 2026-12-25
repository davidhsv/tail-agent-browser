# tail-agent-browser

Expose your local browser to Cloud Claude or any remote/local AI agent over a single authenticated HTTP command — zero MCP config, powered by [vercel-labs/agent-browser](https://github.com/vercel-labs/agent-browser) and [tailcat](https://github.com/tailscale/tailcat) (no Tailscale account required).

**How it works:** **Host side** (your computer with Chrome) runs the setup prompt below in Claude/AI → it starts the bridge and hands you a **Control Prompt** to paste into the **Connecting side** (Cloud Claude or any AI agent that will operate the browser).

## Quick Start — Copy & Paste This Into Claude (Host Machine)

Paste the prompt below into Claude Code (or any local AI assistant on the computer that has your browser). It will ask what you want using interactive checkboxes, install everything, guide you through attaching Chrome, start the bridge, and give you the exact prompt to paste into the AI that will control the browser.

```text
Help me set up and start tail-agent-browser on this computer.

First, ask me to choose my setup using your interactive checkbox / multiple-choice question UI if available (otherwise present a simple checkbox list) and wait for my answers before running commands:

1. Connection mode (pick one):
   - [ ] Remote via tailcat (for Cloud Claude / remote agents — no login or account required)
   - [ ] Local only (--local-only — same machine, no tailcat needed)

2. Browser mode (pick one):
   - [ ] Attach to my open Chrome (--attach — reuse logged-in tabs like WhatsApp Web via a dedicated pinned tab)
   - [ ] Isolated browser (--isolated — clean temporary headless browser)

3. Session lifetime (pick one):
   - [ ] One-off ephemeral session (closes when the task finishes)
   - [ ] Persistent 24/7 session (--persistent — stays open across recurring/scheduled AI runs with a fixed tailcat address and stable token)

4. Safety guardrails (select any):
   - [ ] Restrict to specific domains (--allow-domains, e.g. web.whatsapp.com — ask me which domains if selected)
   - [ ] Ask for terminal confirmation before destructive actions (--confirm-actions destructive)

After I answer, walk through these steps:

1. Install tail-agent-browser if missing:
   go install github.com/davidhsv/tail-agent-browser/cmd/tail-agent-browser@latest
   Then check prerequisites with:
   tail-agent-browser doctor (add --local-only if I chose Local only)

2. Install any missing dependencies (agent-browser and tailcat) via:
   tail-agent-browser install
   Add --local-only if I chose Local only, and add --with-chromium if I chose Isolated browser.

3. If I chose Attach mode and chrome-attach is not [ok], guide me step by step to enable Chrome remote debugging without closing my open tabs:
   - Chrome 136+ (recommended): open chrome://inspect/#remote-debugging in Chrome and enable remote debugging.
   - Older Chrome / explicit CDP port: launch Chrome with --remote-debugging-port=9222 (use a separate --user-data-dir if Chrome is already running so existing tabs stay open).
   Re-run tail-agent-browser doctor (with --local-only if selected) to confirm chrome-attach is [ok].

4. If I chose Persistent mode:
   - When using Remote via tailcat: ask for a short key name (e.g. whatsapp) and run:
     tailcat genkey --key=<name> --fixed-region
   - Generate and export a stable Bearer token (>= 32 chars, environment variable only):
     export TAIL_AGENT_BROWSER_TOKEN="$(openssl rand -hex 32)"
   - Note: never combine --tailcat-key with --local-only (for local persistent sessions, use --local-only --persistent --port 9333 instead).

5. Start tail-agent-browser with my chosen flags (for example: --local-only, --isolated, --persistent, --tailcat-key <name>, --allow-domains "<domains>", --confirm-actions destructive).
   Capture the generated Control Prompt printed by tail-agent-browser on startup, and present that exact Control Prompt clearly to me with instructions to paste it into the connecting AI (such as Cloud Claude) that will control the browser. Remind me that pressing Ctrl+C detaches cleanly without closing Chrome.
```

## Step 2 — Paste the Generated Prompt on the Connecting Side

Once the host AI starts `tail-agent-browser`, it prints a framed, ready-to-paste **Control Prompt** containing a one-line `tailcat socks curl` command (with a zero-install `go run` fallback) for remote tunnels, or plain `curl` for `--local-only` sessions.

Paste that **Control Prompt** into Cloud Claude — or whichever remote or local AI agent will operate the browser.

The connecting AI automatically fetches `GET /guide`, inspects the page with `GET /state`, interacts via `@ref` handles, and verifies changes with `GET /state?diff=true` — with zero MCP setup or plugins.

## Common Recipes (Manual CLI)

**Install, update & check health**

```bash
go install github.com/davidhsv/tail-agent-browser/cmd/tail-agent-browser@latest
tail-agent-browser install          # installs agent-browser + tailcat (add --with-chromium for --isolated)
tail-agent-browser doctor           # verifies binaries and Chrome remote debugging readiness
tail-agent-browser update           # updates agent-browser, tailcat, and tail-agent-browser
tail-agent-browser attach-prompt    # prints a step-by-step attach prompt for Claude
```

**Quick remote attach (default)**

```bash
tail-agent-browser                  # attaches to open Chrome on a pinned tab + starts ephemeral tailcat tunnel
tail-agent-browser --prompt-only    # prints only the raw copy-paste Control Prompt on startup
```

**Local-only without `tailcat`**

```bash
tail-agent-browser install --local-only && tail-agent-browser --local-only
```

**Persistent 24/7 routines (e.g. WhatsApp Web + Cloud Claude)**

```bash
tailcat genkey --key=whatsapp --fixed-region
export TAIL_AGENT_BROWSER_TOKEN="$(openssl rand -hex 32)"
tail-agent-browser --persistent --tailcat-key whatsapp --allow-domains "web.whatsapp.com"
```

---

## Reference

<details>
<summary><strong>Prerequisites</strong></summary>

- **Go 1.23+** — required to install via `go install`, build from source, or self-update.
- **`agent-browser`** on `PATH` — installed automatically via `tail-agent-browser install`, or manually via `brew install agent-browser` / `npm install -g agent-browser`. For `--isolated` mode, also install managed Chromium via `tail-agent-browser install --with-chromium` (or `agent-browser install`).
- **`tailcat`** on `PATH` — optional with `--local-only`; installed automatically via `tail-agent-browser install`, or manually via `brew install tailcat` / `go install github.com/tailscale/tailcat/cmd/tailcat@latest`.
- **Chrome with remote debugging** (for default `--attach` mode):
  - Chrome 136+: open `chrome://inspect/#remote-debugging` and enable remote debugging (auto-discovered via `DevToolsActivePort`), **or**
  - Launch Chrome with `--remote-debugging-port=9222` (auto-connect probes `127.0.0.1:9222` and `127.0.0.1:9229`, or pass `--cdp`).

</details>

<details>
<summary><strong>CLI Subcommands</strong></summary>

Running `tail-agent-browser` without a subcommand starts the HTTP bridge directly.

| Subcommand | Flags | Description |
| :--- | :--- | :--- |
| `doctor` | `--local-only`, `--cdp <port\|url>` | Check installed binaries, versions, and Chrome remote debugging readiness. |
| `install` | `--local-only`, `--with-chromium`, `--dry-run` | Install missing dependencies (`agent-browser`, `tailcat`, and optional managed Chromium) by auto-detecting Homebrew or `npm`/`go`. |
| `update` | `--local-only`, `--no-self`, `--dry-run` | Update `agent-browser`, `tailcat`, and `tail-agent-browser` itself. |
| `attach-prompt` | `--local-only`, `--persistent`, `--tailcat-key <name\|path>`, `--allow-domains <csv>` | Print a ready-to-paste prompt for Claude to guide you through checking dependencies and attaching Chrome step-by-step (pipeable, e.g. `\| pbcopy`). |
| `version` | — | Print the `tail-agent-browser` version (also available as `--version`). |
| `help` | `[command]` | Show full CLI usage (also available as `-h` / `--help`, and on any subcommand). |

</details>

<details>
<summary><strong>CLI Flags &amp; Environment Variables</strong></summary>

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--attach` | `true` | Attach to an existing Chrome browser (mutually exclusive with `--isolated`). |
| `--isolated` | `false` | Launch an isolated headless browser instance (mutually exclusive with `--attach`). |
| `--cdp` | `""` | Explicit Chrome DevTools Protocol port, `host:port`, or `http(s)`/`ws(s)` URL (`--attach` mode only). |
| `--headed` | `false` | Show the browser window in `--isolated` mode (warns and has no effect in `--attach` mode). |
| `--no-pin-tab` | `false` | Do not pin actions to a dedicated tab (by default, attach mode pins a dedicated tab). |
| `--local-only` | `false` | Bind only to `127.0.0.1` without starting a `tailcat` tunnel. |
| `--port` | `0` | Local HTTP listen port (`0` selects an ephemeral port; range `0–65535`). |
| `--allow-domains` | `""` | Comma-separated allowed hostnames or leading wildcard patterns (e.g. `example.com,*.github.com`). |
| `--confirm-actions` | `off` | Interactive confirmation mode: `off`, `destructive`, or `all`. |
| `--confirm-pattern` | `""` | Comma-separated regex patterns requiring confirmation (used with `--confirm-actions destructive`). |
| `--no-color` | `false` | Disable ANSI color output (also honors the `NO_COLOR` environment variable). |
| `--prompt-only` | `false` | Print only the ready-to-paste AI agent Control Prompt on startup instead of the full banner. |
| `--session` | auto | Explicit `agent-browser` session ID (defaults to `tail-agent-browser-<8hex>`). |
| `--persistent` | `false` | Keep the session and bridge open across multiple agent runs (`POST /detach` becomes a no-op, `/guide` instructs agents not to detach, and `tailcat` auto-reconnects with exponential backoff on drop). |
| `--tailcat-key` | `""` | Persistent `tailcat` key name (loaded from `<config-dir>/tailcat/keys/<name>.private.json`) or file path; empty uses ephemeral `--key=new`. Cannot be combined with `--local-only`. |
| `--version` | — | Print the `tail-agent-browser` version and exit. |
| `-h`, `--help` | — | Show CLI usage and exit. |

**Environment variable — `TAIL_AGENT_BROWSER_TOKEN`**: Supply a stable Bearer token instead of generating an ephemeral random token on each run. Intentionally environment-only (never a CLI flag); must be at least 32 characters with no whitespace (e.g. `openssl rand -hex 32`).

</details>

<details>
<summary><strong>HTTP API</strong></summary>

All endpoints — including `GET /guide` and `GET /health` — require `Authorization: Bearer <token>`. JSON request bodies are limited to 1 MiB and reject unknown fields. Browser-touching endpoints execute sequentially under a mutex and return `410 Gone` after a non-persistent `POST /detach`.

| Method & Path | Parameters / JSON Body | Description |
| :--- | :--- | :--- |
| `GET /guide` | — | Self-describing plain-text control guide for the active session. |
| `GET /health` | — | Bridge, session, and tunnel health status (`200 OK` when ready; `503 Service Unavailable` while reconnecting or detached). |
| `GET /state` | `?diff=true`, `?depth=N`, `?selector=CSS`, `?format=json` | Current URL, title, and interactive accessibility tree (`@e1`, `@e2`, ...) or diff; untrusted content wrapped in nonce boundary. |
| `POST /open` | `{"url":"https://..."}` | Navigate to an allowed `http`/`https` URL. |
| `POST /click` | `{"ref":"@e1"}` or `{"role":"...","name":"...","text":"...","label":"...","exact":false}` | Click an element by `@ref` or semantic locator. |
| `POST /fill` | `{"ref":"@e2","value":"..."}` | Clear and fill an input identified by `@ref`. |
| `POST /press` | `{"key":"Enter"}` | Send a keyboard key press to the active page. |
| `POST /select` | `{"ref":"@e3","value":"..."}` | Select an option value on a dropdown `@ref`. |
| `POST /wait` | Exactly one of `ref`, `text`, `url`, or `load` (`load`\|`domcontentloaded`\|`networkidle`); optional `timeout_ms` (default `10000`) | Wait for a page condition. |
| `POST /dialog` | `{"action":"accept"\|"dismiss","text":"..."}` | Accept or dismiss an open JavaScript `alert`/`confirm`/`prompt`. |
| `GET /screenshot` | — | Capture the current page as `image/png`. |
| `GET /debug/console` | — | Recent browser console logs and page errors (nonce-wrapped plain text). |
| `GET /debug/network` | `?filter=...`, `?status=...`, `?method=...` | Captured network requests (nonce-wrapped plain text). |
| `POST /detach` | — | Detach the browser session and shut down the HTTP bridge and tunnel cleanly (no-op in `--persistent` mode). |

</details>

<details>
<summary><strong>Architecture</strong></summary>

```text
Remote AI Agent (any shell with curl)
        │
        │  Layer 4: GET /guide (self-describing plain-text API guide)
        ▼
  tailcat socks curl  ──►  Layer 3: tailcat tunnel (WireGuard + DERP, tc...)
                                   │
                                   ▼
                           Layer 2: Local HTTP bridge (127.0.0.1:<port>)
                                    • 256-bit Bearer auth + brute-force lockout
                                    • Domain/scheme allowlist + confirmation gate
                                    • Nonce content boundaries + terminal supervision
                                    • Mutex-serialized browser execution
                                   │
                                   ▼
                           Layer 1: agent-browser CLI (--session, --json, --content-boundaries)
                                    • Attach mode (--auto-connect / --cdp + --pin-tab)
                                    • Isolated mode (fresh headless/headed Chrome)
```

1. **Layer 1 — `agent-browser` Engine**: Executes browser actions over CDP in either `--attach` mode (existing Chrome with a dedicated pinned tab by default; detaches cleanly without closing your browser) or `--isolated` mode (fresh managed Chrome instance).
2. **Layer 2 — Local HTTP Bridge**: Zero-dependency Go HTTP server bound strictly to `127.0.0.1`. Enforces Bearer authentication, URL validation, confirmation prompts, untrusted content framing, live terminal logging, and mutex serialization so concurrent requests never race.
3. **Layer 3 — `tailcat` Tunnel**: Runs `tailcat --json serve --key=new 80:127.0.0.1:<port>` by default (or `--key=<name|path>` with `--tailcat-key`) to expose the local bridge over an end-to-end encrypted WireGuard+DERP tunnel (no Tailscale login or daemon needed). With `--persistent`, automatically reconnects with exponential backoff (`2s` up to `30s`) if the tunnel exits unexpectedly. Skipped with `--local-only`.
4. **Layer 4 — Self-Describing `GET /guide`**: Inspired by [boldsoftware/shoulder](https://github.com/boldsoftware/shoulder), returns a concise plain-text playbook containing the session's `curl` helper, active restrictions, endpoint examples, and safety rules.

</details>

<details>
<summary><strong>Security Model</strong></summary>

- **256-bit Bearer Auth & Lockout**: Generates a fresh 32-byte (64-hex-character) random token per run checked in constant time, or accepts a stable token (>= 32 chars, no whitespace) via `TAIL_AGENT_BROWSER_TOKEN`. After 10 failed attempts within a 10-minute sliding window, the server locks out requests for 10 minutes with `429 Too Many Requests`.
- **Scheme & Domain Allowlist**: Only `http` and `https` URLs are allowed (`file://`, `chrome://`, `javascript:`, `data:`, and `about:` return `403 Forbidden`). When `--allow-domains` is set, exact hostnames and leading `*.domain` wildcards (`*.example.com` matches subdomains, not `example.com`) are enforced:
  - In **`--attach` mode**, enforced by the HTTP bridge on `POST /open`.
  - In **`--isolated` mode**, enforced by the HTTP bridge **and** passed to `agent-browser --allowed-domains` for in-browser containment (navigations, sub-resources, WebSockets, EventSource, `sendBeacon`, and WebRTC).
- **Per-Response Nonce Content Boundaries**: Untrusted page data from `/state`, `/debug/console`, `/debug/network`, and page titles is wrapped in unique 96-bit per-response nonce markers (`<<<UNTRUSTED_PAGE_CONTENT nonce=...>>> ... <<<END_UNTRUSTED_PAGE_CONTENT nonce=...>>>`) alongside `agent-browser --content-boundaries` to mitigate prompt injection.
- **Real-Time Terminal Supervision**: Every HTTP request is logged locally with timestamp, method, path, action summary, status code, and latency.
- **Human-in-the-Loop Confirmation (`--confirm-actions`)**:
  - `off` (default): No interactive prompts.
  - `destructive`: Prompts `[y/N]` locally before cross-host `/open`, Enter/Return `/press`, `/dialog` accept, actions matching destructive keywords (`delete`, `remove`, `destroy`, `submit`, `pay`, `purchase`, `checkout`, `transfer`, `send`, `confirm`, `logout`, `sign-out`, `revoke`, `reset`, `drop`), or any `--confirm-pattern` regex.
  - `all`: Prompts before every mutating endpoint (`/open`, `/click`, `/fill`, `/press`, `/select`, `/dialog`).
  - Denied actions and non-TTY stdin fail closed with `403 Forbidden`.
- **Instant Teardown**: Pressing `Ctrl+C` (`SIGINT`/`SIGTERM`) — or calling `POST /detach` in ephemeral mode — cleanly stops the HTTP server, closes the `tailcat` tunnel, and detaches `agent-browser` without closing your Chrome window or tabs. In `--persistent` mode, `POST /detach` is a no-op while `Ctrl+C` still detaches and shuts down immediately.

</details>

<details>
<summary><strong>Development &amp; Testing</strong></summary>

`tail-agent-browser` uses the Go 1.23 standard library only (zero external Go dependencies). All unit tests mock subprocess execution, browser commands, and tunneling, so the full suite runs without a live Chrome instance, `agent-browser`, or `tailcat`:

```bash
git clone https://github.com/davidhsv/tail-agent-browser.git
cd tail-agent-browser
go vet ./...
go test -race ./...
```

</details>

## License

MIT — see [LICENSE](LICENSE).
