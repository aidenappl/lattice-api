// Package dbquery runs read-only SQL against a managed database instance.
//
// It exists so agents and operators can read a Lattice-hosted database without
// revealing its credentials: the control plane already holds them, opens a
// short-lived connection, runs one statement inside a READ ONLY transaction and
// always rolls back.
//
// Read-only is enforced in three layers, none of which is trusted alone:
//  1. Classify accepts a single statement whose first keyword is a read verb
//     (SELECT, SHOW, DESCRIBE, EXPLAIN, WITH) and rejects row-locking and
//     file-writing clauses.
//  2. The statement runs inside a READ ONLY transaction, which the server
//     itself refuses to write in.
//  3. The transaction is always rolled back, and a statement timeout plus a
//     row cap bound the cost of a bad query.
package dbquery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

const (
	DEFAULT_ROW_LIMIT = 500
	MAX_ROW_LIMIT     = 5000
	DEFAULT_TIMEOUT   = 15 * time.Second
	MAX_TIMEOUT       = 60 * time.Second
	MAX_SQL_BYTES     = 64 * 1024
)

// ErrNotReadOnly is returned by Classify for any statement it will not run.
var ErrNotReadOnly = errors.New("only a single read-only statement is allowed (SELECT, SHOW, DESCRIBE, EXPLAIN, WITH)")

var readVerbs = map[string]bool{
	"SELECT": true, "SHOW": true, "DESCRIBE": true, "DESC": true,
	"EXPLAIN": true, "WITH": true,
}

// forbidden phrases are matched on the normalised (comment-free, upper-cased,
// whitespace-collapsed) statement. They take locks or write files, which a
// READ ONLY transaction does not stop on every engine.
var forbidden = []string{
	"INTO OUTFILE", "INTO DUMPFILE", "FOR UPDATE", "FOR SHARE",
	"FOR NO KEY UPDATE", "FOR KEY SHARE", "LOCK IN SHARE MODE",
	"GET_LOCK(", "SLEEP(", "PG_SLEEP", "BENCHMARK(",
}

// Classify validates sql and returns it with any trailing semicolon removed.
func Classify(stmt string) (string, error) {
	if len(stmt) > MAX_SQL_BYTES {
		return "", fmt.Errorf("statement is longer than %d bytes", MAX_SQL_BYTES)
	}
	norm, err := normalise(stmt)
	if err != nil {
		return "", err
	}
	norm = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(norm), ";"))
	if norm == "" {
		return "", errors.New("empty statement")
	}
	if strings.Contains(norm, ";") {
		return "", ErrNotReadOnly
	}
	verb := norm
	if i := strings.IndexFunc(norm, func(r rune) bool { return !unicode.IsLetter(r) }); i >= 0 {
		verb = norm[:i]
	}
	if !readVerbs[verb] {
		return "", ErrNotReadOnly
	}
	for _, f := range forbidden {
		if strings.Contains(norm, f) {
			return "", fmt.Errorf("%q is not allowed in a read-only query", strings.TrimSuffix(f, "("))
		}
	}
	trimmed := strings.TrimSpace(stmt)
	trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	return trimmed, nil
}

// normalise strips comments and string/identifier literals (replacing literal
// contents with spaces so keywords inside them don't match), upper-cases and
// collapses whitespace. Literal contents are irrelevant to classification, and
// blanking them means a ';' inside a string doesn't read as a second statement.
func normalise(s string) (string, error) {
	var b strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '-' && i+1 < len(rs) && rs[i+1] == '-', c == '#':
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
			b.WriteRune(' ')
		case c == '/' && i+1 < len(rs) && rs[i+1] == '*':
			// MySQL executable comments (/*! ... */) run their contents: refuse them.
			if i+2 < len(rs) && (rs[i+2] == '!' || rs[i+2] == '+') {
				return "", errors.New("executable comments are not allowed")
			}
			end := strings.Index(string(rs[i+2:]), "*/")
			if end < 0 {
				return "", errors.New("unterminated comment")
			}
			i += 2 + len([]rune(string(rs[i+2:])[:end])) + 1
			b.WriteRune(' ')
		case c == '\'' || c == '"' || c == '`':
			q := c
			i++
			for ; i < len(rs); i++ {
				if rs[i] == '\\' && q != '`' {
					i++
					continue
				}
				if rs[i] == q {
					if i+1 < len(rs) && rs[i+1] == q { // doubled quote
						i++
						continue
					}
					break
				}
			}
			if i >= len(rs) {
				return "", errors.New("unterminated quoted string")
			}
			b.WriteString(" '' ")
		case unicode.IsSpace(c):
			b.WriteRune(' ')
		default:
			b.WriteRune(unicode.ToUpper(c))
		}
	}
	return strings.Join(strings.Fields(b.String()), " "), nil
}

