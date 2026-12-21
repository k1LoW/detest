package detest

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k1LoW/detest/internal/sqlir"
)

// Explore declares a simulation with fn and explores every schedule of it,
// depth first, failing the test on a violation. Under IterativeBounding it
// explores them in order of the preemptions they spend, and under Random it
// runs schedules drawn from a seed instead. fn registers simulated resources,
// processes, seeds and invariants on s and returns; the exploration starts
// after it returns.
//
// Both run inside a testing/synctest bubble, so the code under test sleeps on
// a fake clock and detest can tell when a process is blocked. Build everything
// the code under test uses inside fn: channels and timers created outside the
// bubble do not count as blocking inside it.
//
// The exploration is bounded (preemptions, failures, MaxRuns, MaxDuration), and the log
// line Explore writes states how far it got. A violating schedule is run once
// more to record its trace, so seeds and invariants see that run twice, and
// under IterativeBounding they see the runs a pass makes again as often as
// it makes them.
func Explore(t *testing.T, fn func(t *testing.T, s *Sim), opts ...Option) {
	t.Helper()
	if sig, _ := interruptedBy.Load().(os.Signal); sig != nil {
		t.Skipf("detest: not explored; an earlier exploration of this test binary was interrupted by %v", sig)
	}
	res, expect := explore(t, fn, opts)
	if res == nil {
		return // fn stopped the test
	}
	switch {
	case !res.Violated && res.Interrupted != nil:
		// Not ok: the exploration did not run to the bounds the test set.
		t.Errorf("detest: interrupted by %v\n%s", res.Interrupted, res.report())
	case expect == nil && res.Violated:
		t.Error(res.report())
	case expect == nil && len(res.Unreached) > 0 && res.Complete && res.Shard == "":
		t.Errorf("detest: Sometimes %s held in no run\n%s", quoteList(res.Unreached), res.report())
	case expect == nil:
		t.Log(res.report())
	case !res.Violated && res.Checkpoint != "":
		t.Log(res.report()) // not found yet; the rest of the exploration is saved
	case !res.Violated:
		t.Errorf("detest: expected a violation containing %q, found none\n%s", *expect, res.report())
	case !strings.Contains(res.Err.Error(), *expect):
		t.Errorf("detest: expected a violation containing %q, found another\n%s", *expect, res.report())
	default:
		t.Log(res.report())
	}
}

