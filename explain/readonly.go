package explain

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrNotReadOnly reports that EXPLAIN ANALYZE was refused without sending the query.
var ErrNotReadOnly = errors.New("EXPLAIN ANALYZE refused")

// ErrNotPlannable reports that plain EXPLAIN was refused without sending the query.
var ErrNotPlannable = errors.New("EXPLAIN refused")

func refuse(reason string) error {
	return fmt.Errorf(
		"%w: it would run this statement, which is not clearly read-only (%s). "+
			"Use plain EXPLAIN to see the plan without running it",
		ErrNotReadOnly, reason,
	)
}

// checkReadOnly returns an error wrapping ErrNotReadOnly unless query is a single
// statement that is clearly read-only. It errs on the side of refusing: an unquoted
// column named "update" is enough.
func checkReadOnly(driver Driver, sqlMode, query string) error {
	tokens, err := singleStatement(driver, sqlMode, query)
	if err != nil {
		return refuse(err.Error())
	}

	switch first := firstWord(tokens); first {
	case "SELECT", "WITH", "TABLE", "VALUES":
	default:
		return refuse("starts with " + first)
	}

	for i, tok := range tokens {
		next := ""
		if i+1 < len(tokens) {
			next = tokens[i+1]
		}
		switch tok {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "INTO":
			return refuse("contains " + tok)
		case "FOR":
			// FOR UPDATE and FOR NO KEY UPDATE are caught by UPDATE.
			if next == "SHARE" || next == "KEY" {
				return refuse("locks rows with FOR " + next)
			}
		case "LOCK":
			if next == "IN" {
				return refuse("locks rows with LOCK IN SHARE MODE")
			}
		}
	}
	return nil
}

// checkPlannable returns an error wrapping ErrNotPlannable unless query is a single
// statement that EXPLAIN only plans. The first word matters because the server reads
// what follows EXPLAIN as options: "ANALYZE DELETE ..." and "(ANALYZE) DELETE ..."
// would run the statement.
func checkPlannable(driver Driver, sqlMode, query string) error {
	tokens, err := singleStatement(driver, sqlMode, query)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotPlannable, err)
	}

	switch first := firstWord(tokens); first {
	case "SELECT", "WITH", "TABLE", "VALUES",
		"INSERT", "UPDATE", "DELETE", "MERGE", "REPLACE",
		"CREATE", "DECLARE", "REFRESH":
		return nil
	default:
		return fmt.Errorf(
			"%w: starts with %s. Enter the statement alone, without EXPLAIN or its options",
			ErrNotPlannable, first,
		)
	}
}

// singleStatement returns the tokens of query without trailing semicolons, or an
// error if it does not hold exactly one statement.
func singleStatement(driver Driver, sqlMode, query string) ([]string, error) {
	tokens, err := tokenize(driver, sqlMode, query)
	if err != nil {
		return nil, err
	}
	for len(tokens) > 0 && tokens[len(tokens)-1] == ";" {
		tokens = tokens[:len(tokens)-1]
	}
	if firstWord(tokens) == "" {
		return nil, errors.New("no statement found")
	}
	if slices.Contains(tokens, ";") {
		return nil, errors.New("multiple statements")
	}
	return tokens, nil
}

// firstWord returns the first token that is not an opening parenthesis, or "".
func firstWord(tokens []string) string {
	for _, tok := range tokens {
		if tok != "(" {
			return tok
		}
	}
	return ""
}

// tokenize splits query into uppercased unquoted words and single punctuation bytes.
// Comments are dropped and quoted text becomes a "'" token, so neither can be
// mistaken for a keyword. sqlMode is the session's sql_mode on MySQL and TiDB.
func tokenize(driver Driver, sqlMode, query string) ([]string, error) {
	mysqlLike := driver == MySQL || driver == TiDB

	var tokens []string
	for i := 0; i < len(query); {
		rest := query[i:]
		c := query[i]
		switch {
		case isSpace(c):
			i++

		case isLineComment(rest, mysqlLike):
			// PostgreSQL also ends a line comment at a carriage return.
			terminators := "\n\r"
			if mysqlLike {
				terminators = "\n"
			}
			n := strings.IndexAny(rest, terminators)
			if n < 0 {
				return tokens, nil
			}
			i += n + 1

		case strings.HasPrefix(rest, "/*"):
			if mysqlLike && isExecutableComment(rest) {
				return nil, errors.New("contains an executable comment")
			}
			n := blockCommentLen(rest, !mysqlLike)
			if n < 0 {
				return nil, errors.New("unterminated comment")
			}
			i += n

		case c == '\'', c == '"', c == '`' && mysqlLike:
			var n int
			switch {
			case mysqlLike:
				n = quotedLen(rest, mysqlEscapes(driver, sqlMode, c))
			case c == '\'' && endsWithE(query[:i], tokens):
				// E'...' is the only PostgreSQL literal with backslash escapes.
				n = escapeStringLen(rest)
			default:
				n = quotedLen(rest, false)
			}
			if n < 0 {
				return nil, errors.New("unterminated quote")
			}
			tokens = append(tokens, "'")
			i += n

		case c == '$' && !mysqlLike:
			tag := dollarTag(rest)
			if tag == "" {
				tokens = append(tokens, "$")
				i++
				continue
			}
			n := strings.Index(rest[len(tag):], tag)
			if n < 0 {
				return nil, errors.New("unterminated quote")
			}
			tokens = append(tokens, "'")
			i += len(tag) + n + len(tag)

		case isWordStart(c):
			n := 1
			for n < len(rest) && (isWordStart(rest[n]) || isDigit(rest[n]) || rest[n] == '$') {
				n++
			}
			tokens = append(tokens, strings.ToUpper(rest[:n]))
			i += n

		default:
			tokens = append(tokens, string(rune(c)))
			i++
		}
	}
	return tokens, nil
}

