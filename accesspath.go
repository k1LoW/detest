package detest

import (
	"reflect"
	"slices"
	"time"

	"github.com/k1LoW/detest/internal/sqlir"
)

// accessPath is how one search of an InnoDB table reads it. It names the
// index the search goes by, the ranges of that index it reads and where a
// LIMIT stops it. InnoDB locks the index records a statement scans, not the rows it
// matches, so the path decides which records and gaps the statement locks,
// in which order its scan meets the rows, and which of them a LIMIT takes.
//
// A path is decided once for a search, from the statement and the schema,
// before any row is read or locked, and everything that depends on how the
// table is read takes it from the path. That is the refusals, the locks,
// the order of the rows and whether a write goes row by row. Deciding it
// again at each of those places, as detest did, let two of them disagree
// about one statement.
//
// MySQL's optimizer chooses a path by cost, from statistics of the data,
// so one statement over one schema may read an index on one table and scan
// all of another. detest does not follow that choice. It takes the path
// that reads the index the WHERE searches by, and refuses a search more
// than one index serves.
//
// A path holds no rows. A lock may wait, and the rows a scan meets are read
// again after each wait, so what depends on them, such as a scan that runs
// out of its range before its LIMIT, is decided while the locks are taken.
//
// A statement searches a table once, except a locking join, which searches
// the joined table once for each row of the first, each by a path of its
// own, as the keys it looks up come from that row.
type accessPath struct {
	table, alias string
	where        sqlir.Expr
	// stop is where a LIMIT stops the scan, nil for a search without one.
	stop *scanStop
	// search is the index the WHERE searches by and the ranges it reads,
	// with no columns when no index serves the WHERE.
	search indexSearch
	// scan is the index that a scan a LIMIT may stop follows. It is search,
	// or the whole primary key when no index serves the WHERE.
	scan indexSearch
	// gaps is set for a search that takes gap locks, at Repeatable Read and
	// Serializable, and for a foreign key check at any level. Without them,
	// secondary is set for one that takes the record locks of a secondary
	// index it reads through.
	gaps, secondary bool
	// dir is the direction MySQL reads the ranges in for the ORDER BY.
	// unsure is set when detest does not know it, as readDir says.
	dir    readDir
	unsure bool
	// ref is set for a locking read of one key by equalities, which MySQL
	// looks up as a key and not as a range that starts and ends at it.
	ref bool
	// indexOnly is set for a shared locking read from the end of a secondary
	// index that holds every column it reads, which does not go to the rows.
	// Such a read from the start of an index comes to the rows by reachEntry.
	indexOnly bool
	// reach is how the statement comes to the rows it locks.
	reach rowReach
	// took is the primary keys of the rows a scan for a descending ORDER BY
	// matched at Read Committed. A row put into the range behind the scan
	// while it waited is none of them.
	took map[string]bool
	// unsorted is set for a statement with no ORDER BY and for one whose
	// ORDER BY MySQL drops, as the WHERE fixes every column it names, in a
	// shape knownDir lists.
	unsorted bool
	// returned is set for a locking read with no ORDER BY that returns its
	// rows in the order its scan meets them. That is the order of the path
	// detest assumes. MySQL may search an index by a condition searchRange
	// does not read, such as NOT (a > 10), and returns them in the order of
	// that index then.
	returned bool
	// joined is set for a write that joins other tables. MySQL's optimizer
	// picks the table it reads first, and reads this one by lookups of the
	// join's key when that is another, in an order detest does not know.
	joined bool
	// visit is called with each row the scan takes, as it locks it, by an
	// UPDATE or a DELETE that writes its rows one by one. A scan that does
	// not ask the WHERE takes every row it reads, so the write asks it of
	// each. visit belongs to the path, not to the statement, as a search the
	// write sets off while it runs, such as a foreign key check of the same
	// table, reads rows that are not the write's to take.
	visit func(Row) error
}

