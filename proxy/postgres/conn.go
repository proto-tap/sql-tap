package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	pgproto "github.com/jackc/pgproto3/v2"

	"github.com/proto-tap/sql-tap/proxy"
)

// encoder is satisfied by both FrontendMessage and BackendMessage.
type encoder interface {
	Encode(dst []byte) ([]byte, error)
}

// Timestamp type OIDs in the PostgreSQL type catalog.
const (
	oidTimestamp   uint32 = 1114
	oidTimestampTZ uint32 = 1184
)

// pgEpochUnix is the Unix timestamp of PostgreSQL's internal epoch (2000-01-01 00:00:00 UTC).
const pgEpochUnix int64 = 946684800

// conn manages bidirectional relay and protocol parsing for a single connection.
type conn struct {
	client   *pgproto.Backend  // reads FrontendMessages from client
	upstream *pgproto.Frontend // reads BackendMessages from upstream

	clientConn   net.Conn
	upstreamConn net.Conn
	events       chan<- proxy.Event

	// Extended query state.
	// preparedStmts is only accessed by the client→upstream goroutine.
	preparedStmts    map[string]string   // stmt name -> query
	preparedStmtOIDs map[string][]uint32 // stmt name -> parameter OIDs
	lastParse        string              // query from most recent Parse
	lastParamOIDs    []uint32            // parameter OIDs from most recent Parse
	lastBindArgs     []string            // args from most recent Bind
	lastBindStmt     string              // stmt name from most recent Bind
	// pendingDescribes is a FIFO queue of statement names from Describe('S')
	// messages. ParameterDescription responses arrive in the same order, so
	// we pop from the front to match each response to its request.
	pendingDescribes []string

	// stmtMu protects OID-related fields that are written by
	// handleParameterDescription (upstream→client goroutine) and read by
	// handleBind / written by handleParse (client→upstream goroutine).
	stmtMu sync.Mutex

	// Transaction tracking.
	activeTxID string
	nextID     uint64

	mu      sync.Mutex   // protects pending
	pending *proxy.Event // event waiting for upstream response
}

func newConn(clientConn, upstreamConn net.Conn, events chan<- proxy.Event) *conn {
	return &conn{
		clientConn:       clientConn,
		upstreamConn:     upstreamConn,
		events:           events,
		preparedStmts:    make(map[string]string),
		preparedStmtOIDs: make(map[string][]uint32),
	}
}

func (c *conn) generateID() string {
	c.nextID++
	return strconv.FormatUint(c.nextID, 10)
}

// encodeAndWrite encodes a protocol message and writes it to dst.
func encodeAndWrite(dst net.Conn, msg encoder) error {
	buf, err := msg.Encode(nil)
	if err != nil {
		return fmt.Errorf("postgres: encode: %w", err)
	}
	if _, err := dst.Write(buf); err != nil {
		return fmt.Errorf("postgres: write: %w", err)
	}
	return nil
}

// relay handles the startup phase and then enters bidirectional message relay.
func (c *conn) relay(ctx context.Context) error {
	if err := c.relayStartup(); err != nil {
		return fmt.Errorf("postgres: startup: %w", err)
	}

	errCh := make(chan error, 2)

	go func() { errCh <- c.relayClientToUpstream(ctx) }()
	go func() { errCh <- c.relayUpstreamToClient(ctx) }()

	// Wait for the first goroutine to finish (connection closed or error).
	err := <-errCh
	// Close both sides to unblock the other goroutine.
	_ = c.clientConn.Close()
	_ = c.upstreamConn.Close()
	// Wait for the second goroutine.
	<-errCh //nolint:errcheck // only waiting for the other goroutine to exit

	return err
}

const (
	sslRequestCode    = 80877103
	gssEncRequestCode = 80877104

	authTypeOk        = 0
	authTypeSASLFinal = 12
)

