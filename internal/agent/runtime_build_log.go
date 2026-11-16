package agent

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const runtimeBuildStages = 13

type runtimeBuildProgress struct {
	emit    func(string)
	current int
}

func (p *runtimeBuildProgress) stage(title string, run func() error) error {
	p.current++
	label := fmt.Sprintf("==> angelcloud :: Stage %02d of %02d :: %s", p.current, runtimeBuildStages, title)
	p.emit(label + " :: START")
	started := time.Now()
	err := run()
	elapsed := time.Since(started).Round(time.Millisecond)
	if err != nil {
		p.emit(fmt.Sprintf("%s :: FAILED after %s: %s", label, elapsed, err))
		return fmt.Errorf("%s: %w", label, err)
	}
	p.emit(fmt.Sprintf("%s :: DONE in %s", label, elapsed))
	return nil
}

// Keep multiline shell source separate from the command summary so it is logged
// once, with line numbers, rather than repeated in every completion/error line.
// These details are emitted only for internal runtime template builds.
func runtimeCommandDetails(name string, args []string) (display, script string) {
	parts := []string{strconv.Quote(name)}
	isShell := func(executable string) bool {
		switch filepath.Base(executable) {
		case "sh", "bash", "dash", "ksh", "zsh", "csh", "tcsh", "fish":
			return true
		}
		return false
	}
	shell := isShell(name)
	for i, arg := range args {
		parts = append(parts, strconv.Quote(arg))
		if shell && (arg == "-c" || arg == "-lc" || arg == "-ec" || arg == "-xc") {
			parts = append(parts, "<script logged below>")
			if i+1 < len(args) {
				script = args[i+1]
			}
			break
		}
		if isShell(arg) {
			shell = true
		}
	}
	return strings.Join(parts, " "), script
}

const runtimeFailureOutputBytes = 4096

// Keep a bounded UTF-8 excerpt for the final failure summary. Complete child
// output is still streamed as it arrives, including output before this excerpt.
func runtimeOutputTail(previous, chunk string) string {
	tail := previous + chunk
	if len(tail) > runtimeFailureOutputBytes {
		tail = tail[len(tail)-runtimeFailureOutputBytes:]
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
	}
	return tail
}
