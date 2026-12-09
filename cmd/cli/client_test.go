package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

// frame builds one backend message: type byte, int32 length, payload.
func frame(msgType byte, payload []byte) []byte {
	out := make([]byte, 5, 5+len(payload))
	out[0] = msgType
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)+4))
	return append(out, payload...)
}

// rawHeader builds a message header with an arbitrary length field.
func rawHeader(msgType byte, length int32) []byte {
	out := make([]byte, 5)
	out[0] = msgType
	binary.BigEndian.PutUint32(out[1:], uint32(length))
	return out
}

func TestReadFrame(t *testing.T) {
	tests := []struct {
		name        string
		input       []byte
		wantType    byte
		wantPayload []byte
		wantErr     bool
	}{
		{name: "valid", input: frame('Z', []byte{'I'}), wantType: 'Z', wantPayload: []byte{'I'}},
		{name: "empty payload", input: frame('R', nil), wantType: 'R', wantPayload: []byte{}},
		{name: "zero length", input: rawHeader('D', 0), wantErr: true},
		{name: "length below header size", input: rawHeader('D', 3), wantErr: true},
		{name: "negative length", input: rawHeader('D', -1), wantErr: true},
		{name: "above max frame size", input: rawHeader('D', maxFrameSize+5), wantErr: true},
		{name: "truncated payload", input: append(rawHeader('D', 10), 1, 2), wantErr: true},
		{name: "truncated header", input: []byte{'D', 0, 0}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			typ, payload, err := readFrame(bytes.NewReader(tt.input))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("readFrame: want error, got type %q payload %v", typ, payload)
				}
				return
			}
			if err != nil {
				t.Fatalf("readFrame: %v", err)
			}
			if typ != tt.wantType || !bytes.Equal(payload, tt.wantPayload) {
				t.Fatalf("readFrame = %q %v, want %q %v", typ, payload, tt.wantType, tt.wantPayload)
			}
		})
	}
}

// dataRow builds a DataRow payload; a nil entry encodes SQL NULL.
func dataRow(vals ...[]byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, int16(len(vals)))
	for _, v := range vals {
		if v == nil {
			_ = binary.Write(&b, binary.BigEndian, int32(-1))
			continue
		}
		_ = binary.Write(&b, binary.BigEndian, int32(len(v)))
		b.Write(v)
	}
	return b.Bytes()
}

func TestParseDataRow(t *testing.T) {
	tests := []struct {
		name    string
		payload []byte
		want    []sql.NullString
		wantErr bool
	}{
		{
			name:    "values and null",
			payload: dataRow([]byte("a"), nil, []byte(""), []byte("NULL")),
			want:    []sql.NullString{{String: "a", Valid: true}, {}, {String: "", Valid: true}, {String: "NULL", Valid: true}},
		},
		{name: "negative column count", payload: []byte{0xff, 0xff}, wantErr: true},
		{name: "negative value length", payload: []byte{0, 1, 0xff, 0xff, 0xff, 0xfe}, wantErr: true},
		{name: "value longer than payload", payload: []byte{0, 1, 0, 0, 0, 9, 'a'}, wantErr: true},
		{name: "missing column", payload: []byte{0, 2, 0, 0, 0, 1, 'a'}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDataRow(tt.payload)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseDataRow: want error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseDataRow: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("parseDataRow = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("parseDataRow = %+v, want %+v", got, tt.want)
				}
			}
		})
	}
}

func TestParseRowDescriptionNegativeCount(t *testing.T) {
	if _, err := parseRowDescription([]byte{0xff, 0xff}); err == nil {
		t.Fatal("parseRowDescription: want error for negative field count")
	}
}

// closedPort returns a localhost port with nothing listening on it.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestExecuteQueryConnectFailureReturnsResult(t *testing.T) {
	c := NewPGClient("127.0.0.1", closedPort(t), "", "")
	res, err := c.ExecuteQuery("SELECT 1;")
	if err == nil {
		t.Fatal("ExecuteQuery: want connection error")
	}
	if len(res) != 1 || res[0].Error == nil {
		t.Fatalf("ExecuteQuery: want one result carrying the error, got %+v", res)
	}
}

// rowDesc builds a RowDescription message for text columns with these names.
func rowDesc(names ...string) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, int16(len(names)))
	for _, n := range names {
		b.WriteString(n)
		b.WriteByte(0)
		_ = binary.Write(&b, binary.BigEndian, rowFieldInfo{TypeOID: 25, TypeSize: -1})
	}
	return frame(MsgRowDescription, b.Bytes())
}

