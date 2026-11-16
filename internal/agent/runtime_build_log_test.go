package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"angelcloud/backend/api"
)

func runtimeLogMessages(t *testing.T, l *logCapture) string {
	t.Helper()
	var lines []string
	for _, q := range queuedLogs(l) {
		var row buildLogRecord
		if e := json.Unmarshal(q.line, &row); e != nil {
			t.Fatal(e)
		}
		lines = append(lines, row.Message)
	}
	return strings.Join(lines, "\n")
}

func TestRuntimeBuildStageFailureContext(t *testing.T) {
	var lines []string
	p := runtimeBuildProgress{emit: func(s string) { lines = append(lines, s) }}
	sentinel := errors.New("could not install package")
	if e := p.stage("Install base packages", func() error { return sentinel }); !errors.Is(e, sentinel) || !strings.Contains(e.Error(), "==> angelcloud :: Stage 01 of 13 :: Install base packages") {
		t.Fatal(e)
	}
	output := strings.Join(lines, "\n")
	if !strings.Contains(output, "START") || !strings.Contains(output, "FAILED after") || strings.Contains(output, "DONE") {
		t.Fatal(output)
	}
}
func TestRuntimeBuildInvalidDefinitionLogsFailureWithoutHostCommands(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	a := &Agent{cfg: &Config{ZFSPrefix: "zroot/test"}, logs: l}
	err := a.buildTemplate(context.Background(), "runner", api.RuntimeVersion{ID: "rv", Runtime: "rt", Version: 2, Snapshot: "templates/rt/v2@ready", BasePackages: json.RawMessage(`{}`)})
	if err == nil || !strings.Contains(err.Error(), "base_packages") {
		t.Fatal(err)
	}
	output := runtimeLogMessages(t, l)
	for _, want := range []string{"BUILD START", "version=2", "==> angelcloud :: Stage 01 of 13 :: Decode runtime definition :: START", "FAILED after", "BUILD FAILED"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in %s", want, output)
		}
	}
	if strings.Contains(output, "command START") || strings.Contains(output, "BUILD READY") {
		t.Fatal("invalid definition started host work")
	}
}
func TestRuntimeCommandFailureIncludesScriptAndOutput(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	a := &Agent{logs: l}
	meta := buildLogMeta{AllowZero: true, RuntimeVersionID: "rv", RunnerID: "runner", CommandLabel: "setup command 2/3"}
	err := a.runStream(meta, "/bin/sh", "-c", "echo preparing\necho 'missing entropy device' >&2\nexit 17")
	if code, ok := commandExitCode(err); !ok || code != 17 {
		t.Fatalf("lost exit status: %v", err)
	}
	for _, want := range []string{"preparing", "missing entropy device", "last command output"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in error: %v", want, err)
		}
	}
	output := runtimeLogMessages(t, l)
	for _, want := range []string{"setup command 2/3", "command START", "command FAILED after", "exit status 17", "<script logged below>", "script [setup command 2/3] 0001 | echo preparing", "0002 | echo 'missing entropy device' >&2", "0003 | exit 17"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in %s", want, output)
		}
	}
	if strings.Count(output, "0003 | exit 17") != 1 {
		t.Fatal("script source repeated in completion summary")
	}
}

func TestRuntimeFailureOutputIsBounded(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	a := &Agent{logs: l}
	padding := strings.Repeat("old output\n", 1000)
	err := a.runStream(buildLogMeta{AllowZero: true, RuntimeVersionID: "rv"}, "/bin/sh", "-c", "printf '%s' \"$1\"; echo final-diagnostic >&2; exit 9", "sh", padding)
	if err == nil || !strings.HasSuffix(err.Error(), "final-diagnostic") || len(err.Error()) > runtimeFailureOutputBytes+150 {
		t.Fatalf("unexpected failure excerpt: %v", err)
	}
	if !strings.Contains(runtimeLogMessages(t, l), strings.TrimSpace(padding)) {
		t.Fatal("full child output was not streamed")
	}
	tail := runtimeOutputTail("old", strings.Repeat("界", 2000)+"final")
	if len(tail) > runtimeFailureOutputBytes || !utf8.ValidString(tail) || !strings.HasSuffix(tail, "final") {
		t.Fatalf("invalid bounded UTF-8 tail: %q", tail)
	}
}
func TestServiceCommandLogsStayUnchanged(t *testing.T) {
	l := testLogCapture()
	l.configure("http://logs")
	a := &Agent{logs: l}
	if e := a.runStream(buildLogMeta{AccountID: 4, ServiceID: "svc"}, "/bin/sh", "-c", "PRIVATE=not-for-logs; echo hello"); e != nil {
		t.Fatal(e)
	}
	if output := runtimeLogMessages(t, l); output != "hello" {
		t.Fatal(output)
	}
	err := a.runStream(buildLogMeta{AccountID: 4, ServiceID: "svc"}, "/bin/sh", "-c", "echo failure-detail >&2; exit 7")
	if err == nil || strings.Contains(err.Error(), "failure-detail") {
		t.Fatalf("service error behavior changed: %v", err)
	}
}
func TestRuntimeFileLogsMetadataNotContents(t *testing.T) {
	root := runtimeFilesFixture(t)
	var lines []string
	err := installRuntimeFilesLogged(root, []api.RuntimeFile{{Path: "/home/svc/settings", Contents: "private-file-contents", Mode: "0600"}}, func(s string) { lines = append(lines, s) })
	if err != nil {
		t.Fatal(err)
	}
	output := strings.Join(lines, "\n")
	for _, want := range []string{"File 1/1", "/home/svc/settings", "mode=0600", "owner=unchanged", "installed"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %s: %s", want, output)
		}
	}
	if strings.Contains(output, "private-file-contents") {
		t.Fatal("file contents leaked")
	}
	err = installRuntimeFilesLogged(root, []api.RuntimeFile{{Path: "/home/svc/settings", Owner: json.RawMessage(`"missing-user"`)}}, func(s string) { lines = append(lines, s) })
	if err == nil || !strings.Contains(err.Error(), "/home/svc/settings") || !strings.Contains(err.Error(), "missing-user") {
		t.Fatalf("missing file failure context: %v", err)
	}
}
