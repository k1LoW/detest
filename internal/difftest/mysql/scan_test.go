package mysql_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/k1LoW/detest/internal/difftest"
)

// stopped is a case that runs stmt on conn 0 in a transaction begun by
// begin, and then writes to rows of t from conn 1, one statement for each
// id. A write to a row the statement left unlocked returns at once, and a
// write to one it holds waits for conn 0 to commit, so the ids are given
// with the rows left alone first and at most one held row last.
func stopped(name, begin string, seed []string, stmt difftest.Step, ids ...int) difftest.Case {
	return stoppedIn(scanSchema, name, begin, seed, stmt, ids...)
}

// stoppedIn is stopped for a table t of another schema.
func stoppedIn(schema []string, name, begin string, seed []string, stmt difftest.Step, ids ...int) difftest.Case {
	steps := []difftest.Step{difftest.S(0, begin), stmt, difftest.S(1, begin)}
	for _, id := range ids {
		steps = append(steps, difftest.S(1, fmt.Sprintf(`UPDATE t SET v = 50 WHERE id = %d`, id)))
	}
	steps = append(steps, difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`))
	return difftest.Case{Name: name, Schema: schema, Seed: seed, Conns: 2, Steps: steps}
}

// taken is a case that runs stmt in a transaction begun by begin and reads
// back the rows of t it changed, which tells the row a LIMIT took.
func taken(schema []string, name, begin string, seed []string, stmt string) difftest.Case {
	return difftest.Case{Name: name, Schema: schema, Seed: seed, Conns: 1, Steps: []difftest.Step{
		difftest.S(0, begin), difftest.S(0, stmt), difftest.Q(0, `SELECT id, v FROM t WHERE id < 100 ORDER BY id`), difftest.S(0, `COMMIT`),
	}}
}

// The queue has four jobs no worker took, rows 1 to 4 with run_at 10, 20,
// 30 and 30, and three of worker w, rows 5 to 7 with run_at 1, 2 and 2.
var (
	queueSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, worker VARCHAR(10), run_at INT NOT NULL, v INT NOT NULL, KEY (worker, run_at))` + binary}
	queueSeed   = []string{`INSERT INTO t VALUES (1, NULL, 10, 1), (2, NULL, 20, 2), (3, NULL, 30, 3), (4, NULL, 30, 4), (5, 'w', 1, 5), (6, 'w', 2, 6), (7, 'w', 2, 7)`,
		`INSERT INTO t VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, 'z%d', 0, 0)", 100+i, 1000+i) })}

	partsSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT, c INT NOT NULL, v INT NOT NULL, KEY (a, b, c))`}
	partsSeed   = []string{`INSERT INTO t VALUES (1, 10, NULL, 1, 1), (2, 10, NULL, 2, 2), (3, 10, NULL, 3, 3), (4, 10, 5, 1, 4)`,
		`INSERT INTO t VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d, 0, 0, 0)", 100+i, 1000+i) })}

	// Rows 1 and 2 tie on the leading column of an index whose next column
	// InnoDB does not keep in the order of its values. It keeps an ENUM and
	// a SET by the position of their members, and a text column by its
	// collation. detest does not follow those orders, and agrees with
	// MySQL on which of the two rows comes first only because their ids
	// agree with it.
	enumSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, b INT NOT NULL, s ENUM('queued','failed') NOT NULL, v INT NOT NULL, KEY (b, s))` + binary}
	enumSeed   = []string{`INSERT INTO t VALUES (1, 5, 'queued', 1), (2, 5, 'failed', 2)`,
		`INSERT INTO t VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d, 'queued', 0)", 100+i, 1000+i) })}
	setSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, b INT NOT NULL, s SET('x','a') NOT NULL, v INT NOT NULL, KEY (b, s))` + binary}
	setSeed   = []string{`INSERT INTO t VALUES (1, 5, 'x', 1), (2, 5, 'a', 2)`,
		`INSERT INTO t VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d, 'x', 0)", 100+i, 1000+i) })}
	nameSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, b INT NOT NULL, name VARCHAR(10) NOT NULL, v INT NOT NULL, KEY (b, name))`}
	nameSeed   = []string{`INSERT INTO t VALUES (1, 5, 'a', 1), (2, 5, 'B', 2)`,
		`INSERT INTO t VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d, 'x', 0)", 100+i, 1000+i) })}
)

// MySQL reads an index in the order of an ORDER BY column only past the
// columns it takes for constants, and sorts the rows otherwise, reading and
// locking all the search finds before the LIMIT takes any. A column is a
// constant by the condition's form, not by the values it leaves.
var sortedCases = []difftest.Case{
	stoppedIn(queueSchema, "read committed stops a scan past a column an equality fixes", rc, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker = 'w' ORDER BY run_at LIMIT 1`), 6, 7, 5),
	stoppedIn(queueSchema, "read committed stops a scan past a column BETWEEN one value fixes", rc, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker BETWEEN 'w' AND 'w' ORDER BY run_at LIMIT 1`), 6, 7, 5),
	stoppedIn(queueSchema, "read committed stops a scan past a column an IN list of one value fixes", rc, queueSeed,
		difftest.S(0, `DELETE FROM t WHERE worker IN ('w') ORDER BY run_at LIMIT 1`), 6, 7, 5),
	stoppedIn(queueSchema, "read committed stops a delete past a column <=> NULL fixes", rc, queueSeed,
		difftest.S(0, `DELETE FROM t WHERE worker <=> NULL ORDER BY run_at LIMIT 1`), 2, 3, 1),
	stoppedIn(queueSchema, "read committed stops a locking read past a column IS NULL fixes", rc, queueSeed,
		difftest.Q(0, `SELECT id FROM t WHERE worker IS NULL ORDER BY run_at LIMIT 1 FOR UPDATE`), 2, 3, 1),
	stoppedIn(queueSchema, "read committed sorts the rows of an update past IS NULL", rc, queueSeed,
		difftest.S(0, `UPDATE t SET worker = 'me' WHERE worker IS NULL ORDER BY run_at LIMIT 1`), 5, 3),
	stoppedIn(queueSchema, "read committed sorts the rows of a delete past IS NULL", rc, queueSeed,
		difftest.S(0, `DELETE FROM t WHERE worker IS NULL ORDER BY run_at LIMIT 1`), 5, 3),
	stoppedIn(queueSchema, "read committed sorts the rows of a delete past LIKE with no wildcard", rc, queueSeed,
		difftest.S(0, `DELETE FROM t WHERE worker LIKE 'w' ORDER BY run_at LIMIT 1`), 1, 7),
	stoppedIn(queueSchema, "read committed sorts the rows of a locking read past LIKE with no wildcard", rc, queueSeed,
		difftest.Q(0, `SELECT id FROM t WHERE worker LIKE 'w' ORDER BY run_at LIMIT 1 FOR UPDATE`), 1, 7),
	stoppedIn(queueSchema, "read committed sorts the rows of an update past two comparisons with one value", rc, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker >= 'w' AND worker <= 'w' ORDER BY run_at LIMIT 1`), 1, 7),
	stoppedIn(queueSchema, "read committed sorts the rows of a locking read past two comparisons with one value", rc, queueSeed,
		difftest.Q(0, `SELECT id FROM t WHERE worker >= 'w' AND worker <= 'w' ORDER BY run_at LIMIT 1 FOR UPDATE`), 1, 7),
	stoppedIn(partsSchema, "read committed sorts the rows of an update past IS NULL after an equality", rc, partsSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE a = 10 AND b IS NULL ORDER BY c LIMIT 1`), 4, 3),
	stoppedIn(partsSchema, "read committed stops a locking read past IS NULL after an equality", rc, partsSeed,
		difftest.Q(0, `SELECT id FROM t WHERE a = 10 AND b IS NULL ORDER BY c LIMIT 1 FOR UPDATE`), 2, 3, 1),
	stoppedIn(queueSchema, "an update locks every row of a search it sorts past IS NULL", rr, queueSeed,
		difftest.S(0, `UPDATE t SET worker = 'me' WHERE worker IS NULL ORDER BY run_at LIMIT 1`), 6, 3),
	// One condition has to fix the column by itself.
	stoppedIn(queueSchema, "read committed stops a scan past a column an equality fixes beside a LIKE", rc, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker = 'w' AND worker LIKE 'w' ORDER BY run_at LIMIT 1`), 6, 7, 5),
	stoppedIn(queueSchema, "read committed sorts the rows of an update past two BETWEENs that meet in one value", rc, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker BETWEEN 'a' AND 'w' AND worker BETWEEN 'w' AND 'x' ORDER BY run_at LIMIT 1`), 1, 7),
	stoppedIn(queueSchema, "read committed sorts the rows of an update ordered by an IN list after IS NULL", rc, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker IS NULL AND run_at IN (10, 20) ORDER BY run_at LIMIT 1`), 3, 2),
	stoppedIn(queueSchema, "an update ordered by an IN list after IS NULL locks every row it sorts", rr, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker IS NULL AND run_at IN (10, 20) ORDER BY run_at LIMIT 1`), 3, 2),
	stoppedIn(queueSchema, "read committed stops a locking read ordered by an IN list after IS NULL", rc, queueSeed,
		difftest.Q(0, `SELECT id FROM t WHERE worker IS NULL AND run_at IN (10, 20) ORDER BY run_at LIMIT 1 FOR UPDATE`), 2, 1),
	// A sort keeps the rows that tie in the order the search read them,
	// rows 3 and 4 here and rows 6 and 7, whichever way it sorts. detest
	// reads rows in the order of its own keys, strings that put these ids
	// as the index does, and would take another row for ids 3 and 20.
	taken(queueSchema, "read committed takes the first of the rows a descending sort ties", rc, queueSeed,
		`UPDATE t SET v = 0 WHERE worker IS NULL ORDER BY run_at DESC LIMIT 1`),
	taken(queueSchema, "an update takes the first of the rows a descending sort ties", rr, queueSeed,
		`UPDATE t SET v = 0 WHERE worker IS NULL ORDER BY run_at DESC LIMIT 1`),
	taken(queueSchema, "a delete takes the first of the rows a descending sort ties", ser, queueSeed,
		`DELETE FROM t WHERE worker LIKE 'w' ORDER BY run_at DESC LIMIT 1`),

	stoppedIn(enumSchema, "read committed takes the row of an ENUM's first member among rows its ORDER BY ties", rc, enumSeed,
		difftest.Q(0, `SELECT id FROM t WHERE b >= 5 AND b <= 9 ORDER BY b LIMIT 1 FOR UPDATE`), 1),
	stoppedIn(enumSchema, "a limited scan takes the row of an ENUM's first member among rows its ORDER BY ties", rr, enumSeed,
		difftest.Q(0, `SELECT id FROM t WHERE b >= 5 AND b <= 9 ORDER BY b LIMIT 1 FOR UPDATE`), 1),
	stoppedIn(setSchema, "read committed takes the row of a SET's first member among rows its ORDER BY ties", rc, setSeed,
		difftest.Q(0, `SELECT id FROM t WHERE b >= 5 AND b <= 9 ORDER BY b LIMIT 1 FOR UPDATE`), 1),
	stoppedIn(nameSchema, "read committed takes the row a collation puts first among rows its ORDER BY ties", rc, nameSeed,
		difftest.Q(0, `SELECT id FROM t WHERE b >= 5 AND b <= 9 ORDER BY b LIMIT 1 FOR UPDATE`), 1),
	taken(enumSchema, "read committed updates the row of an ENUM's first member among rows its ORDER BY ties", rc, enumSeed,
		`UPDATE t SET v = 77 WHERE b >= 5 AND b <= 9 ORDER BY b LIMIT 1`),
	taken(enumSchema, "a limited delete takes the row of an ENUM's first member among rows its ORDER BY ties", rr, enumSeed,
		`DELETE FROM t WHERE b >= 5 AND b <= 9 ORDER BY b LIMIT 1`),
	taken(nameSchema, "a limited update takes the row a collation puts first among rows its ORDER BY ties", rr, nameSeed,
		`UPDATE t SET v = 77 WHERE b >= 5 AND b <= 9 ORDER BY b LIMIT 1`),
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
	{
		// The scan waits at the entry (5, 2), which is gone once row 2's
		// writer commits it at a = 10. The row that fills the LIMIT is the
		// next entry's, row 4, and row 2 is left alone.
		Name:   "read committed passes an entry its row left and takes the next for a limit",
		Schema: scanSchema, Seed: scanSeed, Conns: 4,
		Steps: []difftest.Step{
			difftest.S(1, rc),
			difftest.S(1, `UPDATE t SET a = 10 WHERE id = 2`),
			difftest.S(0, rc),
			difftest.Q(0, `SELECT id FROM t WHERE a >= 5 AND a <= 10 LIMIT 1 FOR UPDATE`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, `UPDATE t SET v = 50 WHERE id = 2`),
			difftest.S(3, `UPDATE t SET v = 50 WHERE id = 4`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a read committed update with a limit passes an entry its row left",
		Schema: scanSchema, Seed: scanSeed, Conns: 3,
		Steps: []difftest.Step{
			difftest.S(1, rc),
			difftest.S(1, `UPDATE t SET a = 10 WHERE id = 2`),
			difftest.S(0, rc),
			difftest.S(0, `UPDATE t SET v = v + 100 WHERE a >= 5 AND a <= 10 LIMIT 1`),
			difftest.S(1, `COMMIT`),
			difftest.Q(0, `SELECT id, v FROM t WHERE id < 100 ORDER BY id`),
			difftest.S(2, rc),
			difftest.S(2, `UPDATE t SET v = 50 WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
}

