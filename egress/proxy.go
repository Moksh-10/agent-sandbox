package egress

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Moksh-10/agent-sandbox/secrets"
)

// Proxy is a learning HTTP forward proxy. Plain HTTP requests can be
// substituted; HTTPS CONNECT is spliced (or denied) — full TLS MITM with a
// guest CA is what boxd does in production and is left as a documented gap.
type Proxy struct {
	Policy *Policy
	Log    *slog.Logger
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	if !strings.Contains(host, ":") {
		host += ":443"
	}
	name, _, _ := net.SplitHostPort(host)
	v, _ := p.Policy.Decide(name)
	switch v {
	case Deny:
		http.Error(w, "egress: host denied", http.StatusForbidden)
		return
	case Substitute:
		http.Error(w, "egress: HTTPS substitute needs TLS termination (learning proxy splices only); use HTTP or a gateway tool", http.StatusNotImplemented)
		return
	}
	dest, err := net.DialTimeout("tcp", host, 15*time.Second)
	if err != nil {
		http.Error(w, "egress: dial: "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		dest.Close()
		http.Error(w, "hijack not supported", http.StatusInternalServerError)
		return
	}
	client, _, err := hj.Hijack()
	if err != nil {
		dest.Close()
		return
	}
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go tunnel(dest, client)
	tunnel(client, dest)
}

func tunnel(dst, src net.Conn) {
	defer dst.Close()
	defer src.Close()
	_, _ = io.Copy(dst, src)
}

func (p *Proxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Host == "" {
		http.Error(w, "egress: absolute URL required (use as HTTP proxy)", http.StatusBadRequest)
		return
	}
	host := r.URL.Hostname()
	v, sub := p.Policy.Decide(host)
	if v == Deny {
		http.Error(w, "egress: host denied", http.StatusForbidden)
		return
	}

	if _, err := ResolvePublicIPv4(host); err != nil && !isLocalName(host) {
		http.Error(w, "egress: "+err.Error(), http.StatusBadGateway)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = r.Body.Close()

	if v == Substitute && sub != nil && !sub.Empty() {
		body = sub.ReplaceLiterals(body)
		for _, key := range []string{"Authorization", "X-Api-Key", "Api-Key"} {
			if vals := r.Header.Values(key); len(vals) > 0 {
				r.Header.Del(key)
				for _, val := range vals {
					r.Header.Add(key, string(sub.ReplaceLiterals([]byte(val))))
				}
			}
		}
		// Basic auth: value may be base64(user:dummy).
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "basic ") {
			rewritten := sub.RewriteHTTP([]byte("GET / HTTP/1.1\r\nHost: x\r\nAuthorization: " + auth + "\r\n\r\n"))
			if i := bytes.Index(rewritten, []byte("Authorization: ")); i >= 0 {
				line := rewritten[i:]
				if end := bytes.Index(line, []byte("\r\n")); end > 0 {
					r.Header.Set("Authorization", string(bytes.TrimSpace(line[len("Authorization:"):end])))
				}
			}
		}
	}

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	outReq.Header = r.Header.Clone()
	removeHopHeaders(outReq.Header)
	if len(body) > 0 {
		outReq.ContentLength = int64(len(body))
	}

	resp, err := http.DefaultTransport.RoundTrip(outReq)
	if err != nil {
		http.Error(w, "egress: upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func isLocalName(host string) bool {
	host = strings.ToLower(host)
	return host == "localhost" || host == "127.0.0.1" || strings.HasSuffix(host, ".local")
}

func removeHopHeaders(h http.Header) {
	for _, k := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

// ListenAndServe runs the proxy until the listener closes.
func (p *Proxy) ListenAndServe(addr string) error {
	if p.Log == nil {
		p.Log = slog.Default()
	}
	p.Log.Info("egress proxy listening", "addr", addr)
	return http.ListenAndServe(addr, p)
}

// BindingsFromEnv builds dummy↔real pairs for named env vars. Each real value
// gets a fresh dummy; the caller must inject those dummies into the sandbox.
func BindingsFromEnv(hostToEnv map[string]string, getenv func(string) string) (bindings []secrets.Binding, dummies map[string]string, err error) {
	dummies = make(map[string]string)
	for host, envName := range hostToEnv {
		real := getenv(envName)
		if real == "" {
			continue
		}
		d, err := secrets.NewDummy()
		if err != nil {
			return nil, nil, err
		}
		bindings = append(bindings, secrets.Binding{Dummy: d, Real: real, Host: host})
		dummies[envName] = d
	}
	return bindings, dummies, nil
}
