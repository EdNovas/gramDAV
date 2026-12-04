package metrics

import (
	"bufio"
	"io"
	"math"
	"strconv"
	"strings"
)

// The Prometheus text exposition format, version 0.0.4: every family is a
// HELP line, a TYPE line and its samples.

// ContentType is the Content-Type of the text format.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// family is a metric family: one name, one type, any number of series.
type family struct {
	name, typ, help string
	samples         []sample
}

// sample is one series' value. suffix is added to the family's name
// (histograms: _bucket, _sum, _count).
type sample struct {
	suffix string
	labels []string // name, value pairs
	value  float64
}

func gauge(name, help string) *family   { return &family{name: name, typ: "gauge", help: help} }
func counter(name, help string) *family { return &family{name: name, typ: "counter", help: help} }

// add adds a series with labels given as name, value pairs.
func (f *family) add(v float64, labels ...string) *family {
	f.samples = append(f.samples, sample{labels: labels, value: v})
	return f
}

// histogram is a family of cumulative buckets: bounds are the buckets'
// upper bounds in increasing order, counts the observations in each bucket
// (not cumulative), the last one being +Inf.
func histogram(name, help string, bounds []float64, counts []uint64, sum float64) *family {
	f := &family{name: name, typ: "histogram", help: help}
	var total uint64
	for i, c := range counts {
		total += c
		le := math.Inf(1)
		if i < len(bounds) {
			le = bounds[i]
		}
		f.samples = append(f.samples, sample{suffix: "_bucket", labels: []string{"le", formatValue(le)}, value: float64(total)})
	}
	f.samples = append(f.samples,
		sample{suffix: "_sum", value: sum},
		sample{suffix: "_count", value: float64(total)})
	return f
}

// write writes the families in the text format.
func write(out io.Writer, families []*family) error {
	w := bufio.NewWriter(out)
	for _, f := range families {
		w.WriteString("# HELP " + f.name + " " + helpEscaper.Replace(f.help) + "\n")
		w.WriteString("# TYPE " + f.name + " " + f.typ + "\n")
		for _, s := range f.samples {
			w.WriteString(f.name + s.suffix)
			if len(s.labels) > 0 {
				w.WriteByte('{')
				for i := 0; i+1 < len(s.labels); i += 2 {
					if i > 0 {
						w.WriteByte(',')
					}
					w.WriteString(s.labels[i] + `="` + labelEscaper.Replace(s.labels[i+1]) + `"`)
				}
				w.WriteByte('}')
			}
			w.WriteString(" " + formatValue(s.value) + "\n")
		}
	}
	return w.Flush()
}

var (
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
	labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
)

func formatValue(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// boolValue is 1 for true and 0 for false.
func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
