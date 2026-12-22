package citext_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/thec1oud/dql/plugin"
	pgextv1 "github.com/thec1oud/dql/proto/dql/ext/postgres/v1"
	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
	"github.com/thec1oud/dql/typeplugins/citext"
)

var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "dql-plugin-citext")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "dql-plugin-citext")
	build := exec.Command("go", "build", "-o", bin, "github.com/thec1oud/dql/typeplugins/cmd/dql-plugin-citext")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func installed(name, ns string) *anypb.Any {
	a, err := anypb.New(&pgextv1.InstalledExtension{Name: name, Version: "1.6", Namespace: ns})
	if err != nil {
		panic(err)
	}
	return a
}

func opaque(ns, object string) *irv1.Type {
	return &irv1.Type{Kind: &irv1.Type_Opaque{Opaque: &irv1.Opaque{}},
		Native: &irv1.NativeType{Name: &irv1.QualifiedName{Namespace: ns, Object: object}}}
}

// catalog has the given extensions and a table whose columns have the
// given types.
func catalog(name string, exts []*anypb.Any, types ...*irv1.Type) *irv1.Catalog {
	t := &irv1.Table{Name: &irv1.Identifier{Stored: "t"}}
	for _, ty := range types {
		t.Columns = append(t.Columns, &irv1.Column{Name: &irv1.Identifier{Stored: "c"}, Type: ty})
	}
	return &irv1.Catalog{Name: &irv1.Identifier{Stored: name}, Extensions: exts,
		Namespaces: []*irv1.Namespace{{Name: &irv1.Identifier{Stored: "app"}, Tables: []*irv1.Table{t}}}}
}

func postgres(cats ...*irv1.Catalog) *irv1.Bundle {
	return &irv1.Bundle{Dialect: irv1.Dialect_DIALECT_POSTGRES, Catalogs: cats}
}

func natives(r *irv1.InvokeResult) string {
	var out []string
	for _, s := range r.GetBundle().GetTypeSemantics() {
		out = append(out, s.GetNative().GetNamespace()+"."+s.GetNative().GetObject())
	}
	return strings.Join(out, " ")
}

// invoke runs the plugin on b both in-process and as an executable, and
// returns the in-process result after checking the two agree.
func invoke(t *testing.T, b *irv1.Bundle, settings map[string]any) (*irv1.InvokeResult, error) {
	t.Helper()
	s, err := structpb.NewStruct(settings)
	if err != nil {
		t.Fatal(err)
	}
	in := &irv1.Invoke{Bundle: b, Settings: s}
	hello := &irv1.CoreHello{IrVersion: &irv1.IrVersion{Major: proto.Uint32(1), Minor: proto.Uint32(0), Patch: proto.Uint32(0)}}
	c, err := plugin.Start(context.Background(), bin, "", nil, hello, irv1.PluginKind_PLUGIN_KIND_TYPE)
	if err != nil {
		t.Fatal(err)
	}
	ext, extErr := c.Invoke(context.Background(), in)
	c.Close()
	res, err := citext.New().Invoke(context.Background(), in)
	if (err == nil) != (extErr == nil) || !proto.Equal(res, ext) {
		t.Fatalf("in-process %v %v, executable %v %v", res, err, ext, extErr)
	}
	return res, err
}

