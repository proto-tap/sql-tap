package explain_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/proto-tap/sql-tap/explain"
)

var (
	_ driver.Connector      = (*recorder)(nil)
	_ driver.Conn           = (*recorder)(nil)
	_ driver.ConnBeginTx    = (*recorder)(nil)
	_ driver.QueryerContext = (*recorder)(nil)
	_ driver.Tx             = (*recorder)(nil)
	_ driver.Rows           = (*recorder)(nil)
)

// recorder is a database that logs what it is asked to do and returns no rows.
type recorder struct {
	log []string
}

func (r *recorder) Connect(context.Context) (driver.Conn, error) { return r, nil }
func (r *recorder) Driver() driver.Driver                        { return nil }
func (r *recorder) Close() error                                 { return nil }
func (r *recorder) Columns() []string                            { return []string{"plan"} }
func (r *recorder) Next([]driver.Value) error                    { return io.EOF }

func (r *recorder) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}

func (r *recorder) Begin() (driver.Tx, error) {
	return nil, errors.New("not supported")
}

func (r *recorder) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts.ReadOnly {
		r.log = append(r.log, "BEGIN READ ONLY")
	} else {
		r.log = append(r.log, "BEGIN")
	}
	return r, nil
}

func (r *recorder) Commit() error {
	r.log = append(r.log, "COMMIT")
	return nil
}

func (r *recorder) Rollback() error {
	r.log = append(r.log, "ROLLBACK")
	return nil
}

func (r *recorder) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	r.log = append(r.log, query)
	return r, nil
}

func TestRun_StatementsSent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		driver  explain.Driver
		mode    explain.Mode
		query   string
		want    []string
		refused error
	}{
		{
			name: "postgres analyze", driver: explain.Postgres, mode: explain.Analyze, query: "SELECT 1",
			want: []string{"BEGIN READ ONLY", "EXPLAIN ANALYZE SELECT 1", "ROLLBACK"},
		},
		{
			name: "mysql analyze", driver: explain.MySQL, mode: explain.Analyze, query: "SELECT ?",
			want: []string{"BEGIN READ ONLY", "EXPLAIN ANALYZE SELECT NULL", "ROLLBACK"},
		},
		{
			name: "tidb analyze", driver: explain.TiDB, mode: explain.Analyze, query: "SELECT 1",
			want: []string{"BEGIN", "EXPLAIN ANALYZE SELECT 1", "ROLLBACK"},
		},
		{
			name: "plain explain on a write", driver: explain.Postgres, mode: explain.Explain, query: "DELETE FROM t",
			want: []string{"EXPLAIN DELETE FROM t"},
		},
		{
			name: "postgres plain explain with options", driver: explain.Postgres, mode: explain.Explain,
			query: "(ANALYZE) DELETE FROM t", refused: explain.ErrNotPlannable,
		},
		{
			name: "mysql plain explain with options", driver: explain.MySQL, mode: explain.Explain,
			query: "ANALYZE DELETE FROM t", refused: explain.ErrNotPlannable,
		},
		{
			name: "tidb plain explain with options", driver: explain.TiDB, mode: explain.Explain,
			query: "ANALYZE DELETE FROM t", refused: explain.ErrNotPlannable,
		},
		{
			name: "postgres analyze on a write", driver: explain.Postgres, mode: explain.Analyze, query: "DELETE FROM t",
			refused: explain.ErrNotReadOnly,
		},
		{
			name: "mysql analyze on a write", driver: explain.MySQL, mode: explain.Analyze, query: "DELETE FROM t",
			refused: explain.ErrNotReadOnly,
		},
		{
			name: "tidb analyze on a write", driver: explain.TiDB, mode: explain.Analyze, query: "DELETE FROM t",
			refused: explain.ErrNotReadOnly,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := &recorder{}
			client := explain.NewClient(sql.OpenDB(rec), tt.driver)
			t.Cleanup(func() { _ = client.Close() })

			_, err := client.Run(t.Context(), tt.mode, tt.query, nil)
			if !errors.Is(err, tt.refused) {
				t.Errorf("got error %v, want %v", err, tt.refused)
			}
			if !slices.Equal(rec.log, tt.want) {
				t.Errorf("sent %q, want %q", rec.log, tt.want)
			}
		})
	}
}
