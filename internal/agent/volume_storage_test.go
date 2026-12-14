package agent

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"testing"

	"angelcloud/backend/api"
)

func TestVolumeStorageParentsHiddenMD5RangeAndParts(t *testing.T) {
	f, dir := fileFixture(t)
	ctx := context.Background()
	mustFile(t, f.mkdirParents("a/b/c.txt"))
	if info, err := os.Stat(dir + "/a/b"); err != nil || !info.IsDir() {
		t.Fatal("parents", err)
	}
	mustFile(t, f.write(ctx, "a/b/c.txt", strings.NewReader("hello"), true, ""))
	file, err := f.read("a/b/c.txt")
	mustFile(t, err)
	sum, err := getUserAttr(file, "angel_md5")
	file.Close()
	mustFile(t, err)
	want := md5.Sum([]byte("hello"))
	if sum != hex.EncodeToString(want[:]) {
		t.Fatal(sum)
	}
	ranged, err := f.openRange(api.FileRequest{Path: "a/b/c.txt", Offset: 1, Length: 3})
	mustFile(t, err)
	buf := make([]byte, 8)
	n, err := io.ReadFull(ranged, buf[:3])
	ranged.Close()
	if err != nil || n != 3 || string(buf[:3]) != "ell" {
		t.Fatalf("range %q %v", buf[:n], err)
	}
	mustFile(t, os.Mkdir(dir+"/._angelcloud-secret", 0755))
	mustFile(t, os.WriteFile(dir+"/._angelcloud-secret/hidden.txt", []byte("no"), 0644))
	listed, err := f.list(ctx, api.FileRequest{Op: "list"})
	mustFile(t, err)
	for _, entry := range listed.Entries {
		if strings.HasPrefix(entry.Name, "._angelcloud") {
			t.Fatal("internal name listed", entry.Name)
		}
	}
	if _, err := f.stat("._angelcloud-secret"); err == nil {
		t.Fatal("stat of internal name")
	}
	if err := f.write(ctx, "._angelcloud-secret/x", strings.NewReader("x"), true, ""); err == nil {
		t.Fatal("write of internal name")
	}
	created, err := f.createMultipart("a/b/parted")
	mustFile(t, err)
	part, err := f.writePart(ctx, api.FileRequest{UploadID: created.UploadID, PartNumber: 1}, strings.NewReader("xyz"))
	mustFile(t, err)
	done, err := f.assembleMultipart(ctx, api.FileRequest{UploadID: created.UploadID, Parts: []api.FilePart{{Number: 1, ETag: part.ETag}}})
	mustFile(t, err)
	if !strings.HasSuffix(done.etag, "-1") || done.size != 3 {
		t.Fatal(done.etag, done.size)
	}
	if _, err := os.Stat(dir + "/a/b/parted"); !os.IsNotExist(err) {
		t.Fatal("assembled object visible before publish", err)
	}
	mustFile(t, done.publish(true))
	done.discard()
	mustFile(t, f.abortMultipart(created.UploadID))
	body, err := os.ReadFile(dir + "/a/b/parted")
	mustFile(t, err)
	if string(body) != "xyz" {
		t.Fatal(string(body))
	}
	if _, err := os.Stat(dir + "/._angelcloud-storage/multipart-upload/" + created.UploadID); !os.IsNotExist(err) {
		t.Fatal("multipart staging remains", err)
	}
}

func TestStoredETagInvalidatedByExternalEdit(t *testing.T) {
	f, dir := fileFixture(t)
	mustFile(t, f.write(context.Background(), "object", strings.NewReader("first"), true, ""))
	original, err := f.fileETag("object")
	mustFile(t, err)
	expected := md5.Sum([]byte("first"))
	if original != hex.EncodeToString(expected[:]) {
		t.Fatal("newly published MD5 not preserved")
	}
	info, err := os.Stat(dir + "/object")
	mustFile(t, err)
	// An app can overwrite data and preserve the old mtime. ctime must still fence
	// the stored MD5 proof, without reading the whole object to hash it.
	mustFile(t, os.WriteFile(dir+"/object", []byte("other"), 0644))
	mustFile(t, os.Chtimes(dir+"/object", info.ModTime(), info.ModTime()))
	changed, err := f.fileETag("object")
	mustFile(t, err)
	if changed == original {
		t.Fatal("external edit retained stale MD5")
	}
}

func TestMultipartFailedRetryPreservesCommittedPart(t *testing.T) {
	f, _ := fileFixture(t)
	ctx := context.Background()
	upload, err := f.createMultipart("object")
	mustFile(t, err)
	req := api.FileRequest{UploadID: upload.UploadID, Path: "object", PartNumber: 1}
	original, err := f.writePart(ctx, req, strings.NewReader("first"))
	mustFile(t, err)
	if _, err = f.writePart(ctx, req, &failingFileReader{err: io.ErrUnexpectedEOF}); err == nil {
		t.Fatal("failed retry succeeded")
	}
	page, err := f.listParts(req)
	mustFile(t, err)
	if len(page.Parts) != 1 || page.Parts[0].ETag != original.ETag || page.Parts[0].Size != 5 || page.Parts[0].ModifiedUnixMs <= 0 {
		t.Fatal(page)
	}
	req.Parts = page.Parts
	staged, err := f.assembleMultipart(ctx, req)
	mustFile(t, err)
	defer staged.discard()
	if staged.size != 5 {
		t.Fatal(staged.size)
	}
}