// The declaration is §8.3's, in the extension's namespace, with the
// collations it holds under.
func TestDeclaration(t *testing.T) {
	b := postgres(catalog("shop", []*anypb.Any{installed("citext", "ext")},
		opaque("ext", "citext"),
		&irv1.Type{Kind: &irv1.Type_Array{Array: &irv1.ArrayType{Element: opaque("ext", "citext"), Dimensions: 1}}}))
	res, err := invoke(t, b, map[string]any{"plugin": "citext"})
	if err != nil {
		t.Fatal(err)
	}
	want := &irv1.TypeSemantics{
		Native:     &irv1.QualifiedName{Namespace: "ext", Object: "citext"},
		BehavesAs:  &irv1.Type{Kind: &irv1.Type_Text{Text: &irv1.Text{}}},
		Comparable: true,
		Orderable:  true,
		Collation: &irv1.Collation{CaseSensitive: irv1.Tristate_TRISTATE_FALSE, AccentSensitive: irv1.Tristate_TRISTATE_TRUE,
			PadSpace: irv1.Tristate_TRISTATE_FALSE, Deterministic: irv1.Tristate_TRISTATE_TRUE},
		Collations: []string{"C", "POSIX", "default"},
		Operators:  []string{"eq", "ge", "gt", "in", "le", "like", "lt", "ne"},
	}
	if got := res.GetBundle().GetTypeSemantics(); len(got) != 1 || !proto.Equal(got[0], want) {
		t.Fatalf("declarations %v", got)
	}
	if len(res.GetBundle().GetCatalogs()) != 0 || len(res.GetDiagnostics()) != 0 {
		t.Errorf("result %v", res)
	}
}

func TestWhichTypes(t *testing.T) {
	comment, _ := anypb.New(&pgextv1.Comment{Text: "x"})
	broken := &anypb.Any{TypeUrl: installed("citext", "ext").GetTypeUrl(), Value: []byte{0xff}}
	domain := &irv1.Namespace{Name: &irv1.Identifier{Stored: "d"},
		Domains: []*irv1.Domain{{Name: &irv1.Identifier{Stored: "email"}, Base: opaque("public", "citext")}}}
	withDomain := catalog("billing", []*anypb.Any{installed("citext", "public")})
	withDomain.Namespaces = append(withDomain.Namespaces, domain)
	for _, c := range []struct {
		name string
		b    *irv1.Bundle
		want string
	}{
		{"unused", postgres(catalog("shop", []*anypb.Any{installed("citext", "ext")}, opaque("ext", "other"))), ""},
		{"not installed", postgres(catalog("shop", nil, opaque("ext", "citext"))), ""},
		{"other extensions", postgres(catalog("shop", []*anypb.Any{comment, broken, installed("hstore", "ext")}, opaque("ext", "citext"))), ""},
		{"not postgres", &irv1.Bundle{Dialect: irv1.Dialect_DIALECT_MYSQL, Catalogs: []*irv1.Catalog{catalog("shop", []*anypb.Any{installed("citext", "ext")}, opaque("ext", "citext"))}}, ""},
		{"two catalogs, one namespace", postgres(
			catalog("a", []*anypb.Any{installed("citext", "ext")}, opaque("ext", "citext")),
			catalog("b", []*anypb.Any{installed("citext", "ext")}, opaque("ext", "citext"))), "ext.citext"},
		{"two namespaces, sorted", postgres(
			catalog("a", []*anypb.Any{installed("citext", "z")}, opaque("z", "citext")),
			withDomain), "public.citext z.citext"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res, err := invoke(t, c.b, map[string]any{"plugin": "citext", "path": "bin/dql-plugin-citext"})
			if err != nil {
				t.Fatal(err)
			}
			if got := natives(res); got != c.want {
				t.Errorf("declares %q, want %q", got, c.want)
			}
		})
	}
}

func TestSettings(t *testing.T) {
	_, err := invoke(t, postgres(), map[string]any{"plugin": "citext", "namespace": "ext"})
	if err == nil || !strings.Contains(err.Error(), "unknown key namespace; citext reads no settings") {
		t.Errorf("settings: %v", err)
	}
}

func TestHandshake(t *testing.T) {
	hs := citext.New().Handshake()
	if hs.GetPlugin().GetName() != "citext" || hs.GetPlugin().GetKind() != irv1.PluginKind_PLUGIN_KIND_TYPE || hs.GetIrVersions().GetMin() != "1.0.0" {
		t.Errorf("handshake %v", hs)
	}
}
