package mysql_test

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestClientDoesNotWaitForPrepareReply(t *testing.T) {
	t.Parallel()
	c := newWireClient(t, 1)

	const (
		rounds         = 500
		closesPerRound = 20
		otherStmtID    = fakeStmtID + 1
	)
	var batch bytes.Buffer
	for range rounds {
		if err := writeWirePacket(&batch, 0, append([]byte{cmdStmtPrepare}, "SELECT ?"...)); err != nil {
			t.Fatal(err)
		}
		for range closesPerRound {
			closeOther := binary.LittleEndian.AppendUint32([]byte{cmdStmtClose}, otherStmtID)
			if err := writeWirePacket(&batch, 0, closeOther); err != nil {
				t.Fatal(err)
			}
		}
	}

	writeErr := make(chan error, 1)
	go func() {
		_, err := c.conn.Write(batch.Bytes())
		writeErr <- err
	}()
	for range rounds * (1 + c.numParams + 1) {
		c.read(t)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write batch: %v", err)
	}

	c.prepare(t, "SELECT ?")
	assertArgs(t, c.execute(t, []byte{typeLongLong}, bigints(5)), []string{"5"})
}
