package detest

import (
	"slices"

	"github.com/k1LoW/detest/internal/sqlir"
)

// scan is one read of a table along the index of an accessPath. It reads the
// index's entries one at a time, in the index's order, and takes on each the
// locks InnoDB takes as it reads it.
//
// The scan owns where it stands. A lock may wait, and when it is granted the
// rows may be other rows than they were, as its holder may have deleted an
// entry, moved it out of a range or moved another into one. So the scan does
// not walk a list of rows it read at its start. It looks for its next entry
// after each one, among the rows as they are then, and never reads an entry
// twice. What it has matched so far stays matched, where a walk that starts
// over after a wait counts its rows again from none.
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
	if x.otherOrder(p) {
		// Stopping in detest's order of the entries would leave unlocked
		// the row MySQL stops at, so the scan locks all of them instead.
		return s
	}
	s.limit, s.desc, s.steps = p.stop.n, desc, nil
	for _, rg := range ranges {
		s.steps = append(s.steps, []valRange{rg})
	}
	return s
}

// run reads the entries of the searched ranges until none is left, or until
// the rows it matched fill the LIMIT.
func (s *scan) run() error {
	if s.p.stop != nil && s.p.stop.n == 0 {
		return nil // LIMIT 0 reads nothing
	}
	for s.limit == 0 || len(s.matched) < s.limit {
		r, ok := s.next()
		if !ok {
			return nil
		}
		if err := s.visit(r); err != nil {
			return err
		}
	}
	return nil
}

// entry names r's entry in the searched index. A row another transaction is
// moving has two, one for each value of the key.
func (s *scan) entry(r Row) string {
	return r.Key() + "\x00" + encodeKey(keyOf(r, s.p.search.key))
}

// next is the first entry the scan has not read, among the rows as they are
// now. It is looked for in the step the scan is in and the steps after it,
// as a scan does not go back. Entries of one key come in the order of the
// primary key, which a secondary index's entries end in.
func (s *scan) next() (Row, bool) {
	x, table, sr := s.x, s.p.table, s.p.search
	rows := x.tx.lockingRows(table)
	pk := x.tx.db.defs[table].pk
	for ; s.at < len(s.steps); s.at++ {
		var in []Row
		for _, r := range rows {
			k := keyOf(r, sr.key)
			if slices.ContainsFunc(s.steps[s.at], func(rg valRange) bool { return rg.contains(k) }) && x.inIndex(table, sr, r) && !s.read[s.entry(r)] {
				in = append(in, r)
			}
		}
		if len(in) > 0 {
			return slices.MinFunc(in, func(a, b Row) int {
				if s.desc {
					a, b = b, a
				}
				return scanCompare(sr.key, pk, a, b)
			}), true
		}
	}
	return nil, false
}

// visit reads the entry r. It locks the index's record and the row, waiting
// for both, and then reads the row as it is, which is what the WHERE is
// asked about.
func (s *scan) visit(r Row) error {
	x, tx, p := s.x, s.x.tx, s.p
	s.read[s.entry(r)] = true
	keys, structs := x.recordKeys(p.table, p.search, r, s.mode, "record", true)
	taken, skipped, err := x.lockKeys(p.table, r, keys, structs, s.mode, s.policy)
	if err != nil || skipped {
		return err
	}
	cur, ok := tx.view(p.table, r.Key())
	// An entry its row left while the scan waited for it is gone, though
	// the row may stand in a range still. The scan meets the row again at
	// the entry it has now. Asking only whether the row is in a range took
	// it here, in the place of the old entry, and a LIMIT it filled stopped
	// the scan before the row MySQL takes.
	match := ok && s.entry(cur) == s.entry(r)
	if match && p.where != nil {
		if match, err = x.evalBool(p.where, newJrow(p.alias, cur).env(nil)); err != nil {
			return err
		}
	}
	if !match && len(taken) > 0 {
		// At Read Committed InnoDB releases the locks of a row the WHERE
		// does not take, and keeps their structs. A lock tx held before the
		// scan is not the scan's to release.
		tx.locks = slices.DeleteFunc(tx.locks, func(k lockKey) bool { return slices.Contains(taken, k) })
		tx.releaseLocks(taken)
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
