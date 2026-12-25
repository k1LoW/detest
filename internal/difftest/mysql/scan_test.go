package mysql_test

import (
	"fmt"
	"testing"

	"github.com/k1LoW/detest/internal/difftest"
)

// stopped is a case that runs stmt on conn 0 in a transaction begun by
// begin, and then writes to rows of t from conn 1, one statement for each
// id. A write to a row the statement left unlocked returns at once, and a
// write to one it holds waits for conn 0 to commit, so the ids are given
// with the rows left alone first and at most one held row last.
func stopped(name, begin string, seed []string, stmt difftest.Step, ids ...int) difftest.Case {
	steps := []difftest.Step{difftest.S(0, begin), stmt, difftest.S(1, begin)}
	for _, id := range ids {
		steps = append(steps, difftest.S(1, fmt.Sprintf(`UPDATE t SET v = 50 WHERE id = %d`, id)))
	}
	steps = append(steps, difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`))
	return difftest.Case{Name: name, Schema: scanSchema, Seed: seed, Conns: 2, Steps: steps}
}

// tiedSeed has two pairs of rows that tie on a. Ids 9 and 10 are in another
// order as strings than as numbers, which tells an ascending scan from the
// order of detest's own keys, and ids 7 and 8 tell a descending one from it.
var tiedSeed = []string{`INSERT INTO t VALUES (9, 10, 9), (10, 10, 10), (7, 12, 7), (8, 12, 8), (2, 5, 2)`, scanFill}

// The index on a holds the rows of scanSeed as (5, 2), (5, 4), (10, 1),
// (10, 3), (20, 5), each entry a value of a and an id.
var scanCases = []difftest.Case{
	// At Read Committed a search through a secondary index stops where its
	// LIMIT is filled, and the entries past that point stay unlocked.
	stopped("read committed stops a scan of one range at its limit", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 5 AND a <= 10 LIMIT 1 FOR UPDATE`), 4, 1, 3, 2),
	stopped("read committed stops a scan at a limit of two", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 5 AND a <= 10 LIMIT 2 FOR UPDATE`), 1, 3, 4),
	stopped("read committed stops a scan of an IN list at its limit", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a IN (10, 5) LIMIT 1 FOR UPDATE`), 4, 1, 3, 2),
	stopped("read committed stops a scan in the order of its index", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 5 AND a <= 10 ORDER BY a LIMIT 1 FOR UPDATE`), 4, 1, 3, 2),
	stopped("read committed stops a descending scan at its limit", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 5 AND a <= 10 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 2, 4, 1, 3),
	stopped("read committed reads nothing for a limit of zero", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 5 AND a <= 10 LIMIT 0 FOR UPDATE`), 2, 4, 1, 3),
	// A row the WHERE does not take is released and does not count.
	stopped("read committed scans past the rows its condition rejects", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 5 AND a <= 10 AND v > 2 LIMIT 1 FOR UPDATE`), 2, 1, 3, 4),
	// MySQL sorts by a column the index does not order, so it reads and
	// locks every row the search finds before the LIMIT takes one.
	stopped("read committed locks every row of a search it sorts", rc, scanSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 5 AND a <= 10 ORDER BY v DESC LIMIT 1 FOR UPDATE`), 5, 2),
	stopped("read committed stops an update at its limit", rc, scanSeed,
		difftest.S(0, `UPDATE t SET v = -1 WHERE a >= 5 AND a <= 10 LIMIT 1`), 4, 1, 3, 2),
	stopped("read committed stops a delete at its limit", rc, scanSeed,
		difftest.S(0, `DELETE FROM t WHERE a >= 5 AND a <= 10 LIMIT 1`), 4, 1, 3, 2),
	// Entries of one value come in the order of the primary key, so the
	// scan meets row 9 before row 10, and takes it under an ORDER BY that
	// ties them too.
	stopped("read committed takes tied rows in the order of the primary key", rc, tiedSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a = 10 LIMIT 1 FOR UPDATE`), 10, 2, 9),
	stopped("read committed takes rows its ORDER BY ties in the order of the primary key", rc, tiedSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 10 AND a <= 15 ORDER BY a LIMIT 1 FOR UPDATE`), 10, 8, 9),
	stopped("read committed takes rows a descending ORDER BY ties from the end of the primary key", rc, tiedSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 10 AND a <= 15 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 9, 7, 8),
	stopped("a limited scan takes rows its ORDER BY ties in the order of the primary key", rr, tiedSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 10 AND a <= 15 ORDER BY a LIMIT 1 FOR UPDATE`), 10, 8, 9),
	stopped("a descending limited scan takes rows its ORDER BY ties from the end of the primary key", rr, tiedSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 10 AND a <= 15 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 9, 7, 8),
	// A write with a LIMIT takes the tied rows in the same order.
	stopped("a limited update takes rows its ORDER BY ties in the order of the primary key", rr, tiedSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE a >= 10 AND a <= 15 ORDER BY a LIMIT 1`), 10, 8, 9),
	stopped("a descending limited update takes rows its ORDER BY ties from the end of the primary key", rr, tiedSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE a >= 10 AND a <= 15 ORDER BY a DESC LIMIT 1`), 9, 7, 8),
	stopped("a limited delete takes rows its ORDER BY ties in the order of the primary key", rr, tiedSeed,
		difftest.S(0, `DELETE FROM t WHERE a >= 10 AND a <= 15 ORDER BY a LIMIT 1`), 10, 8, 9),
	stopped("read committed takes the rows an update's ORDER BY ties in the order of the primary key", rc, tiedSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE a >= 10 AND a <= 15 ORDER BY a LIMIT 1`), 10, 8, 9),
	{
		// The queue two workers take jobs from. The first locks one job
		// and the second passes it over and takes the next.
		Name:   "read committed hands out one row to each SKIP LOCKED reader with a limit",
		Schema: []string{`CREATE TABLE jobs (id INT PRIMARY KEY, status VARCHAR(10) NOT NULL, KEY (status))` + binary},
		Seed:   []string{`INSERT INTO jobs VALUES (1, 'pending'), (2, 'pending'), (3, 'pending'), (4, 'done')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.S(1, rc),
			difftest.Q(0, `SELECT id FROM jobs WHERE status = 'pending' LIMIT 1 FOR UPDATE SKIP LOCKED`),
			difftest.Q(1, `SELECT id FROM jobs WHERE status = 'pending' LIMIT 1 FOR UPDATE SKIP LOCKED`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		Name:   "read committed stops a scan of a unique index at its limit",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, u INT NOT NULL, v INT NOT NULL, UNIQUE KEY (u))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 10, 1), (2, 20, 2)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.Q(0, `SELECT v FROM t WHERE u IN (10, 20) LIMIT 1 FOR UPDATE`),
			difftest.S(1, rc),
			difftest.S(1, `UPDATE t SET v = 50 WHERE id = 2`),
			difftest.S(1, `UPDATE t SET v = 50 WHERE id = 1`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// The scan waits for row 4, which no longer matches when its writer
		// commits, and goes on with row 2 still counted, so it stops at row
		// 1 and leaves row 3 alone.
		Name:   "read committed keeps its count of rows across a lock wait",
		Schema: scanSchema, Seed: scanSeed, Conns: 3,
		Steps: []difftest.Step{
			difftest.S(1, rc),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 4`),
			difftest.S(0, rc),
			difftest.Q(0, `SELECT id FROM t WHERE a >= 5 AND a <= 10 AND v > 0 LIMIT 2 FOR UPDATE`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, rc),
			difftest.S(2, `UPDATE t SET v = 50 WHERE id = 3`),
			difftest.S(2, `UPDATE t SET v = 50 WHERE id = 1`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
	// InnoDB's cursor goes on from where it stood when a wait ends. A row
	// that arrives behind it is not read, so the statement neither returns
	// nor locks it, and one that arrives ahead of it is read like any other.
	arriving("read committed passes a row that arrives behind a waiting scan",
		difftest.Q(0, `SELECT id FROM t WHERE a >= 5 AND a <= 10 ORDER BY a, id FOR UPDATE`), `(6, 5, 6)`),
	arriving("read committed reads a row that arrives ahead of a waiting scan",
		difftest.Q(0, `SELECT id FROM t WHERE a >= 5 AND a <= 10 ORDER BY a, id FOR UPDATE`), `(6, 10, 6)`),
	arriving("a read committed update passes a row that arrives behind its scan",
		difftest.S(0, `UPDATE t SET v = v + 100 WHERE a >= 5 AND a <= 10`), `(6, 5, 6)`),
	arriving("a read committed delete passes a row that arrives behind its scan",
		difftest.S(0, `DELETE FROM t WHERE a >= 5 AND a <= 10`), `(6, 5, 6)`),
}

// arriving is a case in which stmt, on conn 0 at Read Committed, waits for
// row 3, the last entry of its search, while conn 2 inserts row. Conn 2
// then writes to the new row, which waits if the statement locked it.
func arriving(name string, stmt difftest.Step, row string) difftest.Case {
	return difftest.Case{
		Name: name, Schema: scanSchema, Seed: scanSeed, Conns: 3,
		Steps: []difftest.Step{
			difftest.S(1, rc),
			difftest.S(1, `UPDATE t SET v = 30 WHERE id = 3`),
			difftest.S(0, rc),
			stmt,
			difftest.S(2, `INSERT INTO t VALUES `+row),
			difftest.S(1, `COMMIT`),
			difftest.S(2, rc),
			difftest.S(2, `UPDATE t SET v = 50 WHERE id = 6`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	}
}

func TestDiffScan(t *testing.T) {
	for _, c := range scanCases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			difftest.Run(t, backend{}, c)
		})
	}
}
