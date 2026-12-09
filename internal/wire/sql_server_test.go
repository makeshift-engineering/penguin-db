package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/sql/executor"
)

type mockListener struct {
	acceptCount int32
	closed      chan struct{}
}

func newMockListener() *mockListener {
	return &mockListener{
		closed: make(chan struct{}),
	}
}

func (m *mockListener) Accept() (net.Conn, error) {
	count := atomic.AddInt32(&m.acceptCount, 1)
	if count <= 3 {
		// Return temporary error
		return nil, errors.New("temporary accept error")
	}
	<-m.closed
	return nil, net.ErrClosed
}

func (m *mockListener) Close() error {
	select {
	case <-m.closed:
	default:
		close(m.closed)
	}
	return nil
}

func (m *mockListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5432}
}

func TestServer_Serve_BackoffAndShutdown(t *testing.T) {
	s := NewServer("127.0.0.1:0", nil, nil)
	l := newMockListener()

	ctx, cancel := context.WithCancel(context.Background())

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Serve(ctx, l)
	}()

	// Wait for a few accept attempts with backoff
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("expected nil error on shutdown, got %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Serve did not exit within timeout")
	}

	count := atomic.LoadInt32(&l.acceptCount)
	if count < 3 {
		t.Errorf("expected at least 3 accept attempts, got %d", count)
	}
}

func TestServer_HandleConnection_InvalidFrameLengthDoesNotPanic(t *testing.T) {
	s := NewServer("127.0.0.1:0", nil, nil)

	// Invalid startup length (< 8)
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleConnection(context.Background(), serverConn)
	}()

	var buf [4]byte
	binary.BigEndian.PutUint32(buf[0:4], 2) // length < 8
	_, _ = clientConn.Write(buf[:])

	// Drain any ErrorResponse from server and wait for handler exit
	readBuf := make([]byte, 256)
	_ = clientConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	n, _ := clientConn.Read(readBuf)
	_ = clientConn.Close()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("handleConnection did not exit after invalid startup length")
	}
	if n == 0 || readBuf[0] != MessageErrorResponse {
		t.Errorf("expected ErrorResponse packet, got %d bytes (%v)", n, readBuf[:n])
	}
}

// startTestServer runs a Server without an executor on a loopback port. It
// is enough for protocol paths that never plan a statement.
func startTestServer(t *testing.T) (addr string, stop func()) {
	t.Helper()
	return startTestServerWith(t, nil, nil)
}

// startTestServerWith is startTestServer with an executor and catalog, for
// statements that need no storage, such as USE.
func startTestServerWith(t *testing.T, exec *executor.Executor, cat *catalog.Catalog) (addr string, stop func()) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := NewServer(l.Addr().String(), exec, cat)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(ctx, l)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("Serve did not return after cancel")
			}
		})
	}
	t.Cleanup(stop)
	return l.Addr().String(), stop
}

type testMsg struct {
	typ  byte
	body []byte
}

func dialTest(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return conn
}

func writeStartupFrame(t *testing.T, conn net.Conn, code int32, body []byte) {
	t.Helper()
	frame := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(frame[0:4], uint32(8+len(body)))
	binary.BigEndian.PutUint32(frame[4:8], uint32(code))
	if _, err := conn.Write(append(frame, body...)); err != nil {
		t.Fatalf("write startup frame: %v", err)
	}
}

func writeFrontendMsg(t *testing.T, conn net.Conn, typ byte, body []byte) {
	t.Helper()
	frame := []byte{typ, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(frame[1:5], uint32(4+len(body)))
	if _, err := conn.Write(append(frame, body...)); err != nil {
		t.Fatalf("write %q message: %v", typ, err)
	}
}

func readBackendMsg(t *testing.T, conn net.Conn) testMsg {
	t.Helper()
	var hdr [5]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		t.Fatalf("read message header: %v", err)
	}
	body := make([]byte, binary.BigEndian.Uint32(hdr[1:5])-4)
	if _, err := io.ReadFull(conn, body); err != nil {
		t.Fatalf("read message body: %v", err)
	}
	return testMsg{typ: hdr[0], body: body}
}

