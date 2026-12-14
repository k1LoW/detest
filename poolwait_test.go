package detest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k1LoW/detest/db/mysql"
	"github.com/k1LoW/detest/db/postgres"
)

// incrementersModel runs n processes, each incrementing one counter in a
// transaction on a pool capped at limit, with a data choice after the
// increment when choose is set.
func incrementersModel(n, limit int, choose bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(limit)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"a", "b", "c"}[:n] {
			s.Manual(name, 1, func(p *Proc) error {
				tx, err := db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
					return err
				}
				if choose && name != "a" {
					p.Choose("probe "+name, 2)
				}
				return tx.Commit()
			})
		}
	}
}

// poolOutcome is what an exploration of a model ended in, for comparing
// explorations of the same model.
func poolOutcome(res *result) string {
	switch {
	case res.Fatal != nil:
		return "fatal: " + res.Fatal.Error()
	case res.Violated:
		return fmt.Sprintf("%s violation after %d runs at %q: %v", res.Kind, res.Runs, res.Schedule, res.Err)
	}
	return fmt.Sprintf("complete=%v after %d runs", res.Complete, res.Runs)
}

// wantSameExploration explores the model several times and wants each to
// end alike, with nothing refused. The runtime orders the goroutines of a
// step differently from one exploration to the next, and none of that may
// show.
func wantSameExploration(t *testing.T, model func(t *testing.T, s *Sim), opts []Option) *result {
	t.Helper()
	var first *result
	for range 10 {
		res, _ := exploreBubble(t, model, opts, nil, 0)
		if res.Fatal != nil {
			t.Fatalf("got %s", poolOutcome(res))
		}
		if first == nil {
			first = res
			continue
		}
		if poolOutcome(res) != poolOutcome(first) {
			t.Fatalf("one exploration got %s, another %s", poolOutcome(first), poolOutcome(res))
		}
	}
	return first
}

// database/sql hands a connection given back to a random one of its
// waiters. detest makes the waits itself, so which waiter gets it is a
// choice the scheduler explores and a replay repeats, and a data choice
// after the wait finds the same operations before it each time.
func TestPoolChoosesWhichWaiterGetsAConnection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		choose bool
		opts   []Option
	}{
		{"choice after the wait", true, []Option{EagerStart(false)}},
		{"no choice after the wait", false, []Option{EagerStart(false)}},
		{"partial order", false, []Option{EagerStart(false), PartialOrder()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := wantSameExploration(t, incrementersModel(3, 1, tc.choose), tc.opts)
			if !res.Complete || res.Violated {
				t.Fatalf("got %s", res.report())
			}
		})
	}
}

// With at most one process waiting at a time, the pool hands the connection
// to that one.
func TestPoolKeepsASingleWaiter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		n, limit int
	}{
		{"two processes on one connection", 2, 1},
		{"three processes on two connections", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, _ := explore(t, incrementersModel(tc.n, tc.limit, true), []Option{EagerStart(false)})
			if res.Fatal != nil || !res.Complete {
				t.Fatalf("got %v, %s", res.Fatal, res.report())
			}
		})
	}
}

// A *sql.Conn given back after a sleep reaches the pool without a yield
// point while two processes that woke at earlier instants wait for it, and
// the scheduler chooses which of them gets it.
func TestPoolExploresAGiveBackWithoutAYieldPoint(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			return conn.Close()
		})
		for i, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(time.Duration(i+1) * time.Millisecond)
				_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
}

