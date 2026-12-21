package detest

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/detest/db/mysql"
	"github.com/k1LoW/detest/db/postgres"
)

// SeedRow refuses a key value SQL would store under another key, which
// would give the seeded row another key than the one a test seeded it by,
// and takes a value SQL stores under the same key, of whatever Go type.
func TestSeedRowRefusesAKeyValueSQLStoresOtherwise(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		mysql   bool
		schema  string
		k       any
		refused string // the given value in the refusal, or "" when taken
		other   Row    // the row's other columns
	}{
		{"mysql int as text with a leading zero", true, `CREATE TABLE t (k int PRIMARY KEY)`, "01", `"01"`, nil},
		{"mysql int", true, `CREATE TABLE t (k int PRIMARY KEY)`, 1, "", nil},
		{"mysql bigint unsigned above 2^53", true, `CREATE TABLE t (k bigint unsigned PRIMARY KEY)`, uint64(1<<60 + 1), "", nil},
		{"mysql datetime as text", true, `CREATE TABLE t (k datetime PRIMARY KEY)`, "2026-01-01 00:00:00", `"2026-01-01 00:00:00"`, nil},
		{"mysql datetime as a time", true, `CREATE TABLE t (k datetime PRIMARY KEY)`, at, "", nil},
		{"mysql decimal with a trailing zero", true, `CREATE TABLE t (k decimal(10,2) PRIMARY KEY)`, "1.50", `"1.50"`, nil},
		{"postgres uuid in upper case", false, `CREATE TABLE t (k uuid PRIMARY KEY)`, "0190A0B0-C0D0-7000-8000-00000000000A", `"0190A0B0-C0D0-7000-8000-00000000000A"`, nil},
		{"postgres uuid", false, `CREATE TABLE t (k uuid PRIMARY KEY)`, "0190a0b0-c0d0-7000-8000-00000000000a", "", nil},
		{"postgres timestamptz as a time", false, `CREATE TABLE t (k timestamptz PRIMARY KEY)`, at, "", nil},
		{"postgres text", false, `CREATE TABLE t (k text PRIMARY KEY)`, "01", "", nil},
		{"postgres interval as Peek reads it back", false, `CREATE TABLE t (k interval PRIMARY KEY)`, pgInterval{days: 1}, "", nil},
		{"postgres interval as Peek reads it back in a text column", false, `CREATE TABLE t (k text PRIMARY KEY)`, pgInterval{days: 1}, `"24:00:00"`, nil},
		{"postgres uuid in upper case beside a time column", false, `CREATE TABLE t (k uuid PRIMARY KEY, at time)`,
			"0190A0B0-C0D0-7000-8000-00000000000A", `"0190A0B0-C0D0-7000-8000-00000000000A"`, Row{"at": "10:00"}},
		{"postgres unique uuid in upper case", false, `CREATE TABLE t (k int PRIMARY KEY, u uuid UNIQUE)`,
			1, `"0190A0B0-C0D0-7000-8000-00000000000A"`, Row{"u": "0190A0B0-C0D0-7000-8000-00000000000A"}},
		{"mysql bool in a tinyint of no key", true, `CREATE TABLE t (k int PRIMARY KEY, flag tinyint)`,
			1, "", Row{"flag": true}},
		{"postgres bytes in a text column of no key", false, `CREATE TABLE t (k int PRIMARY KEY, s text)`,
			1, "", Row{"s": []byte("a")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSim(t)
			srv := postgres.New()
			if tc.mysql {
				srv = mysql.New()
			}
			db, store := s.DB("app", srv)
			mustExec(t, db, tc.schema)
			defer func() {
				rec := recover()
				switch {
				case tc.refused == "" && rec != nil:
					t.Fatalf("SeedRow of %v refused: %v", tc.k, rec)
				case tc.refused != "" && (rec == nil || !strings.Contains(fmt.Sprint(rec), "is given "+tc.refused)):
					t.Fatalf("SeedRow of %v: got %v, want a refusal", tc.k, rec)
				}
			}()
			row := Row{"k": tc.k}
			maps.Copy(row, tc.other)
			store.SeedRow("t", row)
		})
	}
}

// A row SeedRow wrote has the key SQL gives the row, so SQL cannot write
// that key beside it.
func TestSeedRowKeyCollidesWithTheSameKeyFromSQL(t *testing.T) {
	s := newSim(t)
	db, store := s.DB("app", mysql.New())
	mustExec(t, db, `CREATE TABLE t (k datetime PRIMARY KEY, v int NOT NULL)`)
	store.SeedRow("t", Row{"k": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "v": 0})
	if _, err := db.Exec(`INSERT INTO t VALUES ('2026-01-01 00:00:00', 1)`); err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Errorf("an insert of the seeded key: got %v, want a duplicate key", err)
	}
}

