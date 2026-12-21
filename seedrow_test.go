package detest

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/detest/db/mysql"
	"github.com/k1LoW/detest/db/postgres"
)

// SeedRow refuses a value SQL would store as another value, which would
// give the seeded row another key than the one SQL gives it, and takes the
// stored value and a value of any Go type SQL stores as it is.
func TestSeedRowRefusesAValueSQLStoresOtherwise(t *testing.T) {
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
		{"mysql datetime as text", true, `CREATE TABLE t (k datetime PRIMARY KEY)`, "2026-01-01 00:00:00", `"2026-01-01 00:00:00"`, nil},
		{"mysql datetime as a time", true, `CREATE TABLE t (k datetime PRIMARY KEY)`, at, "", nil},
		{"mysql decimal with a trailing zero", true, `CREATE TABLE t (k decimal(10,2) PRIMARY KEY)`, "1.50", `"1.50"`, nil},
		{"postgres uuid in upper case", false, `CREATE TABLE t (k uuid PRIMARY KEY)`, "0190A0B0-C0D0-7000-8000-00000000000A", `"0190A0B0-C0D0-7000-8000-00000000000A"`, nil},
		{"postgres uuid", false, `CREATE TABLE t (k uuid PRIMARY KEY)`, "0190a0b0-c0d0-7000-8000-00000000000a", "", nil},
		{"postgres timestamptz as a time", false, `CREATE TABLE t (k timestamptz PRIMARY KEY)`, at, "", nil},
		{"postgres text", false, `CREATE TABLE t (k text PRIMARY KEY)`, "01", "", nil},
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
