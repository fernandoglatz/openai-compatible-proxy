# OpenAI Compatible Proxy

[![CI](https://github.com/fernandoglatz/openai-compatible-proxy/actions/workflows/ci.yml/badge.svg)](https://github.com/fernandoglatz/openai-compatible-proxy/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/github/go-mod/go-version/fernandoglatz/openai-compatible-proxy)](go.mod)

A smart proxy service that provides unified API access to [LM Studio](https://lmstudio.ai/) through multiple API formats: OpenAI, Anthropic, Ollama, and LM Studio native. Built with energy efficiency in mind, featuring automatic Wake-on-LAN for sleeping hosts.

## ✨ Features

- 🔄 **Multi-API Support**: Translate between OpenAI, Anthropic, Ollama, and LM Studio API formats
- 🤖 **Anthropic-Compatible**: Proxies LM Studio's `/v1/messages` (0.4.1+), so Claude Code and the Anthropic SDK can use local models
- 🦙 **Ollama Chat & Generate**: `/api/chat` and `/api/generate` translated to LM Studio, with streaming, tools, images and structured output
- 🌊 **Streaming Support**: Efficient token streaming for real-time LLM responses
- 🔌 **Wake-on-LAN**: Automatically wake sleeping LM Studio hosts on-demand
- 💾 **Model Caching**: Model metadata persisted in an embedded SQLite file — no database server to run
- 📚 **Swagger Documentation**: Interactive API documentation at `/swagger-ui/`
- 🐳 **Docker Support**: Multi-platform images (amd64/arm64) with Docker Compose
- 🔒 **Token Authentication**: Multiple revocable Bearer tokens guarding the OpenAI API
- 🎯 **Model Name Resolution**: A repo name, display name or `name:latest` is rewritten to the LM Studio id it means, so clients don't hit "No models loaded"
- 📊 **Session Dashboard**: Live view of queued and running sessions at `/ui/`, with stop, drop, reorder, pause and model controls
- 🚦 **Sticky-Session Scheduler**: Serialize generation requests so the local model keeps one agent's context warm, switching sessions only after an idle window or a completed turn

## 🚀 Quick Start

### Using Docker Compose (Recommended)

1. Clone the repository:
```bash
git clone https://github.com/fernandoglatz/openai-compatible-proxy.git
cd openai-compatible-proxy
```

2. Configure `conf/application.yml`:
```yaml
openai:
  api-keys:                 # Tokens accepted by the proxy on /v1/* and /api/v1/*
    - "sk-my-first-token"
    - "sk-my-second-token"

lm-studio:
  url: "http://your-lm-studio-host:1234"   # Update with your LM Studio URL
  api-key: ""                              # Only if your LM Studio requires one
  wol:
    enabled: true
    mac-address: "XX:XX:XX:XX:XX:XX"  # Your LM Studio host MAC address
```

3. Start the stack:
```bash
docker-compose up -d
```

4. Access the service:
- API: `http://localhost:8080`
- Swagger UI: `http://localhost:8080/swagger-ui/`

### Sticky-Session Scheduler

When multiple agents (e.g. opencode subagents) share one local model, interleaving
their requests forces expensive context re-evaluation on every switch. The scheduler
runs one generation at a time and keeps the active session warm:

```yaml
scheduler:
  enabled: true
  idle-timeout: 10s          # how long the active session keeps priority when idle
  heartbeat-after: 15s       # silence tolerated before keep-alive pings start
  heartbeat-interval: 10s    # gap between pings (see Keep-alive heartbeats below)
  gated-paths:
    - /v1/chat/completions
    - /v1/completions
    - /v1/responses
    - /v1/messages         # Anthropic Messages API
    - /api/v1/chat         # LM Studio native chat
    - /api/chat            # Ollama emulation
    - /api/generate
```

Sessions are identified by the `X-Session-Id` request header (sent by opencode). A
waiting session takes over only after the active session finishes a turn (`stop`) or
stays idle past `idle-timeout`; a turn ending in `tool_calls` holds the slot so the
agent can continue after running its tool. Each API's equivalent is honored: an
Anthropic `stop_reason` of `end_turn`/`max_tokens` releases the slot while `tool_use`
holds it, Ollama's final `"done": true` chunk releases it unless it carries tool calls,
and LM Studio's native `/api/v1/chat` (which runs its tools server-side) releases it on
`chat.end`. Error responses and completed Responses-API turns also release the slot
immediately.

Requests wait in a FIFO queue while another session holds the slot. If a waiting
client disconnects, its request is dropped from the queue, so a freed slot is
never handed to a departed client. Set `enabled: false` to disable scheduling
entirely and forward requests as-is.

#### Keep-alive heartbeats

A queued request sends no bytes until it wins the slot, and even after winning it
stays silent while the model processes the prompt. A CDN or reverse proxy in front
of this service will abort a response that quiet for too long — CloudFront's origin
response timeout defaults to 30s — which surfaces as subagents timing out under load.

While a streamed request waits, the scheduler emits SSE comment lines (`: scheduler
queued`), which every compliant SSE parser discards:

```yaml
scheduler:
  heartbeat-after: 15s       # silence tolerated before pings start
  heartbeat-interval: 10s    # gap between pings; keep below your CDN's timeout
```

Heartbeats apply only to `"stream": true` requests, since bytes cannot be injected
into a single JSON body. The Ollama routes are never heartbeated: they stream NDJSON,
and Ollama clients fail on any line that is not a JSON object. `heartbeat-after` keeps the fast path untouched: a request
that never stalls is never heartbeated and reports its true HTTP status. Once a
heartbeat is sent the response is committed as `200`, so a later upstream error is
reported in-band rather than as a status code — the scheduler still reads the intended
status internally and releases the slot immediately. Set `heartbeat-interval: 0` to
disable.

### Building from Source

**Prerequisites:**
- Go 1.25 or later

No database server is needed. SQLite is embedded in the binary (pure Go, so builds stay
`CGO_ENABLED=0`), and the database file plus its schema are created on first run at the
path set by `data.sqlite.path`.

```bash
# Install dependencies
go mod download

# Build the binary
go build -o bin/app .

# Run
./bin/app
```

## 📖 API Endpoints

### OpenAI Compatible API

These routes require a Bearer token from `openai.api-keys` (see [Authentication](#-authentication)).

```bash
# List models
curl http://localhost:8080/v1/models \
  -H "Authorization: Bearer sk-my-first-token"

# Chat completion (proxied to LM Studio)
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-my-first-token" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "your-model",
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

### Anthropic-compatible API (LM Studio 0.4.1+)

`POST /v1/messages` is forwarded to LM Studio. Authenticate with `x-api-key` (what the
Anthropic SDK sends) or a Bearer token; rejections use the Anthropic error shape.

```bash
curl http://localhost:8080/v1/messages \
  -H "x-api-key: sk-my-first-token" \
  -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{"model": "your-model", "max_tokens": 256, "messages": [{"role": "user", "content": "Hello!"}]}'
```

To run Claude Code on a local model through the proxy:

```bash
ANTHROPIC_BASE_URL=http://localhost:8080 ANTHROPIC_API_KEY=sk-my-first-token claude --model your-model
```

### Ollama API

`/api/chat` and `/api/generate` are translated to LM Studio's chat/completions (or
`/v1/completions` for `"raw": true`) and answered in Ollama's NDJSON format; send
`"stream": false` for a single JSON object. Supported: `options` (`temperature`,
`top_p`, `top_k`, `min_p`, `num_predict`, `stop`, `seed`, penalties), `images`, `tools`
and `tool_calls`, `format` (`"json"` or a JSON schema), and thinking output. `num_ctx`
is ignored, since LM Studio fixes the context length when it loads a model. A generate
call with an empty prompt (Ollama's "load model") is answered immediately. These two
routes are authenticated; the read-only Ollama routes are not.

```bash
# Chat (streams NDJSON)
curl http://localhost:8080/api/chat \
  -H "Authorization: Bearer sk-my-first-token" \
  -d '{"model": "your-model", "messages": [{"role": "user", "content": "Hello!"}]}'

# Generate, single JSON response
curl http://localhost:8080/api/generate \
  -H "Authorization: Bearer sk-my-first-token" \
  -d '{"model": "your-model", "prompt": "Why is the sky blue?", "stream": false}'

# List models
curl http://localhost:8080/api/tags

# Show model details
curl http://localhost:8080/api/show \
  -H "Content-Type: application/json" \
  -d '{"model": "your-model"}'

# Get version
curl http://localhost:8080/api/version
```

### LM Studio Native API
```bash
# List models
curl http://localhost:8080/api/v0/models

# Get specific model
curl http://localhost:8080/api/v0/models/{model-id}
```

### LM Studio native v1 API (LM Studio 0.4.0+)

Authenticated — send a token from `openai.api-keys` when any are configured.

```bash
# List models (served from the local store, so it works while the host is asleep)
curl http://localhost:8080/api/v1/models \
  -H "Authorization: Bearer $TOKEN"

# Load a model
curl http://localhost:8080/api/v1/models/load \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"model": "google/gemma-4-26b-a4b"}'

# Chat (stateful; pass previous_response_id to continue a conversation)
curl http://localhost:8080/api/v1/chat \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"model": "google/gemma-4-26b-a4b", "input": "Hi"}'
```

## ⚙️ Configuration

All configuration is managed through `conf/application.yml`:

```yaml
server:
  listening: "0.0.0.0:8080"
  context-path: "/"

data:
  sqlite:
    path: "data/openai-compatible-proxy.db"   # created on first run; relative to the working directory

openai:
  api-keys: []   # Tokens accepted by the proxy; empty disables authentication

lm-studio:
  url: "http://localhost:1234"
  api-key: ""    # Single token sent upstream to LM Studio
  timeout: 600s  # Long timeout for LLM generation
  exact-model-ids: false   # true disables model name resolution
  wol:
    enabled: true
    mac-address: "00:00:00:00:00:00"
    broadcast-address: "255.255.255.255:9"
    max-retries: 10
    retry-wait: 5s

log:
  level: TRACE  # DEBUG, INFO, WARN, ERROR
  format: TEXT  # TEXT or JSON
  colored: true
```

### Session dashboard

`/ui/` shows the sessions the scheduler tracks (the `X-Session-Id` of each agent), live:
who holds the model, who's waiting and how long, each session's last prompt, model and
client, how its last turn ended, plus the LM Studio host and its models.

From the dashboard you can:

- **Stop** a running generation. The proxy aborts the upstream call and the client gets
  an error.
- **Drop (✕)** a session's waiting requests. They get `503` (an SSE error event if they
  were already receiving keep-alive pings).
- **Prioritize (↑)** a waiting session, or **End hold** when a session keeps the slot
  for its grace window.
- **Pause** the scheduler. New prompts wait in the queue and the running one finishes.
  Through a CDN with a response timeout (CloudFront: 60s), a long pause makes queued
  requests time out.
- **Load or unload** models, and **Wake PC**. Model actions never wake a sleeping host;
  only the Wake button sends the magic packet.

Sessions idle for 30 minutes drop off the list. Everything is in memory, so a restart
clears it.

The dashboard stays off (`404`) until one of these is configured:

```yaml
ui:
  password: "a-long-random-password"   # password login, for a local install you expose
  trusted-proxies: ["172.16.0.0/12"]   # a reverse proxy that authenticates users itself
  forwarded-user-header: X-Forwarded-User
```

- **Password**: a login page that sets an `HttpOnly`, `SameSite=Strict` session cookie
  valid for 7 days. Failed logins lock the form for a minute after 5 failures within a
  minute.
- **Trusted proxy**: a request whose TCP peer is in `trusted-proxies` and carries the
  user header is signed in as that user. The check uses the connection's address, never
  `X-Forwarded-For`, so a client that reaches the port directly can't pose as the proxy.
- Dashboard actions also require the header `X-Requested-With: dashboard`, which the
  page sends and a cross-site form can't.
- A dashboard login is not an API credential: the model APIs still require a token from
  `openai.api-keys`.

#### Behind Traefik with OAuth

Route only `/ui` through your authentication middleware, so API clients such as
opencode, which can't follow a browser login, keep using their tokens on the main
router:

```yaml
labels:
  - "traefik.http.routers.llm.rule=Host(`llm.example.com`)"
  - "traefik.http.routers.llm-ui.rule=Host(`llm.example.com`) && PathPrefix(`/ui`)"
  - "traefik.http.routers.llm-ui.middlewares=oauth"   # e.g. traefik-forward-auth
```

Then set `ui.trusted-proxies` to the address Traefik connects from (its Docker network,
e.g. `172.16.0.0/12`). If a CDN sits in front, it must forward cookies and must not
cache `/ui*`.

### Model name resolution

LM Studio loads a model on demand only for its exact id. Any other name gets
`400 No models loaded`, which blames loading rather than the name. Names copied into
clients by hand rarely match: a Hugging Face repo name
(`Qwen3.8-27B-...-v1-NVFP4-GGUF`), a display name, or Ollama's `name:latest`.

Before forwarding a generation request (`/v1/*`, `/api/v1/*`, `/api/chat`,
`/api/generate`), the proxy rewrites its `"model"` to the LM Studio id it refers to.
Model downloads (`/api/v1/models/download`) are exempt, because they name a model
that isn't installed yet.
It checks the models stored by the last sync, so this works while the host sleeps.
Rules are tried strictest first:

1. The exact id is forwarded untouched, byte for byte.
2. A case-insensitive match on the id or the display name.
3. A normalized match: lowercase, no publisher or path, no `:tag`, no file extension,
   and no format or quantization words (`gguf`, `mlx`, `nvfp4`, `q4_k_m`, `bf16`...).
4. A whole-token prefix: `qwen3.8-27b` resolves to the only model whose name starts
   that way.

A rule applies only when it points to exactly one model. An ambiguous or unknown name
is forwarded unchanged, so LM Studio reports its own error. Each rewrite is logged
(`Resolved model "..." to LM Studio id "..."`). Set `lm-studio.exact-model-ids: true`
to turn this off.

## 🔐 Authentication

The proxy accepts **multiple** tokens, so each client can have its own token that you
can rotate or revoke independently. LM Studio upstream uses a **single** key.

```yaml
openai:
  api-keys:
    - "sk-laptop-token"
    - "sk-phone-token"

lm-studio:
  api-key: ""   # optional, only if your LM Studio requires a key
```

Clients authenticate with a standard OpenAI Bearer token, so any OpenAI SDK works
unchanged by pointing `base_url` at the proxy and `api_key` at one of your tokens.
Anthropic clients may send the token as `x-api-key` instead:

```bash
curl http://localhost:8080/v1/models \
  -H "Authorization: Bearer sk-laptop-token"
```

Behavior:

- **Scope**: the `/v1/*`, `/api/v1/*`, `/api/chat` and `/api/generate` routes are
  authenticated. The read-only Ollama routes (`/api/tags`, `/api/show`, `/api/version`),
  the LM Studio legacy routes (`/api/v0/*`), `/health`, and `/swagger-ui/` remain open.
- **Empty `api-keys`**: authentication is disabled and a warning is logged at startup.
- **Rejection**: a missing or unknown token gets `401` with an OpenAI-shaped error
  body (`invalid_api_key`), which OpenAI SDK clients parse natively. On `/v1/messages`
  the body is Anthropic-shaped (`authentication_error`) instead.
- **Token isolation**: the caller's `Authorization` and `x-api-key` headers are
  stripped before the request is forwarded, and replaced with `lm-studio.api-key` when configured. Your
  proxy tokens are never exposed to LM Studio.

### Environment Variables

- `PROFILE`: Set environment profile (defaults to `dev`)
- `TZ`: Timezone (e.g., `America/Sao_Paulo`)

## 🏗️ Architecture

The project follows a clean hexagonal architecture:

```
internal/
├── controller/          # HTTP handlers (Gin)
├── core/
│   ├── common/         # Route setup, logging, shared utils
│   ├── entity/         # Domain entities
│   ├── model/          # DTOs and requests/responses
│   ├── port/           # Service and repository interfaces
│   ├── service/        # Business logic
│   └── server/         # HTTP server setup
└── infrastructure/
    ├── api/            # External API clients
    ├── config/         # Configuration management
    └── repository/     # Data persistence
```

### Key Components

- **Proxy Controller**: Forwards requests to LM Studio with streaming support
- **LM Studio Service**: Handles WOL, retries, and model synchronization
- **Model Service**: CRUD operations for model metadata in SQLite

### Energy-Efficient Workflow

1. **On Request**: If LM Studio host is asleep, proxy sends Wake-on-LAN magic packet
2. **During Use**: Proxy forwards requests to LM Studio

This lets the LM Studio host sleep when unused and wake on demand.

## 🔧 Development

### Run Tests
```bash
go test -v ./...
```

### Static Analysis
```bash
go vet ./...
```

### Regenerate Swagger Docs
```bash
swag init --parseDependency --parseInternal
```

### View Logs
```bash
# Docker Compose
docker-compose logs -f backend

# Direct binary
./bin/app  # Logs to stdout
```

## 🐳 Docker

### Pull Pre-built Image
```bash
docker pull ghcr.io/fernandoglatz/openai-compatible-proxy:latest
```

### Build Multi-Platform Image
```bash
docker buildx build --platform linux/amd64,linux/arm64 -t openai-compatible-proxy:latest .
```

### Healthcheck

The image's `HEALTHCHECK` runs `/app/main healthcheck`, which reads `server.listening`
and `server.context-path` from `conf/application.yml` and probes `/health` there. A
non-default port, such as host networking on `8082`, is checked correctly.

## 🔐 Security Considerations

- Set `openai.api-keys` before exposing the proxy beyond localhost; when it is empty
  the `/v1/*` and `/api/v1/*` routes are unauthenticated (see [Authentication](#-authentication))
- Only `/v1/*` and `/api/v1/*` are authenticated. Put the Ollama (`/api/tags`, `/api/show`,
  `/api/version`) and LM Studio legacy (`/api/v0/*`) routes behind a reverse proxy or
  network isolation if they should not be public
- Terminate TLS at a reverse proxy — over plain HTTP, Bearer tokens travel in cleartext
- Treat `conf/application.yml` as a secret; do not commit real tokens
- Restrict access to the SQLite file and the volume holding it; it is readable by anyone
  with filesystem access to the host
- Consider network isolation for LM Studio host

## 🤝 Contributing

Contributions are welcome! Please feel free to submit a Pull Request.

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

## 📝 License

This project is licensed under the Apache License 2.0 - see the [LICENSE](LICENSE) file for details.

## 🙏 Acknowledgments

- [LM Studio](https://lmstudio.ai/) - Local LLM hosting
- [Gin](https://github.com/gin-gonic/gin) - HTTP web framework
- [SQLite](https://sqlite.org/) - Embedded database, via [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite)

## 📬 Support

- **Documentation**: [API.md](API.md) for detailed API reference
- **Issues**: [GitHub Issues](https://github.com/fernandoglatz/openai-compatible-proxy/issues)
- **Discussions**: [GitHub Discussions](https://github.com/fernandoglatz/openai-compatible-proxy/discussions)

---

**Note**: This proxy is designed for local/private LLM deployments. For production use with sensitive data, ensure proper security measures are in place.