// Goroutines a process starts in one step take their connections when the
// scheduler runs them, so which of them gets the connection the rows gave
// back is explored rather than left to the runtime.
func TestPoolExploresGoroutinesRacingForAConnection(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE jobs (id int PRIMARY KEY, done int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO jobs VALUES (1, 0), (2, 0)`) })
		s.Manual("worker", 1, func(p *Proc) error {
			rows, err := db.QueryContext(p.Context(), `SELECT id FROM jobs ORDER BY id`)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			var wg sync.WaitGroup
			for rows.Next() {
				var id int
				if err := rows.Scan(&id); err != nil {
					return err
				}
				wg.Go(func() {
					_, _ = db.ExecContext(p.Context(), `UPDATE jobs SET done = 1 WHERE id = $1`, id)
				})
			}
			wg.Wait()
			return nil
		})
	}, []Option{EagerStart(false)})
}

// Processes that each hold a connection and ask the pool for another wait
// at once, and no connection is ever given back, so the deadlock is
// reported.
func TestPoolReportsExhaustionAsAProgressViolation(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (0, 0), (1, 0)`) })
		for i, name := range []string{"a", "b"} {
			s.Manual(name, 1, func(p *Proc) error {
				tx, err := db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = $1`, i); err != nil {
					return err
				}
				if _, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = $1`, 1-i); err != nil {
					return err
				}
				return tx.Commit()
			})
		}
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal != nil || !res.Violated || res.Kind != "progress" {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process that began to wait at an earlier instant than the one at which
// the connection is given back gets it.
func TestPoolKeepsAWaiterOfAnEarlierInstant(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			return conn.Close()
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			p.Choose("probe", 2)
			return tx.Commit()
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Two processes that timers wake together reach the pool in the order the
// runtime woke them, so each takes its connection at a yield point, where
// the scheduler orders them.
func TestPoolExploresProcessesWokenTogether(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(time.Millisecond)
				_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
}

// The process that took the connection holds it across a sleep before its
// first statement while the other waits.
func TestPoolExploresAWinnerThatSleepsBeforeItsStatement(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(time.Millisecond)
				conn, err := db.Conn(p.Context())
				if err != nil {
					return err
				}
				defer func() { _ = conn.Close() }()
				time.Sleep(time.Millisecond)
				_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
}

// The process that took pool a's connection then waits for pool b, which a
// holder gives back later.
func TestPoolExploresARaceWhoseWinnerWaitsForAnotherPool(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		dbA, _ := s.DB("a", postgres.New())
		dbB, _ := s.DB("b", postgres.New())
		dbA.SetMaxOpenConns(1)
		dbB.SetMaxOpenConns(1)
		mustExec(t, dbA, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		mustExec(t, dbB, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() {
			mustExec(t, dbA, `INSERT INTO c VALUES (1, 0)`)
			mustExec(t, dbB, `INSERT INTO c VALUES (1, 0)`)
		})
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := dbB.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(2 * time.Millisecond)
			return conn.Close()
		})
		for _, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(time.Millisecond)
				conn, err := dbA.Conn(p.Context())
				if err != nil {
					return err
				}
				defer func() { _ = conn.Close() }()
				_, err = dbB.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
}

// Under EagerStart a wait for a connection starts the exploration over
// without it, since an eager start can make a process wait that a lazy one
// would not.
func TestPoolWaitStartsOverWithoutEagerStart(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(time.Millisecond)
				_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, nil, nil, 0)
	var eager *eagerStartError
	if res.Fatal == nil || !errors.As(res.Fatal, &eager) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// The process that took the connection asks the same pool for a second one
// with a deadline, so its wait ends and it goes on with the one it took.
func TestPoolExploresARaceWhoseWinnerWaitsForItsOwnPool(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(time.Millisecond)
				conn, err := db.Conn(p.Context())
				if err != nil {
					return err
				}
				defer func() { _ = conn.Close() }()
				ctx, cancel := context.WithTimeout(p.Context(), time.Millisecond)
				defer cancel()
				_ = db.PingContext(ctx)
				_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
}

// A process that gives its connection back to the one waiting and then
// asks the pool for another waits behind that one.
func TestPoolKeepsAGiverThatWaitsAgain(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"a", "b"} {
			s.Manual(name, 1, func(p *Proc) error {
				tx, err := db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
					return err
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A connection given back past SetConnMaxLifetime is closed, and the
// waiter gets a new one in its place, as database/sql opens one for it.
func TestPoolKeepsAWaiterOfAReplacedConnection(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		db.SetConnMaxLifetime(time.Millisecond)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			return conn.Close()
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			p.Choose("probe", 2)
			return tx.Commit()
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Two goroutines each take one of the pool's two connections and ask for
// another, which is the pool's deadlock with no connection ever given back,
// so it is reported as one. Each runs a statement of its own first, which
// tells them apart (see TestPoolRefusesGoroutinesPingingAtOnce).
func TestPoolReportsHoldersWaitingForEachOtherAsAProgressViolation(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("worker", 1, func(p *Proc) error {
			var held, done sync.WaitGroup
			held.Add(2)
			for i := range 2 {
				done.Go(func() {
					if _, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + $1 WHERE id = 1`, i); err != nil {
						held.Done()
						return
					}
					conn, err := db.Conn(p.Context())
					if err != nil {
						held.Done()
						return
					}
					defer func() { _ = conn.Close() }()
					held.Done()
					held.Wait()
					_, _ = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				})
			}
			done.Wait()
			return nil
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal != nil || !res.Violated || res.Kind != "progress" {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Two connections come back at one instant while one process waits, so one
// of them goes idle, and two processes that a timer wakes later both ask
// for it.
func TestPoolExploresARaceForAConnectionLeftIdleByTwoGivers(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"h1", "h2"} {
			s.Manual(name, 1, func(p *Proc) error {
				conn, err := db.Conn(p.Context())
				if err != nil {
					return err
				}
				if _, err := conn.ExecContext(p.Context(), `SELECT n FROM c WHERE id = 1`); err != nil {
					return err
				}
				time.Sleep(2 * time.Millisecond)
				return conn.Close()
			})
		}
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(10 * time.Millisecond)
			return nil
		})
		for _, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(3 * time.Millisecond)
				_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
}

// A cap set or lifted while the processes run would leave the waits to
// database/sql again, so the run is refused.
func TestPoolRefusesLimitsSetWhileProcessesRun(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			db.SetMaxOpenConns(0)
			return conn.Close()
		})
		for i, name := range []string{"x1", "x2"} {
			s.Manual(name, 1, func(p *Proc) error {
				time.Sleep(time.Duration(i+1) * time.Millisecond)
				_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), "while the processes ran") {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// SetMaxIdleConns(0) stores the same limit for every value of zero or
// less, so a process setting it while the processes run is refused as well.
func TestPoolRefusesNoIdleSetWhileProcessesRun(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Manual("worker", 1, func(p *Proc) error {
			db.SetMaxIdleConns(0)
			_, err := db.ExecContext(p.Context(), `INSERT INTO c VALUES (1, 0)`)
			return err
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), "SetMaxIdleConns was called") {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A capped pool reuses a session when database/sql would: its lifetime
// ends only once it is past, and its idle time only when the pool's cleaner
// runs, at least a second after the session went idle. LAST_INSERT_ID() of
// the second statement tells whether it ran on the first one's session, on
// a pool left to database/sql and on one detest enforces the cap of, which
// the process never reaches.
func TestPoolReusesASessionAsDatabaseSQLDoes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		set   func(db *sql.DB)
		sleep time.Duration
		want  int64
	}{
		{"idle past its idle time before the cleaner runs", func(db *sql.DB) { db.SetConnMaxIdleTime(time.Millisecond) }, 5 * time.Millisecond, 1},
		{"idle past its idle time when the cleaner ran", func(db *sql.DB) { db.SetConnMaxIdleTime(time.Millisecond) }, 2 * time.Second, 0},
		{"at the end of its lifetime", func(db *sql.DB) { db.SetConnMaxLifetime(time.Hour) }, time.Hour, 1},
		{"past its lifetime", func(db *sql.DB) { db.SetConnMaxLifetime(time.Hour) }, time.Hour + time.Nanosecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, limit := range []int{0, 1} {
				var got []int64
				res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
					db, _ := s.DB("app", mysql.New())
					db.SetMaxOpenConns(limit)
					tc.set(db)
					mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY AUTO_INCREMENT, n int)`)
					s.Manual("a", 1, func(p *Proc) error {
						if _, err := db.ExecContext(p.Context(), `INSERT INTO c (n) VALUES (1)`); err != nil {
							return err
						}
						time.Sleep(tc.sleep)
						var id int64
						if err := db.QueryRowContext(p.Context(), `SELECT LAST_INSERT_ID()`).Scan(&id); err != nil {
							return err
						}
						got = append(got, id)
						return nil
					})
				}, []Option{EagerStart(false)}, nil, 0)
				if res.Fatal != nil || res.Violated || !slices.Equal(got, []int64{tc.want}) {
					t.Fatalf("capped at %d: got %v, want [%d]: %s", limit, got, tc.want, res.report())
				}
			}
		})
	}
}

// A session kept from an earlier run starts each run as new, so whether it
// outlives SetConnMaxLifetime does not depend on how long the earlier runs
// took. The writer gives its session back before the lifetime ends in
// every run, and the reader then reads its LAST_INSERT_ID().
func TestPoolStartsTheSessionsKeptFromEarlierRunsAsNew(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	seen := map[int64]bool{}
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysql.New())
		db.SetMaxOpenConns(1)
		db.SetConnMaxLifetime(1500 * time.Microsecond)
		mustExec(t, db, `CREATE TABLE c (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
		s.Manual("writer", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `INSERT INTO c (n) VALUES (1)`); err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			return conn.Close()
		})
		s.Manual("reader", 1, func(p *Proc) error {
			time.Sleep(1200 * time.Microsecond)
			var id int64
			if err := db.QueryRowContext(p.Context(), `SELECT LAST_INSERT_ID()`).Scan(&id); err != nil {
				return err
			}
			mu.Lock()
			seen[id] = true
			mu.Unlock()
			return nil
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || !res.Complete || res.Runs < 2 {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
	if len(seen) != 1 || !seen[1] {
		t.Fatalf("the reader saw LAST_INSERT_ID() %v, want 1 in every run", seen)
	}
}

// A process gives its connection back while another waits, and asks for
// one again within the same step. database/sql hands the connection to the
// waiter, so the giver's second statement runs after the waiter's.
func TestPoolHandsAConnectionToTheWaitersOfItsReturn(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, st := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		var asked, waited bool
		s.Seed(func() {
			asked, waited = false, false
			mustExec(t, db, `INSERT INTO c VALUES (1, 0)`)
		})
		s.Manual("g", 1, func(p *Proc) error {
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE c SET n = 1 WHERE id = 1`); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			// Nothing ran since the commit gave the connection back, so w
			// waits for it if it asked.
			waited = asked
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = 3 WHERE id = 1`)
			return err
		})
		s.Manual("w", 1, func(p *Proc) error {
			asked = true
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = 2 WHERE id = 1`)
			return err
		})
		s.AtQuiescence(func(state *State) error {
			row, _ := state.Row(st, "c", 1)
			if n := row.Int64("n"); waited && n != 3 {
				return fmt.Errorf("g took the connection it gave back to w: n = %d", n)
			}
			return nil
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || res.Violated || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process holds the only connection in a transaction or rows whose
// context has a deadline, and pings with no deadline. database/sql gives
// the connection back once the deadline ends the transaction or the rows,
// so the ping gets it, as it does when a waiter holding a mutex the holder
// asks for waits on the same pool. With no context that can end, the
// process waits for itself, which is reported.
func TestPoolLeavesAWaitAHolderContextEndsToTheClock(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, s *Sim) *sql.DB {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		return db
	}
	for _, tc := range []struct {
		name  string
		model func(t *testing.T, s *Sim)
		cycle bool
	}{
		{"a transaction", func(t *testing.T, s *Sim) {
			db := setup(t, s)
			s.Manual("a", 1, func(p *Proc) error {
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
				defer cancel()
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := db.Ping(); err != nil {
					t.Errorf("the ping ended with %v", err)
				}
				return nil
			})
		}, false},
		{"rows", func(t *testing.T, s *Sim) {
			db := setup(t, s)
			s.Manual("a", 1, func(p *Proc) error {
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
				defer cancel()
				rows, err := db.QueryContext(ctx, `SELECT id FROM c`)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				if err := db.Ping(); err != nil {
					t.Errorf("the ping ended with %v", err)
				}
				return nil
			})
		}, false},
		{"a waiter holding a mutex", func(t *testing.T, s *Sim) {
			db := setup(t, s)
			mu := s.Mutex("m")
			s.Manual("holder", 1, func(p *Proc) error {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
				defer cancel()
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				time.Sleep(time.Millisecond)
				mu.Lock()
				defer mu.Unlock()
				return nil
			})
			s.Manual("w", 1, func(p *Proc) error {
				mu.Lock()
				defer mu.Unlock()
				if err := db.Ping(); err != nil {
					t.Errorf("the ping ended with %v", err)
				}
				return nil
			})
		}, false},
		{"no context that can end", func(t *testing.T, s *Sim) {
			db := setup(t, s)
			s.Manual("a", 1, func(p *Proc) error {
				tx, err := db.BeginTx(context.Background(), nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				return db.Ping()
			})
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, _ := exploreBubble(t, tc.model, []Option{EagerStart(false)}, nil, 0)
			switch {
			case res.Fatal != nil:
				t.Fatalf("got %v", res.Fatal)
			case tc.cycle && (!res.Violated || !strings.Contains(res.Err.Error(), "blocked forever waiting for a connection")):
				t.Fatalf("got %s, want the wait reported", poolOutcome(res))
			case !tc.cycle && (res.Violated || !res.Complete):
				t.Fatalf("got %s", poolOutcome(res))
			}
		})
	}
}

// A waiter woken for a connection given back crashes before it takes it,
// while another began to wait after the wake, which then gets it.
func TestPoolWakesAWaiterLeftAConnectionByACrashedOne(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			return conn.Close()
		})
		for _, name := range []string{"a", "b"} {
			s.Manual(name, 1, func(p *Proc) error {
				_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false), MaxCrashes(1)})
	if res.Fatal != nil || res.Violated || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process waits for a pool of two holding a mutex that one of the
// holders then asks for. The other holder still gives its connection back,
// which ends the wait, so that is no cycle of waits.
func TestPoolKeepsAWaitThatAnotherHolderEnds(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		mu := s.Mutex("m")
		s.Manual("a", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(2 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			return nil
		})
		s.Manual("b", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			return conn.Close()
		})
		s.Manual("w", 1, func(p *Proc) error {
			mu.Lock()
			defer mu.Unlock()
			time.Sleep(time.Millisecond)
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || res.Violated || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// The lifetimes detest applies to the sessions it keeps are read at the
// start of a run, so changing them while the processes run is refused too.
func TestPoolRefusesSessionLimitsSetWhileProcessesRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(*sql.DB)
	}{
		{"SetConnMaxLifetime", func(db *sql.DB) { db.SetConnMaxLifetime(0) }},
		{"SetConnMaxIdleTime", func(db *sql.DB) { db.SetConnMaxIdleTime(time.Hour) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
				db, _ := s.DB("app", postgres.New())
				db.SetMaxOpenConns(1)
				db.SetConnMaxLifetime(time.Minute)
				mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
				s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
				s.Manual("setter", 1, func(p *Proc) error {
					if _, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
						return err
					}
					tc.set(db)
					return nil
				})
			}, []Option{EagerStart(false)}, nil, 0)
			if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), tc.name+" was called") {
				t.Fatalf("got %v, %s", res.Fatal, res.report())
			}
		})
	}
}