// explore runs the exploration Explore reports on, starting it over without
// EagerStart when a start moved a counter of generated values, and saves or
// ends the checkpoint.
func explore(t *testing.T, fn func(t *testing.T, s *Sim), opts []Option) (*result, *string) {
	t.Helper()
	start := time.Now()
	env, err := envOptions()
	if err != nil {
		t.Fatal(err)
	}
	opts = append(slices.Clip(opts), env...)
	n := workerCount(opts)
	maxRuns, maxDuration := limitsOf(opts)
	every := progressOf(opts)
	if every > 0 {
		// Each line takes f.mu, which every worker waits for between runs.
		every = max(every, time.Second)
	}
	st := strategyOf(opts)
	if st.prioritized && st.depth < 1 {
		t.Fatal("detest: Prioritized needs a depth of at least 1")
	}
	// Work done once per process, such as compiling a parser, makes no
	// scheduling progress, so it is done before the watchdog starts.
	sqlir.Warmup()
	ckpt := os.Getenv("DETEST_CHECKPOINT")
	if sched, _ := replaySchedule(scheduleOf(opts)); sched != "" {
		ckpt = "" // a replay neither resumes nor ends an exploration
		every = 0 // nor is it long enough to log progress
	}
	if ckpt != "" && st.random {
		// A random exploration has no subtrees left to save: it goes on with
		// another seed instead.
		t.Fatal("detest: DETEST_CHECKPOINT does not apply to Random or Prioritized; run again with another seed")
	}
	if err := partialOrderRefusal(opts); err != nil {
		t.Fatal(err)
	}
	var (
		f      *frontier
		res    *result
		expect *string
		// lazy says why EagerStart was dropped, once a start moved a
		// counter of generated values. The exploration then starts over without it,
		// since switching inside one would leave the frontier, a checkpoint
		// and the other workers holding subtrees of another tree.
		lazy string
		// unreduced says why PartialOrder was dropped, once a run under it
		// kept a process out for spinning, which starts the exploration
		// over without it, as lazy does.
		unreduced string
	)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	// Only an exploration that has somewhere to save catches the signals,
	// since catching them changes how the whole test binary ends.
	var in *interrupt
	if ckpt != "" {
		in = watchInterrupt()
		defer in.stop()
	}
	for {
		f = newFrontier(n, maxRuns)
		f.random, f.iterative = st.random, st.iterative
		f.exploreAll = exploreAllOf(opts)
		f.partial = partialOrderRefusal(opts) == nil && partialOrderOf(opts)
		if maxDuration != 0 {
			// The clock inside the bubbles is fake, so the deadline is kept
			// by a timer outside them, from the start of Explore.
			if timer != nil {
				timer.Stop()
			}
			timer = time.AfterFunc(max(maxDuration-time.Since(start), 0), f.expire)
		}
		if in != nil {
			in.watch(f)
		}
		if unreduced != "" {
			f.partial = false
		}
		if ckpt != "" && lazy == "" && unreduced == "" {
			if err := f.load(ckpt); err != nil {
				t.Fatal(err)
			}
			lazy, unreduced = f.lazy, f.unreduced
		}
		f.lazy, f.unreduced = lazy, unreduced
		runOpts := slices.Clip(opts)
		if lazy != "" {
			runOpts = append(runOpts, withoutEagerStart(lazy))
		}
		if unreduced != "" {
			runOpts = append(runOpts, withoutPartialOrder(unreduced))
		}
		// A pass of its own, so that the watchdog stops however the pass
		// ends, a t.Fatal of the declaration function included.
		func() {
			stop := watchStall(f)
			defer stop()
			// The estimate is given where merge gives one, as long as no
			// violation is held. A shard and a violation's dropped subtrees
			// break the partition it rests on.
			estimate := !shardedOf(opts)
			stopProgress := watchProgress(t.Log, f, every, start, estimate)
			defer stopProgress()
			if n == 1 {
				var r *result
				if r, expect = exploreBubble(t, fn, runOpts, f, 0); r != nil {
					res = f.merge([]*result{r}, 1)
				}
			} else {
				res, expect = exploreWorkers(t, fn, runOpts, f, n)
			}
		}()
		if res == nil {
			return nil, nil // fn stopped the test
		}
		var draw *eagerStartError
		if lazy == "" && errors.As(res.Fatal, &draw) {
			lazy = draw.Error()
			continue
		}
		var spun *spinOutError
		if unreduced == "" && errors.As(res.Fatal, &spun) {
			unreduced = spun.Error()
			continue
		}
		break
	}
	if res.Fatal != nil {
		t.Fatal(res.Fatal)
	}
	if fn := runObserverOf(opts); fn != nil && res.Violated {
		fn(RunInfo{Schedule: res.Schedule, Trace: traceSteps(res.steps), Err: res.Err, Reported: true})
	}
	res.Elapsed = time.Since(start) // the bubble's clock is fake
	res.PriorRuns = f.prior
	if ckpt != "" {
		if res.Violated || res.Complete {
			_ = os.Remove(ckpt) //nolint:gosec // the path the user gave in DETEST_CHECKPOINT
		} else if err := f.save(ckpt); err != nil {
			t.Error(err)
		} else {
			res.Checkpoint = ckpt
		}
	}
	// The signals are caught until the checkpoint is written, so that one
	// arriving during the write does not leave it cut off.
	if in != nil {
		in.stop()
		if !res.Complete {
			res.Interrupted = in.signal()
		}
	}
	return res, expect
}

