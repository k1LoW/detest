package detest

// What each step of a run reads and writes of the simulated resources, for
// PartialOrder. The explorer skips a reordering of two steps only when they
// are independent: neither writes a resource the other touches. Anything a
// step does that the trace cannot place is recorded as touching everything,
// so that an unknown access is a dependence rather than an assumption.
//
// Resources are named as strings. A table is "db:<db>:<table>" and one of its
// rows "db:<db>:<table>#<key>"; a table overlaps every one of its rows. A
// sequence is "seq:<db>:<name>", an AUTO_INCREMENT counter
// "autoinc:<db>:<table>", the uuid counter "uuid:<db>", a queue
// "queue:<name>", an External "ext:<name>", a mutex "mutex:<name>", the
// connection of a transaction goroutines share "txconn:<process>", a capped
// pool's connections "conn:<db>:<pool>", and "waits" every wait for a lock,
// whose order decides deadlocks and their victims. "*" is every resource.
//
// What is recorded where:
//   - A statement, when it starts after its yield point, records the tables
//     it names, from its parse tree: its target as a write, the others as
//     reads, and every table when a subquery, a CTE or a join leaves what it
//     reads to the evaluation. A statement whose WHERE pins every primary key
//     column to a value records the row instead of its table, and so does an
//     INSERT of given key values, unless a unique constraint makes other rows
//     matter too. The tables foreign keys lead to are recorded as well.
//   - The engine records what it then does: the rows it locks, the waits,
//     the values it draws from sequences and counters, the connection a
//     process takes, and a commit publishes the rows and tables the
//     transaction wrote or locked.
//   - Queues, Externals and mutexes record their calls; Proc.Step, a crash,
//     a stall and the clock touch everything.
//   - A call made while no step runs, such as by a goroutine the scheduler
//     waits for, is a step of its own that touches everything.

import (
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/k1LoW/detest/internal/sqlir"
)

const depAll = "*"

// depEvent is one step of a run: what it touched, the option the schedule
// took and the ones it could have taken, for the reduction.
type depEvent struct {
	proc    string
	kind    string // resume, deliver, start, crash, stall, lose, clock, waitoutside, outside
	op      uint64 // the operation a resume ran, for the trace hashing of tests
	choices []int  // the data choices made within the step
	acc     map[string]bool
	// ci is the index of the step choice in the run's choices, or -1 for a
	// forced step, an eager start or a barrier. ident is the option taken,
	// opts every option of the choice in order, ready the processes that
	// could run there and enabled every resume, deliver and start option
	// before the preemption bound, which the backtrack points respect.
	ci      int
	ident   string
	opts    []string
	ready   map[string]bool
	enabled map[string]bool
	// creator is the event the process was created in, for its first step.
	creator *depEvent
	eager   bool // an eager start, which the schedule does not pick
	// free marks a step taken where the running process could not go on,
	// so that any option there was a switch costing no preemption, and
	// preempt one taken away from a running process that could, which cost
	// one.
	free, preempt bool
	index         int
}

type depTrace struct {
	events []*depEvent
	cur    *depEvent
}

// dep returns the run's trace, under PartialOrder.
func (r *run) dep() *depTrace {
	if r.depTrace == nil {
		r.depTrace = &depTrace{}
	}
	return r.depTrace
}

// depOn reports whether the run records its trace: under PartialOrder, for
// a test that observes the runs, whose full tree is compared by the
// histories the trace gives, and under the wake rule of idle loops that
// PartialOrder applies, which a replay keeps without the option.
func (r *run) depOn() bool {
	return r != nil && (r.s.partialOrder || r.s.depObserve != nil || r.s.idleByReads) && !r.measuring
}

// depIdent names an option so that the same option can be found at the same
// state in another run: a process by its name, a message by its id in its
// queue, a start by its type. A checkpoint under PartialOrder saves these
// names (see partialCheckpointVersion).
func depIdent(o option) string {
	switch o.kind {
	case optResume:
		return "r:" + o.p.name
	case optDeliver:
		return "d:" + o.q.name + ":" + depMsgID(o.q.msgs[o.i]) + ":" + o.pt.name
	case optStart:
		return "s:" + o.pt.name
	case optCrash:
		return "c:" + o.p.name
	case optStall:
		return "t:" + o.p.name
	case optLose:
		return "l:" + o.q.name + ":" + depMsgID(o.q.msgs[o.i])
	}
	return "?"
}

