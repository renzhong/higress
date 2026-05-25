# A2A gateway samples

Reference configurations for the **A2A v1.0 gateway** built on top of Higress.

The three plugins involved:

| Plugin | Stage | Role |
| --- | --- | --- |
| [`a2a-agent-card`](../../plugins/wasm-go/extensions/a2a-agent-card) | A1 | Intercept the well-known endpoint, fetch the upstream AgentCard, rewrite `supportedInterfaces[].url` |
| [`jsonrpc-converter`](../../plugins/wasm-go/extensions/jsonrpc-converter) | A2.1 | Pull the A2A `method`, `taskId`, `contextId` out of the JSON-RPC body into Envoy headers |
| [`a2a-router`](../../plugins/wasm-go/extensions/a2a-router) | A2.2 | Same job for the REST binding (no body parsing) + `A2A-Version` enforcement |

Together they expose three headers that every downstream policy can rely on:

```
x-envoy-a2a-method       e.g. message/send, tasks/get, tasks/cancel
x-envoy-a2a-task-id      stable across the lifetime of a task
x-envoy-a2a-binding      "JSON-RPC" or "REST"
```

## Files

| File | What it does |
| --- | --- |
| [`task-affinity-envoyfilter.yaml`](./task-affinity-envoyfilter.yaml) | Ring-hash LB keyed on `x-envoy-a2a-task-id`. Required when the upstream agent fleet holds in-memory task state. |
| [`method-rate-limit.yaml`](./method-rate-limit.yaml) | `cluster-key-rate-limit` config that throttles per A2A method (e.g. cap `tasks/cancel` at 5 qps to deflect runaway clients). |
| [`access-log-envoyfilter.yaml`](./access-log-envoyfilter.yaml) | Adds the three A2A headers to the gateway access log so each line tells you which task and which method drove it. |
