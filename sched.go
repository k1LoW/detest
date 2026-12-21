package detest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type choice struct {
	label  string
	n      int
	picked int
	replay bool
	// fp is the run's fingerprint when it made the choice: a hash of the
	// operations and the options before it. A run replaying the choice must
	// arrive at it with the same fingerprint; 0 when unknown, as for
	// DETEST_REPLAY.
	fp uint64
	// free is the option a run takes past its prefix by default, which
	// shrinking goes back to. Before the state ExploreAfter waits for it is
	// the pick, under IterativeBounding without PartialOrder the first
	// option of a step choice that preempts nothing, and 0 otherwise.
	free int
}

// rank is the place of the picked option in the order a pass explores the
// options of the choice in. The run takes free first and its subtrees take
// the others from the first on, so comparing picks alone would put a
// subtree of an option before free ahead of the runs explored before it.
// Without IterativeBounding, or under PartialOrder, free is 0 and the rank
// is the pick, except before the state ExploreAfter waits for, where every
// rank is 0.
func (c choice) rank() int {
	switch {
	case c.picked == c.free:
		return 0
	case c.picked < c.free:
		return c.picked + 1
	default:
		return c.picked
	}
}

type violation struct {
	kind string
	err  error
}

type procState int

const (
	stateReady procState = iota
	stateBlockedLock
	stateBlockedTime
	stateBlockedOutside // blocked on a primitive detest does not model (channel, timer, WaitGroup)
	stateDone
)

type eventKind int

const (
	evYield eventKind = iota
	evBlocked
	evDone
	evSync  // a process back from outside detest asks to be run now (see syncOutside)
	evDrain // the resumed process asks to go on once every other goroutine settled (see drain)
)

type procEvent struct {
	kind eventKind
	err  error
	op   uint64 // evYield: hash of the operation the process yields at
}

type abortSentinel struct{}

// Values of Proc.away.
const (
	awayOutside = iota + 1
	awayCrashed
)

type triggerKind int

const (
	trigMessage triggerKind = iota
	trigLoop
	trigManual
	trigSpawn
)

type procType struct {
	name      string
	kind      triggerKind
	instances int
	maxRuns   int
	queue     *Queue
	loopFn    func(p *Proc) error
	msgFn     func(p *Proc, msg Msg) error
	after     func(st *State) bool
	when      func() bool
	// fromLoop marks a type spawned by a loop, or by a process a loop
	// spawned, whose changes are the loop's activity rather than progress
	// until tick, the loop's tick it descends from, returns having done
	// work.
	fromLoop bool
	tick     *Proc
}

// ProcOption configures a process type.
type ProcOption func(*procType)

// Instances sets how many instances of a process type may run concurrently.
// A Loop or Manual type runs one at a time by default, and an OnMessage
// type has no limit.
func Instances(n int) ProcOption { return func(pt *procType) { pt.instances = n } }

// After restricts a manual process to start only once the predicate holds.
func After(pred func(st *State) bool) ProcOption { return func(pt *procType) { pt.after = pred } }

// When lets a loop or manual process start only while pred holds. Use it to
// express that a periodic sweep has work to do: a tick that would find nothing
// is a no-op whose position in the schedule does not matter, and skipping it
// removes the branching those no-op ticks would add. pred reads committed
// state (for example through DB.Peek) and must not yield.
func When(pred func() bool) ProcOption { return func(pt *procType) { pt.when = pred } }

// OnMessage registers a process type started by delivering a message of q.
// A returned error redelivers the message, bounded by MaxRedeliveries. Every
// message waiting in q may be handled at once, as a broker that pushes to a
// handler, such as Pub/Sub push, runs deliveries concurrently, and a
// duplicate may then be handled while its original is. Instances(k) bounds
// it, such as Instances(1) for a pull consumer with one worker.
func (s *Sim) OnMessage(name string, q *Queue, fn func(p *Proc, msg Msg) error, opts ...ProcOption) {
	s.declare("OnMessage")
	// There is no limit by default, because a limit the test did not choose
	// keeps deliveries from overlapping without anything reporting it.
	pt := &procType{name: name, kind: trigMessage, instances: 1 << 30, queue: q, msgFn: fn}
	for _, o := range opts {
		o(pt)
	}
	q.consumers = append(q.consumers, pt)
	s.addType(pt)
}

// Loop registers a periodic process type that the scheduler may start at any
// point, at most maxRuns times per run.
func (s *Sim) Loop(name string, maxRuns int, fn func(p *Proc) error, opts ...ProcOption) {
	s.declare("Loop")
	pt := &procType{name: name, kind: trigLoop, instances: 1, maxRuns: maxRuns, loopFn: fn}
	for _, o := range opts {
		o(pt)
	}
	s.addType(pt)
}

// Manual registers a process type started at an arbitrary point, such as a
// user-issued cancel, at most maxRuns times per run.
func (s *Sim) Manual(name string, maxRuns int, fn func(p *Proc) error, opts ...ProcOption) {
	s.declare("Manual")
	pt := &procType{name: name, kind: trigManual, instances: 1, maxRuns: maxRuns, loopFn: fn}
	for _, o := range opts {
		o(pt)
	}
	s.addType(pt)
}

type run struct {
	s       *Sim
	rng     *rand.Rand   // the Random strategy's draws past the prefix and ExploreAfter's state; nil picks the first option, or want
	seen    seenChoices  // under Random, the worker's earlier runs' shallow choices
	path    uint64       // under Random, a hash of the picks so far, which keys seen
	prio    *prioritized // under Prioritized, how the steps are picked
	want    int          // the option the next step choice takes, under Prioritized, PartialOrder or IterativeBounding, or before ExploreAfter's state
	steps   int          // the steps taken past ExploreAfter's state, which Prioritized measures a run in
	prefix  []choice
	choices []choice
	pos     int
	procs   []*Proc
	opts    []option       // reused by enabled, whose result lives for one step
	ids     map[string]int // processes started so far, by name, which number them
	// eagerBreak is why eager starts left out schedules of this run that
	// matter, found after the starts (see breakEager), and poolWaits the
	// waits for a pool connection before the run, which a wait in it adds
	// to.
	eagerBreak atomic.Pointer[eagerStartError]
	poolWaits  int64
	clock      int64
	trace      []step
	failures   int
	crashes    int
	stalls     int
	runs       map[*procType]int
	abort      chan struct{}
	ctx        context.Context // Proc.Context; canceled when the run ends
	cancel     context.CancelFunc
	current    *Proc
	preempts   int
	prev       *State
	version    int
	idleAt     map[*procType]int
	// poolStuck is when the scheduler began waiting on the clock for pool
	// waits alone, with committed state at poolStuckVersion and poolGiven
	// sessions given back. A wait that ends by its own context and is asked
	// again restarts no wait of the scheduler's, so the bound is kept across
	// them until something changes.
	poolStuck        time.Time
	poolStuckVersion int
	poolStuckGiven   int64
	// tick counts the steps taken, ExploreAfter's included, which order the
	// calls and returns a SequentialModel records in hist.
	tick atomic.Int64
	hist history
	// idle holds, under PartialOrder, the last idle tick of each loop, as
	// idleAt does otherwise, changes every change of committed state, and
	// idleChildren marks a run in which a loop's tick spawned or adopted a
	// process (see idleGated).
	idle         map[*procType]*idleTick
	changes      []change
	changeFrom   int // the first event of the trace the next change covers
	idleChildren bool
	// progress counts the changes made by processes other than loops and
	// the processes they spawned, the loop ticks that did work, and the
	// changes of processes such a tick spawned once it returned. idleRun
	// counts a loop's idle ticks since progress last moved, at idleSeen.
	progress int
	idleRun  map[*procType]int
	idleSeen map[*procType]int
	cut      bool       // a loop went idle more than MaxIdleTicks allows
	pending  *violation // raised by a simulated resource during a step
	fp       uint64     // fingerprint of the run so far (see choice.fp)
	tracing  bool       // keep the trace (see note)
	snap     *State     // the latest snapshot, whose tables the next one reuses
	// queuesTouched records a queue change since snap was taken.
	queuesTouched bool
	// measuring marks the run Prioritized measures k on, which is no run of
	// the exploration and so reports nothing of what it reached or refused.
	measuring bool
	// lead holds while the run follows the fixed schedule before the state
	// ExploreAfter waits for, and leadEnd is the number of choices made
	// before that state held, or all of them in a run that ended before,
	// which no run branches at.
	lead    bool
	leadEnd int
	// spinProc took the last step, and is the spinner once its own count of
	// steps without a change reaches MaxSpins (see MaxSpins).
	spinProc *Proc
	// handoffs counts the times a spinning process gave way with committed
	// state at handoffVersion, and spinners and gaveTo are the processes on
	// either side, so that processes taking turns at spinning are caught too.
	handoffs       int
	handoffVersion int
	spinners       []*Proc
	gaveTo         []*Proc
	// outside counts the processes blocked outside detest, which may wake and
	// call into detest without being resumed. Those calls run concurrently with
	// the resumed process, hence atomic.
	outside atomic.Int32
	gidMu   sync.Mutex
	byGid   map[string]*Proc // process by goroutine id, for attributing statements
	// adopting holds the goroutines that called into detest for the first
	// time and wait to be taken in as processes (see adopt), guarded by gidMu.
	adopting []*Proc
	// adoptCh wakes waitOutside when a goroutine is adopted.
	adoptCh chan struct{}
	// cancels holds the statements whose context ended while they were
	// parked, and the transactions database/sql rolled back from a goroutine
	// of its own, for the scheduler to apply (see takeCancels), guarded by
	// cancelMu. cancelCh wakes waitOutside for them.
	cancelMu sync.Mutex
	cancels  []txCancel
	cancelCh chan struct{}
	// sharedLog is the statements goroutines ran on shared transactions in
	// the step of epoch sharedEpoch, guarded by the engine mutex.
	sharedEpoch int64
	sharedLog   []sharedAccess
	// began is set once the scheduler first resumes a process. Goroutines
	// woken outside detest read it, unlike current, which the scheduler
	// changes while they run.
	began atomic.Bool
	// depTrace is what the run's steps touched, under PartialOrder, and
	// depExtra the options the preemption bound left out of the last
	// enabled(), which the reduction counts as enabled all the same.
	depTrace *depTrace
	depExtra []option
	// depTainted holds the pools a session setting was set on a connection
	// of in this run, whose connections are recorded from then on.
	depTainted map[int]bool
	// The sleep sets (see sleep.go): the transitions asleep now, the sleep
	// set of the prefix, applied once its last choice is made, the sleep set
	// that arrived at each step choice, and whether the run stopped because
	// every option left was asleep.
	sleep        []sleeper
	sleepPending []sleeper
	sleepIn      map[int][]sleeper
	covered      bool
	// switchFree is set when a step leaves its process unable to go on,
	// until the next step (see curRunning).
	switchFree bool
	// costs holds, under IterativeBounding without PartialOrder (see
	// passesByCost), what each choice of the run costs in preemptions,
	// aligned with choices, and stepPreempt the options of the step choice
	// being made that preempt (see stepCost).
	costs       []stepCost
	stepPreempt []bool
	// passBound is the bound of a pass of IterativeBounding with
	// PartialOrder, when passBounded, which enabled applies instead of
	// MaxPreemptions, and boundCut records that the bound left an option
	// out, so that a pass at a higher bound has runs to make.
	passBound   int
	passBounded bool
	boundCut    bool
	// lostCommits counts the commits whose acknowledgement was lost, for
	// MaxLostCommits.
	lostCommits int
	// reduced is a run of the exploration under PartialOrder, which ends
	// it once a process spins out (see spinOutError). A replay, a shrink
	// or a retrace goes on, as it only remakes a run.
	reduced bool
}

