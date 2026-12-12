package detest

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/k1LoW/detest/internal/seam"
	"github.com/k1LoW/detest/internal/sqlir"
)

// CheckSQL reports whether detest can execute a statement on a database of
// kind d, without executing it. Collect the SQL a service emits and run it
// through CheckSQL to measure coverage before modeling the service.
//
// The check runs against a database with no schema, so it reports the cases
// the statement decides on its own, and refuses a function or an operator
// detest does not evaluate, or a call with other arguments than the function
// takes, wherever it stands in a SELECT, INSERT, UPDATE or DELETE, as a run
// of the statement does before it evaluates anything. A case that depends on the
// schema, such as a write that needs a generated column detest cannot
// compute, or a comparison whose outcome depends on the column's type,
// passes here and fails with ErrUnsupportedSQL when the statement runs. So
// does an expression in a CHECK or a generated column, which loads with the
// schema and is refused by the write that evaluates it, and a default detest
// cannot evaluate, which a write that leaves the column out stores as the
// Unknown marker unless the table's own schema reads the column.
func CheckSQL(d Server, query string) error {
	kind := sqlir.ImplOf(d)
	if kind == nil {
		return errors.New("detest: CheckSQL needs a server, such as postgres.New()")
	}
	s, err := parseWith(kind.Parser(), query)
	if err != nil {
		return err
	}
	if err := checkStatic(s.stmt, query, kind.InnoDB()); err != nil {
		return err
	}
	stmts := []sqlir.Statement{s.stmt}
	if script, ok := s.stmt.(*sqlir.Script); ok {
		stmts = script.Stmts
	}
	args := make([]driver.Value, 65536) // more than any statement binds
	for _, stmt := range stmts {
		// Each statement of a script gets a probe of its own rather than
		// running after the one before it. A script stops at its first error,
		// and a probe that went on would abort with 25P02, which hides the
		// statements after the error as well.
		pdb := &DB{name: "probe", kind: kind}
		pdb.reset()
		probe := pdb.newTx(nil)
		probe.atomic, probe.block, probe.checking = true, true, true
		_, err := (&parsedStatement{query: query, stmt: stmt}).exec(probe, args)
		// An error of the server, such as 23505, is an outcome of the probe's
		// data rather than of what detest can run. Every parameter is NULL and
		// a table without a schema is keyed by id, so the rows of a multi-row
		// INSERT collide.
		if _, ok := errors.AsType[*DBError](err); ok {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type sqlConnector struct {
	db   *DB
	pool *sql.DB // the pool the connector serves, for PartialOrder
	id   int     // the pool's number among the simulation's
}

func (c *sqlConnector) Connect(context.Context) (driver.Conn, error) {
	conn := &sqlConn{db: c.db, pool: c.pool, poolID: c.id}
	if strings.Contains(debugStack(), "database/sql.(*DB).connectionOpener(") {
		// database/sql's own goroutine opens it in place of one it closed,
		// such as one past SetConnMaxLifetime, for the processes waiting,
		// and hands it out as one given back. The waiter it goes to calls no
		// ResetSession on a new connection, so the waiter is its holder.
		// With none left waiting, the connection goes idle, and whoever
		// takes it first calls no ResetSession either, so the take goes
		// unseen.
		if r, waiter := conn.givenBack(); r != nil {
			if waiter.gid == "" {
				r.refusePool(c.pool, "a process stopped waiting before database/sql handed it")
			} else {
				r.poolStep.replace(conn, waiter.gid)
			}
		}
	} else {
		conn.taken()
	}
	return conn, nil
}

func (c *sqlConnector) Driver() driver.Driver { return sqlDriver{} }

// poolCounts returns the waits for a connection the pool has counted and
// the callers waiting now, read together under the pool's own lock. The
// waiters are read from database/sql's own set of them, the one TakeRandom
// draws from, since Stats has no such count and a wait starts before any
// call reaches the driver. The lock is taken through the field rather than
// by Stats, whose lock is released before the set could be read.
func poolCounts(db *sql.DB) (waits int64, waiting int) {
	v := reflect.ValueOf(db).Elem()
	mu, set, count := v.FieldByName("mu"), v.FieldByName("connRequests"), v.FieldByName("waitCount")
	if set.IsValid() {
		set = set.FieldByName("s")
	}
	if !mu.IsValid() || mu.Type() != reflect.TypeFor[sync.Mutex]() || !set.IsValid() || set.Kind() != reflect.Slice || !count.IsValid() || count.Kind() != reflect.Int64 {
		panic("detest: database/sql no longer keeps its waiters in DB.connRequests.s under DB.mu")
	}
	lock := (*sync.Mutex)(unsafe.Pointer(mu.UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	return count.Int(), set.Len()
}

// refusePool refuses the run for what the Go runtime decided about a
// connection of the pool, and returns the refusal the run keeps.
func (r *run) refusePool(db *sql.DB, what string) *violation {
	r.poolBreak.CompareAndSwap(nil, &violation{kind: "fatal", err: fmt.Errorf("detest: %s a connection of a pool capped at %d (SetMaxOpenConns), so which of them got it was the Go runtime's choice, which detest cannot choose or replay; raise the cap in the test so that no process waits for a connection of the pool", what, db.Stats().MaxOpenConnections)})
	return r.poolBreak.Load()
}

// moversOf returns the goroutines that made the moves.
func moversOf(moves []poolMove) map[string]bool {
	movers := map[string]bool{}
	for _, m := range moves {
		movers[m.gid] = true
	}
	return movers
}

// poolIdle returns the connections idle in the pool, read from
// database/sql's own list of them under the pool's lock.
func poolIdle(db *sql.DB) map[*sqlConn]bool {
	v := reflect.ValueOf(db).Elem()
	mu, free := v.FieldByName("mu"), v.FieldByName("freeConn")
	if !mu.IsValid() || mu.Type() != reflect.TypeFor[sync.Mutex]() || !free.IsValid() || free.Kind() != reflect.Slice {
		panic("detest: database/sql no longer keeps its idle connections in DB.freeConn under DB.mu")
	}
	lock := (*sync.Mutex)(unsafe.Pointer(mu.UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	idle := map[*sqlConn]bool{}
	for i := range free.Len() {
		dc := free.Index(i)
		if dc.IsNil() {
			continue
		}
		ci := dc.Elem().FieldByName("ci")
		if !ci.IsValid() {
			panic("detest: database/sql no longer keeps a driver connection in driverConn.ci")
		}
		if c, ok := reflect.TypeAssert[*sqlConn](reflect.NewAt(ci.Type(), unsafe.Pointer(ci.UnsafeAddr())).Elem()); ok {
			idle[c] = true
		}
	}
	return idle
}

// poolStep is what the run did on its capped pools, which poolUnsound
// reads. moved holds the connections given back or taken in the step under
// way, by the pool's number. The rest lasts the run: the goroutine holding
// each connection taken, the hand-out a giver expects for a connection it
// gave back to the single process waiting, the hand-outs that process
// took, by the giver, the waits poolUnsound let stand while it suspects a
// race behind them, and the latest count of each pool's waits known before
// the moves to come. Goroutines record into it at once, as a step may run
// several.
type poolStep struct {
	mu       sync.Mutex
	moved    map[int][]poolMove
	latest   map[int]poolCount
	held     map[*sqlConn]string
	handTo   map[*sqlConn]poolHandOut
	handed   map[string]poolHandOut
	suspects map[string]int
	openers  map[string]bool
	mine     map[string]poolOwnCount
}

// poolOwnCount is the latest count of a pool's waits a goroutine read
// itself, at the instant of the clock it read it.
type poolOwnCount struct {
	pool  int
	waits int64
	at    time.Time
}

// poolCount is the latest count of a pool's waits known, cur, at the
// instant of the clock it was read, and the latest one read at an earlier
// instant or when poolUnsound last looked, before.
type poolCount struct {
	cur, before int64
	at          time.Time
}

// poolMove is a connection given back or taken by a goroutine, with the
// waits the pool had counted before it.
type poolMove struct {
	gid   string
	waits int64
}

// poolHandOut is a connection given back while a single process waited for
// one: the goroutine that gave it, the one waiting, to which database/sql
// hands it unless that one left first, and the line of database/sql it
// waited at.
type poolHandOut struct {
	c             *sqlConn
	giver, waiter string
	line          int
}

// next returns the moves of the step and starts the next step.
func (ps *poolStep) next() map[int][]poolMove {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	moved := ps.moved
	ps.moved = nil
	return moved
}

// give records that the connection went back to its pool, with waiter the
// single process waiting for one, if any. It ends what the giver handed out
// before and the hand-out the connection was part of.
func (ps *poolStep) give(c *sqlConn, waits int64, waiter poolWaiter) {
	gid := goroutineID()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.add(c.poolID, poolMove{gid: gid, waits: waits})
	ps.count(gid, c.poolID, waits, time.Now())
	delete(ps.held, c)
	ps.moveBy(gid)
	for g, h := range ps.handed {
		if h.c == c {
			delete(ps.handed, g)
		}
	}
	delete(ps.handTo, c)
	if waiter.gid != "" {
		if ps.handTo == nil {
			ps.handTo = map[*sqlConn]poolHandOut{}
		}
		ps.handTo[c] = poolHandOut{c: c, giver: gid, waiter: waiter.gid, line: waiter.line}
	}
}

// take records that the calling goroutine took the connection, at line of
// database/sql, with waits the pool's waits counted less those waiting now.
// Taken by the process its giver saw waiting, past the line that process
// waited at, which only the hand-out is, rather than a free take after the
// process left the wait and asked again, it was handed out as the giver
// expected. A take otherwise took a free connection, and a wait may have
// begun after it and ended, by a cancel, before the goroutine got here,
// which the count holds and the waiting do not, so the count is bounded by
// one known before the take. A count read by another goroutine at the same
// instant may have been read after the take, while this goroutine ran
// toward here, so only one of an earlier instant, of the last look, which
// the take followed, or of this goroutine's own earlier move bounds it.
func (ps *poolStep) take(c *sqlConn, waits int64, line int) {
	gid, now := goroutineID(), time.Now()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	h, ok := ps.handTo[c]
	handOut := ok && h.waiter == gid && line > h.line && h.line > 0
	if l, known := ps.latest[c.poolID]; known && !handOut {
		if now.After(l.at) {
			waits = min(waits, l.cur)
		} else {
			bound := l.before
			if m, mine := ps.mine[gid]; mine && m.pool == c.poolID && !now.After(m.at) {
				bound = max(bound, m.waits)
			}
			waits = min(waits, bound)
		}
	}
	ps.add(c.poolID, poolMove{gid: gid, waits: waits})
	ps.count(gid, c.poolID, waits, now)
	if ps.held == nil {
		ps.held = map[*sqlConn]string{}
	}
	ps.held[c] = gid
	ps.moveBy(gid)
	delete(ps.handTo, c)
	if handOut {
		if ps.handed == nil {
			ps.handed = map[string]poolHandOut{}
		}
		ps.handed[h.giver] = h
	}
}

// count records the pool's waits as the latest count known, read at now by
// the goroutine.
func (ps *poolStep) count(gid string, pool int, waits int64, now time.Time) {
	if ps.latest == nil {
		ps.latest = map[int]poolCount{}
	}
	if ps.mine == nil {
		ps.mine = map[string]poolOwnCount{}
	}
	ps.mine[gid] = poolOwnCount{pool: pool, waits: waits, at: now}
	l, known := ps.latest[pool]
	if !known || now.After(l.at) {
		l.before = l.cur
		if !known {
			l.before = waits
		}
	}
	l.cur, l.at = waits, now
	ps.latest[pool] = l
}

// look records the pool's waits as poolUnsound counted them, when every
// goroutine had settled, so that a take after it began after it too.
func (ps *poolStep) look(pool int, waits int64, now time.Time) {
	if ps.latest == nil {
		ps.latest = map[int]poolCount{}
	}
	ps.latest[pool] = poolCount{cur: waits, before: waits, at: now}
}

// replace records the goroutine as the holder of a connection opened in
// place of one closed past SetConnMaxLifetime, which it took without a call
// the driver sees. The hand-out a giver expected for the connection closed
// goes to it in its place, as database/sql gave the waiter this one
// instead.
func (ps *poolStep) replace(c *sqlConn, gid string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.held == nil {
		ps.held = map[*sqlConn]string{}
	}
	ps.held[c] = gid
	if ps.openers == nil {
		ps.openers = map[string]bool{}
	}
	ps.openers[goroutineID()] = true
	delete(ps.handTo, c)
	for old, h := range ps.handTo {
		if old.poolID == c.poolID && h.waiter == gid {
			delete(ps.handTo, old)
			if ps.handed == nil {
				ps.handed = map[string]poolHandOut{}
			}
			ps.handed[h.giver] = poolHandOut{c: c, giver: h.giver, waiter: gid}
		}
	}
}

// moveBy ends what the goroutine handed out and expected to hand out, as
// it moved another connection since.
func (ps *poolStep) moveBy(gid string) {
	delete(ps.handed, gid)
	for c, h := range ps.handTo {
		if h.giver == gid {
			delete(ps.handTo, c)
		}
	}
}

// handsOut reports whether the goroutine gave its connection of the pool
// back to the process waiting, which took it and holds it still.
func (ps *poolStep) handsOut(gid string, pool int) bool {
	h, ok := ps.handed[gid]
	return ok && h.c.poolID == pool && ps.held[h.c] == h.waiter
}

func (ps *poolStep) add(pool int, m poolMove) {
	if ps.moved == nil {
		ps.moved = map[int][]poolMove{}
	}
	ps.moved[pool] = append(ps.moved[pool], m)
}

// holds reports whether the goroutine holds a connection of the pool.
func (ps *poolStep) holds(gid string, pool int) bool {
	for c, g := range ps.held {
		if g == gid && c.poolID == pool {
			return true
		}
	}
	return false
}

// poolUnsound refuses a run in which the Go runtime rather than detest
// decided which process got a connection of a capped pool. database/sql
// hands a returned connection to a random one of its waiters, and detest
// neither chooses nor records which, so a connection given back while two
// processes wait for it is refused (see givenBack). Goroutines that run
// alongside each other, such as those a process starts or those timers
// wake together, ask for a connection in the order the runtime runs them,
// so a wait that began after another goroutine gave a connection back or
// took a free one, before the scheduler looked again, is refused too. The
// scheduler cannot tell such a wait from one that began at a later instant
// of the clock, which moves while processes sleep without a yield point in
// between, so that one is refused as well. A wait that began before the
// move was counted with it, and a connection given back goes to it alone.
//
// Two waits are let stand. A goroutine that holds a connection of the pool
// and waits for another may be in the pool's deadlock, which the progress
// check reports. One whose last move, in the step, gave its connection back
// to the single process waiting, which took it and holds it, waits behind
// that process alone, while a wait of a later step waits behind the moves
// of that step. Every
// waiter of the pool at the check began after the step's first move, as a
// free connection is taken only while none waits and a connection given
// back to two waiters is refused, so the waits after it are compared with
// those two kinds. When goroutines other than one moved or waited in the
// step, the holders let stand may have raced for the connections they hold,
// and which of them won shows once a wait ends, on a deadline or by a
// connection given back, so such a holder is refused as soon as it waits
// no longer, and a deadlock it stays in is reported as before. So is a
// giver let stand when goroutines other than it and the one it handed to
// moved or waited in the step, as its wait may be behind their moves.
//
// Making the waiter a choice of the scheduler would need detest to enforce
// the cap itself, as database/sql picks the waiter before any call reaches
// the driver, so until then the forms are refused. A refusal is kept for
// the rest of the run, so that execute returns it in place of what else
// the run ended in.
func (r *run) poolUnsound() *violation {
	if v := r.poolBreak.Load(); v != nil {
		return v
	}
	ps := &r.poolStep
	moved := ps.next()
	var waiting map[string]poolWaiter
	wait := func() map[string]poolWaiter {
		if waiting == nil {
			waiting = poolWaitingGoroutines()
		}
		return waiting
	}
	refuse := r.refusePool
	ps.mu.Lock()
	defer ps.mu.Unlock()
	// A connection the opener replaced is recorded as the waiter's on the
	// count of waiters it saw, as no driver call tells who took it. The
	// waiter may have left before the hand-out, which leaves the
	// connection idle, and its first take then calls no ResetSession
	// either, so the take would go unseen.
	for id, db := range r.s.sqlDBs {
		if len(ps.held) == 0 {
			break
		}
		for c := range poolIdle(db) {
			if _, held := ps.held[c]; held && c.poolID == id {
				return refuse(db, "a process stopped waiting before database/sql handed it")
			}
		}
	}
	for gid, id := range ps.suspects {
		if wait()[gid].pool != fmt.Sprintf("%p", r.s.sqlDBs[id]) {
			return refuse(r.s.sqlDBs[id], "a process that waited after goroutines running alongside it raced for")
		}
	}
	for id, db := range r.s.sqlDBs {
		if len(moved[id]) == 0 {
			continue
		}
		waits, base := db.Stats().WaitCount, moved[id][0].waits
		for _, m := range moved[id] {
			base = min(base, m.waits)
		}
		if waits == base {
			continue
		}
		pool := fmt.Sprintf("%p", db)
		var holders, givers []string
		own, involved := int64(0), map[string]bool{}
		// database/sql's opener gives a replacement out on behalf of the
		// goroutine that gave back the connection it replaces, so it is no
		// goroutine of its own running alongside.
		for _, m := range moved[id] {
			if !ps.openers[m.gid] {
				involved[m.gid] = true
			}
		}
		for gid, w := range wait() {
			if w.pool != pool {
				continue
			}
			involved[gid] = true
			switch {
			case ps.holds(gid, id):
				own++
				holders = append(holders, gid)
			case ps.handsOut(gid, id) && moversOf(moved[id])[gid]:
				own++
				givers = append(givers, gid)
			}
		}
		if waits-base > own {
			return refuse(db, "a process began to wait after another gave back or took")
		}
		suspect := func(gid string) {
			if ps.suspects == nil {
				ps.suspects = map[string]int{}
			}
			ps.suspects[gid] = id
		}
		if len(involved) > 1 {
			for _, gid := range holders {
				suspect(gid)
			}
		}
		// A giver's wait may as well be behind a take of another goroutine
		// that ran alongside it, when goroutines other than the giver and
		// the one it handed to moved or waited in the step.
		for _, gid := range givers {
			for other := range involved {
				if other != gid && other != ps.handed[gid].waiter {
					suspect(gid)
					break
				}
			}
		}
	}
	for id, db := range r.s.sqlDBs {
		ps.look(id, db.Stats().WaitCount, time.Now())
	}
	return nil
}

// poolWaiter is a goroutine waiting in database/sql for a connection: its
// id, the pool, as %p prints the *sql.DB, and the line of database/sql it
// waits at.
type poolWaiter struct {
	gid, pool string
	line      int
}

// poolWaitingGoroutines maps the id of each goroutine that waits in
// database/sql for a connection to its wait, from a dump of all their
// stacks, which stops the world. The pool is the receiver the traceback
// prints for DB.conn, the frame the goroutine blocks in. One whose receiver
// the traceback does not print is mapped to no pool.
func poolWaitingGoroutines() map[string]poolWaiter {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	waiting := map[string]poolWaiter{}
	for block := range strings.SplitSeq(string(buf), "\n\n") {
		pool, line, ok := poolConnFrame(block)
		if !ok {
			continue
		}
		id := strings.TrimPrefix(block, "goroutine ")
		k := strings.IndexByte(id, ' ')
		if k <= 0 {
			continue
		}
		waiting[id[:k]] = poolWaiter{gid: id[:k], pool: pool, line: line}
	}
	return waiting
}

// poolConnFrame reads the DB.conn frame of a goroutine's traceback: the
// receiver it prints, "" when it prints none it vouches for, and the line
// of database/sql the frame stands at, 0 when unreadable.
func poolConnFrame(stack string) (pool string, line int, ok bool) {
	const frame = "\ndatabase/sql.(*DB).conn("
	_, rest, ok := strings.Cut(stack, frame)
	if !ok {
		return "", 0, false
	}
	recv := rest
	if e := strings.IndexAny(recv, ",)"); e >= 0 {
		recv = recv[:e]
	}
	if !strings.HasSuffix(recv, "?") && strings.HasPrefix(recv, "0x") {
		pool = recv
	}
	if _, loc, found := strings.Cut(rest, "\n\t"); found {
		loc, _, _ = strings.Cut(loc, "\n")
		if i := strings.LastIndexByte(loc, ':'); i >= 0 {
			n := loc[i+1:]
			if j := strings.IndexByte(n, ' '); j >= 0 {
				n = n[:j]
			}
			line, _ = strconv.Atoi(n)
		}
	}
	return pool, line, true
}

type sqlDriver struct{}

func (sqlDriver) Open(string) (driver.Conn, error) {
	return nil, fmt.Errorf("detest: use Sim.DB")
}

// sqlConn is a connection. It holds the open detest transaction, if any.
type sqlConn struct {
	db     *DB
	pool   *sql.DB
	poolID int
	tx     *Tx
	// lastInsertID is MySQL's LAST_INSERT_ID() of the connection: the first
	// AUTO_INCREMENT value its latest insert that generated one generated.
	lastInsertID int64
	// lockTimeout is a lock timeout set for the session (SET lock_timeout,
	// SET innodb_lock_wait_timeout), which every later transaction of the
	// connection starts with.
	lockTimeout bool
	// timeZone is Postgres's TimeZone set for the session (SET TIME ZONE),
	// nil for the server's, which every later transaction starts in.
	timeZone *time.Location
	// noAutoZero is the session's NO_AUTO_VALUE_ON_ZERO, and noFKChecks its
	// FOREIGN_KEY_CHECKS=0.
	noAutoZero, noFKChecks bool
	// lastRun is the run that used the connection last, whose session state
	// lastInsertID and lockTimeout are.
	lastRun *run
	// bad marks a connection whose statement was canceled by its context.
	// pgx and go-sql-driver close such a connection, so every later call on
	// it fails and the pool drops it.
	bad bool
	// lost is the run in which the connection's commit lost its
	// acknowledgement (see MaxLostCommits), until the pool hands it out
	// again (ResetSession). A *sql.Conn that holds it fails every later call
	// of that run, as the closed connection of the real driver does. It is
	// the run rather than a flag, because a *sql.Conn the declaration took
	// is held across runs and must start each one usable.
	lost *run
}

// IsValid tells database/sql not to put a connection back in the pool once
// a canceled statement closed it, or once a lost commit did while another
// connection is idle. The pool then hands out the idle one next, as after
// the real driver closed the connection. With none idle it keeps the
// connection, which stands for the one it would open in its place (see
// resetSession), as discarding it then may leave database/sql to open the
// replacement from a goroutine of its own. A process waits for a
// connection only while none is idle, so no process waits when it is
// discarded. database/sql asks before it takes the pool's lock, which
// Stats takes.
func (c *sqlConn) IsValid() bool {
	_, _ = c.givenBack()
	if c.bad {
		return false
	}
	return !c.lostNow() || c.pool == nil || c.pool.Stats().Idle == 0
}

// ResetSession is called by database/sql as the pool hands the connection
// out again. A connection whose commit's acknowledgement was lost in the
// run under way then stands for the one the pool opened in its place. One
// lost in an ended run keeps the state the run under way gave it, as a
// *sql.Conn may have held it from the one run into the next, and the run's
// own start dropped what the ended one left (see dropStaleTx).
func (c *sqlConn) ResetSession(context.Context) error {
	c.taken()
	if c.lostNow() {
		c.resetSession()
	}
	c.lost = nil
	return nil
}

func (c *sqlConn) Prepare(query string) (driver.Stmt, error) {
	if c.bad {
		return nil, driver.ErrBadConn
	}
	if c.lostNow() {
		return nil, ErrConnLost
	}
	return &sqlStmt{c: c, query: query}, nil
}
func (c *sqlConn) Close() error { return nil }
func (c *sqlConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *sqlConn) Ping(context.Context) error {
	if c.bad {
		return driver.ErrBadConn
	}
	if c.lostNow() {
		return ErrConnLost
	}
	return nil
}

func (c *sqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (_ driver.Tx, err error) {
	defer c.db.s.leave()
	defer func() {
		// A begin cut short by the end of the run returns no Tx, so
		// database/sql never rolls it back: the connection must not keep it.
		if rec := recover(); rec != nil {
			if _, ok := rec.(abortSentinel); !ok {
				panic(rec)
			}
			c.tx, err = nil, errRunOver
		}
	}()
	// The caller is resolved before anything else, as a goroutine of an
	// ended run must not read the connection's state, nor s.run, which the
	// scheduler may be setting for the next run.
	if c.bad {
		return nil, driver.ErrBadConn
	}
	p := c.db.s.currentAs(func() string { return canonical(c.db.name, "begin", opts.Isolation, opts.ReadOnly) })
	if p.stale() {
		return nil, errRunOver
	}
	defer c.db.s.enter(p)()
	if c.lostNow() {
		return nil, ErrConnLost
	}
	c.depConn()
	c.dropStaleTx()
	if c.tx != nil {
		return nil, fmt.Errorf("detest: nested transaction on one connection")
	}
	// Refuse a level detest does not implement for the kind rather than run the
	// transaction with other semantics than production's.
	iso, err := txIsolation(c.db.kind, sql.IsolationLevel(opts.Isolation))
	if err != nil {
		return nil, err
	}
	tx := c.db.newTx(p)
	// The session's settings hold for a transaction it begins, inside a
	// process or not.
	tx.block, tx.iso, tx.lockTimeout, tx.noAutoZero, tx.noFKChecks = true, iso, c.lockTimeout, c.noAutoZero, c.noFKChecks
	tx.timeZone = c.timeZone
	if slot := seam.SlotOf(ctx); slot != nil {
		slot.Hook = seamTx{tx: tx}
	}
	if p == nil {
		tx.atomic = true
		c.tx = tx
		return &sqlTx{c: c, ctx: ctx}, nil
	}
	p.txs = append(p.txs, tx)
	c.tx = tx
	p.yieldf("%s: begin", c.db.name)
	return &sqlTx{c: c, ctx: ctx}, nil
}

// ExecContext and QueryContext return database errors as the server's Errors
// option converts them, the type the production code's driver returns.
func (c *sqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (_ driver.Result, err error) {
	defer c.db.s.leave()
	defer c.depStmtEnd()
	defer recoverRunOver(&err)
	rows, affected, err := c.run(ctx, query, args)
	if err != nil {
		return nil, c.db.kind.Convert(err)
	}
	if c.db.kind.InnoDB() {
		return innodbResult{affected: affected, lastID: rows.lastID}, nil
	}
	return driver.RowsAffected(affected), nil
}

type sqlTx struct {
	c *sqlConn
	// ctx is the context the transaction began with, which database/sql
	// rolls the transaction back on when it ends.
	ctx context.Context
}

func (t *sqlTx) Commit() (err error) {
	defer t.c.db.s.leave()
	defer recoverRunOver(&err)
	if t.c.bad {
		return driver.ErrBadConn
	}
	if tx := t.c.tx; tx != nil && tx.p != nil && !tx.p.r.over() && !tx.p.isCaller() {
		// A commit is seen by every other process, and a goroutine that shares
		// the transaction runs without yielding (see runShared), so where it
		// commits could not be explored. database/sql rolls nothing back after
		// a failed commit and puts the connection back in the pool, so the
		// transaction ends here, rather than stay on the connection for the
		// next statement to run in.
		t.c.tx = nil
		tx.p.r.postCancel(txCancel{tx: tx, why: "rolls back, as its commit by a goroutine sharing it was refused"})
		exit := t.c.db.s.enter(nil)
		tx.p.r.stopEnding("COMMIT")
		exit()
		err := unsupported("a transaction committed by another goroutine than the one that began it", "COMMIT")
		if u, ok := errors.AsType[*sqlir.ErrUnsupportedSQL](err); ok {
			t.c.db.s.refuse(u)
		}
		return err
	}
	// The caller is resolved first, so that a goroutine of an ended run is
	// turned away before it reads the connection.
	caller := t.c.current()
	if caller.stale() {
		return errRunOver
	}
	defer t.c.db.s.enter(caller)()
	defer t.c.depConn() // the connection goes back to the pool
	tx := t.c.tx
	t.c.tx = nil
	if tx == nil {
		return nil
	}
	if tx.p != nil && tx.p.r.over() {
		// The run's databases are reset, or are a later run's, and a commit
		// after the end of its run never counts.
		return errRunOver
	}
	if tx.p != nil {
		// The process keeps the transaction until the commit is done, so a
		// crash at the commit's yield point rolls it back.
		defer tx.p.forgetTxUnlessOver(tx)
		if tx.aborted {
			tx.p.yieldf("%s: commit (aborted transaction rolls back)", tx.db.name)
			tx.rollback()
			return t.c.db.kind.Convert(tx.abortedError())
		}
		tx.p.yieldf("%s: commit", tx.db.name)
		if tx.closed {
			return errRunOver // the process crashed at the yield point
		}
	}
	if err := tx.checkCommit(); err != nil {
		tx.rollback()
		return t.c.db.kind.Convert(err)
	}
	lost := false
	if p := tx.p; p != nil && p.r.lostCommits < p.r.s.maxLostCommits {
		lost = p.r.choose("acknowledgement of commit", 2) == 1
	}
	tx.commit()
	if lost {
		tx.p.r.lostCommits++
		tx.p.r.note(tx.p, "%s: commit applied, its acknowledgement is lost", tx.db.name)
		t.c.lost = tx.p.r
		return ErrConnLost
	}
	if tx.pendingLockTimeout != nil {
		t.c.lockTimeout = *tx.pendingLockTimeout
		t.c.setSession(tx.p)
	}
	if tx.pendingTimeZone != nil {
		t.c.timeZone = tx.pendingTimeZone.loc
		t.c.setSession(tx.p)
	}
	return nil
}

func (t *sqlTx) Rollback() (err error) {
	defer t.c.db.s.leave()
	defer recoverRunOver(&err)
	if t.c.bad {
		return driver.ErrBadConn
	}
	// database/sql rolls back from a goroutine of its own when the context
	// ends, which Current would adopt, so a stale caller is only looked up.
	if t.c.db.s.staleCaller() {
		return errRunOver
	}
	tx := t.c.tx
	t.c.tx = nil
	if tx == nil {
		return nil
	}
	if tx.p.stale() {
		return errRunOver // as Commit
	}
	if tx.p != nil && !tx.p.r.over() && (t.ctx.Err() != nil || !tx.p.isCaller()) {
		// database/sql's own goroutine rolling back as the context ended, or
		// a goroutine that shares the transaction. It runs alongside the
		// process, which may be in the middle of a step, so the scheduler
		// rolls the transaction back at its next one. Nothing can use the
		// transaction in between, since database/sql has ended it. Once the
		// context ended, the process's own rollback races with database/sql's
		// for the transaction, so it takes this way too, rather than yield
		// in the runs where it wins.
		why := "rolls back, as its context ended"
		if t.ctx.Err() == nil {
			why = "rolls back, by a goroutine sharing it"
			exit := t.c.db.s.enter(nil)
			tx.p.r.stopEnding("ROLLBACK")
			exit()
		}
		tx.p.r.postCancel(txCancel{tx: tx, why: why})
		return nil
	}
	if tx.p == nil || tx.p.r.over() {
		// Once the run is over, database/sql's goroutines roll back the
		// transactions of processes still unwinding, which are no caller to
		// enter the engine as, and nothing they do counts.
		defer t.c.db.s.enter(nil)()
		tx.rollback()
		return nil
	}
	tx.p.comeBack()
	defer tx.p.forgetTxUnlessOver(tx)
	defer t.c.db.s.enter(tx.p)()
	defer t.c.depConn() // the connection goes back to the pool
	tx.p.yieldf("%s: rollback", tx.db.name)
	tx.rollback()
	return nil
}

// forgetTxUnlessOver is forgetTx while the run lasts. Once it is over, the
// process unwinding and database/sql's cleanup of the transaction may both
// get here at once, and the list no longer matters.
func (p *Proc) forgetTxUnlessOver(tx *Tx) {
	if !p.r.over() {
		p.forgetTx(tx)
	}
}

func (p *Proc) forgetTx(tx *Tx) {
	for i, t := range p.txs {
		if t == tx {
			p.txs = append(p.txs[:i], p.txs[i+1:]...)
			return
		}
	}
}

func (c *sqlConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (_ driver.Rows, err error) {
	defer c.db.s.leave()
	defer c.depStmtEnd()
	defer recoverRunOver(&err)
	tx := c.tx
	rows, _, err := c.run(ctx, query, args)
	if err != nil {
		return nil, c.db.kind.Convert(err)
	}
	if tx != nil {
		if p := tx.seamCaller(); p != nil {
			rows.release = tx.holdConn(p)
		}
	}
	return rows, nil
}

// current returns the process issuing statements on this connection. Outside
// a run (seeding) or outside any process, statements run directly on the
// committed state without yielding.
// errRunOver is what a statement of a process returns once its run ended:
// the process is unwinding and nothing it does counts.
var errRunOver = errors.New("detest: the run ended")

// recoverRunOver turns the panic that unwinds a process of an ended run into
// an error, at the driver's entry points. database/sql releases some of its
// locks only on its error paths, not on a panic: a Tx's read lock taken for
// a query stays held, and the Tx's cleanup on context cancellation then
// waits for it forever.
func recoverRunOver(err *error) {
	if rec := recover(); rec != nil {
		if _, ok := rec.(abortSentinel); !ok {
			panic(rec)
		}
		*err = errRunOver
	}
}

// depConn records the connection the statement takes or gives back where
// another process may hold or wait for it: the connection of a transaction,
// which the goroutines sharing it and its commit take turns on, and one of
// a capped pool. An uncapped pool never makes a process wait, so its other
// connections are no resource the processes share, until a session
// setting is set on one of them (see setSession). A statement that
// database/sql turns away with ErrTxDone, the transaction having ended
// before it, never reaches the driver and records nothing, as one turned
// away for its ended context does not (see runQuery). It is called once
// the caller is resolved and the engine entered, as a goroutine of an
// ended run must not read s.run, which the scheduler may be setting for
// the next run.
func (c *sqlConn) depConn() {
	r := c.db.s.run
	if r == nil || !r.depOn() {
		return
	}
	if tx := c.tx; tx != nil && tx.p != nil && tx.p.r == r {
		r.depRecord("txconn:"+tx.p.name, true)
	}
	if c.pool == nil || (c.pool.Stats().MaxOpenConnections <= 0 && !r.depTainted[c.poolID]) {
		return
	}
	r.depRecord(fmt.Sprintf("conn:%s:%d", c.db.name, c.poolID), true)
}

// setSession records that a session setting now lives on the connection,
// which the pool hands to whichever process takes it next. The step is
// ordered against every other (breakEager), and from here on every take
// and return of the pool's connections is recorded too, since which
// process gets this one depends on the order they take them in.
func (c *sqlConn) setSession(p *Proc) {
	c.db.s.breakEager(p, sessionSet)
	c.taintPool()
}

// taintPool records that a connection of the pool now carries state the
// next process to take it reads, so that every take and return of the
// pool's connections is recorded from here on (see depConn), including
// the one a process makes before its first yield point, where a start
// takes the connection its first statement runs on.
func (c *sqlConn) taintPool() {
	if r := c.db.s.run; r != nil && r.depOn() {
		if r.depTainted == nil {
			r.depTainted = map[int]bool{}
		}
		r.depTainted[c.poolID] = true
	}
}

// poolRun returns the run under way when the connection's pool is capped,
// or has made a process wait, for recording what the connection does on
// the pool, and nil otherwise. A pool uncapped by SetMaxOpenConns(0) keeps
// the processes already waiting, which a connection given back still goes
// to at random. A seed runs alone, and a goroutine of an ended run moves
// nothing the run under way decides.
func (c *sqlConn) poolRun() *run {
	if c.pool == nil {
		return nil
	}
	r := c.db.s.live.Load()
	if r == nil || !r.began.Load() || r.over() {
		return nil
	}
	if st := c.pool.Stats(); st.MaxOpenConnections == 0 && st.WaitCount == 0 {
		return nil
	}
	return r
}

// givenBack records that the connection goes back to its pool, which
// database/sql asks IsValid about right before. With two or more processes
// waiting, database/sql hands it to a random one of them, which refuses the
// run (see poolUnsound). With one, it is handed to that one unless it left
// first, which its take tells (see poolStep.take). It returns the run and
// that waiter.
func (c *sqlConn) givenBack() (*run, poolWaiter) {
	r := c.poolRun()
	if r == nil {
		return nil, poolWaiter{}
	}
	waits, n := poolCounts(c.pool)
	if n > 1 {
		r.poolBreak.CompareAndSwap(nil, &violation{kind: "fatal", err: fmt.Errorf("detest: a connection was given back to a pool capped at %d (SetMaxOpenConns) while %d processes waited for one, and database/sql hands it to a random one of them, which detest cannot choose or replay; raise the cap in the test so that no process waits for a connection of the pool", c.pool.Stats().MaxOpenConnections, n)})
	}
	var waiter poolWaiter
	if n == 1 {
		pool := fmt.Sprintf("%p", c.pool)
		for _, w := range poolWaitingGoroutines() {
			if w.pool == pool {
				waiter = w
			}
		}
	}
	r.poolStep.give(c, waits, waiter)
	return r, waiter
}

// taken records that a goroutine took the connection, free or as the waiter
// it was given back to, which ResetSession cannot tell apart. database/sql
// hands out a free connection only while none waits, and a given-back one
// to a waiter that began before the giver counted it, so a process waiting
// now began after the move it waits behind, even when the goroutine reaches
// here after it, and the waits before the take are the ones counted less
// those.
func (c *sqlConn) taken() {
	if r := c.poolRun(); r != nil {
		waits, n := poolCounts(c.pool)
		_, line, _ := poolConnFrame(debugStack())
		r.poolStep.take(c, waits-int64(n), line)
	}
}

// lostNow reports whether the connection's commit lost its acknowledgement
// earlier in the run under way. A run ends before the next one starts, and
// a goroutine of an ended run is turned away by the stale-caller checks, so
// a lost commit of a run that is not over is one of the caller's run. A
// call on the connection fails with ErrConnLost rather than
// driver.ErrBadConn, as database/sql closes a connection that returns
// driver.ErrBadConn and opens its replacement from a goroutine of its own
// (see resetSession).
func (c *sqlConn) lostNow() bool {
	return c.lost != nil && !c.lost.over()
}

// resetSession gives the connection the state of a new one, as the pool
// hands out a connection whose commit's acknowledgement was lost. pgx and go-sql-driver close the connection
// on the failed read and the pool opens another, which starts with the
// server's settings and LAST_INSERT_ID() 0, and that is what the processes
// see. The connection is not marked bad as a canceled statement's is,
// because database/sql opens the replacement from its own goroutine, which
// detest does not schedule, and hands it to a random one of the processes
// waiting for a connection of a capped pool. The pool keeps one connection
// open instead, which only db.Stats() tells apart. The state it drops was
// set by a statement that already recorded the pool's connections as shared
// (see taintPool), so dropping it needs no recording of its own.
func (c *sqlConn) resetSession() {
	c.lastInsertID, c.lockTimeout, c.noAutoZero, c.noFKChecks = 0, false, false, false
	c.timeZone = nil
}

func (c *sqlConn) current() *Proc { return c.db.s.Current() }

// statementTx returns the transaction a statement runs in: the open one, or an
// autocommit transaction committed right after the statement.
// dropStaleTx forgets a transaction of an ended run that the connection still
// holds, so that a pooled connection carries nothing into the next run.
func (c *sqlConn) dropStaleTx() {
	if c.tx != nil && c.tx.p != nil && c.tx.p.r.over() {
		c.tx = nil
	}
	// The session's state is the run's too: a pooled connection a later run
	// reuses must not bring a generated id or a lock timeout from another
	// schedule into it.
	// The run is the Sim's, so a seed, which runs before any process is
	// current, sees the change of run as well.
	if r := c.db.s.run; r != nil && r != c.lastRun {
		c.lastRun, c.lastInsertID, c.lockTimeout, c.noAutoZero, c.noFKChecks = r, 0, false, false, false
		c.timeZone = nil
	}
}

func (c *sqlConn) statementTx() (tx *Tx, auto bool) {
	c.dropStaleTx()
	if c.tx != nil {
		return c.tx, false
	}
	p := c.current()
	tx = c.db.newTx(p)
	tx.atomic, tx.lockTimeout, tx.noAutoZero, tx.noFKChecks = p == nil, c.lockTimeout, c.noAutoZero, c.noFKChecks
	tx.timeZone = c.timeZone
	return tx, true
}

func (c *sqlConn) run(ctx context.Context, query string, named []driver.NamedValue) (*sqlRows, int64, error) {
	rows, affected, err := c.runQuery(ctx, query, named)
	if u, ok := errors.AsType[*sqlir.ErrUnsupportedSQL](err); ok {
		c.db.s.refuse(u)
	}
	return rows, affected, err
}

func (c *sqlConn) runQuery(ctx context.Context, query string, named []driver.NamedValue) (*sqlRows, int64, error) {
	if c.bad {
		return nil, 0, driver.ErrBadConn
	}
	args := make([]driver.Value, len(named))
	for i, nv := range named {
		args[i] = nv.Value
		if b, ok := nv.Value.([]byte); ok {
			// database/sql hands the caller's slice over without a copy,
			// and a server has read it by the time the call returns, so a
			// caller reusing the buffer must not change what was written.
			args[i] = bytes.Clone(b)
		}
	}
	// A goroutine that came through a seam package (see seamTx) holds the
	// transaction's connection, so none of its siblings is in database/sql,
	// and it may park here as itself.
	if tx := c.tx; tx != nil && tx.p != nil && !tx.p.r.over() && !tx.p.isCaller() && tx.seamCaller() == nil {
		return c.runShared(ctx, tx, query, args)
	}
	// A statement whose context ended before it reached the driver, such as
	// one waiting for database/sql's lock of the connection meanwhile, is not
	// sent, as pgx and go-sql-driver check the context first. The connection
	// and its transaction stay as they were.
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	p := c.db.s.currentAs(func() string { return canonical(c.db.name, query, args) })
	if p != nil {
		if p.stale() {
			return nil, 0, errRunOver
		}
		p.syncOutside()
		p.drain()
	}
	defer c.db.s.enter(p)()
	if c.lostNow() {
		return nil, 0, ErrConnLost
	}
	c.depConn()
	defer c.depConn() // the connection goes back to the pool
	// The context may have ended while the statement waited above.
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if p == nil {
		return c.parseExec(ctx, query, args)
	}
	p.stmtDone = ctx.Done()
	defer func() { p.stmtDone = nil }()
	return c.parseExec(ctx, query, args)
}

// access describes a statement that touched the database as a whole, which
// writes unless it is a plain read that succeeded.
func (c *sqlConn) access(gid, query string, err error) *sharedAccess {
	a := &sharedAccess{gid: gid, db: c.db, query: query, write: true}
	if stmt, perr := parseWith(c.db.kind.Parser(), query); perr == nil {
		if sel, ok := stmt.stmt.(*sqlir.SelectStmt); ok && err == nil {
			// A read alone commutes with other reads. One that locks or calls
			// a function such as nextval does not, and a failed statement may
			// have aborted the transaction.
			a.write = queryHasEffects(sel)
		}
	}
	return a
}

// runShared runs a statement of a goroutine on a transaction another process
// began, such as one of an errgroup sharing its process's *sql.Tx. database/sql
// holds the transaction's locks while the driver runs, so a goroutine parked
// here would block its siblings on a sync.Mutex, which synctest does not
// count as blocked, and the run would never settle. The statement therefore
// runs at once, without being adopted and without a yield, in the step of
// whichever process woke the goroutine, and fails as unsupported where it
// would have to wait for a lock. Its result is the server's, and only its
// interleaving with other processes is not explored, which the report
// states as a bound.
func (c *sqlConn) runShared(ctx context.Context, tx *Tx, query string, args []driver.Value) (*sqlRows, int64, error) {
	defer c.db.s.enter(nil)()
	if tx.p.r.over() {
		return nil, 0, errRunOver
	}
	c.depConn()
	defer c.depConn()
	// The process that began the transaction crashed or returned, which
	// drops its connection with the transaction. A goroutine detest did not
	// adopt outlives it, and must not reach the closed transaction, which
	// ROLLBACK TO SAVEPOINT, unlike other statements, does not check.
	if tx.closed {
		return nil, 0, driver.ErrBadConn
	}
	// A goroutine sharing a transaction whose context ended, such as by a
	// sibling canceling a context they share, would not send its statement,
	// as in runQuery. Whether it got here before or after the cancel is the
	// runtime's choice, and so is which siblings' statements ran in the
	// transaction, so the exploration stops. One that database/sql turns
	// away before the driver, having seen the context end first, never gets
	// here, which detest cannot tell.
	if err := ctx.Err(); err != nil {
		tx.p.r.stopCanceled(query)
		return nil, 0, err
	}
	tx.shared = query
	defer func() { tx.shared = "" }()
	c.db.s.countShared(tx.p.r)
	// Only a statement that pins its rows has keys worth telling apart, so
	// the rest skip copying what the transaction holds.
	var mark *sharedMark
	if stmt, perr := parseWith(c.db.kind.Parser(), query); perr == nil {
		if _, ok := pointTable(c.db, stmt.stmt); ok {
			m := tx.markShared()
			mark = &m
		}
	}
	rows, n, err := c.parseExec(ctx, query, args)
	a := c.access(goroutineID(), query, err)
	if mark != nil && err == nil {
		if keys := tx.sinceShared(*mark); len(keys) > 0 {
			a.keys = keys
		}
	}
	tx.p.r.recordShared(a)
	return rows, n, err
}

func (c *sqlConn) parseExec(ctx context.Context, query string, args []driver.Value) (*sqlRows, int64, error) {
	stmt, err := parseWith(c.db.kind.Parser(), query)
	if err != nil {
		if pe, ok := errors.AsType[*sqlir.ParseError](err); ok {
			err = c.db.kind.Error(sqlir.SyntaxError, pe.Err.Error(), "", "", "")
			if c.tx != nil && !c.db.kind.InnoDB() {
				c.tx.abort() // as any failed statement does in Postgres
			}
		}
		if c.db.s.sqlObserver != nil {
			c.db.s.sqlObserver(query, err)
		}
		return nil, 0, err
	}
	if script, ok := stmt.stmt.(*sqlir.Script); ok && c.db.kind.InnoDB() {
		// MySQL runs each statement of a multi-statement query as its own:
		// committed on its own under autocommit, rolled back alone when it
		// fails. A failing one stops the rest.
		var rows *sqlRows
		var affected, lastID int64
		for _, st := range script.Stmts {
			r, n, err := c.exec(ctx, &parsedStatement{query: query, stmt: st}, args)
			if err != nil {
				return nil, 0, err
			}
			// go-sql-driver's result reports the last statement's.
			affected, lastID = n, r.lastID
			if _, ok := st.(*sqlir.SelectStmt); ok {
				rows = r // the one result set, which the statements after it do not replace
			}
		}
		if rows == nil {
			rows = &sqlRows{}
		}
		rows.lastID = lastID
		return rows, affected, nil
	}
	return c.exec(ctx, stmt, args)
}

// exec runs one parsed statement on the connection.
func (c *sqlConn) exec(ctx context.Context, stmt *parsedStatement, args []driver.Value) (_ *sqlRows, _ int64, err error) {
	query := stmt.query
	tx, auto := c.statementTx()
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		sc, ok := rec.(stmtCanceled)
		if !ok {
			panic(rec)
		}
		err = c.cancel(sc.p, tx, query)
	}()
	tx.lastInsertID = &c.lastInsertID
	innodb := c.db.kind.InnoDB() && !auto
	var mark stmtMark
	if innodb {
		mark = tx.markStatement()
	}
	// A statement starts the transaction in InnoDB when it reads or locks
	// its data (selectNoYield, snapshotRows, lockWith); a refused one leaves
	// it as it was.
	started := tx.started
	res, err := stmt.exec(tx, args)
	if errors.As(err, new(*sqlir.ErrUnsupportedSQL)) {
		tx.started = started
	}
	if c.db.s.sqlObserver != nil {
		c.db.s.sqlObserver(query, err)
	}
	if err == nil && res.hasLastID {
		c.lastInsertID = res.lastID
		c.taintPool() // LAST_INSERT_ID() reads it on whichever process takes the connection next
	}
	if set, ok := stmt.stmt.(*sqlir.SetStmt); ok && err == nil && c.db.kind.InnoDB() && (set.Name == "lock_timeout" || set.Name == "all") && !set.Local {
		// MySQL session settings take effect immediately, even in a transaction.
		c.lockTimeout = tx.lockTimeout
		c.setSession(tx.p)
	}
	if set, ok := stmt.stmt.(*sqlir.SetStmt); ok && err == nil {
		switch set.Name {
		case "no_auto_value_on_zero":
			c.noAutoZero = tx.noAutoZero
			c.setSession(tx.p)
		case "foreign_key_checks":
			c.noFKChecks = tx.noFKChecks
			c.setSession(tx.p)
		}
	}
	switch {
	case innodb && err != nil:
		deadlock := errors.Is(err, sqlir.ErrDeadlock)
		tx.failStatement(mark, deadlock)
		if deadlock {
			// MySQL has ended the transaction: later statements through the
			// same database/sql Tx run in autocommit, and its Commit or
			// Rollback has nothing left to end.
			c.tx, tx.closed = nil, true
			if tx.p != nil {
				tx.p.forgetTxUnlessOver(tx)
			}
		}
	case auto:
		if err == nil && !tx.aborted {
			err = tx.checkCommit()
		}
		if err != nil || tx.aborted {
			tx.rollback()
		} else {
			tx.commit()
			if tx.pendingLockTimeout != nil {
				c.lockTimeout = *tx.pendingLockTimeout
				c.setSession(tx.p)
			}
			if tx.pendingTimeZone != nil {
				c.timeZone = tx.pendingTimeZone.loc
				c.setSession(tx.p)
			}
		}
	case err != nil:
		// A failed statement aborts the Postgres transaction.
		tx.abort()
	}
	if err != nil {
		return nil, 0, err
	}
	return &sqlRows{cols: res.cols, rows: res.rows, lastID: res.lastID}, res.affected, nil
}

// cancel ends a statement of p parked in the driver whose context ended. It
// has to return, as database/sql holds the transaction's locks until it
// does, and its own goroutine waits for them to roll the transaction back.
// It is refused rather than given the context's error. pgx and go-sql-driver
// only close the connection, and the server goes on running the statement.
// A canceled autocommit UPDATE waiting for a row is applied once the row is
// free, on Postgres and on MySQL alike, and a MySQL transaction keeps its
// locks until then. When that happens depends on the lock wait and on when
// the server notices the closed connection, which detest does not model.
// The connection is dropped and its transaction rolled back by the
// scheduler at its next step, as p now runs alongside the process it
// resumed, and p is blocked outside detest until then.
func (c *sqlConn) cancel(p *Proc, tx *Tx, query string) error {
	c.bad = true
	if c.tx == tx {
		c.tx = nil
	}
	r := p.r
	p.away.Store(awayOutside)
	if !p.adopted {
		r.outside.Add(1) // as parkOutside
	}
	r.postCancel(txCancel{p: p, tx: tx})
	return unsupported("a statement whose context ended while it ran or waited in the database, which the server goes on running", query)
}

type sqlStmt struct {
	c     *sqlConn
	query string
}

func (s *sqlStmt) Close() error  { return nil }
func (s *sqlStmt) NumInput() int { return -1 }
func (s *sqlStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.c.ExecContext(context.Background(), s.query, named(args))
}
func (s *sqlStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.c.QueryContext(context.Background(), s.query, named(args))
}
func (s *sqlStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.c.ExecContext(ctx, s.query, args)
}
func (s *sqlStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.c.QueryContext(ctx, s.query, args)
}

func named(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, a := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}
	return out
}

type sqlRows struct {
	cols []string
	rows [][]driver.Value
	i    int
	// lastID is the AUTO_INCREMENT value the statement generated first, 0
	// when it generated none.
	lastID int64
	// release gives back the connection a query through a seam package
	// holds while its rows are open (see Tx.holdConn).
	release func()
}

// innodbResult is the result of a statement on MySQL, which reports the
// AUTO_INCREMENT value an insert generated. Other servers answer
// LastInsertId with an error, as their drivers do.
type innodbResult struct{ affected, lastID int64 }

func (r innodbResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r innodbResult) RowsAffected() (int64, error) { return r.affected, nil }

func (r *sqlRows) Columns() []string {
	cols := make([]string, len(r.cols))
	for i, c := range r.cols {
		cols[i], _, _ = strings.Cut(c, "\x00") // see outputKeys
	}
	return cols
}
func (r *sqlRows) Close() error {
	if r.release != nil {
		r.release()
	}
	return nil
}
func (r *sqlRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

// sessionSet is what breakEager says of a session setting set on a
// connection.
const sessionSet = "set a session setting on its connection, which the pool hands to the process that takes it next"

// depStmtEnd forgets the row the statement pinned, once it ran.
func (c *sqlConn) depStmtEnd() {
	if c.tx != nil {
		c.tx.depPin = depPin{}
	}
}
