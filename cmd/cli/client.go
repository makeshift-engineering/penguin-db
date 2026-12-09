package main

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PostgreSQL Wire Protocol Constants
const (
	ProtocolVersion3 = 196608
	SSLRequestCode   = 80877103
)

const (
	MsgQuery     byte = 'Q'
	MsgTerminate byte = 'X'
)

const (
	MsgAuth            byte = 'R'
	MsgParameterStatus byte = 'S'
	MsgReadyForQuery   byte = 'Z'
	MsgRowDescription  byte = 'T'
	MsgDataRow         byte = 'D'
	MsgCommandComplete byte = 'C'
	MsgErrorResponse   byte = 'E'
)

// ColumnHeader metadata for query result column headers.
type ColumnHeader struct {
	Name    string
	TypeOID int32
	Size    int16
}

// PGError represents a structured PostgreSQL ErrorResponse returned by the
// SQL Gateway, preserving SQLSTATE, diagnostic message, source snippet/carets,
// hint, and 1-based character position.
type PGError struct {
	Severity string
	Code     string
	Message  string
	Detail   string
	Hint     string
	Position int
}

func (e *PGError) Error() string {
	var parts []string
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if e.Code != "" {
		parts = append(parts, fmt.Sprintf("(code %s)", e.Code))
	}
	if e.Severity != "" {
		parts = append(parts, fmt.Sprintf("[%s]", e.Severity))
	}
	if len(parts) == 0 {
		return "unknown database error"
	}
	return strings.Join(parts, " ")
}

// QueryResult is the outcome of one statement. A cell whose Valid is false
// is SQL NULL, which is different from the text NULL.
type QueryResult struct {
	Columns        []ColumnHeader
	Rows           [][]sql.NullString
	CommandTag     string
	RowsAffected   int64
	ExecutionTime  time.Duration
	ActiveDatabase string
	Error          error
}

// maxFrameSize caps the payload length accepted from the server, so a corrupt
// or hostile length field cannot trigger an unbounded allocation.
const maxFrameSize = 64 << 20

// PGClient manages TCP connection and wire protocol communication with PenguinDB SQL Gateway.
type PGClient struct {
	// execMu serializes Connect and ExecuteQuery so only one exchange uses the
	// socket at a time. It also guards activeDb and serverVer.
	execMu sync.Mutex

	// connMu guards conn. It is never held across network I/O, so Close can
	// interrupt a running query without waiting for it to finish.
	connMu sync.Mutex
	conn   net.Conn

	host string
	port int
	user string
	// activeDb starts as the requested database and is sent at startup. After
	// that it only holds what the server reports, empty when none is in use.
	activeDb  string
	serverVer string
}

// paramDatabase is the ParameterStatus key the gateway uses to report the
// session's active database.
const paramDatabase = "database"

// NewPGClient initializes a new PGClient instance. database may be empty to
// connect without selecting one.
func NewPGClient(host string, port int, user, database string) *PGClient {
	if user == "" {
		user = "penguin"
	}
	return &PGClient{
		host:     host,
		port:     port,
		user:     user,
		activeDb: database,
	}
}

// Connect dials the Gateway TCP socket and completes the PostgreSQL wire protocol v3 handshake.
func (c *PGClient) Connect() error {
	c.execMu.Lock()
	defer c.execMu.Unlock()
	_, err := c.connect()
	return err
}

// ActiveDatabase returns the database the server last reported for this
// session, empty when none is selected.
func (c *PGClient) ActiveDatabase() string {
	c.execMu.Lock()
	defer c.execMu.Unlock()
	return c.activeDb
}

// connect dials and handshakes a new connection, then publishes it as c.conn.
// The caller must hold execMu.
func (c *PGClient) connect() (net.Conn, error) {
	addr := net.JoinHostPort(c.host, strconv.Itoa(c.port))
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("connection failed to %s: %w", addr, err)
	}
	if err := c.handshake(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}

	c.connMu.Lock()
	old := c.conn
	c.conn = conn
	c.connMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return conn, nil
}

