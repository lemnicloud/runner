package agent

import (
	"bufio"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"angelcloud/backend/api"
)

func runtimeOwnerID(root *os.Root, value string, group bool) (int, error) {
	if value == "" {
		return -1, nil
	}
	if id, err := strconv.ParseUint(value, 10, 31); err == nil {
		return int(id), nil
	}
	filename, kind := "etc/passwd", "user"
	if group {
		filename, kind = "etc/group", "group"
	}
	file, err := root.Open(filename)
	if err != nil {
		return -1, fmt.Errorf("resolve runtime %s %q: %w", kind, value, err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), ":")
		if len(fields) < 3 || fields[0] != value {
			continue
		}
		id, err := strconv.ParseUint(fields[2], 10, 31)
		if err != nil {
			return -1, fmt.Errorf("invalid ID for runtime %s %q", kind, value)
		}
		return int(id), nil
	}
	if err := scanner.Err(); err != nil {
		return -1, fmt.Errorf("read runtime %s accounts: %w", kind, err)
	}
	return -1, fmt.Errorf("runtime %s %q does not exist before setup_commands", kind, value)
}

func installRuntimeFiles(directory string, files []api.RuntimeFile) error {
	return installRuntimeFilesLogged(directory, files, nil)
}

func installRuntimeFilesLogged(directory string, files []api.RuntimeFile, emit func(string)) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	for i, spec := range files {
		if emit != nil {
			emit(fmt.Sprintf("File %d/%d: path=%q bytes=%d", i+1, len(files), spec.Path, len(spec.Contents)))
		}
		user, group, err := api.ParseRuntimeOwner(spec.Owner)
		if err != nil {
			return fmt.Errorf("runtime file %q owner: %w", spec.Path, err)
		}
		uid, gid := -1, -1
		if user != "" {
			uid, err = runtimeOwnerID(root, user, false)
			if err != nil {
				return fmt.Errorf("runtime file %q owner: %w", spec.Path, err)
			}
			gid, err = runtimeOwnerID(root, group, true)
			if err != nil {
				return fmt.Errorf("runtime file %q group: %w", spec.Path, err)
			}
		}
		mode, err := strconv.ParseUint(spec.Mode, 8, 32)
		if err != nil {
			mode = 0644
			if emit != nil {
				emit(fmt.Sprintf("File %d/%d: mode=%q is absent/invalid; using 0644", i+1, len(files), spec.Mode))
			}
		}
		name := strings.TrimPrefix(path.Clean("/"+spec.Path), "/")
		if emit != nil {
			owner := "unchanged"
			if user != "" {
				groupID := "unchanged"
				if gid >= 0 {
					groupID = strconv.Itoa(gid)
				}
				owner = fmt.Sprintf("uid=%d gid=%s", uid, groupID)
			}
			emit(fmt.Sprintf("File %d/%d: install /%s mode=%04o owner=%s", i+1, len(files), name, mode, owner))
		}
		if err = root.MkdirAll(path.Dir(name), 0755); err != nil {
			return fmt.Errorf("runtime file %q parent directories: %w", spec.Path, err)
		}
		file, err := root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(mode))
		if err != nil {
			return fmt.Errorf("runtime file %q: %w", spec.Path, err)
		}
		err = func() error {
			if _, err := file.WriteString(spec.Contents); err != nil {
				return fmt.Errorf("write contents: %w", err)
			}
			if user != "" {
				if err := file.Chown(uid, gid); err != nil {
					return fmt.Errorf("set ownership uid=%d gid=%d: %w", uid, gid, err)
				}
			}
			if err := file.Chmod(os.FileMode(mode)); err != nil {
				return fmt.Errorf("set mode %04o: %w", mode, err)
			}
			return nil
		}()
		closeErr := file.Close()
		if err != nil {
			return fmt.Errorf("runtime file %q: %w", spec.Path, err)
		}
		if closeErr != nil {
			return fmt.Errorf("runtime file %q close: %w", spec.Path, closeErr)
		}
		if emit != nil {
			emit(fmt.Sprintf("File %d/%d: installed %q", i+1, len(files), spec.Path))
		}
	}
	return nil
}
