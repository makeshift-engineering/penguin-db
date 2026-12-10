//go:build !windows

package latency

import "time"

var epoch = time.Now()

// Now returns the monotonic time since process start in nanoseconds.
func Now() Tick { return Tick(time.Since(epoch)) }

func ticksToDuration(ticks int64) time.Duration { return time.Duration(ticks) }

// ClockResolution reports the nominal resolution of Now.
func ClockResolution() time.Duration { return time.Nanosecond }