// stepCost is what the alternatives of a choice cost under
// IterativeBounding without PartialOrder, as the preemptions the run spent before it and, for a
// step choice, which options take the CPU from a process that could go on.
// A data or fault choice costs none.
type stepCost struct {
	before  int
	preempt []bool
}

// level returns the preemptions a run taking option v at this choice has
// spent once it is made.
func (c stepCost) level(v int) int {
	if v < len(c.preempt) && c.preempt[v] {
		return c.before + 1
	}
	return c.before
}

type step struct {
	proc string
	op   string
	loc  string
}

// Proc is one running process instance.
type Proc struct {
	depOp      uint64    // PartialOrder: the operation the process yields at
	depCreator *depEvent // PartialOrder: the event the process was created in, until its first step
	name       string
	pt         *procType
	r          *run
	resume     chan struct{}
	ev         chan procEvent
	state      procState
	waitRow    *rowWait // the row lock we wait for
	waitLock   waitable // Mutex or RWMutex we wait for
	waitAt     int64
	// stall is how long the process sleeps on the bubble's clock when it is
	// next resumed, set by the scheduler before it resumes the process.
	// stalling is the scheduler's own record of it, which the process does
	// not touch.
	stall    time.Duration
	stalling bool
	tx       *Tx   // transaction opened by a hand-written model through DB.Tx
	txs      []*Tx // transactions opened through the database/sql driver
	msg      *qmsg
	prio     uint64        // under Prioritized, the higher the sooner it runs
	exited   chan struct{} // closed when the process's goroutine returns
	err      error
	gid      string // goroutine id, for inspecting its state in runtime.Stack
	// adopted marks a process for a goroutine the code under test started
	// itself (see adopt). Its parent is the process that started it, and its
	// family the process detest started that it descends from, with which it
	// crashes.
	adopted bool
	parent  *Proc
	creator string // the id of the goroutine that started an adopted one
	// first describes the call an adopted goroutine was adopted at, which
	// orders the goroutines of a parent taken in at the same step.
	first  string
	family *Proc
	kids   int // goroutines adopted from this process, for naming them
	// returned marks an adopted goroutine seen to have returned. Done alone
	// does not tell, since one that crashed with its family is done while its
	// goroutine still runs.
	returned bool
	// killed marks a process detest started that crashed, so that a
	// goroutine of its pod calling into detest only afterwards is dead too.
	killed bool
	// victimOf is the transaction this process waits for a lock on behalf
	// of, once the transaction that closed a cycle of lock waits picked it as
	// the deadlock victim. It is per process, since several goroutines may
	// wait on behalf of one transaction, and each must see the abort.
	victimOf *Tx
	// conns are the connections of hand-written transactions the process
	// runs an operation on, which its crash gives back (see enterOp).
	conns []*txConn
	// lingering marks a process detest started whose goroutine was still
	// running when its run ended and reap gave up on it. It is turned away
	// in later runs as a retired adopted goroutine is.
	lingering bool
	// away is awayOutside while the process is blocked outside detest, and
	// awayCrashed once it crashed with its family there. Its goroutine reads
	// it when it wakes, alongside the scheduler, hence atomic.
	away atomic.Uint32
	// started is the run's version when the process started, and bumps
	// counts the version changes the process made itself. An idle loop tick
	// saw no change another process made after it started, even one
	// committed while the tick ran, so such a change lets the loop tick
	// again. Its own writes do not, or a tick that records something every
	// time it finds nothing to do would wake its loop forever.
	started int
	bumps   int
	// worked marks a loop tick that returned without ErrIdle, whose spawned
	// processes then make progress with their changes.
	worked bool
	// touched is what the process touched of the simulated resources, for
	// a loop tick under PartialOrder, and touchedAll that it touched
	// something the trace cannot place (see idleGated).
	touched    map[string]bool
	touchedAll bool
	// spins counts the steps the process took with committed state at
	// spinVersion, for MaxSpins. It is kept across the steps other processes
	// take in between, or a schedule that switches at almost every step, as
	// Random does, would never let a count reach MaxSpins, and processes
	// taking turns at waiting for each other would go on for ever.
	spins       int
	spinVersion int
	// stmtDone is the Done channel of the context of the statement the
	// process runs in the driver, which ends its parks there (see wait).
	stmtDone <-chan struct{}
	// syncing is set while the scheduler runs the process on as part of
	// the current step (see runSync), where processes woken together run
	// in the order the runtime woke them.
	syncing bool
	// inSim marks that the process holds the Sim's engine mutex, which it
	// gives up while parked (see enter).
	inSim bool
	// dead marks a process that crashed while parked in detest, which a
	// statement context ending later must not wake.
	dead atomic.Bool
}

// Name returns the instance name, the name it was declared or spawned with
// and its number among the processes of that name, such as "sweeper#2".
// Process types are declared under names of their own, and a spawn does not
// take the name of one.
func (p *Proc) Name() string { return p.name }

// Current returns the process whose goroutine is calling. Production code
// called from a process does not carry the *Proc, so fakes injected at its
// boundaries (clients, drivers) use this instead. A goroutine the code under
// test started itself is adopted as a process of its own the first time it
// calls (see adopt).
func (s *Sim) Current() *Proc { return s.currentAs(nil) }

// currentAs is Current for an entry point that can describe the call it is
// about to make, such as a statement with its arguments. A goroutine adopted
// at the call is ordered among its siblings by the description, which is
// built only then.
func (s *Sim) currentAs(first func() string) *Proc {
	r := s.live.Load()
	if r == nil {
		return nil
	}
	if !r.began.Load() {
		// A seed, before any process ran. It may wake a goroutine of an
		// earlier run, such as by closing that run's channel, which must be
		// turned away rather than run as part of the seed: a retired one, or
		// one that never called into detest before. No process ran yet, so a
		// caller other than the scheduler's own goroutine is one of those.
		if s.onSchedGoroutine() {
			return nil
		}
		gid := goroutineID()
		if p := s.retired(gid); p != nil {
			return p
		}
		return s.retireUnknown(gid)
	}
	onProc, _ := onProcGoroutine()
	// While no process is blocked outside detest, every process detest started
	// but the resumed one is parked inside detest and cannot be calling, so the
	// lookup would return r.current anyway. It is skipped because goroutineID
	// takes a runtime-wide lock, which parallel workers contend on.
	if onProc && r.outside.Load() == 0 && s.lingerN.Load() == 0 {
		return r.current
	}
	p := s.lookup(r, onProc, first)
	if p == nil {
		return nil
	}
	p.comeBack()
	return p
}

func (r *run) choose(label string, n int) int {
	return r.chooseAs(label, n, false)
}

// chooseAs makes a choice, which is the scheduler's choice of the next
// step when step is set. The label alone does not tell it apart, as a
// process may pass any label to Choose.
func (r *run) chooseAs(label string, n int, step bool) int {
	if n <= 0 {
		panic("detest: choose with n <= 0")
	}
	if r.over() {
		// A process the run left parked unwinds with errRunOver, and code
		// that compensates may choose. Recorded, the choice would be
		// explored as a branch of a run that has ended, made at a point
		// no replay of the run's choices reaches the same way. Such
		// processes unwind together, so the choice touches nothing of the
		// run, not even r.want.
		return 0
	}
	fp := r.fp
	picked := 0
	if r.pos < len(r.prefix) {
		c := r.prefix[r.pos]
		var mismatch error
		switch {
		case !c.replay && c.n != n:
			mismatch = fmt.Errorf("detest: the simulation is nondeterministic, or the checkpoint is of another version of it: choice %d (%s) had %d options, now %d", r.pos, label, c.n, n)
		case c.picked >= n:
			mismatch = fmt.Errorf("detest: the schedule picks %d of %d options at choice %d (%s): it is of another version of the simulation", c.picked, n, r.pos, label)
		case c.fp != 0 && c.fp != fp:
			mismatch = fmt.Errorf("detest: the simulation is nondeterministic, or the checkpoint is of another version of it: the operations before choice %d (%s) differ from the run that recorded it. Look for what varies between runs of the code under test: map iteration order, the wall clock, randomness, or goroutines detest does not schedule", r.pos, label)
		}
		if mismatch == nil && r.lead && !c.replay && c.picked != max(r.want, 0) {
			// A subtree branches only past the state ExploreAfter waits for.
			mismatch = fmt.Errorf("detest: the checkpoint is of an exploration without ExploreAfter, or of one waiting for another state: choice %d (%s) branches before the state held", r.pos, label)
		}
		if mismatch != nil {
			// This may be a process's goroutine, which cannot fail the test.
			// The scheduler ends the run after the step and Explore fails the
			// test; the run goes on until then with the first option.
			r.pending = &violation{kind: "fatal", err: mismatch}
		} else {
			picked = c.picked
		}
	} else if r.lead {
		// The step's first option that is no fault (see execute), and else
		// the first. The choice draws nothing from the seed, but is checked
		// against earlier runs as a drawn one is.
		picked = max(r.want, 0)
		if r.rng != nil {
			r.checkSeen(label, n, fp)
			r.path = hashInt(r.path, int64(picked))
		}
	} else if r.rng != nil {
		r.checkSeen(label, n, fp)
		if r.want >= 0 {
			picked = r.want
		} else {
			picked = r.rng.IntN(n)
		}
		r.path = hashInt(r.path, int64(picked))
	} else if r.want >= 0 && step {
		picked = r.want // PartialOrder's default (see defaultPick), or IterativeBounding's
	}
	r.want = -1
	if r.sleepPending != nil && r.pos+1 == len(r.prefix) {
		// The sleep set holds from the state the prefix ends in: the step
		// making its last choice wakes what it depends on.
		r.sleep, r.sleepPending = r.sleepPending, nil
	}
	if !step {
		r.depChoice(picked)
	}
	free := 0
	if r.s.passesByCost() {
		c := stepCost{before: r.preempts}
		if step {
			c.preempt, r.stepPreempt = r.stepPreempt, nil
			free = max(slices.Index(c.preempt, false), 0)
		}
		r.costs = append(r.costs, c)
	}
	if r.lead {
		// The pick is the default, which shrinking keeps, as the first
		// option may be a fault the fixed schedule does not take.
		free = picked
	}
	r.choices = append(r.choices, choice{label: label, n: n, picked: picked, fp: fp, free: free})
	r.pos++
	r.mixString(label)
	r.mixInt(int64(picked))
	return picked
}

// option is one thing the scheduler may do next. It is a plain value rather
// than a closure because enabled builds every option at every step.
type option struct {
	kind optionKind
	p    *Proc     // optResume
	q    *Queue    // optDeliver
	i    int       // optDeliver: index of the message in q
	pt   *procType // optDeliver, optStart
}

type optionKind uint8

const (
	optResume optionKind = iota
	optDeliver
	optStart
	optCrash
	optLose
	optStall
)

// apply does o. preempt reports whether it takes the CPU from the current
// process while that process could still run.
func (r *run) apply(o option, preempt bool) {
	if preempt {
		r.preempts++
	}
	switch o.kind {
	case optResume:
		r.resume(o.p)
	case optDeliver:
		r.deliver(o.q, o.i, o.pt)
	case optStart:
		r.runs[o.pt]++
		r.resume(r.spawn(o.pt, nil))
	case optCrash:
		r.crash(o.p)
	case optLose:
		r.lose(o.q, o.i)
	case optStall:
		r.stallProc(o.p)
	}
}

