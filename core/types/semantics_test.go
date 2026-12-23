package types

import (
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
)

var (
	tru = irv1.Tristate_TRISTATE_TRUE
	fls = irv1.Tristate_TRISTATE_FALSE
	unk = irv1.Tristate_TRISTATE_UNSPECIFIED
)

// citext is §8.3's declaration, with the collations it holds under.
func citext() *irv1.TypeSemantics {
	return &irv1.TypeSemantics{
		Native:     &irv1.QualifiedName{Namespace: "public", Object: "citext"},
		BehavesAs:  tText,
		Comparable: true,
		Orderable:  true,
		Collation: &irv1.Collation{CaseSensitive: fls, AccentSensitive: tru,
			PadSpace: fls, Deterministic: tru},
		Collations: []string{"default", "C", "default"},
		Operators:  []string{"like", "eq", "ne", "lt", "le", "gt", "ge", "in", "eq"},
	}
}

// collatedOpaque is withOpaque with collations on the citext places: the
// default collation on nickname, aliases and inner_handle, an ICU one on a
// new column, and a default with known facts on another.
func collatedOpaque() *irv1.Bundle {
	b := withOpaque()
	n := ns(b)
	users := n.Tables[len(n.Tables)-1]
	users.Columns[0].Collation = &irv1.Collation{Name: "default"}
	users.Columns[1].Collation = &irv1.Collation{Name: "default"}
	users.Columns[2].Collation = &irv1.Collation{Name: "default"}
	users.Columns = append(users.Columns,
		&irv1.Column{Name: id("icu"), Type: tOpaque("public", "citext"), Collation: &irv1.Collation{Name: "und-x-icu"}},
		&irv1.Column{Name: id("known"), Type: tOpaque("public", "citext"),
			Collation: &irv1.Collation{Name: "default", CaseSensitive: tru, AccentSensitive: tru, Deterministic: tru}},
		&irv1.Column{Name: id("plain"), Type: tText, Collation: &irv1.Collation{Name: "default"}},
		&irv1.Column{Name: id("bare"), Type: tOpaque("public", "citext")},
		&irv1.Column{Name: id("handles"), Type: tArray(tDomain(qn("shop", "app", "handle")), 1), Collation: &irv1.Collation{Name: "C"}},
		&irv1.Column{Name: id("looped"), Type: tDomain(qn("shop", "app", "loop")), Collation: &irv1.Collation{Name: "default"}},
	)
	for _, d := range n.Domains {
		if d.GetName().GetStored() == "inner_handle" {
			d.Collation = &irv1.Collation{Name: "default"}
		}
	}
	n.Composites = append(n.Composites, &irv1.Composite{Name: id("pair"), Attributes: []*irv1.Column{
		{Name: id("a"), Type: tOpaque("public", "citext"), Collation: &irv1.Collation{Name: "C"}},
	}})
	n.Routines = append(n.Routines, &irv1.Routine{Name: id("names"), Overloads: []*irv1.Overload{{
		Returns: &irv1.Returns{Kind: &irv1.Returns_Table{Table: &irv1.ReturnTable{Columns: []*irv1.Column{
			{Name: id("n"), Type: tOpaque("public", "citext"), Collation: &irv1.Collation{Name: "default"}},
		}}}},
	}}})
	return b
}

func column(b *irv1.Bundle, table, name string) *irv1.Column {
	for _, t := range ns(b).GetTables() {
		if t.GetName().GetStored() == table {
			for _, c := range t.GetColumns() {
				if c.GetName().GetStored() == name {
					return c
				}
			}
		}
	}
	return nil
}

func domain(b *irv1.Bundle, name string) *irv1.Domain {
	for _, d := range ns(b).GetDomains() {
		if d.GetName().GetStored() == name {
			return d
		}
	}
	return nil
}