// handshake runs the SSL negotiation and startup exchange on a fresh socket.
// The caller must hold execMu and closes conn if this returns an error.
func (c *PGClient) handshake(conn net.Conn) error {
	// Enforce 30-second deadline for full startup handshake
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	// 1. Send SSLRequest (decline SSL fallback)
	sslReq := []byte{0, 0, 0, 8, 0x04, 0xD2, 0x16, 0x2F}
	if _, err := conn.Write(sslReq); err != nil {
		return fmt.Errorf("SSLRequest write failed: %w", err)
	}

	var sslResp [1]byte
	if _, err := io.ReadFull(conn, sslResp[:]); err != nil {
		return fmt.Errorf("SSL response read failed: %w", err)
	}

	// 2. Send StartupMessage as a single frame: int32 length, int32 protocol
	// version, null-terminated key/value pairs, then a final terminator.
	var payload bytes.Buffer
	var ver [4]byte
	binary.BigEndian.PutUint32(ver[:], ProtocolVersion3)
	payload.Write(ver[:])
	fmt.Fprintf(&payload, "user\x00%s\x00database\x00%s\x00\x00", c.user, c.activeDb)

	startup := make([]byte, 4, 4+payload.Len())
	binary.BigEndian.PutUint32(startup, uint32(payload.Len()+4))
	startup = append(startup, payload.Bytes()...)
	if _, err := conn.Write(startup); err != nil {
		return fmt.Errorf("StartupMessage write failed: %w", err)
	}

	// 3. Read Authentication & ReadyForQuery packet stream. The server reports
	// the database it adopted; if it does not, none is in use. activeDb keeps
	// the request until the handshake succeeds, so a retry asks for it again.
	adopted := ""
	for {
		msgType, pData, err := readFrame(conn)
		if err != nil {
			return fmt.Errorf("handshake stream read error: %w", err)
		}

		switch msgType {
		case MsgAuth:
			// Trust Auth Success
		case MsgParameterStatus:
			r := bytes.NewReader(pData)
			k, _ := readCString(r)
			v, _ := readCString(r)
			switch k {
			case "server_version":
				c.serverVer = v
			case paramDatabase:
				adopted = v
			}
		case MsgErrorResponse:
			return fmt.Errorf("handshake rejected: %s", c.parseErrorResponse(pData).Error())
		case MsgReadyForQuery:
			// Reset socket deadline for interactive operations
			_ = conn.SetDeadline(time.Time{})
			c.activeDb = adopted
			return nil
		}
	}
}

// Close sends MsgTerminate packet and closes TCP connection cleanly. It is
// safe to call while ExecuteQuery runs on another goroutine: closing the
// socket makes that query fail with a network error instead of blocking.
func (c *PGClient) Close() {
	c.connMu.Lock()
	conn := c.conn
	c.conn = nil
	c.connMu.Unlock()
	if conn != nil {
		termMsg := []byte{MsgTerminate, 0, 0, 0, 4}
		_, _ = conn.Write(termMsg)
		_ = conn.Close()
	}
}

// dropConn discards a connection that failed mid-exchange. It clears c.conn
// only if it still points at conn, since Close may already have replaced it.
func (c *PGClient) dropConn(conn net.Conn) {
	c.connMu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.connMu.Unlock()
	_ = conn.Close()
}

// ExecuteQuery sends a SQL string over wire protocol and reads query output
// frames. The gateway answers each statement in turn, so the result holds one
// entry per statement that ran, in order. It stops at the first error, which
// is the last entry. The returned slice is never empty; on failure its last
// entry's Error matches the returned error.
func (c *PGClient) ExecuteQuery(query string) ([]*QueryResult, error) {
	c.execMu.Lock()
	defer c.execMu.Unlock()

	var results []*QueryResult
	cur := &QueryResult{}
	stmtStart := time.Now()
	// finish closes the current statement and starts the next one.
	finish := func() {
		cur.ExecutionTime = time.Since(stmtStart)
		cur.ActiveDatabase = c.activeDb
		results = append(results, cur)
		cur = &QueryResult{}
		stmtStart = time.Now()
	}
	fail := func(err error) ([]*QueryResult, error) {
		cur.Error = err
		finish()
		return results, err
	}

	c.connMu.Lock()
	conn := c.conn
	c.connMu.Unlock()
	if conn == nil {
		var err error
		if conn, err = c.connect(); err != nil {
			return fail(err)
		}
	}

	// Set 60-second timeout for query execution
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	// Send MsgQuery ('Q') packet
	var qBuf bytes.Buffer
	qBuf.WriteByte(MsgQuery)
	length := int32(len(query) + 5)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(length))
	qBuf.Write(lenBuf[:])
	qBuf.WriteString(query)
	qBuf.WriteByte(0)

	stmtStart = time.Now()
	if _, err := conn.Write(qBuf.Bytes()); err != nil {
		c.dropConn(conn)
		return fail(fmt.Errorf("network write error: %w", err))
	}

	for {
		msgType, pData, err := readFrame(conn)
		if err != nil {
			c.dropConn(conn)
			return fail(fmt.Errorf("network connection lost: %w", err))
		}

		switch msgType {
		case MsgRowDescription:
			// The frame was read in full, so a bad payload is reported and the
			// stream keeps going until ReadyForQuery.
			cols, err := parseRowDescription(pData)
			if err != nil {
				cur.Error = fmt.Errorf("malformed RowDescription: %w", err)
				continue
			}
			cur.Columns = cols

		case MsgDataRow:
			row, err := parseDataRow(pData)
			if err != nil {
				cur.Error = fmt.Errorf("malformed DataRow: %w", err)
				continue
			}
			cur.Rows = append(cur.Rows, row)

		case MsgCommandComplete:
			cur.CommandTag = string(bytes.TrimRight(pData, "\x00"))
			finish()

		case MsgParameterStatus:
			r := bytes.NewReader(pData)
			k, _ := readCString(r)
			v, _ := readCString(r)
			if k == paramDatabase {
				c.activeDb = v
			}

		case MsgErrorResponse:
			if pgErr := c.parseErrorResponse(pData); pgErr != nil {
				cur.Error = pgErr
			} else {
				cur.Error = fmt.Errorf("%s", string(pData))
			}

		case MsgReadyForQuery:
			// A statement left open here failed or sent no CommandComplete.
			if cur.Error != nil || cur.Columns != nil || cur.Rows != nil || len(results) == 0 {
				finish()
			}
			for _, r := range results {
				if r.Error != nil {
					return results, r.Error
				}
			}
			return results, nil
		}
	}
}