// preempting reports whether o takes the CPU from the current process while
// that process could still run. Moving off a spinner is fairness rather
// than a preemption, and a fault takes no step of another process.
func (r *run) preempting(o option) bool {
	cur := r.current
	return !o.kind.fault() && r.curRunning() && (o.kind != optResume || o.p != cur)
}

// curRunning reports whether the current process could go on, so that a
// switch away from it is a preemption. A process that a step left unable to
// go on, such as waiting for a lock, makes the next step a free switch even
// when a fault taken in between wakes it, such as a crash freeing the lock:
// a fault takes no step, so the process has not run since. Counted as a
// preemption, the switch would cost one in this order of two independent
// steps and none in the other, and the reduction relies on their costing
// the same.
func (r *run) curRunning() bool {
	cur := r.current
	return !r.switchFree && cur != nil && cur.state == stateReady && !r.keptOut(cur)
}

func (r *run) execute() (v *violation) {
	defer func() {
		close(r.abort)
		// Let the processes left parked unwind, and database/sql roll back the
		// transactions they left open, before the next run resets the simulated resources.
		r.cancel()
		r.s.settled()
		r.reap()
		r.retire()
		if rec := recover(); rec != nil {
			if _, ok := rec.(abortSentinel); !ok {
				panic(rec)
			}
		}
		if r.lead {
			// None of its choices is past the state, so none has subtrees.
			r.leadEnd = len(r.choices)
		}
		if v == nil && r.lead && !r.measuring {
			// Passed, it would count as a run explored when none was.
			v = &violation{kind: "fatal", err: fmt.Errorf("detest: the state ExploreAfter waits for never held: the run ended after %d choices without exploring anything; run with Verbose to see its trace", len(r.choices))}
		}
	}()
	for {
		if r.s.progress != nil {
			r.s.progress.steps.Add(1)
		}
		r.settleKeepingRun()
		if v := r.poolChanged(); v != nil {
			r.depLastStepEndsRun()
			return v
		}
		if r.pending != nil {
			r.depLastStepEndsRun()
			return r.pending
		}
		if r.cut {
			// A loop cut while the clock advanced or a process outside
			// settled: its tick is checked as any step, and only the checks
			// at quiescence are skipped.
			r.depLastStepEndsRun()
			return r.checkAlways()
		}
		if v := r.eagerUnsound(); v != nil {
			return v
		}
		if r.lead && r.s.exploreAfter(r.snapshot()) {
			r.lead, r.leadEnd = false, len(r.choices)
		}
		if r.s.eagerStart {
			started, v := r.startEager()
			if v != nil {
				return v
			}
			if started {
				// Check what the start left as after a step, and look for
				// another start that may be taken now.
				continue
			}
		}
		opts := r.enabled()
		// With a spinner kept out, crashes and losses left alone are no step
		// another process takes, and taking one would stand in for the
		// progress violation every run without it ends in.
		// The fixed schedule before ExploreAfter's state takes no fault, so
		// with only faults left it goes on as with nothing to run.
		leadStuck := r.lead && onlyFaults(opts)
		spun := (r.spinner() != nil || r.turnsSpent()) && onlyFaults(opts)
		// With only faults left, the run without one is explored too: a
		// fault may strike, and need not, and the run where none does may
		// end blocked for ever, which a fault taken every time would hide.
		declined := !leadStuck && !spun && len(opts) > 0 && onlyFaults(opts) && r.chooseAs("fault", 2, false) == 0
		if len(opts) == 0 || leadStuck || spun || declined {
			if r.advanceClock() {
				r.depBarrier("clock")
				// A process the clock wakes counts as running, as before. The
				// clock wakes every sleeper, so the reduction does not need
				// it free, and making it so would change the runs of every
				// model that waits for the clock.
				r.switchFree = false
				r.sleep = nil // the clock is a step every transition depends on
				continue
			}
			// A goroutine that returned is told apart before waiting, which
			// would otherwise last the whole outsideWaitLimit for it.
			if r.reapAdopted() {
				continue
			}
			if r.waitOutside() {
				r.depBarrier("waitoutside")
				r.switchFree = false
				r.sleep = nil // a process back from outside detest is a step every transition depends on
				continue
			}
			// One that slept after its last call may have returned while the
			// wait lasted, sending nothing.
			if r.reapAdopted() {
				continue
			}
			if r.turnsSpent() {
				return &violation{kind: "progress", err: fmt.Errorf("spinning %s gave way to %s %d times with no change to committed state in between while nothing else could run, so they would go on for ever; raise MaxSpins if they do that much work without committing", procNames(r.spinners), procNames(r.gaveTo), r.handoffs)}
			}
			if p := r.spinner(); p != nil {
				return &violation{kind: "progress", err: fmt.Errorf("process %s took %d steps without changing committed state while nothing else could run, so it would spin for ever; raise MaxSpins if it does that much work alone", p.name, p.spins)}
			}
			if len(opts) == 0 || leadStuck || declined {
				if v := r.eagerUnsound(); v != nil {
					return v
				}
				break
			}
		}
		i := 0
		if r.lead {
			// Not counted in steps, so that Prioritized draws its switches
			// and faults among the steps explored.
			i = slices.IndexFunc(opts, func(o option) bool { return !o.kind.fault() })
		} else {
			r.steps++
			if r.prio != nil {
				i = r.prio.pick(r, opts)
			}
			if k := r.defaultPick(opts); k >= 0 {
				r.want, i = k, k
			} else if r.covered {
				return nil
			}
		}
		if len(opts) > 1 && r.s.passesByCost() && !r.lead {
			r.stepPreempt = make([]bool, len(opts))
			for k, o := range opts {
				r.stepPreempt[k] = r.preempting(o)
			}
			// Past the prefix the run spends no preemption, so that every
			// run of a subtree costs what its prefix costs and the levels
			// partition the tree (see IterativeBounding).
			if r.pos >= len(r.prefix) {
				if k := slices.Index(r.stepPreempt, false); k >= 0 {
					r.want, i = k, k
				}
			}
		}
		if len(opts) > 1 {
			if r.prio != nil || r.lead {
				// Only the step choice takes the pick, or a lone option would
				// leave it to the next choice, such as an external call's
				// outcome.
				r.want = i
			}
			r.mixOptions(opts)
			i = r.chooseAs("step", len(opts), true)
		}
		o := opts[i]
		gaveWay, before := r.spinner(), r.version
		ci := -1
		if len(opts) > 1 {
			ci = len(r.choices) - 1
		}
		if ci >= 0 && r.depOn() {
			if r.sleepIn == nil {
				r.sleepIn = map[int][]sleeper{}
			}
			r.sleepIn[ci] = cloneSleep(r.sleep)
		}
		r.tick.Add(1)
		r.depStart(o, opts, ci)
		stepEvent := r.depCur()
		// Moving off a spinner is fairness, not a preemption: it could not
		// have gone on, so the switch spends none of the budget.
		r.apply(o, !r.lead && r.preempting(o))
		r.depEnd()
		r.wake(stepEvent)
		if !o.kind.fault() {
			cur := r.current
			r.switchFree = cur == nil || cur.state != stateReady || r.keptOut(cur)
		}
		r.countSpin(o, before)
		if gaveWay != nil {
			r.handoff(gaveWay, before)
		}
		if r.reduced && (r.spinner() != nil || r.turnsSpent()) {
			// Ordering only the step that keeps the spinner out, as the
			// step of every other process lets it run again, still misses
			// the steps that restart its count within the spin, and so the
			// spin counts an application stores or branches on. Recording
			// those makes every pair of steps depend on each other, since
			// every step either counts a spin, ends one or commits, all of
			// which the spin state reads, which leaves nothing to reduce.
			procs := procNames(r.spinners)
			if p := r.spinner(); p != nil {
				procs = p.name
			}
			return &violation{kind: "fatal", err: &spinOutError{procs: procs}}
		}
		if r.pending != nil {
			depEndsRun(stepEvent)
			return r.pending
		}
		if v := r.checkAlways(); v != nil {
			depEndsRun(stepEvent)
			return v
		}
		if r.cut {
			depEndsRun(stepEvent)
			return nil // only the checks at quiescence are skipped
		}
	}
	for _, p := range r.procs {
		if sp, pool := p.waitLock.(*sqlPool); pool && p.state == stateBlockedLock {
			return &violation{kind: "progress", err: fmt.Errorf("process %s blocked forever waiting for %s", p.name, sp.waitingFor())}
		}
		if p.state == stateBlockedLock {
			return &violation{kind: "progress", err: fmt.Errorf("process %s blocked forever on a lock", p.name)}
		}
		if p.state == stateBlockedOutside {
			return &violation{kind: "progress", err: fmt.Errorf("process %s is blocked on a channel or WaitGroup that nothing left running can release", p.name)}
		}
	}
	st := r.snapshot()
	for _, fn := range r.s.atQuiesce {
		if err := fn(st); err != nil {
			return &violation{kind: "quiescence invariant", err: err}
		}
	}
	return nil
}

func onlyFaults(opts []option) bool {
	for _, o := range opts {
		if !o.kind.fault() {
			return false
		}
	}
	return true
}

// countSpin counts the steps a process takes without changing committed
// state, for MaxSpins.
func (r *run) countSpin(o option, before int) {
	switch {
	case o.kind != optResume || o.p.state != stateReady:
		// A process that blocked or ended waits rather than spins, and what
		// it waited for ends the streak and the turns.
		r.endSpin()
	case r.version != before:
		// The step changed committed state, which is no spin: the count
		// starts after it. No spinner is kept at a count of zero, which
		// MaxSpins(0) would take for a spin.
		o.p.spins, o.p.spinVersion = 0, r.version
		r.spinProc = nil
	default:
		if o.p.spinVersion != r.version {
			o.p.spins, o.p.spinVersion = 0, r.version
		}
		o.p.spins++
		r.spinProc = o.p
	}
}

// handoff counts a spinning process giving way. Giving way lets another
// process take a step, which may make true what the spinner waits for
// without changing committed state, so the spinner may run again after it.
// Processes that only take turns at spinning would then go on for ever, so
// past MaxSpins handoffs with no change in between the spinners are kept out
// as well (see turnsSpent).
func (r *run) handoff(p *Proc, before int) {
	// The step it gave way to changed something, or the process it gave way
	// to blocked or ended there, which ends the turns as it ends a spin.
	if to := r.current; r.version != before || to == nil || to.state != stateReady {
		r.endSpin()
		return
	}
	if before != r.handoffVersion {
		r.handoffs, r.handoffVersion, r.spinners, r.gaveTo = 0, before, nil, nil
	}
	r.handoffs++
	if !slices.Contains(r.spinners, p) {
		r.spinners = append(r.spinners, p)
	}
	if !slices.Contains(r.gaveTo, r.current) {
		r.gaveTo = append(r.gaveTo, r.current)
	}
}

// turnsSpent reports whether the spinners gave way more than MaxSpins times
// with no change in between. They are then kept out while any other process
// can take a step, as a real scheduler would eventually run that one too,
// and a progress violation only once none can.
func (r *run) turnsSpent() bool {
	return r.handoffs > r.s.maxSpins && r.version == r.handoffVersion
}

// keptOut reports whether p is kept from taking the next step for spinning.
func (r *run) keptOut(p *Proc) bool {
	return p == r.spinner() || r.turnsSpent() && slices.Contains(r.spinners, p)
}

