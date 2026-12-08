// Package dqlmysql is the dql executor's driver for MySQL and MariaDB, on
// go-sql-driver/mysql (design record §22). It turns the values the driver
// decodes into the driver-neutral form of dql.Row, and dql's host types into
// values the driver encodes, so generated code holds no driver types.
//
//	exec, err := dql.New(ctx, dqlmysql.New(), dialect, cfg)
//
// Every connection reports the rows an UPDATE matched rather than those it
// changed, which is what the generated code counts, reads time values in
// UTC, the session time zone the dialect sets, and reports the ID of the
// last row an insert numbered, by which the runtime re-reads a written row
// (§20.1). A statement whose context ends is killed on the server, as a
// Postgres one is canceled.
package dqlmysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/thec1oud/dql/runtime/go/dql"
)

// Driver is a dql.Driver on go-sql-driver/mysql.
type Driver struct{}

// New returns the driver.
func New() *Driver { return &Driver{} }

// newConnector is mysql.NewConnector, replaced by tests.
var newConnector = mysql.NewConnector

// Open returns a pool for c.DSN, written in the driver's DSN syntax. Each
// new connection runs c.Setup. In simple mode the driver writes values
// into the statement text instead of preparing it (§26.4).
func (d *Driver) Open(_ context.Context, c dql.PoolConfig) (dql.Pool, error) {
	cfg, err := mysql.ParseDSN(c.DSN)
	if err != nil {
		return nil, err
	}
	cfg.ClientFoundRows = true
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.InterpolateParams = c.Mode == dql.ModeSimple
	connector, err := newConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(&setupConnector{Connector: connector, setup: c.Setup})
	if c.MaxConns > 0 {
		db.SetMaxOpenConns(c.MaxConns)
		db.SetMaxIdleConns(c.MaxConns)
	}
	return &pool{db: db, kill: func(id int64) { killQuery(connector, id) }}, nil
}

// rawConn is what go-sql-driver/mysql's connections implement.
type rawConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.NamedValueChecker
	driver.SessionResetter
	driver.Validator
}

// idConn is a connection with its ID on the server.
type idConn struct {
	rawConn
	id int64
}

// setupConnector runs the setup statements on each new connection, and
// learns its ID.
type setupConnector struct {
	driver.Connector
	setup []string
}

func (s *setupConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := s.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	raw := c.(rawConn)
	for _, q := range s.setup {
		if _, err := raw.ExecContext(ctx, q, nil); err != nil {
			c.Close()
			return nil, err
		}
	}
	// CONNECTION_ID() is unsigned on MySQL and signed on MariaDB.
	r, err := raw.QueryContext(ctx, "SELECT CAST(CONNECTION_ID() AS SIGNED)", nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	defer r.Close()
	// The query returns one row, of a BIGINT.
	v := make([]driver.Value, 1)
	_ = r.Next(v)
	id, _ := v[0].(int64)
	return &idConn{rawConn: raw, id: id}, nil
}

// killTimeout bounds a kill: connecting and running KILL QUERY.
var killTimeout = 10 * time.Second

// killQuery kills the statement connection id runs, on a connection of its
// own made by connector. A kill that fails leaves the statement to end by
// itself.
func killQuery(connector driver.Connector, id int64) {
	ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
	defer cancel()
	c, err := connector.Connect(ctx)
	if err != nil {
		return
	}
	defer c.Close()
	c.(driver.ExecerContext).ExecContext(ctx, "KILL QUERY "+strconv.FormatInt(id, 10), nil)
}

// Native returns the fields of a *mysql.MySQLError: its number as the code,
// and the names its message carries (native).
func (d *Driver) Native(err error) (dql.NativeError, bool) {
	var e *mysql.MySQLError
	if !errors.As(err, &e) {
		return dql.NativeError{}, false
	}
	return native(e.Number, e.Message), true
}

// Broken reports whether err is a failure to connect, a network error, or
// a use of a broken or closed connection.
func (d *Driver) Broken(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, driver.ErrBadConn) || errors.Is(err, mysql.ErrInvalidConn) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed)
}

type pool struct {
	db *sql.DB
	// kill kills the statement a connection runs, by its ID.
	kill func(id int64)
}

func (p *pool) Acquire(ctx context.Context) (dql.Conn, error) {
	c, err := p.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var id int64
	// The connection is open, so Raw runs.
	_ = c.Raw(func(dc any) error {
		id = dc.(*idConn).id
		return nil
	})
	return &conn{c: c, id: id, kill: p.kill}, nil
}

func (p *pool) Close() { p.db.Close() }

// conn is one connection. It runs transaction control as statements, so
// it knows when a transaction is open: a connection released in one is
// discarded.
type conn struct {
	c  *sql.Conn
	tx bool
	// id is the connection's ID on the server, and kill kills the
	// statement a connection runs by its ID.
	id   int64
	kill func(id int64)
	// stop ends the watch over the running statement, if any (watch).
	stop func()
	// killed: a kill was sent, and may reach a later statement, so the
	// connection is discarded on release.
	killed bool
}

