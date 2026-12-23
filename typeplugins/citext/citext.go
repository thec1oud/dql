// Package citext is the type plugin of Postgres's citext extension, the
// reference type plugin (design record §8.3).
//
// For every catalog that has the extension installed, it declares the
// extension's citext type, in the namespace the extension was installed in,
// when some opaque type of the bundle is that type. citext behaves as text,
// compares and orders without regard to case but with regard to accents,
// does not pad and is deterministic under the collations it lists. It
// certifies no client fold: citext folds case with lower() under the
// database's locale, which no client fold of the IR matches (§8.9).
package citext

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"google.golang.org/protobuf/reflect/protoreflect"

	pgextv1 "github.com/thec1oud/dql/proto/dql/ext/postgres/v1"
	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
)

// Name is the plugin's name in dql.yaml.
const Name = "citext"

// Version is the plugin's version.
const Version = "1.0.0"

// Collations are the collations under which the declared facts hold: the
// database's default and pg_catalog's C and POSIX. Postgres's default
// collation is always deterministic, and C and POSIX compare bytes.
var Collations = []string{"C", "POSIX", "default"}

// Operators are the core operators citext takes (§8.3). Text operators
// that Postgres runs on citext by casting it to text, such as starts_with,
// would compare case-sensitively, so they are left out.
var Operators = []string{"eq", "ge", "gt", "in", "le", "like", "lt", "ne"}

// Plugin is the citext type plugin.
type Plugin struct{}

// New returns the plugin.
func New() *Plugin { return &Plugin{} }

// Handshake declares a type plugin reading IR 1.x. It reads only the
// catalogs, so it takes every feature they may use.
func (*Plugin) Handshake() *irv1.PluginHandshake {
	return &irv1.PluginHandshake{
		Plugin:     &irv1.PluginInfo{Name: Name, Kind: irv1.PluginKind_PLUGIN_KIND_TYPE, Version: Version},
		IrVersions: &irv1.IrVersionRange{Min: "1.0.0", MaxMajor: 1},
		Features:   []string{"cross-catalog", "opaque-types", "weak-types"},
	}
}

// Invoke returns the declarations for the bundle, sorted by native name.
// Its dql.yaml entry may hold only plugin and path (ADR 0003).
func (*Plugin) Invoke(_ context.Context, in *irv1.Invoke) (*irv1.InvokeResult, error) {
	for k := range in.GetSettings().GetFields() {
		if k != "plugin" && k != "path" {
			return nil, fmt.Errorf("citext: unknown key %s; citext reads no settings", k)
		}
	}
	b := in.GetBundle()
	out := &irv1.Bundle{}
	if b.GetDialect() != irv1.Dialect_DIALECT_POSTGRES {
		return &irv1.InvokeResult{Bundle: out}, nil
	}
	used := opaqueNatives(b)
	seen := map[string]bool{}
	for _, c := range b.GetCatalogs() {
		for _, a := range c.GetExtensions() {
			x := &pgextv1.InstalledExtension{}
			if !a.MessageIs(x) || a.UnmarshalTo(x) != nil || x.GetName() != "citext" {
				continue
			}
			if !used[x.GetNamespace()] || seen[x.GetNamespace()] {
				continue
			}
			seen[x.GetNamespace()] = true
			out.TypeSemantics = append(out.TypeSemantics, declaration(x.GetNamespace()))
		}
	}
	slices.SortFunc(out.TypeSemantics, func(x, y *irv1.TypeSemantics) int {
		return cmp.Compare(x.GetNative().GetNamespace(), y.GetNative().GetNamespace())
	})
	return &irv1.InvokeResult{Bundle: out}, nil
}

// declaration is citext's declaration in namespace ns (§8.3).
func declaration(ns string) *irv1.TypeSemantics {
	return &irv1.TypeSemantics{
		Native:     &irv1.QualifiedName{Namespace: ns, Object: "citext"},
		BehavesAs:  &irv1.Type{Kind: &irv1.Type_Text{Text: &irv1.Text{}}},
		Comparable: true,
		Orderable:  true,
		Collation: &irv1.Collation{
			CaseSensitive:   irv1.Tristate_TRISTATE_FALSE,
			AccentSensitive: irv1.Tristate_TRISTATE_TRUE,
			PadSpace:        irv1.Tristate_TRISTATE_FALSE,
			Deterministic:   irv1.Tristate_TRISTATE_TRUE,
		},
		Collations: slices.Clone(Collations),
		Operators:  slices.Clone(Operators),
	}
}

// opaqueNatives returns the namespaces of the opaque types named citext
// anywhere in b: in columns, arrays, ranges, domains, attributes and
// routines alike. The IR has no map fields, so lists and messages are all
// there is to follow.
func opaqueNatives(b *irv1.Bundle) map[string]bool {
	out := map[string]bool{}
	var visit func(m protoreflect.Message)
	visit = func(m protoreflect.Message) {
		if t, ok := m.Interface().(*irv1.Type); ok && t.GetOpaque() != nil && t.GetNative().GetName().GetObject() == "citext" {
			out[t.GetNative().GetName().GetNamespace()] = true
		}
		m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			switch {
			case fd.Message() == nil:
			case fd.IsList():
				for i := range v.List().Len() {
					visit(v.List().Get(i).Message())
				}
			default:
				visit(v.Message())
			}
			return true
		})
	}
	visit(b.ProtoReflect())
	return out
}
