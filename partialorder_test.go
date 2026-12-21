package detest

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/k1LoW/detest/db/postgres"
)

// PartialOrder applies to a single worker exploring the tree depth first,
// and is refused with what would split or randomize the exploration.
func TestPartialOrderRefusals(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		opts  []Option
		wants string
	}{
		{"workers", []Option{PartialOrder(), Workers(2)}, "single worker"},
		{"random", []Option{PartialOrder(), Random(1)}, "Random"},
		{"prioritized", []Option{PartialOrder(), Prioritized(1, 2)}, "Random"},
		{"shard", []Option{PartialOrder(), Shard(0, 2, 3)}, "Shard"},
		{"maxspins", []Option{PartialOrder(), MaxSpins(3)}, "MaxSpins"},
	} {
		err := partialOrderRefusal(c.opts)
		if err == nil || !strings.Contains(err.Error(), c.wants) {
			t.Errorf("%s: got %v, want an error naming %q", c.name, err, c.wants)
		}
	}
	for _, opts := range [][]Option{
		{PartialOrder()},
		{PartialOrder(), Workers(1), MaxSpins(100), MaxPreemptions(2)},
		{Workers(2), Random(1)},
	} {
		if err := partialOrderRefusal(opts); err != nil {
			t.Errorf("%v refused: %v", opts, err)
		}
	}
}

// The report says the option was on, as the result rests on its assumption.
func TestPartialOrderReported(t *testing.T) {
	t.Parallel()
	const assumption = "PartialOrder (assumes no state shared outside detest)"
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) { counterModel(s, true) }, []Option{PartialOrder()}, nil, 0)
	if res.Violated || !strings.Contains(res.report(), assumption) {
		t.Fatalf("got %s", res.report())
	}
	// Through Explore's path, whose merge of the workers' results must
	// carry it, for a violation too.
	res, _ = explore(t, func(t *testing.T, s *Sim) { counterModel(s, true) }, []Option{PartialOrder()})
	if res.Violated || !strings.Contains(res.report(), assumption) {
		t.Fatalf("got %s", res.report())
	}
	res, _ = explore(t, func(t *testing.T, s *Sim) { counterModel(s, false) }, []Option{PartialOrder()})
	if !res.Violated || !strings.Contains(res.report(), assumption) {
		t.Fatalf("got %s", res.report())
	}
}

// exploreAll keeps an exploration going past violations, for the oracle.
func exploreAll() Option { return func(s *Sim) { s.exploreAll = true } }

// outcome is what a run reached: the committed rows, queues and dropped
// messages at its end, each process's history, and the verdict. The
// reduction must reach every one the full tree reaches.
type outcome struct {
	state   string
	locals  map[string]int // "<type>:<hash of the process's steps>" -> how many processes
	verdict string
	picks   string
}

var procNumber = regexp.MustCompile(`#\d+`)

func outcomeOf(r *run, v *violation) outcome {
	s := r.s
	var lines []string
	for _, db := range s.dbs {
		for t, rows := range db.committed {
			for k, row := range rows {
				cols := make([]string, 0, len(row))
				// Generated uuids and times are the simulation's own, drawn
				// from counters and the clock, so two runs that give them out
				// in another order differ, and the raw values tell.
				for c, val := range row {
					cols = append(cols, fmt.Sprintf("%s=%v", c, val))
				}
				sort.Strings(cols)
				lines = append(lines, db.name+"/"+t+"/"+k+"/"+strings.Join(cols, ","))
			}
		}
	}
	for _, q := range s.queues {
		for _, m := range q.msgs {
			lines = append(lines, "queue/"+q.name+"/"+fmt.Sprint(m.msg))
		}
		for _, m := range q.dropped {
			lines = append(lines, "dropped/"+q.name+"/"+fmt.Sprint(m))
		}
	}
	sort.Strings(lines)
	o := outcome{state: strings.Join(lines, "\n"), locals: map[string]int{}}
	// Each process's steps and what it touched. Waits are the scheduler's,
	// not something the process sees.
	hashes := map[string]uint64{}
	for _, e := range r.dep().events {
		if e.proc == "-" {
			continue
		}
		h, ok := hashes[e.proc]
		if !ok {
			h = fnvOffset
		}
		h = hashString(h, e.kind)
		h = hashInt(h, int64(e.op)) //nolint:gosec // a hash, reinterpreted bit for bit
		for _, c := range e.choices {
			h = hashInt(h, int64(c))
		}
		var acc []string
		for res, w := range e.acc {
			// depAll is the reduction's own mark on a step whose order it
			// must keep, such as one that ends the run or keeps a spinner
			// out, put on the step as the run goes, not something the
			// process touched. Hashed, two runs that differ only in where
			// the mark fell would read as two histories.
			if res == "waits" || res == depAll {
				continue
			}
			acc = append(acc, fmt.Sprintf("%s=%v", res, w))
		}
		sort.Strings(acc)
		for _, a := range acc {
			h = hashString(h, a)
		}
		hashes[e.proc] = h
	}
	// What each process returned is part of its history too: a handler
	// that failed and one that succeeded with the same steps differ. Only a
	// process that returned within the run is asked: one the run left
	// parked, or crashed, sets its error while it unwinds after the run,
	// at a time the schedule does not decide.
	for _, p := range r.procs {
		h, ok := hashes[p.name]
		if !ok {
			h = fnvOffset
		}
		if p.state == stateDone && !p.killed && p.err != nil {
			h = hashString(h, procNumber.ReplaceAllString(p.err.Error(), "#"))
		}
		hashes[p.name] = h
	}
	// A multiset: two processes of one type with one history are two.
	for p, h := range hashes {
		o.locals[fmt.Sprintf("%s:%x", procNumber.ReplaceAllString(p, ""), h)]++
	}
	if v != nil {
		msg := v.err.Error()
		if pp, ok := errors.AsType[*procPanic](v.err); ok {
			msg = fmt.Sprintf("%s: %T %v", pp.proc, pp.value, pp.value)
		}
		o.verdict = v.kind + ":" + procNumber.ReplaceAllString(msg, "#")
	}
	var b strings.Builder
	for _, c := range r.choices {
		fmt.Fprintf(&b, "%d.", c.picked)
	}
	o.picks = b.String()
	return o
}

// outcomes explores model once, whole tree, and returns every run's outcome
// and the exploration's result.
func outcomes(t *testing.T, model func(t *testing.T, s *Sim), opts ...Option) ([]outcome, *result) {
	t.Helper()
	var out []outcome
	var reduced []bool
	opts = append(opts, exploreAll(), func(s *Sim) {
		s.depObserve = func(r *run, v *violation) {
			out = append(out, outcomeOf(r, v))
			reduced = append(reduced, r.reduced)
		}
	})
	res, _ := exploreBubble(t, model, opts, nil, 0)
	if res.Fatal != nil {
		t.Fatal(res.Fatal)
	}
	if res.unreduced != "" {
		// The runs made under the reduction before it was dropped are no
		// runs of the exploration that reports, which starts over.
		var kept []outcome
		for i, o := range out {
			if !reduced[i] {
				kept = append(kept, o)
			}
		}
		out = kept
	}
	if !res.Complete && !res.Violated {
		t.Fatalf("the exploration did not finish: %s", res.report())
	}
	return out, res
}

// key is what a run's outcome amounts to: its final state, its verdict and
// the history of each process, together. Two runs that reorder independent
// steps only share all three, so a reduction that keeps one run of each
// class keeps every key the full tree reaches.
func (o outcome) key() string {
	locals := make([]string, 0, len(o.locals))
	for l, n := range o.locals {
		locals = append(locals, fmt.Sprintf("%s*%d", l, n))
	}
	sort.Strings(locals)
	return o.state + "|" + o.verdict + "|" + strings.Join(locals, ",")
}

// checkReduction explores model with and without PartialOrder and fails
// the test if the reduction misses an outcome the full tree reaches: a
// final state, a verdict and a set of process histories that some run
// reaches together. model is called once per exploration and must declare
// the same simulation both times: a uuid drawn at declaration would make
// the two trees differ.
func checkReduction(t *testing.T, name string, model func(t *testing.T, s *Sim), opts ...Option) {
	t.Helper()
	full, fullRes := outcomes(t, model, opts...)
	reduced, reducedRes := outcomes(t, model, append(slices.Clone(opts), PartialOrder())...)
	// A Sometimes condition is checked after every step, so a state the
	// reduction skips on the way to the same end shows up here.
	for _, u := range reducedRes.Unreached {
		if !slices.Contains(fullRes.Unreached, u) {
			t.Errorf("%s: the reduction never meets the Sometimes condition %q, which the full tree meets", name, u)
		}
	}
	keys := map[string]bool{}
	for _, o := range reduced {
		keys[o.key()] = true
	}
	missing := 0
	for _, o := range full {
		if !keys[o.key()] {
			missing++
			if missing <= 3 {
				t.Errorf("%s: the reduction misses the outcome of the run %s, verdict %q, histories %v, state:\n%s", name, o.picks, o.verdict, slices.Sorted(maps.Keys(o.locals)), o.state)
			}
		}
	}
	t.Logf("%s: %d runs, %d under PartialOrder", name, len(full), len(reduced))
	if missing > 0 {
		t.Errorf("%s: %d outcomes missed", name, missing)
	}
	if len(reduced) > len(full) {
		t.Errorf("%s: the reduction explored more runs than the full tree", name)
	}
}

