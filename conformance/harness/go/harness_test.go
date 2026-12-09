package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/thec1oud/dql/runtime/go/dql"
)

// root is the repository root, which schemas' DDL paths are relative to.
var root = filepath.Join("..", "..", "..")

// replicas are, by the URLEnv of a schema's server, the variable naming a
// replica of that server and how to find a database's copy there:
// DQL_TEST_POSTGRES_REPLICA_URL's streaming replica of
// DQL_TEST_POSTGRES_URL's server, DQL_TEST_MYSQL_REPLICA_URL's GTID
// replica of DQL_TEST_MYSQL_URL's, and DQL_TEST_MARIADB_REPLICA_URL's
// GTID replica of DQL_TEST_MARIADB_URL's.
var replicas = map[string]struct {
	env string
	of  func(t *testing.T, dsn, base string) string
}{
	"DQL_TEST_POSTGRES_URL": {"DQL_TEST_POSTGRES_REPLICA_URL", replicaOf},
	"DQL_TEST_MYSQL_URL":    {"DQL_TEST_MYSQL_REPLICA_URL", replicaOfMySQL},
	"DQL_TEST_MARIADB_URL":  {"DQL_TEST_MARIADB_REPLICA_URL", replicaOfMariaDB},
}

// open creates a database of the schema on the server its URLEnv names and
// opens its handle, with the database's copy on its server's replica (see
// replicas) as its replica when replica is set, and at most
// maxConns connections to the primary, 0 meaning the schema's default,
// sending statements in mode. Without that server, a test that needs it is
// skipped.
func open(t *testing.T, s Schema, replica bool, maxConns int, mode dql.StatementMode) Target {
	t.Helper()
	ctx := context.Background()
	base := os.Getenv(s.URLEnv)
	if base == "" && s.URLEnv != "" {
		t.Fatal(s.URLEnv + " is not set")
	}
	rep := replicas[s.URLEnv]
	replicaBase := os.Getenv(rep.env)
	if replica && replicaBase == "" {
		t.Skip(rep.env + " is not set")
	}
	var ddl []string
	for _, f := range s.DDL {
		ddl = append(ddl, filepath.Join(root, f))
	}
	dsn, drop, err := s.Database(ctx, base, ddl...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(drop)
	var replicaDSNs []string
	if replica {
		replicaDSNs = append(replicaDSNs, rep.of(t, dsn, replicaBase))
	}
	rec := &Recorder{}
	db, exec, err := s.Open(ctx, dsn, replicaDSNs, maxConns, mode, dql.WithHooks(rec.Hooks()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(exec.Close)
	target := Target{Schema: s, DB: db, Exec: exec, DSN: dsn, Events: rec}
	if replica {
		target.ReplicaDSN = replicaDSNs[0]
	}
	return target
}

// replicaOf returns the URL of the database at dsn on the replica server at
// base, once the replica has replayed everything the primary had written
// when it was called: the database's creation and its DDL.
func replicaOf(t *testing.T, dsn, base string) string {
	t.Helper()
	ctx := context.Background()
	d, _ := url.Parse(dsn)
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = d.Path
	var lsn string
	if err := query(ctx, dsn, "SELECT pg_current_wal_lsn()::text", &lsn); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var replayed bool
		err := query(ctx, u.String(), "SELECT pg_last_wal_replay_lsn() >= '"+lsn+"'::pg_lsn", &replayed)
		if err == nil && replayed {
			return u.String()
		}
		if time.Now().After(deadline) {
			t.Fatalf("the replica has not replayed %s: %v", lsn, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// replicaOfMariaDB returns the DSN of the database at dsn on the MariaDB
// replica at base, once the replica has replayed everything the primary had
// logged when it was called: the database's creation and its DDL. A
// replica older than MariaDB 11.6 cannot report its lag, so it never enters
// rotation (STANDING-RULES, 2026-12-08), and a scenario on it is skipped.
func replicaOfMariaDB(t *testing.T, dsn, base string) string {
	t.Helper()
	ctx := context.Background()
	d, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysql.ParseDSN(base)
	if err != nil {
		t.Fatal(err)
	}
	primary, err := openMySQL(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	var pos string
	if err := primary.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_binlog_pos").Scan(&pos); err != nil {
		t.Fatal(err)
	}
	replica, err := openMySQL(base)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	var version string
	if err := replica.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if !mariadbLag(version) {
		t.Skipf("MariaDB %s cannot report a replica's lag before 11.6", version)
	}
	var timedOut int
	if err := replica.QueryRowContext(ctx, "SELECT MASTER_GTID_WAIT(?, 10)", pos).Scan(&timedOut); err != nil || timedOut != 0 {
		t.Fatalf("the replica has not replayed %s: %v", pos, err)
	}
	cfg.DBName = d.DBName
	return cfg.FormatDSN()
}

// mariadbLag reports whether a MariaDB server of version, as VERSION()
// gives it, reports a replica's lag: 11.6 and newer.
func mariadbLag(version string) bool {
	var major, minor int
	fmt.Sscanf(version, "%d.%d", &major, &minor)
	return major > 11 || major == 11 && minor >= 6
}

// query runs sql, which returns one value, on a connection of its own to
// dsn, and scans the value into dest.
func query(ctx context.Context, dsn, sql string, dest any) error {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	return c.QueryRow(ctx, sql).Scan(dest)
}

// Every scenario passes on every dialect for Go (guide M4, M6), in each
// statement mode its dialect offers (§26.4), except that a scenario
// requiring a feature a dialect's schema lacks is skipped there, and named
// with the missing features. With DQL_CONFORMANCE_OUTCOMES set, each
// scenario's outcomes are written there, as <mode>/<scenario>.json for
// Postgres and <dialect>/<mode>/<scenario>.json for the others, for CI to
// compare with the TypeScript harness's (guide M5).
func TestScenarios(t *testing.T) {
	out := os.Getenv("DQL_CONFORMANCE_OUTCOMES")
	scs, err := Load(filepath.Join("..", "..", "scenarios"))
	if err != nil {
		t.Fatal(err)
	}
	if len(scs) == 0 {
		t.Fatal("no scenarios")
	}
	for _, dialect := range []string{"postgres", "mysql", "mariadb", "sqlite", "sqlserver"} {
		for _, mode := range []dql.StatementMode{dql.ModePrepare, dql.ModeDescribe, dql.ModeSimple} {
			for _, sc := range scs {
				name := mode.String() + "/" + sc.Name
				dir := filepath.Join(out, mode.String())
				if dialect != "postgres" {
					name, dir = dialect+"/"+name, filepath.Join(out, dialect, mode.String())
				}
				t.Run(name, func(t *testing.T) {
					s, ok := Matrix[dialect][sc.Schema]
					if !ok && dialect == "postgres" {
						t.Fatalf("%s: no schema %s", sc.File, sc.Schema)
					}
					if !ok {
						t.Skipf("%s has no schema %s", dialect, sc.Schema)
					}
					if !slices.Contains(s.Modes, mode) {
						t.Skipf("%s has no %s mode", dialect, mode)
					}
					if missing := Missing(sc, s); len(missing) > 0 {
						t.Skipf("%s lacks %s", dialect, strings.Join(missing, ", "))
					}
					target := open(t, s, sc.Replica, sc.MaxConns, mode)
					outcomes := []Outcome{}
					target.Record = func(o Outcome) { outcomes = append(outcomes, o) }
					for _, p := range Run(context.Background(), sc, target) {
						t.Error(p)
					}
					if out != "" {
						writeOutcomes(t, filepath.Join(dir, sc.Name+".json"), outcomes)
					}
				})
			}
		}
	}
}

// writeOutcomes writes a scenario's outcomes to file as JSON.
func writeOutcomes(t *testing.T, file string, outcomes []Outcome) {
	t.Helper()
	raw, err := json.MarshalIndent(outcomes, "", " ")
	if err == nil {
		err = os.MkdirAll(filepath.Dir(file), 0o755)
	}
	if err == nil {
		err = os.WriteFile(file, append(raw, '\n'), 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// replicaOfMySQL returns the DSN of the database at dsn on the MySQL replica
// at base, once the replica has applied everything the primary had executed
// when it was called: the database's creation and its DDL.
func replicaOfMySQL(t *testing.T, dsn, base string) string {
	t.Helper()
	ctx := context.Background()
	d, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysql.ParseDSN(base)
	if err != nil {
		t.Fatal(err)
	}
	primary, err := openMySQL(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	var executed string
	if err := primary.QueryRowContext(ctx, "SELECT @@GLOBAL.gtid_executed").Scan(&executed); err != nil {
		t.Fatal(err)
	}
	// Not on the database, which the replica may not have created yet.
	replica, err := openMySQL(base)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	var timedOut int
	if err := replica.QueryRowContext(ctx, "SELECT WAIT_FOR_EXECUTED_GTID_SET(?, 10)", executed).Scan(&timedOut); err != nil || timedOut != 0 {
		t.Fatalf("the replica has not applied %s: %v", executed, err)
	}
	cfg.DBName = d.DBName
	return cfg.FormatDSN()
}
