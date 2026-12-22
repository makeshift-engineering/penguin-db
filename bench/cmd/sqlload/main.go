// Command sqlload runs SQL workloads with pgx in simple-protocol mode against
// penguin-gateway or PostgreSQL, using the same schema, data and statements
// on both. Each statement autocommits; penguin has no transactions.
//
// Before timing, every workload's statement is run once and its row count is
// checked, so both targets are known to answer the same question.
//
// Durability: penguin fsyncs every write; PostgreSQL is expected to run with
// fsync=on and synchronous_commit=on (see bench/scripts/postgres.sh).
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/bench/internal/proc"
	"github.com/makeshift-engineering/penguin-db/bench/internal/profscrub"
)

type config struct {
	target, dsn, label, out, root string
	storageBin, gatewayBin        string
	workloads                     []string
	concurrency                   []int
	duration                      time.Duration
	users, usersSmall, orders     int
	regions, categories           int
	profileSeconds                int
}

// workload builds one statement per call and says how many rows it returns
// (-1 for a write).
type workload struct {
	rows  func(c *config) int
	query func(c *config, rng *rand.Rand, worker int, seq *atomic.Int64) string
}

var workloads = map[string]workload{
	"point": {
		rows: func(*config) int { return 1 },
		query: func(c *config, rng *rand.Rand, _ int, _ *atomic.Int64) string {
			return fmt.Sprintf("SELECT id, name, region_id, balance FROM users WHERE id = %d", rng.IntN(c.users))
		},
	},
	"point_small": {
		rows: func(*config) int { return 1 },
		query: func(c *config, rng *rand.Rand, _ int, _ *atomic.Int64) string {
			return fmt.Sprintf("SELECT id, name, region_id, balance FROM users_small WHERE id = %d", rng.IntN(c.usersSmall))
		},
	},
	"insert": {
		rows: func(*config) int { return -1 },
		query: func(_ *config, rng *rand.Rand, _ int, seq *atomic.Int64) string {
			id := seq.Add(1)
			return fmt.Sprintf("INSERT INTO events (id, user_id, amount, note) VALUES (%d, %d, %d, 'event-%d')", id, rng.IntN(1000), rng.IntN(10000), id)
		},
	},
	"range100": {
		rows: func(*config) int { return 100 },
		query: func(c *config, rng *rand.Rand, _ int, _ *atomic.Int64) string {
			lo := rng.IntN(c.users - 100)
			return fmt.Sprintf("SELECT id, name, balance FROM users WHERE id BETWEEN %d AND %d", lo, lo+99)
		},
	},
	"aggregate": {
		rows: func(c *config) int { return c.categories },
		query: func(*config, *rand.Rand, int, *atomic.Int64) string {
			return "SELECT category, COUNT(*), SUM(amount) FROM orders GROUP BY category"
		},
	},
	"join": {
		rows: func(*config) int { return 1 },
		query: func(c *config, rng *rand.Rand, _ int, _ *atomic.Int64) string {
			return fmt.Sprintf("SELECT users.id, users.name, regions.name FROM users JOIN regions ON users.region_id = regions.id WHERE users.id = %d", rng.IntN(c.users))
		},
	},
}

func main() {
	log.SetFlags(log.Ltime)
	var c config
	var wl, conc string
	flag.StringVar(&c.target, "target", "penguin", "penguin or postgres")
	flag.StringVar(&c.dsn, "dsn", os.Getenv("PENGUIN_PG_DSN"), "PostgreSQL DSN for -target postgres (default $PENGUIN_PG_DSN)")
	flag.StringVar(&c.label, "label", "", "label column, e.g. postgres-default or postgres-tuned")
	flag.StringVar(&c.out, "out", "", "results directory")
	flag.StringVar(&c.root, "data-root", "", "parent of penguin's data directory")
	flag.StringVar(&c.storageBin, "storage-bin", "bin/penguin-storage", "penguin-storage binary")
	flag.StringVar(&c.gatewayBin, "gateway-bin", "bin/penguin-gateway", "penguin-gateway binary")
	flag.StringVar(&wl, "workloads", "point,point_small,insert,range100,aggregate,join", "workloads")
	flag.StringVar(&conc, "concurrency", "1,4,16", "client connection counts")
	flag.DurationVar(&c.duration, "duration", 10*time.Second, "measured time per workload and concurrency")
	flag.IntVar(&c.users, "users", 10_000, "rows in users")
	flag.IntVar(&c.usersSmall, "users-small", 1_000, "rows in users_small")
	flag.IntVar(&c.orders, "orders", 10_000, "rows in orders")
	flag.IntVar(&c.regions, "regions", 100, "rows in regions")
	flag.IntVar(&c.categories, "categories", 20, "distinct orders.category values")
	flag.IntVar(&c.profileSeconds, "profile-seconds", 0, "penguin only: collect CPU profiles of gateway and storage for this long during each workload at the highest concurrency (needs -tags pprof binaries)")
	flag.Parse()
	c.workloads = strings.Split(wl, ",")
	for _, s := range strings.Split(conc, ",") {
		var v int
		if _, err := fmt.Sscan(s, &v); err != nil {
			log.Fatal(err)
		}
		c.concurrency = append(c.concurrency, v)
	}
	if c.label == "" {
		c.label = c.target
	}
	if err := run(&c); err != nil {
		log.Fatal(err)
	}
}