func procNames(ps []*Proc) string {
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = p.name
	}
	return strings.Join(names, ", ")
}

// endSpin ends the counts of every process and the turns processes take at
// spinning. Any left behind would count against a later spin that has
// nothing to do with it.
func (r *run) endSpin() {
	r.spinProc = nil
	for _, p := range r.procs {
		p.spins = 0
	}
	r.handoffs, r.spinners, r.gaveTo = 0, nil, nil
}

// spinner returns the process that took the last step and MaxSpins steps
// without changing committed state, and can still run, or nil. The version is checked
// here too, as a change made outside a step, such as the rollback of a
// transaction a process outside detest left open, is no step that countSpin
// sees.
func (r *run) spinner() *Proc {
	if p := r.spinProc; p != nil && p.spins >= r.s.maxSpins && p.state == stateReady && r.version == p.spinVersion {
		return p
	}
	return nil
}

// checkSometimes records the Sometimes conditions that hold now. A condition
// is not checked again once this worker saw it hold, so that a test with
// conditions met early pays for no snapshots after.
func (r *run) checkSometimes() {
	if r.measuring {
		return
	}
	var st *State
	for i := range r.s.sometimes {
		c := &r.s.sometimes[i]
		if c.reached {
			continue
		}
		if st == nil {
			st = r.snapshot()
		}
		if c.fn(st) {
			c.reached = true
			if r.s.frontier != nil {
				r.s.frontier.reach(c.name)
			}
		}
	}
}

func (r *run) checkAlways() *violation {
	r.checkSometimes()
	if len(r.s.always) == 0 {
		return nil
	}
	st := r.snapshot()
	st.prev = r.prev
	for _, fn := range r.s.always {
		if err := fn(st); err != nil {
			return &violation{kind: "always invariant", err: err}
		}
	}
	st.prev = nil
	r.prev = st
	return nil
}

func (r *run) active(pt *procType) int {
	n := 0
	for _, p := range r.procs {
		if p.pt == pt && p.state != stateDone {
			n++
		}
	}
	return n
}

func (r *run) enabled() []option {
	opts := r.opts[:0]
	defer func() { r.opts = opts[:0] }()
	// Resume a runnable process. Preemption bounding: once the budget is spent,
	// the current process keeps running while it is runnable.
	cur := r.current
	curRunnable := cur != nil && cur.state == stateReady && !r.switchFree
	// A spinning process gives way, spent preemption budget or not, as the
	// switch is the scheduler's fairness rather than a choice to explore.
	limit, on := r.bound()
	// The fixed schedule before ExploreAfter's state is one whatever the
	// bound, or the passes of IterativeBounding would explore from
	// different states.
	bounded := !r.lead && on && r.preempts >= limit && curRunnable && !r.keptOut(cur)
	for _, p := range r.procs {
		if p.state != stateReady || r.keptOut(p) {
			continue
		}
		if bounded && p != cur {
			r.boundCut = true
			continue
		}
		opts = append(opts, option{kind: optResume, p: p})
	}
	if r.crashes < r.s.maxCrashes {
		// A goroutine dies only with its pod, so a crash takes a family, the
		// process detest started with the goroutines adopted from it. It may
		// strike while any of them stands at a step, such as a pod waiting
		// in errgroup.Wait while its goroutines poll.
		for _, p := range r.procs {
			if p.adopted {
				continue
			}
			// A root that is done still dies with the goroutines it left
			// running, such as a worker tick that handed its job to one.
			if p.state == stateReady || p.state == stateBlockedLock || r.familyAtStep(p) {
				opts = append(opts, option{kind: optCrash, p: p})
			}
		}
	}
	if r.stalls < r.s.maxStalls {
		// A stall takes no step of the process, which sleeps instead, so it
		// is offered whether or not the preemption budget is spent.
		for _, p := range r.procs {
			if p.state == stateReady && !r.keptOut(p) {
				opts = append(opts, option{kind: optStall, p: p})
			}
		}
	}
	r.depExtra = r.depExtra[:0]
	if bounded && !r.depOn() {
		return opts
	}
	// Under PartialOrder the options the bound leaves out are listed apart:
	// the reduction's notion of enabled is the one before the bound.
	dst := &opts
	if bounded {
		dst = &r.depExtra
	}
	// Lose a message, on a lossy queue.
	for _, q := range r.s.queues {
		if q.lossBudget > 0 {
			for i := range q.msgs {
				*dst = append(*dst, option{kind: optLose, q: q, i: i})
			}
		}
	}
	// Deliver a message to a consumer.
	for _, q := range r.s.queues {
		for _, pt := range q.consumers {
			if r.active(pt) >= pt.instances {
				continue
			}
			for i := range q.msgs {
				*dst = append(*dst, option{kind: optDeliver, q: q, i: i, pt: pt})
			}
		}
	}
	// Start a loop tick or a manual action.
	for _, pt := range r.s.types {
		if pt.kind != trigLoop && pt.kind != trigManual {
			continue
		}
		if r.runs[pt] >= pt.maxRuns || r.active(pt) >= pt.instances || r.s.startsEagerly(pt) {
			continue
		}
		// A loop that went idle keeps ticking only once something changed.
		if r.idleGated(pt) {
			continue
		}
		if pt.after != nil && !pt.after(r.snapshot()) {
			continue
		}
		if pt.when != nil && !pt.when() {
			continue
		}
		*dst = append(*dst, option{kind: optStart, pt: pt})
	}
	if len(r.depExtra) > 0 {
		r.boundCut = true
	}
	return opts
}

// bound returns the preemption bound the run applies and whether it applies
// one, the pass's under IterativeBounding with PartialOrder (see
// Sim.passBound), else MaxPreemptions.
func (r *run) bound() (int, bool) {
	if r.passBounded {
		return r.passBound, true
	}
	return r.s.maxPreemptions, r.s.boundPreemptions
}

// passesByCost reports whether a pass of IterativeBounding leaves out the
// subtrees by what their prefix costs, as without PartialOrder. Under it a
// pass is a reduced exploration under its level as the bound instead, as
// the reduction's backtrack points and sleep sets are sound only for the
// bound the options were cut at.
func (s *Sim) passesByCost() bool { return s.strategy.iterative && !s.partialOrder }

// startsEagerly reports whether EagerStart starts processes of pt without a
// choice. After and When read state, so when such a process starts can
// change what it does, and a loop's ticks depend on whether the others made
// progress.
func (s *Sim) startsEagerly(pt *procType) bool {
	return s.eagerStart && pt.kind == trigManual && pt.after == nil && pt.when == nil
}

// startEager starts a process EagerStart applies to that may start now (see
// EagerStart), up to its first yield point, and reports whether it started
// one.
func (r *run) startEager() (bool, *violation) {
	var pt *procType
	for _, t := range r.s.types {
		if r.s.startsEagerly(t) && r.runs[t] < t.maxRuns && r.active(t) < t.instances {
			pt = t
			break
		}
	}
	if pt == nil {
		return false, nil
	}
	before := r.startEffects()
	calls := r.s.calls.Load()
	first := len(r.procs)
	cur := r.current
	r.depStart(option{kind: optStart, pt: pt}, nil, -1)
	if e := r.depCur(); e != nil {
		e.eager = true
	}
	r.runs[pt]++
	p := r.spawn(pt, nil)
	r.resume(p)
	// What the start set going, such as a goroutine to adopt, runs to its
	// first yield point too, as it would within the start's step, and what
	// it does counts as the start's.
	curWaits := cur != nil && cur.state != stateReady
	r.settle()
	if curWaits && cur.state == stateReady {
		r.switchFree = false // as in settleKeepingRun
	}
	eagerEvent := r.depCur()
	r.depEnd()
	r.wake(eagerEvent)
	// The schedule picks no step here, so the process that ran last stays
	// the one a switch is counted from. The start spends no preemption, and
	// a resume of the new process is counted as a switch is now.
	r.current = cur
	r.endSpin() // as a start that is picked ends a spin
	if r.pending != nil {
		r.depEagerEndsRun(eagerEvent)
		return true, r.pending
	}
	// Explore starts over without EagerStart (see there) when the start did
	// something another process could see, so that where it started
	// matters.
	if before != r.startEffects() {
		return true, &violation{kind: "fatal", err: &eagerStartError{proc: p.name, what: "moved a sequence, AUTO_INCREMENT or generated uuid counter or took a lock"}}
	}
	// A call that returned without yielding, such as DB.Peek or
	// Mutex.Unlock, read or changed a resource at the start, where another
	// process may have been at another point.
	if r.s.calls.Load() != calls {
		return true, &violation{kind: "fatal", err: &eagerStartError{proc: p.name, what: "called into detest without reaching a yield point"}}
	}
	for _, q := range r.procs[first:] {
		// Blocked before its first yield point, such as on a connection of
		// a capped pool another process holds, it goes on once that process
		// lets go, which depends on where it started.
		// WaitUntil waits for an instant of the clock, which does not move
		// while a start is left, so where the process started does not
		// change when it wakes.
		if q.state != stateReady && q.state != stateDone && q.state != stateBlockedTime {
			return true, &violation{kind: "fatal", err: &eagerStartError{proc: q.name, what: "stopped short of its first yield point"}}
		}
	}
	v := r.checkAlways()
	if v != nil {
		r.depEagerEndsRun(eagerEvent)
	}
	return true, v
}

// startEffects counts the changes the databases made to their counters of
// generated values and their locks, which an eager start must make none
// of. No statement makes one before its yield point, so the count only
// guards against a path that would.
func (r *run) startEffects() uint64 {
	var n uint64
	for _, db := range r.s.dbs {
		n += db.effects
	}
	return n
}

// breakEager records that the run did something whose outcome depends on
// where processes started beyond what startEager checks, such as setting a
// session setting on a connection the pool hands to whichever process takes
// it next. It is called under the engine mutex by the processes.
func (s *Sim) breakEager(p *Proc, what string) {
	r := s.run
	if r == nil {
		return
	}
	// The connection's state is shared with whichever process takes the
	// connection next, which no resource of the trace names.
	r.depRecord(depAll, true)
	if !s.eagerStart {
		return
	}
	name := "a seed"
	if p != nil {
		name = p.name
	}
	r.eagerBreak.CompareAndSwap(nil, &eagerStartError{proc: name, what: what, after: true})
}

// poolWaits sums the waits for a connection of the simulation's pools.
func (s *Sim) poolWaits() int64 {
	var n int64
	for _, sp := range s.sqlPools {
		sp.mu.Lock()
		n += sp.waits
		sp.mu.Unlock()
	}
	return n
}

// eagerUnsound returns the stop that makes Explore start over without
// EagerStart (see there), once the run did something that ties its outcome
// to where processes started after the starts themselves. A connection
// keeps its session settings and LAST_INSERT_ID from one process to the
// next, and the pool hands a process the connection the last one returned,
// which an eager start takes before any process ran. A process waiting for
// a connection of a capped pool waits for one an eagerly started process
// holds from its start.
func (r *run) eagerUnsound() *violation {
	if !r.s.eagerStart || !slices.ContainsFunc(r.s.types, r.s.startsEagerly) {
		return nil
	}
	if e := r.eagerBreak.Load(); e != nil {
		return &violation{kind: "fatal", err: e}
	}
	if r.s.poolWaits() != r.poolWaits {
		return &violation{kind: "fatal", err: &eagerStartError{what: "waited for a connection of a pool"}}
	}
	return nil
}

