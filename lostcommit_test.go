package detest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/k1LoW/detest/db/postgres"
)

// chargeModel declares a checkout that records a charge in a transaction and
// retries the transaction once when it fails, and the invariant that the
// order is charged once.
func chargeModel(srv Server, insert string) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", srv)
		mustExec(t, db, `CREATE TABLE charges (id int PRIMARY KEY, order_id text NOT NULL)`)
		s.Manual("checkout", 1, func(p *Proc) error {
			charge := func(id int) error {
				tx, err := db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(p.Context(), insert, id); err != nil {
					return err
				}
				return tx.Commit()
			}
			if err := charge(1); err != nil {
				return charge(2)
			}
			return nil
		})
		s.AtQuiescence(func(st *State) error {
			if n := len(st.Rows(store, "charges")); n != 1 {
				return fmt.Errorf("order o1 charged %d times", n)
			}
			return nil
		})
	}
}

// A retry after a commit whose acknowledgement was lost charges twice.
func TestLostCommitIsRetriedTwice(t *testing.T) {
	for _, c := range []struct {
		name, insert string
		srv          Server
	}{
		{"postgres", `INSERT INTO charges VALUES ($1, 'o1')`, postgres.New()},
		{"mysql", `INSERT INTO charges VALUES (?, 'o1')`, mysqlBin()},
	} {
		t.Run(c.name, func(t *testing.T) {
			Explore(t, func(t *testing.T, s *Sim) {
				chargeModel(c.srv, c.insert)(t, s)
				s.ExpectViolation("charged 2 times")
			}, MaxLostCommits(1))
		})
	}
}

// Without MaxLostCommits every commit is acknowledged.
func TestNoLostCommitByDefault(t *testing.T) {
	Explore(t, chargeModel(postgres.New(), `INSERT INTO charges VALUES ($1, 'o1')`))
}

// The commit whose acknowledgement is lost is applied, so another statement
// sees its row while Commit returned ErrConnLost. The connection the next
// statement gets from a pool of one has a new connection's state, so
// LAST_INSERT_ID() is 0 rather than the id the commit generated.
func TestLostCommitIsApplied(t *testing.T) {
	seen := map[string]bool{}
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysqlBin())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE marks (id INT AUTO_INCREMENT PRIMARY KEY, v INT)`)
		s.Manual("writer", 1, func(p *Proc) error {
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.Exec(`INSERT INTO marks (v) VALUES (1)`); err != nil {
				return err
			}
			commitErr := tx.Commit()
			if commitErr != nil && !errors.Is(commitErr, ErrConnLost) {
				return commitErr
			}
			var n, id int
			if err := db.QueryRowContext(p.Context(), `SELECT count(*), LAST_INSERT_ID() FROM marks`).Scan(&n, &id); err != nil {
				return err
			}
			seen[fmt.Sprintf("err=%v rows=%d last=%d", commitErr != nil, n, id)] = true
			return nil
		})
	}, MaxLostCommits(1))
	want := map[string]bool{"err=false rows=1 last=1": true, "err=true rows=1 last=0": true}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("outcomes: %v, want %v", seen, want)
	}
}

// Any commit may lose its acknowledgement, including one of a transaction
// that wrote nothing, and the budget bounds how many do per run.
func TestLostCommitBudget(t *testing.T) {
	lost := map[int]bool{}
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE marks (id int PRIMARY KEY)`)
		s.Manual("reader", 1, func(p *Proc) error {
			n := 0
			for range 3 {
				tx, err := db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(`SELECT count(*) FROM marks`); err != nil {
					return err
				}
				if err := tx.Commit(); errors.Is(err, ErrConnLost) {
					n++
				} else if err != nil {
					return err
				}
			}
			lost[n] = true
			return nil
		})
	}, MaxLostCommits(2))
	if !lost[0] || !lost[1] || !lost[2] || lost[3] {
		t.Fatalf("lost commits per run: %v, want 0, 1 and 2", lost)
	}
}

