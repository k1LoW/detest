// Package detest explores every interleaving of Go backend code under a
// deterministic scheduler. Processes running the code under test, real storage
// layers and handlers or a hand-written model, interact only through simulated
// resources: databases (through database/sql), queues, mutexes and external
// services, whose semantics detest implements. Every operation on them is a
// scheduling point, and detest enumerates the schedules, the failure outcomes
// and the duplicate deliveries, checking user-supplied invariants on each run.
// Random draws them from a seed instead, for spaces too large to enumerate.
//
// Explore is the only entry point. It runs the declaration function and the
// exploration inside a testing/synctest bubble.
package detest

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k1LoW/detest/internal/sqlir"
)

// Errors an operation on a simulated resource can return. Models branch on
// these the way production code branches on database and RPC errors.
// The database errors are *DBError values, which match these with errors.Is.
var (
	ErrDeadlock                  = sqlir.ErrDeadlock
	ErrUniqueViolation           = sqlir.ErrUniqueViolation
	ErrNotNullViolation          = sqlir.ErrNotNullViolation
	ErrLockNotAvailable          = sqlir.ErrLockNotAvailable
	ErrUndefinedTable            = sqlir.ErrUndefinedTable
	ErrForeignKeyViolation       = sqlir.ErrForeignKeyViolation
	ErrDivisionByZero            = sqlir.ErrDivisionByZero
	ErrNumericValueOutOfRange    = sqlir.ErrNumericValueOutOfRange
	ErrInvalidTextRepresentation = sqlir.ErrInvalidTextRepresentation
	ErrInvalidDatetimeFormat     = sqlir.ErrInvalidDatetimeFormat
	ErrSyntaxError               = sqlir.ErrSyntaxError
	ErrUndefinedParameter        = sqlir.ErrUndefinedParameter
	ErrInvalidColumnReference    = sqlir.ErrInvalidColumnReference
	ErrDuplicateTable            = sqlir.ErrDuplicateTable
	ErrWrongObjectType           = sqlir.ErrWrongObjectType
	ErrInvalidTableDefinition    = sqlir.ErrInvalidTableDefinition
	ErrNoActiveTransaction       = sqlir.ErrNoActiveTransaction
	ErrInvalidSavepoint          = sqlir.ErrInvalidSavepoint
	ErrCheckViolation            = sqlir.ErrCheckViolation
	ErrInvalidParameterValue     = sqlir.ErrInvalidParameterValue
	ErrCardinalityViolation      = sqlir.ErrCardinalityViolation
	ErrUndefinedColumn           = sqlir.ErrUndefinedColumn
	ErrAmbiguousColumn           = sqlir.ErrAmbiguousColumn
	ErrDuplicateColumn           = sqlir.ErrDuplicateColumn
	ErrStringDataRightTruncation = sqlir.ErrStringDataRightTruncation
	ErrDataTruncated             = sqlir.ErrDataTruncated
	ErrInvalidPowerArgument      = sqlir.ErrInvalidPowerArgument
	ErrTargetTableRead           = sqlir.ErrTargetTableRead
	ErrUnavailable               = errors.New("detest: external call failed (transport)")
	ErrConnLost                  = errors.New("detest: connection lost before the commit was acknowledged")
	ErrNotFound                  = errors.New("detest: not found")
	ErrFailedPrecondition        = errors.New("detest: failed precondition")
	ErrAborted                   = sqlir.ErrInFailedTx
	ErrSelfWait                  = errors.New("detest: waiting for a lock held by the same process (would hang)")
)

// Option configures a Sim.
type Option func(*Sim)

// MaxFailures bounds the external-call failures per run. It is the fairness
// assumption: the environment eventually cooperates, so a run cannot fail every
// call forever.
func MaxFailures(n int) Option { return func(s *Sim) { s.maxFailures = n } }

// MaxRedeliveries bounds how many times a queue redelivers a message whose
// handler returned an error.
func MaxRedeliveries(n int) Option { return func(s *Sim) { s.maxRedeliveries = n } }

// MaxCrashes bounds the process crashes per run, 0 (the default) for none.
// A crash is a choice at every step: any process that could be resumed or is
// waiting for a lock may die there instead. Its open transactions roll back
// as the connection drops, the mutexes it holds are freed with its memory,
// and the message it was handling is redelivered, not having been acked. It
// checks what durable execution promises: that work a process claimed is
// recovered when the process dies halfway. A crash kills one process, as
// detest does not know which processes share a pod. Where nothing but a
// fault is left to take, the run in which none strikes is explored too, so
// that a process left waiting for ever is reported with crashes allowed.
func MaxCrashes(n int) Option { return func(s *Sim) { s.maxCrashes = n } }

// MaxLostCommits bounds the commits per run whose acknowledgement is lost, 0
// (the default) for none. A commit of a transaction through the database/sql
// driver may then be applied, and seen by the other processes as any commit
// is, while Commit returns ErrConnLost, as when the connection drops before
// the server's reply arrives. A *sql.Conn that held the connection fails
// every later statement of the run with ErrConnLost, and the pool hands the
// connection out with a new one's session state. It checks code that retries
// a failed transaction, or reports the failure to a caller that retries,
// which writes the effect twice when the first commit did happen, or repeats
// what it did outside the database while the transaction held its locks,
// even when the transaction wrote nothing. An autocommit statement is left
// out. ErrConnLost is not the error a real driver returns, which is
// go-sql-driver's ErrInvalidConn or pgx's network error, so code that
// retries only on its driver's error does not take its retry in these runs.
func MaxLostCommits(n int) Option { return func(s *Sim) { s.maxLostCommits = n } }