// depMsgID names a message by its id and, for a duplicated copy, the
// copy's number: a copy and the original it was cloned from, or two copies,
// may be queued at once, such as when a delivered copy is put back, and
// are options of their own.
func depMsgID(m *qmsg) string {
	id := strconv.Itoa(m.id)
	if m.copy > 0 {
		id += "." + strconv.Itoa(m.copy)
	}
	return id
}

func depIsFault(ident string) bool {
	return strings.HasPrefix(ident, "c:") || strings.HasPrefix(ident, "t:") || strings.HasPrefix(ident, "l:")
}

// depStart opens the event of the step o, picked at the step choice ci
// among opts, or forced (ci < 0) when it was the only option.
func (r *run) depStart(o option, opts []option, ci int) {
	if !r.depOn() {
		return
	}
	d := r.dep()
	e := &depEvent{acc: map[string]bool{}, ci: ci, ident: depIdent(o)}
	if ci >= 0 {
		e.opts = make([]string, len(opts))
		for i, oo := range opts {
			e.opts[i] = depIdent(oo)
		}
		e.ready = map[string]bool{}
		e.enabled = map[string]bool{}
		for _, p := range r.procs {
			if p.state == stateReady && !r.keptOut(p) {
				e.ready[p.name] = true
				e.enabled["r:"+p.name] = true
			}
		}
		for _, oo := range opts {
			if oo.kind == optDeliver || oo.kind == optStart {
				e.enabled[depIdent(oo)] = true
			}
		}
		for _, oo := range r.depExtra {
			if oo.kind == optDeliver || oo.kind == optStart {
				e.enabled[depIdent(oo)] = true
			}
		}
	}
	cur := r.current
	e.free = !r.curRunning()
	e.preempt = !e.free && (o.kind != optResume || o.p != cur)
	switch o.kind {
	case optResume:
		e.proc, e.kind, e.op = o.p.name, "resume", o.p.depOp
		e.creator, o.p.depCreator = o.p.depCreator, nil
	case optStart:
		e.proc, e.kind = "start:"+o.pt.name, "start"
		e.acc["type:"+o.pt.name] = true
		if o.pt.after != nil || o.pt.when != nil || o.pt.kind == trigLoop {
			e.acc[depAll] = false // After, When and idle loops read the state
		}
	case optDeliver:
		e.proc, e.kind = "deliver:"+o.q.name, "deliver"
		e.acc["queue:"+o.q.name] = true
		e.acc["type:"+o.pt.name] = true
		e.creator = o.q.msgs[o.i].depEnq
		if o.pt.after != nil || o.pt.when != nil {
			e.acc[depAll] = false
		}
	case optLose:
		e.proc, e.kind = "lose:"+o.q.name, "lose"
		e.acc["queue:"+o.q.name] = true
	case optCrash:
		e.proc, e.kind = o.p.name, "crash"
		e.acc[depAll] = true
	case optStall:
		e.proc, e.kind = o.p.name, "stall"
		e.acc[depAll] = true
	}
	d.cur = e
	d.events = append(d.events, e)
}

// depEnd closes the step's event. A delivery or a start is the first step
// of the process it started, whose own steps follow it.
func (r *run) depEnd() {
	if !r.depOn() {
		return
	}
	d := r.dep()
	if e := d.cur; e != nil && (e.kind == "start" || e.kind == "deliver") && r.current != nil {
		e.proc = r.current.name
	}
	d.cur = nil
}

// depEndsRun records that the step of e ended the run, such as in a
// violation, a panic or a cut. Ending the run disables every other option,
// even one, such as a start stopped at its first yield, that touched nothing
// the step touched, so the step is made to depend on all of them. It is
// recorded on the event rather than through depRecord, as what ends the run
// may be found after the event is closed, such as by an Always invariant.
func depEndsRun(e *depEvent) {
	if e != nil {
		e.acc[depAll] = true
	}
}