func run(c *config) error {
	ctx := context.Background()
	var gatewayPprof, storagePprof string
	switch c.target {
	case "penguin":
		root := c.root
		if root == "" {
			root = os.TempDir()
		}
		dir, err := os.MkdirTemp(root, "penguin-sqlload-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		var storageEnv, gatewayEnv []string
		if c.profileSeconds > 0 {
			sp, _ := proc.FreePort()
			gp, _ := proc.FreePort()
			storagePprof = fmt.Sprintf("127.0.0.1:%d", sp)
			gatewayPprof = fmt.Sprintf("127.0.0.1:%d", gp)
			storageEnv = []string{"PENGUIN_PPROF_ADDR=" + storagePprof}
			gatewayEnv = []string{"PENGUIN_PPROF_ADDR=" + gatewayPprof}
		}
		st, err := proc.StartStorage(c.storageBin, filepath.Join(dir, "data"), filepath.Join(dir, "storage.log"), storageEnv...)
		if err != nil {
			return err
		}
		defer st.Kill()
		gw, err := proc.StartGateway(c.gatewayBin, st.Addr, filepath.Join(dir, "gateway.log"), gatewayEnv...)
		if err != nil {
			return err
		}
		defer gw.Kill()
		c.dsn = "postgres://penguin@" + gw.Addr + "/bench?sslmode=disable"
		admin, err := connect(ctx, "postgres://penguin@"+gw.Addr+"/penguin?sslmode=disable")
		if err != nil {
			return err
		}
		if _, err := admin.Exec(ctx, stmt("CREATE DATABASE bench")); err != nil {
			return err
		}
		_ = admin.Close(ctx)
	case "postgres":
		if c.dsn == "" {
			return fmt.Errorf("set -dsn or PENGUIN_PG_DSN")
		}
	default:
		return fmt.Errorf("unknown target %q", c.target)
	}

	conn, err := connect(ctx, c.dsn)
	if err != nil {
		return err
	}
	if err := setup(ctx, conn, c); err != nil {
		return fmt.Errorf("setup: %w", err)
	}
	if err := validate(ctx, conn, c); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	_ = conn.Close(ctx)

	if err := os.MkdirAll(c.out, 0o755); err != nil {
		return err
	}
	path := filepath.Join(c.out, "sqlload.csv")
	_, statErr := os.Stat(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if statErr != nil {
		fmt.Fprintln(f, "label,target,workload,concurrency,duration_s,queries,qps,mean_us,p50_us,p95_us,p99_us,p999_us,max_us,errors,profiled")
	}

	var seq atomic.Int64
	seq.Store(1_000_000)
	maxConc := 0
	for _, n := range c.concurrency {
		maxConc = max(maxConc, n)
	}
	for _, name := range c.workloads {
		w, ok := workloads[name]
		if !ok {
			return fmt.Errorf("unknown workload %q", name)
		}
		for _, n := range c.concurrency {
			profiled := c.profileSeconds > 0 && n == maxConc
			var profWG sync.WaitGroup
			if profiled {
				for proc, addr := range map[string]string{"gateway": gatewayPprof, "storage": storagePprof} {
					profWG.Add(1)
					go func() {
						defer profWG.Done()
						dst := filepath.Join(c.out, "profiles", fmt.Sprintf("%s.%s.c%d.pprof", name, proc, n))
						if err := fetchProfile(addr, c.profileSeconds, dst); err != nil {
							log.Printf("profile %s: %v", dst, err)
						}
					}()
				}
			}
			res, err := runWorkload(ctx, c, w, n, &seq)
			profWG.Wait()
			if err != nil {
				return fmt.Errorf("%s c=%d: %w", name, n, err)
			}
			rep := res.lat
			log.Printf("%s %s c=%d: %.1f q/s p50=%v p99=%v errors=%d", c.label, name, n, float64(rep.Count)/res.elapsed.Seconds(), rep.P50, rep.P99, res.errors)
			fmt.Fprintf(f, "%s,%s,%s,%d,%.3f,%d,%.1f,%s,%s,%s,%s,%s,%s,%d,%v\n", c.label, c.target, name, n, res.elapsed.Seconds(),
				rep.Count, float64(rep.Count)/res.elapsed.Seconds(), us(rep.Mean), us(rep.P50), us(rep.P95), us(rep.P99),
				us(rep.P999), us(rep.Max), res.errors, profiled)
		}
	}
	return nil
}

func us(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d.Nanoseconds())/1e3) }

func connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	return pgx.ConnectConfig(ctx, cfg)
}