type seedName string

// seedErr is the refusal f panics with, or nil.
func seedErr(f func()) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			e, ok := rec.(error)
			if !ok {
				e = fmt.Errorf("%v", rec)
			}
			err = e
		}
	}()
	f()
	return nil
}

type seedValuer string

func (v seedValuer) Value() (driver.Value, error) { return string(v), nil }

// A seed is refused, or keeps the row an INSERT of the same Go value bound
// as a parameter keeps, with the same key and each key value the same, as a
// primary key, a unique column and part of a composite key alike. A row SQL
// writes seeds again as Peek reads it back, and the value a refusal names
// seeds the row SQL writes. Each type takes some value, so that refusing
// everything does not pass.
func TestSeedRowKeepsTheRowSQLWrites(t *testing.T) {
	t.Parallel()
	jst := time.FixedZone("JST", 9*3600)
	values := []any{
		int(1), int64(1), "1", "01", 1.0, 1.5, "1.50", true, "true", "t",
		"a", []byte("a"), seedName("01"), seedName("a"), uint64(1<<60 + 1), int64(2024), "2024",
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 9, 0, 0, 0, jst),
		"2026-01-01", "2026-01-01 00:00:00", "2026-01-01T00:00:00Z",
		"0190a0b0-c0d0-7000-8000-00000000000a", "0190A0B0-C0D0-7000-8000-00000000000A",
		seedValuer("0190a0b0-c0d0-7000-8000-00000000000a"), "1 day", "24:00:00", `{"a": 1}`, `{"a":1}`,
		"{a}", []string(nil),
	}
	type shape struct {
		name, schema, insert string
		row                  func(v any) Row
		cols                 []string // the key columns compared
	}
	shapes := func(typ string) []shape {
		return []shape{
			{"primary key", `CREATE TABLE t (c ` + typ + ` PRIMARY KEY)`, `INSERT INTO t (c) VALUES ($1)`,
				func(v any) Row { return Row{"c": v} }, []string{"c"}},
			{"unique", `CREATE TABLE t (id int PRIMARY KEY, c ` + typ + ` UNIQUE)`, `INSERT INTO t (id, c) VALUES (1, $1)`,
				func(v any) Row { return Row{"id": 1, "c": v} }, []string{"id", "c"}},
			{"composite key", `CREATE TABLE t (id int, c ` + typ + `, PRIMARY KEY (id, c))`, `INSERT INTO t (id, c) VALUES (1, $1)`,
				func(v any) Row { return Row{"id": 1, "c": v} }, []string{"id", "c"}},
		}
	}
	for _, srv := range []struct {
		name    string
		mysql   bool
		prelude string
		types   []string
	}{
		{"postgres", false, `CREATE TYPE mood AS ENUM ('a', 'b')`, []string{
			"int", "smallint", "bigint", "text", "varchar(8)", "char(1)", "uuid", "timestamptz", "timestamp", "date",
			"numeric(10,2)", "numeric", "float8", "bool", "bytea", "interval", "mood", "jsonb", "oid", "text[]"}},
		{"mysql", true, "", []string{
			"int", "bigint unsigned", "tinyint", "year", "varchar(16) COLLATE utf8mb4_bin", "char(1) COLLATE utf8mb4_bin",
			"enum('a','b') COLLATE utf8mb4_bin", "datetime", "timestamp", "date", "decimal(10,2)", "double",
			"varbinary(16)", "bit(8)", "json"}},
	} {
		for _, typ := range srv.types {
			accepted := 0
			for _, sh := range shapes(typ) {
				insert := sh.insert
				if srv.mysql {
					insert = strings.ReplaceAll(insert, "$1", "?")
				}
				// The pools a case opened, closed once it is done, as these
				// simulations never run the exploration that closes them.
				var opened []*Sim
				closeOpened := func() {
					for _, s := range opened {
						s.closeSQL()
					}
					opened = nil
				}
				open := func() (*sql.DB, *DB, bool) {
					s := newSim(t)
					opened = append(opened, s)
					server := postgres.New()
					if srv.mysql {
						server = mysql.New()
					}
					db, store := s.DB("app", server)
					if srv.prelude != "" {
						mustExec(t, db, srv.prelude)
					}
					if _, err := db.Exec(sh.schema); err != nil {
						return nil, nil, false
					}
					return db, store, true
				}
				_, _, ok := open()
				closeOpened()
				if !ok {
					continue // a type the server does not take as a key
				}
				committed := func(store *DB) (Row, error) {
					rows := store.committed[store.resolve("t")]
					if len(rows) != 1 {
						return nil, fmt.Errorf("%d rows", len(rows))
					}
					for _, r := range rows {
						return r, nil
					}
					return nil, nil
				}
				seed := func(r Row) (Row, error) {
					_, store, _ := open()
					if err := seedErr(func() { store.SeedRow("t", r) }); err != nil {
						return nil, err
					}
					return committed(store)
				}
				sameRow := func(name, what string, got, want Row) {
					if got.Key() != want.Key() {
						t.Errorf("%s: %s key %q, SQL writes key %q", name, what, got.Key(), want.Key())
					}
					for _, c := range sh.cols {
						g, w := got[c], want[c]
						if what == "read back and seeded" {
							// Peek reads a numeric back as its number, without
							// the scale it is shown with.
							g, w = unscaled(g), unscaled(w)
						}
						if !reflect.DeepEqual(g, w) {
							t.Errorf("%s: column %s %s as %#v, SQL writes %#v", name, c, what, got[c], want[c])
						}
					}
				}
				for _, v := range values {
					name := fmt.Sprintf("%s %s %s %T(%v)", srv.name, typ, sh.name, v, v)
					closeOpened() // the previous value's
					db, store, _ := open()
					var written Row
					_, err := db.Exec(insert, v)
					if err == nil {
						written, err = committed(store)
						// The row SQL writes, as Peek reads it back, seeds again.
						back := store.Peek("t")[0]
						delete(back, "_key")
						if again, err := seed(back); err != nil {
							t.Errorf("%s: the row SQL writes, read back as %#v, is refused: %v", name, back, err)
						} else {
							sameRow(name, "read back and seeded", again, written)
						}
					}
					seeded, refused := seed(sh.row(v))
					if refused != nil {
						// A refusal holds only where SQL refuses the value too,
						// or stores it under another key, and the value it
						// names seeds the row SQL writes.
						var r *seedRefusal
						switch {
						case err != nil:
						case !errors.As(refused, &r):
							t.Errorf("%s: refused with %v", name, refused)
						case r.unstorable:
							t.Errorf("%s: refused as unstorable, which SQL stores as %#v: %v", name, written["c"], refused)
						case seedSameKey(r.given, written["c"]):
							t.Errorf("%s: refused, though SQL stores it under the same key as %#v: %v", name, written["c"], refused)
						case !r.advised:
							// Only these keep more than their key holds, an
							// interval its days and months and a numeric of
							// no declared scale its scale.
							if typ != "interval" && typ != "numeric" {
								t.Errorf("%s: the refusal names no value to seed: %v", name, refused)
							}
						default:
							if again, err := seed(sh.row(r.advice)); err != nil {
								t.Errorf("%s: the value the refusal names, %#v, is refused: %v", name, r.advice, err)
							} else {
								sameRow(name, "seeded as the refusal names", again, written)
							}
						}
						continue
					}
					accepted++
					if err != nil {
						t.Errorf("%s: seeded as %#v, which SQL refuses: %v", name, seeded["c"], err)
						continue
					}
					sameRow(name, "seeded", seeded, written)
				}
				closeOpened()
			}
			if accepted == 0 {
				t.Errorf("%s %s: no value is taken", srv.name, typ)
			}
		}
	}
}

