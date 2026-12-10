// Command ycsb runs YCSB core workloads from github.com/pingcap/go-ycsb
// against penguin (embedded and over gRPC) and Pebble through one binding.
//
// go-ycsb generates the operations and runs the client threads. Latency is
// recorded inside the binding with bench/internal/latency, because go-ycsb's
// own measurement uses time.Now, whose resolution on Windows is about 0.5 ms.
//
// Every write is synced on every store. Records have 10 fields of 100 bytes,
// encoded into one value per key. Updates write all fields
// (writeallfields=true), so an update is one Put on every store.
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/magiconair/properties"
	"github.com/pingcap/go-ycsb/pkg/client"
	"github.com/pingcap/go-ycsb/pkg/measurement"
	"github.com/pingcap/go-ycsb/pkg/prop"
	_ "github.com/pingcap/go-ycsb/pkg/workload" // registers the core workload
	"github.com/pingcap/go-ycsb/pkg/ycsb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/makeshift-engineering/penguin-db/bench/internal/kv"
	"github.com/makeshift-engineering/penguin-db/bench/internal/latency"
	"github.com/makeshift-engineering/penguin-db/bench/internal/proc"
	storagepb "github.com/makeshift-engineering/penguin-db/gen/go/storage/v1"
)

// workloads are the standard YCSB core workload mixes. Every proportion is
// set, because go-ycsb defaults readproportion to 0.95 and updateproportion
// to 0.05 when they are absent.
var workloads = map[string]map[string]string{
	"a": mix("0.5", "0.5", "0", "0", "0"),
	"b": mix("0.95", "0.05", "0", "0", "0"),
	"c": mix("1", "0", "0", "0", "0"),
	"e": mix("0", "0", "0.05", "0.95", "0"),
	"f": mix("0.5", "0", "0", "0", "0.5"),
}

func mix(read, update, insert, scan, rmw string) map[string]string {
	return map[string]string{
		prop.ReadProportion: read, prop.UpdateProportion: update, prop.InsertProportion: insert,
		prop.ScanProportion: scan, prop.ReadModifyWriteProportion: rmw,
		prop.MaxScanLength: "100", prop.ScanLengthDistribution: "uniform",
	}
}

var opNames = []string{"read", "update", "insert", "scan"}

