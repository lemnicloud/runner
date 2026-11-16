package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
)

func rpcMethod(m rv.ServiceRPCMethod) string {
	switch m {
	case rv.ServiceRPCMethod_SERVICE_RPC_DESCRIBE:
		return "describe"
	case rv.ServiceRPCMethod_SERVICE_RPC_INSPECT:
		return "inspect"
	case rv.ServiceRPCMethod_SERVICE_RPC_TABLE_READ:
		return "read"
	case rv.ServiceRPCMethod_SERVICE_RPC_READ:
		return "read"
	case rv.ServiceRPCMethod_SERVICE_RPC_INVOKE:
		return "invoke"
	}
	return ""
}
func (a *Agent) runServiceRPC(parent context.Context, req *rv.ServiceRPCRequest) {
	duration := 30 * time.Second
	if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_INVOKE {
		duration = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, duration)
	defer cancel()
	send := func(r *rv.ServiceRPCResponse) {
		r.RequestId = req.RequestId
		_ = a.sendControl(ctx, &rv.RunnerToBackend{Body: &rv.RunnerToBackend_ServiceRpcResponse{ServiceRpcResponse: r}})
	}
	fail := func(code string) {
		send(&rv.ServiceRPCResponse{Done: true, Event: &rv.RPCEvent{Type: "error", Code: code, Message: "The operation could not complete. Check application state before retrying."}})
	}
	if !api.RPCKey.MatchString("r"+req.RequestId) || rpcMethod(req.Method) == "" || shellProgram(req.Program) == "" {
		fail("invalid_request")
		return
	}
	a.mu.Lock()
	lc := a.state.Cells[req.CellId]
	gen := 0
	matched := false
	if lc != nil && a.snap != nil {
		gen = lc.Generation
		for _, c := range a.snap.Cells {
			if c.ID == req.CellId && c.RuntimeVersion == req.RuntimeVersion {
				for _, v := range a.snap.Runtimes {
					if v.ID == req.RuntimeVersion && v.RPC == req.Program {
						matched = true
						break
					}
				}
			}
		}
	}
	a.mu.Unlock()
	if !matched || gen == 0 || req.CellGeneration != 0 && req.CellGeneration != uint64(gen) {
		fail("stale_cell")
		return
	}
	root, err := zfsMountpoint(a.jailDataset(req.CellId, gen))
	if err != nil {
		fail("cell_unavailable")
		return
	}
	// serviceAccount resolves exactly UID 1000 from the jailed passwd file. Never
	// use the host account database or fall back to a default/root account.
	user, home, err := serviceAccount(root)
	if err != nil {
		fail("missing_service_account")
		return
	}
	factory := func(ctx context.Context, method string, input []byte) (*exec.Cmd, func(), error) {
		dir := req.Workdir
		if dir != "/srv" && !strings.HasPrefix(dir, "/srv/") || strings.Contains(dir, "..") {
			return nil, nil, errors.New("invalid workdir")
		}
		env, err := inputPipe(shellEnvScript(filepath.Join(privateDir(req.CellId), "env"), user, home))
		if err != nil {
			return nil, nil, err
		}
		command := jailEnvPrelude + "cd " + shellQuote(dir) + " && exec " + shellQuote(req.Program) + " " + shellQuote(method)
		cmd := exec.CommandContext(ctx, "jexec", "-U", user, jailName(req.CellId, gen), "/bin/sh", "-c", command)
		cmd.Env = jailExecEnv
		cmd.ExtraFiles = []*os.File{env}
		cmd.Stdin = bytes.NewReader(input)
		cmd.Stderr = io.Discard
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 2 * time.Second
		return cmd, func() { env.Close() }, nil
	}
	describe := func() (*api.RPCDescriptor, error) {
		cmd, cleanup, err := factory(ctx, "describe", nil)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		data, err := rpcOutput(cmd, api.RPCMaxBytes)
		if err != nil {
			return nil, err
		}
		var d api.RPCDescriptor
		if err = api.DecodeRPC(data, &d); err != nil {
			return nil, err
		}
		return &d, d.Validate()
	}
	d, err := describe()
	if err != nil {
		fail("invalid_descriptor")
		return
	}
	if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_DESCRIBE {
		send(&rv.ServiceRPCResponse{Descriptor_: d.Proto(), Done: true, CellGeneration: uint64(gen)})
		return
	}
	loadTable := func(key string, q api.RPCTableQuery) (*api.RPCTableRead, error) {
		return readRPCTable(ctx, factory, d, key, q)
	}
	if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_TABLE_READ {
		if req.DescriptorHash != d.Hash() {
			fail("stale_descriptor")
			return
		}
		result, err := loadTable(req.Table, api.RPCTableQueryFromProto(req.TableQuery))
		if err != nil {
			fail("invalid_table")
			return
		}
		send(&rv.ServiceRPCResponse{TableRead: result.Proto(), Done: true})
		return
	}
	values := api.RPCValuesFromProto(req.Values)
	invocation := api.RPCContextFromProto(req.Context)
	if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_INVOKE || req.Method == rv.ServiceRPCMethod_SERVICE_RPC_READ {
		op := d.Operations[req.Operation]
		if op == nil || req.DescriptorHash != d.Hash() {
			fail("stale_descriptor")
			return
		}
		if op.Type == "message" {
			fail("read_only_operation")
			return
		}
		if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_READ && (op.Hidden || !op.Read) {
			fail("read_unsupported")
			return
		}
		if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_INVOKE {
			if _, err := d.ContextAction(req.Operation, invocation); err != nil {
				fail("invalid_context")
				return
			}
			var row *api.RPCTableRow
			if invocation != nil && invocation.RowKey != "" {
				rows, err := loadTable(invocation.Table, api.RPCTableQuery{RowKey: invocation.RowKey})
				if err != nil {
					fail("stale_row")
					return
				}
				if len(rows.Rows) == 1 {
					row = rows.Rows[0]
				}
			}
			if _, err := d.ResolveValues(req.Operation, invocation, values, row); err != nil {
				fail("invalid_context")
				return
			}
		}
	}
	if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_INVOKE {
		check, cleanup, err := factory(ctx, "inspect", nil)
		if err != nil {
			fail("inspection_failed")
			return
		}
		data, err := rpcOutput(check, api.RPCMaxBytes)
		cleanup()
		var inspection rv.RPCInspection
		if err != nil || api.DecodeRPC(data, &inspection) != nil || inspection.Protocol != 1 || inspection.Status != "ready" || inspection.Operations[req.Operation] == nil || !inspection.Operations[req.Operation].Available {
			fail("operation_unavailable")
			return
		}
		if invocation != nil && (inspection.Tables[invocation.Table] == nil || !inspection.Tables[invocation.Table].Available) {
			fail("operation_unavailable")
			return
		}
	}
	payload := map[string]any{"protocol": 1, "operation": req.Operation, "request_id": req.RequestId, "values": values}
	if invocation != nil {
		payload["context"] = invocation
	}
	body, _ := json.Marshal(payload)
	if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_INVOKE {
		marker := filepath.Join(privateDir(req.CellId), "rpc-"+req.RequestId)
		f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			fail("execution_unknown")
			return
		}
		f.Close()
	}
	cmd, cleanup, err := factory(ctx, rpcMethod(req.Method), body)
	if err != nil {
		fail("start_failed")
		return
	}
	defer cleanup()
	if req.Method != rv.ServiceRPCMethod_SERVICE_RPC_INVOKE {
		data, err := rpcOutput(cmd, api.RPCMaxBytes)
		if err != nil {
			fail("read_failed")
			return
		}
		if req.Method == rv.ServiceRPCMethod_SERVICE_RPC_INSPECT {
			var v rv.RPCInspection
			if api.DecodeRPC(data, &v) != nil || v.Protocol != 1 || !slicesStatus(v.Status) {
				fail("invalid_inspection")
				return
			}
			for k := range v.Operations {
				if d.Operations[k] == nil || v.Operations[k] == nil || len(v.Operations[k].Reason) > 2000 {
					fail("invalid_inspection")
					return
				}
			}
			for k, a := range v.Tables {
				if d.Tables[k] == nil || a == nil || len(a.Reason) > 2000 {
					fail("invalid_inspection")
					return
				}
			}
			send(&rv.ServiceRPCResponse{Inspection: &v, Done: true})
			return
		}
		var v api.RPCRead
		if api.DecodeRPC(data, &v) != nil || v.Protocol != 1 {
			fail("invalid_read")
			return
		}
		op := d.Operations[req.Operation]
		for k, x := range v.Values {
			f := op.Fields[k]
			if f == nil || f.IsPassword() {
				fail("invalid_read")
				return
			}
			single := &api.RPCOperation{Fields: map[string]*api.RPCField{k: f}}
			if single.ValidateValues(map[string]any{k: x}) != nil {
				fail("invalid_read")
				return
			}
		}
		out := &rv.RPCRead{Protocol: 1, Values: api.RPCValuesToProto(v.Values), SecretsSet: map[string]bool{}}
		for k, x := range v.Fields {
			if f := op.Fields[k]; f == nil || !f.IsPassword() {
				fail("invalid_read")
				return
			}
			out.SecretsSet[k] = x.IsSet
		}
		send(&rv.ServiceRPCResponse{Read: out, Done: true})
		return
	}
	final, err := readRPCEvents(cmd, func(ev *rv.RPCEvent) { send(&rv.ServiceRPCResponse{Event: ev}) })
	if err != nil {
		fail("execution_unknown")
		return
	}
	// rpcInvokeProcess withholds the final event until process exit is verified.
	// The final event is returned through cmd-specific callback below.
	if final == nil {
		fail("execution_unknown")
		return
	}
	send(&rv.ServiceRPCResponse{Event: final, Done: true})
}
func slicesStatus(s string) bool { return s == "ready" || s == "starting" || s == "unavailable" }
func rpcOutput(cmd *exec.Cmd, max int) ([]byte, error) {
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	b, readErr := io.ReadAll(io.LimitReader(out, int64(max+1)))
	if len(b) > max {
		_ = cmd.Cancel()
		_ = cmd.Wait()
		return nil, errors.New("output too large")
	}
	err = cmd.Wait()
	if err != nil {
		return nil, err
	}
	return b, readErr
}

