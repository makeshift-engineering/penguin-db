// Package latency records operation latencies in HdrHistograms and reports
// percentiles. Each worker goroutine records into its own Worker, and the
// Recorder merges them, so recording takes no locks.
package latency

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/HdrHistogram/hdrhistogram-go"
)

// Histogram bounds: 1 ns to 100 s at 3 significant digits.
const (
	lowestNanos  = 1
	highestNanos = int64(100 * time.Second)
	sigFigs      = 3
)

// Recorder collects latencies from many workers.
type Recorder struct {
	mu      sync.Mutex
	workers []*Worker
}

// Worker is a single-goroutine latency sink.
type Worker struct {
	h        *hdrhistogram.Histogram
	overflow int64
}

// NewWorker returns a Worker owned by the calling goroutine.
func (r *Recorder) NewWorker() *Worker {
	w := &Worker{h: hdrhistogram.New(lowestNanos, highestNanos, sigFigs)}
	r.mu.Lock()
	r.workers = append(r.workers, w)
	r.mu.Unlock()
	return w
}

// Record adds one latency sample. Samples above the histogram range are
// clamped to the maximum and counted as overflow.
func (w *Worker) Record(d time.Duration) {
	v := d.Nanoseconds()
	if v < lowestNanos {
		v = lowestNanos
	}
	if v > highestNanos {
		v = highestNanos
		w.overflow++
	}
	_ = w.h.RecordValue(v)
}

// Merged returns one histogram holding every worker's samples. Call it after
// all workers have stopped.
func (r *Recorder) Merged() (merged *hdrhistogram.Histogram, overflow int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	merged = hdrhistogram.New(lowestNanos, highestNanos, sigFigs)
	for _, w := range r.workers {
		merged.Merge(w.h)
		overflow += w.overflow
	}
	return merged, overflow
}

// Report is a percentile summary.
type Report struct {
	Count                    int64
	Mean                     time.Duration
	P50, P95, P99, P999, Max time.Duration
	Overflow                 int64
}

// Summarize computes the Report for all recorded samples.
func (r *Recorder) Summarize() Report {
	h, overflow := r.Merged()
	return FromHistogram(h, overflow)
}

// FromHistogram builds a Report from a histogram.
func FromHistogram(h *hdrhistogram.Histogram, overflow int64) Report {
	q := func(p float64) time.Duration { return time.Duration(h.ValueAtQuantile(p)) }
	return Report{
		Count:    h.TotalCount(),
		Mean:     time.Duration(h.Mean()),
		P50:      q(50),
		P95:      q(95),
		P99:      q(99),
		P999:     q(99.9),
		Max:      time.Duration(h.Max()),
		Overflow: overflow,
	}
}

// String formats the report on one line.
func (r Report) String() string {
	s := fmt.Sprintf("count=%d mean=%v p50=%v p95=%v p99=%v p99.9=%v max=%v",
		r.Count, r.Mean, r.P50, r.P95, r.P99, r.P999, r.Max)
	if r.Overflow > 0 {
		s += fmt.Sprintf(" overflow=%d", r.Overflow)
	}
	return s
}

// WriteCDF writes the merged distribution as CSV rows of
// latency_ns,cumulative_fraction, one row per recorded bucket, for plotting.
func (r *Recorder) WriteCDF(w io.Writer) error {
	h, _ := r.Merged()
	return WriteHistogramCDF(w, h)
}

// WriteHistogramCDF writes h as CSV rows of latency_ns,cumulative_fraction.
func WriteHistogramCDF(w io.Writer, h *hdrhistogram.Histogram) error {
	if _, err := fmt.Fprintln(w, "latency_ns,cumulative_fraction"); err != nil {
		return err
	}
	total := h.TotalCount()
	if total == 0 {
		return nil
	}
	var seen int64
	for _, b := range h.Distribution() {
		if b.Count == 0 {
			continue
		}
		seen += b.Count
		if _, err := fmt.Fprintf(w, "%d,%.6f\n", b.To, float64(seen)/float64(total)); err != nil {
			return err
		}
	}
	return nil
}
