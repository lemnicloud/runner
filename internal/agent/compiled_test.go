package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStageCompiledTree(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	previous := filepath.Join(root, "previous")
	if err := os.MkdirAll(filepath.Join(checkout, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "bin", "server"), []byte("elf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "README"), []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(previous, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(previous, "keep"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(root, "dest")
	n, err := stageCompiledTree(checkout, dest, "", "bin/server", []string{"data/logs"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("bytes = %d", n)
	}
	got, err := os.ReadFile(filepath.Join(dest, "bin", "server"))
	if err != nil || string(got) != "elf" {
		t.Fatalf("binary = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "data")); err != nil {
		t.Fatal("volume directory missing")
	}
	if _, err := os.Stat(filepath.Join(dest, "README")); !os.IsNotExist(err) {
		t.Fatal("the published tree still has the source")
	}
	if b, err := os.ReadFile(filepath.Join(checkout, "README")); err != nil || string(b) != "source" {
		t.Fatal("checkout was modified")
	}
	if b, err := os.ReadFile(filepath.Join(previous, "keep")); err != nil || string(b) != "old" {
		t.Fatal("previous tree was modified")
	}
	srcInfo, err := os.Stat(filepath.Join(checkout, "bin", "server"))
	info, err2 := os.Stat(filepath.Join(dest, "bin", "server"))
	if err != nil || err2 != nil || info.Mode().Perm() != srcInfo.Mode().Perm() {
		t.Fatalf("mode = %v %v, source %v %v", info, err2, srcInfo, err)
	}

	// A symlink is not a file the cell can run, and the checkout stays.
	linked := filepath.Join(root, "linked")
	if err := os.MkdirAll(linked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(checkout, "bin", "server"), filepath.Join(linked, "server")); err != nil {
		t.Fatal(err)
	}
	if _, err := stageCompiledTree(linked, filepath.Join(root, "from-link"), "", "server", nil); err == nil || !strings.Contains(err.Error(), "didn't produce server") {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(linked, "server")); err != nil {
		t.Fatal("symlink checkout was removed")
	}

	// A missing file fails and leaves the checkout in place.
	if _, err := stageCompiledTree(checkout, filepath.Join(root, "missing"), "", "bin/missing", nil); err == nil || !strings.Contains(err.Error(), "didn't produce bin/missing") {
		t.Fatalf("missing: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(checkout, "README")); err != nil || string(b) != "source" {
		t.Fatal("missing publish changed the checkout")
	}

	if _, err := stageCompiledTree(checkout, filepath.Join(root, "escape"), "", "../server", nil); err == nil || !strings.Contains(err.Error(), "outside the working directory") {
		t.Fatalf("escape: %v", err)
	}
	if _, err := stageCompiledTree(checkout, filepath.Join(root, "volume"), "", "data/server", []string{"data"}); err == nil || !strings.Contains(err.Error(), "on a volume") {
		t.Fatalf("volume: %v", err)
	}

	// Working directory is a prefix of the published path. The owner still sees the path they typed.
	nested := filepath.Join(root, "nested")
	if err := os.MkdirAll(filepath.Join(checkout, "api", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "api", "bin", "api"), []byte("app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := stageCompiledTree(checkout, nested, "api", "bin/api", nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(nested, "api", "bin", "api")); err != nil || string(b) != "app" {
		t.Fatalf("nested = %q, %v", b, err)
	}
}

func TestCompiledRecoverPlan(t *testing.T) {
	bin, back, full := compiledRecoverPlan(true, true, false)
	if !bin || !back || full {
		t.Fatalf("interrupted rename: bin=%v back=%v full=%v", bin, back, full)
	}
	bin, back, full = compiledRecoverPlan(false, true, true)
	if bin || back || !full {
		t.Fatalf("slim in place: bin=%v back=%v full=%v", bin, back, full)
	}
	bin, back, full = compiledRecoverPlan(false, false, true)
	if bin || back || full {
		t.Fatalf("finished: bin=%v back=%v full=%v", bin, back, full)
	}
}

func TestBuildMessagePublish(t *testing.T) {
	err := &publishError{reason: "The build didn't produce bin/server."}
	if got := buildMessage(err); got != err.reason {
		t.Fatalf("build message = %q", got)
	}
	if got := checkoutMessage(err); got != err.reason {
		t.Fatalf("checkout message = %q", got)
	}
}

func TestCompiledRejectsParentSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	outside := filepath.Join(root, "outside")
	os.MkdirAll(checkout, 0700)
	os.MkdirAll(outside, 0700)
	os.WriteFile(filepath.Join(outside, "secret"), []byte("host only"), 0600)
	if err := os.Symlink(outside, filepath.Join(checkout, "bin")); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "published")
	if _, err := stageCompiledTree(checkout, dest, "", "bin/secret", nil); err == nil {
		t.Fatal("published a host file through a parent symlink")
	}
	if _, err := os.Stat(filepath.Join(dest, "bin", "secret")); !os.IsNotExist(err) {
		t.Fatal("outside file was published")
	}
}
