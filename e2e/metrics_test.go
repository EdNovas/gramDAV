package e2e

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gramdav/internal/gramdavtest"
)

// scraped is one scrape of /metrics: every sample's value by its series,
// written as name{label="value",...} with the labels sorted by name.
type scraped struct {
	values map[string]float64
	// types maps each metric family to its TYPE.
	types map[string]string
}

var (
	metricName  = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	sampleLine  = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)$`)
	labelPair   = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)",?`)
	metricTypes = []string{"counter", "gauge", "histogram"}
)

// scrape fetches /metrics and parses it as the Prometheus text format,
// failing the test on anything malformed: a sample without HELP and TYPE
// before it, a repeated series, an unparsable value or label.
func scrape(t *testing.T, s *gramdavtest.Server) scraped {
	t.Helper()
	r := s.Do(t, "GET", "/metrics", nil, nil, "")
	expectStatus(t, r, 200, "GET /metrics")
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("GET /metrics: Content-Type %q, want the Prometheus text format", ct)
	}
	m := scraped{values: map[string]float64{}, types: map[string]string{}}
	help := map[string]bool{}
	for _, line := range strings.Split(r.Body, "\n") {
		switch {
		case line == "":
		case strings.HasPrefix(line, "# HELP "):
			name, text, _ := strings.Cut(strings.TrimPrefix(line, "# HELP "), " ")
			if !metricName.MatchString(name) || text == "" || help[name] {
				t.Fatalf("/metrics: bad or repeated HELP line %q", line)
			}
			help[name] = true
		case strings.HasPrefix(line, "# TYPE "):
			name, typ, _ := strings.Cut(strings.TrimPrefix(line, "# TYPE "), " ")
			if !metricName.MatchString(name) || !slices.Contains(metricTypes, typ) || m.types[name] != "" {
				t.Fatalf("/metrics: bad or repeated TYPE line %q", line)
			}
			if !help[name] {
				t.Fatalf("/metrics: %s has a TYPE but no HELP before it", name)
			}
			m.types[name] = typ
		case strings.HasPrefix(line, "#"):
		default:
			sm := sampleLine.FindStringSubmatch(line)
			if sm == nil {
				t.Fatalf("/metrics: malformed sample line %q", line)
			}
			name, labels, value := sm[1], sm[2], sm[3]
			family := name
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				if base, ok := strings.CutSuffix(name, suffix); ok && m.types[base] == "histogram" {
					family = base
				}
			}
			if m.types[family] == "" {
				t.Fatalf("/metrics: sample %q comes before the TYPE of its family", line)
			}
			var pairs []string
			for labels != "" {
				lm := labelPair.FindStringSubmatch(labels)
				if lm == nil {
					t.Fatalf("/metrics: malformed labels in %q", line)
				}
				v, err := strconv.Unquote(`"` + lm[2] + `"`)
				if err != nil {
					t.Fatalf("/metrics: label value in %q: %v", line, err)
				}
				pairs = append(pairs, lm[1], v)
				labels = labels[len(lm[0]):]
			}
			f, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatalf("/metrics: value of %q: %v", line, err)
			}
			key := series(name, pairs...)
			if _, dup := m.values[key]; dup {
				t.Fatalf("/metrics: series %s appears twice", key)
			}
			m.values[key] = f
		}
	}
	return m
}

// series is the key of a series in scraped.values; labels are name, value
// pairs in any order.
func series(name string, labels ...string) string {
	var pairs []string
	for i := 0; i+1 < len(labels); i += 2 {
		pairs = append(pairs, labels[i]+"="+strconv.Quote(labels[i+1]))
	}
	if len(pairs) == 0 {
		return name
	}
	slices.Sort(pairs)
	return name + "{" + strings.Join(pairs, ",") + "}"
}

// value returns the value of a series, and whether it was there.
func (m scraped) value(name string, labels ...string) (float64, bool) {
	v, ok := m.values[series(name, labels...)]
	return v, ok
}

// expectMetric checks that a series is there with the value want.
func expectMetric(t *testing.T, m scraped, want float64, name string, labels ...string) {
	t.Helper()
	got, ok := m.value(name, labels...)
	if !ok {
		t.Errorf("/metrics has no series %s", series(name, labels...))
		return
	}
	if got != want {
		t.Errorf("/metrics: %s = %v, want %v", series(name, labels...), got, want)
	}
}

func TestMetricsReportTheStateOfEachWorker(t *testing.T) {
	s := gramdavtest.Start(t, gramdavtest.WithWorkers("w1", "w2"), gramdavtest.WithWorkerRefresh(10*time.Millisecond))

	m := scrape(t, s)
	for _, w := range []string{"w1", "w2"} {
		expectMetric(t, m, 1, "gramdav_worker_state", "worker", w, "state", "connected")
		expectMetric(t, m, 0, "gramdav_worker_state", "worker", w, "state", "disconnected")
		expectMetric(t, m, 0, "gramdav_worker_state", "worker", w, "state", "disabled")
	}
	expectMetric(t, m, 2, "gramdav_workers_connected")

	s.Telegram.RevokeSessions(s.Phone("w2"))
	eventually(t, "/metrics reports w2 disabled", func() bool {
		v, ok := scrape(t, s).value("gramdav_worker_state", "worker", "w2", "state", "disabled")
		return ok && v == 1
	})
	m = scrape(t, s)
	expectMetric(t, m, 0, "gramdav_worker_state", "worker", "w2", "state", "connected")
	expectMetric(t, m, 1, "gramdav_worker_state", "worker", "w1", "state", "connected")
	expectMetric(t, m, 1, "gramdav_workers_connected")
}