// Target is where and as whom to connect.
type Target struct {
	Engine   string // mysql, mariadb or postgres
	Host     string
	Port     int
	User     string
	Password string
	Database string
}

// Request is one query.
type Request struct {
	SQL     string
	Params  []any
	Limit   int
	Timeout time.Duration
}

// Result is the answer: columns in order and rows as arrays aligned to them.
type Result struct {
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	RowCount   int      `json:"row_count"`
	Truncated  bool     `json:"truncated"`
	DurationMS int64    `json:"duration_ms"`
}

// Run classifies and executes req against t.
func Run(ctx context.Context, t Target, req Request) (*Result, error) {
	stmt, err := Classify(req.SQL)
	if err != nil {
		return nil, err
	}
	if req.Limit <= 0 {
		req.Limit = DEFAULT_ROW_LIMIT
	}
	if req.Limit > MAX_ROW_LIMIT {
		req.Limit = MAX_ROW_LIMIT
	}
	if req.Timeout <= 0 {
		req.Timeout = DEFAULT_TIMEOUT
	}
	if req.Timeout > MAX_TIMEOUT {
		req.Timeout = MAX_TIMEOUT
	}

	driver, dsn, err := dataSource(t, req.Timeout)
	if err != nil {
		return nil, err
	}
	conn, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(ctx, req.Timeout+5*time.Second)
	defer cancel()

	start := time.Now()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // always rolled back; nothing to commit

	secs := int(req.Timeout / time.Second)
	switch t.Engine {
	case "mariadb":
		_, err = tx.ExecContext(ctx, "SET SESSION max_statement_time = "+strconv.Itoa(secs))
	case "mysql":
		_, err = tx.ExecContext(ctx, "SET SESSION MAX_EXECUTION_TIME = "+strconv.Itoa(secs*1000))
	case "postgres":
		_, err = tx.ExecContext(ctx, "SET LOCAL statement_timeout = "+strconv.Itoa(secs*1000))
	}
	if err != nil {
		return nil, fmt.Errorf("set statement timeout: %w", err)
	}

	rows, err := tx.QueryContext(ctx, stmt, req.Params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	res := &Result{Columns: cols, Rows: [][]any{}}
	for rows.Next() {
		if len(res.Rows) == req.Limit {
			res.Truncated = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, v := range vals {
			vals[i] = jsonValue(v)
		}
		res.Rows = append(res.Rows, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.RowCount = len(res.Rows)
	res.DurationMS = time.Since(start).Milliseconds()
	return res, nil
}

func jsonValue(v any) any {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	default:
		return x
	}
}

func dataSource(t Target, timeout time.Duration) (string, string, error) {
	addr := net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
	switch t.Engine {
	case "mysql", "mariadb":
		cfg := mysql.NewConfig()
		cfg.User = t.User
		cfg.Passwd = t.Password
		cfg.Net = "tcp"
		cfg.Addr = addr
		cfg.DBName = t.Database
		cfg.Timeout = 5 * time.Second
		cfg.ReadTimeout = timeout + 5*time.Second
		cfg.WriteTimeout = 10 * time.Second
		cfg.ParseTime = true
		cfg.MultiStatements = false
		cfg.AllowAllFiles = false
		return "mysql", cfg.FormatDSN(), nil
	case "postgres":
		u := url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(t.User, t.Password),
			Host:     addr,
			Path:     "/" + t.Database,
			RawQuery: "sslmode=disable&connect_timeout=5&application_name=lattice-query",
		}
		return "postgres", u.String(), nil
	}
	return "", "", fmt.Errorf("unsupported engine %q", t.Engine)
}
