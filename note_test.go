package detest

import (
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

// peekFormatter counts the calls of its String method, which also reads
// through DB.Peek as an application's formatter might.
type peekFormatter struct {
	n     *int
	store *DB
}

func (f peekFormatter) String() string {
	*f.n++
	f.store.Peek("counters")
	return "peeked"
}

// code is a named basic type with a String method of its own.
type code int

func (code) String() string { return "named" }

// A note runs no method of its arguments, so a String method that calls into
// detest leaves a traced exploration, EagerStart included, as it is without
// the note, and a named number prints as its value.
func TestNoteRunsNoMethodOfAnArgument(t *testing.T) {
	calls := 0
	model := func(notes bool) func(t *testing.T, s *Sim) {
		return func(t *testing.T, s *Sim) {
			noteCounterModel(false)(t, s)
			if notes {
				f := peekFormatter{n: &calls, store: s.dbs[0]}
				s.Manual("noter", 1, func(p *Proc) error {
					p.Note("saw %v, %d and %s", f, code(7), "text")
					return nil
				})
			} else {
				s.Manual("noter", 1, func(p *Proc) error { return nil })
			}
		}
	}
	opts := []Option{Verbose()}
	without, _ := explore(t, model(false), opts)
	with, _ := explore(t, model(true), opts)
	if calls != 0 || with.Runs != without.Runs || with.Schedule != without.Schedule || with.lazy != without.lazy {
		t.Fatalf("%d calls of String, with the note got %s\nwithout it got %s", calls, with.report(), without.report())
	}
	if !strings.Contains(with.Trace, "saw detest.peekFormatter, 7 and text") {
		t.Fatalf("trace:\n%s", with.Trace)
	}
}

// Step prints its arguments as Note does, so a String method that calls into
// detest leaves the exploration, EagerStart included, as a plain value does,
// with or without Verbose, though the rerun of a violation keeps a trace.
func TestStepRunsNoMethodOfAnArgument(t *testing.T) {
	calls := 0
	model := func(peek bool) func(t *testing.T, s *Sim) {
		return func(t *testing.T, s *Sim) {
			noteCounterModel(false)(t, s)
			f := peekFormatter{n: &calls, store: s.dbs[0]}
			s.Manual("stepper", 1, func(p *Proc) error {
				if peek {
					p.Step("saw %v, %d and %s", f, code(7), "text")
				} else {
					p.Step("saw %v, %d and %s", "x", 7, "text")
				}
				return nil
			})
		}
	}
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"Default", nil},
		{"Verbose", []Option{Verbose()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			plain, _ := explore(t, model(false), tc.opts)
			with, _ := explore(t, model(true), tc.opts)
			if !with.Violated || calls != 0 || with.Runs != plain.Runs || with.Schedule != plain.Schedule || with.lazy != plain.lazy {
				t.Fatalf("%d calls of String, with the formatter got %s\nwith a plain value got %s", calls, with.report(), plain.report())
			}
			if !strings.Contains(with.Trace, "saw detest.peekFormatter, 7 and text") {
				t.Fatalf("trace:\n%s", with.Trace)
			}
		})
	}
}