// Withhold the final event until exit status is known. External mutations have
// no rollback guarantee if the process disappears before a valid final result.
func readRPCEvents(cmd *exec.Cmd, emit func(*rv.RPCEvent)) (*rv.RPCEvent, error) {
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 4096), 64<<10)
	var final *rv.RPCEvent
	total := 0
	valid := true
	for scanner.Scan() {
		total += len(scanner.Bytes())
		var ev rv.RPCEvent
		if total > 1<<20 || api.DecodeRPC(scanner.Bytes(), &ev) != nil || final != nil || len(ev.Message) > 4000 || len(ev.Fields) > 64 {
			valid = false
			_ = cmd.Cancel()
			break
		}
		switch ev.Type {
		case "progress":
			emit(&ev)
		case "result":
			if !ev.Success {
				valid = false
			}
			final = &ev
		case "error":
			if ev.Code == "" {
				valid = false
			}
			final = &ev
		default:
			valid = false
		}
		if !valid {
			_ = cmd.Cancel()
			break
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		_ = cmd.Cancel()
	}
	err = cmd.Wait()
	if !valid || scanErr != nil || final == nil {
		return nil, fmt.Errorf("invalid RPC event stream")
	}
	if final.Type == "result" && err != nil {
		return nil, err
	}
	return final, nil
}

func readRPCTable(ctx context.Context, factory func(context.Context, string, []byte) (*exec.Cmd, func(), error), d *api.RPCDescriptor, key string, q api.RPCTableQuery) (*api.RPCTableRead, error) {
	if d.Tables[key] == nil || q.Validate() != nil {
		return nil, errors.New("invalid table request")
	}
	body, _ := json.Marshal(map[string]any{"protocol": 1, "table": key, "query": q})
	cmd, cleanup, err := factory(ctx, "read", body)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	data, err := rpcOutput(cmd, api.RPCMaxBytes)
	if err != nil {
		return nil, err
	}
	var result api.RPCTableRead
	if api.DecodeRPC(data, &result) != nil || result.Validate(d.Tables[key], q) != nil {
		return nil, errors.New("invalid table response")
	}
	return &result, nil
}
