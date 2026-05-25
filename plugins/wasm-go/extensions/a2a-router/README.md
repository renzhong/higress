# a2a-router

Protocol-aware front for A2A v1.0 traffic. Stage **A2.2** of the Higress A2A
gateway roadmap (see `a2a-agent-card/README.md` for the overall plan).

This plugin runs in the request-headers phase only — it **never reads or
modifies the HTTP body**, so SSE streams are preserved end-to-end.

## What it does

1. **Version enforcement.** Checks the `A2A-Version` header against a
   configurable whitelist. Default whitelist is `["1.0"]`. When the header
   is present and not on the list, the plugin returns `HTTP 406` with a
   JSON-RPC `VersionNotSupported` error body. A missing header is treated as
   1.0 (since that's the version we publish).

2. **REST-binding classification.** Recognises the A2A v1.0 REST routes and
   emits a unified set of headers regardless of binding, so downstream
   policies don't care whether the client used JSON-RPC or REST:

   | Header | Meaning |
   | --- | --- |
   | `x-envoy-a2a-binding` | `JSON-RPC` or `REST` |
   | `x-envoy-a2a-method` | canonical A2A method name (`message/send`, `tasks/get`, …) |
   | `x-envoy-a2a-task-id` | extracted from the URL path when present |

   For JSON-RPC traffic (POST to `jsonRpcPath`, default `/`), this plugin
   only emits the binding header; method / taskId / contextId are produced
   by [`jsonrpc-converter`](../jsonrpc-converter) which parses the JSON
   body. The two plugins use **the same header names** so any policy keyed
   on those headers works the same way on both bindings.

3. Out of scope (intentional):
   - AgentCard discovery — that's `a2a-agent-card` (A1).
   - JSON-RPC body parsing — that's `jsonrpc-converter` (A2.1).
   - SecuritySchemes enforcement — use existing `key-auth`/`jwt-auth`/`oidc`.

## REST routing table

| HTTP | Path pattern | A2A method |
| --- | --- | --- |
| `POST` | `/messages` | `message/send` |
| `POST` | `/messages:stream` | `message/stream` |
| `GET` | `/tasks` | `tasks/list` |
| `GET` | `/tasks/{taskId}` | `tasks/get` |
| `POST` | `/tasks/{taskId}:cancel` | `tasks/cancel` |
| `GET` | `/tasks/{taskId}:subscribe` | `tasks/subscribe` |
| `POST` | `/tasks/{taskId}/pushNotificationConfigs` | `tasks/pushNotificationConfig/set` |
| `GET` | `/tasks/{taskId}/pushNotificationConfigs` | `tasks/pushNotificationConfig/list` |
| `GET` | `/tasks/{taskId}/pushNotificationConfigs/{configId}` | `tasks/pushNotificationConfig/get` |
| `DELETE` | `/tasks/{taskId}/pushNotificationConfigs/{configId}` | `tasks/pushNotificationConfig/delete` |
| `GET` | `/.well-known/agent-card.json` | `agent/card` |
| `GET` | `/agentCard:extended` | `agent/getExtendedCard` |

## Config

```yaml
supportedVersions: ["1.0"]    # default; anything else returns 406
versionHeader:     A2A-Version
strictVersion:     true       # if false, mismatched version only warn-logs
jsonRpcPath:       "/"        # POST to this path is treated as JSON-RPC
```

## Build

```bash
cd plugins/wasm-go/extensions/a2a-router
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .
```