// depEagerEndsRun is depEndsRun for an eager start. The reduction leaves
// eager starts out of the steps it races (see reduce), so the step before
// it, which let the start be taken, such as by ending the process the start
// replaces, is what the end of the run is put on as well.
func (r *run) depEagerEndsRun(e *depEvent) {
	depEndsRun(e)
	r.depLastStepEndsRun()
}

// depLastStepEndsRun is depEndsRun for an end found between steps, such as
// a panic of a process the scheduler settles before the next step: the
// step that ran last set it going.
func (r *run) depLastStepEndsRun() {
	if !r.depOn() || r.depTrace == nil {
		return
	}
	for _, x := range slices.Backward(r.depTrace.events) {
		if !x.eager && x.isStep() {
			depEndsRun(x)
			return
		}
	}
}

// depCur returns the event of the step being run, or nil between steps.
func (r *run) depCur() *depEvent {
	if !r.depOn() || r.depTrace == nil {
		return nil
	}
	return r.depTrace.cur
}

// depBarrier records something the scheduler did outside a step, such as
// advancing the clock, as a step every other depends on. Inside a step,
// such as a process parking outside detest, the step itself is what every
// other then depends on.
func (r *run) depBarrier(kind string) {
	if !r.depOn() {
		return
	}
	d := r.dep()
	if d.cur != nil {
		d.cur.acc[depAll] = true
		return
	}
	d.events = append(d.events, &depEvent{proc: "-", kind: kind, ci: -1, acc: map[string]bool{depAll: true}})
}

// depRecord records that the step being run touches res, whose name a
// checkpoint under PartialOrder saves (see partialCheckpointVersion).
// Outside any step, such as a goroutine the scheduler waits for calling in,
// the call is a step of its own that touches everything, since whose step
// it belongs to is not known and timing must not decide what is recorded.
func (r *run) depRecord(res string, write bool) { r.depRecordAs(r.current, res, write) }

// depRecordAs is depRecord for a touch of p, nil for one of no process.
func (r *run) depRecordAs(p *Proc, res string, write bool) {
	if !r.depOn() || r.over() {
		return
	}
	d := r.dep()
	if d.cur == nil {
		d.cur = &depEvent{proc: "-", kind: "outside", ci: -1, acc: map[string]bool{depAll: true}}
		d.events = append(d.events, d.cur)
		r.sleep = nil // every transition depends on it
		r.idleTouchAll()
	}
	if write {
		d.cur.acc[res] = true
	} else if _, ok := d.cur.acc[res]; !ok {
		d.cur.acc[res] = false
	}
	r.idleTouch(p, res, write)
}

// depChoice records a data choice made within the step.
func (r *run) depChoice(picked int) {
	if !r.depOn() {
		return
	}
	if e := r.dep().cur; e != nil {
		e.choices = append(e.choices, picked)
	}
}

// depCreated records the event p is created in, for the creation edge of
// its first step. Outside any step, such as a goroutine adopted when the
// scheduler settles, the step that ran last stands for it: what reached
// detest then was set going by that step or by the clock.
func (r *run) depCreated(p *Proc) {
	if !r.depOn() {
		return
	}
	d := r.dep()
	if d.cur != nil {
		p.depCreator = d.cur
	} else if n := len(d.events); n > 0 {
		p.depCreator = d.events[n-1]
	}
}

// depTable and depRow record a table or a row of db, in the transaction tx
// if any, whose end publishes what it wrote or locked.
func (r *run) depTable(tx *Tx, db *DB, table string, write bool) {
	r.depTouch(tx, "db:"+db.name+":"+table, write)
}

func (r *run) depRow(tx *Tx, db *DB, table, key string, write bool) {
	r.depTouch(tx, "db:"+db.name+":"+table+"#"+key, write)
}

func (r *run) depTouch(tx *Tx, res string, write bool) {
	if !r.depOn() {
		return
	}
	r.depRecord(res, write)
	if tx != nil {
		r.idleTouch(tx.p, res, write)
	}
	if tx == nil || tx.closed {
		return
	}
	if write {
		if tx.depTouched == nil {
			tx.depTouched = map[string]bool{}
		}
		tx.depTouched[res] = true
	}
	// A snapshot taken for the whole transaction reads every table as of
	// now.
	if tx.block && tx.iso >= RepeatableRead && !tx.depSnapped {
		tx.depSnapped = true
		// An idle tick still reads only the tables it names from the
		// snapshot, and idleWoken counts every change since the tick began.
		r.depRecordAs(nil, depAll, false)
	}
}

