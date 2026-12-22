// Package dqlpgx is the dql executor's driver for Postgres, on pgx v5
// (design record §22). It turns the values pgx decodes into the
// driver-neutral form of dql.Row, and dql's host types into values pgx
// encodes, so generated code holds no pgx types.
//
//	exec, err := dql.New(ctx, dqlpgx.New("app.status", "app.address"), dialect, cfg)
//
// pgx decodes the built-in types itself. A user-defined composite type, and
// an array of a user-defined enum or composite type, decodes only once the
// driver registers it, so New takes their names; an enum on its own decodes
// as its label without registering.
package dqlpgx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thec1oud/dql/runtime/go/dql"
)

// Driver is a dql.Driver on pgx.
type Driver struct {
	types []string
}

// New returns a driver that registers the named user-defined types, each
// optionally schema-qualified, on every connection. A composite type's
// attribute types and an array's element type must come before it; the
// array type of each named type is registered with it.
func New(types ...string) *Driver {
	return &Driver{types: types}
}

// Open returns a pool for c.DSN. Each new connection runs c.Setup, then
// loads the driver's types.
func (d *Driver) Open(_ context.Context, c dql.PoolConfig) (dql.Pool, error) {
	cfg, err := pgxpool.ParseConfig(c.DSN)
	if err != nil {
		return nil, err
	}
	if c.MaxConns > 0 {
		cfg.MaxConns = int32(c.MaxConns)
	}
	cfg.ConnConfig.DefaultQueryExecMode = modes[c.Mode]
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		for _, s := range c.Setup {
			if _, err := conn.Exec(ctx, s); err != nil {
				return err
			}
		}
		return d.register(ctx, conn, c.Declared)
	}
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	return &pool{p: p, simple: c.Mode == dql.ModeSimple}, nil
}

// modes are pgx's ways of sending the statement modes (§26.4): prepare
// caches named prepared statements; describe sends unnamed statements,
// caching only their descriptions, which poolers in transaction mode
// allow; simple uses the simple protocol, with values encoded as text.
var modes = map[dql.StatementMode]pgx.QueryExecMode{
	dql.ModePrepare:  pgx.QueryExecModeCacheStatement,
	dql.ModeDescribe: pgx.QueryExecModeCacheDescribe,
	dql.ModeSimple:   pgx.QueryExecModeSimpleProtocol,
}

// register registers on conn the types type plugins declared, then loads
// the driver's types, each with its array type, one type at a time, since
// a type's dependencies must be registered before it loads.
//
// pgx loads no base type by name, so a declared type is registered with the
// codec of what its values travel as, text or bytea, under the OID the
// server gives its name; its array type, and any domain or composite type
// over it among the driver's types, then load as usual (§8.3).
func (d *Driver) register(ctx context.Context, conn *pgx.Conn, declared []dql.DeclaredType) error {
	m := conn.TypeMap()
	var loads [][]string
	for _, t := range declared {
		var oid uint32
		if err := conn.QueryRow(ctx, "SELECT coalesce(to_regtype($1)::oid, 0)", t.Name).Scan(&oid); err != nil {
			return err
		}
		if oid == 0 {
			return fmt.Errorf("dqlpgx: no type %s", t.Name)
		}
		var codec pgtype.Codec = pgtype.TextCodec{}
		if t.Bytes {
			codec = pgtype.ByteaCodec{}
		}
		m.RegisterType(&pgtype.Type{Name: t.Name, OID: oid, Codec: codec})
		loads = append(loads, []string{arrayName(t.Name)})
	}
	for _, t := range d.types {
		loads = append(loads, []string{t, arrayName(t)})
	}
	// A declared type's array type is loaded if it has one; each of the
	// driver's types must exist.
	for i, names := range loads {
		types, err := conn.LoadTypes(ctx, names)
		if err != nil {
			return err
		}
		m.RegisterTypes(types)
		if _, ok := m.TypeForName(names[0]); !ok && i >= len(declared) {
			return fmt.Errorf("dqlpgx: no type %s", names[0])
		}
	}
	return nil
}

// arrayName returns the name of the array type of the named type: _name in
// the same schema.
func arrayName(t string) string {
	for i := len(t) - 1; i >= 0; i-- {
		if t[i] == '.' {
			return t[:i+1] + "_" + t[i+1:]
		}
	}
	return "_" + t
}

