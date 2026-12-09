package wire

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/makeshift-engineering/penguin-db/internal/bridge/catalog"
	"github.com/makeshift-engineering/penguin-db/internal/sql/ast"
	"github.com/makeshift-engineering/penguin-db/internal/sql/diagnostic"
	"github.com/makeshift-engineering/penguin-db/internal/sql/executor"
	"github.com/makeshift-engineering/penguin-db/internal/sql/lexer"
	"github.com/makeshift-engineering/penguin-db/internal/sql/parser"
	"github.com/makeshift-engineering/penguin-db/internal/sql/planner"
	"github.com/makeshift-engineering/penguin-db/internal/sql/utils"
)

const (
	// maxMessageSize caps incoming pgwire message payloads to prevent OOM
	// from malicious or corrupted frame lengths.
	maxMessageSize = 16 * 1024 * 1024 // 16 MiB
	// maxStartupMessageSize caps incoming pgwire startup/SSLRequest frames.
	maxStartupMessageSize = 64 * 1024 // 64 KiB
	// ioBufferSize is the size of the per-connection read and write buffers.
	ioBufferSize = 32 * 1024
)

// ParamDatabase is the ParameterStatus key that reports the session's active
// database. It is sent at startup and again whenever USE changes it.
const ParamDatabase = "database"

// Session encapsulates connection-scoped state for an active client connection.
type Session struct {
	User           string
	ActiveDatabase string
}

// Server manages TCP listener lifecycle and PostgreSQL wire protocol client connections.
type Server struct {
	addr    string
	exec    *executor.Executor
	catalog *catalog.Catalog

	mu       sync.Mutex
	listener net.Listener
	conns    map[net.Conn]struct{}
	closed   bool
	handlers sync.WaitGroup
}

// NewServer instantiates a wire Server backed by an executor engine and catalog.
func NewServer(addr string, exec *executor.Executor, cat *catalog.Catalog) *Server {
	return &Server{
		addr:    addr,
		exec:    exec,
		catalog: cat,
		conns:   make(map[net.Conn]struct{}),
	}
}

// Serve accepts client connections on the provided listener until context
// cancellation or Close. On shutdown it closes every open client connection
// and waits for their handlers to return.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	s.mu.Lock()
	s.listener = l
	s.closed = false
	s.mu.Unlock()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-stop:
		}
	}()
	defer s.handlers.Wait()

	var tempDelay time.Duration
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil || s.isClosed() || errors.Is(err, net.ErrClosed) {
				_ = s.Close()
				return nil
			}
			if tempDelay == 0 {
				tempDelay = 5 * time.Millisecond
			} else {
				tempDelay *= 2
			}
			if maxDelay := 1 * time.Second; tempDelay > maxDelay {
				tempDelay = maxDelay
			}
			select {
			case <-ctx.Done():
				_ = s.Close()
				return nil
			case <-time.After(tempDelay):
			}
			continue
		}
		tempDelay = 0
		if !s.trackConn(conn) {
			_ = conn.Close()
			return nil
		}
		s.handlers.Add(1)
		go func() {
			defer s.handlers.Done()
			defer s.untrackConn(conn)
			s.handleConnection(ctx, conn)
		}()
	}
}

// Start opens a TCP socket and accepts client connections until context cancellation.
func (s *Server) Start(ctx context.Context) error {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("penguinwire: failed to listen on %s: %w", s.addr, err)
	}
	return s.Serve(ctx, l)
}

// Close stops accepting connections and closes every open client connection.
func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var err error
	if s.listener != nil {
		err = s.listener.Close()
		if errors.Is(err, net.ErrClosed) {
			err = nil
		}
	}
	for c := range s.conns {
		_ = c.Close()
	}
	return err
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// trackConn registers conn so Close can reach it. It reports false when the
// server is already shutting down.
func (s *Server) trackConn(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[conn] = struct{}{}
	return true
}

func (s *Server) untrackConn(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
}

// clientConn pairs a connection with its read and write buffers. Responses
// are buffered and flushed once per protocol cycle, so a large result set
// is not one system call per row.
type clientConn struct {
	conn net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
}

func newClientConn(conn net.Conn) *clientConn {
	return &clientConn{
		conn: conn,
		r:    bufio.NewReaderSize(conn, ioBufferSize),
		w:    bufio.NewWriterSize(conn, ioBufferSize),
	}
}

