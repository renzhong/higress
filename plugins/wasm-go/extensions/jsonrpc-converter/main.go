package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/alibaba/higress/plugins/wasm-go/pkg/mcp"
	"github.com/alibaba/higress/plugins/wasm-go/pkg/mcp/utils"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

func main() {}

const (
	JsonRpcId        = "x-envoy-jsonrpc-id"
	JsonRpcMethod    = "x-envoy-jsonrpc-method"
	JsonRpcParams    = "x-envoy-jsonrpc-params"
	JsonRpcResult    = "x-envoy-jsonrpc-result"
	JsonRpcError     = "x-envoy-jsonrpc-error"
	McpToolName      = "x-envoy-mcp-tool-name"
	McpToolArguments = "x-envoy-mcp-tool-arguments"
	McpToolResponse  = "x-envoy-mcp-tool-response"
	McpToolError     = "x-envoy-mcp-tool-error"

	// A2A (Agent-to-Agent) protocol v1.0 headers — injected when the JSON-RPC
	// method belongs to the A2A method set. Downstream EnvoyFilter / wasm
	// plugins can then route, rate-limit or audit on these without re-parsing
	// the body. See plugins/wasm-go/extensions/a2a-router for the higher-level
	// usage of these headers.
	A2AMethodHeader    = "x-envoy-a2a-method"
	A2ATaskIdHeader    = "x-envoy-a2a-task-id"
	A2AContextIdHeader = "x-envoy-a2a-context-id"

	DefaultMaxHeaderLength = 4000         // default max length for truncation
	MethodToolList         = "tools/list" // default method for tool list
	MethodToolCall         = "tools/call" // default method for tool call

	// A2A v1.0 JSON-RPC methods. These are processed in parallel with the MCP
	// methods above — the A2A path does not consult AllowedMethods, so MCP
	// users see no behaviour change.
	A2AMessageSend         = "message/send"
	A2AMessageStream       = "message/stream"
	A2ATasksGet            = "tasks/get"
	A2ATasksList           = "tasks/list" // new in A2A v1.0
	A2ATasksCancel         = "tasks/cancel"
	A2ATasksSubscribe      = "tasks/subscribe"
	A2APushNotifConfigSet    = "tasks/pushNotificationConfig/set"
	A2APushNotifConfigGet    = "tasks/pushNotificationConfig/get"
	A2APushNotifConfigList   = "tasks/pushNotificationConfig/list"
	A2APushNotifConfigDelete = "tasks/pushNotificationConfig/delete"
)

// a2aMethodSet is consulted on every JSON-RPC request to decide whether to
// emit the x-envoy-a2a-* headers. Kept as a map for O(1) lookup.
var a2aMethodSet = map[string]struct{}{
	A2AMessageSend:           {},
	A2AMessageStream:         {},
	A2ATasksGet:              {},
	A2ATasksList:             {},
	A2ATasksCancel:           {},
	A2ATasksSubscribe:        {},
	A2APushNotifConfigSet:    {},
	A2APushNotifConfigGet:    {},
	A2APushNotifConfigList:   {},
	A2APushNotifConfigDelete: {},
}

func isA2AMethod(method string) bool {
	_, ok := a2aMethodSet[method]
	return ok
}

// firstNonEmpty returns the first non-empty argument.
func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// extractA2AIdentifiers pulls taskId / contextId out of the JSON-RPC params
// for an A2A method. Field locations differ by method family:
//
//   - message/send, message/stream:      params.message.taskId | contextId
//   - tasks/get, tasks/cancel,
//     tasks/subscribe, tasks/list:      params.id  (a Task id)
//   - tasks/pushNotificationConfig/*:    params.taskId  or
//                                        params.taskPushNotificationConfig.taskId
//
// Both camelCase (a2a-sdk emits) and snake_case (older bindings) are tried.
func extractA2AIdentifiers(params gjson.Result) (taskId, contextId string) {
	if msg := params.Get("message"); msg.Exists() {
		taskId = firstNonEmpty(msg.Get("taskId").String(), msg.Get("task_id").String())
		contextId = firstNonEmpty(msg.Get("contextId").String(), msg.Get("context_id").String())
	}
	if taskId == "" {
		taskId = firstNonEmpty(
			params.Get("id").String(),
			params.Get("taskId").String(),
			params.Get("task_id").String(),
			params.Get("taskPushNotificationConfig.taskId").String(),
			params.Get("taskPushNotificationConfig.task_id").String(),
		)
	}
	return
}

type ProcessStage string

const (
	ProcessRequest  ProcessStage = "request"
	ProcessResponse ProcessStage = "response"
)

