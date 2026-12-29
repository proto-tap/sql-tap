package mysql_test

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/proto-tap/sql-tap/proxy"
)

const (
	cmdStmtPrepare byte = 0x16
	cmdStmtExecute byte = 0x17
	cmdStmtClose   byte = 0x19

	typeLongLong  byte = 0x08
	typeVarString byte = 0xfd

	fakeStmtID uint32 = 1
)

func writeWirePacket(w io.Writer, seq byte, payload []byte) error {
	pkt := binary.LittleEndian.AppendUint32(nil, uint32(len(payload))) //nolint:gosec // test payloads are tiny
	pkt[3] = seq
	pkt = append(pkt, payload...)
	if _, err := w.Write(pkt); err != nil {
		return fmt.Errorf("write packet: %w", err)
	}
	return nil
}

func readWirePacket(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("read packet header: %w", err)
	}
	payload := make([]byte, int(hdr[0])|int(hdr[1])<<8|int(hdr[2])<<16)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, fmt.Errorf("read packet payload: %w", err)
	}
	return payload, nil
}

// serveFakeMySQL accepts any login, prepares every statement as fakeStmtID with
// numParams parameters, and answers every execution with OK.
func serveFakeMySQL(conn net.Conn, numParams uint8) error {
	okPacket := []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}

	greeting := append([]byte{0x0a}, "8.0.0\x00"...)
	greeting = append(greeting, make([]byte, 44)...)
	if err := writeWirePacket(conn, 0, greeting); err != nil {
		return err
	}
	if _, err := readWirePacket(conn); err != nil {
		return err
	}
	if err := writeWirePacket(conn, 2, okPacket); err != nil {
		return err
	}

	for {
		payload, err := readWirePacket(conn)
		if err != nil {
			return err
		}
		switch payload[0] {
		case cmdStmtPrepare:
			prepareOK := binary.LittleEndian.AppendUint32([]byte{0x00}, fakeStmtID)
			prepareOK = append(prepareOK, 0x00, 0x00)
			prepareOK = binary.LittleEndian.AppendUint16(prepareOK, uint16(numParams))
			prepareOK = append(prepareOK, 0x00, 0x00, 0x00)
			if err := writeWirePacket(conn, 1, prepareOK); err != nil {
				return err
			}
			for i := range numParams {
				if err := writeWirePacket(conn, 2+i, []byte{0x03, 'd', 'e', 'f'}); err != nil {
					return err
				}
			}
			if err := writeWirePacket(conn, 2+numParams, []byte{0xfe, 0x00, 0x00, 0x02, 0x00}); err != nil {
				return err
			}
		case cmdStmtExecute:
			if err := writeWirePacket(conn, 1, okPacket); err != nil {
				return err
			}
		}
	}
}

// wireClient speaks raw packets through the proxy, because go-sql-driver/mysql
// always resends parameter types.
type wireClient struct {
	conn      net.Conn
	events    <-chan proxy.Event
	numParams int
}

// dialThroughProxy connects to a server running serve through a new proxy.
func dialThroughProxy(t *testing.T, serve func(net.Conn) error) (net.Conn, <-chan proxy.Event) {
	t.Helper()

	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = serve(conn)
			}()
		}
	}()

	p, addr := startProxy(t, lis.Addr().String())

	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	return conn, p.Events()
}

func newWireClient(t *testing.T, numParams uint8) wireClient {
	t.Helper()
	conn, events := dialThroughProxy(t, func(conn net.Conn) error {
		return serveFakeMySQL(conn, numParams)
	})
	c := wireClient{conn: conn, events: events, numParams: int(numParams)}
	c.read(t)
	c.write(t, 1, make([]byte, 32))
	c.read(t)
	return c
}

func (c wireClient) read(t *testing.T) {
	t.Helper()
	if _, err := readWirePacket(c.conn); err != nil {
		t.Fatal(err)
	}
}

