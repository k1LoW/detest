# Troubleshooting the harness

Problems with the simulation itself, as opposed to violations in the code under test. Fix the harness; never loosen the invariant or rewrite production SQL in the test to make a run pass.

## `detest: unsupported SQL (...)`

detest refuses SQL it cannot run with the server's exact semantics, instead of approximating. The README of the module lists what is unsupported.

- **During schema load.** The statement is in a migration. If it is plain DDL for tables the flow uses, load the schema another way (a dump, `ddl.From`, or the affected tables hand-written; see `wiring.md`), and consider reporting it upstream. Statements that declare nothing relevant are normally ignored already.
- **In the code under test.** The flow uses a form detest does not model (system catalogs, recursive CTEs, `RIGHT`/`FULL` joins, `COPY`, `BEGIN` sent as SQL, a case-insensitive collation on MySQL, ...). Tell the user which statement and where. The options are to explore another flow, to drive a lower layer that avoids the statement if that still covers the hazard, or, with the user's agreement, to change the production code. Do not substitute a different statement in the test: the result would describe code that does not run in production.
- **MySQL `_ci` collations.** detest compares strings exactly and refuses the statements whose outcome depends on how a case-insensitive column compares. If the production server's default collation really is a `_bin` one, pass `mysql.Collation("utf8mb4_bin")`. Otherwise do not change the collation on your own, since that runs the code under other semantics than production's. Ask the user, and change it only with their explicit agreement:
  - name the columns to declare `COLLATE utf8mb4_bin` in the test's copy of the schema, never in the production schema, and change only those;
  - give the reason the scenario's outcome cannot differ under every operation the flow performs on those columns, namely comparisons with stored values and with query literals and parameters, ordering, grouping and uniqueness. A seeded `Alice` queried as `alice`, or an `ORDER BY` or `LIMIT` over the column, can differ, and then the refusal stands;
  - state what this leaves unchecked, such as two owners `Alice` and `alice` colliding on the unique index in production.

  Without agreement the refusal stands. Say which flows cannot be checked, and offer a target that does not touch the column. In the report, list an agreed override under what the result does not cover.
- **ORM auto-migration or startup queries** (`AutoMigrate`, version checks, pings). Skip them in the test (`DisableAutomaticPing`, `SkipInitializeWithVersion`, schema from files).

`detest.CheckSQL(server, query)` checks a statement in isolation, refusing the functions and operators detest does not know wherever they stand in a `SELECT`, `INSERT`, `UPDATE` or `DELETE`; a case decided by the schema or the values passes it and fails in the run, as does an expression in a `CHECK` or a generated column, which the write that evaluates it refuses. A default detest cannot evaluate passes both, and a write that leaves the column out stores the `Unknown` marker unless the table's own schema reads the column. `ObserveSQL` lists every statement a flow sends.

## `detest: no scheduling progress for 30s ... Goroutines blocked in the bubble`

A process is blocked on something detest does not see. The stacks printed show where.

- `sync.Mutex`/`sync.RWMutex` held across a database call. Inject `s.Mutex`/`s.RWMutex`.
- Real network I/O: an HTTP client with the default transport, a Redis or cloud SDK client. Replace it with `External.Transport`, a fake, or `store.Ignore` for tables.
- Objects created outside the declaration function (pools, channels, timers). Create them inside.
- A connection pool limit (`db.SetMaxOpenConns(1)` copied from production) with a transaction open while another statement waits for a connection.
- The message names database/sql's locks. A process runs a statement on its `*sql.Tx` while goroutines it started use the same transaction. With GORM, wire it through `gormpool`, and with sqlc or sqlx code that begins its transactions through an interface, through `sqlcdbtx` or `sqlxext` (see `wiring.md`), which removes the stall. Otherwise let one goroutine use the transaction at a time, such as the process only after its goroutines finished.

`DETEST_STALL=5s` shortens the wait while debugging; `DETEST_DEBUG=1` prints scheduler events.

## `process X is blocked on a channel or WaitGroup that nothing left running can release`

The code waits for something that only happens outside the simulation, or for a goroutine it started that never calls into detest and never returns. Replace the background machinery with `Loop`/`OnMessage`, or drive a synchronous entry point.