func main() {
	log.SetFlags(log.Ltime)
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	out := flag.String("out", "", "results directory")
	root := flag.String("data-root", "", "parent of the data directories")
	stores := flag.String("stores", "penguin-grpc,penguin,pebble-tinycache,pebble-defaultcache", "stores to run")
	wls := flag.String("workloads", "c,b,a,f,e", "workloads, run in this order on one loaded dataset")
	records := flag.Int("records", 1_000_000, "record count")
	threadsFlag := flag.String("threads", "1,16,64", "client thread counts")
	duration := flag.Duration("duration", 15*time.Second, "measured time per workload and thread count")
	loadThreads := flag.Int("load-threads", 16, "threads for the load phase")
	loadBatch := flag.Int("load-batch", 100, "records per durable batch in the load phase")
	storageBin := flag.String("storage-bin", "bin/penguin-storage", "penguin-storage binary for penguin-grpc")
	flag.Parse()

	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	csvPath := filepath.Join(*out, "ycsb.csv")
	_, statErr := os.Stat(csvPath)
	f, err := os.OpenFile(csvPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if statErr != nil {
		fmt.Fprintln(f, "store,workload,threads,duration_s,ops,ops_per_sec,op,op_count,mean_us,p50_us,p95_us,p99_us,p999_us,max_us,errors")
	}

	threads, err := parseInts(*threadsFlag)
	if err != nil {
		return err
	}
	for _, store := range strings.Split(*stores, ",") {
		if err := runStore(f, *root, store, strings.Split(*wls, ","), *records, threads, *duration, *loadThreads, *loadBatch, *storageBin); err != nil {
			return fmt.Errorf("%s: %w", store, err)
		}
	}
	return nil
}

func parseInts(s string) ([]int, error) {
	var out []int
	for _, p := range strings.Split(s, ",") {
		var v int
		if _, err := fmt.Sscan(p, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func runStore(f *os.File, root, name string, wls []string, records int, threads []int, d time.Duration, loadThreads, loadBatch int, storageBin string) error {
	if root == "" {
		root = os.TempDir()
	}
	dir, err := os.MkdirTemp(root, "penguin-ycsb-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	store, stop, err := openStore(name, dir, storageBin)
	if err != nil {
		return err
	}
	defer stop()
	defer store.Close()

	b := &binding{store: store}
	base := baseProps(records)

	// Load phase: durable batches of loadBatch records from loadThreads threads.
	lp := clone(base)
	set(lp, prop.DoTransactions, "false")
	set(lp, prop.ThreadCount, fmt.Sprint(loadThreads))
	set(lp, prop.BatchSize, fmt.Sprint(loadBatch))
	set(lp, prop.OperationCount, fmt.Sprint(records))
	start := time.Now()
	if err := runPhase(lp, b, 0); err != nil {
		return err
	}
	log.Printf("%s: loaded %d records in %v", name, records, time.Since(start).Round(time.Millisecond))
	fmt.Fprintf(f, "%s,load,%d,%.3f,%d,%.1f,insert,%d,,,,,,,%d\n", name, loadThreads, time.Since(start).Seconds(),
		records, float64(records)/time.Since(start).Seconds(), records, b.errors["insert"].Load())

	for _, w := range wls {
		mix, ok := workloads[w]
		if !ok {
			return fmt.Errorf("unknown workload %q", w)
		}
		for _, t := range threads {
			p := clone(base)
			for k, v := range mix {
				set(p, k, v)
			}
			set(p, prop.DoTransactions, "true")
			set(p, prop.ThreadCount, fmt.Sprint(t))
			// Runs are bounded by time. For workloads that insert, go-ycsb sizes the
			// zipfian key range as records + 2 * operationcount * insertproportion,
			// so a huge operationcount would spread requests over keys that do not
			// exist; operationcount = records keeps the range as YCSB intends.
			opCount := "1000000000"
			if mix[prop.InsertProportion] != "0" {
				opCount = fmt.Sprint(records)
			}
			set(p, prop.OperationCount, opCount)
			b.reset()
			start := time.Now()
			if err := runPhase(p, b, d); err != nil {
				return err
			}
			elapsed := time.Since(start)
			total := b.total()
			log.Printf("%s workload %s threads=%d: %.1f ops/s", name, w, t, float64(total)/elapsed.Seconds())
			if e := b.firstErr.Load(); e != nil {
				log.Printf("%s workload %s threads=%d: first error: %s", name, w, t, *e)
			}
			for _, op := range opNames {
				rep := b.recorders[op].Summarize()
				if rep.Count == 0 {
					continue
				}
				fmt.Fprintf(f, "%s,%s,%d,%.3f,%d,%.1f,%s,%d,%s,%s,%s,%s,%s,%s,%d\n", name, w, t, elapsed.Seconds(), total,
					float64(total)/elapsed.Seconds(), op, rep.Count, us(rep.Mean), us(rep.P50), us(rep.P95), us(rep.P99),
					us(rep.P999), us(rep.Max), b.errors[op].Load())
			}
		}
	}
	return nil
}

func us(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d.Nanoseconds())/1e3) }

func baseProps(records int) *properties.Properties {
	p := properties.NewProperties()
	for k, v := range map[string]string{
		prop.RecordCount:         fmt.Sprint(records),
		prop.FieldCount:          "10",
		prop.FieldLength:         "100",
		prop.ReadAllFields:       "true",
		prop.WriteAllFields:      "true",
		prop.RequestDistribution: "zipfian",
		prop.MeasurementType:     "histogram",
		prop.LogInterval:         "100000",
		prop.Silence:             "true",
	} {
		set(p, k, v)
	}
	return p
}

func clone(p *properties.Properties) *properties.Properties {
	out := properties.NewProperties()
	for _, k := range p.Keys() {
		v, _ := p.Get(k)
		set(out, k, v)
	}
	return out
}

// runPhase runs one go-ycsb phase. A zero duration runs to operationcount.
func runPhase(p *properties.Properties, b *binding, d time.Duration) error {
	measurement.InitMeasure(p)
	creator := ycsb.GetWorkloadCreator("core")
	if creator == nil {
		return errors.New("go-ycsb core workload not registered")
	}
	wl, err := creator.Create(p)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	client.NewClient(p, wl, b).Run(ctx)
	return wl.Close()
}

// openStore opens an embedded store, or starts penguin-storage and connects
// to it over gRPC on loopback.
func openStore(name, dir, storageBin string) (kv.Store, func(), error) {
	if name != "penguin-grpc" {
		s, err := kv.Open(name, kv.DefaultConfig(dir))
		return s, func() {}, err
	}
	p, err := proc.StartStorage(storageBin, filepath.Join(dir, "data"), filepath.Join(dir, "storage.log"))
	if err != nil {
		return nil, nil, err
	}
	conn, err := grpc.NewClient(p.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		p.Kill()
		return nil, nil, err
	}
	return kv.NewRemote(storagepb.NewStorageServiceClient(conn), conn.Close), p.Kill, nil
}

// binding adapts a kv.Store to the go-ycsb DB interface.
type binding struct {
	store     kv.Store
	mu        sync.Mutex
	recorders map[string]*latency.Recorder
	errors    map[string]*atomic.Int64
	firstErr  atomic.Pointer[string]
	canceled  atomic.Int64
}

func (b *binding) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.recorders = map[string]*latency.Recorder{}
	for _, op := range opNames {
		b.recorders[op] = &latency.Recorder{}
	}
	b.errors = map[string]*atomic.Int64{}
	for _, op := range opNames {
		b.errors[op] = &atomic.Int64{}
	}
	b.firstErr.Store(nil)
	b.canceled.Store(0)
}

func (b *binding) total() int64 {
	var n int64
	for _, r := range b.recorders {
		n += r.Summarize().Count
	}
	return n
}

type threadKey struct{}

// threadState holds one latency worker per op type for a client thread.
type threadState struct {
	workers map[string]*latency.Worker
}

func (b *binding) InitThread(ctx context.Context, _, _ int) context.Context {
	b.mu.Lock()
	if b.recorders == nil {
		b.mu.Unlock()
		b.reset()
		b.mu.Lock()
	}
	ts := &threadState{workers: map[string]*latency.Worker{}}
	for op, r := range b.recorders {
		ts.workers[op] = r.NewWorker()
	}
	b.mu.Unlock()
	return context.WithValue(ctx, threadKey{}, ts)
}

func (b *binding) CleanupThread(context.Context) {}

func (b *binding) Close() error { return nil }

// nearDeadline reports whether the run deadline is less than 10ms away. gRPC
// can fail a call with DeadlineExceeded slightly before the context itself
// reports its error.
func nearDeadline(ctx context.Context) bool {
	d, ok := ctx.Deadline()
	return ok && time.Until(d) < 10*time.Millisecond
}

// record adds one operation's latency. An operation cut short because the
// run's deadline passed is neither timed nor counted as an error.
func (b *binding) record(ctx context.Context, op string, start latency.Tick, err error) {
	if err != nil && (ctx.Err() != nil || nearDeadline(ctx)) {
		b.canceled.Add(1)
		return
	}
	if ts, ok := ctx.Value(threadKey{}).(*threadState); ok {
		ts.workers[op].Since(start)
	}
	if err != nil {
		b.errors[op].Add(1)
		msg := err.Error()
		b.firstErr.CompareAndSwap(nil, &msg)
	}
}

func (b *binding) Read(ctx context.Context, _, key string, _ []string) (map[string][]byte, error) {
	t0 := latency.Now()
	v, err := b.store.Get(ctx, []byte(key))
	b.record(ctx, "read", t0, err)
	if err != nil {
		return nil, err
	}
	return decode(v)
}

func (b *binding) Scan(ctx context.Context, _, startKey string, count int, _ []string) ([]map[string][]byte, error) {
	t0 := latency.Now()
	var out []map[string][]byte
	var decodeErr error
	_, err := b.store.ScanFrom(ctx, []byte("user"), []byte(startKey), count, func(_, v []byte) {
		m, err := decode(v)
		if err != nil {
			decodeErr = err
		}
		out = append(out, m)
	})
	if err == nil {
		err = decodeErr
	}
	b.record(ctx, "scan", t0, err)
	return out, err
}

func (b *binding) Update(ctx context.Context, _, key string, values map[string][]byte) error {
	t0 := latency.Now()
	err := b.store.Put(ctx, []byte(key), encode(values))
	b.record(ctx, "update", t0, err)
	return err
}

func (b *binding) Insert(ctx context.Context, _, key string, values map[string][]byte) error {
	t0 := latency.Now()
	err := b.store.Put(ctx, []byte(key), encode(values))
	b.record(ctx, "insert", t0, err)
	return err
}

func (b *binding) Delete(context.Context, string, string) error {
	return errors.New("delete is not used by workloads A-F")
}

// BatchInsert is used by the load phase only.
func (b *binding) BatchInsert(ctx context.Context, _ string, keys []string, values []map[string][]byte) error {
	pairs := make([]kv.Pair, len(keys))
	for i := range keys {
		pairs[i] = kv.Pair{Key: []byte(keys[i]), Value: encode(values[i])}
	}
	t0 := latency.Now()
	err := b.store.Batch(ctx, pairs)
	b.record(ctx, "insert", t0, err)
	return err
}

func (b *binding) BatchRead(ctx context.Context, table string, keys, fields []string) ([]map[string][]byte, error) {
	out := make([]map[string][]byte, len(keys))
	for i, k := range keys {
		m, err := b.Read(ctx, table, k, fields)
		if err != nil {
			return nil, err
		}
		out[i] = m
	}
	return out, nil
}

func (b *binding) BatchUpdate(ctx context.Context, table string, keys []string, values []map[string][]byte) error {
	for i, k := range keys {
		if err := b.Update(ctx, table, k, values[i]); err != nil {
			return err
		}
	}
	return nil
}

func (b *binding) BatchDelete(context.Context, string, []string) error {
	return errors.New("delete is not used by workloads A-F")
}

// encode writes fields sorted by name as uvarint-length-prefixed name/value pairs.
func encode(m map[string][]byte) []byte {
	names := make([]string, 0, len(m))
	size := 0
	for k, v := range m {
		names = append(names, k)
		size += len(k) + len(v) + 2*binary.MaxVarintLen32
	}
	sort.Strings(names)
	out := make([]byte, 0, size)
	for _, k := range names {
		out = binary.AppendUvarint(out, uint64(len(k)))
		out = append(out, k...)
		out = binary.AppendUvarint(out, uint64(len(m[k])))
		out = append(out, m[k]...)
	}
	return out
}

func decode(b []byte) (map[string][]byte, error) {
	m := make(map[string][]byte, 10)
	for len(b) > 0 {
		var parts [2][]byte
		for i := range parts {
			n, w := binary.Uvarint(b)
			if w <= 0 || uint64(len(b)-w) < n {
				return nil, errors.New("corrupt record")
			}
			parts[i] = b[w : w+int(n)]
			b = b[w+int(n):]
		}
		m[string(parts[0])] = parts[1]
	}
	return m, nil
}

// set stores a property; it fails only for malformed values, which would be
// a bug in this file.
func set(p *properties.Properties, k, v string) {
	if _, _, err := p.Set(k, v); err != nil {
		panic(fmt.Sprintf("property %s=%q: %v", k, v, err))
	}
}
