package executor

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/eyjian/mysh/connection"
	"github.com/eyjian/mysh/metadata"
)

// QueryResult holds the result of a SQL query execution.
type QueryResult struct {
	Columns      []string      // Column names
	Rows         [][]any       // Row data as interface{} slice
	RowCount     int64         // Number of rows returned (for SELECT)
	AffectedRows int64         // Number of rows affected (for DML)
	Duration     time.Duration // Query execution time
	IsQuery      bool          // true for SELECT/SHOW/DESCRIBE, false for DML/DDL
	Error        error         // Error if any
	Warning      string        // Non-critical message (e.g., "Reconnected to server")
	SlowQuery    bool          // true if query exceeded slow query threshold
}

// SafeUpdateError is returned when a DML statement is blocked by safe-updates mode.
type SafeUpdateError struct {
	Query string
}

func (e *SafeUpdateError) Error() string {
	return fmt.Sprintf("Safe update mode: statement blocked (no WHERE/LIMIT clause): %s", e.Query)
}

// ReadOnlyError is returned when a statement is blocked by read-only mode.
type ReadOnlyError struct {
	Query  string
	Reason string // why the statement is considered a write
}

func (e *ReadOnlyError) Error() string {
	return fmt.Sprintf("Read-only mode: statement blocked (%s): %s. Restart mysh with --read-write to allow writes",
		e.Reason, e.Query)
}

// readOnlyHeads lists the statement verbs that may run in read-only mode.
// Anything whose first keyword is not in this list is rejected, so statements
// unknown to this list fail closed.
var readOnlyHeads = map[string]bool{
	"SELECT":   true,
	"SHOW":     true,
	"DESCRIBE": true,
	"DESC":     true,
	"EXPLAIN":  true,
	"WITH":     true,
	"TABLE":    true, // PostgreSQL/MariaDB shorthand for SELECT * FROM
	"VALUES":   true, // PostgreSQL VALUES (...), a plain row source
}

// readOnlyWriteVerbs lists verbs that modify data or schema. A WITH or EXPLAIN
// statement containing any of them is rejected, since both can wrap a write
// (data-modifying CTEs in PostgreSQL, EXPLAIN ANALYZE <DML> really executes it).
// A verb directly followed by "(" is a function call (e.g. REPLACE(...)) and
// does not count.
var readOnlyWriteVerbs = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "REPLACE": true,
	"CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true, "RENAME": true,
	"GRANT": true, "REVOKE": true, "CALL": true,
}

// readOnlySideEffectFuncs lists functions that change server state even when
// called from a SELECT (sequences, locks, admin actions).
var readOnlySideEffectFuncs = map[string]bool{
	// PostgreSQL
	"NEXTVAL": true, "SETVAL": true, "TXID_CURRENT": true, "PG_CURRENT_XACT_ID": true,
	"PG_TERMINATE_BACKEND": true, "PG_CANCEL_BACKEND": true, "PG_RELOAD_CONF": true,
	"PG_STAT_RESET": true, "PG_STAT_RESET_SHARED": true, "PG_STAT_RESET_SINGLE_TABLE_STATS": true,
	"PG_ROTATE_LOGFILE": true, "PG_SWITCH_WAL": true, "PG_SWITCH_XLOG": true,
	"PG_CREATE_RESTORE_POINT": true, "PG_CHECKPOINT": true,
	"PG_START_BACKUP": true, "PG_STOP_BACKUP": true,
	"PG_ADVISORY_LOCK": true, "PG_ADVISORY_XACT_LOCK": true,
	"PG_TRY_ADVISORY_LOCK": true, "PG_TRY_ADVISORY_XACT_LOCK": true,
	"LO_IMPORT": true, "LO_EXPORT": true, "LO_UNLINK": true, "LO_CREATE": true, "LO_CREAT": true,
	"PG_DROP_REPLICATION_SLOT": true, "PG_CREATE_PHYSICAL_REPLICATION_SLOT": true,
	"PG_CREATE_LOGICAL_REPLICATION_SLOT": true, "PG_REPLICATION_ORIGIN_ADVANCE": true,
	"PG_LOGICAL_EMIT_MESSAGE": true, "SET_CONFIG": true,
	"PG_FILE_WRITE": true, "PG_FILE_RENAME": true, "PG_FILE_UNLINK": true,
	// MySQL
	"GET_LOCK": true, "RELEASE_LOCK": true, "RELEASE_ALL_LOCKS": true,
}

