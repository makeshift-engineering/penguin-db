//go:build windows

package latency

import (
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	procQPC      = kernel32.NewProc("QueryPerformanceCounter")
	procQPF      = kernel32.NewProc("QueryPerformanceFrequency")
	qpcFrequency = queryFrequency()
)

const nanosPerSecond = int64(time.Second)

func queryFrequency() int64 {
	var f int64
	r, _, err := procQPF.Call(uintptr(unsafe.Pointer(&f)))
	if r == 0 || f <= 0 {
		panic("latency: QueryPerformanceFrequency failed: " + err.Error())
	}
	return f
}

// Now returns the current performance counter value.
func Now() Tick {
	var c int64
	_, _, _ = procQPC.Call(uintptr(unsafe.Pointer(&c)))
	return Tick(c)
}

func ticksToDuration(ticks int64) time.Duration {
	return time.Duration(ticks/qpcFrequency*nanosPerSecond + ticks%qpcFrequency*nanosPerSecond/qpcFrequency)
}

// ClockResolution reports the nominal resolution of Now.
func ClockResolution() time.Duration {
	return time.Duration(nanosPerSecond / qpcFrequency)
}
