package connection

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"

	"github.com/eyjian/mysh/config"
)

// maxConnectAttempts is how many times New tries the initial connection.
const maxConnectAttempts = 3

// retrySleep is the pause between connection attempts; overridable in tests.
var retrySleep = time.Sleep

// ConnectErrorKind classifies why a connection attempt failed.
type ConnectErrorKind int

const (
	// ConnectErrorUnreachable means nothing accepted the connection:
	// port refused, unknown host or network down.
	ConnectErrorUnreachable ConnectErrorKind = iota
	// ConnectErrorTimeout means the server did not answer within the connect timeout.
	ConnectErrorTimeout
	// ConnectErrorAuth means the server rejected the user name or password.
	ConnectErrorAuth
	// ConnectErrorUnknownDatabase means the server rejected the database name.
	ConnectErrorUnknownDatabase
	// ConnectErrorOther covers every other failure (too many connections, TLS errors, ...).
	ConnectErrorOther
)

// ConnectError is returned when a connection cannot be established. It states
// the cause in plain words while still wrapping the driver's error.
type ConnectError struct {
	Kind     ConnectErrorKind
	Driver   string // display name: "MySQL" or "PostgreSQL"
	Host     string // host that was attempted
	Addr     string // host:port that was attempted
	Attempts int    // number of attempts made
	Err      error  // underlying driver error
}

func (e *ConnectError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "cannot connect to %s at %s", e.Driver, e.Addr)
	if e.Attempts > 1 {
		fmt.Fprintf(&b, " (tried %d times)", e.Attempts)
	}
	fmt.Fprintf(&b, ": %v.", e.Err)
	switch e.Kind {
	case ConnectErrorUnreachable:
		if strings.Contains(e.Err.Error(), "connection refused") {
			b.WriteString(" Nothing is listening at that address: check that the server is running and that the host and port are correct.")
		} else {
			fmt.Fprintf(&b, " The host %q could not be reached: check that the host name is correct and that the server is running.", e.Host)
		}
	case ConnectErrorTimeout:
		b.WriteString(" The server did not respond in time: check the host and port, and that no firewall or VPN is blocking the connection.")
	case ConnectErrorAuth:
		b.WriteString(" Check the user name and password.")
	case ConnectErrorUnknownDatabase:
		b.WriteString(" Check the database name, or leave it empty to connect without selecting one.")
	}
	return b.String()
}

// Unwrap returns the underlying driver error.
func (e *ConnectError) Unwrap() error {
	return e.Err
}

// newConnectError wraps a failed connection attempt for cfg in a ConnectError.
func newConnectError(cfg *config.ConnectionConfig, err error, attempts int) *ConnectError {
	return &ConnectError{
		Kind:     classifyConnectError(err),
		Driver:   driverLabel(cfg.Driver),
		Host:     cfg.Host,
		Addr:     net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Attempts: attempts,
		Err:      err,
	}
}

// driverLabel returns the user-facing name of a driver.
func driverLabel(driver string) string {
	if driver == "postgres" || driver == "pg" {
		return "PostgreSQL"
	}
	return "MySQL"
}

// classifyConnectError maps a failed connection attempt to a ConnectErrorKind.
func classifyConnectError(err error) ConnectErrorKind {
	if err == nil {
		return ConnectErrorOther
	}

	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1044, 1045, 1698: // access denied to database / user / unix socket plugin
			return ConnectErrorAuth
		case 1049: // unknown database
			return ConnectErrorUnknownDatabase
		case 2002, 2003, 2013: // cannot connect / lost connection during handshake
			return ConnectErrorUnreachable
		}
		return ConnectErrorOther
	}

	var pgErr *pq.Error
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "28000", "28P01": // invalid authorization specification / password
			return ConnectErrorAuth
		case "3D000": // invalid catalog name
			return ConnectErrorUnknownDatabase
		}
		return ConnectErrorOther
	}

	if isTimeout(err) {
		return ConnectErrorTimeout
	}
	msg := err.Error()
	for _, s := range []string{"connection refused", "no such host", "name resolution", "network is unreachable", "connection reset"} {
		if strings.Contains(msg, s) {
			return ConnectErrorUnreachable
		}
	}
	return ConnectErrorOther
}