// MaxStalls bounds the process stalls per run, 0 (the default) for none,
// and sets how long each lasts. A stall is a choice at every step. Any
// process that could be resumed may sleep for d on the fake clock instead,
// as in a long GC pause or a slow call detest does not see. The others go
// on meanwhile, and the clock reaches the end of the stall once none of
// them can run, so a lock's TTL or a lease that is shorter than d expires
// under the stalled process. It checks code that trusts a lock or a lease
// with a deadline to still be held when it acts. d must be positive and at
// most a day, the longest the scheduler waits on the fake clock.
func MaxStalls(n int, d time.Duration) Option {
	if n > 0 && (d <= 0 || d >= outsideWaitLimit) {
		panic(fmt.Sprintf("detest: MaxStalls duration %s is not positive and at most a day", d))
	}
	return func(s *Sim) { s.maxStalls, s.stallFor = n, d }
}

// MaxIdleTicks bounds how many idle ticks of a loop in a row leave its
// budget unspent while nothing else makes progress (3 by default). An idle
// tick is free so that a sweep keeps ticking until it has work, and a change
// by a manual process, a message handler or a loop tick that did work starts
// the count again, and so does a change by a process such a tick spawned,
// once the tick returned. A change by a process an idle tick spawned does
// not count, as it would let loops wake each other without end. Whether a
// tick did work is known only when it returns, so a tick that waits for the
// processes it started, such as with a sync.WaitGroup, gets no progress
// from their changes, and other loops woken by them may need a higher n.
// Loops whose idle ticks lock or write rows can still wake each other
// without end with no progress in between, so a run whose loop goes idle
// once more is cut there, without checking the invariants at quiescence,
// and the result counts it.
func MaxIdleTicks(n int) Option { return func(s *Sim) { s.maxIdleTicks = n } }

// MaxSpins bounds how many steps one process takes without changing
// committed state (a commit, an enqueue) while another could run (100 by
// default). The steps other processes take in between do not reset the
// count, so that a schedule switching at almost every step, as Random does,
// reaches it too, while a change or a process blocking or ending does. Past
// it, the process waits after each step until another has taken one. It is
// the fairness assumption a real scheduler gives a process that busy-waits
// through a yield point, such as one polling a flag or a row another process
// sets, which would otherwise be resumed for ever by the first run and keep
// the setter from running. Schedules where a process goes on longer than
// that without changing anything are left out. A process that takes that
// many steps while nothing else can run would spin for ever in production
// too, and is reported as a progress violation. Processes that give way to
// each other n times with no change in between, such as two that each wait
// for the other, are kept out while any other process can take a step, and
// reported as one once none can; raise n for code that does that much work
// without committing.
func MaxSpins(n int) Option { return func(s *Sim) { s.maxSpins = n } }

// MaxPreemptions bounds the context switches away from a runnable process per
// run (CHESS-style). 0 allows none, and without it the runs are unbounded.
// A process that stopped to wait, such as for a lock, has not run since, so
// switching away from it is free even once a fault wakes it, such as a crash
// freeing the lock.
// The passes of IterativeBounding with PartialOrder apply the pass's bound
// instead, up to n, and the replay of a schedule one of them printed applies
// the bound the schedule carries.
func MaxPreemptions(n int) Option {
	return func(s *Sim) { s.maxPreemptions = n; s.boundPreemptions = true }
}

// EagerStart sets whether a Manual process without After or When starts as
// soon as it may start, without a choice, instead of at every step at which
// it could start. It is on by default. Starting a process runs it up to its
// first yield point, which reaches no simulated resource, as a statement
// reads, draws and locks nothing before its yield point, so where among the
// other processes' steps it starts changes nothing they observe. When its first operation then runs is still
// explored, so every interleaving of the processes' operations within the
// bounds is still tried, and the runs that differ only in where a process
// started are left out. Started this way, a process spends no preemption and
// the process that ran last stays the one a switch is counted from.
//
// It assumes that the code a Manual process runs before its first yield
// point reads or writes no state outside detest, such as a package variable,
// in an order that matters. detest cannot see such state, as it explores no
// race through it anywhere else. A test that records when a process began
// in a variable should record it after a yield point, such as a Proc.Step,
// so that it reads the time the schedule picks.
//
// A process that stops short of its first yield point outside detest gets a
// result that depends on where it starts, such as waiting for the connection of
// a database/sql pool another process holds or for goroutines of its own,
// which detest cannot tell apart. So does one that makes a call into detest
// that returns without yielding, such as DB.Peek or Mutex.Unlock, and one
// that moves a counter of generated values or takes a lock before its first
// yield point, which detest checks for though no statement does it. A database/sql
// connection is taken from the pool before the first yield point as well,
// and it keeps its session settings and LAST_INSERT_ID from one process to
// the next, so a run that sets a session setting on a connection, reads
// LAST_INSERT_ID() or waits for a connection of a capped pool depends on it
// too. In each of these cases Explore starts the exploration over without
// EagerStart, calling the declaration function once more per worker, says
// so in its report, and prints schedules that replay without it. The clock
// needs no such check, since while a start is left the scheduler has a step
// to take and the clock does not move.
//
// It does not apply under Shard or DETEST_SHARD, since the machines could
// not agree on starting over.
func EagerStart(on bool) Option { return func(s *Sim) { s.eagerStart = on } }