// rowFieldInfo is the fixed-size tail that follows each column name in a
// RowDescription message.
type rowFieldInfo struct {
	TableOID   int32
	AttrNum    int16
	TypeOID    int32
	TypeSize   int16
	TypeMod    int32
	FormatCode int16
}

// parseRowDescription decodes a RowDescription ('T') payload into column headers.
func parseRowDescription(pData []byte) ([]ColumnHeader, error) {
	r := bytes.NewReader(pData)
	var fieldCount int16
	if err := binary.Read(r, binary.BigEndian, &fieldCount); err != nil {
		return nil, err
	}
	if fieldCount < 0 {
		return nil, fmt.Errorf("negative field count %d", fieldCount)
	}
	cols := make([]ColumnHeader, fieldCount)
	for i := range cols {
		name, err := readCString(r)
		if err != nil {
			return nil, err
		}
		var info rowFieldInfo
		if err := binary.Read(r, binary.BigEndian, &info); err != nil {
			return nil, err
		}
		cols[i] = ColumnHeader{
			Name:    name,
			TypeOID: info.TypeOID,
			Size:    info.TypeSize,
		}
	}
	return cols, nil
}

// parseDataRow decodes a DataRow ('D') payload into text column values.
// SQL NULL (length -1) becomes an invalid NullString.
func parseDataRow(pData []byte) ([]sql.NullString, error) {
	r := bytes.NewReader(pData)
	var colCount int16
	if err := binary.Read(r, binary.BigEndian, &colCount); err != nil {
		return nil, err
	}
	if colCount < 0 {
		return nil, fmt.Errorf("negative column count %d", colCount)
	}
	row := make([]sql.NullString, colCount)
	for i := range row {
		var valLen int32
		if err := binary.Read(r, binary.BigEndian, &valLen); err != nil {
			return nil, err
		}
		if valLen == -1 {
			continue
		}
		if valLen < 0 || int(valLen) > r.Len() {
			return nil, fmt.Errorf("column %d length %d out of range", i, valLen)
		}
		valBytes := make([]byte, valLen)
		if _, err := io.ReadFull(r, valBytes); err != nil {
			return nil, err
		}
		row[i] = sql.NullString{String: string(valBytes), Valid: true}
	}
	return row, nil
}

func (c *PGClient) parseErrorResponse(pData []byte) *PGError {
	pgErr := &PGError{}
	hasField := false
	r := bytes.NewReader(pData)
	for r.Len() > 0 {
		typeByte, err := r.ReadByte()
		if err != nil || typeByte == 0 {
			break
		}
		str, err := readCString(r)
		if err != nil {
			break
		}
		hasField = true
		switch typeByte {
		case 'S':
			pgErr.Severity = str
		case 'C':
			pgErr.Code = str
		case 'M':
			pgErr.Message = str
		case 'D':
			pgErr.Detail = str
		case 'H':
			pgErr.Hint = str
		case 'P':
			if pos, convErr := strconv.Atoi(str); convErr == nil && pos > 0 {
				pgErr.Position = pos
			}
		}
	}
	if !hasField {
		return &PGError{Message: string(pData)}
	}
	return pgErr
}

// readFrame reads one backend message: a type byte, then an int32 length that
// counts itself, then the payload. Lengths below 4 or above maxFrameSize are
// rejected before anything is allocated.
func readFrame(r io.Reader) (msgType byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := int64(int32(binary.BigEndian.Uint32(hdr[1:])))
	if n < 4 || n-4 > maxFrameSize {
		return 0, nil, fmt.Errorf("invalid length %d for message %q", n, hdr[0])
	}
	payload = make([]byte, n-4)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[0], payload, nil
}

func readCString(r io.Reader) (string, error) {
	var buf bytes.Buffer
	var oneByte [1]byte
	for {
		if _, err := io.ReadFull(r, oneByte[:]); err != nil {
			return "", err
		}
		if oneByte[0] == 0 {
			break
		}
		buf.WriteByte(oneByte[0])
	}
	return buf.String(), nil
}
