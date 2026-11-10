package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePkgAudit(t *testing.T) {
	out := strings.Join([]string{
		"Fetching vuln.xml.zst: 100%",
		"curl-8.5.0 is vulnerable:",
		"  curl -- multiple vulnerabilities",
		"  CVE: CVE-2023-46218",
		"  CVE: CVE-2023-46219",
		"  WWW: https://vuxml.freebsd.org/freebsd/abc.html",
		"",
		"python39-3.9.16 is vulnerable:",
		"  python -- multiple vulnerabilities",
		"  WWW: https://vuxml.freebsd.org/freebsd/def.html",
		"0 problem(s) in 0 installed package(s) found.",
	}, "\n")
	got := parsePkgAudit(out)
	if len(got.Vulnerable) != 2 {
		t.Fatalf("advisories = %+v", got.Vulnerable)
	}
	curl := got.Vulnerable[0]
	if curl.Package != "curl-8.5.0" || curl.Summary != "curl -- multiple vulnerabilities" || curl.CVE != "CVE-2023-46218, CVE-2023-46219" || curl.URL != "https://vuxml.freebsd.org/freebsd/abc.html" {
		t.Fatalf("curl = %+v", curl)
	}
	if got.Vulnerable[1].Package != "python39-3.9.16" || got.Vulnerable[1].CVE != "" {
		t.Fatalf("python = %+v", got.Vulnerable[1])
	}
	clean := parsePkgAudit("vulnxml file up-to-date\n")
	if len(clean.Vulnerable) != 0 || clean.Error != "" {
		t.Fatalf("clean = %+v", clean)
	}
}

func TestRuntimeAuditResult(t *testing.T) {
	sample := "curl-8.5.0 is vulnerable:\n  curl -- multiple vulnerabilities\n  CVE: CVE-2023-46218\n  WWW: https://vuxml.freebsd.org/freebsd/abc.html\n"
	cmd := exec.Command("/bin/sh", "-c", "exit 1")
	err := commandError("pkg", cmd.Run())
	got := runtimeAuditResult(sample, err)
	if got.Error != "" || len(got.Vulnerable) != 1 || got.Vulnerable[0].CVE != "CVE-2023-46218" {
		t.Fatalf("exit 1 = %+v", got)
	}
	failed := runtimeAuditResult("partial", commandError("pkg", exec.Command("/bin/sh", "-c", "exit 3").Run()))
	if failed.Error == "" || len(failed.Vulnerable) != 0 {
		t.Fatalf("fetch failure = %+v", failed)
	}
	if code, ok := commandExitCode(err); !ok || code != 1 || strings.Count(err.Error(), "exit status") != 1 {
		t.Fatalf("exit code err = %v", err)
	}
}

func TestRuntimeAuditFileRoundTrip(t *testing.T) {
	root := t.TempDir()
	audit := runtimeAudit{Vulnerable: []runtimeAdvisory{{
		Package: "curl-8.5.0", Summary: "curl -- multiple vulnerabilities", CVE: "CVE-2023-46218", URL: "https://vuxml.freebsd.org/freebsd/abc.html",
	}}}
	if err := writeRuntimeAudit(root, audit); err != nil {
		t.Fatal(err)
	}
	got, ok := readRuntimeAudit(root)
	if !ok || len(got.Vulnerable) != 1 || got.Vulnerable[0].Package != "curl-8.5.0" || got.Vulnerable[0].URL != audit.Vulnerable[0].URL {
		t.Fatalf("read = %+v %v", got, ok)
	}
	if _, ok := readRuntimeAudit("relative"); ok {
		t.Fatal("read a relative root")
	}
	if err := writeRuntimeAudit("relative", audit); err == nil {
		t.Fatal("wrote through a relative root")
	}
}

func TestWriteRuntimeAuditRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "var")); err != nil {
		t.Fatal(err)
	}
	err := writeRuntimeAudit(root, runtimeAudit{})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "audit.json")); !os.IsNotExist(statErr) {
		t.Fatal(statErr)
	}
}

func TestRemoveFetchedVulnDB(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "var/db/pkg")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vuln.xml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local.sqlite"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	removeFetchedVulnDB(root)
	if _, err := os.Stat(filepath.Join(dir, "vuln.xml")); !os.IsNotExist(err) {
		t.Fatalf("vuln.xml: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "local.sqlite")); err != nil {
		t.Fatal(err)
	}
	removeFetchedVulnDB(root)
	removeFetchedVulnDB("relative")
}
