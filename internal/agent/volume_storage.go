package agent

import (
	"container/heap"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"

	"strconv"
	"strings"
	"time"

	"angelcloud/backend/api"
	"golang.org/x/sys/unix"
)

const storageDirName = "._angelcloud-storage"
const multipartDirName = "multipart-upload"

func mkdirAt(d *os.File, name string, mode uint32) error {
	err := unix.Mkdirat(int(d.Fd()), name, mode)
	if err == nil || errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

func openDirAt(d *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(d.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (f *volumeFS) mkdirParents(p string) error {
	p, err := cleanFilePath(p)
	if err != nil {
		return err
	}
	dir := path.Dir(p)
	if dir == "." {
		return nil
	}
	cur := f.root
	for _, name := range strings.Split(dir, "/") {
		if err := mkdirAt(cur, name, 0755); err != nil {
			return err
		}
		next, err := openDirAt(cur, name)
		if cur != f.root {
			cur.Close()
		}
		if err != nil {
			return err
		}
		if err := f.own(next); err != nil {
			next.Close()
			return err
		}
		cur = next
	}
	if cur != f.root {
		cur.Close()
	}
	return nil
}

func (f *volumeFS) fileETag(p string) (string, error) {
	file, err := f.read(p)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return f.etagForOpen(p, file)
}

// openFileETag is the ETag of an open file, so it matches the bytes read from that file.
func openFileETag(file *os.File) (string, error) {
	fingerprint, err := etagFileFingerprint(file)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(fingerprint))
	return hex.EncodeToString(sum[:16]), nil
}

func etagFromStat(size int64, modified time.Time) string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(size, 10) + "-" + strconv.FormatInt(modified.UnixNano(), 10)))
	return hex.EncodeToString(sum[:16])
}

func (f *volumeFS) stat(p string) (api.FileResponse, error) {
	d, n, err := f.parent(p)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer d.Close()
	s, err := statAt(d, n)
	if err != nil {
		return api.FileResponse{}, err
	}
	kind := "special"
	switch s.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		kind = "file"
	case unix.S_IFDIR:
		kind = "directory"
	case unix.S_IFLNK:
		kind = "symlink"
	}
	resp := api.FileResponse{Status: 200, Size: s.Size, Modified: time.Unix(s.Mtim.Sec, s.Mtim.Nsec), Content: kind}
	if kind == "file" {
		resp.ETag, _ = f.fileETag(p)
	}
	return resp, nil
}

func (f *volumeFS) openRange(req api.FileRequest) (*os.File, error) {
	file, err := f.read(req.Path)
	if err != nil {
		return nil, err
	}
	if req.Offset > 0 {
		if _, err := file.Seek(req.Offset, io.SeekStart); err != nil {
			file.Close()
			return nil, err
		}
	}
	return file, nil
}

func (f *volumeFS) deleteMany(ctx context.Context, paths []string) (api.FileResponse, error) {
	if len(paths) > 1000 {
		return api.FileResponse{}, failFile(400, "Delete at most 1000 keys.")
	}
	var failed []api.FileEntry
	for _, p := range paths {
		if err := f.mutate(ctx, api.FileRequest{Op: "delete", Path: p}); err != nil {
			failed = append(failed, api.FileEntry{Name: p, Type: fileResult(err).Error})
		}
	}
	return api.FileResponse{Status: 200, Entries: failed, Total: len(paths) - len(failed)}, nil
}

// listKeys lists objects for S3, in S3 key order, after req.Cursor (the last key or common
// prefix of the previous page).
//
// Start at the deepest directory named by the prefix and skip subtrees before
// the cursor. Each visited directory is scanned in batches. Only a matching
// file or common prefix beyond the page proves there is another page.
func (f *volumeFS) listKeys(ctx context.Context, req api.FileRequest) (api.FileResponse, error) {
	resp := api.FileResponse{Status: 200}
	if req.EmptyPage {
		return resp, nil
	}
	limit := pageSize(req)
	add := func(entry api.FileEntry) error {
		if len(resp.Entries) == limit {
			resp.Next = resp.Entries[limit-1].Name
			return errListFull
		}
		resp.Entries = append(resp.Entries, entry)
		return nil
	}
	var walk func(*os.File, string) error
	walk = func(dir *os.File, base string) error {
		after := ""
		for {
			names, more, err := directoryPage(ctx, dir, base, after, req, max(256, limit+1-len(resp.Entries)))
			if err != nil {
				return err
			}
			for _, entry := range names {
				if err := ctx.Err(); err != nil {
					return err
				}
				key := entry.Name
				name := strings.TrimPrefix(key, base)
				if entry.Type == "prefix" {
					if req.Delimiter == "/" {
						if err := add(entry); err != nil {
							return err
						}
						continue
					}
					child, err := openDirAt(dir, strings.TrimSuffix(name, "/"))
					if err != nil {
						continue
					}
					err = walk(child, key)
					child.Close()
					if err != nil {
						return err
					}
					continue
				}
				st, err := statAt(dir, name)
				if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
					continue
				}
				entry.Size = st.Size
				entry.Modified = time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
				if err := add(entry); err != nil {
					return err
				}
			}
			if !more {
				return nil
			}
			// Empty subdirectories or disappearing files can leave the page short.
			after = names[len(names)-1].Name
			if _, err := dir.Seek(0, io.SeekStart); err != nil {
				return err
			}
		}
	}
	start, rel, err := f.prefixDir(req.Prefix)
	if err != nil {
		return api.FileResponse{}, err
	}
	if start != nil {
		defer start.Close()
		if rel != "" {
			rel += "/"
		}
		if err = walk(start, rel); err != nil && !errors.Is(err, errListFull) {
			return api.FileResponse{}, err
		}
	}
	resp.Total = len(resp.Entries)
	return resp, nil
}

