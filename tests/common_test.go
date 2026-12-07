package tests

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	storagepb "github.com/makeshift-engineering/penguin-db/gen/go/storage/v1"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/bridge/kv"
	"github.com/makeshift-engineering/penguin-db/internal/rpc/storage_server"
	"github.com/makeshift-engineering/penguin-db/internal/sql/executor"
	"github.com/makeshift-engineering/penguin-db/internal/storage"
	"github.com/makeshift-engineering/penguin-db/internal/wire"
)

// QueryResult captures execution results, row tuples, and error diagnostics returned for a single statement.
type QueryResult struct {
	CommandTag string
	// Rows holds each value in text format, with SQL NULL shown as "NULL".
	Rows [][]string
	// Nulls marks the cells of Rows that are SQL NULL, which tells them apart
	// from the text "NULL". A missing entry means the cell is not NULL.
	Nulls [][]bool
	// Columns holds the name of each result column, when known.
	Columns []string
	// ColumnOIDs holds the type OID of each result column, when known.
	ColumnOIDs []uint32
	Err        error
	// SQLState is the SQLSTATE code of Err, when the server reported one.
	SQLState string
}

// setupIntegrationServer initializes a real LSM Storage Engine, a real gRPC StorageServer daemon,
// and a real RemoteKV store client, booting the wire.Server daemon over a TCP socket.
func setupIntegrationServer(t *testing.T) (net.Conn, string, func()) {
	t.Helper()

	tempDir := t.TempDir()

	opts := storage.DefaultOptions()
	engine, err := storage.NewEngine(tempDir, opts)
	if err != nil {
		t.Fatalf("failed to instantiate storage engine: %v", err)
	}

	grpcLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = engine.Close()
		t.Fatalf("failed to listen on ephemeral gRPC port: %v", err)
	}

	grpcServer := grpc.NewServer()
	storageServer := storage_server.NewStorageServer(engine)
	storagepb.RegisterStorageServiceServer(grpcServer, storageServer)

	go func() {
		_ = grpcServer.Serve(grpcLis)
	}()

	conn, err := grpc.NewClient(grpcLis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		grpcServer.Stop()
		_ = engine.Close()
		t.Fatalf("failed to dial gRPC storage server: %v", err)
	}

	grpcClient := storagepb.NewStorageServiceClient(conn)
	store := kv.NewRemoteKV(grpcClient)

	ctx := context.Background()
	cat, err := catalog.NewCatalog(ctx, store)
	if err != nil {
		_ = conn.Close()
		grpcServer.Stop()
		_ = engine.Close()
		t.Fatalf("failed to load catalog from storage: %v", err)
	}
	exec := executor.New(store, cat)

	pgLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = conn.Close()
		grpcServer.Stop()
		_ = engine.Close()
		t.Fatalf("failed to listen for pgwire connections: %v", err)
	}

	srv := wire.NewServer(pgLis.Addr().String(), exec, cat)
	srvCtx, cancelSrv := context.WithCancel(context.Background())
	go func() {
		_ = srv.Serve(srvCtx, pgLis)
	}()

	clientConn, err := net.Dial("tcp", pgLis.Addr().String())
	if err != nil {
		cancelSrv()
		_ = srv.Close()
		_ = conn.Close()
		grpcServer.Stop()
		_ = engine.Close()
		t.Fatalf("failed to dial wire server TCP socket: %v", err)
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = clientConn.Close()
			cancelSrv()
			_ = srv.Close()
			_ = conn.Close()
			grpcServer.Stop()
			storageServer.Stop()
			_ = engine.Close()
		})
	}
	t.Cleanup(cleanup)

	return clientConn, pgLis.Addr().String(), cleanup
}

// performHandshake performs SSL negotiation decline and initial protocol v3 startup handshake.
func performHandshake(t *testing.T, conn net.Conn) {
	t.Helper()
	if err := handshake(conn); err != nil {
		t.Fatal(err)
	}
}

// handshake is performHandshake returning the error, for use outside the
// test goroutine, where t.Fatal is not allowed.
func handshake(conn net.Conn) error {
	sslReq := []byte{0, 0, 0, 8, 0x04, 0xD2, 0x16, 0x2F}
	if _, err := conn.Write(sslReq); err != nil {
		return fmt.Errorf("failed to transmit SSLRequest header: %w", err)
	}

	var sslResp [1]byte
	if _, err := io.ReadFull(conn, sslResp[:]); err != nil {
		return fmt.Errorf("failed to read SSL negotiation response: %w", err)
	}
	if sslResp[0] != 'N' {
		return fmt.Errorf("expected SSL response 'N', received %c", sslResp[0])
	}

	var payload bytes.Buffer
	var ver [4]byte
	binary.BigEndian.PutUint32(ver[:], wire.ProtocolVersion3)
	payload.Write(ver[:])
	payload.WriteString("user\x00penguin\x00database\x00testdb\x00\x00")

	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(payload.Len()+4))
	if _, err := conn.Write(append(lenBuf[:], payload.Bytes()...)); err != nil {
		return fmt.Errorf("failed to transmit startup message: %w", err)
	}

	for {
		var typeByte [1]byte
		if _, err := io.ReadFull(conn, typeByte[:]); err != nil {
			return fmt.Errorf("failed to read startup response message type: %w", err)
		}
		pLen, err := readInt32Helper(conn)
		if err != nil {
			return fmt.Errorf("failed to read startup packet length: %w", err)
		}
		pData := make([]byte, pLen-4)
		if _, err := io.ReadFull(conn, pData); err != nil {
			return fmt.Errorf("failed to read startup packet payload: %w", err)
		}

		switch typeByte[0] {
		case wire.MessageErrorResponse:
			return fmt.Errorf("startup rejected: %s", errorField(pData, 'M'))
		case wire.MessageReadyForQuery:
			if pData[0] != 'I' {
				return fmt.Errorf("expected ReadyForQuery status 'I', received %c", pData[0])
			}
			return nil
		}
	}
}