func (r *run) advanceClock() bool {
	var min int64
	found := false
	for _, p := range r.procs {
		if p.state == stateBlockedTime && (!found || p.waitAt < min) {
			min, found = p.waitAt, true
		}
	}
	if !found {
		return false
	}
	r.clock = min
	r.note(nil, "clock advances to %d", min)
	for _, p := range r.procs {
		if p.state == stateBlockedTime && p.waitAt <= r.clock {
			p.state = stateReady
		}
	}
	return true
}

func (r *run) spawn(pt *procType, msg *qmsg) *Proc {
	// Numbered among the processes of the name, so that which instance gets
	// which name does not depend on the order processes of other names
	// started in, which EagerStart fixes. By name rather than by type, as
	// Proc.Spawn makes a type for every process it spawns.
	r.ids[pt.name]++
	p := &Proc{name: pt.name + "#" + strconv.Itoa(r.ids[pt.name]), pt: pt, r: r,
		// A process sends at most one event before it parks or exits, so with
		// room for it the send never blocks, saving a goroutine wakeup per step.
		resume: make(chan struct{}), ev: make(chan procEvent, 1), exited: make(chan struct{}), msg: msg, started: r.version}
	if pt.fromLoop {
		r.idleChild()
	}
	if r.prio != nil {
		r.prio.spawned(p)
	}
	r.depCreated(p)
	r.procs = append(r.procs, p)
	go p.main()
	return p
}

// Step records a step with no effect on a simulated resource, such as a decision made
// by an external environment. It is a yield point.
//
// Its arguments print as Note's do, a number, a bool or a string as its value
// and anything else as its type or nil, without running any method of it.
// Call such a method before Step to show what it returns.
func (p *Proc) Step(format string, args ...any) {
	defer p.r.s.leave()
	defer func() { absorbAbort(recover(), p, nil) }()
	p = p.resolve(func() string { return canonical(format, args) })
	goneStale(p)
	if p.r.tracing {
		// fmt would run a method of an argument on the traced runs only, as
		// Note explains, so a String method that calls into detest would make
		// the rerun of a violation take another path than the run it reruns.
		vs := make([]any, len(args))
		for i, a := range args {
			vs[i] = noteValue(a)
		}
		args = vs
	}
	p.yieldf(format, args...)
	p.r.depRecord(depAll, true) // what a user's step touches is not known
}

// Note adds a line to the trace, such as an operation the code under test
// made on something detest does not simulate. Unlike Step it is no yield
// point, so no other process runs between it and what p does next, and an
// exploration makes the same runs, with the same schedules, with or without
// it. The line shows wherever the trace does, such as under Verbose and in
// the report of a violation. Exploring runs that keep no trace do not format
// it.
//
// An argument that is a number, a bool or a string prints as its value, and
// anything else as its type or nil, without running any method of it, such
// as String or Error. Call such a method before Note to show what it
// returns.
func (p *Proc) Note(format string, args ...any) {
	r := p.r
	if !r.tracing {
		return
	}
	// A method of an argument would run on the runs that keep a trace and
	// not on the others, so one that calls into detest, such as DB.Peek,
	// would count a call or add a yield point to a traced rerun only, and
	// make it take another path than the run it reruns.
	vs := make([]any, len(args))
	for i, a := range args {
		vs[i] = noteValue(a)
	}
	st := r.newStep(p, format, vs, callerLoc())
	// leave would count the call as one that touches a resource, which an
	// eager start must not make, so the order back to the scheduler is
	// leaveSched's, as for SequentialModel.Call.
	defer r.s.leaveSched()
	defer r.s.enterAny()()
	if r.over() {
		return
	}
	r.trace = append(r.trace, st)
}

// noteValue is v as Note and Step print it, with a basic kind given as its plain
// value, so that the verbs of the format apply but no method of a named type
// runs, and anything else as traceValue describes it.
func noteValue(v any) any {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Bool:
		return rv.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return rv.Uint()
	case reflect.Float32, reflect.Float64:
		return rv.Float()
	case reflect.String:
		return rv.String()
	}
	return traceValue(v)
}

// goroutineID returns the current goroutine's id from its stack header.
func goroutineID() string {
	buf := make([]byte, 64)
	n := runtime.Stack(buf, false)
	s := string(buf[:n])
	s = strings.TrimPrefix(s, "goroutine ")
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	return ""
}

func debugStack() string {
	buf := make([]byte, 1<<14)
	n := runtime.Stack(buf, false)
	return string(buf[:n])
}

var debugSched = os.Getenv("DETEST_DEBUG") != ""

// resume lets p run until its next yield, block or completion. A process that
// blocks on a primitive detest does not model (a channel, a timer, a
// WaitGroup) never reports back; resume detects that once the bubble is idle
// and parks it as blocked outside, so other processes can run.
func (r *run) resume(p *Proc) {
	r.stamp(p)
	r.current = p
	r.began.Store(true)
	if debugSched {
		// The process's goroutine sets its id as it starts, which the first
		// resume may come before, so the id is read under the lock it is
		// set under, empty until then.
		r.gidMu.Lock()
		gid := p.gid
		r.gidMu.Unlock()
		fmt.Fprintf(os.Stderr, "[detest] resume %s (state %d, gid %s)\n", p.name, p.state, gid)
	}
	p.resume <- struct{}{}
	ev, ok := r.awaitEvent(p)
	if debugSched {
		fmt.Fprintf(os.Stderr, "[detest] %s -> event ok=%v kind=%d\n", p.name, ok, ev.kind)
	}
	if !ok {
		r.parkOutside(p)
		return
	}
	// Only the events of the resumed process enter the fingerprint: when
	// several processes blocked outside wake together, the order their
	// events arrive in is not the code's.
	r.mixString(p.name)
	r.mixInt(int64(ev.kind))
	r.mixInt(int64(ev.op)) //nolint:gosec // a hash, reinterpreted bit for bit
	r.handleEvent(p, ev)
}

// awaitEvent waits until every other goroutine of the bubble is durably
// blocked, then takes p's event if p is blocked sending one. A p blocked
// anywhere else is blocked outside detest.
//
// synctest.Wait does not return while a goroutine is blocked on a sync.Mutex,
// which is not a durable block. Such a hang is left to the stall watchdog;
// inspecting goroutine stacks here instead stops the world on every step.
func (r *run) awaitEvent(p *Proc) (procEvent, bool) {
	for {
		r.s.settled()
		select {
		case ev := <-p.ev:
			if ev.kind == evDrain {
				p.resume <- struct{}{}
				continue
			}
			return ev, true
		default:
			return procEvent{}, false
		}
	}
}

// settleKeepingRun is settle for the top of the step loop. A process back
// from outside detest there counts as running, as one the clock or
// waitOutside wakes does: it was woken by no fault, so the reduction does not
// need the switch from it free, and making it so would change the runs of
// every model whose process waits outside detest.
func (r *run) settleKeepingRun() {
	cur := r.current
	waits := cur != nil && cur.state != stateReady
	r.settle()
	if waits && cur.state == stateReady {
		r.switchFree = false
	}
}

// settle takes in the goroutines adopted since the last step and the
// processes back from outside detest, until none is left. Each one it runs
// may start or wake another.
func (r *run) settle() {
	for {
		canceled := r.takeCancels()
		took := r.takeAdopted()
		r.settleOutside()
		r.gidMu.Lock()
		more := len(r.adopting) > 0
		r.gidMu.Unlock()
		r.cancelMu.Lock()
		more = more || len(r.cancels) > 0
		r.cancelMu.Unlock()
		if !canceled && !took && !more {
			return
		}
	}
}

// settleOutside picks up processes that were blocked outside detest and have
// since reached a yield point or finished. synctest.Wait makes the set of
// processes reporting back depend only on the schedule, so scheduling stays
// deterministic.
func (r *run) settleOutside() {
	var outside []*Proc
	for _, p := range r.procs {
		if p.state == stateBlockedOutside {
			outside = append(outside, p)
		}
	}
	if len(outside) == 0 {
		return
	}
	r.s.settled()
	for _, p := range outside {
		select {
		case ev := <-p.ev:
			r.takeOutside(p, ev)
		default:
		}
	}
}

// takeOutside handles the event of a process that was blocked outside detest.
func (r *run) takeOutside(p *Proc, ev procEvent) {
	r.leaveOutside(p)
	// A process outside detest took a step, which may have made true what a
	// spinning process waits for, so the spin and the turns end as when
	// another is resumed.
	r.endSpin()
	r.note(p, "resumes from the primitive it blocked on")
	if ev.kind != evSync {
		r.handleEvent(p, ev)
		return
	}
	r.runSync(p)
}

// runSync runs a process that asked to be run now (evSync) on to its next
// event as part of the current step, as it would have run alongside the
// process that woke or started it, but alone.
func (r *run) runSync(p *Proc) {
	// A context that ended on the clock may have woken p together with
	// database/sql's rollback of p's transaction, which p must find done.
	r.takeCancels()
	prev := r.current
	p.state = stateReady
	r.current = p
	p.syncing = true
	p.resume <- struct{}{}
	ev, ok := r.awaitEvent(p)
	p.syncing = false
	r.current = prev
	if !ok {
		r.parkOutside(p)
		return
	}
	r.handleEvent(p, ev)
}

// parkOutside records that p blocked on a primitive detest does not model.
// An adopted goroutine that returned looks the same, until reapAdopted.
func (r *run) parkOutside(p *Proc) {
	r.depBarrier("parkoutside")
	p.state = stateBlockedOutside
	p.away.Store(awayOutside)
	if !p.adopted {
		// outside counts the goroutines detest started that may run alongside
		// the resumed one. An adopted goroutine is looked up by its id anyway,
		// and one that returned would keep the count up for the rest of the run.
		r.outside.Add(1)
	}
	if !p.stalling {
		r.note(p, "blocks outside detest (channel, timer or WaitGroup); parked until it reaches a yield point")
	}
}

func (r *run) leaveOutside(p *Proc) {
	p.stalling = false
	p.away.Store(0)
	if !p.adopted {
		r.outside.Add(-1)
	}
}