// relayStartup handles the startup/auth phase using raw byte relay to avoid
// re-encoding issues with SCRAM and other auth mechanisms. Protocol parsers
// (Backend/Frontend) are created only after auth completes.
func (c *conn) relayStartup() error {
	// Handle SSLRequest / GSSEncRequest, then forward the real StartupMessage.
	for {
		raw, err := readStartupRaw(c.clientConn)
		if err != nil {
			return fmt.Errorf("postgres: read startup: %w", err)
		}

		// SSLRequest and GSSEncRequest are 8-byte messages with a specific code.
		if len(raw) == 8 {
			code := binary.BigEndian.Uint32(raw[4:])
			switch code {
			case sslRequestCode:
				if _, err := c.clientConn.Write([]byte{'N'}); err != nil {
					return fmt.Errorf("postgres: decline ssl: %w", err)
				}
				continue
			case gssEncRequestCode:
				if _, err := c.clientConn.Write([]byte{'N'}); err != nil {
					return fmt.Errorf("postgres: decline gss: %w", err)
				}
				continue
			}
		}

		if _, err := c.upstreamConn.Write(raw); err != nil {
			return fmt.Errorf("postgres: send startup: %w", err)
		}
		break
	}

	// Relay auth messages as raw bytes until ReadyForQuery.
	for {
		msg, err := readMessageRaw(c.upstreamConn)
		if err != nil {
			return fmt.Errorf("postgres: receive auth: %w", err)
		}

		if _, err := c.clientConn.Write(msg); err != nil {
			return fmt.Errorf("postgres: send auth: %w", err)
		}

		switch msg[0] {
		case 'Z': // ReadyForQuery — auth complete.
			c.client = pgproto.NewBackend(pgproto.NewChunkReader(c.clientConn), c.clientConn)
			c.upstream = pgproto.NewFrontend(pgproto.NewChunkReader(c.upstreamConn), c.upstreamConn)
			return nil
		case 'E': // ErrorResponse
			return errors.New("postgres: auth error from upstream")
		case 'R': // Authentication message
			if len(msg) >= 9 {
				authType := binary.BigEndian.Uint32(msg[5:9])
				// AuthenticationOk and AuthenticationSASLFinal require no client response.
				if authType != authTypeOk && authType != authTypeSASLFinal {
					resp, err := readMessageRaw(c.clientConn)
					if err != nil {
						return fmt.Errorf("postgres: receive auth response: %w", err)
					}
					if _, err := c.upstreamConn.Write(resp); err != nil {
						return fmt.Errorf("postgres: send auth response: %w", err)
					}
				}
			}
		}
	}
}

// readStartupRaw reads a startup-format message (no type byte): 4-byte length + payload.
func readStartupRaw(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("postgres: read startup header: %w", err)
	}
	msgLen := binary.BigEndian.Uint32(hdr[:])
	if msgLen < 4 {
		return nil, errors.New("postgres: invalid startup message length")
	}
	buf := make([]byte, msgLen)
	copy(buf, hdr[:])
	if _, err := io.ReadFull(r, buf[4:]); err != nil {
		return nil, fmt.Errorf("postgres: read startup payload: %w", err)
	}
	return buf, nil
}

// readMessageRaw reads a regular protocol message: 1-byte type + 4-byte length + payload.
func readMessageRaw(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("postgres: read message header: %w", err)
	}
	msgLen := binary.BigEndian.Uint32(hdr[1:5])
	buf := make([]byte, 1+msgLen)
	copy(buf, hdr[:])
	if _, err := io.ReadFull(r, buf[5:]); err != nil {
		return nil, fmt.Errorf("postgres: read message payload: %w", err)
	}
	return buf, nil
}

// relayClientToUpstream reads messages from the client, captures info, and forwards to upstream.
func (c *conn) relayClientToUpstream(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("postgres: client relay: %w", ctx.Err())
		}

		msg, err := c.client.Receive()
		if err != nil {
			if isClosedErr(err) {
				return nil
			}
			return fmt.Errorf("postgres: receive from client: %w", err)
		}

		c.captureClientMsg(msg)

		if err := encodeAndWrite(c.upstreamConn, msg); err != nil {
			if isClosedErr(err) {
				return nil
			}
			return fmt.Errorf("postgres: send to upstream: %w", err)
		}
	}
}

// relayUpstreamToClient reads messages from upstream, captures info, and forwards to client.
func (c *conn) relayUpstreamToClient(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("postgres: upstream relay: %w", ctx.Err())
		}

		msg, err := c.upstream.Receive()
		if err != nil {
			if isClosedErr(err) {
				return nil
			}
			return fmt.Errorf("postgres: receive from upstream: %w", err)
		}

		c.captureUpstreamMsg(msg)

		if err := encodeAndWrite(c.clientConn, msg); err != nil {
			if isClosedErr(err) {
				return nil
			}
			return fmt.Errorf("postgres: send to client: %w", err)
		}
	}
}

