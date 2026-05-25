package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClassifyREST(t *testing.T) {
	cases := []struct {
		name       string
		httpMethod string
		path       string
		wantMethod string
		wantTaskId string
	}{
		{"send", "POST", "/messages", "message/send", ""},
		{"stream", "POST", "/messages:stream", "message/stream", ""},
		{"list tasks", "GET", "/tasks", "tasks/list", ""},
		{"get task", "GET", "/tasks/abc-123", "tasks/get", "abc-123"},
		{"cancel", "POST", "/tasks/abc-123:cancel", "tasks/cancel", "abc-123"},
		{"subscribe", "GET", "/tasks/abc-123:subscribe", "tasks/subscribe", "abc-123"},
		{"push set", "POST", "/tasks/abc-123/pushNotificationConfigs", "tasks/pushNotificationConfig/set", "abc-123"},
		{"push get", "GET", "/tasks/abc-123/pushNotificationConfigs/cfg-1", "tasks/pushNotificationConfig/get", "abc-123"},
		{"push list", "GET", "/tasks/abc-123/pushNotificationConfigs", "tasks/pushNotificationConfig/list", "abc-123"},
		{"push delete", "DELETE", "/tasks/abc-123/pushNotificationConfigs/cfg-1", "tasks/pushNotificationConfig/delete", "abc-123"},
		{"agent card", "GET", "/.well-known/agent-card.json", "agent/card", ""},
		{"extended card", "GET", "/agentCard:extended", "agent/getExtendedCard", ""},
		{"query string ignored", "GET", "/tasks/abc-123?historyLength=5", "tasks/get", "abc-123"},
		{"wrong http method", "DELETE", "/messages", "", ""},
		{"unmatched path", "GET", "/random/path", "", ""},
		{"json-rpc root", "POST", "/", "", ""}, // root POST is JSON-RPC, not REST
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMethod, gotTaskId := classifyREST(tc.httpMethod, tc.path)
			require.Equal(t, tc.wantMethod, gotMethod, "method")
			require.Equal(t, tc.wantTaskId, gotTaskId, "taskId")
		})
	}
}

func TestStripQuery(t *testing.T) {
	require.Equal(t, "/x", stripQuery("/x"))
	require.Equal(t, "/x", stripQuery("/x?y=1"))
	require.Equal(t, "", stripQuery(""))
}

func TestJoinJSON(t *testing.T) {
	require.Equal(t, `["1.0"]`, joinJSON([]string{"1.0"}))
	require.Equal(t, `["1.0","0.3"]`, joinJSON([]string{"1.0", "0.3"}))
	require.Equal(t, `[]`, joinJSON(nil))
}
