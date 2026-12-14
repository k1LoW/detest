package detest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k1LoW/detest/db/seam/gormpool"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"

	"github.com/k1LoW/detest/db/mysql"
	"github.com/k1LoW/detest/db/postgres"
)

// A process holds the only connection of the pool, has a goroutine of its
// own give it back and waits for the goroutine, and then writes through the
// pool, all with no context that can end. The connection is back before
// the write asks for it, so nothing waits forever.
func TestPoolGivesBackByAGoroutineWaitedFor(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"rows", "conn"} {
		for _, opts := range [][]Option{{EagerStart(false)}, {}} {
			t.Run(fmt.Sprintf("%s opts=%d", how, len(opts)), func(t *testing.T) {
				t.Parallel()
				res, _ := explore(t, func(t *testing.T, s *Sim) {
					db, _ := s.DB("app", postgres.New())
					db.SetMaxOpenConns(1)
					mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
					s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
					s.Manual("a", 1, func(p *Proc) error {
						ctx := context.Background()
						var closer func() error
						switch how {
						case "rows":
							rows, err := db.QueryContext(ctx, `SELECT id FROM c`)
							if err != nil {
								return err
							}
							closer = rows.Close
						case "conn":
							conn, err := db.Conn(ctx)
							if err != nil {
								return err
							}
							closer = conn.Close
						case "tx":
							tx, err := db.BeginTx(ctx, nil)
							if err != nil {
								return err
							}
							closer = tx.Rollback
						}
						var wg sync.WaitGroup
						wg.Go(func() { _ = closer() })
						wg.Wait()
						_, err := db.ExecContext(ctx, `UPDATE c SET n = n + 1 WHERE id = 1`)
						return err
					})
				}, opts)
				if res.Fatal != nil || res.Violated || !res.Complete {
					t.Errorf("got %s\n%s", poolGoroutineOutcome(res), res.Trace)
				} else {
					t.Logf("got %s", poolGoroutineOutcome(res))
				}
			})
		}
	}
}

func poolGoroutineOutcome(res *result) string {
	switch {
	case res.Fatal != nil:
		return "fatal: " + res.Fatal.Error()
	case res.Violated:
		return fmt.Sprintf("%s violation after %d runs at %q: %v", res.Kind, res.Runs, res.Schedule, res.Err)
	}
	return fmt.Sprintf("complete=%v after %d runs", res.Complete, res.Runs)
}

