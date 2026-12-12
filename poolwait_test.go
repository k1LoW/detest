package detest

import (
	"strings"
	"testing"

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

const poolWaitersRefusal = "wait at once for a connection of a pool"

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
