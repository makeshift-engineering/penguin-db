package latency

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecorder_PercentilesAcrossWorkers(t *testing.T) {
	var r Recorder
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		worker := r.NewWorker()
		go func() {
			defer wg.Done()
			for i := 1; i <= 250; i++ {
				worker.Record(time.Duration(w*250+i) * time.Microsecond)
			}
		}()
	}
	wg.Wait()

	rep := r.Summarize()
	if rep.Count != 1000 {
		t.Fatalf("count = %d", rep.Count)
	}
	within := func(name string, got, want time.Duration) {
		t.Helper()
		if diff := got - want; diff < -want/100 || diff > want/100 {
			t.Errorf("%s = %v, want %v +- 1%%", name, got, want)
		}
	}
	within("p50", rep.P50, 500*time.Microsecond)
	within("p99", rep.P99, 990*time.Microsecond)
	within("max", rep.Max, 1000*time.Microsecond)
	if !strings.Contains(rep.String(), "p99.9=") {
		t.Errorf("String() = %q", rep.String())
	}
}

func TestRecorder_ClampsOverflow(t *testing.T) {
	var r Recorder
	w := r.NewWorker()
	w.Record(time.Hour)
	w.Record(0)
	rep := r.Summarize()
	if rep.Overflow != 1 || rep.Count != 2 {
		t.Errorf("report = %+v", rep)
	}
}

func TestRecorder_WriteCDF(t *testing.T) {
	var r Recorder
	w := r.NewWorker()
	for i := 1; i <= 100; i++ {
		w.Record(time.Duration(i) * time.Millisecond)
	}
	var buf bytes.Buffer
	if err := r.WriteCDF(&buf); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if lines[0] != "latency_ns,cumulative_fraction" || !strings.HasSuffix(lines[len(lines)-1], ",1.000000") {
		t.Errorf("unexpected CDF output: first %q last %q", lines[0], lines[len(lines)-1])
	}
}

// TestClock_ResolvesMicroseconds checks that Now can see sub-millisecond
// intervals, which the Windows Go monotonic clock cannot.
func TestClock_ResolvesMicroseconds(t *testing.T) {
	if res := ClockResolution(); res > time.Microsecond {
		t.Fatalf("clock resolution %v is coarser than 1us", res)
	}
	nonZero := 0
	for range 1000 {
		start := Now()
		for range 2000 {
			_ = Now()
		}
		if d := Elapsed(start); d > 0 && d < time.Millisecond {
			nonZero++
		}
	}
	if nonZero < 900 {
		t.Errorf("only %d of 1000 short intervals measured as 0 < d < 1ms", nonZero)
	}
}