// h takes the only connection of the pool, as rows or as a *sql.Conn, and
// hands it to a goroutine of its own that gives it back after a sleep. The
// goroutine never calls into detest before it gives the connection back.
// w asks the pool for a connection, with the mutex held when mutex is set,
// which h asks for after it handed the connection over. Nothing is a
// deadlock: the goroutine gives the connection back to w on the clock, and
// w unlocks the mutex for h. The goroutine also stops on the process's
// context, so that it never outlives the run.
func poolGoroutineGivesBack(how string, mutex bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		mu := s.Mutex("m")
		s.Manual("h", 1, func(p *Proc) error {
			var closer interface{ Close() error }
			switch how {
			case "rows":
				rows, err := db.QueryContext(context.Background(), `SELECT id FROM c`)
				if err != nil {
					return err
				}
				closer = rows
			case "conn":
				conn, err := db.Conn(context.Background())
				if err != nil {
					return err
				}
				if _, err := conn.ExecContext(context.Background(), `SELECT 1`); err != nil {
					return err
				}
				closer = conn
			}
			go func() {
				select {
				case <-time.After(time.Millisecond):
				case <-p.Context().Done():
				}
				_ = closer.Close()
			}()
			if mutex {
				mu.Lock()
				defer mu.Unlock()
			}
			return nil
		})
		s.Manual("w", 1, func(p *Proc) error {
			if mutex {
				mu.Lock()
				defer mu.Unlock()
			}
			_, err := db.ExecContext(context.Background(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}
}

// The same as poolGoroutineGivesBack with the mutex, with sleeps that make w
// lock the mutex first and h block on it before w asks for the connection,
// in every run. The goroutine still gives the connection back at 1ms.
func TestPoolNoCycleThroughAGoroutineThatGivesBack(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		mu := s.Mutex("m")
		s.Manual("h", 1, func(p *Proc) error {
			time.Sleep(100 * time.Microsecond)
			rows, err := db.QueryContext(context.Background(), `SELECT id FROM c`)
			if err != nil {
				return err
			}
			go func() {
				select {
				case <-time.After(time.Millisecond):
				case <-p.Context().Done():
				}
				_ = rows.Close()
			}()
			mu.Lock()
			defer mu.Unlock()
			return nil
		})
		s.Manual("w", 1, func(p *Proc) error {
			mu.Lock()
			defer mu.Unlock()
			time.Sleep(500 * time.Microsecond)
			_, err := db.ExecContext(context.Background(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || res.Violated || !res.Complete {
		t.Errorf("got %s\n%s", poolGoroutineOutcome(res), res.Trace)
	} else {
		t.Logf("got %s", poolGoroutineOutcome(res))
	}
}

func TestPoolGoroutineGivesBackOnTheClock(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"rows", "conn"} {
		for _, mutex := range []bool{false, true} {
			for _, opts := range [][]Option{{EagerStart(false)}, {}} {
				t.Run(fmt.Sprintf("%s mutex=%v opts=%d", how, mutex, len(opts)), func(t *testing.T) {
					t.Parallel()
					res, _ := explore(t, poolGoroutineGivesBack(how, mutex), opts)
					if res.Fatal != nil || res.Violated || !res.Complete {
						t.Errorf("got %s\n%s", poolGoroutineOutcome(res), res.Trace)
					} else {
						t.Logf("got %s", poolGoroutineOutcome(res))
					}
				})
			}
		}
	}
}

// h reads rows on the only connection of the pool and hands them to a
// goroutine that closes them after a sleep, which outlasts the run. The
// next run's seed then asks for the connection the goroutine still holds,
// which database/sql gives it once the goroutine wakes on the clock 1ms
// later. The seed's error is recorded rather than failing the test there.
func TestPoolGoroutineGivesBackAfterTheRun(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seedErrs []error
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() {
			if _, err := db.Exec(`DELETE FROM c`); err != nil {
				mu.Lock()
				seedErrs = append(seedErrs, err)
				mu.Unlock()
			}
		})
		s.Manual("h", 1, func(p *Proc) error {
			rows, err := db.QueryContext(context.Background(), `SELECT id FROM c`)
			if err != nil {
				return err
			}
			go func() {
				time.Sleep(time.Millisecond)
				_ = rows.Close()
			}()
			p.Choose("again", 2) // a second run
			return nil
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || res.Violated || !res.Complete || len(seedErrs) > 0 {
		t.Errorf("got %s, seed errors %v\n%s", poolGoroutineOutcome(res), seedErrs, res.Trace)
	} else {
		t.Logf("got %s", poolGoroutineOutcome(res))
	}
}

// poolReuseOp is one step of a single process using a pool: it opens or
// closes one of its *sql.Conn, reads and moves LAST_INSERT_ID() on one, does
// so through the pool, or sleeps.
type poolReuseOp struct {
	kind string
	slot int
	d    time.Duration
}

type poolReuseCase struct {
	maxIdle            int // -1 leaves the default
	lifetime, idleTime time.Duration
	ops                []poolReuseOp
}

func (c poolReuseCase) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "maxIdle=%d lifetime=%v idleTime=%v:", c.maxIdle, c.lifetime, c.idleTime)
	for _, op := range c.ops {
		switch op.kind {
		case "sleep":
			fmt.Fprintf(&b, " sleep(%v)", op.d)
		case "direct":
			b.WriteString(" direct")
		default:
			fmt.Fprintf(&b, " %s(%d)", op.kind, op.slot)
		}
	}
	return b.String()
}

const poolReuseSlots = 3

func poolReuseGen(rng *rand.Rand) poolReuseCase {
	pick := func(ds ...time.Duration) time.Duration { return ds[rng.IntN(len(ds))] }
	c := poolReuseCase{
		maxIdle:  []int{-1, -1, 0, 1, 2, 3}[rng.IntN(6)],
		lifetime: pick(0, 0, 700*time.Millisecond, 1500*time.Millisecond, 2500*time.Millisecond),
		idleTime: pick(0, 0, 300*time.Millisecond, 1200*time.Millisecond, 2*time.Second),
	}
	open := [poolReuseSlots]bool{}
	for range 4 + rng.IntN(14) {
		slot := rng.IntN(poolReuseSlots)
		switch k := rng.IntN(10); {
		case k < 3:
			// Never a multiple of the limits, so that no take or return
			// falls on the instant of a pass of the cleaner or the end of a
			// lifetime, whose order database/sql leaves to the runtime.
			c.ops = append(c.ops, poolReuseOp{kind: "sleep", d: time.Duration(1+rng.IntN(13))*100*time.Millisecond + 37*time.Millisecond})
		case k < 5:
			c.ops = append(c.ops, poolReuseOp{kind: "direct"})
		case open[slot] && k < 7:
			c.ops = append(c.ops, poolReuseOp{kind: "use", slot: slot})
		case open[slot]:
			open[slot] = false
			c.ops = append(c.ops, poolReuseOp{kind: "close", slot: slot})
		default:
			open[slot] = true
			c.ops = append(c.ops, poolReuseOp{kind: "open", slot: slot})
		}
	}
	return c
}

// poolReuseRun runs the case in one process on a pool capped at limit, and
// returns the LAST_INSERT_ID() each use read before it inserted a row of its
// own, which names the session it ran on.
func poolReuseRun(t *testing.T, limit int, c poolReuseCase) string {
	return poolReuseRunSync(t, limit, c, false)
}

// poolReuseRunSync is poolReuseRun, with the worker at a yield point after
// each sleep when sync is set, so that it is back in the scheduler's step
// before it gives a connection back.
func poolReuseRunSync(t *testing.T, limit int, c poolReuseCase, sync bool) string {
	t.Helper()
	var got []string
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysql.New())
		db.SetMaxOpenConns(limit)
		if c.maxIdle >= 0 {
			db.SetMaxIdleConns(c.maxIdle)
		}
		db.SetConnMaxLifetime(c.lifetime)
		db.SetConnMaxIdleTime(c.idleTime)
		mustExec(t, db, `CREATE TABLE a (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
		s.Manual("worker", 1, func(p *Proc) error {
			ctx := p.Context()
			var conns [poolReuseSlots]*sql.Conn
			defer func() {
				for _, conn := range conns {
					if conn != nil {
						_ = conn.Close()
					}
				}
			}()
			for _, op := range c.ops {
				switch op.kind {
				case "sleep":
					time.Sleep(op.d)
					if sync {
						p.Step("woke")
					}
				case "open":
					conn, err := db.Conn(ctx)
					if err != nil {
						return err
					}
					conns[op.slot] = conn
				case "close":
					_ = conns[op.slot].Close()
					conns[op.slot] = nil
				case "use":
					var id int64
					if err := conns[op.slot].QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&id); err != nil {
						return err
					}
					got = append(got, fmt.Sprint(id))
					if _, err := conns[op.slot].ExecContext(ctx, `INSERT INTO a (n) VALUES (1)`); err != nil {
						return err
					}
				case "direct":
					conn, err := db.Conn(ctx)
					if err != nil {
						return err
					}
					var id int64
					if err := conn.QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&id); err != nil {
						_ = conn.Close()
						return err
					}
					got = append(got, fmt.Sprint(id))
					if _, err := conn.ExecContext(ctx, `INSERT INTO a (n) VALUES (1)`); err != nil {
						_ = conn.Close()
						return err
					}
					_ = conn.Close()
				}
			}
			return nil
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal != nil || res.Violated || res.Runs != 1 {
		return "failed: " + poolOutcome(res)
	}
	return strings.Join(got, " ")
}

// One process uses a pool that never fills, alone, so no take waits and
// the cap changes nothing database/sql does. The sessions its statements
// run on are then the ones a pool left to database/sql gives it.
func TestPoolReusesSessionsAsAnUncappedPoolDoes(t *testing.T) {
	bad := 0
	for seed := range uint64(1500) {
		c := poolReuseGen(rand.New(rand.NewPCG(seed, 271))) //nolint:gosec // fixed seeds name the cases
		want := poolReuseRun(t, 0, c)
		got := poolReuseRun(t, poolReuseSlots+1, c)
		if got != want {
			bad++
			if bad <= 8 {
				t.Errorf("seed %d: %s\n  left to database/sql: %s\n  capped at %d:         %s", seed, c, want, poolReuseSlots+1, got)
			}
		}
	}
	if bad > 0 {
		t.Errorf("%d of 1500 cases differ", bad)
	}
}

// The same with the worker at a yield point after each sleep.
func TestPoolReusesSessionsAsAnUncappedPoolDoesInStep(t *testing.T) {
	bad := 0
	for seed := range uint64(4000) {
		c := poolReuseGen(rand.New(rand.NewPCG(seed, 271))) //nolint:gosec // fixed seeds name the cases
		want := poolReuseRunSync(t, 0, c, true)
		got := poolReuseRunSync(t, poolReuseSlots+1, c, true)
		if got != want {
			bad++
			if bad <= 8 {
				t.Errorf("seed %d: %s\n  left to database/sql: %s\n  capped at %d:         %s", seed, c, want, poolReuseSlots+1, got)
			}
		}
	}
	if bad > 0 {
		t.Errorf("%d of 4000 cases differ", bad)
	}
}

// A process takes two connections, sleeps, and gives them back with
// deferred calls, the one taken last first. database/sql reuses the
// connection given back last, so the next statement through the pool runs
// on the first one, whose LAST_INSERT_ID() is 1.
func TestPoolKeepsTheOrderAProcessGaveItsConnectionsBackIn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sleep time.Duration
		wait  bool
	}{
		{"no sleep before giving back", 0, false},
		{"a sleep before giving back", time.Millisecond, false},
		{"a wait for a goroutine before giving back", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, limit := range []int{0, 2} {
				var got int64 = -1
				res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
					db, _ := s.DB("app", mysql.New())
					db.SetMaxOpenConns(limit)
					mustExec(t, db, `CREATE TABLE a (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
					s.Manual("worker", 1, func(p *Proc) error {
						ctx := p.Context()
						err := func() error {
							c1, err := db.Conn(ctx)
							if err != nil {
								return err
							}
							defer func() { _ = c1.Close() }()
							if _, err := c1.ExecContext(ctx, `INSERT INTO a (n) VALUES (1)`); err != nil {
								return err
							}
							c2, err := db.Conn(ctx)
							if err != nil {
								return err
							}
							defer func() { _ = c2.Close() }()
							time.Sleep(tc.sleep)
							if tc.wait {
								// As a wait for a worker that calls nothing
								// of detest's does.
								done := make(chan struct{})
								go func() { close(done) }()
								<-done
							}
							return nil
						}()
						if err != nil {
							return err
						}
						return db.QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&got)
					})
				}, []Option{EagerStart(false)}, nil, 0)
				if res.Fatal != nil || res.Violated {
					t.Fatalf("capped at %d: %s", limit, poolOutcome(res))
				}
				t.Logf("capped at %d: LAST_INSERT_ID() = %d", limit, got)
				if got != 1 {
					t.Errorf("capped at %d: the statement after the two were given back read LAST_INSERT_ID() %d, want 1", limit, got)
				}
			}
		})
	}
}

