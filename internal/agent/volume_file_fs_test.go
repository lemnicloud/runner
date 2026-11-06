package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"angelcloud/backend/api"
	"golang.org/x/sys/unix"
)

func fileFixture(t *testing.T) (*volumeFS, string) {
	t.Helper()
	dir := t.TempDir()
	fs, e := openVolumeFS(dir, -1)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { fs.root.Close() })
	return fs, dir
}
func mustFile(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func TestVolumeFileOperations(t *testing.T) {
	f, dir := fileFixture(t)
	ctx := context.Background()
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "mkdir", Path: "folder"}))
	mustFile(t, f.write(ctx, "folder/data.txt", strings.NewReader("first"), false, ""))
	if e := f.write(ctx, "folder/data.txt", strings.NewReader("clobber"), false, ""); !errors.Is(e, os.ErrExist) {
		t.Fatalf("collision: %v", e)
	}
	mustFile(t, os.Chmod(filepath.Join(dir, "folder/data.txt"), 0640))
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "write", Path: "folder/data.txt", Content: "saved", Revision: revision([]byte("first"))}))
	if e := f.mutate(ctx, api.FileRequest{Op: "write", Path: "folder/data.txt", Content: "stale", Revision: revision([]byte("first"))}); fileResult(e).Status != 409 {
		t.Fatalf("stale save: %v", e)
	}
	info, e := os.Stat(filepath.Join(dir, "folder/data.txt"))
	mustFile(t, e)
	if info.Mode().Perm() != 0640 {
		t.Fatal("mode changed")
	}
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "copy", Path: "folder", Destination: "copied"}))
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "move", Path: "copied/data.txt", Destination: "moved.txt"}))
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "rename", Path: "moved.txt", Destination: "renamed.txt"}))
	b, e := os.ReadFile(filepath.Join(dir, "renamed.txt"))
	mustFile(t, e)
	if string(b) != "saved" {
		t.Fatal(string(b))
	}
	for _, op := range []string{"copy", "move"} {
		if e := f.mutate(ctx, api.FileRequest{Op: op, Path: "folder", Destination: "folder/sub"}); e == nil {
			t.Fatalf("%s into self", op)
		}
	}
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "copy", Path: "folder", Destination: "copied", Replace: true}))
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "delete", Path: "folder"}))
	if _, e = os.Stat(filepath.Join(dir, "folder")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("recursive delete failed")
	}
	for _, p := range []string{".", "", "..", "../outside", "/etc/passwd", "folder/../../outside"} {
		if e := f.mutate(ctx, api.FileRequest{Op: "delete", Path: p}); e == nil {
			t.Fatalf("accepted root/escape %q", p)
		}
	}
}
func TestVolumeFileListingAndText(t *testing.T) {
	f, dir := fileFixture(t)
	ctx := context.Background()
	mustFile(t, os.Mkdir(filepath.Join(dir, "z-folder"), 0755))
	mustFile(t, os.WriteFile(filepath.Join(dir, ".hidden"), []byte("ok"), 0644))
	for i := 0; i < 210; i++ {
		mustFile(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%03d", i)), []byte("content"), 0644))
	}
	response, e := f.list(ctx, api.FileRequest{Op: "list", Page: 1})
	mustFile(t, e)
	if len(response.Entries) != 200 || response.Total != 212 || response.Entries[0].Name != "z-folder" {
		t.Fatalf("bad pagination: %+v", response)
	}
	response, e = f.list(ctx, api.FileRequest{Op: "list", Page: 2, Cursor: response.Next})
	mustFile(t, e)
	if len(response.Entries) != 12 {
		t.Fatal("missing next page")
	}
	response, e = f.list(ctx, api.FileRequest{Op: "list", Desc: true})
	mustFile(t, e)
	if response.Entries[0].Type != "directory" {
		t.Fatal("descending order lost directories first")
	}
	for _, contents := range [][]byte{[]byte("\xff\x00binary"), []byte(strings.Repeat("x", api.FileTextLimit+1))} {
		mustFile(t, os.WriteFile(filepath.Join(dir, "binary"), contents, 0644))
		file, e := f.read("binary")
		mustFile(t, e)
		_, e = textContents(file)
		file.Close()
		if e == nil {
			t.Fatal("accepted binary/oversized text")
		}
	}
}
func TestVolumeFileSymlinksAndSpecialFiles(t *testing.T) {
	f, dir := fileFixture(t)
	outside := t.TempDir()
	mustFile(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("outside"), 0644))
	mustFile(t, os.Symlink(outside, filepath.Join(dir, "escape")))
	mustFile(t, os.Mkdir(filepath.Join(dir, "inside"), 0755))
	mustFile(t, os.Symlink("inside", filepath.Join(dir, "alias")))
	for _, p := range []string{"escape/secret", "alias/file"} {
		if _, e := f.read(p); e == nil {
			t.Fatal("followed symlink")
		}
		if e := f.write(context.Background(), p, strings.NewReader("bad"), true, ""); e == nil {
			t.Fatal("wrote through symlink")
		}
	}
	if e := f.mutate(context.Background(), api.FileRequest{Op: "copy", Path: "escape", Destination: "bad-copy"}); e == nil {
		t.Fatal("copied symlink")
	}
	mustFile(t, f.mutate(context.Background(), api.FileRequest{Op: "rename", Path: "escape", Destination: "link"}))
	mustFile(t, f.mutate(context.Background(), api.FileRequest{Op: "delete", Path: "link"}))
	b, e := os.ReadFile(filepath.Join(outside, "secret"))
	mustFile(t, e)
	if string(b) != "outside" {
		t.Fatal("modified outside root")
	}
	mustFile(t, unix.Mkfifo(filepath.Join(dir, "pipe"), 0600))
	if _, e := f.read("pipe"); e == nil {
		t.Fatal("opened FIFO")
	}
	if e := f.mutate(context.Background(), api.FileRequest{Op: "delete", Path: "pipe"}); e == nil {
		t.Fatal("deleted special file")
	}
	// A concurrently swapped directory component is always opened O_NOFOLLOW.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_ = os.Rename(filepath.Join(dir, "inside"), filepath.Join(dir, "parked"))
			_ = os.Symlink(outside, filepath.Join(dir, "inside"))
			_ = os.Remove(filepath.Join(dir, "inside"))
			_ = os.Rename(filepath.Join(dir, "parked"), filepath.Join(dir, "inside"))
		}
	}()
	for i := 0; i < 100; i++ {
		_ = f.write(context.Background(), "inside/secret", strings.NewReader("changed"), true, "")
	}
	<-done
	b, e = os.ReadFile(filepath.Join(outside, "secret"))
	mustFile(t, e)
	if string(b) != "outside" {
		t.Fatal("symlink race escaped")
	}
}

