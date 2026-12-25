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

var scanCases = []difftest.Case{
	// Entries of one value come in the order of the primary key, so the
	// scan meets row 9 before row 10 and takes it, also under an ORDER BY
	// that ties them. A descending scan meets row 8 before row 7.
	stopped("a limited scan takes rows its ORDER BY ties in the order of the primary key", rr, tiedSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 10 AND a <= 15 ORDER BY a LIMIT 1 FOR UPDATE`), 10, 8, 9),
	stopped("a descending limited scan takes rows its ORDER BY ties from the end of the primary key", rr, tiedSeed,
		difftest.Q(0, `SELECT v FROM t WHERE a >= 10 AND a <= 15 ORDER BY a DESC LIMIT 1 FOR UPDATE`), 9, 7, 8),
}

func TestDiffScan(t *testing.T) {
	for _, c := range scanCases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			difftest.Run(t, backend{}, c)
		})
	}
}
