//go:build !darwin && !linux

package sandbox

func clonefileDarwin(string, string) error { return errNoCheapClone }
func reflinkLinux(string, string) error    { return errNoCheapClone }
