package platform

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// Metrics is a small, dependency-free registry that renders the Prometheus text
// format. It covers what this project needs (counters, gauges, histograms with
// labels), nothing more.
type Metrics struct {
	mu       sync.Mutex
	counters map[string]float64
	gauges   map[string]float64
	hists    map[string]*histogram
	kinds    map[string]string // metric name -> counter|gauge|histogram
	help     map[string]string
}

// DefaultMetrics is shared by the whole process.
var DefaultMetrics = NewMetrics()

func NewMetrics() *Metrics {
	return &Metrics{
		counters: map[string]float64{}, gauges: map[string]float64{},
		hists: map[string]*histogram{}, kinds: map[string]string{}, help: map[string]string{},
	}
}

var defaultBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

type histogram struct {
	counts []uint64 // per bucket, cumulative is computed on output
	sum    float64
	n      uint64
}

// Describe sets the HELP text for a metric.
func (m *Metrics) Describe(name, help string) {
	m.mu.Lock()
	m.help[name] = help
	m.mu.Unlock()
}

// Inc adds 1 to a counter. labels are alternating key, value pairs.
func (m *Metrics) Inc(name string, labels ...string) { m.Add(name, 1, labels...) }

func (m *Metrics) Add(name string, delta float64, labels ...string) {
	m.mu.Lock()
	m.kinds[name] = "counter"
	m.counters[series(name, labels)] += delta
	m.mu.Unlock()
}

// Set records a gauge value.
func (m *Metrics) Set(name string, v float64, labels ...string) {
	m.mu.Lock()
	m.kinds[name] = "gauge"
	m.gauges[series(name, labels)] = v
	m.mu.Unlock()
}

// Observe records one value (usually seconds) in a histogram.
func (m *Metrics) Observe(name string, v float64, labels ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kinds[name] = "histogram"
	key := series(name, labels)
	h := m.hists[key]
	if h == nil {
		h = &histogram{counts: make([]uint64, len(defaultBuckets))}
		m.hists[key] = h
	}
	for i, ub := range defaultBuckets {
		if v <= ub {
			h.counts[i]++
			break
		}
	}
	h.sum += v
	h.n++
}

// series builds the unique key name{k="v",...} with labels sorted by key.
func series(name string, labels []string) string {
	if len(labels) < 2 {
		return name
	}
	pairs := make([][2]string, 0, len(labels)/2)
	for i := 0; i+1 < len(labels); i += 2 {
		pairs = append(pairs, [2]string{labels[i], labels[i+1]})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
	var b strings.Builder
	b.WriteString(name + "{")
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, p[0], escapeLabel(p[1]))
	}
	b.WriteByte('}')
	return b.String()
}

func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return strings.ReplaceAll(v, "\n", `\n`)
}

// Handler serves the registry in the Prometheus text exposition format.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte(m.render()))
	})
}

func (m *Metrics) render() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	byName := map[string][]string{}
	for key := range m.counters {
		byName[baseName(key)] = append(byName[baseName(key)], key)
	}
	for key := range m.gauges {
		byName[baseName(key)] = append(byName[baseName(key)], key)
	}
	for key := range m.hists {
		byName[baseName(key)] = append(byName[baseName(key)], key)
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		if h := m.help[name]; h != "" {
			fmt.Fprintf(&b, "# HELP %s %s\n", name, h)
		}
		fmt.Fprintf(&b, "# TYPE %s %s\n", name, m.kinds[name])
		keys := byName[name]
		sort.Strings(keys)
		for _, key := range keys {
			switch m.kinds[name] {
			case "counter":
				fmt.Fprintf(&b, "%s %s\n", key, num(m.counters[key]))
			case "gauge":
				fmt.Fprintf(&b, "%s %s\n", key, num(m.gauges[key]))
			case "histogram":
				h := m.hists[key]
				labels := strings.TrimPrefix(key, name)
				var cum uint64
				for i, ub := range defaultBuckets {
					cum += h.counts[i]
					fmt.Fprintf(&b, "%s_bucket%s %d\n", name, withLE(labels, num(ub)), cum)
				}
				fmt.Fprintf(&b, "%s_bucket%s %d\n", name, withLE(labels, "+Inf"), h.n)
				fmt.Fprintf(&b, "%s_sum%s %s\n%s_count%s %d\n", name, labels, num(h.sum), name, labels, h.n)
			}
		}
	}
	return b.String()
}

func baseName(key string) string {
	if i := strings.IndexByte(key, '{'); i >= 0 {
		return key[:i]
	}
	return key
}

// withLE adds the le label to an existing label set ("" or {a="b"}).
func withLE(labels, le string) string {
	if labels == "" {
		return fmt.Sprintf(`{le="%s"}`, le)
	}
	return strings.TrimSuffix(labels, "}") + fmt.Sprintf(`,le="%s"}`, le)
}

func num(v float64) string { return fmt.Sprintf("%g", v) }
