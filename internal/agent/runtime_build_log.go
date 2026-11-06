package agent

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const runtimeBuildStages = 12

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

// Scripts can contain credentials or embedded configuration. Show the executable
// and non-script arguments, but never echo a shell payload or its positional args.
func runtimeCommandDisplay(name string, args []string) string {
	parts := []string{strconv.Quote(name)}
	isShell := func(executable string) bool {
		switch filepath.Base(executable) {
		case "sh", "bash", "dash", "ksh", "zsh", "csh", "tcsh", "fish":
			return true
		}
		return false
	}
	shell := isShell(name)
	for _, arg := range args {
		parts = append(parts, strconv.Quote(arg))
		if shell && (arg == "-c" || arg == "-lc" || arg == "-ec" || arg == "-xc") {
			parts = append(parts, "<script text omitted>")
			break
		}
		if isShell(arg) {
			shell = true
		}
	}
	return strings.Join(parts, " ")
}
