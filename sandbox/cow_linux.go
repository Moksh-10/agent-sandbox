//go:build linux

package sandbox

import (
	"os"
	"syscall"
)

// FICLONE is the ioctl that asks the filesystem for a reflink copy.
const ficlone = 0x40049409

func clonefileDarwin(string, string) error { return errNoCheapClone }

func reflinkLinux(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ficlone, in.Fd())
	if errno != 0 {
		_ = os.Remove(dst)
		return errno
	}
	return nil
}