// chooseBranchesModel: a step whose data choice, under label, decides the
// table it writes, so that one branch touches what the other does not, and
// a sibling reading only the second branch's table must wake it. With late,
// the sibling first makes a choice of its own that only makes it read the
// first branch's table, so that a run past both choices pushes the sibling
// before the second branch has run.
func chooseBranchesModel(label string, late bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		for _, tbl := range []string{"r0", "r1", "r2"} {
			mustExec(t, db, "CREATE TABLE "+tbl+" (id int PRIMARY KEY)")
		}
		ext := s.External("svc", Failures())
		var seenR2, seenR1, seenR0, c int
		s.Seed(func() { seenR2, seenR1, seenR0, c = 0, 0, 0, 0 })
		s.Manual("p0", 1, func(p *Proc) error {
			if _, err := db.ExecContext(p.Context(), `INSERT INTO r2 VALUES (1)`); err != nil {
				return err
			}
			return ext.Call(p, store, "b", func(tx *Tx) error {
				if p.Choose(label, 2) == 0 {
					return tx.Insert("r0", Row{"id": 1})
				}
				return tx.Insert("r1", Row{"id": 1})
			})
		})
		s.Manual("p1", 1, func(p *Proc) error {
			_ = db.QueryRowContext(p.Context(), `SELECT id FROM r2 WHERE id = 1`).Scan(&seenR2)
			if late {
				if c = p.Choose("c", 2); c == 1 {
					_ = db.QueryRowContext(p.Context(), `SELECT id FROM r0 WHERE id = 1`).Scan(&seenR0)
				}
			}
			_ = db.QueryRowContext(p.Context(), `SELECT id FROM r1 WHERE id = 1`).Scan(&seenR1)
			return nil
		})
		s.AtQuiescence(func(st *State) error {
			if seenR2 == 1 && c == 0 && seenR1 == 0 && len(st.Rows(store, "r1")) == 1 {
				return errors.New("p1 saw r2=1, r1=0 before r1=1")
			}
			return nil
		})
	}
}

