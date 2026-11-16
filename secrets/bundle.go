package secrets

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

// Bundle is the shared dummy map the harness publishes and the worker loads so
// both sides agree on placeholders without ever putting the real secret on the
// worker. Format: NAME=sbds_… one per line.
type Bundle map[string]string

func (b Bundle) WriteFile(path string) error {
	var lines []string
	for k, v := range b {
		if !IsDummy(v) {
			continue
		}
		lines = append(lines, k+"="+v)
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

func LoadBundle(path string) (Bundle, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := Bundle{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !IsDummy(v) {
			continue
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, sc.Err()
}

// MintBundle creates a fresh dummy for each env var name.
func MintBundle(names []string) (Bundle, error) {
	out := Bundle{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		d, err := NewDummy()
		if err != nil {
			return nil, err
		}
		out[name] = d
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("secrets: no names to mint")
	}
	return out, nil
}
