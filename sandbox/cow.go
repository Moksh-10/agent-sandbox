// Package sandbox holds host-side mechanics that make a disposable machine
// behave like boxd's deep dives: CoW forks, post-fork identity repair, and
// listen snitching. None of this patches a kernel; it teaches the same shapes
// inside this repo's worker/dispatch split.
package sandbox

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// CloneTree makes dst a copy of src. On APFS (darwin) and filesystems that
// support reflink it tries a cheap clone first; otherwise it copies file bytes.
// That is the userspace stand-in for import_cow_range(2): share until either
// side writes (here: share until copy-on-write of the file, or a full copy).
// See https://boxd.sh/blog/fork-for-somebody-elses-process/
func CloneTree(src, dst string) error {
	src, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	dst, err = filepath.Abs(dst)
	if err != nil {
		return err
	}
	if src == dst {
		return fmt.Errorf("sandbox: refuse to clone a tree onto itself")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case info.IsDir():
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			return cloneFile(path, target, info.Mode().Perm())
		}
	})
}

func cloneFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	if tryCloneFile(src, dst) == nil {
		return os.Chmod(dst, mode)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

// tryCloneFile uses an OS cheap-clone when available. Returns an error when
// unsupported so the caller can fall back to a full copy.
func tryCloneFile(src, dst string) error {
	if runtime.GOOS == "darwin" {
		return clonefileDarwin(src, dst)
	}
	if runtime.GOOS == "linux" {
		return reflinkLinux(src, dst)
	}
	return fmt.Errorf("no cheap clone on %s", runtime.GOOS)
}
