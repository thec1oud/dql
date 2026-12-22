package types

import (
	"cmp"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/thec1oud/dql/core/diagnostics"
	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
)

// Diagnostic codes of ApplySemantics.
const (
	// CodeTypePluginNativeUnused: a type plugin declared a native type that
	// no opaque type of the catalogs has.
	CodeTypePluginNativeUnused = "type-plugin-native-unused"
	// CodeTypePluginNativeDuplicate: a native type declared twice, by one
	// type plugin or by two.
	CodeTypePluginNativeDuplicate = "type-plugin-native-duplicate"
	// CodeTypePluginBehavesAsInvalid: behaves_as is missing or is not a
	// scalar logical type.
	CodeTypePluginBehavesAsInvalid = "type-plugin-behaves-as-invalid"
	// CodeTypePluginOrderInvalid: orderable without comparable.
	CodeTypePluginOrderInvalid = "type-plugin-order-invalid"
	// CodeTypePluginCollationInvalid: collation facts on a type that does
	// not behave as text, a certified client fold, or collations without
	// facts.
	CodeTypePluginCollationInvalid = "type-plugin-collation-invalid"
	// CodeTypePluginOriginInvalid: a declaration names another plugin or
	// version than the plugin's handshake.
	CodeTypePluginOriginInvalid = "type-plugin-origin-invalid"
	// CodeTypePluginCollationConflict: a declared collation fact differs
	// from the one the source recorded; the fact becomes unknown.
	CodeTypePluginCollationConflict = "type-plugin-collation-conflict"
	// CodeTypePluginUnmatched: a type plugin declared nothing.
	CodeTypePluginUnmatched = "type-plugin-unmatched"
)

// Declared is what one type plugin returned: its name and version from its
// handshake, and its declarations.
type Declared struct {
	Plugin, Version string
	Semantics       []*irv1.TypeSemantics
}