func pageSize(req api.FileRequest) int {
	if req.MaxKeys <= 0 || req.MaxKeys > 1000 {
		return 1000
	}
	return req.MaxKeys
}

// Directory order is arbitrary. Keep only the first limit eligible names in a
// max-heap, including the trailing slash when comparing directory names.
func directoryPage(ctx context.Context, dir *os.File, base, after string, req api.FileRequest, limit int) ([]api.FileEntry, bool, error) {
	h := &fileEntryHeap{less: func(a, b api.FileEntry) bool { return a.Name < b.Name }}
	more := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		batch, err := dir.ReadDir(256)
		if err != nil && err != io.EOF {
			return nil, false, err
		}
		for _, e := range batch {
			name := e.Name()
			if reservedVolumeName(name) {
				continue
			}
			t := e.Type()
			if t == fs.ModeIrregular {
				st, err := statAt(dir, name)
				if err != nil {
					continue
				}
				switch st.Mode & unix.S_IFMT {
				case unix.S_IFDIR:
					t = fs.ModeDir
				case unix.S_IFREG:
					t = 0
				default:
					continue
				}
			}
			item := api.FileEntry{Name: base + name, Type: "file"}
			if t.IsDir() {
				item.Name += "/"
				item.Type = "prefix"
			} else if !t.IsRegular() {
				continue
			}
			if item.Name <= after || !strings.HasPrefix(item.Name, req.Prefix) {
				continue
			}
			if item.Name <= req.Cursor && !(t.IsDir() && req.Delimiter != "/" && strings.HasPrefix(req.Cursor, item.Name)) {
				continue
			}
			if h.Len() < limit {
				heap.Push(h, item)
			} else {
				more = true
				if item.Name < h.entries[0].Name {
					h.entries[0] = item
					heap.Fix(h, 0)
				}
			}
		}
		if err == io.EOF {
			break
		}
	}
	slices.SortFunc(h.entries, func(a, b api.FileEntry) int { return strings.Compare(a.Name, b.Name) })
	return h.entries, more, nil
}

// prefixDir opens the deepest directory every key with prefix must be under: for "a/b/c" that
// is a/b, returned with its key "a/b". A missing directory, or one with an internal name,
// means no keys, and returns nil. The directory is always a new descriptor for the caller to
// close: reading entries moves a descriptor's position, so the root's own is never read.
func (f *volumeFS) prefixDir(prefix string) (*os.File, string, error) {
	rel := ""
	if i := strings.LastIndexByte(prefix, '/'); i > 0 {
		rel = prefix[:i]
	}
	cur, err := openDirAt(f.root, ".")
	if err != nil || rel == "" {
		return cur, "", err
	}
	for _, name := range strings.Split(rel, "/") {
		if name == "" || name == "." || name == ".." || reservedVolumeName(name) {
			cur.Close()
			return nil, "", nil
		}
		next, err := openDirAt(cur, name)
		cur.Close()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EMLINK) {
				return nil, "", nil
			}
			return nil, "", err
		}
		cur = next
	}
	return cur, rel, nil
}

var errListFull = errors.New("list full")

