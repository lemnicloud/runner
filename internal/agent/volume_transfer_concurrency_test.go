package agent

import (
	"angelcloud/backend/api"
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestMultipartLockConcurrency(t *testing.T) {
	a := &Agent{}
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := a.withUploadLock(context.Background(), "v", api.FileRequest{Op: "part", UploadID: "u", PartNumber: 1}, func() (api.FileResponse, error) { close(entered); <-release; return api.FileResponse{}, nil })
		done <- err
	}()
	<-entered
	_, err := a.withUploadLock(context.Background(), "v", api.FileRequest{Op: "part", UploadID: "u", PartNumber: 2}, func() (api.FileResponse, error) { return api.FileResponse{}, nil })
	mustFile(t, err)
	for _, req := range []api.FileRequest{{Op: "part", UploadID: "u", PartNumber: 1}, {Op: "complete", UploadID: "u"}, {Op: "abort", UploadID: "u"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		_, err := a.withUploadLock(ctx, "v", req, func() (api.FileResponse, error) {
			t.Error("operation passed active part")
			return api.FileResponse{}, nil
		})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: %v", req.Op, err)
		}
	}
	close(release)
	mustFile(t, <-done)
	a.uploadLocksMu.Lock()
	defer a.uploadLocksMu.Unlock()
	if len(a.uploadLocks) != 0 {
		t.Fatal("retained locks")
	}
}

func TestCopyWithinStaging(t *testing.T) {
	f, dir := fileFixture(t)
	a := &Agent{}
	mustFile(t, os.WriteFile(dir+"/source", []byte("original"), 0600))
	offer := api.FileOffer{Volume: "v", Request: api.FileRequest{Op: "copy", Path: "source", Destination: "dest"}}
	lock := a.volumeFileLock("v")
	mustFile(t, lock.lock(context.Background(), false))
	done := make(chan error, 1)
	go func() { done <- a.copyWithin(context.Background(), f, offer) }()
	waitFor(t, func() bool { lock.mu.Lock(); defer lock.mu.Unlock(); return lock.waiting > 0 })
	if _, err := os.Stat(dir + "/dest"); !os.IsNotExist(err) {
		t.Fatalf("published early: %v", err)
	}
	mustFile(t, os.Rename(dir+"/source", dir+"/old"))
	mustFile(t, os.WriteFile(dir+"/source", []byte("replacement"), 0644))
	lock.unlock(false)
	mustFile(t, <-done)
	got, err := os.ReadFile(dir + "/dest")
	mustFile(t, err)
	if string(got) != "original" {
		t.Fatal(string(got))
	}
	info, err := os.Stat(dir + "/dest")
	mustFile(t, err)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	if err := a.copyWithin(context.Background(), f, offer); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	offer.Request.Replace = true
	mustFile(t, a.copyWithin(context.Background(), f, offer))
	mustFile(t, lock.lock(context.Background(), false))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- a.copyWithin(ctx, f, offer) }()
	waitFor(t, func() bool { lock.mu.Lock(); defer lock.mu.Unlock(); return lock.waiting > 0 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	lock.unlock(false)
	entries, err := os.ReadDir(dir + "/._angelcloud-storage/upload")
	mustFile(t, err)
	if len(entries) != 0 {
		t.Fatal("staging leaked")
	}
	for _, dst := range []string{"source", "source/child"} {
		offer.Request.Destination = dst
		if err := a.copyWithin(context.Background(), f, offer); err == nil {
			t.Fatalf("accepted %s", dst)
		}
	}
	mustFile(t, os.Mkdir(dir+"/folder", 0700))
	mustFile(t, os.WriteFile(dir+"/folder/item", []byte("x"), 0644))
	offer.Request.Path = "folder"
	offer.Request.Destination = "folder-copy"
	mustFile(t, a.copyWithin(context.Background(), f, offer))
	if _, err := os.Stat(dir + "/folder-copy/item"); err != nil {
		t.Fatal(err)
	}
}

func TestMultipartExclusiveBlocksParts(t *testing.T) {
	for _, op := range []string{"complete", "abort"} {
		t.Run(op, func(t *testing.T) {
			a := &Agent{}
			entered, release := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := a.withUploadLock(context.Background(), "v", api.FileRequest{Op: op, UploadID: "u"}, func() (api.FileResponse, error) { close(entered); <-release; return api.FileResponse{}, nil })
				done <- err
			}()
			<-entered
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			_, err := a.withUploadLock(ctx, "v", api.FileRequest{Op: "part-copy", UploadID: "u", PartNumber: 2}, func() (api.FileResponse, error) {
				t.Error("part passed exclusive operation")
				return api.FileResponse{}, nil
			})
			cancel()
			close(release)
			mustFile(t, <-done)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
		})
	}
}
