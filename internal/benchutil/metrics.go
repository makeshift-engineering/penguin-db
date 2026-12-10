package benchutil

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// SingleOutputCompactionBytes is a CompactionMaxSSTableSize large enough that
// every compaction writes one output file. With the default 2 MiB, a
// compaction that rolls over to a second output file names it with a segment
// ID that memtable rotation may already have given to a WAL segment, and the
// flush of that segment overwrites the compaction output, losing keys (finding
// F1 in docs/benchmarks.md). Benchmarks that write while background compaction
// can run use this value so their numbers come from a store that keeps its
// data. It is an existing option; engine code is unchanged.
const SingleOutputCompactionBytes uint64 = 1 << 40

// MaxProbeBucket is the largest files-probed count with its own histogram
// bucket. Reads that probe more files are counted in the last bucket.
const MaxProbeBucket = 64

// CountingMetrics implements storage.Metrics with atomic counters. It also has
// ObserveWALSync, which matches the wal.Options.SyncObserver signature, so one
// value can count flush, compaction, stall, read and fsync events for a run.
// All methods are safe for concurrent use.
type CountingMetrics struct {
	flushes           atomic.Int64
	flushBytes        atomic.Int64
	flushMs           atomic.Int64
	compactions       atomic.Int64
	compactionRead    atomic.Int64
	compactionWritten atomic.Int64
	compactionMs      atomic.Int64
	stalls            atomic.Int64
	stallMs           atomic.Int64
	reads             atomic.Int64
	probes            atomic.Int64
	probeHist         [MaxProbeBucket + 1]atomic.Int64
	walSyncs          atomic.Int64
	walOtherSyncs     atomic.Int64
	walTickets        atomic.Int64
	walBytes          atomic.Int64
}

// RecordFlush implements storage.Metrics.
func (m *CountingMetrics) RecordFlush(durationMs, bytesWritten int64) {
	m.flushes.Add(1)
	m.flushBytes.Add(bytesWritten)
	m.flushMs.Add(durationMs)
}

// RecordCompaction implements storage.Metrics.
func (m *CountingMetrics) RecordCompaction(durationMs, bytesRead, bytesWritten int64) {
	m.compactions.Add(1)
	m.compactionRead.Add(bytesRead)
	m.compactionWritten.Add(bytesWritten)
	m.compactionMs.Add(durationMs)
}

// RecordWriteStall implements storage.Metrics. The engine calls it once per
// wake-up of a stalled writer, with the wait truncated to whole milliseconds.
func (m *CountingMetrics) RecordWriteStall(durationMs int64) {
	m.stalls.Add(1)
	m.stallMs.Add(durationMs)
}

// RecordReadAmplification implements storage.Metrics. The engine calls it only
// for Gets that miss every memtable and reach the SSTable levels.
func (m *CountingMetrics) RecordReadAmplification(filesProbed int) {
	m.reads.Add(1)
	m.probes.Add(int64(filesProbed))
	b := filesProbed
	if b > MaxProbeBucket {
		b = MaxProbeBucket
	}
	if b < 0 {
		b = 0
	}
	m.probeHist[b].Add(1)
}

// ObserveWALSync counts a WAL fsync. Pass it as wal.Options.SyncObserver.
// tickets is 0 for the fsyncs done on segment rotation and close.
func (m *CountingMetrics) ObserveWALSync(tickets, bytes int) {
	if tickets == 0 {
		m.walOtherSyncs.Add(1)
		return
	}
	m.walSyncs.Add(1)
	m.walTickets.Add(int64(tickets))
	m.walBytes.Add(int64(bytes))
}

// Snapshot is a point-in-time copy of the counters.
type Snapshot struct {
	Flushes, FlushBytes, FlushMs                                           int64
	Compactions, CompactionBytesRead, CompactionBytesWritten, CompactionMs int64
	Stalls, StallMs                                                        int64
	Reads, FilesProbed                                                     int64
	ProbeHistogram                                                         [MaxProbeBucket + 1]int64
	WALSyncs, WALOtherSyncs, WALTickets, WALBytes                          int64
}

// Snapshot returns the current counter values.
func (m *CountingMetrics) Snapshot() Snapshot {
	s := Snapshot{
		Flushes:                m.flushes.Load(),
		FlushBytes:             m.flushBytes.Load(),
		FlushMs:                m.flushMs.Load(),
		Compactions:            m.compactions.Load(),
		CompactionBytesRead:    m.compactionRead.Load(),
		CompactionBytesWritten: m.compactionWritten.Load(),
		CompactionMs:           m.compactionMs.Load(),
		Stalls:                 m.stalls.Load(),
		StallMs:                m.stallMs.Load(),
		Reads:                  m.reads.Load(),
		FilesProbed:            m.probes.Load(),
		WALSyncs:               m.walSyncs.Load(),
		WALOtherSyncs:          m.walOtherSyncs.Load(),
		WALTickets:             m.walTickets.Load(),
		WALBytes:               m.walBytes.Load(),
	}
	for i := range m.probeHist {
		s.ProbeHistogram[i] = m.probeHist[i].Load()
	}
	return s
}

