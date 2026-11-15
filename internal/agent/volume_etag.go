package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Proofs live in the root-owned internal directory, separate from the object:
// storing an xattr on the object would itself change the ctime being validated.
type etagProof struct {
	Fingerprint string `json:"fingerprint"`
	ETag        string `json:"etag"`
}

func etagFileFingerprint(file *os.File) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &st); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d:%d:%d", st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec), nil
}
func proofName(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}
func proofDir(parent *os.File, create bool) (*os.File, error) {
	if create {
		if err := mkdirAt(parent, storageDirName, 0700); err != nil {
			return nil, err
		}
	}
	storage, err := openDirAt(parent, storageDirName)
	if err != nil {
		return nil, err
	}
	defer storage.Close()
	if create {
		if err = mkdirAt(storage, "etag", 0700); err != nil {
			return nil, err
		}
	}
	return openDirAt(storage, "etag")
}
func saveETagProof(parent *os.File, name, etag string) {
	file, err := regularAt(parent, name)
	if err != nil {
		return
	}
	defer file.Close()
	fingerprint, err := etagFileFingerprint(file)
	if err != nil {
		return
	}
	dir, err := proofDir(parent, true)
	if err != nil {
		return
	}
	defer dir.Close()
	temp := randomFileName()
	fd, err := unix.Openat(int(dir.Fd()), temp, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return
	}
	proof := os.NewFile(uintptr(fd), temp)
	defer func() { proof.Close(); _ = unix.Unlinkat(int(dir.Fd()), temp, 0) }()
	if json.NewEncoder(proof).Encode(etagProof{fingerprint, etag}) != nil || proof.Sync() != nil {
		return
	}
	if unix.Renameat(int(dir.Fd()), temp, int(dir.Fd()), proofName(name)) == nil {
		_ = dir.Sync()
	}
}
func (f *volumeFS) etagForOpen(path string, file *os.File) (string, error) {
	fingerprint, err := etagFileFingerprint(file)
	if err != nil {
		return "", err
	}
	parent, name, err := f.parent(path)
	if err == nil {
		defer parent.Close()
		dir, e := proofDir(parent, false)
		if e == nil {
			defer dir.Close()
			proof, e := regularAt(dir, proofName(name))
			if e == nil {
				defer proof.Close()
				var st unix.Stat_t
				if unix.Fstat(int(proof.Fd()), &st) == nil && st.Uid == uint32(os.Geteuid()) && st.Mode&0077 == 0 && st.Size <= 2048 {
					var value etagProof
					if json.NewDecoder(io.LimitReader(proof, 2048)).Decode(&value) == nil && value.Fingerprint == fingerprint && value.ETag != "" {
						return value.ETag, nil
					}
				}
			}
		}
	}
	return openFileETag(file)
}
func removeETagProof(parent *os.File, name string) {
	dir, err := proofDir(parent, false)
	if err != nil {
		return
	}
	defer dir.Close()
	_ = unix.Unlinkat(int(dir.Fd()), proofName(name), 0)
}