// readUntilReady reads backend messages up to and including ReadyForQuery.
func readUntilReady(t *testing.T, conn net.Conn) []testMsg {
	t.Helper()
	var msgs []testMsg
	for {
		m := readBackendMsg(t, conn)
		msgs = append(msgs, m)
		if m.typ == MessageReadyForQuery {
			return msgs
		}
	}
}

func msgTypes(msgs []testMsg) string {
	b := make([]byte, len(msgs))
	for i, m := range msgs {
		b[i] = m.typ
	}
	return string(b)
}

func startupParams(pairs ...string) []byte {
	var b bytes.Buffer
	for _, s := range pairs {
		b.WriteString(s)
		b.WriteByte(0)
	}
	b.WriteByte(0)
	return b.Bytes()
}

func startSession(t *testing.T, conn net.Conn) {
	t.Helper()
	writeStartupFrame(t, conn, ProtocolVersion3, startupParams("user", "u", "database", "nope"))
	if got := msgTypes(readUntilReady(t, conn)); got[0] != MessageAuth {
		t.Fatalf("expected AuthenticationOk first, got %q", got)
	}
}

func errorFieldValue(body []byte, field byte) string {
	for len(body) > 1 && body[0] != 0 {
		end := bytes.IndexByte(body[1:], 0)
		if end < 0 {
			return ""
		}
		if body[0] == field {
			return string(body[1 : 1+end])
		}
		body = body[end+2:]
	}
	return ""
}

func TestServer_Handshake(t *testing.T) {
	addr, _ := startTestServer(t)

	t.Run("declines GSSAPI and SSL encryption", func(t *testing.T) {
		conn := dialTest(t, addr)
		for _, code := range []int32{GSSENCRequestCode, SSLRequestCode} {
			writeStartupFrame(t, conn, code, nil)
			var resp [1]byte
			if _, err := io.ReadFull(conn, resp[:]); err != nil || resp[0] != 'N' {
				t.Fatalf("request %d: expected 'N', got %q (%v)", code, resp[0], err)
			}
		}
		startSession(t, conn)
	})

	t.Run("cancel request closes without a reply", func(t *testing.T) {
		conn := dialTest(t, addr)
		writeStartupFrame(t, conn, CancelRequestCode, []byte{0, 0, 0, 1, 0, 0, 0, 2})
		n, err := conn.Read(make([]byte, 16))
		if n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("expected the server to close the connection, got %d bytes and %v", n, err)
		}
	})

	t.Run("newer minor version is negotiated down", func(t *testing.T) {
		conn := dialTest(t, addr)
		writeStartupFrame(t, conn, ProtocolVersion3|2, startupParams("user", "u", "_pq_.some_option", "x"))
		msgs := readUntilReady(t, conn)
		if len(msgs) < 2 || msgs[0].typ != MessageNegotiateProto || msgs[1].typ != MessageAuth {
			t.Fatalf("expected NegotiateProtocolVersion then AuthenticationOk, got %q", msgTypes(msgs))
		}
		body := msgs[0].body
		if v := int32(binary.BigEndian.Uint32(body[0:4])); v != ProtocolVersion3 {
			t.Errorf("expected newest version %d, got %d", ProtocolVersion3, v)
		}
		if n := binary.BigEndian.Uint32(body[4:8]); n != 1 || string(bytes.TrimRight(body[8:], "\x00")) != "_pq_.some_option" {
			t.Errorf("expected _pq_.some_option to be reported as unrecognised, got %q", body[4:])
		}
	})

	t.Run("unknown major version is rejected", func(t *testing.T) {
		conn := dialTest(t, addr)
		writeStartupFrame(t, conn, 4<<16, startupParams("user", "u"))
		if m := readBackendMsg(t, conn); m.typ != MessageErrorResponse || errorFieldValue(m.body, 'S') != "FATAL" {
			t.Fatalf("expected a FATAL ErrorResponse, got %q %q", m.typ, m.body)
		}
	})
}

