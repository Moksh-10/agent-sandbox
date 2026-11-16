package tools

import (
	"fmt"
	"strings"
)

// Truncate keeps the head and tail of long text and drops the middle: the
// start shows what the output is, the end usually holds the error or result.
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	half := max / 2
	head := strings.ToValidUTF8(s[:half], "")
	tail := strings.ToValidUTF8(s[len(s)-half:], "")
	return fmt.Sprintf("%s\n... [%d bytes truncated] ...\n%s", head, len(s)-2*half, tail)
}