// A process takes the only connection of a pool of one without a context,
// leaves it to a goroutine that gives it back, and asks the pool for a
// connection again, without a context. database/sql makes the process wait
// until the goroutine has given the connection back, and the statement
// runs: nothing deadlocks.
func TestPoolWaitsForAConnectionAGoroutineGivesBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		body func(db *sql.DB, p *Proc) error
	}{
		{"rows a goroutine reads and closes", func(db *sql.DB, p *Proc) error {
			rows, err := db.Query(`SELECT id FROM c ORDER BY id`)
			if err != nil {
				return err
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for rows.Next() {
				}
				_ = rows.Close()
			}()
			_, err = db.Exec(`UPDATE c SET n = n + 1 WHERE id = 1`)
			<-done
			return err
		}},
		{"a connection a goroutine closes after a millisecond", func(db *sql.DB, p *Proc) error {
			conn, err := db.Conn(context.Background())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(context.Background(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				_ = conn.Close()
				return err
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(time.Millisecond)
				_ = conn.Close()
			}()
			_, err = db.Exec(`UPDATE c SET n = n + 1 WHERE id = 1`)
			<-done
			return err
		}},
		{"control: rows a goroutine reads and closes, with the process's context", func(db *sql.DB, p *Proc) error {
			rows, err := db.QueryContext(p.Context(), `SELECT id FROM c ORDER BY id`)
			if err != nil {
				return err
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for rows.Next() {
				}
				_ = rows.Close()
			}()
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			<-done
			return err
		}},
		{"control: a connection a goroutine closes after a millisecond, with the process's context", func(db *sql.DB, p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				_ = conn.Close()
				return err
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(time.Millisecond)
				_ = conn.Close()
			}()
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			<-done
			return err
		}},
		{"control: a connection a goroutine closes after an hour, with the process's context", func(db *sql.DB, p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				_ = conn.Close()
				return err
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(time.Hour)
				_ = conn.Close()
			}()
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			<-done
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcomes := map[string]int{}
			var last *result
			for range 20 {
				res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
					db, _ := s.DB("app", postgres.New())
					db.SetMaxOpenConns(1)
					mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
					s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0), (2, 0)`) })
					s.Manual("a", 1, func(p *Proc) error { return tc.body(db, p) })
				}, []Option{EagerStart(false)}, nil, 0)
				outcomes[poolOutcome(res)]++
				last = res
			}
			for k, n := range outcomes {
				t.Logf("%d explorations: %s", n, k)
			}
			if len(outcomes) != 1 || last.Fatal != nil || last.Violated || !last.Complete {
				t.Errorf("want every exploration complete with no violation\n%s", last.Trace)
			}
		})
	}
	_ = fmt.Sprint
}

// The declaration keeps a *sql.Conn of its own and then sets the idle time,
// so database/sql starts its cleaner there, with a connection open and none
// idle (DB.startCleanerLocked), and the cleaner passes every second from
// then on. A session the worker leaves idle at 1.537s is closed by the pass
// at 2s, so the statement at 2.237s runs on a new one and reads
// LAST_INSERT_ID() 0.
func TestPoolCleanerStartsWhenTheIdleTimeIsSet(t *testing.T) {
	for _, limit := range []int{0, 3} {
		var got int64 = -1
		res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
			db, _ := s.DB("app", mysql.New())
			db.SetMaxOpenConns(limit)
			keep, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = keep.Close() })
			if _, err := keep.ExecContext(context.Background(), `CREATE TABLE a (id int AUTO_INCREMENT PRIMARY KEY, n int)`); err != nil {
				t.Fatal(err)
			}
			db.SetConnMaxIdleTime(300 * time.Millisecond)
			s.Manual("worker", 1, func(p *Proc) error {
				ctx := p.Context()
				time.Sleep(1537 * time.Millisecond)
				p.Step("woke")
				if _, err := db.ExecContext(ctx, `INSERT INTO a (n) VALUES (1)`); err != nil {
					return err
				}
				time.Sleep(700 * time.Millisecond)
				p.Step("woke")
				return db.QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&got)
			})
		}, []Option{EagerStart(false)}, nil, 0)
		if res.Fatal != nil || res.Violated {
			t.Fatalf("capped at %d: %s", limit, poolOutcome(res))
		}
		t.Logf("capped at %d: LAST_INSERT_ID() = %d", limit, got)
		if got != 0 {
			t.Errorf("capped at %d: the statement at 2.237s read LAST_INSERT_ID() %d, want 0", limit, got)
		}
	}
	_ = fmt.Sprint
}

// poolHistoryModel: a pool of two whose connections live 1.5s. The worker
// makes one data choice first. With 0 it holds two connections at once and
// gives both back, and is done. With 1 it holds one connection for the
// run, inserts through a second one at 1s, and reads LAST_INSERT_ID()
// through the pool at 1.6s.
//
// In database/sql the second connection of a run that picked 1 is opened at
// 1s, so it is alive at 1.6s and the read sees the insert: 1.
func poolHistoryModel(limit int, read *[]string) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysql.New())
		db.SetMaxOpenConns(limit)
		db.SetMaxIdleConns(2)
		db.SetConnMaxLifetime(1500 * time.Millisecond)
		mustExec(t, db, `CREATE TABLE a (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
		var got int64
		s.Seed(func() { got = -1 })
		s.Manual("worker", 1, func(p *Proc) error {
			ctx := p.Context()
			if p.Choose("what the worker does", 2) == 0 {
				c1, err := db.Conn(ctx)
				if err != nil {
					return err
				}
				c2, err := db.Conn(ctx)
				if err != nil {
					return err
				}
				_ = c1.Close()
				return c2.Close()
			}
			c1, err := db.Conn(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = c1.Close() }()
			time.Sleep(time.Second)
			if _, err := db.ExecContext(ctx, `INSERT INTO a (n) VALUES (1)`); err != nil {
				return err
			}
			time.Sleep(600 * time.Millisecond)
			if err := db.QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&got); err != nil {
				return err
			}
			*read = append(*read, fmt.Sprint(got))
			return nil
		})
		s.AtQuiescence(func(*State) error {
			if got == 0 {
				return fmt.Errorf("the read at 1.6s ran on another session than the insert at 1s: LAST_INSERT_ID() = %d", got)
			}
			return nil
		})
	}
}

