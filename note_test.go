package detest

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/k1LoW/detest/db/postgres"
)

// noteCounterModel is counterModel without CAS, with notes before the
// first yield point, between statements and after the last.
func noteCounterModel(notes bool) func(t *testing.T, s *Sim) {
	return func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE counters (id text PRIMARY KEY, n bigint NOT NULL)`)
		s.Seed(func() {
			_, _ = db.Exec(`INSERT INTO counters (id, n) VALUES ($1, $2)`, "c", int64(0))
		})
		note := func(p *Proc, format string, args ...any) {
			if notes {
				p.Note(format, args...)
			}
		}
		for i := range 2 {
			s.Manual(fmt.Sprintf("inc_%d", i), 1, func(p *Proc) error {
				note(p, "begin")
				var n int64
				if err := db.QueryRow(`SELECT n FROM counters WHERE id = $1`, "c").Scan(&n); err != nil {
					return err
				}
				note(p, "read n = %d", n)
				if _, err := db.Exec(`UPDATE counters SET n = $1 WHERE id = $2`, n+1, "c"); err != nil {
					return err
				}
				note(p, "wrote n = %d", n+1)
				return nil
			})
		}
		s.AtQuiescence(func(st *State) error {
			row, _ := st.Row(store, "counters", "c")
			if row.Int64("n") != 2 {
				return fmt.Errorf("lost update: n = %d", row.Int64("n"))
			}
			return nil
		})
	}
}

// Notes change neither the runs an exploration makes nor their schedules,
// and keep EagerStart, as they are no yield point and touch no resource.
func TestNoteLeavesTheExplorationAsItIs(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"DepthFirst", []Option{exploreAll()}},
		{"PartialOrder", []Option{exploreAll(), PartialOrder()}},
		{"IterativeBounding", []Option{exploreAll(), IterativeBounding()}},
		{"Workers", []Option{Workers(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			without, _ := explore(t, noteCounterModel(false), tc.opts)
			with, _ := explore(t, noteCounterModel(true), tc.opts)
			// Workers go on exploring past a violation for as long as the
			// others take to see it, so only one worker makes as many runs
			// every time.
			sameRuns := with.Runs == without.Runs || workerCount(tc.opts) > 1
			if !sameRuns || with.Schedule != without.Schedule || with.lazy != "" {
				t.Fatalf("with notes got %s\nwithout them got %s", with.report(), without.report())
			}
		})
	}
}

// A note shows in the trace of a violation as the line of the process that
// made it, where it made it: both processes read 0 before either wrote.
func TestNoteShowsInTheTrace(t *testing.T) {
	res, _ := explore(t, noteCounterModel(true), nil)
	if !res.Violated {
		t.Fatalf("got %s", res.report())
	}
	var notes []string
	for line := range strings.Lines(res.Trace) {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.HasPrefix(f[1], "inc_") && strings.Contains(line, " n = ") {
			notes = append(notes, strings.Join(f[2:], " "))
		}
	}
	want := []string{"read n = 0", "read n = 0", "wrote n = 1", "wrote n = 1"}
	if strings.Join(notes, "|") != strings.Join(want, "|") {
		t.Fatalf("notes %q, want %q\n%s", notes, want, res.Trace)
	}
}

// peekFormatter reads through DB.Peek when it is formatted, as an
// application's formatter might.
type peekFormatter struct{ store *DB }

func (f peekFormatter) String() string {
	f.store.Peek("counters")
	return "peeked"
}

// A note formats its arguments without holding the engine, so a String
// method that calls into detest does not wait for it, and the traced rerun of
// a violation reports it rather than hanging.
func TestNoteFormatsAnArgumentThatCallsIntoDetest(t *testing.T) {
	model := func(t *testing.T, s *Sim) {
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE counters (id text PRIMARY KEY)`)
		s.Manual("solo", 1, func(p *Proc) error {
			p.Note("saw %v", peekFormatter{store: store})
			return nil
		})
		s.AtQuiescence(func(*State) error { return errors.New("always broken") })
	}
	res, _ := explore(t, model, nil)
	if !res.Violated || !strings.Contains(res.Trace, "saw peeked") {
		t.Fatalf("got %s", res.report())
	}
}