## `the simulation is nondeterministic`

Replaying the same choices produced different operations. Look for:

- map iteration deciding the order or set of statements. In the harness's own code, iterate sorted keys. In production code, do not sort it for the test: the order varies in production too and may be the bug itself, such as rows locked in map order deadlocking, so a sorted test path would hide it. Report it to the user as a finding, propose sorting in the production code, or stop as for a fidelity blocker;
- `math/rand` or random IDs deciding control flow (not just values);
- random IDs ordering rows that tie on what a query sorts by. detest returns tied rows in the order of their primary key, so a key a process or a `Seed` draws from `crypto/rand`, such as `uuid.New()`, decides which row the code handles first, and with it the order of its statements, while a replayed prefix draws other keys. A sweeper reading requests queued in one transaction `ORDER BY created_at` and starting a goroutine per request is the usual shape. The order of tied rows is unspecified in production too, so the code is not wrong for it. Under `Random` and `Prioritized` the message may never show, as only their shallow choices are checked, and it shows within seconds once explored depth first. Make every run draw the same IDs:
  - when the code takes its ID generator from outside, such as a `func() uuid.UUID` field or an interface, give it one the harness controls, made in the declaration function and reset in a `Seed`. This works with `Workers`;
  - otherwise call `cryptotest.SetGlobalRandom(t, seed)` from `testing/cryptotest` in the first `Seed`, since seeds run in the order they were declared, with the declaration function's `t`, which restarts `crypto/rand` at every run. It replaces the randomness of the whole test binary, so it panics in a test that calls `t.Parallel` or under a parent that does, and with `Workers` above one the workers draw from one stream and still differ, so run the test with one worker and `DETEST_WORKERS` unset. The variable overrides a `Workers` the test passes, so run such a test apart from the suite command, which sets it for every test.

  Either way, processes that draw during a run take their IDs in the order they run, which is state outside detest whose value depends on that order, so leave `PartialOrder` off for such a test. Do not add a column to the production query's `ORDER BY` for the test. Whether the order of tied rows matters is the user's to decide, and if it does, it is a finding;
- caches, `sync.Once`, package-level variables surviving from one run to the next. The declaration function runs once per worker, so building them there is not enough. Clear or rebuild them in a `Seed`, rebuilding the service there when its cache cannot be cleared;
- goroutines the code starts that sleep before their first call into detest and outlive the run that started them;
- Go state shared across workers (with `Workers(n)`, the declaration function runs once per worker; avoid package-level state).

## `SetMaxOpenConns was called on a pool of ... while the processes ran`

A process changed the limits of a `database/sql` pool (`SetMaxOpenConns`, `SetMaxIdleConns`) while the run was under way. detest enforces a pool's cap itself, so that which waiting process gets a connection is a scheduler choice, and a limit changed mid-run would leave the waits to database/sql, which picks the waiter at random. Set the limits in the declaration function or in a seed.

## `goroutines detest did not know took connections of a capped pool at once outside a statement`

Goroutines that a process started took connections of a capped pool with `db.Conn` or `Ping` as their first call into detest, in the same step. Such a take tells them apart only by the order the Go runtime ran them in, so detest cannot name them in a way a replay repeats. Let each goroutine run a statement on the pool first, such as one that differs by its arguments, or start the workers from processes of their own (`s.Manual`, `p.Spawn`).

## `a goroutine detest did not know prepared a statement on a pool`

A goroutine that a process started prepared a statement on a capped pool as its first call into detest, as GORM with `PrepareStmt: true` does in a worker. database/sql would make it wait for a connection there, while GORM holds a lock of its own, and detest cannot take the goroutine in at that point. Run a statement on the pool from the goroutine first, prepare the statement in the process, start the workers from processes of their own, or leave `PrepareStmt` off in the test.

## `waits for ... held by its own open transaction`

A process opened a transaction and then, while it is open, used the pool (`db` rather than `tx`) or called another service that touches the same rows. In production this hangs until a lock timeout. It is usually a real finding; report it as one.

## `closing a cycle of waits ...`, `blocked forever on a lock`, `blocked forever waiting for a connection`