// paramValue returns the value of the ParameterStatus named key in msgs, and
// whether one was sent.
func paramValue(msgs []testMsg, key string) (string, bool) {
	for _, m := range msgs {
		if m.typ != MessageParameterStatus {
			continue
		}
		parts := bytes.SplitN(m.body, []byte{0}, 3)
		if len(parts) >= 2 && string(parts[0]) == key {
			return string(parts[1]), true
		}
	}
	return "", false
}

func TestServer_ReportsActiveDatabase(t *testing.T) {
	cat := catalog.NewEmptyCatalog()
	cat.ApplyCreateDatabase(&catalog.DatabaseMeta{Name: "shop"})
	cat.ApplyCreateDatabase(&catalog.DatabaseMeta{Name: "other"})
	addr, _ := startTestServerWith(t, executor.New(nil, cat), cat)

	for _, tt := range []struct{ requested, want string }{
		{"shop", "shop"},
		{"testdb", ""},
		{"", ""},
	} {
		t.Run("startup database "+tt.requested, func(t *testing.T) {
			conn := dialTest(t, addr)
			writeStartupFrame(t, conn, ProtocolVersion3, startupParams("user", "u", "database", tt.requested))
			got, ok := paramValue(readUntilReady(t, conn), ParamDatabase)
			if !ok || got != tt.want {
				t.Fatalf("reported database = %q (sent %v), want %q", got, ok, tt.want)
			}
		})
	}

	t.Run("USE reports the new database once", func(t *testing.T) {
		conn := dialTest(t, addr)
		writeStartupFrame(t, conn, ProtocolVersion3, startupParams("user", "u", "database", "shop"))
		readUntilReady(t, conn)

		writeFrontendMsg(t, conn, MessageQuery, append([]byte("USE other;"), 0))
		msgs := readUntilReady(t, conn)
		if got, ok := paramValue(msgs, ParamDatabase); !ok || got != "other" {
			t.Fatalf("USE other: reported %q (sent %v), messages %q", got, ok, msgTypes(msgs))
		}

		// Re-selecting the current database and a failed USE change nothing.
		for _, q := range []string{"USE other;", "USE missing;"} {
			writeFrontendMsg(t, conn, MessageQuery, append([]byte(q), 0))
			msgs := readUntilReady(t, conn)
			if got, ok := paramValue(msgs, ParamDatabase); ok {
				t.Errorf("%s: unexpected report %q, messages %q", q, got, msgTypes(msgs))
			}
		}
	})

	t.Run("DROP DATABASE of the active one reports none", func(t *testing.T) {
		dropCat := catalog.NewEmptyCatalog()
		dropCat.ApplyCreateDatabase(&catalog.DatabaseMeta{Name: "shop"})
		dropCat.ApplyCreateDatabase(&catalog.DatabaseMeta{Name: "other"})
		dropAddr, _ := startTestServerWith(t, executor.New(failingKV{}, dropCat), dropCat)
		conn := dialTest(t, dropAddr)
		writeStartupFrame(t, conn, ProtocolVersion3, startupParams("user", "u", "database", "shop"))
		readUntilReady(t, conn)

		// Dropping another database leaves the active one alone.
		writeFrontendMsg(t, conn, MessageQuery, append([]byte("DROP DATABASE other;"), 0))
		msgs := readUntilReady(t, conn)
		if got, ok := paramValue(msgs, ParamDatabase); ok {
			t.Errorf("DROP DATABASE other: unexpected report %q, messages %q", got, msgTypes(msgs))
		}

		writeFrontendMsg(t, conn, MessageQuery, append([]byte("DROP DATABASE shop;"), 0))
		msgs = readUntilReady(t, conn)
		if got, ok := paramValue(msgs, ParamDatabase); !ok || got != "" {
			t.Fatalf("DROP DATABASE shop: reported %q (sent %v), messages %q", got, ok, msgTypes(msgs))
		}
	})
}