func (f *volumeFS) storageRoot() (*os.File, error) {
	if err := mkdirAt(f.root, storageDirName, 0700); err != nil {
		return nil, err
	}
	d, err := openDirAt(f.root, storageDirName)
	if err != nil {
		return nil, err
	}
	if err := f.own(d); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (f *volumeFS) multipartRoot() (*os.File, error) {
	root, err := f.storageRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := mkdirAt(root, multipartDirName, 0700); err != nil {
		return nil, err
	}
	d, err := openDirAt(root, multipartDirName)
	if err != nil {
		return nil, err
	}
	if err := f.own(d); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (f *volumeFS) createMultipart(key string) (api.FileResponse, error) {
	if _, err := cleanFilePath(key); err != nil {
		return api.FileResponse{}, err
	}
	root, err := f.multipartRoot()
	if err != nil {
		return api.FileResponse{}, err
	}
	defer root.Close()
	id := strings.TrimPrefix(randomFileName(), "._angelcloud-")
	if err := mkdirAt(root, id, 0700); err != nil {
		return api.FileResponse{}, err
	}
	dir, err := openDirAt(root, id)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer dir.Close()
	if err := f.own(dir); err != nil {
		return api.FileResponse{}, err
	}
	fd, err := unix.Openat(int(dir.Fd()), "key", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return api.FileResponse{}, err
	}
	file := os.NewFile(uintptr(fd), "key")
	_, err = file.WriteString(key)
	file.Close()
	if err != nil {
		return api.FileResponse{}, err
	}
	return api.FileResponse{Status: 200, UploadID: id}, nil
}

func (f *volumeFS) uploadDir(id string) (*os.File, string, error) {
	if id == "" || strings.Contains(id, "/") || strings.HasPrefix(id, ".") {
		return nil, "", failFile(400, "Missing upload.")
	}
	root, err := f.multipartRoot()
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	dir, err := openDirAt(root, id)
	if err != nil {
		return nil, "", err
	}
	fd, err := unix.Openat(int(dir.Fd()), "key", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		dir.Close()
		return nil, "", err
	}
	keyFile := os.NewFile(uintptr(fd), "key")
	defer keyFile.Close()
	b, err := io.ReadAll(keyFile)
	if err != nil {
		dir.Close()
		return nil, "", err
	}
	return dir, string(b), nil
}

type multipartError struct {
	code  string
	cause error
}

func (e *multipartError) Error() string  { return e.cause.Error() }
func (e *multipartError) Unwrap() error  { return e.cause }
func invalidPart(code, msg string) error { return &multipartError{code, failFile(400, msg)} }

func (f *volumeFS) requestUpload(req api.FileRequest) (*os.File, string, error) {
	dir, key, err := f.uploadDir(req.UploadID)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", &multipartError{"NoSuchUpload", failFile(404, "Upload not found.")}
	}
	return dir, key, err
}

func (f *volumeFS) writePart(ctx context.Context, req api.FileRequest, body io.Reader) (api.FileResponse, error) {
	if req.PartNumber < 1 || req.PartNumber > 10000 {
		return api.FileResponse{}, failFile(400, "Part number must be from 1 to 10000.")
	}
	if body == nil {
		return api.FileResponse{}, failFile(400, "Missing upload.")
	}
	dir, _, err := f.requestUpload(req)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer dir.Close()
	name := randomFileName()
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return api.FileResponse{}, err
	}
	file := os.NewFile(uintptr(fd), name)
	sum := md5.New()
	n, err := copyContext(ctx, io.MultiWriter(file, sum), body)
	if err == nil {
		err = setUserAttr(file, "angel_md5", hex.EncodeToString(sum.Sum(nil)))
	}
	if err == nil {
		err = f.own(file)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = unix.Renameat(int(dir.Fd()), name, int(dir.Fd()), partName(req.PartNumber))
	}
	if err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), name, 0)
		return api.FileResponse{}, err
	}
	return api.FileResponse{Status: 200, ETag: hex.EncodeToString(sum.Sum(nil)), Size: n}, nil
}

func partName(n int) string { return "part-" + strconv.Itoa(n) }

func (f *volumeFS) listParts(req api.FileRequest) (api.FileResponse, error) {
	dir, _, err := f.requestUpload(req)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer dir.Close()
	resp := api.FileResponse{Status: 200}
	if req.EmptyPage {
		return resp, nil
	}
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return api.FileResponse{}, err
	}
	marker, _ := strconv.Atoi(req.Cursor)
	var numbers []int
	for _, name := range names {
		n, err := strconv.Atoi(strings.TrimPrefix(name, "part-"))
		if err == nil && n > marker && n <= 10000 && name == partName(n) {
			numbers = append(numbers, n)
		}
	}
	slices.Sort(numbers)
	for _, n := range numbers {
		if len(resp.Parts) == pageSize(req) {
			resp.Next = strconv.Itoa(resp.Parts[len(resp.Parts)-1].Number)
			break
		}
		file, err := regularAt(dir, partName(n))
		if err != nil {
			return api.FileResponse{}, err
		}
		etag, err := getUserAttr(file, "angel_md5")
		info, statErr := file.Stat()
		file.Close()
		if err != nil {
			return api.FileResponse{}, err
		}
		if statErr != nil {
			return api.FileResponse{}, statErr
		}
		resp.Parts = append(resp.Parts, api.FilePart{Number: n, ETag: etag, Size: info.Size(), ModifiedUnixMs: info.ModTime().UnixMilli()})
	}
	return resp, nil
}

