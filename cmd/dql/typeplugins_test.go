package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thec1oud/dql/cmd/dql/internal/config"
	"github.com/thec1oud/dql/core/bundle"
	"github.com/thec1oud/dql/core/types"
	"github.com/thec1oud/dql/plugin"
	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
)

// fakeType is an in-process type plugin.
type fakeType struct {
	kind  irv1.PluginKind
	err   error
	decls []*irv1.TypeSemantics
	ds    []*irv1.Diagnostic
}

func (f fakeType) Handshake() *irv1.PluginHandshake {
	return &irv1.PluginHandshake{
		Plugin:     &irv1.PluginInfo{Name: "fake", Kind: f.kind, Version: "2.1.0"},
		IrVersions: &irv1.IrVersionRange{Min: "1.0.0", MaxMajor: 1},
		Features:   []string{types.FeatureOpaqueTypes},
	}
}

func (f fakeType) Invoke(_ context.Context, in *irv1.Invoke) (*irv1.InvokeResult, error) {
	if f.err != nil {
		return nil, f.err
	}
	// Whatever the plugin does to its bundle stays in its copy.
	in.Bundle.Catalogs = nil
	return &irv1.InvokeResult{
		Bundle:      &irv1.Bundle{TypeSemantics: f.decls, Operators: []*irv1.Operator{{Name: "ignored"}}},
		Diagnostics: f.ds,
	}, nil
}

func citextDecl() *irv1.TypeSemantics {
	return &irv1.TypeSemantics{
		Native:     &irv1.QualifiedName{Namespace: "public", Object: "citext"},
		BehavesAs:  &irv1.Type{Kind: &irv1.Type_Text{Text: &irv1.Text{}}},
		Comparable: true,
		Orderable:  true,
		Collation: &irv1.Collation{CaseSensitive: irv1.Tristate_TRISTATE_FALSE, AccentSensitive: irv1.Tristate_TRISTATE_TRUE,
			PadSpace: irv1.Tristate_TRISTATE_FALSE, Deterministic: irv1.Tristate_TRISTATE_TRUE},
		Collations: []string{"default"},
		Operators:  []string{"eq", "like"},
	}
}

// typesConfig is a dql.yaml reading the running example with extras.sql,
// whose users.nickname is citext, running the given types: entries.
func typesConfig(t *testing.T, entries string) string {
	t.Helper()
	t.Setenv("SHOP_DATABASE_URL", extrasURL)
	return write(t, "dql.yaml", `sources:
  - plugin: pg-live
    catalog: shop
    connection: env:SHOP_DATABASE_URL
    namespaces: [app]
    default-namespace: app
types:
`+entries)
}

func generateTypes(t *testing.T, entries string) (int, string, *irv1.Bundle) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "bundle.json")
	code, _, stderr := dql("generate", "-config", typesConfig(t, entries), "-bundle", out)
	raw, err := os.ReadFile(out)
	if err != nil {
		return code, stderr, nil
	}
	b := &irv1.Bundle{}
	if err := bundle.UnmarshalJSON(raw, b); err != nil {
		t.Fatal(err)
	}
	return code, stderr, b
}

func withTypePlugin(t *testing.T, p plugin.Plugin) {
	t.Helper()
	saved := typePlugins
	t.Cleanup(func() { typePlugins = saved })
	typePlugins = map[string]func() plugin.Plugin{"fake": func() plugin.Plugin { return p }}
}

// §8.3: a type plugin's declaration completes citext; the core keeps only
// the declarations from its result. like is generated because the declared
// facts make the column's default collation deterministic, which Postgres
// pattern matching needs.
func TestGenerateTypePlugin(t *testing.T) {
	warn := &irv1.Diagnostic{Severity: irv1.Severity_SEVERITY_WARNING, Code: "fake-note", Message: "noted"}
	withTypePlugin(t, fakeType{kind: irv1.PluginKind_PLUGIN_KIND_TYPE, decls: []*irv1.TypeSemantics{citextDecl()}, ds: []*irv1.Diagnostic{warn}})
	code, stderr, b := generateTypes(t, "  - plugin: fake\n")
	if code != 0 || !strings.Contains(stderr, "warning fake-note: noted") {
		t.Fatalf("%d %q", code, stderr)
	}
	if len(b.GetTypeSemantics()) != 1 || b.GetTypeSemantics()[0].GetPlugin() != "fake" || b.GetTypeSemantics()[0].GetPluginVersion() != "2.1.0" {
		t.Fatalf("type semantics %v", b.GetTypeSemantics())
	}
	nick := column(b, "users", "nickname")
	if nick.GetType().GetOpaque().GetBehavesAs().GetText() == nil {
		t.Errorf("nickname type %v", nick.GetType())
	}
	if got := operatorNames(nick); !slices.Equal(got, []string{"eq", "is_not_null", "is_null", "like"}) {
		t.Errorf("nickname operators %v", got)
	}
	if !slices.Contains(b.GetRequiredFeatures(), types.FeatureTypePlugins) || len(b.GetCatalogs()) != 1 {
		t.Errorf("features %v, %d catalogs", b.GetRequiredFeatures(), len(b.GetCatalogs()))
	}
	if slices.ContainsFunc(b.GetOperators(), func(o *irv1.Operator) bool { return o.GetName() == "ignored" }) {
		t.Error("the core kept an operator of a type plugin's result")
	}
}

func TestGenerateTypePluginFails(t *testing.T) {
	for _, c := range []struct {
		name    string
		p       plugin.Plugin
		entries string
		want    string
	}{
		{"missing", nil, "  - plugin: absent\n",
			"error type-plugin-failed: types[0] (absent): plugin absent is not built in and dql-plugin-absent is not on PATH"},
		{"wrong kind", fakeType{kind: irv1.PluginKind_PLUGIN_KIND_EMITTER}, "  - plugin: fake\n",
			"error type-plugin-failed: types[0] (fake): plugin fake is a PLUGIN_KIND_EMITTER plugin"},
		{"invoke", fakeType{kind: irv1.PluginKind_PLUGIN_KIND_TYPE, err: errors.New("boom")}, "  - plugin: fake\n",
			"error type-plugin-failed: types[0] (fake): boom"},
		{"refused declaration", fakeType{kind: irv1.PluginKind_PLUGIN_KIND_TYPE, decls: []*irv1.TypeSemantics{{Native: citextDecl().GetNative()}}},
			"  - plugin: fake\n", "error type-plugin-behaves-as-invalid: type plugin fake declares public.citext"},
		{"listed operator", fakeType{kind: irv1.PluginKind_PLUGIN_KIND_TYPE, decls: []*irv1.TypeSemantics{func() *irv1.TypeSemantics {
			d := citextDecl()
			d.Operators = append(d.Operators, "add")
			return d
		}()}}, "  - plugin: fake\n", "error type-plugin-operator-invalid: type plugin fake declares public.citext with operator add"},
	} {
		t.Run(c.name, func(t *testing.T) {
			withTypePlugin(t, c.p)
			if code, stderr, _ := generateTypes(t, c.entries); code != 1 || !strings.Contains(stderr, c.want) {
				t.Errorf("%d %q, want %q", code, stderr, c.want)
			}
		})
	}
}

// Without types:, no type plugin runs.
func TestTypeLayerNone(t *testing.T) {
	if typeLayer(context.Background(), &config.Config{}) != nil {
		t.Error("typeLayer without types: should be nil")
	}
}
