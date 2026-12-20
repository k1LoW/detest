package detest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// frontier holds the subtrees of the schedule tree no worker has explored yet,
// each as the choice prefix all of its runs share. A finished run reveals the
// unexplored siblings along its path, and every one of them is an independent
// subtree, so idle workers take them as they appear, the load balances itself
// and every run is executed once. Under IterativeBounding a pass makes again
// the runs of earlier passes that lead to its own (see IterativeBounding).
//
// Workers wait for subtrees on channels created outside every bubble. A
// sync.Cond would not do: synctest counts a goroutine in Cond.Wait as durably
// blocked and, with nothing else running in its bubble, reports a deadlock.
type frontier struct {
	lazy    string // why EagerStart was dropped, if it was (see Explore)
	mu      sync.Mutex
	wake    []chan struct{} // per worker, buffered so a wakeup is never lost
	waiting []bool
	stack   []subtree // LIFO keeps the order depth first and the stack small
	// iterative is IterativeBounding, under which the tree is explored in
	// one pass per level, each from the root and depth first, leaving out
	// the subtrees whose prefix costs more preemptions than level, or under
	// PartialOrder exploring with level as the bound. higher records that
	// the pass left a subtree or an option out, so that the next pass has
	// runs to make, and again counts the runs of fewer preemptions it made
	// again.
	iterative bool
	level     int
	higher    bool
	again     int
	// passRuns counts the runs the pass under way made, apart from the
	// runs made again, the ones before a checkpoint included, and
	// passEstimated whether its subtrees carry their weights, which a
	// checkpoint of an earlier version does not hold.
	passRuns      int
	passEstimated bool
	busy          int // workers running a prefix taken from the stack
	// taken is, per worker, the subtree it runs, nil while it runs none,
	// so that an estimate made while it runs counts the subtree as left.
	taken      []*subtree
	stopped    bool
	incomplete bool // MaxRuns, MaxDuration or a signal cut the exploration short
	// random hands out run indexes instead of subtrees, under the Random
	// strategy, with next the index of the next run and bestIndex the
	// index of the best violation's run. halted stops handing them out
	// once a run violated, before it is shrunk.
	random    bool
	next      int
	bestIndex int
	halted    bool
	runs      int
	maxRuns   int
	expired   atomic.Bool // MaxDuration has passed, or a signal came
	// best is the ranks of the choices (see choice.rank) of the earliest
	// violating run found so far, in the depth-first order one worker
	// explores in, with its result. Subtrees
	// after it are dropped and the ones before it still explored, so the
	// violation reported is the one a single worker would report.
	best       []int
	bestResult *result
	prior      int   // runs of the explorations a checkpoint resumes
	cuts       int   // runs cut at MaxIdleTicks, the resumed explorations' too
	fatal      error // a misuse that ends the exploration, such as a stale checkpoint
	progress   []workerProgress
	// sometimes holds the Sometimes conditions in the order declared, and
	// whether a run of any worker, or of an exploration a checkpoint resumes,
	// met each.
	sometimes []string
	reached   map[string]bool
	// refused is the statements detest refused as unsupported in any run,
	// which the application saw as an error there.
	refused map[string]bool
	// shared counts the statements goroutines ran at once on a transaction
	// they share with their process (see sqlConn.runShared).
	shared atomic.Int64
	// partial is PartialOrder, under which pushed is the subtrees pushed or
	// run from the states a run may still go through (see prune), where the
	// backtrack points of several runs name the same subtree.
	partial bool
	pushed  map[string]*subtree
	// zIn is, by a state's prefix key, the sleep set that arrived there,
	// and explored the options run from it so far (see sleep.go).
	zIn      map[string][]sleeper
	explored map[string][]explored
	// pruneAt is the size of pushed at which prune next drops the records
	// of states no run reaches again, at least pruneFloor.
	pruneAt    int
	pruneFloor int
	// exploreAll keeps the exploration going past violations (see
	// Sim.exploreAll).
	exploreAll bool
	// leadEnd is the number of choices every run makes before the state
	// ExploreAfter waits for, which have no subtrees (see run.leadEnd).
	leadEnd atomic.Int64
	// exploreAfter is whether the workers explore under ExploreAfter, which the
	// declaration function says only after a checkpoint is loaded, and
	// afterLoaded that a checkpoint set it.
	exploreAfter bool
	afterLoaded  bool
}

// workerProgress is what the watchers outside the bubbles read of a worker.
// The stall watchdog reads the steps its scheduler took, and whether it is
// idle, waiting for a subtree or done, so that its standing still is no
// stall. The progress line reads the runs it counted and its deepest run,
// the counts its result gives at the end (see Progress).
type workerProgress struct {
	steps    atomic.Int64
	idle     atomic.Bool
	runs     atomic.Int64
	maxDepth atomic.Int64
}

func newFrontier(workers, maxRuns int) *frontier {
	f := &frontier{stack: []subtree{{weight: 1}}, passEstimated: true, maxRuns: maxRuns, wake: make([]chan struct{}, workers), waiting: make([]bool, workers), progress: make([]workerProgress, workers), taken: make([]*subtree, workers), pushed: map[string]*subtree{"": {}}, zIn: map[string][]sleeper{}, explored: map[string][]explored{}, pruneAt: pruneFloor, pruneFloor: pruneFloor}
	for i := range f.wake {
		f.wake[i] = make(chan struct{}, 1)
	}
	return f
}

// wakeAll wakes the waiting workers. f.mu is held.
func (f *frontier) wakeAll() { f.wakeN(len(f.waiting)) }

