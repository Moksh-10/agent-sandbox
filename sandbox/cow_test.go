package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCloneTreeCopiesContent(t *testing.T) {
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "child")
	if err := os.WriteFile(filepath.Join(src, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "x"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CloneTree(src, dst); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dst, "hello.txt"))
	if err != nil || string(b) != "hi" {
		t.Fatalf("hello: %s %v", b, err)
	}
	// Divergence: writing the child must not change the parent.
	if err := os.WriteFile(filepath.Join(dst, "hello.txt"), []byte("child"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(src, "hello.txt"))
	if string(b) != "hi" {
		t.Fatalf("parent changed: %s", b)
	}
}