// mysqlEscapes reports whether MySQL or TiDB treats a backslash as an escape in text
// quoted with quote.
func mysqlEscapes(driver Driver, sqlMode string, quote byte) bool {
	modes := strings.Split(sqlMode, ",")
	if quote == '`' || slices.Contains(modes, "NO_BACKSLASH_ESCAPES") {
		return false
	}
	// ANSI_QUOTES makes "..." an identifier. MySQL then reads backslashes in it
	// literally, while TiDB still treats them as escapes.
	return quote == '\'' || driver == TiDB || !slices.Contains(modes, "ANSI_QUOTES")
}

// endsWithE reports whether query, already split into tokens, ends with the word E.
func endsWithE(query string, tokens []string) bool {
	return (strings.HasSuffix(query, "E") || strings.HasSuffix(query, "e")) && tokens[len(tokens)-1] == "E"
}

// isLineComment reports whether s starts a line comment. MySQL needs whitespace
// after "--"; without it, "--" is a double minus.
func isLineComment(s string, mysqlLike bool) bool {
	if mysqlLike && s[0] == '#' {
		return true
	}
	if !strings.HasPrefix(s, "--") {
		return false
	}
	return !mysqlLike || len(s) == 2 || s[2] <= ' '
}

// isExecutableComment matches comments whose body the server may run:
// /*! (MySQL), /*M! (MariaDB) and /*T! (TiDB).
func isExecutableComment(s string) bool {
	return strings.HasPrefix(s, "/*!") || strings.HasPrefix(s, "/*M!") || strings.HasPrefix(s, "/*T!")
}

// blockCommentLen returns the length of the block comment s starts with, or -1.
func blockCommentLen(s string, nested bool) int {
	depth := 1
	for i := 2; i+1 < len(s); {
		switch {
		case s[i] == '*' && s[i+1] == '/':
			i += 2
			depth--
			if depth == 0 {
				return i
			}
		case nested && s[i] == '/' && s[i+1] == '*':
			i += 2
			depth++
		default:
			i++
		}
	}
	return -1
}

// quotedLen returns the length of the quoted text s starts with, or -1.
func quotedLen(s string, backslash bool) int {
	quote := s[0]
	for i := 1; i < len(s); i++ {
		switch {
		case backslash && s[i] == '\\':
			i++
		case s[i] != quote:
		case i+1 < len(s) && s[i+1] == quote:
			i++
		default:
			return i + 1
		}
	}
	return -1
}

// escapeStringLen returns the length of the PostgreSQL E'...' string whose opening
// quote s starts with, or -1. The escapes also apply to the fragments that continue it.
func escapeStringLen(s string) int {
	end := 0
	for {
		n := quotedLen(s[end:], true)
		if n < 0 {
			return -1
		}
		end += n
		gap := continuationGap(s[end:])
		if gap < 0 {
			return end
		}
		end += gap
	}
}

// continuationGap returns the distance from the end of a PostgreSQL string to the
// quote that continues it, or -1. Only whitespace and line comments may lie between
// them, with at least one newline.
func continuationGap(s string) int {
	newline := false
	for i := 0; i < len(s); {
		switch {
		case s[i] == '\n' || s[i] == '\r':
			newline = true
			i++
		case isSpace(s[i]):
			i++
		case strings.HasPrefix(s[i:], "--"):
			n := strings.IndexAny(s[i:], "\n\r")
			if n < 0 {
				return -1
			}
			i += n
		case s[i] == '\'' && newline:
			return i
		default:
			return -1
		}
	}
	return -1
}

// dollarTag returns the opening $tag$ that s starts with, or "" if there is none.
func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == '$':
			return s[:i+1]
		case isWordStart(s[i]), i > 1 && isDigit(s[i]):
		default:
			return ""
		}
	}
	return ""
}

func isSpace(c byte) bool {
	return c == ' ' || (c >= '\t' && c <= '\r')
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isWordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}