// The run that picks 1 reads the same value whether the run that picks 0
// ran before it in the exploration or not, so a violation the exploration
// finds is found again by the replay of its schedule. A pool left to
// database/sql still ages its connections across runs, which is not covered.
func TestPoolRunDoesNotDependOnTheSessionsTheRunBeforeLeft(t *testing.T) {
	for _, limit := range []int{2} {
		t.Run(fmt.Sprintf("capped at %d", limit), func(t *testing.T) {
			var read []string
			found, _ := exploreBubble(t, poolHistoryModel(limit, &read), []Option{EagerStart(false)}, nil, 0)
			if found.Fatal != nil {
				t.Fatalf("got %s", poolOutcome(found))
			}
			t.Logf("exploration: %s; the run picking 1 read %v", poolOutcome(found), read)
			sched := found.Schedule
			if !found.Violated {
				sched = "1"
			}
			var replayed []string
			res, _ := exploreBubble(t, poolHistoryModel(limit, &replayed), []Option{EagerStart(false), Replay(sched)}, nil, 0)
			t.Logf("replay of %q: %s; the run picking 1 read %v", sched, poolOutcome(res), replayed)
			if found.Violated != res.Violated || fmt.Sprint(read) != fmt.Sprint(replayed) {
				t.Fatalf("the run picking 1 read %v in the exploration and %v in the replay of its schedule", read, replayed)
			}
		})
	}
}

