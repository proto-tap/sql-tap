package explain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/proto-tap/sql-tap/explain"
)

func TestCheckPlannable(t *testing.T) {
	t.Parallel()

	all := []explain.Driver{explain.Postgres, explain.MySQL, explain.TiDB}
	postgres := []explain.Driver{explain.Postgres}
	mysqlLike := []explain.Driver{explain.MySQL, explain.TiDB}

	tests := []struct {
		name    string
		drivers []explain.Driver
		query   string
		refused string // expected reason; empty when the query is allowed
	}{
		{"select", all, "select 1", ""},
		{"parenthesized select", all, "(SELECT 1)", ""},
		{"nested parentheses", all, "((SELECT 1) UNION (SELECT 2))", ""},
		{"values", all, "VALUES (1)", ""},
		{"table", all, "TABLE t", ""},
		{"insert", all, "INSERT INTO t VALUES (1)", ""},
		{"update", all, "UPDATE t SET a = 1", ""},
		{"delete", all, "DELETE FROM t", ""},
		{"replace", mysqlLike, "REPLACE INTO t VALUES (1)", ""},
		{"merge", postgres, "MERGE INTO t USING s ON true WHEN MATCHED THEN DO NOTHING", ""},
		{"data-modifying CTE", postgres, "WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x", ""},
		{"create table as", postgres, "CREATE TABLE x AS SELECT 1", ""},
		{"locking read", all, "SELECT * FROM t FOR UPDATE", ""},
		{"leading comment", all, "/* ANALYZE */ -- ANALYZE\nDELETE FROM t", ""},
		{"trailing semicolon", all, "DELETE FROM t; -- done", ""},
		{"semicolon in string", all, "SELECT ';'", ""},
		{"analyze column", all, "SELECT analyze FROM t", ""},

		{"analyze", all, "ANALYZE DELETE FROM t", "starts with ANALYZE"},
		{"lowercase analyze", all, "analyze delete from t", "starts with ANALYZE"},
		{"analyze after comments", all, "/* a */ -- b\nANALYZE DELETE FROM t", "starts with ANALYZE"},
		{"analyze glued to a comment", all, "ANALYZE/**/DELETE FROM t", "starts with ANALYZE"},
		{"analyze on a select", all, "ANALYZE SELECT 1", "starts with ANALYZE"},
		{"verbose", postgres, "VERBOSE DELETE FROM t", "starts with VERBOSE"},
		{"option list", postgres, "(ANALYZE) DELETE FROM t", "starts with ANALYZE"},
		{"analyze later in the option list", postgres, "(VERBOSE, ANALYZE true) DELETE FROM t", "starts with VERBOSE"},
		{"comment inside the option list", postgres, "(/* a */ ANALYZE) DELETE FROM t", "starts with ANALYZE"},
		{"quoted option", postgres, `("analyze") DELETE FROM t`, "starts with '"},
		{"british spelling", postgres, "ANALYSE DELETE FROM t", "starts with ANALYSE"},
		{"format before analyze", mysqlLike, "FORMAT=TREE ANALYZE DELETE FROM t", "starts with FORMAT"},
		{"explain", all, "EXPLAIN ANALYZE DELETE FROM t", "starts with EXPLAIN"},
		{"execute", all, "EXECUTE p", "starts with EXECUTE"},
		{"executable comment", mysqlLike, "/*!80000 ANALYZE */ DELETE FROM t", "executable comment"},
		{"TiDB executable comment", mysqlLike, "/*T! ANALYZE */ DELETE FROM t", "executable comment"},
		{"multiple statements", all, "SELECT 1; DELETE FROM t", "multiple statements"},
		{"leading semicolon", all, "; DELETE FROM t", "multiple statements"},
		{"empty", all, "", "no statement"},
		{"only semicolons", all, ";;", "no statement"},
		{"unterminated string", all, "SELECT 'a", "unterminated quote"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, driver := range tt.drivers {
				err := explain.CheckPlannable(driver, "", tt.query)
				if tt.refused == "" {
					if err != nil {
						t.Errorf("driver %d: CheckPlannable(%q) = %v, want nil", driver, tt.query, err)
					}
					continue
				}
				if !errors.Is(err, explain.ErrNotPlannable) || !strings.Contains(err.Error(), tt.refused) {
					t.Errorf("driver %d: CheckPlannable(%q) = %v, want ErrNotPlannable with %q",
						driver, tt.query, err, tt.refused)
				}
			}
		})
	}
}
