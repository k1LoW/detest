package detest

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// poolUncapped is the cap database/sql is left with while detest enforces
// the one SetMaxOpenConns set. database/sql hands a connection given back
// to a random one of its waiters, and the Go runtime decides which of the
// goroutines asking at once waits, both before any call reaches the
// driver, so detest keeps database/sql from ever waiting and makes the
// waits itself. It is a value no test sets, so that a SetMaxOpenConns
// while the processes run shows.
const poolUncapped = 1 << 30

// sqlPool is detest's model of a pool capped with SetMaxOpenConns. While
// it enforces the cap, database/sql keeps no connection idle, so that every
// take of a connection reaches the driver as a Connect, and detest keeps
// the idle sessions itself and hands one out again from Connect. A take is
// then a yield point of the process, so that the scheduler rather than the
// runtime orders the processes asking for a connection, and a process that
// finds all of them in use waits inside detest, where the scheduler chooses
// which waiter gets the one given back next and sees the pool's deadlocks.
//
// db.Stats() tells this apart, since database/sql opens and closes a
// connection for each take and reports poolUncapped as the cap. An
// application reads its pool's statistics for its metrics rather than to
// decide what it does, so they are left as they come.
type sqlPool struct {
	s    *Sim
	sdb  *DB
	db   *sql.DB
	id   int
	name string

	mu sync.Mutex
	// max is the cap detest enforces, 0 while the pool is uncapped, and
	// maxIdle, lifetime and idleTime the limits database/sql applied to
	// its idle connections, which detest applies to its idle sessions.
	max                int
	maxIdle            int
	lifetime, idleTime time.Duration
	// open holds the sessions alive, held those taken, by the process
	// holding each, nil for one held outside any process, such as a
	// *sql.Conn the declaration took. idle are the sessions to hand out
	// again, the one given back last at the end, as database/sql reuses
	// it first. handed are sessions given back while processes waited,
	// the oldest first, which go to those waiting then alone, as
	// database/sql hands one over directly to a waiter it has, and reserved
	// counts the sessions closed while processes waited, which
	// database/sql would have opened again for them.
	open     map[*sqlConn]bool
	held     map[*sqlConn]*Proc
	idle     []*sqlConn
	handed   []handoff
	reserved int
	// waiters are the processes waiting for a session, each with the count
	// of waits when it began, and waits counts every wait, for EagerStart
	// too.
	waiters map[*Proc]int64
	waits   int64
	// back holds the sessions given back by goroutines running alongside
	// the scheduler, which applies them (see applyReturns), and takes counts
	// the takes of the run, which number the sessions it applies them by.
	back  []*sqlConn
	takes int64
	// cleaning and cleanAt are database/sql's connectionCleaner, which closes
	// the idle connections past their idle time or lifetime on a timer of
	// its own, and when it next runs (see cleanLocked).
	cleaning bool
	cleanAt  time.Time
}

// handoff is a session given back while processes waited. It goes to one
// of those that began to wait by the upTo'th wait, which were the waiters
// when it was given back, as those waiting since are not.
type handoff struct {
	c    *sqlConn
	upTo int64
}

func newSQLPool(db *DB, sqlDB *sql.DB, id int) *sqlPool {
	return &sqlPool{s: db.s, sdb: db, db: sqlDB, id: id, name: db.name, open: map[*sqlConn]bool{}, held: map[*sqlConn]*Proc{}, waiters: map[*Proc]int64{}}
}

// poolNoIdle is the idle limit detest leaves database/sql with. Any value
// below zero keeps no connection idle, and SetMaxIdleConns stores -1 for
// every limit of zero or less, so a process setting one is told apart.
const poolNoIdle = -2