func TestApplySemantics(t *testing.T) {
	b := collatedOpaque()
	ds := ApplySemantics(b, []Declared{{Plugin: "citext", Version: "1.0.0", Semantics: []*irv1.TypeSemantics{citext()}}})
	if got, want := codes(ds), []string{"type-plugin-collation-conflict shop.app.users.known"}; !slices.Equal(got, want) {
		t.Fatalf("codes = %q, want %q", got, want)
	}
	if ds[0].GetSeverity() != irv1.Severity_SEVERITY_WARNING || !strings.Contains(ds[0].GetMessage(), "case-sensitive fact differs") {
		t.Errorf("conflict: %v", ds[0])
	}

	// The declaration is kept, normalized, with its origin.
	want := citext()
	want.Collations, want.Operators = []string{"C", "default"}, []string{"eq", "ge", "gt", "in", "le", "like", "lt", "ne"}
	want.Plugin, want.PluginVersion = "citext", "1.0.0"
	if len(b.TypeSemantics) != 1 || !proto.Equal(b.TypeSemantics[0], want) {
		t.Fatalf("type semantics = %v", b.TypeSemantics)
	}

	// Every occurrence of citext behaves as text; geometry is untouched.
	stamped := 0
	sites(b, func(s site) {
		walk(s.typ, func(t *irv1.Type) {
			if o := t.GetOpaque(); o != nil && t.GetNative().GetName().GetObject() == "citext" {
				if !proto.Equal(o.GetBehavesAs(), tText) {
					panic("unstamped citext at " + s.what)
				}
				stamped++
			}
			if o := t.GetOpaque(); o != nil && t.GetNative().GetName().GetObject() == "geometry" && o.GetBehavesAs() != nil {
				panic("geometry stamped")
			}
		})
	})
	if stamped != 9 {
		t.Errorf("stamped %d citext places, want 9", stamped)
	}

	declared := &irv1.Collation{Name: "default", CaseSensitive: fls, AccentSensitive: tru, PadSpace: fls, Deterministic: tru}
	for _, c := range []struct {
		what string
		got  *irv1.Collation
		want *irv1.Collation
	}{
		{"nickname", column(b, "users", "nickname").GetCollation(), declared},
		{"an array of citext", column(b, "users", "aliases").GetCollation(), declared},
		{"an unlisted collation", column(b, "users", "icu").GetCollation(), &irv1.Collation{Name: "und-x-icu"}},
		{"a conflict", column(b, "users", "known").GetCollation(),
			&irv1.Collation{Name: "default", CaseSensitive: unk, AccentSensitive: tru, PadSpace: fls, Deterministic: tru}},
		{"text", column(b, "users", "plain").GetCollation(), &irv1.Collation{Name: "default"}},
		{"no collation", column(b, "users", "bare").GetCollation(), nil},
		// A column of a domain over citext is of citext, as is one of an
		// array of such a domain; a domain that loops is of no type.
		{"a domain column", column(b, "users", "handle").GetCollation(), declared},
		{"an array of a domain", column(b, "users", "handles").GetCollation(),
			&irv1.Collation{Name: "C", CaseSensitive: fls, AccentSensitive: tru, PadSpace: fls, Deterministic: tru}},
		{"a looping domain", column(b, "users", "looped").GetCollation(), &irv1.Collation{Name: "default"}},
		{"a domain", domain(b, "inner_handle").GetCollation(), declared},
		{"an attribute", ns(b).GetComposites()[len(ns(b).GetComposites())-1].GetAttributes()[0].GetCollation(),
			&irv1.Collation{Name: "C", CaseSensitive: fls, AccentSensitive: tru, PadSpace: fls, Deterministic: tru}},
		{"a result column", ns(b).GetRoutines()[len(ns(b).GetRoutines())-1].GetOverloads()[0].GetReturns().GetTable().GetColumns()[0].GetCollation(), declared},
	} {
		if !proto.Equal(c.got, c.want) {
			t.Errorf("%s: collation %v, want %v", c.what, c.got, c.want)
		}
	}

	ix := NewIndex(b)
	if ix.Semantics(column(b, "users", "nickname").GetType()) != b.TypeSemantics[0] ||
		ix.Semantics(tText) != nil || ix.Semantics(tOpaque("public", "geometry")) != nil {
		t.Error("Semantics lookups")
	}
	if got := RequiredFeatures(b); !slices.Contains(got, FeatureTypePlugins) {
		t.Errorf("features = %v", got)
	}
}