// A write that goes row by row checks a row's foreign key as it writes the
// row. A key that refers to its own table makes that check read a row the
// write's scan has not reached, which the check locks and the write takes
// only when its scan comes to it.
var (
	selfSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, p INT, v INT NOT NULL DEFAULT 0, KEY (a), FOREIGN KEY (p) REFERENCES t (id))`}
	selfSeed   = []string{`INSERT INTO t (id, a) VALUES (1, 10), (2, 5), (4, 5), (6, 5), (8, 20)`,
		`INSERT INTO t (id, a) VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d)", 100+i, 1000+i) })}
)

var selfCases = []difftest.Case{
	taken(selfSchema, "repeatable read takes the rows of its LIMIT in scan order past a parent in its own table", rr, selfSeed,
		`UPDATE t SET p = 6, v = v + 1 WHERE a = 5 LIMIT 2`),
	taken(selfSchema, "read committed takes the rows of its LIMIT in scan order past a parent in its own table", rc, selfSeed,
		`UPDATE t SET p = 6, v = v + 1 WHERE a = 5 LIMIT 2`),
	taken(selfSchema, "repeatable read writes a parent in its own table once", rr, selfSeed,
		`UPDATE t SET p = 6, v = v + 1 WHERE a = 5`),
}

// The record a scan reads next may be held by another transaction, and the
// scan goes on from where it stands once it is granted.
var waitCases = []difftest.Case{
	{
		// The scan of the whole primary key reads row 9 before row 10, so a
		// read that fails on row 9 has locked nothing past it.
		Name:   "a scan of the primary key meets its rows in the order of the key",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (9, 0), (10, 0)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 9`),
			difftest.Q(0, `SELECT id FROM t FOR UPDATE NOWAIT`),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 10`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// The scan has updated row 2 when it waits for row 4, which is
		// deleted. Row 2 matches v > 0 no more, and still counts towards the
		// LIMIT, so the scan stops at row 1 and leaves row 3 alone.
		Name:   "a limited update counts the rows it wrote before a lock wait",
		Schema: scanSchema, Seed: scanSeed, Conns: 3,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.S(1, `DELETE FROM t WHERE id = 4`),
			difftest.S(0, rr),
			difftest.S(0, `UPDATE t SET v = -1 WHERE a IN (5, 10) AND v > 0 LIMIT 2`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, rr),
			difftest.S(2, `UPDATE t SET v = -9 WHERE id = 3`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `COMMIT`),
			difftest.Q(0, `SELECT id, v FROM t WHERE id < 100 ORDER BY id`),
		},
	},
}

// gapSchema's rows leave a free value on each side of every row, in the
// primary key and in the index on a alike.
var (
	gapSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL DEFAULT 0, KEY (a))`}
	gapSeed   = []string{`INSERT INTO t (id, a) VALUES (1, 1), (2, 2), (4, 4), (6, 6), (8, 8), (10, 10)`,
		`INSERT INTO t (id, a) VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d)", 100+i, 1000+i) })}
)

// behind is a case where conn 1 holds a row and conn 0 runs scan, which
// waits for the row. conn 1 then runs then, such as an insert next to the
// waiting scan.
func behind(name, hold string, scan difftest.Step, then string) difftest.Case {
	return behindIn(gapSchema, name, hold, scan, then)
}

// behindIn is behind for a table t of another schema.
func behindIn(schema []string, name, hold string, scan difftest.Step, then string) difftest.Case {
	return difftest.Case{Name: name, Schema: schema, Seed: gapSeed, Conns: 2, Steps: []difftest.Step{
		difftest.S(0, rr), difftest.S(1, rr),
		difftest.S(1, hold), scan, difftest.S(1, then),
		difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
	}}
}

const (
	holdSix  = `UPDATE t SET v = 1 WHERE id = 6`
	insertID = `INSERT INTO t (id, a) VALUES (%d, 3000)`
	insertA  = `INSERT INTO t (id, a) VALUES (3000, %d)`
)