// A transaction that only locks a row around a call to another service
// writes nothing, and a retry after its lost commit still repeats the call.
func TestLostCommitOfTxThatWritesNothing(t *testing.T) {
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE orders (id int PRIMARY KEY)`)
		pay := s.External("payments")
		charged := 0
		s.Seed(func() {
			mustExec(t, db, `INSERT INTO orders VALUES (1)`)
			charged = 0
		})
		s.Manual("checkout", 1, func(p *Proc) error {
			charge := func() error {
				tx, err := db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(p.Context(), `SELECT id FROM orders WHERE id = 1 FOR UPDATE`); err != nil {
					return err
				}
				if err := pay.Do(p, "charge o1", func() error { charged++; return nil }); err != nil {
					return err
				}
				return tx.Commit()
			}
			if err := charge(); err != nil {
				return charge()
			}
			return nil
		})
		s.AtQuiescence(func(*State) error {
			if charged > 1 {
				return fmt.Errorf("order o1 charged %d times", charged)
			}
			return nil
		})
		s.ExpectViolation("charged 2 times")
	}, MaxLostCommits(1), MaxFailures(0))
}

// cappedRetryModel shares a pool of one connection between writers, which
// increment a counter and retry once after a lost commit, and with read, a
// reader of the counter. The invariant fails when the reader read it
// between a lost commit and its retry. No more than one process waits for
// the connection at a time, as database/sql hands it to a random one of
// several.
func cappedRetryModel(read bool, writers ...string) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE c (id int PRIMARY KEY, n int)`)
		var lost bool
		var saw int
		s.Seed(func() {
			mustExec(t, db, `INSERT INTO c VALUES (1, 0)`)
			lost, saw = false, -1
		})
		for _, name := range writers {
			s.Manual(name, 1, func(p *Proc) error {
				inc := func() error {
					tx, err := db.BeginTx(p.Context(), nil)
					if err != nil {
						return err
					}
					defer func() { _ = tx.Rollback() }()
					if _, err := tx.ExecContext(p.Context(), `UPDATE c SET n = n + 1 WHERE id = 1`); err != nil {
						return err
					}
					return tx.Commit()
				}
				err := inc()
				if !errors.Is(err, ErrConnLost) {
					return err
				}
				lost = true
				return inc()
			})
		}
		if read {
			s.Manual("reader", 1, func(p *Proc) error {
				return db.QueryRowContext(p.Context(), `SELECT n FROM c WHERE id = 1`).Scan(&saw)
			})
		}
		s.AtQuiescence(func(*State) error {
			if lost && saw == 1 {
				return fmt.Errorf("the reader read the counter between the lost commit and the retry")
			}
			return nil
		})
	}
}

// A lost commit on a capped pool leaves the explorations deterministic. The
// connection goes back to the pool as after any commit, rather than being
// closed and replaced from database/sql's own goroutine, so the process
// that retries waits behind the one already waiting, and every exploration
// finds the violation and its schedule replays to it.
func TestLostCommitOnCappedPool(t *testing.T) {
	t.Run("writers", func(t *testing.T) {
		for range 10 {
			res, _ := exploreBubble(t, cappedRetryModel(false, "a", "b"), []Option{MaxLostCommits(2), EagerStart(false)}, nil, 0)
			if res.Fatal != nil || res.Violated || !res.Complete {
				t.Fatalf("fatal %v, violated %v: %s", res.Fatal, res.Violated, res.report())
			}
		}
	})
	t.Run("reader", func(t *testing.T) {
		model := cappedRetryModel(true, "a")
		opts := []Option{MaxLostCommits(1), EagerStart(false)}
		var schedule string
		for range 20 {
			res, _ := exploreBubble(t, model, opts, nil, 0)
			if res.Fatal != nil || !res.Violated {
				t.Fatalf("fatal %v, violated %v: %s", res.Fatal, res.Violated, res.report())
			}
			schedule = res.Schedule
		}
		for range 20 {
			res, _ := exploreBubble(t, model, append([]Option{Replay(schedule)}, opts...), nil, 0)
			if res.Fatal != nil || !res.Violated {
				t.Fatalf("replay of %q: fatal %v, violated %v", schedule, res.Fatal, res.Violated)
			}
		}
	})
}