// wakeN wakes up to n waiting workers. f.mu is held.
func (f *frontier) wakeN(n int) {
	for i, w := range f.waiting {
		if n == 0 {
			return
		}
		if w {
			f.waiting[i] = false
			n--
			select {
			case f.wake[i] <- struct{}{}:
			default:
			}
		}
	}
}

// settled wakes the workers a change of the stack concerns: one per subtree
// pushed, or all of them once nothing is left to take or wait for. f.mu is
// held.
func (f *frontier) settled(pushed int) {
	if f.busy == 0 && len(f.stack) == 0 {
		f.wakeAll()
		return
	}
	f.wakeN(pushed)
}

// take returns the next prefix to run, waiting while other workers may still
// add some, and under the Random strategy the index of the run instead. It
// reports false once the exploration is over.
func (f *frontier) take(worker int) (subtree, int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.random {
		return f.takeRandom(worker)
	}
	for {
		for len(f.stack) > 0 && f.after(f.stack[len(f.stack)-1].prefix) {
			f.stack = f.stack[:len(f.stack)-1] // after the best violation
		}
		if len(f.stack) == 0 && f.busy == 0 && !f.stopped && f.nextLevel() {
			continue
		}
		if len(f.stack) > 0 || f.busy == 0 || f.stopped {
			break
		}
		f.waiting[worker] = true
		f.progress[worker].idle.Store(true)
		f.mu.Unlock()
		<-f.wake[worker]
		f.mu.Lock()
		f.progress[worker].idle.Store(false)
	}
	if f.stopped || len(f.stack) == 0 {
		f.progress[worker].idle.Store(true)
		f.wakeAll() // the exploration is over: let the others see it
		return subtree{}, 0, false
	}
	if f.runs >= f.maxRuns || (f.runs+f.again > 0 && f.expired.Load()) {
		f.incomplete, f.stopped = true, true
		f.progress[worker].idle.Store(true)
		f.wakeAll()
		return subtree{}, 0, false
	}
	p := f.stack[len(f.stack)-1]
	f.stack = f.stack[:len(f.stack)-1]
	f.busy++
	// Under PartialOrder a run may spend preemptions past its prefix, so
	// passRun tells a run made again after it is made.
	if p.again = !f.partial && p.level < f.level; p.again {
		f.again++
	} else {
		f.runs++
		f.passRuns++
	}
	f.taken[worker] = &p
	return p, 0, true
}

// nextLevel starts the pass of the next level under IterativeBounding, from
// the root, once the pass before has finished and left out a subtree of a
// higher level, or under PartialOrder an option its bound cut. It reports
// whether it started one. f.mu is held.
func (f *frontier) nextLevel() bool {
	if !f.iterative || !f.higher || f.best != nil && !f.exploreAll {
		return false
	}
	f.level, f.higher = f.level+1, false
	f.passRuns, f.passEstimated = 0, true
	f.stack = append(f.stack, subtree{weight: 1})
	if f.partial {
		// The backtrack points and sleep sets of a pass hold for its bound
		// only, and the next pass explores under another. Carried over, a
		// prefix pushed under the lower bound would keep the higher one
		// from pushing it, and a sleep set from waking what the higher
		// bound makes a preemption cost.
		f.pushed, f.zIn, f.explored = map[string]*subtree{"": {}}, map[string][]sleeper{}, map[string][]explored{}
		f.pruneAt = f.pruneFloor
	}
	return true
}

// passRun records a run of a pass of IterativeBounding with PartialOrder,
// which spent preempts preemptions and left an option of a higher bound out
// when higher. It reports whether the run was one of an earlier pass, made
// again, which it then counts as one.
func (f *frontier) passRun(preempts int, higher bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if higher {
		f.higher = true
	}
	if preempts >= f.level {
		return false
	}
	f.runs--
	f.passRuns--
	f.again++
	return true
}

// completeLevel returns, under IterativeBounding, the preemptions up to
// which every run was made, -1 when not every run without one was. f.mu
// need not be held, as every worker has returned.
func (f *frontier) completeLevel() int {
	if len(f.stack) > 0 {
		return f.level - 1
	}
	return f.level
}

// takeRandom is take under the Random strategy. Indexes are handed out in
// order, so once a run violates every run before it has been taken, and no
// other is needed to report the violation of the lowest index. f.mu
// is held.
func (f *frontier) takeRandom(worker int) (subtree, int, bool) {
	if f.stopped || f.halted {
		f.progress[worker].idle.Store(true)
		return subtree{}, 0, false
	}
	if f.runs >= f.maxRuns || (f.runs > 0 && f.expired.Load()) {
		f.incomplete, f.stopped = true, true
		f.progress[worker].idle.Store(true)
		return subtree{}, 0, false
	}
	i := f.next
	f.next++
	f.busy++
	f.runs++
	return subtree{}, i, true
}

// cut counts a run cut at MaxIdleTicks.
func (f *frontier) cut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cuts++
}

func (f *frontier) cutRuns() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cuts
}

// expire stops the exploration from starting another run.
func (f *frontier) expire() { f.expired.Store(true) }

// finish returns a taken prefix with the subtrees its run revealed.
func (f *frontier) finish(worker int, children []subtree) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taken[worker] = nil
	pushed := f.push(children)
	f.prune()
	f.busy--
	f.settled(pushed)
}

