package agent

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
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

func (f *volumeFS) listKeys(ctx context.Context, req api.FileRequest) (api.FileResponse, error) {
	maxKeys := req.MaxKeys
	if maxKeys <= 0 || maxKeys > 1000 {
		maxKeys = 1000
	}
	var entries []api.FileEntry
	truncated := false
	var walk func(dir *os.File, rel string) error
	walk = func(dir *os.File, rel string) error {
		names, err := dir.Readdirnames(-1)
		if err != nil {
			return err
		}
		sort.Strings(names)
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if strings.HasPrefix(name, "._angelcloud") {
				continue
			}
			key := name
			if rel != "" {
				key = rel + "/" + name
			}
			s, err := statAt(dir, name)
			if err != nil {
				continue
			}
			mode := s.Mode & unix.S_IFMT
			if mode == unix.S_IFDIR {
				common := key + "/"
				if req.Prefix != "" && !strings.HasPrefix(common, req.Prefix) && !strings.HasPrefix(req.Prefix, common) {
					continue
				}
				if req.Delimiter == "/" && (req.Prefix == "" || strings.HasPrefix(common, req.Prefix)) {
					if common > req.Cursor {
						entries = append(entries, api.FileEntry{Name: common, Type: "prefix"})
						if len(entries) >= maxKeys {
							truncated = true
							return errListFull
						}
					}
					continue
				}
				child, err := openDirAt(dir, name)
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
			if mode != unix.S_IFREG {
				continue
			}
			if req.Prefix != "" && !strings.HasPrefix(key, req.Prefix) {
				continue
			}
			if key <= req.Cursor {
				continue
			}
			entries = append(entries, api.FileEntry{Name: key, Type: "file", Size: s.Size, Modified: time.Unix(s.Mtim.Sec, s.Mtim.Nsec)})
			if len(entries) >= maxKeys {
				truncated = true
				return errListFull
			}
		}
		return nil
	}
	if err := walk(f.root, ""); err != nil && !errors.Is(err, errListFull) {
		return api.FileResponse{}, err
	}
	resp := api.FileResponse{Status: 200, Entries: entries, Total: len(entries)}
	if truncated && len(entries) > 0 {
		resp.Next = entries[len(entries)-1].Name
	}
	return resp, nil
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
	b, err := io.ReadAll(os.NewFile(uintptr(fd), "key"))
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

func (f *volumeFS) completeMultipart(ctx context.Context, req api.FileRequest) (api.FileResponse, error) {
	dir, key, err := f.uploadDir(req.UploadID)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer dir.Close()
	if len(req.Parts) == 0 {
		return api.FileResponse{}, failFile(400, "List the parts to complete.")
	}
	if err := f.mkdirParents(key); err != nil {
		return api.FileResponse{}, err
	}
	parent, name, err := f.parent(key)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer parent.Close()
	stage, tmp, err := f.stageUpload(parent)
	if err != nil {
		return api.FileResponse{}, err
	}
	defer stage.Close()
	fd, err := unix.Openat(int(stage.Fd()), tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return api.FileResponse{}, err
	}
	out := os.NewFile(uintptr(fd), tmp)
	defer func() { out.Close(); _ = unix.Unlinkat(int(stage.Fd()), tmp, 0) }()
	partSums := md5.New()
	var prev int
	for i, part := range req.Parts {
		if part.Number <= prev {
			return api.FileResponse{}, failFile(400, "Parts must be in ascending order.")
		}
		prev = part.Number
		src, err := regularAt(dir, partName(part.Number))
		if err != nil {
			return api.FileResponse{}, failFile(400, "A listed part is missing.")
		}
		info, err := src.Stat()
		if err != nil {
			src.Close()
			return api.FileResponse{}, err
		}
		if i < len(req.Parts)-1 && info.Size() < 5<<20 {
			src.Close()
			return api.FileResponse{}, failFile(400, "Each part except the last must be at least 5 MiB.")
		}
		etag, _ := getUserAttr(src, "angel_md5")
		if part.ETag != "" && etag != "" && !strings.EqualFold(strings.Trim(part.ETag, `"`), etag) {
			src.Close()
			return api.FileResponse{}, failFile(400, "A part ETag does not match.")
		}
		if _, err = copyFileRange(ctx, out, src); err != nil {
			src.Close()
			return api.FileResponse{}, err
		}
		src.Close()
		sum, _ := hex.DecodeString(etag)
		if len(sum) == md5.Size {
			_, _ = partSums.Write(sum)
		}
	}
	etag := hex.EncodeToString(partSums.Sum(nil)) + "-" + strconv.Itoa(len(req.Parts))
	if err := setUserAttr(out, "angel_md5", etag); err != nil {
		return api.FileResponse{}, err
	}
	if err := f.own(out); err != nil {
		return api.FileResponse{}, err
	}
	if err := out.Chmod(0644); err != nil {
		return api.FileResponse{}, err
	}
	if err := out.Sync(); err != nil {
		return api.FileResponse{}, err
	}
	if err := out.Close(); err != nil {
		return api.FileResponse{}, err
	}
	if err := unix.Renameat(int(stage.Fd()), tmp, int(parent.Fd()), name); err != nil {
		return api.FileResponse{}, err
	}
	_ = f.abortMultipart(req.UploadID)
	return api.FileResponse{Status: 200, ETag: etag}, nil
}

func (f *volumeFS) copyPart(ctx context.Context, a *Agent, namespace string, req api.FileRequest) (api.FileResponse, error) {
	var src *os.File
	if req.DestinationVolume != "" {
		srcFS, release, err := a.prepareVolume(ctx, api.FileOffer{Volume: req.DestinationVolume, Namespace: namespace, Request: api.FileRequest{Path: req.Path}}, lockShared)
		if err != nil {
			return api.FileResponse{}, err
		}
		defer release()
		src, err = srcFS.openRange(api.FileRequest{Path: req.Path, Offset: req.Offset, Length: req.Length})
		if err != nil {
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

func (f *volumeFS) copyFrom(ctx context.Context, a *Agent, namespace string, req api.FileRequest) error {
	if err := f.mkdirParents(req.Destination); err != nil {
		return err
	}
	srcOffer := api.FileOffer{Volume: req.DestinationVolume, Namespace: namespace, Request: api.FileRequest{Path: req.Path}}
	srcFS, release, err := a.prepareVolume(ctx, srcOffer, lockShared)
	if err != nil {
		return err
	}
	defer release()
	src, err := srcFS.openRange(api.FileRequest{Path: req.Path, Offset: req.Offset, Length: req.Length})
	if err != nil {
		return err
	}
	defer src.Close()
	var reader io.Reader = src
	if req.Length > 0 {
		reader = io.LimitReader(src, req.Length)
	}
	return f.write(ctx, req.Destination, reader, req.Replace, "")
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