// waitOutside blocks until a process parked outside detest reports back, when
// nothing else can run. Blocking here is what lets the bubble advance its fake
// clock for a process sleeping on a timer.
func (r *run) waitOutside() bool {
	var waiting []*Proc
	deadline := false
	for _, p := range r.procs {
		if p.state == stateBlockedOutside {
			waiting = append(waiting, p)
		}
		if _, pool := p.waitLock.(*sqlPool); pool && p.state == stateBlockedLock {
			// A wait for a connection may end on the clock: its context, a
			// holder's Tx or Rows that database/sql ends with theirs, or a
			// goroutine detest does not know giving a session back.
			deadline = true
		}
	}
	if len(waiting) == 0 && !deadline {
		return false
	}
	cases := make([]reflect.SelectCase, 0, len(waiting)+2)
	for _, p := range waiting {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(p.ev)})
	}
	limit := outsideWaitLimit
	if deadline {
		now, given := time.Now(), r.s.poolGiven.Load()
		if r.poolStuck.IsZero() || r.poolStuckVersion != r.version || r.poolStuckGiven != given {
			r.poolStuck, r.poolStuckVersion, r.poolStuckGiven = now, r.version, given
		}
		if limit -= now.Sub(r.poolStuck); limit <= 0 {
			r.s.settled()
			return false
		}
	} else {
		r.poolStuck = time.Time{}
	}
	r.s.publish() // goroutines woken by a timer run while the select waits
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timeout.C)})
	// A goroutine one of them started may call into detest first.
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(r.adoptCh)})
	// A statement's context may end on the clock, such as a deadline.
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(r.cancelCh)})
	chosen, v, _ := reflect.Select(cases)
	switch chosen {
	case len(waiting):
		// A goroutine woken by a timer of the same instant may still be on
		// its way, such as one running a statement on a shared transaction.
		r.s.settled()
		return false // nothing reported back in time: left to the quiescence check
	case len(waiting) + 1, len(waiting) + 2:
		r.s.settled() // the goroutines woken with it reach detest too
		// Processes woken outside detest at the same instant are taken now
		// too, after the goroutine or the context, as when one of them is
		// chosen first (see runSync), or which ran before the other would
		// be the runtime's choice.
		for _, p := range waiting {
			select {
			case e := <-p.ev:
				r.takeOutside(p, e)
			default:
			}
		}
		return true
	}
	// The process ran alongside nothing detest schedules, but goroutines it
	// started may still be on their way to detest. Taking them in only once
	// they all got there keeps which ones are taken in this step independent
	// of the runtime's timing.
	r.s.settled()
	// A process came back from outside detest.
	r.poolStuck = time.Time{}
	ev, _ := reflect.TypeAssert[procEvent](v) // p.ev carries only procEvent
	// Processes woken at one instant are taken in the order of the
	// processes, not the order their events arrived in, which the runtime
	// decides. Each runs on alone as part of this step until its next yield
	// point, and what it does before, such as a take of a pool's idle
	// session, would otherwise differ between a run and its replay.
	for i, p := range waiting {
		if i == chosen {
			r.takeOutside(p, ev)
			continue
		}
		select {
		case e := <-p.ev:
			r.takeOutside(p, e)
		default:
		}
	}
	return true
}

// fault reports whether the option is a fault the explorer injects rather
// than a step a process or the environment takes.
func (k optionKind) fault() bool {
	return k == optCrash || k == optLose || k == optStall
}

// stallProc makes p sleep for the stall duration on the bubble's clock
// before its next step, as a process does in a long GC pause or a slow call
// it makes without detest seeing it. The other processes go on meanwhile at
// the time the stall began, and the clock moves only once none of them can,
// so a lease or a TTL that runs out under the stalled process expires before
// it wakes.
func (r *run) stallProc(p *Proc) {
	r.stalls++
	r.note(p, "stalls for %s", r.s.stallFor)
	p.stall, p.stalling = r.s.stallFor, true
	// resume makes p current, and a current process that cannot run lifts
	// the preemption bound. The stall is no step of p, so the process that
	// was current stays so, or stalling another would switch away from it
	// for free.
	cur := r.current
	r.resume(p)
	r.current = cur
}

// crash kills p where it stands, at a yield point or waiting for a lock, with
// the goroutines adopted from it, as a pod dies with all its goroutines. A
// goroutine killed so is not resumed again. It stays parked until the run
// ends and then unwinds with the others, its deferred calls finding the run
// over. One blocked outside detest wakes to the same (see Current).
func (r *run) crash(p *Proc) {
	r.crashes++
	r.note(p, "crashes: its transactions roll back, the mutexes it held are freed")
	wasDone := p.state == stateDone
	p.killed = true
	freed := false
	for _, m := range r.procs {
		if m != p && (!m.adopted || m.family != p) {
			continue
		}
		if m.state == stateBlockedOutside {
			// It stays counted outside, so that Current looks its goroutine
			// up when it wakes and finds it crashed, rather than take it on
			// the fast path for the process being run.
			m.away.Store(awayCrashed)
		}
		if m.state != stateDone {
			if m.state != stateBlockedOutside {
				m.dead.Store(true)
			}
			r.finish(m)
			m.waitRow, m.waitLock = nil, nil
		}
		// The connection of a hand-written transaction it ran an operation
		// on is free again, for a process of another pod sharing it.
		for _, c := range m.conns {
			c.by, c.depth = nil, 0
			freed = true
		}
		m.conns = nil
		// A goroutine that returned may still hold a mutex, which Go lets
		// another goroutine of the pod unlock later, so it is freed too.
		for _, l := range r.s.locks {
			if l.crash(m) {
				freed = true
			}
		}
	}
	if freed {
		for _, w := range r.procs {
			if w.state == stateBlockedLock && w.waitLock != nil {
				w.state, w.waitLock = stateReady, nil // each re-checks its lock
			}
		}
	}
	if p.msg != nil && !wasDone {
		r.redeliver(p) // a root that was done had settled its message already
	}
	r.bump(nil)
}

// familyAtStep reports whether a goroutine adopted from p stands at a step,
// where a crash of its pod may strike.
func (r *run) familyAtStep(p *Proc) bool {
	for _, m := range r.procs {
		if m.adopted && m.family == p && (m.state == stateReady || m.state == stateBlockedLock) {
			return true
		}
	}
	return false
}

// bump records a change of committed state. p is the process that made it,
// or nil for a change the scheduler made.
func (r *run) bump(p *Proc) {
	r.version++
	r.recordChange(p)
	if p != nil {
		p.bumps++
	}
	// A change of a process a tick spawned counts only once the tick
	// returned having done work, as the work it carries on. Before that the
	// tick's own return counts for it, and after an idle tick it is the
	// loop's activity, which counted would let loops wake each other
	// without end.
	if p == nil || (p.pt.kind != trigLoop && !p.pt.fromLoop) || p.pt.fromLoop && p.pt.tick.worked {
		r.progress++
	}
}

// redeliver puts back the message p failed to handle, unless it was
// redelivered MaxRedeliveries times already.
func (r *run) redeliver(p *Proc) {
	p.msg.redelivered++
	if p.msg.redelivered <= r.s.maxRedeliveries {
		p.pt.queue.msgs = append(p.pt.queue.msgs, p.msg)
		r.queuesTouched = true
	} else {
		p.pt.queue.dropped = append(p.pt.queue.dropped, p.msg.msg)
		r.queuesTouched = true
		r.note(p, "drop %s after %d redeliveries", p.msg, p.msg.redelivered-1)
	}
}

// reap waits for the goroutines of the run's processes to return. A process
// asleep on a timer when a violation cut the run short would otherwise wake
// in the next run and act on its simulated resources, attributed to whichever
// process that run resumed last. Waiting on the bubble's clock lets the
// timers fire at once; the process then finds its run over and unwinds at its
// next call into detest. A process blocked on something that never comes,
// such as a channel nobody sends on, is left behind after reapLimit.
func (r *run) reap() {
	limit := time.NewTimer(reapLimit)
	defer limit.Stop()
	for _, p := range r.procs {
		if p.adopted {
			continue // detest did not start it and cannot tell when it returns
		}
		select {
		case <-p.exited:
		case <-limit.C:
			return
		}
	}
}

// reapLimit is on the bubble's clock, which advances only while every
// goroutine is blocked, so it costs no real time.
const reapLimit = time.Hour

// outsideWaitLimit bounds how long the scheduler waits for a process parked
// outside detest when nothing else can run. The bubble's clock is fake, so it
// only fires when no earlier timer exists, and costs no real time. It outlasts
// the sleeps of the code under test, such as a lease or a backoff of minutes,
// which a shorter limit would report as a process blocked for good. A sleep of
// a day or more is still reported so. Telling a timer wait from a wait nothing
// will end is not done, since a select over a context and a ticker looks the
// same as one over channels alone in a goroutine dump, and waiting without a
// limit turns a real deadlock into synctest's panic, which loses the schedule.
// The extra nanosecond keeps the limit from firing together with a sleep of
// exactly a day, which would leave the outcome to the runtime.
const outsideWaitLimit = 24*time.Hour + time.Nanosecond

func (r *run) handleEvent(p *Proc, ev procEvent) {
	switch ev.kind {
	case evYield:
		p.state = stateReady // the process records its trace line once resumed
	case evBlocked:
		// state set by the process
	case evDone:
		p.state = stateDone
		if p.msg != nil && p.pt.queue != nil {
			r.depRecord("queue:"+p.pt.queue.name, true) // the message is acked, or put back
		}
		if p.pt.kind == trigLoop || p.pt.fromLoop {
			// Whether the tick was idle reads the state, as far as the
			// reduction can tell. It is no touch of the tick's own, which
			// idleWoken reads.
			r.depRecordAs(nil, depAll, false)
		}
		if p.tx != nil && !p.tx.closed {
			p.tx.rollback()
		}
		for _, tx := range p.txs {
			if !tx.closed {
				tx.rollback()
			}
		}
		p.txs = nil
		idle := errors.Is(ev.err, ErrIdle)
		switch {
		case idle:
			r.note(p, "done (idle, budget not consumed)")
			if p.pt.kind == trigLoop {
				if seen, ok := r.idleSeen[p.pt]; !ok || seen != r.progress {
					r.idleRun[p.pt], r.idleSeen[p.pt] = 0, r.progress
				}
				r.idleRun[p.pt]++
				if r.idleRun[p.pt] > r.s.maxIdleTicks {
					r.cut = true
					break
				}
				r.runs[p.pt]--
				if r.version-p.started > p.bumps {
					r.idleAt[p.pt] = p.started
				} else {
					r.idleAt[p.pt] = r.version
				}
				r.idleRecord(p)
			}
			ev.err = nil
		case ev.err != nil && !errors.Is(ev.err, errNack):
			if pp, ok := errors.AsType[*procPanic](ev.err); ok {
				r.note(p, "panicked: %v", pp.value) // the stack is in the report, once
			} else {
				r.note(p, "done with error: %v", ev.err)
			}
		case ev.err == nil:
			r.note(p, "done")
		}
		if p.pt.kind == trigLoop && !idle {
			p.worked = true
			r.progress++ // a tick that did work, or failed at it
		}
		if p.msg != nil && ev.err != nil {
			r.note(p, "nack %s", p.msg)
			r.redeliver(p)
		}
		if pp, ok := errors.AsType[*procPanic](ev.err); ok && r.pending == nil {
			// A panic under one interleaving is what exploring them is for,
			// so it is reported as a violation, with the schedule that
			// replays it, rather than taking the test binary down.
			r.pending = &violation{kind: "panic", err: pp}
		}
	}
}

var errNack = fmt.Errorf("detest: nack")

// procPanic is a panic of a process, from the code under test or from
// detest's simulated resources, with the stack it was raised on.
type procPanic struct {
	proc  string
	value any
	stack string
}

func (e *procPanic) Error() string {
	return fmt.Sprintf("panic in %s: %v\n%s", e.proc, e.value, e.stack)
}

// same reports whether two violations break the run the same way. A panic is
// the same by its process and value, as its stack holds addresses that differ
// between runs. The value is compared by its type and text, as the report
// shows it. A value holding a channel or a func prints an address that differs
// between runs, so such a panic is not shrunk; canonicalizing values to shrink
// it is not worth the code, as the unshrunk schedule still replays it.
func (v *violation) same(o *violation) bool {
	if v.kind != o.kind {
		return false
	}
	if a, ok := errors.AsType[*procPanic](v.err); ok {
		b, ok := errors.AsType[*procPanic](o.err)
		return ok && a.proc == b.proc && fmt.Sprintf("%T %v", a.value, a.value) == fmt.Sprintf("%T %v", b.value, b.value)
	}
	return v.err.Error() == o.err.Error()
}

// ErrIdle is returned by a loop process that found nothing to do. The tick
// does not consume the loop's run budget, which encodes the fairness
// assumption that a periodic sweep keeps ticking until it has work, up to
// MaxIdleTicks idle ticks per loop and run.
var ErrIdle = errors.New("detest: idle tick")