func TestApplySemanticsRefusals(t *testing.T) {
	with := func(f func(*irv1.TypeSemantics)) *irv1.TypeSemantics {
		s := citext()
		f(s)
		return s
	}
	geometry := &irv1.QualifiedName{Namespace: "public", Object: "geometry"}
	b := collatedOpaque()
	before := proto.Clone(b)
	ds := ApplySemantics(b, []Declared{
		{Plugin: "citext", Version: "1.0.0", Semantics: []*irv1.TypeSemantics{
			citext(),
			with(func(s *irv1.TypeSemantics) { s.Native = &irv1.QualifiedName{Namespace: "public", Object: "hstore"} }),
			with(func(s *irv1.TypeSemantics) { s.Native = &irv1.QualifiedName{} }),
		}},
		{Plugin: "other", Version: "2.0.0", Semantics: []*irv1.TypeSemantics{citext()}},
		{Plugin: "postgis", Version: "3.0.0", Semantics: []*irv1.TypeSemantics{
			with(func(s *irv1.TypeSemantics) {
				s.Native, s.BehavesAs, s.Collation, s.Collations = geometry, tArray(tText, 1), nil, nil
			}),
		}},
		{Plugin: "empty"},
	})
	for _, c := range []struct {
		decl *irv1.TypeSemantics
		want string
	}{
		{with(func(s *irv1.TypeSemantics) { s.BehavesAs, s.Collation, s.Collations = nil, nil, nil }), "type-plugin-behaves-as-invalid: type plugin p declares public.citext, behaving as nothing"},
		{with(func(s *irv1.TypeSemantics) { s.BehavesAs, s.Collation, s.Collations = tOpaque("public", "x"), nil, nil }), "behaving as opaque"},
		{with(func(s *irv1.TypeSemantics) {
			s.BehavesAs, s.Collation, s.Collations = tEnum(qn("shop", "app", "post_status")), nil, nil
		}), "behaving as named"},
		{with(func(s *irv1.TypeSemantics) { s.BehavesAs, s.Collation, s.Collations = tWeak(tText), nil, nil }), "behaving as weak"},
		{with(func(s *irv1.TypeSemantics) { s.BehavesAs, s.Collation, s.Collations = tRange(tInt64), nil, nil }), "behaving as range"},
		{with(func(s *irv1.TypeSemantics) { s.BehavesAs, s.Collation, s.Collations = tMultirange(tInt64), nil, nil }), "behaving as multirange"},
		{with(func(s *irv1.TypeSemantics) { s.Comparable = false }), "type-plugin-order-invalid"},
		{with(func(s *irv1.TypeSemantics) { s.BehavesAs = tInt64 }), "type-plugin-collation-invalid: type plugin p declares public.citext, with collation facts, but it does not behave as text"},
		{with(func(s *irv1.TypeSemantics) { s.Collation.ClientFold = irv1.ClientFold_CLIENT_FOLD_ASCII_LOWER }), "certifying a client fold"},
		{with(func(s *irv1.TypeSemantics) { s.Collation = nil }), "listing collations without collation facts"},
		{with(func(s *irv1.TypeSemantics) { s.Plugin = "q" }), `type-plugin-origin-invalid: type plugin p declares public.citext, naming plugin "q" version ""`},
		{with(func(s *irv1.TypeSemantics) { s.PluginVersion = "9" }), `naming plugin "" version "9"`},
		{with(func(s *irv1.TypeSemantics) { s.Native.Catalog = "shop" }), "type-plugin-native-unused: type plugin p declares shop.public.citext, which is no opaque type"},
	} {
		b := collatedOpaque()
		ds := ApplySemantics(b, []Declared{{Plugin: "p", Version: "1.0.0", Semantics: []*irv1.TypeSemantics{c.decl}}})
		if len(ds) != 1 || !strings.Contains(ds[0].GetCode()+": "+ds[0].GetMessage(), c.want) {
			t.Errorf("want %q, got %v", c.want, ds)
		}
		if b.TypeSemantics != nil {
			t.Errorf("%q: a refused declaration was applied", c.want)
		}
	}
	// Valid declarations of other kinds pass: plain plugin origin, bytes.
	ok := with(func(s *irv1.TypeSemantics) {
		s.Native, s.BehavesAs, s.Collation, s.Collations = geometry, &irv1.Type{Kind: &irv1.Type_Bytes{Bytes: &irv1.Bytes{}}}, nil, nil
		s.Plugin, s.PluginVersion = "p", "1.0.0"
	})
	if ds := ApplySemantics(collatedOpaque(), []Declared{{Plugin: "p", Version: "1.0.0", Semantics: []*irv1.TypeSemantics{ok}}}); len(ds) != 0 {
		t.Errorf("bytes declaration: %v", ds)
	}

	var got []string
	for _, d := range ds {
		got = append(got, d.GetCode()+": "+d.GetMessage())
	}
	want := []string{
		"type-plugin-behaves-as-invalid: type plugin postgis declares public.geometry, behaving as array; behaves_as must be a scalar logical type, not opaque, named, weak, an array or a range",
		"type-plugin-native-duplicate: type plugin other declares public.citext, which citext already declared; list one type plugin for it",
		"type-plugin-native-unused: type plugin citext declares a type without a native name, which is no opaque type of the catalogs (§8.3)",
		"type-plugin-native-unused: type plugin citext declares public.hstore, which is no opaque type of the catalogs (§8.3)",
		"type-plugin-unmatched: type plugin empty declared no type; no catalog has a type it serves, so remove it from types: or check the catalogs",
	}
	if !slices.Equal(got, want) {
		t.Errorf("diagnostics:\n%s", strings.Join(got, "\n"))
	}
	if !proto.Equal(b, before) {
		t.Error("an error must leave the bundle unchanged")
	}
}