// A scan holds the gaps it has passed while it waits for a record, and the
// gap before that record too. An insert there by the holder it waits for is
// a deadlock, and which of the two fails goes by what each has written and
// locked. An insert ahead of the scan goes through.
var gapCases = []difftest.Case{
	{
		Name:   "an insert behind a locking read waiting for a row is a deadlock",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)`},
		Seed:   []string{`INSERT INTO t (id) VALUES (1), (2), (4), (6), (8)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, holdSix),
			difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 7 FOR UPDATE`),
			difftest.S(1, `INSERT INTO t (id) VALUES (3)`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	behind("an insert behind an update waiting for a row is a deadlock", holdSix,
		difftest.S(0, `UPDATE t SET v = 2 WHERE id BETWEEN 2 AND 9`), fmt.Sprintf(insertID, 3)),
	behind("an insert just before the row a locking read waits for is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id FOR UPDATE`), fmt.Sprintf(insertID, 5)),
	behind("an insert just before the row an update waits for is a deadlock", holdSix,
		difftest.S(0, `UPDATE t SET v = 2 WHERE id BETWEEN 2 AND 9`), fmt.Sprintf(insertID, 5)),
	behind("an insert ahead of a waiting locking read goes through", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id FOR UPDATE`), fmt.Sprintf(insertID, 7)),
	behind("an insert behind a waiting scan of the whole table is a deadlock", holdSix,
		difftest.S(0, `UPDATE t SET v = 2`), fmt.Sprintf(insertID, 3)),
	behind("an insert behind a waiting scan with a limit is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id LIMIT 4 FOR UPDATE`), fmt.Sprintf(insertID, 3)),

	// The insert has put its row into the primary key before it waits at the
	// index's gap, and that undo record makes the read the lighter of the two.
	behind("an insert behind a waiting locking read of an index fails the read", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a FOR UPDATE`), fmt.Sprintf(insertA, 3)),
	behind("an insert just before the entry a locking read of an index waits at fails the read", holdSix,
		difftest.Q(0, `SELECT id, v FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a FOR UPDATE`), fmt.Sprintf(insertA, 5)),
	behind("an insert behind an update of an index's range waiting for a row is a deadlock", holdSix,
		difftest.S(0, `UPDATE t SET v = 2 WHERE a BETWEEN 2 AND 9`), fmt.Sprintf(insertA, 3)),
	behind("an insert ahead of a waiting locking read of an index goes through", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a FOR UPDATE`), fmt.Sprintf(insertA, 7)),
	behind("an insert into a range an update has read while it waits for the row past it is a deadlock", `UPDATE t SET v = 1 WHERE id = 10`,
		difftest.S(0, `UPDATE t SET v = 2 WHERE a BETWEEN 2 AND 9`), fmt.Sprintf(insertA, 7)),

	// MySQL reads an index backward for a descending ORDER BY, with no LIMIT
	// too, so the low end of the range is ahead of the scan.
	behind("an insert below a waiting descending locking read goes through", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 3)),
	behind("an insert below a waiting descending locking read of an index goes through", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 3)),
	// MySQL scans an index that holds every column a read needs in place of
	// the whole primary key, so an insert among the ids is ahead of the scan
	// when its value of a is.
	behind("an insert ahead of a waiting scan of a covering index goes through", holdSix,
		difftest.Q(0, `SELECT COUNT(id) FROM t FOR UPDATE`), fmt.Sprintf(insertID, 3)),
	{
		// The collation puts a before B, so MySQL waits at its first entry.
		// detest compares the bytes and reads B first.
		Name:   "an insert ahead of a waiting scan of an index a collation orders goes through",
		Schema: nameSchema, Seed: nameSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 9 WHERE id = 1`),
			difftest.S(0, `UPDATE t SET v = 0 WHERE b >= 5 AND b <= 9`),
			difftest.S(1, `INSERT INTO t VALUES (3000, 5, 'Bz', 0)`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},

	// MySQL reads o first and looks each of its rows up in t, so it holds no
	// gap between them.
	{
		Name:   "an insert behind a waiting update that joins another table goes through",
		Schema: append([]string{`CREATE TABLE o (id INT PRIMARY KEY)`}, gapSchema...),
		Seed:   append([]string{`INSERT INTO o VALUES (2), (4), (6), (8)`}, gapSeed...),
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, holdSix),
			difftest.S(0, `UPDATE t JOIN o ON o.id = t.id SET t.v = 2 WHERE t.id BETWEEN 2 AND 9`),
			difftest.S(1, fmt.Sprintf(insertID, 3)),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "an insert behind a waiting update searching by a subquery's rows goes through",
		Schema: append([]string{`CREATE TABLE o (id INT PRIMARY KEY)`}, gapSchema...),
		Seed:   append([]string{`INSERT INTO o VALUES (2), (4), (6), (8)`}, gapSeed...),
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, holdSix),
			difftest.S(0, `UPDATE t SET v = 2 WHERE id BETWEEN 2 AND 9 AND id IN (SELECT id FROM o)`),
			difftest.S(1, fmt.Sprintf(insertID, 3)),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},

	// MySQL reads an IN list in the order of its values, not as written.
	behind("a locking read of an IN list waits before it locks the greater ids", `UPDATE t SET v = 1 WHERE id = 4`,
		difftest.Q(0, `SELECT id FROM t WHERE id IN (8, 4) ORDER BY id FOR UPDATE`), `UPDATE t SET v = 1 WHERE id = 8`),
	behind("an update of an IN list waits before it locks the greater values", `UPDATE t SET v = 1 WHERE id = 4`,
		difftest.S(0, `UPDATE t SET v = 2 WHERE a IN (8, 4)`), `UPDATE t SET v = 1 WHERE id = 8`),
	behind("an insert next to a value an IN list has read is a deadlock", `UPDATE t SET v = 1 WHERE id = 8`,
		difftest.S(0, `UPDATE t SET v = 2 WHERE a IN (8, 4)`), fmt.Sprintf(insertA, 3)),
	behind("an insert past a value an IN list has read is a deadlock", `UPDATE t SET v = 1 WHERE id = 8`,
		difftest.S(0, `UPDATE t SET v = 2 WHERE a IN (4, 8)`), fmt.Sprintf(insertA, 5)),

	// A scan that fails keeps the gaps of the records it was granted, and
	// not the one of the record it was refused.
	refused("an insert behind the row that failed a NOWAIT read waits",
		`SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id FOR UPDATE NOWAIT`, fmt.Sprintf(insertID, 3)),
	refused("an insert just before the row that failed a NOWAIT read goes through",
		`SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id FOR UPDATE NOWAIT`, fmt.Sprintf(insertID, 5)),
	// The entry of the index was granted, and the read fails on its row.
	refused("an insert just before the entry whose row failed a NOWAIT read waits",
		`SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a FOR UPDATE NOWAIT`, fmt.Sprintf(insertA, 5)),
}

// refused is a case where conn 1 holds row 6 and the NOWAIT read of conn 0
// fails on it. conn 0 keeps its transaction open while conn 1 runs insert.
func refused(name, read, insert string) difftest.Case {
	return difftest.Case{Name: name, Schema: gapSchema, Seed: gapSeed, Conns: 2, Steps: []difftest.Step{
		difftest.S(0, rr), difftest.S(1, rr),
		difftest.S(1, holdSix), difftest.Q(0, read), difftest.S(1, insert),
		difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`),
	}}
}

// passed is a case that runs stmt on conn 0 in a transaction begun by begin
// and then has conn 1 read which rows of t it left free, and run writes, the
// ones that go through first and at most one that waits last.
func passed(name, begin string, stmt difftest.Step, writes ...string) difftest.Case {
	return passedIn(gapSchema, gapSeed, name, begin, stmt, writes...)
}

// put is an insert at a in the index of gapSchema, under an id of its own.
func put(a int) string {
	return fmt.Sprintf(`INSERT INTO t (id, a) VALUES (%d, %d)`, 3000+a, a)
}

// passedIn is passed for a table t of another schema.
func passedIn(schema, seed []string, name, begin string, stmt difftest.Step, writes ...string) difftest.Case {
	steps := []difftest.Step{difftest.S(0, begin), stmt, difftest.S(1, rc),
		difftest.Q(1, `SELECT id FROM t WHERE id IN (1, 2, 4, 6, 8, 10) ORDER BY id FOR UPDATE SKIP LOCKED`)}
	for _, w := range writes {
		steps = append(steps, difftest.S(1, w))
	}
	steps = append(steps, difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`))
	return difftest.Case{Name: name, Schema: schema, Seed: seed, Conns: 2, Steps: steps}
}

// met is a case where conn 1 runs hold and conn 0 runs scan, which may wait
// for conn 1. Conn 1 then commits, and conn 2 reads which rows conn 0 left
// free.
func met(name, begin, hold string, scan difftest.Step) difftest.Case {
	return difftest.Case{Name: name, Schema: gapSchema, Seed: gapSeed, Conns: 3, Steps: []difftest.Step{
		difftest.S(0, begin), difftest.S(1, begin),
		difftest.S(1, hold), scan, difftest.S(1, `COMMIT`),
		difftest.S(2, rc),
		difftest.Q(2, `SELECT id FROM t WHERE id IN (1, 2, 4, 6, 8, 10) ORDER BY id FOR UPDATE SKIP LOCKED`),
		difftest.S(2, `COMMIT`), difftest.S(0, `COMMIT`),
		difftest.Q(0, `SELECT id, a, v FROM t WHERE id < 100 ORDER BY id`),
	}}
}

var (
	// pairSchema's index on (a, b) holds two values of a with free values of
	// b between its entries.
	pairSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT NOT NULL, v INT NOT NULL DEFAULT 0, KEY (a, b))`}
	pairSeed   = []string{`INSERT INTO t (id, a, b) VALUES (1, 1, 2), (2, 1, 4), (4, 3, 2), (6, 3, 4), (8, 3, 6), (10, 5, 2)`,
		`INSERT INTO t (id, a, b) VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d, 0)", 100+i, 1000+i) })}

	uniqueSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL DEFAULT 0, UNIQUE KEY (a))`}

	outerSchema = append([]string{`CREATE TABLE o (id INT PRIMARY KEY, n INT NOT NULL)`}, gapSchema...)
	outerSeed   = append([]string{`INSERT INTO o VALUES (1, 6)`}, gapSeed...)
)