type failingFileReader struct {
	done bool
	err  error
}

func (r *failingFileReader) Read(b []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	return copy(b, []byte("partial")), nil
}
func TestVolumeFileInterruptedWrites(t *testing.T) {
	f, dir := fileFixture(t)
	ctx := context.Background()
	mustFile(t, f.write(ctx, "original", strings.NewReader("preserved"), false, ""))
	for _, reason := range []error{io.ErrUnexpectedEOF, unix.EDQUOT, context.Canceled} {
		e := f.write(ctx, "original", &failingFileReader{err: reason}, true, "")
		if e == nil {
			t.Fatal("failed upload published")
		}
		b, err := os.ReadFile(filepath.Join(dir, "original"))
		mustFile(t, err)
		if string(b) != "preserved" {
			t.Fatal("original lost")
		}
	}
	upload := filepath.Join(dir, "._angelcloud-storage", "upload")
	if entries, err := os.ReadDir(upload); err == nil && len(entries) != 0 {
		t.Fatal("temporary file left behind")
	}
	if fileResult(unix.EDQUOT).Status != 507 {
		t.Fatal("quota error not explained")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if e := f.write(cancelled, "cancelled", strings.NewReader("bad"), false, ""); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	if _, err := os.Stat(filepath.Join(dir, "cancelled")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled file published")
	}
}

func TestVolumeFileSvcOwnership(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("svc ownership requires a root-runner test on the target host")
	}
	dir := t.TempDir()
	f, e := openVolumeFS(dir, svcUID)
	mustFile(t, e)
	defer f.root.Close()
	ctx := context.Background()
	mustFile(t, f.write(ctx, "owned", strings.NewReader("svc"), false, ""))
	mustFile(t, f.mutate(ctx, api.FileRequest{Op: "mkdir", Path: "owned-directory"}))
	for _, name := range []string{"owned", "owned-directory"} {
		s, e := statAt(f.root, name)
		mustFile(t, e)
		if s.Uid != svcUID || s.Gid != svcUID {
			t.Fatalf("%s: uid=%d gid=%d", name, s.Uid, s.Gid)
		}
	}
}

func TestVolumeFileCopyFailureDoesNotPublishPartialTree(t *testing.T) {
	f, dir := fileFixture(t)
	ctx := context.Background()
	mustFile(t, os.Mkdir(filepath.Join(dir, "source"), 0755))
	mustFile(t, os.WriteFile(filepath.Join(dir, "source", "data"), []byte("ok"), 0644))
	mustFile(t, os.Symlink("data", filepath.Join(dir, "source", "link")))
	if e := f.mutate(ctx, api.FileRequest{Op: "copy", Path: "source", Destination: "destination"}); e == nil {
		t.Fatal("recursive copy accepted a symlink")
	}
	if _, e := os.Stat(filepath.Join(dir, "destination")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("partial tree published")
	}
	upload := filepath.Join(dir, "._angelcloud-storage", "upload")
	if staged, err := os.ReadDir(upload); err == nil && len(staged) != 0 {
		t.Fatal("staging tree not cleaned")
	}
	if _, err := f.list(ctx, api.FileRequest{Op: "list", Cursor: "invalid!"}); err == nil {
		t.Fatal("invalid listing cursor accepted")
	}
}