// depTxEnd records a commit, a rollback or a savepoint's end, which
// publishes the writes and releases the locks of what the transaction
// touched, and frees its connection for the goroutines sharing it.
func (r *run) depTxEnd(tx *Tx) {
	if !r.depOn() {
		return
	}
	for res := range tx.depTouched {
		r.depRecord(res, true)
	}
	if tx.iso >= Serializable {
		r.depRecord(depAll, true)
	}
	if tx.p != nil {
		r.depRecord("txconn:"+tx.p.name, true)
	}
	tx.depTouched, tx.depSnapped, tx.depPin = nil, false, depPin{}
}

// depSavepoint records a savepoint's rollback or release, which publishes
// or gives up what the transaction wrote and locked after it, as its end
// would, while the transaction goes on.
func (r *run) depSavepoint(tx *Tx) {
	if !r.depOn() {
		return
	}
	for res := range tx.depTouched {
		r.depRecord(res, true)
	}
}

// depRelease records a release of locks the transaction's own failure
// makes, without a savepoint: a statement that aborts a Postgres
// transaction, or fails in InnoDB, or a deadlock that ends it. What it
// locked is published as a savepoint's end publishes it, since a waiter
// the release wakes is ordered against this step by what it waits for.
func (tx *Tx) depRelease() {
	if tx.p != nil && !tx.p.r.over() {
		tx.p.r.depSavepoint(tx)
	}
}

// depConflicts reports whether two events depend on each other: the same
// process's, a step outside any process's, or two touching one resource
// with a write among them. Under Always or Sometimes, which are checked
// after every step, two steps that change the state the invariants see are
// dependent as well, since the order of the two changes is observed.
func (e *depEvent) depConflicts(f *depEvent, global bool) bool {
	if e.proc == f.proc || e.proc == "-" || f.proc == "-" {
		return true
	}
	if global && e.writesState() && f.writesState() {
		return true
	}
	// A write of everything, such as a step that ends the run, conflicts
	// with a step that touched nothing too: the loop below finds no
	// resource of such a step to overlap, yet the run ending first leaves
	// the step out.
	if e.acc[depAll] || f.acc[depAll] {
		return true
	}
	for res, w := range e.acc {
		for res2, w2 := range f.acc {
			if (w || w2) && depSameRes(res, res2) {
				return true
			}
		}
	}
	return false
}

func (e *depEvent) writesState() bool {
	for res, w := range e.acc {
		if w && (res == depAll || strings.HasPrefix(res, "db:") || strings.HasPrefix(res, "queue:")) {
			return true
		}
	}
	return false
}

// depSameRes reports whether two resources overlap: the same one, everything,
// or a table and one of its rows. A row's resource is its table's followed
// by "#" and the key, so the table is tested as a prefix rather than by
// splitting at the first "#", which a quoted table name may hold, where the
// split would make a table and its rows look distinct. Two tables where one's
// name is the other's followed by "#" count as overlapping, which only adds
// a dependence.
func depSameRes(a, b string) bool {
	if a == b || a == depAll || b == depAll {
		return true
	}
	return strings.HasPrefix(b, a+"#") || strings.HasPrefix(a, b+"#")
}

func (e *depEvent) isStep() bool {
	return e.kind == "resume" || e.kind == "deliver" || e.kind == "start"
}

// --- statements ---