const (
	holdTwo  = `UPDATE t SET v = 1 WHERE id = 2`
	holdFour = `UPDATE t SET v = 1 WHERE id = 4`
)

// MySQL reads an index from its end for an ORDER BY that index gives in a
// descending order, with a LIMIT or without. It then holds the gap above the
// range and not the record there, and reads the record below the range to
// find that it ended, which stays locked with the gap below it.
var backwardCases = []difftest.Case{
	passed("a descending locking read of an index locks the entry below its range", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`), put(11), put(3)),
	passed("a descending locking read of an index leaves the gap past the entry below its range", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`), put(1), put(9)),
	passed("a descending locking read of the primary key locks the row below its range", rr,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 11), fmt.Sprintf(insertID, 3)),
	passed("a descending read at serializable locks the row below its range", ser,
		difftest.Q(0, `SELECT id, v FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC`), fmt.Sprintf(insertID, 11), fmt.Sprintf(insertID, 3)),
	passed("a descending update locks the row below its range", rr,
		difftest.S(0, `UPDATE t SET v = 1 WHERE id BETWEEN 5 AND 9 ORDER BY id DESC`), fmt.Sprintf(insertID, 11), fmt.Sprintf(insertID, 3)),
	passed("a descending delete locks the entry below its range", rr,
		difftest.S(0, `DELETE FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC`), put(11), put(3)),
	passed("a descending locking read from the start of an index locks nothing below it", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a <= 4 ORDER BY a DESC FOR UPDATE`), put(7), put(0)),
	passed("a descending locking read to the end of the primary key locks past its last row", rr,
		difftest.Q(0, `SELECT id FROM t WHERE id >= 498 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 7), `INSERT INTO t (id, a) VALUES (9000, 3000)`),
	passed("a descending locking read of a range with no entry locks the entry below", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 11 AND 14 ORDER BY a DESC FOR UPDATE`), put(7), put(9)),
	passed("a descending locking read that takes no row locks the row below its range", rr,
		difftest.Q(0, `SELECT id, v FROM t WHERE id BETWEEN 5 AND 9 AND v > 100 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 11), fmt.Sprintf(insertID, 3)),
	// The condition on a is asked of the entry below the range before its row
	// is read, unless the index holds all the read needs.
	passed("a descending locking read past its index leaves the row of the entry below its range", rr,
		difftest.Q(0, `SELECT id, v FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`), put(11), put(3)),
	passed("a descending shared read of an index that holds its columns locks no row", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR SHARE`), put(11), put(3)),

	passed("a descending locking read stops at its limit", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 3 AND 9 ORDER BY a DESC LIMIT 2 FOR UPDATE`), put(3), put(5)),
	passed("a descending locking read with a limit leaves the row above its range", rr,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 3 AND 9 ORDER BY id DESC LIMIT 1 FOR UPDATE`), fmt.Sprintf(insertID, 11), fmt.Sprintf(insertID, 9)),
	passed("a descending locking read its limit does not stop locks the entry below its range", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC LIMIT 5 FOR UPDATE`), put(11), put(3)),
	passed("a descending locking read in a select list stops at its limit", rr,
		difftest.Q(0, `SELECT (SELECT id FROM t WHERE a BETWEEN 3 AND 9 ORDER BY a DESC LIMIT 1 FOR UPDATE) AS k`), put(3), put(9)),
	passed("a descending update stops at its limit", rr,
		difftest.S(0, `UPDATE t SET v = 1 WHERE a BETWEEN 3 AND 9 ORDER BY a DESC LIMIT 2`), put(3), put(5)),
	passed("a descending delete stops at its limit", rr,
		difftest.S(0, `DELETE FROM t WHERE id BETWEEN 3 AND 9 ORDER BY id DESC LIMIT 1`), fmt.Sprintf(insertID, 5), fmt.Sprintf(insertID, 7)),

	// A lookup of one value by an ORDER BY of the primary key.
	passed("a descending locking read of one value locks the entry below it", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a = 6 ORDER BY id DESC FOR UPDATE`), put(9), put(3)),
	passed("a descending locking read past its index of one value locks the row below it", rr,
		difftest.Q(0, `SELECT id, v FROM t WHERE a = 6 ORDER BY id DESC FOR UPDATE`), put(9), put(7)),
	passed("a descending locking read that finds no entry of a value locks the gap of the entry below", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a = 5 ORDER BY id DESC FOR UPDATE`), put(7), put(3)),
	passed("a descending update that finds no entry of a value locks the entry below", rr,
		difftest.S(0, `UPDATE t SET v = 1 WHERE a = 5 ORDER BY id DESC`), put(7), put(3)),

	// Ranges of one whole key each are read from the highest, each forward,
	// when the ORDER BY does not tell their entries apart.
	passed("a descending locking read of an IN list locks nothing below its values", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a IN (4, 8) ORDER BY a DESC FOR UPDATE`), put(1), put(3)),
	passed("a descending locking read of an IN list by the primary key too locks the entry below each value", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a IN (4, 8) ORDER BY a DESC, id DESC FOR UPDATE`), put(11), put(1)),
	passedIn(pairSchema, pairSeed, "a descending locking read of an IN list on a part of its index locks the entry below each value", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a IN (3, 5) ORDER BY a DESC FOR UPDATE`), `INSERT INTO t (id, a, b) VALUES (3000, 1, 1)`, `INSERT INTO t (id, a, b) VALUES (3001, 1, 3)`),
	passedIn(pairSchema, pairSeed, "a locking read descending by the second column of its index locks the entry below its range", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a = 3 AND b >= 4 ORDER BY b DESC FOR UPDATE`), `INSERT INTO t (id, a, b) VALUES (3000, 5, 3)`, `INSERT INTO t (id, a, b) VALUES (3001, 3, 1)`),
	passedIn(uniqueSchema, gapSeed, "a descending locking read of a unique index locks the entry below its range", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`), `INSERT INTO t (id, a) VALUES (3000, 11)`, `INSERT INTO t (id, a) VALUES (3001, 3)`),

	// Read Committed keeps the record below the range too, unless the read
	// asks its condition of the index and goes to the rows for the rest.
	passed("read committed keeps the entry below a descending locking read of an index", rc,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 7)),
	passed("read committed keeps the row below a descending locking read of the primary key", rc,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 7)),
	passed("read committed keeps the row below a descending locking read that takes no row", rc,
		difftest.Q(0, `SELECT id, v FROM t WHERE id BETWEEN 5 AND 9 AND v > 100 ORDER BY id DESC FOR UPDATE`)),
	passed("read committed releases the entry below a descending locking read past its index", rc,
		difftest.Q(0, `SELECT id, v FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`)),
	passed("read committed keeps the row below a descending locking read of one value", rc,
		difftest.Q(0, `SELECT id, v FROM t WHERE a = 6 ORDER BY id DESC FOR UPDATE`)),
	passed("read committed locks nothing for a descending locking read that finds no entry of a value", rc,
		difftest.Q(0, `SELECT id FROM t WHERE a = 5 ORDER BY id DESC FOR UPDATE`)),
	passed("read committed keeps the row below a descending update of the primary key", rc,
		difftest.S(0, `UPDATE t SET v = 1 WHERE id BETWEEN 5 AND 9 ORDER BY id DESC`)),
	passed("read committed keeps the row below a descending update of an index", rc,
		difftest.S(0, `UPDATE t SET v = 1 WHERE a BETWEEN 5 AND 9 ORDER BY a DESC`)),
	passed("read committed keeps the row below a descending delete", rc,
		difftest.S(0, `DELETE FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC`)),
	passed("read committed locks nothing below a descending locking read its limit stops", rc,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC LIMIT 2 FOR UPDATE`)),

	// The record below the range may be held.
	met("a descending locking read waits for the row below its range", rr, holdFour,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE`)),
	met("a descending locking read of an index waits for the row below its range", rr, holdFour,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`)),
	met("a descending locking read does not wait for the row above its range", rr, `UPDATE t SET v = 1 WHERE id = 10`,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE`)),
	met("a descending locking read that skips the row below its range locks the next", rr, holdFour,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE SKIP LOCKED`)),
	met("a descending NOWAIT read fails on the row below its range", rr, holdFour,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE NOWAIT`)),
	met("a descending locking read goes past an entry below its range that its row left", rr, `UPDATE t SET a = 3000 WHERE id = 4`,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE`)),
	met("read committed waits for the row below a descending locking read", rc, holdFour,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE`)),
	met("read committed waits for the row below a descending delete", rc, holdFour,
		difftest.S(0, `DELETE FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC`)),
	// InnoDB hands an UPDATE through the primary key the committed row before
	// it waits, and that one is out of the range.
	met("read committed does not wait for the row below a descending update of the primary key", rc, holdFour,
		difftest.S(0, `UPDATE t SET v = 2 WHERE id BETWEEN 5 AND 9 ORDER BY id DESC`)),
	met("read committed waits for the row below a descending update of an index", rc, holdFour,
		difftest.S(0, `UPDATE t SET v = 2 WHERE a BETWEEN 5 AND 9 ORDER BY a DESC`)),

	{
		Name:   "read committed leaves a row put behind a waiting descending delete",
		Schema: gapSchema, Seed: gapSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc), difftest.S(1, rc),
			difftest.S(1, holdFour),
			difftest.S(0, `DELETE FROM t WHERE a BETWEEN 3 AND 9 ORDER BY a DESC`),
			difftest.S(1, put(9)),
			difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "read committed leaves a row put behind a waiting descending update with a limit",
		Schema: gapSchema, Seed: gapSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc), difftest.S(1, rc),
			difftest.S(1, holdSix),
			difftest.S(0, `UPDATE t SET v = v + 2 WHERE a BETWEEN 3 AND 9 ORDER BY a DESC LIMIT 2`),
			difftest.S(1, put(9)),
			difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
			difftest.Q(0, `SELECT id, v FROM t WHERE id < 100 OR id = 3009 ORDER BY id`),
		},
	},
	{
		Name:   "read committed leaves a row put behind a waiting descending locking read",
		Schema: gapSchema, Seed: gapSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc), difftest.S(1, rc),
			difftest.S(1, holdTwo),
			difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 3 AND 9 ORDER BY a DESC FOR UPDATE`),
			difftest.S(1, put(7)),
			difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
		},
	},

	// The gap is held from above the range down to the entry below the one
	// the scan waits for.
	behind("an insert above the row a descending locking read waits for is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 7)),
	behind("an insert at the top of the range a descending locking read has read is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 9)),
	behind("an insert just below the row a descending locking read waits for is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 5)),
	behind("an insert above the range of a waiting descending locking read goes through", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 11)),
	behind("an insert above the entry a descending locking read of an index waits for is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 7)),
	behind("an insert just below the entry a descending locking read of an index waits for is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 5)),
	behind("an insert behind a waiting descending read with a limit is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC LIMIT 3 FOR UPDATE`), fmt.Sprintf(insertID, 7)),
	behind("an insert behind a waiting descending update is a deadlock", holdSix,
		difftest.S(0, `UPDATE t SET v = 2 WHERE a BETWEEN 2 AND 9 ORDER BY a DESC`), fmt.Sprintf(insertA, 7)),
	// The delete has written row 8 by then, which counts in the choice of the
	// transaction that fails.
	behind("an insert behind a waiting descending delete is a deadlock", holdSix,
		difftest.S(0, `DELETE FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC`), fmt.Sprintf(insertID, 7)),
	behind("an insert into a range a descending locking read has read while it waits below it is a deadlock", holdTwo,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 3 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 5)),
	behind("an update of the greater value of an IN list a descending read waits in is a deadlock", holdFour,
		difftest.Q(0, `SELECT id FROM t WHERE a IN (4, 8) ORDER BY a DESC FOR UPDATE`), `UPDATE t SET v = 1 WHERE id = 8`),
	behind("a descending locking read of an IN list waits before it locks the lesser values", `UPDATE t SET v = 1 WHERE id = 8`,
		difftest.Q(0, `SELECT id FROM t WHERE a IN (4, 8) ORDER BY a DESC FOR UPDATE`), holdFour),

	{
		// The transaction's own old entry (4, 4) stays in the index until it
		// commits, so the gap below the range ends there.
		Name:   "a descending locking read stops its gap at an entry the transaction moved",
		Schema: gapSchema, Seed: gapSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE t SET a = 5 WHERE id = 4`),
			difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 6 AND 8 ORDER BY a DESC FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, fmt.Sprintf(insertA, 3)),
			difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`),
		},
	},

	// detest does not follow the direction MySQL reads these in, and takes the
	// gap once it has read the whole range. An insert ahead of MySQL's scan
	// goes through.
	behind("an insert above a waiting DISTINCT read in a descending order goes through", holdSix,
		difftest.Q(0, `SELECT DISTINCT a FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 7)),
	behind("an insert below a waiting GROUP BY read in a descending order goes through", holdSix,
		difftest.Q(0, `SELECT a, COUNT(*) FROM t WHERE a BETWEEN 2 AND 9 GROUP BY a ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 3)),
	{
		Name:   "an insert below a waiting descending update searching by a subquery's rows goes through",
		Schema: append([]string{`CREATE TABLE o (id INT PRIMARY KEY)`}, gapSchema...),
		Seed:   append([]string{`INSERT INTO o VALUES (2), (4), (6), (8)`}, gapSeed...),
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr), difftest.S(1, rr),
			difftest.S(1, holdSix),
			difftest.S(0, `UPDATE t SET v = 2 WHERE id BETWEEN 2 AND 9 AND id IN (SELECT id FROM o) ORDER BY id DESC`),
			difftest.S(1, fmt.Sprintf(insertID, 3)),
			difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
		},
	},
}

