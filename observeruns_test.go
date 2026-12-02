package detest

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/k1LoW/detest/db/postgres"
)

// runLog collects what ObserveRuns tells, from workers concurrently.
type runLog struct {
	mu   sync.Mutex
	runs []RunInfo
}

func (l *runLog) option() Option {
	return ObserveRuns(func(ri RunInfo) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.runs = append(l.runs, ri)
	})
}

func (l *runLog) split() (counted, reported []RunInfo) {
	for _, ri := range l.runs {
		if ri.Reported {
			reported = append(reported, ri)
		} else {
			counted = append(counted, ri)
		}
	}
	return counted, reported
}

var observeRunsCases = []struct {
	name string
	opts []Option
}{
	{"DepthFirst", nil},
	{"Workers", []Option{Workers(2)}},
	{"PartialOrder", []Option{PartialOrder()}},
	{"IterativeBounding", []Option{IterativeBounding()}},
	{"IterativeBoundingPartialOrder", []Option{IterativeBounding(), PartialOrder()}},
	{"Random", []Option{Random(1), MaxRuns(50)}},
	{"Prioritized", []Option{Prioritized(1, 2), MaxRuns(50)}},
}

// Every run the exploration counts reaches ObserveRuns once, with a
// schedule that replays it, and a passing exploration reports none.
func TestObserveRunsSeesEveryCountedRun(t *testing.T) {
	model := func(t *testing.T, s *Sim) { counterModel(s, true) }
	for _, tc := range observeRunsCases {
		t.Run(tc.name, func(t *testing.T) {
			var log runLog
			opts := append(slices.Clip(tc.opts), MaxPreemptions(1))
			without, _ := explore(t, model, opts)
			res, _ := explore(t, model, append(slices.Clip(opts), log.option()))
			if res.Violated || res.Runs != without.Runs {
				t.Fatalf("with ObserveRuns got %s\nwithout it got %s", res.report(), without.report())
			}
			counted, reported := log.split()
			if len(counted) != res.Runs || len(reported) != 0 {
				t.Fatalf("observed %d runs and %d reported, the exploration made %d", len(counted), len(reported), res.Runs)
			}
			for _, ri := range counted {
				if ri.Err != nil {
					t.Fatalf("a passing run observed with %v", ri.Err)
				}
				assertReplays(t, model, opts, ri)
			}
		})
	}
}

// The runs of an exploration that starts over without EagerStart replay
// from their schedules too.
func TestObserveRunsSchedulesReplayAfterEagerStartIsDropped(t *testing.T) {
	model := peekModel(false)
	var log runLog
	res, _ := explore(t, model, []Option{log.option()})
	if res.lazy == "" {
		t.Fatalf("expected the exploration to drop EagerStart, got %s", res.report())
	}
	counted, _ := log.split()
	for _, ri := range counted {
		assertReplays(t, model, nil, ri)
	}
}

