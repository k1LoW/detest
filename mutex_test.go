package detest

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/k1LoW/detest/db/postgres"
)

// Two handlers read-check-write a row while holding a detest.Mutex injected in
// place of a sync.Mutex. The handler finding the mutex held waits inside
// detest, and the lost update the exploration would otherwise find does not
// appear.
func TestInjectedMutexHeldAcrossYieldPoint(t *testing.T) {
	Explore(t, func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mu := s.Mutex("counter")
		s.Seed(func() {
			_, _ = db.Exec(`INSERT INTO "counters" ("id","n") VALUES ($1,$2)`, "c", int64(0))
		})
		handler := func(p *Proc) error {
			mu.Lock()
			defer mu.Unlock()
			var n int64
			if err := db.QueryRow(`SELECT "n" FROM "counters" WHERE "id" = $1`, "c").Scan(&n); err != nil {
				return err
			}
			_, err := db.Exec(`UPDATE "counters" SET "n"=$1 WHERE "id" = $2`, n+1, "c")
			return err
		}
		s.Manual("req_a", 1, handler)
		s.Manual("req_b", 1, handler)
		s.AtQuiescence(func(st *State) error {
			row, _ := st.Row(store, "counters", "c")
			if row.Int64("n") != 2 {
				return fmt.Errorf("lost update: n = %d", row.Int64("n"))
			}
			return nil
		})
	})
}

// The same handlers with a plain sync.Mutex. A handler blocked on it is not
// durably blocked, so the scheduler cannot tell it from a running one and
// waits; the stall watchdog reports the hang and points at the mutex. The
// exploration runs in a child process because the watchdog crashes it.
func TestUninjectedMutexStalls(t *testing.T) {
	if os.Getenv("DETEST_STALL_CHILD") == "1" {
		Explore(t, func(t *testing.T, s *Sim) {
			db, _ := s.DB("app", postgres.New())
			var mu sync.Mutex
			s.Seed(func() {
				_, _ = db.Exec(`INSERT INTO "counters" ("id","n") VALUES ($1,$2)`, "c", int64(0))
			})
			handler := func(p *Proc) error {
				mu.Lock()
				defer mu.Unlock()
				_, err := db.Exec(`UPDATE "counters" SET "n"=$1 WHERE "id" = $2`, int64(1), "c")
				return err
			}
			s.Manual("req_a", 1, handler)
			s.Manual("req_b", 1, handler)
		})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestUninjectedMutexStalls$") //nolint:gosec // the test binary itself
	cmd.Env = append(os.Environ(), "DETEST_STALL_CHILD=1", "DETEST_STALL=1s")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected the child to crash on the stall:\n%s", out)
	}
	for _, want := range []string{"no scheduling progress", "sync.(*Mutex).Lock", "TestUninjectedMutexStalls"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("stall report lacks %q:\n%s", want, out)
		}
	}
}

// One handler takes the mutex and then the row lock, the other takes the row
// lock and then the mutex. Postgres sees only one transaction waiting, so it
// detects no deadlock and both hang. detest reports the cycle.
func TestInjectedMutexAndRowLockInOppositeOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		schedule string // empty explores every schedule
		want     string
	}{
		{name: "explore", want: "cycle of waits"},
		// row_first takes the row lock and waits for the mutex; mutex_first,
		// holding the mutex, then closes the cycle by waiting for the row.
		{name: "closed by the row lock wait", schedule: "0,1,1,1", want: "database cannot detect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.schedule != "" {
				t.Setenv("DETEST_REPLAY", tc.schedule)
			}
			Explore(t, func(t *testing.T, s *Sim) {
				db, _ := s.DB("app", postgres.New())
				mu := s.Mutex("cache")
				s.Seed(func() {
					_, _ = db.Exec(`INSERT INTO "jobs" ("id","status") VALUES ($1,$2)`, "j1", "RUNNING")
				})
				s.Manual("mutex_first", 1, func(p *Proc) error {
					mu.Lock()
					defer mu.Unlock()
					_, err := db.Exec(`UPDATE "jobs" SET "status"=$1 WHERE "id" = $2`, "CANCELED", "j1")
					return err
				})
				s.Manual("row_first", 1, func(p *Proc) error {
					tx, err := db.BeginTx(p.Context(), nil)
					if err != nil {
						return err
					}
					if _, err := tx.Exec(`UPDATE "jobs" SET "status"=$1 WHERE "id" = $2`, "SUCCESS", "j1"); err != nil {
						_ = tx.Rollback()
						return err
					}
					mu.Lock()
					mu.Unlock() //nolint:staticcheck // waiting for the mutex is the point
					return tx.Commit()
				})
				s.ExpectViolation(tc.want)
			})
		})
	}
}