// partialOrderRefusal returns why PartialOrder cannot apply to the
// exploration opts describe, or nil. The reduction holds for one worker
// exploring depth first: a second worker or a machine's share of the tree
// would miss the backtrack points the runs it does not make would have
// found, and a random order has no backtrack points at all. A resumed
// exploration has them, as the checkpoint saves the records of the
// reduction with the subtrees.
func partialOrderRefusal(opts []Option) error {
	probe := newSimDefaults()
	for _, o := range opts {
		o(probe)
	}
	if !probe.partialOrder {
		return nil
	}
	switch {
	case probe.workers > 1:
		return fmt.Errorf("detest: PartialOrder applies to a single worker; Workers(%d) is refused with it", probe.workers)
	case probe.strategy.random:
		return fmt.Errorf("detest: PartialOrder does not apply to Random or Prioritized, which explore no tree to reduce")
	case probe.shardTotal > 1 || os.Getenv("DETEST_SHARD") != "":
		return fmt.Errorf("detest: PartialOrder does not apply under Shard or DETEST_SHARD; the shards would not agree on the backtrack points")
	case probe.maxSpins < newSimDefaults().maxSpins:
		return fmt.Errorf("detest: PartialOrder does not keep the spin verdicts, so MaxSpins(%d) below the default %d is refused with it", probe.maxSpins, newSimDefaults().maxSpins)
	}
	return nil
}

func partialOrderOf(opts []Option) bool {
	probe := &Sim{}
	for _, o := range opts {
		o(probe)
	}
	return probe.partialOrder
}

func exploreAllOf(opts []Option) bool {
	probe := &Sim{}
	for _, o := range opts {
		o(probe)
	}
	return probe.exploreAll
}

func runObserverOf(opts []Option) func(RunInfo) {
	probe := &Sim{}
	for _, o := range opts {
		o(probe)
	}
	return probe.runObserver
}

func workerCount(opts []Option) int {
	probe := &Sim{}
	for _, o := range opts {
		o(probe)
	}
	n := probe.workers
	if sched, _ := replaySchedule(probe.schedule); sched != "" || n < 1 {
		return 1 // a replay is one run
	}
	return n
}

// replaySchedule returns the schedule to replay instead of exploring:
// DETEST_REPLAY, or else the one an option pinned.
func replaySchedule(pinned string) (sched string, fromEnv bool) {
	if env := os.Getenv("DETEST_REPLAY"); env != "" {
		return env, true
	}
	return pinned, false
}

func quoteList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	return strings.Join(q, ", ")
}

// exploreWorkers runs n workers as subtests, each in its own bubble:
// synctest.Wait waits for every goroutine of a bubble, so workers sharing one
// would wait for each other. The workers take subtrees from one frontier.
func exploreWorkers(t *testing.T, fn func(t *testing.T, s *Sim), opts []Option, f *frontier, n int) (*result, *string) {
	results := make([]*result, n)
	expects := make([]*string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			// A pass that starts over without EagerStart runs its workers
			// under names of their own, so that they do not take the first
			// pass's names with a suffix.
			name := fmt.Sprintf("worker%d", i)
			if f.lazy != "" {
				name = "lazy_" + name
			}
			t.Run(name, func(t *testing.T) {
				results[i], expects[i] = exploreBubble(t, fn, opts, f, i)
			})
		})
	}
	wg.Wait()
	for _, r := range results {
		if r == nil {
			return nil, nil
		}
	}
	return f.merge(results, n), expects[0]
}

func progressOf(opts []Option) time.Duration {
	probe := &Sim{}
	for _, o := range opts {
		o(probe)
	}
	return probe.progressEvery
}

// shardedOf reports whether the exploration is a shard, as merge tells
// from the result, which counts one of more than one, read from
// DETEST_SHARD as newSim reads it or else from Shard.
func shardedOf(opts []Option) bool {
	if env := os.Getenv("DETEST_SHARD"); env != "" {
		var idx, total int
		_, _ = fmt.Sscanf(env, "%d/%d", &idx, &total)
		return total > 1
	}
	probe := &Sim{}
	for _, o := range opts {
		o(probe)
	}
	return probe.shardTotal > 1
}