// accessPath decides the path of a search of table by where, which calls
// the table alias, for a statement that orders its rows by order and stops
// where stop says. It reads x.lockingRead and x.searchOuter as they are, so
// the path of a locking read or of a joined table's search is decided while
// those are set.
func (x *sqlExec) accessPath(table, alias string, where sqlir.Expr, order []sqlir.OrderKey, stop *scanStop) *accessPath {
	p := &accessPath{table: table, alias: alias, where: where, stop: stop}
	p.search = x.searchRange(table, alias, where)
	p.scan = p.search
	if def := x.tx.db.defs[table]; len(p.search.cols) == 0 && def != nil && len(def.pk) > 0 {
		// The clustered index, which InnoDB scans in full from its start.
		p.scan = indexSearch{cols: def.pk, key: def.pk, ranges: []valRange{{}}}
	}
	if x.tx.iso == RepeatableRead || x.tx.iso == Serializable {
		p.gaps = true
	} else {
		// A search more than one index serves may run on a secondary one,
		// and is refused as at Repeatable Read.
		p.secondary = p.search.ambiguous || p.search.index != "" && p.search.index != "PRIMARY"
	}
	p.ref = x.lockingRead != nil && len(p.search.ranges) == 1 && p.search.ranges[0].point() && p.search.consts == p.search.eq
	p.dir, p.unsure = x.readDir(p, order)
	// readForward is what readDir says of an order it does not know too.
	keys, ok := x.keptKeys(p, order)
	p.unsorted = len(order) == 0 || ok && len(keys) == 0 && p.dir != readForward && !p.unsure
	return p
}

// scanned is the rows of a statement less those the scan by p did not take.
func (p *accessPath) scanned(rows []jrow) []jrow {
	if p == nil || p.took == nil {
		return rows
	}
	return slices.DeleteFunc(rows, func(r jrow) bool { return !p.took[r.by[p.alias].Key()] })
}

// readDir is the direction a scan reads the ranges of its search in.
type readDir int

const (
	// readForward is each range from its start, the lowest range first.
	readForward readDir = iota
	// readBackward is each range from its end, the highest range first.
	readBackward
	// readReversed is each range from its start, the highest range first.
	// MySQL reads ranges of one whole key each so when the ORDER BY asks for
	// no order among the entries of a key, and a single range so when it
	// drops the ORDER BY.
	readReversed
)

// readDir is the direction MySQL reads the ranges of p in for order, and
// unsure is set when detest cannot tell. Only the shapes knownDir lists are
// known. Any other is forward with no DESC key. With one its direction says
// nothing about where MySQL stands, so its gaps are taken once it has read
// everything, and it is forward but for the one key a LIMIT is taken to
// follow. A shape taken for a known one that is not would report deadlocks
// MySQL does not have, so one is added there only after MySQL was seen to
// read it so.
func (x *sqlExec) readDir(p *accessPath, order []sqlir.OrderKey) (dir readDir, unsure bool) {
	if !x.tx.db.kind.InnoDB() || len(order) == 0 {
		return readForward, false
	}
	if dir, ok := x.knownDir(p, order); ok {
		return dir, false
	}
	if !slices.ContainsFunc(order, descends) {
		return readForward, false
	}
	// An UPDATE and a DELETE sort by the columns after one of NULLs, though
	// constant takes <=> with NULL for a value.
	sorted := x.lockingRead == nil && slices.ContainsFunc(p.scan.cols[:p.scan.consts], func(c string) bool { return x.nulls(p, c) })
	if p.stop != nil && !sorted && (p.gaps || !x.otherOrder(p)) {
		if ranges, ok := x.limitOrder(p); ok && len(ranges) > 1 {
			return readReversed, true
		} else if ok {
			return readBackward, true
		}
	}
	return readForward, true
}

func descends(k sqlir.OrderKey) bool { return k.Desc }

