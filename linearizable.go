package detest

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// Op is one operation of a SequentialModel's history, as the model's step
// function is given it.
type Op struct {
	// Proc is the process that called the operation, such as "alice#1".
	Proc string
	// Name and Args are what SequentialModel.Call was given.
	Name string
	Args []any
	// Result is what Invocation.Return was given, such as the error the
	// operation returned.
	Result any
	// Pending marks an operation that never returned, because its process
	// crashed in the middle of it. It may have taken effect or not. The
	// checker tries the orders that leave it out, and the step function is
	// given it with Pending set in the others, to apply the effect it has
	// when it succeeds, or reject it when it could not have.
	Pending bool
}

func (op Op) String() string {
	s := op.Proc + " " + op.call()
	if op.Pending {
		return s + " -> (no return)"
	}
	return fmt.Sprintf("%s -> %v", s, op.Result)
}

// call formats the operation's name and arguments.
func (op Op) call() string {
	args := make([]string, len(op.Args))
	for i, a := range op.Args {
		args[i] = fmt.Sprintf("%v", a)
	}
	return fmt.Sprintf("%s(%s)", op.Name, strings.Join(args, ", "))
}

// SequentialModel is the behavior of the operations the processes call when
// they run one at a time, which Linearizable declares.
//
// A SequentialModel judges what the code under test did and never stands in
// for it, as the code that runs is still the real one, unlike the
// hand-written models of other systems built on DB.Tx. Write it from the
// specification, such as "a purchase takes one item if any is left", in a
// form much simpler than the code, with no SQL, locks or retries. A model
// that follows the code's logic accepts the code's bugs as correct, and the
// exploration passes for nothing. Reject every result the specification does
// not allow rather than accepting unknown errors as no change, which hides
// the failures the model is there to find.
//
// A model is for answers whose right value depends on what the other
// operations did, such as a sold out that is right only while nothing is
// left, once items can come back, or a read that must return the last write.
// The final state cannot tell such an answer right from wrong. A claim that
// holds in any order, such as a bound, a conserved sum, an error no caller
// should see or a job that ends done, is a predicate for Always or
// AtQuiescence, which keeps PartialOrder available.
type SequentialModel[S any] struct {
	s     *Sim
	init  func() S
	step  func(st *S, op Op) error
	final func(st *State, model S) error
}

// Linearizable declares that every run's history of operations must be
// explained by a sequential model. The processes record each operation with
// SequentialModel.Call and Invocation.Return around the call into the code
// under test. A history passes when there is an order of its operations
// that keeps every operation after the ones that returned before it was
// called, and in which step accepts every operation with the result it
// returned, as if the operations had run one at a time. This is
// linearizability (Herlihy and Wing, 1990). It is stronger than
// serializability, as a read that started after a write returned must see it.
//
// init returns the state of the model at the start of a run,
// matching what the seeds leave. step applies one operation to st and
// returns an error when the operation could not have returned op.Result from
// st, such as a purchase that succeeded with nothing left. The step judges
// the result rather than producing one, so that a model can accept an error
// contention may cause, such as a deadlock victim or a lock timeout, as an
// operation that changed nothing, and a value it cannot predict, such as a
// generated id. step must be deterministic and must not change anything but
// st, as the checker replays it many times.
//
// Recording an operation is no yield point and no choice, so a test explores
// the same runs with Linearizable as without it. The check runs at
// quiescence, among the AtQuiescence invariants in the order they were
// declared, and tries the orders depth first. Its cost grows with the
// factorial of the number of operations that overlap, which stays small for
// the two or three actors a scenario usually has.
//
// An operation starts at the first step its process, or a goroutine it
// started, takes after Call, or at the first call into detest that returns
// without a step, such as DB.Peek, SeedRowNow or Mutex.Unlock, whichever
// comes first. Code before that reaches no simulated resource.
//
// Linearizable is refused under PartialOrder. The reduction may keep only a
// run in which the last step of one operation comes after the first step of
// another, where both orders give every process the same results, and only
// the other order would show that one returned before the other was called.
func Linearizable[S any](s *Sim, init func() S, step func(st *S, op Op) error) *SequentialModel[S] {
	s.declare("Linearizable")
	if s.partialOrder {
		panic("detest: Linearizable is refused with PartialOrder, which may skip the runs whose order of a return and a call decides linearizability")
	}
	m := &SequentialModel[S]{s: s, init: init, step: step}
	s.atQuiesce = append(s.atQuiesce, m.check)
	return m
}