func TestExecuteQueryKeepsStatementsApart(t *testing.T) {
	reply := [][]byte{
		rowDesc("id"),
		frame(MsgDataRow, dataRow([]byte("1"))),
		frame(MsgCommandComplete, []byte("SELECT 1\x00")),
		paramStatus("database", "shop"),
		frame(MsgCommandComplete, []byte("USE\x00")),
		rowDesc("name", "email"),
		frame(MsgDataRow, dataRow([]byte("a"), []byte("a@x"))),
		frame(MsgDataRow, dataRow([]byte("b"), nil)),
		frame(MsgCommandComplete, []byte("SELECT 2\x00")),
		frame(MsgErrorResponse, []byte("SERROR\x00C42P01\x00Mno table\x00\x00")),
		frame(MsgReadyForQuery, []byte{'I'}),
	}
	port, done := fakeServer(t, nil, reply)
	c := NewPGClient("127.0.0.1", port, "", "")
	defer func() { c.Close(); <-done }()

	res, err := c.ExecuteQuery("SELECT id FROM a; USE shop; SELECT name, email FROM b; SELECT * FROM missing;")
	if err == nil {
		t.Fatal("want the error from the last statement")
	}
	if len(res) != 4 {
		t.Fatalf("got %d results, want 4: %+v", len(res), res)
	}
	if len(res[0].Columns) != 1 || len(res[0].Rows) != 1 || res[0].CommandTag != "SELECT 1" || res[0].ActiveDatabase != "" {
		t.Errorf("first result = %+v", res[0])
	}
	if res[1].Columns != nil || res[1].CommandTag != "USE" || res[1].ActiveDatabase != "shop" {
		t.Errorf("USE result = %+v", res[1])
	}
	if len(res[2].Columns) != 2 || len(res[2].Rows) != 2 || res[2].CommandTag != "SELECT 2" || res[2].Rows[1][1].Valid {
		t.Errorf("second SELECT result = %+v", res[2])
	}
	if !errors.Is(res[3].Error, err) || res[3].Columns != nil || res[3].Rows != nil {
		t.Errorf("error result = %+v, returned error %v", res[3], err)
	}
}

// stallingServer accepts one connection, completes the startup handshake,
// then reads the query and never answers it.
func stallingServer(t *testing.T) (port int, done <-chan struct{}) {
	t.Helper()
	return fakeServer(t, nil, nil)
}

// paramStatus builds a ParameterStatus message.
func paramStatus(k, v string) []byte {
	return frame(MsgParameterStatus, []byte(k+"\x00"+v+"\x00"))
}

// fakeServer accepts one connection and completes the startup handshake,
// sending params between AuthenticationOk and ReadyForQuery. It then reads
// one query and answers with reply, or never answers if reply is nil.
func fakeServer(t *testing.T, params, reply [][]byte) (port int, done <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer ln.Close()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		var ssl [8]byte
		if _, err := io.ReadFull(conn, ssl[:]); err != nil {
			return
		}
		_, _ = conn.Write([]byte{'N'})

		var lenBuf [4]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return
		}
		startup := make([]byte, binary.BigEndian.Uint32(lenBuf[:])-4)
		if _, err := io.ReadFull(conn, startup); err != nil {
			return
		}
		_, _ = conn.Write(frame(MsgAuth, []byte{0, 0, 0, 0}))
		for _, m := range params {
			_, _ = conn.Write(m)
		}
		_, _ = conn.Write(frame(MsgReadyForQuery, []byte{'I'}))

		if reply != nil {
			var hdr [5]byte
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(hdr[1:])-4)); err != nil {
				return
			}
			for _, m := range reply {
				_, _ = conn.Write(m)
			}
		}

		// Swallow anything else until the client hangs up.
		_, _ = io.Copy(io.Discard, conn)
	}()
	return ln.Addr().(*net.TCPAddr).Port, finished
}