// knownDir is the direction MySQL was seen to read the ranges of p in for an
// order that is descending or that it drops. ok is false for a shape it was
// not observed for.
//
// The statement is an UPDATE, a DELETE or a plain locking read, whose WHERE
// holds no subquery and no x'..' literal. The index holds whole columns of
// types detest orders as InnoDB does, but for one an equality fixes, and the
// primary key after them. The ORDER BY names columns of the table alone, and
// the WHERE fixes one of them, or one of the index's, only in a form MySQL
// takes for a constant. The shapes are then these.
//
//   - Every key is a constant. MySQL drops the ORDER BY and reads one range
//     from its start. A locking read with a LIMIT over a range of the column
//     after one the ORDER BY names DESC reads it from its end.
//   - Every key left is DESC and the index holds them in turn. MySQL reads
//     the ranges from their ends, the highest first, or each from its start
//     when it is one whole key and the order asks for nothing within it.
func (x *sqlExec) knownDir(p *accessPath, order []sqlir.OrderKey) (dir readDir, ok bool) {
	def, sr := x.tx.db.defs[p.table], p.scan
	if def == nil || len(sr.key) == 0 || len(sr.ranges) == 0 || len(sqlir.Selects(p.where)) > 0 || x.truncatedSearch(p) || !x.plainRead(p) {
		return 0, false
	}
	if binaryLiteral(p.where) {
		return 0, false // detest searches by the literal's text, so it reads another range
	}
	if len(def.pk) == 0 && !x.clustered(p.table, sr) {
		return 0, false // the entries end in a row id detest does not have
	}
	fixed := x.fixedColumns(p.table, p.alias, p.where)
	// A locking read looks the NULLs of a column up as it looks a value up,
	// though it does not drop the column from its ORDER BY. An UPDATE and a
	// DELETE read them as a range.
	constant := func(c string) bool { return x.dropped(p, c) || x.lockingRead != nil && x.nulls(p, c) }
	known := func(c string) bool { return !fixed[c] || constant(c) || x.nulls(p, c) }
	for i, c := range sr.key {
		if i < sr.eq && constant(c) {
			continue
		}
		if !known(c) || !mysqlOrderedType(def.types[c]) || def.ci[c] {
			return 0, false
		}
	}
	keys, ok := x.keptKeys(p, order)
	if !ok || slices.ContainsFunc(keys, func(c orderColumn) bool { return !known(c.name) }) {
		return 0, false
	}
	ranges := distinctRanges(sr.ranges)
	if len(keys) == 0 {
		if len(ranges) > 1 {
			return 0, false
		}
		if p.stop != nil && x.lockingRead != nil && !ranges[0].point() && slices.ContainsFunc(order, func(k sqlir.OrderKey) bool {
			c, isColumn := k.Expr.(*sqlir.ColumnRef)
			return isColumn && k.Desc && slices.Contains(sr.cols[:sr.eq], c.Column)
		}) {
			return readBackward, true
		}
		return readReversed, true
	}
	served, used := 0, 0 // the keys the index serves, and the columns of it they take
	for i, col := range sr.key {
		if served == len(keys) {
			break
		}
		if keys[served].name == col {
			served, used = served+1, i+1
		} else if !constant(col) {
			break
		}
	}
	if served < len(keys) || slices.ContainsFunc(keys, func(k orderColumn) bool { return !k.desc }) {
		return 0, false
	}
	if len(ranges) > 1 && !p.gaps && !p.secondary {
		return 0, false // lockBelow locks past the last range only
	}
	if ranges[0].point() && len(keyOfRange(ranges[0])) == len(sr.cols) && used <= len(sr.cols) {
		return readReversed, true
	}
	if uniquePoint(sr, ranges[0]) {
		// MySQL locks a unique key it reads from its end in another way than
		// the lookup of it detest models.
		return 0, false
	}
	return readBackward, true
}

