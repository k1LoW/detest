package detest

import (
	"slices"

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
	// backward is set when a key of the ORDER BY is DESC. MySQL may then
	// read the index from its end, with no LIMIT as well, where detest reads
	// it forward.
	backward bool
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
	p.backward = slices.ContainsFunc(order, func(k sqlir.OrderKey) bool { return k.Desc })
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
	return p
}
