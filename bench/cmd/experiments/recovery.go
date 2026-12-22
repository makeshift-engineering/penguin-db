package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
)

// recoveryOptions keeps the whole WAL in one memtable, so the reopen measures
// replay alone (no recovery flush), and the child never rotates the WAL at
// the engine level.
func recoveryOptions(walTarget int64) storage.Options {
	opts := storage.DefaultOptions()
	opts.CompactionMaxSSTableSize = benchutil.SingleOutputCompactionBytes // finding F1
	opts.MaxMemTableSize = 2*walTarget + 64<<20
	return opts
}

// runRecovery starts a child process that writes durable batches until the
// WAL reaches the target size, kills it (no graceful close, so nothing is
// flushed), then times NewEngine on the directory, which replays the WAL.
func runRecovery(args []string) error {
	fs := flag.NewFlagSet("recovery", flag.ExitOnError)
	out := fs.String("out", "", "results directory")
	root := fs.String("data-root", "", "parent of the data directories")
	sizesFlag := fs.String("sizes", "64MB,256MB,1GB", "WAL sizes")
	valueSize := fs.Int("value-size", benchutil.ValueSize1K, "value size in bytes")
	reps := fs.Int("reps", 3, "repetitions per size")
	_ = fs.Parse(args)
	sizes, err := parseSizes(*sizesFlag)
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	c, err := newCSV(*out, "recovery.csv", []string{
		"rep", "target_bytes", "wal_bytes_on_disk", "wal_files", "keys", "replay_s", "replay_mb_per_sec", "verified",
	})
	if err != nil {
		return err
	}
	defer c.close()
	for rep := 1; rep <= *reps; rep++ {
		for _, size := range sizes {
			if err := recoveryOnce(c, self, *root, rep, size, *valueSize); err != nil {
				return fmt.Errorf("size %d: %w", size, err)
			}
		}
	}
	return nil
}

func recoveryOnce(c *csvFile, self, root string, rep int, target int64, valueSize int) error {
	dir, err := freshDir(root, "recovery")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	cmd := exec.Command(self, "recovery-child", "-dir", dir, "-target", fmt.Sprint(target), "-value-size", fmt.Sprint(valueSize))
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var keys uint64
	scanner := bufio.NewScanner(stdout)
	ready := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "READY ") {
			if _, err := fmt.Sscanf(line, "READY keys=%d", &keys); err != nil {
				return err
			}
			ready = true
			break
		}
	}
	// Kill without any shutdown path: on Windows this is TerminateProcess,
	// on Linux SIGKILL. Every acknowledged batch was fsynced before READY.
	if err := cmd.Process.Kill(); err != nil {
		return err
	}
	_ = cmd.Wait()
	if !ready {
		return fmt.Errorf("child exited before READY")
	}
	_, walBytes := dirBytes(dir)
	walFiles, _ := os.ReadDir(filepath.Join(dir, "wal"))

	start := time.Now()
	engine, err := storage.NewEngine(dir, recoveryOptions(target))
	replay := time.Since(start)
	if err != nil {
		return err
	}
	verified := true
	for _, i := range []uint64{0, keys / 2, keys - 1} {
		if _, err := engine.Get(benchutil.Key(i)); err != nil {
			verified = false
		}
	}
	if _, err := engine.Get(benchutil.Key(keys)); err == nil {
		verified = false
	}
	if err := engine.Close(); err != nil {
		return err
	}
	return c.row(itoa(rep), itoa(target), itoa(walBytes), itoa(len(walFiles)), itoa(keys), ftoa(replay.Seconds(), 3),
		ftoa(float64(walBytes)/1e6/replay.Seconds(), 1), fmt.Sprint(verified))
}

// runRecoveryChild writes keys 0, 1, 2, ... in 1 MB durable batches until the
// WAL holds at least target bytes, prints READY with the key count, and waits
// to be killed.
func runRecoveryChild(args []string) error {
	fs := flag.NewFlagSet("recovery-child", flag.ExitOnError)
	dir := fs.String("dir", "", "data directory")
	target := fs.Int64("target", 0, "WAL bytes to write")
	valueSize := fs.Int("value-size", benchutil.ValueSize1K, "value size")
	_ = fs.Parse(args)
	var walBytes atomic.Int64
	opts := recoveryOptions(*target)
	opts.WALOptions.SyncObserver = func(_, b int) { walBytes.Add(int64(b)) }
	engine, err := storage.NewEngine(*dir, opts)
	if err != nil {
		return err
	}
	values := benchutil.NewValues(*valueSize, benchutil.DefaultSeed)
	batch := max(1, (1<<20)/(*valueSize+benchutil.KeySize))
	ctx := context.Background()
	var next uint64
	for walBytes.Load() < *target {
		ops := make([]storage.Op, batch)
		for i := range ops {
			ops[i] = storage.Op{Type: storage.OpPut, Key: benchutil.Key(next), Value: values.Next()}
			next++
		}
		if err := engine.WriteBatch(ctx, ops); err != nil {
			return err
		}
	}
	fmt.Printf("READY keys=%d\n", next)
	for {
		time.Sleep(time.Hour)
	}
}