// Final adds a comparison of the state the run ends in with the model's
// state after an order the step function accepted. The history passes when
// some accepted order also passes fn.
func (m *SequentialModel[S]) Final(fn func(st *State, model S) error) {
	m.s.declare("SequentialModel.Final")
	m.final = fn
}

// Invocation is an operation SequentialModel.Call recorded, for its Return.
type Invocation struct {
	r   *run
	p   *Proc
	rec *opRecord
}

// Call records that p calls the operation name with args. Call it right
// before calling the code under test, from p's own goroutine, and call Return
// on what it returns with the operation's result.
//
// Record every operation that changes what the answers depend on, the work of
// a Loop or an OnMessage consumer included, from that process. A change the
// model does not see makes a correct run fail.
//
// The arguments, and the result given to Return, are kept as given and read
// by the step when the run ends. Pass values, not pointers or slices the code
// under test changes afterwards, which the step would see changed.
func (m *SequentialModel[S]) Call(p *Proc, name string, args ...any) *Invocation {
	r := p.r
	// The mutex orders the tick and the trace after what the scheduler did,
	// for a process woken outside detest, such as from a sleep. leave would
	// count the call as one that touches a resource, which an eager start
	// must not make, so the order back to the scheduler is leaveSched's.
	defer r.s.leaveSched()
	defer r.s.enterAny()()
	if r.over() || !r.hist.callable(p) {
		return &Invocation{}
	}
	h := &r.hist
	h.mu.Lock()
	rec := &opRecord{owner: m, call: h.at(r), inv: at{tick: -1}, op: Op{Proc: p.name, Name: name, Args: args}}
	h.ops = append(h.ops, rec)
	if h.awaiting == nil {
		h.awaiting = map[*Proc][]*opRecord{}
	}
	h.awaiting[p] = append(h.awaiting[p], rec)
	h.used.Store(true)
	h.mu.Unlock()
	r.noteAt(p, "calls %s(%s)", name, traceValues(args...))
	return &Invocation{r: r, p: p, rec: rec}
}

// Return records that the operation returned result, such as its error.
//
// An operation whose outcome the caller cannot know, such as a call whose
// response was lost, is left without Return. It is then tried both as taken
// effect and as not, as one whose process crashed is.
func (c *Invocation) Return(result any) {
	r := c.r
	if r == nil {
		return
	}
	defer r.s.leaveSched()
	defer r.s.enterAny()()
	if r.over() || !r.hist.callable(c.p) {
		return
	}
	h := &r.hist
	h.mu.Lock()
	if c.rec.done {
		h.mu.Unlock()
		h.misuse(fmt.Sprintf("Return called twice on %s %s", c.p.name, c.rec.op.Name))
		return
	}
	c.rec.done, c.rec.ret, c.rec.op.Result = true, h.at(r), result
	// Once returned, no later step of the process belongs to it.
	h.awaiting[c.p] = slices.DeleteFunc(h.awaiting[c.p], func(o *opRecord) bool { return o == c.rec })
	h.mu.Unlock()
	r.noteAt(c.p, "returns %s from %s", traceValues(result), c.rec.op.Name)
}

// traceValues describes values for the trace, which only a traced run
// builds. It shows a number, a bool, a string or nil, and only the type of
// anything else, so that no String or Error method of the application runs
// and no pointer is followed. A method would run on the traced replay of a
// violation and not on the run that found it, and while Call or Return holds
// the engine, which a formatter that calls into detest would wait for. A
// pointer can reach memory another process changes meanwhile. The report of
// a violation formats every value in full, at quiescence.
func traceValues(vs ...any) lazyString {
	return func() string {
		parts := make([]string, len(vs))
		for i, v := range vs {
			parts[i] = traceValue(v)
		}
		return strings.Join(parts, ", ")
	}
}

