package metrics

import (
	"strings"
	"testing"
)

func TestTextFormatEscapesLabelsAndHelpAndWritesCumulativeHistogramBuckets(t *testing.T) {
	var b strings.Builder
	err := write(&b, []*family{
		gauge("g", "A help text with a \\ and a\nnewline.").add(1.5, "name", `say "hi" \ bye`+"\n").add(0),
		counter("c_total", "Counted.").add(12345678901),
		histogram("h_seconds", "Took.", []float64{0.5, 2}, []uint64{1, 0, 2}, 31.25),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `# HELP g A help text with a \\ and a\nnewline.
# TYPE g gauge
g{name="say \"hi\" \\ bye\n"} 1.5
g 0
# HELP c_total Counted.
# TYPE c_total counter
c_total 12345678901
# HELP h_seconds Took.
# TYPE h_seconds histogram
h_seconds_bucket{le="0.5"} 1
h_seconds_bucket{le="2"} 1
h_seconds_bucket{le="+Inf"} 3
h_seconds_sum 31.25
h_seconds_count 3
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}