// push adds the subtrees not after the best violation and, under
// PartialOrder where several runs' backtrack points name one subtree, not
// pushed before. Under IterativeBounding without PartialOrder it leaves the
// subtrees above the pass's level to a later pass. It returns how many it
// added. f.mu is held.
func (f *frontier) push(children []subtree) int {
	pushed := 0
	for i := range children {
		c := children[i]
		if f.partial {
			k := prefixKey(c.prefix)
			if prev := f.pushed[k]; prev != nil {
				if prev.conservative && !c.conservative {
					prev.conservative = false // the bound is not the only reason any more
				}
				continue
			}
			f.pushed[k] = &c
		}
		if f.iterative && c.level > f.level {
			f.higher = true // for a later pass
			continue
		}
		if !f.after(c.prefix) {
			f.stack = append(f.stack, c)
			pushed++
		}
	}
	return pushed
}

// walked marks the states a run went through as explored, under
// PartialOrder: the first run through a state takes its first option, so a
// backtrack point naming that option is explored already.
func (f *frontier) walked(choices []choice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for j := range choices {
		k := prefixKey(choices[:j+1])
		if f.pushed[k] == nil {
			f.pushed[k] = &subtree{}
		}
	}
}

// pruneFloor is the size of pushed below which prune keeps everything, as
// dropping records saves nothing worth the walk over the stack.
const pruneFloor = 4096

// prune drops, under PartialOrder, the records of the states no run will go
// through again, once pushed has doubled since it last did. A run goes
// through a state reached before only on the way to its prefix, since a
// prefix pushed leads to a state no run has reached. PartialOrder runs one
// worker and prune comes after its run's subtrees are pushed, so the states
// still reached are the ones on the path to a prefix on the stack, and a
// state that drops out of them never comes back. The sleep sets are read
// only at those states, and pushed, which keeps a backtrack point from
// naming a subtree explored before, only for their options. Kept for the
// whole exploration, the records grow with every state explored, and a
// long exploration runs out of memory. f.mu is held.
func (f *frontier) prune() {
	if !f.partial || len(f.pushed) < f.pruneAt {
		return
	}
	live := map[string]bool{"": true}
	reach := func(prefix []choice) {
		var b strings.Builder
		for _, c := range prefix {
			b.WriteString(strconv.Itoa(c.picked))
			b.WriteByte(',')
			live[b.String()] = true
		}
	}
	for _, s := range f.stack {
		reach(s.prefix)
	}
	for k := range f.pushed {
		if k != "" && !live[parentKey(k)] {
			delete(f.pushed, k)
		}
	}
	for k := range f.zIn {
		if !live[k] {
			delete(f.zIn, k)
		}
	}
	for k := range f.explored {
		if !live[k] {
			delete(f.explored, k)
		}
	}
	f.pruneAt = max(f.pruneFloor, 2*len(f.pushed))
}

// declareAfter records whether a worker explores under ExploreAfter, and
// refuses a checkpoint of an exploration the other way, whose subtrees
// belong to another tree. The check in choose catches only a subtree that
// branches before the state, and a checkpoint saved under ExploreAfter has
// none.
func (f *frontier) declareAfter(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.afterLoaded && f.exploreAfter != on {
		if on {
			return errors.New("detest: the checkpoint is of an exploration without ExploreAfter, which an exploration under it cannot resume")
		}
		return errors.New("detest: the checkpoint is of an exploration under ExploreAfter, which only one under it resumes")
	}
	f.exploreAfter = on
	return nil
}

// declareSometimes records the conditions a worker declared. Every worker
// declares the same ones; the first to come records them.
func (f *frontier) declareSometimes(names []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sometimes == nil {
		f.sometimes = names
	}
}

func (f *frontier) reach(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reached == nil {
		f.reached = map[string]bool{}
	}
	f.reached[name] = true
}

func (f *frontier) refuse(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refused == nil {
		f.refused = map[string]bool{}
	}
	f.refused[msg] = true
}

// refusals returns the statements refused as unsupported, sorted.
func (f *frontier) refusals() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.refused))
}

// unreached returns the declared conditions no run met.
func (f *frontier) unreached() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, n := range f.sometimes {
		if !f.reached[n] {
			out = append(out, n)
		}
	}
	return out
}

// fail ends the exploration for every worker on a misuse.
func (f *frontier) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fatal == nil {
		f.fatal = err
	}
	f.stopped = true
	f.busy--
	f.wakeAll()
}

// halt stops handing out random runs, as one violated. The runs handed out
// already, the earlier ones among them, go on.
func (f *frontier) halt() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.halted = true
}

// found records a violating run, keeping the earliest one: the first in
// depth-first order, or the one of the lowest index under the Random
// strategy.
func (f *frontier) found(worker int, choices []choice, index int, res *result, children []subtree) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taken[worker] = nil
	if f.random {
		if f.bestResult == nil || index < f.bestIndex {
			f.bestIndex, f.bestResult = index, res
		}
		f.busy--
		f.settled(0)
		return
	}
	ranks := make([]int, len(choices))
	for i, c := range choices {
		ranks[i] = c.rank()
	}
	if f.best == nil || precedes(ranks, f.best) {
		f.best, f.bestResult = ranks, res
	}
	// Under PartialOrder the violating run's backtrack points go to its
	// ancestors, where the alternatives before its own are before it in
	// depth-first order and still to be explored.
	pushed := f.push(children)
	f.prune()
	f.busy--
	f.settled(pushed)
}

// after reports whether every run under prefix comes after the best
// violation in depth-first order: at the first choice they differ, the
// prefix took a later alternative.
func (f *frontier) after(prefix []choice) bool {
	if f.best == nil || f.exploreAll {
		return false
	}
	for i, c := range prefix {
		if i >= len(f.best) {
			return false
		}
		if k := c.rank(); k != f.best[i] {
			return k > f.best[i]
		}
	}
	return false // the prefix leads to the best run, and may to earlier ones
}