func (c wireClient) write(t *testing.T, seq byte, payload []byte) {
	t.Helper()
	if err := writeWirePacket(c.conn, seq, payload); err != nil {
		t.Fatal(err)
	}
}

func (c wireClient) prepare(t *testing.T, query string) {
	t.Helper()
	c.write(t, 0, append([]byte{cmdStmtPrepare}, query...))
	for range 1 + c.numParams + 1 {
		c.read(t)
	}
}

// execute sends an execution, leaving out the types if types is nil, and
// returns the arguments the proxy reported for it.
func (c wireClient) execute(t *testing.T, types, values []byte) []string {
	t.Helper()
	payload := binary.LittleEndian.AppendUint32([]byte{cmdStmtExecute}, fakeStmtID)
	payload = append(payload, 0x00)
	payload = binary.LittleEndian.AppendUint32(payload, 1)
	payload = append(payload, make([]byte, (c.numParams+7)/8)...)
	if types == nil {
		payload = append(payload, 0)
	} else {
		payload = append(payload, 1)
		for _, typ := range types {
			payload = append(payload, typ, 0)
		}
	}
	c.write(t, 0, append(payload, values...))
	c.read(t)
	return waitEvent(t, c.events).Args
}

func (c wireClient) closeStmt(t *testing.T) {
	t.Helper()
	c.write(t, 0, binary.LittleEndian.AppendUint32([]byte{cmdStmtClose}, fakeStmtID))
}

func bigints(vals ...uint64) []byte {
	var b []byte
	for _, v := range vals {
		b = binary.LittleEndian.AppendUint64(b, v)
	}
	return b
}

func assertArgs(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q", got, want)
	}
}

func TestReexecuteWithoutTypes(t *testing.T) {
	t.Parallel()
	c := newWireClient(t, 2)
	c.prepare(t, "SELECT ? + ?")

	assertArgs(t, c.execute(t, []byte{typeLongLong, typeLongLong}, bigints(1, 2)), []string{"1", "2"})
	assertArgs(t, c.execute(t, nil, bigints(5, 7)), []string{"5", "7"})
	assertArgs(t, c.execute(t, nil, bigints(254, 200)), []string{"254", "200"})

	assertArgs(t, c.execute(t, []byte{typeVarString, typeVarString}, []byte("\x01a\x02bc")), []string{"a", "bc"})
	assertArgs(t, c.execute(t, nil, []byte("\x02de\x01f")), []string{"de", "f"})
}

func TestCloseDropsRememberedTypes(t *testing.T) {
	t.Parallel()
	c := newWireClient(t, 2)

	c.prepare(t, "SELECT ? + ?")
	assertArgs(t, c.execute(t, []byte{typeLongLong, typeLongLong}, bigints(5, 7)), []string{"5", "7"})
	c.closeStmt(t)
	// The fake server ignores the close, so this reaches the proxy with a closed ID.
	assertArgs(t, c.execute(t, nil, bigints(5, 7)), nil)

	c.prepare(t, "SELECT ? - ?")
	assertArgs(t, c.execute(t, nil, bigints(254, 200)), nil)
}

func TestExecuteMalformedStringLength(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		length []byte
	}{
		{"past the end", []byte{0x0a}},
		{"overflows when added to the offset", binary.LittleEndian.AppendUint64([]byte{0xfe}, 1<<63-1)},
		{"negative as int64", binary.LittleEndian.AppendUint64([]byte{0xfe}, 200<<56)},
		{"wraps to a small negative", binary.LittleEndian.AppendUint64([]byte{0xfe}, 1<<64-1)},
		{"truncated length", []byte{0xfe, 0x01}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newWireClient(t, 1)
			c.prepare(t, "SELECT ?")

			assertArgs(t, c.execute(t, []byte{typeVarString}, tt.length), []string{"?"})
			assertArgs(t, c.execute(t, nil, []byte("\x02ok")), []string{"ok"})
		})
	}
}
