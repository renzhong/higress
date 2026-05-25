# a2a-agent-card

Higress wasm plugin that fronts an upstream A2A (Agent-to-Agent) agent so that
clients discover the agent **through the gateway** instead of dialing the
agent's internal address.

This is **A1** in the broader Higress A2A gateway roadmap (see
[`zrz_a2a` branch notes](../../../../docs/a2a-roadmap.md) — TODO). The follow-up
plugins are:

| Stage | Plugin | What it adds |
| ---   | ---    | ---          |
| A1 (this) | `a2a-agent-card` | AgentCard discovery (fetch + rewrite + cache) |
| A2.1 | (extend `jsonrpc-converter`) | A2A method constants + taskId/contextId headers |
| A2.2 | `a2a-router` | REST↔JSON-RPC unified `x-envoy-a2a-*` headers, version check |
| A2.3 | (EnvoyFilter template) | task-id consistent-hash LB on SSE |

## What it does

When a client sends `GET /.well-known/agent-card.json` to the gateway, this
plugin intercepts the request, fetches the upstream agent's AgentCard (cached
in memory with a configurable TTL), rewrites every
`supportedInterfaces[].url` to a configured gateway URL, and returns the
rewritten card. All other requests bypass the plugin and flow normally to the
upstream agent.

Scope (A1):

- **Single upstream agent per route.** Multi-agent aggregation is A2.x.
- **A2A v1.0 only.** Mismatched `protocolVersion` only logs a warning; strict
  rejection is the responsibility of the future `a2a-router` plugin (A2.2).
- **Read-only on the response body.** SSE flows are not buffered or rewritten.

## Config

```yaml
publishPath:   /.well-known/agent-card.json    # gateway-side path the plugin serves
upstreamPath:  /.well-known/agent-card.json    # path on the upstream agent
gatewayURL:    http://localhost:8080           # rewritten into supportedInterfaces[].url
ttlSeconds:    60                              # cache TTL
serviceSource: dns                             # dns | k8s | nacos | ip
serviceName:   demo-a2a                        # NOTE: no ".dns" suffix — the SDK appends it
servicePort:   9200
domain:        host.docker.internal            # required when serviceSource=dns
```

## How requests flow

```
client ── GET /.well-known/agent-card.json ──▶ Higress
                                                │
                                                ├── path matches publishPath?
                                                │     yes ─▶ check cache
                                                │             │ hit & fresh ─▶ return cached body (200)
                                                │             │ miss / stale ─▶ HttpCall upstream
                                                │                                ├─ rewrite supportedInterfaces[].url
                                                │                                ├─ store in cache
                                                │                                └─ return rewritten body (200)
                                                │     no  ─▶ continue to upstream
```

On fetch failure the previously cached body is reused (stale-while-error). If
the cache is empty and the fetch fails, the gateway returns 502 with a JSON
error body.

## Build

The plugin uses native Go's `wasip1` target — no TinyGo needed:

```bash
cd plugins/wasm-go/extensions/a2a-agent-card
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .
```

The output is a ~6 MB wasm file that you can load via a `WasmPlugin` CR or
through the Higress console's `/v1/wasm-plugins` API.