// Two goroutines each take a connection of a pool of three and ask for the
// third, and both then wait for one more with a deadline, which ends the
// waits. Each runs a statement of its own first, which tells them apart.
func TestPoolExploresHoldersWhoseWaitsEnd(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(3)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("worker", 1, func(p *Proc) error {
			var held, done sync.WaitGroup
			held.Add(2)
			for i := range 2 {
				done.Go(func() {
					if _, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + $1 WHERE id = 1`, i); err != nil {
						held.Done()
						return
					}
					first, err := db.Conn(p.Context())
					held.Done()
					if err != nil {
						return
					}
					defer func() { _ = first.Close() }()
					held.Wait()
					ctx, cancel := context.WithTimeout(p.Context(), time.Millisecond)
					defer cancel()
					for {
						conn, err := db.Conn(ctx)
						if err != nil {
							break
						}
						defer func() { _ = conn.Close() }()
					}
					_, _ = first.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				})
			}
			done.Wait()
			return nil
		})
	}, []Option{EagerStart(false)})
}

// A process gives back a connection it took in an earlier step, takes one
// again and asks for another, all in one step. It holds a connection while
// it waits, which is the pool's deadlock, so it is reported as one.
func TestPoolReportsAHolderAcrossStepsAsAProgressViolation(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("a", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			_ = conn.Close()
			conn, err = db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal != nil || !res.Violated || res.Kind != "progress" {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process that holds the pool's connection and asks for another with a
// deadline goes on with the connection it holds once the deadline ends its
// wait.
func TestPoolKeepsAHolderWhoseWaitEndsOnADeadline(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("a", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			ctx, cancel := context.WithTimeout(p.Context(), time.Millisecond)
			defer cancel()
			_ = db.PingContext(ctx)
			_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process hands its connection to the one waiting, which gives it back
// idle once done, and the giver later asks for it with another process.
func TestPoolExploresAGiverAfterItsHandOutEnded(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("g", 1, func(p *Proc) error {
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(2 * time.Millisecond)
			if err := tx.Commit(); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(5 * time.Millisecond)
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
}

// A process gives one connection back to the one waiting and another back
// idle, and then asks for the idle one with a process a timer woke with
// it.
func TestPoolExploresAGiverThatMovedAgain(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("g", 1, func(p *Proc) error {
			c1, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			c2, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := c1.ExecContext(p.Context(), `SELECT n FROM c WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(2 * time.Millisecond)
			_ = c1.Close()
			_ = c2.Close()
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(2 * time.Millisecond)
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
}

// The waiter gets a new connection in place of one past
// SetConnMaxLifetime, and asks the pool for another while it holds it.
// That is the pool's deadlock, so it is reported as one.
func TestPoolReportsAHolderOfAReplacedConnectionAsAProgressViolation(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		db.SetConnMaxLifetime(time.Millisecond)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			return conn.Close()
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal != nil || !res.Violated || res.Kind != "progress" {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process gives back a connection past SetConnMaxLifetime while another
// waits, which is closed and replaced for the waiter, and then asks for
// another, which it waits for behind the waiter.
func TestPoolKeepsAGiverThatWaitsAgainAfterAReplacement(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		db.SetConnMaxLifetime(time.Millisecond)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("g", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			_ = conn.Close()
			time.Sleep(time.Millisecond)
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(3 * time.Millisecond)
			_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process hands one connection to the one waiting, which keeps it, and
// later waits behind another process that took the pool's other
// connection.
func TestPoolExploresAGiverWaitingBehindAnotherTake(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("g", 1, func(p *Proc) error {
			c1, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			_ = c1.Close()
			time.Sleep(2 * time.Millisecond)
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("h", 1, func(p *Proc) error {
			c2, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			time.Sleep(2 * time.Millisecond)
			return c2.Close()
		})
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond / 2)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(5 * time.Millisecond)
			_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(5 * time.Millisecond / 2)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(5 * time.Millisecond)
			_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
}

// A process hands one connection to the one waiting, which keeps it, while
// another gives the pool's other connection back idle and sleeps, and the
// giver and a third process woken with it ask for that connection.
func TestPoolExploresAGiverAskingInTheStepOfItsHandOut(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("g", 1, func(p *Proc) error {
			c1, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			_ = c1.Close()
			time.Sleep(time.Millisecond)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(3 * time.Millisecond)
			_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("h", 1, func(p *Proc) error {
			c2, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond / 2)
			_ = c2.Close()
			time.Sleep(10 * time.Millisecond)
			return nil
		})
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond / 2)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(10 * time.Millisecond)
			_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(2 * time.Millisecond)
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			time.Sleep(3 * time.Millisecond)
			_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
}

// A process waits for the pool's connection, is handed it, gives it back
// idle after a Ping and takes it again for its statement.
func TestPoolKeepsAWaiterThatPingsAfterItsHandOut(t *testing.T) {
	t.Parallel()
	res, _ := explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("g", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(3 * time.Millisecond)
			return conn.Close()
		})
		s.Manual("w", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			if err := db.PingContext(p.Context()); err != nil {
				return err
			}
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)})
	if res.Fatal != nil || !res.Complete {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process holds the only connection and a goroutine it starts asks the
// pool for another: the pool's deadlock, whether or not a statement ran on
// the held connection first, and whether the process took the connection
// itself or a goroutine took it and handed it over.
func TestPoolReportsAHolderAndItsGoroutineAsAProgressViolation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body func(db *sql.DB, p *Proc) error
	}{
		{"a statement first", func(db *sql.DB, p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			var wg sync.WaitGroup
			wg.Go(func() { _, _ = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`) })
			wg.Wait()
			return nil
		}},
		{"the goroutine in the step of the take", func(db *sql.DB, p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			var wg sync.WaitGroup
			wg.Go(func() { _, _ = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`) })
			wg.Wait()
			return nil
		}},
		{"taken by a goroutine", func(db *sql.DB, p *Proc) error {
			ch := make(chan *sql.Conn, 1)
			go func() {
				conn, _ := db.Conn(p.Context())
				ch <- conn
			}()
			if conn := <-ch; conn != nil {
				defer func() { _ = conn.Close() }()
			}
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := wantSameExploration(t, func(t *testing.T, s *Sim) {
				db, _ := s.DB("app", postgres.New())
				db.SetMaxOpenConns(1)
				mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
				s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
				s.Manual("a", 1, func(p *Proc) error { return tc.body(db, p) })
			}, []Option{EagerStart(false)})
			if !res.Violated || res.Kind != "progress" {
				t.Fatalf("got %s", poolOutcome(res))
			}
		})
	}
}

// A process holds one connection of a pool of two, and it and a goroutine
// it starts each take another and then ask for a third. Whichever got the
// second, both end up waiting with nothing given back.
func TestPoolReportsARaceOfHoldersAsAProgressViolation(t *testing.T) {
	t.Parallel()
	res := wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("a", 1, func(p *Proc) error {
			first, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			defer func() { _ = first.Close() }()
			if _, err := first.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				if conn, err := db.Conn(p.Context()); err == nil {
					defer func() { _ = conn.Close() }()
				}
				_, _ = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			})
			runtime.Gosched()
			if conn, err := db.Conn(p.Context()); err == nil {
				defer func() { _ = conn.Close() }()
			}
			_, _ = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			wg.Wait()
			return nil
		})
	}, []Option{EagerStart(false)})
	if !res.Violated || res.Kind != "progress" {
		t.Fatalf("got %s", poolOutcome(res))
	}
}

// A process gives its connection back to the one waiting in a Ping, which
// gives it back at once, and asks for it again. A health check next to a
// worker is the same shape.
func TestPoolExploresAGiverWhoseWaiterPings(t *testing.T) {
	t.Parallel()
	for _, gosched := range []bool{false, true} {
		wantSameExploration(t, func(t *testing.T, s *Sim) {
			db, _ := s.DB("app", postgres.New())
			db.SetMaxOpenConns(1)
			mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
			s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
			s.Manual("g", 1, func(p *Proc) error {
				for range 2 {
					tx, err := db.BeginTx(p.Context(), nil)
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
						_ = tx.Rollback()
						return err
					}
					if err := tx.Commit(); err != nil {
						return err
					}
					if gosched {
						runtime.Gosched()
					}
				}
				return nil
			})
			s.Manual("w", 1, func(p *Proc) error { return db.PingContext(p.Context()) })
		}, []Option{EagerStart(false)})
	}
}

// Taking a connection of another pool between a hand-out and the next ask
// changes nothing about the first pool.
func TestPoolExploresAGiverThatTouchesAnotherPool(t *testing.T) {
	t.Parallel()
	wantSameExploration(t, func(t *testing.T, s *Sim) {
		adb, _ := s.DB("app", postgres.New())
		adb.SetMaxOpenConns(1)
		bdb, _ := s.DB("audit", postgres.New())
		bdb.SetMaxOpenConns(10)
		mustExec(t, adb, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, adb, `INSERT INTO c VALUES (1, 0)`) })
		for _, name := range []string{"a", "b"} {
			s.Manual(name, 1, func(p *Proc) error {
				if _, err := adb.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
					return err
				}
				if err := bdb.PingContext(p.Context()); err != nil {
					return err
				}
				_, err := adb.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}
	}, []Option{EagerStart(false)})
}