// lighter is a deadlock of a shared reader of an index of schema on a and a
// writer of the value it read. The reader holds one lock struct less than it
// would with the row's, which makes it the lighter of the two.
func lighter(name string, schema []string) difftest.Case {
	return difftest.Case{Name: name, Schema: schema, Seed: gapSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc), difftest.S(1, rc),
			difftest.Q(0, `SELECT id FROM t WHERE a = 6 FOR SHARE`),
			difftest.S(1, holdTwo),
			difftest.S(1, `UPDATE t SET a = 11 WHERE id = 6`),
			difftest.S(0, `UPDATE t SET v = 2 WHERE id = 2`),
			difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`),
			difftest.Q(1, `SELECT id, a, v FROM t WHERE id < 100 ORDER BY id`),
		},
	}
}

// beside is a case where conn 0 runs first and conn 1 then, each in a
// transaction begin starts, and both commit.
func beside(schema, seed []string, name, begin string, first difftest.Step, then ...difftest.Step) difftest.Case {
	steps := append([]difftest.Step{difftest.S(0, begin), difftest.S(1, begin), first}, then...)
	return difftest.Case{Name: name, Schema: schema, Seed: seed, Conns: 2,
		Steps: append(steps, difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`), difftest.Q(1, `SELECT * FROM t WHERE id < 100 ORDER BY id`))}
}

