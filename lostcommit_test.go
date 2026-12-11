package detest

import (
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
// sees its row while Commit returned ErrConnLost. The connection it ran on
// is not handed out again, so LAST_INSERT_ID() on the next one of a pool of
// one is the new connection's 0 rather than the id the commit generated.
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

// A commit that changes nothing loses no acknowledgement, and the budget
// bounds the commits that do.
func TestLostCommitBudget(t *testing.T) {
	lost := map[int]bool{}
	Explore(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE marks (id int PRIMARY KEY)`)
		s.Manual("writer", 1, func(p *Proc) error {
			n := 0
			for i := range 3 {
				tx, err := db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(`SELECT count(*) FROM marks`); err != nil {
					return err
				}
				if err := tx.Commit(); err != nil {
					return fmt.Errorf("read-only commit failed: %w", err)
				}
				tx, err = db.BeginTx(p.Context(), nil)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO marks VALUES ($1)`, i); err != nil {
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
// whose lost commit closes the connection, and a reader, so that the
// reduction sees the pool open a connection again.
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
