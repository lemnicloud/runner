package agent

import (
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
	"sort"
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
	return openFileETag(file)
}

// openFileETag is the ETag of an open file, so it matches the bytes read from that file.
func openFileETag(file *os.File) (string, error) {
	if v, err := getUserAttr(file, "angel_md5"); err == nil && v != "" {
		return v, nil
	}
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	return etagFromStat(info.Size(), info.ModTime()), nil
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
// Keys sort as whole strings, so a directory sorts as its name plus "/": "a-b" comes before
// "a/x" because '-' is below '/'. Each directory is sorted that way before it is walked.
// A directory whose keys all sort at or before the cursor is skipped unread, and the walk
// starts at the deepest directory the prefix names, so a page costs about its own size plus
// the directories on the path to the cursor, not the whole volume.
func (f *volumeFS) listKeys(ctx context.Context, req api.FileRequest) (api.FileResponse, error) {
	maxKeys := req.MaxKeys
	if maxKeys <= 0 || maxKeys > 1000 {
		maxKeys = 1000
	}
	var entries []api.FileEntry
	truncated := false
	full := func() bool {
		if len(entries) >= maxKeys {
			truncated = true
			return true
		}
		return false
	}
	var walk func(dir *os.File, rel string) error
	walk = func(dir *os.File, rel string) error {
		names, err := sortedEntries(dir)
		if err != nil {
			return err
		}
		for _, e := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := e.name
			if rel != "" {
				key = rel + "/" + e.name
			}
			if e.dir {
				common := key + "/"
				if req.Prefix != "" && !strings.HasPrefix(common, req.Prefix) && !strings.HasPrefix(req.Prefix, common) {
					continue
				}
				if req.Delimiter == "/" && (req.Prefix == "" || strings.HasPrefix(common, req.Prefix)) {
					if common > req.Cursor {
						entries = append(entries, api.FileEntry{Name: common, Type: "prefix"})
						if full() {
							return errListFull
						}
					}
					continue
				}
				// Every key below sorts after common. If the cursor is past common and not
				// inside it, it is past all of them.
				if req.Cursor >= common && !strings.HasPrefix(req.Cursor, common) {
					continue
				}
				child, err := openDirAt(dir, e.name)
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
			if key <= req.Cursor || (req.Prefix != "" && !strings.HasPrefix(key, req.Prefix)) {
				continue
			}
			s, err := statAt(dir, e.name)
			if err != nil || s.Mode&unix.S_IFMT != unix.S_IFREG {
				continue
			}
			entries = append(entries, api.FileEntry{Name: key, Type: "file", Size: s.Size, Modified: time.Unix(s.Mtim.Sec, s.Mtim.Nsec)})
			if full() {
				return errListFull
			}
		}
		return nil
	}
	start, rel, err := f.prefixDir(req.Prefix)
	if err != nil {
		return api.FileResponse{}, err
	}
	if start != nil {
		err = walk(start, rel)
		start.Close()
		if err != nil && !errors.Is(err, errListFull) {
			return api.FileResponse{}, err
		}
	}
	resp := api.FileResponse{Status: 200, Entries: entries, Total: len(entries)}
	if truncated && len(entries) > 0 {
		resp.Next = entries[len(entries)-1].Name
	}
	return resp, nil
}

type listEntry struct {
	name string
	dir  bool
}

// sortedEntries reads a directory's regular files and subdirectories in S3 key order, leaving
// out internal names. Types come from the directory entries; only an entry whose type the
// filesystem didn't record is stat'ed.
func sortedEntries(dir *os.File) ([]listEntry, error) {
	all, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]listEntry, 0, len(all))
	for _, e := range all {
		name := e.Name()
		if reservedVolumeName(name) {
			continue
		}
		t := e.Type()
		if t == fs.ModeIrregular {
			s, err := statAt(dir, name)
			if err != nil {
				continue
			}
			switch s.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				t = fs.ModeDir
			case unix.S_IFREG:
				t = 0
			default:
				continue
			}
		}
		switch {
		case t.IsDir():
			out = append(out, listEntry{name: name, dir: true})
		case t.IsRegular():
			out = append(out, listEntry{name: name})
		}
	}
	sortKey := func(e listEntry) string {
		if e.dir {
			return e.name + "/"
		}
		return e.name
	}
	slices.SortFunc(out, func(a, b listEntry) int { return strings.Compare(sortKey(a), sortKey(b)) })
	return out, nil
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

