package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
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

// QueryResult encapsulates response data returned from PenguinDB Gateway.
type QueryResult struct {
	Columns        []ColumnHeader
	Rows           [][]string
	CommandTag     string
	RowsAffected   int64
	ExecutionTime  time.Duration
	ActiveDatabase string
	Error          error
}

// PGClient manages TCP connection and wire protocol communication with PenguinDB SQL Gateway.
type PGClient struct {
	conn      net.Conn
	host      string
	port      int
	user      string
	activeDb  string
	serverVer string
}

// NewPGClient initializes a new PGClient instance.
func NewPGClient(host string, port int, user, database string) *PGClient {
	if database == "" {
		database = "testdb"
	}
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
	addr := net.JoinHostPort(c.host, strconv.Itoa(c.port))
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return fmt.Errorf("connection failed to %s: %w", addr, err)
	}
	c.conn = conn

	// Enforce 30-second deadline for full startup handshake
	_ = c.conn.SetDeadline(time.Now().Add(30 * time.Second))

	// 1. Send SSLRequest (decline SSL fallback)
	sslReq := []byte{0, 0, 0, 8, 0x04, 0xD2, 0x16, 0x2F}
	if _, err := c.conn.Write(sslReq); err != nil {
		c.Close()
		return fmt.Errorf("SSLRequest write failed: %w", err)
	}

	var sslResp [1]byte
	if _, err := io.ReadFull(c.conn, sslResp[:]); err != nil {
		c.Close()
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
	if _, err := c.conn.Write(startup); err != nil {
		c.Close()
		return fmt.Errorf("StartupMessage write failed: %w", err)
	}

	// 3. Read Authentication & ReadyForQuery packet stream
	for {
		var typeByte [1]byte
		if _, err := io.ReadFull(c.conn, typeByte[:]); err != nil {
			c.Close()
			return fmt.Errorf("handshake stream read error: %w", err)
		}
		pLen, err := c.readInt32()
		if err != nil {
			c.Close()
			return err
		}
		pData := make([]byte, pLen-4)
		if _, err := io.ReadFull(c.conn, pData); err != nil {
			c.Close()
			return err
		}

		switch typeByte[0] {
		case MsgAuth:
			// Trust Auth Success
		case MsgParameterStatus:
			r := bytes.NewReader(pData)
			k, _ := readCString(r)
			v, _ := readCString(r)
			if k == "server_version" {
				c.serverVer = v
			}
		case MsgErrorResponse:
			c.Close()
			return fmt.Errorf("handshake rejected: %s", string(pData))
		case MsgReadyForQuery:
			// Reset socket deadline for interactive operations
			_ = c.conn.SetDeadline(time.Time{})
			return nil
		}
	}
}

// Close sends MsgTerminate packet and closes TCP connection cleanly.
func (c *PGClient) Close() {
	if c.conn != nil {
		termMsg := []byte{MsgTerminate, 0, 0, 0, 4}
		_, _ = c.conn.Write(termMsg)
		_ = c.conn.Close()
		c.conn = nil
	}
}

// ExecuteQuery sends a SQL string over wire protocol and reads query output frames.
func (c *PGClient) ExecuteQuery(sql string) (*QueryResult, error) {
	if c.conn == nil {
		if err := c.Connect(); err != nil {
			return nil, err
		}
	}

	// Set 60-second timeout for query execution
	_ = c.conn.SetDeadline(time.Now().Add(60 * time.Second))
	defer func() {
		if c.conn != nil {
			_ = c.conn.SetDeadline(time.Time{})
		}
	}()

	startTime := time.Now()

	// Send MsgQuery ('Q') packet
	var qBuf bytes.Buffer
	qBuf.WriteByte(MsgQuery)
	length := int32(len(sql) + 5)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(length))
	qBuf.Write(lenBuf[:])
	qBuf.WriteString(sql)
	qBuf.WriteByte(0)

	if _, err := c.conn.Write(qBuf.Bytes()); err != nil {
		c.Close()
		return nil, fmt.Errorf("network write error: %w", err)
	}

	res := &QueryResult{
		ActiveDatabase: c.activeDb,
	}

	for {
		var typeByte [1]byte
		if _, err := io.ReadFull(c.conn, typeByte[:]); err != nil {
			c.Close()
			res.Error = fmt.Errorf("network connection lost: %w", err)
			return res, res.Error
		}
		pLen, err := c.readInt32()
		if err != nil {
			c.Close()
			res.Error = err
			return res, res.Error
		}
		pData := make([]byte, pLen-4)
		if _, err := io.ReadFull(c.conn, pData); err != nil {
			c.Close()
			res.Error = err
			return res, res.Error
		}

		switch typeByte[0] {
		case MsgRowDescription:
			// The frame was read in full, so a bad payload is reported and the
			// stream keeps going until ReadyForQuery.
			cols, err := parseRowDescription(pData)
			if err != nil {
				res.Error = fmt.Errorf("malformed RowDescription: %w", err)
				continue
			}
			res.Columns = cols

		case MsgDataRow:
			row, err := parseDataRow(pData)
			if err != nil {
				res.Error = fmt.Errorf("malformed DataRow: %w", err)
				continue
			}
			res.Rows = append(res.Rows, row)

		case MsgCommandComplete:
			res.CommandTag = string(bytes.TrimRight(pData, "\x00"))
			if strings.HasPrefix(strings.ToUpper(sql), "USE ") {
				parts := strings.Fields(sql)
				if len(parts) >= 2 {
					db := strings.TrimRight(parts[1], ";")
					c.activeDb = db
					res.ActiveDatabase = db
				}
			}

		case MsgErrorResponse:
			errMsg := c.parseErrorResponse(pData)
			res.Error = fmt.Errorf("%s", errMsg)

		case MsgReadyForQuery:
			res.ExecutionTime = time.Since(startTime)
			return res, res.Error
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
// SQL NULL (length -1) is rendered as the string NULL.
func parseDataRow(pData []byte) ([]string, error) {
	r := bytes.NewReader(pData)
	var colCount int16
	if err := binary.Read(r, binary.BigEndian, &colCount); err != nil {
		return nil, err
	}
	if colCount < 0 {
		return nil, fmt.Errorf("negative column count %d", colCount)
	}
	row := make([]string, colCount)
	for i := range row {
		var valLen int32
		if err := binary.Read(r, binary.BigEndian, &valLen); err != nil {
			return nil, err
		}
		if valLen == -1 {
			row[i] = "NULL"
			continue
		}
		if valLen < 0 || int(valLen) > r.Len() {
			return nil, fmt.Errorf("column %d length %d out of range", i, valLen)
		}
		valBytes := make([]byte, valLen)
		if _, err := io.ReadFull(r, valBytes); err != nil {
			return nil, err
		}
		row[i] = string(valBytes)
	}
	return row, nil
}

func (c *PGClient) parseErrorResponse(pData []byte) string {
	var parts []string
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
		switch typeByte {
		case 'M':
			parts = append(parts, str)
		case 'C':
			parts = append(parts, fmt.Sprintf("(code %s)", str))
		case 'S':
			parts = append(parts, fmt.Sprintf("[%s]", str))
		}
	}
	if len(parts) == 0 {
		return string(pData)
	}
	return strings.Join(parts, " ")
}

func (c *PGClient) readInt32() (int32, error) {
	var buf [4]byte
	if _, err := io.ReadFull(c.conn, buf[:]); err != nil {
		return 0, err
	}
	return int32(binary.BigEndian.Uint32(buf[:])), nil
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