// ApplySemantics checks the type plugins' declarations and completes the
// opaque types of b with them (§8.3). It returns the diagnostics, sorted; on
// any error b is left unchanged.
//
// A declaration is refused when its native type is no opaque type of the
// catalogs or was already declared; when behaves_as is not a scalar logical
// type; when it is orderable but not comparable; when it gives collation
// facts for a type that does not behave as text, certifies a client fold
// (the dialect's to certify, §8.9), or lists collations without facts; and
// when it names another plugin or version than its plugin's handshake. The
// operators it lists are checked by core/operators, against the catalog.
//
// The accepted declarations go to b.TypeSemantics, with plugin and version
// filled in, collations and operators sorted, sorted by native namespace and
// object. Every opaque occurrence of a declared type gets its behaves_as.
// Every column and domain of a declared type, directly or through arrays
// and domains, whose collation is one the declaration lists takes the declared facts
// where its own are unknown; a known fact that differs becomes unknown, with
// a warning. A plugin that declared nothing gets a warning.
func ApplySemantics(b *irv1.Bundle, declared []Declared) []*irv1.Diagnostic {
	used := map[key]bool{}
	sites(b, func(s site) {
		walk(s.typ, func(t *irv1.Type) {
			if t.GetOpaque() != nil {
				used[keyOf(t.GetNative().GetName())] = true
			}
		})
	})
	var ds []*irv1.Diagnostic
	var accepted []*irv1.TypeSemantics
	seen := map[key]string{}
	for _, d := range declared {
		if len(d.Semantics) == 0 {
			ds = append(ds, diagnostics.Warningf(CodeTypePluginUnmatched, nil,
				"type plugin %s declared no type; no catalog has a type it serves, so remove it from types: or check the catalogs", d.Plugin))
		}
		for _, s := range d.Semantics {
			n := s.GetNative()
			name := diagnostics.Name(n)
			if n.GetObject() == "" {
				name = "a type without a native name"
			}
			what := fmt.Sprintf("type plugin %s declares %s", d.Plugin, name)
			k := keyOf(n)
			bad := func(code, format string, args ...any) {
				ds = append(ds, diagnostics.Errorf(code, nil, what+", "+format, args...))
			}
			switch first, dup := seen[k]; {
			case n.GetObject() == "" || !used[k]:
				bad(CodeTypePluginNativeUnused, "which is no opaque type of the catalogs (§8.3)")
				continue
			case dup:
				bad(CodeTypePluginNativeDuplicate, "which %s already declared; list one type plugin for it", first)
				continue
			}
			seen[k] = d.Plugin
			before := len(ds)
			if !scalar(s.GetBehavesAs()) {
				bad(CodeTypePluginBehavesAsInvalid, "behaving as %s; behaves_as must be a scalar logical type, not opaque, named, weak, an array or a range", kindName(s.GetBehavesAs()))
			}
			if s.GetOrderable() && !s.GetComparable() {
				bad(CodeTypePluginOrderInvalid, "orderable but not comparable; an orderable type is comparable")
			}
			switch c := s.GetCollation(); {
			case c != nil && !textLike(s.GetBehavesAs()):
				bad(CodeTypePluginCollationInvalid, "with collation facts, but it does not behave as text, char or varchar (§8.9)")
			case c.GetClientFold() != irv1.ClientFold_CLIENT_FOLD_UNSPECIFIED:
				bad(CodeTypePluginCollationInvalid, "certifying a client fold, which only a dialect plugin certifies (§8.9)")
			case c == nil && len(s.GetCollations()) > 0:
				bad(CodeTypePluginCollationInvalid, "listing collations without collation facts")
			}
			if s.GetPlugin() != "" && s.GetPlugin() != d.Plugin || s.GetPluginVersion() != "" && s.GetPluginVersion() != d.Version {
				bad(CodeTypePluginOriginInvalid, "naming plugin %q version %q; leave both unset, the core fills them in", s.GetPlugin(), s.GetPluginVersion())
			}
			if len(ds) > before {
				continue
			}
			a := proto.Clone(s).(*irv1.TypeSemantics)
			a.Plugin, a.PluginVersion = d.Plugin, d.Version
			a.Collations = sortedSet(a.Collations)
			a.Operators = sortedSet(a.Operators)
			accepted = append(accepted, a)
		}
	}
	diagnostics.Sort(ds)
	if slices.ContainsFunc(ds, func(d *irv1.Diagnostic) bool { return d.GetSeverity() == irv1.Severity_SEVERITY_ERROR }) {
		return ds
	}
	slices.SortFunc(accepted, func(x, y *irv1.TypeSemantics) int {
		return cmp.Or(cmp.Compare(x.GetNative().GetNamespace(), y.GetNative().GetNamespace()),
			cmp.Compare(x.GetNative().GetObject(), y.GetNative().GetObject()))
	})
	b.TypeSemantics = accepted
	byNative := map[key]*irv1.TypeSemantics{}
	for _, s := range accepted {
		byNative[keyOf(s.GetNative())] = s
	}
	sites(b, func(s site) {
		walk(s.typ, func(t *irv1.Type) {
			if decl := byNative[keyOf(t.GetNative().GetName())]; decl != nil && t.GetOpaque() != nil {
				t.GetOpaque().BehavesAs = proto.Clone(decl.GetBehavesAs()).(*irv1.Type)
			}
		})
	})
	ix := NewIndex(b)
	collated(b, func(what string, target *irv1.QualifiedName, t *irv1.Type, coll *irv1.Collation) {
		t = ix.opaqueElement(t)
		decl := byNative[keyOf(t.GetNative().GetName())]
		if decl == nil || t.GetOpaque() == nil || coll == nil || !slices.Contains(decl.GetCollations(), coll.GetName()) {
			return
		}
		fill := func(fact string, own *irv1.Tristate, declared irv1.Tristate) {
			switch {
			case declared == irv1.Tristate_TRISTATE_UNSPECIFIED || *own == declared:
			case *own == irv1.Tristate_TRISTATE_UNSPECIFIED:
				*own = declared
			default:
				ds = append(ds, diagnostics.Warningf(CodeTypePluginCollationConflict, target,
					"%s has collation %s, whose %s fact differs from what type plugin %s declares for %s, so the fact is unknown and comparison is inexact (§8.9)",
					what, coll.GetName(), fact, decl.GetPlugin(), diagnostics.Name(decl.GetNative())))
				*own = irv1.Tristate_TRISTATE_UNSPECIFIED
			}
		}
		dc := decl.GetCollation()
		fill("case-sensitive", &coll.CaseSensitive, dc.GetCaseSensitive())
		fill("accent-sensitive", &coll.AccentSensitive, dc.GetAccentSensitive())
		fill("pad-space", &coll.PadSpace, dc.GetPadSpace())
		fill("deterministic", &coll.Deterministic, dc.GetDeterministic())
	})
	diagnostics.Sort(ds)
	return ds
}

