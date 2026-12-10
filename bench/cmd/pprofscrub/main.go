// Command pprofscrub removes the executable path and build ID from saved
// pprof profiles in place (see bench/internal/profscrub).
//
// Usage: pprofscrub FILE...
package main

import (
	"fmt"
	"os"

	"github.com/makeshift-engineering/penguin-db/bench/internal/profscrub"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: pprofscrub FILE...")
		os.Exit(2)
	}
	failed := false
	for _, name := range os.Args[1:] {
		if err := profscrub.File(name); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}
