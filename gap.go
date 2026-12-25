package detest

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/k1LoW/detest/internal/sqlir"
)

// InnoDB's next-key locks, as detest models them. At Repeatable Read a
// locking read, an UPDATE or a DELETE locks the index records it scans and
// the gaps around them, so no other transaction can insert a row the
// statement would have seen. detest finds the index a statement searches by
// from its WHERE: the primary key, a unique index or another index, whose
// leading column has a condition it can evaluate before the scan. Equalities
// on the leading columns and a range on the next one bound the search in the
// index's key order, as InnoDB's range scan over a composite index does. It
// locks every row whose key falls in the searched range, matching the rest
// of the WHERE or not, and the gap from the nearest key below the range to
// the nearest above, with that next record. Without such an index it locks
// every row and the whole table, as InnoDB's full scan does. An equality
// search on every column of a unique index that finds its row locks only
// the row. Gap locks never conflict with each other, only with inserts into
// them.

// ixKey is the values of a row in an index's columns, or a prefix of them as
// a range's bound, compared in key order: NULL first, and a key equal to a
// bound in the bound's columns compares equal to it.
type ixKey []any

// keyOf is row's key in the index on cols.
func keyOf(row Row, cols []string) ixKey {
	k := make(ixKey, len(cols))
	for i, c := range cols {
		k[i] = derefValue(row[c])
	}
	return k
}