// indepModel declares three writers that each update a row of their own
// twice and then the row of the first, so that PartialOrder stops runs short
// where the runs beside them explore the rest.
func indepModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE c (id text PRIMARY KEY, n int NOT NULL)`)
	s.Seed(func() {
		for i := range 3 {
			_, _ = db.Exec(`INSERT INTO c VALUES ($1, 0)`, strconv.Itoa(i))
		}
	})
	for i := range 3 {
		id := strconv.Itoa(i)
		s.Manual("w"+id, 1, func(p *Proc) error {
			for _, row := range []string{id, id, "0"} {
				if _, err := db.Exec(`UPDATE c SET n = n + 1 WHERE id = $1`, row); err != nil {
					return err
				}
			}
			return nil
		})
	}
}

// A run PartialOrder stops short does not reach ObserveRuns, since it took
// no checks at quiescence and its schedule replays as a longer run, so every
// schedule observed replays the run it was observed with.
func TestObserveRunsLeavesOutRunsPartialOrderStopsShort(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opts  []Option
		short bool // whether the model has runs stopped short under opts
	}{
		{"PartialOrder", []Option{PartialOrder()}, true},
		{"IterativeBoundingPartialOrder", []Option{IterativeBounding(), PartialOrder()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log runLog
			res, _ := explore(t, indepModel, append(slices.Clip(tc.opts), log.option()))
			counted, _ := log.split()
			if tc.short == (len(counted) == res.Runs) {
				t.Fatalf("observed %d of %d runs", len(counted), res.Runs)
			}
			for _, ri := range counted {
				assertReplays(t, indepModel, tc.opts, ri)
			}
		})
	}
}

// assertReplays replays the schedule of ri under the options it was explored
// with and checks that it takes the same steps and ends the same way.
func assertReplays(t *testing.T, model func(t *testing.T, s *Sim), opts []Option, ri RunInfo) {
	t.Helper()
	var log runLog
	res, _ := explore(t, model, append(slices.Clip(opts), Replay(ri.Schedule), log.option()))
	if res.Fatal != nil {
		t.Fatalf("replaying %s: %v", ri.Schedule, res.Fatal)
	}
	counted, _ := log.split()
	if len(counted) != 1 {
		t.Fatalf("replaying %s observed %d runs", ri.Schedule, len(counted))
	}
	if !reflect.DeepEqual(counted[0].Trace, ri.Trace) || (counted[0].Err == nil) != (ri.Err == nil) {
		t.Fatalf("replaying %s took another run:\n%s\nthan:\n%s", ri.Schedule, traceText(counted[0].Trace), traceText(ri.Trace))
	}
}

func traceText(steps []TraceStep) string {
	r := &run{}
	for _, st := range steps {
		r.trace = append(r.trace, step{proc: st.Proc, op: st.Op, loc: st.Loc})
	}
	return r.traceString()
}

// A violation reaches ObserveRuns as it is found and once more, Reported,
// as the report gives it, while the exploration makes the same runs as
// without the option.
func TestObserveRunsReportsTheViolationOnce(t *testing.T) {
	model := func(t *testing.T, s *Sim) { counterModel(s, false) }
	for _, tc := range observeRunsCases {
		t.Run(tc.name, func(t *testing.T) {
			without, _ := explore(t, model, tc.opts)
			var log runLog
			res, _ := explore(t, model, append(slices.Clip(tc.opts), log.option()))
			// Workers go on exploring past a violation for as long as the
			// others take to see it, so only one worker makes as many runs
			// every time.
			sameRuns := res.Runs == without.Runs || workerCount(tc.opts) > 1
			if !res.Violated || !sameRuns || res.Schedule != without.Schedule {
				t.Fatalf("with ObserveRuns got %s\nwithout it got %s", res.report(), without.report())
			}
			counted, reported := log.split()
			if len(counted) != res.Runs || len(reported) != 1 {
				t.Fatalf("observed %d runs and %d reported, the exploration made %d", len(counted), len(reported), res.Runs)
			}
			got := reported[0]
			if got.Schedule != res.Schedule || !errors.Is(got.Err, res.Err) || traceText(got.Trace) != res.Trace {
				t.Fatalf("reported %s with %v, the report gives %s with %v", got.Schedule, got.Err, res.Schedule, res.Err)
			}
			if !slices.ContainsFunc(counted, func(ri RunInfo) bool { return ri.Err != nil }) {
				t.Fatal("no counted run observed with the violation")
			}
		})
	}
}

// A replayed schedule that violates reaches ObserveRuns twice unchanged.
func TestObserveRunsReplayedViolation(t *testing.T) {
	model := func(t *testing.T, s *Sim) { counterModel(s, false) }
	found, _ := explore(t, model, nil)
	var log runLog
	res, _ := explore(t, model, []Option{Replay(found.Schedule), log.option()})
	if !res.Violated {
		t.Fatalf("got %s", res.report())
	}
	counted, reported := log.split()
	if len(counted) != 1 || len(reported) != 1 {
		t.Fatalf("observed %d runs and %d reported", len(counted), len(reported))
	}
	if counted[0].Schedule != reported[0].Schedule || !reflect.DeepEqual(counted[0].Trace, reported[0].Trace) {
		t.Fatalf("the replayed run reached ObserveRuns as %s and %s", counted[0].Schedule, reported[0].Schedule)
	}
}

// soloModel declares one process, so that its runs make no choice.
func soloModel(t *testing.T, s *Sim) {
	s.Manual("solo", 1, func(p *Proc) error {
		p.Step("work")
		return nil
	})
}

// A run that makes no choice still has a schedule Replay takes, which
// makes that run once rather than exploring again.
func TestObserveRunsScheduleOfARunWithoutChoices(t *testing.T) {
	opts := []Option{Random(1), MaxRuns(50)}
	var log runLog
	res, _ := explore(t, soloModel, append(slices.Clip(opts), log.option()))
	counted, _ := log.split()
	if len(counted) != res.Runs || len(counted) == 0 {
		t.Fatalf("observed %d of %d runs", len(counted), res.Runs)
	}
	assertReplays(t, soloModel, opts, counted[0])
}

// The violation of a run that makes no choice is reported with a schedule
// that replays it.
func TestObserveRunsReportedRunWithoutChoices(t *testing.T) {
	model := func(t *testing.T, s *Sim) {
		soloModel(t, s)
		s.AtQuiescence(func(*State) error { return errors.New("always broken") })
	}
	var log runLog
	res, _ := explore(t, model, []Option{log.option()})
	_, reported := log.split()
	if !res.Violated || len(reported) != 1 || reported[0].Schedule != noChoice {
		t.Fatalf("reported %v for %s", reported, res.report())
	}
	assertReplays(t, model, nil, reported[0])
}