// A *sql.Conn that held the connection of a lost commit fails every later
// call, a ping and a prepare included, as the real driver closed the connection, while the pool hands out
// a usable one with a new connection's state.
func TestLostCommitClosesHeldConn(t *testing.T) {
	seen := map[string]bool{}
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysqlBin())
		mustExec(t, db, `CREATE TABLE marks (id INT AUTO_INCREMENT PRIMARY KEY, v INT)`)
		s.Manual("writer", 1, func(p *Proc) error {
			conn, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			tx, err := conn.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO marks (v) VALUES (1)`); err != nil {
				return err
			}
			if err := tx.Commit(); !errors.Is(err, ErrConnLost) {
				seen[fmt.Sprintf("commit=%v", err)] = true
				return conn.Close()
			}
			retry, retryErr := conn.BeginTx(p.Context(), nil)
			if retryErr == nil {
				_ = retry.Rollback()
			}
			_, execErr := conn.ExecContext(p.Context(), `INSERT INTO marks (v) VALUES (2)`)
			pingErr := conn.PingContext(p.Context())
			_, prepErr := conn.PrepareContext(p.Context(), `SELECT 1`)
			if err := conn.Close(); err != nil {
				return err
			}
			var n, id int
			if err := db.QueryRowContext(p.Context(), `SELECT count(*), LAST_INSERT_ID() FROM marks`).Scan(&n, &id); err != nil {
				return err
			}
			seen[fmt.Sprintf("lost begin=%v exec=%v ping=%v prepare=%v rows=%d last=%d", errors.Is(retryErr, ErrConnLost), errors.Is(execErr, ErrConnLost), errors.Is(pingErr, ErrConnLost), errors.Is(prepErr, ErrConnLost), n, id)] = true
			return nil
		})
	}, MaxLostCommits(1))
	want := map[string]bool{"commit=<nil>": true, "lost begin=true exec=true ping=true prepare=true rows=1 last=0": true}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("outcomes: %v, want %v", seen, want)
	}
}

// A *sql.Conn the declaration took is held across runs, and a commit whose
// acknowledgement was lost fails its later calls in that run only.
func TestLostCommitHeldConnAcrossRuns(t *testing.T) {
	seen := map[string]bool{}
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE marks (id int PRIMARY KEY)`)
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		s.Manual("writer", 1, func(p *Proc) error {
			out := ""
			defer func() { seen[out] = true }()
			for i := range 2 {
				tx, err := conn.BeginTx(p.Context(), nil)
				if err != nil {
					out += fmt.Sprintf("begin %d: %v", i, err)
					return nil
				}
				if _, err := tx.ExecContext(p.Context(), `INSERT INTO marks VALUES ($1)`, i); err != nil {
					return err
				}
				if err := tx.Commit(); errors.Is(err, ErrConnLost) {
					_, err := conn.ExecContext(p.Context(), `SELECT 1`)
					out += fmt.Sprintf("lost %d, then %v %v", i, errors.Is(err, ErrConnLost), errors.Is(conn.PingContext(p.Context()), ErrConnLost))
					return nil
				} else if err != nil {
					return err
				}
			}
			out += "acknowledged"
			return nil
		})
	}, MaxLostCommits(1))
	want := map[string]bool{"acknowledged": true, "lost 0, then true true": true, "lost 1, then true true": true}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("outcomes: %v, want %v", seen, want)
	}
}

// The pool discards the connection of a lost commit when another is idle, as
// it does the closed connection of the real driver, so the next statement
// runs on the idle one and reads its LAST_INSERT_ID().
func TestLostCommitLeavesIdleConnNext(t *testing.T) {
	seen := map[string]bool{}
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysqlBin())
		mustExec(t, db, `CREATE TABLE marks (id INT AUTO_INCREMENT PRIMARY KEY, v INT)`)
		s.Manual("writer", 1, func(p *Proc) error {
			a, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			b, err := db.Conn(p.Context())
			if err != nil {
				return err
			}
			if _, err := a.ExecContext(p.Context(), `INSERT INTO marks (v) VALUES (1)`); err != nil {
				return err
			}
			if err := a.Close(); err != nil {
				return err
			}
			tx, err := b.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			commitErr := tx.Commit()
			if commitErr != nil && !errors.Is(commitErr, ErrConnLost) {
				return commitErr
			}
			if err := b.Close(); err != nil {
				return err
			}
			var id int
			if err := db.QueryRowContext(p.Context(), `SELECT LAST_INSERT_ID()`).Scan(&id); err != nil {
				return err
			}
			seen[fmt.Sprintf("lost=%v last=%d", commitErr != nil, id)] = true
			return nil
		})
	}, MaxLostCommits(1))
	want := map[string]bool{"lost=false last=0": true, "lost=true last=1": true}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("outcomes: %v, want %v", seen, want)
	}
}

// A process that pings a held connection first, before its first yield
// point, sees the ping fail after the other's lost commit under EagerStart
// as without it.
func TestLostCommitPingUnderEagerStart(t *testing.T) {
	for _, opts := range [][]Option{{MaxLostCommits(1)}, {MaxLostCommits(1), EagerStart(false)}} {
		seen := map[string]bool{}
		res, _ := exploreBubble(t, heldConnLostModel(false, true, seen), opts, nil, 0)
		if res.Fatal != nil || res.Violated {
			t.Fatal(res.report())
		}
		if !seen["lost=false"] || !seen["lost=true"] {
			t.Fatalf("%d options: the reader saw %v, want lost=false and lost=true", len(opts), seen)
		}
	}
}

