package roundtrip

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pgextv1 "github.com/thec1oud/dql/proto/dql/ext/postgres/v1"
	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
	"github.com/thec1oud/dql/sources/pglive"
	"github.com/thec1oud/dql/sources/pgtest"
)

// Postgres's shop and its variants survive a round trip.
func TestPostgres(t *testing.T) {
	ctx := context.Background()
	admin, err := pgtest.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	for name, files := range map[string][]string{
		"shop":          {"testdata/shop/schema.sql"},
		"shop_variants": {"testdata/shop/schema.sql", "conformance/schemas/postgres/variants.sql"},
	} {
		t.Run(name, func(t *testing.T) {
			read := func(files ...string) *irv1.Catalog {
				t.Helper()
				db, err := pgtest.Create(ctx, admin, files...)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Drop(ctx)
				return invoke(t, pglive.New(pglive.Settings{Catalog: "shop", Connection: db.URL, Namespaces: []string{"app"}, DefaultNamespace: "app"}))
			}
			for i, f := range files {
				files[i] = filepath.Join("..", "..", f)
			}
			first := read(files...)
			roundTrip(t, irv1.Dialect_DIALECT_POSTGRES, first, func(ddl string) *irv1.Catalog {
				f := filepath.Join(t.TempDir(), "ddl.sql")
				if err := os.WriteFile(f, []byte(extensions(t, first)+ddl), 0o644); err != nil {
					t.Fatal(err)
				}
				return read(f)
			})
		})
	}
}

// extensions creates the extensions c records as installed, which the DDL
// writer leaves to its caller, such as citext in the variants.
func extensions(t *testing.T, c *irv1.Catalog) string {
	t.Helper()
	var b strings.Builder
	for _, a := range c.GetExtensions() {
		m, err := a.UnmarshalNew()
		if err != nil {
			t.Fatal(err)
		}
		if e, ok := m.(*pgextv1.InstalledExtension); ok {
			if e.GetNamespace() != "pg_catalog" {
				fmt.Fprintf(&b, "CREATE SCHEMA IF NOT EXISTS %q;\n", e.GetNamespace())
			}
			fmt.Fprintf(&b, "CREATE EXTENSION IF NOT EXISTS %q SCHEMA %q VERSION %q;\n", e.GetName(), e.GetNamespace(), e.GetVersion())
		}
	}
	return b.String()
}
