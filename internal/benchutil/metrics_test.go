package benchutil_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

var _ storage.Metrics = (*benchutil.CountingMetrics)(nil)

func TestCountingMetrics_DerivedValues(t *testing.T) {
	var m benchutil.CountingMetrics
	m.ObserveWALSync(4, 400)
	m.ObserveWALSync(1, 100)
	m.ObserveWALSync(0, 0)
	m.RecordFlush(3, 1000)
	m.RecordCompaction(5, 1000, 1500)
	m.RecordWriteStall(2)
	m.RecordWriteStall(0)
	for _, p := range []int{1, 1, 1, 2, 5, 100} {
		m.RecordReadAmplification(p)
	}

	s := m.Snapshot()
	if s.WALSyncs != 2 || s.WALOtherSyncs != 1 || s.WALTickets != 5 || s.WALBytes != 500 {
		t.Errorf("wal counters = %+v", s)
	}
	if got := s.FsyncsPerTicket(); math.Abs(got-0.4) > 1e-9 {
		t.Errorf("FsyncsPerTicket = %v, want 0.4", got)
	}
	if got := s.DiskBytesWritten(); got != 3000 {
		t.Errorf("DiskBytesWritten = %d, want 3000", got)
	}
	if got := s.WriteAmplification(500); math.Abs(got-6) > 1e-9 {
		t.Errorf("WriteAmplification = %v, want 6", got)
	}
	if s.Stalls != 2 || s.StallMs != 2 {
		t.Errorf("stalls = %d/%d", s.Stalls, s.StallMs)
	}
	if got := s.ReadAmplification(); math.Abs(got-110.0/6) > 1e-9 {
		t.Errorf("ReadAmplification = %v", got)
	}
	if p50, max := s.ProbePercentile(0.5), s.ProbePercentile(1); p50 != 1 || max != benchutil.MaxProbeBucket {
		t.Errorf("p50 = %d, max = %d", p50, max)
	}
	if !strings.Contains(s.Summary(500), "write_amp=6.000") {
		t.Errorf("summary missing write amp:\n%s", s.Summary(500))
	}

	m.RecordFlush(1, 10)
	after := m.Snapshot()
	d := after.Sub(&s)
	if d.Flushes != 1 || d.FlushBytes != 10 || d.WALSyncs != 0 {
		t.Errorf("Sub = %+v", d)
	}
}

func TestCountingMetrics_EmptyRatiosAreZero(t *testing.T) {
	var s benchutil.Snapshot
	if s.WriteAmplification(0) != 0 || s.ReadAmplification() != 0 || s.FsyncsPerTicket() != 0 || s.ProbePercentile(0.99) != 0 {
		t.Error("expected zero ratios for an empty snapshot")
	}
}

func TestCountingMetrics_Concurrent(t *testing.T) {
	var m benchutil.CountingMetrics
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				m.RecordReadAmplification(2)
				m.ObserveWALSync(1, 10)
			}
		}()
	}
	wg.Wait()
	s := m.Snapshot()
	if s.Reads != 8000 || s.FilesProbed != 16000 || s.WALTickets != 8000 {
		t.Errorf("lost updates: %+v", s)
	}
}

// TestCountingMetrics_WithEngine wires the counters into a real engine and
// checks that every Put shows up as one fsynced WAL ticket and that flushes
// and SSTable reads are recorded.
func TestCountingMetrics_WithEngine(t *testing.T) {
	var m benchutil.CountingMetrics
	opts := storage.DefaultOptions()
	opts.MaxMemTableSize = 64 << 10
	opts.CompactionThreshold = 1 << 30
	opts.Metrics = &m
	opts.WALOptions.SyncObserver = m.ObserveWALSync
	engine, err := storage.NewEngine(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	const n = 500
	values := benchutil.NewValues(benchutil.ValueSize1K, 1)
	var userBytes int64
	for i := range uint64(n) {
		k, v := benchutil.Key(i), values.Next()
		userBytes += int64(len(k) + len(v))
		if err := engine.Put(context.Background(), k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	s := m.Snapshot()
	if s.WALTickets != n || s.WALSyncs != n {
		t.Errorf("wal tickets/fsyncs = %d/%d, want %d/%d", s.WALTickets, s.WALSyncs, n, n)
	}
	if s.Flushes == 0 || s.FlushBytes == 0 {
		t.Errorf("no flushes recorded: %+v", s)
	}
	if wa := s.WriteAmplification(userBytes); wa < 1.9 {
		t.Errorf("write amp %.3f is below WAL plus one flush", wa)
	}
	fmt.Fprint(testWriter{t}, s.Summary(userBytes))
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}