These are progress violations, deadlocks the database cannot detect (through mutexes, a process blocked by a lock nobody will release, or processes holding every connection of a capped pool while they wait for one more). Real findings unless the harness created the mutex wrongly.

A wait for a connection, like a wait on a channel, is reported only once the clock has run as far as detest waits for anything outside it (24 hours of the bubble's clock), as a goroutine detest does not see may give the connection back on a timer. A goroutine that ticks meanwhile, such as a heartbeat or a metrics loop, runs every tick of that time, so the report takes minutes. Stop such a goroutine in the test, or bound it with the process's context and a deadline.

## `took N steps without changing committed state while nothing else could run`, `gave way to ... N times with no change to committed state`

A process kept stepping, through `p.Step`, a mutex or a query, without a commit or an enqueue, while every other process was done or blocked, or kept giving way to processes that changed nothing either until no other process could run. It is usually a busy-wait whose condition only a process that cannot run any more would make true, or two processes each waiting for the other, which spin for ever in production too. If the processes do that much real work without committing, such as a long transaction with the others waiting on its locks, raise `detest.MaxSpins`.

## The exploration is too large or slow

The summary line shows `complete=false` or the run takes minutes. With `complete=false` the line also gives a rough estimate of the runs left (`roughly N runs left, about P% explored`), or says it is too early to estimate under 20% explored. When the estimate is within a few times the runs made, resuming from a checkpoint or a higher `MaxRuns` finishes it. Under `IterativeBounding` the estimate is of the pass under way (`runs left in the pass of K preemptions`), and the passes of more preemptions up to `MaxPreemptions` come after it, each usually many times larger than the one before. When it is orders of magnitude more, or too early, cut the scenario down first.

- Fewer actors (two), fewer runs per actor (one), fewer seeded rows.
- `store.Ignore(...)` for tables nothing in the flow reads back (see `wiring.md` for the conditions).
- `detest.MaxPreemptions(2)`, since most races need few context switches.
- `detest.When(...)` on loops so idle ticks do not branch.
- `s.ExploreAfter(...)` when the race needs a state many steps in, such as a job dispatched and its event queued twice, and the orders of the steps before it are not what the test is about. Say in the report that the interleavings before that state were not explored.
- `DETEST_WORKERS=$(getconf _NPROCESSORS_ONLN)` and `GOGC=400`, with `-p 1` so that explorations of different packages do not compete for the cores.
- For long explorations, `MaxDuration` with `DETEST_CHECKPOINT=<file>` to resume across runs, or `DETEST_SHARD` across CI jobs. Add `DETEST_PROGRESS=10m` and run with `-v`, so that the log tells, while the exploration runs, how many runs it has made, at what rate and, under `IterativeBounding`, which pass it is in. A rate that falls to a few runs a minute, or a pass that does not end, is a reason to stop and cut the scenario down rather than wait for the end.
- When the scenario cannot be cut down and a depth-first exploration capped by `MaxRuns` would only vary its last choices, `detest.IterativeBounding()` makes the runs in order of the preemptions they spend, so a race between the first steps is tried among the runs with one preemption, and the summary line says up to how many preemptions every run was made. It is still exhaustive within that number, and a checkpoint resumes it. Otherwise `detest.Prioritized(seed, 2)` or `(seed, 3)` with `MaxRuns` or `MaxDuration` draws runs over the whole tree instead. It runs each actor on and switches at a few random steps, as PCT does, which is the shape most races need. `detest.Random(seed)` switches at almost every step, which suits only a bug that needs the actors to alternate closely. Neither completes, so use them after the smaller scenario has passed completely, not instead of it, and ask the user before switching.

Report an incomplete exploration as incomplete, with the run count and the bounds.

## `Sometimes not held`

No run reached the situation. Either the scenario cannot produce it (wrong seed data, an actor that exits early on an error you are not recording, a `When` that never holds), or the bug's precondition is impossible in this code. Find out which before reporting a pass.

## The process returned an error but nothing failed

detest only notes a process's error in the trace. Record errors that should not happen and check them in an invariant.

## `go: requires go >= 1.26`

detest needs Go 1.26. Raising the module's `go` line is the user's decision; if they decline, detest cannot run in this module.