// PartialOrder makes the exploration skip the runs that differ from one it
// made only in the order of independent steps, such as two processes'
// reads of different rows. It records what each step reads and writes of
// the simulated resources (tables and rows, sequences, queues, External
// calls, mutexes, locks and connections), and explores a reordering only
// where two steps touch the same thing and one of them writes. Which
// final states, process histories and violations are reachable within the
// bounds stays the same; the runs explored to reach them are fewer.
//
// It assumes that the processes share no state outside detest's resources:
// a package variable, a fake's internal state or a test variable that one
// process writes and another reads, or that two processes write, is a
// dependence detest cannot see, and a reordering across it may be skipped,
// whichever point it is read at: the reduction keeps one order of two
// independent writes, and a value read at quiescence is the one that order
// leaves. State written in an order that does not matter, such as a set, a
// counter or a flag, is fine. A fake that records what the External calls
// it serves did, and
// reads that record on a later call that goes through no External, must
// report the read with External.Observe. A *sql.Tx one process hands to
// another is shared through database/sql as well: a statement it turns
// away with sql.ErrTxDone, the transaction having ended, never reaches
// detest, so the order where the statement ran before the end is explored
// only when some other step ordered them. The report says the option was
// on, since the result rests on this assumption.
//
// The running process's next step is explored first at every state, so the
// violation found first may differ from the one Explore reports without the
// option. A schedule found with it replays with DETEST_REPLAY as any other,
// with or without the option.
//
// Under it, a loop that went idle is woken only by a change to what its idle
// tick read, rather than by any change of committed state, which rests on
// the same assumption: a loop that reads a variable another process sets is
// not woken when it changes. A tick that did something another process sees
// and one whose decision may rest on more than the tables it read are woken
// as before. The schedules it prints start with "reads:", and replay under
// the same rule with or without the option.
//
// It applies to a single worker exploring depth first, or in the passes of
// IterativeBounding, and Workers above one, Random, Prioritized, Shard and
// DETEST_SHARD are refused with it, and so is a
// MaxSpins below the default, since the spin verdicts depend on the order
// of commits the reduction takes as independent. For the same reason, once
// a run keeps a process out for spinning past MaxSpins, the exploration
// starts over without PartialOrder, and the report says so: how many times
// a poll loop polls rests on where the steps of the others fall within the
// spin, which the reduction takes as independent of it. DETEST_CHECKPOINT saves
// the reduction's records with the subtrees, and a checkpoint saved with it
// is resumed only with it.
func PartialOrder() Option { return func(s *Sim) { s.partialOrder = true } }

// withoutEagerStart is EagerStart(false) after a start moved a counter of
// generated values, which the report and the schedules it prints carry.
func withoutEagerStart(why string) Option {
	return func(s *Sim) { s.eagerStart, s.lazy = false, why }
}

// withoutPartialOrder drops PartialOrder after a run under it kept a process
// out for spinning, which the report carries.
func withoutPartialOrder(why string) Option {
	return func(s *Sim) { s.partialOrder, s.unreduced = false, why }
}

// spinOutError is a run under PartialOrder that kept a process out for
// spinning past MaxSpins. How many steps a process spins depends on where
// the steps of others fall within the spin, which the reduction takes as
// independent of it, so the exploration starts over without the reduction.
type spinOutError struct{ procs string }

func (e *spinOutError) Error() string {
	return e.procs + " spun past MaxSpins, so what happens depends on where the steps of the others fall within the spin"
}

// eagerStartError is a start under EagerStart that did something another
// process could see before its first yield point.
type eagerStartError struct {
	proc, what string
	after      bool // found after the start, not within it
}

func (e *eagerStartError) Error() string {
	if e.proc == "" {
		return "a process " + e.what + ", which depends on where the processes started"
	}
	if e.after {
		return e.proc + " " + e.what + ", which depends on where the processes started"
	}
	return e.proc + " " + e.what + " before its first yield point, so what happens depends on where it starts"
}

// lazyPrefix marks a schedule explored without EagerStart after a start moved
// a counter of generated values, so that it replays without it in a test that
// leaves it on.
const lazyPrefix = "lazy:"

// readsPrefix marks a schedule explored with idle loops woken only by a
// change to what their idle tick read, as PartialOrder explores, so that it
// replays under the same rule with or without the option, and a schedule
// without it replays under the other rule.
const readsPrefix = "reads:"

// boundPrefix marks a schedule explored under IterativeBounding with
// PartialOrder by the bound of its pass, as "bound:2:", so that it replays
// with the options that bound leaves, with or without either option.
const boundPrefix = "bound:"

// noChoice is the schedule of a run that made no choice and carries no
// prefix, which would otherwise be the empty string that leaves Replay and
// DETEST_REPLAY unset. It is a word rather than a prefix, since a value that
// ends in a colon cannot be written unquoted in YAML.
const noChoice = "nochoice"

// MaxRuns caps the number of runs an exhaustive exploration performs.
// Under IterativeBounding the runs of fewer preemptions a pass makes again
// are not counted. DETEST_MAX_RUNS overrides n.
func MaxRuns(n int) Option { return func(s *Sim) { s.maxRuns = n } }

// MaxDuration caps the wall-clock time an exhaustive exploration takes. Once
// d has passed, no worker starts another run, and the runs under way finish.
// The first run is always made, so an exploration resumed from a checkpoint
// makes progress however short d is, even when under IterativeBounding it is
// a run made again; a negative d has passed already.
// 0 (the default) means unbounded. DETEST_MAX_DURATION overrides d, as a
// duration such as 10m.
func MaxDuration(d time.Duration) Option { return func(s *Sim) { s.maxDuration = d } }

// Progress logs a line every d of wall-clock time while an exploration
// runs, with the runs made so far, the runs made since the line before, the
// deepest run and, where the summary line would give them, the preemptions
// up to which every run was made and the estimate of the runs left. The
// line goes through t.Log, so it shows as it is written only under go test
// -v or -json. 0 (the default) or a negative d logs nothing until the
// exploration ends. A positive d under a second is raised to one. DETEST_PROGRESS overrides d, as a
// duration such as 10m.
func Progress(d time.Duration) Option { return func(s *Sim) { s.progressEvery = d } }

// defaultShardDepth is how many leading choices pick a schedule's shard.
const defaultShardDepth = 12

// Shard makes this process explore only its share of the schedule tree, so an
// exhaustive exploration can be split across machines. Schedules are assigned
// by hashing their first depth choices: shard index of total explores the
// subtrees whose hash maps to it. Runs shorter than depth are explored by
// every shard. Under ExploreAfter the choices are counted from its state. Each shard reports its own run count; a violation is found by
// the shard owning its subtree. Under Random, the shards split the runs
// instead (see Random). DETEST_SHARD=index/total[/depth] sets it from the
// environment.
func Shard(index, total, depth int) Option {
	return func(s *Sim) { s.shardIndex, s.shardTotal, s.shardDepth = index, total, depth }
}