// MySQL serves a shared locking read from a secondary index alone when that
// index, with the primary key its entries end in, holds every column the read
// uses. It locks the entries and the gaps around them, and no row. A statement
// that looks a row up by its primary key goes to the row at once, so it passes
// the read, unless it moves or deletes the entry.
func coveredCases(iso, begin string) []difftest.Case {
	covering := []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, KEY (a))`}
	one, some := difftest.Q(0, `SELECT id FROM t WHERE a = 6 FOR SHARE`), difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 FOR SHARE`)
	write := difftest.S(1, holdSix)
	var cases []difftest.Case
	addIn := func(schema, seed []string, name string, first difftest.Step, then ...difftest.Step) {
		cases = append(cases, beside(schema, seed, iso+" "+name, begin, first, then...))
	}
	add := func(name string, first difftest.Step, then ...difftest.Step) {
		addIn(outerSchema, outerSeed, name, first, then...)
	}
	for _, r := range []struct {
		kind string
		read difftest.Step
	}{{"a value", one}, {"a range", some}} {
		add("an update by the primary key passes a shared read of an index alone by "+r.kind, r.read, write, difftest.S(1, `UPDATE t SET v = 2 WHERE id = 6`))
		add("an update by the primary key waits to move an entry a shared read holds by "+r.kind, r.read, difftest.S(1, `UPDATE t SET a = 11 WHERE id = 6`))
		add("a delete by the primary key waits for an entry a shared read holds by "+r.kind, r.read, difftest.S(1, `DELETE FROM t WHERE id = 6`))
		add("a NOWAIT read by the primary key passes a shared read of an index alone by "+r.kind, r.read, difftest.Q(1, `SELECT v FROM t WHERE id = 6 FOR UPDATE NOWAIT`))
		add("a SKIP LOCKED read by the primary key takes the row of an entry a shared read holds by "+r.kind, r.read, difftest.Q(1, `SELECT v FROM t WHERE id = 6 FOR UPDATE SKIP LOCKED`))
	}
	add("an update by the primary key passes the entry past a shared read's range", some, difftest.S(1, `UPDATE t SET v = 1 WHERE id = 10`))
	add("a shared read of an index alone passes an update by the primary key", difftest.S(0, holdSix), difftest.Q(1, some.SQL))
	add("a shared read of an index alone passes a read by the primary key", difftest.Q(0, `SELECT v FROM t WHERE id = 6 FOR UPDATE`), difftest.Q(1, one.SQL))
	add("a NOWAIT shared read of an index alone passes an update by the primary key", difftest.S(0, holdSix), difftest.Q(1, `SELECT id FROM t WHERE a = 6 FOR SHARE NOWAIT`))
	add("a SKIP LOCKED shared read of an index alone takes a row held by its primary key", difftest.S(0, holdSix), difftest.Q(1, `SELECT id FROM t WHERE a BETWEEN 5 AND 9 FOR SHARE SKIP LOCKED`))
	add("a shared read of an index alone waits for an entry its row leaves", difftest.S(0, `UPDATE t SET a = 11 WHERE id = 6`), difftest.Q(1, some.SQL))
	add("a shared read of an index alone waits for the entry of a deleted row", difftest.S(0, `DELETE FROM t WHERE id = 6`), difftest.Q(1, some.SQL))
	add("a transaction updates again by the primary key the row of an entry a shared read holds", difftest.S(1, holdSix), one, difftest.S(1, `UPDATE t SET v = 2 WHERE id = 6`),
		difftest.S(1, `INSERT INTO t (id, a) VALUES (6, 6) ON DUPLICATE KEY UPDATE v = 3`))
	add("an update by the primary key passes a count over an index", difftest.Q(0, `SELECT COUNT(*) FROM t WHERE a BETWEEN 5 AND 9 FOR SHARE`), write)
	add("an update by the primary key passes a shared read of an IN list", difftest.Q(0, `SELECT id FROM t WHERE a IN (4, 6) FOR SHARE`), write)
	add("an update by the primary key passes a shared read with a limit", difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 4 AND 9 ORDER BY a LIMIT 2 FOR SHARE`), write)
	add("an update by the primary key passes an insert from a select of an index", difftest.S(0, `INSERT INTO o SELECT id + 10, a FROM t WHERE a = 6`), write)
	addIn(uniqueSchema, gapSeed, "an update by the primary key passes a shared read of a unique index alone", one, write)
	addIn(pairSchema, pairSeed, "an update by the primary key passes a shared read of a part of an index", difftest.Q(0, `SELECT b FROM t WHERE a = 3 FOR SHARE`), write)
	addIn(covering, gapSeed, "a read by the primary key passes a shared read of an index that holds the row", difftest.Q(0, `SELECT * FROM t WHERE a = 6 FOR SHARE`), difftest.Q(1, `SELECT a FROM t WHERE id = 6 FOR UPDATE`))

	// A read that goes to the rows locks them.
	add("an update by the primary key waits for an exclusive read of an index", difftest.Q(0, `SELECT id FROM t WHERE a = 6 FOR UPDATE`), write)
	add("an update by the primary key waits for a shared read past its index", difftest.Q(0, `SELECT id, v FROM t WHERE a = 6 FOR SHARE`), write)
	add("an update by the primary key waits for a shared read whose condition is past its index", difftest.Q(0, `SELECT id FROM t WHERE a = 6 AND v = 0 FOR SHARE`), write)
	add("an update by the primary key waits for a transaction that read the row after its entry", one, difftest.Q(0, `SELECT v FROM t WHERE id = 6 FOR SHARE`), write)
	// MySQL reads these by the entries too, by its optimizer's choice and in
	// ways detest finds no index for.
	add("a scan of an index waits for a shared read of it", some, difftest.Q(1, `SELECT id FROM t WHERE a + 0 = 6 FOR UPDATE`))
	add("a NOWAIT scan of an index fails on a shared read of it", some, difftest.Q(1, `SELECT id FROM t WHERE a + 0 = 6 FOR UPDATE NOWAIT`))
	add("an update by a negated condition waits for a shared read of an index", some, difftest.S(1, `UPDATE t SET v = 1 WHERE NOT (a > 7)`))
	add("an update by a range of the primary key and a negated condition waits for a shared read of an index", some, difftest.S(1, `UPDATE t SET v = 1 WHERE id > 0 AND NOT (a > 7)`))
	add("a read by a subquery's value waits for a shared read of an index", some, difftest.Q(1, `SELECT v FROM t WHERE a = (SELECT n FROM o WHERE id = 1) FOR UPDATE`))
	add("an update by the key of a join waits for a shared read of an index", some, difftest.S(1, `UPDATE t JOIN o ON t.a = o.n SET t.v = 1 WHERE o.id = 1`))
	add("a read grouped by an index waits for a shared read of it", some, difftest.Q(1, `SELECT a, COUNT(v) FROM t GROUP BY a HAVING a = 6 FOR UPDATE`))
	add("a scan of an index waits for a shared read of it though the transaction has the row by its primary key", difftest.S(1, holdSix), one, difftest.Q(1, `SELECT id FROM t WHERE a + 0 = 6 FOR UPDATE`))
	add("a shared read of an index waits for a scan of it", difftest.Q(0, `SELECT id FROM t WHERE a + 0 = 6 FOR UPDATE`), difftest.Q(1, some.SQL))
	add("a shared read of an index waits for a scan of it by a transaction that updated the row before", difftest.S(0, holdSix),
		difftest.Q(0, `SELECT id FROM t WHERE a + 0 = 6 FOR UPDATE`), difftest.Q(1, one.SQL))
	return cases
}

// An insert of a key the primary key holds finds the record and fails on it
// without asking for the gap around it. A value an index holds is put beside
// it, into the gap, and one of a unique index waits for the record.
var duplicateCases = []difftest.Case{
	behind("an insert of a row the transaction put where a locking read waits is a duplicate", fmt.Sprintf(insertID, 5),
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id FOR UPDATE`), fmt.Sprintf(insertID, 5)),
	behind("an insert of a row a descending locking read waits for is a duplicate", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 ORDER BY id DESC FOR UPDATE`), fmt.Sprintf(insertID, 6)),
	{
		Name:   "an insert of a row a shared locking read holds is a duplicate",
		Schema: gapSchema, Seed: gapSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr), difftest.S(1, rr),
			difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 2 AND 9 FOR SHARE`),
			difftest.S(1, fmt.Sprintf(insertID, 4)),
			difftest.S(0, `COMMIT`), difftest.S(1, `COMMIT`),
		},
	},
	behindIn(uniqueSchema, "an insert of a unique value a descending locking read waits for is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 6)),
	behind("an insert of a value a descending locking read of an index waits for is a deadlock", holdSix,
		difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 2 AND 9 ORDER BY a DESC FOR UPDATE`), fmt.Sprintf(insertA, 6)),
}

// victim is a case where write takes a part of the rows at a = 10 before it
// waits for one conn 1 holds, and conn 1 then inserts into the gap behind it.
// InnoDB rolls the lighter transaction back. MySQL changes the rows as it
// scans them when it drops the ORDER BY, which makes conn 0 the heavier.
func victim(name, write string) difftest.Case {
	return difftest.Case{Name: name, Schema: fixedSchema, Seed: fixedSeed, Conns: 2, Steps: []difftest.Step{
		difftest.S(0, rr), difftest.S(1, rr),
		difftest.S(1, `UPDATE t SET v = 0 WHERE id = 1`), difftest.S(0, write),
		difftest.S(1, `INSERT INTO t VALUES (3000, 10, 0, 0)`),
		difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
		difftest.Q(0, `SELECT id, v FROM t WHERE a = 10 ORDER BY id`),
	}}
}

var victimCases = []difftest.Case{
	victim("an update ordered by the column it fixes changes the rows as it scans them", `UPDATE t SET v = 9 WHERE a = 10 ORDER BY a LIMIT 3`),
	victim("an update ordered descending by the column it fixes changes the rows as it scans them", `UPDATE t SET v = 9 WHERE a = 10 ORDER BY a DESC LIMIT 3`),
	victim("an update of every row ordered by the column it fixes changes them as it scans them", `UPDATE t SET v = 9 WHERE a = 10 ORDER BY a`),
	victim("an update of every row ordered descending by the column it fixes changes them as it scans them", `UPDATE t SET v = 9 WHERE a = 10 ORDER BY a DESC`),
	victim("a delete ordered by the column it fixes deletes the rows as it scans them", `DELETE FROM t WHERE a = 10 ORDER BY a LIMIT 3`),
	victim("a delete ordered descending by the column it fixes deletes the rows as it scans them", `DELETE FROM t WHERE a = 10 ORDER BY a DESC LIMIT 3`),
	victim("an update ordered by the next column reads the rows before it changes any", `UPDATE t SET v = 9 WHERE a = 10 ORDER BY b LIMIT 3`),
}

var (
	// The index on (a, b) holds the rows of fixedSeed at a = NULL as 4, 2 and
	// at a = 10 as 3, 6, 1, 8, which is not the order of their ids.
	fixedSchema = []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT, b INT NOT NULL, v INT NOT NULL, KEY (a, b))`}
	fixedSeed   = []string{`INSERT INTO t VALUES (1, 10, 2, 1), (2, NULL, 2, 2), (3, 10, 1, 3), (4, NULL, 1, 4), (6, 10, 1, 6), (8, 10, 7, 8)`,
		`INSERT INTO t VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d, 0, 0)", 100+i, 1000+i) })}
)

// MySQL drops an ORDER BY of columns the WHERE fixes to a value, DESC or not,
// and stops a forward scan at the LIMIT as without one. It does not take a
// column NULL fixes for such a constant. A SELECT sorts by it, and an UPDATE
// or a DELETE reads the index from its end for it.
func fixedCases(iso, begin string) []difftest.Case {
	return []difftest.Case{
		stopped(iso+" stops a read ordered descending by the column it fixes", begin, tiedSeed,
			difftest.Q(0, `SELECT v FROM t WHERE a = 10 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 10, 9),
		stopped(iso+" stops a read ordered descending by the column BETWEEN one value fixes", begin, tiedSeed,
			difftest.Q(0, `SELECT v FROM t WHERE a BETWEEN 10 AND 10 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 10, 9),
		stopped(iso+" stops an update ordered descending by the column it fixes", begin, tiedSeed,
			difftest.S(0, `UPDATE t SET v = 0 WHERE a = 10 ORDER BY a DESC LIMIT 1`), 10, 9),
		stopped(iso+" stops a delete ordered descending by the column it fixes", begin, tiedSeed,
			difftest.S(0, `DELETE FROM t WHERE a = 10 ORDER BY a DESC LIMIT 1`), 10, 9),
		stopped(iso+" reads a range forward for a descending order by another column it fixes", begin, tiedSeed,
			difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 10 AND 12 AND v = 10 ORDER BY v DESC LIMIT 1 FOR UPDATE`), 7, 8, 10),
		stoppedIn(fixedSchema, iso+" stops a read ordered descending by the leading column it fixes", begin, fixedSeed,
			difftest.Q(0, `SELECT id FROM t WHERE a = 10 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 1, 6, 8, 3),
		stoppedIn(fixedSchema, iso+" stops an update ordered descending by the leading column it fixes", begin, fixedSeed,
			difftest.S(0, `UPDATE t SET v = 0 WHERE a = 10 ORDER BY a DESC LIMIT 1`), 1, 6, 8, 3),
		stoppedIn(fixedSchema, iso+" reads a range past the column it fixes from its end with a limit", begin, fixedSeed,
			difftest.Q(0, `SELECT id FROM t WHERE a = 10 AND b > 1 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 6, 1, 8),
		stoppedIn(fixedSchema, iso+" reads a range past the column it fixes forward without a limit", begin, fixedSeed,
			difftest.Q(0, `SELECT id FROM t WHERE a = 10 AND b > 1 ORDER BY a DESC FOR UPDATE`), 6, 1),
		stoppedIn(fixedSchema, iso+" updates a range past the column it fixes forward with a limit", begin, fixedSeed,
			difftest.S(0, `UPDATE t SET v = 0 WHERE a = 10 AND b > 1 ORDER BY a DESC LIMIT 1`), 6, 8, 1),
		stoppedIn(fixedSchema, iso+" sorts a read ordered descending by a column NULL fixes", begin, fixedSeed,
			difftest.Q(0, `SELECT id FROM t WHERE a IS NULL ORDER BY a DESC, b DESC LIMIT 1 FOR UPDATE`), 4),
		stoppedIn(fixedSchema, iso+" reads an index from its end for an update ordered descending by a column NULL fixes", begin, fixedSeed,
			difftest.S(0, `UPDATE t SET v = 0 WHERE a IS NULL ORDER BY a DESC LIMIT 1`), 4, 2),
		stoppedIn(fixedSchema, iso+" sorts an update of NULLs ordered descending by the next column", begin, fixedSeed,
			difftest.S(0, `UPDATE t SET v = 0 WHERE a IS NULL ORDER BY b DESC LIMIT 1`), 4),
		// <=> with NULL written out is as IS NULL for a column of numbers.
		stoppedIn(fixedSchema, iso+" sorts a read ordered descending by a number <=> NULL fixes", begin, fixedSeed,
			difftest.Q(0, `SELECT id FROM t WHERE a <=> NULL ORDER BY a DESC, b DESC LIMIT 1 FOR UPDATE`), 4),
	}
}