func TestCloseInterruptsRunningQuery(t *testing.T) {
	port, serverDone := stallingServer(t)
	c := NewPGClient("127.0.0.1", port, "", "")
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	type outcome struct {
		res []*QueryResult
		err error
	}
	got := make(chan outcome, 1)
	go func() {
		res, err := c.ExecuteQuery("SELECT * FROM t;")
		got <- outcome{res, err}
	}()

	// Let the query reach the blocking read before closing underneath it.
	time.Sleep(50 * time.Millisecond)
	c.Close()

	select {
	case o := <-got:
		if o.err == nil || len(o.res) == 0 || o.res[len(o.res)-1].Error == nil {
			t.Fatalf("ExecuteQuery after Close = %+v, %v; want a result carrying an error", o.res, o.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecuteQuery did not return after Close")
	}
	<-serverDone
}

func TestActiveDatabaseFollowsServer(t *testing.T) {
	ok := [][]byte{frame(MsgCommandComplete, []byte("OK\x00")), frame(MsgReadyForQuery, []byte{'I'})}
	tests := []struct {
		name        string
		requested   string
		params      [][]byte
		reply       [][]byte
		wantConnect string
		wantQuery   string
	}{
		{
			name:        "missing database is not assumed",
			requested:   "testdb",
			params:      [][]byte{paramStatus("database", "")},
			reply:       ok,
			wantConnect: "",
			wantQuery:   "",
		},
		{
			name:        "no report means no database",
			requested:   "testdb",
			reply:       ok,
			wantConnect: "",
			wantQuery:   "",
		},
		{
			name:        "adopted database is kept",
			requested:   "shop",
			params:      [][]byte{paramStatus("database", "shop")},
			reply:       ok,
			wantConnect: "shop",
			wantQuery:   "shop",
		},
		{
			name:      "USE is taken from the server report",
			requested: "",
			params:    [][]byte{paramStatus("database", "")},
			reply: [][]byte{
				paramStatus("database", "shop"),
				frame(MsgCommandComplete, []byte("USE\x00")),
				frame(MsgReadyForQuery, []byte{'I'}),
			},
			wantConnect: "",
			wantQuery:   "shop",
		},
		{
			name:        "failed USE keeps the current database",
			requested:   "shop",
			params:      [][]byte{paramStatus("database", "shop")},
			reply:       [][]byte{frame(MsgErrorResponse, []byte("SERROR\x00C3D000\x00Mnope\x00\x00")), frame(MsgReadyForQuery, []byte{'I'})},
			wantConnect: "shop",
			wantQuery:   "shop",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			port, done := fakeServer(t, tt.params, tt.reply)
			c := NewPGClient("127.0.0.1", port, "", tt.requested)
			if err := c.Connect(); err != nil {
				t.Fatalf("Connect: %v", err)
			}
			if got := c.ActiveDatabase(); got != tt.wantConnect {
				t.Errorf("after connect = %q, want %q", got, tt.wantConnect)
			}
			results, _ := c.ExecuteQuery("USE shop;")
			if len(results) != 1 {
				t.Fatalf("got %d results, want 1", len(results))
			}
			if res := results[0]; res.ActiveDatabase != tt.wantQuery || c.ActiveDatabase() != tt.wantQuery {
				t.Errorf("after query = %q (client %q), want %q", res.ActiveDatabase, c.ActiveDatabase(), tt.wantQuery)
			}
			c.Close()
			<-done
		})
	}
}

func TestNewPGClientDefaults(t *testing.T) {
	c := NewPGClient("h", 1, "", "")
	if c.user != "penguin" || c.activeDb != "" {
		t.Fatalf("defaults = %q/%q, want penguin and no database", c.user, c.activeDb)
	}
	if got := net.JoinHostPort(c.host, strconv.Itoa(c.port)); got != "h:1" {
		t.Fatalf("addr = %q", got)
	}
}

func TestParseErrorResponse_RichFields(t *testing.T) {
	var payload bytes.Buffer
	writeField := func(tag byte, val string) {
		payload.WriteByte(tag)
		payload.WriteString(val)
		payload.WriteByte(0)
	}
	writeField('S', "ERROR")
	writeField('C', "42601")
	writeField('M', `1:8: [E2001] Syntax Error: expected IDENTIFIER`)
	writeField('D', "  SELECT 42abc FROM users;\n         ^^")
	writeField('H', "check identifier syntax")
	writeField('P', "8")
	payload.WriteByte(0)

	c := NewPGClient("127.0.0.1", 5433, "", "")
	pgErr := c.parseErrorResponse(payload.Bytes())
	if pgErr == nil {
		t.Fatal("expected non-nil *PGError")
	}
	if pgErr.Severity != "ERROR" {
		t.Errorf("Severity = %q, want ERROR", pgErr.Severity)
	}
	if pgErr.Code != "42601" {
		t.Errorf("Code = %q, want 42601", pgErr.Code)
	}
	if pgErr.Message != `1:8: [E2001] Syntax Error: expected IDENTIFIER` {
		t.Errorf("Message = %q", pgErr.Message)
	}
	if pgErr.Detail != "  SELECT 42abc FROM users;\n         ^^" {
		t.Errorf("Detail = %q", pgErr.Detail)
	}
	if pgErr.Hint != "check identifier syntax" {
		t.Errorf("Hint = %q", pgErr.Hint)
	}
	if pgErr.Position != 8 {
		t.Errorf("Position = %d, want 8", pgErr.Position)
	}
}