func scheduleOf(opts []Option) string {
	probe := &Sim{}
	for _, o := range opts {
		o(probe)
	}
	return probe.schedule
}

func limitsOf(opts []Option) (maxRuns int, maxDuration time.Duration) {
	probe := newSimDefaults()
	for _, o := range opts {
		o(probe)
	}
	return probe.maxRuns, probe.maxDuration
}

// exploreBubble declares and explores the simulation, alone or as a worker
// taking subtrees from f.
func exploreBubble(t *testing.T, fn func(t *testing.T, s *Sim), opts []Option, f *frontier, worker int) (res *result, expect *string) {
	defer func() {
		// synctest panics when the bubble's root returns while a goroutine of
		// it is still blocked, such as a process or an adopted goroutine of
		// a run that ended blocked on a channel nothing will send to. The
		// exploration was over by then, so its result, a violation that
		// blocked process may have caused included, is kept and reported.
		// Go cannot stop a goroutine, so the blocked ones stay behind.
		rec := recover()
		if rec == nil {
			return
		}
		if !strings.Contains(fmt.Sprint(rec), "blocked goroutines remain") || res == nil {
			panic(rec)
		}
		t.Logf("detest: goroutines of the code under test stayed blocked in the bubble after the exploration ended and are left behind")
	}()
	synctest.Test(t, func(t *testing.T) {
		s := newSim(t, opts...)
		if f != nil {
			s.progress = &f.progress[worker]
		}
		s.frontier, s.worker = f, worker
		defer s.closeSQL() // the bubble cannot end while the pools' goroutines run
		defer s.drainAdopted()
		fn(t, s)
		s.frozen = true
		res = s.check()
		if s.shardTotal > 1 {
			res.Shard = fmt.Sprintf("%d/%d", s.shardIndex, s.shardTotal)
		}
		res.strategy = s.strategy
		res.eager, res.lazy = s.eagerStart, s.lazy
		res.partial, res.unreduced = s.partialOrder, s.unreduced
		res.after = s.exploreAfter != nil
		expect = s.expect
	})
	return res, expect
}

func (s *Sim) closeSQL() {
	for _, db := range s.sqlDBs {
		_ = db.Close()
	}
}

// stallTimeout is how long the scheduler may make no progress before the
// watchdog reports a hang. DETEST_STALL overrides it; 0 disables the watchdog,
// for stepping through a run in a debugger.
func stallTimeout() time.Duration {
	if s := os.Getenv("DETEST_STALL"); s != "" {
		if d, err := time.ParseDuration(s); err == nil {
			return d
		}
	}
	return 30 * time.Second
}

// watchStall reports a process blocked on something synctest does not treat
// as durably blocking, typically a sync.Mutex held by a process parked at a
// yield point. The scheduler then waits in synctest.Wait forever and no
// timeout inside the bubble can fire, so the watchdog runs outside it, on real
// time, and crashes the test binary with the blocked goroutines.
//
// Each worker is watched on its own: one worker stuck while the others keep
// exploring is a stall all the same. A worker waiting for a subtree, or done,
// is idle and never stalls.
func watchStall(f *frontier) (stop func()) {
	done := make(chan struct{})
	limit := stallTimeout()
	if limit <= 0 {
		return func() {}
	}
	go func() {
		tick := time.NewTicker(limit / 10)
		defer tick.Stop()
		last := make([]int64, len(f.progress))
		since := make([]time.Time, len(f.progress))
		for i := range f.progress {
			last[i], since[i] = f.progress[i].steps.Load(), time.Now()
		}
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			stalled := false
			for i := range f.progress {
				w := &f.progress[i]
				if n := w.steps.Load(); n != last[i] || w.idle.Load() {
					last[i], since[i] = n, time.Now()
					continue
				}
				if time.Since(since[i]) >= limit {
					stalled = true
				}
			}
			if !stalled {
				continue
			}
			stacks := nonDurableStacks()
			cause := "A process is blocked on something detest does not model, such as a sync.Mutex held across a yield point or real I/O; inject a detest.Mutex or detest.RWMutex, or keep the I/O out of the code under test."
			if onSQLLock(stacks) {
				cause = "A goroutine is blocked on a lock database/sql holds while a statement of the same connection or transaction stands at a yield point in detest, such as a process running a statement on a *sql.Tx that goroutines it started use at the same time; let one goroutine use the transaction at a time."
			}
			fmt.Fprintf(os.Stderr, "detest: no scheduling progress for %s. %s Goroutines blocked in the bubble:\n\n%s", limit, cause, stacks)
			panic("detest: stalled")
		}
	}()
	return func() { close(done) }
}