// late is a case where conn 1 holds the row at b = 6 of a table t of schema,
// whose rows have b at 2, 4, 6, 8 and 10 and part in the column p, and conn
// 0's scan waits for it when conn 1 inserts a row at b.
func late(name, column, index, part, scan string, b int) difftest.Case {
	return difftest.Case{Name: name, Conns: 2,
		Schema: []string{fmt.Sprintf(`CREATE TABLE t (id INT%s, b INT NOT NULL, p %s NOT NULL, v INT NOT NULL DEFAULT 0, %s)`, map[bool]string{true: " PRIMARY KEY"}[index != "KEY (b)"], column, index)},
		Seed: []string{fmt.Sprintf(`INSERT INTO t (id, b, p) VALUES (2, 2, '%[1]s'), (4, 4, '%[1]s'), (6, 6, '%[1]s'), (8, 8, '%[1]s'), (10, 10, '%[1]s')`, part),
			`INSERT INTO t (id, b, p) VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d, '%s')", 100+i, 1000+i, part) })},
		Steps: []difftest.Step{
			difftest.S(0, rr), difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 1 WHERE b = 6`),
			difftest.S(0, scan),
			difftest.S(1, fmt.Sprintf(`INSERT INTO t (id, b, p) VALUES (3000, %d, '%s')`, b, part)),
			difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
		}}
}

const lateScan = `UPDATE t SET v = 2 WHERE b BETWEEN 2 AND 9 ORDER BY b DESC`