// compensatingModel: b compensates when its INSERT fails, which it never
// does in a run that goes to its end. Under PartialOrder a run can end with
// b parked at the INSERT, which then fails with errRunOver, and b chooses,
// through p.Choose with choose or else an external call's outcome, after
// the run has ended. pad choices of one option before it move that choice
// past the run's last.
func compensatingModel(choose bool, pad int) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE ins (k int PRIMARY KEY)`)
		svc := s.External("svc", Failures())
		refund := s.External("refund")
		s.Manual("a", 1, func(p *Proc) error {
			if _, err := db.ExecContext(p.Context(), `INSERT INTO ins VALUES (1)`); err != nil {
				return err
			}
			if p.Choose("also", 2) == 1 {
				return svc.Call(p, store, "q", func(tx *Tx) error {
					return tx.Insert("ins", Row{"k": 22 + p.Choose("q", 2)})
				})
			}
			return nil
		})
		s.Manual("b", 1, func(p *Proc) error {
			for range pad {
				p.Choose("pad", 1)
			}
			if err := svc.Call(p, store, "e", func(tx *Tx) error { return tx.Insert("ins", Row{"k": 10}) }); err != nil {
				return err
			}
			_, err := db.ExecContext(p.Context(), `INSERT INTO ins VALUES (0)`)
			if err != nil {
				if choose {
					p.Choose("c", 2)
				} else {
					_ = refund.Call(p, store, "refund", func(tx *Tx) error { return nil })
				}
			}
			return err
		})
	}
}

func droppedModel(t *testing.T, s *Sim) {
	q := s.Queue("events", Losses(1))
	s.Seed(func() {
		q.SeedMsg(Msg{"id": "e1"})
		q.SeedMsg(Msg{"id": "e2"})
	})
	var attempts map[string]int
	inFlight, handled := 0, 0
	s.Seed(func() { attempts, inFlight, handled = map[string]int{}, 0, 0 })
	s.OnMessage("consumer", q, func(p *Proc, msg Msg) error {
		inFlight++
		defer func() { inFlight-- }()
		id := msg.Str("id")
		attempts[id]++
		if attempts[id] == 1 {
			return errors.New("boom")
		}
		handled++
		return nil
	})
	s.Always(func(st *State) error {
		if d := st.Dropped(q); len(d) != 0 {
			return fmt.Errorf("dropped %v", d)
		}
		return nil
	})
	s.Sometimes("a message lost", func(st *State) bool {
		return inFlight == 0 && len(st.Queue(q)) == 0 && handled < 2
	})
}

// duplicatesModel: a message delivered twice, whose copies may be
// duplicated again and are put back when their handling fails, so that
// several copies with one id are queued at once.
func duplicatesModel(t *testing.T, s *Sim) {
	q := s.Queue("events", Duplicates(2))
	s.Seed(func() { q.SeedMsg(Msg{"id": "e1"}) })
	var attempts int
	s.Seed(func() { attempts = 0 })
	s.OnMessage("consumer", q, func(p *Proc, msg Msg) error {
		attempts++
		if attempts%2 == 1 {
			return errors.New("boom")
		}
		return nil
	})
}

// viewModel: a reader selects through a view of the table a writer
// updates, and keeps what it read, so the view's query must count as a
// read of the table.
func viewModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, "CREATE TABLE t (id int PRIMARY KEY, n int NOT NULL)")
	mustExec(t, db, "CREATE VIEW v AS SELECT id, n FROM t")
	mustExec(t, db, "CREATE TABLE seen (who text PRIMARY KEY, n int NOT NULL)")
	s.Seed(func() { mustExec(t, db, "INSERT INTO t VALUES (1, 0)") })
	s.Manual("reader", 1, func(p *Proc) error {
		var n int
		if err := db.QueryRowContext(p.Context(), "SELECT n FROM v WHERE id = 1").Scan(&n); err != nil {
			return err
		}
		_, err := db.ExecContext(p.Context(), "INSERT INTO seen VALUES ('reader', $1)", n)
		return err
	})
	s.Manual("writer", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), "UPDATE t SET n = 1 WHERE id = 1")
		return err
	})
}

// limitModel: readers under LIMIT, one by the key and one over a range,
// keep what they read while a writer updates the rows, so a LIMIT must
// leave the rows the WHERE matches recorded, and no more.
func limitModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, "CREATE TABLE t (id int PRIMARY KEY, n int NOT NULL)")
	mustExec(t, db, "CREATE TABLE seen (who text PRIMARY KEY, v int NOT NULL)")
	s.Seed(func() { mustExec(t, db, "INSERT INTO t VALUES (1, 0), (2, 0)") })
	s.Manual("point", 1, func(p *Proc) error {
		var n int
		if err := db.QueryRowContext(p.Context(), "SELECT n FROM t WHERE id = 1 ORDER BY id LIMIT 1").Scan(&n); err != nil {
			return err
		}
		_, err := db.ExecContext(p.Context(), "INSERT INTO seen VALUES ('point', $1)", n)
		return err
	})
	s.Manual("range", 1, func(p *Proc) error {
		var id int
		if err := db.QueryRowContext(p.Context(), "SELECT id FROM t WHERE n = 0 ORDER BY id DESC LIMIT 1 OFFSET 0").Scan(&id); err != nil {
			id = -1
		}
		_, err := db.ExecContext(p.Context(), "INSERT INTO seen VALUES ('range', $1)", id)
		return err
	})
	s.Manual("writer", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), "UPDATE t SET n = 1 WHERE id = 2")
		return err
	})
}

// insertSelectModel: an INSERT ... SELECT copies rows a writer updates
// and a reader reads back, so it must read the query's table and write
// its target.
func insertSelectModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, "CREATE TABLE src (id int PRIMARY KEY, n int NOT NULL)")
	mustExec(t, db, "CREATE TABLE dst (id int PRIMARY KEY, n int NOT NULL)")
	mustExec(t, db, "CREATE TABLE seen (who text PRIMARY KEY, v int NOT NULL)")
	s.Seed(func() { mustExec(t, db, "INSERT INTO src VALUES (1, 0)") })
	s.Manual("copier", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), "INSERT INTO dst (id, n) SELECT id, n FROM src WHERE id = 1")
		return err
	})
	s.Manual("writer", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), "UPDATE src SET n = 1 WHERE id = 1")
		return err
	})
	s.Manual("reader", 1, func(p *Proc) error {
		var n int
		if err := db.QueryRowContext(p.Context(), "SELECT n FROM dst WHERE id = 1").Scan(&n); err != nil {
			n = -1
		}
		_, err := db.ExecContext(p.Context(), "INSERT INTO seen VALUES ('reader', $1)", n)
		return err
	})
}

// subqueryModel: an update, a delete and an insert read a gate table
// through a subquery in WHERE or in VALUES while a writer opens the gate,
// so the subquery must count as a read of the gate.
func subqueryModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, "CREATE TABLE gate (id int PRIMARY KEY, open boolean NOT NULL, n int NOT NULL)")
	mustExec(t, db, "CREATE TABLE t (id int PRIMARY KEY, n int NOT NULL)")
	mustExec(t, db, "CREATE TABLE copied (id int PRIMARY KEY, n int NOT NULL)")
	s.Seed(func() { mustExec(t, db, "INSERT INTO gate VALUES (1, false, 0); INSERT INTO t VALUES (1, 0), (2, 0)") })
	s.Manual("gated", 1, func(p *Proc) error {
		if _, err := db.ExecContext(p.Context(), "UPDATE t SET n = 1 WHERE id = 1 AND EXISTS (SELECT 1 FROM gate WHERE open)"); err != nil {
			return err
		}
		if _, err := db.ExecContext(p.Context(), "DELETE FROM t WHERE id = 2 AND EXISTS (SELECT 1 FROM gate WHERE open)"); err != nil {
			return err
		}
		_, err := db.ExecContext(p.Context(), "INSERT INTO copied VALUES (1, (SELECT n FROM gate WHERE id = 1))")
		return err
	})
	s.Manual("opener", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), "UPDATE gate SET open = true, n = 1 WHERE id = 1")
		return err
	})
}

// lastIDModel: two readers start once an insert left LAST_INSERT_ID on a
// connection of an uncapped pool, and their starts, where each takes the
// connection its SELECT runs on, decide which of them reads the id.
func lastIDModel(t *testing.T, s *Sim) {
	db, store := s.DB("app", mysqlBin())
	mustExec(t, db, "CREATE TABLE ai (id INT AUTO_INCREMENT PRIMARY KEY, v INT)")
	mustExec(t, db, "CREATE TABLE seen (who VARCHAR(8) PRIMARY KEY, v BIGINT NOT NULL)")
	s.Manual("inserter", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), "INSERT INTO ai (v) VALUES (1)")
		return err
	})
	inserted := func(st *State) bool { return len(st.Rows(store, "ai")) > 0 }
	for _, who := range []string{"r1", "r2"} {
		s.Manual(who, 1, func(p *Proc) error {
			var id int64
			if err := db.QueryRowContext(p.Context(), "SELECT LAST_INSERT_ID()").Scan(&id); err != nil {
				return err
			}
			_, err := db.ExecContext(p.Context(), "INSERT INTO seen VALUES (?, ?)", who, id)
			return err
		}, After(inserted))
	}
}

func crashTxModel(t *testing.T, s *Sim) {
	_, store := s.DB("app", postgres.New())
	s.Seed(func() { store.SeedRow("counters", Row{"id": "a", "n": int64(0)}) })
	var shared *Tx
	s.Seed(func() { shared = nil })
	s.Manual("z", 1, func(p *Proc) error {
		return store.Tx(p, func(tx *Tx) error {
			if _, _, err := tx.GetForUpdate("counters", "a"); err != nil {
				return err
			}
			p.Step("hold the row")
			return nil
		})
	})
	s.Manual("x", 1, func(p *Proc) error {
		return store.Tx(p, func(tx *Tx) error {
			shared = tx
			p.Step("hand it over")
			tx.Get("counters", "a")
			return nil
		})
	})
	s.Manual("y", 1, func(p *Proc) error {
		_, _, _ = shared.GetForUpdate("counters", "a")
		return nil
	}, After(func(*State) bool { return shared != nil }))
}

// fkParentModel: a child insert through the hand-written API succeeds or
// fails by whether the parent was inserted before it.
func fkParentModel(t *testing.T, s *Sim) {
	db, store := s.DB("app", postgres.New())
	mustExec(t, db, "CREATE TABLE parent (id text PRIMARY KEY)")
	mustExec(t, db, "CREATE TABLE child (id text PRIMARY KEY, pid text NOT NULL REFERENCES parent(id))")
	mustExec(t, db, "CREATE TABLE refused (who text PRIMARY KEY)")
	s.Manual("a", 1, func(p *Proc) error {
		err := store.Tx(p, func(tx *Tx) error { return tx.Insert("child", Row{"id": "c1", "pid": "p1"}) })
		if err != nil {
			return store.Tx(p, func(tx *Tx) error { return tx.Insert("refused", Row{"who": "b"}) })
		}
		return nil
	})
	s.Manual("b", 1, func(p *Proc) error {
		return store.Tx(p, func(tx *Tx) error { return tx.Insert("parent", Row{"id": "p1"}) })
	})
}

// uniqueModel declares a table with a unique column holding (1, 'a') and a
// table the processes record what they were refused in, and returns run,
// which runs stmts in a transaction and records who was refused. A
// statement prefixed with "?" is expected to fail, and the transaction goes
// on after it.
func uniqueModel(t *testing.T, s *Sim) (run func(p *Proc, who string, stmts ...string) error) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, "CREATE TABLE s (id int PRIMARY KEY, tag text UNIQUE)")
	mustExec(t, db, "CREATE TABLE refused (who text PRIMARY KEY, code text NOT NULL)")
	s.Seed(func() { mustExec(t, db, "INSERT INTO s VALUES (1, 'a')") })
	return func(p *Proc, who string, stmts ...string) error {
		tx, err := db.BeginTx(p.Context(), nil)
		if err != nil {
			return err
		}
		for _, stmt := range stmts {
			expected, ok := strings.CutPrefix(stmt, "?")
			if _, err := tx.ExecContext(p.Context(), expected); err != nil && !ok {
				_ = tx.Rollback()
				var dbErr *DBError
				if !errors.As(err, &dbErr) {
					return err
				}
				_, err = db.ExecContext(p.Context(), "INSERT INTO refused (who, code) VALUES ($1, $2)", who, dbErr.Code)
				return err
			}
		}
		return tx.Commit()
	}
}

// uniqueLockerModel: a duplicate check does not wait for a transaction that
// only locked the row, which then inserts a key the checking one wrote.
func uniqueLockerModel(t *testing.T, s *Sim) {
	run := uniqueModel(t, s)
	s.Manual("locker", 1, func(p *Proc) error {
		return run(p, "locker", "SELECT id FROM s WHERE id = 1 FOR UPDATE", "INSERT INTO s VALUES (2, 'b')")
	})
	s.Manual("inserter", 1, func(p *Proc) error {
		return run(p, "inserter", "INSERT INTO s VALUES (2, 'c')", "INSERT INTO s VALUES (1, 'z') ON CONFLICT DO NOTHING", "INSERT INTO s VALUES (3, 'a')")
	})
}

// uniqueAwayModel: an insert of a unique value another transaction changes
// away waits for it, and takes the value once it commits.
func uniqueAwayModel(t *testing.T, s *Sim) {
	run := uniqueModel(t, s)
	s.Manual("changer", 1, func(p *Proc) error {
		return run(p, "changer", "UPDATE s SET tag = 'b' WHERE id = 1", "DELETE FROM s WHERE id = 1")
	})
	s.Manual("inserter", 1, func(p *Proc) error {
		return run(p, "inserter", "INSERT INTO s VALUES (2, 'a')")
	})
}

// uniqueSavepointModel: an insert waiting for the writer of a value is woken
// when the write is rolled back to a savepoint, or fails inside one, while
// the writer keeps the row's lock it took before the savepoint.
func uniqueSavepointModel(abort bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		run := uniqueModel(t, s)
		s.Manual("changer", 1, func(p *Proc) error {
			stmts := []string{"SELECT id FROM s WHERE id = 1 FOR UPDATE", "SAVEPOINT sp", "UPDATE s SET tag = 'b' WHERE id = 1"}
			if abort {
				stmts = append(stmts, "?SELECT 1 / 0")
			}
			return run(p, "changer", append(stmts, "ROLLBACK TO SAVEPOINT sp", "UPDATE s SET tag = 'c' WHERE id = 1")...)
		})
		s.Manual("inserter", 1, func(p *Proc) error {
			return run(p, "inserter", "INSERT INTO s VALUES (2, 'a')")
		})
	}
}

// fkDeferredModel: a deferred foreign key is checked at the commit, and
// the parent is inserted by a consumer the child's inserter signals once
// its row is in, so the parent lands before the commit or after it, and
// only the check at the commit tells the two apart.
func fkDeferredModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, "CREATE TABLE parent (id text PRIMARY KEY)")
	mustExec(t, db, "CREATE TABLE child (id text PRIMARY KEY, pid text NOT NULL REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)")
	mustExec(t, db, "CREATE TABLE refused (who text PRIMARY KEY)")
	q := s.Queue("parents")
	s.Manual("a", 1, func(p *Proc) error {
		tx, err := db.BeginTx(p.Context(), nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(p.Context(), "INSERT INTO child (id, pid) VALUES ('c1', 'p1')"); err != nil {
			_ = tx.Rollback()
			return err
		}
		q.Enqueue(p, Msg{"id": "p1"})
		if err := tx.Commit(); err != nil {
			_, err = db.ExecContext(p.Context(), "INSERT INTO refused (who) VALUES ('a')")
			return err
		}
		return nil
	})
	s.OnMessage("b", q, func(p *Proc, msg Msg) error {
		_, err := db.ExecContext(p.Context(), "INSERT INTO parent (id) VALUES ($1)", msg.Str("id"))
		return err
	})
}

func poolWaitModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	db.SetMaxOpenConns(1)
	mustExec(t, db, `CREATE TABLE commits (seq serial PRIMARY KEY, buyer text NOT NULL)`)
	s.Manual("alice", 1, func(p *Proc) error {
		tx, err := db.BeginTx(p.Context(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		p.Step("in the transaction")
		return tx.Commit()
	})
	s.Manual("bob", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), `SELECT 1`)
		return err
	}, After(func(*State) bool { return true }))
}

func sessionStateModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", mysqlBin())
	db.SetMaxOpenConns(1)
	mustExec(t, db, "CREATE TABLE ai (id INT AUTO_INCREMENT PRIMARY KEY, v INT)")
	s.Manual("inserter", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), "INSERT INTO ai (v) VALUES (1)")
		return err
	})
	s.Manual("reader", 1, func(p *Proc) error {
		var id int64
		return db.QueryRowContext(p.Context(), "SELECT LAST_INSERT_ID()").Scan(&id)
	})
}

// contendedModel is shaped like a service handler: each of two processes
// reads its own rows, then takes the shared row for update, writes it and
// commits, so that under a preemption bound the interleavings to skip are
// the ones that only reorder the independent reads.
func contendedModel(t *testing.T, s *Sim) {
	db, store := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE shared (id int PRIMARY KEY, n int)`)
	mustExec(t, db, `CREATE TABLE own (id text PRIMARY KEY, v int)`)
	s.Seed(func() {
		mustExec(t, db, `INSERT INTO shared VALUES (1, 0)`)
		mustExec(t, db, `INSERT INTO own VALUES ('a', 0), ('b', 0)`)
	})
	for _, name := range []string{"a", "b"} {
		s.Manual(name, 1, func(p *Proc) error {
			ctx := p.Context()
			var v, n int
			if err := db.QueryRowContext(ctx, `SELECT v FROM own WHERE id = $1`, name).Scan(&v); err != nil {
				return err
			}
			if err := db.QueryRowContext(ctx, `SELECT n FROM shared WHERE id = 1`).Scan(&n); err != nil {
				return err
			}
			if _, err := db.ExecContext(ctx, `UPDATE own SET v = $1 WHERE id = $2`, n+1, name); err != nil {
				return err
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if err := tx.QueryRowContext(ctx, `SELECT n FROM shared WHERE id = 1 FOR UPDATE`).Scan(&n); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE shared SET n = $1 WHERE id = 1`, n+1); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE own SET v = v + 10 WHERE id = $1`, name); err != nil {
				return err
			}
			return tx.Commit()
		})
	}
	s.AtQuiescence(func(st *State) error {
		if n := len(st.Rows(store, "shared")); n != 1 {
			return fmt.Errorf("%d shared rows", n)
		}
		return nil
	})
}

