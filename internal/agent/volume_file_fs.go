package agent

import (
	"container/heap"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"angelcloud/backend/api"
	"golang.org/x/sys/unix"
)

type fileFailure struct {
	status  int
	message string
}

func (e *fileFailure) Error() string        { return e.message }
func failFile(status int, msg string) error { return &fileFailure{status, msg} }
func fileResult(err error) api.FileResponse {
	if err == nil {
		return api.FileResponse{Status: 200}
	}
	var f *fileFailure
	if errors.As(err, &f) {
		return api.FileResponse{Status: f.status, Error: f.message}
	}
	status := 500
	msg := "The file operation failed."
	switch {
	case errors.Is(err, context.Canceled):
		status = 499
		msg = "Operation cancelled."
	case errors.Is(err, os.ErrNotExist):
		status = 404
		msg = "File or directory no longer exists."
	case errors.Is(err, os.ErrExist):
		status = 409
		msg = "Destination already exists. Replace it explicitly or skip it."
	case errors.Is(err, unix.ENAMETOOLONG):
		status = 400
		msg = "The filename or path is too long."
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		status = 400
		msg = "Symlinks cannot be followed."
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		status = 507
		msg = "Volume quota or available disk space exhausted."
	case errors.Is(err, os.ErrPermission):
		status = 403
		msg = "Filesystem access denied."
	}
	return api.FileResponse{Status: status, Error: msg}
}

// Every path component is opened relative to an already-open directory descriptor
// with O_NOFOLLOW. Even a concurrent rename/symlink swap cannot escape the volume.
type volumeFS struct {
	root *os.File
	uid  int
}