// Semantics returns the declaration for opaque type t, or nil.
func (ix *Index) Semantics(t *irv1.Type) *irv1.TypeSemantics {
	if t.GetOpaque() == nil {
		return nil
	}
	return ix.semantics[keyOf(t.GetNative().GetName())]
}

// Hostable reports whether a declared type's behaves_as gives emitters its
// host type: text, char, varchar and bytes, whose values travel as the
// logical type's do (§8.3).
func Hostable(behavesAs *irv1.Type) bool {
	return textLike(behavesAs) || behavesAs.GetBytes() != nil
}

// textLike reports whether t is text, char or varchar.
func textLike(t *irv1.Type) bool {
	return t.GetText() != nil || t.GetVarchar() != nil || t.GetChar() != nil
}

// scalar reports whether t is a scalar logical type: set, and not opaque,
// named, weak, an array, a range or a multirange.
func scalar(t *irv1.Type) bool {
	switch t.GetKind().(type) {
	case nil, *irv1.Type_Opaque, *irv1.Type_Named, *irv1.Type_Weak,
		*irv1.Type_Array, *irv1.Type_Range, *irv1.Type_Multirange:
		return false
	}
	return true
}

// kindName names t's logical kind for messages, "nothing" when unset.
func kindName(t *irv1.Type) string {
	m := t.ProtoReflect()
	if f := m.WhichOneof(m.Descriptor().Oneofs().ByName("kind")); f != nil {
		return string(f.Name())
	}
	return "nothing"
}

// opaqueElement follows arrays to their elements and domains to their
// bases, so a column of a domain over a declared type, or of an array of
// one, is of that type. It returns nil when a domain does not resolve or a
// chain loops.
func (ix *Index) opaqueElement(t *irv1.Type) *irv1.Type {
	for {
		if a := t.GetArray(); a != nil {
			t = a.GetElement()
			continue
		}
		u := ix.Underlying(t)
		if u == t {
			return t
		}
		t = u
	}
}

// sortedSet returns ss sorted, without duplicates.
func sortedSet(ss []string) []string {
	out := slices.Clone(ss)
	slices.Sort(out)
	return slices.Compact(out)
}

// collated calls fn for every place of b that has a type and a collation:
// table, composite and result-table columns, and domains. coll is the
// place's own collation, which fn may change; it is nil when it has none.
func collated(b *irv1.Bundle, fn func(what string, target *irv1.QualifiedName, t *irv1.Type, coll *irv1.Collation)) {
	for _, c := range b.GetCatalogs() {
		for _, ns := range c.GetNamespaces() {
			q := func(object, member string) *irv1.QualifiedName {
				return &irv1.QualifiedName{Catalog: c.GetName().GetStored(), Namespace: ns.GetName().GetStored(), Object: object, Member: member}
			}
			column := func(object string, col *irv1.Column) {
				t := q(object, col.GetName().GetStored())
				fn("column "+diagnostics.Name(t), t, col.GetType(), col.GetCollation())
			}
			for _, t := range ns.GetTables() {
				for _, col := range t.GetColumns() {
					column(t.GetName().GetStored(), col)
				}
			}
			for _, co := range ns.GetComposites() {
				for _, a := range co.GetAttributes() {
					column(co.GetName().GetStored(), a)
				}
			}
			for _, r := range ns.GetRoutines() {
				for _, o := range r.GetOverloads() {
					for _, col := range o.GetReturns().GetTable().GetColumns() {
						column(r.GetName().GetStored(), col)
					}
				}
			}
			for _, d := range ns.GetDomains() {
				t := q(d.GetName().GetStored(), "")
				fn("domain "+diagnostics.Name(t), t, d.GetBase(), d.GetCollation())
			}
		}
	}
}
