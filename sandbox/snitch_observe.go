package sandbox

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ObserveListens returns TCP ports currently in LISTEN state that look like
// something a local process opened. This is the host-side observation: we do
// not ask the "guest" (model-run code) what it is listening on; we look from
// outside. On Linux that is /proc/net/tcp; elsewhere we fall back to `lsof`.
func ObserveListens() ([]PortListen, error) {
	if runtime.GOOS == "linux" {
		return observeProcNetTCP()
	}
	return observeLsof()
}

func observeProcNetTCP() ([]PortListen, error) {
	f, err := os.Open("/proc/net/tcp")
	if err != nil {
		return observeLsof()
	}
	defer f.Close()
	var out []PortListen
	sc := bufio.NewScanner(f)
	if sc.Scan() {
		// skip header
	}
	now := time.Now().UTC()
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		// state 0A = LISTEN
		if fields[3] != "0A" {
			continue
		}
		ip, port, err := parseProcAddr(fields[1])
		if err != nil {
			continue
		}
		var addr [4]byte
		copy(addr[:], ip.To4())
		out = append(out, PortListen{
			Port:  port,
			Addr:  FormatIPv4(addr),
			Phase: "after",
			At:    now,
		})
	}
	return out, sc.Err()
}

func parseProcAddr(s string) (net.IP, uint16, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return nil, 0, fmt.Errorf("bad addr")
	}
	ipInt, err := strconv.ParseUint(parts[0], 16, 32)
	if err != nil {
		return nil, 0, err
	}
	portInt, err := strconv.ParseUint(parts[1], 16, 16)
	if err != nil {
		return nil, 0, err
	}
	ip := net.IPv4(byte(ipInt), byte(ipInt>>8), byte(ipInt>>16), byte(ipInt>>24))
	return ip, uint16(portInt), nil
}

func observeLsof() ([]PortListen, error) {
	cmd := exec.Command("lsof", "-nP", "-iTCP", "-sTCP:LISTEN")
	out, err := cmd.Output()
	if err != nil {
		// lsof missing or nothing listening is fine
		return nil, nil
	}
	now := time.Now().UTC()
	var listens []PortListen
	seen := map[string]bool{}
	for i, line := range strings.Split(string(out), "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		// NAME column often looks like *:8080 (LISTEN) or 127.0.0.1:8080
		fields := strings.Fields(line)
		if len(fields) < 9 {
			continue
		}
		name := fields[len(fields)-2]
		if strings.Contains(fields[len(fields)-1], "LISTEN") {
			// ok
		} else if strings.Contains(line, "(LISTEN)") {
			name = fields[len(fields)-1]
			name = strings.TrimSuffix(name, "(LISTEN)")
		}
		host, portStr, ok := splitHostPortLoose(name)
		if !ok {
			continue
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			continue
		}
		key := host + ":" + portStr
		if seen[key] {
			continue
		}
		seen[key] = true
		ip := net.ParseIP(host)
		var addr [4]byte
		if ip4 := ip.To4(); ip4 != nil {
			copy(addr[:], ip4)
		}
		listens = append(listens, PortListen{
			Port:  uint16(port),
			Addr:  FormatIPv4(addr),
			Phase: "after",
			At:    now,
		})
	}
	return listens, nil
}

func splitHostPortLoose(name string) (host, port string, ok bool) {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, "(LISTEN)")
	name = strings.TrimSpace(name)
	if i := strings.LastIndex(name, ":"); i >= 0 {
		return name[:i], name[i+1:], true
	}
	if strings.HasPrefix(name, "*:") {
		return "*", name[2:], true
	}
	return "", "", false
}