// Workers explores with n workers running in parallel, each in its own
// synctest bubble and subtest. Every finished run reveals the subtrees it did
// not enter, and idle workers take them, so each run is executed once, apart
// from the runs a pass of IterativeBounding makes again. Explore
// calls the declaration function once per worker: state the function shares
// across runs through captured variables is shared across workers too and
// needs synchronization. When Explore starts the exploration over without
// EagerStart (see there), it calls the function once more per worker, in a
// bubble of its own as for another worker. DETEST_WORKERS overrides n.
func Workers(n int) Option { return func(s *Sim) { s.workers = n } }

// Replay makes Explore run the one schedule a violation was reported with
// (the value printed after DETEST_REPLAY=) instead of exploring. One printed
// by an exploration that dropped EagerStart starts with "lazy:" and replays
// without it, and one printed under PartialOrder starts with "reads:" and
// replays its wake rule for idle loops with or without the option. One
// printed by a pass of IterativeBounding under PartialOrder carries
// "bound:" and the pass's number after "reads:", and replays under that
// preemption bound. The schedule of a run that made no choice and carries
// none of these is "nochoice". A regression test pins
// the counterexample of a bug with it: with
// ExpectViolation it fails once the bug is fixed, without it it fails while the
// bug is there. A schedule recorded before the code under test changed
// shape fails the test as stale. DETEST_REPLAY overrides it.
func Replay(schedule string) Option { return func(s *Sim) { s.schedule = schedule } }

// Verbose prints every run's trace.
func Verbose() Option { return func(s *Sim) { s.verbose = true } }

// ObserveSQL calls fn for every SQL statement the database/sql driver
// receives, with the error detest produced for it (nil when executed). Use it
// to measure which statements of a storage layer detest can execute.
func ObserveSQL(fn func(query string, err error)) Option {
	return func(s *Sim) { s.sqlObserver = fn }
}

// ObserveRuns calls fn once for every run the exploration counts, as the run
// ends, and once more, with Reported set, for the run a violation is reported
// with once the exploration has settled on it. The runs shrinking tries and
// the run Prioritized measures its depth on are not counted, and fn does not
// see them. Nor does it see a run PartialOrder stops short because the runs
// beside it explore the rest, which the run count includes, so under
// PartialOrder fn may be called fewer times than the runs counted. A
// violating run reaches fn twice, as it was found and as it is
// reported, which shrinking may have changed; a replayed schedule that
// violates reaches it twice unchanged. When the exploration starts over
// without EagerStart, the runs made before it did reach fn too.
//
// The calls for the runs counted are made inside the run's synctest bubble,
// so time in fn is the bubble's fake clock, and under Workers they are made
// from the workers concurrently. Every run keeps its trace while fn is set,
// as under Verbose, which slows the exploration down. detest keeps nothing
// fn is given, so an fn that holds every RunInfo grows with the runs.
func ObserveRuns(fn func(RunInfo)) Option {
	return func(s *Sim) { s.runObserver = fn }
}

// RunInfo is what ObserveRuns tells of a run.
type RunInfo struct {
	// Schedule is the run's schedule, which Replay takes to make the run
	// again under the options it was explored with.
	Schedule string
	// Trace is the run's trace, as a violation's report prints it.
	Trace []TraceStep
	// Err is the violation the run ended with, nil when it ended without one.
	Err error
	// Reported marks the run the violation is reported with.
	Reported bool
}

// TraceStep is one line of a run's trace.
type TraceStep struct {
	// Proc names the process, such as "worker#1", or is "-" for detest.
	Proc string
	// Op says what the process did. Its wording is for people to read and
	// may change between versions.
	Op string
	// Loc is the file and line in the code under test, empty when the
	// operation has none.
	Loc string
}