// keepNoIdle makes database/sql close every connection given back, so that
// each take reaches the driver.
func keepNoIdle(db *sql.DB) {
	db.SetMaxIdleConns(0) // closes the connections idle now
	v := reflect.ValueOf(db).Elem()
	mu, idle := v.FieldByName("mu"), v.FieldByName("maxIdleCount")
	lock := (*sync.Mutex)(unsafe.Pointer(mu.UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	*(*int)(unsafe.Pointer(idle.UnsafeAddr())) = poolNoIdle
}

// poolSettings reads what database/sql keeps of the pool's limits, under
// its lock, as no method returns the idle limits.
func poolSettings(db *sql.DB) (maxOpen int, maxIdleCount int, lifetime, idleTime time.Duration) {
	v := reflect.ValueOf(db).Elem()
	mu, open, idle, life, idleT := v.FieldByName("mu"), v.FieldByName("maxOpen"), v.FieldByName("maxIdleCount"), v.FieldByName("maxLifetime"), v.FieldByName("maxIdleTime")
	if !mu.IsValid() || mu.Type() != reflect.TypeFor[sync.Mutex]() || open.Kind() != reflect.Int || idle.Kind() != reflect.Int || life.Kind() != reflect.Int64 || idleT.Kind() != reflect.Int64 {
		panic("detest: database/sql no longer keeps its pool's limits in DB.maxOpen, maxIdleCount, maxLifetime and maxIdleTime under DB.mu")
	}
	lock := (*sync.Mutex)(unsafe.Pointer(mu.UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	return int(open.Int()), int(idle.Int()), time.Duration(life.Int()), time.Duration(idleT.Int())
}

// idleLimit is the number of idle connections database/sql keeps for its
// maxIdleCount (see DB.maxIdleConnsLocked).
func idleLimit(maxIdleCount int) int {
	switch {
	case maxIdleCount == 0:
		return 2 // database/sql's defaultMaxIdleConns
	case maxIdleCount < 0:
		return 0
	}
	return maxIdleCount
}

// enforce takes the cap over from database/sql, or gives the idle limit
// back once a seed lifted the cap. It runs while no process does, at the
// start of a run after the seeds, so that what the declaration and the
// seeds set holds for the run.
func (sp *sqlPool) enforce() {
	maxOpen, maxIdleCount, lifetime, idleTime := poolSettings(sp.db)
	sp.mu.Lock()
	enforced := sp.max > 0
	// The sessions kept from earlier runs start this one as new, as the
	// first run's do, or the time those runs took on the bubble's clock
	// would decide which of them expire.
	now := time.Now()
	for c := range sp.open {
		c.born, c.returned, c.seq = now, now, 0
	}
	sp.takes = 0
	sp.mu.Unlock()
	switch maxOpen {
	case poolUncapped:
		if maxIdleCount != poolNoIdle {
			// A seed set the idle limit again.
			sp.mu.Lock()
			sp.maxIdle = min(idleLimit(maxIdleCount), sp.max)
			sp.mu.Unlock()
			keepNoIdle(sp.db)
		}
		sp.mu.Lock()
		sp.lifetime, sp.idleTime = lifetime, idleTime
		sp.restartCleanerLocked(now)
		sp.mu.Unlock()
		return
	case 0:
		if enforced {
			sp.mu.Lock()
			idle := sp.maxIdle
			sp.max = 0
			clear(sp.held)
			sp.mu.Unlock()
			sp.db.SetMaxIdleConns(idle)
		}
		return
	}
	sp.mu.Lock()
	if !enforced {
		// The connections open now are in use, or idle in database/sql,
		// which closes those as it keeps none idle below, and they come
		// back to detest as idle sessions then.
		for c := range sp.open {
			if !slices.Contains(sp.idle, c) {
				sp.held[c] = nil
			}
		}
		sp.maxIdle = idleLimit(maxIdleCount)
	}
	// SetMaxOpenConns lowers the idle limit to the cap, as database/sql
	// does.
	sp.max, sp.maxIdle, sp.lifetime, sp.idleTime = maxOpen, min(sp.maxIdle, maxOpen), lifetime, idleTime
	sp.restartCleanerLocked(now)
	sp.mu.Unlock()
	sp.db.SetMaxOpenConns(poolUncapped)
	keepNoIdle(sp.db)
}

// changed reports a limit of the pool set while the processes run, which
// database/sql then applies itself, deciding at random again.
func (sp *sqlPool) changed() string {
	maxOpen, maxIdleCount, lifetime, idleTime := poolSettings(sp.db)
	sp.mu.Lock()
	enforced := sp.max > 0
	lifetimeChanged, idleTimeChanged := lifetime != sp.lifetime, idleTime != sp.idleTime
	sp.mu.Unlock()
	switch {
	case enforced && maxOpen != poolUncapped:
		return "SetMaxOpenConns"
	case enforced && maxIdleCount != poolNoIdle:
		return "SetMaxIdleConns"
	case enforced && lifetimeChanged:
		// detest applies the limits it read at the start of the run to the
		// sessions it keeps, which database/sql would apply at once.
		return "SetConnMaxLifetime"
	case enforced && idleTimeChanged:
		return "SetConnMaxIdleTime"
	case !enforced && maxOpen > 0:
		return "SetMaxOpenConns"
	}
	return ""
}

// poolChanged refuses a run in which a process set the limits of a pool,
// as database/sql would then make the waits detest makes, at random.
func (r *run) poolChanged() *violation {
	for _, sp := range r.s.sqlPools {
		if what := sp.changed(); what != "" {
			return &violation{kind: "fatal", err: fmt.Errorf("detest: %s was called on a pool of %s while the processes ran, which detest does not model: set the pool's limits in the declaration or a seed", what, sp.name)}
		}
	}
	return nil
}

func (sp *sqlPool) dep() string { return fmt.Sprintf("pool:%d", sp.id) }

// expired reports whether the session is past the pool's lifetime, which
// database/sql checks as it reuses a connection or takes one back
// (driverConn.expired). The idle time it leaves to its cleaner.
func (sp *sqlPool) expired(c *sqlConn, now time.Time) bool {
	return sp.lifetime > 0 && c.born.Add(sp.lifetime).Before(now)
}

// shortestLocked is database/sql's shortestIdleTimeLocked.
func (sp *sqlPool) shortestLocked() time.Duration {
	switch {
	case sp.idleTime <= 0:
		return sp.lifetime
	case sp.lifetime <= 0:
		return sp.idleTime
	}
	return min(sp.idleTime, sp.lifetime)
}

// restartCleanerLocked starts the cleaner of a run with its sessions, which
// start the run as new.
func (sp *sqlPool) restartCleanerLocked(now time.Time) {
	sp.cleaning = false
	if len(sp.idle) > 0 {
		sp.startCleanerLocked(now)
	}
}

// poolCleanInterval is the connectionCleaner's minInterval.
const poolCleanInterval = time.Second

// startCleanerLocked starts the cleaner, as database/sql does once it keeps
// a connection idle (startCleanerLocked).
func (sp *sqlPool) startCleanerLocked(now time.Time) {
	if (sp.lifetime > 0 || sp.idleTime > 0) && len(sp.open) > 0 && !sp.cleaning {
		sp.cleaning, sp.cleanAt = true, now.Add(max(sp.shortestLocked(), poolCleanInterval))
	}
}

// cleanLocked runs the cleaner's passes due by now, as connectionCleaner
// and connectionCleanerRunLocked would have run them at their own times.
// The cleaner only changes the idle sessions, which no one sees until a
// take or a give-back, so its passes are run then, before what they see.
// A pass due at the instant of a take runs first, where database/sql leaves
// the order of its timer and the take to the runtime.
func (sp *sqlPool) cleanLocked(now time.Time) {
	for sp.cleaning && !sp.cleanAt.After(now) {
		t := sp.cleanAt
		d := sp.shortestLocked()
		if len(sp.open) == 0 || d <= 0 {
			sp.cleaning = false
			return
		}
		if sp.idleTime > 0 {
			// The idle sessions are in the order they were given back.
			since := t.Add(-sp.idleTime)
			n := 0
			for n < len(sp.idle) && sp.idle[n].returned.Before(since) {
				n++
			}
			for _, c := range sp.idle[:n] {
				delete(sp.open, c)
			}
			sp.idle = slices.Delete(sp.idle, 0, n)
			if len(sp.idle) > 0 {
				d = min(d, sp.idle[0].returned.Sub(since))
			}
		}
		if sp.lifetime > 0 {
			since := t.Add(-sp.lifetime)
			sp.idle = slices.DeleteFunc(sp.idle, func(c *sqlConn) bool {
				if c.born.Before(since) {
					delete(sp.open, c)
					return true
				}
				d = min(d, c.born.Sub(since))
				return false
			})
		}
		sp.cleanAt = t.Add(max(d, poolCleanInterval))
	}
}

// takeLocked returns a session for p's take: one handed over to the
// waiters p was one of, the oldest, which leaves the newer ones to the
// more waiters they have, one opened again for the waiters, one idle, or a
// new one while the cap allows. A taker that did not wait takes none handed
// over or reserved, as database/sql gives those to the waiters it had.
// One that began to wait after a session was opened again may take it, as
// database/sql opens it from its own goroutine, which a waiter may beat.
func (sp *sqlPool) takeLocked(p *Proc) (*sqlConn, bool) {
	now := time.Now()
	sp.cleanLocked(now)
	at, waited := sp.waiters[p]
	for i, h := range sp.handed {
		if waited && at <= h.upTo {
			sp.handed = slices.Delete(sp.handed, i, i+1)
			return h.c, true
		}
	}
	if waited && sp.reserved > 0 {
		sp.reserved--
		return sp.newSessionLocked(), true
	}
	// database/sql retries a take that found its idle connection expired
	// twice (maxBadConnRetries) and then opens a new one.
	for tries := 0; tries < 2 && len(sp.idle) > 0; tries++ {
		c := sp.idle[len(sp.idle)-1]
		sp.idle = sp.idle[:len(sp.idle)-1]
		if sp.expired(c, now) {
			delete(sp.open, c)
			continue
		}
		return c, true
	}
	if len(sp.open)+sp.reserved < sp.max {
		return sp.newSessionLocked(), true
	}
	return nil, false
}

// stampLocked numbers a session taken by the order of the takes in the
// run, which the scheduler orders. The sessions themselves would not do: which
// one a take gets depends on what the earlier runs left idle.
func (sp *sqlPool) stampLocked(c *sqlConn) {
	sp.takes++
	c.seq = sp.takes
}

func (sp *sqlPool) newSessionLocked() *sqlConn {
	c := &sqlConn{db: sp.sdb, pool: sp.db, poolID: sp.id, cp: sp, born: time.Now()}
	sp.open[c] = true
	return c
}

// handOut prepares a session taken again, as database/sql's ResetSession
// would before it hands out a connection it reuses.
func handOut(c *sqlConn) *sqlConn {
	if c.lostNow() {
		c.resetSession()
	}
	c.lost = nil
	return c
}

// connect is the driver's Connect: a take of a connection.
func (sp *sqlPool) connect(ctx context.Context) (_ driver.Conn, err error) {
	sp.mu.Lock()
	enforced := sp.max > 0
	if !enforced {
		var c *sqlConn
		if n := len(sp.idle); n > 0 {
			// Sessions kept while the cap held, which database/sql would
			// still have idle.
			c = sp.idle[n-1]
			sp.idle = sp.idle[:n-1]
		} else {
			c = sp.newSessionLocked()
		}
		sp.mu.Unlock()
		return handOut(c), nil
	}
	sp.mu.Unlock()
	if sp.deferTake() {
		return &sqlConn{db: sp.sdb, pool: sp.db, poolID: sp.id, cp: sp, lazy: true}, nil
	}
	return sp.take(ctx, sp.s.currentAs(func() string { return "connect to " + sp.name }), nil)
}

// deferTake reports whether a take is left to the statement database/sql
// runs right after it: one by a goroutine detest does not know yet, inside
// database/sql's ExecContext, QueryContext or BeginTx. Such a goroutine is
// taken in as a process at its first call into detest, and goroutines
// taken in together are ordered by what that call does. The take says
// only which pool it is of, while the statement says which statement with
// which arguments, as it did before detest enforced the cap and an idle
// connection was reused without a Connect. Any other take, such as
// db.Conn's, whose goroutine may hand the connection away without a
// statement, is made at once.
func (sp *sqlPool) deferTake() bool {
	r := sp.s.live.Load()
	if r == nil || !r.began.Load() || r.over() {
		return false
	}
	if onProc, sure := onProcGoroutine(); onProc || !sure {
		return false
	}
	gid := goroutineID()
	r.gidMu.Lock()
	_, known := r.byGid[gid]
	r.gidMu.Unlock()
	if known || gid == sp.s.schedGid || sp.s.retired(gid) != nil {
		return false
	}
	var pcs [64]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		switch f.Function {
		case "database/sql.(*DB).ExecContext", "database/sql.(*DB).QueryContext", "database/sql.(*DB).BeginTx":
			return true
		}
		if !more {
			return false
		}
	}
}

// bind makes the take deferTake left to the statement, as p.
func (sp *sqlPool) bind(ctx context.Context, p *Proc, c *sqlConn) error {
	c.lazy = false
	_, err := sp.take(ctx, p, c)
	return err
}

// intoLocked moves the session taken into the connection database/sql
// already holds for a take bind made, which stands for it from then on.
func (sp *sqlPool) intoLocked(c, into *sqlConn) *sqlConn {
	if into == nil {
		return c
	}
	*into = *c
	delete(sp.open, c)
	sp.open[into] = true
	return into
}

// take takes a session for p, into the connection given for a take bind
// makes.
func (sp *sqlPool) take(ctx context.Context, p *Proc, into *sqlConn) (_ driver.Conn, err error) {
	if p == nil {
		// A seed, or the declaration, runs alone, so a take finding every
		// session in use would wait forever.
		sp.mu.Lock()
		defer sp.mu.Unlock()
		c, ok := sp.takeLocked(nil)
		if !ok {
			return nil, fmt.Errorf("detest: a connection of a pool of %s capped at %d (SetMaxOpenConns) was asked for outside any process while all of them were in use, which waits forever", sp.name, sp.max)
		}
		c = sp.intoLocked(c, into)
		sp.held[c] = nil
		c.ends = ctx.Done() != nil
		sp.stampLocked(c)
		return handOut(c), nil
	}
	if p.stale() {
		return nil, errRunOver
	}
	waited := false
	defer func() {
		if rec := recover(); rec != nil {
			if _, ok := rec.(abortSentinel); !ok {
				panic(rec)
			}
			// database/sql counted the connection as open before it asked
			// the driver, and takes it back only from an error.
			err = errRunOver
		}
		if waited {
			sp.mu.Lock()
			wake := sp.leaveLocked(p)
			sp.mu.Unlock()
			if wake && !p.r.over() {
				p.r.postCancel(txCancel{pool: sp})
			}
		}
	}()
	// A take is part of the step the process is in, which runs alone, so
	// the order of the takes is the order the scheduler runs the steps in.
	// A process woken outside detest runs on in the order the runtime woke
	// it, so its take waits for the scheduler. A take of every step would
	// do as well, but it multiplies the schedules of every test on a capped
	// pool.
	if p.syncing {
		defer sp.s.leave()
		p.yieldf("connect to %s", sp.name)
	}
	r := p.r
	if r.over() {
		return nil, errRunOver
	}
	r.depRecord(sp.dep(), true)
	for {
		sp.mu.Lock()
		if c, ok := sp.takeLocked(p); ok {
			c = sp.intoLocked(c, into)
			sp.held[c] = p
			c.ends = ctx.Done() != nil
			sp.stampLocked(c)
			sp.mu.Unlock()
			if waited {
				r.note(p, "takes a connection of %s", sp.name)
			}
			return handOut(c), nil
		}
		if !waited {
			waited = true
			sp.waits++
			sp.waiters[p] = sp.waits
		}
		holders := sp.holderNames()
		sp.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sp.block(p, ctx, holders) {
			return nil, ctx.Err()
		}
		if r.over() {
			return nil, errRunOver
		}
	}
}

// leaveLocked ends p's wait. A session handed over that its waiters left
// can no longer all have is given back again, as database/sql puts back
// one handed to a request that went away: to the waiters there are now, or
// idle. It reports whether it gave one back, which waiters not woken for it
// may take.
func (sp *sqlPool) leaveLocked(p *Proc) bool {
	if _, ok := sp.waiters[p]; !ok {
		return false
	}
	delete(sp.waiters, p)
	// The waiters of an older handoff are among those of a newer one, so
	// the waiters can all have one exactly when the k'th oldest has k.
	var kept []handoff
	var left []*sqlConn
	for _, h := range sp.handed {
		n := 0
		for _, at := range sp.waiters {
			if at <= h.upTo {
				n++
			}
		}
		if n > len(kept) {
			kept = append(kept, h)
		} else {
			left = append(left, h.c)
		}
	}
	sp.handed = kept
	for _, c := range left {
		if len(sp.waiters) > len(sp.handed)+sp.reserved {
			sp.handed = append(sp.handed, handoff{c: c, upTo: sp.waits})
		} else {
			sp.idleLocked(c, time.Now())
		}
	}
	sp.reserved = min(sp.reserved, len(sp.waiters)-len(sp.handed))
	return len(left) > 0
}

// canTake reports whether p's take, were it to look now, may find a
// session, as takeLocked would give it.
func (sp *sqlPool) canTake(p *Proc) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if at, waited := sp.waiters[p]; waited {
		for _, h := range sp.handed {
			if at <= h.upTo {
				return true
			}
		}
		if sp.reserved > 0 {
			return true
		}
	}
	return len(sp.idle) > 0 || len(sp.open)+sp.reserved < sp.max
}

// idleLocked keeps a session given back as idle, or closes it as
// database/sql would with its idle connections full.
func (sp *sqlPool) idleLocked(c *sqlConn, now time.Time) {
	sp.cleanLocked(now)
	if len(sp.idle) < sp.maxIdle {
		c.returned = now
		sp.idle = append(sp.idle, c)
		sp.startCleanerLocked(now)
		return
	}
	delete(sp.open, c)
}

func (sp *sqlPool) holderNames() string {
	var names []string
	for _, h := range sp.held {
		names = append(names, procName(h))
	}
	slices.Sort(names) // the map's order would change the trace from run to run
	return strings.Join(names, ", ")
}

// block waits for a session given back or closed, or for the context of
// the take to end, which it reports. A context ending leaves the process
// outside detest, as a canceled statement does, until it reports back.
func (sp *sqlPool) block(p *Proc, ctx context.Context, holders string) (canceled bool) {
	prev := p.stmtDone
	p.stmtDone = ctx.Done()
	defer func() {
		p.stmtDone = prev
		rec := recover()
		if rec == nil {
			return
		}
		if _, ok := rec.(stmtCanceled); !ok {
			panic(rec)
		}
		canceled = true
		p.away.Store(awayOutside)
		if !p.adopted {
			p.r.outside.Add(1) // as parkOutside
		}
		p.r.postCancel(txCancel{p: p, pool: sp})
	}()
	what := fmt.Sprintf("a connection of %s, capped at %d (SetMaxOpenConns) and held by %s", sp.name, sp.max, holders)
	r := p.r
	r.depRecord("waits", true)
	// A pool's deadlock is a cycle through every holder, as any one of them
	// giving its connection back ends the wait. A context that can end
	// breaks it as well, the waiter's or one a holder took its session
	// with, so such a wait is left to the progress check.
	if ctx.Done() == nil && !sp.holdersEnd() {
		hs := sp.holders(p)
		cycle := len(hs) > 0 && len(hs) == sp.heldCount()
		for _, h := range hs {
			if h != p && !r.waitsFor(h, p) {
				cycle = false
				break
			}
		}
		if cycle {
			r.pending = &violation{kind: "progress", err: fmt.Errorf("process %s waits for %s, closing a cycle of waits that nothing can break", p.name, what)}
		}
	}
	p.state = stateBlockedLock
	p.waitLock = sp
	p.waitEnds = ctx.Done() != nil
	r.note(p, "waits for %s", what)
	p.send(procEvent{kind: evBlocked})
	p.wait()
	return false
}

// release is the driver's Close of a session taken: database/sql closes
// every connection given back while detest enforces the cap.
//
// A session given back by its holder within its step is given back at
// once. One given back by a goroutine running alongside the scheduler, such
// as a holder a timer woke or database/sql's own goroutine rolling back a
// transaction whose context ended, is left to the scheduler, as such
// goroutines run in the order the runtime woke them, and that order would
// decide which session goes to whom.
func (sp *sqlPool) release(c *sqlConn) {
	r := sp.s.live.Load()
	sp.mu.Lock()
	if _, held := sp.held[c]; !held || sp.max == 0 {
		if sp.max == 0 {
			delete(sp.open, c)
		}
		sp.mu.Unlock()
		return
	}
	if r != nil && !r.over() && r.began.Load() && !r.callerInStep() {
		sp.back = append(sp.back, c)
		sp.mu.Unlock()
		r.postCancel(txCancel{pool: sp})
		return
	}
	wake := sp.giveBackLocked(c)
	sp.mu.Unlock()
	if r == nil || r.over() {
		return
	}
	r.depRecord(sp.dep(), true)
	if wake {
		// The scheduler wakes the waiters, as it changes their states.
		r.postCancel(txCancel{pool: sp})
	}
}

// callerInStep reports whether the caller is a process running within the
// scheduler's step, rather than alongside it, without taking the goroutine
// in as Current would: database/sql's own goroutines give connections back
// too, and the drivers' rollback is careful not to adopt them.
func (r *run) callerInStep() bool {
	onProc, _ := onProcGoroutine()
	if onProc && r.outside.Load() == 0 && r.s.lingerN.Load() == 0 {
		// Every process but the resumed one is parked in detest, as
		// Current's fast path assumes.
		return true
	}
	gid := goroutineID()
	r.gidMu.Lock()
	p, ok := r.byGid[gid]
	r.gidMu.Unlock()
	// A process not away is the one resumed, or one run on as part of the
	// step (see runSync), as the others are parked in detest.
	return ok && p.away.Load() == 0
}

// giveBackLocked gives a session back to the pool, and reports whether a
// process waits for one. A session closed since, as a crash closes its
// holder's, is skipped.
func (sp *sqlPool) giveBackLocked(c *sqlConn) bool {
	if _, held := sp.held[c]; !held {
		return false
	}
	delete(sp.held, c)
	now := time.Now()
	sp.cleanLocked(now)
	switch {
	case c.bad || sp.expired(c, now) || len(sp.open) > sp.max || (c.lostNow() && len(sp.idle) > 0):
		// database/sql closes it rather than reuse it (see IsValid), and
		// opens another for a process waiting.
		delete(sp.open, c)
		if len(sp.waiters) > len(sp.handed)+sp.reserved && len(sp.open)+sp.reserved < sp.max {
			sp.reserved++
		}
	case len(sp.waiters) > len(sp.handed)+sp.reserved:
		sp.handed = append(sp.handed, handoff{c: c, upTo: sp.waits})
	default:
		sp.idleLocked(c, now)
	}
	return len(sp.waiters) > 0
}

// applyReturns gives back the sessions left to the scheduler, at its next
// step. Those of one step are given back in the order they were taken in
// rather than explored in every order, as the order changes only
// which session a later take gets, and an order the runtime chose would
// not replay.
func (sp *sqlPool) applyReturns(r *run) {
	sp.mu.Lock()
	back := sp.back
	sp.back = nil
	sp.applyLocked(back)
	sp.mu.Unlock()
	if len(back) > 0 {
		r.depRecordAs(nil, sp.dep(), true)
	}
}

func (sp *sqlPool) applyLocked(back []*sqlConn) {
	slices.SortStableFunc(back, func(a, b *sqlConn) int { return cmp.Compare(a.seq, b.seq) })
	for _, c := range back {
		sp.giveBackLocked(c)
	}
}

// holdersEnd reports whether a session held may be given back when a
// context ends, as database/sql's Tx and Rows give their connection back
// once theirs ends, which is the context database/sql takes the session
// with. Any take with a context that can end counts, such as one with a
// process's context, which only leaves more waits to the progress check.
func (sp *sqlPool) holdersEnd() bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for c := range sp.held {
		if c.ends {
			return true
		}
	}
	return false
}

// heldCount counts the sessions held, by processes or outside them.
func (sp *sqlPool) heldCount() int {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return len(sp.held)
}

func (sp *sqlPool) holders(*Proc) []*Proc {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	var out []*Proc
	for _, h := range sp.held {
		if h != nil {
			out = append(out, h)
		}
	}
	return out
}

// reset drops the waits of the ended run. Its processes unwound and gave
// their sessions back, so a session still held is held by a *sql.Conn or a
// transaction the code kept, as code outside any process holds one.
func (sp *sqlPool) reset() {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	clear(sp.waiters)
	sp.reserved = 0
	// A session given back as the ended run stopped is still held.
	sp.applyLocked(sp.back)
	sp.back = nil
	now := time.Now()
	for _, h := range sp.handed {
		sp.idleLocked(h.c, now)
	}
	sp.handed = nil
	for c := range sp.held {
		sp.held[c] = nil
	}
}

// crash closes the sessions p held, as the connections of a pod that dies
// close, and ends its wait.
func (sp *sqlPool) crash(p *Proc) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	sp.cleanLocked(time.Now())
	freed := false
	for c, h := range sp.held {
		if h == p {
			delete(sp.held, c)
			delete(sp.open, c)
			freed = true
		}
	}
	if _, waiting := sp.waiters[p]; waiting {
		// What was kept for the waiters may be left to the others, which
		// look again as for a connection given back.
		freed = sp.leaveLocked(p) || freed || len(sp.handed) > 0 || sp.reserved > 0
	}
	return freed
}
