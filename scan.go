package detest

import (
	"cmp"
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
//
// A scan of a path with gaps takes the locks of Repeatable Read, next-key
// locks on the entries of a range and a lock on the entry or the gap past
// it, and keeps them all. One without takes record locks alone, and releases
// those of the rows its WHERE does not take.
type scan struct {
	x      *sqlExec
	p      *accessPath
	mode   lockMode
	policy *sqlir.LockClause // a locking read's NOWAIT or SKIP LOCKED

	// sr is the index the scan reads and the ranges it searches.
	sr indexSearch
	// steps is the ranges of the search, grouped as the scan reads them.
	// A scan that stops at a LIMIT reads one range after another, as which
	// rows it takes depends on the order, and so does one with gaps, which
	// locks past the end of each range. Any other takes every range in one
	// step, in the order of the index.
	steps [][]valRange
	desc  bool // each step is read from its end
	limit int  // the matching rows the scan stops after, 0 when it reads to the end
	// follows is set when the scan meets the entries in the order MySQL
	// does. It then holds the gap behind it from the moment it reaches an
	// entry, as InnoDB does, and an insert there waits for it even while it
	// waits itself. In another order the entries behind it are not the ones
	// MySQL has passed, and an insert MySQL lets through could wait, so the
	// scan takes its gaps once it has read everything.
	follows bool

	at      int             // the step the scan is in
	read    map[string]bool // the entries read
	matched map[string]bool // the rows matched, by primary key
	gaps    []valRange      // the gaps of the ranges read, not yet locked
	held    *gapLock        // the gap of the range the scan is in, when it follows MySQL

	// rows is the rows with an entry in the index as of the scheduler's step
	// tick, unread the ones of the step the scan is in, in its order, and
	// below where the gap of that step starts, the last two nil when they
	// are not worked out yet. Reading the table again for each entry would
	// make a scan cost the square of the table, so the scan does so only
	// once the rows may be others, which takes another step, as a lock wait
	// does, or a write of the scan's own.
	rows   []Row
	tick   int64
	unread []Row
	below  *valRange
	wrote  bool // p.visit ran since rows was read
}

func (x *sqlExec) newScan(p *accessPath, mode lockMode, policy *sqlir.LockClause) *scan {
	s := &scan{x: x, p: p, mode: mode, policy: policy, sr: p.search, read: map[string]bool{}, matched: map[string]bool{}}
	if p.gaps && len(s.sr.key) == 0 {
		s.sr = p.scan
		if len(s.sr.key) == 0 {
			s.sr.ranges = []valRange{{}} // a table with no primary key, whose rows no key orders
		}
	}
	ranges := s.sr.ranges
	// A lookup of one unique key reads one record whatever its LIMIT, and
	// InnoDB locks it as it locks the lookup without one, by the record
	// alone.
	lookup := p.gaps && p.search.unique && len(p.search.ranges) < 2
	if p.stop != nil && p.stop.n > 0 && !lookup {
		// Otherwise MySQL sorts what the search finds, so the scan reads all
		// of it.
		if in, desc, ok := x.stopOrder(p); ok && (p.gaps || !x.otherOrder(p)) {
			s.limit, s.desc, ranges = p.stop.n, desc, in
		}
	}
	if s.follows = p.gaps && x.followed(p); s.follows && s.limit == 0 {
		ranges = distinctRanges(ranges) // MySQL reads an IN list in the order of its values
	}
	if s.limit == 0 && !p.gaps {
		s.steps = [][]valRange{ranges}
		return s
	}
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
	for ; s.at < len(s.steps); s.at++ {
		for {
			r, ok := s.next()
			if !ok {
				break
			}
			if err := s.visit(r); err != nil {
				return err
			}
			if s.limit > 0 && len(s.matched) >= s.limit {
				s.stop(r)
				return nil
			}
		}
		if s.p.gaps {
			if err := s.leave(); err != nil {
				return err
			}
		}
		s.unread, s.below, s.held = nil, nil, nil
	}
	s.lockGaps()
	return nil
}

// entry names r's entry in the searched index. A row another transaction is
// moving has two, one for each value of the key.
func (s *scan) entry(r Row) string {
	return r.Key() + "\x00" + encodeKey(keyOf(r, s.sr.key))
}

// entries is the rows that have an entry in the index, as they are now.
func (s *scan) entries() []Row {
	var tick int64
	if p := s.x.tx.p; p != nil {
		tick = p.r.tick.Load()
	}
	if s.rows == nil || tick != s.tick {
		s.rows, s.tick, s.wrote = s.x.indexRows(s.p.table, s.sr), tick, false
		s.unread, s.below = nil, nil
	}
	return s.rows
}

// next is the first entry of the step the scan is in that it has not read,
// among the rows as they are now. Entries of one key come in the order of
// the primary key, which a secondary index's entries end in.
func (s *scan) next() (Row, bool) {
	rows := s.entries()
	if s.unread == nil {
		s.unread = s.pick(rows)
	}
	if len(s.unread) == 0 && s.wrote {
		s.rows = nil
		s.unread = s.pick(s.entries())
	}
	if len(s.unread) == 0 {
		return nil, false
	}
	r := s.unread[0]
	s.unread = s.unread[1:]
	return r, true
}

// pick is the rows of the entries next has yet to give, in their order,
// not nil when there are none.
func (s *scan) pick(rows []Row) []Row {
	var pk []string
	if def := s.x.tx.db.defs[s.p.table]; def != nil {
		pk = def.pk
	}
	in := []Row{}
	for _, r := range rows {
		k := keyOf(r, s.sr.key)
		if slices.ContainsFunc(s.steps[s.at], func(rg valRange) bool { return rg.contains(k) }) && !s.read[s.entry(r)] {
			in = append(in, r)
		}
	}
	slices.SortStableFunc(in, func(a, b Row) int {
		if s.desc {
			a, b = b, a
		}
		return scanCompare(s.sr.key, pk, a, b)
	})
	return in
}

// point reports whether the scan reads rg, a range of a path with gaps, as
// one key of a unique index, whose record InnoDB locks with no gap.
func (s *scan) point(rg valRange) bool { return s.sr.unique || uniquePoint(s.sr, rg) }

// visit reads the entry r. It locks the index's record and the row, waiting
// for both, and then reads the row as it is, which is what the WHERE is
// asked about.
func (s *scan) visit(r Row) error {
	x, tx, p := s.x, s.x.tx, s.p
	s.read[s.entry(r)] = true
	kind := "record"
	if p.gaps && !s.point(s.steps[s.at][0]) && !x.closedStart(p.table, s.sr, s.steps[s.at][0], r) {
		kind = "next-key"
	}
	taken, skipped, err := s.lockEntry(r, kind, true)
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
	// A scan that keeps every lock and counts no row has no use for the
	// WHERE, which may also read a table joined to this one that the scan
	// has no row of. The statement asks it of each row itself.
	if match && p.where != nil && (!p.gaps || s.limit > 0) {
		if match, err = x.evalBool(p.where, newJrow(p.alias, cur).env(nil)); err != nil {
			return err
		}
	}
	if !match && !p.gaps && len(taken) > 0 {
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
	if p.visit == nil {
		return nil
	}
	s.wrote = true
	undo := tx.undo
	err = p.visit(cur)
	if tx.undo > undo+1 {
		// The write reached more rows than r, through a foreign key, and
		// may have moved an entry of this table the scan is yet to read.
		s.rows = nil
	}
	return err
}

// lockEntry takes the lock of a kind on r's record in the searched index
// and, with withRow, the one on its row, as lockKeys does.
func (s *scan) lockEntry(r Row, kind string, withRow bool) (taken []lockKey, skipped bool, err error) {
	x, tx, table := s.x, s.x.tx, s.p.table
	keys, structs := x.recordKeys(table, s.sr, r, s.mode, kind, withRow)
	if kind != "next-key" || !s.follows {
		return x.lockKeys(table, r, keys, structs, s.mode, s.policy)
	}
	// A next-key lock covers the gap before its record from the moment it
	// is asked for, as an insert there conflicts with one that waits too.
	before := s.held
	var old valRange
	if before != nil {
		old = before.ranges[0]
	}
	s.reach(r)
	taken, skipped, err = x.lockKeys(table, r, keys, structs, s.mode, s.policy)
	if err != nil && len(tx.conflicting(keys[0], s.mode)) > 0 {
		// The index's record was not granted, and its gap goes with it. When
		// the row's lock is the one that failed, InnoDB holds the record's.
		if before == nil {
			tx.db.gaps = slices.DeleteFunc(tx.db.gaps, func(g *gapLock) bool { return g == s.held })
		} else {
			before.ranges[0] = old
		}
		tx.gapChanged(s.held)
		tx.freeGaps(map[string]bool{table: true})
	}
	return taken, skipped, err
}

// leave ends the read of a range with no entry left, as InnoDB does when it
// reads the entry past it and finds the range ended. A lookup of one unique
// key that finds its row ends there, and one that misses locks the gap the
// row would be in.
func (s *scan) leave() error {
	x, tx, table, sr := s.x, s.x.tx, s.p.table, s.sr
	rg, index := s.steps[s.at][0], cmp.Or(sr.index, "PRIMARY")
	rows := s.entries()
	end := rangeEnd(rg, sr.key, rows)
	// The entry past the range is locked as a gap alone when nothing past it
	// can match, as on a unique index or past an equality over all of a
	// plain index's columns.
	gapOnly := sr.uniqueIndex || rg.point() && sr.eq == len(sr.cols)
	switch {
	case s.point(rg):
		// Asked of the rows as they are now, not of what the scan read, as a
		// value an IN list repeats is a range whose entry is read already.
		if slices.ContainsFunc(rows, func(r Row) bool { return rg.contains(keyOf(r, sr.key)) }) {
			return nil
		}
		gapOnly = true
		tx.noteLockStruct(table, index, s.mode, "gap")
	case end == nil:
		tx.noteLockStruct(table, index, s.mode, "next-key") // the supremum's, past the last entry
	case gapOnly:
		tx.noteLockStruct(table, index, s.mode, "gap")
	}
	// Locking the entry may wait, and its holder may delete it or move it,
	// or put another before it, so the scan looks again until it holds the
	// one past the range.
	for end != nil && !gapOnly {
		// The entry's row is read too before InnoDB finds the range ended,
		// unless a locking read pushes its condition down to the index
		// (x.pushdown) and stops there.
		if _, _, err := s.lockEntry(end, "next-key", !x.pushdown); err != nil {
			return err
		}
		held := s.entry(end)
		if end = rangeEnd(rg, sr.key, s.entries()); end != nil && s.entry(end) == held {
			break
		}
	}
	s.reach(end)
	if s.limit > 0 {
		s.lockGaps()
	}
	return nil
}

// stop ends the scan at r, the entry whose row filled the LIMIT. Nothing
// past it is locked.
func (s *scan) stop(r Row) {
	if s.p.gaps && !s.point(s.steps[s.at][0]) {
		s.reach(r)
		s.lockGaps()
	}
}

// reach takes the gap of the range the scan is in up to end, or to the end
// of the index when it is nil. A scan that does not follow MySQL keeps it
// for lockGaps.
func (s *scan) reach(end Row) {
	tx, gap := s.x.tx, s.start()
	if end != nil {
		gap.hi, gap.hasHi, gap.hiOpen = keyOf(end, s.sr.key), true, true
	}
	switch {
	case !s.follows:
		s.gaps = append(s.gaps, gap)
	case s.held == nil:
		s.held = &gapLock{tx: tx, table: s.p.table, cols: s.sr.key, ranges: []valRange{gap}, clustered: s.x.clustered(s.p.table, s.sr)}
		tx.addGap(s.held)
	case !sameGap(s.held.ranges[0], gap):
		s.held.ranges[0] = gap
		tx.gapChanged(s.held)
	}
}

// start is the gap of the range the scan is in without its end. It starts at
// the nearest entry below the range, or at the entry a closed range of the
// clustered index starts at.
func (s *scan) start() valRange {
	rows, rg := s.entries(), s.steps[s.at][0]
	if s.below != nil {
		return *s.below
	}
	var out valRange
	for _, r := range rows {
		v := keyOf(r, s.sr.key)
		if rg.contains(v) && !s.x.closedStart(s.p.table, s.sr, rg, r) || !rg.contains(v) && (!rg.hasLo || greater(v, rg.lo)) {
			continue
		}
		if !out.hasLo || greater(v, out.lo) {
			out.lo, out.hasLo, out.loOpen = v, true, true
		}
	}
	s.below = &out
	return out
}

// sameGap reports whether two gaps of one index run between the same keys.
func sameGap(a, b valRange) bool {
	same := func(aHas, bHas bool, a, b any) bool {
		if !aHas || !bHas {
			return aHas == bHas
		}
		c, ok := boundCompare(a, b)
		return ok && c == 0
	}
	return same(a.hasLo, b.hasLo, a.lo, b.lo) && same(a.hasHi, b.hasHi, a.hi, b.hi)
}

// lockGaps takes the gap locks of the ranges read. A gap lock never waits.
func (s *scan) lockGaps() {
	if len(s.gaps) == 0 {
		return
	}
	s.x.tx.addGap(&gapLock{tx: s.x.tx, table: s.p.table, cols: s.sr.key, ranges: s.gaps, clustered: s.x.clustered(s.p.table, s.sr)})
	s.gaps = nil
}