// watch kills the statement the connection is about to run once ctx ends,
// until unwatch. go-sql-driver/mysql only closes its connection, and the
// server would run the statement on to its end, so that a write outside a
// transaction, such as an INSERT ... RETURNING, would commit after its
// call failed. TypeScript's adapter kills a statement the same way.
func (c *conn) watch(ctx context.Context) {
	c.unwatch()
	var once sync.Once
	kill := func() { once.Do(func() { c.kill(c.id) }) }
	after := context.AfterFunc(ctx, kill)
	c.stop = func() {
		after()
		// The driver may see ctx end, and the statement return, before
		// the watch starts: once ctx has ended, the kill is sent here if
		// the watch did not send it, or waited for if it is under way, so
		// that it reaches no statement this connection runs later.
		if ctx.Err() != nil {
			kill()
			c.killed = true
		}
	}
}

// unwatch ends the watch over the running statement.
func (c *conn) unwatch() {
	if c.stop != nil {
		c.stop()
		c.stop = nil
	}
}

// Query runs q, killing it if ctx ends before its rows are closed.
func (c *conn) Query(ctx context.Context, q string, args []any, _ []string) (dql.Rows, error) {
	vals, err := arguments(args)
	if err != nil {
		return nil, err
	}
	c.watch(ctx)
	r, err := c.c.QueryContext(ctx, q, vals...)
	if err != nil {
		c.unwatch()
		return nil, err
	}
	// The rows are open, so their column types are known.
	types, _ := r.ColumnTypes()
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = t.DatabaseTypeName()
	}
	return &rows{r: r, types: names, c: c}, nil
}

func (c *conn) Exec(ctx context.Context, q string, args []any, types []string) (int64, error) {
	n, _, err := c.ExecID(ctx, q, args, types)
	return n, err
}

// ExecID runs a statement and returns how many rows it matched and the
// last insert ID.
func (c *conn) ExecID(ctx context.Context, q string, args []any, _ []string) (int64, int64, error) {
	vals, err := arguments(args)
	if err != nil {
		return 0, 0, err
	}
	c.watch(ctx)
	res, err := c.c.ExecContext(ctx, q, vals...)
	c.unwatch()
	if err != nil {
		return 0, 0, err
	}
	// The driver's result has both numbers and never fails to give them.
	n, _ := res.RowsAffected()
	id, _ := res.LastInsertId()
	return n, id, nil
}

// Begin starts a transaction. An isolation level is set for the next
// transaction only, so it holds for this one.
func (c *conn) Begin(ctx context.Context, o dql.TxOptions) error {
	if o.Isolation != "" {
		if err := c.exec(ctx, "SET TRANSACTION ISOLATION LEVEL "+strings.ToUpper(string(o.Isolation))); err != nil {
			return err
		}
	}
	q := "START TRANSACTION"
	if o.ReadOnly {
		q += " READ ONLY"
	}
	if err := c.exec(ctx, q); err != nil {
		return err
	}
	c.tx = true
	return nil
}

func (c *conn) Commit(ctx context.Context) error { return c.end(ctx, "COMMIT") }

// Rollback rolls the transaction back. When the connection has broken, as
// the driver breaks it when a statement's context ends, the server has
// rolled the transaction back with it, so the rollback succeeds, and the
// connection is discarded on release. A Postgres connection stays open
// after a canceled statement, so this keeps a timed-out transaction's
// outcome the same on both.
func (c *conn) Rollback(ctx context.Context) error {
	err := c.end(ctx, "ROLLBACK")
	if err != nil && (&Driver{}).Broken(err) {
		return nil
	}
	return err
}

// end ends the transaction. When the statement fails the transaction may
// still be open, so the connection is discarded on release.
func (c *conn) end(ctx context.Context, q string) error {
	if err := c.exec(ctx, q); err != nil {
		return err
	}
	c.tx = false
	return nil
}

func (c *conn) Savepoint(ctx context.Context, name string) error {
	return c.exec(ctx, "SAVEPOINT "+quote(name))
}

func (c *conn) RollbackTo(ctx context.Context, name string) error {
	return c.exec(ctx, "ROLLBACK TO SAVEPOINT "+quote(name))
}

func (c *conn) ReleaseSavepoint(ctx context.Context, name string) error {
	return c.exec(ctx, "RELEASE SAVEPOINT "+quote(name))
}

// quote quotes an identifier.
func quote(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func (c *conn) exec(ctx context.Context, q string) error {
	_, err := c.c.ExecContext(ctx, q)
	return err
}

// Release returns the connection to its pool, or discards it when it is
// left in a transaction or a kill was sent to it.
func (c *conn) Release() {
	c.unwatch()
	if c.tx || c.killed {
		c.c.Raw(func(any) error { return driver.ErrBadConn })
	}
	c.c.Close()
}

// decodeValue is decode, replaced by tests.
var decodeValue = decode

type rows struct {
	r     *sql.Rows
	types []string
	row   dql.Row
	err   error
	// c is the connection the rows' statement runs on.
	c *conn
}

// Next reads and converts the next row; a value that does not convert
// stops the rows with its error.
func (r *rows) Next() bool {
	if r.err != nil || !r.r.Next() {
		return false
	}
	vals := make([]any, len(r.types))
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	// Scanning into an any never fails.
	_ = r.r.Scan(ptrs...)
	r.row = make(dql.Row, len(vals))
	for i, v := range vals {
		x, err := decodeValue(r.types[i], v)
		if err != nil {
			r.err = err
			r.r.Close()
			return false
		}
		r.row[i] = x
	}
	return true
}

func (r *rows) Row() dql.Row { return r.row }

func (r *rows) Err() error {
	if r.err != nil {
		return r.err
	}
	return r.r.Err()
}

func (r *rows) Close() {
	r.r.Close()
	r.c.unwatch()
}
