package detest

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/k1LoW/detest/internal/sqlir"
)

// selItem is one row of a query on its way out: the context its expressions
// are evaluated in (a row of FROM, or a group when the query aggregates) and
// the output row once projected.
type selItem struct {
	ctx *env
	agg *aggEnv // set for a group
	jr  jrow    // the FROM row, for SELECT *
	out Row
}

// evalSelect runs a query in PostgreSQL's order: FROM and WHERE, grouping and
// HAVING, window functions, the select list, ORDER BY, DISTINCT, then OFFSET
// and LIMIT. A query with FOR UPDATE takes the locking path instead, which
// PostgreSQL allows only without grouping, DISTINCT and windows.
func (x *sqlExec) evalSelect(sel *sqlir.SelectStmt, outer *env) ([]string, []Row, error) {
	if x.inSelect && x.blocks > 0 && x.tx.db.kind.InnoDB() {
		// A nested query block reads by its own locking clause: a plain
		// subquery of a locking read is a consistent read at Repeatable
		// Read, as InnoDB's locking clause covers its own block only.
		defer func(c bool) { x.consistent = c }(x.consistent)
		x.consistent = sel.Lock == nil && x.tx.consistent()
	}
	x.blocks++
	if len(sel.With) > 0 {
		// The CTEs a query block declares shadow outer ones of the same
		// name inside it only.
		defer func(ctes map[string]*cteCell) { x.ctes = ctes }(maps.Clone(x.ctes))
	}
	var locking lockPlan
	if clauseOnlyAggregate(sel) {
		return nil, nil, x.unsupported("an aggregate only in ORDER BY, DISTINCT ON or a window")
	}
	if sel.Lock != nil && (sel.SetOp != "" || sel.Values != nil) {
		return nil, nil, x.unsupported("FOR UPDATE on a set operation or VALUES")
	}
	if sel.Lock != nil {
		// Checked before the WITH queries run, which may have effects.
		var err error
		if locking, err = x.planLocking(sel); err != nil {
			return nil, nil, err
		}
	}
	for _, vs := range sel.Values {
		// Postgres refuses lists of different lengths when it analyzes the
		// statement, before evaluating anything.
		if len(vs) != len(sel.Values[0]) {
			return nil, nil, x.tx.db.kind.Error(sqlir.SyntaxError, "VALUES lists must all be the same length", "", "", "")
		}
	}
	x.withCTEs(sel, outer)
	// OFFSET and LIMIT are taken, and a negative one refused, before the
	// query produces a row, as Postgres does before fetching rows. They may
	// read the WITH queries, so those are declared first.
	offset, limit, err := x.evalBounds(sel, outer)
	if err != nil {
		return nil, nil, err
	}
	if x.bounds == nil {
		x.bounds = map[*sqlir.SelectStmt][2]int{}
	}
	x.bounds[sel] = [2]int{offset, limit}
	if !x.tx.db.kind.InnoDB() {
		// Postgres's LIMIT 0 never pulls a row from the plan under it, and
		// a WHERE condition of no column of the block is a filter it tests
		// once before the FROM items, so neither runs what is under it.
		if limit == 0 {
			return x.unpulled(sel)
		}
		scan, out, err := x.gated(sel, outer)
		switch {
		case err != nil:
			return nil, nil, err
		case !scan && out && isAggregate(sel):
			if err := x.checkRelations(sel); err != nil {
				return nil, nil, err
			}
			return x.compute(sel, nil, outer)
		case !scan:
			return x.unpulled(sel)
		}
	}
	switch {
	case sel.SetOp != "":
		return x.evalSetOp(sel, outer)
	case sel.Values != nil:
		return x.evalValues(sel, outer)
	case sel.Lock != nil:
		return x.evalLocking(sel, locking, outer)
	case x.tx.db.kind.InnoDB() && x.tx.iso == Serializable && x.tx.block:
		// InnoDB's Serializable turns every plain read of a transaction
		// block into a locking read in share mode, subqueries and CTEs too.
		locked := *sel
		locked.Lock = &sqlir.LockClause{Strength: "share"}
		plan, err := x.planLocking(&locked)
		if err != nil {
			return nil, nil, err
		}
		return x.evalLocking(&locked, plan, outer)
	}
	rows, err := x.scan(sel, outer)
	if err != nil {
		return nil, nil, err
	}
	if !x.tx.db.kind.InnoDB() && !isAggregate(sel) && len(windowsOf(sel)) == 0 {
		return x.pull(sel, rows, outer)
	}
	if rows, err = x.where(sel, rows, outer); err != nil {
		return nil, nil, err
	}
	return x.compute(sel, rows, outer)
}

// gated tests the WHERE and HAVING conditions of sel that Postgres tests
// once, before it reads any row. scan is false when one is not true, and
// out is false when one of HAVING is, so that not even the single row of
// an aggregate without GROUP BY comes out. Postgres takes a
// condition of no column of the block and no volatile function out of the
// scan as a one-time filter, and moves one of HAVING with no aggregate or
// subquery to WHERE, so when it is false the FROM items never run, and
// when it fails it fails over no rows too. A condition counts only when
// each subquery in it reads no column around it, as a column of a query
// around the block is not told apart from one of the block's here.
func (x *sqlExec) gated(sel *sqlir.SelectStmt, outer *env) (scan, out bool, err error) {
	if sel.SetOp != "" || sel.Values != nil {
		return true, true, nil
	}
	// A column qualified by a name no FROM item of the block has is one of
	// a query around it, which is a constant while the block runs. An
	// unqualified one may be either, and counts as the block's.
	own := map[string]bool{}
	for _, t := range fromRefs(sel) {
		own[t.Alias] = true
		if t.Alias == "" {
			own[relname(t.Name)] = true
			if t.Func != nil {
				own[t.Func.Name] = true
			}
		}
	}
	local := func(c *sqlir.ColumnRef) bool { return c.Table == "" || own[c.Table] }
	once := func(e sqlir.Expr, having bool) bool {
		if e == nil || slices.ContainsFunc(sqlir.BlockColumnRefs(e), local) || hasAggregate(e) {
			return false
		}
		if slices.ContainsFunc(sqlir.FuncCalls(e), func(f *sqlir.FuncCall) bool { return effectFuncs[f.Name] }) {
			return false
		}
		subs := sqlir.Selects(e)
		if having && len(subs) > 0 {
			return false
		}
		covered := map[*sqlir.SelectStmt]bool{}
		for _, q := range subs {
			if x.uncorrelated[q] {
				for _, in := range sqlir.Selects(q) {
					covered[in] = true
				}
			}
		}
		return !slices.ContainsFunc(subs, func(q *sqlir.SelectStmt) bool { return !covered[q] })
	}
	type cond struct {
		e      sqlir.Expr
		having bool
	}
	// Postgres folds a condition of constants when it plans the statement,
	// so a false one empties the filter before a subquery beside it runs,
	// even where the branch it drops reads a column. The others it tests
	// in their written order.
	constant := func(e sqlir.Expr) (any, bool) {
		defer func(v map[sqlir.Expr]any) { x.foldValues = v }(x.foldValues)
		x.foldValues = map[sqlir.Expr]any{}
		r, err := (&folder{x: x, views: map[string]bool{}}).expr(e)
		if err != nil || r.c != fixed || !r.hasVal {
			return nil, false
		}
		return r.val, true
	}
	var conds []cond
	for _, e := range splitAnd(sel.Where) {
		conds = append(conds, cond{e, false})
	}
	for _, e := range splitAnd(sel.Having) {
		conds = append(conds, cond{e, true})
	}
	var rest []cond
	scan, out = true, true
	for _, c := range conds {
		if c.e == nil {
			continue
		}
		v, ok := constant(c.e)
		switch {
		case !ok:
			if once(c.e, c.having) {
				rest = append(rest, c)
			}
		case derefValue(v) != true:
			scan = false
			out = out && !c.having
		}
	}
	if !scan {
		return false, out, nil
	}
	if len(rest) > 0 {
		// Postgres resolves every relation when it parses the statement,
		// before a subquery of the filter may lock rows.
		if err := x.checkRelations(sel); err != nil {
			return false, false, err
		}
	}
	for _, c := range rest {
		if ok, err := x.evalBool(c.e, &env{outer: outer}); err != nil || !ok {
			return false, !c.having, err
		}
	}
	return true, true, nil
}

// unpulled is the result of sel when Postgres pulls no row from it, its
// columns and no rows. A relation that does not exist still fails it, as
// Postgres fails it when it parses the statement.
func (x *sqlExec) unpulled(sel *sqlir.SelectStmt) ([]string, []Row, error) {
	if err := x.checkRelations(sel); err != nil {
		return nil, nil, err
	}
	// evalSelect declared sel's own CTEs already.
	return x.columnsIn(sel), nil, nil
}

// checkRelations fails on a table sel or a query inside it reads that does
// not exist, without running anything. A name is a CTE where a WITH
// declares it in scope, as freeNames finds, or where one around sel does.
// sel's own CTEs are declared already, and a name of one read inside its
// own definition, where it is not in scope, reads what the name meant
// around sel.
func (x *sqlExec) checkRelations(sel *sqlir.SelectStmt) error {
	// freeNames gives the name of a function item too.
	plain := map[string]bool{}
	for _, q := range sqlir.Selects(sel) {
		for _, t := range fromRefs(q) {
			if t.Func == nil && t.Sub == nil {
				plain[t.Name] = true
			}
		}
	}
	for _, name := range freeNames(sel) {
		if !plain[name] {
			continue
		}
		if c := x.ctes[name]; c != nil {
			if !slices.ContainsFunc(sel.With, func(cte sqlir.CTE) bool { return cte.Name == name && cte.Select == c.def }) || c.scope[name] != nil {
				continue
			}
		} else if x.isCTE(name) {
			continue
		}
		if err := x.tx.db.checkTable(x.tx.db.resolve(name)); err != nil {
			return err
		}
	}
	// So does a sequence named by a literal, which Postgres reads as a
	// regclass when it parses the call.
	for _, f := range sqlir.FuncCallsIn(sel) {
		if f.Name != "nextval" && f.Name != "setval" && f.Name != "currval" || len(f.Args) == 0 {
			continue
		}
		arg := f.Args[0]
		if cast, ok := arg.(*sqlir.Cast); ok && strings.EqualFold(cast.Type, "regclass") {
			arg = cast.X
		}
		c, ok := arg.(*sqlir.Const)
		if !ok {
			continue
		}
		name, ok := c.Value.(string)
		if !ok {
			continue
		}
		if seq := x.tx.db.seqName(name); !x.tx.db.isRelation(seq) {
			if err := x.tx.db.missingSequence(seq); err != nil {
				return err
			}
		}
	}
	// So does a column alias list longer than its query's columns, which
	// tableRows checks before it runs the query.
	return x.aliasWidths(sel, true)
}

