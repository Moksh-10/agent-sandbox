package main

import (
	"fmt"
	"os"
)

// Deprecated: monolith split into session-service, dispatch, harness.
func main() {
	fmt.Fprintln(os.Stderr, "use four processes:")
	fmt.Fprintln(os.Stderr, "  go run ./cmd/session-service")
	fmt.Fprintln(os.Stderr, "  go run ./cmd/dispatch")
	fmt.Fprintln(os.Stderr, "  go run ./cmd/harness")
	fmt.Fprintln(os.Stderr, "  go run ./cmd/sandbox-worker")
	os.Exit(1)
}
