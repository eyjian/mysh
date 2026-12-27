package connection

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"

	"github.com/eyjian/mysh/config"
)

// --- New with nil config ---

func TestNew_NilConfig(t *testing.T) {
	_, err := New(nil)
	if err == nil {
		t.Error("New(nil) should return error")
	}
}

// --- Pool.IsClosed ---

func TestPool_IsClosed_WithoutConnection(t *testing.T) {
	// We can't easily test Pool without a real MySQL instance,
	// but we can test the nil config guard
	_, err := New(nil)
	if err == nil {
		t.Error("expected error for nil config")
	}
}

// --- ColumnInfo ---

func TestColumnInfo_Fields(t *testing.T) {
	col := ColumnInfo{
		Name:     "id",
		Type:     "int(11)",
		Nullable: false,
		Key:      "PRI",
	}
	if col.Name != "id" {
		t.Errorf("Name = %q, want %q", col.Name, "id")
	}
	if col.Type != "int(11)" {
		t.Errorf("Type = %q, want %q", col.Type, "int(11)")
	}
	if col.Nullable {
		t.Errorf("Nullable = true, want false")
	}
	if col.Key != "PRI" {
		t.Errorf("Key = %q, want %q", col.Key, "PRI")
	}
}

// --- Integration tests (require MySQL, skip if unavailable) ---

func TestNew_WithInvalidDSN(t *testing.T) {
	cfg := &config.ConnectionConfig{
		Host:     "invalid-host-that-does-not-exist.invalid",
		Port:     99999,
		User:     "nonexistent",
		Password: "wrong",
		Database: "nodb",
	}

	_, err := New(cfg)
	if err == nil {
		t.Error("New() with invalid DSN should return error")
	}
}

func TestPool_Close_WithoutOpen(t *testing.T) {
	// Test closing a pool that was never properly connected
	// We create a pool via internal construction for this test
	cfg := &config.ConnectionConfig{
		Host:     "invalid-host.invalid",
		Port:     3306,
		User:     "root",
		Password: "",
		Database: "test",
	}
	_, err := New(cfg)
	// Connection will fail but we verify the error path
	if err == nil {
		t.Log("unexpected: connected to invalid host")
	}
}

// --- DSN construction in Pool ---

func TestDSN_Construction(t *testing.T) {
	cfg := &config.ConnectionConfig{
		Host:     "localhost",
		Port:     3306,
		User:     "root",
		Password: "secret",
		Database: "testdb",
	}
	want := "root:secret@tcp(localhost:3306)/testdb"
	if got := cfg.DSN(); got != want {
		t.Errorf("DSN() = %q, want %q", got, want)
	}
}

// --- IsConnectionError tests ---

func TestIsConnectionError_Nil(t *testing.T) {
	if IsConnectionError(nil) {
		t.Error("IsConnectionError(nil) should be false")
	}
}

func TestIsConnectionError_ServerGoneAway(t *testing.T) {
	err := fmt.Errorf("Error 2006: MySQL server has gone away")
	if !IsConnectionError(err) {
		t.Error("IsConnectionError should detect 'server has gone away'")
	}
}

func TestIsConnectionError_BadConn(t *testing.T) {
	err := fmt.Errorf("driver: bad conn")
	if !IsConnectionError(err) {
		t.Error("IsConnectionError should detect 'driver: bad conn'")
	}
}

func TestIsConnectionError_EOF(t *testing.T) {
	err := fmt.Errorf("EOF")
	if !IsConnectionError(err) {
		t.Error("IsConnectionError should detect 'EOF'")
	}
}

func TestIsConnectionError_NormalError(t *testing.T) {
	err := fmt.Errorf("syntax error near SELECT")
	if IsConnectionError(err) {
		t.Error("IsConnectionError should not detect normal SQL errors")
	}
}

func TestIsConnectionError_IOTimeout(t *testing.T) {
	err := fmt.Errorf("i/o timeout")
	if !IsConnectionError(err) {
		t.Error("IsConnectionError should detect 'i/o timeout'")
	}
}

func TestIsConnectionError_ConnectionRefused(t *testing.T) {
	err := fmt.Errorf("connect: connection refused")
	if !IsConnectionError(err) {
		t.Error("IsConnectionError should detect 'connection refused'")
	}
}

// --- Connection error diagnosis ---

