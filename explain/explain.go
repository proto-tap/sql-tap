package explain

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Mode selects between EXPLAIN and EXPLAIN ANALYZE.
type Mode int

const (
	Explain Mode = iota // EXPLAIN (plan only)
	Analyze             // EXPLAIN ANALYZE (plan + actual execution)
)

func (m Mode) String() string {
	switch m {
	case Explain:
		return "EXPLAIN"
	case Analyze:
		return "EXPLAIN ANALYZE"
	}
	return "EXPLAIN"
}

func (m Mode) prefix(driver Driver) string {
	switch driver {
	case MySQL:
		switch m {
		case Explain:
			return "EXPLAIN FORMAT=TREE "
		case Analyze:
			return "EXPLAIN ANALYZE "
		}
	case Postgres, TiDB:
		switch m {
		case Explain:
			return "EXPLAIN "
		case Analyze:
			return "EXPLAIN ANALYZE "
		}
	}
	return "EXPLAIN "
}

// Result holds the output of an EXPLAIN query.
type Result struct {
	Plan     string
	Duration time.Duration
}

// Driver identifies the database driver for EXPLAIN syntax differences.
type Driver int

const (
	Postgres Driver = iota
	MySQL
	TiDB
)

// Client wraps a database connection for running EXPLAIN queries.
type Client struct {
	db     *sql.DB
	driver Driver
}

// NewClient creates a new Client from an existing *sql.DB.
func NewClient(db *sql.DB, driver Driver) *Client {
	return &Client{db: db, driver: driver}
}

// Run executes EXPLAIN or EXPLAIN ANALYZE for the given query with optional args.
// EXPLAIN ANALYZE runs the query, so it is refused with ErrNotReadOnly unless the
// query is clearly read-only. Plain EXPLAIN refuses, with ErrNotPlannable, a query
// that would turn it into EXPLAIN ANALYZE or add a second statement.
func (c *Client) Run(ctx context.Context, mode Mode, query string, args []string) (*Result, error) {
	anyArgs := buildAnyArgs(query, args)

	// MySQL/TiDB cannot parse placeholder ? without args; replace with NULL for plan-only EXPLAIN.
	q := query
	if (c.driver == MySQL || c.driver == TiDB) && len(anyArgs) == 0 {
		q = strings.ReplaceAll(q, "?", "NULL")
	}

	if c.driver == Postgres {
		return c.run(ctx, c.db, mode, "", q, anyArgs)
	}

	// The SQL mode decides where quoted text ends, so read it from the session that gets the query.
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("explain: connect: %w", err)
	}
	defer func() { _ = conn.Close() }()

	var sqlMode string
	if err := conn.QueryRowContext(ctx, "SELECT @@SESSION.sql_mode").Scan(&sqlMode); err != nil {
		return nil, fmt.Errorf("explain: read sql_mode: %w", err)
	}
	return c.run(ctx, conn, mode, sqlMode, q, anyArgs)
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
}

type session interface {
	querier
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

func fetchPlan(ctx context.Context, driver Driver, db querier, query string, args []any) (*Result, error) {
	start := time.Now()

	send := func() (*sql.Rows, error) { return db.QueryContext(ctx, query, args...) }
	if driver != Postgres {
		// MySQL and TiDB refuse to prepare several statements, even with multiStatements=true.
		stmt, err := db.PrepareContext(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("explain: prepare: %w", err)
		}
		defer func() { _ = stmt.Close() }()
		send = func() (*sql.Rows, error) { return stmt.QueryContext(ctx, args...) }
	}

	rows, err := send()
	if err != nil {
		return nil, fmt.Errorf("explain: query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("explain: columns: %w", err)
	}

	var lines []string
	if len(cols) > 1 {
		lines = append(lines, strings.Join(cols, "\t"))
	}
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("explain: scan: %w", err)
		}
		parts := make([]string, len(cols))
		for i, v := range vals {
			parts[i] = v.String
		}
		lines = append(lines, strings.Join(parts, "\t"))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("explain: rows: %w", err)
	}

	return &Result{
		Plan:     strings.Join(lines, "\n"),
		Duration: time.Since(start),
	}, nil
}

