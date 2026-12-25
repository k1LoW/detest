package detest

import (
	"slices"

	"github.com/k1LoW/detest/internal/sqlir"
)

// scan is one read of a table along the index of an accessPath. It reads the
// index's entries one at a time, in the index's order, and takes on each the
// locks InnoDB takes as it reads it.
//
// The scan owns where it stands. A lock may wait, and when it is granted
// the rows may be other rows than they were, as its holder may have deleted
// an entry, moved it out of a range or moved another into one. So the scan
// does not walk a list of rows it read at its start. It looks for its next
// entry after each one, among the rows as they are then, and only past the
// entry it read last, as InnoDB's cursor does. An entry that arrives behind
// it during a wait is not read, and one that arrives ahead of it is.
//
// The rows the scan matched are the statement's rows. The statement reads
// the table again after the scan, and that read also finds a row that
// arrived behind the scan, which the scan did not lock. So the statement
// keeps of its rows only the ones in rows. What the scan has matched stays
// matched through a wait, where a walk that starts over counts its rows
// again from none.
type scan struct {
	x      *sqlExec
	p      *accessPath
	mode   lockMode
	policy *sqlir.LockClause // a locking read's NOWAIT or SKIP LOCKED

	// steps is the ranges of the search, grouped as the scan reads them.
	// A scan that stops at a LIMIT reads one range after another, as which
	// rows it takes depends on the order. One that reads to the end takes
	// every range in one step, in the order of the index.
	steps [][]valRange
	desc  bool // each step is read from its end
	limit int  // the matching rows the scan stops after, 0 when it reads to the end

	at      int             // the step the scan is in
	last    Row             // the entry read last in that step, nil at its start
	read    map[string]bool // the entries read
	matched map[string]bool // the rows matched, by primary key
}

func (x *sqlExec) newScan(p *accessPath, mode lockMode, policy *sqlir.LockClause) *scan {
	s := &scan{x: x, p: p, mode: mode, policy: policy, read: map[string]bool{}, matched: map[string]bool{}}
	s.steps = [][]valRange{p.search.ranges}
	if p.stop == nil {
		return s
	}
	ranges, desc, ok := x.stopOrder(p)
	if !ok {
		return s // MySQL sorts what the search finds, so it reads all of it
	}
	s.limit, s.desc, s.steps = p.stop.n, desc, nil
	for _, rg := range ranges {
		s.steps = append(s.steps, []valRange{rg})
	}
	return s
}

// run reads the entries of the searched ranges until none is left, or until
// the rows it matched fill the LIMIT, and returns the rows it matched.
func (s *scan) run() (rows map[string]bool, err error) {
	if s.p.stop != nil && s.p.stop.n == 0 {
		return s.matched, nil // LIMIT 0 reads nothing
	}
	for s.limit == 0 || len(s.matched) < s.limit {
		r, ok := s.next()
		if !ok {
			break
		}
		if err := s.visit(r); err != nil {
			return nil, err
		}
	}
	return s.matched, nil
}

// entry names r's entry in the searched index. A row another transaction is
// moving has two, one for each value of the key.
func (s *scan) entry(r Row) string {
	return r.Key() + "\x00" + encodeKey(keyOf(r, s.p.search.key))
}

func (s *scan) inRange(r Row) bool {
	sr := s.p.search
	return slices.ContainsFunc(sr.ranges, func(rg valRange) bool { return rg.contains(keyOf(r, sr.key)) })
}

// next is the first entry past the one the scan read last, among the rows
// as they are now, in the step the scan is in or a later one. Entries of
// one key come in the order of the primary key, which a secondary index's
// entries end in.
func (s *scan) next() (Row, bool) {
	x, table, sr := s.x, s.p.table, s.p.search
	rows := x.tx.lockingRows(table)
	pk := x.tx.db.defs[table].pk
	order := func(a, b Row) int {
		if s.desc {
			a, b = b, a
		}
		return scanCompare(sr.key, pk, a, b)
	}
	for ; s.at < len(s.steps); s.at, s.last = s.at+1, nil {
		var in []Row
		for _, r := range rows {
			k := keyOf(r, sr.key)
			if !slices.ContainsFunc(s.steps[s.at], func(rg valRange) bool { return rg.contains(k) }) || !x.inIndex(table, sr, r) || s.read[s.entry(r)] {
				continue
			}
			if s.last == nil || order(s.last, r) < 0 {
				in = append(in, r)
			}
		}
		if len(in) > 0 {
			return slices.MinFunc(in, order), true
		}
	}
	return nil, false
}

// visit reads the entry r. It locks the index's record and the row, waiting
// for both, and then reads the row as it is, which is what the WHERE is
// asked about.
func (s *scan) visit(r Row) error {
	x, tx, p := s.x, s.x.tx, s.p
	s.read[s.entry(r)], s.last = true, r
	keys, structs := x.recordKeys(p.table, p.search, r, s.mode, "record", true)
	got, err := x.lockKeys(p.table, r, keys, structs, s.mode, s.policy)
	if err != nil || got.skipped {
		return err
	}
	cur, ok := tx.view(p.table, r.Key())
	match := ok && s.inRange(cur)
	if match && p.where != nil {
		if match, err = x.evalBool(p.where, newJrow(p.alias, cur).env(nil)); err != nil {
			return err
		}
	}
	if !match && !got.waited && len(got.taken) > 0 {
		// At Read Committed InnoDB releases the locks of a row the WHERE
		// does not take, and keeps their structs. A lock tx held before the
		// scan is not the scan's to release, and InnoDB keeps the locks of
		// a record it had to wait for, whatever the WHERE says of the row.
		tx.locks = slices.DeleteFunc(tx.locks, func(k lockKey) bool { return slices.Contains(got.taken, k) })
		tx.releaseLocks(got.taken)
	}
	if !match {
		return nil
	}
	// A row another transaction is moving is met in both its versions,
	// which are one row to the LIMIT.
	s.matched[r.Key()] = true
	if x.scanned != nil {
		return x.scanned(p.table, cur)
	}
	return nil
}