// isTimeout reports whether err is a deadline or network timeout.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isRetryableConnectError reports whether another attempt can plausibly succeed.
// Timeouts and unknown failures may be transient; a refused port, an unknown
// host or rejected credentials are deterministic and fail fast.
func isRetryableConnectError(err error) bool {
	switch classifyConnectError(err) {
	case ConnectErrorTimeout, ConnectErrorOther:
		return true
	}
	return false
}

// pingWithRetry verifies connectivity. It returns the last error (nil on
// success) and the number of attempts made.
func pingWithRetry(db *sql.DB, maxAttempts int) (lastErr error, attempts int) {
	for attempts = 1; ; attempts++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := db.PingContext(ctx)
		cancel()
		if err == nil {
			return nil, attempts
		}
		lastErr = err
		if !isRetryableConnectError(err) || attempts >= maxAttempts {
			return lastErr, attempts
		}
		retrySleep(time.Duration(attempts) * 500 * time.Millisecond)
	}
}

// Pool manages database connections.
type Pool struct {
	db           *sql.DB
	cfg          *config.ConnectionConfig
	adapter      DBAdapter
	closed       bool
	connTimeout  time.Duration // per-query connection timeout (default 30s)
	lastActivity time.Time     // last successful query timestamp

	// openDB opens the underlying *sql.DB for (re)connection. Overridable
	// in tests; nil means sql.Open.
	openDB func(driverName, dsn string) (*sql.DB, error)
}

// New creates a new connection pool and verifies connectivity.
// It retries up to maxRetries times with a timeout.
func New(cfg *config.ConnectionConfig) (*Pool, error) {
	if cfg == nil {
		return nil, fmt.Errorf("connection config is nil")
	}

	adapter := NewAdapter(cfg.Driver)

	dsn := adapter.DSN(
		cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Database, cfg.Charset, cfg.SSLMode)
	db, err := sql.Open(adapter.DriverName(), dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Configure connection pool
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)

	// Verify connectivity
	lastErr, attempts := pingWithRetry(db, maxConnectAttempts)
	if lastErr != nil {
		db.Close()
		return nil, newConnectError(cfg, lastErr, attempts)
	}
	return &Pool{
		db:           db,
		cfg:          cfg,
		adapter:      adapter,
		connTimeout:  30 * time.Second,
		lastActivity: time.Now(),
	}, nil
}

// NewWithDB creates a Pool from an existing *sql.DB (for testing).
func NewWithDB(db *sql.DB, cfg *config.ConnectionConfig) *Pool {
	return &Pool{db: db, cfg: cfg, adapter: NewAdapter(cfg.Driver)}
}

// DB returns the underlying *sql.DB instance.
func (p *Pool) DB() *sql.DB {
	return p.db
}

// Adapter returns the DBAdapter in use.
func (p *Pool) Adapter() DBAdapter {
	return p.adapter
}

// Close closes the connection pool.
func (p *Pool) Close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	return p.db.Close()
}

// Ping verifies the connection is still alive.
func (p *Pool) Ping(ctx context.Context) error {
	return p.db.PingContext(ctx)
}

// IsConnected returns whether the pool is still connected.
func (p *Pool) IsConnected() bool {
	if p.closed || p.db == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	err := p.db.PingContext(ctx)
	cancel()
	return err == nil
}

// Query executes a query that returns rows.
// If the connection has been idle too long and a connection error occurs,
// it attempts to reconnect once and retry.
func (p *Pool) Query(query string, args ...interface{}) (*sql.Rows, error) {
	rows, err := p.db.Query(query, args...)
	if err == nil {
		p.lastActivity = time.Now()
		return rows, nil
	}
	// Connection error — try reconnect and retry
	if p.adapter.IsConnectionError(err) {
		if reconnErr := p.Reconnect(); reconnErr != nil {
			return nil, fmt.Errorf("connection lost and reconnect failed: %w", reconnErr)
		}
		rows, err = p.db.Query(query, args...)
		if err == nil {
			p.lastActivity = time.Now()
		}
	}
	return rows, err
}

// QueryContext executes a query with context that returns rows.
func (p *Pool) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	rows, err := p.db.QueryContext(ctx, query, args...)
	if err == nil {
		p.lastActivity = time.Now()
	}
	return rows, err
}

