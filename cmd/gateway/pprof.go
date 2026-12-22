//go:build pprof

package main

import (
	"log/slog"
	"net/http"
	_ "net/http/pprof" // registers the /debug/pprof handlers
	"os"
	"time"
)

// This file is compiled only with -tags pprof, for benchmark profiling. When
// PENGUIN_PPROF_ADDR is set (for example 127.0.0.1:6061) it serves
// net/http/pprof on that address. Default builds are unchanged.
func init() {
	addr := os.Getenv("PENGUIN_PPROF_ADDR")
	if addr == "" {
		return
	}
	srv := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			slog.Warn("pprof server stopped", "addr", addr, "error", err)
		}
	}()
}