// crossRUnlockModel: one process read-locks and another releases that read
// lock, as sync.RWMutex lets a goroutine release one it did not take, so
// that the release panics when it runs first and the two must not commute.
func crossRUnlockModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE t1 (id int PRIMARY KEY)`)
	rw := s.RWMutex("rw")
	s.Manual("locker", 1, func(p *Proc) error {
		rw.RLock()
		return nil
	})
	s.Manual("releaser", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), `INSERT INTO t1 VALUES (1)`)
		rw.RUnlock()
		return err
	})
}

// mutexWakeModel: three processes take one mutex in turn, so that each
// one that waits takes it in the step its holder's unlock wakes it in.
func mutexWakeModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, v text)`)
	s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, '')`) })
	mu := s.Mutex("mu")
	for _, n := range []string{"a", "b", "c"} {
		s.Manual(n, 1, func(p *Proc) error {
			mu.Lock()
			defer mu.Unlock()
			_, err := db.ExecContext(p.Context(), `UPDATE c SET v = v || $1 WHERE id = 1`, n)
			return err
		})
	}
}

// rwWritersModel: a reader and two writers take one RWMutex in turn, so
// that a writer that waits takes it in the step a release wakes it in.
func rwWritersModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, v text)`)
	s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, '')`) })
	rw := s.RWMutex("rw")
	s.Manual("reader", 1, func(p *Proc) error {
		rw.RLock()
		defer rw.RUnlock()
		var v string
		return db.QueryRowContext(p.Context(), `SELECT v FROM c WHERE id = 1`).Scan(&v)
	})
	for _, n := range []string{"a", "b"} {
		s.Manual(n, 1, func(p *Proc) error {
			rw.Lock()
			defer rw.Unlock()
			_, err := db.ExecContext(p.Context(), `UPDATE c SET v = v || $1 WHERE id = 1`, n)
			return err
		})
	}
}

// wokenRLockModel: a reader waits behind a writer, and a process the writer
// spawns after unlocking releases a read lock it did not take, so that the
// release panics unless the reader's woken step has taken the lock first.
func wokenRLockModel(t *testing.T, s *Sim) {
	db, store := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE held (id int PRIMARY KEY)`)
	mustExec(t, db, `CREATE TABLE done (id int PRIMARY KEY)`)
	rw := s.RWMutex("rw")
	s.Manual("writer", 1, func(p *Proc) error {
		rw.Lock()
		if _, err := db.ExecContext(p.Context(), `INSERT INTO held VALUES (1)`); err != nil {
			return err
		}
		p.WaitUntil(p.Now() + 1)
		rw.Unlock()
		p.Spawn("releaser", func(p *Proc) error {
			_, err := db.ExecContext(p.Context(), `INSERT INTO done VALUES (1)`)
			rw.RUnlock()
			return err
		})
		return nil
	})
	s.Manual("reader", 1, func(p *Proc) error {
		rw.RLock()
		return nil
	}, After(func(st *State) bool { return len(st.Rows(store, "held")) == 1 }))
}

// unrelatedStartModel: a process panics unlocking a mutex no one holds
// unless another process locked it first, beside a process touching
// nothing the two touch, so that with lazy starts the panic ends runs where
// the unrelated process has started and runs where it has not.
func unrelatedStartModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE t1 (id text PRIMARY KEY)`)
	mu := s.Mutex("mu")
	s.Manual("locker", 1, func(p *Proc) error {
		mu.Lock()
		_, err := db.ExecContext(p.Context(), `INSERT INTO t1 VALUES ('locker')`)
		return err
	})
	s.Manual("other", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), `INSERT INTO t1 VALUES ('other')`)
		return err
	})
	s.Manual("unlocker", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), `INSERT INTO t1 VALUES ('unlocker')`)
		mu.Unlock()
		return err
	})
}

// alwaysEndModel: an Always invariant breaks once "bad" writes before
// "guard" does, beside a process reading a table neither touches, so that
// the violation ends runs with the reader at every point.
func alwaysEndModel(lazy bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE g (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE b (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE u (id int PRIMARY KEY)`)
		s.Manual("guard", 1, func(p *Proc) error {
			_, err := db.ExecContext(p.Context(), `INSERT INTO g VALUES (1)`)
			return err
		})
		reads := 2
		if lazy {
			reads = 1
		}
		s.Manual("other", 1, func(p *Proc) error {
			for i := range reads {
				var id int
				_ = db.QueryRowContext(p.Context(), `SELECT id FROM u WHERE id = $1`, i).Scan(&id)
			}
			return nil
		})
		s.Manual("bad", 1, func(p *Proc) error {
			var id int
			_ = db.QueryRowContext(p.Context(), `SELECT id FROM b WHERE id = 7`).Scan(&id)
			_, err := db.ExecContext(p.Context(), `INSERT INTO b VALUES (1)`)
			return err
		})
		s.Always(func(st *State) error {
			if len(st.Rows(store, "b")) == 1 && len(st.Rows(store, "g")) == 0 {
				return errors.New("b without g")
			}
			return nil
		})
	}
}

// eagerPanicModel: the second run of "x" panics in its eager start when
// the first ended before the clock moved, beside a process writing a table
// "x" does not touch, so that the panic ends runs with the writer at every
// point.
func eagerPanicModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE b (id int PRIMARY KEY)`)
	mustExec(t, db, `CREATE TABLE u (id int PRIMARY KEY)`)
	s.Manual("other", 1, func(p *Proc) error {
		for i := range 2 {
			if _, err := db.ExecContext(p.Context(), `INSERT INTO u VALUES ($1)`, i); err != nil {
				return err
			}
		}
		return nil
	})
	s.Manual("x", 2, func(p *Proc) error {
		if strings.HasSuffix(p.Name(), "#2") {
			if p.Now() == 0 {
				panic("started at instant 0")
			}
			return nil
		}
		var id int
		_ = db.QueryRowContext(p.Context(), `SELECT id FROM b WHERE id = 7`).Scan(&id)
		if p.Choose("wait", 2) == 0 {
			p.WaitUntil(1)
		}
		_, _ = db.ExecContext(p.Context(), `INSERT INTO b VALUES (1)`)
		return nil
	})
}

// idleCutModel: a sweeper loop goes idle until MaxIdleTicks cuts the run,
// beside a writer it reads and a process taking a read lock nothing else
// takes, so that the cut ends runs with the reader at every point.
func idleCutModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE jobs (id int PRIMARY KEY, status text NOT NULL)`)
	rw := s.RWMutex("rw")
	s.Manual("writer", 1, func(p *Proc) error {
		for i := range 2 {
			if _, err := db.ExecContext(p.Context(), `INSERT INTO jobs VALUES ($1, 'done')`, i); err != nil {
				return err
			}
		}
		return nil
	})
	s.Manual("other", 1, func(p *Proc) error {
		for range 2 {
			rw.RLock()
			rw.RUnlock() //nolint:staticcheck // the lock and the unlock are steps touching nothing the others touch
		}
		return nil
	})
	s.Loop("sweeper", 4, func(p *Proc) error {
		var id int
		_ = db.QueryRowContext(p.Context(), `SELECT id FROM jobs WHERE id = 99`).Scan(&id)
		_ = db.QueryRowContext(p.Context(), `SELECT id FROM jobs WHERE status = 'todo'`).Scan(&id)
		return ErrIdle
	})
}

