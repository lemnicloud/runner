package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

type shellOffer struct {
	ID      string `json:"id"`
	Cell    string `json:"cell"`
	Workdir string `json:"workdir"`
	Shell   string `json:"shell"`
}

// shellLoop asks the backend for a console that is waiting on a cell this runner hosts.
func (a *Agent) shellLoop(ctx context.Context) {
	for ctx.Err() == nil {
		var offer shellOffer
		status, err := a.client.call(ctx, http.MethodGet, "/internal/shells", nil, &offer)
		if err != nil {
			if ctx.Err() == nil {
				a.log.Warn("shell poll failed", "error", err)
				sleep(ctx, 3*time.Second)
			}
			continue
		}
		if status == http.StatusNoContent || offer.ID == "" {
			continue
		}
		a.attachShell(ctx, offer)
	}
}

// attachShell runs a shell as svc inside the cell and bridges it to the console.
// The bytes are not logged.
func (a *Agent) attachShell(ctx context.Context, offer shellOffer) {
	a.mu.Lock()
	lc := a.state.Cells[offer.Cell]
	gen := 0
	if lc != nil {
		gen = lc.Generation
	}
	a.mu.Unlock()
	if gen == 0 {
		a.finishShell(ctx, offer, nil, "This cell isn't running.")
		return
	}
	dir := offer.Workdir
	if !strings.HasPrefix(dir, "/srv") || strings.Contains(dir, "..") {
		dir = "/srv"
	}
	program := shellProgram(offer.Shell)
	if program == "" {
		a.finishShell(ctx, offer, nil, "The shell didn't start.")
		return
	}
	cmd := exec.Command("jexec", "-U", "svc", jailName(offer.Cell, gen), "/bin/sh", "-c", "cd "+shellQuote(dir)+" && exec "+shellQuote(program)+" -i")
	cmd.Env = shellEnv(privateDir(offer.Cell) + "/env")
	ptmx, err := pty.Start(cmd)
	if err != nil {
		a.log.Warn("opening a shell failed", "cell", offer.Cell, "error", err)
		a.finishShell(ctx, offer, nil, "The shell didn't start.")
		return
	}
	defer ptmx.Close()
	defer cmd.Process.Kill()
	go cmd.Wait()

	conn := a.dialShell(ctx, offer)
	if conn == nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	a.log.Info("shell open", "cell", offer.Cell)
	bridgePty(ctx, conn, ptmx)
	a.log.Info("shell closed", "cell", offer.Cell)
}

func (a *Agent) dialShell(ctx context.Context, offer shellOffer) *websocket.Conn {
	base := strings.Replace(a.client.base, "http", "ws", 1)
	conn, _, err := websocket.Dial(ctx, base+"/internal/shells/"+offer.ID, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{a.client.tokenValue()}},
	})
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("opening a shell failed", "cell", offer.Cell, "error", err)
		}
		return nil
	}
	conn.SetReadLimit(1 << 20)
	return conn
}

// finishShell tells the console why the shell did not start.
func (a *Agent) finishShell(ctx context.Context, offer shellOffer, conn *websocket.Conn, msg string) {
	if conn == nil {
		conn = a.dialShell(ctx, offer)
		if conn == nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
	}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	b, _ := json.Marshal(map[string]string{"error": msg})
	_ = conn.Write(wctx, websocket.MessageText, b)
}

func bridgePty(ctx context.Context, conn *websocket.Conn, ptmx *os.File) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				wctx, stop := context.WithTimeout(ctx, 10*time.Second)
				_ = conn.Write(wctx, websocket.MessageBinary, buf[:n])
				stop()
			}
			if err != nil {
				cancel()
				return
			}
		}
	}()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		switch typ {
		case websocket.MessageBinary:
			if _, err := ptmx.Write(data); err != nil {
				return
			}
		case websocket.MessageText:
			var size struct {
				Cols uint16 `json:"cols"`
				Rows uint16 `json:"rows"`
			}
			if json.Unmarshal(data, &size) == nil && size.Cols > 0 && size.Rows > 0 && size.Cols <= 500 && size.Rows <= 500 {
				_ = pty.Setsize(ptmx, &pty.Winsize{Cols: size.Cols, Rows: size.Rows})
			}
		}
	}
}

// shellProgram is the runtime's shell. Anything that is not a plain absolute path is refused.
func shellProgram(path string) string {
	if path == "" || len(path) > 200 || !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return ""
	}
	for _, r := range path {
		switch {
		case r == '/' || r == '.' || r == '_' || r == '-' || r == '+':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		default:
			return ""
		}
	}
	return path
}

func shellEnv(path string) []string {
	b, err := os.ReadFile(path)
	env := map[string]string{}
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimPrefix(line, "export ")
			k, v, ok := strings.Cut(line, "=")
			if !ok || k == "" {
				continue
			}
			if u, ok := unshellQuote(v); ok {
				env[k] = u
			}
		}
	}
	if len(env) == 0 {
		env["HOME"] = "/home/svc"
		env["USER"] = "svc"
		env["LOGNAME"] = "svc"
		env["SHELL"] = "/bin/sh"
		env["PATH"] = "/usr/local/bin:/usr/bin:/bin"
	}
	env["TERM"] = "xterm-256color"
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// unshellQuote reverses shellQuote.
func unshellQuote(s string) (string, bool) {
	if len(s) < 2 || s[0] != '\'' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] != '\'' {
			b.WriteByte(s[i])
			continue
		}
		if strings.HasPrefix(s[i:], `'\''`) {
			b.WriteByte('\'')
			i += 3
			continue
		}
		return b.String(), i == len(s)-1
	}
	return "", false
}