func (c *conn) captureClientMsg(msg pgproto.FrontendMessage) {
	switch m := msg.(type) {
	case *pgproto.Query:
		c.handleSimpleQuery(m)
	case *pgproto.Parse:
		c.handleParse(m)
	case *pgproto.Describe:
		c.handleDescribe(m)
	case *pgproto.Bind:
		c.handleBind(m)
	case *pgproto.Execute:
		c.handleExecute()
	}
}

func (c *conn) captureUpstreamMsg(msg pgproto.BackendMessage) {
	switch m := msg.(type) {
	case *pgproto.ParameterDescription:
		c.handleParameterDescription(m)
	case *pgproto.CommandComplete:
		c.handleCommandComplete(m)
	case *pgproto.ErrorResponse:
		c.handleErrorResponse(m)
	case *pgproto.ReadyForQuery:
		c.drainPendingDescribes()
	}
}

func (c *conn) handleSimpleQuery(m *pgproto.Query) {
	q := m.String
	r := c.detectTx(q, proxy.OpQuery)

	ev := proxy.Event{
		ID:        c.generateID(),
		Op:        r.op,
		Query:     q,
		StartTime: time.Now(),
		TxID:      r.txID,
	}
	c.mu.Lock()
	c.pending = &ev
	c.mu.Unlock()
}

func (c *conn) handleParse(m *pgproto.Parse) {
	c.lastParse = m.Query
	c.stmtMu.Lock()
	c.lastParamOIDs = m.ParameterOIDs
	if m.Name != "" {
		c.preparedStmtOIDs[m.Name] = m.ParameterOIDs
	}
	c.stmtMu.Unlock()
	if m.Name != "" {
		c.preparedStmts[m.Name] = m.Query
	}
}

func (c *conn) handleDescribe(m *pgproto.Describe) {
	if m.ObjectType == 'S' {
		c.stmtMu.Lock()
		c.pendingDescribes = append(c.pendingDescribes, m.Name)
		c.stmtMu.Unlock()
	}
}

// handleParameterDescription captures the server-resolved parameter OIDs
// returned by the upstream in response to a Describe(Statement) message.
// These OIDs are authoritative — they override the OIDs from Parse, which
// are often all zeros (meaning "let the server decide").
// Responses arrive in the same order as the corresponding Describe requests,
// so we pop from the front of pendingDescribes to match them.
func (c *conn) handleParameterDescription(m *pgproto.ParameterDescription) {
	c.stmtMu.Lock()
	defer c.stmtMu.Unlock()

	if len(c.pendingDescribes) == 0 {
		return
	}
	name := c.pendingDescribes[0]
	c.pendingDescribes = c.pendingDescribes[1:]

	if name == "" {
		// Unnamed statement: update the fallback OIDs used by unnamed binds.
		c.lastParamOIDs = m.ParameterOIDs
	} else {
		// Named statement: only update its entry without touching lastParamOIDs.
		c.preparedStmtOIDs[name] = m.ParameterOIDs
	}
}

// drainPendingDescribes clears any unmatched Describe entries from the queue.
// Called on ReadyForQuery, which marks the end of a query cycle — any pending
// entries at this point were skipped by the server due to an earlier error.
func (c *conn) drainPendingDescribes() {
	c.stmtMu.Lock()
	c.pendingDescribes = nil
	c.stmtMu.Unlock()
}

func (c *conn) handleBind(m *pgproto.Bind) {
	c.lastBindStmt = m.PreparedStatement
	c.stmtMu.Lock()
	paramOIDs := c.lastParamOIDs
	if m.PreparedStatement != "" {
		if oids, ok := c.preparedStmtOIDs[m.PreparedStatement]; ok {
			paramOIDs = oids
		}
	}
	c.stmtMu.Unlock()
	c.lastBindArgs = make([]string, len(m.Parameters))
	for i, p := range m.Parameters {
		oid := uint32(0)
		if i < len(paramOIDs) {
			oid = paramOIDs[i]
		}
		if isBinaryFormat(m.ParameterFormatCodes, i) {
			c.lastBindArgs[i] = decodeBinaryParam(p, oid)
		} else {
			c.lastBindArgs[i] = string(p)
		}
	}
}