// Executor handles SQL statement execution.
type Executor struct {
	pool          *connection.Pool
	meta          *metadata.Cache
	cancel        context.CancelFunc
	safeUpdates   bool          // when true, block UPDATE/DELETE without WHERE/LIMIT
	readOnly      bool          // when true, block every statement that is not a read
	slowThreshold time.Duration // queries slower than this are flagged (0 = disabled)
	txConn        *sql.Conn     // dedicated connection for transaction mode (nil when not in tx)
	inTransaction bool          // true when inside a BEGIN..COMMIT/ROLLBACK block
}

// New creates a new SQL executor. It starts in read-only mode; call
// SetReadOnly(false) to allow writes.
func New(pool *connection.Pool, meta *metadata.Cache) *Executor {
	return &Executor{
		pool:          pool,
		meta:          meta,
		readOnly:      true,
		slowThreshold: 0, // disabled by default
	}
}

// SetReadOnly enables or disables read-only mode.
func (e *Executor) SetReadOnly(enabled bool) {
	e.readOnly = enabled
}

// ReadOnly returns whether read-only mode is enabled.
func (e *Executor) ReadOnly() bool {
	return e.readOnly
}

// SetSafeUpdates enables or disables safe-updates mode.
func (e *Executor) SetSafeUpdates(enabled bool) {
	e.safeUpdates = enabled
}

// SafeUpdates returns whether safe-updates mode is enabled.
func (e *Executor) SafeUpdates() bool {
	return e.safeUpdates
}

// SetSlowThreshold sets the slow query warning threshold.
// A duration of 0 disables slow query warnings.
func (e *Executor) SetSlowThreshold(d time.Duration) {
	e.slowThreshold = d
}

// SlowThreshold returns the current slow query threshold.
func (e *Executor) SlowThreshold() time.Duration {
	return e.slowThreshold
}

// Execute runs a single SQL statement and returns the result.
// If a connection error occurs, it attempts to reconnect and retry once.
// It also detects BEGIN/COMMIT/ROLLBACK to manage transaction mode.
func (e *Executor) Execute(ctx context.Context, query string) (*QueryResult, error) {
	// Check safe-updates before execution
	if e.safeUpdates {
		if err := e.checkSafeUpdates(query); err != nil {
			return nil, err
		}
	}

	// Check read-only mode before anything reaches the database
	if e.readOnly {
		if err := e.checkReadOnly(query); err != nil {
			return nil, err
		}
	}

	// Detect transaction control statements
	upper := strings.ToUpper(strings.TrimSpace(query))
	upper = stripComments(upper)
	upper = strings.TrimSuffix(upper, ";")

	if e.isBeginStatement(upper) {
		return e.beginTransaction(ctx)
	}
	if e.isCommitStatement(upper) {
		return e.commitTransaction(ctx)
	}
	if e.isRollbackStatement(upper) {
		return e.rollbackTransaction(ctx)
	}

	// Intercept "USE <db>" so the switch applies to the whole connection
	// pool, not just the single connection that happens to execute it.
	if dbName, ok := parseUseStatement(query); ok {
		return e.switchDatabase(ctx, dbName)
	}

	result, err := e.executeOnce(ctx, query)
	if err == nil || !connection.IsConnectionError(err) {
		if err == nil && e.slowThreshold > 0 && result.Duration > e.slowThreshold {
			result.SlowQuery = true
		}
		return result, err
	}

	// Connection error — try to reconnect once
	if e.pool != nil && !e.inTransaction {
		if reconnErr := e.pool.Reconnect(); reconnErr != nil {
			return nil, fmt.Errorf("connection lost and reconnect failed: %w", reconnErr)
		}
		// Retry the query after reconnection
		result, err = e.executeOnce(ctx, query)
		if err == nil {
			result.Warning = "Reconnected to server"
			if e.slowThreshold > 0 && result.Duration > e.slowThreshold {
				result.SlowQuery = true
			}
		}
	}
	return result, err
}

