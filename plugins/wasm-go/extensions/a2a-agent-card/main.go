// Copyright (c) 2026 Alibaba Group Holding Ltd.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// a2a-agent-card: AgentCard discovery for the A2A (Agent-to-Agent) protocol.
//
// This plugin intercepts the AgentCard well-known endpoint at the Higress edge
// and answers it locally, after fetching the upstream agent's AgentCard via
// an HttpCall and rewriting `interfaces[].url` so that A2A clients always
// reach the agent through the gateway instead of the agent's internal URL.
//
// Scope (A1 of the A2A gateway roadmap):
//   * Single upstream agent per route (aggregation of multiple agents is A2.x).
//   * A2A protocol v1.0 only. The well-known path is "/.well-known/agent-card.json"
//     (renamed from "/agent.json" in spec v0.3).
//   * Fetched AgentCards are cached in-memory with a configurable TTL; on
//     fetch failure the previously cached value is reused.
//
// Config (WasmPlugin.spec.pluginConfig):
//
//     publishPath:   /.well-known/agent-card.json    # path the plugin serves
//     upstreamPath:  /.well-known/agent-card.json    # path on the upstream agent
//     gatewayURL:    http://a2a.local                # rewritten into interfaces[].url
//     ttlSeconds:    60                              # cache TTL
//     serviceSource: dns                             # dns | k8s | nacos | ip
//     serviceName:   demo-a2a.dns
//     servicePort:   9200
//     domain:        host.docker.internal            # required when serviceSource=dns
//
// On a request matching publishPath:
//   1. If a cached body exists and is younger than ttlSeconds, return it.
//   2. Otherwise issue an HttpCall to the upstream, rewrite the result, cache,
//      and return. On failure, fall back to the stale cache (if any) or 502.

package main

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func main() {}

func init() {
	wrapper.SetCtx(
		"a2a-agent-card",
		wrapper.ParseConfigBy(parseConfig),
		wrapper.ProcessRequestHeadersBy(onHttpRequestHeaders),
	)
}

// cardCache is intentionally a plain package-level cache: the proxy-wasm VM
// is single-threaded per worker so explicit locking is unnecessary.
type cardCache struct {
	body      []byte
	fetchedAt time.Time
}

type A2AAgentCardConfig struct {
	publishPath  string
	upstreamPath string
	gatewayURL   string
	ttl          time.Duration
	client       wrapper.HttpClient
	cache        *cardCache
}

// minA2AProtocolVersion: this plugin (and the surrounding gateway plumbing)
// targets A2A v1.0 only. Cards with a different protocolVersion are still
// served — we just emit a warning. Strict rejection is the responsibility of
// the upcoming a2a-router plugin (A2.2).
const minA2AProtocolVersion = "1.0"

func parseConfig(j gjson.Result, c *A2AAgentCardConfig, lg log.Log) error {
	c.publishPath = j.Get("publishPath").String()
	if c.publishPath == "" {
		c.publishPath = "/.well-known/agent-card.json"
	}
	c.upstreamPath = j.Get("upstreamPath").String()
	if c.upstreamPath == "" {
		c.upstreamPath = "/.well-known/agent-card.json"
	}
	c.gatewayURL = j.Get("gatewayURL").String()
	if c.gatewayURL == "" {
		return errors.New("missing gatewayURL in config")
	}

	ttl := j.Get("ttlSeconds").Int()
	if ttl <= 0 {
		ttl = 60
	}
	c.ttl = time.Duration(ttl) * time.Second

	serviceName := j.Get("serviceName").String()
	servicePort := j.Get("servicePort").Int()
	if serviceName == "" || servicePort == 0 {
		return errors.New("invalid service config: serviceName/servicePort required")
	}
	switch j.Get("serviceSource").String() {
	case "k8s":
		c.client = wrapper.NewClusterClient(wrapper.K8sCluster{
			ServiceName: serviceName,
			Namespace:   j.Get("namespace").String(),
			Port:        servicePort,
		})
	case "nacos":
		c.client = wrapper.NewClusterClient(wrapper.NacosCluster{
			ServiceName: serviceName,
			NamespaceID: j.Get("namespace").String(),
			Port:        servicePort,
		})
	case "ip":
		c.client = wrapper.NewClusterClient(wrapper.StaticIpCluster{
			ServiceName: serviceName,
			Port:        servicePort,
		})
	case "dns", "":
		domain := j.Get("domain").String()
		if domain == "" {
			return errors.New("serviceSource=dns requires `domain`")
		}
		c.client = wrapper.NewClusterClient(wrapper.DnsCluster{
			ServiceName: serviceName,
			Port:        servicePort,
			Domain:      domain,
		})
	default:
		return fmt.Errorf("unknown serviceSource: %s", j.Get("serviceSource").String())
	}

	c.cache = &cardCache{}
	lg.Infof("a2a-agent-card configured: publishPath=%s upstreamPath=%s ttl=%s gatewayURL=%s",
		c.publishPath, c.upstreamPath, c.ttl, c.gatewayURL)
	return nil
}