// crashWakeModel: two readers and a writer of a row under an RWMutex, so
// that the writer waits behind a reader, and a crash of that reader frees
// the lock and wakes the writer without a step of its own.
func crashWakeModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, v text)`)
	s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, '')`) })
	rw := s.RWMutex("rw")
	for i, n := range []string{"ra", "rb"} {
		s.Manual(n, 1, func(p *Proc) error {
			rw.RLock()
			defer rw.RUnlock()
			var v string
			if err := db.QueryRowContext(p.Context(), `SELECT v FROM c WHERE id = 1`).Scan(&v); err != nil {
				return err
			}
			_, err := db.ExecContext(p.Context(), `INSERT INTO c VALUES ($1, $2)`, 10+i, v)
			return err
		})
	}
	s.Manual("wa", 1, func(p *Proc) error {
		rw.Lock()
		defer rw.Unlock()
		_, err := db.ExecContext(p.Context(), `UPDATE c SET v = v || 'wa' WHERE id = 1`)
		return err
	})
}

// rowRetryModel: three transactions update two rows in opposite orders, so
// that a transaction woken from a row lock wait races another for the row
// as it retries.
func rowRetryModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, v text)`)
	s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, ''), (2, '')`) })
	for i, n := range []string{"a", "b", "c"} {
		first := min(i+1, 2)
		s.Manual(n, 1, func(p *Proc) error {
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			for _, row := range []int{first, 3 - first} {
				if _, err := tx.ExecContext(p.Context(), `UPDATE c SET v = v || $1 WHERE id = $2`, n, row); err != nil {
					_ = tx.Rollback()
					return err
				}
			}
			return tx.Commit()
		})
	}
}

// emptyStepModel: a process takes a step that touches nothing, such as an
// empty transaction, beside one that may panic, which ends the run and so
// leaves the step out when it comes first. With kind 0 the step is an
// empty transaction, with 1 a mutex taken inside one, with 2 a wait for the
// clock.
func emptyStepModel(kind int) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE t0 (id int PRIMARY KEY, v text)`)
		mu := s.Mutex("mu")
		s.Manual("a", 1, func(p *Proc) error {
			ctx := p.Context()
			var v string
			_ = db.QueryRowContext(ctx, `SELECT v FROM t0 WHERE id = 100`).Scan(&v)
			switch kind {
			case 0, 1:
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				if kind == 1 {
					mu.Lock()
					mu.Unlock() //nolint:staticcheck // a step that touches nothing is the point
				}
				if err := tx.Commit(); err != nil {
					return err
				}
			case 2:
				p.WaitUntil(p.Now() + 1)
			}
			_ = db.QueryRowContext(ctx, `SELECT v FROM t0 WHERE id = 102`).Scan(&v)
			return nil
		})
		s.Manual("b", 1, func(p *Proc) error {
			var v string
			_ = db.QueryRowContext(p.Context(), `SELECT v FROM t0 WHERE id = 101`).Scan(&v)
			_ = db.QueryRowContext(p.Context(), `SELECT v FROM t0 WHERE id = 103`).Scan(&v)
			if p.Choose("fail", 2) == 1 {
				panic("boom")
			}
			return nil
		})
	}
}

// podPanicModel: a pod waits on a channel for a goroutine it started and
// panics once the goroutine signals, which the scheduler finds as it settles
// before the next step. A reader depends on the goroutine's first write
// only, so the panic ends runs with the reader before and after its read.
func podPanicModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE a (id int PRIMARY KEY)`)
	mustExec(t, db, `CREATE TABLE w (id int PRIMARY KEY)`)
	mustExec(t, db, `CREATE TABLE u (id int PRIMARY KEY)`)
	s.Manual("pod", 1, func(p *Proc) error {
		ctx := p.Context()
		var id int
		_ = db.QueryRowContext(ctx, `SELECT id FROM w WHERE id = 7`).Scan(&id)
		done := make(chan struct{})
		go func() {
			_, _ = db.ExecContext(ctx, `INSERT INTO a VALUES (1)`)
			_, _ = db.ExecContext(ctx, `INSERT INTO a VALUES (2)`)
			close(done)
			_, _ = db.ExecContext(ctx, `INSERT INTO a VALUES (3)`)
		}()
		<-done
		panic("pod gave up")
	})
	s.Manual("other", 1, func(p *Proc) error {
		ctx := p.Context()
		var id int
		if err := db.QueryRowContext(ctx, `SELECT id FROM a WHERE id = 1`).Scan(&id); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `INSERT INTO u VALUES (1)`)
		return err
	})
}