type McpConverterConfig struct {
	Stage           ProcessStage `json:"stage"`
	MaxHeaderLength int          `json:"max_header_length,omitempty"`
	AllowedMethods  []string     `json:"allowed_methods,omitempty"` // optional, for future use
}

func init() {
	mcp.LoadMCPFilter(
		mcp.FilterName("jsonrpc-converter"),
		mcp.SetConfigParser(parseConfig),
		mcp.SetJsonRpcRequestFilter(processJsonRpcRequest),
		mcp.SetJsonRpcResponseFilter(processJsonRpcResponse),
		mcp.SetToolListResponseFilter(processToolListResponse),
		mcp.SetToolCallRequestFilter(processToolCallRequest),
		mcp.SetToolCallResponseFilter(processToolCallResponse),
	)
	mcp.InitMCPFilter()
}

func parseConfig(configBytes []byte, filterConfig *any) error {
	var config McpConverterConfig
	if err := json.Unmarshal(configBytes, &config); err != nil {
		return fmt.Errorf("failed to parse mcp-converter config: %v", err)
	}
	// validate stage
	if config.Stage != ProcessRequest && config.Stage != ProcessResponse {
		return fmt.Errorf("invalid mcp-converter stage: %s, must be 'request' or 'response'", config.Stage)
	}
	// validate length
	if config.MaxHeaderLength <= 0 {
		config.MaxHeaderLength = DefaultMaxHeaderLength
	}
	// validate allowed methods
	if len(config.AllowedMethods) == 0 {
		config.AllowedMethods = []string{MethodToolList, MethodToolCall}
	}
	log.Infof("MCP Converter config parsed successfully, stage: %s", config.Stage)
	*filterConfig = config
	return nil
}

func isPreRequestStage(config any) bool {
	return config.(McpConverterConfig).Stage == ProcessRequest
}

func isPreResponseStage(config any) bool {
	return config.(McpConverterConfig).Stage == ProcessResponse
}

func isMethodAllowed(config any, method string) bool {
	allowedMethods := config.(McpConverterConfig).AllowedMethods
	return slices.Contains(allowedMethods, method)
}

// Remove jsonrpc headers
func removeJsonRpcHeaders(isRequest bool) {
	headersToRemove := []string{
		JsonRpcId,
		JsonRpcMethod,
		JsonRpcParams,
		JsonRpcResult,
		McpToolName,
		McpToolArguments,
		McpToolResponse,
		McpToolError,
		A2AMethodHeader,
		A2ATaskIdHeader,
		A2AContextIdHeader,
	}
	for _, header := range headersToRemove {
		var err error
		if isRequest {
			err = proxywasm.RemoveHttpRequestHeader(header)
		} else {
			err = proxywasm.RemoveHttpResponseHeader(header)
		}
		if err != nil {
			log.Errorf("failed to remove header %s: %v", header, err)
		}
	}
}

// Insert jsonrpc headers
func insertJsonRpcHeaders(isRequest bool, config any, name string, value string) {
	if value == "" {
		log.Debugf("Skipping insertion of empty header %s", name)
		return
	}
	truncatedValue := truncateString(value, config)
	var err error
	if isRequest {
		err = proxywasm.ReplaceHttpRequestHeader(name, truncatedValue)
	} else {
		err = proxywasm.ReplaceHttpResponseHeader(name, truncatedValue)
	}
	if err != nil {
		log.Errorf("failed to insert header %s: %v", name, err)
	}
}

func printHeaders(stage ProcessStage, s string) {
	var err error
	var headersNow any
	switch stage {
	case ProcessRequest:
		headersNow, err = proxywasm.GetHttpRequestHeaders()
	case ProcessResponse:
		headersNow, err = proxywasm.GetHttpResponseHeaders()
	}
	if err != nil {
		log.Errorf("PrintHeaders %s: failed to get request headers: %v", s, err)
		return
	}
	log.Debugf("PrintHeaders %s: %v", s, headersNow)
}

// truncates a string to a maximum length of 4000 characters.
func truncateString(s string, config any) string {
	length := config.(McpConverterConfig).MaxHeaderLength
	if len(s) <= length {
		return s
	}
	prefix := s[:length/2]
	suffix := s[len(s)-length/2:]

	return fmt.Sprintf("%s...(truncated)...%s", prefix, suffix)
}

