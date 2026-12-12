package detest

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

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

const poolWaitersRefusal = "which detest cannot choose or replay"

// database/sql hands a returned connection to a random one of the processes
// waiting for it, so two waiting at once is refused rather than explored as
// whichever order the runtime drew.
func TestPoolRefusesASecondWaiter(t *testing.T) {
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
			res, _ := exploreBubble(t, incrementersModel(3, 1, tc.choose), tc.opts, nil, 0)
			if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
				t.Fatalf("got %v, %s", res.Fatal, res.report())
			}
		})
	}
}

// With at most one process waiting at a time, the pool hands the connection
// to that one, and the exploration goes on.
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
// point, while two processes that woke at earlier instants wait for it, so
// the refusal is taken when the connection goes back rather than when the
// scheduler next looks.
func TestPoolRefusesAGiveBackWithoutAYieldPoint(t *testing.T) {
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
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Goroutines a process starts in one step ask for a connection in the order
// the runtime runs them, so the one that takes the connection the rows gave
// back and the one left waiting are the runtime's choice.
func TestPoolRefusesGoroutinesRacingForAConnection(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Processes that each hold a connection and ask the pool for another wait
// at once, but no connection is ever given back, so nothing is drawn at
// random and the deadlock is reported.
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
// the connection is given back is its only waiter, so the hand-out is no
// choice of the runtime and the exploration goes on.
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

// Two processes that timers wake together race for the pool's free
// connection, and the one that took it may reach the driver only after the
// other began to wait.
func TestPoolRefusesProcessesWokenTogether(t *testing.T) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// The process that won the race for the connection holds it across a
// sleep before its first statement, so the scheduler looks again only at a
// later instant, which tells nothing about when the other began to wait.
func TestPoolRefusesAWinnerThatSleepsBeforeItsStatement(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// The process that won the race for pool a's connection then waits for
// pool b, which a holder gives back later, so it is no deadlock of pool a
// and the race for a is refused.
func TestPoolRefusesARaceWhoseWinnerWaitsForAnotherPool(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Under EagerStart a refused race still starts the exploration over
// without it first, since an eager start can make a process wait that a
// lazy one would not.
func TestPoolRefusalStartsOverWithoutEagerStart(t *testing.T) {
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

// The process that won the race asks the same pool for a second connection
// with a deadline, so its wait ends and it goes on with the connection it
// won. Its wait is its own, but the other's wait after the take is not.
func TestPoolRefusesARaceWhoseWinnerWaitsForItsOwnPool(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process that gives its connection back to the one waiting and then
// asks the pool for another waits after the move of its own, which decides
// nothing at random, so the exploration goes on.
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

// A connection given back past SetConnMaxLifetime is closed, and
// database/sql's own goroutine opens the one it hands to the single
// waiter, which is no race either.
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
// another before any statement, which is the pool's deadlock with no
// connection ever given back, so it is reported as one.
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
			for range 2 {
				done.Go(func() {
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
// of them goes idle. Two processes that a timer wakes later race for it,
// and the one that took it is recorded although a giver counted a waiter.
func TestPoolRefusesARaceForAConnectionLeftIdleByTwoGivers(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Two goroutines each ping the pool, one after the other, and then race for
// its connection. The one that lost took and gave back a connection in the
// step, but holds none and handed none to a waiter, so its wait is the
// race's.
func TestPoolRefusesARaceAfterPings(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("worker", 1, func(p *Proc) error {
			var mu sync.Mutex
			var pinged, done sync.WaitGroup
			pinged.Add(2)
			for range 2 {
				done.Go(func() {
					mu.Lock()
					_ = db.PingContext(p.Context())
					mu.Unlock()
					pinged.Done()
					pinged.Wait()
					conn, err := db.Conn(p.Context())
					if err != nil {
						return
					}
					defer func() { _ = conn.Close() }()
					_, _ = conn.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`)
				})
			}
			done.Wait()
			return nil
		})
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// SetMaxOpenConns(0) lifts the cap but keeps the processes already
// waiting, and the connection given back next still goes to a random one.
func TestPoolRefusesAGiveBackAfterTheCapIsLifted(t *testing.T) {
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
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// Two goroutines each take a connection of a pool of three and race for
// the third, and both then wait for one more with a deadline. Their waits
// are let stand as a deadlock, but when the deadlines end them the winner
// of the race goes on, so the race is refused then.
func TestPoolRefusesARaceOfHoldersOnceTheirWaitsEnd(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(3)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		s.Seed(func() { mustExec(t, db, `INSERT INTO c VALUES (1, 0)`) })
		s.Manual("worker", 1, func(p *Proc) error {
			var held, done sync.WaitGroup
			held.Add(2)
			for range 2 {
				done.Go(func() {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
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
// deadline raced nobody, so it goes on with the connection it holds once
// the deadline ends its wait.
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
// idle once done. The hand-out ended there, so when the giver later races
// another process for the idle connection and waits, its wait is the
// race's.
func TestPoolRefusesARaceAfterAHandOutEnded(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process gives one connection back to the one waiting and another back
// idle, and then races a process a timer woke with it for the idle one.
// Its later move ends the hand-out it expected, so a take of the first
// connection after that does not let its wait stand.
func TestPoolRefusesARaceAfterTheGiverMovedAgain(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// database/sql's own goroutine opens the connection that replaces one past
// SetConnMaxLifetime and hands it to the single waiter, which then asks the
// pool for another while it holds it. That is the pool's deadlock, so it is
// reported as one, although no ResetSession told who took the connection.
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
// waits, which database/sql closes and replaces for the waiter, and once
// the waiter has it asks for another. The waiter got the replacement in place of the one
// given back, so the giver waits behind it alone and the exploration goes
// on.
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
// later waits behind another process that took the pool's other connection
// free. Its wait is behind that take, not behind its hand-out, so it is
// refused as a wait after another took a free connection.
func TestPoolRefusesAGiverWaitingBehindAnotherTake(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process hands one connection to the one waiting, which keeps it, while
// another gives the pool's other connection back idle and sleeps, and the
// giver and a third process woken with it race for that connection. The
// giver's wait may be behind the third's take rather than its hand-out, so
// the run is refused once the wait ends.
func TestPoolRefusesAGiverRacingInTheStepOfItsHandOut(t *testing.T) {
	t.Parallel()
	res, _ := exploreBubble(t, func(t *testing.T, s *Sim) {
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
	}, []Option{EagerStart(false)}, nil, 0)
	if res.Fatal == nil || !strings.Contains(res.Fatal.Error(), poolWaitersRefusal) {
		t.Fatalf("got %v, %s", res.Fatal, res.report())
	}
}

// A process waits for the pool's connection, is handed it, gives it back
// idle after a Ping and takes it again for its statement, all at the
// instant of the hand-out. It waited before the give-back and its later
// take is free with none waiting, so the exploration goes on.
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
