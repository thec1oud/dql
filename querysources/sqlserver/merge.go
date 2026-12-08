package sqlserver

import (
	"slices"
	"strings"

	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
)

// merge types a MERGE. Its source's rows are matched to the target's on
// its ON condition, and each WHEN clause sees the rows it takes: a matched
// clause sees both sides, WHEN NOT MATCHED only the source and WHEN NOT
// MATCHED BY SOURCE only the target, as SQL Server binds them.
//
// OUTPUT reads the changed rows as inserted and deleted, $action, and the
// source's columns, unless every clause is WHEN NOT MATCHED BY SOURCE. A column is non-null there only when the server
// cannot fill it with NULLs (§17.2): inserted is NULL for a row a clause
// deletes, deleted for a row a clause inserts, and the source for a row
// WHEN NOT MATCHED BY SOURCE changes.
func (a *analyzer) merge(s *mergeStmt, parent *scope) ([]column, error) {
	a.writes, a.merging = true, true
	sc, err := a.with(s.with, parent)
	if err != nil {
		return nil, err
	}
	if err := a.count(s.top, sc, tInt64()); err != nil {
		return nil, err
	}
	target, err := a.tableRel(&s.table, sc)
	if err != nil {
		return nil, err
	}
	src := &scope{parent: sc}
	if err := a.from(s.source, src); err != nil {
		return nil, err
	}
	both := &scope{parent: sc, rels: append([]*rel{target}, src.rels...)}
	if err := a.condition(s.on, both); err != nil {
		return nil, err
	}
	if err := a.whens(s.clauses); err != nil {
		return nil, err
	}
	var inserts, deletes, bySource, withSource bool
	for _, c := range s.clauses {
		in := both
		switch c.match {
		case matched:
			withSource = true
		case notMatched:
			in, withSource = &scope{parent: sc, rels: src.rels}, true
		case notMatchedBySource:
			in, bySource = &scope{parent: sc, rels: []*rel{target}}, true
		}
		if err := a.condition(c.cond, in); err != nil {
			return nil, err
		}
		if c.match == notMatchedBySource {
			if err := a.bySourceScope(c, target, in); err != nil {
				return nil, err
			}
		}
		switch c.action {
		case "UPDATE":
			err = a.set(c.sets, in, target)
		case "DELETE":
			deletes = true
		default:
			inserts = true
			err = a.mergeInsert(c, target, in)
		}
		if err != nil {
			return nil, err
		}
	}
	// Only WHEN NOT MATCHED BY SOURCE leaves no source to read.
	out := &scope{parent: sc, action: true}
	for _, r := range src.rels {
		if !withSource {
			break
		}
		r := *r
		r.nullable = r.nullable || bySource
		out.rels = append(out.rels, &r)
	}
	out.rels = append(out.rels,
		&rel{name: "inserted", cols: target.cols, qualified: true, nullable: deletes},
		&rel{name: "deleted", cols: target.cols, qualified: true, nullable: inserts})
	return a.output(s.output, out)
}

// whenNames name the clauses of each kind.
var whenNames = map[mergeMatch]string{matched: "WHEN MATCHED", notMatched: "WHEN NOT MATCHED", notMatchedBySource: "WHEN NOT MATCHED BY SOURCE"}

// whens checks the WHEN clauses of a MERGE as SQL Server does: at most
// one WHEN NOT MATCHED, and at most two of each other kind, the first
// with a condition, one updating and the other deleting.
func (a *analyzer) whens(cs []*mergeClause) error {
	byMatch := map[mergeMatch][]*mergeClause{}
	for _, c := range cs {
		byMatch[c.match] = append(byMatch[c.match], c)
		got := byMatch[c.match]
		switch {
		case c.match == notMatched && len(got) > 1:
			return a.errAt("query-unsupported", c.off, "a MERGE has at most one WHEN NOT MATCHED clause")
		case len(got) > 2:
			return a.errAt("query-unsupported", c.off, "a MERGE has at most two %s clauses", whenNames[c.match])
		case len(got) == 2 && got[0].cond == nil:
			return a.errAt("query-unsupported", got[0].off, "the first of two %s clauses needs a condition: %s AND ... THEN", whenNames[c.match], whenNames[c.match])
		case len(got) == 2 && got[0].action == got[1].action:
			return a.errAt("query-unsupported", c.off, "two %s clauses must be one UPDATE and one DELETE, not two %ss", whenNames[c.match], c.action)
		}
	}
	return nil
}

// mergeInsert types WHEN NOT MATCHED's INSERT: its one row, or DEFAULT
// VALUES, written to the target's columns.
func (a *analyzer) mergeInsert(c *mergeClause, target *rel, sc *scope) error {
	cols, err := a.insertColumns(target, c.cols)
	if err != nil {
		return err
	}
	if c.values == nil {
		return nil
	}
	if len(c.values) != len(cols) {
		return a.errAt("query-unsupported", c.values[0].at(), "the VALUES row has %d values for %d columns", len(c.values), len(cols))
	}
	for i, n := range c.values {
		if err := a.assignValue(n, cols[i], sc); err != nil {
			return err
		}
	}
	return nil
}

// keyBound is the annotation of a scope's bound column (§21).
const keyBound = "core.bound"

// bySourceScope checks that WHEN NOT MATCHED BY SOURCE keeps to the scope
// (§21.2). A target row of another scope never matches an ON condition
// that filters on the scope, so the clause would take it: on a scoped
// table, its condition must compare each bound column with its scope
// parameter, as in AND t.tenant_id = @scope.tenant_id, unless the query
// is -- unscoped. A target that is a CTE holds only the rows it reads.
func (a *analyzer) bySourceScope(c *mergeClause, target *rel, sc *scope) error {
	if a.unscoped || !target.table {
		return nil
	}
	have := map[string]bool{}
	for _, n := range conjuncts(c.cond) {
		b, ok := n.(*binary)
		if !ok || b.op != "=" {
			continue
		}
		l, _ := a.expr(b.l, sc)
		r, _ := a.expr(b.r, sc)
		for _, pair := range [][2]value{{l, r}, {r, l}} {
			col, p := pair[0], pair[1]
			if col.col != nil && p.param != 0 && a.params[p.param-1].raw.kind == scopeParam && a.params[p.param-1].raw.name == col.col.GetName().GetStored() {
				have[col.col.GetName().GetStored()] = true
			}
		}
	}
	var missing []string
	for _, col := range target.cols {
		name := col.v.col.GetName().GetStored()
		bound := slices.ContainsFunc(col.v.col.GetAnnotations(), func(an *irv1.Annotation) bool { return an.GetKey() == keyBound })
		if bound && !have[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var want []string
	for _, m := range missing {
		want = append(want, target.name+"."+m+" = @scope."+m)
	}
	return a.errAt("query-unscoped", c.off, "WHEN NOT MATCHED BY SOURCE takes rows of %s from every scope, since a row of another scope matches no source row; add AND %s to the clause or mark the query -- unscoped",
		tableOf(target), strings.Join(want, " AND "))
}

// conjuncts returns the terms of a condition joined by AND.
func conjuncts(n expr) []expr {
	if b, ok := n.(*binary); ok && b.op == "AND" {
		return append(conjuncts(b.l), conjuncts(b.r)...)
	}
	if n == nil {
		return nil
	}
	return []expr{n}
}

// tableOf names the table of the catalog a relation reads, as
// catalog.namespace.table.
func tableOf(r *rel) string {
	o := r.cols[0].v.origin
	return o.GetCatalog() + "." + o.GetNamespace() + "." + o.GetObject()
}