// aliasWidths fails on a column alias list of a derived table or a
// function under q longer than its columns, and refuses a function detest
// does not run, without running anything. The columns
// are taken in the scope of the CTEs each query sees, q's own declared
// already when declared is set.
func (x *sqlExec) aliasWidths(q *sqlir.SelectStmt, declared bool) error {
	if q == nil {
		return nil
	}
	if len(q.With) > 0 && !declared {
		defer func(ctes map[string]*cteCell) { x.ctes = ctes }(x.ctes)
		x.ctes = maps.Clone(x.ctes)
		if x.ctes == nil {
			x.ctes = map[string]*cteCell{}
		}
		x.withCTEs(q, nil)
	}
	for _, cte := range q.With {
		c := x.ctes[cte.Name]
		if c == nil || c.def != cte.Select {
			continue // not read, so never run
		}
		saved := x.ctes
		x.ctes = maps.Clone(c.scope)
		err := x.aliasWidths(cte.Select, false)
		x.ctes = saved
		if err != nil {
			return err
		}
	}
	if clauseOnlyAggregate(q) {
		return x.unsupported("an aggregate only in ORDER BY, DISTINCT ON or a window") // as evalSelect refuses it
	}
	if q.Lock != nil {
		// planLocking resolves the tables of FOR UPDATE OF, which Postgres
		// fails on when it parses the statement.
		if _, err := x.planLocking(q); err != nil {
			return err
		}
	}
	if q.SetOp != "" {
		if err := x.aliasWidths(q.Larg, false); err != nil {
			return err
		}
		return x.aliasWidths(q.Rarg, false)
	}
	for _, t := range fromRefs(q) {
		if t.Func != nil {
			if err := x.checkFunctionItem(t); err != nil {
				return err
			}
		}
		if t.Sub == nil {
			continue
		}
		if len(t.Columns) > 0 {
			names := outputNames(t.Sub)
			if names == nil {
				names = x.columnsOf(t.Sub) // a * whose width only its items give
			}
			if len(t.Columns) > len(names) {
				return x.tx.db.kind.Error(sqlir.InvalidColumnReference, fmt.Sprintf("table %q has %d columns available but %d columns specified", t.Alias, len(names), len(t.Columns)), t.Alias, "", "")
			}
		}
		if err := x.aliasWidths(t.Sub, false); err != nil {
			return err
		}
	}
	// The queries of its expressions, each in this scope.
	rest := *q
	rest.With, rest.From, rest.Joins = nil, nil, nil
	subs := sqlir.Selects(&rest)[1:]
	for _, j := range q.Joins {
		subs = append(subs, sqlir.Selects(j.On)...)
	}
	inner := map[*sqlir.SelectStmt]bool{}
	for _, s := range subs {
		for _, in := range sqlir.Selects(s)[1:] {
			inner[in] = true
		}
	}
	for _, s := range subs {
		if inner[s] {
			continue
		}
		if err := x.aliasWidths(s, false); err != nil {
			return err
		}
	}
	return nil
}

// columnsOf are the output columns of sel without running it, for a query
// Postgres pulls no row from. The CTEs sel declares are declared for its
// own items, unrun, and taken back after.
func (x *sqlExec) columnsOf(sel *sqlir.SelectStmt) []string {
	if len(sel.With) > 0 {
		defer func(ctes map[string]*cteCell) { x.ctes = ctes }(x.ctes)
		x.ctes = maps.Clone(x.ctes)
		if x.ctes == nil {
			x.ctes = map[string]*cteCell{}
		}
		x.withCTEs(sel, nil)
	}
	return x.columnsIn(sel)
}

// columnsIn is columnsOf for a query whose CTEs are declared already.
func (x *sqlExec) columnsIn(sel *sqlir.SelectStmt) []string {
	if sel.SetOp != "" && sel.Larg != nil {
		return x.columnsOf(sel.Larg)
	}
	if len(sel.Values) > 0 {
		return outputNames(sel)
	}
	return outKeys(x.outputCols(sel, nil))
}

// pull runs the WHERE and the select list of a query that neither
// aggregates nor has window functions row by row, as Postgres pulls the
// rows on demand. The select list of a row is computed right after its
// WHERE, before the next row's, and without ORDER BY or DISTINCT no row
// past OFFSET and LIMIT is read. Under ORDER BY, Postgres computes a
// select list item with a volatile function after the sort, for the rows
// LIMIT lets through and those OFFSET skips, unless ORDER BY or DISTINCT
// reads it.
//
// Under ORDER BY with LIMIT, Postgres may skip the other items for the
// rows past LIMIT too, by an index scan in place of the sort or by an
// item's cost, and it pulls the rows of a FROM item only as far as LIMIT
// asks, where detest runs the item in full. Neither is modeled, as which
// rows Postgres reaches first there depends on its plan, so that a failure
// in a row past them, such as a division by zero, cannot be relied on
// either way. The forms whose effects would differ are refused by
// topSequenceCalls and partlyRead.
func (x *sqlExec) pull(sel *sqlir.SelectStmt, rows []jrow, outer *env) ([]string, []Row, error) {
	offset, limit, err := x.offsetLimit(sel, outer)
	if err != nil {
		return nil, nil, err
	}
	sorted := len(sel.OrderBy) > 0 || sel.Distinct || len(sel.DistinctOn) > 0
	ocols := x.outputCols(sel, rows)
	cols := outKeys(ocols)
	later := x.postponed(sel, ocols)
	value := func(it *selItem, i int) (any, error) {
		v, err := x.value(it, sel.Targets[i].Expr)
		if err != nil {
			return nil, x.unsupportedExpr(err, "in the select list")
		}
		return v, nil
	}
	var items []*selItem
	for _, r := range rows {
		if !sorted && limit >= 0 && len(items) >= offset+limit {
			break
		}
		ctx := r.env(outer)
		if sel.Where != nil {
			ok, err := x.evalBool(sel.Where, ctx)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				continue
			}
		}
		it := &selItem{ctx: ctx, jr: r}
		o, err := outputRow(ocols, r, func(i int) (any, error) {
			if later[i] {
				return nil, nil
			}
			return value(it, i)
		})
		if err != nil {
			return nil, nil, err
		}
		it.out = o
		items = append(items, it)
	}
	// Postgres sorts by the select list item an ORDER BY key matches, so
	// a volatile key is computed once with it, where outputValue would
	// compute it again.
	keys := slices.Clone(sel.OrderBy)
	for i, k := range keys {
		if !slices.ContainsFunc(sqlir.FuncCalls(k.Expr), func(f *sqlir.FuncCall) bool { return effectFuncs[f.Name] }) {
			continue
		}
		for p, c := range ocols {
			if c.alias == "" && c.col == "" && reflect.DeepEqual(sel.Targets[c.target].Expr, k.Expr) {
				pos := &sqlir.Const{Value: int64(p + 1)}
				x.noteOutput(pos, k.Expr) // so the key keeps its collation
				keys[i].Expr = pos
				break
			}
		}
	}
	if err := x.sortItems(keys, items, cols); err != nil {
		return nil, nil, err
	}
	if items, err = x.distinct(sel, items, cols); err != nil {
		return nil, nil, err
	}
	if limit >= 0 && offset+limit < len(items) {
		items = items[:offset+limit]
	}
	if len(later) > 0 {
		for _, it := range items {
			for _, c := range ocols {
				if !later[c.target] || c.alias != "" || c.col != "" {
					continue
				}
				v, err := value(it, c.target)
				if err != nil {
					return nil, nil, err
				}
				it.out[c.key] = v
			}
		}
	}
	items = items[min(offset, len(items)):]
	out := make([]Row, len(items))
	for i, it := range items {
		out[i] = it.out
	}
	return cols, out, nil
}