func poolReplayOutcome(res *result) string {
	switch {
	case res.Fatal != nil:
		return "fatal: " + res.Fatal.Error()
	case res.Violated:
		return fmt.Sprintf("%s violation after %d runs at %q: %v", res.Kind, res.Runs, res.Schedule, res.Err)
	}
	return fmt.Sprintf("complete=%v after %d runs", res.Complete, res.Runs)
}

// the schema is built on one pool, and the processes use a second
// pool of the same database, which the first run (and a replay) starts with
// no session in. h holds a connection, w inserts on another, and r reads
// LAST_INSERT_ID() after w gave its session back. A later run starts with
// the sessions earlier runs left idle, born at the run's start, so w takes
// one of those and it is past its lifetime when r asks.
func poolLifetimeModel(limit int) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		schema, store := s.DB("app", mysql.New())
		mustExec(t, schema, `CREATE TABLE c (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
		db := store.Open()
		db.SetMaxOpenConns(limit)
		db.SetConnMaxLifetime(10 * time.Second)
		var got int64
		s.Seed(func() { got = -1 })
		s.Manual("h", 1, func(p *Proc) error {
			time.Sleep(3 * time.Second)
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			time.Sleep(9 * time.Second)
			return tx.Commit()
		})
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(5 * time.Second)
			_, err := db.ExecContext(p.Context(), `INSERT INTO c (n) VALUES (1)`)
			return err
		})
		s.Manual("r", 1, func(p *Proc) error {
			time.Sleep(11 * time.Second)
			return db.QueryRowContext(p.Context(), `SELECT LAST_INSERT_ID()`).Scan(&got)
		})
		s.AtQuiescence(func(*State) error {
			if got == 0 {
				return fmt.Errorf("the reader got a new session")
			}
			return nil
		})
	}
}

// The violation an exploration reports must replay.
func TestPoolReplaysASessionsLifetime(t *testing.T) {
	for _, m := range []struct {
		name  string
		model func(int) func(t *testing.T, s *Sim)
	}{
		{"lifetime", poolLifetimeModel},
	} {
		for _, limit := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/limit=%d", m.name, limit), func(t *testing.T) {
				found, _ := exploreBubble(t, m.model(limit), []Option{EagerStart(false)}, nil, 0)
				t.Logf("exploration: %s", poolReplayOutcome(found))
				if !found.Violated {
					return
				}
				res, _ := exploreBubble(t, m.model(limit), []Option{EagerStart(false), Replay(found.Schedule)}, nil, 0)
				t.Logf("replay of %q: %s", found.Schedule, poolReplayOutcome(res))
				if !res.Violated {
					t.Errorf("the violation found in the exploration does not replay")
				}
			})
		}
	}
}

// the names given to nested workers decide what a replayed schedule
// runs. Each worker writes its own value through a prepared statement or a
// *sql.Conn; the invariant fails when worker 2 writes last.
func TestPoolReplaysWorkersOfHelpersWithPreparedStatements(t *testing.T) {
	for _, via := range []string{"prepared"} {
		for _, limit := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/limit=%d", via, limit), func(t *testing.T) {
				model := func(t *testing.T, s *Sim) {
					db, st := s.DB("app", postgres.New())
					db.SetMaxOpenConns(limit)
					mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
					stmt, err := db.Prepare(`UPDATE c SET n = $1 WHERE id = 1`)
					if err != nil {
						t.Fatal(err)
					}
					s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
					write := func(p *Proc, v int) error {
						if via == "prepared" {
							_, err := stmt.ExecContext(p.Context(), v)
							return err
						}
						var c *sql.Conn
						c, err := db.Conn(p.Context())
						if err != nil {
							return err
						}
						defer c.Close()
						_, err = c.ExecContext(p.Context(), `UPDATE c SET n = $1 WHERE id = 1`, v)
						return err
					}
					s.Manual("a", 1, func(p *Proc) error {
						var helpers sync.WaitGroup
						errs := make([]error, 2)
						for i := range 2 {
							helpers.Go(func() {
								var worker sync.WaitGroup
								worker.Go(func() { errs[i] = write(p, i+1) })
								worker.Wait()
							})
						}
						helpers.Wait()
						return errors.Join(errs...)
					})
					s.AtQuiescence(func(state *State) error {
						row, _ := state.Row(st, "c", 1)
						if n := row.Int64("n"); n == 2 {
							return fmt.Errorf("worker 2 wrote last")
						}
						return nil
					})
				}
				found, _ := exploreBubble(t, model, []Option{EagerStart(false)}, nil, 0)
				if !found.Violated {
					t.Fatalf("no violation: %v %v", found.Err, found.Fatal)
				}
				bad := 0
				for range 50 {
					res, _ := exploreBubble(t, model, []Option{EagerStart(false), Replay(found.Schedule)}, nil, 0)
					if !res.Violated {
						bad++
					}
				}
				if bad > 0 {
					t.Fatalf("%d of 50 replays of %q did not violate", bad, found.Schedule)
				}
			})
		}
	}
}

// GORM with PrepareStmt on a capped pool, each request fanning out to
// nested workers. The workers' first call into detest is GORM's prepare,
// where database/sql would make them wait for a connection while GORM holds
// a lock of its own, so the run is refused rather than waited elsewhere.
func TestPoolRefusesAPrepareByAGoroutineItDoesNotKnow(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		sqlDB, store := s.DB("app", postgres.New())
		sqlDB.SetMaxOpenConns(2)
		mustExec(t, sqlDB, `CREATE TABLE counters (id varchar(16) PRIMARY KEY, n int NOT NULL)`)
		gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: gormpool.New(sqlDB)}), &gorm.Config{DisableAutomaticPing: true, PrepareStmt: true, Logger: glogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		s.Seed(func() { store.SeedRow("counters", Row{"id": "c", "n": int64(0)}) })
		s.Manual("a", 1, func(p *Proc) error {
			var helpers sync.WaitGroup
			errs := make([]error, 2)
			for i := range 2 {
				helpers.Go(func() {
					errs[i] = gdb.WithContext(p.Context()).Exec(`UPDATE counters SET n = ? WHERE id = 'c'`, i+1).Error
				})
			}
			helpers.Wait()
			return errors.Join(errs...)
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), "prepared a statement on a pool") {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Processes that sleep to one instant take the pool's idle sessions as they
// wake, before their next yield point, in an order the scheduler fixes, so
// which session each reads LAST_INSERT_ID() on is the same in every replay.
func TestPoolTakesOfProcessesWokenAtOnceReplay(t *testing.T) {
	t.Parallel()
	model := func(reads map[string]string, cur *[]string) func(t *testing.T, s *Sim) {
		return func(t *testing.T, s *Sim) {
			db, _ := s.DB("app", mysql.New())
			db.SetMaxOpenConns(poolWokenLimit)
			mustExec(t, db, `CREATE TABLE a (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
			for i := range 3 {
				s.Manual(fmt.Sprintf("p%d", i), 1, func(p *Proc) error {
					ctx := p.Context()
					if _, err := db.ExecContext(ctx, `INSERT INTO a (n) VALUES (?)`, i); err != nil {
						return err
					}
					time.Sleep(time.Second)
					var id int64
					if err := db.QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&id); err != nil {
						return err
					}
					*cur = append(*cur, fmt.Sprintf("p%d=%d", i, id))
					return nil
				})
			}
		}
	}
	reads := map[string]string{}
	var cur []string
	explored, _ := exploreBubble(t, model(reads, &cur), []Option{EagerStart(false), ObserveRuns(func(ri RunInfo) {
		slices.Sort(cur)
		reads[ri.Schedule] = fmt.Sprint(cur)
		cur = nil
	})}, nil, 0)
	if explored.Fatal != nil || !explored.Complete {
		t.Fatalf("got %s", poolOutcome(explored))
	}
	for sched, want := range reads {
		for range 10 {
			cur = nil
			res, _ := exploreBubble(t, model(nil, &cur), []Option{EagerStart(false), Replay(sched)}, nil, 0)
			slices.Sort(cur)
			if got := fmt.Sprint(cur); res.Fatal != nil || got != want {
				t.Fatalf("schedule %q read %s in the exploration and %s (%v) in a replay", sched, want, got, res.Fatal)
			}
		}
	}
	t.Logf("%d runs replayed", len(reads))
}