// DiskBytesWritten is WAL bytes plus flushed SSTable bytes plus compaction
// output bytes. Manifest writes are not counted; they are a few hundred bytes
// per flush or compaction.
func (s *Snapshot) DiskBytesWritten() int64 {
	return s.WALBytes + s.FlushBytes + s.CompactionBytesWritten
}

// WriteAmplification is DiskBytesWritten divided by the user bytes written
// (sum of key and value lengths). WALBytes is only non-zero when the run
// installed ObserveWALSync, so check WALSyncs before quoting it.
func (s *Snapshot) WriteAmplification(userBytes int64) float64 {
	if userBytes <= 0 {
		return 0
	}
	return float64(s.DiskBytesWritten()) / float64(userBytes)
}

// ReadAmplification is the mean number of SSTables probed per Get that reached
// the SSTable levels.
func (s *Snapshot) ReadAmplification() float64 {
	if s.Reads == 0 {
		return 0
	}
	return float64(s.FilesProbed) / float64(s.Reads)
}

// ProbePercentile returns the smallest files-probed count p such that at least
// fraction q of recorded reads probed p files or fewer.
func (s *Snapshot) ProbePercentile(q float64) int {
	if s.Reads == 0 {
		return 0
	}
	target := int64(q * float64(s.Reads))
	if target < 1 {
		target = 1
	}
	var seen int64
	for i, c := range &s.ProbeHistogram {
		seen += c
		if seen >= target {
			return i
		}
	}
	return MaxProbeBucket
}

// FsyncsPerTicket is WAL batch fsyncs divided by acknowledged commit tickets.
// 1.0 means no grouping; lower means group commit shared fsyncs.
func (s *Snapshot) FsyncsPerTicket() float64 {
	if s.WALTickets == 0 {
		return 0
	}
	return float64(s.WALSyncs) / float64(s.WALTickets)
}

// Sub returns s minus earlier, for measuring one phase of a run.
func (s *Snapshot) Sub(earlier *Snapshot) Snapshot {
	out := Snapshot{
		Flushes:                s.Flushes - earlier.Flushes,
		FlushBytes:             s.FlushBytes - earlier.FlushBytes,
		FlushMs:                s.FlushMs - earlier.FlushMs,
		Compactions:            s.Compactions - earlier.Compactions,
		CompactionBytesRead:    s.CompactionBytesRead - earlier.CompactionBytesRead,
		CompactionBytesWritten: s.CompactionBytesWritten - earlier.CompactionBytesWritten,
		CompactionMs:           s.CompactionMs - earlier.CompactionMs,
		Stalls:                 s.Stalls - earlier.Stalls,
		StallMs:                s.StallMs - earlier.StallMs,
		Reads:                  s.Reads - earlier.Reads,
		FilesProbed:            s.FilesProbed - earlier.FilesProbed,
		WALSyncs:               s.WALSyncs - earlier.WALSyncs,
		WALOtherSyncs:          s.WALOtherSyncs - earlier.WALOtherSyncs,
		WALTickets:             s.WALTickets - earlier.WALTickets,
		WALBytes:               s.WALBytes - earlier.WALBytes,
	}
	for i := range s.ProbeHistogram {
		out.ProbeHistogram[i] = s.ProbeHistogram[i] - earlier.ProbeHistogram[i]
	}
	return out
}

// Summary formats the counters and derived ratios as key=value lines.
func (s *Snapshot) Summary(userBytes int64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "user_bytes=%d\n", userBytes)
	fmt.Fprintf(&b, "wal_fsyncs=%d wal_other_fsyncs=%d wal_tickets=%d wal_bytes=%d fsyncs_per_ticket=%.4f\n",
		s.WALSyncs, s.WALOtherSyncs, s.WALTickets, s.WALBytes, s.FsyncsPerTicket())
	fmt.Fprintf(&b, "flushes=%d flush_bytes=%d flush_ms=%d\n", s.Flushes, s.FlushBytes, s.FlushMs)
	fmt.Fprintf(&b, "compactions=%d compaction_read_bytes=%d compaction_written_bytes=%d compaction_ms=%d\n",
		s.Compactions, s.CompactionBytesRead, s.CompactionBytesWritten, s.CompactionMs)
	fmt.Fprintf(&b, "disk_bytes_written=%d write_amp=%.3f\n", s.DiskBytesWritten(), s.WriteAmplification(userBytes))
	fmt.Fprintf(&b, "stall_wakeups=%d stall_ms=%d\n", s.Stalls, s.StallMs)
	fmt.Fprintf(&b, "sstable_reads=%d files_probed=%d read_amp_mean=%.3f read_amp_p50=%d read_amp_p99=%d read_amp_max=%d\n",
		s.Reads, s.FilesProbed, s.ReadAmplification(), s.ProbePercentile(0.50), s.ProbePercentile(0.99), s.ProbePercentile(1.0))
	return b.String()
}