// postponed are the select list items Postgres computes after ORDER BY:
// those with a volatile function that no ORDER BY key reads, by the item's
// name, its position or the same expression. DISTINCT reads every item.
func (x *sqlExec) postponed(sel *sqlir.SelectStmt, ocols []outCol) map[int]bool {
	if len(sel.OrderBy) == 0 || sel.Distinct || len(sel.DistinctOn) > 0 {
		return nil
	}
	out := map[int]bool{}
	for p, c := range ocols {
		if c.alias != "" || c.col != "" {
			continue
		}
		t := sel.Targets[c.target]
		if !slices.ContainsFunc(sqlir.FuncCalls(t.Expr), func(f *sqlir.FuncCall) bool { return effectFuncs[f.Name] }) {
			continue
		}
		key := slices.ContainsFunc(sel.OrderBy, func(k sqlir.OrderKey) bool {
			switch v := k.Expr.(type) {
			case *sqlir.ColumnRef:
				if v.Table == "" && v.Column == c.key {
					return true
				}
			case *sqlir.Const:
				if n, ok := v.Value.(int64); ok && int(n) == p+1 {
					return true
				}
			}
			return reflect.DeepEqual(k.Expr, t.Expr)
		})
		if !key {
			out[c.target] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// compute is the rest of a query over the rows its FROM and WHERE found:
// grouping, window functions, the select list, ORDER BY, DISTINCT, LIMIT.
func (x *sqlExec) compute(sel *sqlir.SelectStmt, rows []jrow, outer *env) ([]string, []Row, error) {
	var items []*selItem
	var err error
	if isAggregate(sel) {
		if items, err = x.groups(sel, rows, outer); err != nil {
			return nil, nil, err
		}
	} else {
		for _, r := range rows {
			items = append(items, &selItem{ctx: r.env(outer), jr: r})
		}
	}
	if wins := windowsOf(sel); len(wins) > 0 {
		if err := x.computeWindows(wins, items); err != nil {
			return nil, nil, err
		}
	}
	if !x.tx.db.kind.InnoDB() && len(sel.OrderBy) == 0 && !sel.Distinct && len(sel.DistinctOn) == 0 {
		// Postgres projects a group or a row of the window functions as
		// LIMIT pulls it, so one past LIMIT is never computed.
		offset, limit, err := x.offsetLimit(sel, outer)
		if err != nil {
			return nil, nil, err
		}
		if limit >= 0 && offset+limit < len(items) {
			items = items[:offset+limit]
		}
	}
	cols, err := x.projectItems(sel, items, rows)
	if err != nil {
		return nil, nil, err
	}
	if err := x.sortItems(sel.OrderBy, items, cols); err != nil {
		return nil, nil, err
	}
	if items, err = x.distinct(sel, items, cols); err != nil {
		return nil, nil, err
	}
	out := make([]Row, len(items))
	for i, it := range items {
		out[i] = it.out
	}
	out, err = x.slice(sel, out, outer)
	return cols, out, err
}

func (x *sqlExec) where(sel *sqlir.SelectStmt, rows []jrow, outer *env) ([]jrow, error) {
	if sel.Where == nil {
		return rows, nil
	}
	var kept []jrow
	for _, r := range rows {
		ok, err := x.evalBool(sel.Where, r.env(outer))
		if err != nil {
			return nil, err
		}
		if ok {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

func isAggregate(sel *sqlir.SelectStmt) bool {
	return len(sel.GroupBy) > 0 || sel.Having != nil || blockAggregate(sel)
}

// blockAggregate reports an aggregate of the query block anywhere Postgres
// lets one stand, which makes the block one group without GROUP BY: in the
// select list, ORDER BY or DISTINCT ON, a window's arguments, PARTITION BY
// and ORDER BY included.
func blockAggregate(sel *sqlir.SelectStmt) bool {
	exprs := make([]sqlir.Expr, 0, len(sel.Targets)+len(sel.OrderBy)+len(sel.DistinctOn))
	for _, t := range sel.Targets {
		exprs = append(exprs, t.Expr)
	}
	for _, k := range sel.OrderBy {
		exprs = append(exprs, k.Expr)
	}
	exprs = append(exprs, sel.DistinctOn...)
	return slices.ContainsFunc(exprs, func(e sqlir.Expr) bool {
		return slices.ContainsFunc(sqlir.BlockFuncCalls(e), isAggregateCall)
	})
}

// clauseOnlyAggregate reports a query that groups only by an aggregate
// outside its select list's own, in ORDER BY, DISTINCT ON or a window.
// Postgres makes such a query one group and refuses any column the rest of
// it reads outside an aggregate, a check detest does not make, so the query
// is refused rather than computed over one group without that check.
func clauseOnlyAggregate(sel *sqlir.SelectStmt) bool {
	return len(sel.GroupBy) == 0 && sel.Having == nil && blockAggregate(sel) &&
		!slices.ContainsFunc(sel.Targets, func(t sqlir.Target) bool { return hasAggregate(t.Expr) })
}

// groups folds the rows into groups by GROUP BY and keeps those HAVING
// accepts. Without GROUP BY the whole input is one group, even when empty.
func (x *sqlExec) groups(sel *sqlir.SelectStmt, rows []jrow, outer *env) ([]*selItem, error) {
	type group struct{ rows []jrow }
	var gs []*group
	index := map[string]*group{}
	inputs := x.inputColumns(sel, rows)
	by := make([]sqlir.Expr, len(sel.GroupBy))
	for i, g := range sel.GroupBy {
		by[i] = groupExpr(sel, g, inputs)
	}
	for _, r := range rows {
		var kb strings.Builder
		for _, g := range by {
			v, err := x.eval(g, r.env(outer))
			if err != nil {
				return nil, err
			}
			valuesKey(&kb, v)
		}
		k := kb.String()
		g, ok := index[k]
		if !ok {
			g = &group{}
			index[k] = g
			gs = append(gs, g)
		}
		g.rows = append(g.rows, r)
	}
	if len(gs) == 0 && len(sel.GroupBy) == 0 {
		gs = append(gs, &group{})
	}
	var items []*selItem
	for _, g := range gs {
		sample := jrow{by: map[string]Row{}, merged: Row{}}
		if len(g.rows) > 0 {
			sample = g.rows[0]
		}
		genv := &aggEnv{env: sample.env(outer), rows: g.rows, x: x}
		if sel.Having != nil {
			ok, err := x.evalBoolAgg(sel.Having, genv)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		items = append(items, &selItem{ctx: genv.env, agg: genv, jr: sample})
	}
	return items, nil
}

// groupExpr is what a GROUP BY item groups by, as Postgres reads it: a name
// that is no column of the input but an output column's is that column's
// expression, and an integer the select list item at that position.
func groupExpr(sel *sqlir.SelectStmt, g sqlir.Expr, inputs map[string]bool) sqlir.Expr {
	switch v := g.(type) {
	case *sqlir.ColumnRef:
		if v.Table != "" || inputs[v.Column] {
			return g
		}
		for _, t := range sel.Targets {
			// The name the item goes by, given or derived, as the column
			// check resolves it.
			if !t.Star && targetName(t) == v.Column {
				return t.Expr
			}
		}
	case *sqlir.Const:
		if n, ok := v.Value.(int64); ok && n >= 1 && int(n) <= len(sel.Targets) && !sel.Targets[n-1].Star {
			return sel.Targets[n-1].Expr
		}
	}
	return g
}

// value evaluates e for an item: over its group when the query aggregates.
func (x *sqlExec) value(it *selItem, e sqlir.Expr) (any, error) {
	if it.agg != nil {
		return x.evalAgg(e, it.agg)
	}
	return x.eval(e, it.ctx)
}

func (x *sqlExec) projectItems(sel *sqlir.SelectStmt, items []*selItem, rows []jrow) ([]string, error) {
	cols := x.outputCols(sel, rows)
	for _, it := range items {
		o, err := outputRow(cols, it.jr, func(i int) (any, error) {
			v, err := x.value(it, sel.Targets[i].Expr)
			if err != nil {
				return nil, x.unsupportedExpr(err, "in the select list")
			}
			return v, nil
		})
		if err != nil {
			return nil, err
		}
		it.out = o
	}
	return outKeys(cols), nil
}

// outputValue resolves an ORDER BY or DISTINCT ON item as PostgreSQL does: an
// output column name or position, else an expression over the input.
func (x *sqlExec) outputValue(it *selItem, e sqlir.Expr, cols []string) (any, error) {
	switch v := e.(type) {
	case *sqlir.ColumnRef:
		if v.Table == "" {
			if val, ok := it.out[v.Column]; ok {
				return val, nil
			}
		}
	case *sqlir.Const:
		if n, ok := v.Value.(int64); ok && n >= 1 && int(n) <= len(cols) {
			return it.out[cols[n-1]], nil
		}
	}
	if it.ctx == nil {
		return x.eval(e, &env{merged: it.out})
	}
	return x.value(it, e)
}

func (x *sqlExec) sortItems(keys []sqlir.OrderKey, items []*selItem, cols []string) error {
	if len(keys) == 0 {
		return nil
	}
	vals := make([][]any, len(items))
	for i, it := range items {
		vals[i] = make([]any, len(keys))
		for j, k := range keys {
			v, err := x.outputValue(it, k.Expr, cols)
			if err != nil {
				return x.unsupportedExpr(err, "in ORDER BY")
			}
			vals[i][j] = v
		}
	}
	idx := make([]int, len(items))
	for i := range idx {
		idx[i] = i
	}
	colls, err := x.keyCollations(keys, vals)
	if err != nil {
		return err
	}
	sort.SliceStable(idx, func(a, b int) bool { return orderedBefore(keys, colls, vals[idx[a]], vals[idx[b]]) })
	sorted := make([]*selItem, len(items))
	for i, j := range idx {
		sorted[i] = items[j]
	}
	copy(items, sorted)
	return nil
}

// orderedBefore reports whether a sorts before b under keys, placing NULLs
// last when ascending and first when descending unless NULLS says otherwise,
// with the text of each key ordered by its collation in colls.
func orderedBefore(keys []sqlir.OrderKey, colls []sqlir.Collation, a, b []any) bool {
	for j, k := range keys {
		va, vb := derefValue(a[j]), derefValue(b[j])
		nullsFirst := k.Nulls == sqlir.NullsFirst || (k.Nulls == 0 && k.Desc)
		switch {
		case va == nil && vb == nil:
			continue
		case va == nil:
			return nullsFirst
		case vb == nil:
			return !nullsFirst
		}
		c, ok := compareOrdered(colls[j], va, vb)
		if !ok || c == 0 {
			continue
		}
		if k.Desc {
			return c > 0
		}
		return c < 0
	}
	return false
}

// distinct keeps the first item of each DISTINCT ON key, or of each distinct
// output row, in the order ORDER BY left them.
func (x *sqlExec) distinct(sel *sqlir.SelectStmt, items []*selItem, cols []string) ([]*selItem, error) {
	if !sel.Distinct && len(sel.DistinctOn) == 0 {
		return items, nil
	}
	seen := map[string]bool{}
	var kept []*selItem
	for _, it := range items {
		var kb strings.Builder
		if len(sel.DistinctOn) > 0 {
			for _, e := range sel.DistinctOn {
				v, err := x.outputValue(it, e, cols)
				if err != nil {
					return nil, err
				}
				valuesKey(&kb, v)
			}
		} else {
			for _, c := range cols {
				valuesKey(&kb, it.out[c])
			}
		}
		if k := kb.String(); !seen[k] {
			seen[k] = true
			kept = append(kept, it)
		}
	}
	return kept, nil
}

// slice applies OFFSET and LIMIT.
func (x *sqlExec) slice(sel *sqlir.SelectStmt, rows []Row, outer *env) ([]Row, error) {
	offset, limit, err := x.offsetLimit(sel, outer)
	if err != nil {
		return nil, err
	}
	rows = rows[min(offset, len(rows)):]
	if limit >= 0 && limit < len(rows) {
		rows = rows[:limit]
	}
	return rows, nil
}

// ordersByAlias reports whether ORDER BY names a select alias, which may
// order by another expression than the column of the same name.
func ordersByAlias(sel *sqlir.SelectStmt) bool {
	for _, k := range sel.OrderBy {
		c, ok := k.Expr.(*sqlir.ColumnRef)
		if !ok || c.Table != "" {
			continue
		}
		for _, t := range sel.Targets {
			// An alias that only repeats the name of a column of the
			// query's own items, as a bound view gives each bare column,
			// orders by that column. One of a query around it is a
			// constant here.
			if r, ok := t.Expr.(*sqlir.ColumnRef); ok && strings.EqualFold(r.Column, t.Alias) && readsOwnItem(sel, r) {
				continue
			}
			if t.Alias != "" && strings.EqualFold(t.Alias, c.Column) {
				return true
			}
		}
	}
	return false
}

// ordersByOwnColumnAlias reports whether ORDER BY names a select alias of a
// column of table, which MySQL may follow an index of. An alias of an
// expression or of an outer query's column is sorted by or is constant.
func ordersByOwnColumnAlias(sel *sqlir.SelectStmt, table, alias string) bool {
	if !ordersByAlias(sel) {
		return false
	}
	for _, k := range sel.OrderBy {
		c, ok := k.Expr.(*sqlir.ColumnRef)
		if !ok || c.Table != "" {
			continue
		}
		for _, t := range sel.Targets {
			r, ok := t.Expr.(*sqlir.ColumnRef)
			if ok && strings.EqualFold(t.Alias, c.Column) && (r.Table == "" || qualifies(r.Table, table, alias)) {
				return true
			}
		}
	}
	return false
}

// readsOwnItem reports whether r is qualified with an item of sel's FROM.
func readsOwnItem(sel *sqlir.SelectStmt, r *sqlir.ColumnRef) bool {
	if r.Table == "" {
		return false
	}
	items := []*sqlir.TableRef{sel.From}
	for i := range sel.Joins {
		items = append(items, &sel.Joins[i].Table)
	}
	return slices.ContainsFunc(items, func(t *sqlir.TableRef) bool {
		return t != nil && (t.Alias == r.Table || (t.Alias == "" && t.Name != "" && relname(t.Name) == r.Table))
	})
}

// lockOrder is the ORDER BY of a locking read with each key that names or
// numbers an output column replaced by what the column holds. A locking read
// sorts its rows before it computes the select list, so it has no output row
// to read such a key from, as outputValue does.
func (x *sqlExec) lockOrder(sel *sqlir.SelectStmt, rows []jrow) []sqlir.OrderKey {
	keys := slices.Clone(sel.OrderBy)
	if len(keys) == 0 {
		return nil
	}
	ocols := x.outputCols(sel, rows)
	for i, k := range keys {
		n := -1
		switch v := k.Expr.(type) {
		case *sqlir.ColumnRef:
			if v.Table == "" {
				n = slices.IndexFunc(ocols, func(c outCol) bool { return c.key == v.Column })
			}
		case *sqlir.Const:
			if p, ok := v.Value.(int64); ok && p >= 1 && int(p) <= len(ocols) {
				n = int(p) - 1
			}
		}
		if n < 0 {
			continue
		}
		if c := ocols[n]; c.alias != "" || c.col != "" {
			keys[i].Expr = &sqlir.ColumnRef{Table: c.alias, Column: c.col}
		} else {
			keys[i].Expr = sel.Targets[c.target].Expr
		}
	}
	return keys
}

// scanOrder is lockOrder as a scan of one range with LIMIT follows it,
// without the keys made of literals alone, which MySQL drops as constant.
// MySQL drops other constant expressions too, such as a function of
// literals, which are refused rather than listed. A column of an outer query
// stays, as MySQL sorts by it.
func (x *sqlExec) scanOrder(sel *sqlir.SelectStmt, table, alias string) ([]sqlir.OrderKey, error) {
	keys := x.lockOrder(sel, nil)
	if len(x.scanSearch(table, alias, sel.Where).ranges) > 1 {
		return keys, nil // unscannedOrder refuses a constant key there
	}
	n := len(keys)
	keys = slices.DeleteFunc(keys, func(k sqlir.OrderKey) bool { return literal(k.Expr) })
	for _, k := range keys {
		volatile := slices.ContainsFunc(sqlir.FuncCalls(k.Expr), func(f *sqlir.FuncCall) bool { return effectFuncs[f.Name] })
		if len(sqlir.ColumnRefs(k.Expr)) == 0 && !volatile {
			return nil, x.unsupported("a locking read with LIMIT ordered by a constant expression")
		}
	}
	// With no order left and no index searched, MySQL may read a secondary
	// index that holds every column the read uses, and stop in its order.
	if n > 0 && len(keys) == 0 && len(x.searchRange(table, alias, sel.Where).cols) == 0 && x.coveredBySecondary(sel, table, alias) {
		return nil, x.unsupported("a locking read with LIMIT ordered by a constant that a secondary index covers")
	}
	return keys, nil
}

func literal(e sqlir.Expr) bool {
	switch e := e.(type) {
	case *sqlir.Const, *sqlir.Param:
		return true
	case *sqlir.BinaryExpr:
		return slices.Contains([]string{"+", "-", "*"}, e.Op) && literal(e.L) && literal(e.R)
	}
	return false
}

// coveredBySecondary reports whether a secondary index of table holds every
// column sel reads of it outside its ORDER BY.
func (x *sqlExec) coveredBySecondary(sel *sqlir.SelectStmt, table, alias string) bool {
	def := x.tx.db.defs[table]
	if def == nil {
		return false
	}
	read := *sel
	read.OrderBy = nil
	read.Targets = nil
	for _, t := range sel.Targets {
		if !t.Star {
			read.Targets = append(read.Targets, t)
			continue
		}
		for _, c := range def.columns {
			read.Targets = append(read.Targets, sqlir.Target{Expr: &sqlir.ColumnRef{Column: c}})
		}
	}
	var indexes [][]string
	for _, ix := range def.indexes {
		indexes = append(indexes, ix.Columns)
	}
	for _, u := range def.uniques {
		var cols []string
		for _, e := range u.Elems {
			c, ok := e.(*sqlir.ColumnRef)
			if !ok {
				break
			}
			cols = append(cols, c.Column)
		}
		indexes = append(indexes, cols)
	}
	return slices.ContainsFunc(indexes, func(cols []string) bool { return x.covers(&read, table, alias, cols) })
}

// stopAt is where a scan with LIMIT stops: after the rows LIMIT and OFFSET
// take together. It is nil without a LIMIT.
func (x *sqlExec) stopAt(order []sqlir.OrderKey, limit, offset sqlir.Expr) (*scanStop, error) {
	n, err := x.count(limit, "LIMIT", nil)
	if err != nil || n < 0 {
		return nil, err
	}
	off, err := x.count(offset, "OFFSET", nil)
	if err != nil {
		return nil, err
	}
	return &scanStop{order: order, n: n + max(off, 0)}, nil
}

// count evaluates a LIMIT or OFFSET, -1 when there is none or it is NULL. A
// value bound to a parameter may be anything, so what is not a count is an
// error rather than a slice out of range.
func (x *sqlExec) count(e sqlir.Expr, what string, outer *env) (int, error) {
	if e == nil {
		return -1, nil
	}
	v, err := x.eval(e, &env{outer: outer})
	if err != nil {
		return 0, err
	}
	if derefValue(v) == nil {
		if x.tx.db.kind.InnoDB() {
			return 0, nil // MySQL reads a NULL count bound to a parameter as 0
		}
		return -1, nil // Postgres's LIMIT NULL is no limit
	}
	f, ok := toFloat(derefValue(v))
	if !ok || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		kind := sqlir.InvalidRowCountInLimit
		if what == "OFFSET" {
			kind = sqlir.InvalidRowCountInOffset
		}
		return 0, x.tx.db.kind.Error(kind, what+" must be a non-negative integer", "", "", "")
	}
	if f > math.MaxInt32 {
		return math.MaxInt32, nil // more than any table here holds, and an int cannot overflow
	}
	return int(f), nil
}

// finish orders, then slices, rows that are already output rows: those of a
// set operation or a VALUES list.
func (x *sqlExec) finish(sel *sqlir.SelectStmt, cols []string, rows []Row, outer *env) ([]string, []Row, error) {
	items := make([]*selItem, len(rows))
	for i, r := range rows {
		items[i] = &selItem{out: r}
	}
	if err := x.sortItems(sel.OrderBy, items, cols); err != nil {
		return nil, nil, err
	}
	for i, it := range items {
		rows[i] = it.out
	}
	rows, err := x.slice(sel, rows, outer)
	return cols, rows, err
}

func (x *sqlExec) evalValues(sel *sqlir.SelectStmt, outer *env) ([]string, []Row, error) {
	var cols []string
	if len(sel.Values) > 0 {
		for i := range sel.Values[0] {
			cols = append(cols, fmt.Sprintf("column%d", i+1))
		}
	}
	en := outer
	if en == nil {
		en = &env{}
	}
	kinds := x.valuesKinds[sel]
	rows := make([]Row, 0, len(sel.Values))
	for _, vs := range sel.Values {
		r := Row{}
		for i, e := range vs {
			v, err := x.eval(e, en)
			if err != nil {
				return nil, nil, err
			}
			if i < len(kinds) && kinds[i] != "" {
				if timeRank[kinds[i]] > 0 {
					v, err = x.toTimeType(v, kinds[i])
				} else {
					v, err = x.asBranchType(kinds[i], e, v)
				}
				if err != nil {
					return nil, nil, err
				}
			}
			if t := x.setOpCertain[sel]; i < len(t) && numberCategory(t[i]) == numberCategory("float8") {
				v = unscaled(v) // converted to the column's float8
			} else if n, ok := v.(scaledNum); ok && len(sel.Values) > 1 && (i >= len(t) || t[i] == "") {
				// The column may be a float8 the check cannot tell, which
				// drops the scale.
				v = scaledNum{n.v, -1}
			}
			if i < len(cols) {
				r[cols[i]] = v
			}
		}
		rows = append(rows, r)
	}
	return x.finish(sel, cols, rows, outer)
}

// setColumnFloat reports whether column i of a set operation is a numeric
// or a float by one of the queries' select lists, as floatTyped tells.
func setColumnFloat(sel *sqlir.SelectStmt, i int) bool {
	if sel.SetOp != "" {
		return setColumnFloat(sel.Larg, i) || setColumnFloat(sel.Rarg, i)
	}
	return i < len(sel.Targets) && !sel.Targets[i].Star && floatTyped(sel.Targets[i].Expr)
}

// evalSetOp combines two queries by column position, with the left one's
// column names. UNION, INTERSECT and EXCEPT remove duplicates; with ALL they
// keep them as a multiset.
func (x *sqlExec) evalSetOp(sel *sqlir.SelectStmt, outer *env) ([]string, []Row, error) {
	lcols, lrows, err := x.evalSelect(sel.Larg, outer)
	if err != nil {
		return nil, nil, err
	}
	rcols, rrows, err := x.evalSelect(sel.Rarg, outer)
	if err != nil {
		return nil, nil, err
	}
	if len(lcols) != len(rcols) {
		return nil, nil, x.tx.db.kind.Error(sqlir.SyntaxError, fmt.Sprintf("each %s query must have the same number of columns", strings.ToUpper(sel.SetOp)), "", "", "")
	}
	for i, r := range rrows {
		m := Row{}
		for j, c := range rcols {
			m[lcols[j]] = r[c]
		}
		rrows[i] = m
	}
	// A column the queries resolve to bytea or to an enum reads the text of
	// a literal or a string parameter under it as that type's input, and one
	// they resolve to text reads bytes a driver sent as the text they hold,
	// as Postgres types them.
	cols, typed := x.setOpColumns[sel]
	for j := range lcols {
		kind := cols.kind(j, lcols[j])
		if !typed || kind == "" {
			continue
		}
		for _, r := range slices.Concat(lrows, rrows) {
			switch v := derefValue(r[lcols[j]]).(type) {
			case string:
				if t := x.tx.db.enumOf(kind); t != nil {
					// An enum column reads it as the enum's input, so a
					// label sorts as the enum does and other text fails.
					ev, err := x.tx.db.enumInput(t, v, "", "")
					if err != nil {
						return nil, nil, err
					}
					r[lcols[j]] = ev
					continue
				}
				if kind != "bytea" {
					continue
				}
				b, berr := parseBytea(v)
				if berr != nil {
					return nil, nil, x.tx.db.kind.Error(berr.kind, berr.msg, "", "", "")
				}
				r[lcols[j]] = b
			case []byte:
				if kind == "text" {
					r[lcols[j]] = string(v)
				}
			}
		}
	}
	// Postgres gives each column of a set operation one type, so '1' under
	// an integer column is the integer 1, and text or a boolean under it is
	// an error. detest keeps values, which compare as they are here, so a
	// column that holds values of two kinds is refused.
	for i, c := range lcols {
		kinds := map[string]bool{}
		for _, r := range slices.Concat(lrows, rrows) {
			if k := valueKind(r[c]); k != "" {
				kinds[k] = true
			}
		}
		if len(kinds) > 1 {
			return nil, nil, x.unsupported("a set operation over a column of values of two types")
		}
		// An integer under a numeric or a float takes the column's type,
		// so 1 UNION ALL 3.0 gives numerics and x / 2 is 0.5 for both. The
		// type is the queries' whether or not a float row survives them.
		rows := slices.Concat(lrows, rrows)
		certain := ""
		if t := x.setOpCertain[sel]; i < len(t) {
			certain = t[i]
		}
		for _, r := range rows {
			n, ok := r[c].(scaledNum)
			switch {
			case !ok:
			case numberCategory(certain) == numberCategory("float8"):
				// A numeric under a float8 is converted to one, without
				// its scale.
				r[c] = n.v
			case certain == "":
				// The column may be a float8 the check cannot tell.
				r[c] = scaledNum{n.v, -1}
			}
		}
		if kinds["number"] && (setColumnFloat(sel, i) || slices.ContainsFunc(rows, func(r Row) bool { return isFloat(r[c]) })) {
			// Under a numeric, which no float8 row makes a float8, the
			// integer is a numeric of no places.
			numeric := certain == "numeric" || slices.ContainsFunc(rows, func(r Row) bool { _, ok := r[c].(scaledNum); return ok }) &&
				!slices.ContainsFunc(rows, func(r Row) bool { _, ok := r[c].(float64); return ok })
			for _, r := range rows {
				if n, ok := r[c].(scaledNum); ok {
					if i, ok := n.v.(int64); ok {
						r[c] = scaledNum{float64(i), n.scale}
					}
					continue
				}
				if n, ok := integer(derefValue(r[c])); ok {
					r[c] = float64(n)
					if numeric {
						r[c] = scaledNum{float64(n), 0}
					}
				}
			}
		}
	}
	key := func(r Row) string {
		var kb strings.Builder
		for _, c := range lcols {
			valuesKey(&kb, r[c])
		}
		return kb.String()
	}
	var out []Row
	switch sel.SetOp {
	case "union":
		out = append(append(out, lrows...), rrows...)
		if !sel.SetAll {
			seen := map[string]bool{}
			var kept []Row
			for _, r := range out {
				if k := key(r); !seen[k] {
					seen[k] = true
					kept = append(kept, r)
				}
			}
			out = kept
		}
	case "intersect", "except":
		right := map[string]int{}
		for _, r := range rrows {
			right[key(r)]++
		}
		emitted := map[string]bool{}
		for _, r := range lrows {
			k := key(r)
			in := right[k] > 0
			if sel.SetOp == "except" {
				in = !in
			}
			switch {
			case sel.SetAll && sel.SetOp == "intersect" && in:
				right[k]--
				out = append(out, r)
			case sel.SetAll && sel.SetOp == "except":
				if right[k] > 0 {
					right[k]--
				} else {
					out = append(out, r)
				}
			case !sel.SetAll && in && !emitted[k]:
				emitted[k] = true
				out = append(out, r)
			}
		}
	}
	return x.finish(sel, lcols, out, outer)
}

// evalLocking runs a query with FOR UPDATE or FOR SHARE: ORDER BY before
// locking, and OFFSET and LIMIT after, so they count the rows actually locked
// (FOR UPDATE SKIP LOCKED skips rows held by others) and the rows OFFSET
// skips are locked as well. On InnoDB the first table's search takes its
// next-key locks first, and an aggregate is computed over the rows locked.
func (x *sqlExec) evalLocking(sel *sqlir.SelectStmt, plan lockPlan, outer *env) ([]string, []Row, error) {
	var stop *scanStop // where the range locks stopped, which the rows follow
	var err error
	if x.tx.db.kind.InnoDB() {
		// A locking read reads the latest rows, also as a subquery of a
		// plain read that reads a snapshot.
		defer func(c bool) { x.consistent = c }(x.consistent)
		x.consistent = false
		if stop, err = x.rangeLocks(sel, plan); err != nil {
			return nil, nil, err
		}
	}
	if !x.tx.db.kind.InnoDB() && (sel.Limit != nil || sel.Offset != nil) {
		// Its WHERE runs for the rows it pulls, which LIMIT stops, where
		// detest tests every row before it locks any. A subquery that
		// reads no column around it runs once in both.
		once := map[*sqlir.SelectStmt]bool{}
		for _, q := range sqlir.Selects(sel.Where) {
			if x.uncorrelated[q] {
				for _, in := range sqlir.Selects(q) {
					once[in] = true
				}
			}
		}
		for _, q := range sqlir.Selects(sel.Where) {
			if !once[q] && x.effectfulQuery(q, nil, map[string]bool{}) {
				return nil, nil, x.unsupported("a correlated subquery that locks rows in the WHERE of a locking read with LIMIT or OFFSET")
			}
		}
	}
	rows, err := x.scan(sel, outer)
	if err != nil {
		return nil, nil, err
	}
	if rows, err = x.where(sel, rows, outer); err != nil {
		return nil, nil, err
	}
	if stop != nil {
		f := sel.From
		if err := x.inScanOrder(x.tx.db.resolve(f.Name), cmp.Or(f.Alias, relname(f.Name)), sel.Where, stop, rows); err != nil {
			return nil, nil, err
		}
	}
	if isAggregate(sel) || sel.Distinct || len(sel.DistinctOn) > 0 || len(windowsOf(sel)) > 0 {
		// planLocking lets these through on InnoDB only, which locks the
		// rows the query reads and computes the rest over them.
		locked, err := x.lockRows(sel, plan, rows, 0, -1, outer)
		if err != nil {
			return nil, nil, err
		}
		return x.compute(sel, locked, outer)
	}
	if err := x.order(sel.OrderBy, x.lockOrder(sel, rows), rows, outer); err != nil {
		return nil, nil, err
	}
	offset, limit, err := x.offsetLimit(sel, outer)
	if err != nil {
		return nil, nil, err
	}
	locked, err := x.lockRows(sel, plan, rows, offset, limit, outer)
	if err != nil {
		return nil, nil, err
	}
	return x.project(sel, locked, outer)
}

// lockRows locks the rows a locking read found, in order, with the locking
// clause's wait policy, and returns those it locked as they are now, past
// offset and up to limit (-1 for none).
func (x *sqlExec) lockRows(sel *sqlir.SelectStmt, plan lockPlan, rows []jrow, offset, limit int, outer *env) ([]jrow, error) {
	from, targets := plan.from, plan.targets
	mode := lockModeOf(sel.Lock)
	var locked []jrow
	skipped := 0 // rows locked for OFFSET, which Postgres locks too
rows:
	for _, r := range rows {
		if limit >= 0 && len(locked) >= limit {
			break
		}
		latest := map[string]Row{}
		changed := false
		for _, a := range targets {
			table := from.tables[a]
			at, cur, ok, err := x.tx.lockLatest(table, r.by[a].Key(), func(lk lockKey) error {
				if x.skipped[lk] && sel.Lock.SkipLocked {
					return errSkipLocked
				}
				if (sel.Lock.SkipLocked || sel.Lock.NoWait) && x.tx.heldByOther(lk, mode) {
					if sel.Lock.SkipLocked {
						return errSkipLocked
					}
					if sel.Lock.NoWait {
						return x.tx.db.kind.Error(sqlir.LockNotAvailable, fmt.Sprintf("could not obtain lock on row in relation %q", relname(table)), relname(table), "", "")
					}
				}
				return x.tx.lockMode(lk, mode)
			})
			if errors.Is(err, errSkipLocked) {
				continue rows
			}
			if err != nil {
				return nil, err
			}
			if !ok {
				continue rows // deleted while waited for
			}
			if mode == lockKeyShare && !x.tx.db.kind.InnoDB() && at == r.by[a].Key() && !x.tx.db.keyChanged(table, r.by[a], cur) &&
				x.tx.db.keyUpdated[lockKey{x.tx.db.resolve(table), at}] <= x.frozenAt {
				// An update that changed no key column takes FOR NO KEY
				// UPDATE, which FOR KEY SHARE does not conflict with, so
				// Postgres locks the version the snapshot sees and does not
				// follow the update chain to the newest one. A key update
				// since the snapshot, even one undone later, conflicts.
				cur = r.by[a]
			}
			latest[a] = cur
			changed = changed || !reflect.DeepEqual(cur, r.by[a])
		}
		// Postgres re-evaluates the predicate only for a row another
		// transaction changed, which matters for a volatile one.
		if changed {
			var ok bool
			var err error
			if r, ok, err = x.recheck(sel, r, latest, from, outer); err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		if skipped < offset {
			skipped++
			continue
		}
		locked = append(locked, r)
	}
	return locked, nil
}

// rangeLocks takes InnoDB's next-key locks of the first table's search, and
// of a joined table's lookup for each row the first table's search finds.
// Which table MySQL reads first is its optimizer's choice, except when the
// first one is a const table, looked up by a unique key, which it reads
// before the others; a locking join of any other shape is refused.
func (x *sqlExec) rangeLocks(sel *sqlir.SelectStmt, plan lockPlan) (*scanStop, error) {
	f := sel.From
	if f == nil || f.Name == "" || x.isCTE(f.Name) {
		return nil, nil
	}
	alias := cmp.Or(f.Alias, relname(f.Name))
	table := x.tx.db.resolve(f.Name)
	mode := lockModeOf(sel.Lock)
	x.lockingRead = sel
	defer func() { x.lockingRead = nil }()
	if len(sel.Joins) > 0 && x.tx.db.kind.InnoDB() {
		return nil, x.joinLocks(sel, plan, table, alias, mode)
	}
	if !slices.Contains(plan.targets, alias) {
		return nil, nil // FOR UPDATE OF names other tables
	}
	if sel.Limit != nil && x.tx.db.kind.InnoDB() && ordersByOwnColumnAlias(sel, table, alias) {
		// MySQL may follow an index in the order of the column the alias
		// names and stop at the LIMIT, also with no WHERE, where detest
		// locks the whole table.
		return nil, x.unsupported("a locking read with LIMIT ordered by a select alias")
	}
	if sel.Limit != nil && x.tx.db.kind.InnoDB() && (sel.Distinct || len(sel.GroupBy) > 0 || len(windowsOf(sel)) > 0) {
		// MySQL may read the groups in the order of an index and stop at
		// the group the LIMIT fills, or stop a window that needs no more
		// rows, where detest locks the whole search.
		return nil, x.unsupported("a locking read with LIMIT and DISTINCT, GROUP BY or a window function")
	}
	var stop *scanStop
	if len(sel.Joins) == 0 && len(sel.GroupBy) == 0 && !isAggregate(sel) && !sel.Distinct && len(windowsOf(sel)) == 0 {
		var err error
		order := sel.OrderBy
		if sel.Limit != nil && x.tx.db.kind.InnoDB() {
			if order, err = x.scanOrder(sel, table, alias); err != nil {
				return nil, err
			}
		}
		if stop, err = x.stopAt(order, sel.Limit, sel.Offset); err != nil {
			return nil, err
		}
	}
	defer x.pushDown(sel, table, alias, sel.Where)()
	return stop, x.nextKeyLocks(table, alias, sel.Where, mode, sel.Lock, stop)
}

// anyRow is a row of table with a value of its type in each column, for a
// check that depends on the shape of a search, not on its values.
func (x *sqlExec) anyRow(table string) Row {
	r := Row{}
	if def := x.tx.db.defs[table]; def != nil {
		for _, c := range def.columns {
			if mysqlNumericType(def.types[c]) {
				r[c] = int64(1)
			} else {
				r[c] = "1"
			}
		}
	}
	return r
}

// pushDown sets x.pushdown for a locking read's search of table by where,
// when it goes through a secondary index that does not hold every column
// the read uses of table, and returns the function that clears it.
func (x *sqlExec) pushDown(sel *sqlir.SelectStmt, table, alias string, where sqlir.Expr) func() {
	sr := x.searchRange(table, alias, where)
	def := x.tx.db.defs[table]
	if def == nil || sr.index == "" || sr.index == "PRIMARY" {
		return func() {}
	}
	x.pushdown = !x.covers(sel, table, alias, sr.cols)
	return func() { x.pushdown = false }
}

// covers reports whether an index on cols, with the primary key its
// entries end in, holds every column sel reads of table.
func (x *sqlExec) covers(sel *sqlir.SelectStmt, table, alias string, cols []string) bool {
	def := x.tx.db.defs[table]
	if def == nil {
		return false
	}
	covered := !slices.ContainsFunc(sel.Targets, func(t sqlir.Target) bool {
		return t.Star && (t.Table == "" || qualifies(t.Table, table, alias))
	})
	walkNodes(sel, func(n any) {
		if c, ok := n.(*sqlir.ColumnRef); ok && x.searchedColumn(c, table, alias) && !slices.Contains(cols, c.Column) && !slices.Contains(def.pk, c.Column) {
			covered = false
		}
	})
	return covered
}

// joinLocks takes the next-key locks of a locking read joining a const table,
// first, with one more: the first table's lookup, then the joined table's
// search by ON and WHERE with each row found, as MySQL's nested loop runs
// them.
func (x *sqlExec) joinLocks(sel *sqlir.SelectStmt, plan lockPlan, table, alias string, mode lockMode) error {
	if len(sel.Joins) > 1 {
		return x.unsupported("a locking read joining more than two tables, whose join order MySQL's optimizer chooses")
	}
	j := sel.Joins[0]
	if j.Table.Name == "" || x.isCTE(j.Table.Name) {
		return x.unsupported("a locking read joining a subquery, a CTE or a function")
	}
	if sel.Limit != nil || sel.Offset != nil {
		return x.unsupported("a locking read joining tables with LIMIT or OFFSET, which stop MySQL's nested loop partway")
	}
	sr := x.searchRange(table, alias, sel.Where)
	if !sr.unique || len(sr.ranges) != 1 {
		return x.unsupported("a locking read joining tables whose first table is not looked up by one value of a unique key, so MySQL's optimizer chooses which table it reads first")
	}
	jalias := cmp.Or(j.Table.Alias, relname(j.Table.Name))
	jtable := x.tx.db.resolve(j.Table.Name)
	where := j.On
	if sel.Where != nil {
		where = &sqlir.BinaryExpr{Op: "AND", L: j.On, R: sel.Where}
	}
	// outer is the const row MySQL reads first, if it is there and passes
	// the conditions on the first table alone; without one, MySQL reads
	// nothing of the joined table.
	conds := splitAnd(sel.Where)
	if j.Kind != sqlir.LeftJoin {
		conds = append(conds, splitAnd(j.On)...) // an inner join's ON filters the first table's rows as WHERE does
	}
	var own []sqlir.Expr
	for _, c := range conds {
		if !slices.ContainsFunc(sqlir.ColumnRefs(c), func(c *sqlir.ColumnRef) bool { return x.searchedColumn(c, jtable, jalias) }) {
			own = append(own, c)
		}
	}
	outer := func() ([]Row, error) {
		var out []Row
	rows:
		for _, r := range x.tx.selectNoYield(table, nil) {
			if !sr.ranges[0].contains(keyOf(r, sr.key)) {
				continue
			}
			for _, c := range own {
				if ok, err := x.evalBool(c, newJrow(alias, r).env(nil)); err != nil {
					return nil, err
				} else if !ok {
					continue rows
				}
			}
			out = append(out, r)
		}
		return out, nil
	}
	defer func() { x.searchOuter = nil }()
	locksJoined := slices.Contains(plan.targets, jalias)
	// Checked before anything is locked, as a refused statement must leave
	// the transaction as it was.
	if err := x.checkLocking(table, alias, sel.Where); err != nil {
		return err
	}
	if locksJoined {
		rows, err := outer()
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			// The first table's lock may wait for a row it cannot see yet,
			// so the joined search is checked for a row of any values.
			rows = []Row{x.anyRow(table)}
		}
		for _, r := range rows {
			x.searchOuter = &searchOuter{table: jtable, alias: jalias, env: newJrow(alias, r).env(nil)}
			if err := x.checkLocking(jtable, jalias, where); err != nil {
				return err
			}
		}
	}
	x.searchOuter = nil
	if slices.Contains(plan.targets, alias) {
		if err := x.nextKeyLocks(table, alias, sel.Where, mode, sel.Lock, nil); err != nil {
			return err
		}
	}
	if !locksJoined {
		return nil
	}
	rows, err := outer() // as they are once the first table's lock is granted
	if err != nil {
		return err
	}
	for _, r := range rows {
		x.searchOuter = &searchOuter{table: jtable, alias: jalias, env: newJrow(alias, r).env(nil)}
		clear := x.pushDown(sel, jtable, jalias, where)
		err := x.nextKeyLocks(jtable, jalias, where, mode, sel.Lock, nil)
		clear()
		if err != nil {
			return err
		}
	}
	return nil
}

// isCTE reports whether name is a CTE of the statement, which shadows a table
// of the same name. An empty CTE has no rows, so its presence is the key's.
func (x *sqlExec) isCTE(name string) bool {
	_, ok := x.cteRows(name)
	_, pending := x.pendingCTEs[name]
	return ok || pending
}

// lockPlan is what a locking read locks, worked out before it runs.
type lockPlan struct {
	from    fromItems
	targets []string
}

// planLocking checks a locking read and works out the FROM items it locks,
// from the statement alone.
func (x *sqlExec) planLocking(sel *sqlir.SelectStmt) (lockPlan, error) {
	// InnoDB locks the rows such a query reads; Postgres refuses it.
	if (isAggregate(sel) || sel.Distinct || len(sel.DistinctOn) > 0 || len(windowsOf(sel)) > 0) && !x.tx.db.kind.InnoDB() {
		return lockPlan{}, x.unsupported("FOR UPDATE with GROUP BY, DISTINCT or window functions")
	}
	// Postgres allows neither in WHERE or ON at all.
	preds := []sqlir.Expr{sel.Where}
	for _, j := range sel.Joins {
		preds = append(preds, j.On)
	}
	for _, p := range preds {
		if hasAggregate(p) || len(windowsIn(p)) > 0 {
			return lockPlan{}, x.unsupported("an aggregate or window function in WHERE or ON")
		}
	}
	from := x.fromItemsOf(sel)
	targets, err := x.lockTargets(sel.Lock, from)
	return lockPlan{from: from, targets: targets}, err
}

// lockTargets is the FROM items whose rows a locking clause locks: those it
// names, or every table in FROM.
func (x *sqlExec) lockTargets(l *sqlir.LockClause, from fromItems) ([]string, error) {
	names := l.Of
	if len(names) == 0 {
		names = from.aliases
	}
	if from.lateral {
		// A lateral item's rows come from the rows before it, which the
		// re-check after a wait would have to feed again.
		return nil, x.unsupported("FOR UPDATE with LATERAL or a function in FROM")
	}
	var out []string
	for _, a := range names {
		if !slices.Contains(from.aliases, a) {
			return nil, x.tx.db.kind.Error(sqlir.UndefinedTable, fmt.Sprintf("relation %q in FOR UPDATE clause not found in FROM clause", a), a, "", "")
		}
		if kind := from.kinds[a]; kind != "" {
			// Postgres locks the tables behind a view or subquery, which
			// detest does not. A WITH query or a function it leaves alone
			// unless named, and then refuses.
			if (kind == "cte" || kind == "function") && len(l.Of) == 0 {
				continue
			}
			return nil, x.unsupported("FOR UPDATE on a " + kind)
		}
		if from.nullable[a] {
			return nil, x.unsupported("FOR UPDATE on the nullable side of an outer join")
		}
		out = append(out, a)
	}
	return out, nil
}

// recheck evaluates the predicate again with the locked rows of r at their
// newest version, latest, as Read Committed does after a wait: a row no
// longer matching is not returned.
func (x *sqlExec) recheck(sel *sqlir.SelectStmt, r jrow, latest map[string]Row, from fromItems, outer *env) (jrow, bool, error) {
	if len(latest) == 0 {
		return r, true, nil
	}
	by := maps.Clone(r.by)
	maps.Copy(by, latest)
	// Join again in FROM order, as scan does, with the rows each item was
	// joined to: Postgres does not look for new join partners either.
	n := newJrow(from.aliases[0], by[from.aliases[0]])
	if from.tables[from.aliases[0]] == "" {
		n.base = nil
	}
	for i, join := range sel.Joins {
		a := from.aliases[i+1]
		cand := n.with(a, by[a])
		if join.On != nil && by[a] != nil {
			ok, err := x.evalBool(join.On, cand.env(outer))
			if err != nil {
				return jrow{}, false, err
			}
			if !ok {
				if join.Kind != sqlir.LeftJoin {
					return jrow{}, false, nil
				}
				cand = n.with(a, nil)
			}
		}
		n = cand
	}
	if sel.Where != nil {
		ok, err := x.evalBool(sel.Where, n.env(outer))
		if err != nil || !ok {
			return jrow{}, false, err
		}
	}
	return n, true, nil
}

// errSkipLocked stops lockLatest at a row SKIP LOCKED passes over.
var errSkipLocked = errors.New("row skipped by SKIP LOCKED")

// lockModeOf is the row lock a locking clause takes.
func lockModeOf(l *sqlir.LockClause) lockMode {
	switch l.Strength {
	case "no key update":
		return lockNoKeyUpdate
	case "share":
		return lockShare
	case "key share":
		return lockKeyShare
	}
	return lockUpdate
}

// windowsOf returns the window functions of the select list, ORDER BY and
// DISTINCT ON.
func windowsOf(sel *sqlir.SelectStmt) []*sqlir.WindowFunc {
	var out []*sqlir.WindowFunc
	for _, t := range sel.Targets {
		out = append(out, windowsIn(t.Expr)...)
	}
	for _, k := range sel.OrderBy {
		out = append(out, windowsIn(k.Expr)...)
	}
	for _, e := range sel.DistinctOn {
		out = append(out, windowsIn(e)...)
	}
	return out
}

// windowsIn returns the window functions in e, not those of its subqueries.
func windowsIn(e sqlir.Expr) []*sqlir.WindowFunc {
	var out []*sqlir.WindowFunc
	var walk func(e sqlir.Expr)
	walk = func(e sqlir.Expr) {
		switch v := e.(type) {
		case *sqlir.WindowFunc:
			out = append(out, v)
		case *sqlir.FuncCall:
			for _, a := range v.Args {
				walk(a)
			}
		case *sqlir.BinaryExpr:
			walk(v.L)
			walk(v.R)
		case *sqlir.UnaryExpr:
			walk(v.X)
		case *sqlir.Cast:
			walk(v.X)
		case *sqlir.Collate:
			walk(v.X)
		case *sqlir.IsNull:
			walk(v.X)
		case *sqlir.InExpr:
			walk(v.X)
			for _, e := range v.List {
				walk(e)
			}
		case *sqlir.ArrayCmp:
			walk(v.X)
		case *sqlir.RowExpr:
			for _, e := range v.Items {
				walk(e)
			}
		case *sqlir.CaseExpr:
			walk(v.Arg)
			for _, w := range v.Whens {
				walk(w.When)
				walk(w.Then)
			}
			walk(v.Else)
		}
	}
	walk(e)
	return out
}

// computeWindows evaluates each window function for every item and keeps the
// value in the item's context, where eval finds it.
func (x *sqlExec) computeWindows(wins []*sqlir.WindowFunc, items []*selItem) error {
	// Before the partitions, which a table with no rows has none of, so
	// that a call with other arguments than its function takes fails on an
	// empty table as on the server.
	for _, w := range wins {
		if what := windowArityMismatch(w.Func); what != "" {
			return x.unsupported(what)
		}
	}
	for _, it := range items {
		if it.ctx.win == nil {
			it.ctx.win = map[*sqlir.WindowFunc]any{}
		}
	}
	for _, w := range wins {
		var parts [][]*selItem
		index := map[string]int{}
		for _, it := range items {
			var kb strings.Builder
			for _, e := range w.Partition {
				v, err := x.value(it, e)
				if err != nil {
					return err
				}
				valuesKey(&kb, v)
			}
			k := kb.String()
			i, ok := index[k]
			if !ok {
				i = len(parts)
				index[k] = i
				parts = append(parts, nil)
			}
			parts[i] = append(parts[i], it)
		}
		for _, part := range parts {
			if err := x.computeWindow(w, part); err != nil {
				return err
			}
		}
	}
	return nil
}

func (x *sqlExec) computeWindow(w *sqlir.WindowFunc, part []*selItem) error {
	keys := make([][]any, len(part))
	for i, it := range part {
		keys[i] = make([]any, len(w.Order))
		for j, k := range w.Order {
			v, err := x.value(it, k.Expr)
			if err != nil {
				return err
			}
			keys[i][j] = v
		}
	}
	idx := make([]int, len(part))
	for i := range idx {
		idx[i] = i
	}
	colls, err := x.keyCollations(w.Order, keys)
	if err != nil {
		return err
	}
	sort.SliceStable(idx, func(a, b int) bool { return orderedBefore(w.Order, colls, keys[idx[a]], keys[idx[b]]) })
	sorted := make([]*selItem, len(part))
	skeys := make([][]any, len(part))
	for i, j := range idx {
		sorted[i], skeys[i] = part[j], keys[j]
	}
	peer := func(a, b int) bool {
		return !orderedBefore(w.Order, colls, skeys[a], skeys[b]) && !orderedBefore(w.Order, colls, skeys[b], skeys[a])
	}
	// lastPeer[i] is the last row sharing row i's ORDER BY values: the end of
	// the default frame.
	lastPeer := make([]int, len(sorted))
	for i := len(sorted) - 1; i >= 0; i-- {
		lastPeer[i] = i
		if i+1 < len(sorted) && peer(i, i+1) {
			lastPeer[i] = lastPeer[i+1]
		}
	}
	arg := func(it *selItem, n int) (any, error) {
		if n >= len(w.Func.Args) {
			return nil, nil
		}
		return x.value(it, w.Func.Args[n])
	}
	rank, dense := 0, 0
	for i, it := range sorted {
		frameEnd := len(sorted) - 1
		if len(w.Order) > 0 && !w.Whole {
			frameEnd = lastPeer[i]
		}
		if i == 0 || !peer(i-1, i) {
			rank, dense = i+1, dense+1
		}
		var v any
		switch name := w.Func.Name; name {
		case "row_number":
			v = int64(i + 1)
		case "rank":
			v = int64(rank)
		case "dense_rank":
			v = int64(dense)
		case "count", "sum", "min", "max", "avg":
			var vals []any
			n := 0
			for _, f := range sorted[:frameEnd+1] {
				n++
				if w.Func.Star {
					continue
				}
				a, err := arg(f, 0)
				if err != nil {
					return err
				}
				if derefValue(a) != nil {
					vals = append(vals, x.aggOperand(name, a))
				}
			}
			kind := unknownKind
			if len(w.Func.Args) > 0 {
				kind = exprNumberKind(w.Func.Args[0])
			}
			var err error
			var coll sqlir.Collation
			if len(w.Func.Args) > 0 && (name == "min" || name == "max") {
				if coll, err = x.orderCollation(w.Func.Args[0]); err == nil {
					coll, err = decide(coll, vals...)
				}
				if err != nil {
					return err
				}
			}
			if v, err = x.foldAggregate(name, w.Func.Star, vals, n, kind, coll); err != nil {
				return err
			}
		case "first_value", "last_value":
			at := 0
			if name == "last_value" {
				at = frameEnd
			}
			var err error
			if v, err = arg(sorted[at], 0); err != nil {
				return err
			}
		case "lag", "lead":
			off := int64(1)
			if len(w.Func.Args) > 1 {
				o, err := arg(it, 1)
				if err != nil {
					return err
				}
				if derefValue(o) == nil && !x.tx.db.kind.InnoDB() {
					// Postgres returns NULL for a NULL offset, neither the
					// row's value nor the default.
					it.ctx.win[w] = nil
					continue
				}
				n, ok := toInt64(derefValue(o))
				if x.tx.db.kind.InnoDB() && (!ok || n < 0) {
					return x.unsupported(name + " with an offset other than a nonnegative integer")
				}
				if ok {
					off = n
				}
			}
			at := i - int(off)
			if name == "lead" {
				at = i + int(off)
			}
			var err error
			from := 0
			if at >= 0 && at < len(sorted) {
				v, err = arg(sorted[at], 0)
			} else {
				from = 2
				v, err = arg(it, 2)
			}
			if err != nil {
				return err
			}
			if v, err = x.toTimeType(v, x.exprTypes[w.Func]); err != nil {
				return err
			}
			if from < len(w.Func.Args) {
				if v, err = x.asBranchType(x.branchType(w.Func), w.Func.Args[from], v); err != nil {
					return err
				}
			}
			if x.scaleTypes[w.Func] == "float8" {
				v = unscaled(v) // converted to the float8 of the value or the default
			}
		default:
			return x.unsupported("window function " + name)
		}
		it.ctx.win[w] = v
	}
	return nil
}

// aggOperand is a value SUM or AVG adds up: on MySQL, a string as the
// number it converts to, which foldAggregate would otherwise count as 0.
func (x *sqlExec) aggOperand(name string, v any) any {
	if (name == "sum" || name == "avg") && x.tx.db.kind.InnoDB() {
		return mysqlArithOperand(v)
	}
	return v
}

// foldAggregate folds the non-NULL values of an aggregate's argument; n is
// the row count, which count(*) returns, and kind the argument's number
// kind, by which a sum or an average of floats is kept as it is computed.
func (x *sqlExec) foldAggregate(name string, star bool, vals []any, n int, kind numberKind, coll sqlir.Collation) (any, error) {
	out, err := x.foldAggregateValue(name, star, vals, n, kind, coll)
	if err != nil {
		return nil, err
	}
	return x.aggScaled(name, vals, out), nil
}

func (x *sqlExec) foldAggregateValue(name string, star bool, vals []any, n int, kind numberKind, coll sqlir.Collation) (any, error) {
	switch name {
	case "count":
		if star {
			return int64(n), nil
		}
		return int64(len(vals)), nil
	case "sum", "avg":
		if len(vals) == 0 {
			return nil, nil
		}
		total, ints, ranged := 0.0, true, false
		lo, hi, known := new(big.Rat), new(big.Rat), kind != floatKind
		for _, val := range vals {
			// The values of one column are all DECIMALs or all DOUBLEs, so
			// a plain one adds as the decimal it prints as, and the float
			// total stands for the DOUBLEs.
			r, ok := numBounds(val)
			if q, exact := exactRat(val); exact {
				r, ok = numRange{q, q, r.flt}, true
			}
			if _, isInt := integer(derefValue(val)); !isInt {
				ints = false
			}
			if isRange(val) {
				ranged = true
			}
			if !ok {
				f, isNum := toFloat(derefValue(val))
				if !isNum {
					// Postgres sums and averages an interval as an interval,
					// which this numeric fold would count as 0.
					return nil, x.unsupported(fmt.Sprintf("%s of a %T", name, derefValue(val)))
				}
				total += f
				known = false
				continue
			}
			total += r.flt
			lo.Add(lo, r.lo)
			hi.Add(hi, r.hi)
		}
		if ranged && !known {
			return nil, x.errInexact()
		}
		if name == "avg" {
			avg := total / float64(len(vals))
			if !known {
				return avg, nil
			}
			n := new(big.Rat).SetInt64(int64(len(vals)))
			lo, _ = x.quotientBounds(lo.Quo(lo, n))
			_, hi = x.quotientBounds(hi.Quo(hi, n))
			return rangeValue(lo, hi, avg), nil
		}
		// The sum of floats or numerics stays a float, so dividing it is
		// not integer division.
		if ints {
			return numeric(total), nil
		}
		if !known {
			return total, nil
		}
		return rangeValue(lo, hi, total), nil
	default:
		if len(vals) == 0 {
			return nil, nil
		}
		best := vals[0]
		for _, val := range vals[1:] {
			c, _ := compareOrdered(coll, val, best)
			if (name == "min" && c < 0) || (name == "max" && c > 0) {
				best = val
			}
		}
		return best, nil
	}
}

// outputKeys are the keys of the select list's columns in an output row: the
// column names, with a repeated name told apart by a suffix the driver strips
// (Postgres returns both ?column? columns of SELECT 1, 2 under that name).
func outputKeys(targets []sqlir.Target) []string {
	keys := make([]string, len(targets))
	seen := map[string]bool{}
	for i, t := range targets {
		if t.Star {
			continue
		}
		k := targetName(t)
		if seen[k] {
			k = fmt.Sprintf("%s\x00%d", k, i)
		}
		seen[k] = true
		keys[i] = k
	}
	return keys
}

// renamedCols is cols with the first ones renamed to names, as AS
// alias(a, b) renames them.
func renamedCols(cols, names []string) []string {
	out := slices.Clone(cols)
	used := map[string]bool{}
	for i := range min(len(out), len(names)) {
		out[i] = names[i]
		used[names[i]] = true
	}
	// A column the list leaves unnamed keeps the name its query gives it,
	// which outputKeys suffixed only to tell it from a column the list
	// has renamed away.
	for _, c := range out[min(len(out), len(names)):] {
		used[c] = true
	}
	for i := len(names); i < len(out); i++ {
		if j := strings.IndexByte(out[i], 0); j > 0 && !used[out[i][:j]] {
			out[i] = out[i][:j]
			used[out[i]] = true
		}
	}
	return out
}

func (x *sqlExec) noteCols(key any, cols []string) {
	if x.queryCols == nil {
		x.queryCols = map[any][]string{}
	}
	x.queryCols[key] = cols
}

// outCol is a column of a query's output: a select list item, or a column
// of the FROM item alias a * expands to.
type outCol struct {
	key        string
	target     int
	alias, col string
}

// outputCols are the columns of a query's output, in order. A * expands to
// the columns of the FROM items in FROM order, each in its own order, the
// order Postgres gives them and a positional Scan reads them by. A name two
// items share is kept twice, under a key the driver strips.
func (x *sqlExec) outputCols(sel *sqlir.SelectStmt, rows []jrow) []outCol {
	keys := outputKeys(sel.Targets)
	seen := map[string]bool{}
	for i, t := range sel.Targets {
		if !t.Star {
			seen[keys[i]] = true
		}
	}
	var out []outCol
	for i, t := range sel.Targets {
		if !t.Star {
			out = append(out, outCol{key: keys[i], target: i})
			continue
		}
		if sel.From == nil {
			continue
		}
		items := fromRefs(sel)
		from := x.fromItemsOf(sel)
		for n, it := range items {
			alias := from.aliases[n]
			if t.Table != "" && alias != t.Table {
				continue
			}
			for _, c := range x.itemColumns(it, alias, rows) {
				k := c
				if seen[k] {
					k = fmt.Sprintf("%s\x00%d.%d", c, i, len(out))
				}
				seen[k] = true
				out = append(out, outCol{key: k, target: i, alias: alias, col: c})
			}
		}
	}
	return out
}

func fromRefs(sel *sqlir.SelectStmt) []sqlir.TableRef {
	if sel.From == nil {
		return nil
	}
	items := []sqlir.TableRef{*sel.From}
	for _, j := range sel.Joins {
		items = append(items, j.Table)
	}
	return items
}

// inputColumns are the names of the columns of a query's FROM items, which
// a GROUP BY name refers to before an output column of the same name. They
// are taken from the items rather than from each row, as an unmatched row
// of an outer join has none of its nullable side's.
func (x *sqlExec) inputColumns(sel *sqlir.SelectStmt, rows []jrow) map[string]bool {
	out := map[string]bool{}
	from := x.fromItemsOf(sel)
	for n, it := range fromRefs(sel) {
		for _, c := range x.itemColumns(it, from.aliases[n], rows) {
			out[c] = true
		}
	}
	return out
}

// itemColumns are the columns of a FROM item in order: a table's as
// declared, a query's as it returned them. Those of an item detest knows no
// order of, such as a function or a table no schema declared, are sorted.
func (x *sqlExec) itemColumns(t sqlir.TableRef, alias string, rows []jrow) []string {
	switch {
	case t.Sub != nil:
		if cols, ok := x.queryCols[t.Sub]; ok {
			return cols
		}
		if rows == nil {
			// A query Postgres pulled no row from, which did not run.
			return renamedCols(x.columnsOf(t.Sub), t.Columns)
		}
	case t.Func != nil:
		// The value column, then the ordinality one, as functionRows names
		// them, with no rows too.
		names := []string{t.Func.Name}
		switch {
		case len(t.Columns) > 0:
			names[0] = t.Columns[0]
		case t.Alias != "":
			names[0] = t.Alias
		}
		if t.Ordinality {
			ord := "ordinality"
			if len(t.Columns) > 1 {
				ord = t.Columns[1]
			}
			names = append(names, ord)
		}
		return names
	default:
		if x.isCTE(t.Name) {
			if cols, ok := x.cteColumns(t.Name); ok {
				return cols
			}
			if c := x.ctes[t.Name]; c != nil && rows == nil {
				// In the scope it was declared in, which does not hold
				// itself, as runCTE runs it.
				saved := x.ctes
				x.ctes = maps.Clone(c.scope)
				cols := x.columnsOf(c.def)
				x.ctes = saved
				return cols
			}
			if cte, ok := x.pendingCTEs[t.Name]; ok && rows == nil {
				// Without the reader's CTEs, as runPendingCTE runs it.
				saved := x.ctes
				x.ctes = map[string]*cteCell{}
				cols := x.columnsOf(cte.Select)
				x.ctes = saved
				return cols
			}
			break
		}
		table := x.tx.db.resolve(t.Name)
		if v := x.tx.db.views[table]; v != nil {
			if cols, ok := x.queryCols[v.View]; ok {
				return cols
			}
			if rows == nil {
				// Without the statement's CTEs, as viewRows runs it.
				ctes, pending, wrows, wcols := x.ctes, x.pendingCTEs, x.writeRows, x.writeCols
				x.ctes, x.pendingCTEs, x.writeRows, x.writeCols = map[string]*cteCell{}, nil, nil, nil
				cols := x.columnsOf(v.View)
				x.ctes, x.pendingCTEs, x.writeRows, x.writeCols = ctes, pending, wrows, wcols
				return renamedCols(cols, v.ViewColumns)
			}
			break
		}
		if def := x.tx.db.defs[table]; def != nil {
			return def.columns
		}
	}
	set := map[string]bool{}
	for _, r := range rows {
		for k := range r.by[alias] {
			if k != "_key" {
				set[k] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// outputRow is the output row of out's columns, the select list items'
// values given by value.
func outputRow(cols []outCol, jr jrow, value func(i int) (any, error)) (Row, error) {
	o := Row{}
	for _, c := range cols {
		if c.alias != "" || c.col != "" {
			o[c.key] = jr.by[c.alias][c.col]
			continue
		}
		v, err := value(c.target)
		if err != nil {
			return nil, err
		}
		o[c.key] = v
	}
	return o, nil
}

func outKeys(cols []outCol) []string {
	keys := make([]string, len(cols))
	for i, c := range cols {
		keys[i] = c.key
	}
	return keys
}