// isBinaryFormat returns true if the i-th parameter uses binary format.
// Per the PostgreSQL protocol, if there is one format code it applies to all parameters.
func isBinaryFormat(codes []int16, i int) bool {
	switch {
	case len(codes) == 0:
		return false
	case len(codes) == 1:
		return codes[0] == 1
	}
	return i < len(codes) && codes[i] == 1
}

// decodeBinaryParam attempts to decode a binary-format parameter into a readable string.
// When oid identifies a timestamp type, the 8-byte PostgreSQL microsecond representation
// is decoded as an RFC3339 string so it can be used directly in parameterised queries
// (including EXPLAIN) without causing "date/time field value out of range" errors.
// For all other types, the byte length is used as a heuristic for common types.
func decodeBinaryParam(p []byte, oid uint32) string {
	if (oid == oidTimestamp || oid == oidTimestampTZ) && len(p) == 8 {
		microsecs := int64(binary.BigEndian.Uint64(p)) //nolint:gosec // interpreting as signed int64
		return decodePGTimestampMicros(microsecs)
	}
	switch len(p) {
	case 1:
		// bool or int8
		return strconv.Itoa(int(int8(p[0]))) //nolint:gosec // interpreting as signed int8
	case 2:
		return strconv.Itoa(int(int16(binary.BigEndian.Uint16(p)))) //nolint:gosec // interpreting as signed int16
	case 4:
		return strconv.FormatInt(int64(int32(binary.BigEndian.Uint32(p))), 10) //nolint:gosec // interpreting as signed int32
	case 8:
		return strconv.FormatInt(int64(binary.BigEndian.Uint64(p)), 10) //nolint:gosec // interpreting as signed int64
	case 16:
		// UUID
		u, err := uuid.FromBytes(p)
		if err == nil {
			return u.String()
		}
	}
	return string(p)
}

// decodePGTimestampMicros converts a PostgreSQL binary timestamp (microseconds since
// 2000-01-01 00:00:00 UTC) to an RFC3339Nano string that PostgreSQL can parse back.
func decodePGTimestampMicros(microsecs int64) string {
	sec := microsecs / 1_000_000
	usec := microsecs % 1_000_000
	if usec < 0 {
		sec--
		usec += 1_000_000
	}
	return time.Unix(sec+pgEpochUnix, usec*1_000).UTC().Format(time.RFC3339Nano)
}

func (c *conn) handleExecute() {
	q := c.lastParse
	if c.lastBindStmt != "" {
		if stored, ok := c.preparedStmts[c.lastBindStmt]; ok {
			q = stored
		}
	}

	r := c.detectTx(q, proxy.OpExecute)

	ev := proxy.Event{
		ID:        c.generateID(),
		Op:        r.op,
		Query:     q,
		Args:      c.lastBindArgs,
		StartTime: time.Now(),
		TxID:      r.txID,
	}
	c.mu.Lock()
	c.pending = &ev
	c.mu.Unlock()
}

func (c *conn) handleCommandComplete(m *pgproto.CommandComplete) {
	c.mu.Lock()
	ev := c.pending
	c.pending = nil
	c.mu.Unlock()
	if ev == nil {
		return
	}
	ev.Duration = time.Since(ev.StartTime)
	ev.RowsAffected = parseRowsAffected(string(m.CommandTag))
	c.emitEvent(*ev)
}

func (c *conn) handleErrorResponse(m *pgproto.ErrorResponse) {
	c.mu.Lock()
	ev := c.pending
	c.pending = nil
	c.mu.Unlock()
	if ev == nil {
		return
	}
	ev.Duration = time.Since(ev.StartTime)
	ev.Error = m.Message
	c.emitEvent(*ev)
}

type txDetectResult struct {
	txID string
	op   proxy.Op // overridden Op for BEGIN/COMMIT/ROLLBACK; zero means keep original
}