func (f *volumeFS) writePart(ctx context.Context, req api.FileRequest, body io.Reader) (api.FileResponse, error) {
	if req.PartNumber < 1 || req.PartNumber > 10000 {
		return api.FileResponse{}, failFile(400, "Part number must be from 1 to 10000.")
	}
	if body == nil {
		return api.FileResponse{}, failFile(400, "Missing upload.")
	}
	dir, _, err := f.uploadDir(req.UploadID)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer dir.Close()
	name := partName(req.PartNumber)
	_ = unix.Unlinkat(int(dir.Fd()), name, 0)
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
	file.Close()
	if err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), name, 0)
		return api.FileResponse{}, err
	}
	return api.FileResponse{Status: 200, ETag: hex.EncodeToString(sum.Sum(nil)), Size: n}, nil
}

func partName(n int) string { return "part-" + strconv.Itoa(n) }

func (f *volumeFS) listParts(id string) (api.FileResponse, error) {
	dir, _, err := f.uploadDir(id)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return api.FileResponse{}, err
	}
	var parts []api.FilePart
	for _, name := range names {
		n, err := strconv.Atoi(strings.TrimPrefix(name, "part-"))
		if err != nil || !strings.HasPrefix(name, "part-") {
			continue
		}
		file, err := regularAt(dir, name)
		etag := ""
		var size int64
		if err == nil {
			etag, _ = getUserAttr(file, "angel_md5")
			if info, e := file.Stat(); e == nil {
				size = info.Size()
			}
			file.Close()
		}
		parts = append(parts, api.FilePart{Number: n, ETag: etag})
		_ = size
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Number < parts[j].Number })
	return api.FileResponse{Status: 200, Parts: parts}, nil
}

func (f *volumeFS) listUploads() (api.FileResponse, error) {
	root, err := f.multipartRoot()
	if err != nil {
		return api.FileResponse{}, err
	}
	defer root.Close()
	names, err := root.Readdirnames(-1)
	if err != nil {
		return api.FileResponse{}, err
	}
	var entries []api.FileEntry
	for _, name := range names {
		dir, key, err := f.uploadDir(name)
		if err != nil {
			continue
		}
		info, _ := dir.Stat()
		dir.Close()
		entries = append(entries, api.FileEntry{Name: key, Type: name, Modified: info.ModTime()})
	}
	return api.FileResponse{Status: 200, Entries: entries}, nil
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
	dir, key, err := f.uploadDir(req.UploadID)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if len(req.Parts) == 0 {
		return nil, failFile(400, "List the parts to complete.")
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
	var prev int
	for i, part := range req.Parts {
		if part.Number <= prev {
			return nil, failFile(400, "Parts must be in ascending order.")
		}
		prev = part.Number
		src, err := regularAt(dir, partName(part.Number))
		if err != nil {
			return nil, failFile(400, "A listed part is missing.")
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			return nil, err
		}
		if i < len(req.Parts)-1 && info.Size() < 5<<20 {
			src.Close()
			return nil, failFile(400, "Each part except the last must be at least 5 MiB.")
		}
		etag, _ := getUserAttr(src, "angel_md5")
		if part.ETag != "" && etag != "" && !strings.EqualFold(strings.Trim(part.ETag, `"`), etag) {
			src.Close()
			return nil, failFile(400, "A part ETag does not match.")
		}
		if _, err = copyFileRange(ctx, out, src); err != nil {
			src.Close()
			return nil, err
		}
		src.Close()
		sum, _ := hex.DecodeString(etag)
		if len(sum) == md5.Size {
			_, _ = partSums.Write(sum)
		}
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