// binaryLiteral reports a condition with an x'..' literal.
func binaryLiteral(where sqlir.Expr) bool {
	found := false
	walkNodes(where, func(n any) {
		k, ok := n.(*sqlir.Const)
		found = found || ok && k.Binary
	})
	return found
}

// searchReach is reachKey for a search that fixes every column of the primary
// key to one value, and reachScan for any other. A list of values is none, as
// MySQL may read another index for it, and neither is the search of a table
// joined to others, whose keys may come from them.
func (p *accessPath) searchReach() rowReach {
	sr := p.search
	if sr.index == "PRIMARY" && sr.unique && sr.consts == len(sr.cols) && len(sr.ranges) == 1 && !p.joined {
		return reachKey
	}
	return reachScan
}

// rowReach is p.reach, for a statement that may have no path.
func (p *accessPath) rowReach() rowReach {
	if p == nil {
		return reachRow
	}
	return p.reach
}

// readsEntries reports a shared locking read by p from the start of a
// secondary index that holds every column it reads, for which MySQL locks the
// entries and not the rows.
//
// A read is taken for one only in the shapes MySQL was compared in, as a lock
// detest leaves out by mistake lets a write through that waits in production.
// The rest lock the rows. Those are a join, a nested read, one with a subquery
// or an x'..' literal, one by an expression MySQL may search another index
// for, an index that holds a part of a column, an ENUM, a SET or a
// case-insensitive column, and a table with no primary key, whose rows no
// lookup reaches by it.
func (x *sqlExec) readsEntries(sel *sqlir.SelectStmt, p *accessPath) bool {
	def, sr := x.tx.db.defs[p.table], p.search
	missing := func(c string) bool { return !slices.Contains(sr.cols, c) && !slices.Contains(def.pk, c) }
	// covers takes a * for a read of a column the index does not hold, which
	// it is not when the index holds the whole row.
	return len(def.pk) > 0 && !p.unsure && p.dir != readBackward && lockModeOf(sel.Lock) == lockShare &&
		(x.covers(sel, p.table, p.alias, sr.cols) || !slices.ContainsFunc(def.columns, missing)) &&
		len(sel.Joins) == 0 && !x.lockingNested && len(sqlir.Selects(sel)) == 1 && !binaryLiteral(p.where) &&
		!x.truncatedSearch(p) && !slices.ContainsFunc(sr.key, def.otherOrder)
}

// plainRead reports a statement whose ORDER BY orders the rows of the search
// p itself. MySQL drops the ORDER BY of a nested query with no LIMIT, and a
// scan does not see the columns around a correlated one, so it cannot tell
// the rows that fill the LIMIT.
func (x *sqlExec) plainRead(p *accessPath) bool {
	sel := x.lockingRead
	if sel == nil {
		return true
	}
	return (!x.lockingNested || sel.Limit != nil && !slices.ContainsFunc(sqlir.ColumnRefs(p.where), func(c *sqlir.ColumnRef) bool { return !x.searchedColumn(c, p.table, p.alias) })) &&
		len(sel.Joins) == 0 && !sel.Distinct && len(sel.GroupBy) == 0 && sel.Having == nil && !isAggregate(sel) && len(windowsOf(sel)) == 0 && !ordersByAlias(sel)
}

// orderColumn is a column an ORDER BY names.
type orderColumn struct {
	name string
	desc bool
}

// keptKeys is the columns of order that MySQL orders the rows of a search by
// p by, without the ones it drops, which are a column the WHERE fixes to a
// value and one an earlier key names. ok is false for a key that is no column of the table
// and for one a SELECT looks the NULLs of up by, which MySQL does not drop.
func (x *sqlExec) keptKeys(p *accessPath, order []sqlir.OrderKey) (keys []orderColumn, ok bool) {
	seen := map[string]bool{}
	for _, k := range order {
		c, isColumn := k.Expr.(*sqlir.ColumnRef)
		if !isColumn || !x.searchedColumn(c, p.table, p.alias) {
			return nil, false
		}
		switch {
		case seen[c.Column] || x.dropped(p, c.Column):
		case x.lockingRead != nil && x.nulls(p, c.Column):
			return nil, false
		default:
			keys = append(keys, orderColumn{c.Column, k.Desc})
		}
		seen[c.Column] = true
	}
	return keys, true
}