// detectTx updates transaction state and returns the txID and Op to use for the current event.
func (c *conn) detectTx(query string, defaultOp proxy.Op) txDetectResult {
	upper := strings.ToUpper(strings.TrimSpace(query))
	switch {
	case strings.HasPrefix(upper, "BEGIN"), strings.HasPrefix(upper, "START TRANSACTION"):
		c.activeTxID = uuid.New().String()
		return txDetectResult{txID: c.activeTxID, op: proxy.OpBegin}
	case strings.HasPrefix(upper, "COMMIT"):
		prev := c.activeTxID
		c.activeTxID = ""
		return txDetectResult{txID: prev, op: proxy.OpCommit}
	case isEndStatement(upper):
		prev := c.activeTxID
		c.activeTxID = ""
		return txDetectResult{txID: prev, op: proxy.OpCommit}
	case isRollbackToSavepoint(upper), isAbortToSavepoint(upper):
		// ROLLBACK [WORK | TRANSACTION] TO [SAVEPOINT] undoes work inside the
		// transaction; the transaction itself stays open. ABORT has no ... TO form
		// (gram.y: ABORT_P opt_transaction), so ABORT ... TO is a syntax error: the
		// server rejects it and leaves the transaction open in the aborted state, so
		// it records no boundary either rather than clearing a transaction the server
		// still holds.
		return txDetectResult{txID: c.activeTxID, op: defaultOp}
	case strings.HasPrefix(upper, "ROLLBACK"), strings.HasPrefix(upper, "ABORT"):
		prev := c.activeTxID
		c.activeTxID = ""
		return txDetectResult{txID: prev, op: proxy.OpRollback}
	}
	return txDetectResult{txID: c.activeTxID, op: defaultOp}
}

// isRollbackToSavepoint reports whether upper is ROLLBACK [WORK | TRANSACTION] TO,
// the statement that undoes work inside a transaction without ending it.
func isRollbackToSavepoint(upper string) bool {
	return isToForm(upper, "ROLLBACK")
}

// isAbortToSavepoint reports whether upper is ABORT [WORK | TRANSACTION] TO.
//
// ABORT is a spelling of ROLLBACK, but PostgreSQL's grammar (gram.y, TransactionStmt)
// has `ROLLBACK opt_transaction TO [SAVEPOINT] name` and `ABORT_P opt_transaction`,
// with no ABORT ... TO production at all. The statement is a syntax error, the server
// rejects it, and the transaction stays open in the aborted state, so it ends nothing.
// It is classified here, with the invalid ROLLBACK TO forms, rather than left to the
// generic ABORT branch, which would clear a transaction the server still holds.
func isAbortToSavepoint(upper string) bool {
	return isToForm(upper, "ABORT")
}

// isToForm reports whether upper is verb [WORK | TRANSACTION] TO, whatever follows.
//
// The words are split rather than prefix-matched so a newline or a tab between them
// does not defeat it, and a trailing semicolon is dropped first so `ROLLBACK TO;`
// and `ROLLBACK TO` - both invalid, neither worth distinguishing - are classified
// the same way instead of landing on opposite sides.
func isToForm(upper, verb string) bool {
	words := strings.Fields(strings.TrimSuffix(strings.TrimSpace(upper), ";"))
	if len(words) < 2 || words[0] != verb {
		return false
	}
	next := 1
	if words[next] == "WORK" || words[next] == "TRANSACTION" {
		next++
	}
	return next < len(words) && words[next] == "TO"
}

// isEndStatement reports whether upper is the END form of COMMIT: END, END WORK
// or END TRANSACTION, optionally followed by a semicolon. It matches the whole
// statement rather than a prefix.
func isEndStatement(upper string) bool {
	switch strings.TrimSpace(strings.TrimSuffix(upper, ";")) {
	case "END", "END WORK", "END TRANSACTION":
		return true
	}
	return false
}

func (c *conn) emitEvent(ev proxy.Event) {
	select {
	case c.events <- ev:
	default:
		// channel full; drop
	}
}

// parseRowsAffected extracts the row count from a CommandComplete tag.
// e.g. "INSERT 0 5" -> 5, "SELECT 3" -> 3, "UPDATE 10" -> 10.
func parseRowsAffected(tag string) int64 {
	parts := strings.Split(tag, " ")
	if len(parts) == 0 {
		return 0
	}
	n, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	return n
}

func isClosedErr(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if netErr, ok := errors.AsType[*net.OpError](err); ok {
		return netErr.Err.Error() == "use of closed network connection"
	}
	return strings.Contains(err.Error(), "closed")
}