// Exec executes a query without returning rows.
// If the connection has been idle too long and a connection error occurs,
// it attempts to reconnect once and retry.
func (p *Pool) Exec(query string, args ...interface{}) (sql.Result, error) {
	res, err := p.db.Exec(query, args...)
	if err == nil {
		p.lastActivity = time.Now()
		return res, nil
	}
	// Connection error — try reconnect and retry
	if p.adapter.IsConnectionError(err) {
		if reconnErr := p.Reconnect(); reconnErr != nil {
			return nil, fmt.Errorf("connection lost and reconnect failed: %w", reconnErr)
		}
		res, err = p.db.Exec(query, args...)
		if err == nil {
			p.lastActivity = time.Now()
		}
	}
	return res, err
}

// ExecContext executes a query with context without returning rows.
func (p *Pool) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	res, err := p.db.ExecContext(ctx, query, args...)
	if err == nil {
		p.lastActivity = time.Now()
	}
	return res, err
}

// Conn returns a single dedicated connection from the pool.
// The caller is responsible for closing the connection when done.
// This is used for transaction mode where all statements must run on the same connection.
func (p *Pool) Conn(ctx context.Context) (*sql.Conn, error) {
	return p.db.Conn(ctx)
}

// SetConnTimeout sets the per-query connection timeout.
func (p *Pool) SetConnTimeout(d time.Duration) {
	p.connTimeout = d
}

// ConnTimeout returns the current connection timeout.
func (p *Pool) ConnTimeout() time.Duration {
	return p.connTimeout
}

// LastActivity returns the time of the last successful query.
func (p *Pool) LastActivity() time.Time {
	return p.lastActivity
}

// IsIdleTooLong checks if the connection has been idle longer than the given duration.
func (p *Pool) IsIdleTooLong(idleThreshold time.Duration) bool {
	return time.Since(p.lastActivity) > idleThreshold
}

// IsConnectionError checks if an error is caused by a lost connection.
// This delegates to the adapter's implementation.
func IsConnectionError(err error) bool {
	if err == nil {
		return false
	}
	// Use a generic check that covers both MySQL and PG
	msg := err.Error()
	return strings.Contains(msg, "invalid connection") ||
		strings.Contains(msg, "bad connection") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "EOF") ||
		strings.Contains(msg, "server has gone away") ||
		strings.Contains(msg, "connect: connection refused") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "driver: bad conn") ||
		strings.Contains(msg, "conn closed") ||
		strings.Contains(msg, "connection unexpectedly closed")
}

// CurrentDB returns the currently selected database name.
func (p *Pool) CurrentDB() string {
	name, err := p.adapter.CurrentDB(p.db)
	if err != nil {
		return ""
	}
	return name
}

// CurrentSchema returns the currently active schema name.
// For MySQL this is the same as CurrentDB; for PostgreSQL it is typically "public".
func (p *Pool) CurrentSchema() string {
	name, err := p.adapter.CurrentSchema(p.db)
	if err != nil {
		return ""
	}
	return name
}

// DriverName returns the driver name of the current adapter (e.g., "mysql", "postgres").
func (p *Pool) DriverName() string {
	return p.adapter.DriverName()
}

// UseDB switches the current database.
//
// "USE db" is per-connection session state, but this pool may hold several
// server connections (and opens new ones lazily). Executing "USE db" via
// pool.Exec would only affect one connection, leaving the others (and every
// future connection) on the old database — the classic "No database selected"
// trap. Instead:
//
//   - DSN-based drivers (MySQL): verify the target on one dedicated
//     connection, then rebuild the pool with the new database baked into
//     the DSN so every connection starts on it.
//   - Session-based drivers (PostgreSQL, where UseDB is SET search_path):
//     keep the per-connection behavior.
func (p *Pool) UseDB(ctx context.Context, dbName string) error {
	if dbName == "" {
		return fmt.Errorf("database name is empty")
	}
	if p.closed || p.db == nil {
		return fmt.Errorf("connection is closed")
	}

	if !p.adapter.UseDBViaDSN() {
		// Per-connection semantics only (e.g. SET search_path).
		return p.adapter.UseDB(ctx, p.db, dbName)
	}

	// Validate on a dedicated connection first, so a bad name or missing
	// privilege leaves the current pool untouched.
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to acquire connection: %w", err)
	}
	if err := p.adapter.UseDB(ctx, conn, dbName); err != nil {
		conn.Close()
		return err
	}
	conn.Close()

	// Rebuild the pool so all connections (current and future) start on dbName.
	newCfg := *p.cfg
	newCfg.Database = dbName
	return p.Reset(&newCfg)
}