func precedes(a, b []int) bool {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// children returns the subtrees below the taken one that run r did not
// enter, which are the alternatives it did not pick at every choice it made
// past the taken prefix, with what their prefix costs under
// IterativeBounding. They are ordered so that the stack yields the deepest
// first, and at one choice the first option first. Past the prefix a run
// picks the first option, or under IterativeBounding without PartialOrder
// the first that preempts nothing, so the alternatives before the pick are
// subtrees too. The choices made before the state ExploreAfter waits for
// have none.
//
// Each carries its weight in the tree of the pass at level pass under
// IterativeBounding, where a choice has as many subtrees as the options the
// pass keeps (see frontier.remaining). The weight is worked out here rather
// than when estimating, as only the run knows what each option costs.
func (s *Sim) children(r *run, taken subtree, pass int) []subtree {
	c := r.choices
	prefix := len(taken.prefix)
	var out []subtree
	weight := taken.weight
	for j := max(prefix, r.leadEnd); j < len(c); j++ {
		weight /= float64(r.kept(j, pass))
		for v := c[j].n - 1; v >= 0; v-- {
			if v == c[j].picked {
				continue
			}
			p := make([]choice, j+1)
			copy(p, c[:j])
			p[j] = choice{label: c[j].label, n: c[j].n, picked: v, fp: c[j].fp, free: c[j].free}
			// The depth counts from ExploreAfter's state, as every subtree
			// shares the choices before it.
			if s.shardTotal > 1 && len(p)-r.leadEnd >= s.shardDepth && !s.ownsPrefix(p[r.leadEnd:]) {
				continue // another machine's subtree
			}
			sub := subtree{prefix: p, weight: weight}
			if j < len(r.costs) {
				sub.level = r.costs[j].level(v)
			}
			out = append(out, sub)
		}
	}
	return out
}

// kept returns how many options of choice j the pass at level pass keeps,
// every option outside IterativeBounding. The one the run picked is kept
// whatever it costs, as the run went through it.
func (r *run) kept(j, pass int) int {
	c := r.choices[j]
	if j >= len(r.costs) {
		return c.n
	}
	n := 0
	for v := range c.n {
		if v == c.picked || r.costs[j].level(v) <= pass {
			n++
		}
	}
	return n
}

// checkShared is check for one of several workers sharing f.
func (s *Sim) checkShared(f *frontier, worker int) *result {
	start := time.Now()
	names := make([]string, len(s.sometimes))
	for i, c := range s.sometimes {
		names[i] = c.name
	}
	f.declareSometimes(names)
	if err := f.declareAfter(s.exploreAfter != nil); err != nil {
		return &result{Fatal: err}
	}
	runs, maxDepth := 0, 0
	seen := seenChoices{}
	k := 0
	if s.strategy.prioritized {
		// The run's length is measured on a run every worker makes alike,
		// so that the runs drawn do not depend on Workers. It picks by
		// priority without switches or faults, as a fault such as a loss
		// listed first would end it early and put every run's faults at its
		// start. It is no run of the exploration, and what it finds is left
		// to the runs that are, but it goes through the nondeterminism check,
		// as state it leaves behind shows in the next run.
		r := s.newRunMeasuring(nil, true)
		r.rng, r.seen, r.path = s.measuringRng(), seen, fnvOffset
		r.prio = newPrioritized(r.rng, 1, 1, 0, 0, 0)
		r.execute()
		k = r.steps
	}
	for {
		taken, index, ok := f.take(worker)
		if !ok {
			return &result{Runs: runs, MaxDepth: maxDepth, Elapsed: time.Since(start)}
		}
		prefix := taken.prefix
		if !taken.again {
			runs++
		}
		// The pass cannot change while the run is taken, as the next starts
		// only once no worker is busy.
		f.mu.Lock()
		pass := f.level
		if s.partialOrder && f.iterative {
			// The runs a violation is shrunk and retraced with apply it too.
			s.passBound, s.passBounded = pass, true
		}
		f.mu.Unlock()
		r := s.newRun(prefix)
		if s.partialOrder {
			f.mu.Lock()
			r.sleepPending = f.sleepFor(prefix)
			f.mu.Unlock()
		}
		if f.random {
			r.rng, r.seen, r.path = s.rngFor(index), seen, fnvOffset
			if s.strategy.prioritized {
				losses := 0
				for _, q := range s.queues {
					losses += q.lossBudget
				}
				r.prio = newPrioritized(r.rng, s.strategy.depth, k, s.maxCrashes, losses, s.maxStalls)
			}
		}
		r.tracing = s.verbose || s.runObserver != nil
		v := r.execute()
		if !r.lead {
			f.leadEnd.Store(int64(r.leadEnd))
		}
		if s.depObserve != nil && !r.covered {
			s.depObserve(r, v) // a run cut where its siblings cover the rest is no run of its own
		}
		if taken.again {
			// The run was made, and checked, in the pass of its own level.
			// Only its subtrees are wanted here.
			var children []subtree
			if v == nil || s.exploreAll {
				children = s.children(r, taken, pass)
			}
			if v != nil && v.kind == "fatal" {
				f.fail(v.err)
				return &result{Runs: runs, MaxDepth: maxDepth, Elapsed: time.Since(start)}
			}
			f.finish(worker, children)
			continue
		}
		var children []subtree
		switch {
		case f.random:
		case s.partialOrder:
			f.record(r, len(prefix))
			children = s.reduce(r, len(prefix), v != nil || r.cut || r.pending != nil, f.sleepAt(r, len(prefix)))
			f.walked(r.choices)
		case v == nil || s.exploreAll:
			children = s.children(r, taken, pass)
		}
		if s.partialOrder && f.iterative && (v == nil || v.kind != "fatal") {
			// A pass's level is the bound, and a run of fewer preemptions
			// is a run of an earlier pass, which reported what it broke.
			// Only the bound the user set leaves no higher pass to make.
			higher := r.boundCut && (!s.boundPreemptions || s.passBound < s.maxPreemptions)
			if f.passRun(r.preempts, higher) {
				runs--
				f.finish(worker, children)
				continue
			}
		}
		maxDepth = max(maxDepth, len(r.choices))
		// Published once the run is made and known to count, so that a
		// progress line never takes back a run passRun gives back.
		f.progress[worker].runs.Store(int64(runs))
		f.progress[worker].maxDepth.Store(int64(maxDepth))
		if r.cut {
			f.cut()
		}
		if s.verbose {
			s.printRun(runs, r)
		}
		if v != nil && v.kind == "fatal" {
			f.fail(v.err)
			return &result{Runs: runs, MaxDepth: maxDepth, Elapsed: time.Since(start)}
		}
		if !r.covered {
			// A covered run stopped where its siblings explore the rest, so
			// it took no checks at quiescence and its schedule replays as a
			// longer run than the one it made.
			s.observeRun(r, v)
		}
		if v != nil {
			if f.random {
				f.halt() // shrinking takes a run per choice
			}
			choices := r.choices
			if !s.exploreAll {
				r, v = s.shrink(r, v)
				if !r.tracing {
					r, v = s.retrace(r, v)
					if v.kind == "fatal" { // the rerun took another path
						f.fail(v.err)
						return &result{Runs: runs, MaxDepth: maxDepth, Elapsed: time.Since(start)}
					}
				}
			}
			// Keep exploring: a subtree before this run may hold a violation
			// a single worker would have found first.
			f.found(worker, choices, index, s.makeResult(r, v, runs, maxDepth, false, start), children)
			continue
		}
		f.finish(worker, children)
	}
}

// merge combines the workers' results: the best violation if one was found,
// else the run counts with whether the exploration finished.
func (f *frontier) merge(results []*result, workers int) *result {
	merged := &result{Complete: !f.incomplete, Workers: workers, Fatal: f.fatal, Unreached: f.unreached(), CutRuns: f.cutRuns(), Unsupported: f.refusals(), Shared: f.shared.Load()}
	for _, r := range results {
		merged.Runs += r.Runs
		merged.MaxDepth = max(merged.MaxDepth, r.MaxDepth)
		merged.Shard = r.Shard
		merged.strategy = r.strategy
		merged.eager, merged.lazy, merged.partial, merged.after = r.eager, r.lazy, r.partial, r.after
		if r.Replay {
			// A replay does not go through the frontier, so its cut is its own.
			merged.Replay, merged.Schedule = true, r.Schedule
			merged.CutRuns += r.CutRuns
		}
	}
	best := f.bestResult
	for _, r := range results {
		if r.Fatal != nil && merged.Fatal == nil {
			merged.Fatal = r.Fatal
		}
		if best == nil && r.Violated {
			best = r // a replay, which does not go through the frontier
		}
	}
	if merged.Fatal != nil {
		return merged
	}
	merged.CompleteLevel, merged.Again = f.completeLevel(), f.again
	if best == nil && f.incomplete && f.estimable() && merged.Shard == "" {
		merged.Estimated = true
		merged.Explored, merged.Remaining = f.remaining()
	}
	if best != nil {
		v := *best
		v.Runs, v.CutRuns, v.MaxDepth, v.Workers, v.Unsupported, v.Shared, v.strategy, v.eager, v.lazy, v.partial, v.after = merged.Runs, merged.CutRuns, merged.MaxDepth, workers, merged.Unsupported, merged.Shared, merged.strategy, merged.eager, merged.lazy, merged.partial, merged.after
		return &v
	}
	return merged
}

// remaining estimates the runs left in an exploration MaxRuns, MaxDuration
// or a signal cut short, with the weighted backtrack estimator of Kilby,
// Slaney, Thiébaux and Walsh ("Estimating Search Tree Size", AAAI 2006). A
// subtree's weight is the share of the tree it would hold if every node's
// subtrees were the same size, the product of 1/d over the nodes above it
// with d their number of subtrees, so the subtrees left on the stack hold
// a share w and the runs made 1-w. It returns that share and the runs left,
// which it gives only from minExplored on.
//
// The estimator sums the weights of the runs made, as they finish. Summing
// the stack's instead gives the same share, since the runs made and the
// subtrees left partition the tree, and needs nothing saved in a checkpoint
// to go on with a resumed exploration. A shard's or a violation's dropped
// subtrees break the partition, so the caller asks for neither. f.mu is
// held, or every worker has returned.
//
// Under IterativeBounding the tree is the one of the pass under way, the
// runs whose prefixes spend no more preemptions than its level, and the
// runs left are the ones of that pass alone. A node's subtrees are then the
// options the pass keeps rather than the options of its choice, as the
// subtrees a pass leaves to later ones are in neither the runs made nor the
// stack, and dividing by them would count their share as explored. What an
// option costs is known to the run that went through the node only, so
// each subtree carries the weight children worked out (see Sim.children),
// and a checkpoint saves it. The runs the estimate scales are the pass's,
// apart from the ones made again, which are a small share of them.
//
// A subtree a worker has taken is no longer on the stack and its run is
// counted as made, though the subtrees the run reveals are not pushed until
// it ends. While a worker runs it, as the progress line asks, its share is
// counted as left, or the first run alone would make the tree look
// explored whole.
//
// Under PartialOrder a node's subtrees are the ones pushed or run from it,
// not the options of its choice, which would count the subtrees the
// reduction leaves out. A later run may still add some, so the estimate may
// be off either way.
//
// Early in an exploration the share explored comes out several times too
// large, since the first runs follow the paths with the fewest choices,
// and the runs left as many times too few, which would read as nearly done.
// Below minExplored no count is given, which also keeps 1-w clear of the
// rounding of a w near 1 and the runs left within a few times the runs made.
func (f *frontier) remaining() (explored float64, left int) {
	var subtrees map[string]int
	if f.partial {
		subtrees = map[string]int{}
		for k := range f.pushed {
			if k != "" {
				subtrees[parentKey(k)]++
			}
		}
	}
	lead := int(f.leadEnd.Load())
	weight := func(sub subtree) float64 {
		if f.iterative && !f.partial {
			return sub.weight
		}
		prefix := sub.prefix
		share := 1.0
		// The key grows with the prefix rather than being made again at each
		// choice, as a progress line computes this under f.mu for every
		// subtree on the stack.
		var key strings.Builder
		for i, c := range prefix {
			if i >= lead { // before lead, no subtree but the one taken
				d := c.n
				if f.partial {
					d = subtrees[key.String()]
				}
				share /= float64(max(d, 1))
			}
			if f.partial {
				writeKey(&key, c)
			}
		}
		return share
	}
	w := 0.0
	for _, sub := range f.stack {
		w += weight(sub)
	}
	for _, sub := range f.taken {
		if sub != nil {
			w += weight(*sub)
		}
	}
	explored = max(1-w, 0)
	if explored < minExplored {
		return explored, 0
	}
	runs := f.prior + f.runs
	if f.iterative {
		runs = f.passRuns
	}
	return explored, roughly(float64(runs) * w / explored)
}

// estimable reports whether remaining can estimate the runs left, which a
// sampled exploration has no tree for, and the pass a checkpoint of an
// earlier version was saved in no weights for. f.mu is held, or every
// worker has returned.
func (f *frontier) estimable() bool {
	return !f.random && (!f.iterative || f.passEstimated)
}

// minExplored is the share of the tree explored from which the runs left
// are estimated. On small scenarios the runs left came out as low as a
// fifth of the true count up to about 20% explored, and within two times
// from there.
const minExplored = 0.2

// roughly rounds n to one significant figure, as the estimate is no more
// precise than that, and its exact value would differ between workers'
// orders of finishing.
func roughly(n float64) int {
	if n < 1 {
		return 1
	}
	e := math.Pow(10, math.Floor(math.Log10(n)))
	return int(math.Round(n/e) * e)
}

// checkpoint is the rest of an exploration MaxRuns, MaxDuration or a signal
// cut short, as the subtrees not explored yet, each as the choices that lead
// to it. Under IterativeBounding they are the rest of the current pass,
// whose subtrees of lower levels lead to runs of its level through runs made
// before, and the later passes start from the root again.
// checkpointVersion is the version of the checkpoint format. 2 is the tree
// of eager starts and of INSERT yielding first, whose prefixes a checkpoint
// of version 1 does not name, 4 the tree of consumers that handle
// deliveries at once, which versions 2 and 3 do not name, and 6 the tree
// in which a change by a process a working tick spawned counts as
// progress, so that runs versions 4 and 5 cut at MaxIdleTicks go on into
// subtrees those versions do not name. An exploration under
// IterativeBounding saves version iterativeCheckpointVersion, with its pass
// and each subtree's level, so that one of another strategy, or a detest
// that knows no levels, refuses it rather than resume it in another order.
// One under PartialOrder saves partialCheckpointVersion, or
// partialIterativeCheckpointVersion under both, with the records of the
// reduction: its stack holds only the subtrees the reduction kept, so an
// exploration without it, or a detest that cannot restore the records,
// would resume it missing the rest. The four move together when the tree
// changes, as load tells the strategies apart by them. The records also
// carry the names depIdent and depRecord give, and what record and sleepFor
// make of them, so partialCheckpointVersion and
// partialIterativeCheckpointVersion move when those change too: a sleeper
// saved under an old name conflicts with no step and is never woken.
//
// The two under IterativeBounding moved from 7 and 9 when the estimate of
// the runs left in a pass came, which needs each subtree's weight and the
// pass's runs. A checkpoint of 7 names the same tree, so it is still
// resumed, without an estimate for the pass it was saved in, until the tree
// changes and the four move again.
//
// The two under PartialOrder moved from 8 and 11 when a step that made a
// data choice stopped sleeping. A record saved before holds such a step
// with the accesses of its first branch only, so a resumed exploration
// would leave it asleep where a later branch is dependent, and is refused
// instead. 9 is refused for the same reason.
//
// They moved again from 12 and 13 when an RUnlock of a read lock the
// caller did not take became a write, a step that takes a lock after
// waiting for it came to touch the lock, and a step that ends the run, in a
// violation or a cut, came to touch everything. A record saved before holds
// such a step with less than it touches, so a resumed exploration would
// leave it asleep beside steps it does not commute with, and is refused
// instead.
const (
	checkpointVersion                 = 6
	iterativeCheckpointVersion        = 10
	partialCheckpointVersion          = 14
	partialIterativeCheckpointVersion = 15

	unweightedIterativeCheckpointVersion = 7
)

// checkpointVersionFor is the version an exploration saves and resumes.
func checkpointVersionFor(iterative, partial bool) int {
	switch {
	case iterative && partial:
		return partialIterativeCheckpointVersion
	case partial:
		return partialCheckpointVersion
	case iterative:
		return iterativeCheckpointVersion
	}
	return checkpointVersion
}

type checkpoint struct {
	Version  int             `json:"version"`
	Runs     int             `json:"runs"`           // explored before, in all the explorations so far
	Cuts     int             `json:"cuts,omitempty"` // of those runs, the ones cut at MaxIdleTicks
	Subtrees [][]savedChoice `json:"subtrees"`
	// Level, Higher and Levels are the pass of IterativeBounding, whether
	// it left out a subtree of a higher level, and each subtree's level.
	Level  int   `json:"level,omitempty"`
	Higher bool  `json:"higher,omitempty"`
	Levels []int `json:"levels,omitempty"`
	// Weights are, under IterativeBounding without PartialOrder, each
	// subtree's weight in the pass's tree, and PassRuns, under
	// IterativeBounding, the runs the pass made, so that the estimate of
	// the runs left in it goes on.
	Weights  []float64 `json:"weights,omitempty"`
	PassRuns int       `json:"passRuns,omitempty"`
	Reached  []string  `json:"reached,omitempty"` // Sometimes conditions met so far
	Refused  []string  `json:"refused,omitempty"` // statements refused as unsupported so far
	// Lazy is why EagerStart was dropped, so that a resumed exploration
	// goes on in the tree its subtrees belong to.
	Lazy string `json:"lazy,omitempty"`
	// After is whether the exploration ran under ExploreAfter, whose tree
	// takes no fault and spends no preemption before its state.
	After bool `json:"after,omitempty"`
	// Pushed, Asleep and Explored are, under PartialOrder, the records the
	// frontier keeps after prune, by prefix key: the subtrees pushed or run,
	// the sleep set that arrived at a state and the options run from it.
	Pushed   []savedPushed          `json:"pushed,omitempty"`
	Asleep   map[string][]savedStep `json:"asleep,omitempty"`
	Explored map[string][]savedStep `json:"explored,omitempty"`
}

type savedPushed struct {
	Key          string `json:"key"`
	Ident        string `json:"ident,omitempty"`
	Conservative bool   `json:"conservative,omitempty"`
}

// savedStep is a sleeper or an explored option, with the access set its
// step had.
type savedStep struct {
	Ident        string          `json:"ident"`
	Acc          map[string]bool `json:"acc,omitempty"`
	Conservative bool            `json:"conservative,omitempty"`
}

type savedChoice struct {
	Label  string `json:"label"`
	N      int    `json:"n"`
	Picked int    `json:"picked"`
	FP     uint64 `json:"fp,omitempty"`
	Free   int    `json:"free,omitempty"` // under IterativeBounding (see choice.free)
}

// load resumes from the checkpoint at path, if there is one.
func (f *frontier) load(path string) error {
	b, err := os.ReadFile(path) //nolint:gosec // the path the user gave in DETEST_CHECKPOINT
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var ck checkpoint
	if err := json.Unmarshal(b, &ck); err != nil {
		return fmt.Errorf("detest: %s is not a checkpoint of this detest: %w", path, err)
	}
	var iterative, partial, unweighted bool
	switch ck.Version {
	case checkpointVersion:
	case iterativeCheckpointVersion:
		iterative = true
	case unweightedIterativeCheckpointVersion:
		iterative, unweighted = true, true
	case partialCheckpointVersion:
		partial = true
	case partialIterativeCheckpointVersion:
		iterative, partial = true, true
	default:
		return fmt.Errorf("detest: %s is not a checkpoint of this detest: version %d", path, ck.Version)
	}
	switch {
	case !iterative && f.iterative:
		return fmt.Errorf("detest: %s is a checkpoint of an exploration without IterativeBounding, which it cannot resume in its order", path)
	case iterative && !f.iterative:
		return fmt.Errorf("detest: %s is a checkpoint of an exploration under IterativeBounding, which only IterativeBounding resumes", path)
	case !partial && f.partial:
		return fmt.Errorf("detest: %s is a checkpoint of an exploration without PartialOrder, whose subtrees the reduction has no records for", path)
	case partial && !f.partial:
		return fmt.Errorf("detest: %s is a checkpoint of an exploration under PartialOrder, whose stack lacks the subtrees the reduction left out, which only PartialOrder resumes", path)
	case iterative && !validLevels(ck):
		// A level the runs do not spend would make them again unchecked,
		// or count them at another pass, where nothing in the runs tells.
		return fmt.Errorf("detest: %s is not a checkpoint of this detest: its levels do not fit its pass", path)
	case iterative && !partial && !unweighted && !validWeights(ck):
		return fmt.Errorf("detest: %s is not a checkpoint of this detest: its weights do not fit its subtrees", path)
	}
	f.stack = f.stack[:0]
	for k, st := range ck.Subtrees {
		p := make([]choice, len(st))
		for i, c := range st {
			p[i] = choice{label: c.Label, n: c.N, picked: c.Picked, fp: c.FP, free: c.Free}
		}
		sub := subtree{prefix: p}
		if f.iterative {
			sub.level = ck.Levels[k]
		}
		if iterative && !partial && !unweighted {
			sub.weight = ck.Weights[k]
		}
		f.stack = append(f.stack, sub)
	}
	f.level, f.higher = ck.Level, ck.Higher
	f.passRuns, f.passEstimated = ck.PassRuns, !unweighted
	f.prior, f.cuts, f.lazy = ck.Runs, ck.Cuts, ck.Lazy
	f.exploreAfter, f.afterLoaded = ck.After, true
	for _, n := range ck.Reached {
		f.reach(n)
	}
	for _, m := range ck.Refused {
		f.refuse(m)
	}
	if partial {
		f.pushed = map[string]*subtree{"": {}}
		for _, p := range ck.Pushed {
			f.pushed[p.Key] = &subtree{ident: p.Ident, conservative: p.Conservative}
		}
		f.zIn = map[string][]sleeper{}
		for k, z := range ck.Asleep {
			// A state recorded with no sleeper is still recorded, so that a
			// later run does not record another sleep set for it.
			f.zIn[k] = nil
			for _, s := range z {
				f.zIn[k] = append(f.zIn[k], sleeper{ident: s.Ident, acc: s.Acc})
			}
		}
		f.explored = map[string][]explored{}
		for k, xs := range ck.Explored {
			for _, x := range xs {
				f.explored[k] = append(f.explored[k], explored{ident: x.Ident, acc: x.Acc, conservative: x.Conservative})
			}
		}
		f.pruneAt = max(f.pruneFloor, 2*len(f.pushed))
	}
	return nil
}

// save writes the subtrees left to path.
func (f *frontier) save(path string) error {
	ck := checkpoint{Version: checkpointVersion, Runs: f.prior + f.runs, Cuts: f.cutRuns(), Lazy: f.lazy, After: f.exploreAfter}
	for n := range f.reached {
		ck.Reached = append(ck.Reached, n)
	}
	sort.Strings(ck.Reached)
	ck.Refused = slices.Sorted(maps.Keys(f.refused))
	for _, sub := range f.stack {
		st := make([]savedChoice, len(sub.prefix))
		for i, c := range sub.prefix {
			st[i] = savedChoice{Label: c.label, N: c.n, Picked: c.picked, FP: c.fp, Free: c.free}
		}
		ck.Subtrees = append(ck.Subtrees, st)
		if f.iterative {
			ck.Levels = append(ck.Levels, sub.level)
		}
		if f.iterative && !f.partial && f.passEstimated {
			ck.Weights = append(ck.Weights, sub.weight)
		}
	}
	ck.Version = checkpointVersionFor(f.iterative, f.partial)
	switch {
	case f.iterative && !f.passEstimated:
		// Resumed from a checkpoint without the weights, the pass has none
		// to save either, and saved as weighted it would be estimated from
		// shares of 0.
		ck.Level, ck.Higher = f.level, f.higher
		ck.Version = unweightedIterativeCheckpointVersion
	case f.iterative:
		ck.Level, ck.Higher, ck.PassRuns = f.level, f.higher, f.passRuns
	}
	if f.partial {
		// Only the records of the states a run still goes through are
		// saved, so the checkpoint is as large as the stack, whatever the
		// runs made before.
		f.pruneAt = 0
		f.prune()
		for _, k := range slices.Sorted(maps.Keys(f.pushed)) {
			if k == "" {
				continue
			}
			p := f.pushed[k]
			ck.Pushed = append(ck.Pushed, savedPushed{Key: k, Ident: p.ident, Conservative: p.conservative})
		}
		ck.Asleep = map[string][]savedStep{}
		for k, z := range f.zIn {
			var out []savedStep
			for _, s := range z {
				if savable(s.ident, s.acc) {
					out = append(out, savedStep{Ident: s.ident, Acc: s.acc})
				}
			}
			ck.Asleep[k] = out
		}
		ck.Explored = map[string][]savedStep{}
		for k, xs := range f.explored {
			for _, x := range xs {
				if savable(x.ident, x.acc) {
					ck.Explored[k] = append(ck.Explored[k], savedStep{Ident: x.ident, Acc: x.acc, Conservative: x.conservative})
				}
			}
		}
	}
	b, err := json.Marshal(ck)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600) //nolint:gosec // the path the user gave in DETEST_CHECKPOINT
}