// Sim is the simulated world of one run: its simulated resources, process
// types, seeds and invariants.
type Sim struct {
	t                *testing.T
	maxFailures      int
	maxRedeliveries  int
	maxCrashes       int
	maxLostCommits   int
	maxStalls        int
	stallFor         time.Duration
	maxPreemptions   int
	maxIdleTicks     int
	maxSpins         int
	boundPreemptions bool
	eagerStart       bool
	lazy             string // why EagerStart was dropped (see withoutEagerStart)
	unreduced        string // why PartialOrder was dropped (see withoutPartialOrder)
	partialOrder     bool
	depObserve       func(r *run, v *violation) // tests: sees each run and its verdict
	// exploreAll makes the exploration go on past violations, shrinking
	// none, so that tests can compare everything two explorations reach.
	exploreAll  bool
	maxRuns     int
	idleByReads bool // idle loops are woken by what their tick read (see idleOn)
	// passBound is the preemption bound the runs apply instead of
	// MaxPreemptions when passBounded, which is the level of the pass under
	// IterativeBounding with PartialOrder, or the bound a replayed schedule
	// was found under.
	passBound   int
	passBounded bool
	maxDuration time.Duration
	// progressEvery is how often a progress line is logged (see Progress).
	progressEvery time.Duration
	verbose       bool
	sqlObserver   func(query string, err error)
	runObserver   func(RunInfo)
	shardIndex    int
	shardTotal    int
	shardDepth    int
	workers       int
	strategy      strategy
	frontier      *frontier // shared with the other workers, when Workers splits the exploration
	worker        int

	dbs       []*DB
	queues    []*Queue
	externals []*External
	locks     []waitable
	types     []*procType
	seeds     []func()
	schedule  string // the schedule Replay pinned, replayed instead of exploring
	always    []func(st *State) error
	sometimes []sometimes
	atQuiesce []func(st *State) error
	sqlDBs    []*sql.DB
	sqlPools  []*sqlPool
	// poolGiven counts the sessions given back to capped pools, which ends
	// a run's wait for pool waits on the clock (see run.poolStuck).
	poolGiven atomic.Int64
	expect    *string // ExpectViolation
	// exploreAfter is the state ExploreAfter explores from.
	exploreAfter func(st *State) bool

	frozen   bool            // the declaration function returned
	progress *workerProgress // bumped on every scheduler step, read by the stall watchdog

	run *run // current run
	// live is run for Current, which goroutines adopted from an ended run
	// call while the scheduler starts the next one.
	live atomic.Pointer[run]

	// stale maps the adopted goroutines still alive after their run ended to
	// their processes (see run.retire).
	staleMu sync.Mutex
	stale   map[string]*Proc
	// staleN is len(stale), read without staleMu by Current while a seed
	// runs, which looks a goroutine up only when some is retired.
	staleN atomic.Int32
	// hb carries happens-before from processes to the scheduler (see leave).
	hb atomic.Uint64
	// calls counts the calls into detest that returned to the code under
	// test, which an eager start must not make (see startEager).
	calls atomic.Uint64
	// lingerN counts the processes detest started among stale, whose
	// goroutines would otherwise take Current's fast path in a later run.
	lingerN atomic.Int32
	// schedGid is the goroutine that runs the seeds and the scheduler, whose
	// calls into detest belong to no process.
	schedGid string
	// schedEntry is the function at the bottom of that goroutine's stack,
	// which tells it apart from others without reading the goroutine id.
	schedEntry uintptr
	// ended is a run that is over, which goroutines of earlier runs turned
	// away before they were ever known are given as theirs.
	ended *run
	// em is held by whoever runs in the simulated databases' engine, so that
	// a goroutine running a statement on a transaction it shares with its
	// process (see sqlConn.runShared) does not run alongside the process the
	// scheduler resumed. Everything else in detest runs one goroutine at a
	// time by the scheduler's design and needs no lock.
	em sync.Mutex
	// emHolder is the process holding em, nil while none or a goroutine
	// that is no process does, so that a call that does not resolve its
	// process can tell whether its caller holds it already (see enterAny).
	emHolder atomic.Pointer[Proc]
	// epoch counts the times synctest.Wait returned, so that the goroutines
	// that ran between two of them, and only those, share one (see
	// recordShared).
	epoch atomic.Int64
}

func newSimDefaults() *Sim {
	return &Sim{maxFailures: 1, maxRedeliveries: 1, maxRuns: 1000000, maxIdleTicks: 3, maxSpins: 100, eagerStart: true}
}

func newSim(t *testing.T, opts ...Option) *Sim {
	t.Helper()
	s := newSimDefaults()
	s.t = t
	for _, o := range opts {
		o(s)
	}
	if env := os.Getenv("DETEST_SHARD"); env != "" {
		var idx, total, depth int
		depth = defaultShardDepth
		if n, _ := fmt.Sscanf(env, "%d/%d/%d", &idx, &total, &depth); n < 2 {
			t.Fatalf("detest: bad DETEST_SHARD %q, want index/total[/depth]", env)
		}
		s.shardIndex, s.shardTotal, s.shardDepth = idx, total, depth
	}
	if s.shardTotal > 1 {
		// Each machine would decide on its own whether to start over without
		// eager starts, and the shards of the two trees would not add up to
		// either.
		s.eagerStart = false
	}
	return s
}

// Seed registers a function that populates simulated resources at the start
// of every run.
func (s *Sim) Seed(fn func()) { s.declare("Seed"); s.seeds = append(s.seeds, fn) }

// Sometimes declares a condition that must hold in at least one run: fn is
// checked after every step, as an Always invariant is, and Explore fails the
// test when it held in none. An exploration that never gets where a bug
// would be passes for nothing; Sometimes is how a test says where it expects
// to get, such as both processes holding a reservation at once.
//
// An exploration that stopped early (MaxRuns, MaxDuration, a violation) or explored one
// shard of a split may not have reached the condition yet, so it only logs
// the conditions it has not seen hold.
func (s *Sim) Sometimes(name string, fn func(st *State) bool) {
	s.declare("Sometimes")
	s.sometimes = append(s.sometimes, sometimes{name: name, fn: fn})
}

type sometimes struct {
	name    string
	fn      func(st *State) bool
	reached bool // by this worker; the frontier knows about all of them
}

// Always registers an invariant checked after every commit and every process
// completion. s.Prev() is the state at the previous check.
func (s *Sim) Always(fn func(st *State) error) {
	s.declare("Always")
	s.always = append(s.always, fn)
}

// AtQuiescence registers an invariant checked when a run ends: every process
// finished, every queue drained, every loop and manual budget spent.
func (s *Sim) AtQuiescence(fn func(st *State) error) {
	s.declare("AtQuiescence")
	s.atQuiesce = append(s.atQuiesce, fn)
}

// ExploreAfter makes every run follow one fixed schedule until fn holds, and
// explores only from the state it holds in. Use it when the race under test
// needs a state that takes many steps to reach, such as a job dispatched and
// its completion event delivered twice, and the interleavings before that
// state are not what the test is about. The code under test leads to the
// state, so it is the one production would leave, where a Seed would have
// to write it by hand.
//
// Until fn holds, every choice takes its first option, a step the first
// that is no crash, stall or loss, and spends no preemption. No run branches
// there, so the exploration starts from the state fn holds in, and under
// PartialOrder that state is the root of the reduction. Invariants and
// Sometimes are checked along the way as in any run, and the choices stay in
// the schedule a violation is reported with, so that it replays as any.
// fn is checked on the state before every step, the one the seeds leave
// included.
//
// A run that ends before fn holds explored nothing, and fails the test. The
// report says that the interleavings before fn held were not explored.
func (s *Sim) ExploreAfter(fn func(st *State) bool) {
	s.declare("ExploreAfter")
	if s.exploreAfter != nil {
		panic("detest: Sim.ExploreAfter called twice")
	}
	s.exploreAfter = fn
}