// sendQuery formats a simple query wire packet, sends it across the TCP stream, and parses response frames.
func sendQuery(conn net.Conn, sql string) ([]QueryResult, error) {
	var qBuf bytes.Buffer
	qBuf.WriteByte(wire.MessageQuery)
	length := int32(len(sql) + 5)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(length))
	qBuf.Write(lenBuf[:])
	qBuf.WriteString(sql)
	qBuf.WriteByte(0)

	if _, err := conn.Write(qBuf.Bytes()); err != nil {
		return nil, err
	}

	var results []QueryResult
	var currentResult QueryResult

	for {
		var typeByte [1]byte
		if _, err := io.ReadFull(conn, typeByte[:]); err != nil {
			return nil, err
		}
		pLen, err := readInt32Helper(conn)
		if err != nil {
			return nil, err
		}
		pData := make([]byte, pLen-4)
		if _, err := io.ReadFull(conn, pData); err != nil {
			return nil, err
		}

		switch typeByte[0] {
		case wire.MessageCommandComplete:
			currentResult.CommandTag = string(bytes.TrimRight(pData, "\x00"))
			results = append(results, currentResult)
			currentResult = QueryResult{}

		case wire.MessageDataRow:
			r := bytes.NewReader(pData)
			var colCount int16
			binary.Read(r, binary.BigEndian, &colCount)
			row := make([]string, colCount)
			nulls := make([]bool, colCount)
			for i := 0; i < int(colCount); i++ {
				var valLen int32
				binary.Read(r, binary.BigEndian, &valLen)
				if valLen == -1 {
					row[i] = "NULL"
					nulls[i] = true
				} else {
					valBytes := make([]byte, valLen)
					r.Read(valBytes)
					row[i] = string(valBytes)
				}
			}
			currentResult.Rows = append(currentResult.Rows, row)
			currentResult.Nulls = append(currentResult.Nulls, nulls)

		case wire.MessageRowDescription:
			currentResult.Columns, currentResult.ColumnOIDs = rowDescription(pData)

		case wire.MessageErrorResponse:
			currentResult.Err = fmt.Errorf("server error payload: %s", string(pData))
			currentResult.SQLState = errorField(pData, 'C')

		case wire.MessageReadyForQuery:
			if currentResult.Err != nil || currentResult.CommandTag != "" {
				results = append(results, currentResult)
			}
			return results, nil
		}
	}
}

// errorField returns the value of one field of an ErrorResponse payload, which
// is a list of (type byte, NUL terminated string) pairs ending in a NUL byte.
func errorField(payload []byte, field byte) string {
	for len(payload) > 1 && payload[0] != 0 {
		typ := payload[0]
		end := bytes.IndexByte(payload[1:], 0)
		if end < 0 {
			return ""
		}
		if typ == field {
			return string(payload[1 : 1+end])
		}
		payload = payload[end+2:]
	}
	return ""
}

// rowDescription returns the column names and type OIDs of a RowDescription
// payload. Each field is a NUL terminated name followed by 18 bytes: table
// OID, attribute number, type OID, type size, type modifier and format code.
func rowDescription(payload []byte) (names []string, oids []uint32) {
	if len(payload) < 2 {
		return nil, nil
	}
	n := int(binary.BigEndian.Uint16(payload))
	payload = payload[2:]
	for range n {
		end := bytes.IndexByte(payload, 0)
		if end < 0 || len(payload) < end+1+18 {
			break
		}
		names = append(names, string(payload[:end]))
		field := payload[end+1:]
		oids = append(oids, binary.BigEndian.Uint32(field[6:10]))
		payload = field[18:]
	}
	return names, oids
}

func readInt32Helper(r io.Reader) (int32, error) {
	var buf [4]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return 0, err
	}
	return int32(binary.BigEndian.Uint32(buf[:])), nil
}