// savable reports whether a sleeper or an explored option survives JSON as
// it is. JSON turns invalid UTF-8, such as in a row key a Go string holds
// raw bytes in, into U+FFFD, and a resource renamed so would no longer
// conflict with the one it stands for, leaving asleep a step a dependent one
// should wake. Leaving one out instead only makes runs again.
func savable(ident string, acc map[string]bool) bool {
	if !utf8.ValidString(ident) {
		return false
	}
	for res := range acc {
		if !utf8.ValidString(res) {
			return false
		}
	}
	return true
}

// validLevels reports whether the pass and the subtrees' levels of a
// checkpoint under IterativeBounding fit together, as a pass holds subtrees
// of its level or lower only.
func validLevels(ck checkpoint) bool {
	if ck.Level < 0 || len(ck.Levels) != len(ck.Subtrees) {
		return false
	}
	for _, l := range ck.Levels {
		if l < 0 || l > ck.Level {
			return false
		}
	}
	return true
}

// validWeights reports whether a checkpoint under IterativeBounding without
// PartialOrder holds a weight for each subtree, each a share of the pass's
// tree, and a count of the pass's runs.
func validWeights(ck checkpoint) bool {
	if len(ck.Weights) != len(ck.Subtrees) || ck.PassRuns < 0 {
		return false
	}
	for _, w := range ck.Weights {
		if w < 0 || w > 1 {
			return false
		}
	}
	return true
}