func traceValue(v any) string {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Invalid:
		return "nil"
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.String:
		return canonical(v)
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		if rv.IsNil() {
			return "nil"
		}
	}
	return rv.Type().String()
}

// history is a run's record of the operations of every SequentialModel.
type history struct {
	mu  sync.Mutex
	ops []*opRecord
	// awaiting holds, by process, the operations called since the process
	// last took a step, which its next step, or the next of a goroutine it
	// started, stamps.
	awaiting map[*Proc][]*opRecord
	misused  string
	events   int // the events recorded so far, which order those of one step
	used     atomic.Bool
}

type opRecord struct {
	owner any
	call  at
	// inv is when the process, or a goroutine it started, first took a
	// step after Call, or first made a call into detest that returned
	// without yielding, such as DB.Peek, whichever came first, with a tick
	// of -1 until then. Under EagerStart every process runs to its first
	// yield before the first step, so the time of Call would make every
	// operation overlap.
	inv  at
	ret  at
	done bool
	op   Op
}

// at is when an event of the history happened, by the step it fell in and,
// within the step, by the order it was recorded in. A process woken from a
// sleep runs before the next step, so a return and a call can fall in one
// step, and the mutex they are recorded under orders them as they happened.
type at struct{ tick, event int }

func (a at) before(b at) bool {
	return a.tick < b.tick || a.tick == b.tick && a.event < b.event
}

// at returns the time of an event recorded now, under h.mu.
func (h *history) at(r *run) at {
	h.events++
	return at{tick: int(r.tick.Load()), event: h.events}
}

// start is the earliest time the operation may have taken effect at. Code
// before it reaches no simulated resource, and nothing the processes share
// outside detest is checked.
func (o *opRecord) start() at {
	if o.inv.tick >= 0 {
		return o.inv
	}
	return o.call
}

// callable reports whether p may record an operation now. A crashed process
// may still run code while it unwinds, and a goroutine other than p's own
// would record in an order the runtime picks, which a replay does not
// repeat.
func (h *history) callable(p *Proc) bool {
	if p.dead.Load() || p.away.Load() == awayCrashed {
		return false
	}
	if goroutineID() != p.gid {
		h.misuse(fmt.Sprintf("SequentialModel.Call or Return for %s called from another goroutine; call them from the process's own", p.name))
		return false
	}
	return true
}

func (h *history) misuse(msg string) {
	h.mu.Lock()
	if h.misused == "" {
		h.misused = msg
	}
	h.mu.Unlock()
}

// stamp marks the operations p and the processes it descends from called
// since they last ran as started at the step the scheduler is about to let
// p run in, whether to run its operation, to stall before it or to wake from
// a wait.
func (r *run) stamp(p *Proc) {
	h := &r.hist
	if !h.used.Load() {
		return
	}
	h.mu.Lock()
	r.stampFrom(p)
	h.mu.Unlock()
}

// touched stamps the operations of the process running the calling
// goroutine, and of the processes it descends from, at a call into detest
// that returned without yielding, which may have read or changed a resource
// before the operation's first step. A caller that is no process stamps
// every operation waiting for one, which can only start it too early.
func (r *run) touched() {
	h := &r.hist
	if !h.used.Load() || r.over() {
		return
	}
	gid := goroutineID()
	r.gidMu.Lock()
	p := r.byGid[gid]
	r.gidMu.Unlock()
	h.mu.Lock()
	if p != nil {
		r.stampFrom(p)
	} else {
		for q := range h.awaiting {
			r.stampFrom(q)
		}
	}
	h.mu.Unlock()
}

// stampFrom stamps at the current tick, under h.mu.
func (r *run) stampFrom(p *Proc) {
	h := &r.hist
	var now at
	for q := p; q != nil; q = q.parent {
		for _, rec := range h.awaiting[q] {
			if rec.inv.tick < 0 {
				if now.event == 0 {
					now = h.at(r)
				}
				rec.inv = now
			}
		}
		delete(h.awaiting, q)
	}
}