// SplitSQLStatements splits raw SQL content into semicolon-terminated
// statements. Semicolons inside quoted strings/identifiers and comments are
// ignored, and -- and /* */ comments are stripped from the output.
func SplitSQLStatements(content string) []string {
	var stmts []string
	var cur strings.Builder
	flush := func() {
		if stmt := strings.TrimSpace(cur.String()); stmt != "" {
			stmts = append(stmts, stmt+";")
		}
		cur.Reset()
	}

	for i := 0; i < len(content); i++ {
		c := content[i]
		switch {
		case c == '\'' || c == '"':
			// Copy the quoted section verbatim; a doubled quote is an escape.
			j := i + 1
			for j < len(content) {
				if content[j] == c {
					if j+1 < len(content) && content[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			end := min(j+1, len(content))
			cur.WriteString(content[i:end])
			i = end - 1
		case c == '-' && i+1 < len(content) && content[i+1] == '-':
			// Line comment: skip to (but keep) the newline.
			for i+1 < len(content) && content[i+1] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(content) && content[i+1] == '*':
			end := strings.Index(content[i+2:], "*/")
			if end == -1 {
				i = len(content)
			} else {
				i += 2 + end + 1
			}
			cur.WriteByte(' ')
		case c == '\\' && strings.TrimSpace(cur.String()) == "":
			// A psql meta command such as \c ends at the end of its line (or
			// at a semicolon), so it never swallows the next statement.
			end := strings.IndexAny(content[i:], ";\n")
			if end < 0 {
				end = len(content) - i
			}
			cur.WriteString(content[i : i+end])
			flush()
			i += end
		case c == ';':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return stmts
}

// rewriteMetaCommand turns a psql \c (or \connect) meta command into the
// equivalent USE statement; other statements are returned unchanged.
func rewriteMetaCommand(stmt string) string {
	fields := strings.Fields(stmt)
	if len(fields) >= 2 && (strings.EqualFold(fields[0], "\\c") || strings.EqualFold(fields[0], "\\connect")) {
		return fmt.Sprintf("USE %s;", strings.TrimRight(fields[1], ";"))
	}
	return stmt
}

// loadAndExecuteFixture runs every statement of an SQL fixture from testdata/sql
// against penguin. When ref is not nil each statement also runs on the
// PostgreSQL reference and any difference in outcome is reported.
func loadAndExecuteFixture(t *testing.T, conn net.Conn, ref *pgSession, fixtureName string) {
	t.Helper()

	fixturePath := filepath.Join("testdata", "sql", fixtureName)
	contentBytes, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("failed to read SQL fixture %s: %v", fixturePath, err)
	}

	for _, stmt := range SplitSQLStatements(string(contentBytes)) {
		query := rewriteMetaCommand(stmt)

		got, err := sendQuery(conn, query)
		if err != nil {
			t.Fatalf("fixture %s: network execution failed for statement %q: %v", fixtureName, query, err)
		}
		for _, r := range got {
			if r.Err != nil {
				t.Fatalf("fixture %s: SQL execution error for statement %q: %v", fixtureName, query, r.Err)
			}
		}

		if ref == nil {
			continue
		}
		want, err := ref.exec(query)
		if err != nil {
			t.Fatalf("fixture %s: PostgreSQL reference failed for statement %q: %v", fixtureName, query, err)
		}
		if useDBPattern.MatchString(query) {
			// USE has no PostgreSQL counterpart; the reference reconnects instead.
			if want[0].Err != nil {
				t.Fatalf("fixture %s: PostgreSQL reference could not switch database: %v", fixtureName, want[0].Err)
			}
			continue
		}
		if diff := diffStatement(query, got, want, numericTolerance); diff != "" {
			t.Errorf("fixture %s: statement %q diverges from PostgreSQL\n%s", fixtureName, query, diff)
		}
	}
}

// PostgreSQL reference for differential testing.
//
// Penguin results are compared against a live PostgreSQL server rather than
// against stored expected output. The server is chosen as follows:
//
//  1. PENGUIN_PG_DSN (a postgres:// URL or keyword/value string) names an
//     existing server. CI uses this with a service container.
//  2. Otherwise a throwaway container is started with docker, using the image
//     in PENGUIN_PG_IMAGE or defaultPGImage, and removed when the test binary
//     exits. This step is skipped in -short mode.
//  3. Otherwise comparisons are skipped, or fail if PENGUIN_PG_REQUIRED is set.
const (
	envPGDSN       = "PENGUIN_PG_DSN"
	envPGImage     = "PENGUIN_PG_IMAGE"
	envPGRequired  = "PENGUIN_PG_REQUIRED"
	defaultPGImage = "postgres:18-alpine"

	// refDBPrefix namespaces databases created on the reference, so fixtures
	// never drop a database that already existed on a shared server. Names
	// also get refRunSuffix, see refDBName.
	refDBPrefix = "penguin_ref_"

	// containerLabel marks containers started here. A container leaked by a
	// killed test run can be removed with:
	// docker rm -f $(docker ps -q --filter label=penguin-db.pgref)
	containerLabel = "penguin-db.pgref"
)

// refRunSuffix is unique to this test process, so concurrent runs against one
// shared server never drop or connect to each other's databases.
var refRunSuffix = fmt.Sprintf("_%08x", rand.Uint32())

// refDBName maps a penguin database name to its name on the reference.
func refDBName(name string) string {
	return refDBPrefix + strings.ToLower(name) + refRunSuffix
}

type pgReference struct {
	cfg  *pgconn.Config
	stop func()
}

var (
	pgRefOnce sync.Once
	pgRef     *pgReference
	pgRefErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if pgRef != nil && pgRef.stop != nil {
		pgRef.stop()
	}
	os.Exit(code)
}

// postgresReference returns the shared reference server, provisioning it on
// first use. When none is available it returns nil and the reason, unless
// PENGUIN_PG_REQUIRED is set, in which case the test fails.
func postgresReference(t *testing.T) (*pgReference, string) {
	t.Helper()
	pgRefOnce.Do(func() { pgRef, pgRefErr = provisionPostgres() })
	if pgRefErr != nil {
		if os.Getenv(envPGRequired) != "" {
			t.Fatalf("PostgreSQL reference required by %s but unavailable: %v", envPGRequired, pgRefErr)
		}
		return nil, pgRefErr.Error()
	}
	return pgRef, ""
}

func provisionPostgres() (*pgReference, error) {
	if dsn := os.Getenv(envPGDSN); dsn != "" {
		cfg, err := pgconn.ParseConfig(dsn)
		if err != nil {
			return nil, fmt.Errorf("invalid %s: %w", envPGDSN, err)
		}
		if err := waitForPostgres(cfg, 30*time.Second); err != nil {
			return nil, err
		}
		return &pgReference{cfg: cfg}, nil
	}
	if testing.Short() {
		return nil, fmt.Errorf("-short does not start a PostgreSQL container and %s is not set", envPGDSN)
	}
	return startPostgresContainer()
}

func startPostgresContainer() (*pgReference, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, fmt.Errorf("docker is not installed and %s is not set", envPGDSN)
	}
	image := os.Getenv(envPGImage)
	if image == "" {
		image = defaultPGImage
	}

	// Generous, because the first run may have to pull the image.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	out, err := runDocker(ctx, "run", "--detach", "--rm",
		"--label", containerLabel,
		"--env", "POSTGRES_HOST_AUTH_METHOD=trust",
		"--publish", "127.0.0.1::5432",
		image,
		// Durability does not matter for a throwaway reference; speed does.
		"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off")
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(out)
	stop := func() { _, _ = runDocker(context.Background(), "rm", "--force", id) }

	out, err = runDocker(ctx, "port", id, "5432/tcp")
	if err != nil {
		stop()
		return nil, err
	}
	addr, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	cfg, err := pgconn.ParseConfig("postgres://postgres@" + strings.TrimSpace(addr) + "/postgres?sslmode=disable")
	if err != nil {
		stop()
		return nil, fmt.Errorf("container address %q: %w", addr, err)
	}
	if err := waitForPostgres(cfg, time.Minute); err != nil {
		stop()
		return nil, err
	}
	return &pgReference{cfg: cfg, stop: stop}, nil
}

func runDocker(ctx context.Context, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// waitForPostgres retries connecting until the server accepts connections.
// Errors other than "still starting up" are returned immediately.
func waitForPostgres(cfg *pgconn.Config, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := pgconn.ConnectConfig(ctx, cfg.Copy())
		cancel()
		if err == nil {
			return conn.Close(context.Background())
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code != "57P03" {
			return fmt.Errorf("PostgreSQL reference rejected connection: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("PostgreSQL reference at %s:%d not ready after %s: %w", cfg.Host, cfg.Port, timeout, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func (r *pgReference) connect(database string) (*pgconn.PgConn, error) {
	cfg := r.cfg.Copy()
	cfg.Database = database
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return pgconn.ConnectConfig(ctx, cfg)
}

// pgSession mirrors one penguin client session on the reference server. USE
// switches database by reconnecting, and database names get refDBPrefix.
// Databases it creates are dropped when the test finishes.
type pgSession struct {
	t       *testing.T
	ref     *pgReference
	conn    *pgconn.PgConn
	created []string
}

func (r *pgReference) newSession(t *testing.T) *pgSession {
	t.Helper()
	conn, err := r.connect(r.cfg.Database)
	if err != nil {
		t.Fatalf("failed to connect to PostgreSQL reference: %v", err)
	}
	s := &pgSession{t: t, ref: r, conn: conn}
	t.Cleanup(s.close)
	return s
}

func (s *pgSession) close() {
	// Bounded, so a reference that stops responding cannot hang the package.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = s.conn.Close(ctx)
	if len(s.created) == 0 {
		return
	}
	admin, err := s.ref.connect(s.ref.cfg.Database)
	if err != nil {
		s.t.Logf("PostgreSQL reference cleanup: %v", err)
		return
	}
	defer func() { _ = admin.Close(ctx) }()
	for _, name := range s.created {
		if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgIdent(name)+" WITH (FORCE)").ReadAll(); err != nil {
			s.t.Logf("PostgreSQL reference cleanup of %s: %v", name, err)
		}
	}
}

var (
	useDBPattern   = regexp.MustCompile(`(?i)^\s*USE\s+(\w+)\s*;?\s*$`)
	dbDDLPattern   = regexp.MustCompile(`(?i)^\s*(CREATE|DROP)\s+DATABASE\s+(IF\s+EXISTS\s+)?(\w+)\s*;?\s*$`)
	orderByPattern = regexp.MustCompile(`(?i)\bORDER\s+BY\b`)
)

// exec runs one statement on the reference, translating penguin's database
// level statements into their PostgreSQL equivalents. The error is only set
// for transport failures; SQL errors are returned in the results.
func (s *pgSession) exec(sql string) ([]QueryResult, error) {
	if m := useDBPattern.FindStringSubmatch(sql); m != nil {
		conn, err := s.ref.connect(refDBName(m[1]))
		if err != nil {
			return fromPGResults(nil, err)
		}
		_ = s.conn.Close(context.Background())
		s.conn = conn
		return []QueryResult{{CommandTag: "USE"}}, nil
	}

	created := ""
	if m := dbDDLPattern.FindStringSubmatch(sql); m != nil {
		name := refDBName(m[3])
		if strings.EqualFold(m[1], "CREATE") {
			// C collation orders text by bytes, like penguin does.
			sql = "CREATE DATABASE " + pgIdent(name) + " TEMPLATE template0 ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C'"
			created = name
		} else {
			sql = "DROP DATABASE " + m[2] + pgIdent(name) + " WITH (FORCE)"
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	results, err := fromPGResults(s.conn.Exec(ctx, sql).ReadAll())
	// Track the database unless the server rejected the CREATE. After a
	// transport error the outcome is unknown, so it is tracked too; the
	// cleanup uses DROP DATABASE IF EXISTS and tolerates a missing database.
	if created != "" && (err != nil || len(results) > 0 && results[len(results)-1].Err == nil) {
		s.created = append(s.created, created)
	}
	return results, err
}

// fromPGResults converts pgconn results to the shape sendQuery produces, so
// both sides can be compared directly.
func fromPGResults(results []*pgconn.Result, err error) ([]QueryResult, error) {
	out := make([]QueryResult, 0, len(results)+1)
	for _, r := range results {
		qr := QueryResult{CommandTag: r.CommandTag.String(), Err: r.Err}
		for _, fd := range r.FieldDescriptions {
			qr.Columns = append(qr.Columns, fd.Name)
			qr.ColumnOIDs = append(qr.ColumnOIDs, fd.DataTypeOID)
		}
		for _, row := range r.Rows {
			cells := make([]string, len(row))
			nulls := make([]bool, len(row))
			for i, v := range row {
				if v == nil {
					cells[i] = "NULL"
					nulls[i] = true
				} else {
					cells[i] = string(v)
				}
			}
			qr.Rows = append(qr.Rows, cells)
			qr.Nulls = append(qr.Nulls, nulls)
		}
		out = append(out, qr)
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].Err == nil {
			out = append(out, QueryResult{Err: err})
		}
	}
	for i := range out {
		var pgErr *pgconn.PgError
		if errors.As(out[i].Err, &pgErr) {
			out[i].SQLState = pgErr.Code
		}
	}
	return out, nil
}

func pgIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// numericTolerance is the relative tolerance for values in numeric columns.
// It absorbs representation differences such as numeric "120.00" against
// float "120", or rounding in the last digit, while single precision drift
// (around 1e-8 and up) is still reported.
const numericTolerance = 1e-12

// diffStatement compares penguin's results for one query string with the
// reference results. Values in numeric columns compare by number within the
// relative tolerance tol; everything else compares as exact text. It
// describes the first divergence, or returns "".
func diffStatement(query string, got, want []QueryResult, tol float64) string {
	if len(got) != len(want) {
		return fmt.Sprintf("result count: penguin returned %d, PostgreSQL returned %d", len(got), len(want))
	}
	for i := range want {
		if diff := diffResult(query, got[i], want[i], tol); diff != "" {
			if len(want) > 1 {
				diff = fmt.Sprintf("statement %d: %s", i+1, diff)
			}
			return diff
		}
	}
	return ""
}

func diffResult(query string, got, want QueryResult, tol float64) string {
	switch {
	case got.Err != nil && want.Err != nil:
		if got.SQLState != want.SQLState {
			return fmt.Sprintf("both failed, with different SQLSTATE: penguin %s, PostgreSQL %s\npenguin:    %v\nPostgreSQL: %v",
				got.SQLState, want.SQLState, got.Err, want.Err)
		}
		return ""
	case got.Err != nil:
		return fmt.Sprintf("penguin failed but PostgreSQL succeeded (%s)\npenguin: %v", want.CommandTag, got.Err)
	case want.Err != nil:
		return fmt.Sprintf("PostgreSQL failed with SQLSTATE %s but penguin succeeded (%s)\nPostgreSQL: %v",
			want.SQLState, got.CommandTag, want.Err)
	}
	numeric := numericColumns(want.ColumnOIDs)
	ordered := orderByPattern.MatchString(query)
	if diff := diffRows(comparableRows(got, numeric), comparableRows(want, numeric), ordered, tol); diff != "" {
		return diff
	}
	if diff := diffColumns(got, want); diff != "" {
		return diff
	}
	if got.CommandTag != want.CommandTag {
		return fmt.Sprintf("command tag: penguin %q, PostgreSQL %q", got.CommandTag, want.CommandTag)
	}
	return ""
}

// diffColumns compares the column names and type families of two results.
// Only the family is compared (numeric, string, boolean, timestamp), since
// penguin may pick a different width or precision, such as float8 for an
// average that PostgreSQL returns as numeric. A side that reported no
// columns is not compared.
func diffColumns(got, want QueryResult) string {
	if len(got.Columns) > 0 && len(want.Columns) > 0 && !slices.Equal(got.Columns, want.Columns) {
		return fmt.Sprintf("column names: penguin %q, PostgreSQL %q", got.Columns, want.Columns)
	}
	if len(got.ColumnOIDs) == 0 || len(got.ColumnOIDs) != len(want.ColumnOIDs) {
		return ""
	}
	for i, w := range want.ColumnOIDs {
		g := got.ColumnOIDs[i]
		if typeFamily(g) != typeFamily(w) {
			return fmt.Sprintf("column %d type: penguin %s (OID %d), PostgreSQL %s (OID %d)",
				i+1, typeFamily(g), g, typeFamily(w), w)
		}
	}
	return ""
}

// typeFamily groups type OIDs whose values compare alike.
func typeFamily(oid uint32) string {
	switch oid {
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID,
		pgtype.Float4OID, pgtype.Float8OID, pgtype.NumericOID:
		return "numeric"
	case pgtype.TextOID, pgtype.VarcharOID, pgtype.BPCharOID:
		return "string"
	case pgtype.BoolOID:
		return "boolean"
	case pgtype.TimestampOID:
		return "timestamp"
	default:
		return fmt.Sprintf("other(%d)", oid)
	}
}

// numericColumns marks the columns PostgreSQL reports as numeric. The
// reference decides because it is the oracle, while penguin may type an
// expression column such as an aggregate differently.
func numericColumns(oids []uint32) []bool {
	out := make([]bool, len(oids))
	for i, oid := range oids {
		switch oid {
		case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID,
			pgtype.Float4OID, pgtype.Float8OID, pgtype.NumericOID:
			out[i] = true
		}
	}
	return out
}

// cell is one result value prepared for comparison.
type cell struct {
	text string
	null bool
	// number is set when the value is in a numeric column and parses.
	number bool
	num    float64
}

// comparableRows prepares the rows of r for comparison. numeric marks the
// columns whose values compare by number rather than by text.
func comparableRows(r QueryResult, numeric []bool) [][]cell {
	out := make([][]cell, len(r.Rows))
	for i, row := range r.Rows {
		cells := make([]cell, len(row))
		for j, v := range row {
			c := cell{text: v, null: i < len(r.Nulls) && j < len(r.Nulls[i]) && r.Nulls[i][j]}
			if !c.null && j < len(numeric) && numeric[j] {
				if f, err := strconv.ParseFloat(v, 64); err == nil {
					c.number, c.num = true, f
				}
			}
			cells[j] = c
		}
		out[i] = cells
	}
	return out
}

// compareCells orders two values: NULL first, then numbers by value and text
// by bytes. Values that are equal for the comparison return 0, so sorting
// and matching use the same rule.
func compareCells(a, b cell, tol float64) int {
	switch {
	case a.null || b.null:
		return cmp.Compare(boolRank(b.null), boolRank(a.null))
	case a.text == b.text:
		return 0
	case a.number && b.number:
		if math.Abs(a.num-b.num) <= tol*math.Max(math.Abs(a.num), math.Abs(b.num)) {
			return 0
		}
		return cmp.Compare(a.num, b.num)
	default:
		return strings.Compare(a.text, b.text)
	}
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

func compareRows(a, b []cell, tol float64) int {
	for i := range min(len(a), len(b)) {
		if c := compareCells(a[i], b[i], tol); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}

// diffRows compares result rows. Without ORDER BY the row order is undefined,
// so both sides are sorted with the comparison rule before comparing, which
// keeps duplicate rows significant.
func diffRows(got, want [][]cell, ordered bool, tol float64) string {
	if !ordered {
		got, want = sortedRows(got, tol), sortedRows(want, tol)
	}
	at := firstRowMismatch(got, want, tol)
	if at < 0 {
		return ""
	}
	msg := fmt.Sprintf("rows differ, first at row %d", at+1)
	if ordered && firstRowMismatch(sortedRows(got, tol), sortedRows(want, tol), tol) < 0 {
		msg = "same rows in a different order; the ORDER BY is probably not total, add a tiebreaker column"
	}
	return fmt.Sprintf("%s\npenguin (%d rows):\n%sPostgreSQL (%d rows):\n%s",
		msg, len(got), formatRows(got, at), len(want), formatRows(want, at))
}

func sortedRows(rows [][]cell, tol float64) [][]cell {
	out := slices.Clone(rows)
	slices.SortStableFunc(out, func(a, b []cell) int { return compareRows(a, b, tol) })
	return out
}

func firstRowMismatch(got, want [][]cell, tol float64) int {
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || len(got[i]) != len(want[i]) || compareRows(got[i], want[i], tol) != 0 {
			return i
		}
	}
	return -1
}

// formatRows renders a window of rows around index mark, which is flagged.
// SQL NULL is shown as (null), so it reads differently from the text NULL.
func formatRows(rows [][]cell, mark int) string {
	if len(rows) == 0 {
		return "    (no rows)\n"
	}
	var b strings.Builder
	start := max(0, mark-2)
	end := min(len(rows), start+12)
	if start > 0 {
		fmt.Fprintf(&b, "    ... %d rows before\n", start)
	}
	for i := start; i < end; i++ {
		flag := "  "
		if i == mark {
			flag = "> "
		}
		vals := make([]string, len(rows[i]))
		for j, c := range rows[i] {
			vals[j] = c.text
			if c.null {
				vals[j] = "(null)"
			}
		}
		fmt.Fprintf(&b, "  %s%3d | %s\n", flag, i+1, strings.Join(vals, " | "))
	}
	if end < len(rows) {
		fmt.Fprintf(&b, "    ... %d rows after\n", len(rows)-end)
	}
	return b.String()
}

func TestSplitSQLStatements(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "leading comment does not drop statement",
			in:   "-- accounts\nCREATE TABLE a (id INT PRIMARY KEY);\n-- data\nINSERT INTO a VALUES (1);",
			want: []string{"CREATE TABLE a (id INT PRIMARY KEY);", "INSERT INTO a VALUES (1);"},
		},
		{
			name: "semicolon inside string literal",
			in:   "INSERT INTO t VALUES ('a;b');SELECT 1;",
			want: []string{"INSERT INTO t VALUES ('a;b');", "SELECT 1;"},
		},
		{
			name: "escaped quote inside string literal",
			in:   "INSERT INTO t VALUES ('it''s; fine');",
			want: []string{"INSERT INTO t VALUES ('it''s; fine');"},
		},
		{
			name: "comment markers inside string are kept",
			in:   "INSERT INTO t VALUES ('-- not a comment');",
			want: []string{"INSERT INTO t VALUES ('-- not a comment');"},
		},
		{
			name: "trailing line and block comments",
			in:   "SELECT 1; -- one\n/* two; */ SELECT 2",
			want: []string{"SELECT 1;", "SELECT 2;"},
		},
		{
			name: "psql meta command",
			in:   "\\c test_db;\nSELECT 1;",
			want: []string{"\\c test_db;", "SELECT 1;"},
		},
		{
			name: "psql meta command ends at newline",
			in:   "\\c test_db\nCREATE TABLE t (id INT);",
			want: []string{"\\c test_db;", "CREATE TABLE t (id INT);"},
		},
		{
			name: "psql meta command followed by statement on same line",
			in:   "\\c test_db; SELECT 1;",
			want: []string{"\\c test_db;", "SELECT 1;"},
		},
		{
			name: "psql meta command at end of input",
			in:   "SELECT 1;\r\n\\connect other",
			want: []string{"SELECT 1;", "\\connect other;"},
		},
		{
			name: "only comments and blanks",
			in:   "-- nothing\n\n;  ;\n",
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitSQLStatements(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDiffStatement(t *testing.T) {
	ok := func(tag string, rows ...[]string) []QueryResult {
		return []QueryResult{{CommandTag: tag, Rows: rows}}
	}
	fail := func(state string) []QueryResult {
		return []QueryResult{{Err: errors.New("boom " + state), SQLState: state}}
	}
	// typed sets the column type OIDs of a single result.
	typed := func(r []QueryResult, oids ...uint32) []QueryResult {
		r[0].ColumnOIDs = oids
		return r
	}
	// named sets the column names of a single result.
	named := func(r []QueryResult, names ...string) []QueryResult {
		r[0].Columns = names
		return r
	}
	// nulls marks cells of a single result as SQL NULL.
	nulls := func(r []QueryResult, marks ...[]bool) []QueryResult {
		r[0].Nulls = marks
		return r
	}
	const (
		text    = pgtype.TextOID
		numeric = pgtype.NumericOID
		float8  = pgtype.Float8OID
		int4    = pgtype.Int4OID
	)
	tests := []struct {
		name     string
		query    string
		got      []QueryResult
		want     []QueryResult
		tol      float64 // numericTolerance when zero
		wantDiff string
	}{
		{
			name:  "identical",
			query: "SELECT a FROM t ORDER BY a;",
			got:   ok("SELECT 2", []string{"1"}, []string{"2"}),
			want:  ok("SELECT 2", []string{"1"}, []string{"2"}),
		},
		{
			name:  "row order ignored without order by",
			query: "SELECT a FROM t;",
			got:   ok("SELECT 2", []string{"2"}, []string{"1"}),
			want:  ok("SELECT 2", []string{"1"}, []string{"2"}),
		},
		{
			name:     "row order checked with order by",
			query:    "SELECT a FROM t ORDER BY b;",
			got:      ok("SELECT 2", []string{"2"}, []string{"1"}),
			want:     ok("SELECT 2", []string{"1"}, []string{"2"}),
			wantDiff: "same rows in a different order",
		},
		{
			name:  "numeric representation differences match",
			query: "SELECT a, b FROM t;",
			got:   ok("SELECT 1", []string{"120", "35.421052631578945"}),
			want:  typed(ok("SELECT 1", []string{"120.00", "35.4210526315789474"}), numeric, numeric),
		},
		{
			name:     "single precision drift is reported",
			query:    "SELECT avg(p) FROM t;",
			got:      ok("SELECT 1", []string{"89.43105265968724"}),
			want:     typed(ok("SELECT 1", []string{"89.43105263157895"}), float8),
			wantDiff: "rows differ, first at row 1",
		},
		{
			name:  "single precision drift within a looser tolerance",
			query: "SELECT avg(p) FROM t;",
			got:   ok("SELECT 1", []string{"89.43105265968724"}),
			want:  typed(ok("SELECT 1", []string{"89.43105263157895"}), float8),
			tol:   knownDiffTolerance,
		},
		{
			name:     "looser tolerance still checks text",
			query:    "SELECT name, avg(p) FROM t GROUP BY name;",
			got:      ok("SELECT 1", []string{"b", "89.43105265968724"}),
			want:     typed(ok("SELECT 1", []string{"a", "89.43105263157895"}), text, float8),
			tol:      knownDiffTolerance,
			wantDiff: "rows differ, first at row 1",
		},
		{
			name:     "looser tolerance still checks one sided failure",
			query:    "SELECT avg(p) FROM t;",
			got:      fail("42P01"),
			want:     typed(ok("SELECT 1", []string{"89.43105263157895"}), float8),
			tol:      knownDiffTolerance,
			wantDiff: "penguin failed but PostgreSQL succeeded",
		},
		{
			name:     "numbers in a text column are compared exactly",
			query:    "SELECT code FROM t;",
			got:      ok("SELECT 1", []string{"1"}),
			want:     typed(ok("SELECT 1", []string{"001"}), text),
			wantDiff: "rows differ, first at row 1",
		},
		{
			name:  "unordered numeric rows match by value",
			query: "SELECT a FROM t;",
			got:   ok("SELECT 2", []string{"10"}, []string{"2"}),
			want:  typed(ok("SELECT 2", []string{"02.00"}, []string{"10.00"}), numeric),
		},
		{
			name:     "unordered duplicate rows still count",
			query:    "SELECT a FROM t;",
			got:      ok("SELECT 3", []string{"1"}, []string{"1"}, []string{"2"}),
			want:     typed(ok("SELECT 3", []string{"1"}, []string{"2"}, []string{"2"}), int4),
			wantDiff: "rows differ",
		},
		{
			name:  "SQL NULL matches SQL NULL",
			query: "SELECT a FROM t;",
			got:   nulls(ok("SELECT 1", []string{"NULL"}), []bool{true}),
			want:  nulls(typed(ok("SELECT 1", []string{"NULL"}), text), []bool{true}),
		},
		{
			name:     "SQL NULL differs from the text NULL",
			query:    "SELECT a FROM t;",
			got:      nulls(ok("SELECT 1", []string{"NULL"}), []bool{true}),
			want:     typed(ok("SELECT 1", []string{"NULL"}), text),
			wantDiff: "rows differ, first at row 1",
		},
		{
			name:     "missing row",
			query:    "SELECT a FROM t;",
			got:      ok("SELECT 1", []string{"1"}),
			want:     ok("SELECT 2", []string{"1"}, []string{"2"}),
			wantDiff: "rows differ, first at row 2",
		},
		{
			name:     "text is compared exactly",
			query:    "SELECT a FROM t;",
			got:      ok("SELECT 1", []string{"abc"}),
			want:     ok("SELECT 1", []string{"Abc"}),
			wantDiff: "rows differ",
		},
		{
			name:     "command tag",
			query:    "UPDATE t SET a = 1;",
			got:      ok("UPDATE 1"),
			want:     ok("UPDATE 2"),
			wantDiff: `command tag: penguin "UPDATE 1", PostgreSQL "UPDATE 2"`,
		},
		{
			name:  "same SQLSTATE",
			query: "SELECT * FROM missing;",
			got:   fail("42P01"),
			want:  fail("42P01"),
		},
		{
			name:     "different SQLSTATE",
			query:    "SELECT * FROM missing;",
			got:      fail("42601"),
			want:     fail("42P01"),
			wantDiff: "different SQLSTATE: penguin 42601, PostgreSQL 42P01",
		},
		{
			name:     "only penguin fails",
			query:    "SELECT 1;",
			got:      fail("XX000"),
			want:     ok("SELECT 1", []string{"1"}),
			wantDiff: "penguin failed but PostgreSQL succeeded",
		},
		{
			name:     "only PostgreSQL fails",
			query:    "SELECT 1 / 0;",
			got:      ok("SELECT 1", []string{"0"}),
			want:     fail("22012"),
			wantDiff: "PostgreSQL failed with SQLSTATE 22012 but penguin succeeded",
		},
		{
			name:     "column names",
			query:    "SELECT count(*) FROM t;",
			got:      named(ok("SELECT 1", []string{"1"}), "COUNT"),
			want:     named(ok("SELECT 1", []string{"1"}), "count"),
			wantDiff: `column names: penguin ["COUNT"], PostgreSQL ["count"]`,
		},
		{
			name:  "column type width may differ within a family",
			query: "SELECT avg(a) FROM t;",
			got:   typed(ok("SELECT 1", []string{"1.5"}), float8),
			want:  typed(ok("SELECT 1", []string{"1.5"}), numeric),
		},
		{
			name:     "column type family must match",
			query:    "SELECT a FROM t;",
			got:      typed(ok("SELECT 1", []string{"1"}), text),
			want:     typed(ok("SELECT 1", []string{"1"}), int4),
			wantDiff: "column 1 type: penguin string (OID 25), PostgreSQL numeric (OID 23)",
		},
		{
			name:     "result count",
			query:    "SELECT 1; SELECT 2;",
			got:      ok("SELECT 1", []string{"1"}),
			want:     append(ok("SELECT 1", []string{"1"}), ok("SELECT 1", []string{"2"})...),
			wantDiff: "result count: penguin returned 1, PostgreSQL returned 2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tol := tc.tol
			if tol == 0 {
				tol = numericTolerance
			}
			diff := diffStatement(tc.query, tc.got, tc.want, tol)
			if tc.wantDiff == "" && diff != "" {
				t.Fatalf("expected no difference, got:\n%s", diff)
			}
			if !strings.Contains(diff, tc.wantDiff) || (tc.wantDiff != "" && diff == "") {
				t.Fatalf("expected difference containing %q, got:\n%s", tc.wantDiff, diff)
			}
		})
	}
}

func TestRewriteMetaCommand(t *testing.T) {
	tests := map[string]string{
		`\c test_db;`:          "USE test_db;",
		`\connect other`:       "USE other;",
		"SELECT 1;":            "SELECT 1;",
		`\c`:                   `\c`,
		"CREATE DATABASE a_b;": "CREATE DATABASE a_b;",
	}
	for in, want := range tests {
		if got := rewriteMetaCommand(in); got != want {
			t.Errorf("rewriteMetaCommand(%q) = %q, want %q", in, got, want)
		}
	}
}