// dropped reports a column MySQL takes for a constant and leaves out of an
// ORDER BY, as one condition alone compares it with a value. The value is a
// literal or bound to a parameter, since MySQL was seen to sort by a DECIMAL
// column that 4 + 1 fixes. BETWEEN takes one literal twice, as two parameters
// leave MySQL a range even when they hold the same value.
func (x *sqlExec) dropped(p *accessPath, col string) bool {
	def := x.tx.db.defs[p.table]
	if def == nil {
		return false
	}
	t := def.types[col]
	value := func(e sqlir.Expr, bound bool) bool {
		switch e.(type) {
		case *sqlir.Const:
		case *sqlir.Param:
			if !bound {
				return false
			}
		default:
			return false
		}
		v, err := x.eval(e, &env{})
		if err != nil {
			return false
		}
		switch derefValue(v).(type) {
		case int64, float64:
			return mysqlNumericType(t) || t == "year"
		case string:
			return mysqlOrderedType(t) || t == "enum" || t == "set"
		case []byte:
			return mysqlTextType(t)
		case time.Time:
			return mysqlTemporalType(t) && mysqlOrderedType(t)
		}
		return false
	}
	return slices.ContainsFunc(conditions(p.where), func(c sqlir.Expr) bool {
		switch e := c.(type) {
		case *sqlir.BinaryExpr:
			switch {
			case e.Between:
				lo, okLo := e.L.(*sqlir.BinaryExpr)
				hi, okHi := e.R.(*sqlir.BinaryExpr)
				if !okLo || !okHi || !value(lo.R, false) || !reflect.DeepEqual(lo.R, hi.R) {
					return false
				}
			case e.Op != "=" && e.Op != "<=>" || !value(e.L, true) && !value(e.R, true):
				return false
			}
		case *sqlir.InExpr:
			if len(e.List) != 1 || !value(e.List[0], true) {
				return false
			}
		default:
			return false
		}
		rs, ok := x.columnRanges(col, p.alias, p.table, splitAnd(c))
		return ok && len(rs) == 1 && rs[0].point()
	})
}

// nulls reports a column a condition fixes to NULL in a form MySQL does not
// drop it from an ORDER BY by. Those are IS NULL and, for a column of
// numbers, <=> with NULL written out.
func (x *sqlExec) nulls(p *accessPath, col string) bool {
	def := x.tx.db.defs[p.table]
	if def == nil || !mysqlOrderedType(def.types[col]) {
		return false
	}
	return slices.ContainsFunc(conditions(p.where), func(c sqlir.Expr) bool {
		switch e := c.(type) {
		case *sqlir.IsNull:
		case *sqlir.BinaryExpr:
			null := func(e sqlir.Expr) bool { k, ok := e.(*sqlir.Const); return ok && k.Value == nil }
			if e.Op != "<=>" || !mysqlNumericType(def.types[col]) || !null(e.L) && !null(e.R) {
				return false
			}
		default:
			return false
		}
		rs, ok := x.columnRanges(col, p.alias, p.table, []sqlir.Expr{c})
		return ok && len(rs) == 1 && rs[0].null
	})
}

// mysqlOrderedType reports a column type whose values detest compares as an
// index of InnoDB orders them. A text column of a case-insensitive collation
// is none of them, which tableDef.ci tells.
func mysqlOrderedType(t string) bool {
	switch t {
	case "char", "varchar", "binary", "varbinary", "date", "datetime", "timestamp", "year":
		return true
	}
	return mysqlNumericType(t)
}
