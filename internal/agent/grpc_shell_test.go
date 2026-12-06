package agent

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"github.com/creack/pty"
	"google.golang.org/grpc"
)

type shellTestStream struct {
	grpc.ClientStream
	ctx   context.Context
	sent  chan *runnerv1.ShellRunner
	input chan *runnerv1.ShellBackend
}

func (s *shellTestStream) Context() context.Context { return s.ctx }
func (s *shellTestStream) Send(msg *runnerv1.ShellRunner) error {
	select {
	case s.sent <- msg:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}
func (s *shellTestStream) Recv() (*runnerv1.ShellBackend, error) {
	select {
	case msg := <-s.input:
		return msg, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func TestShellExitDisconnectsWithoutFurtherInput(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.Command("/bin/sh")
			ptmx, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer ptmx.Close()
			defer cmd.Process.Kill()
			stream := &shellTestStream{ctx: ctx, sent: make(chan *runnerv1.ShellRunner, 16), input: make(chan *runnerv1.ShellBackend, 1)}
			stream.input <- &runnerv1.ShellBackend{Body: &runnerv1.ShellBackend_Stdin{Stdin: &runnerv1.ShellStdin{Data: []byte("printf 'final-output\\n'; exit " + strconv.Itoa(code) + "\n")}}}
			done := make(chan struct{})
			go func() { bridgeShellProcess(cmd, ptmx, stream); close(done) }()
			var output strings.Builder
			for {
				select {
				case msg := <-stream.sent:
					if stdout := msg.GetStdout(); stdout != nil {
						output.Write(stdout.GetData())
					}
					if exited := msg.GetExit(); exited != nil {
						if exited.GetCode() != int32(code) {
							t.Fatalf("exit code = %d, want %d", exited.GetCode(), code)
						}
						if !strings.Contains(output.String(), "\r\nfinal-output\r\n") {
							t.Fatalf("final output missing before exit: %q", output.String())
						}
						select {
						case <-done:
						case <-ctx.Done():
							t.Fatal("bridge did not return after exit")
						}
						return
					}
				case <-ctx.Done():
					t.Fatal("shell exited but the stream stayed connected")
				}
			}
		})
	}
}

// A command gets the backend's stdin until eof, and its stdout, stderr and exit code come
// back separately.
func TestRunExecProcessPipesAndExitCode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream := &shellTestStream{ctx: ctx, sent: make(chan *runnerv1.ShellRunner, 64), input: make(chan *runnerv1.ShellBackend, 4)}
	stream.input <- &runnerv1.ShellBackend{Body: &runnerv1.ShellBackend_Stdin{Stdin: &runnerv1.ShellStdin{Data: []byte("hello\n"), Eof: true}}}
	cmd := exec.Command("/bin/sh", "-c", `read line; echo "out:$line"; echo "err:$line" >&2; exit 3`)
	done := make(chan struct{})
	go func() { runExecProcess(cmd, stream); close(done) }()
	var out, errOut strings.Builder
	code := int32(-100)
	for code == -100 {
		select {
		case msg := <-stream.sent:
			switch {
			case msg.GetStdout() != nil:
				out.Write(msg.GetStdout().GetData())
			case msg.GetStderr() != nil:
				errOut.Write(msg.GetStderr().GetData())
			case msg.GetExit() != nil:
				code = msg.GetExit().GetCode()
			case msg.GetStartError() != nil:
				t.Fatal(msg.GetStartError().GetMessage())
			}
		case <-ctx.Done():
			t.Fatal("no exit")
		}
	}
	<-done
	if out.String() != "out:hello\n" || errOut.String() != "err:hello\n" || code != 3 {
		t.Fatalf("stdout %q stderr %q code %d", out.String(), errOut.String(), code)
	}
}