// detest does not know the direction MySQL reads these in, or the order of
// the index, and keeps the locks of a forward read, with the gap taken once
// the whole range is read. What holds in both directions is pinned here.
var lateCases = []difftest.Case{
	late("an insert below a waiting descending scan of an index with an ENUM part goes through",
		`ENUM('queued','failed')`, "KEY (b, p)", "queued", lateScan, 3),
	late("an insert below a waiting descending scan of an index with a SET part goes through",
		`SET('x','a')`, "KEY (b, p)", "x", lateScan, 3),
	late("an insert below a waiting descending scan of an index with a case-insensitive part goes through",
		`VARCHAR(10)`, "KEY (b, p)", "x", lateScan, 3),
	late("an insert below a waiting descending scan of an index with a prefix part goes through",
		`VARCHAR(10) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin`, "KEY (b, p(3))", "wxyz", lateScan, 3),
	late("an insert below a waiting descending scan of a table with no primary key goes through",
		`VARCHAR(10)`, "KEY (b)", "x", lateScan, 3),
	passedIn(uniqueSchema, gapSeed, "a descending locking read of an IN list on a unique index locks nothing below its values", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a IN (6, 8) ORDER BY a DESC, id DESC FOR UPDATE`), put(3)),
	passed("a descending locking read of a range of one value reads it forward", rr,
		difftest.Q(0, `SELECT id FROM t WHERE a >= 6 AND a <= 6 ORDER BY a DESC FOR UPDATE`), put(3), put(5)),
	passed("read committed locks the rows of a descending locking read of an IN list on the primary key", rc,
		difftest.Q(0, `SELECT id FROM t WHERE id IN (4, 8) ORDER BY id DESC FOR UPDATE`)),
	stoppedIn(queueSchema, "a descending update past LIKE with no wildcard locks every row it sorts", rr, queueSeed,
		difftest.S(0, `UPDATE t SET v = 0 WHERE worker LIKE 'w' ORDER BY run_at DESC`), 1, 7),
	passed("a locking read with a limit in the descending order of another index locks every row it sorts", rr,
		difftest.Q(0, `SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY a DESC LIMIT 1 FOR UPDATE`), fmt.Sprintf(insertID, 3), fmt.Sprintf(insertID, 5)),

	// MySQL drops the ORDER BY of a subquery with no LIMIT and reads forward.
	passedIn(outerSchema, outerSeed, "a descending locking read in EXISTS leaves the row below its value", rr,
		difftest.Q(0, `SELECT id FROM o WHERE EXISTS (SELECT id FROM t WHERE a = 6 ORDER BY id DESC FOR UPDATE)`), put(3)),
	passedIn(outerSchema, outerSeed, "a descending locking read in FROM locks the entry above its range", rr,
		difftest.Q(0, `SELECT s.id FROM (SELECT id FROM t WHERE a BETWEEN 5 AND 9 ORDER BY a DESC FOR UPDATE) s ORDER BY s.id`), put(3), put(9)),
	passedIn(outerSchema, outerSeed, "read committed leaves the row below a descending locking read in a CTE", rc,
		difftest.Q(0, `WITH s AS (SELECT id FROM t WHERE id BETWEEN 5 AND 9 ORDER BY id DESC FOR UPDATE) SELECT s.id FROM s ORDER BY s.id`)),
	passedIn(outerSchema, outerSeed, "read committed takes the row of a descending locking read that reads an outer column", rc,
		difftest.Q(0, `SELECT o.id, (SELECT t.id FROM t WHERE t.a BETWEEN 3 AND 9 AND t.a <= o.n ORDER BY t.a DESC LIMIT 1 FOR UPDATE) AS k FROM o`)),
	passedIn(outerSchema, outerSeed, "read committed takes the row of a joined table an index searches in a descending order", rc,
		difftest.Q(0, `SELECT t.id FROM o JOIN t ON t.v < o.n WHERE o.id = 1 AND t.a = 4 ORDER BY t.a DESC FOR UPDATE`)),
}

// read is a case that runs the locking read q alone in a transaction begun by
// begin.
func read(schema, seed []string, name, begin, q string) difftest.Case {
	return difftest.Case{Name: name, Schema: schema, Seed: seed, Conns: 1, Steps: []difftest.Step{
		difftest.S(0, begin), difftest.Q(0, q), difftest.S(0, `COMMIT`),
	}}
}

// heldTen is a case where conn 1 holds row 10 of tieSeed while conn 0 runs q.
func heldTen(name, begin, q string) difftest.Case {
	return difftest.Case{Name: name, Schema: scanSchema, Seed: tieSeed, Conns: 2, Steps: []difftest.Step{
		difftest.S(0, begin), difftest.S(1, begin),
		difftest.S(1, `UPDATE t SET v = 50 WHERE id = 10`), difftest.Q(0, q),
		difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
	}}
}

// heldNine is a case where conn 1 holds row 9 of tieSeed while conn 0 runs q
// and then writes row next, which is a deadlock when q holds that row.
func heldNine(name, begin, q string, next int) difftest.Case {
	return difftest.Case{Name: name, Schema: scanSchema, Seed: tieSeed, Conns: 2, Steps: []difftest.Step{
		difftest.S(0, begin), difftest.S(1, begin),
		difftest.S(1, `UPDATE t SET v = 50 WHERE id = 9`), difftest.Q(0, q),
		difftest.S(1, fmt.Sprintf(`UPDATE t SET v = 51 WHERE id = %d`, next)),
		difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
	}}
}

// numbered is a case that inserts the rows of the query q into a table whose
// AUTO_INCREMENT ids tell the order they were read in.
func numbered(name, begin, q string) difftest.Case {
	return difftest.Case{Name: name, Schema: append([]string{`CREATE TABLE c (n INT AUTO_INCREMENT PRIMARY KEY, id INT NOT NULL)`}, scanSchema...), Seed: scanSeed, Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, begin), difftest.S(0, `INSERT INTO c (id) `+q),
			difftest.Q(0, `SELECT n, id FROM c ORDER BY n`), difftest.S(0, `COMMIT`),
		}}
}

var (
	// Rows 2, 9 and 10 tie on a. As strings, which detest's own keys are,
	// their ids come in another order.
	tieSeed = []string{`INSERT INTO t VALUES (9, 10, 9), (10, 10, 10), (2, 10, 2), (7, 5, 7), (1, 20, 1)`, scanFill}

	// turnedPairs' rows of a = 3 are in the order of b from the last id to the
	// first.
	turnedPairs = []string{`INSERT INTO t (id, a, b) VALUES (8, 3, 2), (6, 3, 4), (4, 3, 6), (2, 1, 4)`, pairSeed[1]}

	// turnedSeed's rows are in the same order in the index on a, by v and as
	// detest reads them, and in another in the primary key.
	turnedSeed = []string{`INSERT INTO t VALUES (10, 5, 1), (9, 10, 2)`, scanFill}
)

// A locking read with no ORDER BY returns its rows in the order the scan of
// the index its WHERE searches meets them, the index's columns and then the
// primary key.
func returnedCases(iso, begin string) []difftest.Case {
	in := func(schema, seed []string, name, q string) difftest.Case {
		return read(schema, seed, iso+name, begin, q)
	}
	return []difftest.Case{
		in(scanSchema, scanSeed, " returns the rows of a range in the order of its index", `SELECT id FROM t WHERE a >= 5 AND a <= 10 FOR UPDATE`),
		in(scanSchema, scanSeed, " returns the rows of an IN list in the order of its index", `SELECT id FROM t WHERE a IN (10, 5) FOR SHARE`),
		in(scanSchema, scanSeed, " returns the rows of an index that does not cover the read in its order", `SELECT id, v FROM t WHERE a >= 5 AND a <= 10 FOR UPDATE`),
		in(scanSchema, tieSeed, " returns the rows of one key in the order of the primary key", `SELECT id, v FROM t WHERE a = 10 FOR UPDATE`),
		in(pairSchema, turnedPairs, " returns the rows past a column an equality fixes in the order of the next", `SELECT id, v FROM t WHERE a = 3 AND b IN (6, 2, 4, 6) FOR UPDATE`),
		in(uniqueSchema, []string{`INSERT INTO t (id, a) VALUES (1, 8), (2, 5), (3, 6)`, `INSERT INTO t (id, a) VALUES ` + seqRows(400, func(i int) string { return fmt.Sprintf("(%d, %d)", 100+i, 1000+i) })},
			" returns the rows of a unique index in its order", `SELECT id, v FROM t WHERE a IN (8, 5, 7, 6) FOR UPDATE`),
		in(scanSchema, tieSeed, " returns the rows of a primary key search in its order", `SELECT id, v FROM t WHERE id < 50 FOR UPDATE`),
		in(scanSchema, tieSeed, " returns the rows of a scan of the whole table in the order of the primary key", `SELECT id, v FROM t WHERE v > 0 FOR UPDATE`),
		// The read waits for row 9 with rows 1, 2 and 7 locked and row 10 not.
		heldNine(iso+" leaves the rows past the one a primary key search waits for", begin, `SELECT id, v FROM t WHERE id < 50 FOR UPDATE`, 10),
		heldNine(iso+" holds the rows before the one a primary key search waits for", begin, `SELECT id, v FROM t WHERE id < 50 FOR UPDATE`, 2),
		heldNine(iso+" leaves the rows past the one a scan of the whole table waits for", begin, `SELECT id, v FROM t WHERE v > 0 FOR UPDATE`, 10),
		heldNine(iso+" holds the rows before the one a scan of the whole table waits for", begin, `SELECT id, v FROM t WHERE v > 0 FOR UPDATE`, 2),
		heldTen(iso+" returns the rows of a read that waited in the order of its index", begin, `SELECT id FROM t WHERE a = 10 FOR UPDATE`),
		heldTen(iso+" returns the rows of a read that passed one over in the order of its index", begin, `SELECT id FROM t WHERE a <= 10 FOR UPDATE SKIP LOCKED`),
		numbered(iso+" inserts the rows of a locking read in the order of its index", begin, `SELECT id FROM t WHERE a >= 5 AND a <= 10 FOR UPDATE`),
		// detest does not know the order of these, and leaves the rows as it
		// read them. The seeds are ones that order is right for.
		in(enumSchema, enumSeed, " leaves the rows of an index an ENUM orders", `SELECT id FROM t WHERE b = 5 FOR UPDATE`),
		in(nameSchema, nameSeed, " leaves the rows of an index a collation orders", `SELECT id FROM t WHERE b = 5 FOR UPDATE`),
		in(scanSchema, turnedSeed, " leaves the rows of a read with no search that an index covers", `SELECT id FROM t WHERE a + 0 < 50 FOR UPDATE`),
		in(scanSchema, []string{`INSERT INTO t VALUES (10, 10, 1), (9, 5, 2)`, scanFill}, " leaves the rows a window function orders", `SELECT id, ROW_NUMBER() OVER (ORDER BY v) FROM t WHERE a <= 10 FOR UPDATE`),
	}
}

func TestDiffScan(t *testing.T) {
	for _, c := range slices.Concat(scanCases, sortedCases, selfCases, waitCases, gapCases, backwardCases, coveredCases("read committed", rc), coveredCases("repeatable read", rr), []difftest.Case{
		lighter("a deadlock rolls back a shared reader of an index that holds its columns", gapSchema),
		// MySQL reads the index on the expression here, which holds no a, and
		// not KEY (a), which holds every column the read uses.
		beside([]string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL DEFAULT 0, KEY (a), UNIQUE KEY ((a * 1000 + id)))`}, gapSeed, "an update by the primary key waits for a shared read of an index on an expression", rc,
			difftest.Q(0, `SELECT id FROM t WHERE a BETWEEN 5 AND 7 AND a * 1000 + id = 6006 FOR SHARE`), difftest.S(1, holdSix)),
		lighter("a deadlock rolls back a shared reader of a unique index that holds its columns", uniqueSchema),
	}, duplicateCases, victimCases, fixedCases("read committed", rc), fixedCases("repeatable read", rr), lateCases,
		returnedCases("read committed", rc), returnedCases("repeatable read", rr), []difftest.Case{
			// It locks the rows it reads at this level, and none at Read
			// Committed.
			numbered("repeatable read inserts the rows of a plain read in the order of its index", rr, `SELECT id FROM t WHERE a >= 5 AND a <= 10`),
			read(scanSchema, scanSeed, "a plain read at serializable returns its rows in the order of its index", ser, `SELECT id, v FROM t WHERE a >= 5 AND a <= 10`),
			// The read takes the rows of the primary key one by one, so one
			// that fails on row 9 has locked row 2 and not row 10.
			{Name: "read committed locks the rows of a primary key search in its order", Schema: scanSchema, Seed: tieSeed, Conns: 3, Steps: []difftest.Step{
				difftest.S(0, rc), difftest.S(1, rc), difftest.S(1, `UPDATE t SET v = 50 WHERE id = 9`),
				difftest.Q(0, `SELECT id, v FROM t WHERE id < 50 FOR UPDATE NOWAIT`),
				difftest.S(2, rc), difftest.Q(2, `SELECT id FROM t WHERE id IN (2, 10) ORDER BY id FOR UPDATE SKIP LOCKED`),
				difftest.S(2, `COMMIT`), difftest.S(1, `COMMIT`), difftest.S(0, `COMMIT`),
			}},
		}) {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			difftest.Run(t, backend{}, c)
		})
	}
}