// keyCompare compares two keys over the columns both have.
func keyCompare(a, b ixKey) int {
	for i := range min(len(a), len(b)) {
		switch x, y := a[i], b[i]; {
		case x == nil && y == nil:
			continue
		case x == nil:
			return -1
		case y == nil:
			return 1
		}
		c, ok := compareValues(mysqlOperands(a[i], b[i]))
		if !ok {
			return 0
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

// sameKey reports whether a and b hold the same values in cols.
func sameKey(a, b Row, cols []string) bool {
	return !slices.ContainsFunc(cols, func(c string) bool { return !sameValue(a[c], b[c]) })
}

// hasNull reports a key with NULL in one of its columns.
func (k ixKey) hasNull() bool { return slices.Contains(k, nil) }

// valRange is an interval of values, of a column as columnRanges finds them
// or of keys (ixKey) as a search over an index bounds them; an absent bound
// is unbounded.
type valRange struct {
	lo, hi         any
	hasLo, hasHi   bool
	loOpen, hiOpen bool
	// null is the range of NULL alone, which IS NULL searches; NULL sorts
	// before every value in an InnoDB index.
	null bool
}

func (r valRange) contains(v any) bool {
	if r.hasLo {
		c, ok := boundCompare(v, r.lo)
		if !ok || c < 0 || c == 0 && r.loOpen {
			return false
		}
	}
	if r.hasHi {
		c, ok := boundCompare(v, r.hi)
		if !ok || c > 0 || c == 0 && r.hiOpen {
			return false
		}
	}
	return true
}

// boundCompare compares a value with a bound, keys in key order.
func boundCompare(v, bound any) (int, bool) {
	if k, isKey := v.(ixKey); isKey {
		if b, ok := bound.(ixKey); ok {
			return keyCompare(k, b), true
		}
	}
	return compareValues(mysqlOperands(v, bound))
}

// gapLock is a lock on the gaps of an index: the open intervals of keys in
// the index on cols that no other transaction may insert, or all of the
// table when cols is empty.
type gapLock struct {
	tx     *Tx
	table  string
	cols   []string
	ranges []valRange
	// key, when set, orders the index the gap is of in place of cols, as
	// for an index over an expression.
	key func(Row) ixKey
}

func (g *gapLock) covers(row Row) bool {
	if len(g.cols) == 0 && g.key == nil {
		return true
	}
	k := keyOf(row, g.cols)
	if g.key != nil {
		k = g.key(row)
	}
	// NULL sorts first in an InnoDB index, so a key with one falls in a gap
	// that reaches down to the start of the index.
	return slices.ContainsFunc(g.ranges, func(r valRange) bool { return r.contains(k) })
}

// gapWaitKey is the lock key a transaction waiting to insert into a gap waits
// on; releasing gaps wakes its waiters.
const gapWaitKey = "\x00gap"

// gapHolders returns the transactions other than tx whose gap locks cover
// row in table. With old, the row is an update of old, which enters a gap of
// an index only when it changes the value that index holds.
func (tx *Tx) gapHolders(table string, row, old Row) []*Tx {
	var out []*Tx
	for _, g := range tx.db.gaps {
		// An update enters a gap only by changing the value the gap's index
		// holds; for a whole-table gap that is the primary key, which a
		// changed key inserts anew.
		if old != nil && (g.key != nil && keyCompare(g.key(old), g.key(row)) == 0 ||
			g.key == nil && (len(g.cols) == 0 && old.Key() == row.Key() || len(g.cols) > 0 && sameKey(old, row, g.cols))) {
			continue
		}
		if g.tx != tx && g.table == table && g.covers(row) && !slices.Contains(out, g.tx) {
			out = append(out, g.tx)
		}
	}
	return out
}

// insertIntention waits while another transaction holds a gap the new row
// falls into, as InnoDB's insert intention lock does.
func (tx *Tx) insertIntention(table string, row Row) error {
	return tx.moveIntention(table, row, nil)
}

// moveIntention is insertIntention for an update of old to row: changing the
// value an index holds puts a new entry into it, which waits for a gap lock
// the new value falls into, as an insert does.
func (tx *Tx) moveIntention(table string, row, old Row) error {
	if !tx.db.kind.InnoDB() {
		return nil
	}
	lk := lockKey{table, gapWaitKey}
	var cancelWait func()
	for {
		holders := tx.gapHolders(table, row, old)
		if len(holders) == 0 {
			return nil
		}
		if tx.p == nil {
			return fmt.Errorf("detest: an insert outside any process waits for a gap lock held by %s", procName(holders[0].p))
		}
		if err := tx.refuseShared(); err != nil {
			return err
		}
		what := "a gap lock on " + table
		if err := tx.selfWait(holders, what, "a gap lock"); err != nil {
			return err
		}
		if cancelWait == nil {
			cancelWait = tx.noteWait(structKey(table, "", lockUpdate, "insert intention"))
		}
		if tx.lockTimeout && tx.proc().Choose("lock timeout on "+table, 2) == 1 {
			cancelWait()
			tx.p.r.note(tx.proc(), "lock timeout waiting for a gap in %s", table)
			return tx.db.kind.Error(sqlir.LockWaitTimeout, "lock wait timeout exceeded", relname(table), "", "")
		}
		if err := tx.breakCycle(holders, what); err != nil {
			return err
		}
		tx.proc().blockOnRow(rowWait{key: lk, mode: lockUpdate, tx: tx, insert: row, old: old}, holders[0])
		if err := tx.victim(); err != nil {
			return err
		}
		// Another goroutine using the transaction may have had it
		// aborted while this one waited.
		if err := tx.check(); err != nil {
			return err
		}
	}
}

// releaseGaps drops tx's gap locks and wakes the inserts waiting on them.
func (tx *Tx) releaseGaps() {
	db := tx.db
	tables := map[string]bool{}
	db.gaps = slices.DeleteFunc(db.gaps, func(g *gapLock) bool {
		if g.tx == tx {
			db.effects++
			tables[g.table] = true
			return true
		}
		return false
	})
	if len(tables) == 0 || tx.p == nil {
		return
	}
	if tx.shared != "" {
		// As in wake, the scheduler wakes them for a shared statement.
		tx.p.r.postCancel(txCancel{tx: tx, gaps: tables})
		return
	}
	tx.wakeGaps(tables)
}

// wakeGaps makes the inserts waiting on a gap of tables ready; each
// re-checks when resumed.
func (tx *Tx) wakeGaps(tables map[string]bool) {
	for _, p := range tx.p.r.procs {
		if p.state == stateBlockedLock && p.waitRow != nil && p.waitRow.key.key == gapWaitKey && tables[p.waitRow.key.table] {
			p.state, p.waitRow = stateReady, nil
		}
	}
}

// nextKeyLocks takes the record and gap locks a locking read, an UPDATE or a
// DELETE of table with where takes in InnoDB at Repeatable Read or
// Serializable. alias is what where calls the table. policy is a locking
// read's NOWAIT or SKIP LOCKED, which apply to the record locks only: a gap
// lock never waits, so it is taken all the same.
func (x *sqlExec) nextKeyLocks(table, alias string, where sqlir.Expr, mode lockMode, policy *sqlir.LockClause, stop *scanStop) error {
	tx := x.tx
	if !tx.db.kind.InnoDB() || tx.db.ignored[table] {
		return nil
	}
	gaps, secondary := x.searchLocks(table, alias, where)
	// Checked before anything is locked, as a refused statement must leave
	// the transaction as it was.
	if err := x.checkLocking(table, alias, where); err != nil {
		return err
	}
	if stop != nil && stop.n > 0 && x.unscannedOrder(table, alias, where, stop) {
		return x.unsupported("a locking read over several ranges with LIMIT and an ORDER BY the index scan may follow")
	}
	if gaps && x.unreadOnIndex(table, alias, where) {
		return x.unsupported("a locking search by a row constructor or an expression an index holds")
	}
	if stop != nil && stop.n > 0 && x.unreadOnIndex(table, alias, where) {
		return x.unsupported("a locking read with LIMIT by a row constructor or an expression an index holds")
	}
	if stop != nil && stop.n > 0 && unlistedIn(table, alias, where) {
		return x.unsupported("a locking read with LIMIT over an IN list of values not known before the scan")
	}
	if stop != nil && stop.n > 0 && x.truncatedSearch(table, alias, where) {
		return x.unsupported("a locking read with LIMIT through an index with a prefix or an expression part")
	}
	if stop != nil && stop.n > 0 && x.unclusteredSearch(table, alias, where) {
		return x.unsupported("a locking read with LIMIT of a table with no primary key, other than by the key InnoDB clusters its rows by")
	}
	if stop != nil && stop.n > 0 && x.memberSearch(table, alias, where, stop) {
		return x.unsupported("a locking read with LIMIT through an index with an ENUM or SET part not fixed to one value")
	}
	tx.noteTableLock(table, mode)
	if !gaps {
		if secondary {
			return x.recordLocks(table, alias, where, mode, policy)
		}
		return nil
	}
	// A lookup of one unique key reads one record whatever its LIMIT, and
	// InnoDB locks it as it locks the lookup without one, by the record
	// alone. An IN list over the key reads one such record per value, and
	// stops at its LIMIT as any scan does.
	if sr := x.searchRange(table, alias, where); stop != nil && (stop.n == 0 || !sr.unique || len(sr.ranges) > 1) {
		done, err := x.lockScanTo(table, alias, where, mode, policy, stop)
		if err != nil || done {
			return err
		}
	}
	return x.lockRange(table, alias, where, mode, policy)
}

// searchLocks reports whether a locking search of table takes gap locks,
// at Repeatable Read and Serializable, and otherwise whether it takes the
// record locks of a secondary index it searches through.
func (x *sqlExec) searchLocks(table, alias string, where sqlir.Expr) (gaps, secondary bool) {
	if x.tx.iso == RepeatableRead || x.tx.iso == Serializable {
		return true, false
	}
	sr := x.searchRange(table, alias, where)
	// A search more than one index serves may run on a secondary one, and
	// is refused by checkSearch as at Repeatable Read.
	return false, sr.ambiguous || sr.index != "" && sr.index != "PRIMARY"
}

// checkLocking refuses a locking search of table whose locks detest does
// not model, as checkSearch does, where the search takes index locks.
func (x *sqlExec) checkLocking(table, alias string, where sqlir.Expr) error {
	if gaps, secondary := x.searchLocks(table, alias, where); gaps || secondary {
		return x.checkSearch(table, alias, where)
	}
	return nil
}

// recordLocks takes the locks a locking search through a secondary index
// takes at Read Committed, which has no gap locks: the index's record and
// the row of each entry in the searched range, both waited for, then
// released again for a row WHERE does not take, as InnoDB releases them,
// leaving their structs.
func (x *sqlExec) recordLocks(table, alias string, where sqlir.Expr, mode lockMode, policy *sqlir.LockClause) error {
	tx := x.tx
	sr := x.searchRange(table, alias, where)
	inRange := func(r Row) bool {
		return slices.ContainsFunc(sr.ranges, func(rg valRange) bool { return rg.contains(keyOf(r, sr.key)) })
	}
	// The scan goes along the index, and starts over after each entry, as a
	// wait may let another transaction move an entry into the range or out
	// of it; an entry seen once is not locked again.
	seen := map[string]bool{}
scan:
	for {
		var in []Row
		for _, r := range tx.lockingRows(table) {
			if inRange(r) && x.inIndex(table, sr, r) && !seen[r.Key()+"\x00"+encodeKey(keyOf(r, sr.key))] {
				in = append(in, r)
			}
		}
		if len(in) == 0 {
			return nil
		}
		r := slices.MinFunc(in, func(a, b Row) int { return keyCompare(keyOf(a, sr.key), keyOf(b, sr.key)) })
		seen[r.Key()+"\x00"+encodeKey(keyOf(r, sr.key))] = true
		lk := lockKey{table, r.Key()}
		keys := []lockKey{x.indexEntry(table, sr, r), lk}
		structs := []lockStruct{structKey(table, sr.index, mode, "record"), structKey(table, "PRIMARY", mode, "record")}
		if policy != nil && (policy.SkipLocked || policy.NoWait) && slices.ContainsFunc(keys, func(k lockKey) bool { return tx.heldByOther(k, mode) }) {
			if policy.SkipLocked {
				x.skip(lk)
				continue scan
			}
			if policy.NoWait {
				return tx.db.kind.Error(sqlir.LockNotAvailable, fmt.Sprintf("could not obtain lock on row in relation %q", relname(table)), relname(table), "", "")
			}
		}
		var taken []lockKey
		for i, k := range keys {
			if _, held := tx.db.locks[k][tx]; !held {
				taken = append(taken, k)
			}
			if err := tx.lockModeAs(k, mode, structs[i]); err != nil {
				return err
			}
		}
		cur, ok := tx.view(table, r.Key())
		match := ok && inRange(cur)
		if match && where != nil {
			var err error
			if match, err = x.evalBool(where, newJrow(alias, cur).env(nil)); err != nil {
				return err
			}
		}
		if !match && len(taken) > 0 {
			tx.locks = slices.DeleteFunc(tx.locks, func(k lockKey) bool { return slices.Contains(taken, k) })
			tx.releaseLocks(taken)
		}
		if match && x.scanned != nil {
			if err := x.scanned(table, cur); err != nil {
				return err
			}
		}
	}
}

// indexEntry is the lock key of r's record in the secondary index sr
// searches: the unique index's value, which its checks lock too, or the
// index's key, with the primary key's columns after it.
func (x *sqlExec) indexEntry(table string, sr indexSearch, r Row) lockKey {
	if sr.def != nil {
		if vals, ok, err := x.uniqueValues(table, sr.def, r); err == nil && ok {
			return uniqueLock(table, sr.def, vals)
		}
	}
	return plainEntry(table, sr.index, sr.key, r)
}

// plainEntry is the lock key of r's record in the plain index named index,
// ordered by key, which a writer of the record holds implicitly.
func plainEntry(table, index string, key []string, r Row) lockKey {
	return entryLock(table, index, keyOf(r, key))
}

// entryLock is the lock key of the record with key k in the index named
// index, for an entry no unique value names.
func entryLock(table, index string, k ixKey) lockKey {
	return lockKey{table: "\x00index\x00" + table + "\x00" + index, key: encodeKey(k)}
}

// checkSearch refuses a locking search whose locks depend on a choice of
// MySQL's optimizer, or on an index detest does not model.
func (x *sqlExec) checkSearch(table, alias string, where sqlir.Expr) error {
	if err := x.prefixSearch(table, alias, where); err != nil {
		return err
	}
	if x.orOnIndex(table, alias, where) {
		// MySQL may search such an OR as ranges of an index or a merge of
		// several, by its optimizer's choice, which detest does not model;
		// taken for a full scan, it would lock the whole table.
		return x.unsupported("a locking search with OR on an indexed column (write it as IN)")
	}
	if sr := x.searchRange(table, alias, where); !sr.unique && x.unequalOnIndex(table, alias, where) {
		return x.unsupported("a locking search with <>, != or NOT IN on an indexed column")
	}
	switch sr := x.searchRange(table, alias, where); {
	case sr.ambiguous:
		// Which index MySQL searches, and so which range it locks, depends
		// on its optimizer's statistics, which detest does not model.
		return x.unsupported("a locking search that more than one index serves")
	case sr.descending:
		return x.unsupported("a locking search by a descending index")
	}
	return nil
}

// scanCompare orders two rows as a scan of the index on cols meets them:
// equal keys of a secondary index by the primary key, pk, which InnoDB
// appends to them.
func scanCompare(cols, pk []string, a, b Row) int {
	c := keyCompare(keyOf(a, cols), keyOf(b, cols))
	if c == 0 {
		c = keyCompare(keyOf(a, pk), keyOf(b, pk))
	}
	if c == 0 {
		c = strings.Compare(a.Key(), b.Key())
	}
	return c
}

// inScanOrder puts the rows of a statement whose LIMIT stops the scan, with
// no ORDER BY or one lockRangesTo reads an IN list in, in the order of the
// index the scan follows, which lockScanTo
// locks along, so the rows it takes are the ones MySQL's scan reaches first
// and, where gaps are locked, the ones whose records and gaps it locked.
func (x *sqlExec) inScanOrder(table, alias string, where sqlir.Expr, stop *scanStop, rows []jrow) error {
	if stop == nil || !x.tx.db.kind.InnoDB() {
		return nil // the scan follows the index at any isolation level, gap locks or not
	}
	sr := x.scanSearch(table, alias, where)
	if len(stop.order) > 0 {
		// Rows the ORDER BY ties come in the order the scan meets them,
		// which lockRangesTo reads each range of an IN list forward in;
		// the ORDER BY then sorts them, keeping that order among ties.
		if _, ok := x.scanRanges(table, alias, sr, stop); !ok || len(sr.ranges) < 2 || sr.ambiguous {
			return nil
		}
	} else if sr.ambiguous {
		// Which rows LIMIT takes follows the index MySQL's optimizer picks.
		return x.unsupported("LIMIT over a search that more than one index serves")
	} else if _, ok := x.scanRanges(table, alias, sr, stop); len(sr.ranges) > 1 && !ok {
		return nil
	}
	// The ranges of an IN list are read in the order of their keys, so the
	// rows of all of them are in the index's order too.
	if len(sr.cols) == 0 {
		return nil
	}
	pk := x.tx.db.defs[table].pk
	slices.SortStableFunc(rows, func(a, b jrow) int { return scanCompare(sr.cols, pk, a.by[alias], b.by[alias]) })
	return nil
}

// scanSearch is the index a scan that LIMIT may stop follows: the one the
// WHERE searches by, or else the primary key, the clustered index InnoDB
// scans in full, from its start.
func (x *sqlExec) scanSearch(table, alias string, where sqlir.Expr) indexSearch {
	sr := x.searchRange(table, alias, where)
	if def := x.tx.db.defs[table]; len(sr.cols) == 0 && def != nil && len(def.pk) > 0 {
		return indexSearch{cols: def.pk, key: def.pk, ranges: []valRange{{}}}
	}
	return sr
}

// scanStop is where a statement with LIMIT stops scanning: after n rows
// that match its WHERE, in the order of order, which the index scan follows
// when it is empty or names the index's first column the search does not fix
// by equality.
type scanStop struct {
	order []sqlir.OrderKey
	n     int
}

// lockScanTo takes the locks of a search that stops after stop.n matching
// rows, as InnoDB's scan of the index stops: the records it scanned, and the
// gap up to the last of them. done is false when the scan is not one that
// stops, by its index or its order, or runs out of the range first, and the
// whole range is to be locked instead.
func (x *sqlExec) lockScanTo(table, alias string, where sqlir.Expr, mode lockMode, policy *sqlir.LockClause, stop *scanStop) (done bool, err error) {
	if stop.n == 0 {
		return true, nil // LIMIT 0 reads nothing
	}
	sr := x.scanSearch(table, alias, where)
	if len(sr.key) == 0 || len(sr.ranges) == 0 || len(stop.order) > 1 {
		return false, nil
	}
	if len(sr.ranges) > 1 {
		return x.lockRangesTo(table, alias, where, sr, mode, policy, stop)
	}
	desc := false
	if len(stop.order) == 1 {
		c, ok := stop.order[0].Expr.(*sqlir.ColumnRef)
		if !ok || sr.eq >= len(sr.cols) || c.Column != sr.cols[sr.eq] || c.Table != "" && !qualifies(c.Table, table, alias) {
			return false, nil
		}
		desc = stop.order[0].Desc
	}
	_, done, err = x.lockScanRange(table, alias, where, sr, sr.ranges[0], desc, stop.n, mode, policy)
	return done, err
}

// unscannedOrder reports a search of several ranges with an ORDER BY that
// lockRangesTo does not read them in and that MySQL may not sort, reading
// an index in that order and stopping at the LIMIT instead. Locking every
// range, as MySQL does for an ORDER BY it sorts by, would then lock rows
// MySQL leaves alone and may return another row. MySQL sorts by plain
// columns of the table that no index orders its entries by. A key it may
// drop as constant, such as a literal, an outer query's column or a column
// a condition may fix, leaves the order to whichever index its optimizer
// reads, as does an expression other than those sortedExpr reports, which
// a functional index may serve, or a key repeated, so those are taken as
// served rather than modeled. So is any order of a table with no primary
// key, whose rows InnoDB clusters by a key detest does not end its indexes
// with.
func (x *sqlExec) unscannedOrder(table, alias string, where sqlir.Expr, stop *scanStop) bool {
	if len(stop.order) == 0 {
		return false
	}
	sr := x.scanSearch(table, alias, where)
	if len(sr.key) == 0 || len(sr.ranges) < 2 {
		return false
	}
	// A unique point lookup of one value repeated reads its one record, as
	// the lookup of the value alone does.
	if sr.uniqueIndex && sr.eq == len(sr.cols) && len(distinctRanges(sr.ranges)) < 2 {
		return false
	}
	if _, ok := x.scanRanges(table, alias, sr, stop); ok && len(stop.order) == 1 {
		return false
	}
	def := x.tx.db.defs[table]
	if def == nil || len(def.pk) == 0 {
		return true
	}
	fixed := x.fixedColumns(table, alias, where)
	seen := map[string]bool{}
	computed := false
	for _, k := range stop.order {
		if x.sortedExpr(k.Expr, def, table, alias, fixed) {
			computed = true
			continue
		}
		c, ok := k.Expr.(*sqlir.ColumnRef)
		if !ok || c.Table != "" && !qualifies(c.Table, table, alias) || fixed[c.Column] || seen[c.Column] {
			return true
		}
		seen[c.Column] = true
	}
	return !computed && def.ordersBy(fixed, stop.order)
}

// sortedExpr reports an ORDER BY key that MySQL can only sort by, arithmetic
// over columns of the table that where does not fix, on a table with no
// functional index. Other expressions are left out, as MySQL may fold one to
// a constant, such as IS NULL of a NOT NULL column, and drop the key.
func (x *sqlExec) sortedExpr(e sqlir.Expr, def *tableDef, table, alias string, fixed map[string]bool) bool {
	if slices.ContainsFunc(def.indexes, func(ix sqlir.IndexDef) bool { return len(ix.Exprs) > 0 }) {
		return false
	}
	for _, u := range def.uniques {
		if slices.ContainsFunc(u.Elems, func(e sqlir.Expr) bool { _, ok := e.(*sqlir.ColumnRef); return !ok }) {
			return false
		}
	}
	reads := false
	var arith func(e sqlir.Expr) bool
	arith = func(e sqlir.Expr) bool {
		switch e := e.(type) {
		case *sqlir.Const, *sqlir.Param:
			return true
		case *sqlir.ColumnRef:
			reads = true
			return x.searchedColumn(e, table, alias) && !fixed[e.Column]
		case *sqlir.UnaryExpr:
			return e.Op == "-" && arith(e.X)
		case *sqlir.BinaryExpr:
			return slices.Contains([]string{"+", "-", "*"}, e.Op) && arith(e.L) && arith(e.R)
		}
		return false
	}
	if _, ok := e.(*sqlir.ColumnRef); ok {
		return false
	}
	return arith(e) && reads
}

// fixedColumns is the columns of table that where may fix to one value for
// the scan, which MySQL drops from an ORDER BY. MySQL finds them by rules
// detest does not follow, such as an equality carried through another
// column, a NOT it rewrites or BETWEEN of one value, so a column counts
// unless each conjunct naming it is one MySQL was seen to sort past: a
// comparison, an inequality or an IN list of several values, with something
// that reads no column of the table, and IS NOT NULL. Those still count when
// together they allow one value, as BETWEEN arrives here as the two
// comparisons, although MySQL sorts past them written out.
func (x *sqlExec) fixedColumns(table, alias string, where sqlir.Expr) map[string]bool {
	own := func(c *sqlir.ColumnRef) bool { return c.Table == "" || qualifies(c.Table, table, alias) }
	readsOwn := func(e sqlir.Expr) bool { return slices.ContainsFunc(sqlir.BlockColumnRefs(e), own) }
	column := func(e sqlir.Expr) *sqlir.ColumnRef {
		if c, ok := e.(*sqlir.ColumnRef); ok && own(c) {
			return c
		}
		return nil
	}
	sorted := func(e sqlir.Expr) *sqlir.ColumnRef {
		switch e := e.(type) {
		case *sqlir.BinaryExpr:
			if !slices.Contains([]string{"<", "<=", ">", ">=", "<>", "!="}, e.Op) {
				return nil
			}
			if c := column(e.L); c != nil && !readsOwn(e.R) {
				return c
			}
			if c := column(e.R); c != nil && !readsOwn(e.L) {
				return c
			}
		case *sqlir.InExpr:
			if c := column(e.X); c != nil && e.Sub == nil && (e.Not || len(e.List) > 1) && !slices.ContainsFunc(e.List, readsOwn) {
				return c
			}
		case *sqlir.IsNull:
			if c := column(e.X); c != nil && e.Not {
				return c
			}
		}
		return nil
	}
	fixed := map[string]bool{}
	conjuncts := splitAnd(where)
	ranged := map[string]bool{}
	for _, e := range conjuncts {
		if c := sorted(e); c != nil {
			ranged[c.Column] = true
			continue
		}
		for _, c := range sqlir.BlockColumnRefs(e) {
			if own(c) {
				fixed[c.Column] = true
			}
		}
	}
	unsigned := func(col string) bool {
		def := x.tx.db.defs[table]
		return def != nil && strings.HasPrefix(def.types[col], "uint")
	}
	for col := range ranged {
		rs, ok := x.columnRanges(col, alias, table, conjuncts)
		if !ok {
			continue
		}
		if len(distinctRanges(rs)) == 1 && rs[0].point() {
			fixed[col] = true
		}
		// MySQL folds an upper bound of 0 on an unsigned column into an
		// equality, although it sorts past n < 1.
		if unsigned(col) && slices.ContainsFunc(rs, func(r valRange) bool {
			if !r.hasHi {
				return false
			}
			c, ok := boundCompare(r.hi, int64(0))
			return ok && c <= 0
		}) {
			fixed[col] = true
		}
	}
	return fixed
}

// unlistedIn reports an IN on a column of table whose values are not known
// before the scan, a subquery or an expression of columns, which
// searchRange does not read as ranges, so that a scan detest takes for the
// whole primary key is ranges of an index on MySQL.
func unlistedIn(table, alias string, where sqlir.Expr) bool {
	return slices.ContainsFunc(splitAnd(where), func(e sqlir.Expr) bool {
		in, ok := e.(*sqlir.InExpr)
		if !ok || in.Not {
			return false
		}
		if c, ok := in.X.(*sqlir.ColumnRef); !ok || c.Table != "" && !qualifies(c.Table, table, alias) {
			return false
		}
		return in.Sub != nil || slices.ContainsFunc(in.List, func(v sqlir.Expr) bool {
			return len(sqlir.ColumnRefs(v)) > 0 || len(sqlir.Selects(v)) > 0
		})
	})
}

// unreadOnIndex reports a search that searchRange does not read as ranges
// but MySQL does: a row constructor holding the leading column of an index,
// which MySQL reads as keys of the index, or an expression an index holds,
// which it searches the index by. detest takes either for a scan of the
// whole primary key and locks every row and gap. A unique point lookup
// beside it reads its one record either way.
func (x *sqlExec) unreadOnIndex(table, alias string, where sqlir.Expr) bool {
	def := x.tx.db.defs[table]
	if def == nil || where == nil {
		return false
	}
	if sr := x.searchRange(table, alias, where); sr.unique && len(distinctRanges(sr.ranges)) < 2 {
		return false
	}
	if x.expressionSearch(table, alias, where) {
		return true
	}
	leading := def.leadingColumns()
	row := func(e sqlir.Expr) bool {
		r, ok := e.(*sqlir.RowExpr)
		return ok && slices.ContainsFunc(r.Items, func(i sqlir.Expr) bool {
			c, ok := i.(*sqlir.ColumnRef)
			return ok && leading[c.Column] && (c.Table == "" || qualifies(c.Table, table, alias))
		})
	}
	return slices.ContainsFunc(splitAnd(where), func(e sqlir.Expr) bool {
		switch e := e.(type) {
		case *sqlir.BinaryExpr:
			return slices.Contains([]string{"=", "<=>", "<", "<=", ">", ">=", "<>", "!="}, e.Op) && (row(e.L) || row(e.R))
		case *sqlir.InExpr:
			return !e.Not && row(e.X)
		}
		return false
	})
}

// expressionSearch reports a WHERE holding an expression that an index of
// table holds as a part, such as b + 0 for KEY ((b + 0)). searchRange takes
// no such part, which MySQL searches by a condition on the expression. A
// prefix of a unique key is kept as LEFT(col, n), as a functional part on
// LEFT is, so a condition on that LEFT is taken as one too.
func (x *sqlExec) expressionSearch(table, alias string, where sqlir.Expr) bool {
	def := x.tx.db.defs[table]
	if def == nil || where == nil {
		return false
	}
	var parts []sqlir.Expr
	for _, ix := range def.indexes {
		parts = append(parts, ix.Exprs...)
	}
	for _, u := range def.uniques {
		for _, e := range u.Elems {
			if _, ok := e.(*sqlir.ColumnRef); !ok {
				parts = append(parts, e)
			}
		}
	}
	if len(parts) == 0 {
		return false
	}
	return slices.ContainsFunc(sqlir.Exprs(where), func(e sqlir.Expr) bool {
		if _, ok := e.(*sqlir.ColumnRef); ok {
			return false
		}
		own := sqlir.CloneExpr(e)
		for _, c := range sqlir.ColumnRefs(own) {
			if c.Table != "" && qualifies(c.Table, table, alias) {
				c.Table = ""
			}
		}
		return slices.ContainsFunc(parts, func(p sqlir.Expr) bool { return reflect.DeepEqual(own, p) })
	})
}

// truncatedSearch reports a search of an index with a part after its whole
// columns, a prefix or an expression, whose entries follow that part before
// the primary key, an order detest's walk of the index does not take.
func (x *sqlExec) truncatedSearch(table, alias string, where sqlir.Expr) bool {
	def := x.tx.db.defs[table]
	if def == nil {
		return false
	}
	sr := x.scanSearch(table, alias, where)
	if sr.def != nil {
		return slices.ContainsFunc(sr.def.Elems, func(e sqlir.Expr) bool { _, ok := e.(*sqlir.ColumnRef); return !ok })
	}
	if slices.ContainsFunc(def.indexes, func(ix sqlir.IndexDef) bool { return ix.Truncated && plainIndex(ix) == sr.index }) {
		return true
	}
	return x.expressionSearch(table, alias, where)
}

// unclusteredSearch reports a search of a table with no primary key that is
// neither a unique point lookup nor a search of the key InnoDB clusters the
// rows by. InnoDB ends each entry of a secondary index with that key, or a
// hidden row id, and scans the whole table in its order, neither of which
// orders the rows as detest's walk does.
func (x *sqlExec) unclusteredSearch(table, alias string, where sqlir.Expr) bool {
	def := x.tx.db.defs[table]
	if def == nil || len(def.pk) > 0 {
		return false
	}
	sr := x.scanSearch(table, alias, where)
	if sr.unique && len(distinctRanges(sr.ranges)) < 2 {
		return false
	}
	return sr.def == nil || !x.clustered(table, sr)
}

// memberSearch reports a search through an index with an ENUM or a SET
// part that the search does not fix to one value, with no ORDER BY or one
// naming such a column. InnoDB orders those entries by the members'
// positions, which detest's walk of the index, by value, does not follow,
// and locking the whole range instead would lock rows the scan stops
// before. An ORDER BY of other columns is sorted, and locks it all.
func (x *sqlExec) memberSearch(table, alias string, where sqlir.Expr, stop *scanStop) bool {
	def := x.tx.db.defs[table]
	if def == nil {
		return false
	}
	member := func(c string) bool { t := def.types[c]; return t == "enum" || t == "set" }
	if len(stop.order) > 0 && !slices.ContainsFunc(stop.order, func(k sqlir.OrderKey) bool {
		c, ok := k.Expr.(*sqlir.ColumnRef)
		return ok && member(c.Column)
	}) {
		return false
	}
	sr := x.scanSearch(table, alias, where)
	if len(sr.key) == 0 {
		return false
	}
	if slices.ContainsFunc(sr.cols[min(sr.eq, len(sr.cols)):], member) {
		return true
	}
	return len(distinctRanges(sr.ranges)) > 1 && slices.ContainsFunc(sr.cols, member)
}

// ordersBy reports whether an index of def holds its entries in the order of
// keys, plain columns, once the columns fixed are passed over: each key in
// turn, all ascending or all descending, the primary key ending every
// secondary index. An index with a descending part may serve either
// direction of any key, as detest does not track which part it is.
func (def *tableDef) ordersBy(fixed map[string]bool, keys []sqlir.OrderKey) bool {
	serves := func(cols []string, desc bool) bool {
		i := 0
		for _, col := range cols {
			if i == len(keys) {
				break
			}
			if c, _ := keys[i].Expr.(*sqlir.ColumnRef); c != nil && c.Column == col {
				if !desc && keys[i].Desc != keys[0].Desc {
					return false
				}
				i++
			} else if !fixed[col] {
				break
			}
		}
		return i == len(keys)
	}
	if len(def.pk) > 0 && serves(def.pk, false) {
		return true
	}
	for _, ix := range def.indexes {
		cols := ix.Columns
		if !ix.Truncated {
			cols = append(slices.Clone(cols), def.pk...)
		}
		if serves(cols, ix.Desc) {
			return true
		}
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
		if len(cols) == len(u.Elems) {
			cols = append(cols, def.pk...)
		}
		if serves(cols, false) {
			return true
		}
	}
	return false
}

// lockRangesTo takes the locks of a search of several ranges, an IN list,
// that stops after stop.n matching rows. InnoDB reads the ranges one after
// another in the order of their keys, the reverse for a descending ORDER BY,
// and each of them forward, as the search of that range alone locks it, up to
// the range the scan stops in. A descending ORDER BY is taken only over
// ranges of one key each, which a forward read of each meets in its order,
// and only by the one column the keys differ in, which orders the ranges as
// their keys do.
func (x *sqlExec) lockRangesTo(table, alias string, where sqlir.Expr, sr indexSearch, mode lockMode, policy *sqlir.LockClause, stop *scanStop) (done bool, err error) {
	ranges, ok := x.scanRanges(table, alias, sr, stop)
	if !ok {
		return false, nil
	}
	count := 0
	for _, rg := range ranges {
		one := sr
		one.ranges = []valRange{rg}
		one.unique = sr.unique || uniquePoint(sr, rg)
		got, done, err := x.lockScanRange(table, alias, where, one, rg, false, stop.n-count, mode, policy)
		if err != nil || done {
			return done, err
		}
		count += got
		if err := x.lockSearch(table, one, mode, policy); err != nil {
			return false, err
		}
	}
	return true, nil
}

// distinctRanges is ranges in order, a value an IN list repeats once, as
// MySQL reads it.
func distinctRanges(ranges []valRange) []valRange {
	out := slices.SortedStableFunc(slices.Values(ranges), rangeCompare)
	return slices.CompactFunc(out, func(a, b valRange) bool { return rangeCompare(a, b) == 0 })
}

// rangeCompare orders the ranges of a search by where they start. Those of
// one search do not overlap unless they are the same, as for a value an IN
// list repeats.
func rangeCompare(a, b valRange) int {
	if !a.hasLo || !b.hasLo {
		return cmp.Compare(boolInt(a.hasLo), boolInt(b.hasLo))
	}
	if c, _ := boundCompare(a.lo, b.lo); c != 0 {
		return c
	}
	return cmp.Compare(boolInt(a.loOpen), boolInt(b.loOpen))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// uniquePoint reports a range of sr that is one whole key of a unique
// index, with no NULL: a point lookup, which locks its record alone. Past
// maxSearchKeys searchRange gives the values of an IN list as ranges of the
// first column, so the search is not unique although each value is.
func uniquePoint(sr indexSearch, rg valRange) bool {
	k := keyOfRange(rg)
	return sr.uniqueIndex && rg.point() && len(k) == len(sr.cols) && !k.hasNull()
}

// clustered reports a search of table's clustered index: the primary key,
// or without one the first unique index of NOT NULL columns, which InnoDB
// clusters the rows by instead.
func (x *sqlExec) clustered(table string, sr indexSearch) bool {
	if sr.index == "PRIMARY" || sr.index == "" {
		return true
	}
	def := x.tx.db.defs[table]
	if def == nil || len(def.pk) > 0 || sr.def == nil {
		return false
	}
	for i := range def.uniques {
		u := &def.uniques[i]
		if u.Where != nil {
			continue
		}
		whole := len(u.Elems) > 0
		for _, e := range u.Elems {
			c, ok := e.(*sqlir.ColumnRef)
			whole = whole && ok && def.notNull[c.Column]
		}
		if whole {
			return u == sr.def
		}
	}
	return false
}

// keyOfRange is the key of a range of one key.
func keyOfRange(r valRange) ixKey {
	k, _ := r.lo.(ixKey)
	return k
}

// scanRanges is the ranges of sr in the order lockRangesTo reads them, and
// whether it reads them in an order that stop asks for.
func (x *sqlExec) scanRanges(table, alias string, sr indexSearch, stop *scanStop) ([]valRange, bool) {
	// InnoDB orders an ENUM or a SET by its members' positions, which the
	// ranges, ordered by value, do not follow.
	if def := x.tx.db.defs[table]; def != nil && slices.ContainsFunc(sr.cols, func(c string) bool { t := def.types[c]; return t == "enum" || t == "set" }) {
		return nil, false
	}
	ranges := distinctRanges(sr.ranges)
	if len(stop.order) == 0 {
		return ranges, true
	}
	// The ORDER BY is taken by the one column the keys differ in, which
	// orders the ranges as their keys do; a list of one value repeated has
	// none, and unscannedOrder refuses it where an index serves the order.
	c, ok := stop.order[0].Expr.(*sqlir.ColumnRef)
	if len(stop.order) > 1 || !ok || len(ranges) < 2 || sr.eq != len(sr.cols) || c.Table != "" && !qualifies(c.Table, table, alias) {
		return nil, false
	}
	for i, col := range sr.cols {
		varies := slices.ContainsFunc(ranges, func(r valRange) bool { return !sameValue(keyOfRange(r)[i], keyOfRange(ranges[0])[i]) })
		if varies != (col == c.Column) {
			return nil, false
		}
	}
	if stop.order[0].Desc {
		slices.Reverse(ranges)
	}
	return ranges, true
}

// lockScanRange takes the locks of the scan of rg, one range of sr, that
// stops after n matching rows, and of the gap up to the last record it read.
// done is false when the range runs out first, with count the rows it
// matched, and the whole range is to be locked instead. A unique point
// lookup locks the record alone, with no gap.
func (x *sqlExec) lockScanRange(table, alias string, where sqlir.Expr, sr indexSearch, rg valRange, desc bool, n int, mode lockMode, policy *sqlir.LockClause) (count int, done bool, err error) {
	tx := x.tx
	cols := sr.key
	// The scan's next-key locks are on the index it follows, and a row it
	// reads through a secondary index is locked on the primary key too;
	// each lock's struct is recorded as it is taken.
	scanIndex := cmp.Or(sr.index, "PRIMARY")
	kind := "next-key"
	if sr.unique {
		kind = "record"
	}
	// A range of the clustered index starting at an entry, closed, locks
	// that entry alone, not the gap before it. MySQL 8.4 takes a next-key
	// lock on that entry of a unique secondary index all the same.
	closedStart := func(r Row) bool {
		if !x.clustered(table, sr) || !sr.uniqueIndex || !rg.hasLo || rg.loOpen {
			return false
		}
		c, ok := boundCompare(keyOf(r, cols), rg.lo)
		return ok && c == 0
	}
	var rows []Row
	var last Row
	// A record lock may wait, and its holder may delete the row or move its
	// value; the scan then starts over from the rows as they are, keeping the
	// locks it took.
scan:
	for {
		rows = slices.DeleteFunc(tx.lockingRows(table), func(r Row) bool { return !x.inIndex(table, sr, r) })
		var in []Row
		for _, r := range rows {
			if rg.contains(keyOf(r, cols)) {
				in = append(in, r)
			}
		}
		slices.SortStableFunc(in, func(a, b Row) int {
			c := scanCompare(cols, tx.db.defs[table].pk, a, b)
			if desc {
				return -c
			}
			return c
		})
		count, last = 0, nil
		// A row another transaction is updating is met in both its versions,
		// which are one row to the LIMIT.
		counted := map[string]bool{}
		for _, r := range in {
			lk := lockKey{table, r.Key()}
			// A unique secondary index's record is locked before the row,
			// as lockRange locks it.
			k := kind
			if closedStart(r) {
				k = "record"
			}
			keys, structs := []lockKey{lk}, []lockStruct{structKey(table, "PRIMARY", mode, "record")}
			if scanIndex == "PRIMARY" {
				structs[0] = structKey(table, scanIndex, mode, k)
			} else {
				keys = append([]lockKey{x.indexEntry(table, sr, r)}, keys...)
				structs = append([]lockStruct{structKey(table, scanIndex, mode, k)}, structs...)
			}
			skipped := false
			if policy != nil && (policy.SkipLocked || policy.NoWait) && slices.ContainsFunc(keys, func(k lockKey) bool { return tx.heldByOther(k, mode) }) {
				switch {
				case policy.SkipLocked:
					skipped = true
					x.skip(lk)
				case policy.NoWait:
					return 0, false, tx.db.kind.Error(sqlir.LockNotAvailable, fmt.Sprintf("could not obtain lock on row in relation %q", relname(table)), relname(table), "", "")
				}
			}
			if !skipped {
				for i, k := range keys {
					if err := tx.lockModeAs(k, mode, structs[i]); err != nil {
						return 0, false, err
					}
				}
				// A row tx deleted itself stays in the index for the scan to
				// pass, matching nothing; any other row gone or moved was
				// changed by the holder the lock waited for.
				cur, ok := tx.view(table, r.Key())
				if !ok && !tx.deleted[lk] || ok && !sameKey(cur, r, cols) {
					continue scan
				}
				match := ok && where == nil
				if ok && !match {
					if match, err = x.evalBool(where, newJrow(alias, cur).env(nil)); err != nil {
						return 0, false, err
					}
				}
				if match && !counted[r.Key()] {
					counted[r.Key()] = true
					count++
					if x.scanned != nil {
						if err := x.scanned(table, cur); err != nil {
							return 0, false, err
						}
					}
				}
			}
			last = r
			if count >= n {
				break scan
			}
		}
		break
	}
	if count < n {
		return count, false, nil
	}
	if sr.unique {
		return count, true, nil // the record alone, as lockRange locks a point lookup that finds its row
	}
	// The gap runs from where the scan started to the last record it read.
	gap := valRange{}
	lv := keyOf(last, cols)
	if desc {
		gap.lo, gap.hasLo, gap.loOpen = lv, true, true
		gap.hi, gap.hasHi, gap.hiOpen = rg.hi, rg.hasHi, rg.hiOpen
		var next Row
		for _, r := range rows {
			v := keyOf(r, cols)
			// A key below the range can equal a bound of the equality prefix
			// alone, such as (1) for a = 1 AND b > 5, so it is told apart by
			// the low bound first, as bounds in lockRange does.
			if rg.contains(v) || !rg.hasHi || rg.hasLo && !greater(v, rg.lo) || greater(rg.hi, v) {
				continue
			}
			if next == nil || greater(keyOf(next, cols), v) {
				next = r
			}
		}
		if next != nil {
			gap.hi, gap.hasHi, gap.hiOpen = keyOf(next, cols), true, true
			// The record the scan reads past its end is the searched index's,
			// and its row's too unless the read pushes its condition down.
			keys := []lockKey{{table, next.Key()}}
			structs := []lockStruct{structKey(table, scanIndex, mode, "next-key")}
			if scanIndex != "PRIMARY" {
				keys = []lockKey{x.indexEntry(table, sr, next)}
				if !x.pushdown {
					keys = append(keys, lockKey{table, next.Key()})
					structs = append(structs, structKey(table, "PRIMARY", mode, "record"))
				}
			}
			for i, k := range keys {
				if err := tx.lockModeAs(k, mode, structs[i]); err != nil {
					return 0, false, err
				}
			}
		} else {
			gap.hasHi = false
		}
	} else {
		gap.hi, gap.hasHi, gap.hiOpen = lv, true, true
		for _, r := range rows {
			v := keyOf(r, cols)
			if rg.contains(v) && closedStart(r) {
				gap.lo, gap.hasLo, gap.loOpen = v, true, true
				break
			}
			if rg.contains(v) || !rg.hasLo || greater(v, rg.lo) {
				continue
			}
			if !gap.hasLo || greater(v, gap.lo) {
				gap.lo, gap.hasLo, gap.loOpen = v, true, true
			}
		}
	}
	tx.db.effects++
	tx.db.gaps = append(tx.db.gaps, &gapLock{tx: tx, table: table, cols: cols, ranges: []valRange{gap}})
	tx.depGap(table)
	return count, true, nil
}

// lockingRows is the rows of table a locking search of InnoDB meets: the
// latest ones tx sees, and the versions other transactions wrote and have
// not committed, rows they inserted or updated, whose index records are in
// the indexes already beside the old ones, so that locking one waits for its
// writer. Once the writer finishes, the version is committed or gone.
func (tx *Tx) lockingRows(table string) []Row {
	rows := tx.selectNoYield(table, nil)
	var pending []Row
	// A row tx deleted stays in the indexes, marked deleted, until it
	// commits, and still bounds the gaps a search locks.
	for lk := range tx.deleted {
		if lk.table != table {
			continue
		}
		if r, ok := tx.db.committed[table][lk.key]; ok {
			pending = append(pending, r)
		}
	}
	for lk, holders := range tx.db.locks {
		if lk.table != table {
			continue
		}
		if _, own := tx.writes[lk]; own {
			continue
		}
		for o := range holders {
			if o == tx {
				continue
			}
			if r, ok := o.writes[lk]; ok {
				pending = append(pending, r)
				break
			}
			if r := o.writing(lk); r != nil {
				pending = append(pending, r)
				break
			}
		}
	}
	if len(pending) == 0 {
		return rows
	}
	rows = append(rows, pending...)
	slices.SortStableFunc(rows, func(a, b Row) int { return strings.Compare(a.Key(), b.Key()) })
	return rows
}

// writing is the row tx is writing under lk while its checks have not
// passed yet, if any: one it is inserting, put into the primary key, or
// one it is updating, with its new values.
func (tx *Tx) writing(lk lockKey) Row {
	if r, ok := tx.updating[lk]; ok {
		return r
	}
	if !tx.putting || len(tx.put) == 0 {
		return nil
	}
	if p := tx.put[len(tx.put)-1]; p.table == lk.table && p.row.Key() == lk.key {
		return p.row
	}
	return nil
}

// inIndex reports whether r has its entry in the secondary index sr
// searches yet: the new values of a row another transaction is writing
// have it only once the write has gone that far, holding the entry, or
// when the entry is the old one, which stays there marked deleted.
func (x *sqlExec) inIndex(table string, sr indexSearch, r Row) bool {
	if sr.index == "" || sr.index == "PRIMARY" {
		return true
	}
	lk := lockKey{table, r.Key()}
	for o := range x.tx.db.locks[lk] {
		p := o.writing(lk)
		if o == x.tx || p == nil || !reflect.DeepEqual(p, r) {
			continue
		}
		entry := x.indexEntry(table, sr, r)
		if _, held := x.tx.db.locks[entry][o]; held {
			return true
		}
		old, existed := x.tx.db.committed[table][lk.key]
		return existed && x.indexEntry(table, sr, old) == entry
	}
	return true
}

// lockRange takes the record and gap locks of a search of table by where,
// at any isolation level: InnoDB's foreign key checks take them even at
// Read Committed.
func (x *sqlExec) lockRange(table, alias string, where sqlir.Expr, mode lockMode, policy *sqlir.LockClause) error {
	x.tx.noteTableLock(table, mode)
	return x.lockSearch(table, x.searchRange(table, alias, where), mode, policy)
}

// lockSearch takes the locks lockRange takes, of the ranges of sr.
func (x *sqlExec) lockSearch(table string, sr indexSearch, mode lockMode, policy *sqlir.LockClause) error {
	tx := x.tx
	cols := sr.key
	// The rows as the search meets them, along the index it searches.
	scanRows := func() []Row {
		rs := slices.DeleteFunc(tx.lockingRows(table), func(r Row) bool { return !x.inIndex(table, sr, r) })
		if len(cols) > 0 {
			slices.SortStableFunc(rs, func(a, b Row) int { return keyCompare(keyOf(a, cols), keyOf(b, cols)) })
		}
		return rs
	}
	rows := scanRows()
	index := cmp.Or(sr.index, "PRIMARY")
	// kind is the lock InnoDB takes on the index records the search reads:
	// the record alone for a unique equality, next-key otherwise.
	kind := "next-key"
	if sr.unique {
		kind = "record"
	}
	// lockRecord locks a record the search reads and records the lock
	// struct InnoDB keeps for it, as each lock is taken, so a deadlock met
	// partway weighs the locks taken so far. A row the search matches is
	// also locked on the primary key when the search runs on a secondary
	// index, and so is the record past a range, which InnoDB reads before
	// it finds the range ended, unless a locking read pushes its condition
	// down to the index (x.pushdown) and stops there.
	closedStart := func(Row) bool { return false }
	lockRecord := func(r Row, matched bool) error {
		// The record on a unique secondary index is what a foreign key or a
		// duplicate check locks, so a search on that index locks it too,
		// before the row, as InnoDB goes from the secondary record to the
		// primary one.
		k := kind
		if !matched {
			k = "next-key"
		} else if closedStart(r) {
			k = "record"
		}
		row := lockKey{table, r.Key()}
		keys, structs := []lockKey{row}, []lockStruct{structKey(table, index, mode, k)}
		if index != "PRIMARY" {
			// The searched index's record comes first, then the row on the
			// primary key, which InnoDB also reads for the record past the
			// range before it finds the range ended, unless the read pushes
			// its condition down to the index (x.pushdown).
			keys, structs = []lockKey{x.indexEntry(table, sr, r)}, structs[:1]
			if matched || !x.pushdown {
				keys = append(keys, row)
				structs = append(structs, structKey(table, "PRIMARY", mode, "record"))
			}
		}
		if policy != nil && (policy.SkipLocked || policy.NoWait) && slices.ContainsFunc(keys, func(lk lockKey) bool { return tx.heldByOther(lk, mode) }) {
			if policy.SkipLocked {
				x.skip(lockKey{table, r.Key()})
				return nil
			}
			if policy.NoWait {
				return tx.db.kind.Error(sqlir.LockNotAvailable, fmt.Sprintf("could not obtain lock on row in relation %q", relname(table)), relname(table), "", "")
			}
		}
		for i, lk := range keys {
			if err := tx.lockModeAs(lk, mode, structs[i]); err != nil {
				return err
			}
		}
		return nil
	}
	lockRows := func(pick func(Row) bool) error {
		for _, r := range rows {
			if pick(r) {
				if err := lockRecord(r, true); err != nil {
					return err
				}
				if x.scanned != nil {
					if err := x.scanned(table, r); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if len(cols) == 0 {
		kind = "next-key" // a full scan of the primary key
		if err := lockRows(func(Row) bool { return true }); err != nil {
			return err
		}
		tx.noteLockStruct(table, "PRIMARY", mode, "next-key") // the supremum's, also of an empty table
		tx.db.effects++
		tx.db.gaps = append(tx.db.gaps, &gapLock{tx: tx, table: table})
		tx.depGap(table)
		return nil
	}
	g := &gapLock{tx: tx, table: table, cols: cols}
	for _, rg := range sr.ranges {
		inRange := func(r Row) bool { return rg.contains(keyOf(r, cols)) }
		point := sr.unique || uniquePoint(sr, rg)
		kind = "next-key"
		if point {
			kind = "record"
		}
		// A range of the clustered index starting at an entry, closed, locks
		// that entry alone, not the gap before it. MySQL 8.4 takes a next-key
		// lock on that entry of a unique secondary index all the same.
		closedStart = func(r Row) bool {
			if !x.clustered(table, sr) || !sr.uniqueIndex || !rg.hasLo || rg.loOpen {
				return false
			}
			c, ok := boundCompare(keyOf(r, cols), rg.lo)
			return ok && c == 0
		}
		// The entry past the range is locked as a gap alone when nothing
		// past it can match: on a unique index, or past an equality over
		// all of a plain index's columns.
		gapOnly := sr.uniqueIndex || rg.point() && sr.eq == len(sr.cols)
		// A record lock may wait, and its holder may delete a row, move it
		// out of the range or into it. Lock and read again until the rows in
		// the range hold still, so the point check and the gap below see
		// what the statement will.
		for {
			if err := lockRows(inRange); err != nil {
				return err
			}
			fresh := scanRows()
			if slices.Equal(rangeKeys(rows, inRange), rangeKeys(fresh, inRange)) {
				rows = fresh
				break
			}
			rows = fresh
		}
		if point && slices.ContainsFunc(rows, inRange) {
			continue // a unique equality search that finds its row locks the row only
		}
		if point {
			tx.noteLockStruct(table, index, mode, "gap") // one that misses locks the gap it would be in
		}
		// The gap runs from the nearest value below the range to the nearest
		// above, whose record is locked too unless the search is a unique
		// equality that missed.
		bounds := func(rows []Row) (gap valRange, next Row) {
			for _, r := range rows {
				v := keyOf(r, cols)
				if inRange(r) {
					continue
				}
				if rg.hasLo {
					if c, ok := boundCompare(v, rg.lo); ok && c <= 0 {
						if !gap.hasLo || greater(v, gap.lo) {
							gap.lo, gap.hasLo, gap.loOpen = v, true, true
						}
						continue
					}
				}
				if !gap.hasHi || greater(gap.hi, v) {
					gap.hi, gap.hasHi, gap.hiOpen, next = v, true, true, r
				}
			}
			return gap, next
		}
		gap, next := bounds(rows)
		for _, r := range rows {
			if inRange(r) && closedStart(r) {
				gap.lo, gap.hasLo, gap.loOpen = keyOf(r, cols), true, true
			}
		}
		switch {
		case point:
		case next == nil:
			tx.noteLockStruct(table, index, mode, "next-key") // the supremum's, past the last entry
		case gapOnly:
			tx.noteLockStruct(table, index, mode, "gap")
			next = nil
		}
		// Locking the next record may wait, and its holder may delete it or
		// move its value, or the record below; the bounds are taken again
		// until they hold still.
		for next != nil && !point {
			if err := lockRecord(next, false); err != nil {
				return err
			}
			rows = scanRows()
			again, n := bounds(rows)
			if n != nil && n.Key() == next.Key() && sameValue(again.hi, gap.hi) && again.hasLo == gap.hasLo && sameValue(again.lo, gap.lo) {
				break
			}
			gap, next = again, n
		}
		g.ranges = append(g.ranges, gap)
	}
	if len(g.ranges) > 0 {
		tx.db.effects++
		tx.db.gaps = append(tx.db.gaps, g)
		tx.depGap(table)
	}
	return nil
}

// rangeKeys is the sorted keys of the rows pick takes.
func rangeKeys(rows []Row, pick func(Row) bool) []string {
	var out []string
	for _, r := range rows {
		if pick(r) {
			out = append(out, r.Key())
		}
	}
	slices.Sort(out)
	return out
}

// greater compares index values or keys as MySQL compares them, the only
// server with gap locks.
func greater(a, b any) bool {
	c, ok := boundCompare(a, b)
	return ok && c > 0
}

// indexSearch is how a WHERE searches table by an index: the index's
// columns in key order, the ranges of keys searched, how many leading
// columns the search fixes by equality, and whether the index is unique on
// columns that are all fixed, which makes the search a point lookup. cols is
// empty when no index serves the WHERE.
type indexSearch struct {
	cols []string
	// key is cols with the primary key's columns after them, which InnoDB
	// appends to a secondary index's entries, so equal values are ordered,
	// and bound gaps, by the primary key.
	key    []string
	ranges []valRange
	eq     int
	unique bool
	// ambiguous is a search more than one index serves, none of them by a
	// unique point lookup, which MySQL's optimizer chooses between by its
	// statistics.
	ambiguous bool
	// descending is a search by an index with a descending part.
	descending bool
	// index names the index searched, and def is its unique index, if it
	// is one other than the primary key, whose records checks lock too.
	index string
	def   *sqlir.UniqueDef
	// uniqueIndex is a search of a unique index, the primary key included,
	// over all its columns.
	uniqueIndex bool
}

// maxSearchKeys bounds the keys equalities on several columns multiply into,
// past which the search keeps the columns before.
const maxSearchKeys = 64

// searchRange finds the index a WHERE searches table by and the keys it
// searches: the first index whose leading column the WHERE bounds, with the
// equalities (and IN lists) on its leading columns and the range on the next
// one, as InnoDB's range scan over a composite index takes them.
func (x *sqlExec) searchRange(table, alias string, where sqlir.Expr) indexSearch {
	def := x.tx.db.defs[table]
	if def == nil || where == nil {
		return indexSearch{}
	}
	type index struct {
		cols   []string
		unique bool
		desc   bool
		name   string
		def    *sqlir.UniqueDef
	}
	var indexes []index
	if len(def.pk) > 0 {
		indexes = append(indexes, index{cols: def.pk, unique: true, name: "PRIMARY"})
	}
	for i := range def.uniques {
		u := &def.uniques[i]
		if u.Where != nil {
			continue
		}
		var cols []string
		for _, e := range u.Elems {
			c, ok := e.(*sqlir.ColumnRef)
			if !ok {
				break // a prefix or an expression ends the columns the search can use
			}
			cols = append(cols, c.Column)
		}
		if len(cols) > 0 {
			indexes = append(indexes, index{cols: cols, unique: len(cols) == len(u.Elems), name: uniqueIndex(u), def: u})
		}
	}
	for _, ix := range def.indexes {
		if len(ix.Columns) > 0 {
			indexes = append(indexes, index{cols: ix.Columns, desc: ix.Desc, name: plainIndex(ix)})
		}
	}
	conjuncts := splitAnd(where)
	var found []indexSearch
	for _, ix := range indexes {
		prefixes := []ixKey{{}} // the keys the equalities on the leading columns fix
		var last []valRange     // the range on the column after them, nil for none
		eq := 0
		for _, col := range ix.cols {
			rs, ok := x.columnRanges(col, alias, table, conjuncts)
			if !ok {
				break
			}
			points := len(rs) == 0 || !slices.ContainsFunc(rs, func(r valRange) bool { return !r.point() })
			if !points || len(prefixes)*max(len(rs), 1) > maxSearchKeys {
				last = rs
				break
			}
			var next []ixKey
			for _, p := range prefixes {
				for _, r := range rs {
					next = append(next, append(slices.Clone(p), r.lo))
				}
			}
			prefixes = next
			eq++
		}
		if eq == 0 && last == nil {
			continue // the index's leading column is not bounded
		}
		// A unique index holds any number of keys with a NULL, so a key with
		// one is no point lookup.
		nullKey := slices.ContainsFunc(prefixes, func(p ixKey) bool { return p.hasNull() })
		key := withPK(ix.cols, def.pk)
		sr := indexSearch{cols: ix.cols, key: key, eq: eq, unique: ix.unique && eq == len(ix.cols) && !nullKey, descending: ix.desc, index: ix.name, def: ix.def,
			// The search bounds the whole unique key, with no NULL, which
			// InnoDB holds any number of entries for.
			uniqueIndex: ix.unique && !nullKey && (eq == len(ix.cols) || eq == len(ix.cols)-1 && last != nil)}
		for _, p := range prefixes {
			if last == nil {
				sr.ranges = append(sr.ranges, valRange{lo: p, hi: p, hasLo: true, hasHi: true})
				continue
			}
			for _, r := range last {
				sr.ranges = append(sr.ranges, keyRange(p, r))
			}
		}
		if sr.unique && len(distinctRanges(sr.ranges)) == 1 {
			return sr // MySQL reads a unique point lookup by its index, whatever the others
		}
		found = append(found, sr)
	}
	if len(found) == 0 {
		return indexSearch{}
	}
	sr := found[0]
	// Beside a primary key IN list, an equality on a plain index of one
	// column is not weighed against it: MySQL reads the primary key's
	// ranges, which bound more key parts, whatever the statistics. Not for
	// a read the plain index holds every column of, whose entries end in
	// the primary key, so that its range bounds both.
	pkList := sr.unique && sr.index == "PRIMARY"
	sr.ambiguous = slices.ContainsFunc(found[1:], func(o indexSearch) bool {
		plainEquality := o.def == nil && len(o.cols) == 1 && o.eq == 1 && len(o.ranges) == 1
		return !pkList || !plainEquality || x.lockingRead != nil && x.covers(x.lockingRead, table, alias, o.cols)
	})
	return sr
}

// point reports a range of one value, NULL alone included.
func (r valRange) point() bool {
	return r.null || r.hasLo && r.hasHi && !r.loOpen && !r.hiOpen && sameValue(r.lo, r.hi)
}

// keyRange is the range of keys with prefix p whose next column falls in r.
// Without a lower bound the range starts past the NULLs, which a range on the
// column does not match.
func keyRange(p ixKey, r valRange) valRange {
	with := func(v any) ixKey { return append(slices.Clone(p), v) }
	if r.null {
		return valRange{lo: with(nil), hi: with(nil), hasLo: true, hasHi: true}
	}
	out := valRange{lo: with(nil), hasLo: true, loOpen: true}
	if r.hasLo {
		out.lo, out.loOpen = with(r.lo), r.loOpen
	}
	switch {
	case r.hasHi:
		out.hi, out.hasHi, out.hiOpen = with(r.hi), true, r.hiOpen
	case len(p) > 0:
		out.hi, out.hasHi = p, true
	}
	return out
}

// prefixSearch refuses a search that no index of whole columns serves but
// one on a prefix of a column does, such as name(3). InnoDB would lock along
// that index by the prefix, which the gap locks do not model, and locking the
// whole table instead would make waits and deadlocks InnoDB does not have.
func (x *sqlExec) prefixSearch(table, alias string, where sqlir.Expr) error {
	def := x.tx.db.defs[table]
	if def == nil || where == nil {
		return nil
	}
	sr := x.searchRange(table, alias, where)
	if sr.unique {
		return nil // MySQL reads a unique point lookup by its index
	}
	// An index's whole leading columns and the column whose prefix follows
	// them, as in KEY (a, b(3)).
	type prefixed struct {
		lead []string
		col  string
	}
	var ixs []prefixed
	for _, ix := range def.indexes {
		if ix.Prefix != "" {
			ixs = append(ixs, prefixed{ix.Columns, ix.Prefix})
		}
	}
	for _, u := range def.uniques {
		if u.Where != nil {
			continue
		}
		var lead []string
		for _, e := range u.Elems {
			if c, ok := e.(*sqlir.ColumnRef); ok {
				lead = append(lead, c.Column)
				continue
			}
			if f, ok := e.(*sqlir.FuncCall); ok && f.Name == "left" {
				if c, ok := f.Args[0].(*sqlir.ColumnRef); ok {
					ixs = append(ixs, prefixed{lead, c.Column})
				}
			}
			break
		}
	}
	conjuncts := splitAnd(where)
	bounded := func(col string) bool {
		_, ok := x.columnRanges(col, alias, table, conjuncts)
		return ok
	}
	for _, ix := range ixs {
		if len(ix.lead) == 0 && len(sr.cols) > 0 {
			continue // an index of whole columns serves the search
		}
		if bounded(ix.col) && !slices.ContainsFunc(ix.lead, func(c string) bool { return !bounded(c) }) {
			return x.unsupported("a locking search by a prefix index")
		}
	}
	return nil
}

// leadingColumns is the columns that lead an index of def.
func (def *tableDef) leadingColumns() map[string]bool {
	leading := map[string]bool{}
	if len(def.pk) > 0 {
		leading[def.pk[0]] = true
	}
	for _, u := range def.uniques {
		if c, ok := u.Elems[0].(*sqlir.ColumnRef); ok {
			leading[c.Column] = true
		}
	}
	for _, ix := range def.indexes {
		if len(ix.Columns) > 0 {
			leading[ix.Columns[0]] = true
		}
	}
	return leading
}

// likePrefix is the literal start of a LIKE pattern, before its first
// wildcard, with backslash escapes undone, and whether it has a wildcard.
func likePrefix(p string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '\\':
			if i+1 < len(p) {
				i++
				b.WriteByte(p[i])
				continue
			}
			b.WriteByte(c)
		case '%', '_':
			return b.String(), true
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), false
}

// likeUpper is the least string above every string that starts with
// prefix, in the byte order detest compares strings in. ok is false when
// none is, for a prefix of 0xff bytes only.
func likeUpper(prefix string) (string, bool) {
	b := []byte(prefix)
	for len(b) > 0 {
		if b[len(b)-1] < 0xff {
			b[len(b)-1]++
			return string(b), true
		}
		b = b[:len(b)-1]
	}
	return "", false
}

// unequalOnIndex reports whether a conjunct of where is <>, != or NOT IN
// on the leading column of one of table's indexes, which MySQL's optimizer
// may search as the ranges around the values or by a full scan.
func (x *sqlExec) unequalOnIndex(table, alias string, where sqlir.Expr) bool {
	def := x.tx.db.defs[table]
	if def == nil || where == nil {
		return false
	}
	leading := def.leadingColumns()
	isLeading := func(e sqlir.Expr) bool {
		c, ok := e.(*sqlir.ColumnRef)
		return ok && leading[c.Column] && (c.Table == "" || qualifies(c.Table, table, alias))
	}
	for _, e := range splitAnd(where) {
		switch e := e.(type) {
		case *sqlir.BinaryExpr:
			if (e.Op == "<>" || e.Op == "!=") && (isLeading(e.L) || isLeading(e.R)) {
				return true
			}
		case *sqlir.InExpr:
			if e.Not && isLeading(e.X) {
				return true
			}
		}
	}
	return false
}

// orOnIndex reports whether a conjunct of where is an OR that refers to a
// column of one of table's indexes.
func (x *sqlExec) orOnIndex(table, alias string, where sqlir.Expr) bool {
	def := x.tx.db.defs[table]
	if def == nil || where == nil {
		return false
	}
	indexed := map[string]bool{}
	for _, c := range def.pk {
		indexed[c] = true
	}
	for _, u := range def.uniques {
		for _, e := range u.Elems {
			for _, c := range sqlir.ColumnRefs(e) {
				indexed[c.Column] = true
			}
		}
	}
	for _, ix := range def.indexes {
		for _, c := range ix.Columns {
			indexed[c] = true
		}
	}
	for _, e := range splitAnd(where) {
		b, ok := e.(*sqlir.BinaryExpr)
		if !ok || b.Op != "OR" {
			continue
		}
		if slices.ContainsFunc(sqlir.ColumnRefs(b), func(c *sqlir.ColumnRef) bool {
			return indexed[c.Column] && (c.Table == "" || qualifies(c.Table, table, alias))
		}) {
			return true
		}
	}
	return false
}

// volatile reports whether e calls a function that returns another value each
// time, such as UUID(), whose value as a bound would not be the one the WHERE
// then tests.
func volatile(e sqlir.Expr) bool {
	return slices.ContainsFunc(sqlir.FuncCalls(e), func(f *sqlir.FuncCall) bool {
		return f.Name == "gen_random_uuid" || f.Name == "uuid_generate_v4" || f.Name == "random"
	})
}

func splitAnd(e sqlir.Expr) []sqlir.Expr {
	if b, ok := e.(*sqlir.BinaryExpr); ok && b.Op == "AND" {
		return append(splitAnd(b.L), splitAnd(b.R)...)
	}
	return []sqlir.Expr{e}
}

// columnRanges intersects the conditions on col among conjuncts into the
// ranges of values they allow. ok is false when no conjunct constrains col
// with a value known before the scan.
func (x *sqlExec) columnRanges(col, alias, table string, conjuncts []sqlir.Expr) ([]valRange, bool) {
	isCol := func(e sqlir.Expr) bool {
		c, ok := e.(*sqlir.ColumnRef)
		return ok && c.Column == col && (c.Table == "" || qualifies(c.Table, table, alias))
	}
	// eval evaluates a constant of the search: an expression of no column,
	// or of the outer row's columns only in a joined table's search.
	eval := func(e sqlir.Expr) (any, bool) {
		if volatile(e) {
			return nil, false
		}
		if len(sqlir.ColumnRefs(e)) > 0 {
			return x.outerConstant(e, table)
		}
		v, err := x.eval(e, &env{})
		return v, err == nil
	}
	isNullConstant := func(e sqlir.Expr) bool {
		v, ok := eval(e)
		return ok && derefValue(v) == nil
	}
	numeric, text := false, false
	if def := x.tx.db.defs[table]; def != nil {
		numeric, text = mysqlNumericType(def.types[col]), mysqlTextType(def.types[col])
	}
	constant := func(e sqlir.Expr) (any, bool) {
		v, ok := eval(e)
		if !ok || derefValue(v) == nil {
			return nil, false
		}
		if numeric {
			// A string compared with a number column compares as the
			// number it converts to, which orders the bounds as the index
			// does: '5' is below '20'.
			return mysqlArithOperand(v), true
		}
		if _, isNum := toFloat(derefValue(boolAsInt(v))); text && isNum {
			// A text column compared with a number compares as the number
			// each value converts to, which the index's text order does not
			// follow ('01' and '1' both equal 1), so MySQL cannot search
			// the index by it.
			return nil, false
		}
		return derefValue(v), true
	}
	nullOnly := false // IS NULL or <=> NULL: the NULL range alone
	bound := valRange{}
	var points []any // the values equality and IN allow, nil until one constrains col
	found := false
	// Each equality or IN conjunct narrows the allowed values to those it
	// also allows: the conjuncts are ANDed.
	allow := func(vs []any) {
		if points == nil {
			points = vs
		} else {
			points = slices.DeleteFunc(points, func(p any) bool {
				return !slices.ContainsFunc(vs, func(v any) bool { return sameValue(mysqlOperands(p, v)) })
			})
			if points == nil {
				points = []any{} // nothing allowed, which is not unconstrained
			}
		}
		found = true
	}
	for _, c := range conjuncts {
		switch e := c.(type) {
		case *sqlir.BinaryExpr:
			op, other := e.Op, e.R
			if !isCol(e.L) {
				if !isCol(e.R) {
					continue
				}
				other = e.L
				op = map[string]string{"<": ">", "<=": ">=", ">": "<", ">=": "<=", "=": "=", "<=>": "<=>"}[op]
			}
			if op == "<=>" && isNullConstant(other) {
				nullOnly, found = true, true // <=> NULL, bound or written, is IS NULL
				continue
			}
			v, ok := constant(other)
			if !ok {
				continue
			}
			type cond struct {
				op string
				v  any
			}
			conds := []cond{{op, v}}
			if op == "LIKE" {
				// LIKE on a text column searches the range of strings that
				// start with the pattern's literal prefix; one without a
				// wildcard is an equality.
				s, isStr := v.(string)
				if !text || !isStr || !isCol(e.L) {
					continue
				}
				prefix, wild := likePrefix(s)
				switch {
				case !wild:
					conds = []cond{{"=", prefix}}
				case prefix == "":
					continue // a leading wildcard bounds nothing
				default:
					conds = []cond{{">=", prefix}}
					if hi, ok := likeUpper(prefix); ok {
						conds = append(conds, cond{"<", hi})
					}
				}
			}
			for _, c := range conds {
				op, v := c.op, c.v
				switch op {
				case "=", "<=>": // the bound is no NULL, which <=> would match as =
					allow([]any{v})
				case ">", ">=":
					switch {
					case !bound.hasLo || greater(v, bound.lo):
						bound.lo, bound.hasLo, bound.loOpen = v, true, op == ">"
					case op == ">" && !greater(bound.lo, v):
						bound.loOpen = true // the same bound, open if either conjunct is
					}
					found = true
				case "<", "<=":
					switch {
					case !bound.hasHi || greater(bound.hi, v):
						bound.hi, bound.hasHi, bound.hiOpen = v, true, op == "<"
					case op == "<" && !greater(v, bound.hi):
						bound.hiOpen = true
					}
					found = true
				}
			}
		case *sqlir.IsNull:
			if !e.Not && isCol(e.X) {
				nullOnly, found = true, true
			}
		case *sqlir.InExpr:
			if e.Not || e.Sub != nil || !isCol(e.X) {
				continue
			}
			vs := []any{}
			for _, it := range e.List {
				v, ok := constant(it)
				if !ok {
					if isNullConstant(it) {
						continue // a NULL member matches no row, and bounds nothing
					}
					vs = nil
					break
				}
				vs = append(vs, v)
			}
			if vs != nil {
				allow(vs)
			}
		}
	}
	if !found {
		return nil, false
	}
	if nullOnly {
		if points != nil || bound.hasLo || bound.hasHi {
			return nil, true // NULL and a value at once: no row matches
		}
		return []valRange{{null: true}}, true
	}
	// constant made the bounds of a number column numbers and kept numbers
	// off a text column, so both bounds compare in the column's own order.
	if bound.hasLo && bound.hasHi {
		if c, ok := compareValues(mysqlOperands(bound.lo, bound.hi)); ok && (c > 0 || c == 0 && (bound.loOpen || bound.hiOpen)) {
			return nil, true // the bounds cross: no row matches, and nothing is locked
		}
	}
	if points == nil {
		return []valRange{bound}, true
	}
	var out []valRange
	for _, p := range points {
		if bound.contains(p) {
			out = append(out, valRange{lo: p, hi: p, hasLo: true, hasHi: true})
		}
	}
	return out, true
}
