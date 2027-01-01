package tui

import (
	"testing"

	tapv1 "github.com/proto-tap/sql-tap/gen/tap/v1"
	"github.com/proto-tap/sql-tap/proxy"
)

// A transaction whose BEGIN never reaches the tap as an op Begin still has a tx
// id on every statement. Reported in #40: with Npgsql and Entity Framework the
// queries share a tx id and the list shows no transaction group.
func TestTransactionGroupsWithoutBeginOp(t *testing.T) {
	m := Model{events: []*tapv1.QueryEvent{
		{Query: "SELECT 1", TxId: "tx-1", Op: int32(proxy.OpExecute)},
		{Query: "SELECT 2", TxId: "tx-1", Op: int32(proxy.OpExecute)},
	}}

	rows, _ := m.rebuildDisplayRows()

	summaries := 0
	for _, row := range rows {
		if row.kind == rowTxSummary {
			summaries++
			if row.txID != "tx-1" {
				t.Fatalf("summary tx id = %q, want tx-1", row.txID)
			}
			if len(row.events) != 2 {
				t.Fatalf("summary covers %d events, want 2", len(row.events))
			}
		}
	}
	if summaries != 1 {
		t.Fatalf("transaction summaries = %d, want 1", summaries)
	}
}
