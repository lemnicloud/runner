package agent

import (
	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
	"context"
	"os/exec"
	"testing"
)

func TestRPCTableReadBoundary(t *testing.T) {
	if rpcMethod(rv.ServiceRPCMethod_SERVICE_RPC_TABLE_READ) != "read" {
		t.Fatal("table method does not use CLI read")
	}
	d := &api.RPCDescriptor{Tables: map[string]*api.RPCTable{"users": {Columns: map[string]*api.RPCTableColumn{"username": {Type: "text"}}}}}
	valid := `{"protocol":1,"rows":[{"id":"123","revision":"v1","values":{"username":"app"}}]}`
	for _, test := range []struct {
		name, output string
		query        api.RPCTableQuery
		ok           bool
	}{
		{"page", valid, api.RPCTableQuery{Limit: 50}, true},
		{"lookup", valid, api.RPCTableQuery{RowKey: "123"}, true},
		{"retarget", valid, api.RPCTableQuery{RowKey: "456"}, false},
		{"duplicate key", `{"protocol":1,"protocol":1,"rows":[]}`, api.RPCTableQuery{}, false},
		{"secret column", `{"protocol":1,"rows":[{"id":"123","revision":"v1","values":{"username":"app","password":"secret"}}]}`, api.RPCTableQuery{}, false},
		{"nested cell", `{"protocol":1,"rows":[{"id":"123","revision":"v1","values":{"username":{"value":"app"}}}]}`, api.RPCTableQuery{}, false},
		{"oversized query", valid, api.RPCTableQuery{Limit: 101}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			factory := func(ctx context.Context, method string, input []byte) (*exec.Cmd, func(), error) {
				var request struct {
					Protocol int               `json:"protocol"`
					Table    string            `json:"table"`
					Query    api.RPCTableQuery `json:"query"`
				}
				if api.DecodeRPC(input, &request) != nil || method != "read" || request.Table != "users" || request.Protocol != 1 || request.Query != test.query {
					t.Fatal("ambiguous or invalid table CLI request", string(input))
				}
				return exec.CommandContext(ctx, "/bin/sh", "-c", "printf '%s' \"$1\"", "rpc-test", test.output), func() {}, nil
			}
			_, err := readRPCTable(context.Background(), factory, d, "users", test.query)
			if (err == nil) != test.ok {
				t.Fatalf("valid=%v error=%v", test.ok, err)
			}
		})
	}
}