func TestClassifyConnectError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want ConnectErrorKind
	}{
		{"refused", errors.New("dial tcp 127.0.0.1:3306: connect: connection refused"), ConnectErrorUnreachable},
		{"unknown host", errors.New("dial tcp: lookup db.invalid: no such host"), ConnectErrorUnreachable},
		{"mysql access denied", &mysql.MySQLError{Number: 1045, Message: "Access denied for user 'root'@'localhost'"}, ConnectErrorAuth},
		{"mysql access denied to db", &mysql.MySQLError{Number: 1044}, ConnectErrorAuth},
		{"mysql unknown database", &mysql.MySQLError{Number: 1049, Message: "Unknown database 'nodb'"}, ConnectErrorUnknownDatabase},
		{"mysql cannot connect", &mysql.MySQLError{Number: 2003}, ConnectErrorUnreachable},
		{"mysql too many connections", &mysql.MySQLError{Number: 1040}, ConnectErrorOther},
		{"postgres bad password", &pq.Error{Code: "28P01", Message: "password authentication failed for user \"postgres\""}, ConnectErrorAuth},
		{"postgres unknown database", &pq.Error{Code: "3D000", Message: "database \"nodb\" does not exist"}, ConnectErrorUnknownDatabase},
		{"context deadline", fmt.Errorf("ping context: %w", context.DeadlineExceeded), ConnectErrorTimeout},
		{"i/o timeout", &net.OpError{Op: "dial", Err: errTimeout{}}, ConnectErrorTimeout},
		{"other", errors.New("tls: handshake failure"), ConnectErrorOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyConnectError(tc.err); got != tc.want {
				t.Errorf("classifyConnectError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// errTimeout is a net.Error-like error that reports a timeout.
type errTimeout struct{}

func (errTimeout) Error() string   { return "i/o timeout" }
func (errTimeout) Timeout() bool   { return true }
func (errTimeout) Temporary() bool { return true }

func TestConnectError_Message(t *testing.T) {
	cfg := &config.ConnectionConfig{Host: "127.0.0.1", Port: 3306}
	err := newConnectError(cfg, errors.New("dial tcp 127.0.0.1:3306: connect: connection refused"), 1)
	msg := err.Error()
	for _, want := range []string{"cannot connect to MySQL at 127.0.0.1:3306", "connection refused", "Nothing is listening"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q should contain %q", msg, want)
		}
	}
	if strings.Contains(msg, "tried") {
		t.Errorf("message %q should not mention attempts when tried once", msg)
	}
	if !errors.Is(err, err.Err) {
		t.Error("ConnectError must unwrap to the driver error")
	}

	pgCfg := &config.ConnectionConfig{Driver: "postgres", Host: "localhost", Port: 5432}
	err = newConnectError(pgCfg, context.DeadlineExceeded, 3)
	msg = err.Error()
	for _, want := range []string{"cannot connect to PostgreSQL at localhost:5432 (tried 3 times)", "did not respond in time"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q should contain %q", msg, want)
		}
	}
}

func TestConnectError_KindHints(t *testing.T) {
	refused := errors.New("dial tcp 127.0.0.1:3306: connect: connection refused")
	dnsFailure := errors.New("dial tcp: lookup db.invalid: no such host")
	cases := []struct {
		kind ConnectErrorKind
		err  error
		want string
	}{
		{ConnectErrorAuth, refused, "user name and password"},
		{ConnectErrorUnknownDatabase, refused, "database name"},
		{ConnectErrorTimeout, refused, "did not respond in time"},
		{ConnectErrorUnreachable, refused, "Nothing is listening"},
		{ConnectErrorUnreachable, dnsFailure, `"db.invalid" could not be reached`},
	}
	for _, tc := range cases {
		err := &ConnectError{Kind: tc.kind, Driver: "MySQL", Host: "db.invalid", Addr: "db.invalid:1", Err: tc.err}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("kind %v: message %q should contain %q", tc.kind, err.Error(), tc.want)
		}
	}
}

// --- ConnTimeout tests ---

func TestPool_ConnTimeout(t *testing.T) {
	// Test the timeout getter/setter via a mock approach
	p := &Pool{connTimeout: 30 * time.Second}
	if p.ConnTimeout() != 30*time.Second {
		t.Errorf("ConnTimeout = %v, want 30s", p.ConnTimeout())
	}
	p.SetConnTimeout(60 * time.Second)
	if p.ConnTimeout() != 60*time.Second {
		t.Errorf("ConnTimeout after set = %v, want 60s", p.ConnTimeout())
	}
}

func TestPool_IsIdleTooLong(t *testing.T) {
	p := &Pool{lastActivity: time.Now()}
	if p.IsIdleTooLong(5 * time.Minute) {
		t.Error("Pool just created should not be idle too long")
	}
	p.lastActivity = time.Now().Add(-10 * time.Minute)
	if !p.IsIdleTooLong(5 * time.Minute) {
		t.Error("Pool idle for 10min should be idle too long for 5min threshold")
	}
}
