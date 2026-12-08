package harness

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/thec1oud/dql/conformance/harness/go/testdata/sqlservershopdb"
	"github.com/thec1oud/dql/runtime/go/opt"
)

// The query files' MERGE and APPLY queries run on SQL Server
// (conformance/schemas/sqlserver/queries.sql): OUTER APPLY keeps an author
// with no posts, a MERGE's OUTPUT says what each clause did, with inserted
// and deleted NULL where its clause leaves them so, and :execrows counts
// the rows a MERGE changed, only in the handle's scope. SQL Server refuses
// OUTPUT without INTO on a table with an enabled trigger, so the schema
// leaves out the triggers inject.sql adds.
func TestSQLServerQueries(t *testing.T) {
	ctx := context.Background()
	s := SQLServerSchemas["shop"]
	s.DDL = []string{"conformance/schemas/sqlserver/shop.sql"}
	db := open(t, s, false, 0, s.Modes[0]).DB.(sqlservershopdb.DB)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	acme, err := db.Tenants.Insert(ctx, sqlservershopdb.TenantDraft{ID: opt.Some(uuid.New()), Name: "acme"})
	check(err)
	h := db.WithScope(sqlservershopdb.UserScope{TenantID: acme.ID})
	ann, err := h.Users.Insert(ctx, sqlservershopdb.UserDraft{Email: "ann@acme.com", PasswordHash: "x"})
	check(err)
	bob, err := h.Users.Insert(ctx, sqlservershopdb.UserDraft{Email: "bob@acme.com", PasswordHash: "x"})
	check(err)
	first, err := h.Posts.Insert(ctx, sqlservershopdb.PostDraft{AuthorID: ann.ID, Title: "One"})
	check(err)
	_, err = h.Posts.Insert(ctx, sqlservershopdb.PostDraft{AuthorID: ann.ID, Title: "Two"})
	check(err)

	latest, err := h.Queries.LatestPosts(ctx)
	check(err)
	if len(latest) != 2 || latest[0].AuthorID != ann.ID || *latest[0].LatestTitle != "Two" || latest[0].Posts != 2 ||
		latest[1].AuthorID != bob.ID || latest[1].LatestTitle != nil || latest[1].Posts != 0 {
		t.Errorf("latest posts %+v", latest)
	}

	added, err := db.Queries.UpsertTag(ctx, "go")
	check(err)
	again, err := db.Queries.UpsertTag(ctx, "go")
	check(err)
	if added.Action != "INSERT" || again.Action != "UPDATE" || again.ID != added.ID || again.Name != "go" {
		t.Errorf("upsert %+v then %+v", added, again)
	}
	sql, err := db.Queries.UpsertTag(ctx, "sql")
	check(err)

	set, err := db.Queries.SetPostTags(ctx, first.ID, []int64{added.ID})
	check(err)
	if len(set) != 1 || set[0].Action != "INSERT" || *set[0].Added != added.ID || set[0].Removed != nil {
		t.Errorf("first tags %+v", set)
	}
	set, err = h.Queries.SetPostTags(ctx, first.ID, []int64{sql.ID})
	check(err)
	byAction := map[string]sqlservershopdb.SetPostTagsRow{}
	for _, r := range set {
		byAction[r.Action] = r
	}
	if len(set) != 2 || *byAction["INSERT"].Added != sql.ID || byAction["INSERT"].Removed != nil ||
		*byAction["DELETE"].Removed != added.ID || byAction["DELETE"].Added != nil {
		t.Errorf("retagged %+v", set)
	}

	n, err := h.Queries.BumpVersions(ctx, []string{"ANN@acme.com", "bob@acme.com", "nobody@acme.com"})
	check(err)
	if n != 2 {
		t.Errorf("bumped %d", n)
	}
	other := db.WithScope(sqlservershopdb.UserScope{TenantID: uuid.New()})
	if n, err := other.Queries.BumpVersions(ctx, []string{"ann@acme.com"}); err != nil || n != 0 {
		t.Errorf("another scope bumped %d: %v", n, err)
	}
	got, err := h.Queries.GetUserByEmail(ctx, "ann@acme.com")
	check(err)
	if got.Version != ann.Version+1 {
		t.Errorf("version %d after %d", got.Version, ann.Version)
	}
}