// depStatement records, once a statement runs after its yield point, the
// tables it names and the row it pins, and keeps the pin for what the
// engine records of the statement's own table.
func (x *sqlExec) depStatement(stmt sqlir.Statement, write bool) {
	tx := x.tx
	if tx.p == nil || !tx.p.r.depOn() {
		return
	}
	r := tx.p.r
	db := tx.db
	all := false // the statement reads what only the evaluation decides
	refs := map[string]bool{}
	var walkSelect func(sel *sqlir.SelectStmt)
	walkRef := func(t *sqlir.TableRef) {
		switch {
		case t == nil:
		case t.Sub != nil:
			walkSelect(t.Sub)
		case t.Func != nil:
			all = true // a function may read any table
		case t.Name != "":
			name := db.resolve(t.Name)
			if v := db.views[name]; v != nil && v.View != nil {
				walkSelect(v.View) // a view reads the tables its query names
			} else {
				refs[name] = true
			}
		}
	}
	walkSelect = func(sel *sqlir.SelectStmt) {
		if sel == nil {
			return
		}
		if len(sel.With) > 0 || sel.SetOp != "" || len(sel.Values) > 0 {
			all = true
		}
		for _, c := range sel.With {
			walkSelect(c.Select)
		}
		walkSelect(sel.Larg)
		walkSelect(sel.Rarg)
		walkRef(sel.From)
		for i := range sel.Joins {
			walkRef(&sel.Joins[i].Table)
			if !depSimple(sel.Joins[i].On) {
				all = true
			}
		}
		// LIMIT and OFFSET keep some of the rows the WHERE matched, which
		// are read all the same.
		if !simpleTargets(sel.Targets) || !depSimple(sel.Where) || !depSimple(sel.Having) || !depSimple(sel.Limit) || !depSimple(sel.Offset) {
			all = true
		}
		for _, g := range sel.GroupBy {
			if !simpleExpr(g) {
				all = true
			}
		}
		for _, d := range sel.DistinctOn {
			if !simpleExpr(d) {
				all = true
			}
		}
		for _, o := range sel.OrderBy {
			if !simpleExpr(o.Expr) {
				all = true
			}
		}
	}
	target := ""
	var keys []string
	var def *tableDef
	switch s := stmt.(type) {
	case *sqlir.SelectStmt:
		walkSelect(s)
		if s.From != nil && s.From.Name != "" && len(s.Joins) == 0 && len(s.With) == 0 && s.SetOp == "" {
			target = db.resolve(s.From.Name)
			def = db.defs[target]
			if def != nil && depPinnable(def, false) {
				keys = x.depPinnedKeys(def, target, s.From.Name, s.From.Alias, s.Where)
			}
		}
	case *sqlir.InsertStmt:
		target = db.resolve(s.Table)
		def = db.defs[target]
		if s.Select != nil {
			walkSelect(s.Select) // the rows come from the tables the query names, and go to the target as a whole
		}
		if !simpleTargets(s.Returning) {
			all = true
		}
		for _, row := range s.Rows {
			if slices.ContainsFunc(row, depReads) {
				all = true // a value from a query, such as (SELECT n FROM src)
			}
		}
		if oc := s.OnConflict; oc != nil {
			if depReads(oc.InferWhere) || depReads(oc.Where) {
				all = true
			}
			for _, a := range oc.Set {
				if depReads(a.Value) {
					all = true
				}
			}
		}
		if def != nil && s.Select == nil && s.OnConflict == nil && len(s.Rows) == 1 && depPinnable(def, true) {
			keys = x.depInsertKeys(def, target, s)
		}
	case *sqlir.UpdateStmt:
		target = db.resolve(s.Table)
		def = db.defs[target]
		if len(s.With) > 0 || len(s.From) > 0 || !simpleTargets(s.Returning) || s.Limit != nil || len(s.OrderBy) > 0 || depReads(s.Where) {
			all = true
		}
		for i := range s.From {
			walkRef(&s.From[i])
		}
		for _, a := range s.Set {
			if !simpleExpr(a.Value) {
				all = true
			}
		}
		if def != nil && !all && depPinnable(def, true) {
			keys = x.depPinnedKeys(def, target, s.Table, s.Alias, s.Where)
		}
	case *sqlir.DeleteStmt:
		target = db.resolve(s.Table)
		def = db.defs[target]
		if len(s.With) > 0 || len(s.Using) > 0 || !simpleTargets(s.Returning) || s.Limit != nil || len(s.OrderBy) > 0 || s.Truncate || depReads(s.Where) {
			all = true
		}
		for i := range s.Using {
			walkRef(&s.Using[i])
		}
		if def != nil && !all && depPinnable(def, false) {
			keys = x.depPinnedKeys(def, target, s.Table, s.Alias, s.Where)
		}
	default:
		all = true
	}
	if all {
		r.depRecordAs(nil, depAll, false)
		x.idleReads(stmt)
	}
	for t := range refs {
		if t != target {
			r.depTable(tx, db, t, false)
		}
	}
	if target == "" {
		return
	}
	if len(keys) > 0 {
		for _, k := range keys {
			r.depRow(tx, db, target, k, write)
		}
	} else {
		r.depTable(tx, db, target, write)
	}
	tx.depPin = depPin{table: target}
	if len(keys) > 0 {
		tx.depPin.key = keys[0]
	}
	// The row the engine then locks and writes is recorded by its key, so
	// the pin is what the statement names, kept for the trace of tests.
	if write {
		_, insert := stmt.(*sqlir.InsertStmt)
		r.depFKs(tx, db, target, insert)
	}
}