// checkSafeUpdates validates that UPDATE/DELETE statements have WHERE or LIMIT clauses.
func (e *Executor) checkSafeUpdates(query string) error {
	upper := strings.ToUpper(strings.TrimSpace(query))

	// Remove leading comments
	upper = stripComments(upper)

	// Only check UPDATE and DELETE statements
	if !strings.HasPrefix(upper, "UPDATE") && !strings.HasPrefix(upper, "DELETE") {
		return nil
	}

	// Check for WHERE or LIMIT clause
	hasWhere := strings.Contains(upper, " WHERE ")
	hasLimit := strings.Contains(upper, " LIMIT ")

	// Also check for case variations at boundaries
	if !hasWhere {
		hasWhere = strings.Contains(upper, "\nWHERE ") || strings.Contains(upper, "\tWHERE ")
	}
	if !hasLimit {
		hasLimit = strings.Contains(upper, "\nLIMIT ") || strings.Contains(upper, "\tLIMIT ")
	}

	if !hasWhere && !hasLimit {
		return &SafeUpdateError{Query: truncate(query, 80)}
	}

	return nil
}

// checkReadOnly rejects every statement that is not a plain read.
//
// It is a whitelist: only SELECT/SHOW/DESCRIBE/EXPLAIN/WITH (plus USE and
// COMMIT/ROLLBACK, which never write) may pass. Reads that do write on the
// server are rejected as well: SELECT ... INTO OUTFILE, locking reads,
// side-effecting functions, writes wrapped in WITH or EXPLAIN, and several
// statements in one string.
func (e *Executor) checkReadOnly(query string) error {
	upper := strings.ToUpper(normalizeForClassify(query))
	upper = strings.TrimSuffix(strings.TrimSpace(upper), ";")
	upper = strings.TrimSpace(upper)

	if upper == "" {
		return nil
	}
	if strings.Contains(upper, ";") {
		return &ReadOnlyError{Query: truncate(query, 80), Reason: "multiple statements in one string"}
	}
	if e.isBeginStatement(upper) {
		return &ReadOnlyError{Query: truncate(query, 80), Reason: "transactions"}
	}
	if e.isCommitStatement(upper) || e.isRollbackStatement(upper) {
		return nil
	}
	if _, ok := parseUseStatement(query); ok {
		return nil
	}

	head := firstWord(upper)
	if !readOnlyHeads[head] {
		return &ReadOnlyError{Query: truncate(query, 80), Reason: "only read statements are allowed"}
	}

	// WITH and EXPLAIN can wrap a write; reject any write verb inside them.
	if head == "WITH" || head == "EXPLAIN" {
		if w := findWord(upper, readOnlyWriteVerbs, false); w != "" {
			return &ReadOnlyError{Query: truncate(query, 80), Reason: w + " inside " + head}
		}
	}

	// SELECT ... INTO OUTFILE/DUMPFILE writes a file on the server.
	if hasWord(upper, "INTO") && (hasWord(upper, "OUTFILE") || hasWord(upper, "DUMPFILE")) {
		return &ReadOnlyError{Query: truncate(query, 80), Reason: "INTO OUTFILE/DUMPFILE"}
	}

	// Locking reads (FOR UPDATE, FOR SHARE, LOCK IN SHARE MODE) take locks
	// that block writers, and database read-only transactions reject them too.
	if isLockingRead(upper) {
		return &ReadOnlyError{Query: truncate(query, 80), Reason: "locking read"}
	}

	if fn := findWord(upper, readOnlySideEffectFuncs, true); fn != "" {
		return &ReadOnlyError{Query: truncate(query, 80), Reason: "function " + fn}
	}

	return nil
}

