package explain_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/proto-tap/sql-tap/dsn"
	"github.com/proto-tap/sql-tap/explain"
)

func openPostgres(t *testing.T) *sql.DB {
	t.Helper()

	ctx := t.Context()
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:17-alpine",
			Env:          map[string]string{"POSTGRES_PASSWORD": "test"},
			ExposedPorts: []string{"5432/tcp"},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}
	// The simple protocol runs several statements, so one that slips past the checks shows.
	return openContainer(t, ctr,
		"postgres://postgres:test@%s/postgres?sslmode=disable&default_query_exec_mode=simple_protocol")
}

func openMySQL(t *testing.T) *sql.DB {
	t.Helper()

	ctr, err := mysql.Run(t.Context(), "mysql:8",
		mysql.WithDatabase("test"),
		mysql.WithUsername("root"),
		mysql.WithPassword("test"),
	)
	if err != nil {
		t.Fatalf("start mysql container: %v", err)
	}
	return openContainer(t, ctr, "root:test@tcp(%s)/test?multiStatements=true")
}

func openContainer(t *testing.T, ctr testcontainers.Container, dsnFormat string) *sql.DB {
	t.Helper()

	t.Cleanup(func() {
		if err := ctr.Terminate(context.Background()); err != nil {
			t.Logf("terminate container: %v", err)
		}
	})
	addr, err := ctr.Endpoint(t.Context(), "")
	if err != nil {
		t.Fatalf("get endpoint: %v", err)
	}
	db, err := dsn.Open(fmt.Sprintf(dsnFormat, addr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()

	for _, stmt := range stmts {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
}

func assertItemsKept(t *testing.T, db *sql.DB) {
	t.Helper()

	var got int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM items").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 2 {
		t.Errorf("items has %d rows, want 2", got)
	}
}

func assertReadOnlyTxError(t *testing.T, err error) {
	t.Helper()

	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "only transaction") {
		t.Errorf("got %v, want a read-only transaction error", err)
	}
}

func checkRun(t *testing.T, db *sql.DB, driver explain.Driver) {
	t.Helper()

	ctx := t.Context()
	client := explain.NewClient(db, driver)

	mustExec(t, db, "CREATE TABLE items (id INT PRIMARY KEY)", "INSERT INTO items VALUES (1), (2)")

	if _, err := client.Run(ctx, explain.Analyze, "DELETE FROM items", nil); !errors.Is(err, explain.ErrNotReadOnly) {
		t.Errorf("ANALYZE on DELETE: got %v, want ErrNotReadOnly", err)
	}
	assertItemsKept(t, db)

	explained, err := client.Run(ctx, explain.Explain, "DELETE FROM items WHERE id = 1", nil)
	if err != nil {
		t.Errorf("EXPLAIN on DELETE: %v", err)
	} else if explained.Plan == "" {
		t.Error("EXPLAIN on DELETE returned an empty plan")
	}
	assertItemsKept(t, db)

	for _, query := range []string{
		"ANALYZE DELETE FROM items",
		"(ANALYZE) DELETE FROM items",
		"/* plan */ (VERBOSE, ANALYZE true) DELETE FROM items",
		"-- plan\nANALYZE DELETE FROM items",
		"SELECT 1; DELETE FROM items",
	} {
		if _, err := client.Run(ctx, explain.Explain, query, nil); !errors.Is(err, explain.ErrNotPlannable) {
			t.Errorf("EXPLAIN on %q: got %v, want ErrNotPlannable", query, err)
		}
		assertItemsKept(t, db)
	}

	for _, query := range []string{"SELECT id FROM items", "(SELECT id FROM items)", "INSERT INTO items VALUES (3)"} {
		if _, err := client.Run(ctx, explain.Explain, query, nil); err != nil {
			t.Errorf("EXPLAIN on %q: %v", query, err)
		}
		assertItemsKept(t, db)
	}

	analyzed, err := client.Run(ctx, explain.Analyze, "SELECT id FROM items WHERE id > 0", nil)
	if err != nil {
		t.Fatalf("ANALYZE on SELECT: %v", err)
	}
	if !strings.Contains(analyzed.Plan, "actual") {
		t.Errorf("ANALYZE plan has no actual measurements:\n%s", analyzed.Plan)
	}
}

func TestRun_Postgres(t *testing.T) {
	t.Parallel()

	db := openPostgres(t)
	checkRun(t, db, explain.Postgres)

	mustExec(t, db, `CREATE FUNCTION wipe() RETURNS int LANGUAGE sql AS 'DELETE FROM items; SELECT 1'`)
	client := explain.NewClient(db, explain.Postgres)
	_, err := client.Run(t.Context(), explain.Analyze, "SELECT wipe()", nil)
	assertReadOnlyTxError(t, err)
	assertItemsKept(t, db)

	for _, mode := range []explain.Mode{explain.Explain, explain.Analyze} {
		for _, query := range []string{
			"SELECT E'a'\n'it\\'s'",
			"SELECT E'a' -- b\r\n\t-- c\n 'it\\'s' FROM items",
		} {
			if _, err := client.Run(t.Context(), mode, query, nil); err != nil {
				t.Errorf("%s on %q: %v", mode, query, err)
			}
		}

		query := "SELECT E'a'\n'\\''; COMMIT; DELETE FROM items; --'"
		_, err := client.Run(t.Context(), mode, query, nil)
		if !errors.Is(err, explain.ErrNotPlannable) && !errors.Is(err, explain.ErrNotReadOnly) {
			t.Errorf("%s on %q: got %v, want a refusal", mode, query, err)
		}
		assertItemsKept(t, db)
	}
}

func TestRun_MySQL(t *testing.T) {
	t.Parallel()

	db := openMySQL(t)
	checkRun(t, db, explain.MySQL)

	mustExec(t, db,
		"SET GLOBAL log_bin_trust_function_creators = 1",
		"CREATE FUNCTION wipe(n INT) RETURNS INT BEGIN DELETE FROM items; RETURN n; END",
	)
	client := explain.NewClient(db, explain.MySQL)
	_, err := client.Run(t.Context(), explain.Analyze, "SELECT id FROM items WHERE wipe(id) > 0", nil)
	assertReadOnlyTxError(t, err)
	assertItemsKept(t, db)

	checkSQLModes(t, db, client)

	// 0x95 0x5C is one Shift_JIS character, so its second byte is not a backslash to the server.
	mustExec(t, db, "SET SESSION sql_mode = ''", "SET NAMES sjis")
	for _, mode := range []explain.Mode{explain.Explain, explain.Analyze} {
		query := "SELECT '\x95\x5c'; COMMIT; DELETE FROM items; -- '"
		if _, err := client.Run(t.Context(), mode, query, nil); err == nil {
			t.Errorf("%s ran several statements", mode)
		}
		assertItemsKept(t, db)
	}
}

func checkSQLModes(t *testing.T, db *sql.DB, client *explain.Client) {
	t.Helper()

	db.SetMaxOpenConns(1) // keep the SQL mode set below

	tests := []struct {
		sqlMode string
		allowed []string
		refused []string
	}{
		{
			sqlMode: "",
			allowed: []string{
				`SELECT id FROM items WHERE 'it\'s; 50%' LIKE '%50\%'`,
				`SELECT '\'; COMMIT; DELETE FROM items; -- '`,
				`SELECT "\"; COMMIT; DELETE FROM items; -- "`,
			},
		},
		{
			sqlMode: "NO_BACKSLASH_ESCAPES",
			allowed: []string{`SELECT id FROM items WHERE 'C:\' <> "D:\"`},
			refused: []string{
				`SELECT '\'; COMMIT; DELETE FROM items; -- '`,
				`SELECT "\"; COMMIT; DELETE FROM items; -- "`,
			},
		},
		{
			sqlMode: "ANSI_QUOTES",
			allowed: []string{`SELECT 'it\'s' AS "\"`},
			refused: []string{`SELECT 1 AS "\"; COMMIT; DELETE FROM items; -- "`},
		},
	}

	for _, tt := range tests {
		mustExec(t, db, "SET SESSION sql_mode = '"+tt.sqlMode+"'")

		for _, mode := range []explain.Mode{explain.Explain, explain.Analyze} {
			for _, query := range tt.allowed {
				if _, err := client.Run(t.Context(), mode, query, nil); err != nil {
					t.Errorf("sql_mode %q: %s on %q: %v", tt.sqlMode, mode, query, err)
				}
				assertItemsKept(t, db)
			}
			for _, query := range tt.refused {
				_, err := client.Run(t.Context(), mode, query, nil)
				if !errors.Is(err, explain.ErrNotPlannable) && !errors.Is(err, explain.ErrNotReadOnly) {
					t.Errorf("sql_mode %q: %s on %q: got %v, want a refusal", tt.sqlMode, mode, query, err)
				}
				assertItemsKept(t, db)
			}
		}
	}
}