// depFKs records the tables the foreign keys of table lead to, for a write
// of its rows: the tables it refers to, whose rows the write checks, and
// which the engine records only where it finds and locks one, not where
// the parent is absent and the write fails; and, unless the write is an
// insert, the tables referring to it, whose rows a delete or an update of
// a referenced row acts on.
func (r *run) depFKs(tx *Tx, db *DB, table string, insert bool) {
	def := db.defs[table]
	if !r.depOn() || def == nil {
		return
	}
	for _, fk := range def.fks {
		r.depTable(tx, db, db.resolve(fk.RefTable), false)
	}
	if insert {
		return
	}
	for name, other := range db.defs {
		for _, fk := range other.fks {
			if db.resolve(fk.RefTable) == table {
				r.depTable(tx, db, name, true)
			}
		}
	}
}

// depSimple reports whether an expression, absent or present, reads no
// table: simpleExpr takes an absent one for a subquery.
func depSimple(e sqlir.Expr) bool { return e == nil || simpleExpr(e) }

// depReads reports whether an expression holds a query, which reads the
// tables it names: a subquery, EXISTS or IN (SELECT ...). A kind of node
// it does not know counts as one.
func depReads(e sqlir.Expr) bool {
	switch e := e.(type) {
	case nil, *sqlir.ColumnRef, *sqlir.Param, *sqlir.Const, *sqlir.Default:
		return false
	case *sqlir.BinaryExpr:
		return depReads(e.L) || depReads(e.R)
	case *sqlir.UnaryExpr:
		return depReads(e.X)
	case *sqlir.ArrayCmp:
		return depReads(e.X) || depReads(e.Array)
	case *sqlir.InExpr:
		return e.Sub != nil || depReads(e.X) || slices.ContainsFunc(e.List, depReads)
	case *sqlir.IsNull:
		return depReads(e.X)
	case *sqlir.FuncCall:
		return slices.ContainsFunc(e.Args, depReads)
	case *sqlir.RowExpr:
		return slices.ContainsFunc(e.Items, depReads)
	case *sqlir.Cast:
		return depReads(e.X)
	case *sqlir.Collate:
		return depReads(e.X)
	case *sqlir.CaseExpr:
		return depReads(e.Arg) || depReads(e.Else) || slices.ContainsFunc(e.Whens, func(w sqlir.CaseWhen) bool { return depReads(w.When) || depReads(w.Then) })
	}
	return true
}

// depPin is the row a statement touches by its primary key, so that the
// engine's records of the statement's own table name the row instead.
type depPin struct{ table, key string }

// depPinnable reports whether a statement pinning a row of def by its
// primary key touches that row alone: no unique constraint makes another
// row's value matter, and nothing the table checks reads other rows.
func depPinnable(def *tableDef, writes bool) bool {
	if len(def.pk) == 0 {
		return false
	}
	if writes && (len(def.uniques) > 0 || len(def.autoInc) > 0) {
		return false
	}
	for _, c := range def.checks {
		if hasEffects(c.Expr) {
			return false
		}
	}
	return true
}