var poolWokenLimit = 10

// The declaration leaves one session idle, and each run holds a session
// past its lifetime at its end, so the pool closes it. The next run starts
// with a session as the first did rather than none, which would make its
// read at 3.5s run on the session of its insert at 1s, born later.
func TestPoolStartsARunWithTheIdleSessionsARunClosed(t *testing.T) {
	t.Parallel()
	var reads []int64
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysql.New())
		db.SetMaxOpenConns(2)
		db.SetConnMaxLifetime(3 * time.Second)
		mustExec(t, db, `CREATE TABLE a (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
		s.Manual("worker", 1, func(p *Proc) error {
			ctx := p.Context()
			time.Sleep(time.Second)
			c1, err := db.Conn(ctx)
			if err != nil {
				return err
			}
			if _, err := c1.ExecContext(ctx, `INSERT INTO a (n) VALUES (1)`); err != nil {
				return err
			}
			time.Sleep(2500 * time.Millisecond)
			_ = c1.Close()
			c2, err := db.Conn(ctx)
			if err != nil {
				return err
			}
			var got int64
			if err := c2.QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&got); err != nil {
				return err
			}
			reads = append(reads, got)
			p.Choose("unused", 3)
			time.Sleep(5 * time.Second)
			return c2.Close()
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal != nil || res.Violated || !res.Complete {
		t.Fatalf("got %s", poolOutcome(res))
	}
	if slices.ContainsFunc(reads, func(n int64) bool { return n != 0 }) {
		t.Errorf("the reads at 3.5s per run were %v, want 0 in each, as in the first", reads)
	}
}

// Processes that sleep, and goroutines a process starts, on a pool capped
// at 10 that never fills, explore the runs an uncapped pool does.
func TestPoolThatNeverFillsExploresWokenProcessesAsUncapped(t *testing.T) {
	t.Parallel()
	for _, shape := range []string{"sleep", "goroutine", "sleep then tx", "sleep then conn"} {
		t.Run(shape, func(t *testing.T) {
			t.Parallel()
			var got []string
			for _, limit := range []int{0, 10} {
				res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
					db, _ := s.DB("app", postgres.New())
					db.SetMaxOpenConns(limit)
					mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
					s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
					for i := range 2 {
						s.Manual(fmt.Sprintf("p%d", i), 1, func(p *Proc) error {
							ctx := p.Context()
							run := func() error {
								switch shape {
								case "sleep then tx":
									tx, err := db.BeginTx(ctx, nil)
									if err != nil {
										return err
									}
									defer func() { _ = tx.Rollback() }()
									if _, err := tx.ExecContext(ctx, `UPDATE c SET n = n + $1 WHERE id = 1`, i+1); err != nil {
										return err
									}
									return tx.Commit()
								case "sleep then conn":
									conn, err := db.Conn(ctx)
									if err != nil {
										return err
									}
									defer func() { _ = conn.Close() }()
									_, err = conn.ExecContext(ctx, `UPDATE c SET n = n + $1 WHERE id = 1`, i+1)
									return err
								}
								_, err := db.ExecContext(ctx, `UPDATE c SET n = n + $1 WHERE id = 1`, i+1)
								return err
							}
							if shape == "goroutine" {
								var wg sync.WaitGroup
								var err error
								wg.Go(func() { err = run() })
								wg.Wait()
								if err != nil {
									return err
								}
							} else {
								time.Sleep(time.Millisecond)
								if err := run(); err != nil {
									return err
								}
							}
							_, err := db.ExecContext(ctx, `UPDATE c SET n = n * 2 WHERE id = 1`)
							return err
						})
					}
				}, []Option{EagerStart(false)}, nil, 0)
				got = append(got, poolOutcome(res))
			}
			if got[0] != got[1] {
				t.Errorf("uncapped: %s\ncapped at 10: %s", got[0], got[1])
			}
		})
	}
}