// timestampCastRe matches PostgreSQL-style timestamp cast placeholders such as
// $1::TIMESTAMP, $2::TIMESTAMPTZ, $3::TIMESTAMP WITH TIME ZONE, etc.
// The prefix "TIMESTAMP" covers all variants because TIMESTAMPTZ and
// "TIMESTAMP WITH/WITHOUT TIME ZONE" all begin with that substring.
var timestampCastRe = regexp.MustCompile(`(?i)\$(\d+)\s*::\s*TIMESTAMP`)

// pgEpochUnix is the Unix timestamp of PostgreSQL's internal epoch (2000-01-01 00:00:00 UTC).
const pgEpochUnix int64 = 946684800

// buildAnyArgs converts string args to []any for use in QueryContext.
// For args whose corresponding query placeholder is cast to a timestamp type
// (e.g. $2::TIMESTAMP WITH TIME ZONE), it tries to interpret the value as a
// PostgreSQL binary-encoded timestamp (int64 microseconds since 2000-01-01 UTC)
// and converts it to time.Time. This prevents the "date/time field value out of
// range" error that occurs when a captured binary timestamp is re-used as a plain
// string in a parameterized EXPLAIN query.
func buildAnyArgs(query string, args []string) []any {
	tsParams := parseTimestampParams(query)
	anyArgs := make([]any, len(args))
	for i, a := range args {
		if tsParams[i+1] {
			if t, ok := parsePGTimestamp(a); ok {
				anyArgs[i] = t
				continue
			}
		}
		anyArgs[i] = a
	}
	return anyArgs
}

// parseTimestampParams returns the set of 1-indexed parameter numbers that are
// cast to a timestamp type in the query.
func parseTimestampParams(query string) map[int]bool {
	m := make(map[int]bool)
	for _, match := range timestampCastRe.FindAllStringSubmatch(query, -1) {
		if n, err := strconv.Atoi(match[1]); err == nil {
			m[n] = true
		}
	}
	return m
}

// parsePGTimestamp attempts to interpret s as a PostgreSQL binary-encoded
// timestamp: an int64 number of microseconds since 2000-01-01 00:00:00 UTC.
// Returns the corresponding time.Time and true on success.
func parsePGTimestamp(s string) (time.Time, bool) {
	microsecs, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	sec := microsecs / 1_000_000
	usec := microsecs % 1_000_000
	// Normalize: for negative microsecs, usec is negative; carry into sec.
	if usec < 0 {
		sec--
		usec += 1_000_000
	}
	return time.Unix(sec+pgEpochUnix, usec*1_000).UTC(), true
}

// Close closes the underlying database connection.
func (c *Client) Close() error {
	if err := c.db.Close(); err != nil {
		return fmt.Errorf("explain: close: %w", err)
	}
	return nil
}

func (c *Client) run(
	ctx context.Context, db session, mode Mode, sqlMode, query string, args []any,
) (*Result, error) {
	if mode == Analyze {
		if err := checkReadOnly(c.driver, sqlMode, query); err != nil {
			return nil, err
		}
		return c.analyze(ctx, db, query, args)
	}
	if err := checkPlannable(c.driver, sqlMode, query); err != nil {
		return nil, err
	}
	return fetchPlan(ctx, c.driver, db, mode.prefix(c.driver)+query, args)
}

// analyze runs EXPLAIN ANALYZE in a transaction that is always rolled back, which
// covers writes that the query text does not show, such as those made by functions.
func (c *Client) analyze(ctx context.Context, db session, query string, args []any) (*Result, error) {
	// TiDB rejects START TRANSACTION READ ONLY by default, so it relies on the rollback alone.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: c.driver != TiDB})
	if err != nil {
		return nil, fmt.Errorf("explain: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	return fetchPlan(ctx, c.driver, tx, Analyze.prefix(c.driver)+query, args)
}