// A connection a *sql.Conn held from a run with a lost commit into the next
// keeps the session state the next run gives it when it goes back to the
// pool, so the next statement reads the id its insert generated.
func TestLostCommitMarkOfEndedRunKeepsSession(t *testing.T) {
	seen := map[string]bool{}
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", mysqlBin())
		db.SetMaxOpenConns(1)
		mustExec(t, db, `CREATE TABLE marks (id INT AUTO_INCREMENT PRIMARY KEY, v INT)`)
		var held *sql.Conn
		s.Manual("writer", 1, func(p *Proc) error {
			for range 3 {
				if held == nil {
					c, err := db.Conn(p.Context())
					if err != nil {
						return err
					}
					held = c
				}
				tx, err := held.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				res, err := tx.Exec(`INSERT INTO marks (v) VALUES (1)`)
				if err != nil {
					return err
				}
				want, _ := res.LastInsertId()
				if err := tx.Commit(); errors.Is(err, ErrConnLost) {
					return nil // the run ends with the connection held
				} else if err != nil {
					return err
				}
				if err := held.Close(); err != nil {
					return err
				}
				held = nil
				var got int64
				if err := db.QueryRowContext(p.Context(), `SELECT LAST_INSERT_ID()`).Scan(&got); err != nil {
					return err
				}
				seen[fmt.Sprintf("read the id generated: %v", got == want)] = true
			}
			return nil
		})
	}, MaxLostCommits(1))
	if !seen["read the id generated: true"] || seen["read the id generated: false"] {
		t.Fatalf("outcomes: %v", seen)
	}
}

// The schedule a lost commit is reported with replays it.
func TestLostCommitReplays(t *testing.T) {
	model := chargeModel(postgres.New(), `INSERT INTO charges VALUES ($1, 'o1')`)
	res, _ := exploreBubble(t, model, []Option{MaxLostCommits(1)}, nil, 0)
	if !res.Violated {
		t.Fatal("expected a violation")
	}
	Explore(t, func(t *testing.T, s *Sim) {
		model(t, s)
		s.ExpectViolation("charged 2 times")
	}, MaxLostCommits(1), Replay(res.Schedule))
}

// lostCommitPoolModel shares a pool of one connection between a writer,
// whose lost commit gives the connection a new one's state, and a reader,
// which may take the connection next.
func lostCommitPoolModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	db.SetMaxOpenConns(1)
	mustExec(t, db, `CREATE TABLE marks (id text PRIMARY KEY)`)
	s.Manual("writer", 1, func(p *Proc) error {
		tx, err := db.BeginTx(p.Context(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`INSERT INTO marks VALUES ('m')`); err != nil {
			return err
		}
		return tx.Commit()
	})
	s.Manual("reader", 1, func(p *Proc) error {
		var n int
		return db.QueryRowContext(p.Context(), `SELECT count(*) FROM marks`).Scan(&n)
	})
}

// heldConnLostModel shares a *sql.Conn the declaration took between a
// writer, whose commit may lose its acknowledgement, and a reader, which
// runs a statement on the connection, or with ping pings it, and fails
// once the acknowledgement is lost, into seen when it is not nil. Processes that share a *sql.Conn take
// turns on it under a mutex. Without one, a call that comes while the
// other's transaction stands at its yield point waits for database/sql's
// lock of the connection, which detest does not schedule.
func heldConnLostModel(readerFirst, ping bool, seen map[string]bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		mu := s.Mutex("conn")
		writer := func(p *Proc) error {
			mu.Lock()
			defer mu.Unlock()
			tx, err := conn.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			return tx.Commit()
		}
		reader := func(p *Proc) error {
			mu.Lock()
			defer mu.Unlock()
			var err error
			if ping {
				err = conn.PingContext(p.Context())
			} else {
				_, err = conn.ExecContext(p.Context(), `SELECT 1`)
			}
			if seen != nil {
				seen[fmt.Sprintf("lost=%v", errors.Is(err, ErrConnLost))] = true
			}
			return err
		}
		if readerFirst {
			s.Manual("reader", 1, reader)
			s.Manual("writer", 1, writer)
		} else {
			s.Manual("writer", 1, writer)
			s.Manual("reader", 1, reader)
		}
	}
}