// depPinnedKeys returns the keys of the row the WHERE pins every primary
// key column of to a value, or nil. The row is named as the column stores
// the value, as SQL and Tx.Insert key a row through checkTypes, and as the
// value is written, as SeedRow keys a row as given.
func (x *sqlExec) depPinnedKeys(def *tableDef, table, name, alias string, where sqlir.Expr) []string {
	if where == nil {
		return nil
	}
	written, stored := map[string]any{}, map[string]any{}
	storable := !depConstrainedDomain(def)
	var walk func(e sqlir.Expr) bool
	walk = func(e sqlir.Expr) bool {
		b, ok := e.(*sqlir.BinaryExpr)
		if ok && b.Op == "AND" {
			return walk(b.L) && walk(b.R)
		}
		if !simpleExpr(e) {
			return false
		}
		if ok && b.Op == "=" {
			for _, side := range [][2]sqlir.Expr{{b.L, b.R}, {b.R, b.L}} {
				c, isCol := side[0].(*sqlir.ColumnRef)
				if !isCol || (c.Table != "" && !qualifies(c.Table, name, alias)) || !isValue(side[1]) {
					continue
				}
				v, err := x.eval(side[1], nil)
				if err == nil {
					v, err = x.columnValue(table, c.Column, v)
				}
				if err != nil {
					return false
				}
				written[c.Column] = v
				// Another column only narrows the rows the key names, so its
				// value need not be one stored value.
				if !storable || !slices.Contains(def.pk, c.Column) {
					stored[c.Column] = v
					continue
				}
				sv, ok := x.depStoredValue(def, table, c.Column, side[1])
				if !ok {
					return false
				}
				stored[c.Column] = sv
			}
		}
		return true
	}
	if !walk(where) {
		return nil
	}
	return depKeysOf(def, stored, written)
}

// depInsertKeys returns the keys of the row an INSERT of one row gives, as
// depPinnedKeys names it, or nil.
func (x *sqlExec) depInsertKeys(def *tableDef, table string, s *sqlir.InsertStmt) []string {
	written, stored := map[string]any{}, map[string]any{}
	storable := !depConstrainedDomain(def)
	cols := s.Columns
	if len(cols) == 0 {
		cols = def.columns // the row gives every column in declaration order
	}
	for i, c := range cols {
		if i < len(s.Rows[0]) && isValue(s.Rows[0][i]) {
			v, err := x.eval(s.Rows[0][i], nil)
			if err == nil {
				v, err = x.columnValue(table, c, v)
			}
			if err != nil {
				return nil
			}
			written[c], stored[c] = v, v
			if storable && slices.Contains(def.pk, c) {
				if stored[c], err = x.depStored(table, c, v); err != nil {
					return nil
				}
			}
		}
	}
	return depKeysOf(def, stored, written)
}

// depKeysOf returns the keys of the row whose primary key is stored and
// written, the stored one first, or nil when the stored one names no row.
// The written one is encoded as assignKey keys a row SeedRow wrote, bytes
// included, as that is the key the row then has.
func depKeysOf(def *tableDef, stored, written map[string]any) []string {
	s := depKeyOf(def, stored)
	if s == "" {
		return nil
	}
	key := make([]any, 0, len(def.pk))
	for _, c := range def.pk {
		v, ok := written[c]
		if !ok {
			return nil
		}
		key = append(key, derefValue(v))
	}
	if w := encodeKey(key); w != s {
		return []string{s, w}
	}
	return []string{s}
}

// depConstrainedDomain reports whether def has a column of a domain with a
// constraint, of which checkTypes refuses every write, so that the key of
// its rows, which SeedRow alone writes, is the one given.
func depConstrainedDomain(def *tableDef) bool {
	for _, t := range def.types {
		if t == constrainedDomain {
			return true
		}
	}
	return false
}

// depStored is v as checkTypes stores it in the column col of table, so that
// two spellings of one value, such as '2026-01-01 00:00:00+00' and
// '2026-01-01T00:00:00Z' for a timestamptz, give the key the engine gives
// a row SQL wrote. The key as written is recorded beside it (depKeysOf)
// rather than SeedRow storing through checkTypes, which would change the key
// a test passes to Tx.Delete or Tx.Get for a row it seeded.
func (x *sqlExec) depStored(table, col string, v any) (any, error) {
	row := Row{col: v}
	if err := x.checkTypes(table, row); err != nil {
		return nil, err
	}
	return row[col], nil
}

