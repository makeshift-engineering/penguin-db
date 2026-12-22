package latency

import "time"

// Tick is an opaque timestamp from Now. Use it only with Worker.Since or
// Elapsed. On Windows the Go monotonic clock advances in steps of about
// 0.5 ms, which hides sub-millisecond latencies, so Now reads the
// performance counter there instead.
type Tick int64

// Elapsed returns the time between start and now.
func Elapsed(start Tick) time.Duration { return ticksToDuration(int64(Now() - start)) }

// Since records the time elapsed since start.
func (w *Worker) Since(start Tick) { w.Record(Elapsed(start)) }