// Reset re-establishes the connection with a new config.
// The old pool is only closed after the new one is verified, so a failed
// reset does not leave the pool unusable.
func (p *Pool) Reset(cfg *config.ConnectionConfig) error {
	p.cfg = cfg
	p.closed = false
	p.adapter = NewAdapter(cfg.Driver)

	open := p.openDB
	if open == nil {
		open = sql.Open
	}
	db, err := open(p.adapter.DriverName(), p.adapter.DSN(
		cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Database, cfg.Charset, cfg.SSLMode))
	if err != nil {
		return fmt.Errorf("failed to reset connection: %w", err)
	}

	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err = db.PingContext(ctx)
	cancel()
	if err != nil {
		db.Close()
		return newConnectError(cfg, err, 1)
	}

	// Swap: only tear down the old pool once the new one is live.
	if p.db != nil {
		p.db.Close()
	}
	p.db = db
	p.lastActivity = time.Now()
	return nil
}

// IsClosed returns whether the pool has been closed.
func (p *Pool) IsClosed() bool {
	return p.closed
}

// Reconnect attempts to re-establish the connection.
func (p *Pool) Reconnect() error {
	return p.Reset(p.cfg)
}

// Databases returns a list of all accessible databases.
func (p *Pool) Databases() ([]string, error) {
	return p.adapter.Databases(p.db)
}

// Tables returns a list of tables in the current or specified database.
func (p *Pool) Tables(database string) ([]string, error) {
	return p.adapter.Tables(p.db, database)
}

// Columns returns column names for a given table.
func (p *Pool) Columns(database, table string) ([]ColumnInfo, error) {
	return p.adapter.Columns(p.db, database, table)
}

// ColumnInfo holds metadata about a database column.
type ColumnInfo struct {
	Name     string
	Type     string
	Nullable bool
	Key      string
}

// TableIndexInfo holds metadata about a table index.
type TableIndexInfo struct {
	Name      string // Index name
	Columns   string // Column names in the index
	NonUnique bool   // Whether the index allows duplicates
	Type      string // Index type (BTREE, HASH, etc.)
}

// ShowCreateTable returns the CREATE TABLE statement for a table.
func (p *Pool) ShowCreateTable(database, table string) (string, error) {
	return p.adapter.ShowCreateTable(p.db, database, table)
}

// ShowIndexes returns index information for a table.
func (p *Pool) ShowIndexes(database, table string) ([]TableIndexInfo, error) {
	return p.adapter.ShowIndexes(p.db, database, table)
}

// DescribeTableSQL returns the SQL for describing a table.
func (p *Pool) DescribeTableSQL(database, table string) string {
	return p.adapter.DescribeTableSQL(database, table)
}

// DescribeFullSQL returns the SQL for full column info.
func (p *Pool) DescribeFullSQL(database, table string) string {
	return p.adapter.DescribeFullSQL(database, table)
}

// Schemas returns a list of schemas (MySQL: databases, PostgreSQL: schemas).
func (p *Pool) Schemas() ([]string, error) {
	return p.adapter.Schemas(p.db)
}

// Users returns a list of database users.
func (p *Pool) Users() ([]string, error) {
	return p.adapter.Users(p.db)
}

// Views returns a list of views in the given database/schema.
func (p *Pool) Views(database string) ([]string, error) {
	return p.adapter.Views(p.db, database)
}

// ShowFunction returns the definition of a function.
func (p *Pool) ShowFunction(database, function string) (string, error) {
	return p.adapter.ShowFunction(p.db, database, function)
}

// TablePrivileges returns privilege information for a table.
func (p *Pool) TablePrivileges(database, table string) ([]string, error) {
	return p.adapter.TablePrivileges(p.db, database, table)
}

// ListIndexes returns index information for a table (or all tables if table is empty).
func (p *Pool) ListIndexes(database, table string) ([]TableIndexInfo, error) {
	return p.adapter.ListIndexes(p.db, database, table)
}

// SetEncoding sets the client character encoding.
func (p *Pool) SetEncoding(encoding string) error {
	return p.adapter.SetEncoding(p.db, encoding)
}

// GetEncoding returns the current client character encoding.
func (p *Pool) GetEncoding() (string, error) {
	return p.adapter.GetEncoding(p.db)
}