func (m *SequentialModel[S]) check(st *State) error {
	r := m.s.run
	h := &r.hist
	h.mu.Lock()
	misused := h.misused
	var ops []*opRecord
	for _, rec := range h.ops {
		if rec.owner != any(m) {
			continue
		}
		ops = append(ops, rec)
	}
	h.mu.Unlock()
	if misused != "" {
		return fmt.Errorf("detest: %s", misused)
	}
	c := checker[S]{m: m, st: st, ops: ops, placed: make([]bool, len(ops))}
	if c.search() {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "history of %d operations is not linearizable", len(ops))
	for _, rec := range ops {
		rec.op.Pending = !rec.done
		fmt.Fprintf(&b, "\n  %s", rec.op)
	}
	switch {
	case c.finalErr != nil:
		fmt.Fprintf(&b, "\n  every order the model accepts fails Final, the first with: %v", c.finalErr)
	case c.rejected != nil:
		names := make([]string, len(c.rejectedAfter))
		for i, k := range c.rejectedAfter {
			names[i] = fmt.Sprintf("%s %s", ops[k].op.Proc, ops[k].op.Name)
		}
		after := "first"
		if len(names) > 0 {
			after = "after " + strings.Join(names, ", ")
		}
		fmt.Fprintf(&b, "\n  the longest accepted order is rejected at %s %s, %s: %v", ops[c.rejectedAt].op.Proc, ops[c.rejectedAt].op.Name, after, c.rejected)
	}
	return fmt.Errorf("%s", b.String())
}

type checker[S any] struct {
	m      *SequentialModel[S]
	st     *State
	ops    []*opRecord
	placed []bool
	order  []int

	// The deepest rejection, which the report names.
	rejected      error
	rejectedAt    int
	rejectedAfter []int
	finalErr      error
}

// before reports whether a must come before b in any order. Operations of
// one process are ordered by time like any others, since one called before
// another returned overlaps it, as an outer call wrapping an inner one does.
func (c *checker[S]) before(a, b *opRecord) bool {
	return a.done && a.ret.before(b.start())
}

func (c *checker[S]) search() bool {
	complete := true
	for i, rec := range c.ops {
		if !c.placed[i] && rec.done {
			complete = false
			break
		}
	}
	if complete {
		if c.m.final == nil {
			return true
		}
		st, _ := c.replay(-1)
		if err := c.m.final(c.st, st); err != nil {
			if c.finalErr == nil {
				c.finalErr = err
			}
		} else {
			return true
		}
	}
	for i := range c.ops {
		if c.placed[i] || !c.ready(i) {
			continue
		}
		if _, err := c.replay(i); err != nil {
			if c.rejected == nil || len(c.order) > len(c.rejectedAfter) {
				c.rejected, c.rejectedAt, c.rejectedAfter = err, i, append([]int(nil), c.order...)
			}
			continue
		}
		c.placed[i] = true
		c.order = append(c.order, i)
		if c.search() {
			return true
		}
		c.order = c.order[:len(c.order)-1]
		c.placed[i] = false
	}
	return false
}

// ready reports whether every operation that must come before i is placed.
func (c *checker[S]) ready(i int) bool {
	for j, rec := range c.ops {
		if j != i && !c.placed[j] && c.before(rec, c.ops[i]) {
			return false
		}
	}
	return true
}

// replay runs the model from init over the order so far, and then over next
// when it is not -1. It starts over each time, since copying the state could
// share a map between the branches.
func (c *checker[S]) replay(next int) (S, error) {
	st := c.m.init()
	ks := c.order
	if next >= 0 {
		ks = append(slices.Clip(ks), next)
	}
	for _, k := range ks {
		op := c.ops[k].op
		op.Pending = !c.ops[k].done
		if op.Pending {
			op.Result = nil
		}
		if err := c.m.step(&st, op); err != nil {
			return st, err
		}
	}
	return st, nil
}
