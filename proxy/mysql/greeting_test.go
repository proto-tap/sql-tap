package mysql_test

import (
	"bytes"
	"io"
	"net"
	"testing"
)

func TestShortGreeting(t *testing.T) {
	t.Parallel()

	version := append([]byte{0x0a}, "8.0.0\x00"...)
	tests := []struct {
		name     string
		greeting []byte
	}{
		{"empty", nil},
		{"protocol version only", version[:1]},
		{"unterminated server version", version[:4]},
		{"ends after server version", version},
		{"ends inside lower capabilities", append(bytes.Clone(version), make([]byte, 14)...)},
		{"ends inside upper capabilities", append(bytes.Clone(version), make([]byte, 19)...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			conn, _ := dialThroughProxy(t, func(conn net.Conn) error {
				if err := writeWirePacket(conn, 0, tt.greeting); err != nil {
					return err
				}
				_, err := io.Copy(io.Discard, conn)
				return err //nolint:wrapcheck // discarded by the caller
			})

			got, err := readWirePacket(conn)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tt.greeting) {
				t.Errorf("greeting = %x, want %x", got, tt.greeting)
			}
		})
	}
}
