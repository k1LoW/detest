package detest

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k1LoW/detest/db/postgres"
)

var errSoldOut = errors.New("sold out")

type stockState struct{ N int }

// stockStep accepts a purchase that succeeded while an item was left, a
// sold out while none was, and any other failure as one that changed
// nothing.
func stockStep(st *stockState, op Op) error {
	if op.Pending {
		if st.N == 0 {
			return errors.New("bought with none left")
		}
		st.N--
		return nil
	}
	err, _ := op.Result.(error)
	switch {
	case err == nil:
		if st.N == 0 {
			return errors.New("bought with none left")
		}
		st.N--
	case errors.Is(err, errSoldOut):
		if st.N > 0 {
			return fmt.Errorf("sold out with %d left", st.N)
		}
	}
	return nil
}

// buyFunc is the code under test of the purchase scenarios.
type buyFunc func(p *Proc, db *sql.DB) error

// conditionalBuy takes the item in one conditional UPDATE, which is atomic.
func conditionalBuy(p *Proc, db *sql.DB) error {
	res, err := db.ExecContext(p.Context(), `UPDATE stock SET n = n - 1 WHERE sku = 'apple' AND n > 0`)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errSoldOut
	}
	return nil
}

// readThenWriteBuy reads the stock and writes it back decremented without a
// lock, which loses an update.
func readThenWriteBuy(p *Proc, db *sql.DB) error {
	tx, err := db.BeginTx(p.Context(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(p.Context(), `SELECT n FROM stock WHERE sku = 'apple'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return errSoldOut
	}
	if _, err := tx.ExecContext(p.Context(), `UPDATE stock SET n = $1 WHERE sku = 'apple'`, n-1); err != nil {
		return err
	}
	return tx.Commit()
}

// purchase declares buyers of an item in stock, recording each purchase in a
// SequentialModel unless withModel is false.
func purchase(buy buyFunc, stock int, buyers []string, withModel bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("shop", postgres.New())
		for _, q := range []string{`CREATE TABLE stock (sku text PRIMARY KEY, n int NOT NULL)`, `CREATE TABLE orders (sku text PRIMARY KEY)`} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		s.Seed(func() {
			_, _ = db.Exec(`INSERT INTO stock (sku, n) VALUES ('apple', $1)`, stock)
		})
		var m *SequentialModel[stockState]
		if withModel {
			m = Linearizable(s, func() stockState { return stockState{N: stock} }, stockStep)
			m.Final(func(st *State, want stockState) error {
				row, _ := st.Row(store, "stock", "apple")
				if got := row.Int64("n"); got != int64(want.N) {
					return fmt.Errorf("stock %d, model says %d", got, want.N)
				}
				return nil
			})
		}
		for _, name := range buyers {
			s.Manual(name, 1, func(p *Proc) error {
				if m == nil {
					return buy(p, db)
				}
				call := m.Call(p, "Buy", "apple")
				err := buy(p, db)
				call.Return(err)
				return nil
			})
		}
	}
}

func TestLinearizableAcceptsAnAtomicPurchase(t *testing.T) {
	res, _ := explore(t, purchase(conditionalBuy, 1, []string{"alice", "bob"}, true), nil)
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

// takeThenRead takes the item and then reads the stock in a second
// statement, so that a fault can fall between the two.
func takeThenRead(p *Proc, db *sql.DB) error {
	if err := conditionalBuy(p, db); err != nil {
		return err
	}
	var n int
	return db.QueryRowContext(p.Context(), `SELECT n FROM stock WHERE sku = 'apple'`).Scan(&n)
}

// A stall resumes the process into a sleep, after which it runs the
// statement it stood at without another resume. Its operation starts at the
// stall's step, and a run with a stall reports nothing.
func TestLinearizableStartsAnOperationAtAStall(t *testing.T) {
	res, _ := explore(t, purchase(takeThenRead, 1, []string{"alice", "bob"}, true), []Option{MaxStalls(1, time.Second)})
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

// A buyer that crashes after taking the item and before its next statement
// never returns, and the stock it took is still gone. Its operation is
// tried as applied, which Final accepts.
func TestLinearizableAppliesAnOperationLeftPendingByACrash(t *testing.T) {
	res, _ := explore(t, purchase(takeThenRead, 1, []string{"alice", "bob"}, true), []Option{MaxCrashes(1)})
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

func TestLinearizableRejectsALostUpdate(t *testing.T) {
	res, _ := explore(t, purchase(readThenWriteBuy, 1, []string{"alice", "bob"}, true), nil)
	if !res.Violated || !strings.Contains(res.Err.Error(), "history of 2 operations is not linearizable") || !strings.Contains(res.Err.Error(), "bought with none left") {
		t.Fatalf("want the lost update reported, got %s", res.report())
	}
	replayed, _ := explore(t, purchase(readThenWriteBuy, 1, []string{"alice", "bob"}, true), []Option{Replay(res.Schedule)})
	if !replayed.Violated || replayed.Err.Error() != res.Err.Error() {
		t.Fatalf("replaying %s got %s", res.Schedule, replayed.report())
	}
}

// Recording operations is no yield point and no choice, so a test explores
// the same runs with Linearizable as without it.
func TestLinearizableExploresTheSameRuns(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"default", nil},
		{"without eager starts", []Option{EagerStart(false)}},
		{"iterative bounding", []Option{IterativeBounding()}},
		{"workers", []Option{Workers(2)}},
		{"crashes", []Option{MaxCrashes(1)}},
		{"stalls", []Option{MaxStalls(1, time.Second)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buyers := []string{"alice", "bob", "carol"}
			with, _ := explore(t, purchase(conditionalBuy, 2, buyers, true), tc.opts)
			without, _ := explore(t, purchase(conditionalBuy, 2, buyers, false), tc.opts)
			if with.Violated || without.Violated {
				t.Fatalf("want no violation, got %s and %s", with.report(), without.report())
			}
			if with.Runs != without.Runs || with.MaxDepth != without.MaxDepth {
				t.Fatalf("with a SequentialModel %d runs of depth %d, without %d of depth %d", with.Runs, with.MaxDepth, without.Runs, without.MaxDepth)
			}
		})
	}
}

// A buyer that decrements the stock and then fails to record the order
// returns an error with the stock already taken. A predicate on the orders
// holds, and the model, which takes a failure for no change, does not.
func TestLinearizableCatchesAFailureThatChangedState(t *testing.T) {
	splitBuy := func(p *Proc, db *sql.DB) error {
		if err := conditionalBuy(p, db); err != nil {
			return err
		}
		_, err := db.ExecContext(p.Context(), `INSERT INTO orders (sku) VALUES ('apple')`)
		return err
	}
	res, _ := explore(t, purchase(splitBuy, 2, []string{"alice", "bob"}, true), nil)
	if !res.Violated || !strings.Contains(res.Err.Error(), "every order the model accepts fails Final") {
		t.Fatalf("want the failed purchase that took stock reported, got %s", res.report())
	}
}

// A reader that starts after a write returned must see it. A replica that
// lags makes the history serializable, with the read ordered first, and not
// linearizable. The reader is called before the write and reads after it
// returned, so its operation has to start at its first step rather than at
// the call, a step of a goroutine it starts included.
func TestLinearizableRejectsAStaleReadAfterAWriteReturned(t *testing.T) {
	type reg struct{ V int64 }
	scenario := func(fanOut bool) func(t *testing.T, s *Sim) {
		return func(t *testing.T, s *Sim) {
			db, _ := s.DB("kv", postgres.New())
			for _, q := range []string{`CREATE TABLE primary_kv (k text PRIMARY KEY, v bigint NOT NULL)`, `CREATE TABLE replica_kv (k text PRIMARY KEY, v bigint NOT NULL)`} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			s.Seed(func() {
				_, _ = db.Exec(`INSERT INTO primary_kv VALUES ('x', 0)`)
				_, _ = db.Exec(`INSERT INTO replica_kv VALUES ('x', 0)`)
			})
			m := Linearizable(s, func() reg { return reg{} }, func(st *reg, op Op) error {
				switch op.Name {
				case "Set":
					st.V, _ = op.Args[0].(int64)
				case "Get":
					if v, _ := op.Result.(int64); v != st.V {
						return fmt.Errorf("read %d, last write %d", v, st.V)
					}
				}
				return nil
			})
			s.Manual("writer", 1, func(p *Proc) error {
				time.Sleep(500 * time.Millisecond)
				call := m.Call(p, "Set", int64(1))
				_, err := db.ExecContext(p.Context(), `UPDATE primary_kv SET v = 1 WHERE k = 'x'`)
				call.Return(err)
				return nil
			})
			s.Manual("replicator", 1, func(p *Proc) error {
				time.Sleep(2 * time.Second)
				_, err := db.ExecContext(p.Context(), `UPDATE replica_kv SET v = (SELECT v FROM primary_kv WHERE k = 'x') WHERE k = 'x'`)
				return err
			})
			s.Manual("reader", 1, func(p *Proc) error {
				call := m.Call(p, "Get")
				var v int64
				var err error
				read := func() {
					err = db.QueryRowContext(p.Context(), `SELECT v FROM replica_kv WHERE k = 'x'`).Scan(&v)
				}
				// Called before the write, it reads only after the write
				// returned.
				time.Sleep(time.Second)
				if fanOut {
					var wg sync.WaitGroup
					wg.Go(read)
					wg.Wait()
				} else {
					read()
				}
				if err != nil {
					call.Return(err)
					return nil
				}
				call.Return(v)
				return nil
			})
		}
	}
	for _, fanOut := range []bool{false, true} {
		for _, opts := range [][]Option{nil, {EagerStart(false)}} {
			res, _ := explore(t, scenario(fanOut), opts)
			if !res.Violated || !strings.Contains(res.Err.Error(), "read 0, last write 1") {
				t.Fatalf("fan out %v, %v: want the stale read reported, got %s", fanOut, opts, res.report())
			}
		}
	}
}

// An operation whose statements a goroutine it starts runs is stamped by
// that goroutine's steps, so it overlaps what ran meanwhile.
func TestLinearizableStampsAnOperationByItsGoroutines(t *testing.T) {
	fanOut := func(p *Proc, db *sql.DB) error {
		var wg sync.WaitGroup
		var err error
		wg.Go(func() { err = conditionalBuy(p, db) })
		wg.Wait()
		return err
	}
	res, _ := explore(t, purchase(fanOut, 1, []string{"alice", "bob"}, true), nil)
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

// An operation whose outcome the caller cannot know is left without
// Return, and is tried as taken effect, which Final needs here.
func TestLinearizableTriesAnOperationWithoutReturn(t *testing.T) {
	lostResponse := func(t *testing.T, s *Sim) {
		db, store := s.DB("shop", postgres.New())
		if _, err := db.Exec(`CREATE TABLE stock (sku text PRIMARY KEY, n int NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		s.Seed(func() { _, _ = db.Exec(`INSERT INTO stock VALUES ('apple', 1)`) })
		m := Linearizable(s, func() stockState { return stockState{N: 1} }, stockStep)
		m.Final(func(st *State, want stockState) error {
			row, _ := st.Row(store, "stock", "apple")
			if got := row.Int64("n"); got != int64(want.N) {
				return fmt.Errorf("stock %d, model says %d", got, want.N)
			}
			return nil
		})
		s.Manual("alice", 1, func(p *Proc) error {
			m.Call(p, "Buy", "apple")
			_ = conditionalBuy(p, db) // the response is taken as lost
			return nil
		})
	}
	res, _ := explore(t, lostResponse, nil)
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

func TestLinearizableIsRefusedWithPartialOrder(t *testing.T) {
	var got any
	Explore(t, func(t *testing.T, s *Sim) {
		func() {
			defer func() { got = recover() }()
			Linearizable(s, func() stockState { return stockState{} }, stockStep)
		}()
	}, PartialOrder())
	if msg, _ := got.(string); !strings.Contains(msg, "refused with PartialOrder") {
		t.Fatalf("want Linearizable refused, got %v", got)
	}
}

func TestLinearizableRefusesACallFromAnotherGoroutine(t *testing.T) {
	scenario := func(t *testing.T, s *Sim) {
		db, _ := s.DB("shop", postgres.New())
		if _, err := db.Exec(`CREATE TABLE stock (sku text PRIMARY KEY, n int NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		m := Linearizable(s, func() stockState { return stockState{} }, stockStep)
		s.Manual("alice", 1, func(p *Proc) error {
			done := make(chan struct{})
			go func() {
				defer close(done)
				m.Call(p, "Buy", "apple").Return(nil)
			}()
			<-done
			return nil
		})
	}
	res, _ := explore(t, scenario, nil)
	if !res.Violated || !strings.Contains(res.Err.Error(), "from another goroutine") {
		t.Fatalf("want the misuse reported, got %s", res.report())
	}
}

type register struct{ V int64 }

// registerStep sets on Set and requires a Get to return the last value set.
func registerStep(st *register, op Op) error {
	switch op.Name {
	case "Set":
		if op.Pending || op.Result == nil {
			st.V, _ = op.Args[0].(int64)
		}
	case "Get":
		if v, _ := op.Result.(int64); v != st.V {
			return fmt.Errorf("read %d, last write %d", v, st.V)
		}
	}
	return nil
}

// registerSim declares a writer that sets x to 1 and a reader whose get is
// written by read, on a table kv holding x at 0.
func registerSim(read func(p *Proc, db *sql.DB, store *DB) int64) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("kv", postgres.New())
		if _, err := db.Exec(`CREATE TABLE kv (k text PRIMARY KEY, v bigint NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		s.Seed(func() { _, _ = db.Exec(`INSERT INTO kv VALUES ('x', 0)`) })
		m := Linearizable(s, func() register { return register{} }, registerStep)
		s.Manual("writer", 1, func(p *Proc) error {
			call := m.Call(p, "Set", int64(1))
			_, err := db.ExecContext(p.Context(), `UPDATE kv SET v = 1 WHERE k = 'x'`)
			if err != nil {
				call.Return(err)
				return nil
			}
			call.Return(nil)
			return nil
		})
		s.Manual("reader", 1, func(p *Proc) error {
			call := m.Call(p, "Get")
			call.Return(read(p, db, store))
			return nil
		})
	}
}

// A read through DB.Peek returns at once, without a step. The get takes
// effect there, so a write that returns before the reader's next step still
// overlaps it.
func TestLinearizableStartsAnOperationAtACallThatDoesNotYield(t *testing.T) {
	res, _ := explore(t, registerSim(func(p *Proc, db *sql.DB, store *DB) int64 {
		v, _ := store.Peek("kv")[0]["v"].(int64)
		p.Step("logs the read")
		return v
	}), nil)
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

// An operation that returns without a call into detest is done, and a later
// step of its process does not move its start past its return.
func TestLinearizableKeepsAReturnedOperationOutOfLaterSteps(t *testing.T) {
	scenario := func(t *testing.T, s *Sim) {
		db, _ := s.DB("kv", postgres.New())
		if _, err := db.Exec(`CREATE TABLE kv (k text PRIMARY KEY, v bigint NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		m := Linearizable(s, func() register { return register{} }, func(*register, Op) error { return nil })
		s.Manual("alice", 1, func(p *Proc) error {
			m.Call(p, "Noop").Return(nil)
			p.Step("goes on")
			return nil
		})
		s.Manual("bob", 1, func(p *Proc) error {
			call := m.Call(p, "Noop")
			p.Step("works")
			call.Return(nil)
			return nil
		})
	}
	res, _ := explore(t, scenario, nil)
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

// A goroutine the code under test starts can record its own operations
// through Sim.Current, and its steps start them. The get is called before the
// write returns and reads a lagging replica after, which is reported.
func TestLinearizableRecordsFromAnAdoptedGoroutine(t *testing.T) {
	scenario := func(t *testing.T, s *Sim) {
		db, _ := s.DB("kv", postgres.New())
		for _, q := range []string{`CREATE TABLE primary_kv (k text PRIMARY KEY, v bigint NOT NULL)`, `CREATE TABLE replica_kv (k text PRIMARY KEY, v bigint NOT NULL)`} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		s.Seed(func() {
			_, _ = db.Exec(`INSERT INTO primary_kv VALUES ('x', 0)`)
			_, _ = db.Exec(`INSERT INTO replica_kv VALUES ('x', 0)`)
		})
		m := Linearizable(s, func() register { return register{} }, registerStep)
		s.Manual("writer", 1, func(p *Proc) error {
			time.Sleep(500 * time.Millisecond)
			call := m.Call(p, "Set", int64(1))
			_, err := db.ExecContext(p.Context(), `UPDATE primary_kv SET v = 1 WHERE k = 'x'`)
			if err != nil {
				call.Return(err)
				return nil
			}
			call.Return(nil)
			return nil
		})
		s.Manual("replicator", 1, func(p *Proc) error {
			time.Sleep(2 * time.Second)
			_, err := db.ExecContext(p.Context(), `UPDATE replica_kv SET v = (SELECT v FROM primary_kv WHERE k = 'x') WHERE k = 'x'`)
			return err
		})
		s.Manual("reader", 1, func(p *Proc) error {
			var wg sync.WaitGroup
			wg.Go(func() {
				c := s.Current()
				call := m.Call(c, "Get")
				time.Sleep(time.Second)
				var v int64
				if err := db.QueryRowContext(p.Context(), `SELECT v FROM replica_kv WHERE k = 'x'`).Scan(&v); err != nil {
					call.Return(err)
					return
				}
				call.Return(v)
			})
			wg.Wait()
			return nil
		})
	}
	res, _ := explore(t, scenario, nil)
	if !res.Violated || !strings.Contains(res.Err.Error(), "read 0, last write 1") {
		t.Fatalf("want the stale read reported, got %s", res.report())
	}
}

// An operation that changes a resource without a step, as a fake does with
// SeedRowNow, and never returns, is tried as taken effect.
func TestLinearizableAppliesAPendingOperationWithNoStep(t *testing.T) {
	scenario := func(t *testing.T, s *Sim) {
		db, store := s.DB("shop", postgres.New())
		if _, err := db.Exec(`CREATE TABLE orders (id text PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		m := Linearizable(s, func() stockState { return stockState{} }, func(st *stockState, op Op) error {
			st.N++
			return nil
		})
		m.Final(func(st *State, want stockState) error {
			if got := len(st.Rows(store, "orders")); got != want.N {
				return fmt.Errorf("%d orders, model says %d", got, want.N)
			}
			return nil
		})
		s.Manual("alice", 1, func(p *Proc) error {
			m.Call(p, "Order")
			store.SeedRowNow("orders", Row{"id": "o1"}) // the response is taken as lost
			return nil
		})
	}
	res, _ := explore(t, scenario, nil)
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}

// A reader that wakes from a sleep once the writer has returned runs before
// the next step, so its call and its read through DB.Peek fall in the step
// the write returned in. The return still comes first, so a stale read there
// is reported.
func TestLinearizableOrdersAReturnBeforeACallInTheSameStep(t *testing.T) {
	scenario := func(t *testing.T, s *Sim) {
		db, store := s.DB("kv", postgres.New())
		for _, q := range []string{`CREATE TABLE primary_kv (k text PRIMARY KEY, v bigint NOT NULL)`, `CREATE TABLE replica_kv (k text PRIMARY KEY, v bigint NOT NULL)`} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		s.Seed(func() {
			_, _ = db.Exec(`INSERT INTO primary_kv VALUES ('x', 0)`)
			_, _ = db.Exec(`INSERT INTO replica_kv VALUES ('x', 0)`)
		})
		m := Linearizable(s, func() register { return register{} }, registerStep)
		s.Manual("writer", 1, func(p *Proc) error {
			time.Sleep(500 * time.Millisecond)
			call := m.Call(p, "Set", int64(1))
			_, err := db.ExecContext(p.Context(), `UPDATE primary_kv SET v = 1 WHERE k = 'x'`)
			if err != nil {
				call.Return(err)
				return nil
			}
			call.Return(nil)
			return nil
		})
		s.Manual("reader", 1, func(p *Proc) error {
			time.Sleep(time.Second)
			call := m.Call(p, "Get")
			for _, r := range store.Peek("replica_kv") {
				v, _ := r["v"].(int64)
				call.Return(v)
			}
			return nil
		})
	}
	res, _ := explore(t, scenario, nil)
	if !res.Violated || !strings.Contains(res.Err.Error(), "read 0, last write 1") {
		t.Fatalf("want the stale read reported, got %s", res.report())
	}
}

// A read through DB.Peek and a write through SeedRowNow by two processes
// woken from a sleep together run alongside each other. The read is stamped
// while it holds the engine, so the write cannot return in between and be
// taken to come before it.
func TestLinearizableStampsAReadBeforeAConcurrentWriteReturns(t *testing.T) {
	scenario := func(t *testing.T, s *Sim) {
		db, store := s.DB("kv", postgres.New())
		if _, err := db.Exec(`CREATE TABLE events (id text PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		m := Linearizable(s, func() register { return register{} }, registerStep)
		s.Manual("writer", 1, func(p *Proc) error {
			time.Sleep(time.Second)
			call := m.Call(p, "Set", int64(1))
			store.SeedRowNow("events", Row{"id": "e1"})
			call.Return(nil)
			return nil
		})
		s.Manual("reader", 1, func(p *Proc) error {
			time.Sleep(time.Second)
			call := m.Call(p, "Get")
			call.Return(int64(len(store.Peek("events"))))
			return nil
		})
	}
	for range 20 {
		res, _ := explore(t, scenario, nil)
		if res.Violated {
			t.Fatalf("want no violation, got %s", res.report())
		}
	}
}

// formatCounter counts the calls of its String and Error methods, which
// also read through DB.Peek as an application's formatter might.
type formatCounter struct {
	n     *int
	store *DB
}

func (f formatCounter) String() string {
	*f.n++
	f.store.Peek("kv")
	return "formatted"
}

func (f formatCounter) Error() string { return f.String() }

// The trace of Call and Return runs no method of the arguments or the result,
// so a traced replay behaves as the run it replays, and a formatter that
// calls into detest cannot wait for the engine the call holds.
func TestLinearizableRunsNoMethodOfAnArgumentOrAResult(t *testing.T) {
	calls := 0
	scenario := func(t *testing.T, s *Sim) {
		db, store := s.DB("kv", postgres.New())
		if _, err := db.Exec(`CREATE TABLE kv (k text PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		m := Linearizable(s, func() register { return register{} }, func(*register, Op) error { return nil })
		v := formatCounter{n: &calls, store: store}
		s.Manual("alice", 1, func(p *Proc) error {
			m.Call(p, "Op", v).Return(error(v))
			return nil
		})
		s.AtQuiescence(func(*State) error { return errors.New("forced") })
	}
	res, _ := explore(t, scenario, nil)
	if !res.Violated || !strings.Contains(res.Err.Error(), "forced") {
		t.Fatalf("want the forced violation, got %s", res.report())
	}
	if calls != 0 {
		t.Fatalf("String or Error called %d times", calls)
	}
}

// The report of a violation formats the operations at quiescence, holding
// neither the engine nor the history, so a formatter that calls into detest
// runs.
func TestLinearizableReportsWithAFormatterThatCallsDetest(t *testing.T) {
	calls := 0
	scenario := func(t *testing.T, s *Sim) {
		db, store := s.DB("kv", postgres.New())
		if _, err := db.Exec(`CREATE TABLE kv (k text PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		m := Linearizable(s, func() register { return register{} }, func(*register, Op) error { return errors.New("rejected") })
		v := formatCounter{n: &calls, store: store}
		s.Manual("alice", 1, func(p *Proc) error {
			m.Call(p, "Op").Return(error(v))
			return nil
		})
	}
	res, _ := explore(t, scenario, nil)
	if !res.Violated || !strings.Contains(res.Err.Error(), "Op() -> formatted") {
		t.Fatalf("want the violation reported, got %s", res.report())
	}
}

// Operations of one process overlap when it calls one before the other
// returns, such as an outer call wrapping an inner one, and either may come
// first.
func TestLinearizableLetsOverlappingOperationsOfOneProcessGoEitherWay(t *testing.T) {
	scenario := func(t *testing.T, s *Sim) {
		db, _ := s.DB("kv", postgres.New())
		if _, err := db.Exec(`CREATE TABLE kv (k text PRIMARY KEY, v bigint NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		s.Seed(func() { _, _ = db.Exec(`INSERT INTO kv VALUES ('x', 0)`) })
		m := Linearizable(s, func() register { return register{} }, registerStep)
		s.Manual("alice", 1, func(p *Proc) error {
			get := m.Call(p, "Get")
			set := m.Call(p, "Set", int64(1))
			if _, err := db.ExecContext(p.Context(), `UPDATE kv SET v = 1 WHERE k = 'x'`); err != nil {
				set.Return(err)
				return nil
			}
			set.Return(nil)
			var v int64
			if err := db.QueryRowContext(p.Context(), `SELECT v FROM kv WHERE k = 'x'`).Scan(&v); err != nil {
				get.Return(err)
				return nil
			}
			get.Return(v)
			return nil
		})
	}
	res, _ := explore(t, scenario, nil)
	if res.Violated || !res.Complete {
		t.Fatalf("want a complete exploration without violation, got %s", res.report())
	}
}