// ExpectViolation declares that the exploration must find a violation whose
// message contains substr. Explore then fails the test when it finds none or a
// different one. Use it to pin a known bug, such as the code before a fix.
func (s *Sim) ExpectViolation(substr string) { s.declare("ExpectViolation"); s.expect = &substr }

// Now returns the simulated clock of the current run.
func (s *Sim) Now() int64 { return s.run.clock }

// enter takes the engine mutex for p, or for a goroutine that is no process
// when p is nil, and returns the function that gives it back. p gives it up
// while it is parked (see Proc.wait), so it must be the process of the
// calling goroutine. A p that holds it already, such as one inside an
// external call's effect, keeps it.
func (s *Sim) enter(p *Proc) func() {
	if p != nil && p.inSim {
		return func() {}
	}
	s.em.Lock()
	if p == nil {
		return s.em.Unlock
	}
	p.inSim = true
	s.emHolder.Store(p)
	return func() {
		if p.inSim {
			p.inSim = false
			s.emHolder.Store(nil)
			s.em.Unlock()
		}
	}
}

// enterAny is enter for an entry point that does not resolve its caller,
// such as SeedRowNow, which a fake may call from inside an external call's
// effect, whose process holds the mutex already.
func (s *Sim) enterAny() func() {
	if h := s.emHolder.Load(); h != nil && h.isCaller() {
		return func() {}
	}
	return s.enter(nil)
}

// declare panics when a declaration method is called after the declaration
// function returned: the exploration has started and would ignore it.
func (s *Sim) declare(what string) {
	if s.frozen {
		panic(fmt.Sprintf("detest: Sim.%s called after the declaration function returned", what))
	}
}

// result is the outcome of an exploration.
type result struct {
	Violated bool
	Kind     string
	Err      error
	Runs     int
	// CutRuns are the runs cut at MaxIdleTicks, the ones before a checkpoint
	// included.
	CutRuns  int
	MaxDepth int
	Complete bool
	Shard    string // "index/total" when DETEST_SHARD or Shard splits the exploration across machines
	strategy strategy
	eager    bool   // EagerStart applied
	lazy     string // why EagerStart was dropped, if it was
	partial  bool   // PartialOrder applied
	after    bool   // ExploreAfter applied
	Workers  int
	Replay   bool // one schedule replayed rather than an exploration
	// unreduced is why PartialOrder was dropped, if it was.
	unreduced string
	// PriorRuns are the runs of the earlier explorations a checkpoint resumes;
	// Checkpoint is the file the rest of the exploration was saved to.
	PriorRuns  int
	Checkpoint string
	// Estimated tells whether the rest of an exploration cut short was
	// estimated. Explored is then the share of the tree the runs made cover
	// by its shape, and Remaining the runs left, 0 while Explored is under
	// minExplored. Under IterativeBounding both are of the pass under way,
	// the one after CompleteLevel, and leave the later passes out.
	Estimated bool
	Explored  float64
	Remaining int
	// Interrupted is the SIGINT or SIGTERM that stopped the exploration.
	Interrupted os.Signal
	// Fatal is a misuse that stopped the exploration, which fails the test
	// rather than being reported as a violation.
	Fatal error
	// CompleteLevel is, under IterativeBounding, the preemptions up to which
	// an exploration cut short made every run, -1 when not every run without
	// one.
	CompleteLevel int
	// Again counts, under IterativeBounding, the runs made again in the
	// pass of a higher level to reach its runs, which Runs leaves out.
	Again int
	steps []step // the trace of the run reported, for ObserveRuns
	// Unreached are the Sometimes conditions no run explored so far met.
	Unreached []string
	// Unsupported are the statements refused with ErrUnsupportedSQL in any
	// run, which an application that does not report the error hides.
	Unsupported []string
	// Shared counts the statements goroutines ran on a transaction they share
	// with their process, each at once, so that its interleaving with other
	// processes was not explored.
	Shared   int64
	Schedule string
	Trace    string
	Elapsed  time.Duration
}

// report formats the outcome for humans, with the statements refused as
// unsupported after it.
func (r *result) report() string {
	var msg strings.Builder
	msg.WriteString(r.outcome())
	if r.lazy != "" {
		fmt.Fprintf(&msg, "\ndetest: explored without EagerStart, as %s; the runs branched on where each process started", r.lazy)
	}
	if r.unreduced != "" {
		fmt.Fprintf(&msg, "\ndetest: explored without PartialOrder, as %s; every interleaving within the bounds was run", r.unreduced)
	}
	if r.Shared > 0 {
		fmt.Fprintf(&msg, "\ndetest: %d statements ran from goroutines sharing a transaction with their process, each at once, without interleaving with other processes", r.Shared)
	}
	if len(r.Unsupported) > 0 {
		msg.WriteString("\ndetest: statements refused as unsupported (ErrUnsupportedSQL), which the application got as an error:")
		for _, u := range r.Unsupported {
			msg.WriteString("\n  " + u)
		}
	}
	return msg.String()
}

