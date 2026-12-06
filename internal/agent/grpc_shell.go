package agent

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"github.com/creack/pty"
)

func (a *Agent) runGRPCShell(ctx context.Context, open *runnerv1.OpenShell) {
	if open == nil || open.GetRequestId() == "" {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client := a.dataClient()
	if client == nil {
		return
	}
	stream, err := client.Shell(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("opening a shell failed", "cell", open.GetCellId(), "error", err)
		}
		return
	}
	if err := stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Attach{Attach: &runnerv1.ShellAttach{
		RequestId: open.GetRequestId(), SessionGeneration: a.generation.Load(), Nonce: open.GetNonce(),
	}}}); err != nil {
		return
	}
	if _, err := stream.Recv(); err != nil {
		return
	}
	msg := a.startShell(open)
	if msg != "" {
		_ = stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_StartError{StartError: &runnerv1.ShellStartError{Message: msg}}})
		return
	}
	a.bridgeGRPCShell(open, stream)
}

func (a *Agent) startShell(open *runnerv1.OpenShell) string {
	a.mu.Lock()
	lc := a.state.Cells[open.GetCellId()]
	gen := 0
	if lc != nil && !lc.Stopping { // a stopping cell is as good as gone
		gen = lc.Generation
	}
	a.mu.Unlock()
	if gen == 0 || (open.GetCellGeneration() != 0 && open.GetCellGeneration() != uint64(gen)) {
		return "This cell isn't running."
	}
	return ""
}

func (a *Agent) bridgeGRPCShell(open *runnerv1.OpenShell, stream runnerv1.Runner_ShellClient) {
	a.mu.Lock()
	lc := a.state.Cells[open.GetCellId()]
	gen := 0
	if lc != nil && !lc.Stopping { // a stopping cell is as good as gone
		gen = lc.Generation
	}
	a.mu.Unlock()
	dir := open.GetWorkdir()
	if !strings.HasPrefix(dir, "/srv") || strings.Contains(dir, "..") {
		dir = "/srv"
	}
	program := shellProgram(open.GetShell())
	if program == "" || gen == 0 {
		_ = stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_StartError{StartError: &runnerv1.ShellStartError{Message: "The shell didn't start."}}})
		return
	}
	user, home := "svc", "/home/svc"
	if root, err := zfsMountpoint(a.jailDataset(open.GetCellId(), gen)); err == nil {
		if name, dir, err := serviceAccount(root); err == nil {
			user, home = name, dir
		}
	}
	envFile, err := inputPipe(shellEnvScript(privateDir(open.GetCellId())+"/env", user, home))
	if err != nil {
		a.log.Warn("opening a shell failed", "cell", open.GetCellId(), "error", err)
		_ = stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_StartError{StartError: &runnerv1.ShellStartError{Message: "The shell didn't start."}}})
		return
	}
	defer envFile.Close()
	run := "exec " + shellQuote(program)
	if open.GetCommand() != "" {
		// A command runs through the runtime's shell, which takes -c like sh.
		run += " -c " + shellQuote(open.GetCommand())
	}
	cmd := exec.Command("jexec", "-U", user, jailName(open.GetCellId(), gen), "/bin/sh", "-c", jailEnvPrelude+"cd "+shellQuote(dir)+" && "+run)
	cmd.Env = jailExecEnv
	cmd.ExtraFiles = []*os.File{envFile}
	if open.GetCommand() != "" {
		a.log.Info("exec start", "cell", open.GetCellId())
		defer a.log.Info("exec done", "cell", open.GetCellId())
		runExecProcess(cmd, stream)
		return
	}
	ptmx, err := pty.Start(cmd)
	if err != nil {
		a.log.Warn("opening a shell failed", "cell", open.GetCellId(), "error", err)
		_ = stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_StartError{StartError: &runnerv1.ShellStartError{Message: "The shell didn't start."}}})
		return
	}
	defer ptmx.Close()
	defer cmd.Process.Kill()
	a.log.Info("shell open", "cell", open.GetCellId())
	defer a.log.Info("shell closed", "cell", open.GetCellId())

	bridgeShellProcess(cmd, ptmx, stream)
}

// bridgeShellProcess ends when either side disconnects. Drain output before sending
// the exit event so the console receives the shell's final bytes before it closes.
func bridgeShellProcess(cmd *exec.Cmd, ptmx *os.File, stream runnerv1.Runner_ShellClient) {
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	outputDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				if err := stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Stdout{Stdout: &runnerv1.ShellStdout{Data: chunk}}}); err != nil {
					outputDone <- err
					return
				}
			}
			if err != nil {
				outputDone <- nil
				return
			}
		}
	}()
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			switch {
			case msg.GetStdin() != nil:
				if _, err := ptmx.Write(msg.GetStdin().GetData()); err != nil {
					return
				}
			case msg.GetResize() != nil:
				cols, rows := msg.GetResize().GetCols(), msg.GetResize().GetRows()
				if cols >= 1 && cols <= 500 && rows >= 1 && rows <= 500 {
					_ = pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
				}
			}
		}
	}()
	select {
	case <-inputDone:
		return
	case <-stream.Context().Done():
		return
	case err := <-outputDone:
		if err != nil {
			return
		}
	}
	select {
	case <-waited:
		_ = stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Exit{Exit: &runnerv1.ShellExit{Code: int32(cmd.ProcessState.ExitCode())}}})
	case <-inputDone:
	case <-stream.Context().Done():
	}
}

// runExecProcess runs a command with pipes, no terminal: the backend's stdin (until eof),
// stdout and stderr streamed back separately, then the exit code. It ends early, killing the
// command, when the backend goes away.
func runExecProcess(cmd *exec.Cmd, stream runnerv1.Runner_ShellClient) {
	startError := func() {
		_ = stream.Send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_StartError{StartError: &runnerv1.ShellStartError{Message: "The command didn't start."}}})
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		startError()
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		startError()
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		startError()
		return
	}
	if err := cmd.Start(); err != nil {
		startError()
		return
	}
	defer cmd.Process.Kill()
	var sendMu sync.Mutex
	send := func(msg *runnerv1.ShellRunner) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(msg)
	}
	var wg sync.WaitGroup
	pipe := func(r io.Reader, wrap func([]byte) *runnerv1.ShellRunner) {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if send(wrap(append([]byte(nil), buf[:n]...))) != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	wg.Add(2)
	go pipe(stdout, func(b []byte) *runnerv1.ShellRunner {
		return &runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Stdout{Stdout: &runnerv1.ShellStdout{Data: b}}}
	})
	go pipe(stderr, func(b []byte) *runnerv1.ShellRunner {
		return &runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Stderr{Stderr: &runnerv1.ShellStderr{Data: b}}}
	})
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		closed := false
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			if in := msg.GetStdin(); in != nil && !closed {
				if len(in.GetData()) > 0 {
					if _, err := stdin.Write(in.GetData()); err != nil {
						closed = true
						_ = stdin.Close()
						continue
					}
				}
				if in.GetEof() {
					closed = true
					_ = stdin.Close()
				}
			}
		}
	}()
	output := make(chan struct{})
	go func() { wg.Wait(); close(output) }()
	select {
	case <-output:
	case <-gone:
		return
	case <-stream.Context().Done():
		return
	}
	err = cmd.Wait()
	code := 0
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	} else if err != nil {
		code = -1
	}
	_ = send(&runnerv1.ShellRunner{Body: &runnerv1.ShellRunner_Exit{Exit: &runnerv1.ShellExit{Code: int32(code)}}})
}