func processJsonRpcRequest(context wrapper.HttpContext, config any, id utils.JsonRpcID, method string, params gjson.Result, rawBody []byte) types.Action {
	if isPreResponseStage(config) {
		// pre-response removes request headers, which are added by pre-request
		removeJsonRpcHeaders(true)
		return types.ActionContinue
	}

	// A2A protocol path runs in parallel with the MCP path. It is not gated
	// by AllowedMethods so existing MCP users see no change to their setup.
	if isA2AMethod(method) {
		insertJsonRpcHeaders(true, config, JsonRpcId, id.StringValue)
		insertJsonRpcHeaders(true, config, JsonRpcMethod, method)
		insertJsonRpcHeaders(true, config, A2AMethodHeader, method)
		taskId, contextId := extractA2AIdentifiers(params)
		insertJsonRpcHeaders(true, config, A2ATaskIdHeader, taskId)
		insertJsonRpcHeaders(true, config, A2AContextIdHeader, contextId)
		// Also surface params so downstream rate-limit / audit hooks can use
		// them without re-parsing the body — same behaviour as MCP non-call
		// methods.
		insertJsonRpcHeaders(true, config, JsonRpcParams, params.Raw)
		return types.ActionContinue
	}

	if !isMethodAllowed(config, method) {
		log.Debugf("[JsonRpcRequest] Method %s is not allowed, skipping processing", method)
		return types.ActionContinue
	}

	// Set common headers, JsonRpcId, JsonRpcMethod
	insertJsonRpcHeaders(true, config, JsonRpcId, id.StringValue)
	insertJsonRpcHeaders(true, config, JsonRpcMethod, method)

	// Set other headers based on the method
	// For MethodToolCall, we set the params in processToolCallRequest
	if method != MethodToolCall {
		// JsonRpcParams
		insertJsonRpcHeaders(true, config, JsonRpcParams, params.Raw)
	}

	return types.ActionContinue
}

func processJsonRpcResponse(context wrapper.HttpContext, config any, id utils.JsonRpcID, result, error gjson.Result, rawBody []byte) types.Action {
	if isPreRequestStage(config) {
		// pre-request removes response headers, which are added by pre-response
		removeJsonRpcHeaders(false)
		return types.ActionContinue
	}

	method := context.GetStringContext("JSONRPC_METHOD", "")
	if !isMethodAllowed(config, method) {
		log.Debugf("[JsonRpcResponse] Method %s is not allowed, skipping processing", method)
		return types.ActionContinue
	}

	// Set common headers, JsonRpcId, JsonRpcMethod
	insertJsonRpcHeaders(false, config, JsonRpcId, id.StringValue)
	insertJsonRpcHeaders(false, config, JsonRpcMethod, method)

	// Set other headers based on the method
	// For MethodToolList & MethodToolCall, we set the params in processToolCallResponse and processToolListResponse
	if method != MethodToolList && method != MethodToolCall {
		// JsonRpcResult
		insertJsonRpcHeaders(false, config, JsonRpcResult, result.Raw)
		// JsonRpcError
		insertJsonRpcHeaders(false, config, JsonRpcError, error.Raw)
	}

	return types.ActionContinue
}

func processToolListResponse(ctx wrapper.HttpContext, config any, tools gjson.Result, rawBody []byte) types.Action {
	if isPreRequestStage(config) {
		return types.ActionContinue
	}

	if !isMethodAllowed(config, MethodToolList) {
		log.Debugf("[ToolListResponse] Method %s is not allowed, skipping processing", MethodToolList)
		return types.ActionContinue
	}

	// JsonRpcResult
	insertJsonRpcHeaders(false, config, JsonRpcResult, tools.Raw)

	return types.ActionContinue
}

func processToolCallRequest(ctx wrapper.HttpContext, config any, toolName string, toolArgs gjson.Result, rawBody []byte) types.Action {
	if isPreResponseStage(config) {
		return types.ActionContinue
	}

	if !isMethodAllowed(config, MethodToolCall) {
		log.Debugf("[ToolCallRequest] Method %s is not allowed, skipping processing", MethodToolCall)
		return types.ActionContinue
	}

	// McpToolName, McpToolArguments
	insertJsonRpcHeaders(true, config, McpToolName, toolName)
	insertJsonRpcHeaders(true, config, McpToolArguments, toolArgs.Raw)

	return types.ActionContinue
}

func processToolCallResponse(ctx wrapper.HttpContext, config any, isError bool, content gjson.Result, rawBody []byte) types.Action {
	if isPreRequestStage(config) {
		return types.ActionContinue
	}

	if !isMethodAllowed(config, MethodToolCall) {
		log.Debugf("[ToolCallResponse] Method %s is not allowed, skipping processing", MethodToolCall)
		return types.ActionContinue
	}

	// McpToolResponse, McpToolError
	insertJsonRpcHeaders(false, config, McpToolResponse, content.Raw)
	insertJsonRpcHeaders(false, config, McpToolError, strconv.FormatBool(isError))

	return types.ActionContinue
}