// watchProgress logs a progress line every d of real time until stop (see
// Progress). Like the stall watchdog it runs outside the bubbles, since
// their clocks are fake, and reads only atomics, fields of the frontier set
// before it starts, and the rest of the frontier under f.mu, so the runs
// explore as they would without it.
//
// Explore passes t.Log as log, not a write to stderr as the watchdog's
// report is, so that the line stays in the test's output under -json and
// ends up with the test it belongs to. It points at this file rather than
// at the scenario, since Helper is resolved on the stack of the goroutine
// that logs, which has no frame of the scenario. stop waits for the goroutine,
// since a Log after the test has ended panics.
func watchProgress(log func(args ...any), f *frontier, d time.Duration, start time.Time, estimate bool) (stop func()) {
	if d <= 0 {
		return func() {}
	}
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		tick := time.NewTicker(d)
		defer tick.Stop()
		last := int64(0)
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			var runs, maxDepth int64
			for i := range f.progress {
				runs += f.progress[i].runs.Load()
				maxDepth = max(maxDepth, f.progress[i].maxDepth.Load())
			}
			f.mu.Lock()
			prior, level := f.prior, f.level-1 // the pass at f.level is under way
			var explored float64
			var left int
			estimated := estimate && f.bestResult == nil && f.estimable()
			if estimated {
				explored, left = f.remaining()
			}
			f.mu.Unlock()
			now := time.Now()
			made := fmt.Sprintf("%d runs", runs)
			if prior > 0 {
				made = fmt.Sprintf("%d runs, %d in all with the ones before the checkpoint", runs, runs+int64(prior))
			}
			msg := fmt.Sprintf("detest: still exploring at %s, %s in: explored %s, %d in the last %s (max depth %d)", now.Format(time.TimeOnly), now.Sub(start).Round(time.Second), made, runs-last, d, maxDepth)
			if f.iterative {
				msg += levelNote(level)
			}
			if estimated {
				msg += estimateNote(explored, left, f.iterative, level+1)
			}
			last = runs
			log(msg)
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}

// onSQLLock reports whether one of stacks waits for a lock of database/sql,
// which detest cannot release, rather than for one of the application.
func onSQLLock(stacks string) bool {
	for g := range strings.SplitSeq(stacks, "\n\n") {
		if strings.Contains(g, "sync.(*") && (strings.Contains(g, "database/sql.withLock") || strings.Contains(g, "database/sql.(*Tx).")) {
			return true
		}
	}
	return false
}

// nonDurableStacks returns the stacks of bubble goroutines that are blocked
// but not durably, the ones synctest.Wait keeps waiting for.
func nonDurableStacks() string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, len(buf)*2)
	}
	var b strings.Builder
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if !strings.Contains(header, "synctest bubble") || strings.Contains(header, "durable") {
			continue
		}
		if strings.Contains(header, "[running") || strings.Contains(header, "[runnable") {
			continue
		}
		b.WriteString(g)
		b.WriteString("\n\n")
	}
	return b.String()
}
