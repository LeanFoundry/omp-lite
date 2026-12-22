# mg-nano

LLM API translation inside your Go program. Your code speaks OpenAI Chat
Completions; mg-nano sends each model's provider its own API: Anthropic
Messages, OpenAI Responses or Chat Completions. Models that share a name
balance and fail over, and each request writes one JSON call-log line with
tokens, cost and duration.

Website: <https://leanfoundry.github.io/mg-nano/>, with guides for the
[library](https://leanfoundry.github.io/mg-nano/library.html) and the
[server](https://leanfoundry.github.io/mg-nano/server.html).

| Use | Size added |
|---|---|
| Library, in a Go app that already links JSON, slog and an HTTP server | 1.2 MB |
| Library, in a bare Go HTTPS client | 2.6 MB |
| `mg-nano` server, for programs in any language | 9.1 MB static binary |

No cgo. Linux, macOS and Windows. Go 1.26 or newer. One dependency, `gopkg.in/yaml.v3`.

## Library

```sh
go get github.com/LeanFoundry/mg-nano
```

```go
import mgnano "github.com/LeanFoundry/mg-nano"

cfg, err := mgnano.Load("mg-nano.yaml") // or build an mgnano.Config
g, err := mgnano.New(cfg)
defer g.Close(ctx)
client := &http.Client{Transport: g.Transport()} // in memory, no socket
// POST http://mg-nano/v1/chat/completions with any OpenAI client using it
```

- `Transport()` replaces the caller's credentials with the gateway's own key;
  the upstream key comes from the model's `api_key`.
- `SetModels` replaces the model list; the next request uses it.
- Chat Completions carries `thinking_blocks` (Anthropic signatures) and
  `reasoning_items` (Responses `encrypted_content`); send them back on the
  assistant message to continue the reasoning.

## Server

Download an archive for Linux, macOS or Windows (amd64, arm64) from the
[latest release](https://github.com/LeanFoundry/mg-nano/releases/latest),
or build it with Go:

```sh
go install github.com/LeanFoundry/mg-nano/cmd/mg-nano@latest
mg-nano -c example.yaml -check   # load and build, exit 0 or 1
mg-nano -c example.yaml          # serve; GET /readyz answers 200
```

- `listen` is `host:port` or `unix:/path` (mode 0600; a stale socket is removed).
- Without `auth.keys` it refuses a non-loopback address.
- It also serves `/healthz`, `/readyz` and Prometheus `/metrics`.
- SIGINT or SIGTERM waits up to 30 s for running requests.

## Config

See [`example.yaml`](example.yaml) and the
[config reference](https://leanfoundry.github.io/mg-nano/config.html).
Unknown keys are errors.

## License

Apache-2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE).
