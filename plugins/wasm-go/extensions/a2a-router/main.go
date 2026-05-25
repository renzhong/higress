// Copyright (c) 2026 Alibaba Group Holding Ltd.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// a2a-router: protocol-aware front for A2A v1.0 traffic.
//
// What it does (request headers phase only — never touches body):
//
//   1. Enforces A2A-Version. By default only "1.0" is accepted; mismatch
//      returns 406 with a JSON-RPC VersionNotSupported error.
//   2. Recognises the A2A REST binding (POST /messages, GET /tasks/{id},
//      POST /tasks/{id}:cancel, etc.) and emits a unified set of headers
//      so that downstream policies can key off them regardless of whether
//      the client speaks JSON-RPC or REST:
//
//         x-envoy-a2a-method        canonical A2A method name
//         x-envoy-a2a-task-id       extracted from the URL path when present
//         x-envoy-a2a-binding       "REST" or "JSON-RPC"
//
//   3. For JSON-RPC bindings, defers to jsonrpc-converter (which emits the
//      same header names). a2a-router does NOT re-parse the body to avoid
//      buffering SSE flows.
//
// Config:
//
//     supportedVersions: ["1.0"]              # default; mismatch -> 406
//     versionHeader:     "A2A-Version"        # client-sent version header
//     strictVersion:     true                 # if false, mismatch warns only
//     jsonRpcPath:       "/"                  # POSTs to this path are
//                                              # treated as JSON-RPC and the
//                                              # router only emits the
//                                              # binding header; the
//                                              # method/taskId are emitted
//                                              # by jsonrpc-converter
//
// Out of scope (intentionally):
//   * AgentCard discovery — that's a2a-agent-card (A1)
//   * Body parsing for JSON-RPC — that's jsonrpc-converter (A2.1)
//   * SecuritySchemes enforcement — use existing key-auth/jwt-auth/oidc

package main

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

func main() {}

func init() {
	wrapper.SetCtx(
		"a2a-router",
		wrapper.ParseConfigBy(parseConfig),
		wrapper.ProcessRequestHeadersBy(onRequestHeaders),
	)
}

const (
	HeaderA2AMethod    = "x-envoy-a2a-method"
	HeaderA2ATaskId    = "x-envoy-a2a-task-id"
	HeaderA2ABinding   = "x-envoy-a2a-binding"
	BindingJSONRPC     = "JSON-RPC"
	BindingREST        = "REST"
	DefaultVersionHdr  = "A2A-Version"
	DefaultJsonRpcPath = "/"
)

type A2ARouterConfig struct {
	supportedVersions []string
	versionHeader     string
	strictVersion     bool
	jsonRpcPath       string
}

func parseConfig(j gjson.Result, c *A2ARouterConfig, lg log.Log) error {
	c.supportedVersions = []string{"1.0"}
	if arr := j.Get("supportedVersions"); arr.Exists() && arr.IsArray() {
		c.supportedVersions = c.supportedVersions[:0]
		for _, v := range arr.Array() {
			c.supportedVersions = append(c.supportedVersions, v.String())
		}
	}
	c.versionHeader = j.Get("versionHeader").String()
	if c.versionHeader == "" {
		c.versionHeader = DefaultVersionHdr
	}
	c.strictVersion = true
	if v := j.Get("strictVersion"); v.Exists() {
		c.strictVersion = v.Bool()
	}
	c.jsonRpcPath = j.Get("jsonRpcPath").String()
	if c.jsonRpcPath == "" {
		c.jsonRpcPath = DefaultJsonRpcPath
	}
	lg.Infof("a2a-router configured: supportedVersions=%v versionHeader=%s strict=%v jsonRpcPath=%s",
		c.supportedVersions, c.versionHeader, c.strictVersion, c.jsonRpcPath)
	return nil
}

// REST routing table. Each entry maps an HTTP-method + path-pattern to a
// canonical A2A method name. Path matching uses anchored regexp so that the
// {taskId} capture group can be reused for x-envoy-a2a-task-id.
type restRoute struct {
	httpMethod string
	pattern    *regexp.Regexp
	a2aMethod  string
}