func (f *volumeFS) listUploads(ctx context.Context, req api.FileRequest) (api.FileResponse, error) {
	resp := api.FileResponse{Status: 200}
	if req.EmptyPage {
		return resp, nil
	}
	root, err := f.multipartRoot()
	if err != nil {
		return api.FileResponse{}, err
	}
	defer root.Close()
	names, err := root.Readdirnames(-1)
	if err != nil {
		return api.FileResponse{}, err
	}
	prefixes := make(map[string]bool)
	for _, id := range names {
		if err := ctx.Err(); err != nil {
			return api.FileResponse{}, err
		}
		dir, key, err := f.uploadDir(id)
		if err != nil {
			continue
		}
		// The directory mtime changes on every part. The key file is immutable.
		st, err := statAt(dir, "key")
		dir.Close()
		if err != nil || !strings.HasPrefix(key, req.Prefix) || key < req.Cursor {
			continue
		}
		if req.Delimiter != "" {
			if i := strings.Index(key[len(req.Prefix):], req.Delimiter); i >= 0 {
				prefix := key[:len(req.Prefix)+i+len(req.Delimiter)]
				if prefix > req.Cursor && !prefixes[prefix] {
					prefixes[prefix] = true
					resp.Entries = append(resp.Entries, api.FileEntry{Name: prefix, Type: "prefix"})
				}
				continue
			}
		}
		if key == req.Cursor && req.UploadMarker == "" {
			continue
		}
		resp.Entries = append(resp.Entries, api.FileEntry{Name: key, Type: id, Modified: time.Unix(st.Mtim.Sec, st.Mtim.Nsec)})
	}
	slices.SortFunc(resp.Entries, func(a, b api.FileEntry) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		if c := a.Modified.Compare(b.Modified); c != 0 {
			return c
		}
		return strings.Compare(a.Type, b.Type)
	})
	if req.Cursor != "" && req.UploadMarker != "" {
		for i, e := range resp.Entries {
			if e.Name != req.Cursor {
				break
			}
			if e.Type == req.UploadMarker {
				resp.Entries = resp.Entries[i+1:]
				break
			}
		}
	}
	if n := pageSize(req); len(resp.Entries) > n {
		resp.Entries = resp.Entries[:n]
		last := resp.Entries[n-1]
		resp.Next = last.Name
		if last.Type != "prefix" {
			resp.UploadID = last.Type
		}
	}
	return resp, nil
}

func (f *volumeFS) abortMultipart(id string) error {
	root, err := f.multipartRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	return removeAt(context.Background(), root, id)
}