// send buffers one or more encoded packets.
func (c *clientConn) send(msgs ...[]byte) error {
	for _, msg := range msgs {
		if _, err := c.w.Write(msg); err != nil {
			return err
		}
	}
	return nil
}

// sendAndFlush buffers the packets and writes everything buffered so far.
func (c *clientConn) sendAndFlush(msgs ...[]byte) error {
	if err := c.send(msgs...); err != nil {
		return err
	}
	return c.w.Flush()
}

// readBody reads the length word of a message and returns its payload.
func (c *clientConn) readBody() ([]byte, error) {
	length, err := readInt32(c.r)
	if err != nil {
		return nil, err
	}
	if length < 4 || length > maxMessageSize {
		_ = c.sendAndFlush(encodeErrorResponse("FATAL", "08P01", "invalid message length"))
		return nil, fmt.Errorf("invalid message length: %d", length)
	}
	payload := make([]byte, length-4)
	if _, err := io.ReadFull(c.r, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// handleConnection manages connection handshake negotiation and processes incoming query packets.
func (s *Server) handleConnection(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	cc := newClientConn(conn)
	session := &Session{}
	if err := s.performHandshake(cc, session); err != nil {
		return
	}

	// ignoreTillSync mirrors PostgreSQL: after an error in the extended query
	// protocol, every message up to the next Sync is discarded, and only the
	// Sync gets a ReadyForQuery.
	ignoreTillSync := false
	for {
		msgType, err := cc.r.ReadByte()
		if err != nil {
			return
		}
		payload, err := cc.readBody()
		if err != nil {
			return
		}

		switch msgType {
		case MessageTerminate:
			return

		case MessageSync:
			ignoreTillSync = false
			if err := cc.sendAndFlush(encodeReadyForQuery('I')); err != nil {
				return
			}

		case MessageFlush:
			if err := cc.w.Flush(); err != nil {
				return
			}

		case MessageQuery:
			if ignoreTillSync {
				continue
			}
			query := string(bytes.TrimRight(payload, "\x00"))
			s.executeQuery(ctx, cc, session, query)
			if err := cc.sendAndFlush(encodeReadyForQuery('I')); err != nil {
				return
			}

		default:
			// Parse, Bind, Describe, Execute, Close and the rest of the
			// extended query protocol are not implemented. Report it once
			// and skip to the next Sync, as PostgreSQL does after an error.
			if ignoreTillSync {
				continue
			}
			ignoreTillSync = true
			if err := cc.sendAndFlush(encodeErrorResponse("ERROR", "0A000",
				fmt.Sprintf("frontend message type %q is not supported; PenguinDB only implements the simple query protocol", msgType),
			)); err != nil {
				return
			}
		}
	}
}

// performHandshake declines SSL and GSSAPI encryption, handles cancel
// requests and processes the protocol 3 startup parameters.
func (s *Server) performHandshake(cc *clientConn, session *Session) error {
	for {
		length, err := readInt32(cc.r)
		if err != nil {
			return err
		}
		if length < 8 || length > maxStartupMessageSize {
			_ = cc.sendAndFlush(encodeErrorResponse("FATAL", "08P01", "invalid startup message length"))
			return fmt.Errorf("invalid startup message length: %d", length)
		}

		versionOrCode, err := readInt32(cc.r)
		if err != nil {
			return err
		}
		body := make([]byte, length-8)
		if _, err := io.ReadFull(cc.r, body); err != nil {
			return err
		}

		switch {
		case versionOrCode == SSLRequestCode, versionOrCode == GSSENCRequestCode:
			if err := cc.sendAndFlush([]byte{'N'}); err != nil {
				return err
			}
			continue

		case versionOrCode == CancelRequestCode:
			// Queries cannot be cancelled yet. PostgreSQL never answers a
			// cancel request, it just closes the connection.
			return errors.New("cancel request")

		case versionOrCode>>16 == ProtocolVersion3>>16:
			return s.startSession(cc, session, versionOrCode&0xFFFF, body)

		default:
			_ = cc.sendAndFlush(encodeErrorResponse("FATAL", "0A000",
				fmt.Sprintf("unsupported frontend protocol %d.%d", versionOrCode>>16, versionOrCode&0xFFFF)))
			return fmt.Errorf("unsupported protocol version: %d", versionOrCode)
		}
	}
}

// startSession reads the startup parameters and sends the startup reply.
func (s *Server) startSession(cc *clientConn, session *Session, minor int32, params []byte) error {
	var unrecognized []string
	r := bytes.NewReader(params)
	for r.Len() > 0 {
		k, err := readCString(r)
		if err != nil || k == "" {
			break
		}
		v, err := readCString(r)
		if err != nil {
			break
		}
		switch {
		case k == "user":
			session.User = v
		case k == "database":
			// PenguinDB selects databases with USE. A startup database is
			// adopted only when it exists, so a client default such as the
			// user name does not turn every query into "unknown database".
			if v != "" && s.catalog != nil && s.catalog.DatabaseExists(v) {
				session.ActiveDatabase = v
			}
		case strings.HasPrefix(k, "_pq_."):
			unrecognized = append(unrecognized, k)
		}
	}

	// NegotiateProtocolVersion has to precede AuthenticationOk, because
	// libpq only accepts it while it is still waiting for authentication.
	var msgs [][]byte
	if minor != 0 || len(unrecognized) > 0 {
		msgs = append(msgs, encodeNegotiateProtocolVersion(ProtocolVersion3, unrecognized))
	}
	msgs = append(msgs,
		encodeAuthOk(),
		encodeParameterStatus("server_version", "15.0 (PenguinDB)"),
		encodeParameterStatus("client_encoding", "UTF8"),
		encodeParameterStatus("server_encoding", "UTF8"),
		encodeParameterStatus("DateStyle", "ISO, MDY"),
		encodeParameterStatus("integer_datetimes", "on"),
		encodeParameterStatus("standard_conforming_strings", "on"),
	)
	if session.User != "" {
		msgs = append(msgs, encodeParameterStatus("session_authorization", session.User))
	}
	// Report the database the session actually uses, empty when the startup
	// one was not adopted, so a client never has to guess.
	msgs = append(msgs,
		encodeParameterStatus(ParamDatabase, session.ActiveDatabase),
		encodeReadyForQuery('I'),
	)
	return cc.sendAndFlush(msgs...)
}

// isEmptyQuery reports whether tokens hold no statement at all, only
// semicolons. Comments and whitespace never become tokens.
func isEmptyQuery(tokens []utils.Token) bool {
	for _, tok := range tokens {
		if tok.Type != utils.TOKEN_SEMICOLON && tok.Type != utils.TOKEN_EOF {
			return false
		}
	}
	return true
}

// executeQuery compiles and executes a simple query message. It buffers the
// responses for every statement; the caller sends ReadyForQuery and flushes.
// Statements run one at a time and each one commits on its own: an error
// stops the remaining statements but does not undo the earlier ones.
func (s *Server) executeQuery(ctx context.Context, cc *clientConn, session *Session, query string) {
	lex := lexer.NewLexer("query", query)
	tokens := lex.Tokenize()
	if lex.Diagnostics().HasErrors() {
		_ = cc.send(encodeRichErrorResponse(diagListToWireError(lex.Diagnostics())))
		return
	}
	if isEmptyQuery(tokens) {
		_ = cc.send(encodeEmptyQueryResponse())
		return
	}

	source := &diagnostic.Source{Name: "query", Text: query}
	p := parser.New(tokens, source)
	prog, err := p.Parse()
	if err != nil || prog == nil || len(prog.Statements) == 0 {
		var we *WireError
		var d *diagnostic.Diagnostic
		switch {
		case p.Diagnostics().HasErrors():
			we = diagListToWireError(p.Diagnostics())
		case err != nil && errors.As(err, &d) && d != nil:
			we = diagToWireError(d)
		case err != nil:
			we = &WireError{
				Severity: "ERROR",
				Code:     "42601",
				Message:  "syntax error: " + executor.CleanErrorMessage(err),
			}
		default:
			_ = cc.send(encodeEmptyQueryResponse())
			return
		}
		_ = cc.send(encodeRichErrorResponse(we))
		return
	}

	for _, statement := range prog.Statements {
		pl := planner.New(s.catalog)
		pSess := planner.Session{ActiveDatabase: session.ActiveDatabase}
		plan, diagList, err := pl.Plan(ctx, statement, pSess, source)
		if err != nil || diagList.HasErrors() {
			var we *WireError
			if diagList.HasErrors() {
				we = diagListToWireError(diagList)
			} else {
				we = execErrToWireError(err)
			}
			_ = cc.send(encodeRichErrorResponse(we))
			return
		}

		result, err := s.exec.Execute(ctx, plan)
		if err != nil {
			we := execErrToWireError(err)
			if we.Code == "XX000" {
				log.Printf("internal error executing query: %v", err)
			}
			_ = cc.send(encodeRichErrorResponse(we))
			return
		}

		newDB := session.ActiveDatabase
		if result.SessionUpdate != nil && result.SessionUpdate.ActiveDatabase != "" {
			newDB = result.SessionUpdate.ActiveDatabase
		}
		// Dropping the database in use leaves the session without one.
		if dp, ok := plan.(*planner.DropDatabasePlan); ok && !dp.NoOp && dp.Name == session.ActiveDatabase {
			newDB = ""
		}
		if newDB != session.ActiveDatabase {
			session.ActiveDatabase = newDB
			if err := cc.send(encodeParameterStatus(ParamDatabase, session.ActiveDatabase)); err != nil {
				return
			}
		}

		if result.Type == executor.ResultQuery {
			if len(result.Columns) > math.MaxInt16 {
				_ = cc.send(encodeErrorResponse("ERROR", "54011",
					fmt.Sprintf("result has %d columns, the maximum is %d", len(result.Columns), math.MaxInt16)))
				return
			}
			if err := cc.send(encodeRowDescription(result.Columns)); err != nil {
				return
			}
			for _, r := range result.Rows {
				if err := cc.send(encodeDataRow(r)); err != nil {
					return
				}
			}
		}

		if err := cc.send(encodeCommandComplete(commandTag(statement, result))); err != nil {
			return
		}
	}
}

func encodeRowDescription(columns []executor.ColumnInfo) []byte {
	buf := newMessageBuffer()
	buf.writeInt16(int16(len(columns)))
	for _, col := range columns {
		buf.writeCString(col.Name)
		buf.writeInt32(0) // table OID
		buf.writeInt16(0) // attribute number
		info := MapASTTypeToOID(col.Type)
		buf.writeInt32(info.OID)
		buf.writeInt16(info.Size)
		buf.writeInt32(-1) // type modifier
		buf.writeInt16(0)  // text format
	}
	return buf.finish(MessageRowDescription)
}

func encodeDataRow(values []any) []byte {
	buf := newMessageBuffer()
	buf.writeInt16(int16(len(values)))
	for _, val := range values {
		valBytes, isNull := FormatColumnValue(val)
		if isNull {
			buf.writeInt32(-1)
			continue
		}
		buf.writeInt32(int32(len(valBytes)))
		buf.writeBytes(valBytes)
	}
	return buf.finish(MessageDataRow)
}

// commandTag returns the CommandComplete tag PostgreSQL would send.
func commandTag(statement ast.Statement, result *executor.Result) string {
	switch result.Type {
	case executor.ResultQuery:
		return fmt.Sprintf("SELECT %d", len(result.Rows))
	case executor.ResultDML:
		switch statement.(type) {
		case *ast.InsertStmt:
			return fmt.Sprintf("INSERT 0 %d", result.RowsAffected)
		case *ast.DeleteStmt:
			return fmt.Sprintf("DELETE %d", result.RowsAffected)
		default:
			return fmt.Sprintf("UPDATE %d", result.RowsAffected)
		}
	case executor.ResultDDL:
		switch statement.(type) {
		case *ast.CreateDatabaseStmt:
			return "CREATE DATABASE"
		case *ast.DropDatabaseStmt:
			return "DROP DATABASE"
		case *ast.UseDatabaseStmt:
			return "USE"
		case *ast.CreateTableStmt:
			return "CREATE TABLE"
		case *ast.DropTableStmt:
			return "DROP TABLE"
		case *ast.AlterTableStmt:
			return "ALTER TABLE"
		}
		if result.Message != "" {
			return result.Message
		}
		return "OK"
	}
	return "SELECT 0"
}