// setup creates and fills the tables with deterministic data, in multi-row
// INSERT statements of 100 rows. It is not timed.
func setup(ctx context.Context, conn *pgx.Conn, c *config) error {
	stmts := make([]string, 0, 10)
	if c.target == "postgres" {
		stmts = append(stmts, "DROP TABLE IF EXISTS users", "DROP TABLE IF EXISTS users_small", "DROP TABLE IF EXISTS regions",
			"DROP TABLE IF EXISTS orders", "DROP TABLE IF EXISTS events")
	}
	stmts = append(stmts,
		"CREATE TABLE users (id INT PRIMARY KEY, name VARCHAR(32), region_id INT, balance INT)",
		"CREATE TABLE users_small (id INT PRIMARY KEY, name VARCHAR(32), region_id INT, balance INT)",
		"CREATE TABLE regions (id INT PRIMARY KEY, name VARCHAR(32))",
		"CREATE TABLE orders (id INT PRIMARY KEY, user_id INT, category INT, amount INT)",
		"CREATE TABLE events (id INT PRIMARY KEY, user_id INT, amount INT, note VARCHAR(64))",
	)
	for _, s := range stmts {
		if _, err := conn.Exec(ctx, stmt(s)); err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
	}
	rng := rand.New(rand.NewPCG(42, 43))
	fill := func(table string, n int, row func(i int) string) error {
		var b strings.Builder
		for i := 0; i < n; i++ {
			if b.Len() == 0 {
				fmt.Fprintf(&b, "INSERT INTO %s VALUES ", table)
			} else {
				b.WriteString(", ")
			}
			b.WriteString(row(i))
			if (i+1)%100 == 0 || i == n-1 {
				if _, err := conn.Exec(ctx, stmt(b.String())); err != nil {
					return fmt.Errorf("fill %s: %w", table, err)
				}
				b.Reset()
			}
		}
		return nil
	}
	userRow := func(i int) string {
		return fmt.Sprintf("(%d, 'user-%d', %d, %d)", i, i, rng.IntN(c.regions), rng.IntN(100000))
	}
	if err := fill("users", c.users, userRow); err != nil {
		return err
	}
	if err := fill("users_small", c.usersSmall, userRow); err != nil {
		return err
	}
	if err := fill("regions", c.regions, func(i int) string { return fmt.Sprintf("(%d, 'region-%d')", i, i) }); err != nil {
		return err
	}
	if err := fill("orders", c.orders, func(i int) string {
		return fmt.Sprintf("(%d, %d, %d, %d)", i, rng.IntN(c.users), i%c.categories, rng.IntN(1000))
	}); err != nil {
		return err
	}
	if c.target == "postgres" {
		// Fresh statistics, as a PostgreSQL user would have after loading.
		if _, err := conn.Exec(ctx, stmt("ANALYZE")); err != nil {
			return err
		}
	}
	return nil
}

// validate runs each workload once and checks the row count.
func validate(ctx context.Context, conn *pgx.Conn, c *config) error {
	rng := rand.New(rand.NewPCG(7, 8))
	var seq atomic.Int64
	seq.Store(900_000)
	for _, name := range c.workloads {
		w := workloads[name]
		q := w.query(c, rng, 0, &seq)
		want := w.rows(c)
		if want < 0 {
			if _, err := conn.Exec(ctx, stmt(q)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			continue
		}
		rows, err := conn.Query(ctx, stmt(q))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		n := 0
		for rows.Next() {
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if n != want {
			return fmt.Errorf("%s returned %d rows, want %d (query %q)", name, n, want, q)
		}
	}
	return nil
}

type result struct {
	elapsed time.Duration
	lat     latency.Report
	errors  int64
}

func runWorkload(ctx context.Context, c *config, w workload, n int, seq *atomic.Int64) (result, error) {
	conns := make([]*pgx.Conn, n)
	for i := range conns {
		cn, err := connect(ctx, c.dsn)
		if err != nil {
			return result{}, err
		}
		conns[i] = cn
	}
	defer func() {
		for _, cn := range conns {
			_ = cn.Close(ctx)
		}
	}()
	var rec latency.Recorder
	var errs atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(c.duration)
	for i, cn := range conns {
		wg.Add(1)
		lw := rec.NewWorker()
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(i)+100, 1))
			for time.Now().Before(deadline) {
				q := w.query(c, rng, i, seq)
				t0 := latency.Now()
				rows, err := cn.Query(ctx, stmt(q))
				if err == nil {
					for rows.Next() {
					}
					rows.Close()
					err = rows.Err()
				}
				lw.Since(t0)
				if err != nil {
					errs.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	return result{elapsed: time.Since(start), lat: rec.Summarize(), errors: errs.Load()}, nil
}

// fetchProfile saves a CPU profile from a net/http/pprof endpoint, with the
// executable path and build ID removed (see bench/internal/profscrub).
func fetchProfile(addr string, seconds int, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	resp, err := http.Get(fmt.Sprintf("http://%s/debug/pprof/profile?seconds=%d", addr, seconds))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s", resp.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if err := profscrub.Scrub(resp.Body, f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// stmt terminates a statement with a semicolon. penguin-gateway rejects a
// simple-protocol query without one; PostgreSQL accepts both forms, so both
// targets receive the same text.
func stmt(q string) string { return q + ";" }