func TestHostable(t *testing.T) {
	for _, c := range []struct {
		t    *irv1.Type
		want bool
	}{
		{tText, true},
		{&irv1.Type{Kind: &irv1.Type_Varchar{Varchar: &irv1.Varchar{}}}, true},
		{&irv1.Type{Kind: &irv1.Type_Char{Char: &irv1.Char{}}}, true},
		{&irv1.Type{Kind: &irv1.Type_Bytes{Bytes: &irv1.Bytes{}}}, true},
		{tInt64, false},
		{nil, false},
	} {
		if got := Hostable(c.t); got != c.want {
			t.Errorf("Hostable(%v) = %v", c.t, got)
		}
	}
}

func TestCheckOpaqueDeclared(t *testing.T) {
	// A declaration that behaves as text maps citext; geometry, which
	// behaves as a type with no host mapping, still needs one.
	b := withOpaque()
	geometry := &irv1.TypeSemantics{Native: &irv1.QualifiedName{Namespace: "public", Object: "geometry"}, BehavesAs: tInt64}
	if ds := ApplySemantics(b, []Declared{{Plugin: "p", Semantics: []*irv1.TypeSemantics{citext(), geometry}}}); len(ds) != 0 {
		t.Fatal(ds)
	}
	if got, want := codes(CheckOpaque(b, nil, FallbackNone)), []string{"type-opaque-unmapped shop.app.users.area"}; !slices.Equal(got, want) {
		t.Errorf("codes = %q, want %q", got, want)
	}
	// The fallback marks geometry only.
	ds := CheckOpaque(b, nil, FallbackString)
	if got, want := codes(ds), []string{"type-opaque-fallback shop.app.users.area"}; !slices.Equal(got, want) {
		t.Errorf("codes = %q, want %q", got, want)
	}
	if f := column(b, "users", "nickname").GetType().GetOpaque().GetFallback(); f != irv1.OpaqueFallback_OPAQUE_FALLBACK_UNSPECIFIED {
		t.Errorf("citext got fallback %v", f)
	}
}