var restRoutes = []restRoute{
	// Discovery — a2a-agent-card normally handles these, but if the user
	// runs a2a-router alone we still tag them so they show up in access log.
	{"GET", regexp.MustCompile(`^/\.well-known/agent-card\.json$`), "agent/card"},
	{"GET", regexp.MustCompile(`^/agentCard:extended$`), "agent/getExtendedCard"},

	// Push notification configs — order matters: the most-specific
	// patterns come first.
	{"POST", regexp.MustCompile(`^/tasks/(?P<taskId>[^/]+)/pushNotificationConfigs$`), "tasks/pushNotificationConfig/set"},
	{"GET", regexp.MustCompile(`^/tasks/(?P<taskId>[^/]+)/pushNotificationConfigs/[^/]+$`), "tasks/pushNotificationConfig/get"},
	{"GET", regexp.MustCompile(`^/tasks/(?P<taskId>[^/]+)/pushNotificationConfigs$`), "tasks/pushNotificationConfig/list"},
	{"DELETE", regexp.MustCompile(`^/tasks/(?P<taskId>[^/]+)/pushNotificationConfigs/[^/]+$`), "tasks/pushNotificationConfig/delete"},

	// Task lifecycle.
	{"POST", regexp.MustCompile(`^/tasks/(?P<taskId>[^/]+):cancel$`), "tasks/cancel"},
	{"GET", regexp.MustCompile(`^/tasks/(?P<taskId>[^/]+):subscribe$`), "tasks/subscribe"},
	{"GET", regexp.MustCompile(`^/tasks/(?P<taskId>[^/]+)$`), "tasks/get"},
	{"GET", regexp.MustCompile(`^/tasks$`), "tasks/list"},

	// Messaging.
	{"POST", regexp.MustCompile(`^/messages:stream$`), "message/stream"},
	{"POST", regexp.MustCompile(`^/messages$`), "message/send"},
}

// classifyREST returns the canonical A2A method + extracted taskId for an
// (httpMethod, path) pair. Returns ("", "") if nothing matched.
func classifyREST(httpMethod, path string) (a2aMethod, taskId string) {
	// Strip query string so we match on path only.
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	for _, r := range restRoutes {
		if r.httpMethod != httpMethod {
			continue
		}
		m := r.pattern.FindStringSubmatch(path)
		if m == nil {
			continue
		}
		taskId = ""
		for i, name := range r.pattern.SubexpNames() {
			if name == "taskId" && i < len(m) {
				taskId = m[i]
				break
			}
		}
		return r.a2aMethod, taskId
	}
	return "", ""
}

func onRequestHeaders(ctx wrapper.HttpContext, c A2ARouterConfig, lg log.Log) types.Action {
	// 1. Version check (only applied when the header is actually present; an
	// absent header is treated as 1.0 because that's the version we publish).
	if v, _ := proxywasm.GetHttpRequestHeader(c.versionHeader); v != "" {
		if !slices.Contains(c.supportedVersions, v) {
			if c.strictVersion {
				return replyVersionError(c.supportedVersions, v)
			}
			lg.Warnf("a2a-router: client sent unsupported version %q (allowed=%v); continuing because strictVersion=false", v, c.supportedVersions)
		}
	}

	httpMethod := ctx.Method()
	path := ctx.Path()

	// 2. JSON-RPC binding: defer body-level parsing to jsonrpc-converter,
	// just tag the binding for observability.
	if httpMethod == "POST" && stripQuery(path) == c.jsonRpcPath {
		_ = proxywasm.ReplaceHttpRequestHeader(HeaderA2ABinding, BindingJSONRPC)
		return types.ActionContinue
	}

	// 3. REST binding.
	a2aMethod, taskId := classifyREST(httpMethod, path)
	if a2aMethod == "" {
		// Not an A2A REST path — pass through without tagging.
		return types.ActionContinue
	}
	_ = proxywasm.ReplaceHttpRequestHeader(HeaderA2ABinding, BindingREST)
	_ = proxywasm.ReplaceHttpRequestHeader(HeaderA2AMethod, a2aMethod)
	if taskId != "" {
		_ = proxywasm.ReplaceHttpRequestHeader(HeaderA2ATaskId, taskId)
	}
	return types.ActionContinue
}

func stripQuery(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

// replyVersionError sends a JSON-RPC-style error response. We return HTTP 406
// (Not Acceptable) which matches the semantics of "client asked for a
// version we don't speak."
func replyVersionError(supported []string, got string) types.Action {
	// %q quotes `got` as a JSON string; %s embeds joinJSON's output (already a
	// JSON array literal) verbatim.
	body := fmt.Sprintf(
		`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"VersionNotSupported","data":{"got":%q,"supported":%s}}}`,
		got, joinJSON(supported),
	)
	_ = proxywasm.SendHttpResponse(http.StatusNotAcceptable, [][2]string{
		{"content-type", "application/json"},
		{"x-higress-a2a-error", "version-not-supported"},
	}, []byte(body), -1)
	return types.ActionContinue
}

// joinJSON produces a JSON-array string for the supported-versions list,
// avoiding a json.Marshal dependency in the hot path.
func joinJSON(vs []string) string {
	var sb strings.Builder
	sb.WriteByte('[')
	for i, v := range vs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('"')
		sb.WriteString(v)
		sb.WriteByte('"')
	}
	sb.WriteByte(']')
	return sb.String()
}