// A process holding a transaction's connection reads and writes through
// the pool beside it, on a pool of two, while another runs one statement.
func TestPoolExploresAHolderUsingThePoolBesideIt(t *testing.T) {
	t.Parallel()
	res := wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0), (2, 0), (3, 0)`) })
		s.Manual("h", 1, func(p *Proc) error {
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
				return err
			}
			var n int
			if err := db.QueryRowContext(p.Context(), `SELECT n FROM c WHERE id = 2`).Scan(&n); err != nil {
				return err
			}
			if _, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 2`); err != nil {
				return err
			}
			return tx.Commit()
		})
		s.Manual("w", 1, func(p *Proc) error {
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 3`)
			return err
		})
	}, []Option{EagerStart(false)})
	if !res.Complete || res.Violated {
		t.Fatalf("got %s", poolOutcome(res))
	}
}

// A wait for a connection ends with its context, as database/sql's does:
// a process alone that holds the connection and pings with a deadline
// after a sleep, a waiter that gives up before the connection comes back,
// and processes that each hold one and ask for another with the deadline
// of a request handler.
func TestPoolEndsAWaitWithItsContext(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, s *Sim, limit int) *sql.DB {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(limit)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (0, 0), (1, 0)`) })
		return db
	}
	for _, tc := range []struct {
		name  string
		model func(t *testing.T, s *Sim)
	}{
		{"a holder after a sleep", func(t *testing.T, s *Sim) {
			db := setup(t, s, 1)
			s.Manual("a", 1, func(p *Proc) error {
				time.Sleep(time.Millisecond)
				conn, err := db.Conn(p.Context())
				if err != nil {
					return err
				}
				defer func() { _ = conn.Close() }()
				ctx, cancel := context.WithTimeout(p.Context(), time.Millisecond)
				defer cancel()
				if err := db.PingContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
					// An error a process returns only ends it in the trace.
					t.Errorf("the ping ended with %v, want %v", err, context.DeadlineExceeded)
				}
				_, err = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				return err
			})
		}},
		{"a waiter that gives up", func(t *testing.T, s *Sim) {
			db := setup(t, s, 1)
			s.Manual("holder", 1, func(p *Proc) error {
				conn, err := db.Conn(p.Context())
				if err != nil {
					return err
				}
				if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
					return err
				}
				time.Sleep(3 * time.Millisecond)
				_ = conn.Close()
				var wg sync.WaitGroup
				wg.Go(func() { _, _ = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`) })
				wg.Wait()
				return nil
			})
			s.Manual("x", 1, func(p *Proc) error {
				time.Sleep(time.Millisecond)
				ctx, cancel := context.WithTimeout(p.Context(), time.Millisecond)
				defer cancel()
				_, _ = db.ExecContext(ctx, `UPDATE c SET n = n + 1 WHERE id = 1`)
				time.Sleep(10 * time.Millisecond)
				return nil
			})
		}},
		{"handlers holding one and asking for another", func(t *testing.T, s *Sim) {
			db := setup(t, s, 2)
			for i, name := range []string{"a", "b"} {
				s.Manual(name, 1, func(p *Proc) error {
					ctx, cancel := context.WithTimeout(p.Context(), 5*time.Second)
					defer cancel()
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						return err
					}
					defer func() { _ = tx.Rollback() }()
					if _, err := tx.ExecContext(ctx, `UPDATE c SET n = n + 1 WHERE id = $1`, i); err != nil {
						return err
					}
					if _, err := db.ExecContext(ctx, `UPDATE c SET n = n + 1 WHERE id = $1`, 1-i); err != nil {
						return nil // the handler answers 503
					}
					return tx.Commit()
				})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := wantSameExploration(t, tc.model, []Option{EagerStart(false)})
			if !res.Complete || res.Violated {
				t.Fatalf("got %s", poolOutcome(res))
			}
		})
	}
}

// A process reads rows, starts a goroutine that writes through the pool,
// lets the rows end, which gives the only connection back, and writes
// itself. Which of the two writes last is explored, so the order that
// breaks the invariant is found in every exploration.
func TestPoolFindsTheOrderOfAGiverAndItsGoroutine(t *testing.T) {
	t.Parallel()
	for _, yields := range []int{0, 100} {
		res := wantSameExploration(t, func(t *testing.T, s *Sim) {
			db, st := s.DB("app", postgres.New())
			db.SetMaxOpenConns(1)
			mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
			s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
			s.Manual("worker", 1, func(p *Proc) error {
				rows, err := db.QueryContext(p.Context(), `SELECT id FROM c ORDER BY id`)
				if err != nil {
					return err
				}
				var wg sync.WaitGroup
				wg.Go(func() { _, _ = db.ExecContext(p.Context(), `UPDATE c SET n = 1 WHERE id = 1`) })
				for range yields {
					runtime.Gosched()
				}
				for rows.Next() {
				}
				_ = rows.Close()
				_, err = db.ExecContext(p.Context(), `UPDATE c SET n = 2 WHERE id = 1`)
				wg.Wait()
				return err
			})
			s.AtQuiescence(func(state *State) error {
				row, _ := state.Row(st, "c", 1)
				if n := row.Int64("n"); n != 2 {
					return fmt.Errorf("the goroutine wrote last: n = %d", n)
				}
				return nil
			})
		}, []Option{EagerStart(false)})
		if !res.Violated {
			t.Fatalf("yields=%d: got %s", yields, poolOutcome(res))
		}
	}
}

// Two processes a timer wakes together: one gives its connection back and
// writes, the other writes. The violation found is replayed alike, which
// the runtime's order of waking them does not change.
func TestPoolReplaysTheOrderOfProcessesWokenTogether(t *testing.T) {
	t.Parallel()
	model := func(t *testing.T, s *Sim) {
		db, st := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("holder", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(p.Context(), `UPDATE c SET n = 5 WHERE id = 1`); err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			_ = conn.Close()
			_, err = db.ExecContext(p.Context(), `UPDATE c SET n = 2 WHERE id = 1`)
			return err
		})
		s.Manual("x", 1, func(p *Proc) error {
			time.Sleep(time.Millisecond)
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = 1 WHERE id = 1`)
			return err
		})
		s.AtQuiescence(func(state *State) error {
			row, _ := state.Row(st, "c", 1)
			if n := row.Int64("n"); n == 2 {
				return fmt.Errorf("the holder wrote last: n = %d", n)
			}
			return nil
		})
	}
	found := wantSameExploration(t, model, []Option{EagerStart(false)})
	if !found.Violated {
		t.Fatalf("got %s", poolOutcome(found))
	}
	for range 20 {
		res, _ := exploreBubble(t, model, []Option{EagerStart(false), Replay(found.Schedule)}, nil, 0)
		if !res.Violated || res.Err.Error() != found.Err.Error() {
			t.Fatalf("the replay of %q got %s", found.Schedule, poolOutcome(res))
		}
	}
}

