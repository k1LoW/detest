package detest

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/detest/db/mysql"
	"github.com/k1LoW/detest/db/postgres"
)

// observeDependence hands each run's trace to fn, under PartialOrder.
func observeDependence(fn func(events []*depEvent)) Option {
	return func(s *Sim) {
		s.partialOrder = true
		s.depObserve = func(r *run, _ *violation) { fn(r.dep().events) }
	}
}

// firstTrace explores model under PartialOrder and returns the trace of its
// first run, the one taking the first option at every choice.
func firstTrace(t *testing.T, model func(t *testing.T, s *Sim), opts ...Option) []*depEvent {
	t.Helper()
	var first []*depEvent
	opts = append(opts, observeDependence(func(events []*depEvent) {
		if first == nil {
			first = events
		}
	}))
	res, _ := exploreBubble(t, model, opts, nil, 0)
	if res.Fatal != nil {
		t.Fatal(res.Fatal)
	}
	if first == nil {
		t.Fatal("no run was traced")
	}
	return first
}

// stepsOf returns the resources of the steps of the named process, in order,
// each as its sorted "res=r" and "res=w" entries joined by spaces.
func stepsOf(events []*depEvent, proc string) []string {
	var out []string
	for _, e := range events {
		if e.proc == proc && e.kind == "resume" {
			out = append(out, strings.Join(e.depSorted(), " "))
		}
	}
	return out
}