func (r *result) outcome() string {
	if !r.Violated && r.Replay {
		if r.CutRuns > 0 {
			return fmt.Sprintf("detest: replayed schedule %s without violation, but it was cut at MaxIdleTicks and its invariants at quiescence were not checked", r.Schedule)
		}
		return fmt.Sprintf("detest: replayed schedule %s without violation", r.Schedule)
	}
	if !r.Violated {
		scope, workers := "", ""
		if r.Shard != "" {
			scope = " in shard " + r.Shard
		}
		if r.Workers > 1 {
			workers = fmt.Sprintf(", %d workers", r.Workers)
		}
		runs := fmt.Sprintf("%d runs", r.Runs)
		if r.PriorRuns > 0 {
			runs = fmt.Sprintf("%d runs, %d in all with the ones before the checkpoint,", r.Runs, r.Runs+r.PriorRuns)
		}
		if r.strategy.random {
			workers += ", " + r.strategy.String()
		}
		if r.eager {
			workers += ", EagerStart"
		}
		if r.partial {
			workers += ", PartialOrder (assumes no state shared outside detest)"
		}
		if r.strategy.iterative {
			workers += fmt.Sprintf(", IterativeBounding with %d runs made again", r.Again)
		}
		if r.after {
			workers += ", " + afterNote
		}
		msg := fmt.Sprintf("detest: explored %s%s (max depth %d, complete=%v%s) in %s", runs, scope, r.MaxDepth, r.Complete, workers, r.Elapsed.Round(time.Millisecond))
		if r.strategy.iterative && !r.Complete {
			msg += levelNote(r.CompleteLevel)
		}
		if r.Estimated {
			msg += estimateNote(r.Explored, r.Remaining, r.strategy.iterative, r.CompleteLevel+1)
		}
		if r.CutRuns > 0 {
			msg += fmt.Sprintf("; %d runs cut at MaxIdleTicks", r.CutRuns)
		}
		if r.Checkpoint != "" {
			msg += fmt.Sprintf("; the rest is saved: run again with DETEST_CHECKPOINT=%s to continue", r.Checkpoint)
		}
		if len(r.Unreached) > 0 {
			msg += "; Sometimes not held yet: " + strings.Join(r.Unreached, ", ")
		}
		return msg
	}
	what := fmt.Sprintf("%s violated: %v", r.Kind, r.Err)
	if r.Kind == "panic" {
		what = r.Err.Error()
	}
	choices := 0
	if _, _, _, picks := cutSchedulePrefixes(r.Schedule); picks != "" {
		choices = len(strings.Split(picks, ","))
	}
	seed := ""
	if r.strategy.random && !r.Replay { // a replay draws nothing from the seed
		seed = " of " + r.strategy.String()
	}
	if r.partial {
		// The violation was found under the assumption, and may be the first
		// found only because the reduction took the steps it did.
		seed += ", PartialOrder (assumes no state shared outside detest)"
	}
	if r.after && !r.Replay {
		seed += ", " + afterNote
	}
	return fmt.Sprintf("detest: %s\nrun %d%s, schedule (%d choices): DETEST_REPLAY=%s\n%s",
		what, r.Runs, seed, choices, r.Schedule, r.Trace)
}

// estimateNote is the estimate of the runs left (see frontier.remaining) as
// the summary and progress lines give it, under IterativeBounding the runs
// left in the pass of level pass, the one under way.
func estimateNote(explored float64, left int, iterative bool, pass int) string {
	in, of := "", ""
	if iterative {
		in = " in the pass of " + preemptions(pass)
		of = " of it"
	}
	if explored < minExplored {
		return fmt.Sprintf("; too early to estimate the runs left%s, under %.0f%%%s explored by the tree's shape", in, minExplored*100, of)
	}
	return fmt.Sprintf("; roughly %d runs left%s, about %.0f%%%s explored by the tree's shape", left, in, explored*100, of)
}

func preemptions(n int) string {
	if n == 1 {
		return "1 preemption"
	}
	return fmt.Sprintf("%d preemptions", n)
}

// levelNote is, under IterativeBounding, the preemptions up to which every
// run was made, as the summary and progress lines give it.
func levelNote(level int) string {
	switch {
	case level < 0:
		return "; not every run without a preemption explored yet"
	default:
		return "; every run of up to " + preemptions(level) + " explored"
	}
}

// afterNote says in the report what ExploreAfter left out.
const afterNote = "ExploreAfter (interleavings before its state not explored)"

// refuse records a statement refused as unsupported, for the report.
func (s *Sim) refuse(err *ErrUnsupportedSQL) {
	// A statement the declaration runs is refused before any run exists.
	if s.frontier != nil && (s.run == nil || !s.run.measuring) {
		s.frontier.refuse(err.Error())
	}
}

// countShared counts a statement run at once on a shared transaction, for
// the report.
func (s *Sim) countShared(r *run) {
	if s.frontier != nil && !r.measuring {
		s.frontier.shared.Add(1)
	}
}

// check runs the exhaustive exploration. DETEST_REPLAY or Replay replays
// one schedule instead.
func (s *Sim) check() *result {
	start := time.Now()
	if s.partialOrder {
		s.idleByReads = true
	}
	if sched, fromEnv := replaySchedule(s.schedule); sched != "" {
		lazy, reads, bound, rest := cutSchedulePrefixes(sched)
		sched = rest
		if lazy && s.lazy == "" {
			s.eagerStart, s.lazy = false, "the schedule replayed was explored without it"
		}
		s.idleByReads = reads
		if bound >= 0 {
			s.passBound, s.passBounded = bound, true
		}
		var prefix []choice
		for f := range strings.SplitSeq(sched, ",") {
			if sched == "" {
				break // a prefix alone, a run that made no choice
			}
			v, err := strconv.Atoi(strings.TrimSpace(f))
			if err != nil {
				s.t.Fatalf("detest: bad schedule %q: %v", sched, err)
			}
			prefix = append(prefix, choice{picked: v, replay: true})
		}
		r := s.newRun(prefix)
		r.tracing = true
		v := r.execute()
		if fromEnv || s.verbose {
			// A schedule pinned in a test reports its trace only on a violation.
			fmt.Fprintf(os.Stderr, "--- replay\n%s\n", r.traceString())
		}
		if v != nil && v.kind == "fatal" {
			return &result{Runs: 1, Fatal: v.err}
		}
		s.observeRun(r, v)
		res := s.makeResult(r, v, 1, len(r.choices), true, start)
		res.Replay = true
		if r.cut {
			res.CutRuns = 1
		}
		return res
	}
	f := s.frontier
	if f == nil {
		// A lone exploration, as the package's own tests start one; Explore
		// always passes the frontier it saves and resumes.
		f = newFrontier(1, s.maxRuns)
		f.random, f.iterative = s.strategy.random, s.strategy.iterative
		f.exploreAll = s.exploreAll
		f.partial = s.partialOrder
		s.frontier = f
		res := f.merge([]*result{s.checkShared(f, 0)}, 1)
		if spun, ok := errors.AsType[*spinOutError](res.Fatal); ok {
			// Explore starts over in a new bubble, as a declaration may
			// differ by option; this lone exploration has its declaration
			// made, and the reduction's state lives in the frontier.
			s.partialOrder, s.unreduced, s.idleByReads = false, spun.Error(), false
			s.frontier = nil
			return s.check()
		}
		return res
	}
	return s.checkShared(f, s.worker)
}

