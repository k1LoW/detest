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
	read   map[string]bool   // the entries read
}

func (x *sqlExec) newScan(p *accessPath, mode lockMode, policy *sqlir.LockClause) *scan {
	return &scan{x: x, p: p, mode: mode, policy: policy, read: map[string]bool{}}
}

// run reads the entries of the searched ranges until none is left.
func (s *scan) run() error {
	for {
		r, ok := s.next()
		if !ok {
			return nil
		}
		if err := s.visit(r); err != nil {
			return err
		}
	}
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

// next is the first entry of the searched ranges that the scan has not read,
// among the rows as they are now.
func (s *scan) next() (Row, bool) {
	x, table, sr := s.x, s.p.table, s.p.search
	var in []Row
	for _, r := range x.tx.lockingRows(table) {
		if s.inRange(r) && x.inIndex(table, sr, r) && !s.read[s.entry(r)] {
			in = append(in, r)
		}
	}
	if len(in) == 0 {
		return nil, false
	}
	return slices.MinFunc(in, func(a, b Row) int { return keyCompare(keyOf(a, sr.key), keyOf(b, sr.key)) }), true
}

// visit reads the entry r. It locks the index's record and the row, waiting
// for both, and then reads the row as it is, which is what the WHERE is
// asked about.
func (s *scan) visit(r Row) error {
	x, tx, p := s.x, s.x.tx, s.p
	s.read[s.entry(r)] = true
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
	if match && x.scanned != nil {
		return x.scanned(p.table, cur)
	}
	return nil
}