// Native returns the fields of a *pgconn.PgError.
func (d *Driver) Native(err error) (dql.NativeError, bool) {
	var e *pgconn.PgError
	if !errors.As(err, &e) {
		return dql.NativeError{}, false
	}
	return dql.NativeError{
		Code:       e.Code,
		Message:    e.Message,
		Detail:     e.Detail,
		Schema:     e.SchemaName,
		Table:      e.TableName,
		DataType:   e.DataTypeName,
		Constraint: e.ConstraintName,
		Column:     e.ColumnName,
	}, true
}

// Broken reports whether err is a failure to connect, a network error, or
// a use of a closed connection.
func (d *Driver) Broken(err error) bool {
	var connect *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &connect) || errors.As(err, &netErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		pgconn.SafeToRetry(err)
}

type pool struct {
	p      *pgxpool.Pool
	simple bool
}

func (p *pool) Acquire(ctx context.Context) (dql.Conn, error) {
	c, err := p.p.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	return &conn{c: c, simple: p.simple}, nil
}

func (p *pool) Close() { p.p.Close() }

// conn is one connection. In simple mode it sends each value as text
// (§26.4).
type conn struct {
	c      *pgxpool.Conn
	simple bool
}

func (c *conn) Query(ctx context.Context, sql string, args []any, types []string) (dql.Rows, error) {
	vals, err := c.args(args, types)
	if err != nil {
		return nil, err
	}
	r, err := c.c.Query(ctx, sql, vals...)
	if err != nil {
		return nil, err
	}
	return &rows{r: r, m: c.c.Conn().TypeMap()}, nil
}

func (c *conn) Exec(ctx context.Context, sql string, args []any, types []string) (int64, error) {
	vals, err := c.args(args, types)
	if err != nil {
		return 0, err
	}
	tag, err := c.c.Exec(ctx, sql, vals...)
	return tag.RowsAffected(), err
}

// args encodes a statement's arguments. The server describes a prepared or
// described statement, so pgx encodes each value by its parameter's type;
// in simple mode the arguments' declared types stand in (simpleArgs).
func (c *conn) args(args []any, types []string) ([]any, error) {
	if c.simple {
		return simpleArgs(c.c.Conn().TypeMap(), args, types)
	}
	return encodeArgs(args), nil
}

func (c *conn) Begin(ctx context.Context, o dql.TxOptions) error {
	sql := "BEGIN"
	if o.Isolation != "" {
		sql += " ISOLATION LEVEL " + string(o.Isolation)
	}
	if o.ReadOnly {
		sql += " READ ONLY"
	}
	return c.exec(ctx, sql)
}

// ErrCommitRolledBack is Commit's error when the database rolled the
// transaction back instead, because a statement in it failed.
var ErrCommitRolledBack = errors.New("dqlpgx: commit rolled back")

func (c *conn) Commit(ctx context.Context) error {
	tag, err := c.c.Exec(ctx, "COMMIT")
	if err == nil && tag.String() == "ROLLBACK" {
		err = ErrCommitRolledBack
	}
	return err
}

func (c *conn) Rollback(ctx context.Context) error { return c.exec(ctx, "ROLLBACK") }

func (c *conn) Savepoint(ctx context.Context, name string) error {
	return c.exec(ctx, "SAVEPOINT "+pgx.Identifier{name}.Sanitize())
}

func (c *conn) RollbackTo(ctx context.Context, name string) error {
	return c.exec(ctx, "ROLLBACK TO SAVEPOINT "+pgx.Identifier{name}.Sanitize())
}

func (c *conn) ReleaseSavepoint(ctx context.Context, name string) error {
	return c.exec(ctx, "RELEASE SAVEPOINT "+pgx.Identifier{name}.Sanitize())
}

func (c *conn) exec(ctx context.Context, sql string) error {
	_, err := c.c.Exec(ctx, sql)
	return err
}

// Release returns the connection to its pool, which discards it when it is
// closed or left in a transaction.
func (c *conn) Release() { c.c.Release() }

type rows struct {
	r   pgx.Rows
	m   *pgtype.Map
	row dql.Row
	err error
}

// Next reads and converts the next row; a value that does not decode stops
// the rows with its error.
func (r *rows) Next() bool {
	if r.err != nil || !r.r.Next() {
		return false
	}
	fields := r.r.FieldDescriptions()
	raw := r.r.RawValues()
	r.row = make(dql.Row, len(raw))
	for i, f := range fields {
		v, err := decode(r.m, f.DataTypeOID, f.Format, raw[i])
		if err != nil {
			r.err = fmt.Errorf("dqlpgx: column %d (%s): %w", i, f.Name, err)
			r.r.Close()
			return false
		}
		r.row[i] = v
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

func (r *rows) Close() { r.r.Close() }
