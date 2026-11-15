package agent

import (
	rv "angelcloud/backend/api/runner/v1"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRPCProcessFinalization(t *testing.T) {
	for _, tt := range []struct {
		name, script string
		ok           bool
		kind         string
	}{
		{"success", `printf '%s\n' '{"type":"progress","message":"working"}' '{"type":"result","success":true,"message":"done"}'`, true, "result"},
		{"app error", `printf '%s\n' '{"type":"error","code":"bad_input","message":"invalid"}'; exit 1`, true, "error"},
		{"false success", `printf '%s\n' '{"type":"result","success":true}'; exit 1`, false, ""},
		{"no result", `printf '%s\n' '{"type":"progress","message":"working"}'`, false, ""},
		{"duplicate final", `printf '%s\n' '{"type":"result","success":true}' '{"type":"result","success":true}'`, false, ""},
		{"invalid JSON", `printf '%s\n' '{"type":"result","type":"error","success":true}'`, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", tt.script)
			final, err := readRPCEvents(cmd, func(*rv.RPCEvent) {})
			if (err == nil) != tt.ok {
				t.Fatalf("final=%v err=%v", final, err)
			}
			if tt.ok && final.Type != tt.kind {
				t.Fatal(final)
			}
		})
	}
}
func TestRPCMethodAllowlist(t *testing.T) {
	if rpcMethod(rv.ServiceRPCMethod(99)) != "" {
		t.Fatal("unknown method allowed")
	}
	if shellProgram("/bin/sh -c evil") != "" {
		t.Fatal("shell injection")
	}
}

func TestRPCResolvesOnlyJailedUID1000(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	passwd := filepath.Join(root, "etc", "passwd")
	if err := os.WriteFile(passwd, []byte("root:*:0:0::/root:/bin/sh\napplication:*:1000:1000::/home/svc:/bin/sh\n"), 0644); err != nil {
		t.Fatal(err)
	}
	user, _, err := serviceAccount(root)
	if err != nil || user != "application" {
		t.Fatal("wrong jailed service account", user, err)
	}
	_ = os.WriteFile(passwd, []byte("root:*:0:0::/root:/bin/sh\n"), 0644)
	if _, _, err = serviceAccount(root); err == nil {
		t.Fatal("missing UID 1000 allowed")
	}
}
