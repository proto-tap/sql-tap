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
	_ driver.Rows           = (*textRows)(nil)
	_ driver.Stmt           = (*recorderStmt)(nil)
)

const readSQLMode = "SELECT @@SESSION.sql_mode"

// recorder is a database that logs what it is asked to do. It reports sqlMode as its
// SQL mode and returns no rows for anything else.
type recorder struct {
	sqlMode string
	log     []string
}

// textRows holds the values of a single text column.
type textRows struct {
	values []string
}

func (r *textRows) Columns() []string { return []string{"plan"} }
func (r *textRows) Close() error      { return nil }

func (r *textRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	dest[0] = r.values[0]
	r.values = r.values[1:]
	return nil
}

func (r *recorder) Connect(context.Context) (driver.Conn, error) { return r, nil }
func (r *recorder) Driver() driver.Driver                        { return nil }
func (r *recorder) Close() error                                 { return nil }

func (r *recorder) Prepare(query string) (driver.Stmt, error) {
	r.log = append(r.log, "PREPARE "+query)
	return &recorderStmt{rec: r}, nil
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
	if query == readSQLMode {
		return &textRows{values: []string{r.sqlMode}}, nil
	}
	return &textRows{}, nil
}

type recorderStmt struct {
	rec *recorder
}

func (s *recorderStmt) Close() error  { return nil }
func (s *recorderStmt) NumInput() int { return -1 }

func (s *recorderStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("not supported")
}

func (s *recorderStmt) Query([]driver.Value) (driver.Rows, error) {
	s.rec.log = append(s.rec.log, "EXECUTE")
	return &textRows{}, nil
}

func TestRun_StatementsSent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		driver  explain.Driver
		sqlMode string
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
			want: []string{readSQLMode, "BEGIN READ ONLY", "PREPARE EXPLAIN ANALYZE SELECT NULL", "EXECUTE", "ROLLBACK"},
		},
		{
			name: "tidb analyze", driver: explain.TiDB, mode: explain.Analyze, query: "SELECT 1",
			want: []string{readSQLMode, "BEGIN", "PREPARE EXPLAIN ANALYZE SELECT 1", "EXECUTE", "ROLLBACK"},
		},
		{
			name: "plain explain on a write", driver: explain.Postgres, mode: explain.Explain, query: "DELETE FROM t",
			want: []string{"EXPLAIN DELETE FROM t"},
		},
		{
			name: "mysql plain explain", driver: explain.MySQL, mode: explain.Explain, query: "DELETE FROM t",
			want: []string{readSQLMode, "PREPARE EXPLAIN FORMAT=TREE DELETE FROM t", "EXECUTE"},
		},
		{
			name: "postgres plain explain with options", driver: explain.Postgres, mode: explain.Explain,
			query: "(ANALYZE) DELETE FROM t", refused: explain.ErrNotPlannable,
		},
		{
			name: "mysql plain explain with options", driver: explain.MySQL, mode: explain.Explain,
			query: "ANALYZE DELETE FROM t", want: []string{readSQLMode}, refused: explain.ErrNotPlannable,
		},
		{
			name: "tidb plain explain with options", driver: explain.TiDB, mode: explain.Explain,
			query: "ANALYZE DELETE FROM t", want: []string{readSQLMode}, refused: explain.ErrNotPlannable,
		},
		{
			name: "postgres analyze on a write", driver: explain.Postgres, mode: explain.Analyze, query: "DELETE FROM t",
			refused: explain.ErrNotReadOnly,
		},
		{
			name: "mysql analyze on a write", driver: explain.MySQL, mode: explain.Analyze, query: "DELETE FROM t",
			want: []string{readSQLMode}, refused: explain.ErrNotReadOnly,
		},
		{
			name: "tidb analyze on a write", driver: explain.TiDB, mode: explain.Analyze, query: "DELETE FROM t",
			want: []string{readSQLMode}, refused: explain.ErrNotReadOnly,
		},
		{
			name: "mysql plain explain with a hidden statement", driver: explain.MySQL, mode: explain.Explain,
			sqlMode: "NO_BACKSLASH_ESCAPES", query: `SELECT '\'; DELETE FROM t; -- '`,
			want: []string{readSQLMode}, refused: explain.ErrNotPlannable,
		},
		{
			name: "tidb analyze with a hidden statement", driver: explain.TiDB, mode: explain.Analyze,
			sqlMode: "NO_BACKSLASH_ESCAPES", query: `SELECT '\'; DELETE FROM t; -- '`,
			want: []string{readSQLMode}, refused: explain.ErrNotReadOnly,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := &recorder{sqlMode: tt.sqlMode}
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