// normalizeForClassify rewrites a SQL statement so that keyword-based
// classification cannot be fooled: string literals and quoted identifiers are
// blanked out and comments dropped. MySQL's executable /*! ... */ comments
// keep their content, because the server executes it. Backslashes are not
// treated as escapes; that can only mask more text, never less.
func normalizeForClassify(query string) string {
	var b strings.Builder
	b.Grow(len(query))
	n := len(query)

	isSpace := func(c byte) bool {
		return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == 0x0b || c == 0x0c
	}
	skipLine := func(i int) int {
		for i < n && query[i] != '\n' {
			i++
		}
		return i
	}

	for i := 0; i < n; {
		c := query[i]
		switch c {
		case '\'', '"', '`':
			// Blank the whole literal, including the quotes.
			i++
			for i < n && query[i] != c {
				i++
			}
			if i < n {
				i++
			}
			b.WriteByte(' ')
		case '#':
			i = skipLine(i + 1)
			b.WriteByte(' ')
		case '-':
			// "--" starts a comment only when followed by whitespace or EOL.
			if i+1 < n && query[i+1] == '-' && (i+2 >= n || isSpace(query[i+2])) {
				i = skipLine(i + 2)
				b.WriteByte(' ')
				continue
			}
			b.WriteByte(c)
			i++
		case '/':
			if i+1 < n && query[i+1] == '*' {
				if i+2 < n && query[i+2] == '!' {
					// Executable comment: drop only the "/*!NNNNN" opener.
					i += 3
					for i < n && query[i] >= '0' && query[i] <= '9' {
						i++
					}
					continue
				}
				depth := 1
				i += 2
				for i < n && depth > 0 {
					if i+1 < n && query[i] == '/' && query[i+1] == '*' {
						depth++
						i += 2
						continue
					}
					if i+1 < n && query[i] == '*' && query[i+1] == '/' {
						depth--
						i += 2
						continue
					}
					i++
				}
				b.WriteByte(' ')
				continue
			}
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func isWordByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// firstWord returns the leading [A-Za-z0-9_] word of s, or "".
func firstWord(s string) string {
	for i := 0; i < len(s); {
		if !isWordByte(s[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(s) && isWordByte(s[j]) {
			j++
		}
		return s[i:j]
	}
	return ""
}

// words splits an uppercased, normalized statement into its words.
func words(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if !isWordByte(s[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(s) && isWordByte(s[j]) {
			j++
		}
		out = append(out, s[i:j])
		i = j
	}
	return out
}

// hasWord reports whether s contains w as a whole word.
func hasWord(s, w string) bool {
	for _, x := range words(s) {
		if x == w {
			return true
		}
	}
	return false
}

// findWord returns the first word of s that is in set and, when call is true,
// is directly followed by "(" (a function call). It returns "" when there is
// no match.
func findWord(s string, set map[string]bool, call bool) string {
	for i := 0; i < len(s); {
		if !isWordByte(s[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(s) && isWordByte(s[j]) {
			j++
		}
		if set[s[i:j]] {
			k := j
			for k < len(s) && (s[k] == ' ' || s[k] == '\t' || s[k] == '\r' || s[k] == '\n') {
				k++
			}
			if !call || (k < len(s) && s[k] == '(') {
				return s[i:j]
			}
		}
		i = j
	}
	return ""
}

// isLockingRead reports whether an uppercased, normalized SELECT ends in a
// locking clause: FOR UPDATE / FOR SHARE / FOR NO KEY UPDATE / FOR KEY SHARE
// (PostgreSQL and MySQL 8) or LOCK IN SHARE MODE (MySQL 5.7).
func isLockingRead(upper string) bool {
	words := words(upper)
	for i, w := range words {
		switch w {
		case "FOR":
			if i+1 < len(words) {
				switch words[i+1] {
				case "UPDATE", "SHARE", "NO", "KEY":
					return true
				}
			}
		case "LOCK":
			if i+3 < len(words) && words[i+1] == "IN" && words[i+2] == "SHARE" && words[i+3] == "MODE" {
				return true
			}
		}
	}
	return false
}

// stripComments removes SQL comments from the beginning of a query.
func stripComments(query string) string {
	for {
		query = strings.TrimSpace(query)
		if strings.HasPrefix(query, "--") {
			if idx := strings.Index(query, "\n"); idx >= 0 {
				query = query[idx+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(query, "/*") {
			if idx := strings.Index(query, "*/"); idx >= 0 {
				query = query[idx+2:]
				continue
			}
			return ""
		}
		return query
	}
}

// truncate shortens a string to maxLen, appending "..." if truncated.
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// executeOnce runs a single SQL statement without retry logic.
func (e *Executor) executeOnce(ctx context.Context, query string) (*QueryResult, error) {
	start := time.Now()

	// Create a cancellable context with connection timeout
	timeout := 30 * time.Second
	if e.pool != nil && e.pool.ConnTimeout() > 0 {
		timeout = e.pool.ConnTimeout()
	}
	_, cancel := context.WithTimeout(ctx, timeout)
	e.cancel = cancel
	defer cancel()

	query = strings.TrimSpace(query)

	// Remove trailing semicolon for execution
	query = strings.TrimSuffix(query, ";")

	if query == "" {
		return &QueryResult{
			Duration: time.Since(start),
			IsQuery:  false,
		}, nil
	}

	// Check if this is a query (SELECT/SHOW/DESCRIBE/EXPLAIN)
	isQuery := e.isQueryStatement(query)

	result := &QueryResult{
		IsQuery:  isQuery,
		Duration: time.Since(start), // will be updated
	}

	if isQuery {
		var rows *sql.Rows
		var err error
		if e.inTransaction && e.txConn != nil {
			rows, err = e.txConn.QueryContext(ctx, query)
		} else {
			rows, err = e.pool.Query(query)
		}
		if err != nil {
			result.Error = err
			result.Duration = time.Since(start)
			return result, err
		}
		defer rows.Close()

		// Read column names
		cols, err := rows.Columns()
		if err != nil {
			result.Error = err
			result.Duration = time.Since(start)
			return result, err
		}
		result.Columns = cols

		// Read rows
		for rows.Next() {
			row := make([]any, len(cols))
			rowPtrs := make([]any, len(cols))
			for i := range row {
				rowPtrs[i] = &row[i]
			}
			if err := rows.Scan(rowPtrs...); err != nil {
				result.Error = err
				result.Duration = time.Since(start)
				return result, err
			}
			// Convert []byte to string for display
			converted := make([]any, len(row))
			for i, v := range row {
				if b, ok := v.([]byte); ok {
					converted[i] = string(b)
				} else {
					converted[i] = v
				}
			}
			result.Rows = append(result.Rows, converted)
		}
		if err := rows.Err(); err != nil {
			result.Error = err
			result.Duration = time.Since(start)
			return result, err
		}
		result.RowCount = int64(len(result.Rows))
	} else {
		// DML/DDL execution
		var res sql.Result
		var err error
		if e.inTransaction && e.txConn != nil {
			res, err = e.txConn.ExecContext(ctx, query)
		} else {
			res, err = e.pool.Exec(query)
		}
		if err != nil {
			result.Error = err
			result.Duration = time.Since(start)
			return result, err
		}

		affected, _ := res.RowsAffected()
		result.AffectedRows = affected

		// Mark metadata dirty if this is a DDL statement
		if e.IsDDL(query) && e.meta != nil {
			e.meta.MarkDirty()
		}
	}

	result.Duration = time.Since(start)
	return result, nil
}

// ExecuteMulti executes multiple SQL statements separated by semicolons.
func (e *Executor) ExecuteMulti(ctx context.Context, sql string) ([]*QueryResult, error) {
	statements := SplitStatements(sql)
	var results []*QueryResult

	for _, stmt := range statements {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		result, err := e.Execute(ctx, stmt)
		results = append(results, result)
		if err != nil {
			return results, err
		}
	}

	return results, nil
}

// IsDDL checks if the SQL statement is a DDL statement.
func (e *Executor) IsDDL(query string) bool {
	upper := strings.ToUpper(strings.TrimSpace(query))

	// Remove leading comments
	upper = stripComments(upper)

	ddlPrefixes := []string{"CREATE", "ALTER", "DROP", "TRUNCATE", "RENAME", "GRANT", "REVOKE"}
	for _, prefix := range ddlPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// Cancel cancels the currently running query.
func (e *Executor) Cancel() {
	if e.cancel != nil {
		e.cancel()
	}
}

// InTransaction returns whether the executor is currently in transaction mode.
func (e *Executor) InTransaction() bool {
	return e.inTransaction
}

// RollbackTransaction forces a rollback of the current transaction.
// This is used by the \rollback command or when exiting while in a transaction.
func (e *Executor) RollbackTransaction() error {
	if !e.inTransaction || e.txConn == nil {
		return nil
	}
	_, err := e.txConn.ExecContext(context.Background(), "ROLLBACK")
	e.releaseTxConn()
	return err
}

// beginTransaction starts a transaction by acquiring a dedicated connection.
func (e *Executor) beginTransaction(ctx context.Context) (*QueryResult, error) {
	start := time.Now()

	if e.inTransaction {
		return nil, fmt.Errorf("already in transaction")
	}

	conn, err := e.pool.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire connection for transaction: %w", err)
	}

	// Execute BEGIN on the dedicated connection
	_, err = conn.ExecContext(ctx, "BEGIN")
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}

	e.txConn = conn
	e.inTransaction = true

	return &QueryResult{
		Duration:     time.Since(start),
		IsQuery:      false,
		AffectedRows: 0,
		Warning:      "Transaction started",
	}, nil
}

// commitTransaction commits the current transaction and releases the dedicated connection.
func (e *Executor) commitTransaction(ctx context.Context) (*QueryResult, error) {
	start := time.Now()

	if !e.inTransaction || e.txConn == nil {
		return nil, fmt.Errorf("not in transaction")
	}

	_, err := e.txConn.ExecContext(ctx, "COMMIT")
	if err != nil {
		return nil, fmt.Errorf("commit failed: %w", err)
	}

	e.releaseTxConn()

	return &QueryResult{
		Duration:     time.Since(start),
		IsQuery:      false,
		AffectedRows: 0,
	}, nil
}

// rollbackTransaction rolls back the current transaction and releases the dedicated connection.
func (e *Executor) rollbackTransaction(ctx context.Context) (*QueryResult, error) {
	start := time.Now()

	if !e.inTransaction || e.txConn == nil {
		return nil, fmt.Errorf("not in transaction")
	}

	_, err := e.txConn.ExecContext(ctx, "ROLLBACK")
	if err != nil {
		return nil, fmt.Errorf("rollback failed: %w", err)
	}

	e.releaseTxConn()

	return &QueryResult{
		Duration:     time.Since(start),
		IsQuery:      false,
		AffectedRows: 0,
	}, nil
}

// releaseTxConn releases the dedicated transaction connection.
func (e *Executor) releaseTxConn() {
	if e.txConn != nil {
		e.txConn.Close()
		e.txConn = nil
	}
	e.inTransaction = false
}

// isBeginStatement checks if the SQL starts a transaction.
func (e *Executor) isBeginStatement(upper string) bool {
	return upper == "BEGIN" || upper == "START TRANSACTION" ||
		strings.HasPrefix(upper, "START TRANSACTION ")
}

// switchDatabase switches the current database pool-wide.
// It is used for SQL "USE <db>" statements, which must not be executed on a
// single pooled connection: the resulting database selection would be visible
// only to that connection, leaving the rest of the pool on the old (or no)
// database.
func (e *Executor) switchDatabase(ctx context.Context, dbName string) (*QueryResult, error) {
	start := time.Now()

	if e.inTransaction {
		return nil, fmt.Errorf("cannot switch database inside a transaction; COMMIT or ROLLBACK first")
	}
	if e.pool == nil {
		return nil, fmt.Errorf("no connection available")
	}
	if err := e.pool.UseDB(ctx, dbName); err != nil {
		return nil, err
	}
	if e.meta != nil {
		e.meta.MarkDirty()
	}

	return &QueryResult{
		Duration: time.Since(start),
		IsQuery:  false,
		Warning:  "Database changed to " + dbName,
	}, nil
}

// parseUseStatement reports whether query is a "USE <db>" statement and
// returns the target database name, with identifier quotes removed.
func parseUseStatement(query string) (string, bool) {
	s := stripComments(strings.TrimSpace(query))
	s = strings.TrimSuffix(s, ";")
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}

	head := s
	rest := ""
	if i := strings.IndexAny(s, " \t\r\n"); i >= 0 {
		head, rest = s[:i], strings.TrimSpace(s[i+1:])
	}
	if !strings.EqualFold(head, "USE") || rest == "" {
		return "", false
	}

	// Quoted identifier: take the quoted token (`` `db` ``, `"db"`, `'db'`).
	if c := rest[0]; c == '`' || c == '"' || c == '\'' {
		return unquoteIdentifier(rest, c)
	}

	// Bare identifier: take the first token (ignore trailing comments etc.).
	if i := strings.IndexAny(rest, " \t\r\n"); i >= 0 {
		rest = rest[:i]
	}
	if rest == "" {
		return "", false
	}
	return rest, true
}

// unquoteIdentifier strips the surrounding quote character qc from s and
// unescapes doubled quotes (e.g. “a“b“ → `a`b`).
func unquoteIdentifier(s string, qc byte) (string, bool) {
	if len(s) < 2 || s[0] != qc {
		return "", false
	}
	for i := 1; i < len(s); i++ {
		if s[i] != qc {
			continue
		}
		// Doubled quote = escaped literal quote.
		if i+1 < len(s) && s[i+1] == qc {
			i++
			continue
		}
		// Closing quote. Anything significant after it is unexpected.
		if strings.TrimSpace(s[i+1:]) != "" {
			return "", false
		}
		inner := strings.ReplaceAll(s[1:i], string(qc)+string(qc), string(qc))
		return inner, true
	}
	return "", false // unterminated quote
}

// isCommitStatement checks if the SQL commits a transaction.
func (e *Executor) isCommitStatement(upper string) bool {
	return upper == "COMMIT"
}

// isRollbackStatement checks if the SQL rolls back a transaction.
func (e *Executor) isRollbackStatement(upper string) bool {
	return upper == "ROLLBACK"
}

// isQueryStatement determines if the SQL is a query (returns rows).
func (e *Executor) isQueryStatement(query string) bool {
	upper := strings.ToUpper(strings.TrimSpace(query))

	// Remove leading comments
	upper = stripComments(upper)

	queryPrefixes := []string{"SELECT", "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "WITH"}
	for _, prefix := range queryPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// SplitStatements splits SQL text into individual statements by semicolons,
// respecting string literals and comments.
func SplitStatements(sql string) []string {
	var statements []string
	var current strings.Builder
	inString := false
	var stringChar byte

	for i := 0; i < len(sql); i++ {
		c := sql[i]

		// Handle string literals
		if inString {
			current.WriteByte(c)
			if c == '\\' && i+1 < len(sql) {
				i++
				current.WriteByte(sql[i])
				continue
			}
			if c == stringChar {
				inString = false
			}
			continue
		}

		// Handle single-line comments
		if c == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			for i < len(sql) && sql[i] != '\n' {
				current.WriteByte(sql[i])
				i++
			}
			if i < len(sql) {
				current.WriteByte(sql[i])
			}
			continue
		}

		// Handle multi-line comments
		if c == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			current.WriteString("/*")
			i += 2
			for i < len(sql) {
				if i+1 < len(sql) && sql[i] == '*' && sql[i+1] == '/' {
					current.WriteString("*/")
					i += 2
					break
				}
				current.WriteByte(sql[i])
				i++
			}
			i-- // compensate for the for-loop's i++
			continue
		}

		if c == '\'' || c == '"' {
			inString = true
			stringChar = c
			current.WriteByte(c)
			continue
		}

		if c == ';' {
			stmt := strings.TrimSpace(current.String())
			if stmt != "" {
				statements = append(statements, stmt)
			}
			current.Reset()
			continue
		}

		current.WriteByte(c)
	}

	// Don't forget the last statement (without semicolon)
	stmt := strings.TrimSpace(current.String())
	if stmt != "" {
		statements = append(statements, stmt)
	}

	return statements
}

// FormatDuration formats a duration for display.
func FormatDuration(d time.Duration) string {
	if d < time.Millisecond {
		return fmt.Sprintf("%dµs", d.Microseconds())
	}
	if d < time.Second {
		return fmt.Sprintf("%.2fms", float64(d.Microseconds())/1000.0)
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

// NullString is a helper to convert nullable sql.NullString.
func NullString(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

// IsConnectionError checks if an error is caused by a lost connection.
// Deprecated: Use connection.IsConnectionError instead.
func IsConnectionError(err error) bool {
	return connection.IsConnectionError(err)
}
