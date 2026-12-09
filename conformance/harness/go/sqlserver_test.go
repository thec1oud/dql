package harness

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// SQL Server injects no serialization failure, a replay on no server
// fails, and a database whose DDL fails is dropped.
func TestSQLServerSchema(t *testing.T) {
	ctx := context.Background()
	base := os.Getenv("DQL_TEST_SQLSERVER_URL")
	if base == "" {
		t.Fatal("DQL_TEST_SQLSERVER_URL is not set")
	}
	if err := injectSQLServer(ctx, "", Inject{Class: "SerializationFailure", Times: 1}); err == nil || err.Error() != "no injected failure of class SerializationFailure on SQL Server" {
		t.Error(err)
	}
	if err := injectSQLServer(ctx, "odbc:server=%zz;=", Inject{}); err == nil {
		t.Error("a plan is set on no server")
	}
	// A plan of no times, or of a stall, needs no session of the harness's.
	if injectHelper("deadlock", 0) != "" || injectHelper("lock_timeout", 0) != "" || injectHelper("stall", 1) != "" {
		t.Error("a helper session for no deadlock or lock timeout")
	}
	if err := injectSQLServer(ctx, "", Inject{Delay: "soon", Times: 1}); err == nil {
		t.Error("a bad delay is injected")
	}
	if err := replaySQLServer(ctx, "odbc:server=%zz;=", true); err == nil {
		t.Error("a replay on no server")
	}
	bad := filepath.Join(t.TempDir(), "bad.sql")
	os.WriteFile(bad, []byte("NOT SQL"), 0o644)
	for _, c := range []struct{ base, ddl string }{
		{base, "missing.sql"},
		{base, bad},
		{"%zz", bad},
		{"sqlserver://nobody:wrong@127.0.0.1:1", bad},
	} {
		if _, _, err := databaseSQLServer(ctx, c.base, c.ddl); err == nil {
			t.Errorf("%s on %s: created", c.ddl, c.base)
		}
	}
	for _, f := range []func() error{
		func() error { return runSQLServer(ctx, "odbc:server=%zz;=", "SELECT 1") },
		func() error { return terminateSQLServer(ctx, "sqlserver://nobody:wrong@127.0.0.1:1") },
		func() error { return terminateSQLServer(ctx, "odbc:server=%zz;=") },
	} {
		if err := f(); err == nil {
			t.Error("no error")
		}
	}
}

// A connection to the availability group's listener, the primary's
// address, with read-only intent and a database of the group, is routed to
// the readable secondary, through go-mssqldb as through tedious, so a
// replica's DSN may name the listener when its routing list holds one
// secondary.
func TestSQLServerListener(t *testing.T) {
	base, replicaBase := os.Getenv("DQL_TEST_SQLSERVER_URL"), os.Getenv("DQL_TEST_SQLSERVER_REPLICA_URL")
	if replicaBase == "" {
		t.Skip("DQL_TEST_SQLSERVER_REPLICA_URL is not set")
	}
	ctx := context.Background()
	dsn, drop, err := databaseSQLServer(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(drop)
	replica := replicaOfSQLServer(t, dsn, replicaBase)
	listener, _ := url.Parse(dsn)
	q := listener.Query()
	q.Set("ApplicationIntent", "ReadOnly")
	listener.RawQuery = q.Encode()
	var secondary, routed string
	if err := queryServerName(ctx, replica, &secondary); err != nil {
		t.Fatal(err)
	}
	if err := queryServerName(ctx, listener.String(), &routed); err != nil || routed != secondary {
		t.Errorf("the listener routed to %q, not the secondary %q: %v", routed, secondary, err)
	}
}

// queryServerName reads the name of the server dsn connects to.
func queryServerName(ctx context.Context, dsn string, name *string) error {
	db, err := sql.Open("sqlserver", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.QueryRowContext(ctx, "SELECT @@SERVERNAME").Scan(name)
}