func hasStep(steps []string, want ...string) bool {
	for _, s := range steps {
		ok := true
		for _, w := range want {
			if !strings.Contains(s, w) {
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// A statement whose WHERE pins the primary key touches that row; one by a
// predicate touches the table; a subquery reads everything.
func TestDependenceRowsAndTables(t *testing.T) {
	t.Parallel()
	events := firstTrace(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE t (id int PRIMARY KEY, v int)`)
		mustExec(t, db, `CREATE TABLE u (id int PRIMARY KEY, n int)`)
		s.Seed(func() {
			mustExec(t, db, `INSERT INTO t VALUES (1, 0), (2, 0)`)
			mustExec(t, db, `INSERT INTO u VALUES (1, 0)`)
		})
		s.Manual("a", 1, func(p *Proc) error {
			var v int
			if err := db.QueryRowContext(p.Context(), `SELECT v FROM t WHERE id = $1`, 1).Scan(&v); err != nil {
				return err
			}
			if _, err := db.ExecContext(p.Context(), `UPDATE t SET v = v + 1 WHERE id = 2`); err != nil {
				return err
			}
			if _, err := db.ExecContext(p.Context(), `UPDATE t SET v = 0 WHERE v > 5`); err != nil {
				return err
			}
			_, err := db.ExecContext(p.Context(), `UPDATE u SET n = (SELECT count(*) FROM t) WHERE id = 1`)
			return err
		})
	})
	a := stepsOf(events, "a#1")
	for _, want := range [][]string{
		{"db:app:public.t#1=r"},
		{"db:app:public.t#2=w"},
		{"db:app:public.t=w"},
		{"*=r", "db:app:public.u#1=w"},
	} {
		if !hasStep(a, want...) {
			t.Errorf("no step of a touches %v; steps:\n  %s", want, strings.Join(a, "\n  "))
		}
	}
	if hasStep(a, "db:app:public.t=r") {
		t.Errorf("the point read touched the whole table; steps:\n  %s", strings.Join(a, "\n  "))
	}
	if n := 0; true {
		for _, st := range a {
			if strings.Contains(st, "*=r") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("want only the subquery to read everything, got %d steps; steps:\n  %s", n, strings.Join(a, "\n  "))
		}
	}
}

// A locking read and the lock it waits for are writes of the row, every
// wait touches "waits", and a commit publishes what the transaction locked.
func lockModel(t *testing.T, s *Sim) {
	db, _ := s.DB("app", postgres.New())
	mustExec(t, db, `CREATE TABLE t (id int PRIMARY KEY, v int)`)
	s.Seed(func() { mustExec(t, db, `INSERT INTO t VALUES (1, 0)`) })
	for _, name := range []string{"a", "b"} {
		s.Manual(name, 1, func(p *Proc) error {
			tx, err := db.BeginTx(p.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(p.Context(), `SELECT v FROM t WHERE id = 1 FOR UPDATE`); err != nil {
				return err
			}
			p.Step("hold")
			return tx.Commit()
		})
	}
}

// allTraces explores model under PartialOrder and returns every run's trace.
func allTraces(t *testing.T, model func(t *testing.T, s *Sim), opts ...Option) [][]*depEvent {
	t.Helper()
	var all [][]*depEvent
	opts = append(opts, observeDependence(func(events []*depEvent) { all = append(all, events) }))
	if res, _ := exploreBubble(t, model, opts, nil, 0); res.Fatal != nil {
		t.Fatal(res.Fatal)
	}
	return all
}

func TestDependenceLocksAndWaits(t *testing.T) {
	t.Parallel()
	events := firstTrace(t, lockModel, MaxPreemptions(1))
	a := stepsOf(events, "a#1")
	if !hasStep(a, "db:app:public.t#1=w") {
		t.Errorf("want a to lock the row:\n   %s", strings.Join(a, "\n   "))
	}
	// a's commit publishes the lock it held.
	commits := 0
	for _, st := range a {
		if strings.Contains(st, "db:app:public.t#1=w") {
			commits++
		}
	}
	if commits < 2 {
		t.Errorf("a's commit did not publish the row:\n   %s", strings.Join(a, "\n   "))
	}
	// In some run b waits for a's lock: the attempt is a write of the row
	// and a wait.
	waited := false
	for _, run := range allTraces(t, lockModel, MaxPreemptions(1)) {
		if hasStep(stepsOf(run, "b#1"), "db:app:public.t#1=w", "waits=w") {
			waited = true
		}
	}
	if !waited {
		t.Error("no run has b waiting for a's lock with the row and the wait recorded")
	}
}

// Queues, Externals and mutexes are resources; a step touches everything.
func TestDependenceOtherResources(t *testing.T) {
	t.Parallel()
	events := firstTrace(t, func(t *testing.T, s *Sim) {
		q := s.Queue("events")
		ext := s.External("svc")
		mu := s.Mutex("mu")
		s.Manual("a", 1, func(p *Proc) error {
			q.Enqueue(p, Msg{"id": "1"})
			if err := ext.Do(p, "call", func() error { return nil }); err != nil {
				return err
			}
			ext.Observe(p)
			mu.Lock()
			mu.Unlock() //nolint:staticcheck // the lock and the unlock are the steps under test
			p.Step("free")
			return nil
		})
		s.OnMessage("c", q, func(p *Proc, msg Msg) error { return nil })
	})
	a := stepsOf(events, "a#1")
	for _, want := range []string{"queue:events=w", "ext:svc=w", "mutex:mu=w", "*=w"} {
		if !hasStep(a, want) {
			t.Errorf("no step of a touches %s; steps:\n  %s", want, strings.Join(a, "\n  "))
		}
	}
	var deliver *depEvent
	for _, e := range events {
		if e.kind == "deliver" {
			deliver = e
		}
	}
	if deliver == nil || !slices.Contains(deliver.depSorted(), "queue:events=w") || deliver.creator == nil {
		t.Errorf("the delivery is not a step writing the queue, created by the enqueue: %+v", deliver)
	}
}

// The connections of a capped pool are a resource the processes share.
func TestDependenceCappedPool(t *testing.T) {
	t.Parallel()
	model := func(cap int) func(t *testing.T, s *Sim) {
		return func(t *testing.T, s *Sim) {
			db, _ := s.DB("app", postgres.New())
			db.SetMaxOpenConns(cap)
			mustExec(t, db, `CREATE TABLE t (id int PRIMARY KEY)`)
			s.Manual("a", 1, func(p *Proc) error {
				_, err := db.ExecContext(p.Context(), `INSERT INTO t VALUES (1)`)
				return err
			})
		}
	}
	if a := stepsOf(firstTrace(t, model(1)), "a#1"); !hasStep(a, "conn:app:0=w") {
		t.Errorf("a capped pool's connection is not recorded:\n  %s", strings.Join(a, "\n  "))
	}
	if a := stepsOf(firstTrace(t, model(0)), "a#1"); hasStep(a, "conn:app:") {
		t.Errorf("an uncapped pool's connection is recorded:\n  %s", strings.Join(a, "\n  "))
	}
}

// A read whose WHERE spells the primary key otherwise than the column
// stores it names the row the write locks, so PartialOrder orders the two
// and finds the read of the written value that the full search finds. A
// number compared with a MySQL text column matches every text it converts
// to, which is no one row, so the read names the table.
func TestDependencePinsTheStoredKey(t *testing.T) {
	t.Parallel()
	pg := func(s *Sim) *sql.DB { db, _ := s.DB("app", postgres.New()); return db }
	pgNY := func(s *Sim) *sql.DB {
		db, _ := s.DB("app", postgres.New(postgres.TimeZone("America/New_York")))
		return db
	}
	my := func(s *Sim) *sql.DB { db, _ := s.DB("app", mysql.New()); return db }
	for _, tc := range []struct {
		name         string
		db           func(s *Sim) *sql.DB
		schema, seed string
		read, write  string
		readArgs     []any
	}{
		{"postgres timestamptz", pg,
			`CREATE TABLE t (k timestamptz PRIMARY KEY, v int NOT NULL)`, `INSERT INTO t VALUES ('2026-01-01 00:00:00+00', 0)`,
			`SELECT v FROM t WHERE k = '2026-01-01 00:00:00+00'`, `UPDATE t SET v = 1 WHERE k = '2026-01-01T00:00:00Z'`, nil},
		{"postgres uuid", pg,
			`CREATE TABLE t (k uuid PRIMARY KEY, v int NOT NULL)`, `INSERT INTO t VALUES ('0190a0b0-c0d0-7000-8000-00000000000a', 0)`,
			`SELECT v FROM t WHERE k = '0190A0B0-C0D0-7000-8000-00000000000A'`, `UPDATE t SET v = 1 WHERE k = '0190a0b0-c0d0-7000-8000-00000000000a'`, nil},
		{"mysql integer", my,
			`CREATE TABLE t (k int PRIMARY KEY, v int NOT NULL)`, `INSERT INTO t VALUES (1, 0)`,
			`SELECT v FROM t WHERE k = '01'`, `UPDATE t SET v = 1 WHERE k = 1`, nil},
		{"mysql text compared with a number", my,
			`CREATE TABLE t (k varchar(8) COLLATE utf8mb4_bin PRIMARY KEY, v int NOT NULL)`, `INSERT INTO t VALUES ('01', 0)`,
			`SELECT v FROM t WHERE k = 1`, `UPDATE t SET v = 1 WHERE k = '01'`, nil},
		{"postgres timestamp compared with a timestamptz in a gap", pgNY,
			`CREATE TABLE t (k timestamp PRIMARY KEY, v int NOT NULL)`, `INSERT INTO t VALUES ('2024-03-10 02:30', 0), ('2024-03-10 03:30', 0)`,
			`SELECT v FROM t WHERE k = '2024-03-10 07:30+00'::timestamptz`, `UPDATE t SET v = 1 WHERE k = '2024-03-10 02:30'::timestamp`, nil},
		{"mysql text compared with a time", my,
			`CREATE TABLE t (k varchar(32) COLLATE utf8mb4_bin PRIMARY KEY, v int NOT NULL)`, `INSERT INTO t VALUES ('2026-01-01', 0)`,
			`SELECT v FROM t WHERE k = ?`, `UPDATE t SET v = 1 WHERE k = '2026-01-01'`, []any{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			model := func(t *testing.T, s *Sim) {
				db := tc.db(s)
				mustExec(t, db, tc.schema)
				s.Seed(func() { mustExec(t, db, tc.seed) })
				seen := -1
				s.Seed(func() { seen = -1 })
				s.Manual("r", 1, func(p *Proc) error {
					return db.QueryRowContext(p.Context(), tc.read, tc.readArgs...).Scan(&seen)
				})
				s.Manual("w", 1, func(p *Proc) error {
					_, err := db.ExecContext(p.Context(), tc.write)
					return err
				})
				s.AtQuiescence(func(*State) error {
					if seen == 1 {
						return errors.New("saw v=1")
					}
					return nil
				})
			}
			for _, opts := range [][]Option{nil, {PartialOrder()}} {
				res, _ := exploreBubble(t, model, opts, nil, 0)
				if res.Fatal != nil {
					t.Fatal(res.Fatal)
				}
				if !res.Violated {
					t.Errorf("partial order %v: the read of the written value is not found in %d runs", len(opts) > 0, res.Runs)
				}
			}
		})
	}
}

// A statement pinning its primary key, by a literal or by a parameter,
// touches the row by the key the column stores, and one whose value
// matches no single stored key touches the table.
func TestDependencePinnedKeys(t *testing.T) {
	t.Parallel()
	pg := func(s *Sim) *sql.DB { db, _ := s.DB("app", postgres.New()); return db }
	pgNY := func(s *Sim) *sql.DB {
		db, _ := s.DB("app", postgres.New(postgres.TimeZone("America/New_York")))
		return db
	}
	my := func(s *Sim) *sql.DB { db, _ := s.DB("app", mysql.New()); return db }
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		db     func(s *Sim) *sql.DB
		schema string
		query  string
		args   []any
		want   string
	}{
		{"postgres uuid parameter", pg, `CREATE TABLE t (k uuid PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = $1`, []any{"0190a0b0-c0d0-7000-8000-000000000001"}, "public.t#0190a0b0-c0d0-7000-8000-000000000001=r"},
		{"postgres uuid in upper case", pg, `CREATE TABLE t (k uuid PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = '0190A0B0-C0D0-7000-8000-00000000000A'`, nil, "public.t#0190a0b0-c0d0-7000-8000-00000000000a=r"},
		{"postgres text parameter", pg, `CREATE TABLE t (k text PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = $1`, []any{"a"}, "public.t#a=r"},
		{"postgres timestamptz parameter", pg, `CREATE TABLE t (k timestamptz PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = $1`, []any{at}, "public.t#2026-01-01T00:00:00Z=r"},
		{"postgres composite", pg, `CREATE TABLE t (a int, b text, v int, PRIMARY KEY (a, b))`,
			`SELECT v FROM t WHERE a = $1 AND b = $2`, []any{1, "x"}, "public.t#1\x1fx=r"},
		{"mysql text parameter", my, `CREATE TABLE t (k varchar(8) COLLATE utf8mb4_bin PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = ?`, []any{"a"}, "app.t#a=r"},
		{"mysql text compared with a number", my, `CREATE TABLE t (k varchar(8) COLLATE utf8mb4_bin PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = 1`, nil, "app.t=r"},
		{"mysql integer with a fraction", my, `CREATE TABLE t (k int PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = 1.5`, nil, "app.t=r"},
		{"postgres timestamp compared with a timestamptz", pgNY, `CREATE TABLE t (k timestamp PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = '2024-03-10 07:30+00'::timestamptz`, nil, "public.t=r"},
		{"postgres timestamp parameter", pgNY, `CREATE TABLE t (k timestamp PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = $1`, []any{time.Date(2024, 3, 10, 2, 30, 0, 0, time.UTC)}, "public.t#2024-03-10T02:30:00Z=r"},
		{"postgres date parameter", pgNY, `CREATE TABLE t (k date PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = $1`, []any{at}, "public.t#2026-01-01T00:00:00Z=r"},
		{"mysql text compared with a time", my, `CREATE TABLE t (k varchar(32) COLLATE utf8mb4_bin PRIMARY KEY, v int)`,
			`SELECT v FROM t WHERE k = ?`, []any{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, "app.t=r"},
		{"mysql other column of text compared with a number", my, `CREATE TABLE t (k int PRIMARY KEY, s varchar(8) COLLATE utf8mb4_bin, v int)`,
			`SELECT v FROM t WHERE k = ? AND s = ?`, []any{1, 2}, "app.t#1=r"},
		{"postgres other column of boolean compared with an integer", pg, `CREATE TABLE t (k int PRIMARY KEY, b bool, v int)`,
			`SELECT v FROM t WHERE k = $1 AND b = $2`, []any{1, 1}, "public.t#1=r"},
		{"postgres other column compared with NULL", pg, `CREATE TABLE t (k int PRIMARY KEY, p int, v int)`,
			`SELECT v FROM t WHERE k = $1 AND p = $2`, []any{1, nil}, "public.t#1=r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			events := firstTrace(t, func(t *testing.T, s *Sim) {
				db := tc.db(s)
				mustExec(t, db, tc.schema)
				s.Manual("a", 1, func(p *Proc) error {
					rows, err := db.QueryContext(p.Context(), tc.query, tc.args...)
					if err != nil {
						return err
					}
					return rows.Close()
				})
			})
			want := "db:app:" + tc.want
			if a := stepsOf(events, "a#1"); !hasStep(a, want) {
				t.Errorf("no step of a touches %q; steps:\n  %q", want, a)
			}
		})
	}
}

// A row SeedRow wrote has the key SQL gives the row, so a SQL read of it in
// another spelling and a Tx.Delete of its key name one row, and
// PartialOrder orders them.
func TestDependencePinsASeededRowByItsStoredKey(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		mysql  bool
		schema string
		seed   any
		read   string
	}{
		{"mysql datetime", true, `CREATE TABLE t (k datetime PRIMARY KEY, v int NOT NULL)`,
			at, `SELECT v FROM t WHERE k = '2026-01-01 00:00:00'`},
		{"mysql decimal", true, `CREATE TABLE t (k decimal(10,2) PRIMARY KEY, v int NOT NULL)`,
			1.5, `SELECT v FROM t WHERE k = '1.50'`},
		{"postgres timestamptz", false, `CREATE TABLE t (k timestamptz PRIMARY KEY, v int NOT NULL)`,
			at, `SELECT v FROM t WHERE k = '2026-01-01 00:00:00+00'`},
		{"mysql int as a named string type", true, `CREATE TABLE t (k int PRIMARY KEY, v int NOT NULL)`,
			seedName("1"), `SELECT v FROM t WHERE k = '01'`},
		{"postgres timestamptz as text", false, `CREATE TABLE t (k timestamptz PRIMARY KEY, v int NOT NULL)`,
			"2026-01-01T00:00:00Z", `SELECT v FROM t WHERE k = '2026-01-01 09:00:00+09'`},
		{"postgres uuid", false, `CREATE TABLE t (k uuid PRIMARY KEY, v int NOT NULL)`,
			"0190a0b0-c0d0-7000-8000-00000000000a", `SELECT v FROM t WHERE k = '0190A0B0-C0D0-7000-8000-00000000000A'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := encodeKey([]any{tc.seed})
			model := func(write bool) func(t *testing.T, s *Sim) {
				return func(t *testing.T, s *Sim) {
					srv := postgres.New()
					if tc.mysql {
						srv = mysql.New()
					}
					db, store := s.DB("app", srv)
					mustExec(t, db, tc.schema)
					s.Seed(func() { store.SeedRow("t", Row{"k": tc.seed, "v": 0}) })
					missed := false
					s.Seed(func() { missed = false })
					s.Manual("r", 1, func(p *Proc) error {
						var v int
						err := db.QueryRowContext(p.Context(), tc.read).Scan(&v)
						if errors.Is(err, sql.ErrNoRows) {
							missed = true
							return nil
						}
						return err
					})
					if write {
						s.Manual("w", 1, func(p *Proc) error {
							return store.Tx(p, func(tx *Tx) error {
								_, err := tx.Delete("t", key)
								return err
							})
						})
					}
					s.AtQuiescence(func(*State) error {
						if missed {
							return errors.New("the read missed the row")
						}
						return nil
					})
				}
			}
			// Without the delete, the read finds the row: the read is of
			// the seeded row, in another spelling.
			if res, _ := exploreBubble(t, model(false), nil, nil, 0); res.Violated || res.Fatal != nil {
				t.Fatalf("the read misses the seeded row without the delete: %s", res.report())
			}
			for _, opts := range [][]Option{nil, {PartialOrder()}} {
				res, _ := exploreBubble(t, model(true), opts, nil, 0)
				if res.Fatal != nil {
					t.Fatal(res.Fatal)
				}
				if !res.Violated {
					t.Errorf("partial order %v: the read after the delete is not found in %d runs", len(opts) > 0, res.Runs)
				}
			}
		})
	}
}

// A table with a column of a domain with a constraint keeps the rows SeedRow
// writes as given, which the engine matches by other spellings of a key, so
// a statement on it is recorded on the table.
func TestDependenceRecordsATableWithAConstrainedDomain(t *testing.T) {
	t.Parallel()
	events := firstTrace(t, func(t *testing.T, s *Sim) {
		db, _ := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE DOMAIN email AS text CHECK (VALUE LIKE '%@%')`)
		mustExec(t, db, `CREATE TABLE users (id bigint PRIMARY KEY, email email)`)
		s.Manual("a", 1, func(p *Proc) error {
			rows, err := db.QueryContext(p.Context(), `SELECT email FROM users WHERE id = $1`, 1)
			if err != nil {
				return err
			}
			return rows.Close()
		})
	})
	if a := stepsOf(events, "a#1"); !hasStep(a, "db:app:public.users=r") || hasStep(a, "db:app:public.users#") {
		t.Errorf("the read by id is not recorded on the table; steps:\n  %q", a)
	}
}
