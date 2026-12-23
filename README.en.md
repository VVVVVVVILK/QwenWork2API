# QwenWork2API

<p align="center">
  <a href="README.md">简体中文</a> | <strong>English</strong>
</p>

`QwenWork2API` is a multi-protocol AI gateway for QwenWork China (`CN`) and International (`Global`), built with a dual-region multi-account load-balancing pool, session token management, reasoning effort control, multimodal vision overrides, a Token usage analytics dashboard, an independent proxy pool, and an embedded single-page Web console. It ships as a zero-dependency single binary for Windows, Linux, macOS, and Android ARM64.

> **⚠️ Important Compliance Notice**: This project is strictly intended for personal learning and technical research. Commercial distribution, API resale, paid deployment services, public or paid shared pools, or any use violating upstream platform Terms of Service or applicable laws is strictly prohibited. By downloading, building, or using this project, you agree to the [Disclaimer](#disclaimer) below.

- **Author**: `VILK`
- **Version**: `v1.1.1`
- **License**: [MIT License](LICENSE)
- **Tech Stack**: Go 1.24+ Standard Library only (zero third-party runtime dependencies, `CGO_ENABLED=0`, Web console embedded via `go:embed`)

---

## Core Features

- **Dual-Region (`CN` + `Global`) Multi-Account Pool**
  - Built-in official presets for China (`gateway.qwenwork.cn`) and International (`gateway.qwenwork.ai`) sites with strict gateway origin allowlist validation (official domains and `*.vpc.qwenwork.cn/.ai` only).
  - Three account onboarding flows: **PKCE (`S256`) Device Authorization**, **Personal Access Token (PAT)** exchange (`/api/v1/jobToken/exchange`), and **Direct Access / Refresh Token Import** (with automatic renewal and profile completion).
  - Live `auths/` directory scanning with lossless JSON write-back, 15-minute sticky sessions, cyclic load balancing, exhausted/expired status recognition with per-request failover, real-time plan/daily·monthly·long-term credit tracking, and credit history attribution.
- **Login Validity & Auto-Renew Toggle**
  - Per-account `auto_renew` toggle (defaults to enabled for full backward compatibility). The console displays remaining login validity alongside a one-click **Auto-Renew / Manual** toggle badge plus a **Renew Now** button.
  - Per-account mutex prevents concurrent duplicate consumption of one-time `refresh_token` rotations; the background scheduler only auto-renews accounts with `auto_renew` enabled.
- **Multi-Protocol Conversion & Pass-Through (`OpenAI Chat` / `OpenAI Responses` / `Anthropic Messages`)**
  - Exposes `GET /v1/models`, `POST /v1/chat/completions`, `POST /v1/responses`, and `POST /v1/messages`.
  - Automatically uses lossless pass-through when the client protocol matches the target model's native format, or performs seamless bidirectional conversion across protocols (preserving streaming SSE, non-streaming stream aggregation with 15s keepalive heartbeats, multimodal images, Tool Calling, and Thinking/Reasoning deltas).
  - Built-in `SessionTokenManager` deterministically maps arbitrary session keys to stable v5 UUIDs for upstream Prompt Cache reuse, proactively renews short-lived session tokens before expiration, and performs fingerprint-scoped invalidation with single retry on `401`.
- **End-to-End Reasoning Effort Control & `model@effort` Suffix Selection**
  - Compact per-model reasoning effort selector in the Web console (`routing.model_efforts`), including `none` to disable thinking.
  - Strict four-level priority: `model@<effort>` suffix (e.g., `qwen3.8-max@xhigh`, `intl/claude-sonnet-4.5@none`) > explicit client request parameters > console per-model setting > upstream catalog default, injected accurately for all three upstream protocol formats.
- **Dynamic Model Catalog & Multimodal Vision Override**
  - Syncs live model catalogs per region (regions without active accounts never expose synthetic models), extracting context window, vision capability, reasoning efforts, promotional badges, and billing rates.
  - Supports manual vision overrides (`routing.model_vision`) from the console, reflected immediately in `/v1/models` (`multimodal`). Image content blocks are always forwarded/converted without gateway-side blocking.
- **Token Usage Analytics Dashboard**
  - Captures real input, output, and cache-hit tokens across all three protocols (including raw SSE pass-through, cross-protocol streaming, and non-streaming requests), persisted atomically to `data/token_usage.json` (90-day daily/per-model retention plus the latest 200 request records).
  - Pure native SVG interactive dashboard with zero external CDNs: Today vs. Yesterday comparison KPIs, 7/14/30-day stacked bar & smooth Bezier trend chart, model share donut chart with three-way hover sync, detailed breakdown tables, and one-click reset.
- **Independent Proxy Pool & Per-Account Outbound Binding**
  - Pure Go standard library support for `http://`, `https://`, `socks5://`, and `socks5h://` proxies with multi-line URI, Base64, and Clash YAML bulk import, credential masking, and latency health checks.
  - Direct connection by default, with separate default outbound policies for `CN` and `Global`, per-account fixed node binding, and per-login proxy selection.
- **Batch Account Import/Export & Separated Authentication**
  - Export selected or all accounts into lossless JSON backup bundles (with risk confirmation), and import backup bundles, JSON arrays, or NDJSON with skip/overwrite conflict handling and default site override.
  - Salted SHA-256 panel password completely separated from gateway API keys (`qw-` prefix); upstream errors are truncated and redacted before returning to clients.
- **Android ARM64 Support**
  - Standalone Android ARM64 Release APK featuring a compiled Go core, foreground keep-alive service, and system/VPN Fake-IP DNS compatibility, listening on `127.0.0.1:8686` with storage isolated inside the app's private directory.

---

## Quick Start

Requires **Go 1.24+** (not required when using prebuilt release archives).

### Option 1: Windows One-Click Launcher

Double-click or run `start.bat` from the project root:

```bat
start.bat
```

### Option 2: Run from Command Line

```bash
# Run all unit tests
go test ./...

# Start the gateway (auto-creates default config.json on first run, listening on 0.0.0.0:8686)
go run ./cmd/qwenwork2api -config config.json
```

### Cross-Platform Single-Binary Builds (Zero External Dependencies)

```bash
# Windows amd64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o qwenwork2api.exe ./cmd/qwenwork2api

# Linux amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o qwenwork2api ./cmd/qwenwork2api

# Linux arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o qwenwork2api ./cmd/qwenwork2api

# macOS arm64
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o qwenwork2api ./cmd/qwenwork2api
```

Open `http://127.0.0.1:8686` in your browser, set your admin panel password via the setup wizard, and add `CN` or `Global` accounts.

---

## Configuration & Environment Variables

See [config.example.json](config.example.json):

```json
{
  "listen": "0.0.0.0:8686",
  "panel_auth": {
    "password_hash": ""
  },
  "api_keys": [],
  "auth_dir": "./auths",
  "data_dir": "./data",
  "log_level": "info",
  "upstream": {
    "cn_gateway": "",
    "intl_gateway": ""
  },
  "retry": {
    "max_retries": 3,
    "base_backoff_ms": 500,
    "max_backoff_ms": 8000,
    "renew_lead_sec": 600,
    "refresh_lead_sec": 300,
    "balance_interval_min": 30,
    "model_sync_interval_min": 15
  },
  "routing": {
    "prefix_mode": "both",
    "disabled_models": [],
    "aliases": {},
    "model_efforts": {},
    "model_vision": {}
  }
}
```

- `listen`: Bind address, defaults to `0.0.0.0:8686`.
- `panel_auth.password_hash`: Admin panel password hash (generated automatically on first setup; do not enter plaintext).
- `api_keys`: Gateway API keys (generate `qw-` keys in the console); when empty, gateway endpoints do not require an API key.
- `auth_dir` / `data_dir`: Directories for account credentials and runtime data (proxy pool, credit history, and 90-day `token_usage.json`).
- `routing`: `prefix_mode` accepts `both` / `bare` / `prefixed`; `aliases` supports cyclic multi-target aliases; `model_efforts` sets per-model default reasoning effort; `model_vision` overrides model multimodal flags.

Supported Environment Variables:
- `QWENWORK_CN_GATEWAY`: Override CN default gateway origin (must satisfy official or `*.vpc.qwenwork.cn/.ai` allowlist)
- `QWENWORK_INTL_GATEWAY`: Override Global default gateway origin (same allowlist validation)
- `QWENWORK_DNS_SERVERS`: Comma-separated custom DNS servers on Android

CLI Flags:
- `-config <path>`: Path to config file (default `config.json`)
- `-listen <addr>`: Temporarily override listen address (e.g., `127.0.0.1:8686`)

---

## API Examples

Once at least one enabled account is added (and an optional `qw-` API key is created), query `/v1/models` to see live model IDs:

### 1. List Models

```bash
curl http://127.0.0.1:8686/v1/models \
  -H "Authorization: Bearer qw-YOUR_API_KEY"
```

### 2. OpenAI Chat Completions (with `cn/` / `intl/` prefix and `model@xhigh` effort suffix)

```bash
curl http://127.0.0.1:8686/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer qw-YOUR_API_KEY" \
  -d '{
    "model": "intl/qwen3.8-max@xhigh",
    "stream": true,
    "messages": [
      {"role": "user", "content": "Write a thread-safe ring buffer in Go."}
    ]
  }'
```

### 3. OpenAI Responses API

```bash
curl http://127.0.0.1:8686/v1/responses \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer qw-YOUR_API_KEY" \
  -d '{
    "model": "intl/<model-id>@high",
    "input": "Summarize Go concurrency in one sentence."
  }'
```

### 4. Anthropic Messages API (Compatible with Claude Code, etc.)

```bash
export ANTHROPIC_BASE_URL="http://127.0.0.1:8686"
export ANTHROPIC_API_KEY="qw-YOUR_API_KEY"

curl http://127.0.0.1:8686/v1/messages \
  -H "Content-Type: application/json" \
  -H "x-api-key: qw-YOUR_API_KEY" \
  -d '{
    "model": "intl/<model-id>@xhigh",
    "max_tokens": 2048,
    "messages": [
      {"role": "user", "content": "Hello"}
    ]
  }'
```

---

## Disclaimer

1. **Personal Learning & Research Only**: This project (`QwenWork2API`) is solely for personal learning, technical exchange, and protocol interoperability research. Using this project (or its source code, binaries, or derived services) for commercial sale, API resale, paid deployment, public or paid shared pools, or any illegal purpose is strictly prohibited.
2. **No Official Affiliation or Endorsement**: This is an independently developed open-source utility with no affiliation, partnership, authorization, or endorsement from QwenWork or any other upstream platform or organization. All product names, trademarks, and service rights belong to their respective owners.
3. **Compliance & Risk Responsibility**: Accessing upstream endpoints via third-party gateways or unofficial clients may violate upstream Terms of Service (ToS) and may lead to account restrictions, credit forfeiture, suspension, or other compliance risks. Users must evaluate and bear all risks and responsibilities within applicable laws and personal use; the author assumes no liability for any direct or indirect damages.
4. **Acceptance of Terms**: Downloading, cloning, compiling, deploying, or using any part of this project constitutes full reading, understanding, and agreement to all clauses above. If you do not agree, stop using and delete all files of this project immediately.
