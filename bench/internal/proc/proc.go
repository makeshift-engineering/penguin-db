// Package proc starts penguin-storage and penguin-gateway as child processes
// on loopback ports for end-to-end benchmarks.
package proc

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/makeshift-engineering/penguin-db/internal/benchutil"
)

// Process is a running child process.
type Process struct {
	Addr string
	cmd  *exec.Cmd
	log  *os.File
}

// FreePort returns a TCP port that was free a moment ago.
func FreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// WaitForPort waits until addr accepts TCP connections.
func WaitForPort(addr string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			return c.Close()
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("%s did not accept connections within %v", addr, d)
}

// start runs bin with args, logging to logPath, and waits for addr.
func start(bin, addr, logPath string, env []string, args ...string) (*Process, error) {
	logf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return nil, err
	}
	p := &Process{Addr: addr, cmd: cmd, log: logf}
	if err := WaitForPort(addr, 30*time.Second); err != nil {
		p.Kill()
		return nil, fmt.Errorf("%s: %w (log: %s)", bin, err, logPath)
	}
	return p, nil
}

// StartStorage starts penguin-storage on a free port with its data in dir.
// Every setting is the server default except compaction.max_sstable_size,
// which is benchutil.SingleOutputCompactionBytes so that sustained loads do
// not hit finding F1. The config file is written next to logPath.
func StartStorage(bin, dir, logPath string, env ...string) (*Process, error) {
	port, err := FreePort()
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(filepath.Dir(logPath), "storage-config.json")
	cfg := fmt.Sprintf(`{"storage": {"compaction": {"max_sstable_size": %d}}}`, benchutil.SingleOutputCompactionBytes)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		return nil, err
	}
	return start(bin, fmt.Sprintf("127.0.0.1:%d", port), logPath, env,
		"-config", cfgPath, "-dir", dir, "-port", fmt.Sprint(port))
}

// StartGateway starts penguin-gateway on a free port pointing at storageAddr.
func StartGateway(bin, storageAddr, logPath string, env ...string) (*Process, error) {
	port, err := FreePort()
	if err != nil {
		return nil, err
	}
	return start(bin, fmt.Sprintf("127.0.0.1:%d", port), logPath, env,
		"-port", fmt.Sprint(port), "-host", "127.0.0.1", "-storage-addr", storageAddr)
}

// Kill stops the process without a graceful shutdown and waits for it.
func (p *Process) Kill() {
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	_ = p.log.Close()
}
