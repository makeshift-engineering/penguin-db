package main

import (
	"bytes"
	"encoding/binary"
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
		want    []string
		wantErr bool
	}{
		{name: "values and null", payload: dataRow([]byte("a"), nil, []byte("")), want: []string{"a", "NULL", ""}},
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
					t.Fatalf("parseDataRow: want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseDataRow: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("parseDataRow = %q, want %q", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("parseDataRow = %q, want %q", got, tt.want)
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
	if res == nil || res.Error == nil {
		t.Fatalf("ExecuteQuery: want non-nil result carrying the error, got %+v", res)
	}
}

// stallingServer accepts one connection, completes the startup handshake,
// then reads the query and never answers it.
func stallingServer(t *testing.T) (port int, done <-chan struct{}) {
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
		_, _ = conn.Write(frame(MsgReadyForQuery, []byte{'I'}))

		// Swallow the query and anything after it until the client hangs up.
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
		res *QueryResult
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
		if o.err == nil || o.res == nil || o.res.Error == nil {
			t.Fatalf("ExecuteQuery after Close = %+v, %v; want a result carrying an error", o.res, o.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecuteQuery did not return after Close")
	}
	<-serverDone
}

func TestNewPGClientDefaults(t *testing.T) {
	c := NewPGClient("h", 1, "", "")
	if c.user != "penguin" || c.activeDb != "testdb" {
		t.Fatalf("defaults = %q/%q, want penguin/testdb", c.user, c.activeDb)
	}
	if got := net.JoinHostPort(c.host, strconv.Itoa(c.port)); got != "h:1" {
		t.Fatalf("addr = %q", got)
	}
}