// giveUpModel: a poller that gives up after limit polls, beside a worker
// that inserts the row it polls for and a queue whose consumer touches
// nothing the two touch. Past MaxSpins the poller is kept out, and the
// steps of the others restart its count, so a limit above MaxSpins is
// reached only in some orders of steps that share nothing with it.
func giveUpModel(limit int) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE done (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE gaveup (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE u (id int PRIMARY KEY)`)
		q := s.Queue("q")
		s.Seed(func() { q.SeedMsg(Msg{"id": "m"}) })
		s.OnMessage("cons", q, func(p *Proc, msg Msg) error {
			var id int
			_ = db.QueryRowContext(p.Context(), `SELECT id FROM u WHERE id = 5`).Scan(&id)
			return nil
		})
		s.Manual("poller", 1, func(p *Proc) error {
			for range limit {
				var id int
				err := db.QueryRowContext(p.Context(), `SELECT id FROM done WHERE id = 1`).Scan(&id)
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			_, err := db.ExecContext(p.Context(), `INSERT INTO gaveup VALUES (1)`)
			return err
		})
		s.Manual("worker", 1, func(p *Proc) error {
			var id int
			_ = db.QueryRowContext(p.Context(), `SELECT id FROM u WHERE id = 1`).Scan(&id)
			_, err := db.ExecContext(p.Context(), `INSERT INTO done VALUES (1)`)
			return err
		})
		s.AtQuiescence(func(st *State) error {
			if len(st.Rows(store, "gaveup")) > 0 {
				return errors.New("poller gave up")
			}
			return nil
		})
	}
}

// The reduction reaches every final state, process history and verdict the
// full tree reaches, on the models that found gaps in the dependence
// recording while PartialOrder was designed: a lost message disabling its
// delivery, a capped pool, session state, a shared transaction's connection,
// a backstop sweeper, a crash, and a lost commit, on a pool and on a held
// connection.
func TestPartialOrderReachesEveryOutcome(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		model func(t *testing.T, s *Sim)
		opts  []Option
	}{
		{"counter", func(t *testing.T, s *Sim) { counterModel(s, true) }, nil},
		{"lock", lockModel, []Option{MaxPreemptions(1)}},
		{"lock c=0", lockModel, []Option{MaxPreemptions(0)}},
		{"lock unbounded", lockModel, nil},
		{"contended c=2", contendedModel, []Option{MaxPreemptions(2)}},
		{"contended c=1", contendedModel, []Option{MaxPreemptions(1)}},
		{"order", orderModel(false), nil},
		{"backstop", orderModel(true), nil},
		{"dropped", droppedModel, nil},
		{"duplicates", duplicatesModel, []Option{MaxRedeliveries(1)}},
		{"view", viewModel, []Option{EagerStart(false)}},
		{"limit", limitModel, []Option{EagerStart(false)}},
		{"insert select", insertSelectModel, []Option{EagerStart(false)}},
		{"subquery", subqueryModel, []Option{EagerStart(false)}},
		{"last insert id", lastIDModel, []Option{EagerStart(false)}},
		{"crash tx", crashTxModel, []Option{MaxCrashes(1), MaxPreemptions(2)}},
		{"lost commit", contendedModel, []Option{MaxLostCommits(1), MaxPreemptions(1)}},
		{"lost commit pool", lostCommitPoolModel, []Option{MaxLostCommits(1), EagerStart(false)}},
		{"lost commit held conn", heldConnLostModel(false, false, nil), []Option{MaxLostCommits(1)}},
		{"lost commit held conn reader first", heldConnLostModel(true, false, nil), []Option{MaxLostCommits(1)}},
		{"lost commit held conn ping", heldConnLostModel(false, true, nil), []Option{MaxLostCommits(1)}},
		{"lost commit held conn ping first", heldConnLostModel(true, true, nil), []Option{MaxLostCommits(1)}},
		{"fk parent", fkParentModel, []Option{EagerStart(false)}},
		{"fk deferred", fkDeferredModel, []Option{EagerStart(false)}},
		{"pool wait", poolWaitModel, []Option{EagerStart(false)}},
		{"session state", sessionStateModel, []Option{EagerStart(false)}},
		{"unique locker", uniqueLockerModel, []Option{EagerStart(false)}},
		{"unique away", uniqueAwayModel, []Option{EagerStart(false)}},
		{"unique savepoint", uniqueSavepointModel(false), []Option{EagerStart(false)}},
		{"unique savepoint abort", uniqueSavepointModel(true), []Option{EagerStart(false)}},
		{"idle sweeper", idleSweeperModel, nil},
		{"idle sweeper both under the rule", idleSweeperModel, []Option{idleByReads()}},
		{"read-only idle sweeper both under the rule", readOnlyIdleSweeperModel, []Option{idleByReads()}},
		{"choose branches", chooseBranchesModel("b", false), []Option{MaxPreemptions(2)}},
		{"choose branches c=1", chooseBranchesModel("b", false), []Option{MaxPreemptions(1)}},
		{"choose branches unbounded", chooseBranchesModel("b", false), nil},
		{"choose branches iterative", chooseBranchesModel("b", false), []Option{MaxPreemptions(2), IterativeBounding()}},
		{"choose branches labeled step", chooseBranchesModel("step", false), []Option{MaxPreemptions(2)}},
		{"choose branches late sibling", chooseBranchesModel("b", true), nil},
		{"choose branches late sibling c=2", chooseBranchesModel("b", true), []Option{MaxPreemptions(2)}},
		{"choose branches late sibling iterative", chooseBranchesModel("b", true), []Option{MaxPreemptions(2), IterativeBounding()}},
		{"compensating with an outcome", compensatingModel(false, 0), nil},
		{"compensating with an outcome past a choice", compensatingModel(false, 1), nil},
		{"compensating with a choice", compensatingModel(true, 0), nil},
		{"compensating with a choice past a choice", compensatingModel(true, 1), nil},
		{"spawning idle sweeper", effectSweeperModel(true), nil},
		{"read-locking idle sweeper", effectSweeperModel(false), nil},
		{"cross runlock", crossRUnlockModel, []Option{MaxPreemptions(2)}},
		{"mutex wake", mutexWakeModel, nil},
		{"rw writers", rwWritersModel, nil},
		{"woken rlock", wokenRLockModel, nil},
		{"unrelated start", unrelatedStartModel, []Option{EagerStart(false)}},
		{"always", alwaysEndModel(false), nil},
		{"always lazy", alwaysEndModel(true), []Option{EagerStart(false)}},
		{"eager start panic", eagerPanicModel, nil},
		{"idle cut", idleCutModel, []Option{MaxIdleTicks(1)}},
		{"crash wake", crashWakeModel, []Option{MaxCrashes(1), MaxPreemptions(1)}},
		{"crash wake twice", crashWakeModel, []Option{MaxCrashes(2), MaxPreemptions(1)}},
		{"crash wake iterative", crashWakeModel, []Option{MaxCrashes(1), MaxPreemptions(1), IterativeBounding()}},
		{"row retry", rowRetryModel, []Option{MaxPreemptions(2)}},
		{"empty transaction", emptyStepModel(0), []Option{MaxPreemptions(1)}},
		{"mutex in an empty transaction", emptyStepModel(1), []Option{MaxPreemptions(1)}},
		{"clock wait", emptyStepModel(2), []Option{MaxPreemptions(1)}},
		{"pod panic", podPanicModel, nil},
		{"poll past MaxSpins", giveUpModel(250), []Option{MaxPreemptions(1)}},
		{"two pollers past MaxSpins", twoPollersModel(320, 150, false), []Option{MaxPreemptions(1)}},
		{"two pollers past MaxSpins beside a worker", twoPollersModel(320, 150, true), []Option{MaxPreemptions(1)}},
		{"poll count stored", pollCountModel(2, 150), []Option{MaxPreemptions(1)}},
		{"poller beside commits", commitsModel(250, 2), []Option{MaxPreemptions(1)}},
		{"handler of a consumer", handlerModel(201), []Option{MaxPreemptions(2)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			checkReduction(t, c.name, c.model, c.opts...)
		})
	}
}

// Dropping the records of the states no run reaches again changes nothing
// the reduction explores, and leaves, once the exploration is over, only
// the root's.
func TestPartialOrderDropsTheRecordsOfStatesLeftBehind(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		model     func(t *testing.T, s *Sim)
		opts      []Option
		iterative bool
	}{
		{"counter", func(t *testing.T, s *Sim) { counterModel(s, true) }, nil, false},
		{"lock unbounded", lockModel, nil, false},
		{"contended c=2", contendedModel, []Option{MaxPreemptions(2)}, false},
		{"contended iterative", contendedModel, []Option{MaxPreemptions(2), IterativeBounding()}, true},
		{"duplicates", duplicatesModel, []Option{MaxRedeliveries(1)}, false},
		{"crash tx", crashTxModel, []Option{MaxCrashes(1), MaxPreemptions(2)}, false},
		{"idle sweeper", idleSweeperModel, nil, false},
		{"choose branches", chooseBranchesModel("b", true), []Option{MaxPreemptions(2)}, false},
		{"choose branches iterative", chooseBranchesModel("b", true), []Option{MaxPreemptions(2), IterativeBounding()}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			explore := func(floor int) ([]string, *frontier) {
				var runs []string
				opts := append(slices.Clone(c.opts), PartialOrder(), exploreAll(), func(s *Sim) {
					s.depObserve = func(r *run, _ *violation) { runs = append(runs, prefixKey(r.choices)) }
				})
				f := newFrontier(1, 1000000)
				f.partial, f.exploreAll = true, true
				f.iterative = c.iterative
				f.pruneAt, f.pruneFloor = floor, floor
				res, _ := exploreBubble(t, c.model, opts, f, 0)
				if res.Fatal != nil {
					t.Fatal(res.Fatal)
				}
				return runs, f
			}
			kept, _ := explore(math.MaxInt)
			pruned, f := explore(1)
			if !slices.Equal(kept, pruned) {
				t.Fatalf("%d runs keeping every record, %d dropping them, first apart at %d", len(kept), len(pruned), firstApart(kept, pruned))
			}
			f.pruneAt = 0
			f.prune()
			for k := range f.pushed {
				if k != "" && parentKey(k) != "" {
					t.Fatalf("the record of %q is kept after the exploration", k)
				}
			}
			if len(f.zIn) > 1 || len(f.explored) > 1 {
				t.Fatalf("%d sleep sets and %d explored options kept after the exploration", len(f.zIn), len(f.explored))
			}
		})
	}
}

// An exploration under PartialOrder cut short at any point and resumed from
// its checkpoint, again and again, makes the runs of one exploration to the
// end in the same order, and the checkpoint holds the records of the states
// a run still goes through only.
// A checkpoint saved under PartialOrder before a step that made a data
// choice stopped sleeping (8, 9 and 11), or before an RUnlock of a read
// lock the caller did not take became a write and a lock taken after a
// wait came to be recorded (12 and 13), is refused, as its records sleep a
// step that a later branch depends on.
func TestPartialOrderCheckpointRefusesOutdatedRecords(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		version   int
		iterative bool
	}{{8, false}, {9, true}, {11, true}, {12, false}, {13, true}} {
		path := filepath.Join(t.TempDir(), "ckpt.json")
		body := fmt.Sprintf(`{"version":%d,"runs":0,"subtrees":[[]],"level":0,"levels":[0]}`, c.version)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		f := newFrontier(1, 10)
		f.partial, f.iterative = true, c.iterative
		if err := f.load(path); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("is not a checkpoint of this detest: version %d", c.version)) {
			t.Errorf("version %d: got %v, want a refusal", c.version, err)
		}
	}
}

func TestPartialOrderCheckpointResumes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		model     func(t *testing.T, s *Sim)
		opts      []Option
		iterative bool
	}{
		{"counter", func(t *testing.T, s *Sim) { counterModel(s, true) }, nil, false},
		{"lock unbounded", lockModel, nil, false},
		{"contended c=2", contendedModel, []Option{MaxPreemptions(2)}, false},
		{"contended iterative", contendedModel, []Option{MaxPreemptions(2), IterativeBounding()}, true},
		{"duplicates", duplicatesModel, []Option{MaxRedeliveries(1)}, false},
		{"crash tx", crashTxModel, []Option{MaxCrashes(1), MaxPreemptions(2), IterativeBounding()}, true},
		{"idle sweeper", idleSweeperModel, nil, false},
		{"choose branches", chooseBranchesModel("b", true), []Option{MaxPreemptions(2)}, false},
		{"choose branches iterative", chooseBranchesModel("b", true), []Option{MaxPreemptions(2), IterativeBounding()}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var runs []string
			opts := append(slices.Clone(c.opts), PartialOrder(), exploreAll(), func(s *Sim) {
				s.depObserve = func(r *run, _ *violation) { runs = append(runs, prefixKey(r.choices)) }
			})
			// explore makes one execution of at most maxRuns runs, resuming
			// from path, and reports whether the exploration is over.
			explore := func(path string, maxRuns int) bool {
				f := newFrontier(1, maxRuns)
				f.partial, f.exploreAll, f.iterative = true, true, c.iterative
				if err := f.load(path); err != nil {
					t.Fatal(err)
				}
				res, _ := exploreBubble(t, c.model, opts, f, 0)
				if res.Fatal != nil {
					t.Fatal(res.Fatal)
				}
				if !f.incomplete {
					return true
				}
				if err := f.save(path); err != nil {
					t.Fatal(err)
				}
				live := map[string]bool{"": true}
				for _, s := range f.stack {
					for j := range s.prefix {
						live[prefixKey(s.prefix[:j+1])] = true
					}
				}
				for k := range f.pushed {
					if k != "" && !live[parentKey(k)] {
						t.Fatalf("the checkpoint keeps the record of %q, which no run goes through again", k)
					}
				}
				for k := range f.zIn {
					if !live[k] {
						t.Fatalf("the checkpoint keeps the sleep set of %q, which no run goes through again", k)
					}
				}
				for k := range f.explored {
					if !live[k] {
						t.Fatalf("the checkpoint keeps the options explored from %q, which no run goes through again", k)
					}
				}
				g := newFrontier(1, maxRuns)
				g.partial, g.iterative = true, c.iterative
				if err := g.load(path); err != nil {
					t.Fatal(err)
				}
				a, b := pushedRecords(f), pushedRecords(g)
				for _, k := range slices.Sorted(maps.Keys(a)) {
					if a[k] != b[k] {
						t.Fatalf("saved the pushed subtree %q as %q, loaded %q", k, a[k], b[k])
					}
				}
				if len(a) != len(b) {
					t.Fatalf("saved %d pushed subtrees, loaded %d", len(a), len(b))
				}
				if a, b := fmt.Sprint(f.zIn), fmt.Sprint(g.zIn); a != b {
					t.Fatalf("saved the sleep sets %s, loaded %s", a, b)
				}
				if a, b := fmt.Sprint(f.explored), fmt.Sprint(g.explored); a != b {
					t.Fatalf("saved the explored options %s, loaded %s", a, b)
				}
				return false
			}
			explore(filepath.Join(t.TempDir(), "none"), math.MaxInt)
			full := runs
			for _, maxRuns := range []int{1, 3, 7, 20} {
				runs = nil
				path := filepath.Join(t.TempDir(), "ckpt")
				for done := false; !done; {
					done = explore(path, maxRuns)
					if len(runs) > len(full) || !slices.Equal(full[:len(runs)], runs) {
						t.Fatalf("MaxRuns(%d): %d runs in one exploration, %d resumed so far, first apart at %d", maxRuns, len(full), len(runs), firstApart(full, runs))
					}
				}
				if !slices.Equal(full, runs) {
					t.Fatalf("MaxRuns(%d): %d runs in one exploration, %d resumed, first apart at %d", maxRuns, len(full), len(runs), firstApart(full, runs))
				}
			}
			t.Logf("%s: %d runs", c.name, len(full))
		})
	}
}

// DETEST_CHECKPOINT resumes an exploration under PartialOrder, and an
// exploration does not resume a checkpoint saved with PartialOrder the other
// way.
func TestPartialOrderCheckpointThroughExplore(t *testing.T) {
	for _, iterative := range []bool{false, true} {
		t.Run(fmt.Sprintf("iterative %v", iterative), func(t *testing.T) {
			opts := []Option{MaxPreemptions(2), PartialOrder()}
			if iterative {
				opts = append(opts, IterativeBounding())
			}
			var full, resumed int
			Explore(t, func(t *testing.T, s *Sim) {
				counterModel(s, true)
				s.Seed(func() { full++ })
			}, opts...)

			path := filepath.Join(t.TempDir(), "ckpt")
			t.Setenv("DETEST_CHECKPOINT", path)
			rounds := 0
			for {
				rounds++
				Explore(t, func(t *testing.T, s *Sim) {
					counterModel(s, true)
					s.Seed(func() { resumed++ })
				}, append(slices.Clone(opts), MaxRuns(5))...)
				if _, err := os.Stat(path); os.IsNotExist(err) {
					break
				}
				if rounds == 2 {
					g := newFrontier(1, 10)
					g.iterative = iterative
					if err := g.load(path); err == nil || !strings.Contains(err.Error(), "only PartialOrder resumes") {
						t.Fatalf("resumed without PartialOrder: %v", err)
					}
				}
				if rounds > 100 {
					t.Fatal("the exploration does not finish")
				}
			}
			if rounds < 3 || resumed != full {
				t.Fatalf("%d rounds explored %d runs, one exploration %d", rounds, resumed, full)
			}

			plain := filepath.Join(t.TempDir(), "plain.json")
			p := newFrontier(1, 10)
			p.iterative = iterative
			if err := p.save(plain); err != nil {
				t.Fatal(err)
			}
			g := newFrontier(1, 10)
			g.iterative, g.partial = iterative, true
			if err := g.load(plain); err == nil || !strings.Contains(err.Error(), "without PartialOrder") {
				t.Fatalf("PartialOrder resuming a checkpoint without it: %v", err)
			}
		})
	}
}

// A sleeper or an explored option whose footprint JSON would not keep as it
// is, such as a row key of raw bytes, is left out of the checkpoint rather
// than saved under another name, and its state stays recorded.
func TestPartialOrderCheckpointLeavesOutWhatJSONWouldRename(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ckpt.json")
	f := newFrontier(1, 10)
	f.partial = true
	f.stack = []subtree{{prefix: []choice{{label: "step", n: 3, picked: 1}}}}
	raw := map[string]bool{"db:app:t#a\xff": true}
	plain := map[string]bool{"db:app:t#b": true}
	f.zIn[""] = []sleeper{{ident: "r:p", acc: raw}, {ident: "r:q", acc: plain}, {ident: "r:\xff", acc: plain}}
	f.explored[""] = []explored{{ident: "r:p", acc: raw}, {ident: "r:q", acc: plain}}
	if err := f.save(path); err != nil {
		t.Fatal(err)
	}
	g := newFrontier(1, 10)
	g.partial = true
	if err := g.load(path); err != nil {
		t.Fatal(err)
	}
	z, ok := g.zIn[""]
	if !ok || len(z) != 1 || z[0].ident != "r:q" {
		t.Fatalf("sleep set loaded as %v (recorded %v)", z, ok)
	}
	if x := g.explored[""]; len(x) != 1 || x[0].ident != "r:q" {
		t.Fatalf("explored options loaded as %v", x)
	}
}

// pushedRecords is what the reduction reads of f.pushed, by prefix key.
func pushedRecords(f *frontier) map[string]string {
	out := map[string]string{}
	for k, p := range f.pushed {
		out[k] = fmt.Sprintf("%s/%v", p.ident, p.conservative)
	}
	return out
}

func firstApart(a, b []string) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// idleByReads applies PartialOrder's rule for waking idle loops without it,
// so that the full tree the reduction is checked against has the same idle
// ticks.
func idleByReads() Option { return func(s *Sim) { s.idleByReads = true } }

// idleSweeperModel declares a sweeper whose idle tick records that it swept,
// beside a producer giving it work and a process committing to a table the
// sweeper does not read. A tick that changes committed state is woken by
// every change, so the reduction reaches what the full tree without the rule
// reaches.
func idleSweeperModel(t *testing.T, s *Sim) { sweeperModel(t, s, true) }

// readOnlyIdleSweeperModel is idleSweeperModel with a sweeper whose idle tick
// writes nothing.
func readOnlyIdleSweeperModel(t *testing.T, s *Sim) { sweeperModel(t, s, false) }

func sweeperModel(t *testing.T, s *Sim, records bool) {
	db, _ := s.DB("app", postgres.New())
	for _, q := range []string{
		`CREATE TABLE accounts (id int PRIMARY KEY, n int NOT NULL)`,
		`CREATE TABLE jobs (id int PRIMARY KEY, status text NOT NULL)`,
		`CREATE TABLE sweeps (id int PRIMARY KEY, n int NOT NULL)`,
	} {
		mustExec(t, db, q)
	}
	s.Seed(func() {
		mustExec(t, db, `INSERT INTO accounts VALUES (1, 0)`)
		mustExec(t, db, `INSERT INTO sweeps VALUES (1, 0)`)
	})
	s.Manual("producer", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), `INSERT INTO jobs VALUES (1, 'pending')`)
		return err
	})
	s.Manual("other", 1, func(p *Proc) error {
		_, err := db.ExecContext(p.Context(), `UPDATE accounts SET n = n + 1 WHERE id = 1`)
		return err
	})
	s.Loop("sweeper", 2, func(p *Proc) error {
		res, err := db.ExecContext(p.Context(), `UPDATE jobs SET status = 'done' WHERE status = 'pending'`)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 || !records {
			if n > 0 {
				return nil
			}
			return ErrIdle
		}
		if _, err := db.ExecContext(p.Context(), `UPDATE sweeps SET n = n + 1 WHERE id = 1`); err != nil {
			return err
		}
		return ErrIdle
	})
}

// effectSweeperModel declares a sweeper whose idle tick does something other
// processes see, beside a process committing to a table the sweeper does not
// read: it spawns a process that counts the spawns, or takes a read lock a
// writer may wait for. Such a tick is woken by every change, so the reduction
// reaches what the full tree without the rule reaches.
func effectSweeperModel(spawn bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		for _, q := range []string{
			`CREATE TABLE accounts (id int PRIMARY KEY, n int NOT NULL)`,
			`CREATE TABLE jobs (id int PRIMARY KEY, status text NOT NULL)`,
			`CREATE TABLE spawns (id int PRIMARY KEY, n int NOT NULL)`,
		} {
			mustExec(t, db, q)
		}
		s.Seed(func() {
			mustExec(t, db, `INSERT INTO accounts VALUES (1, 0)`)
			mustExec(t, db, `INSERT INTO spawns VALUES (1, 0)`)
		})
		rw := s.RWMutex("config")
		s.Manual("other", 1, func(p *Proc) error {
			_, err := db.ExecContext(p.Context(), `UPDATE accounts SET n = n + 1 WHERE id = 1`)
			return err
		})
		if !spawn {
			// Starting after the other's commit, the writer can be kept
			// waiting only by a tick that commit wakes.
			s.Manual("writer", 1, func(p *Proc) error {
				rw.Lock()
				rw.Unlock() //nolint:staticcheck // the writer only contends for the lock
				return nil
			}, After(func(st *State) bool {
				row, _ := st.Row(store, "accounts", 1)
				return row.Int("n") == 1
			}))
		}
		s.Loop("sweeper", 2, func(p *Proc) error {
			if !spawn {
				rw.RLock()
				defer rw.RUnlock()
			}
			rows, err := db.QueryContext(p.Context(), `SELECT count(*) FROM jobs`)
			if err != nil {
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if spawn {
				p.Spawn("counter", func(p *Proc) error {
					_, err := db.ExecContext(p.Context(), `UPDATE spawns SET n = n + 1 WHERE id = 1`)
					return err
				})
			}
			return ErrIdle
		})
	}
}

// Processes the run left parked unwind together, so their choices made
// after the run ended must touch no state of the run. Run under -race.
func TestChoicesAfterTheRunEndedTouchNoRunState(t *testing.T) {
	t.Parallel()
	model := func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE ins (k int PRIMARY KEY)`)
		s.Manual("a", 1, func(p *Proc) error {
			_, err := db.ExecContext(p.Context(), `INSERT INTO ins VALUES (0)`)
			return err
		})
		for i, name := range []string{"b", "c", "d"} {
			s.Manual(name, 1, func(p *Proc) error {
				_, err := db.ExecContext(p.Context(), `INSERT INTO ins VALUES ($1)`, i+1)
				if err != nil {
					for range 20 {
						p.Choose("comp", 2)
					}
				}
				return err
			})
		}
		s.Always(func(st *State) error {
			if len(st.Rows(store, "ins")) == 1 {
				return errors.New("a row went in")
			}
			return nil
		})
	}
	for _, opts := range [][]Option{nil, {PartialOrder()}} {
		res, _ := exploreBubble(t, model, opts, nil, 0)
		if !res.Violated || res.Fatal != nil {
			t.Fatalf("violated=%v fatal=%v, want a violation", res.Violated, res.Fatal)
		}
	}
}

