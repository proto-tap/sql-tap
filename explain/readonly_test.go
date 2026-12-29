package explain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/proto-tap/sql-tap/explain"
)

func TestCheckReadOnly(t *testing.T) {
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
		{"select", all, "SELECT * FROM users WHERE id = 1", ""},
		{"lowercase select", all, "select 1", ""},
		{"parenthesized union", all, "(SELECT 1) UNION (SELECT 2)", ""},
		{"read-only CTE", all, "WITH x AS (SELECT 1) SELECT * FROM x", ""},
		{"table", all, "TABLE users", ""},
		{"values", all, "VALUES (1)", ""},
		{"trailing semicolons", all, "SELECT 1; ; -- done", ""},
		{"leading comments", all, "/* DELETE */ -- UPDATE\nSELECT 1", ""},
		{"optimizer hint", all, "SELECT /*+ MAX_EXECUTION_TIME(1000) */ 1", ""},
		{"keyword in string", all, "SELECT 'DELETE; it''s INTO' FROM t", ""},
		{"keyword inside identifier", all, "SELECT updated_at, is_deleted FROM t", ""},
		{"share column", all, "SELECT share FROM t", ""},
		{"substring for", postgres, "SELECT substring(name FROM 1 FOR 3) FROM t", ""},
		{"quoted identifier", postgres, `SELECT "update" FROM t`, ""},
		{"placeholders", postgres, "SELECT * FROM t WHERE a = $1 AND b = $2", ""},
		{"dollar quotes", postgres, "SELECT $$DELETE$$, $a$ $$; INTO $a$", ""},
		{"nested comment", postgres, "/* a /* b */ DELETE */ SELECT 1", ""},
		{"escape string", postgres, `SELECT E'it\'s; DELETE'`, ""},
		{"continued escape string", postgres, "SELECT E'a'\n'it\\'s; DELETE'", ""},
		{"continued after comments", postgres, "SELECT E'a' -- b'\r -- c\n\t'it\\'s; DELETE'", ""},
		{"continued twice", postgres, "SELECT E'a'\n'b'\n'it\\'s; DELETE'", ""},
		{"continued plain string", postgres, "SELECT 'a'\n'\\' FROM t", ""},
		{"backtick identifier", mysqlLike, "SELECT `update` FROM t", ""},
		{"backslash escape", mysqlLike, `SELECT 'it\'s; DELETE'`, ""},
		{"hash comment", mysqlLike, "# DELETE\nSELECT 1", ""},

		{"empty", all, "", "no statement"},
		{"only a comment", all, "-- nothing", "no statement"},
		{"insert", all, "INSERT INTO t VALUES (1)", "starts with INSERT"},
		{"update", all, "UPDATE t SET a = 1", "starts with UPDATE"},
		{"delete", all, "delete from t", "starts with DELETE"},
		{"replace", mysqlLike, "REPLACE INTO t VALUES (1)", "starts with REPLACE"},
		{"merge", postgres, "MERGE INTO t USING s ON true WHEN MATCHED THEN DO NOTHING", "starts with MERGE"},
		{"create table as", all, "CREATE TABLE x AS SELECT 1", "starts with CREATE"},
		{"call", all, "CALL p()", "starts with CALL"},
		{"execute", all, "EXECUTE p", "starts with EXECUTE"},
		{"comment before delete", all, "/* SELECT */ DELETE FROM t", "starts with DELETE"},
		{"line comment before delete", all, "-- SELECT\nDELETE FROM t", "starts with DELETE"},
		{"options before delete", postgres, "(VERBOSE) DELETE FROM t", "starts with VERBOSE"},
		{"data-modifying CTE", postgres, "WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x", "contains DELETE"},
		{"CTE before update", all, "WITH x AS (SELECT 1) UPDATE t SET a = 1", "contains UPDATE"},
		{"select into", all, "SELECT * INTO copy FROM t", "contains INTO"},
		{"for update", all, "SELECT * FROM t FOR UPDATE", "contains UPDATE"},
		{"for no key update", postgres, "SELECT * FROM t FOR NO KEY UPDATE", "contains UPDATE"},
		{"for share", all, "SELECT * FROM t FOR/**/SHARE", "FOR SHARE"},
		{"for key share", postgres, "SELECT * FROM t FOR KEY SHARE", "FOR KEY"},
		{"lock in share mode", mysqlLike, "SELECT * FROM t LOCK IN SHARE MODE", "LOCK IN SHARE MODE"},
		{"multiple statements", all, "SELECT 1; SELECT 2", "multiple statements"},
		{"statement after string", all, `SELECT 'a'; DROP TABLE t`, "multiple statements"},
		{"executable comment", mysqlLike, "SELECT 1 /*!50000 INTO @x */", "executable comment"},
		{"TiDB executable comment", mysqlLike, "SELECT 1 /*T! INTO @x */", "executable comment"},
		{"double minus is not a comment", mysqlLike, "SELECT 1 --1 INTO @x", "contains INTO"},
		{"comments do not nest", mysqlLike, "/* a /* b */ DELETE FROM t -- */", "starts with DELETE"},
		{"carriage return ends comment", postgres, "-- a\rDELETE FROM t", "starts with DELETE"},
		{"backslash is literal", postgres, `SELECT '\'; DELETE FROM t --'`, "multiple statements"},
		{"statement after continued escape string", postgres,
			"SELECT E'a'\n'\\''; DELETE FROM t; --'", "multiple statements"},
		{"no continuation on the same line", postgres, "SELECT E'a' '\\'; DELETE FROM t --'", "multiple statements"},
		{"no continuation after a block comment", postgres,
			"SELECT E'a' /* b */\n'\\'; DELETE FROM t --'", "multiple statements"},
		{"unterminated continued string", postgres, "SELECT E'a'\n'b", "unterminated quote"},
		{"unterminated string", all, "SELECT 'a", "unterminated quote"},
		{"unterminated dollar quote", postgres, "SELECT $a$ b", "unterminated quote"},
		{"unterminated comment", all, "SELECT 1 /* a", "unterminated comment"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, driver := range tt.drivers {
				err := explain.CheckReadOnly(driver, "", tt.query)
				if tt.refused == "" {
					if err != nil {
						t.Errorf("driver %d: CheckReadOnly(%q) = %v, want nil", driver, tt.query, err)
					}
					continue
				}
				if !errors.Is(err, explain.ErrNotReadOnly) {
					t.Errorf("driver %d: CheckReadOnly(%q) = %v, want ErrNotReadOnly", driver, tt.query, err)
					continue
				}
				if !strings.Contains(err.Error(), tt.refused) || !strings.Contains(err.Error(), "plain EXPLAIN") {
					t.Errorf("driver %d: message %q should contain %q and point to plain EXPLAIN", driver, err, tt.refused)
				}
			}
		})
	}
}