// lose drops the i-th message of q undelivered.
func (r *run) lose(q *Queue, i int) {
	msg := q.msgs[i]
	q.msgs = append(q.msgs[:i:i], q.msgs[i+1:]...)
	q.lossBudget--
	r.queuesTouched = true
	r.bump(nil)
	r.note(nil, "%s: %s is lost", q.name, msg)
}

func (r *run) deliver(q *Queue, i int, pt *procType) {
	msg := q.msgs[i]
	q.msgs = append(q.msgs[:i:i], q.msgs[i+1:]...)
	r.queuesTouched = true
	if q.dupBudget > 0 {
		if r.choose("duplicate delivery", 2) == 1 {
			q.dupBudget--
			dup := *msg
			dup.duplicate = true
			q.copies++
			dup.copy = q.copies
			q.msgs = append(q.msgs, &dup)
			r.note(nil, "duplicate %s stays in %s", msg, q.name)
		}
	}
	p := r.spawn(pt, msg)
	r.note(p, "receives %s", msg.String())
	r.resume(p)
}

// over reports whether the run ended. Processes left parked then unwind and
// database/sql rolls back the transactions they left open, concurrently with
// each other and with nothing scheduling them.
func (r *run) over() bool {
	select {
	case <-r.abort:
		return true
	default:
		return false
	}
}

// Now returns the simulated clock.
func (p *Proc) Now() int64 { return p.r.clock }

// WaitUntil blocks until the simulated clock reaches t. The clock advances only when
// nothing else can run, as in testing/synctest.
func (p *Proc) WaitUntil(t int64) {
	defer p.r.s.leaveSched()
	defer func() { absorbAbort(recover(), p, nil) }()
	p = p.resolve(func() string { return canonical("wait until", t) })
	goneStale(p)
	if p.r.clock >= t {
		return
	}
	p.state = stateBlockedTime
	p.waitAt = t
	p.r.noteAt(p, "waits until clock %d", t)
	p.send(procEvent{kind: evBlocked})
	p.wait()
}

// Choose picks one of n alternatives; the explorer tries them all.
func (p *Proc) Choose(label string, n int) int {
	defer p.r.s.leaveSched()
	defer func() { absorbAbort(recover(), p, nil) }()
	p = p.resolve(func() string { return "choose " + label })
	goneStale(p)
	return p.r.choose(label, n)
}

// addType declares a process type. A process is told apart from the others
// by its name, in Proc.Name and in traces, and processes are numbered among
// the ones of their name, so two types of one name would share the numbers
// and which one got #1 would depend on which started first.
func (s *Sim) addType(pt *procType) {
	for _, t := range s.types {
		if t.name == pt.name {
			panic(fmt.Sprintf("detest: a process type named %q is declared twice; give each a name of its own", pt.name))
		}
	}
	s.types = append(s.types, pt)
}

// Spawn starts another process instance from this one, such as a scheduler
// starting a runner.
func (p *Proc) Spawn(name string, fn func(p *Proc) error) {
	// Counted as a call, since the spawn takes the next number of the name,
	// which a spawn of another process may take first.
	defer p.r.s.leave()
	defer func() { absorbAbort(recover(), p, nil) }()
	p = p.resolve(func() string { return "spawn " + name })
	goneStale(p) // its run is over and must not grow
	for _, t := range p.r.s.types {
		if t.name == name {
			// As for two declared types of one name (see addType).
			p.r.pending = &violation{kind: "fatal", err: fmt.Errorf("detest: Spawn(%q) takes the name of a declared process type; give the spawned process a name of its own", name)}
			return
		}
	}
	pt := &procType{name: name, kind: trigSpawn, instances: 1 << 30, loopFn: fn, fromLoop: p.pt.kind == trigLoop || p.pt.fromLoop, tick: p.loopTick()}
	np := p.r.spawn(pt, nil)
	p.r.noteAt(p, "spawns %s", np.name)
}

// Context returns a context for production code called from this process. It
// is canceled when the run ends, which lets database/sql roll back a
// transaction the process left open when the run was cut short.
func (p *Proc) Context() context.Context { return p.r.ctx }

// loopTick is the loop's tick p is or descends from, nil for a process that
// no loop started.
func (p *Proc) loopTick() *Proc {
	if p.pt.kind == trigLoop {
		return p
	}
	return p.pt.tick
}

// drain lets every goroutine running alongside p, such as one it started
// that runs a statement on a transaction it shares with p, get to where it
// blocks before p goes on into the engine. It is no yield point: the
// scheduler runs p on at once, without a choice. Without it, what p does in
// the engine before its yield point, such as the checks a statement makes
// against the schema, would race those goroutines for the engine mutex, and
// the Go runtime would decide the order.
func (p *Proc) drain() {
	if p.r.over() {
		return
	}
	p.send(procEvent{kind: evDrain})
	p.wait()
}

func (p *Proc) main() {
	defer close(p.exited)
	defer func() {
		if rec := recover(); rec != nil {
			if _, ok := rec.(abortSentinel); ok {
				return
			}
			p.send(procEvent{kind: evDone, err: &procPanic{proc: p.name, value: rec, stack: debugStack()}})
			return
		}
		p.send(procEvent{kind: evDone, err: p.err})
	}()
	gid := goroutineID()
	p.r.gidMu.Lock()
	p.gid = gid
	p.r.byGid[gid] = p
	p.r.gidMu.Unlock()
	p.wait() // a run that ends before the process first runs aborts it here
	switch p.pt.kind {
	case trigMessage:
		p.err = p.pt.msgFn(p, p.msg.msg)
	default:
		p.err = p.pt.loopFn(p)
	}
}

// yieldf hands control to the scheduler, and records the operation once the
// scheduler resumes the process to run it. Recorded when the process parks,
// the trace would list the operation before the steps of the processes that
// ran while it waited, an order it did not run in.
func (p *Proc) yieldf(format string, args ...any) {
	if p.r.over() {
		if p.adopted {
			// It may run alongside a later run, so the call stops here, and
			// the entry point that absorbs the panic returns errRunOver.
			panic(abortSentinel{})
		}
		return // cleanup after the run runs through without scheduling
	}
	var st step
	if p.r.tracing {
		// Formatted at the yield point, where the arguments are those the
		// operation was reached with.
		st = p.r.newStep(p, format, args, callerLoc())
	}
	if p.r.depOn() {
		p.depOp = opHash(format)
	}
	p.send(procEvent{kind: evYield, op: opHash(format)})
	p.wait()
	if p.r.tracing && !p.r.over() {
		p.r.trace = append(p.r.trace, st)
	}
}

// syncOutside hands a process that woke from a primitive detest does not
// model, and has not reported back since, to the scheduler before it goes on.
// Until then it runs alongside the process that woke it, so a statement that
// fails before its own yield point would release locks and wake waiters while
// the scheduler acts on the same state. It is not a yield point: the scheduler
// runs the process on at once, without a choice, so the schedules and the
// replays of a simulation stay as they were.
func (p *Proc) syncOutside() {
	if p.state == stateBlockedOutside {
		p.send(procEvent{kind: evSync})
		p.wait()
	}
}

// sleepStall sleeps through a stall and then reports a yield point again,
// at which wait parks the process, rather than running on. Processes whose stalls end at the same instant
// report back in the order the runtime wakes them, and running on there
// would order their steps by it, which a replay does not repeat.
//
// A statement whose context ended during the stall needs no check here.
// The scheduler takes the yield and then waits in synctest.Wait for the
// process to block, so no resume is sent before wait sees the closed
// stmtDone, and the statement is canceled as one standing at its yield
// point is.
func (p *Proc) sleepStall(d time.Duration) {
	t := time.NewTimer(d)
	select {
	case <-t.C:
	case <-p.r.abort:
		t.Stop()
		panic(abortSentinel{})
	}
	p.send(procEvent{kind: evYield})
}

// send reports ev to the scheduler. Once the run is over nobody reads, and a
// process unwinding then must not block on its full channel.
func (p *Proc) send(ev procEvent) {
	select {
	case p.ev <- ev:
	case <-p.r.abort:
	}
}

func (p *Proc) wait() {
	held := p.inSim
	if held {
		p.inSim = false
		p.r.s.emHolder.Store(nil)
		p.r.s.em.Unlock()
	}
wait:
	select {
	case <-p.resume:
		if d := p.stall; d > 0 {
			// Waiting again in this frame keeps held, which a statement
			// canceled after the stall needs to take the mutex back.
			p.stall = 0
			p.sleepStall(d)
			goto wait
		}
	case <-p.r.abort:
		panic(abortSentinel{})
	case <-p.stmtDone:
		select {
		case <-p.r.abort:
			// The run ended, which cancels p.Context() right after, and the
			// process unwinds as at any other park.
			panic(abortSentinel{})
		default:
		}
		if p.dead.Load() {
			// It crashed where it stood, and stays there until its run ends.
			<-p.r.abort
			panic(abortSentinel{})
		}
		// The statement's deferred calls still change the engine as it
		// unwinds, so it holds the mutex again until the driver gives it
		// back.
		if held {
			p.r.s.em.Lock()
			p.inSim = true
			p.r.s.emHolder.Store(p)
		}
		panic(stmtCanceled{p: p})
	}
	if held {
		p.r.s.em.Lock()
		p.inSim = true
		p.r.s.emHolder.Store(p)
	}
}

// stmtCanceled unwinds a statement parked in the driver whose context ended,
// to the driver's entry point (see sqlConn.exec).
type stmtCanceled struct{ p *Proc }

// txCancel is a transaction for the scheduler to roll back, with the process
// whose parked statement ended with its context, if any.
type txCancel struct {
	p  *Proc
	tx *Tx
	// wake holds the locks a statement on a shared transaction let go of,
	// and gaps the tables of the gap locks it let go of, whose waiters the
	// scheduler wakes, rather than roll tx back.
	wake map[lockKey]bool
	// writerWake holds the rows whose writes a shared transaction's
	// subtransaction undid, whose duplicate checks waiting for tx as their
	// writer the scheduler wakes (see Tx.wakeWriterWaits).
	writerWake map[lockKey]bool
	gaps       map[string]bool
	// conn is set when a goroutine gave back tx's connection outside a
	// step (see seamTx), whose waiters the scheduler wakes.
	conn bool
	// pool is set when a goroutine gave back a connection of a capped pool,
	// whose waiters the scheduler wakes, or, with p, when p's wait for one
	// ended with its context.
	pool *sqlPool
	// why says in the trace why tx rolls back, when no statement of p was
	// canceled.
	why string
}

// postCancel hands c to the scheduler. It is called by a goroutine running
// alongside the scheduler's current process, so it changes nothing else.
func (r *run) postCancel(c txCancel) {
	r.cancelMu.Lock()
	r.cancels = append(r.cancels, c)
	r.cancelMu.Unlock()
	select {
	case r.cancelCh <- struct{}{}:
	default:
	}
}