// assembleMultipart joins an upload's parts into a staged file for its key. The caller
// publishes it under the volume lock, then removes the upload. With block cloning on, the
// copy_file_range joins are metadata only.
func (f *volumeFS) assembleMultipart(ctx context.Context, req api.FileRequest) (*stagedFile, error) {
	dir, key, err := f.requestUpload(req)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if len(req.Parts) == 0 {
		return nil, failFile(400, "List the parts to complete.")
	}
	var prev int
	for _, part := range req.Parts {
		if part.Number < 1 || part.Number > 10000 {
			return nil, invalidPart("InvalidPart", "Part number out of range.")
		}
		if part.Number <= prev {
			return nil, invalidPart("InvalidPartOrder", "Parts must be in ascending order.")
		}
		prev = part.Number
	}
	if err := f.mkdirParents(key); err != nil {
		return nil, err
	}
	parent, name, err := f.parent(key)
	if err != nil {
		return nil, err
	}
	stage, tmp, err := f.stageUpload(parent)
	if err != nil {
		parent.Close()
		return nil, err
	}
	staged := &stagedFile{dir: parent, ownDir: true, stage: stage, tmp: tmp, name: name}
	fd, err := unix.Openat(int(stage.Fd()), tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		staged.settled = true // nothing was created
		staged.discard()
		return nil, err
	}
	out := os.NewFile(uintptr(fd), tmp)
	ok := false
	defer func() {
		out.Close()
		if !ok {
			staged.discard()
		}
	}()
	partSums := md5.New()
	for i, part := range req.Parts {
		src, err := regularAt(dir, partName(part.Number))
		if err != nil {
			return nil, invalidPart("InvalidPart", "A listed part is missing.")
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			return nil, err
		}
		if i < len(req.Parts)-1 && info.Size() < 5<<20 {
			src.Close()
			return nil, invalidPart("EntityTooSmall", "Each part except the last must be at least 5 MiB.")
		}
		etag, attrErr := getUserAttr(src, "angel_md5")
		if attrErr != nil || etag == "" || !strings.EqualFold(strings.Trim(part.ETag, `"`), etag) {
			src.Close()
			return nil, invalidPart("InvalidPart", "A part ETag does not match.")
		}
		if _, err = copyFileRange(ctx, out, src); err != nil {
			src.Close()
			return nil, err
		}
		src.Close()
		sum, err := hex.DecodeString(etag)
		if err != nil || len(sum) != md5.Size {
			return nil, invalidPart("InvalidPart", "Invalid part checksum.")
		}
		_, _ = partSums.Write(sum)
	}
	etag := hex.EncodeToString(partSums.Sum(nil)) + "-" + strconv.Itoa(len(req.Parts))
	if err := setUserAttr(out, "angel_md5", etag); err != nil {
		return nil, err
	}
	if err := f.own(out); err != nil {
		return nil, err
	}
	if err := out.Chmod(0644); err != nil {
		return nil, err
	}
	if err := out.Sync(); err != nil {
		return nil, err
	}
	staged.etag = etag
	if info, err := out.Stat(); err == nil {
		staged.size = info.Size()
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	ok = true
	return staged, nil
}

func (f *volumeFS) copyPart(ctx context.Context, a *Agent, namespace string, req api.FileRequest) (api.FileResponse, error) {
	var src *os.File
	if req.DestinationVolume != "" {
		var err error
		if src, err = a.openSource(ctx, namespace, req.DestinationVolume, req); err != nil {
			return api.FileResponse{}, err
		}
	} else {
		var err error
		src, err = f.openRange(api.FileRequest{Path: req.Path, Offset: req.Offset, Length: req.Length})
		if err != nil {
			return api.FileResponse{}, err
		}
	}
	defer src.Close()
	var reader io.Reader = src
	if req.Length > 0 {
		reader = io.LimitReader(src, req.Length)
	}
	return f.writePart(ctx, req, reader)
}

// openSource opens a file on another volume of this runner to read from. The source volume's
// lock is held only while opening: the open file keeps its contents even if it is replaced or
// deleted afterward, and a dataset with an open file can't be destroyed.
func (a *Agent) openSource(ctx context.Context, namespace, volume string, req api.FileRequest) (*os.File, error) {
	srcFS, release, err := a.prepareVolume(ctx, api.FileOffer{Volume: volume, Namespace: namespace, Request: api.FileRequest{Path: req.Path}}, lockShared)
	if err != nil {
		return nil, err
	}
	defer release()
	return srcFS.openRange(api.FileRequest{Path: req.Path, Offset: req.Offset, Length: req.Length})
}

// copyFrom copies a file from another volume on this runner. Bytes are staged without either
// volume's lock; only publishing takes this volume's.
func (a *Agent) copyFrom(ctx context.Context, f *volumeFS, offer api.FileOffer) error {
	req := offer.Request
	if !req.Replace {
		if info, err := f.stat(req.Destination); err == nil && info.Status == 200 {
			return os.ErrExist
		}
	}
	if err := f.mkdirParents(req.Destination); err != nil {
		return err
	}
	src, err := a.openSource(ctx, offer.Namespace, req.DestinationVolume, req)
	if err != nil {
		return err
	}
	defer src.Close()
	var reader io.Reader = src
	if req.Length > 0 {
		reader = io.LimitReader(src, req.Length)
	}
	staged, err := f.stage(ctx, req.Destination, reader)
	if err != nil {
		return err
	}
	defer staged.discard()
	unlock, err := a.lockVolume(ctx, offer.Volume)
	if err != nil {
		return err
	}
	defer unlock()
	return staged.publish(req.Replace)
}

func (f *volumeFS) sweepMultipart(ctx context.Context) {
	root, err := f.multipartRoot()
	if err != nil {
		return
	}
	defer root.Close()
	names, err := root.Readdirnames(-1)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, name := range names {
		s, err := statAt(root, name)
		if err != nil {
			continue
		}
		if time.Unix(s.Mtim.Sec, s.Mtim.Nsec).Before(cutoff) {
			_ = removeAt(ctx, root, name)
		}
	}
}