func onHttpRequestHeaders(ctx wrapper.HttpContext, c A2AAgentCardConfig, lg log.Log) types.Action {
	path := ctx.Path()
	if path != c.publishPath {
		return types.ActionContinue
	}

	// Fast path: warm cache hit.
	if c.cache.body != nil && time.Since(c.cache.fetchedAt) < c.ttl {
		respond(c.cache.body)
		return types.ActionContinue
	}

	// Slow path: fetch upstream, rewrite, cache, respond.
	err := c.client.Get(c.upstreamPath, nil,
		func(statusCode int, _ http.Header, responseBody []byte) {
			if statusCode != http.StatusOK {
				lg.Errorf("upstream agent-card fetch failed: status=%d", statusCode)
				if c.cache.body != nil {
					lg.Warnf("serving stale agent-card from cache (age=%s)", time.Since(c.cache.fetchedAt))
					respond(c.cache.body)
					return
				}
				replyError(http.StatusBadGateway, "upstream agent-card unavailable")
				return
			}

			rewritten, rerr := rewriteAgentCard(responseBody, c.gatewayURL, lg)
			if rerr != nil {
				lg.Errorf("rewrite agent-card failed: %v", rerr)
				replyError(http.StatusBadGateway, "agent-card rewrite failed")
				return
			}

			c.cache.body = rewritten
			c.cache.fetchedAt = time.Now()
			respond(rewritten)
		})
	if err != nil {
		lg.Errorf("dispatch upstream agent-card fetch failed: %v", err)
		if c.cache.body != nil {
			respond(c.cache.body)
			return types.ActionContinue
		}
		replyError(http.StatusBadGateway, "upstream agent-card dispatch failed")
		return types.ActionContinue
	}

	// Wait for the HttpCall callback to drive the local reply.
	return types.HeaderStopAllIterationAndWatermark
}

// rewriteAgentCard replaces every interface entry's `url` with gatewayURL so
// that downstream A2A clients always dial the gateway. We accept both the
// camelCase JSON name emitted by a2a-sdk (`supportedInterfaces`) and the
// snake_case form (`supported_interfaces`) for forward-compat, plus the older
// `interfaces` field for any pre-1.0 SDK still in the wild.
//
// protocolVersion is read for diagnostics only — a mismatch with v1.0 emits a
// warn log; strict rejection belongs to the upcoming a2a-router plugin.
func rewriteAgentCard(body []byte, gatewayURL string, lg log.Log) ([]byte, error) {
	if !gjson.ValidBytes(body) {
		return nil, errors.New("upstream returned non-json body")
	}
	ver := gjson.GetBytes(body, "protocolVersion").String()
	if ver != "" && ver != minA2AProtocolVersion {
		lg.Warnf("upstream AgentCard.protocolVersion=%q, gateway expects %q", ver, minA2AProtocolVersion)
	}

	out := body
	for _, field := range []string{"supportedInterfaces", "supported_interfaces", "interfaces"} {
		arr := gjson.GetBytes(out, field)
		if !arr.Exists() || !arr.IsArray() {
			continue
		}
		for i := range arr.Array() {
			path := fmt.Sprintf("%s.%d.url", field, i)
			var err error
			out, err = sjson.SetBytes(out, path, gatewayURL)
			if err != nil {
				return nil, fmt.Errorf("set %s: %w", path, err)
			}
		}
	}
	return out, nil
}

func respond(body []byte) {
	headers := [][2]string{
		{"content-type", "application/json"},
		{"cache-control", "no-store"},
		{"x-higress-a2a-served-by", "a2a-agent-card"},
	}
	_ = proxywasm.SendHttpResponse(http.StatusOK, headers, body, -1)
}

func replyError(status uint32, msg string) {
	body := []byte(fmt.Sprintf(`{"error":%q}`, msg))
	headers := [][2]string{{"content-type", "application/json"}}
	_ = proxywasm.SendHttpResponse(status, headers, body, -1)
}