func TestInjectedMutexLockedTwice(t *testing.T) {
	Explore(t, func(t *testing.T, s *Sim) {
		mu := s.Mutex("m")
		s.Manual("relock", 1, func(p *Proc) error {
			mu.Lock()
			mu.Lock()
			return nil
		})
		s.ExpectViolation("held by relock")
	})
}

// Two readers each read a row twice under the read lock while a writer updates
// it under the write lock. The readers never see the row change in between,
// and holding the read lock together does not block them.
func TestInjectedRWMutexExcludesWriter(t *testing.T) {
	t.Parallel()
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		rw := s.RWMutex("counter")
		var torn []string
		s.Seed(func() {
			torn = nil
			_, _ = db.Exec(`INSERT INTO "counters" ("id","n") VALUES ($1,$2)`, "c", int64(0))
		})
		read := func() (int64, error) {
			var n int64
			err := db.QueryRow(`SELECT "n" FROM "counters" WHERE "id" = $1`, "c").Scan(&n)
			return n, err
		}
		reader := func(p *Proc) error {
			rw.RLock()
			defer rw.RUnlock()
			a, err := read()
			if err != nil {
				return err
			}
			b, err := read()
			if err != nil {
				return err
			}
			if a != b {
				torn = append(torn, fmt.Sprintf("%s read %d then %d", p.Name(), a, b))
			}
			return nil
		}
		s.Manual("reader_a", 1, reader)
		s.Manual("reader_b", 1, reader)
		s.Manual("writer", 1, func(p *Proc) error {
			rw.Lock()
			defer rw.Unlock()
			_, err := db.Exec(`UPDATE "counters" SET "n"=$1 WHERE "id" = $2`, int64(1), "c")
			return err
		})
		s.AtQuiescence(func(st *State) error {
			if len(torn) > 0 {
				return fmt.Errorf("torn read: %s", strings.Join(torn, ", "))
			}
			return nil
		})
	})
}

// A reader takes the read lock again while a writer waits for the write lock.
// As with sync.RWMutex, the waiting writer keeps the second RLock out, and the
// writer waits for the first one: a deadlock.
func TestInjectedRWMutexRecursiveReadLock(t *testing.T) {
	Explore(t, func(t *testing.T, s *Sim) {
		rw := s.RWMutex("cache")
		s.Manual("reader", 1, func(p *Proc) error {
			rw.RLock()
			defer rw.RUnlock()
			p.Step("calls a helper that takes the read lock again")
			rw.RLock()
			defer rw.RUnlock()
			return nil
		})
		s.Manual("writer", 1, func(p *Proc) error {
			rw.Lock()
			defer rw.Unlock()
			return nil
		})
		s.ExpectViolation("held by a waiting writer")
	})
}

func TestInjectedRWMutexUpgrade(t *testing.T) {
	Explore(t, func(t *testing.T, s *Sim) {
		rw := s.RWMutex("m")
		s.Manual("upgrade", 1, func(p *Proc) error {
			rw.RLock()
			rw.Lock()
			return nil
		})
		s.ExpectViolation("cycle of waits")
	})
}

var (
	_ sync.Locker = (*Mutex)(nil)
	_ sync.Locker = (*RWMutex)(nil)
)

// Processes a run leaves parked unwind together once it ends, with no
// scheduler taking turns, so one reaching a lock then must not take it or
// queue for it. Run under -race, it shows as a race on the lock's state.
func TestLockAfterTheRunEnds(t *testing.T) {
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE t0 (id int PRIMARY KEY, v text)`)
		rw := s.RWMutex("rw")
		mu := s.Mutex("mu")
		s.Manual("holder", 1, func(p *Proc) error {
			rw.Lock()
			mu.Lock()
			var v string
			_ = db.QueryRowContext(p.Context(), `SELECT v FROM t0 WHERE id = 1`).Scan(&v)
			panic("boom")
		})
		for i := range 6 {
			s.Manual(fmt.Sprintf("w%d", i), 1, func(p *Proc) error {
				var v string
				_ = db.QueryRowContext(p.Context(), `SELECT v FROM t0 WHERE id = $1`, 100+i).Scan(&v)
				rw.Lock()
				rw.Unlock() //nolint:staticcheck // reaching the lock after the run is the point
				rw.RLock()
				rw.RUnlock() //nolint:staticcheck // reaching the lock after the run is the point
				mu.Lock()
				mu.Unlock() //nolint:staticcheck // reaching the lock after the run is the point
				return nil
			})
		}
	}, []Option{MaxPreemptions(0), MaxRuns(300), exploreAll()}, nil, 0)
	if !res.Violated {
		t.Fatal("no run panicked")
	}
}