// takeCancels applies the cancellations posted since the last step. A
// process whose statement was canceled left detest with the context's error
// and runs on outside it, so it is blocked outside until it reports back. Its
// transaction rolls back, as both pgx and go-sql-driver close the connection
// of a canceled query, which ends the transaction on the server.
func (r *run) takeCancels() bool {
	r.cancelMu.Lock()
	cs := r.cancels
	r.cancels = nil
	r.cancelMu.Unlock()
	for _, c := range cs {
		if c.wake != nil {
			c.tx.wakeNow(c.wake)
			continue
		}
		if c.writerWake != nil {
			c.tx.wakeWriterWaitsNow(c.writerWake)
			continue
		}
		if c.gaps != nil {
			c.tx.wakeGaps(c.gaps)
			continue
		}
		if c.conn {
			c.tx.wakeConn()
			continue
		}
		if c.pool != nil {
			if p := c.p; p != nil {
				if p.state != stateDone {
					p.state, p.waitLock = stateBlockedOutside, nil
				}
				r.note(p, "stops waiting for a connection of %s: its context ended", c.pool.name)
			} else {
				c.pool.applyReturns(r)
			}
			// Only the waiters that may take a session look again, as one
			// that began to wait after a connection was given back, or one
			// whose wait ended left another, may not take it. Those that
			// could not were not woken for it.
			for _, w := range r.procs {
				if w.state == stateBlockedLock && w.waitLock == c.pool && c.pool.canTake(w) {
					w.state, w.waitLock = stateReady, nil
				}
			}
			continue
		}
		if p := c.p; p != nil {
			if p.state != stateDone {
				p.state = stateBlockedOutside
				p.waitRow, p.victimOf = nil, nil
			}
			r.note(p, "statement canceled by its context: the connection drops and its transaction rolls back")
		} else {
			r.note(c.tx.p, "its transaction %s", c.why)
		}
		if !c.tx.closed {
			c.tx.rollback()
		}
		if c.tx.p != nil {
			c.tx.p.forgetTx(c.tx)
		}
	}
	return len(cs) > 0
}

// note records an operation in the trace. The trace is kept only by a run that
// prints it or hands it over (a replay, Verbose, ObserveRuns, or the rerun of
// a violating schedule), so exploring runs neither format operations nor walk
// the stack for locations.
func (r *run) note(p *Proc, format string, args ...any) {
	if r.tracing {
		r.addStep(p, format, args, "")
	}
}

// noteAt is note with the location in the code under test.
func (r *run) noteAt(p *Proc, format string, args ...any) {
	if r.tracing {
		r.addStep(p, format, args, callerLoc())
	}
}

func (r *run) addStep(p *Proc, format string, args []any, loc string) {
	if r.over() {
		return // cleanup after the run, such as a deferred Unlock while unwinding
	}
	r.trace = append(r.trace, r.newStep(p, format, args, loc))
}

func (r *run) newStep(p *Proc, format string, args []any, loc string) step {
	name := "-"
	if p != nil {
		name = p.name
	}
	op := format
	if len(args) > 0 {
		op = fmt.Sprintf(format, args...)
	}
	return step{proc: name, op: op, loc: loc}
}

// lazyString defers building an argument of note until the trace is kept.
type lazyString func() string

func (f lazyString) String() string { return f() }

func (r *run) traceString() string {
	var b strings.Builder
	w := 0
	for _, s := range r.trace {
		if len(s.proc) > w {
			w = len(s.proc)
		}
	}
	for i, s := range r.trace {
		fmt.Fprintf(&b, "  %3d  %-*s  %s", i+1, w, s.proc, s.op)
		if s.loc != "" {
			fmt.Fprintf(&b, "   (%s)", s.loc)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func callerLoc() string {
	pcs := make([]uintptr, 32)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if !strings.HasPrefix(f.Function, "github.com/k1LoW/detest.") && !isLibraryFrame(f.Function) {
			short := f.File
			if i := strings.LastIndex(short, "/"); i >= 0 {
				short = short[i+1:]
			}
			return fmt.Sprintf("%s:%d", short, f.Line)
		}
		if !more {
			return ""
		}
	}
}

// isLibraryFrame reports frames of the database and ORM plumbing between a
// model and detest's driver, so trace locations point at the caller's code.
func isLibraryFrame(fn string) bool {
	for _, prefix := range []string{"database/sql", "gorm.io/", "github.com/k1LoW/detest/db/seam/gormpool.", "github.com/k1LoW/detest/db/seam/sqlcdbtx.", "github.com/k1LoW/detest/db/seam/sqlxext.", "github.com/k1LoW/detest/internal/seam.", "github.com/jmoiron/sqlx.", "github.com/pganalyze/", "github.com/wasilibs/", "reflect.", "runtime."} {
		if strings.HasPrefix(fn, prefix) {
			return true
		}
	}
	return false
}

// State is a snapshot of the committed contents of databases and queues for invariants.
type State struct {
	dbs     map[string]map[string]map[string]Row
	queues  map[string][]Msg
	dropped map[string][]Msg
	prev    *State
}

// Prev returns the snapshot taken at the previous Always check, or nil.
func (st *State) Prev() *State { return st.prev }

// Rows returns the committed rows of a table sorted by key.
func (st *State) Rows(db *DB, table string) []RowView {
	t := st.dbs[db.name][db.resolve(table)]
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]RowView, 0, len(keys))
	for _, k := range keys {
		out = append(out, RowView{t[k]})
	}
	return out
}

// Row returns one committed row by its primary key: the values of the
// declared primary key columns in order, or the id column's value.
func (st *State) Row(db *DB, table string, key ...any) (RowView, bool) {
	r, ok := st.dbs[db.name][db.resolve(table)][encodeKey(key)]
	return RowView{r}, ok
}

// RowView is a committed row as an invariant sees it. It shares the row with
// the database rather than copying it, so it offers no way to change it.
type RowView struct{ r Row }

// Get returns a column's value and whether the row has the column. A NULL
// column returns nil and true.
func (v RowView) Get(col string) (any, bool) {
	x, ok := v.r[col]
	if b, isBytes := x.([]byte); isBytes {
		x = append([]byte(nil), b...) // the database's bytes stay unchanged
	}
	if t, isInstant := x.(instant); isInstant {
		x = t.Time // a timestamptz is a time.Time to the code under test
	}
	if e, isEnum := x.(enumValue); isEnum {
		x = e.String() // and an enum is its label
	}
	return unscaled(x), ok
}

// Str returns a column formatted as a string ("" when absent or NULL).
func (v RowView) Str(col string) string { return v.r.Str(col) }

// Int returns an integer column (0 when absent, NULL or not an integer).
func (v RowView) Int(col string) int { return v.r.Int(col) }

// Int64 returns an integer column (0 when absent, NULL or not an integer).
func (v RowView) Int64(col string) int64 { return v.r.Int64(col) }

// Bool returns a boolean column (false when absent, NULL or not a boolean).
func (v RowView) Bool(col string) bool { return v.r.Bool(col) }

// Key returns the row's key, which State.Row looks the row up by.
func (v RowView) Key() string { return v.r.Key() }

func (v RowView) String() string { return v.r.String() }

// Clone returns a copy of the row to change.
func (v RowView) Clone() Row { return publicRow(v.r.clone()) }

// Queue returns the messages currently in a queue.
func (st *State) Queue(q *Queue) []Msg { return st.queues[q.name] }

// Dropped returns the messages q has dropped so far in the run, in the order
// they were dropped. A message is dropped when the delivery after
// MaxRedeliveries redeliveries fails too, its handler returning an error or
// its consumer crashing under MaxCrashes. A broker would go on
// redelivering them, so a run with a drop has not settled where production
// would, and an invariant that the work completes can skip it. Each copy of a
// duplicated message is listed when it is dropped, whatever became of the
// other. Messages lost through Losses are not listed, since the invariants
// are to hold without them.
func (st *State) Dropped(q *Queue) []Msg { return st.dropped[q.name] }

// snapshot shares the committed rows instead of copying them: a commit
// replaces a row rather than changing it, and State clones a row only when an
// invariant reads it. A table untouched since the previous snapshot of the run
// reuses that snapshot's table, so a step that commits nothing copies no rows.
func (r *run) snapshot() *State {
	if r.snap != nil && !r.queuesTouched && !r.dbsTouched() {
		return r.snap
	}
	r.queuesTouched = false
	st := &State{dbs: make(map[string]map[string]map[string]Row, len(r.s.dbs)), queues: map[string][]Msg{}, dropped: map[string][]Msg{}}
	for _, db := range r.s.dbs {
		var prev map[string]map[string]Row
		if r.snap != nil {
			prev = r.snap.dbs[db.name]
		}
		ts := make(map[string]map[string]Row, len(db.committed))
		for tn, t := range db.committed {
			if pt, ok := prev[tn]; ok && !db.touched[tn] {
				ts[tn] = pt
				continue
			}
			rows := make(map[string]Row, len(t))
			maps.Copy(rows, t)
			ts[tn] = rows
		}
		clear(db.touched)
		st.dbs[db.name] = ts
	}
	r.snap = st
	for _, q := range r.s.queues {
		for _, m := range q.msgs {
			st.queues[q.name] = append(st.queues[q.name], m.msg)
		}
		if len(q.dropped) > 0 {
			st.dropped[q.name] = slices.Clone(q.dropped)
		}
	}
	return st
}

func (r *run) dbsTouched() bool {
	for _, db := range r.s.dbs {
		if len(db.touched) > 0 {
			return true
		}
	}
	return false
}

func (s *Sim) newRun(prefix []choice) *run { return s.newRunMeasuring(prefix, false) }

// newRunMeasuring is newRun with the run marked as the one Prioritized
// measures k on, which the seeds already see.
func (s *Sim) newRunMeasuring(prefix []choice, measuring bool) *run {
	r := &run{measuring: measuring, s: s, prefix: prefix, passBound: s.passBound, passBounded: s.passBounded, abort: make(chan struct{}), runs: map[*procType]int{}, ids: map[string]int{}, idleAt: map[*procType]int{}, idleRun: map[*procType]int{}, idleSeen: map[*procType]int{}, byGid: map[string]*Proc{}, adoptCh: make(chan struct{}, 1), cancelCh: make(chan struct{}, 1), fp: fnvOffset, want: -1, lead: s.exploreAfter != nil}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	if s.schedGid == "" {
		// Every run of a Sim is scheduled on the goroutine of its bubble.
		s.schedGid = goroutineID()
		s.schedEntry, _ = bottomEntry()
	}
	s.run = r
	s.live.Store(r)
	r.poolWaits = s.poolWaits()
	for _, db := range s.dbs {
		db.reset()
	}
	for _, q := range s.queues {
		q.reset()
	}
	for _, l := range s.locks {
		l.reset()
	}
	for _, fn := range s.seeds {
		fn()
	}
	for _, sp := range s.sqlPools {
		sp.enforce()
	}
	return r
}

// blockOnRow blocks until a row lock we need may be free.
func (p *Proc) blockOnRow(w rowWait, holder *Tx) {
	// Each attempt at the lock, the retries after a wake included, is a
	// write of the row, and every wait touches "waits": the order of the
	// waits decides deadlocks and their victims.
	p.r.depRecord("waits", true)
	if w.tx != nil {
		p.r.depLock(w.tx, w.key)
	}
	p.state = stateBlockedLock
	p.waitRow = &w
	if w.writers {
		p.r.note(p, "waits for %s, which wrote %s/%s", procName(holder.p), w.key.table, w.key.key)
	} else {
		p.r.note(p, "waits for a %s lock on %s/%s held by %s", w.mode, w.key.table, w.key.key, procName(holder.p))
	}
	p.send(procEvent{kind: evBlocked})
	p.wait()
	// The step that wakes here retries the lock, and takes it when it is
	// free, so it writes the row as the attempt before the wait did. Left
	// unrecorded, it would commute with another transaction's attempt at
	// the row, though which of the two takes the lock depends on their order.
	if w.tx != nil {
		p.r.depLock(w.tx, w.key)
	}
}