func (s *Sim) printRun(n int, r *run) {
	fmt.Fprintf(os.Stderr, "--- run %d\n%s\n", n, r.traceString())
}

// retrace runs a violating schedule again with the trace kept, which exploring
// runs skip unless Verbose or ObserveRuns is set. The run is deterministic, so it violates again; if it does not,
// the original violation is reported with the code's nondeterminism noted.
// shrink looks for a simpler schedule with the same violation, so that the
// one reported is easier to read. It goes through the choices in order and
// tries the default option where the run took another, keeping the other
// picks, and adopts the change when the run still breaks the same way. The
// default is the first option, or under IterativeBounding without
// PartialOrder the first that preempts nothing, so that shrinking spends no
// preemption the exploration avoided. Before the state ExploreAfter waits
// for it is the pick, which shrinking keeps. Under PartialOrder a pass's bound,
// which the shrinking runs apply too, keeps them within its level. The result departs from the default schedule at fewer choices,
// and the search costs one run per choice it tries.
func (s *Sim) shrink(r *run, v *violation) (*run, *violation) {
	for i := 0; i < len(r.choices); i++ {
		def := r.choices[i].free
		if r.choices[i].picked == def {
			continue
		}
		prefix := make([]choice, len(r.choices))
		for j, c := range r.choices {
			prefix[j] = choice{picked: c.picked, replay: true}
		}
		prefix[i].picked = def
		cr := s.newRun(prefix)
		cv := cr.execute()
		if cv != nil && cv.same(v) {
			r, v = cr, cv
		}
	}
	return r, v
}

func (s *Sim) retrace(r *run, v *violation) (*run, *violation) {
	rr := s.newRun(append([]choice(nil), r.choices...))
	rr.tracing = true
	if rv := rr.execute(); rv != nil {
		return rr, rv
	}
	rr.note(nil, "(the schedule did not violate again when rerun to record this trace: the code under test is nondeterministic)")
	return rr, v
}

// ownsPrefix reports whether the subtree under the first shardDepth choices
// of prefix belongs to this shard. The caller passes the choices from
// ExploreAfter's state on, which every subtree shares the ones before.
func (s *Sim) ownsPrefix(prefix []choice) bool {
	// FNV-1a over the picks, which like the shard count are small and
	// non-negative, so the conversions cannot overflow.
	h := uint32(2166136261)
	for _, c := range prefix[:s.shardDepth] {
		h ^= uint32(c.picked) //nolint:gosec
		h *= 16777619
	}
	return int(h%uint32(s.shardTotal)) == s.shardIndex //nolint:gosec
}

func (s *Sim) makeResult(r *run, v *violation, runs, depth int, complete bool, start time.Time) *result {
	res := &result{Runs: runs, MaxDepth: depth, Complete: complete, Elapsed: time.Since(start),
		Schedule: s.scheduleOf(r), Trace: r.traceString(), steps: r.trace}
	if v != nil {
		res.Violated, res.Kind, res.Err = true, v.kind, v.err
	}
	return res
}

// scheduleOf returns the schedule r took, in the form Replay takes.
func (s *Sim) scheduleOf(r *run) string {
	var sched []string
	for _, c := range r.choices {
		sched = append(sched, strconv.Itoa(c.picked))
	}
	schedule := strings.Join(sched, ",")
	if r.passBounded {
		schedule = boundPrefix + strconv.Itoa(r.passBound) + ":" + schedule
	}
	if s.idleByReads {
		schedule = readsPrefix + schedule
	}
	if s.lazy != "" {
		schedule = lazyPrefix + schedule
	}
	if schedule == "" {
		schedule = noChoice
	}
	return schedule
}

// observeRun calls the function ObserveRuns set, if any, with r and how it ended.
func (s *Sim) observeRun(r *run, v *violation) {
	if s.runObserver == nil {
		return
	}
	ri := RunInfo{Schedule: s.scheduleOf(r), Trace: traceSteps(r.trace)}
	if v != nil {
		ri.Err = v.err
	}
	s.runObserver(ri)
}

func traceSteps(trace []step) []TraceStep {
	steps := make([]TraceStep, len(trace))
	for i, st := range trace {
		steps[i] = TraceStep{Proc: st.proc, Op: st.op, Loc: st.loc}
	}
	return steps
}

// cutSchedulePrefixes splits a schedule into the prefixes it carries and its
// choices. bound is the preemption bound a "bound:" prefix names, -1 when
// there is none.
func cutSchedulePrefixes(sched string) (lazy, reads bool, bound int, rest string) {
	bound = -1
	for {
		switch {
		case strings.HasPrefix(sched, lazyPrefix):
			lazy, sched = true, sched[len(lazyPrefix):]
		case strings.HasPrefix(sched, readsPrefix):
			reads, sched = true, sched[len(readsPrefix):]
		case strings.HasPrefix(sched, boundPrefix):
			n, after, ok := strings.Cut(sched[len(boundPrefix):], ":")
			k, err := strconv.Atoi(n)
			if !ok || err != nil || k < 0 {
				return lazy, reads, bound, sched // a bad schedule, reported as one
			}
			bound, sched = k, after
		case sched == noChoice:
			return lazy, reads, bound, ""
		default:
			return lazy, reads, bound, sched
		}
	}
}
