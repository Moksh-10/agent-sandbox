//go:build darwin

package sandbox

import "golang.org/x/sys/unix"

func clonefileDarwin(src, dst string) error {
	return unix.Clonefile(src, dst, 0)
}

func reflinkLinux(string, string) error {
	return errNoCheapClone
}