// Two holders a timer wakes at the same instant give their sessions back,
// whose LAST_INSERT_ID() differ. The reader then gets the one given back
// last, which a replay of the schedule gives it again, though the runtime
// may run the holders in either order.
func TestPoolReplaysWhichSessionHoldersWokenTogetherGaveBack(t *testing.T) {
	t.Parallel()
	model := func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysql.New())
		db.SetMaxOpenConns(2)
		mustExec(t, db, `CREATE TABLE c (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
		var got int64
		for _, name := range []string{"h1", "h2"} {
			s.Manual(name, 1, func(p *Proc) error {
				conn, err := db.Conn(p.Context())
				if err != nil {
					return err
				}
				if _, err := conn.ExecContext(p.Context(), `INSERT INTO c (n) VALUES (1)`); err != nil {
					return err
				}
				time.Sleep(time.Millisecond)
				return conn.Close()
			})
		}
		s.Manual("reader", 1, func(p *Proc) error {
			time.Sleep(2 * time.Millisecond)
			return db.QueryRowContext(p.Context(), `SELECT LAST_INSERT_ID()`).Scan(&got)
		})
		s.AtQuiescence(func(*State) error {
			return fmt.Errorf("the reader read %d", got)
		})
	}
	found, _ := exploreBubble(t, model, []Option{EagerStart(false)}, nil, 0)
	if !found.Violated || found.Fatal != nil {
		t.Fatalf("got %s", poolOutcome(found))
	}
	for range 20 {
		res, _ := exploreBubble(t, model, []Option{EagerStart(false), Replay(found.Schedule)}, nil, 0)
		if !res.Violated || res.Err.Error() != found.Err.Error() {
			t.Fatalf("the replay of %q got %s, want %v", found.Schedule, poolOutcome(res), found.Err)
		}
	}
}

// Helper goroutines detest never sees each start a worker that writes
// through a capped pool that never fills. The workers are taken in as
// processes together, at their first call into detest, and named in the
// order of what that call does. The take of the pool says only which pool
// it is of, so the statement names them, and each name runs the same
// statement in every exploration, as on a pool with no cap.
func TestPoolNamesWorkersOfHelpersByTheirStatements(t *testing.T) {
	t.Parallel()
	seen := map[string]int{}
	for range 200 {
		res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
			db, _ := s.DB("app", postgres.New())
			db.SetMaxOpenConns(2)
			mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
			s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0), (2, 0)`) })
			s.Manual("a", 1, func(p *Proc) error {
				var helpers sync.WaitGroup
				for i := range 2 {
					helpers.Go(func() {
						var worker sync.WaitGroup
						worker.Go(func() {
							_, _ = db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = $1`, i+1)
						})
						worker.Wait()
					})
				}
				helpers.Wait()
				return nil
			})
			s.AtQuiescence(func(*State) error { return errors.New("stop at the first run") })
		}, []Option{EagerStart(false)}, nil, 0)
		if res.Fatal != nil {
			t.Fatalf("got %v", res.Fatal)
		}
		var writes []string
		for l := range strings.SplitSeq(res.Trace, "\n") {
			if strings.Contains(l, "update c") {
				writes = append(writes, strings.Join(strings.Fields(l), " "))
			}
		}
		seen[strings.Join(writes, " | ")]++
	}
	if len(seen) != 1 {
		t.Fatalf("the workers' names ran other statements across explorations: %v", seen)
	}
}

// Goroutines of one process each ping a pool of one connection. Their takes
// tell them apart by nothing but the order the runtime ran them in, so the
// run is refused rather than named by that order.
func TestPoolRefusesGoroutinesPingingAtOnce(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("a", 1, func(p *Proc) error {
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() { _ = db.PingContext(p.Context()) })
			}
			wg.Wait()
			_, err := db.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
			return err
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), "outside a statement") {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// The waiter gets the connection given back, with its session: MySQL's
// LAST_INSERT_ID() reads what the process before it inserted.
func TestPoolHandsTheWaiterTheSessionGivenBack(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	seen := map[int64]bool{}
	res := wantSameExploration(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysql.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int AUTO_INCREMENT PRIMARY KEY, n int)`)
		s.Manual("writer", 1, func(p *Proc) error {
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(p.Context(), `INSERT INTO c (n) VALUES (1)`); err != nil {
				return err
			}
			return tx.Commit()
		})
		s.Manual("reader", 1, func(p *Proc) error {
			var id int64
			if err := db.QueryRowContext(p.Context(), `SELECT LAST_INSERT_ID()`).Scan(&id); err != nil {
				return err
			}
			mu.Lock()
			seen[id] = true
			mu.Unlock()
			return nil
		})
	}, []Option{EagerStart(false)})
	if !res.Complete || res.Violated || !seen[1] {
		t.Fatalf("got %s, LAST_INSERT_ID() read %v", poolOutcome(res), seen)
	}
}

// A handler holds the only connection in a transaction and retries a
// statement through the pool on a timeout, which ends each wait on the
// clock and never gets the connection. The retries are bounded as one wait
// of the scheduler's, so the run ends with a progress violation, also with
// another process blocked outside detest for ever.
func TestPoolReportsAWaitRetriedForEver(t *testing.T) {
	t.Parallel()
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprintf("another blocked %v", blocked), func(t *testing.T) {
			t.Parallel()
			res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
				db, _ := s.DB("app", postgres.New())
				db.SetMaxOpenConns(1)
				mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
				s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
				if blocked {
					s.Manual("stuck", 1, func(p *Proc) error {
						<-make(chan struct{})
						return nil
					})
				}
				s.Manual("handler", 1, func(p *Proc) error {
					tx, err := db.BeginTx(p.Context(), nil)
					if err != nil {
						return err
					}
					defer func() { _ = tx.Rollback() }()
					for {
						ctx, cancel := context.WithTimeout(p.Context(), time.Hour)
						_, err := db.ExecContext(ctx, `UPDATE c SET n = n + 1 WHERE id = 1`)
						cancel()
						if err == nil {
							return tx.Commit()
						}
						if p.Context().Err() != nil {
							return nil
						}
					}
				})
			}, []Option{EagerStart(false)}, nil, 0)
			if res.Fatal != nil || !res.Violated || res.Kind != "progress" {
				t.Fatalf("got %s", poolOutcome(res))
			}
		})
	}
}