func TestServer_QueryCycle(t *testing.T) {
	addr, _ := startTestServer(t)
	conn := dialTest(t, addr)
	startSession(t, conn)

	t.Run("empty queries get EmptyQueryResponse", func(t *testing.T) {
		// pgx's Ping sends "-- ping", so this must not be an error.
		for _, q := range []string{"", "   ", "-- ping", "/* nothing */", ";", " ; ;"} {
			writeFrontendMsg(t, conn, MessageQuery, append([]byte(q), 0))
			if got := msgTypes(readUntilReady(t, conn)); got != "IZ" {
				t.Errorf("query %q: expected EmptyQueryResponse then ReadyForQuery, got %q", q, got)
			}
		}
	})

	t.Run("extended protocol errors once and waits for Sync", func(t *testing.T) {
		writeFrontendMsg(t, conn, 'P', []byte("\x00SELECT 1\x00\x00\x00"))
		writeFrontendMsg(t, conn, 'B', []byte("\x00\x00\x00\x00\x00\x00\x00\x00"))
		writeFrontendMsg(t, conn, 'D', []byte("P\x00"))
		writeFrontendMsg(t, conn, 'E', []byte("\x00\x00\x00\x00\x00"))
		// A simple query before the Sync is skipped too, as in PostgreSQL.
		writeFrontendMsg(t, conn, MessageQuery, []byte("\x00"))
		writeFrontendMsg(t, conn, MessageSync, nil)
		msgs := readUntilReady(t, conn)
		if got := msgTypes(msgs); got != "EZ" {
			t.Fatalf("expected one ErrorResponse and one ReadyForQuery, got %q", got)
		}
		if code := errorFieldValue(msgs[0].body, 'C'); code != "0A000" {
			t.Errorf("expected SQLSTATE 0A000, got %q", code)
		}

		// The session is usable again after the Sync.
		writeFrontendMsg(t, conn, MessageQuery, []byte("\x00"))
		if got := msgTypes(readUntilReady(t, conn)); got != "IZ" {
			t.Errorf("expected the session to recover after Sync, got %q", got)
		}
	})

	t.Run("lone Sync gets ReadyForQuery", func(t *testing.T) {
		writeFrontendMsg(t, conn, MessageSync, nil)
		if got := msgTypes(readUntilReady(t, conn)); got != "Z" {
			t.Errorf("expected only ReadyForQuery, got %q", got)
		}
	})
}

func TestServer_ShutdownClosesClientConnections(t *testing.T) {
	addr, stop := startTestServer(t)
	conn := dialTest(t, addr)
	startSession(t, conn)

	stop()
	n, err := conn.Read(make([]byte, 16))
	if n != 0 || err == nil {
		t.Fatalf("expected the connection to be closed on shutdown, got %d bytes and %v", n, err)
	}
}

func TestFormatColumnValue_Floats(t *testing.T) {
	tests := []struct {
		in   any
		want string
	}{
		{float64(1.5), "1.5"},
		{float64(120), "120"},
		{float64(0), "0"},
		{float64(123456789012345), "123456789012345"},
		{float64(1e15), "1e+15"},
		{float64(0.0001), "0.0001"},
		{float64(0.00001), "1e-05"},
		{float64(-2.5e-7), "-2.5e-07"},
		{float32(123456), "123456"},
		{float32(1234567), "1.234567e+06"},
		{float32(21.5), "21.5"},
		{math.Inf(1), "Infinity"},
		{math.Inf(-1), "-Infinity"},
		{math.NaN(), "NaN"},
		{float32(math.Inf(1)), "Infinity"},
	}
	for _, tc := range tests {
		got, isNull := FormatColumnValue(tc.in)
		if isNull || string(got) != tc.want {
			t.Errorf("FormatColumnValue(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