// commitsModel: a poller that gives up after limit polls for a row the worker
// inserts once the clock has moved, beside a committer that commits to a
// table the two never touch, which restarts the poller's count.
func commitsModel(limit, commits int) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE done (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE gaveup (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE other (id int PRIMARY KEY)`)
		s.Manual("poller", 1, func(p *Proc) error {
			for range limit {
				var id int
				err := db.QueryRowContext(p.Context(), `SELECT id FROM done WHERE id = 1`).Scan(&id)
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			_, err := db.ExecContext(p.Context(), `INSERT INTO gaveup VALUES (1)`)
			return err
		})
		s.Manual("committer", 1, func(p *Proc) error {
			for i := range commits {
				if _, err := db.ExecContext(p.Context(), fmt.Sprintf(`INSERT INTO other VALUES (%d)`, i)); err != nil {
					return err
				}
			}
			return nil
		})
		s.Manual("worker", 1, func(p *Proc) error {
			p.WaitUntil(p.Now() + 1000)
			_, err := db.ExecContext(p.Context(), `INSERT INTO done VALUES (1)`)
			return err
		})
		s.AtQuiescence(func(st *State) error {
			if len(st.Rows(store, "gaveup")) > 0 {
				return errors.New("poller gave up")
			}
			return nil
		})
	}
}

// handlerModel: a handler that gives up after limit polls for the row a
// queue consumer inserts after a read of another table. The consumer's read
// commits nothing, yet taken while the handler is kept out it lets the
// handler poll once more.
func handlerModel(limit int) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE done (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE gaveup (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE u (id int PRIMARY KEY)`)
		q := s.Queue("q")
		s.Seed(func() { q.SeedMsg(Msg{"id": "m"}) })
		s.OnMessage("worker", q, func(p *Proc, msg Msg) error {
			var id int
			_ = db.QueryRowContext(p.Context(), `SELECT id FROM u WHERE id = 5`).Scan(&id)
			_, err := db.ExecContext(p.Context(), `INSERT INTO done VALUES (1)`)
			return err
		})
		s.Manual("handler", 1, func(p *Proc) error {
			for range limit {
				var id int
				err := db.QueryRowContext(p.Context(), `SELECT id FROM done WHERE id = 1`).Scan(&id)
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			_, err := db.ExecContext(p.Context(), `INSERT INTO gaveup VALUES (1)`)
			return err
		})
		s.AtQuiescence(func(st *State) error {
			if len(st.Rows(store, "gaveup")) > 0 {
				return errors.New("handler gave up")
			}
			return nil
		})
	}
}

