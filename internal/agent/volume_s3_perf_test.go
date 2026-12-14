package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"angelcloud/backend/api"
	"golang.org/x/sys/unix"
)

func TestVolumeRWLock(t *testing.T) {
	ctx := context.Background()
	l := newVolumeRWLock()
	mustFile(t, l.lock(ctx, false))
	mustFile(t, l.lock(ctx, false))
	if l.tryLock() {
		t.Fatal("tryLock with readers")
	}
	// A waiting writer holds back new readers, so reads can't starve it.
	wrote := make(chan error, 1)
	go func() { wrote <- l.lock(ctx, true) }()
	waitFor(t, func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.waiting == 1 })
	readCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if err := l.lock(readCtx, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reader passed a waiting writer: %v", err)
	}
	cancel()
	l.unlock(false)
	l.unlock(false)
	mustFile(t, <-wrote)
	if l.tryLock() {
		t.Fatal("tryLock while held")
	}
	read := make(chan error, 1)
	go func() { read <- l.lock(ctx, false) }()
	select {
	case <-read:
		t.Fatal("reader ran during a write")
	case <-time.After(20 * time.Millisecond):
	}
	l.unlock(true)
	mustFile(t, <-read)
	l.unlock(false)

	// A writer that gives up lets the readers it held back through.
	mustFile(t, l.lock(ctx, false))
	writeCtx, stop := context.WithCancel(ctx)
	gaveUp := make(chan error, 1)
	go func() { gaveUp <- l.lock(writeCtx, true) }()
	waitFor(t, func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.waiting == 1 })
	read = make(chan error, 1)
	go func() { read <- l.lock(ctx, false) }()
	stop()
	if err := <-gaveUp; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	mustFile(t, <-read)
	l.unlock(false)
	l.unlock(false)
	if !l.tryLock() {
		t.Fatal("tryLock on a free lock")
	}
	l.unlock(true)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStagedFilePublish(t *testing.T) {
	f, dir := fileFixture(t)
	ctx := context.Background()
	mustFile(t, os.WriteFile(dir+"/old.txt", []byte("old"), 0600))
	staged, err := f.stage(ctx, "old.txt", strings.NewReader("new"))
	mustFile(t, err)
	if b, _ := os.ReadFile(dir + "/old.txt"); string(b) != "old" {
		t.Fatal("visible before publish")
	}
	if err := staged.publish(false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("publish without replace over a file: %v", err)
	}
	mustFile(t, staged.publish(true))
	staged.discard()
	staged.discard()
	if b, _ := os.ReadFile(dir + "/old.txt"); string(b) != "new" {
		t.Fatal("not published")
	}
	if info, _ := os.Stat(dir + "/old.txt"); info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v, want the replaced file's", info.Mode().Perm())
	}
	if staged.etag != "22af645d1859cb5ca6da0c484f1f37ea" || staged.size != 3 {
		t.Fatal(staged.etag, staged.size)
	}

	fresh, err := f.stage(ctx, "fresh.txt", strings.NewReader("x"))
	mustFile(t, err)
	mustFile(t, fresh.publish(false))
	fresh.discard()
	gone, err := f.stage(ctx, "gone.txt", strings.NewReader("x"))
	mustFile(t, err)
	gone.discard()
	if _, err := os.Stat(dir + "/gone.txt"); !os.IsNotExist(err) {
		t.Fatal("discarded file published")
	}
	left, _ := os.ReadDir(dir + "/._angelcloud-storage/upload")
	if len(left) != 0 {
		t.Fatalf("staging files left: %v", left)
	}
}