// The predicate column of a partial unique index takes part in the key, so
// a seed of it keeps the value SQL keeps.
func TestSeedRowKeepsThePredicateOfAPartialUniqueIndex(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		live    any
		refused bool
	}{{true, false}, {"true", false}, {"t", true}} {
		s := newSim(t)
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE t (id int PRIMARY KEY, u int, live bool)`)
		mustExec(t, db, `CREATE UNIQUE INDEX t_u ON t (u) WHERE live`)
		func() {
			defer func() {
				if rec := recover(); (rec != nil) != tc.refused {
					t.Errorf("SeedRow of live %#v: got %v, want refused %v", tc.live, rec, tc.refused)
				}
			}()
			store.SeedRow("t", Row{"id": 1, "u": 7, "live": tc.live})
		}()
		if !tc.refused {
			if _, err := db.Exec(`INSERT INTO t VALUES (2, 7, true)`); err == nil {
				t.Errorf("SeedRow of live %#v: an insert of the same u beside it is taken", tc.live)
			}
		}
	}
}

// A column the predicate of a partial unique index reads is a key column
// though the predicate reads only its nullness, and a value bound as NULL,
// such as a sql.NullTime of no time, keeps the row in the index.
func TestSeedRowKeepsANullnessPredicate(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		deleted any
		refused string // the given value in the refusal, or "" when taken
		indexed bool   // the row is in the index
	}{
		{nil, "", true},
		{sql.NullTime{}, "", true},
		{at, "", false},
		{"2026-01-01 00:00:00+00", `"2026-01-01 00:00:00+00"`, false},
	} {
		s := newSim(t)
		db, store := s.DB("app", postgres.New())
		mustExec(t, db, `CREATE TABLE t (id int PRIMARY KEY, email text, deleted_at timestamptz)`)
		mustExec(t, db, `CREATE UNIQUE INDEX t_email ON t (email) WHERE deleted_at IS NULL`)
		err := seedErr(func() { store.SeedRow("t", Row{"id": 1, "email": "a@x", "deleted_at": tc.deleted}) })
		if tc.refused != "" {
			if err == nil || !strings.Contains(err.Error(), "is given "+tc.refused+", which SQL stores as the time.Time") {
				t.Errorf("SeedRow of deleted_at %#v: got %v, want a refusal naming a time.Time", tc.deleted, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("SeedRow of deleted_at %#v: %v", tc.deleted, err)
			continue
		}
		_, err = db.Exec(`INSERT INTO t VALUES (2, 'a@x', NULL)`)
		if dup := err != nil && strings.Contains(err.Error(), "duplicate key"); dup != tc.indexed {
			t.Errorf("SeedRow of deleted_at %#v: an insert of the same email beside it got %v, want a duplicate key %v", tc.deleted, err, tc.indexed)
		}
	}
}

// The refusal names the Go value to seed, and seeding it is taken.
func TestSeedRowRefusalNamesAValueToSeed(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		mysql  bool
		typ    string
		given  any
		named  string // the value in the refusal
		advice any    // that value in Go
	}{
		{"postgres int", false, "int", "01", "int64(1)", int64(1)},
		{"postgres bytea", false, "bytea", "abc", `[]byte("abc")`, []byte("abc")},
		{"postgres uuid", false, "uuid", "0190A0B0-C0D0-7000-8000-00000000000A", `"0190a0b0-c0d0-7000-8000-00000000000a"`, "0190a0b0-c0d0-7000-8000-00000000000a"},
		{"postgres interval", false, "interval", "1 hour", `"01:00:00"`, "01:00:00"},
		{"mysql datetime", true, "datetime", "2026-01-01 00:00:00", "the time.Time 2026-01-01T00:00:00Z", at},
		{"mysql decimal", true, "decimal(10,2)", "1.50", "float64(1.5)", 1.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed := func(v any) (refused any) {
				s := newSim(t)
				srv := postgres.New()
				if tc.mysql {
					srv = mysql.New()
				}
				db, store := s.DB("app", srv)
				mustExec(t, db, `CREATE TABLE t (k `+tc.typ+` PRIMARY KEY)`)
				defer func() { refused = recover() }()
				store.SeedRow("t", Row{"k": v})
				return nil
			}
			if rec := seed(tc.given); rec == nil || !strings.Contains(fmt.Sprint(rec), "which SQL stores as "+tc.named+";") {
				t.Fatalf("SeedRow of %v: got %v, want a refusal naming %s", tc.given, rec, tc.named)
			}
			if rec := seed(tc.advice); rec != nil {
				t.Errorf("SeedRow of the value the refusal names: %v", rec)
			}
		})
	}
}

// A row read back from Peek seeds again as it is, its key values being in
// the form SQL stores them.
func TestSeedRowTakesARowReadBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mysql  bool
		schema string
		k      any
	}{
		{"postgres int", false, `(k int PRIMARY KEY, v int)`, 1},
		{"postgres uuid", false, `(k uuid PRIMARY KEY, v int)`, "0190a0b0-c0d0-7000-8000-00000000000a"},
		{"postgres timestamptz", false, `(k timestamptz PRIMARY KEY, v int)`, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"mysql binary", true, `(k varbinary(16) PRIMARY KEY, v int)`, []byte("ab")},
		{"mysql datetime", true, `(k datetime PRIMARY KEY, v int)`, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSim(t)
			srv := postgres.New()
			if tc.mysql {
				srv = mysql.New()
			}
			db, store := s.DB("app", srv)
			mustExec(t, db, `CREATE TABLE t `+tc.schema)
			mustExec(t, db, `CREATE TABLE u `+tc.schema)
			store.SeedRow("t", Row{"k": tc.k, "v": 0})
			back := store.Peek("t")[0]
			delete(back, "_key")
			store.SeedRow("u", back)
			if got := store.Peek("u")[0].Key(); got != store.Peek("t")[0].Key() {
				t.Errorf("the row read back seeds with key %q, want %q", got, store.Peek("t")[0].Key())
			}
		})
	}
}