func openVolumeFS(dir string, uid int) (*volumeFS, error) {
	if !filepath.IsAbs(dir) {
		return nil, failFile(503, "Volume mountpoint is unavailable.")
	}
	fd, e := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	return &volumeFS{os.NewFile(uintptr(fd), dir), uid}, nil
}
func cleanFilePath(p string) (string, error) {
	if p == "" || p == "." {
		return ".", nil
	}
	if len(p) > 4096 || strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) {
		return "", failFile(400, "Use a path relative to the volume.")
	}
	for _, s := range strings.Split(p, "/") {
		if s == ".." {
			return "", failFile(400, "Parent traversal isn't allowed.")
		}
		if reservedVolumeName(s) {
			return "", failFile(400, "This name is reserved for volume storage.")
		}
	}
	return path.Clean(p), nil
}
func (f *volumeFS) directory(p string) (*os.File, error) {
	p, e := cleanFilePath(p)
	if e != nil {
		return nil, e
	}
	fd, e := unix.Openat(int(f.root.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	d := os.NewFile(uintptr(fd), "volume")
	if p == "." {
		return d, nil
	}
	for _, name := range strings.Split(p, "/") {
		fd, e = unix.Openat(int(d.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		d.Close()
		if e != nil {
			return nil, e
		}
		d = os.NewFile(uintptr(fd), name)
	}
	return d, nil
}
func (f *volumeFS) parent(p string) (*os.File, string, error) {
	p, e := cleanFilePath(p)
	if e != nil {
		return nil, "", e
	}
	if p == "." {
		return nil, "", failFile(400, "The volume root cannot be changed.")
	}
	d, e := f.directory(path.Dir(p))
	return d, path.Base(p), e
}
func statAt(d *os.File, name string) (unix.Stat_t, error) {
	var s unix.Stat_t
	e := unix.Fstatat(int(d.Fd()), name, &s, unix.AT_SYMLINK_NOFOLLOW)
	return s, e
}
func regularAt(d *os.File, name string) (*os.File, error) {
	s, e := statAt(d, name)
	if e != nil {
		return nil, e
	}
	if s.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, failFile(400, "Only regular files can be read or edited.")
	}
	fd, e := unix.Openat(int(d.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if e != nil {
		return nil, e
	}
	file := os.NewFile(uintptr(fd), name)
	info, e := file.Stat()
	if e != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, failFile(400, "Only regular files can be read or edited.")
	}
	return file, nil
}
func (f *volumeFS) read(p string) (*os.File, error) {
	d, n, e := f.parent(p)
	if e != nil {
		return nil, e
	}
	defer d.Close()
	return regularAt(d, n)
}
func randomFileName() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic(e)
	}
	return "._angelcloud-" + hex.EncodeToString(b[:])
}
func (f *volumeFS) own(file *os.File) error {
	if f.uid < 0 {
		return nil
	}
	return file.Chown(f.uid, f.uid)
}
func revision(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func textContents(file *os.File) ([]byte, error) {
	info, e := file.Stat()
	if e != nil {
		return nil, e
	}
	if info.Size() > api.FileTextLimit {
		return nil, failFile(413, "Text editing is limited to 2 MiB. Download this file instead.")
	}
	b, e := io.ReadAll(io.LimitReader(file, api.FileTextLimit+1))
	if e != nil {
		return nil, e
	}
	if len(b) > api.FileTextLimit {
		return nil, failFile(413, "Text editing is limited to 2 MiB.")
	}
	if !utf8.Valid(b) || strings.ContainsRune(string(b), 0) {
		return nil, failFile(415, "Cannot edit this file.")
	}
	return b, nil
}

// Keep only one page of candidates while scanning, rather than retaining an
// entire directory in memory. Cursors encode a sort fence, not a filesystem path.
type fileEntryHeap struct {
	entries []api.FileEntry
	less    func(api.FileEntry, api.FileEntry) bool
}

func (h fileEntryHeap) Len() int           { return len(h.entries) }
func (h fileEntryHeap) Less(i, j int) bool { return h.less(h.entries[j], h.entries[i]) }
func (h fileEntryHeap) Swap(i, j int)      { h.entries[i], h.entries[j] = h.entries[j], h.entries[i] }
func (h *fileEntryHeap) Push(v any)        { h.entries = append(h.entries, v.(api.FileEntry)) }
func (h *fileEntryHeap) Pop() any {
	last := h.entries[len(h.entries)-1]
	h.entries = h.entries[:len(h.entries)-1]
	return last
}
func fileEntryLess(req api.FileRequest, a, b api.FileEntry) bool {
	if (a.Type == "directory") != (b.Type == "directory") {
		return a.Type == "directory"
	}
	cmp := strings.Compare(a.Name, b.Name)
	switch req.Sort {
	case "size":
		if a.Size < b.Size {
			cmp = -1
		} else if a.Size > b.Size {
			cmp = 1
		}
	case "modified":
		if a.Modified.Before(b.Modified) {
			cmp = -1
		} else if a.Modified.After(b.Modified) {
			cmp = 1
		}
	}
	if req.Desc {
		return cmp > 0
	}
	return cmp < 0
}
func (f *volumeFS) list(ctx context.Context, req api.FileRequest) (api.FileResponse, error) {
	var cursor *api.FileEntry
	if req.Cursor != "" {
		if len(req.Cursor) > 8192 {
			return api.FileResponse{}, failFile(400, "Invalid directory cursor.")
		}
		raw, e := base64.RawURLEncoding.DecodeString(req.Cursor)
		if e != nil {
			return api.FileResponse{}, failFile(400, "Invalid directory cursor.")
		}
		cursor = &api.FileEntry{}
		if json.Unmarshal(raw, cursor) != nil || cursor.Name == "" || strings.Contains(cursor.Name, "/") {
			return api.FileResponse{}, failFile(400, "Invalid directory cursor.")
		}
	}
	if req.Page > 1 && cursor == nil {
		return api.FileResponse{}, failFile(400, "Use the returned cursor for the next page.")
	}
	d, e := f.directory(req.Path)
	if e != nil {
		return api.FileResponse{}, e
	}
	defer d.Close()
	candidates := &fileEntryHeap{less: func(a, b api.FileEntry) bool { return fileEntryLess(req, a, b) }}
	total, eligible := 0, 0
	for {
		if e := ctx.Err(); e != nil {
			return api.FileResponse{}, e
		}
		batch, e := d.ReadDir(256)
		for _, entry := range batch {
			if reservedVolumeName(entry.Name()) {
				continue
			}
			s, err := statAt(d, entry.Name())
			if err != nil {
				continue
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
			item := api.FileEntry{Name: entry.Name(), Type: kind, Size: s.Size, Modified: time.Unix(s.Mtim.Sec, s.Mtim.Nsec)}
			total++
			if cursor != nil && !fileEntryLess(req, *cursor, item) {
				continue
			}
			eligible++
			if candidates.Len() < 200 {
				heap.Push(candidates, item)
			} else if fileEntryLess(req, item, candidates.entries[0]) {
				candidates.entries[0] = item
				heap.Fix(candidates, 0)
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return api.FileResponse{}, e
		}
	}
	entries := candidates.entries
	sort.Slice(entries, func(i, j int) bool { return fileEntryLess(req, entries[i], entries[j]) })
	response := api.FileResponse{Status: 200, Entries: entries, Total: total}
	if eligible > 200 && len(entries) > 0 {
		b, _ := json.Marshal(entries[len(entries)-1])
		response.Next = base64.RawURLEncoding.EncodeToString(b)
	}
	return response, nil
}
func copyContext(ctx context.Context, w io.Writer, r io.Reader) (int64, error) {
	buf := make([]byte, api.FileChunk)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, e := r.Read(buf)
		if n > 0 {
			written, err := w.Write(buf[:n])
			total += int64(written)
			if err != nil {
				return total, err
			}
			if written != n {
				return total, io.ErrShortWrite
			}
		}
		if e == io.EOF {
			return total, nil
		}
		if e != nil {
			return total, e
		}
	}
}

// publish never clobbers a destination unless explicitly requested. Moving the
// old target aside also permits whole-directory replacement without traversing it.
func publish(ctx context.Context, src *os.File, old string, dst *os.File, name string, replace bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s, e := statAt(dst, name)
	if errors.Is(e, os.ErrNotExist) {
		if replace {
			return unix.Renameat(int(src.Fd()), old, int(dst.Fd()), name)
		}
		source, err := statAt(src, old)
		if err != nil {
			return err
		}
		if source.Mode&unix.S_IFMT != unix.S_IFDIR {
			if err = unix.Linkat(int(src.Fd()), old, int(dst.Fd()), name, 0); err != nil {
				return err
			}
			return unix.Unlinkat(int(src.Fd()), old, 0)
		}
		// Reserve an empty target before publishing a directory. A populated target
		// is never removed as an implicit overwrite.
		if err = unix.Mkdirat(int(dst.Fd()), name, 0700); err != nil {
			return err
		}
		if err = unix.Renameat(int(src.Fd()), old, int(dst.Fd()), name); err != nil {
			_ = unix.Unlinkat(int(dst.Fd()), name, unix.AT_REMOVEDIR)
			return err
		}
		return nil
	}

	if e != nil {
		return e
	}
	if !replace {
		return os.ErrExist
	}
	if s.Mode&unix.S_IFMT != unix.S_IFREG && s.Mode&unix.S_IFMT != unix.S_IFDIR && s.Mode&unix.S_IFMT != unix.S_IFLNK {
		return failFile(400, "Special files cannot be replaced.")
	}
	source, err := statAt(src, old)
	if err != nil {
		return err
	}
	if source.Mode&unix.S_IFMT != unix.S_IFDIR && s.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Renameat(int(src.Fd()), old, int(dst.Fd()), name)
	}
	backup := randomFileName()
	if e = unix.Renameat(int(dst.Fd()), name, int(dst.Fd()), backup); e != nil {
		return e
	}
	if e = unix.Renameat(int(src.Fd()), old, int(dst.Fd()), name); e != nil {
		_ = unix.Renameat(int(dst.Fd()), backup, int(dst.Fd()), name)
		return e
	}
	if err := removeAt(ctx, dst, backup); err != nil {
		return failFile(500, "Destination was published, but cleanup is incomplete. Refresh before any retry.")
	}
	return nil
}
func (f *volumeFS) write(ctx context.Context, p string, r io.Reader, replace bool, expected string) error {
	d, n, e := f.parent(p)
	if e != nil {
		return e
	}
	defer d.Close()
	s, e := statAt(d, n)
	exists := e == nil
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if exists {
		if !replace {
			return os.ErrExist
		}
		if s.Mode&unix.S_IFMT != unix.S_IFREG {
			return failFile(400, "Only regular files can be overwritten.")
		}
	}
	if expected != "" {
		file, e := regularAt(d, n)
		if e != nil {
			return e
		}
		b, e := textContents(file)
		file.Close()
		if e != nil {
			return e
		}
		if revision(b) != expected {
			return failFile(409, "The file changed since it was opened. Reload it before saving.")
		}
	}
	staged, e := f.stageIn(ctx, d, n, r)
	if e != nil {
		return e
	}
	defer staged.discard()
	if expected != "" {
		current, e := regularAt(d, n)
		if e != nil {
			return failFile(409, "The file changed. Reload before saving.")
		}
		b, e := textContents(current)
		current.Close()
		if e != nil || revision(b) != expected {
			return failFile(409, "The file changed. Reload before saving.")
		}
	}
	return staged.publish(replace)
}

// stagedFile is a complete, synced file in the destination directory's staging area, not yet
// visible at its name. Writing it needs no volume lock: staging names are random and internal.
// publish makes it visible, under the volume's exclusive lock; discard removes what's left.
type stagedFile struct {
	dir     *os.File // the destination's directory
	ownDir  bool     // discard closes dir
	stage   *os.File
	tmp     string
	name    string
	etag    string
	size    int64
	settled bool
}

// stage writes r to a staging file for p, creating nothing at p itself.
func (f *volumeFS) stage(ctx context.Context, p string, r io.Reader) (*stagedFile, error) {
	d, n, e := f.parent(p)
	if e != nil {
		return nil, e
	}
	staged, e := f.stageIn(ctx, d, n, r)
	if e != nil {
		d.Close()
		return nil, e
	}
	staged.ownDir = true
	return staged, nil
}

func (f *volumeFS) stageIn(ctx context.Context, d *os.File, n string, r io.Reader) (*stagedFile, error) {
	// Keep the current file's permissions when replacing it.
	mode := os.FileMode(0644)
	if s, e := statAt(d, n); e == nil && s.Mode&unix.S_IFMT == unix.S_IFREG {
		mode = os.FileMode(s.Mode & 0777)
	}
	stage, tmp, e := f.stageUpload(d)
	if e != nil {
		return nil, e
	}
	staged := &stagedFile{dir: d, stage: stage, tmp: tmp, name: n}
	fd, e := unix.Openat(int(stage.Fd()), tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if e != nil {
		stage.Close()
		return nil, e
	}
	file := os.NewFile(uintptr(fd), tmp)
	fail := func(e error) (*stagedFile, error) {
		file.Close()
		_ = unix.Unlinkat(int(stage.Fd()), tmp, 0)
		stage.Close()
		return nil, e
	}
	sum := md5.New()
	if e = f.own(file); e != nil {
		return fail(e)
	}
	n64, e := copyContext(ctx, io.MultiWriter(file, sum), r)
	if e != nil {
		return fail(e)
	}
	staged.etag, staged.size = hex.EncodeToString(sum.Sum(nil)), n64
	if e = setUserAttr(file, "angel_md5", staged.etag); e != nil {
		return fail(e)
	}
	if e = file.Chmod(mode); e != nil {
		return fail(e)
	}
	if e = file.Sync(); e != nil {
		return fail(e)
	}
	if e = file.Close(); e != nil {
		_ = unix.Unlinkat(int(stage.Fd()), tmp, 0)
		stage.Close()
		return nil, e
	}
	return staged, nil
}

// publish puts the staged file at its name. Without replace, an existing name fails.
func (s *stagedFile) publish(replace bool) error {
	if st, e := statAt(s.dir, s.name); e == nil {
		if !replace {
			return os.ErrExist
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return failFile(400, "Only regular files can be overwritten.")
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	// Hard-link publication is atomic and no-clobber for new files.
	if !replace {
		if e := unix.Linkat(int(s.stage.Fd()), s.tmp, int(s.dir.Fd()), s.name, 0); e != nil {
			return e
		}
		_ = unix.Unlinkat(int(s.stage.Fd()), s.tmp, 0)
		s.settled = true
		saveETagProof(s.dir, s.name, s.etag)
		return nil
	}
	if e := unix.Renameat(int(s.stage.Fd()), s.tmp, int(s.dir.Fd()), s.name); e != nil {
		return e
	}
	s.settled = true
	saveETagProof(s.dir, s.name, s.etag)
	return nil
}

// discard removes the staging file if publish didn't move it, and closes the directories.
// It is safe after a publish and safe to call twice.
func (s *stagedFile) discard() {
	if s.stage == nil {
		return
	}
	if !s.settled {
		_ = unix.Unlinkat(int(s.stage.Fd()), s.tmp, 0)
	}
	s.stage.Close()
	s.stage = nil
	if s.ownDir {
		s.dir.Close()
	}
}

func (f *volumeFS) stageUpload(dest *os.File) (*os.File, string, error) {
	if e := mkdirAt(dest, "._angelcloud-storage", 0700); e != nil && !errors.Is(e, os.ErrExist) {
		return nil, "", e
	}
	storage, e := openDirAt(dest, "._angelcloud-storage")
	if e != nil {
		return nil, "", e
	}
	defer storage.Close()
	if e = f.own(storage); e != nil {
		return nil, "", e
	}
	if e = mkdirAt(storage, "upload", 0700); e != nil && !errors.Is(e, os.ErrExist) {
		return nil, "", e
	}
	up, e := openDirAt(storage, "upload")
	if e != nil {
		return nil, "", e
	}
	if e = f.own(up); e != nil {
		up.Close()
		return nil, "", e
	}
	return up, randomFileName(), nil
}
func removeAt(ctx context.Context, d *os.File, n string) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	s, e := statAt(d, n)
	if e != nil {
		return e
	}
	if s.Mode&unix.S_IFMT == unix.S_IFDIR {
		fd, e := unix.Openat(int(d.Fd()), n, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if e != nil {
			return e
		}
		dir := os.NewFile(uintptr(fd), n)
		defer dir.Close()
		for {
			names, e := dir.Readdirnames(128)
			for _, name := range names {
				if err := removeAt(ctx, dir, name); err != nil {
					return err
				}
			}
			if e == io.EOF {
				break
			}
			if e != nil {
				return e
			}
		}
		return unix.Unlinkat(int(d.Fd()), n, unix.AT_REMOVEDIR)
	}
	if s.Mode&unix.S_IFMT != unix.S_IFREG && s.Mode&unix.S_IFMT != unix.S_IFLNK {
		return failFile(400, "Special files cannot be deleted.")
	}
	if err := unix.Unlinkat(int(d.Fd()), n, 0); err != nil {
		return err
	}
	removeETagProof(d, n)
	return nil
}
func (f *volumeFS) copyAt(ctx context.Context, src *os.File, n string, dst *os.File, target string) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	s, e := statAt(src, n)
	if e != nil {
		return e
	}
	if s.Mode&unix.S_IFMT == unix.S_IFDIR {
		if e = unix.Mkdirat(int(dst.Fd()), target, 0700); e != nil {
			return e
		}
		sfd, e := unix.Openat(int(src.Fd()), n, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if e != nil {
			return e
		}
		source := os.NewFile(uintptr(sfd), n)
		defer source.Close()
		dfd, e := unix.Openat(int(dst.Fd()), target, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if e != nil {
			return e
		}
		dest := os.NewFile(uintptr(dfd), target)
		defer dest.Close()
		if e = f.own(dest); e != nil {
			return e
		}
		for {
			names, e := source.Readdirnames(128)
			for _, name := range names {
				if reservedVolumeName(name) {
					continue
				}
				if err := f.copyAt(ctx, source, name, dest, name); err != nil {
					return err
				}
			}
			if e == io.EOF {
				break
			}
			if e != nil {
				return e
			}
		}
		return dest.Chmod(os.FileMode(s.Mode & 0777))
	}
	source, e := regularAt(src, n)
	if e != nil {
		return e
	}
	defer source.Close()
	fd, e := unix.Openat(int(dst.Fd()), target, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if e != nil {
		return e
	}
	dest := os.NewFile(uintptr(fd), target)
	defer dest.Close()
	if e = f.own(dest); e != nil {
		return e
	}
	if _, e = copyContext(ctx, dest, source); e != nil {
		return e
	}
	if e = dest.Sync(); e != nil {
		return e
	}
	return dest.Chmod(os.FileMode(s.Mode & 0777))
}
func (f *volumeFS) mutate(ctx context.Context, req api.FileRequest) error {
	switch req.Op {
	case "upload", "create":
		return failFile(400, "Invalid operation dispatch.")
	case "write":
		if len(req.Content) > api.FileTextLimit {
			return failFile(413, "Use UTF-8 text up to 2 MiB.")
		}
		if !utf8.ValidString(req.Content) || strings.ContainsRune(req.Content, 0) {
			return failFile(415, "Use UTF-8 text without NUL bytes.")
		}
		if req.Revision == "" {
			return failFile(400, "A text revision is required.")
		}
		return f.write(ctx, req.Path, strings.NewReader(req.Content), true, req.Revision)
	}
	d, n, e := f.parent(req.Path)
	if e != nil {
		return e
	}
	defer d.Close()
	switch req.Op {
	case "delete":
		return removeAt(ctx, d, n)
	case "mkdir":
		if e = unix.Mkdirat(int(d.Fd()), n, 0755); e != nil {
			return e
		}
		fd, e := unix.Openat(int(d.Fd()), n, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if e != nil {
			return e
		}
		dir := os.NewFile(uintptr(fd), n)
		defer dir.Close()
		return f.own(dir)
	case "rename", "move", "copy":
		src, e := cleanFilePath(req.Path)
		if e != nil {
			return e
		}
		dest, e := cleanFilePath(req.Destination)
		if e != nil {
			return e
		}
		if src == dest || strings.HasPrefix(dest, src+"/") {
			return failFile(400, "Choose a destination outside the source directory.")
		}
		to, target, e := f.parent(dest)
		if e != nil {
			return e
		}
		defer to.Close()
		s, e := statAt(d, n)
		if e != nil {
			return e
		}
		if s.Mode&unix.S_IFMT != unix.S_IFDIR && s.Mode&unix.S_IFMT != unix.S_IFREG && s.Mode&unix.S_IFMT != unix.S_IFLNK {
			return failFile(400, "Special files cannot be moved or copied.")
		}
		if _, e = statAt(to, target); e == nil && !req.Replace {
			return os.ErrExist
		} else if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if req.Op != "copy" {
			return publish(ctx, d, n, to, target, req.Replace)
		}
		tmp := randomFileName()
		defer func() { _ = removeAt(context.Background(), to, tmp) }()
		if e = f.copyAt(ctx, d, n, to, tmp); e != nil {
			return e
		}
		return publish(ctx, to, tmp, to, target, req.Replace)
	}
	return fmt.Errorf("unsupported operation")
}

func reservedVolumeName(name string) bool {
	return name == ".zfs" || strings.HasPrefix(name, "._angelcloud")
}