func TestCheckReadOnly_SQLMode(t *testing.T) {
	t.Parallel()

	mysqlLike := []explain.Driver{explain.MySQL, explain.TiDB}
	const (
		noBackslash = "ONLY_FULL_GROUP_BY,NO_BACKSLASH_ESCAPES"
		ansiQuotes  = "ANSI_QUOTES,STRICT_TRANS_TABLES"
	)

	tests := []struct {
		name    string
		drivers []explain.Driver
		sqlMode string
		query   string
		refused string // expected reason; empty when the query is allowed
	}{
		{"trailing backslash", mysqlLike, noBackslash, `SELECT 'C:\'`, ""},
		{"statement after single quotes", mysqlLike, noBackslash, `SELECT '\'; DELETE FROM t; -- '`, "multiple statements"},
		{"statement after double quotes", mysqlLike, noBackslash, `SELECT "\"; DELETE FROM t; -- "`, "multiple statements"},
		{"locking read after single quotes", mysqlLike, noBackslash, `SELECT '\' FROM t FOR UPDATE -- '`, "contains UPDATE"},
		{"locking read after double quotes", mysqlLike, noBackslash, `SELECT "\" FROM t FOR SHARE -- "`, "FOR SHARE"},

		{"escape in string", mysqlLike, ansiQuotes, `SELECT 'it\'s; DELETE'`, ""},
		{"backslash in MySQL identifier", []explain.Driver{explain.MySQL}, ansiQuotes,
			`SELECT 1 AS "\"; DELETE FROM t; -- "`, "multiple statements"},
		{"escape in TiDB identifier", []explain.Driver{explain.TiDB}, ansiQuotes,
			`SELECT 1 AS "\""; DELETE FROM t; -- "`, "multiple statements"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			for _, driver := range tt.drivers {
				err := explain.CheckReadOnly(driver, tt.sqlMode, tt.query)
				if tt.refused == "" {
					if err != nil {
						t.Errorf("driver %d: CheckReadOnly(%q) = %v, want nil", driver, tt.query, err)
					}
					continue
				}
				if !errors.Is(err, explain.ErrNotReadOnly) || !strings.Contains(err.Error(), tt.refused) {
					t.Errorf("driver %d: CheckReadOnly(%q) = %v, want ErrNotReadOnly with %q",
						driver, tt.query, err, tt.refused)
				}
			}
		})
	}
}