func TestListKeysOrderAndPaging(t *testing.T) {
	f, dir := fileFixture(t)
	ctx := context.Background()
	keys := []string{"a-b", "a/x", "a/y/z", "a0", "b", "c/d/e/f", "c/d/e0", "c/d/g", "c/h", "z"}
	for _, k := range keys {
		mustFile(t, f.mkdirParents(k))
		mustFile(t, os.WriteFile(dir+"/"+k, []byte("1"), 0644))
	}
	mustFile(t, os.WriteFile(dir+"/a/._angelcloud-x", []byte("1"), 0644))
	mustFile(t, os.Symlink("b", dir+"/link"))
	want := slices.Clone(keys)
	slices.Sort(want)

	list := func(req api.FileRequest) ([]string, string) {
		t.Helper()
		resp, err := f.listKeys(ctx, req)
		mustFile(t, err)
		var got []string
		for _, e := range resp.Entries {
			got = append(got, e.Name)
		}
		return got, resp.Next
	}
	all, next := list(api.FileRequest{Recursive: true})
	if !slices.Equal(all, want) || next != "" {
		t.Fatalf("all = %v, want %v", all, want)
	}
	for _, page := range []int{1, 2, 3} {
		var got []string
		cursor := ""
		for i := 0; i < 50; i++ {
			names, next := list(api.FileRequest{Recursive: true, MaxKeys: page, Cursor: cursor})
			got = append(got, names...)
			if next == "" {
				break
			}
			cursor = next
		}
		if !slices.Equal(got, want) {
			t.Fatalf("pages of %d = %v, want %v", page, got, want)
		}
	}
	var got []string
	cursor := ""
	for i := 0; i < 50; i++ {
		names, next := list(api.FileRequest{Delimiter: "/", MaxKeys: 1, Cursor: cursor})
		got = append(got, names...)
		if next == "" {
			break
		}
		cursor = next
	}
	if w := []string{"a-b", "a/", "a0", "b", "c/", "z"}; !slices.Equal(got, w) {
		t.Fatalf("delimited pages = %v, want %v", got, w)
	}
	for prefix, w := range map[string][]string{
		"c/d/":                  {"c/d/e/f", "c/d/e0", "c/d/g"},
		"c/d/e":                 {"c/d/e/f", "c/d/e0"},
		"a":                     {"a-b", "a/x", "a/y/z", "a0"},
		"nope/":                 nil,
		"b/":                    nil,
		"link/":                 nil,
		"a/._an":                nil,
		"._angelcloud-storage/": nil,
	} {
		if got, _ := list(api.FileRequest{Recursive: true, Prefix: prefix}); !slices.Equal(got, w) {
			t.Errorf("prefix %q = %v, want %v", prefix, got, w)
		}
	}
	if got, _ := list(api.FileRequest{Delimiter: "/", Prefix: "c/"}); !slices.Equal(got, []string{"c/d/", "c/h"}) {
		t.Errorf("delimited c/ = %v", got)
	}
}

func TestCheckMountedFrom(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Open(dir)
	mustFile(t, err)
	defer f.Close()
	var st unix.Statfs_t
	mustFile(t, unix.Fstatfs(int(f.Fd()), &st))
	fsType, source := string(cString(st.Fstypename[:])), string(cString(st.Mntfromname[:]))
	mustFile(t, checkMountedFrom(f, fsType, source))
	if err := checkMountedFrom(f, "zfs", "pool/angelcloud/volumes/ns/vol"); !errors.Is(err, errNotMounted) {
		t.Fatalf("wrong dataset: %v", err)
	}
	if err := checkMountedFrom(f, fsType, source+"x"); !errors.Is(err, errNotMounted) {
		t.Fatalf("wrong source: %v", err)
	}
}

func TestListKeysSparseAndExactPages(t *testing.T) {
	f, dir := fileFixture(t)
	for i := range 300 {
		mustFile(t, os.Mkdir(fmt.Sprintf("%s/d%03d", dir, i), 0755))
	}
	for _, name := range []string{"a", "z"} {
		mustFile(t, os.WriteFile(dir+"/"+name, nil, 0644))
	}
	ctx := context.Background()
	first, err := f.listKeys(ctx, api.FileRequest{MaxKeys: 1})
	mustFile(t, err)
	if first.Next != "a" {
		t.Fatal(first)
	}
	last, err := f.listKeys(ctx, api.FileRequest{MaxKeys: 1, Cursor: first.Next})
	mustFile(t, err)
	if len(last.Entries) != 1 || last.Entries[0].Name != "z" || last.Next != "" {
		t.Fatal(last)
	}
	page, err := f.listKeys(ctx, api.FileRequest{MaxKeys: 300, Prefix: "d", Delimiter: "/"})
	mustFile(t, err)
	if len(page.Entries) != 300 || page.Next != "" {
		t.Fatal(len(page.Entries), page.Next)
	}
}

func BenchmarkListKeysWideDirectory(b *testing.B) {
	dir := b.TempDir()
	f, err := openVolumeFS(dir, -1)
	if err != nil {
		b.Fatal(err)
	}
	defer f.root.Close()
	for i := range 10000 {
		if err := os.WriteFile(fmt.Sprintf("%s/k%05d", dir, i), nil, 0644); err != nil {
			b.Fatal(err)
		}
	}
	req := api.FileRequest{MaxKeys: 100, Cursor: "k04999"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := f.listKeys(context.Background(), req)
		if err != nil || page.Next != "k05099" {
			b.Fatal(page.Next, err)
		}
	}
}

func BenchmarkConcurrentPartUploads(b *testing.B) {
	f, err := openVolumeFS(b.TempDir(), -1)
	if err != nil {
		b.Fatal(err)
	}
	defer f.root.Close()
	upload, err := f.createMultipart("large")
	if err != nil {
		b.Fatal(err)
	}
	payload := strings.Repeat("x", 5<<20)
	var worker atomic.Int64
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		req := api.FileRequest{UploadID: upload.UploadID, PartNumber: int(worker.Add(1)), Path: "large"}
		for pb.Next() {
			if _, err := f.writePart(context.Background(), req, strings.NewReader(payload)); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