// twoPollersModel: two processes that give up after their limits of polls
// for the row a worker inserts after waiting for the clock, or that no one
// inserts. Past MaxSpins they give way to each other, and past MaxSpins
// such turns both are kept out, which ends the run with a progress
// violation when nothing else can run.
func twoPollersModel(limA, limB int, worker bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE done (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE gaveup (id text PRIMARY KEY)`)
		for _, c := range []struct {
			name  string
			limit int
		}{{"a", limA}, {"b", limB}} {
			s.Manual(c.name, 1, func(p *Proc) error {
				for range c.limit {
					var id int
					err := db.QueryRowContext(p.Context(), `SELECT id FROM done WHERE id = 1`).Scan(&id)
					if !errors.Is(err, sql.ErrNoRows) {
						return err
					}
				}
				_, err := db.ExecContext(p.Context(), `INSERT INTO gaveup VALUES ($1)`, c.name)
				return err
			})
		}
		if worker {
			s.Manual("worker", 1, func(p *Proc) error {
				p.WaitUntil(p.Now() + 1000)
				_, err := db.ExecContext(p.Context(), `INSERT INTO done VALUES (1)`)
				return err
			})
		}
		s.AtQuiescence(func(st *State) error {
			if len(st.Rows(store, "gaveup")) > 0 {
				return errors.New("a poller gave up")
			}
			return nil
		})
	}
}

// pollCountModel: a poller that polls until a worker, waiting for the
// clock, inserts the row it waits for, and stores how many polls it took,
// beside a committer to another table. Where the commits fall within the
// spin decides the count, so a reduction that orders only the step that
// keeps the poller out misses the counts, and an invariant over them.
func pollCountModel(commits, bad int) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE done (id int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE polls (n int PRIMARY KEY)`)
		mustExec(t, db, `CREATE TABLE other (id int PRIMARY KEY)`)
		s.Manual("poller", 1, func(p *Proc) error {
			n := 0
			for {
				n++
				var id int
				err := db.QueryRowContext(p.Context(), `SELECT id FROM done WHERE id = 1`).Scan(&id)
				if err == nil {
					break
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			_, err := db.ExecContext(p.Context(), `INSERT INTO polls VALUES ($1)`, n)
			return err
		})
		s.Manual("committer", 1, func(p *Proc) error {
			for i := range commits {
				if _, err := db.ExecContext(p.Context(), fmt.Sprintf(`INSERT INTO other VALUES (%d)`, i)); err != nil {
					return err
				}
			}
			return nil
		})
		s.Manual("worker", 1, func(p *Proc) error {
			p.WaitUntil(p.Now() + 1000)
			_, err := db.ExecContext(p.Context(), `INSERT INTO done VALUES (1)`)
			return err
		})
		s.AtQuiescence(func(st *State) error {
			for _, r := range st.Rows(store, "polls") {
				if r.Int("n") == bad {
					return fmt.Errorf("polled %d times", bad)
				}
			}
			return nil
		})
	}
}

// A run under PartialOrder that keeps a process out for spinning starts the
// exploration over without the reduction, which then finds the violation
// that rests on where the commits fall within the spin, reports why it
// dropped the reduction, and prints a schedule that replays without it.
func TestPartialOrderDroppedForASpinner(t *testing.T) {
	model := pollCountModel(1, 150)
	res, _ := explore(t, model, []Option{PartialOrder(), MaxPreemptions(1)})
	if !res.Violated || res.partial || !strings.Contains(res.unreduced, "poller#1 spun past MaxSpins") {
		t.Fatalf("got %s", res.report())
	}
	if !strings.Contains(res.report(), "explored without PartialOrder, as poller#1 spun past MaxSpins") {
		t.Errorf("the report does not say the reduction was dropped:\n%s", res.report())
	}
	if strings.HasPrefix(res.Schedule, readsPrefix) {
		t.Errorf("the schedule %q replays under the reduction's rule, which the runs were not explored under", res.Schedule)
	}
	replayed, _ := explore(t, model, []Option{PartialOrder(), MaxPreemptions(1), Replay(res.Schedule)})
	if !replayed.Violated || replayed.Err.Error() != res.Err.Error() {
		t.Errorf("the schedule does not replay the violation: got %s", replayed.report())
	}
}

// A checkpoint of an exploration that dropped PartialOrder resumes without
// it, in the tree its subtrees belong to.
func TestPartialOrderDroppedAcrossACheckpoint(t *testing.T) {
	ckpt := filepath.Join(t.TempDir(), "ckpt.json")
	t.Setenv("DETEST_CHECKPOINT", ckpt)
	model := pollCountModel(1, 150)
	first, _ := explore(t, model, []Option{PartialOrder(), MaxPreemptions(1), MaxRuns(1)})
	if first.Violated || first.Checkpoint == "" || first.unreduced == "" {
		t.Fatalf("got %s", first.report())
	}
	rest, _ := explore(t, model, []Option{PartialOrder(), MaxPreemptions(1)})
	if !rest.Violated || rest.unreduced == "" || rest.partial {
		t.Fatalf("resumed, got %s", rest.report())
	}
}