// depStoredValue returns the value of col that the equality of col with e
// pins, as the row holding it stores it, or false when e does not pin one
// stored value. MySQL compares a text column with anything but a string
// as the value each text converts to (mysqlOperands), so a number matches
// '1' and '01' alike, and a time '2026-01-01' and '2026-01-01 00:00:00'. A
// value that the column rounds when it stores it, such as 1.5 in an
// integer column, matches no row of the stored value, which comparing the
// stored value with e finds. A comparison that fails pins nothing, and so
// does one that converts the column's side rather than e's, as Postgres
// reads a timestamp compared with a timestamptz in the session's TimeZone,
// where 02:30 and 03:30 on the day of a gap are one instant.
func (x *sqlExec) depStoredValue(def *tableDef, table, col string, e sqlir.Expr) (any, bool) {
	v, err := x.eval(e, nil)
	if err == nil {
		v, err = x.columnValue(table, col, v)
	}
	if err != nil {
		return nil, false
	}
	if x.tx.db.kind.InnoDB() && mysqlTextType(def.types[col]) {
		switch derefValue(v).(type) {
		case string, []byte:
		default:
			return nil, false
		}
	}
	stored, err := x.depStored(table, col, v)
	if err != nil {
		return nil, false
	}
	if l, _ := x.comparable(stored, v); reflect.TypeOf(derefValue(l)) != reflect.TypeOf(derefValue(stored)) {
		return nil, false
	}
	eq, err := x.eval(&sqlir.BinaryExpr{Op: "=", L: &sqlir.ColumnRef{Column: col}, R: e}, rowEnv(table, Row{col: stored}))
	if b, ok := derefValue(eq).(bool); err != nil || !ok || !b {
		return nil, false
	}
	return stored, true
}

// depKeyOf returns the identity of the row whose primary key is vals, as
// encodeKey gives it to the row and to its locks, so that the row a
// statement pins and the row the engine locks are one resource; or "" when
// a key column is missing, or a value is bytes, which the comparisons take
// as the text they spell while encodeKey does not.
func depKeyOf(def *tableDef, vals map[string]any) string {
	key := make([]any, 0, len(def.pk))
	for _, c := range def.pk {
		v, ok := vals[c]
		if !ok {
			return ""
		}
		if _, isBytes := derefValue(v).([]byte); isBytes {
			return ""
		}
		key = append(key, v)
	}
	return encodeKey(key)
}

// depLock records a lock the transaction takes or waits for: the row for a
// row lock, the table for an entry of a unique or an index, and for the
// gap an insert waits for, which the gap's holder records as the table too
// (see depGap).
func (r *run) depLock(tx *Tx, lk lockKey) {
	if !r.depOn() {
		return
	}
	r.idleEffect(tx.p)
	table, _ := entryIndex(lk)
	if lk.table == table && lk.key != gapWaitKey {
		r.depRow(tx, tx.db, table, lk.key, true)
	} else {
		r.depTable(tx, tx.db, table, true)
	}
}

// depGap records a gap lock InnoDB takes, which keeps other transactions
// from inserting into the gap: a write of the table, as the rows it covers
// have no key to name, and the statement's own pin would name only the row
// it found or missed.
// depProbe records a probe of a lock that found it held, which reads what the
// holder's end publishes, though it takes nothing.
func (tx *Tx) depProbe(lk lockKey) {
	if tx.p == nil || !tx.p.r.depOn() {
		return
	}
	table, _ := entryIndex(lk)
	tx.p.r.depRow(tx, tx.db, table, lk.key, false)
}

func (tx *Tx) depGap(table string) {
	if tx.p != nil {
		tx.p.r.idleEffect(tx.p)
	}
	tx.depTable(table, true)
}

// depCascade records a write a foreign key action makes to another table
// than the statement's, which may reach a table the statement does not
// name through a chain of keys.
func (tx *Tx) depCascade(table string) {
	if tx.p != nil {
		tx.p.r.depTable(tx, tx.db, table, true)
	}
}

// depSorted returns the resources of an event, for tests and traces.
func (e *depEvent) depSorted() []string {
	out := make([]string, 0, len(e.acc))
	for res, w := range e.acc {
		if w {
			out = append(out, res+"=w")
		} else {
			out = append(out, res+"=r")
		}
	}
	slices.Sort(out)
	return out
}
