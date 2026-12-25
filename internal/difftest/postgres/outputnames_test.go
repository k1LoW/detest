package postgres_test

import (
	"testing"

	"github.com/k1LoW/detest/internal/difftest"
)

var outputNameCases = []difftest.Case{
	{
		Name:   "order by a name an output column takes from its expression",
		Schema: []string{`CREATE TABLE q (id int PRIMARY KEY, n int NOT NULL)`},
		Seed:   []string{`INSERT INTO q VALUES (9, 3), (10, 2), (100, 1)`},
		Conns:  1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT id::text FROM q ORDER BY id`),
			difftest.Q(0, `SELECT id::text FROM q ORDER BY id LIMIT 1`),
			difftest.Q(0, `SELECT CASE WHEN id < 0 THEN 'x' ELSE id::text END FROM q ORDER BY id`),
			difftest.Q(0, `SELECT (id)::text COLLATE "C" FROM q ORDER BY id`),
			difftest.Q(0, `SELECT n::text AS id FROM q ORDER BY id`),
			difftest.Q(0, `SELECT id + 0 FROM q ORDER BY id`),
			difftest.Q(0, `SELECT CASE WHEN id < 0 THEN 'x' ELSE 'y' END, id FROM q ORDER BY id`),
			difftest.Q(0, `SELECT q.id::text FROM q ORDER BY q.id`),
			difftest.Q(0, `SELECT id::text, count(*) FROM q GROUP BY id ORDER BY id`),
		},
	},
	{
		Name:   "a locking read sorts by an alias over a column, updating 50",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10), (50, 5), (100, 4), (200, 3)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT -id AS id FROM t WHERE id IN (50, 100, 200) ORDER BY id DESC LIMIT 1 FOR UPDATE`),
			difftest.S(1, `UPDATE t SET v = v + 1 WHERE id = 50`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a locking read sorts by an alias over a column, updating 200",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10), (50, 5), (100, 4), (200, 3)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT -id AS id FROM t WHERE id IN (50, 100, 200) ORDER BY id DESC LIMIT 1 FOR UPDATE`),
			difftest.S(1, `UPDATE t SET v = v + 1 WHERE id = 200`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a locking read sorts by a position, updating 200",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10), (50, 5), (100, 4), (200, 3)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT id, v FROM t ORDER BY 2 LIMIT 1 FOR UPDATE`),
			difftest.S(1, `UPDATE t SET v = v + 1 WHERE id = 200`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a locking read sorts by a position in a star, updating 200",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10), (50, 5), (100, 4), (200, 3)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT * FROM t ORDER BY 2 LIMIT 1 FOR UPDATE`),
			difftest.S(1, `UPDATE t SET v = v + 1 WHERE id = 200`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a locking read sorts by a name an output column takes from its expression, updating 200",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10), (50, 5), (100, 4), (200, 3)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT id::text FROM t ORDER BY id LIMIT 3 FOR UPDATE`),
			difftest.S(1, `UPDATE t SET v = v + 1 WHERE id = 200`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name: "a locking join sorts by an output column, updating 3",
		Schema: []string{
			`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`,
			`CREATE TABLE u (id int PRIMARY KEY, tid int NOT NULL)`,
		},
		Seed: []string{
			`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10), (50, 5), (100, 4), (200, 3)`,
			`INSERT INTO u VALUES (1, 3), (2, 2), (3, 1)`,
		},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT t.id FROM u JOIN t ON t.id = u.tid ORDER BY id DESC LIMIT 1 FOR UPDATE OF t`),
			difftest.S(1, `UPDATE t SET v = v + 1 WHERE id = 3`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// The row is picked by the version the snapshot sees and returned as
		// it is once locked.
		Name:   "a locking read sorts by an alias before it waits",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.S(0, `UPDATE t SET v = 99 WHERE id = 1`),
			difftest.Q(1, `SELECT -v AS v, id FROM t ORDER BY v LIMIT 1 FOR UPDATE`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "ORDER BY USING sorts by its operator, in a locking read too",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 30), (2, 20), (3, 10)`},
		Conns:  1,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT id FROM t ORDER BY v USING > LIMIT 1`),
			difftest.Q(0, `SELECT -v AS v, id FROM t ORDER BY v USING > LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT -v AS v, id FROM t ORDER BY v USING < LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT id FROM t ORDER BY v USING OPERATOR(pg_catalog.>) LIMIT 1`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// Sorting and computing the output again would draw the sequence
		// twice.
		Name:   "a locking read sorted by an output name computes a volatile key once",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY)`, `CREATE SEQUENCE s`},
		Seed:   []string{`INSERT INTO t VALUES (1), (2), (3)`},
		Conns:  1,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT -id AS x, id FROM t ORDER BY nextval('s') DESC, x LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT nextval('s')`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a locking read sorts by an output column that negates a NULL",
		Schema: []string{`CREATE TABLE t (id int PRIMARY KEY, n int)`},
		Seed:   []string{`INSERT INTO t VALUES (1, 5), (2, NULL), (3, 1)`},
		Conns:  1,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT id, -n AS n FROM t ORDER BY n, id FOR UPDATE`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name: "ORDER BY names a column that only a qualified * gives",
		Schema: []string{
			`CREATE TABLE t (id int PRIMARY KEY, v int NOT NULL)`,
			`CREATE TABLE u (id int PRIMARY KEY, tid int NOT NULL)`,
		},
		Seed:  []string{`INSERT INTO t VALUES (1, 30), (2, 20)`, `INSERT INTO u VALUES (5, 1), (4, 2)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `BEGIN`),
			difftest.Q(0, `SELECT t.* FROM t JOIN u ON u.tid = t.id ORDER BY id LIMIT 1 FOR UPDATE OF t`),
			difftest.Q(0, `SELECT u.* FROM t JOIN u ON u.tid = t.id ORDER BY id`),
			difftest.S(0, `COMMIT`),
		},
	},
}

func TestDiffOutputNames(t *testing.T) {
	for _, c := range outputNameCases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			difftest.Run(t, backend{}, c)
		})
	}
}
