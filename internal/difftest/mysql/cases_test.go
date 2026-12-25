package mysql_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/k1LoW/detest/internal/difftest"
)

// The tables compare strings exactly, as detest does: a case-insensitive
// collation, MySQL 8's default, is refused where it decides an outcome.
const binary = ` DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`

const (
	rr  = `BEGIN ISOLATION LEVEL REPEATABLE READ`
	rc  = `BEGIN ISOLATION LEVEL READ COMMITTED`
	ser = `BEGIN ISOLATION LEVEL SERIALIZABLE`
)

var (
	stockSchema = []string{`CREATE TABLE stock (sku VARCHAR(10) PRIMARY KEY, n INT NOT NULL)` + binary}
	stockSeed   = []string{`INSERT INTO stock VALUES ('apple', 1), ('pear', 1)`}
	itemsSchema = []string{`CREATE TABLE items (id INT PRIMARY KEY, k INT, v INT NOT NULL DEFAULT 0, KEY (k))` + binary}
	itemsSeed   = []string{`INSERT INTO items (id, k) VALUES (10, 10), (20, 20), (30, 30)`}
)

var cases = []difftest.Case{
	{
		Name:   "update waits for the row lock",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE stock SET n = n - 1 WHERE sku = 'apple'`),
			difftest.S(1, `UPDATE stock SET n = n - 1 WHERE sku = 'apple'`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT sku, n FROM stock ORDER BY sku`),
		},
	},
	{
		Name:   "repeatable read reads a snapshot, a locking read the latest row",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT n FROM stock WHERE sku = 'apple'`),
			difftest.S(1, `UPDATE stock SET n = 5 WHERE sku = 'apple'`),
			difftest.Q(0, `SELECT n FROM stock WHERE sku = 'apple'`),
			difftest.Q(0, `SELECT n FROM stock WHERE sku = 'apple' FOR UPDATE`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "an update from the snapshot loses a concurrent update",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT n FROM stock WHERE sku = 'apple'`),
			difftest.S(1, `UPDATE stock SET n = n + 10 WHERE sku = 'apple'`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT sku, n FROM stock ORDER BY sku`),
		},
	},
	{
		Name:   "an insert into a locked gap waits",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM items WHERE id BETWEEN 12 AND 18 FOR UPDATE`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (15, 15)`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT id FROM items ORDER BY id`),
		},
	},
	{
		Name:   "an insert outside the locked gaps does not wait",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM items WHERE id BETWEEN 12 AND 18 FOR UPDATE`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (35, 35)`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// A range of the primary key starting at a row, closed, locks that
		// row alone, and the row past its end as a gap alone, so neither
		// the gap below nor the row past it waits.
		Name:   "a primary key range locks the gap before the next row only",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM items WHERE id BETWEEN 10 AND 15 FOR UPDATE`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 20`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (5, 5)`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (15, 15)`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT id, v FROM items ORDER BY id`),
		},
	},
	{
		// An equality on a plain index locks the entry past it as a gap
		// alone.
		Name:   "an index equality locks the gap before the next entry only",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM items WHERE k = 20 FOR UPDATE`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (25, 25)`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT id, v FROM items ORDER BY id`),
		},
	},
	{
		// A locking read of columns its index does not hold pushes its
		// condition down to the index, and finds the range ended without
		// locking the row past it.
		Name:   "a locking read pushed down to its index leaves the row past it",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM items WHERE k BETWEEN 10 AND 15 FOR UPDATE`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 20`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// One its index covers reads the row past the range, and locks it.
		Name:   "a covering locking read locks the row past its range",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM items WHERE k BETWEEN 10 AND 15 FOR UPDATE`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 20`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// A search by a leading column of a unique key is no unique search:
		// it locks the gaps between its entries.
		Name:   "a search by a unique key's prefix locks its gaps",
		Schema: []string{`CREATE TABLE c (id INT PRIMARY KEY, a INT, b INT, v INT NOT NULL DEFAULT 0, UNIQUE KEY (a, b))` + binary},
		Seed:   []string{`INSERT INTO c (id, a, b) VALUES (1, 1, 1), (2, 1, 5), (3, 2, 1), (4, 3, 1), (5, 4, 1)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM c WHERE a = 1 FOR UPDATE`),
			difftest.S(1, `INSERT INTO c (id, a, b) VALUES (6, 1, 3)`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT id FROM c ORDER BY id`),
		},
	},
	{
		Name:   "read committed takes no gap lock",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.Q(0, `SELECT id FROM items WHERE id BETWEEN 12 AND 18 FOR UPDATE`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (15, 15)`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a secondary index search locks its gaps",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE items SET v = 1 WHERE k = 20`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (15, 15)`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "checking a missing row and inserting it deadlocks",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.Q(0, `SELECT id FROM items WHERE id = 15 FOR UPDATE`),
			difftest.Q(1, `SELECT id FROM items WHERE id = 16 FOR UPDATE`),
			difftest.S(0, `INSERT INTO items (id, k) VALUES (15, 15)`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (16, 16)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.Q(0, `SELECT id FROM items ORDER BY id`),
		},
	},
	{
		Name:   "deadlock victim",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// The transaction that closes the cycle changed more rows, so InnoDB
		// rolls back the lighter one, which waits.
		Name:   "deadlock victim is the lighter transaction",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `INSERT INTO stock VALUES ('plum', 1), ('quince', 1)`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// Each update of a row writes an undo record, so the transaction
		// that updated one row three times weighs more than the one that
		// updated two rows once.
		Name:   "deadlock victim weighs every update of a row",
		Schema: stockSchema, Seed: []string{`INSERT INTO stock VALUES ('apple', 1), ('pear', 1), ('plum', 1)`}, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `UPDATE stock SET n = 2 WHERE sku = 'apple'`),
			difftest.S(0, `UPDATE stock SET n = 3 WHERE sku = 'apple'`),
			difftest.S(0, `UPDATE stock SET n = 4 WHERE sku = 'apple'`),
			difftest.S(1, `UPDATE stock SET n = 2 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 2 WHERE sku = 'plum'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// The range read's next-key locks are lock structs of their own,
		// which weigh too.
		Name:   "deadlock victim weighs the locks of a range read",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.Q(0, `SELECT id FROM items WHERE k BETWEEN 1 AND 15 FOR UPDATE`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 10`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 10`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 30`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A lookup through a unique secondary index locks that index's record
		// and the primary key's, two lock structs, which make the weights
		// equal here, so the transaction that closed the cycle is the victim.
		Name:   "deadlock victim weighs a unique secondary index lookup",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.Q(0, `SELECT id FROM u WHERE code = 'a' FOR UPDATE`),
			difftest.S(1, `UPDATE u SET v = 1 WHERE id = 2`),
			difftest.S(0, `UPDATE u SET v = 1 WHERE id = 2`),
			difftest.S(1, `UPDATE u SET v = 1 WHERE id = 1`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A shared next-key range and an exclusive record lock are lock
		// structs of their own, as are the shared and exclusive table locks.
		Name:   "deadlock victim weighs shared and exclusive locks apart",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.Q(0, `SELECT id FROM items WHERE id BETWEEN 1 AND 15 FOR SHARE`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 10`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(1, `UPDATE items SET v = 3 WHERE id = 30`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 10`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 30`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A foreign key check on a unique secondary index locks that index's
		// record, not the parent row, so a write of the row's other columns
		// does not wait, and a write of the key does.
		Name: "a foreign key check locks the parent's index record",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, code VARCHAR(5), FOREIGN KEY (code) REFERENCES p (code))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO c VALUES (1, 'a')`),
			difftest.S(1, `UPDATE p SET v = 1 WHERE id = 1`),
			difftest.S(1, `UPDATE p SET code = 'z' WHERE id = 1`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, code, v FROM p ORDER BY id`),
		},
	},
	{
		// The deadlock closes on the parent's index record, which the
		// foreign key check holds in share mode.
		Name: "deadlock victim weighs a foreign key check",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, code VARCHAR(5), FOREIGN KEY (code) REFERENCES p (code))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `INSERT INTO c VALUES (1, 'a')`),
			difftest.S(1, `UPDATE p SET v = 1 WHERE id = 2`),
			difftest.S(0, `UPDATE p SET v = 1 WHERE id = 2`),
			difftest.S(1, `UPDATE p SET code = 'z' WHERE id = 1`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A duplicate key is checked under a shared lock on the existing
		// row, which weighs the failed insert's transaction.
		Name:   "deadlock victim weighs a duplicate key check",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `INSERT INTO u (id, code) VALUES (3, 'a')`),
			difftest.S(0, `UPDATE u SET v = 1 WHERE id = 1`),
			difftest.S(1, `UPDATE u SET v = 1 WHERE id = 2`),
			difftest.S(1, `UPDATE u SET v = 2 WHERE id = 2`),
			difftest.S(1, `UPDATE u SET v = 1 WHERE id = 1`),
			difftest.S(0, `UPDATE u SET v = 1 WHERE id = 2`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// At Read Committed an UPDATE by a secondary index locks the index
		// record and the primary key's, with no gaps.
		Name:   "deadlock victim at read committed",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.S(1, rc),
			difftest.S(0, `UPDATE items SET v = 1 WHERE k = 10`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(1, `UPDATE items SET v = 3 WHERE id = 30`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 10`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 30`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// An update of a row a range read already locked next-key needs no
		// lock of its own, so it adds no lock struct.
		Name:   "deadlock victim weighs a lock a held one covers as none",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.Q(0, `SELECT id FROM items WHERE id BETWEEN 10 AND 15 FOR UPDATE`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 10`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 10`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 30`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// An insert takes the table's IX before its duplicate check, whose
		// shared lock then adds no IS.
		Name:   "deadlock victim weighs an insert's intention lock as IX",
		Schema: stockSchema, Seed: []string{`INSERT INTO stock VALUES ('apple', 1), ('pear', 1), ('plum', 1)`}, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `INSERT IGNORE INTO stock VALUES ('apple', 1)`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 2 WHERE sku = 'plum'`),
			difftest.S(1, `UPDATE stock SET n = 3 WHERE sku = 'plum'`),
			difftest.S(1, `UPDATE stock SET n = 2 WHERE sku = 'pear'`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'plum'`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// An update of an indexed column holds the old index entry
		// implicitly, which turns explicit, a lock struct, when a search
		// along the index waits for it.
		Name:   "deadlock victim weighs an index entry another waits for",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE items SET k = 25 WHERE id = 20`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE id = 30`),
			difftest.Q(0, `SELECT v FROM items WHERE k BETWEEN 15 AND 22 FOR UPDATE`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A locking read keeps the table's intention lock even when SKIP
		// LOCKED skips every row, and the lock struct weighs it.
		Name:   "deadlock victim weighs the intention lock of a skipping read",
		Schema: stockSchema, Seed: []string{`INSERT INTO stock VALUES ('apple', 1), ('pear', 1), ('plum', 1)`}, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.Q(1, `SELECT sku FROM stock WHERE sku = 'apple' FOR SHARE SKIP LOCKED`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A lock that waited keeps a lock struct of its own once granted,
		// so the transaction that waited earlier weighs more.
		Name:   "deadlock victim weighs an earlier wait",
		Schema: stockSchema, Seed: []string{`INSERT INTO stock VALUES ('apple', 1), ('pear', 1), ('plum', 1)`}, Conns: 3,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(2, rr),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 5 WHERE sku = 'apple'`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `UPDATE stock SET n = 2 WHERE sku = 'plum'`),
			difftest.S(2, `UPDATE stock SET n = 3 WHERE sku = 'plum'`),
			difftest.S(2, `UPDATE stock SET n = 2 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'plum'`),
			difftest.S(1, `ROLLBACK`),
			difftest.S(2, `ROLLBACK`),
		},
	},
	{
		// A row inserted holds no lock struct until another transaction
		// waits for it, when its implicit lock turns explicit and weighs the
		// inserter.
		Name:   "deadlock victim weighs an inserted row another waits for",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `INSERT INTO stock VALUES ('kiwi', 1)`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'pear'`),
			difftest.S(1, `UPDATE stock SET n = 0 WHERE sku = 'kiwi'`),
			difftest.Q(0, `SELECT sku FROM stock WHERE sku = 'pear' FOR SHARE`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// An insert puts the row into the primary key, with its undo record,
		// before it checks a unique secondary index, so a wait in that check
		// weighs the row already.
		Name:   "deadlock victim weighs an insert waiting on a unique index",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `INSERT INTO u (id, code) VALUES (3, 'c'), (5, 'e')`),
			difftest.S(1, `UPDATE u SET v = 1 WHERE id = 2`),
			difftest.S(1, `INSERT INTO u (id, code) VALUES (4, 'c')`),
			difftest.S(0, `UPDATE u SET v = 1 WHERE id = 2`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A locking read joining a table it looks up by a unique key first
		// searches the joined table's index with each row found, and locks
		// the gaps it reads there, as a search of its own would.
		Name: "a locking join locks the joined table's gaps",
		Schema: []string{
			`CREATE TABLE a (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)` + binary,
			`CREATE TABLE b (id INT PRIMARY KEY, a_id INT NOT NULL, KEY (a_id))` + binary,
		},
		Seed:  []string{`INSERT INTO a (id) VALUES (1), (2)`, `INSERT INTO b VALUES (1, 1), (5, 5)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT a.id, b.id FROM a JOIN b ON b.a_id = a.id WHERE a.id = 1 FOR UPDATE`),
			difftest.S(1, `INSERT INTO b VALUES (6, 6)`),
			difftest.S(1, `INSERT INTO b VALUES (2, 2)`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT id, a_id FROM b ORDER BY id`),
		},
	},
	{
		// The const row failing the conditions on its table ends the join
		// before MySQL reads the joined table, which it then leaves unlocked.
		Name: "a locking join whose first row fails its conditions locks no joined row",
		Schema: []string{
			`CREATE TABLE a (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)` + binary,
			`CREATE TABLE b (id INT PRIMARY KEY, a_id INT NOT NULL, KEY (a_id))` + binary,
		},
		Seed:  []string{`INSERT INTO a (id) VALUES (1), (2)`, `INSERT INTO b VALUES (1, 1), (5, 5)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT a.id, b.id FROM a JOIN b ON b.a_id = a.id WHERE a.id = 1 AND a.v = 5 FOR UPDATE`),
			difftest.Q(0, `SELECT a.id, b.id FROM a JOIN b ON a.v = 5 AND b.a_id = a.id WHERE a.id = 1 FOR UPDATE`),
			difftest.S(1, `INSERT INTO b VALUES (2, 1)`),
			difftest.S(1, `UPDATE b SET a_id = 1 WHERE id = 1`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// A locking read over a join locks the joined table's index too.
		Name: "deadlock victim weighs a locking join",
		Schema: []string{
			`CREATE TABLE a (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)` + binary,
			`CREATE TABLE b (id INT PRIMARY KEY, a_id INT NOT NULL, KEY (a_id))` + binary,
		},
		Seed:  []string{`INSERT INTO a (id) VALUES (1), (2)`, `INSERT INTO b VALUES (1, 1)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.Q(0, `SELECT a.id FROM a JOIN b ON b.a_id = a.id WHERE a.id = 1 FOR UPDATE`),
			difftest.S(1, `UPDATE a SET v = 1 WHERE id = 2`),
			difftest.S(1, `UPDATE a SET v = 2 WHERE id = 2`),
			difftest.S(1, `UPDATE a SET v = 1 WHERE id = 1`),
			difftest.S(0, `UPDATE a SET v = 1 WHERE id = 2`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		Name:   "a failed statement rolls back alone and keeps its locks",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE stock SET n = 7 WHERE sku = 'apple'`),
			difftest.S(0, `INSERT INTO stock VALUES ('pear', 1)`),
			difftest.S(1, `UPDATE stock SET n = 5 WHERE sku = 'apple'`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT sku, n FROM stock ORDER BY sku`),
		},
	},
	{
		// A failed insert rolls back the row it put into the primary key, and
		// the row's lock stays as a gap lock where the row was.
		Name:   "a failed insert leaves a gap lock",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO u (id, code) VALUES (3, 'a')`),
			difftest.S(1, `INSERT INTO u (id, code) VALUES (0, 'y')`),
			difftest.S(1, `INSERT INTO u (id, code) VALUES (4, 'z')`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, code FROM u ORDER BY id`),
		},
	},
	{
		// Rolling back to a savepoint takes the rows inserted since out of
		// every index, and their locks stay as gap locks there.
		Name:   "rollback to a savepoint leaves gap locks where the rows were",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE u SET v = 1 WHERE id = 1`),
			difftest.S(0, `SAVEPOINT s`),
			difftest.S(0, `INSERT INTO u (id, code) VALUES (3, 'c')`),
			difftest.S(0, `ROLLBACK TO SAVEPOINT s`),
			difftest.S(1, `INSERT INTO u (id, code) VALUES (0, '0')`),
			difftest.S(1, `INSERT INTO u (id, code) VALUES (4, '1')`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, code FROM u ORDER BY id`),
		},
	},
	{
		// The duplicate check's shared lock on the unique index record stays
		// after the insert fails, so a write of that key waits.
		Name:   "a failed insert keeps its duplicate check's lock",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO u (id, code) VALUES (3, 'a')`),
			difftest.S(1, `UPDATE u SET v = 1 WHERE id = 1`),
			difftest.S(1, `UPDATE u SET code = 'q' WHERE id = 1`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, code, v FROM u ORDER BY id`),
		},
	},
	{
		// The foreign key check of a row the failed statement inserted keeps
		// its lock on the parent's index record.
		Name: "a failed insert keeps its foreign key check's lock",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, code VARCHAR(5), FOREIGN KEY (code) REFERENCES p (code))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO c VALUES (1, 'a'), (1, 'b')`),
			difftest.S(1, `UPDATE p SET code = 'z' WHERE id = 1`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, code FROM p ORDER BY id`),
		},
	},
	{
		// A locking search meets the index entry another transaction's
		// uncommitted update moved into its range, waits for it, and reads
		// the row once the update commits.
		Name:   "a locking search waits for an update moving a row into its range",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.S(1, `UPDATE items SET k = 15 WHERE id = 30`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM items WHERE k BETWEEN 11 AND 19 FOR UPDATE`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// SKIP LOCKED passes over a row whose unique index record a foreign
		// key check holds.
		Name: "skip locked passes over a unique index record a check holds",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, code VARCHAR(5), FOREIGN KEY (code) REFERENCES p (code))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO c VALUES (1, 'a')`),
			difftest.S(1, rr),
			difftest.Q(1, `SELECT id FROM p WHERE code = 'a' FOR UPDATE SKIP LOCKED`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `ROLLBACK`),
		},
	},
	{
		// A unique point lookup locks its record alone, as it does without
		// a LIMIT, so an insert into the gap before it does not wait.
		Name:   "a unique point lookup with a limit leaves the gap before it open",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO t (id, code) VALUES (5, 'e'), (10, 'j'), (20, 't')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE id = 10 LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE code = 't' LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t (id, code) VALUES (7, 'g')`),
			difftest.S(1, `INSERT INTO t (id, code) VALUES (15, 'p')`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// A key with NULL in a secondary index sorts before every value there,
		// so it bounds the gap a search below it locks, and an insert past it
		// goes ahead.
		Name:   "a NULL in a secondary index key bounds the gap below it",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT, KEY ab (a, b))`},
		Seed:   []string{`INSERT INTO t VALUES (9, 2, NULL), (20, 20, 20)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM t WHERE a = 1 AND b = 5 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (10, 10, 10)`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// The record past a range is the key with NULL when it is the next
		// in the index, and the search locks it.
		Name:   "a search locks a NULL secondary index key past its range",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT, KEY ab (a, b))`},
		Seed:   []string{`INSERT INTO t VALUES (9, 2, NULL), (20, 20, 20), (30, 30, 30)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM t WHERE a = 1 AND b > 5 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET a = 2 WHERE id = 9`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A descending scan starts from the record above its range, and a key
		// below the range, NULL or not, is none it reads: deleting it goes
		// ahead, while an insert into the gap the scan read waits.
		Name:   "a descending limited scan leaves the keys below its range alone",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT, KEY ab (a, b))`},
		Seed:   []string{`INSERT INTO t VALUES (8, 1, 3), (9, 1, NULL), (10, 1, 10), (20, 2, 20)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM t WHERE a = 1 AND b > 5 ORDER BY b DESC LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `DELETE FROM t WHERE id = 9`),
			difftest.S(1, `DELETE FROM t WHERE id = 8`),
			difftest.S(1, `INSERT INTO t VALUES (11, 1, 15)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// An IN list is read one value after another in key order, and a
		// LIMIT stops it at the value that fills it, leaving the rest alone.
		Name:   "a LIMIT stops an IN list on a primary key at the value it reaches",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (5, 50), (10, 100), (20, 200)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE id IN (10, 5) LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 10`),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 5`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// The values a row fails the rest of the WHERE for are locked too,
		// and the read goes on to the next one.
		Name:   "an IN list a LIMIT stops locks the values before the row it takes",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (5, 50), (10, 100), (20, 200)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE id IN (5, 10, 20) AND v = 100 LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 20`),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 5`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A value with no row locks the gap it would be in, and the read
		// goes on to the next value.
		Name:   "an IN list on a unique index locks the gap of a value it misses",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, u INT, v INT NOT NULL, UNIQUE KEY (u))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 10, 1), (2, 5, 2), (3, 20, 3)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE u IN (20, 7, 10) LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 3`),
			difftest.S(1, `INSERT INTO t VALUES (4, 8, 4)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A descending ORDER BY reads the values from the highest.
		Name:   "a descending IN list on a unique index stops at its highest value",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, u INT, v INT NOT NULL, UNIQUE KEY (u))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 10, 1), (2, 5, 2), (3, 20, 3)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE u IN (5, 7, 10) ORDER BY u DESC LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (4, 7, 4)`),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 2`),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 1`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A list longer than detest searches as points is still a lookup of
		// whole unique keys, each locking its record alone. The table is
		// large enough for MySQL to read the list by its ranges.
		Name:   "a long IN list on a primary key locks the record that fills its LIMIT alone",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES ` + seqRows(2000, func(i int) string { return fmt.Sprintf("(%d, %d)", i*10, i) })},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE id IN (`+seqList(100, 170)+`) LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (95, 95)`),
			difftest.S(1, `INSERT INTO t VALUES (105, 105)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// Past the keys detest searches as points, each value of a whole
		// unique key on a secondary index still locks its record alone,
		// without a LIMIT too. MySQL reads the list by its ranges from some
		// 400 rows on. The table is not much larger, since detest checks a
		// unique index against every row, and a seed that takes longer than
		// the stall watchdog waits fails the run under the race detector.
		Name:   "a long IN list on a unique secondary index locks the records alone",
		Schema: []string{`CREATE TABLE t (u INT NOT NULL, id INT PRIMARY KEY, UNIQUE KEY (u))`},
		Seed:   []string{`INSERT INTO t VALUES ` + seqRows(700, func(i int) string { return fmt.Sprintf("(%d, %d)", i*10, i) })},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE t SET id = id WHERE u IN (`+seqList(100, 170)+`)`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (95, 5000)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// Beside an equality on a plain index of one column, MySQL reads a
		// primary key IN list by the primary key.
		Name:   "a primary key IN list beside an equality on a plain index locks by the primary key",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL, KEY (a))`},
		Seed:   []string{`INSERT INTO t VALUES ` + seqRows(2000, func(i int) string { return fmt.Sprintf("(%d, %d, 0)", i*10, i*10) })},
		Conns:  3,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE t SET v = 1 WHERE id IN (100, 110) AND a = 100`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (105, 100, 0)`),
			difftest.S(2, rr),
			difftest.S(2, `UPDATE t SET v = 2 WHERE id = 110`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
	{
		// A row another transaction updated is one row to the LIMIT,
		// although the read meets it in both its versions, so the read
		// goes on to lock the gap of the value it misses.
		Name:   "an IN list a LIMIT stops counts a row another transaction updated once",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`},
		Seed:   []string{`INSERT INTO t VALUES (5, 50), (10, 100), (20, 200), (30, 300)`},
		Conns:  3,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 60 WHERE id = 5`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE id IN (5, 7, 10, 20) LIMIT 2 FOR UPDATE`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, rr),
			difftest.S(2, `INSERT INTO t VALUES (6, 0)`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
	{
		// A value an IN list repeats is one range, and an ORDER BY on
		// another column sorts its rows, which MySQL reads and locks all of.
		Name:   "a repeated IN value ordered by another column locks every row of it",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL, KEY (a))`},
		Seed:   []string{`INSERT INTO t VALUES ` + seqRows(2000, func(i int) string { return fmt.Sprintf("(%d, %d, %d)", i, i%100, i) })},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM t WHERE a IN (50, 50) ORDER BY v DESC LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 1050`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// Without a primary key InnoDB clusters the rows by the first unique
		// index of NOT NULL columns, which locks the entry a closed range
		// starts at alone, as a primary key does.
		Name:   "a closed range start on a unique key that clusters the table leaves the gap before it alone",
		Schema: []string{`CREATE TABLE t (u INT NOT NULL, v INT NOT NULL, UNIQUE KEY (u))`},
		Seed:   []string{`INSERT INTO t VALUES (10, 1), (20, 2), (30, 3), (40, 4)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE u >= 20 AND u <= 25 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (15, 0)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// MySQL keeps the unique keys of NOT NULL columns ahead of the
		// others, and a MODIFY that makes ua's column NOT NULL leaves it
		// behind ub, which the table is clustered by.
		Name: "a unique key a MODIFY makes NOT NULL does not cluster the table ahead of the one before it",
		Schema: []string{
			`CREATE TABLE t (a INT NULL, b INT NOT NULL, UNIQUE KEY ua (a), UNIQUE KEY ub (b))`,
			`ALTER TABLE t MODIFY a INT NOT NULL`,
		},
		Seed:  []string{`INSERT INTO t VALUES (10, 1), (20, 2), (30, 3), (40, 4)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT a FROM t WHERE a >= 20 AND a <= 25 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (15, 5)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// MySQL checks a unique key of a whole column that may be NULL
		// before a prefix key or a key on an expression, whose column may be
		// NULL too, and updates the row the first one finds.
		Name: "ON DUPLICATE KEY UPDATE takes the row a nullable whole-column key finds before a nullable prefix or expression key",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, a INT NULL, s VARCHAR(10) NULL, v INT NOT NULL DEFAULT 0, UNIQUE KEY us (s(3)), UNIQUE KEY ua (a))` + binary,
			`CREATE TABLE e (id INT PRIMARY KEY, a INT NULL, n INT NULL, v INT NOT NULL DEFAULT 0, UNIQUE KEY ua (a), UNIQUE KEY un ((n + 1)))`,
		},
		Seed:  []string{`INSERT INTO t (id, a, s) VALUES (1, 1, 'xxx1'), (2, 2, 'yyy1')`, `INSERT INTO e (id, a, n) VALUES (1, 1, 10), (2, 2, 20)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `INSERT INTO t (id, a, s) VALUES (3, 1, 'yyy2') ON DUPLICATE KEY UPDATE v = v + 100`),
			difftest.Q(0, `SELECT id, v FROM t ORDER BY id`),
			difftest.S(0, `INSERT INTO e (id, a, n) VALUES (3, 1, 20) ON DUPLICATE KEY UPDATE v = v + 100`),
			difftest.Q(0, `SELECT id, v FROM e ORDER BY id`),
		},
	},
	{
		// The duplicate checks go in the same order: conn2's insert waits
		// on conn0's key a first and fails once conn0 commits, so it no
		// longer waits on conn1's key s when conn1 waits on it.
		Name:   "an insert waits on a nullable whole-column key before a nullable prefix key",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NULL, s VARCHAR(10) NULL, v INT NOT NULL DEFAULT 0, UNIQUE KEY us (s(3)), UNIQUE KEY ua (a))` + binary},
		Seed:   []string{`INSERT INTO t (id, a, s) VALUES (100, 100, 'zzz')`},
		Conns:  3,
		Steps: []difftest.Step{
			difftest.S(2, rr),
			difftest.S(2, `UPDATE t SET v = 1 WHERE id = 100`),
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO t (id, a, s) VALUES (1, 1, 'aaa')`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t (id, a, s) VALUES (2, 2, 'bbb')`),
			difftest.S(2, `INSERT INTO t (id, a, s) VALUES (3, 1, 'bbb')`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `UPDATE t SET v = 2 WHERE id = 100`),
			difftest.S(2, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// Dropping the primary key leaves its column NOT NULL, so its
		// unique key stays ahead of the next one.
		Name: "a key on a dropped primary key's column stays NOT NULL and ahead",
		Schema: []string{
			`CREATE TABLE t (id INT, b INT NOT NULL, v INT NOT NULL DEFAULT 0, PRIMARY KEY (id), UNIQUE KEY uid (id), UNIQUE KEY ub (b))`,
			`ALTER TABLE t DROP PRIMARY KEY`,
		},
		Seed:  []string{`INSERT INTO t (id, b) VALUES (1, 10), (2, 20)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `INSERT INTO t (id, b) VALUES (1, 20) ON DUPLICATE KEY UPDATE v = v + 100`),
			difftest.Q(0, `SELECT id, v FROM t ORDER BY id`),
			difftest.S(0, `INSERT INTO t (id, b) VALUES (NULL, 30)`),
		},
	},
	{
		// A row the transaction deleted stays in the index, matching
		// nothing, and the read goes on to the next value.
		Name:   "an IN list a LIMIT stops passes a row its own transaction deleted",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL, KEY (a))`},
		Seed:   []string{`INSERT INTO t VALUES (5, 5, 50), (10, 10, 100), (20, 20, 200)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `DELETE FROM t WHERE id = 5`),
			difftest.Q(0, `SELECT v FROM t WHERE id IN (5, 10) LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (5, 10, 20) LIMIT 1 FOR UPDATE`),
			difftest.S(0, `UPDATE t SET v = 1 WHERE id IN (5, 10, 20) LIMIT 1`),
			difftest.S(0, `DELETE FROM t WHERE id >= 5 LIMIT 1`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 2 WHERE id = 20`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A range of a unique key starting closed at an entry locks that
		// entry alone, not the gap before it, with a LIMIT as without one.
		Name:   "a limited scan from a closed start on a unique key leaves the gap before it alone",
		Schema: []string{`CREATE TABLE t (a INT NOT NULL, b INT NOT NULL, v INT NOT NULL, PRIMARY KEY (a, b))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 1, 0), (1, 5, 0), (2, 5, 0), (3, 1, 0)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 2) AND b >= 5 LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE a = 3 AND b >= 1 LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (1, 4, 0)`),
			difftest.S(1, `INSERT INTO t VALUES (2, 9, 0)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// On a unique secondary index the entry a closed range starts at is
		// locked with the gap before it, in the range a LIMIT stops in and in
		// one it runs out of.
		Name:   "a limited scan from a closed start on a unique secondary index locks the gap before it",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT NOT NULL, v INT NOT NULL, UNIQUE KEY uab (a, b))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 1, 10, 1), (2, 1, 20, 2), (3, 1, 40, 3), (4, 2, 10, 4), (5, 2, 20, 5), (6, 3, 10, 6)`},
		Conns:  3,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 2) AND b >= 20 LIMIT 3 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (9, 2, 15, 9)`),
			difftest.S(2, rr),
			difftest.S(2, `INSERT INTO t VALUES (10, 1, 15, 10)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
	{
		// Without a LIMIT too, as #297 describes.
		Name:   "a search from a closed start on a unique secondary index locks the gap before it",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT NOT NULL, u INT NOT NULL, v INT NOT NULL, UNIQUE KEY uab (a, b), UNIQUE KEY (u))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 1, 10, 10, 1), (2, 1, 20, 20, 2), (3, 2, 10, 30, 3), (4, 2, 20, 40, 4), (5, 3, 10, 50, 5)`},
		Conns:  3,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a = 2 AND b >= 20 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE u >= 20 AND u <= 25 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO t VALUES (9, 2, 15, 60, 9)`),
			difftest.S(2, rr),
			difftest.S(2, `INSERT INTO t VALUES (10, 9, 9, 15, 10)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
	{
		// Rows an ORDER BY ties come in the order the scan of their value
		// meets them, by the primary key, which the LIMIT then takes.
		Name:   "an ordered IN list on a plain index takes tied rows by the primary key",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL, KEY (a))`},
		Seed:   []string{`INSERT INTO t VALUES (100, 10, 100), (10, 10, 10), (9, 10, 9), (4, 5, 4), (2, 5, 2), (500, 20, 500)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (5, 10) ORDER BY a DESC LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (10, 20) ORDER BY a LIMIT 2 FOR UPDATE`),
			difftest.S(0, `UPDATE t SET v = 0 WHERE a IN (5, 20) ORDER BY a LIMIT 1`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 100`),
			difftest.S(1, `UPDATE t SET v = 1 WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.Q(0, `SELECT id, v FROM t ORDER BY id`),
		},
	},
	{
		// MySQL sorts the rows of an IN list by an ORDER BY no index serves,
		// such as one of mixed directions or one past the index's leading
		// column, so it reads and locks every value before the LIMIT takes
		// any.
		Name:   "an IN list sorted by an ORDER BY no index serves locks every value under a LIMIT",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT NOT NULL, v INT NOT NULL, KEY kab (a, b))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 1, 10, 1), (2, 1, 20, 2), (3, 2, 10, 3), (4, 3, 10, 4), (5, 3, 20, 5), (6, 4, 10, 6)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) ORDER BY v LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) ORDER BY a, b DESC LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) ORDER BY b LIMIT 1 FOR UPDATE`),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) ORDER BY a, v LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 3`),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 5`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.Q(0, `SELECT id, v FROM t ORDER BY id`),
		},
	},
	{
		// MySQL sorts past a comparison that leaves a range of values, and
		// reads a constant expression in an IN list as the value it is, so
		// each statement locks a row past the one its LIMIT takes. A value
		// repeated on the primary key is the one record it looks up.
		Name:   "an IN list of constants under a LIMIT with an ORDER BY MySQL sorts locks every value",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT NOT NULL, v INT NOT NULL, KEY kab (a, b))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 1, 10, 1), (2, 1, 20, 2), (3, 2, 10, 3), (4, 3, 10, 4), (5, 3, 20, 5), (6, 4, 10, 6)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (-1, 3) ORDER BY v LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 5`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE id IN (2, 2) ORDER BY id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 3`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) AND b > 9 AND b < 11 ORDER BY a, id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) AND b IN (10, 20) ORDER BY a, id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 5`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) AND v <= 4 ORDER BY v LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) AND b <> 20 ORDER BY a, id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) AND b NOT IN (20) ORDER BY a, id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (1, 3) AND v IS NOT NULL ORDER BY a, id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		Name:   "a LIMIT over one ENUM value stops, and over several sorted ones locks them all",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, s ENUM('z', 'y', 'x') NOT NULL, v INT NOT NULL, KEY (s)) DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`},
		Seed:   []string{`INSERT INTO t VALUES (1, 'x', 1), (2, 'z', 2), (3, 'y', 3), (4, 'z', 4), (5, 'x', 5)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM t WHERE s = 'z' LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 4`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM t WHERE s IN ('x', 'z') ORDER BY v LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 5`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// MySQL folds n <= 0 on an unsigned column into n = 0, which detest
		// refuses, but sorts past the bounds that leave more than 0.
		Name:   "a LIMIT with a bound on an unsigned column that allows more than 0 locks every range",
		Schema: []string{`CREATE TABLE q (id INT PRIMARY KEY, a INT NOT NULL, n INT UNSIGNED NOT NULL, v INT NOT NULL, KEY kan (a, n))`},
		Seed:   []string{`INSERT INTO q VALUES (1, 1, 0, 1), (2, 1, 0, 2), (3, 2, 0, 3), (4, 3, 0, 4), (5, 3, 0, 5), (6, 4, 0, 6), (7, 1, 5, 7), (8, 3, 5, 8)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM q WHERE a IN (1, 3) AND n < 1 ORDER BY a, id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE q SET v = v WHERE id = 5`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM q WHERE a IN (1, 3) AND n >= 1 ORDER BY a, id LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE q SET v = v WHERE id = 8`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// Repeatable Read refuses a search by a row constructor on an
		// index's leading column, or by an expression an index holds, which
		// MySQL reads as ranges of the index. A row constructor on columns
		// no index leads, and an expression no index holds beside a search
		// of another index, lock what MySQL locks, as does a row constructor
		// at Read Committed, which takes no gaps.
		Name: "a locking search by a row constructor or an expression no index reads locks what MySQL locks",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, b INT NOT NULL, v INT NOT NULL, KEY kab (a, b))`,
			`CREATE TABLE w (id INT PRIMARY KEY, a INT NOT NULL, b INT NOT NULL, v INT NOT NULL, UNIQUE KEY (a, b))`,
			`CREATE TABLE fu (id INT PRIMARY KEY, email VARCHAR(50) NOT NULL, org INT NOT NULL, deleted INT, n INT NOT NULL, UNIQUE KEY ((LOWER(email))), KEY (org)) DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		},
		Seed: []string{
			`INSERT INTO t VALUES (1, 1, 10, 1), (2, 1, 20, 2), (3, 2, 10, 3), (4, 3, 10, 4), (5, 3, 20, 5), (6, 4, 10, 6)`,
			`INSERT INTO w VALUES (1, 1, 10, 1), (2, 1, 20, 2), (3, 2, 10, 3), (4, 3, 10, 4), (5, 3, 20, 5), (6, 4, 10, 6)`,
			`INSERT INTO fu VALUES (1, 'a@example.com', 1, NULL, 0), (2, 'b@example.com', 2, NULL, 0), (3, 'c@example.com', 1, 1, 0)`,
		},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM t WHERE (b, v) IN ((10, 1), (20, 5)) FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = v WHERE id = 6`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rr),
			difftest.S(0, `UPDATE fu SET n = 1 WHERE org = 1 AND COALESCE(deleted, 0) = 0`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE fu SET n = n WHERE id = 2`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, rc),
			difftest.Q(0, `SELECT v FROM w WHERE (a, b) IN ((1, 10), (3, 20)) FOR UPDATE`),
			difftest.S(1, rc),
			difftest.S(1, `UPDATE w SET v = v WHERE id = 2`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// On a plain index each value is a range, read to the record past
		// it, whose gap alone is locked, before the next value.
		Name:   "a LIMIT stops an IN list on a plain index in the value it fills",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL, KEY (a))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 10, 1), (2, 5, 2), (3, 10, 3), (4, 5, 4), (5, 20, 5)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (10, 5) LIMIT 3 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 3`),
			difftest.S(1, `INSERT INTO t VALUES (6, 10, 6)`),
			difftest.S(1, `INSERT INTO t VALUES (7, 7, 7)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A descending ORDER BY reads the values from the highest, and the
		// rows of each value forward, by the primary key.
		Name:   "a descending IN list on a plain index reads each value forward",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, a INT NOT NULL, v INT NOT NULL, KEY (a))`},
		Seed:   []string{`INSERT INTO t VALUES (1, 10, 1), (2, 5, 2), (3, 10, 3), (4, 5, 4), (5, 20, 5)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT v FROM t WHERE a IN (5, 10) ORDER BY a DESC LIMIT 1 FOR UPDATE`),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 3`),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 2`),
			difftest.S(1, `INSERT INTO t VALUES (8, 10, 8)`),
			difftest.S(1, `UPDATE t SET v = 0 WHERE id = 1`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A limited scan along a unique secondary index locks its records,
		// so it waits for a foreign key check holding one.
		Name: "a limited scan on a unique index waits for a check's lock",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, code VARCHAR(5), FOREIGN KEY (code) REFERENCES p (code))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO c VALUES (1, 'a')`),
			difftest.S(1, rr),
			difftest.Q(1, `SELECT id FROM p WHERE code >= 'a' ORDER BY code LIMIT 1 FOR UPDATE`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// Read Committed takes no gap locks, but a search through a unique
		// secondary index still locks its records, so it waits for a
		// foreign key check holding one.
		Name: "read committed locks the unique index records it searches",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, code VARCHAR(5), FOREIGN KEY (code) REFERENCES p (code))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.S(0, `INSERT INTO c VALUES (1, 'a')`),
			difftest.S(1, rc),
			difftest.S(1, `UPDATE p SET v = 1 WHERE code = 'a'`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// At Repeatable Read too, a range through an index locks its rows in
		// the index's order, the reverse of the primary key's here.
		Name:   "a range locks along the index it searches",
		Schema: itemsSchema,
		Seed:   []string{`INSERT INTO items (id, k) VALUES (10, 30), (30, 10), (50, 100), (60, 110), (70, 120), (80, 130)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 10`),
			difftest.S(1, `UPDATE items SET v = 3 WHERE id = 10`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE k BETWEEN 5 AND 40`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// A search through an index locks its rows in the index's order,
		// here the reverse of the primary key's, which closes the cycle,
		// and changes each row as it locks it, so the undo record of the
		// first weighs the wait for the second.
		Name:   "read committed locks along the index it searches",
		Schema: itemsSchema,
		Seed:   []string{`INSERT INTO items (id, k) VALUES (10, 30), (30, 10), (50, 100), (60, 110), (70, 120), (80, 130)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.S(1, rc),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 10`),
			difftest.S(1, `UPDATE items SET v = 3 WHERE id = 10`),
			difftest.S(0, `UPDATE items SET v = 1 WHERE k BETWEEN 5 AND 40`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `ROLLBACK`),
		},
	},
	{
		// At Read Committed, the locks of a row the search reads but WHERE
		// does not take are released.
		Name:   "read committed releases the rows its search does not take",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.S(0, `UPDATE items SET v = 1 WHERE k = 10 AND v = 99`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 10`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// An insert failing on a unique index has put its entries into the
		// indexes InnoDB writes before that one, whose gaps it then keeps,
		// and holds the gap before the duplicate's entry with its check.
		Name: "a failed insert keeps the gaps of the indexes it reached",
		Schema: []string{
			`CREATE TABLE o (id INT PRIMARY KEY, a INT NULL, b INT NOT NULL, UNIQUE KEY ua (a), UNIQUE KEY ub (b))` + binary,
		},
		Seed:  []string{`INSERT INTO o VALUES (1, 1, 10), (2, 2, 20)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO o VALUES (3, 1, 15)`),
			difftest.S(1, `INSERT INTO o VALUES (-2, 6, 30)`),
			difftest.S(1, `INSERT INTO o VALUES (-1, 5, 12)`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, a, b FROM o ORDER BY id`),
		},
	},
	{
		// The duplicate check's shared lock on a unique secondary index is
		// next-key, at Read Committed too, so an insert into the gap before
		// the duplicate waits.
		Name: "a duplicate check locks the gap before the duplicate",
		Schema: []string{
			`CREATE TABLE o (id INT PRIMARY KEY, a INT NULL, b INT NOT NULL, UNIQUE KEY ua (a), UNIQUE KEY ub (b))` + binary,
		},
		Seed:  []string{`INSERT INTO o VALUES (1, 1, 10), (2, 5, 20)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rc),
			difftest.S(0, `INSERT INTO o VALUES (3, 5, 15)`),
			difftest.S(1, rc),
			difftest.S(1, `INSERT INTO o VALUES (4, 9, 30)`),
			difftest.S(1, `INSERT INTO o VALUES (5, 3, 31)`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// An update writes each row as its search locks it, so a row failing
		// a unique check ends the statement before it waits for a later row.
		Name:   "a multi-row update fails on a row before it waits for a later one",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b'), (3, 'c')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE u SET v = 9 WHERE id = 3`),
			difftest.S(0, `UPDATE u SET code = 'b' WHERE id >= 1`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `ROLLBACK`),
		},
	},
	{
		// A delete does so too, failing on a row a foreign key references.
		Name: "a multi-row delete fails on a row before it waits for a later one",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, p_id INT, FOREIGN KEY (p_id) REFERENCES p (id))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id) VALUES (1), (2), (3)`, `INSERT INTO c VALUES (1, 1)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE p SET v = 9 WHERE id = 3`),
			difftest.S(0, `DELETE FROM p WHERE id >= 1`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `ROLLBACK`),
		},
	},
	{
		// A row inserted and deleted again since the savepoint goes too,
		// leaving its gap locks where it was.
		Name:   "rollback to a savepoint leaves the gap of a row inserted and deleted",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE u SET v = 1 WHERE id = 1`),
			difftest.S(0, `SAVEPOINT s`),
			difftest.S(0, `INSERT INTO u (id, code) VALUES (3, 'c')`),
			difftest.S(0, `DELETE FROM u WHERE id = 3`),
			difftest.S(0, `ROLLBACK TO SAVEPOINT s`),
			difftest.S(1, `INSERT INTO u (id, code) VALUES (0, '0')`),
			difftest.S(1, `INSERT INTO u (id, code) VALUES (4, '1')`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, code FROM u ORDER BY id`),
		},
	},
	{
		// A failed update takes out the index entries it wrote, and leaves
		// a gap lock where each was.
		Name:   "a failed update keeps the gaps of the entries it wrote",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u VALUES (1, 'a'), (2, 'b'), (3, 'bx')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE u SET code = CONCAT(code, 'x') WHERE id >= 1`),
			difftest.S(1, `INSERT INTO u VALUES (8, '0')`),
			difftest.S(1, `INSERT INTO u VALUES (9, 'aa')`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, code FROM u ORDER BY id`),
		},
	},
	{
		// An update goes through the indexes one at a time, so a duplicate
		// in the first fails it before it waits on an entry of a later one.
		Name: "an update fails on an earlier index before it waits on a later one",
		Schema: []string{
			`CREATE TABLE w (id INT PRIMARY KEY, a INT NOT NULL, c INT, v INT NOT NULL DEFAULT 0, UNIQUE KEY ua (a), KEY kc (c))` + binary,
		},
		Seed:  []string{`INSERT INTO w (id, a, c) VALUES (1, 1, 1), (2, 2, 2), (3, 3, 3)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.Q(1, `SELECT v FROM w WHERE c BETWEEN -5 AND 0 FOR UPDATE`),
			difftest.S(0, rr),
			difftest.S(0, `UPDATE w SET a = 2, c = 9 WHERE id = 1`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `ROLLBACK`),
		},
	},
	{
		// A row another transaction is inserting is in the primary key while
		// its unique check waits, so a locking search there waits for it.
		Name:   "a locking search waits for an insert still in its checks",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u VALUES (1, 'a'), (2, 'b')`},
		Conns:  3,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO u VALUES (5, 'c')`),
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO u VALUES (4, 'c')`),
			difftest.S(2, rr),
			difftest.Q(2, `SELECT id FROM u WHERE id BETWEEN 3 AND 4 FOR UPDATE`),
			difftest.S(1, `ROLLBACK`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
	{
		// A delete by a unique key that finds its row locks the row alone,
		// as the row stays in the index, marked deleted, until it commits.
		Name:   "a delete by its key locks the row alone",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `DELETE FROM items WHERE id = 10`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (15, 15)`),
			difftest.S(0, `COMMIT`),
			difftest.Q(1, `SELECT id FROM items ORDER BY id`),
		},
	},
	{
		// A failed update takes out the primary keys it moved rows to, and
		// leaves a gap lock where each was.
		Name:   "a failed update keeps the gaps of the keys it moved rows to",
		Schema: []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)` + binary},
		Seed:   []string{`INSERT INTO t (id) VALUES (1), (2), (50), (102)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE t SET id = id + 100 WHERE id <= 2`),
			difftest.S(1, `INSERT INTO t (id) VALUES (60)`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id FROM t ORDER BY id`),
		},
	},
	{
		// A limited update writes each row as its search locks it too.
		Name:   "a limited update fails on a row before it waits for a later one",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), v INT NOT NULL DEFAULT 0, UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u (id, code) VALUES (1, 'a'), (2, 'b'), (3, 'c')`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE u SET v = 9 WHERE id = 3`),
			difftest.S(0, `UPDATE u SET code = 'b' WHERE id >= 1 LIMIT 3`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `ROLLBACK`),
		},
	},
	{
		// And so does a limited delete.
		Name: "a limited delete fails on a row before it waits for a later one",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, p_id INT, FOREIGN KEY (p_id) REFERENCES p (id))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id) VALUES (1), (2), (3)`, `INSERT INTO c VALUES (1, 1)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(1, `UPDATE p SET v = 9 WHERE id = 3`),
			difftest.S(0, `DELETE FROM p WHERE id >= 1 LIMIT 3`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `ROLLBACK`),
		},
	},
	{
		// An insert writes its entries in the indexes before the one its
		// foreign key check goes with, so while that check waits, a search
		// along an earlier index meets the row and waits for it.
		Name: "an insert waiting on its foreign key holds its earlier index entries",
		Schema: []string{
			`CREATE TABLE p (id INT PRIMARY KEY, v INT NOT NULL DEFAULT 0)` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY, a INT, p_id INT, KEY ka (a), KEY kp (p_id), FOREIGN KEY (p_id) REFERENCES p (id))` + binary,
		},
		Seed:  []string{`INSERT INTO p (id) VALUES (1), (2)`},
		Conns: 3,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.S(1, `UPDATE p SET v = 1 WHERE id = 1`),
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO c VALUES (10, 7, 1)`),
			difftest.S(2, rr),
			difftest.Q(2, `SELECT id FROM c WHERE a = 7 FOR UPDATE`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
			difftest.S(2, `COMMIT`),
		},
	},
	{
		// An index over a primary key column holds it once: a delete holds
		// the entry a search along the index locks.
		Name:   "a search waits for a deleted entry of an index over a key column",
		Schema: []string{`CREATE TABLE t (tenant INT, id INT, v INT NOT NULL DEFAULT 0, PRIMARY KEY (tenant, id), KEY (id))` + binary},
		Seed:   []string{`INSERT INTO t (tenant, id) VALUES (1, 1), (1, 5), (1, 9)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `DELETE FROM t WHERE tenant = 1 AND id = 5`),
			difftest.S(1, rr),
			difftest.Q(1, `SELECT v FROM t WHERE id BETWEEN 3 AND 4 FOR UPDATE`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// An update waiting on a later index's check has written its new
		// entry in an earlier one, where a search meets it and waits.
		Name: "a search meets an update's entry written before its wait",
		Schema: []string{
			`CREATE TABLE w (id INT PRIMARY KEY, a INT NOT NULL, b INT NULL, UNIQUE KEY ua (a), UNIQUE KEY ub (b))` + binary,
		},
		Seed:  []string{`INSERT INTO w VALUES (1, 1, 1), (2, 2, 2)`},
		Conns: 3,
		Steps: []difftest.Step{
			difftest.S(2, rr),
			difftest.S(2, `INSERT INTO w VALUES (3, 3, 7)`),
			difftest.S(0, rr),
			difftest.S(0, `UPDATE w SET a = 50, b = 7 WHERE id = 1`),
			difftest.S(1, rr),
			difftest.Q(1, `SELECT id FROM w WHERE a BETWEEN 40 AND 60 FOR UPDATE`),
			difftest.S(2, `ROLLBACK`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A savepoint taken before the transaction ran anything in InnoDB
		// rolls back all of it, every lock and gap included.
		Name:   "rollback to a savepoint taken first releases every lock",
		Schema: []string{`CREATE TABLE n (id INT PRIMARY KEY, a INT NULL, b INT, UNIQUE KEY (a, b))` + binary},
		Seed:   []string{`INSERT INTO n VALUES (1, NULL, 1), (2, NULL, 9)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `SAVEPOINT s`),
			difftest.S(0, `UPDATE n SET b = 5 WHERE id = 1`),
			difftest.S(0, `ROLLBACK TO SAVEPOINT s`),
			difftest.S(1, `INSERT INTO n VALUES (3, NULL, 7)`),
			difftest.S(1, `UPDATE n SET b = 2 WHERE id = 1`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, a, b FROM n ORDER BY id`),
		},
	},
	{
		// A session setting does not start the transaction in InnoDB.
		Name:   "rollback to a savepoint after a setting releases every lock",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `SET SESSION innodb_lock_wait_timeout = 5`),
			difftest.S(0, `SAVEPOINT s`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `ROLLBACK TO SAVEPOINT s`),
			difftest.S(1, `UPDATE stock SET n = 5 WHERE sku = 'apple'`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT sku, n FROM stock ORDER BY sku`),
		},
	},
	{
		// A unique key with a NULL is in the index all the same: an update
		// moving it writes a new entry, whose rollback leaves its gap.
		Name:   "rollback leaves the gap of a moved unique key with a NULL",
		Schema: []string{`CREATE TABLE n (id INT PRIMARY KEY, a INT NULL, b INT, UNIQUE KEY (a, b))` + binary},
		Seed:   []string{`INSERT INTO n VALUES (1, NULL, 1), (2, NULL, 9)`},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM n ORDER BY id`),
			difftest.S(0, `SAVEPOINT s`),
			difftest.S(0, `UPDATE n SET b = 5 WHERE id = 1`),
			difftest.S(0, `ROLLBACK TO SAVEPOINT s`),
			difftest.S(1, `INSERT INTO n VALUES (3, NULL, 7)`),
			difftest.S(0, `ROLLBACK`),
			difftest.Q(1, `SELECT id, a, b FROM n ORDER BY id`),
		},
	},
	{
		// A query of no table does not start the transaction in InnoDB.
		Name:   "rollback to a savepoint after a query of no table releases every lock",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT 1`),
			difftest.S(0, `SAVEPOINT s`),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.S(0, `ROLLBACK TO SAVEPOINT s`),
			difftest.S(1, `UPDATE stock SET n = 5 WHERE sku = 'apple'`),
			difftest.S(0, `ROLLBACK`),
		},
	},
	{
		// An insert that waited for a writer of its value, which then
		// committed, fails holding the duplicate check's shared lock, which
		// a write of that value waits for.
		Name:   "a duplicate found after a wait is held in share mode",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, code VARCHAR(5), UNIQUE KEY (code))` + binary},
		Seed:   []string{`INSERT INTO u VALUES (1, 'a')`},
		Conns:  3,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.S(1, `INSERT INTO u VALUES (3, 'c')`),
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO u VALUES (4, 'c')`),
			difftest.S(1, `COMMIT`),
			difftest.S(2, rr),
			difftest.S(2, `UPDATE u SET code = 'z' WHERE id = 3`),
			difftest.S(0, `ROLLBACK`),
			difftest.S(2, `ROLLBACK`),
		},
	},
	{
		Name:   "inserts failing on the same key do not wait for each other",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.S(0, `INSERT INTO stock VALUES ('apple', 2)`),
			difftest.S(1, `INSERT INTO stock VALUES ('apple', 3)`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		Name:   "concurrent insert of the same key",
		Schema: stockSchema, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `INSERT INTO stock VALUES ('apple', 1)`),
			difftest.S(1, `INSERT INTO stock VALUES ('apple', 2)`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "insert ignore skips a duplicate",
		Schema: stockSchema, Seed: stockSeed, Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `INSERT IGNORE INTO stock VALUES ('apple', 5), ('plum', 5)`),
			difftest.Q(0, `SELECT sku, n FROM stock ORDER BY sku`),
		},
	},
	{
		Name:   "update counts the rows it changed",
		Schema: stockSchema, Seed: stockSeed, Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `UPDATE stock SET n = 1`),
			difftest.S(0, `UPDATE stock SET n = 2 WHERE sku = 'apple'`),
			difftest.S(0, `INSERT INTO stock VALUES ('apple', 9) ON DUPLICATE KEY UPDATE n = 9`),
		},
	},
	{
		Name:   "serializable plain reads take shared locks",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, ser),
			difftest.Q(0, `SELECT n FROM stock WHERE sku = 'apple'`),
			difftest.S(1, `UPDATE stock SET n = 5 WHERE sku = 'apple'`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "skip locked",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(1, rr),
			difftest.Q(0, `SELECT sku FROM stock ORDER BY sku LIMIT 1 FOR UPDATE SKIP LOCKED`),
			difftest.Q(1, `SELECT sku FROM stock ORDER BY sku LIMIT 1 FOR UPDATE SKIP LOCKED`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		Name:   "nowait",
		Schema: stockSchema, Seed: stockSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE stock SET n = 0 WHERE sku = 'apple'`),
			difftest.Q(1, `SELECT sku FROM stock WHERE sku = 'apple' FOR UPDATE NOWAIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "a limited scan locks up to where it stops",
		Schema: itemsSchema, Seed: itemsSeed, Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.S(0, `UPDATE items SET v = 1 WHERE k >= 0 ORDER BY k LIMIT 1`),
			difftest.S(1, `UPDATE items SET v = 2 WHERE id = 30`),
			difftest.S(1, `INSERT INTO items (id, k) VALUES (25, 25)`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		Name:   "decimal scale and arithmetic",
		Schema: []string{`CREATE TABLE m (id INT PRIMARY KEY, price DECIMAL(10,2), small DECIMAL(4,1), whole DECIMAL)`},
		Seed:   []string{`INSERT INTO m (id, price) VALUES (1, 100.50), (2, 10.00), (3, 0.10), (4, 0.20)`},
		Conns:  1,
		Steps: []difftest.Step{
			difftest.S(0, `INSERT INTO m (id, price) VALUES (5, 1.005), (6, '2.999'), (7, -1.005)`),
			difftest.Q(0, `SELECT id FROM m WHERE price IN (1.01, 3, -1.01) ORDER BY id`),
			difftest.S(0, `INSERT INTO m (id, whole) VALUES (8, 2.5)`),
			difftest.Q(0, `SELECT id FROM m WHERE whole = 3`),
			difftest.S(0, `INSERT INTO m (id, small) VALUES (9, 999.95)`),
			difftest.S(0, `UPDATE m SET price = price * 1.1 WHERE id = 1`),
			difftest.S(0, `UPDATE m SET price = price / 3 WHERE id = 2`),
			difftest.Q(0, `SELECT id FROM m WHERE price IN (110.55, 3.33) ORDER BY id`),
			difftest.Q(0, `SELECT id FROM m WHERE id = 3 AND 0.1 + 0.2 = 0.3 AND 1 / 8 = 0.125`),
			difftest.Q(0, `SELECT COUNT(*) FROM m WHERE id IN (3, 4) HAVING SUM(price) > 0.29`),
			difftest.Q(0, `SELECT COUNT(*) FROM m WHERE id IN (3, 4) HAVING SUM(price) < 0.31`),
			difftest.Q(0, `SELECT COUNT(*) FROM m WHERE id IN (3, 4) HAVING AVG(price) < 0.16`),
			difftest.Q(0, `SELECT id FROM m WHERE price * 1.1 > 0.2 ORDER BY id`),
		},
	},
	{
		Name:   "pow with a result that is not a finite number",
		Schema: []string{`CREATE TABLE p (id INT PRIMARY KEY, x DOUBLE, y DOUBLE)`},
		Seed:   []string{`INSERT INTO p VALUES (1, 0, -1), (2, -1, 0.5), (3, -2, 2)`},
		Conns:  1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT POW(x, y) > 0 FROM p WHERE id = 1`),
			difftest.Q(0, `SELECT POWER(x, y) > 0 FROM p WHERE id = 2`),
			difftest.Q(0, `SELECT id FROM p WHERE id = 3 AND POW(x, y) = 4`),
			difftest.Q(0, `SELECT POW('-1', '0.5') > 0`),
			difftest.Q(0, `SELECT POW(0, -1) FROM p WHERE false`),
			difftest.S(0, `UPDATE p SET y = POW(x, y) WHERE id = 1`),
		},
	},
	{
		Name: "aggregates and windows in the clauses that allow them, beside those that allow none",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE TABLE u (id INT PRIMARY KEY, m INT)` + binary,
		},
		Seed:  []string{`INSERT INTO t VALUES (1, 2), (2, 3)`, `INSERT INTO u VALUES (1, 10)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT count(*) FROM t HAVING max(n) > 0`),
			difftest.Q(0, `SELECT n FROM t GROUP BY n ORDER BY max(id), n`),
			difftest.Q(0, `SELECT id, row_number() OVER (ORDER BY id) FROM t ORDER BY row_number() OVER (ORDER BY id)`),
			difftest.Q(0, `SELECT id FROM t WHERE n < (SELECT max(m) FROM u) ORDER BY id`),
			difftest.Q(0, `SELECT id FROM t WHERE false AND (SELECT max(m) FROM u) > 0`),
			difftest.S(0, `UPDATE t SET n = (SELECT max(m) FROM u) WHERE id = 1`),
			difftest.S(0, `INSERT INTO t SELECT 3, max(m) FROM u`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
		},
	},
	{
		// MySQL opens every table a statement reads before it runs it, so a
		// missing one fails it even where no row reaches it, but not the
		// tables of a CTE nothing reads.
		Name: "a table that does not exist fails the statement where no row reaches it",
		Schema: []string{
			`CREATE TABLE e (id INT PRIMARY KEY)` + binary,
			`CREATE TABLE f (id INT PRIMARY KEY)` + binary,
		},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT (SELECT 1 FROM missing) FROM e`),
			difftest.Q(0, `SELECT 1 FROM e WHERE EXISTS (SELECT 1 FROM missing WHERE missing.id = e.id)`),
			difftest.Q(0, `SELECT 1 FROM e WHERE false AND EXISTS (SELECT 1 FROM missing)`),
			difftest.Q(0, `SELECT 1 FROM e LEFT JOIN missing ON false WHERE false`),
			difftest.Q(0, `SELECT 1 FROM e WHERE false UNION SELECT 1 FROM missing WHERE false`),
			difftest.S(0, `UPDATE e SET id = (SELECT 1 FROM missing) WHERE false`),
			difftest.S(0, `DELETE FROM e WHERE id IN (SELECT id FROM missing)`),
			difftest.S(0, `INSERT INTO f SELECT id FROM e WHERE false AND EXISTS (SELECT 1 FROM missing)`),
			difftest.S(0, `INSERT INTO f VALUES (1) ON DUPLICATE KEY UPDATE id = (SELECT 1 FROM missing)`),
			difftest.Q(0, `WITH c AS (SELECT * FROM missing) SELECT 1 FROM e WHERE false AND EXISTS (SELECT 1 FROM c)`),
			difftest.Q(0, `WITH c AS (SELECT * FROM missing), c2 AS (SELECT * FROM c) SELECT 1 FROM c2 WHERE false`),
			// The tables of a CTE nothing reads are not opened, at any depth.
			difftest.Q(0, `WITH c AS (SELECT * FROM missing) SELECT 1`),
			difftest.Q(0, `WITH c AS (SELECT * FROM missing), c2 AS (SELECT * FROM c) SELECT 1`),
			difftest.Q(0, `SELECT 1 FROM e WHERE false AND EXISTS (WITH c AS (SELECT * FROM missing) SELECT 1)`),
			difftest.Q(0, `WITH c AS (SELECT * FROM missing) SELECT 1 FROM (WITH d AS (SELECT * FROM c) SELECT 1) x`),
			difftest.Q(0, `WITH c AS (SELECT * FROM missing) SELECT 1 FROM (WITH d AS (SELECT * FROM c) SELECT 1 FROM d) x WHERE false`),
			// A CTE of the name stands for the table.
			difftest.Q(0, `WITH missing AS (SELECT 1 AS id) SELECT 1 FROM e WHERE false AND EXISTS (SELECT 1 FROM missing)`),
		},
	},
	{
		Name:   "a boolean written by CONCAT",
		Schema: []string{`CREATE TABLE u (id INT PRIMARY KEY, b BOOL)` + binary},
		Seed:   []string{`INSERT INTO u VALUES (1, true), (2, false), (3, NULL)`},
		Conns:  1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT CONCAT(TRUE, 'x'), CONCAT(FALSE), CONCAT(1 = 1, 'y')`),
			difftest.Q(0, `SELECT id, CONCAT(b, 'x'), CONCAT(b = 1, 'x') FROM u ORDER BY id`),
			difftest.Q(0, `SELECT id FROM u WHERE CONCAT(b, id) = '02'`),
		},
	},
	{
		// A CTE's name matches as case-sensitively as a table's, so a
		// reference spelled in another case reads the table.
		Name: "a CTE stands only for a reference spelled in its case",
		Schema: []string{
			`CREATE TABLE e (id INT PRIMARY KEY)` + binary,
			`CREATE TABLE c (id INT PRIMARY KEY)` + binary,
		},
		Seed:  []string{`INSERT INTO c VALUES (1)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.Q(0, `WITH C AS (SELECT 5 AS id) SELECT id FROM c`),
			difftest.Q(0, `WITH C AS (SELECT 5 AS id) SELECT id FROM C`),
			difftest.Q(0, `WITH C AS (SELECT * FROM missing) SELECT 1 FROM e WHERE false AND EXISTS (SELECT 1 FROM c)`),
			difftest.Q(0, `WITH c AS (SELECT 5 AS id) SELECT id FROM C`),
		},
	},
	{
		// MySQL keeps the columns a view's * covers when it creates the
		// view, as Postgres does.
		Name: "a view's * covers the columns its table had when it was created",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE TABLE u (id INT PRIMARY KEY, m INT)` + binary,
			`CREATE VIEW tv AS SELECT * FROM t`,
			`CREATE VIEW jv AS SELECT m FROM t JOIN u ON t.id = u.id`,
			`CREATE TABLE w (a INT)` + binary,
			`CREATE VIEW ov AS SELECT (SELECT 2 AS a UNION ALL SELECT 1 ORDER BY a+0 LIMIT 1) AS k FROM w`,
			`ALTER TABLE t ADD COLUMN x INT`,
			`ALTER TABLE t ADD COLUMN m INT`,
		},
		Seed:  []string{`INSERT INTO t (id, n, m) VALUES (1, 2, 7)`, `INSERT INTO u VALUES (1, 5)`, `INSERT INTO w VALUES (5)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT * FROM tv`),
			difftest.Q(0, `SELECT m FROM jv`),
			difftest.Q(0, `SELECT k FROM ov`),
		},
	},
	{
		// A view names each bare column of its query after the column, which
		// leaves a limited locking scan through it stopping after its rows.
		Name: "a limited locking scan in a view locks only the rows it reads",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY)` + binary,
			`CREATE VIEW lv AS SELECT * FROM (SELECT id FROM t WHERE id >= 1 ORDER BY id LIMIT 1 FOR UPDATE) d`,
			`CREATE VIEW sv AS SELECT * FROM (SELECT * FROM t WHERE id >= 1 ORDER BY id LIMIT 1 FOR UPDATE) d`,
		},
		Seed:  []string{`INSERT INTO t VALUES (1), (2), (3)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT id FROM lv`),
			difftest.Q(0, `SELECT id FROM sv`),
			difftest.S(1, rr),
			difftest.S(1, `DELETE FROM t WHERE id = 3`),
			difftest.S(1, `COMMIT`),
			difftest.S(0, `COMMIT`),
		},
	},
	{
		// An alias that repeats the name of a column of a query around the
		// scan is no column of the scan, so the scan orders by its value.
		Name: "a limited locking scan ordered by an alias of an outer column",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY)` + binary,
			`CREATE TABLE u (id INT PRIMARY KEY)` + binary,
		},
		Seed:  []string{`INSERT INTO t VALUES (1), (2), (3)`, `INSERT INTO u VALUES (1)`},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(0, rr),
			difftest.Q(0, `SELECT (SELECT u.id AS id FROM t WHERE t.id >= 1 ORDER BY id DESC LIMIT 1 FOR UPDATE) AS k FROM u`),
			difftest.S(1, rr),
			difftest.S(1, `DELETE FROM t WHERE id = 1`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
	{
		// A write whose target is a view is refused (TestWriteThroughViewRefused),
		// and one that only reads a view writes the table as before.
		Name: "a write that reads a view writes its own table",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE VIEW tv AS SELECT * FROM t WHERE n > 1`,
		},
		Seed:  []string{`INSERT INTO t VALUES (1, 2), (2, 1), (3, 3)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `UPDATE t JOIN tv ON tv.id = t.id SET t.n = t.n + 10`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
			// MySQL keeps the case of a table name on Linux, so TV names no
			// relation rather than the view.
			difftest.S(0, `UPDATE TV SET n = 5`),
			difftest.S(0, `DELETE FROM TV`),
		},
	},
	{
		// A subquery of a write that reads the write's own table fails with
		// 1093, at any depth and under any alias of the table. One that reads
		// it through a derived table or a CTE runs, as does INSERT ... SELECT
		// and a join of the table to itself. A view of the table in such a
		// subquery is refused (TestTargetReadRefused).
		Name: "a write whose subquery reads its own table",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE TABLE u (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE VIEW uv AS SELECT * FROM u`,
		},
		Seed:  []string{`INSERT INTO t VALUES (1, 2), (2, 1), (3, 3)`, `INSERT INTO u VALUES (1, 1), (3, 3)`},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `DELETE FROM t WHERE id IN (SELECT id FROM t WHERE id = 3)`),
			difftest.S(0, `UPDATE t SET n = (SELECT max(n) FROM t)`),
			difftest.S(0, `UPDATE t x SET n = (SELECT max(n) FROM t AS z)`),
			difftest.S(0, `UPDATE t SET n = 1 WHERE EXISTS (SELECT 1 FROM t z WHERE z.id = t.id + 1)`),
			difftest.S(0, `DELETE FROM t WHERE n > (SELECT avg(n) FROM t)`),
			difftest.S(0, `DELETE FROM t WHERE id NOT IN (SELECT id FROM u UNION SELECT id FROM t)`),
			difftest.S(0, `UPDATE t SET n = (SELECT max(n) FROM u WHERE u.id IN (SELECT id FROM t))`),
			difftest.S(0, `DELETE FROM t WHERE id IN (SELECT x.id FROM (SELECT id FROM u) x JOIN t ON t.id = x.id)`),
			difftest.S(0, `DELETE FROM t ORDER BY (SELECT max(n) FROM t) LIMIT 1`),
			difftest.S(0, `UPDATE t JOIN u ON u.id = t.id SET t.n = (SELECT max(n) FROM t)`),
			difftest.S(0, `UPDATE t JOIN u ON u.id = t.id AND u.id IN (SELECT id FROM t) SET t.n = 5`),
			difftest.S(0, `INSERT INTO t VALUES ((SELECT max(id) FROM t) + 1, 0)`),
			difftest.S(0, `INSERT IGNORE INTO t VALUES ((SELECT max(id) FROM t) + 1, 0)`),
			difftest.S(0, `INSERT INTO t SET id = 9, n = (SELECT max(n) FROM t)`),
			difftest.S(0, `INSERT INTO t VALUES (1, 0) ON DUPLICATE KEY UPDATE n = (SELECT max(n) FROM t)`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
			difftest.S(0, `UPDATE t SET n = (SELECT max(n) FROM (SELECT n FROM t) x) WHERE id = 1`),
			difftest.S(0, `DELETE FROM t WHERE id IN (SELECT id FROM (SELECT id FROM t WHERE id IN (SELECT id FROM t)) x WHERE id = 3)`),
			difftest.S(0, `UPDATE t SET n = 7 WHERE id IN (WITH c AS (SELECT id FROM t) SELECT id FROM c WHERE id = 2)`),
			difftest.S(0, `UPDATE t JOIN u ON u.id = t.id SET t.n = 5 WHERE t.id IN (SELECT id FROM (SELECT id FROM t) d)`),
			difftest.S(0, `UPDATE t JOIN t z ON z.id = t.id SET t.n = z.n + 1`),
			difftest.S(0, `UPDATE t JOIN (SELECT id FROM t) x ON x.id = t.id SET t.n = t.n + 1 WHERE x.id = 2`),
			difftest.S(0, `UPDATE t SET n = (SELECT max(n) FROM uv) WHERE id = 2`),
			difftest.S(0, `UPDATE t SET n = (SELECT max(n) FROM u) WHERE id IN (SELECT id FROM u)`),
			difftest.S(0, `INSERT INTO t SELECT id + 10, n FROM t WHERE id IN (SELECT id FROM t)`),
			difftest.S(0, `INSERT INTO t SELECT 1, 0 ON DUPLICATE KEY UPDATE n = (SELECT max(n) FROM t)`),
			difftest.S(0, `INSERT INTO t VALUES (9, (SELECT 1 FROM (SELECT 1 FROM t LIMIT 1) d))`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
		},
	},
	{
		// MySQL resolves every column name before it runs a statement, so
		// a name a migration renamed or dropped fails with 1054, and one
		// two tables have with 1052, whatever rows the statement reads.
		Name: "column names resolve as MySQL resolves them",
		Schema: []string{
			`CREATE TABLE users (id INT PRIMARY KEY, name VARCHAR(10) NOT NULL)` + binary,
			`CREATE TABLE orders (id INT PRIMARY KEY, user_id INT NOT NULL, total INT NOT NULL, status VARCHAR(10) NOT NULL)` + binary,
		},
		Seed: []string{
			`INSERT INTO users VALUES (1, 'alice'), (2, 'bob')`,
			`INSERT INTO orders VALUES (1, 1, 20, 'new'), (2, 1, 5, 'new'), (3, 2, 30, 'new')`,
		},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT o.id, u.name FROM orders o JOIN users u ON u.id = o.user_id ORDER BY o.id`),
			difftest.Q(0, `SELECT o.ID, u.NAME FROM orders o LEFT JOIN users u ON u.id = o.user_id WHERE o.Total > 10 ORDER BY ID`),
			difftest.Q(0, `SELECT user_id AS uid, count(*) AS c FROM orders GROUP BY uid HAVING c > 1 ORDER BY uid`),
			difftest.Q(0, `SELECT user_id, count(*) FROM orders GROUP BY user_id HAVING user_id > 1`),
			difftest.Q(0, `SELECT id FROM users WHERE id IN (SELECT user_id FROM orders WHERE total > 10) ORDER BY id`),
			difftest.Q(0, `SELECT u.id, (SELECT count(*) FROM orders WHERE orders.user_id = u.id AND total > 1) AS c FROM users u ORDER BY c DESC`),
			difftest.Q(0, `SELECT name FROM users u WHERE EXISTS (SELECT 1 FROM orders o WHERE o.user_id = u.id AND status = 'new') ORDER BY name`),
			difftest.Q(0, `SELECT d.uid, d.n FROM (SELECT user_id AS uid, count(*) AS n FROM orders GROUP BY user_id) d ORDER BY d.uid`),
			difftest.Q(0, `SELECT d.id FROM (SELECT * FROM orders) d WHERE d.total > 10 ORDER BY d.id`),
			difftest.Q(0, `WITH c AS (SELECT user_id, sum(total) AS s FROM orders GROUP BY user_id) SELECT user_id FROM c WHERE s > 25 ORDER BY user_id`),
			difftest.Q(0, `SELECT id FROM orders UNION SELECT id FROM users ORDER BY id`),
			difftest.Q(0, `SELECT 1 AS X UNION ALL SELECT 2 ORDER BY X DESC LIMIT 1`),
			difftest.Q(0, `WITH unused AS (SELECT amount FROM orders) SELECT 1`),
			difftest.Q(0, `SELECT o.* FROM orders o JOIN users u ON u.id = o.user_id ORDER BY id DESC`),
			difftest.S(0, `INSERT INTO orders (id, user_id, total, status) VALUES (1, 1, 99, 'new') ON DUPLICATE KEY UPDATE total = VALUES(total) + total, status = 'dup'`),
			difftest.S(0, `INSERT INTO orders (id, user_id, total, status) VALUES (2, 1, 7, 'new') AS new ON DUPLICATE KEY UPDATE total = new.total + orders.total`),
			difftest.S(0, `UPDATE orders o JOIN users u ON u.id = o.user_id SET o.status = 'vip' WHERE u.name = 'bob'`),
			difftest.S(0, `UPDATE orders SET total = total + 1 WHERE status = 'new' ORDER BY id LIMIT 1`),
			difftest.S(0, `DELETE FROM orders WHERE status = 'gone'`),
			difftest.Q(0, `SELECT id, total, status FROM orders ORDER BY id`),
			difftest.Q(0, `SELECT amount FROM orders`),
			difftest.Q(0, `SELECT id FROM orders WHERE false AND amount > 0`),
			difftest.S(0, `UPDATE orders SET status = 'x' WHERE state = 'new'`),
			difftest.S(0, `UPDATE orders SET state = 'x' WHERE id = 1`),
			difftest.S(0, `INSERT INTO orders (id, user_id, amount, status) VALUES (9, 1, 1, 'new')`),
			difftest.S(0, `INSERT INTO orders (id, user_id, total, status) VALUES (1, 1, 1, 'new') ON DUPLICATE KEY UPDATE total = VALUES(amount)`),
			difftest.S(0, `DELETE FROM orders WHERE state = 'new'`),
			difftest.Q(0, `SELECT o.id FROM orders o JOIN users u ON u.id = o.user_id WHERE u.email = ''`),
			difftest.Q(0, `SELECT o.id FROM orders o JOIN users u ON u.id = x.user_id`),
			difftest.Q(0, `SELECT user_id AS uid FROM orders WHERE uid = 1`),
			difftest.Q(0, `SELECT id FROM orders GROUP BY id HAVING total > 1`),
			difftest.Q(0, `SELECT id FROM users WHERE id IN (SELECT user_id FROM orders WHERE amount > 0)`),
			difftest.Q(0, `SELECT id FROM orders o JOIN users u ON u.id = o.user_id`),
			difftest.Q(0, `SELECT o.id, u.id FROM orders o JOIN users u ON u.id = o.user_id ORDER BY id`),
			difftest.Q(0, `SELECT o.total AS k, u.id AS k FROM orders o JOIN users u ON u.id = o.user_id ORDER BY k`),
			difftest.Q(0, `SELECT o.*, count(*) FROM orders o JOIN users u ON u.id = o.user_id GROUP BY o.id HAVING u.name <> ''`),
			difftest.S(0, `UPDATE orders o JOIN users u ON u.id = o.user_id SET o.status = 'x' WHERE id = 1`),
			difftest.S(0, `UPDATE orders o JOIN users u ON u.id = u2.id JOIN users u2 ON u2.id = o.user_id SET o.status = 'x'`),
			difftest.S(0, `UPDATE orders AS o SET orders.status = 'x'`),
			difftest.S(0, `UPDATE orders JOIN (SELECT 1 AS STATUS) d ON TRUE SET status = 'x'`),
			difftest.S(0, `INSERT INTO orders (id, user_id, total, status) VALUES (1, 1, 1, 'new') ON DUPLICATE KEY UPDATE ghost.status = 'x'`),
			difftest.Q(0, `SELECT d.*, count(*) FROM orders o CROSS JOIN (SELECT 1) d GROUP BY o.id HAVING o.total > 0`),
			difftest.S(0, `INSERT INTO orders (id, id, user_id, total, status) VALUES (7, 8, 1, 1, 'new')`),
			difftest.S(0, `INSERT INTO orders (id, ID, user_id, total, status) VALUES (7, 8, 1, 1, 'new')`),
			difftest.S(0, `UPDATE orders o JOIN users u ON name <> '' JOIN users u2 ON u2.id = o.user_id SET o.status = 'y' WHERE o.id = 3`),
			difftest.Q(0, `SELECT count(*) FROM orders o JOIN users u ON u.id = o.user_id GROUP BY o.user_id HAVING id > 0`),
			difftest.Q(0, `SELECT id, total, status FROM orders ORDER BY id`),
		},
	},
	{
		// MySQL resolves a column qualified by a database against the
		// tables of that database only, so one naming no database of the
		// statement's tables fails with 1054. A derived table, a CTE and
		// the row alias take any database. Each case runs in a database
		// of its own, which the statements cannot name, so the forms
		// naming it are in mysql_test.go.
		Name: "a column qualified by another database",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT)` + binary,
		},
		Seed: []string{
			`INSERT INTO t VALUES (1, 2)`,
		},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT wrong.t.id FROM t`),
			difftest.Q(0, `SELECT id FROM t x WHERE wrong.x.n = 2`),
			difftest.Q(0, `SELECT wrong.d.x FROM (SELECT 3 AS x) d`),
			difftest.Q(0, `WITH c AS (SELECT 4 AS x) SELECT wrong.c.x FROM c`),
			difftest.S(0, `UPDATE t SET wrong.t.n = 3 WHERE id = 1`),
			difftest.S(0, `DELETE FROM t WHERE wrong.t.id = 1`),
			difftest.S(0, `INSERT INTO t VALUES (1, 9) ON DUPLICATE KEY UPDATE wrong.t.n = 1`),
			difftest.S(0, `INSERT INTO t VALUES (1, 9) ON DUPLICATE KEY UPDATE n = wrong.t.n`),
			difftest.S(0, `INSERT INTO t VALUES (1, 9) AS new ON DUPLICATE KEY UPDATE n = wrong.new.n + 1`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
		},
	},
	{
		// MySQL resolves a qualified VALUES() argument against the target
		// table only, in its case, and fails any other qualifier, the row
		// alias's and a table of the SELECT's among them, with 1054. Each
		// case runs in a database of its own, which the statements cannot
		// name, so the forms naming it are in mysql_test.go.
		Name: "a qualified VALUES() argument names the target table",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE TABLE u (id INT PRIMARY KEY, n INT)` + binary,
		},
		Seed: []string{
			`INSERT INTO t VALUES (1, 2)`,
			`INSERT INTO u VALUES (1, 5)`,
		},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `INSERT INTO t VALUES (1, 9) ON DUPLICATE KEY UPDATE n = VALUES(wrong.t.n)`),
			difftest.S(0, `INSERT INTO t VALUES (1, 9) ON DUPLICATE KEY UPDATE n = VALUES(u.n)`),
			difftest.S(0, `INSERT INTO t VALUES (1, 9) ON DUPLICATE KEY UPDATE n = VALUES(T.n)`),
			difftest.S(0, `INSERT INTO t VALUES (1, 9) ON DUPLICATE KEY UPDATE n = VALUES(excluded.n)`),
			difftest.S(0, `INSERT INTO t VALUES (1, 9) AS r ON DUPLICATE KEY UPDATE n = VALUES(r.n)`),
			difftest.S(0, `INSERT INTO t SELECT * FROM u ON DUPLICATE KEY UPDATE n = VALUES(u.n)`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
			difftest.S(0, `INSERT INTO t VALUES (1, 10) ON DUPLICATE KEY UPDATE n = VALUES(t.n)`),
			difftest.S(0, `INSERT INTO t VALUES (1, 11) ON DUPLICATE KEY UPDATE n = VALUES(t.N) + 1`),
			difftest.S(0, `INSERT INTO t VALUES (1, 13) AS r ON DUPLICATE KEY UPDATE n = VALUES(t.n) + r.n`),
			difftest.S(0, `INSERT INTO t SELECT id, 30 FROM u ON DUPLICATE KEY UPDATE n = VALUES(t.n)`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
		},
	},
	{
		// MySQL resolves a qualified entry of an INSERT's column list
		// against the target table, in its case, and fails one naming
		// another table or database with 1054.
		Name: "a qualified INSERT column names the target table",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE TABLE u (id INT PRIMARY KEY, n INT)` + binary,
			`CREATE TABLE Foo (id INT PRIMARY KEY, n INT)` + binary,
		},
		Seed: []string{
			`INSERT INTO t VALUES (1, 2)`,
		},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `INSERT INTO t (t.id, t.n) VALUES (2, 3)`),
			difftest.S(0, `INSERT INTO t (t.ID, n) VALUES (3, 3)`),
			difftest.S(0, `INSERT INTO t SET t.id = 4, n = 3`),
			difftest.S(0, `INSERT INTO t (t.id, n) SELECT 5, 3`),
			difftest.S(0, `INSERT INTO t (wrong.t.id, n) VALUES (6, 3)`),
			difftest.S(0, `INSERT INTO t (u.id, n) VALUES (7, 3)`),
			difftest.S(0, `INSERT INTO t (T.id, n) VALUES (8, 3)`),
			difftest.S(0, `INSERT INTO t (new.id, n) VALUES (9, 3) AS new`),
			difftest.S(0, `INSERT INTO t SET u.id = 10, n = 3`),
			difftest.S(0, `INSERT INTO t (u.id, n) SELECT 11, 3`),
			difftest.S(0, `INSERT IGNORE INTO t (u.id, n) VALUES (12, 3)`),
			difftest.S(0, `INSERT INTO t (u.id, n) VALUES (1, 3) ON DUPLICATE KEY UPDATE n = 9`),
			difftest.S(0, `INSERT INTO Foo (Foo.id, Foo.n) VALUES (2, 3)`),
			difftest.S(0, `INSERT INTO Foo (foo.id, n) VALUES (3, 3)`),
			difftest.Q(0, `SELECT id, n FROM Foo ORDER BY id`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
		},
	},
	{
		// The upsert reads the existing row of a mixed case table by its
		// own name.
		Name: "ON DUPLICATE KEY UPDATE reads a mixed case table by its name",
		Schema: []string{
			`CREATE TABLE Counters (id INT PRIMARY KEY, n INT NOT NULL)` + binary,
		},
		Seed: []string{
			`INSERT INTO Counters VALUES (1, 2)`,
		},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.S(0, `INSERT INTO Counters VALUES (1, 9) ON DUPLICATE KEY UPDATE n = Counters.n + 1`),
			difftest.Q(0, `SELECT id, n FROM Counters ORDER BY id`),
		},
	},
	{
		// With the default lower_case_table_names=0, a qualifier must
		// match the table's name or alias in its case, while column names
		// fold case.
		Name: "a qualifier matches a table name or alias in its case",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT NOT NULL)` + binary,
			`CREATE TABLE u (id INT PRIMARY KEY, n INT NOT NULL)` + binary,
			`CREATE TABLE Foo (id INT PRIMARY KEY, n INT NOT NULL)` + binary,
		},
		Seed: []string{
			`INSERT INTO t VALUES (1, 2)`,
			`INSERT INTO u VALUES (1, 5)`,
			`INSERT INTO Foo VALUES (1, 7)`,
		},
		Conns: 1,
		Steps: []difftest.Step{
			difftest.Q(0, `SELECT T.id FROM t`),
			difftest.Q(0, `SELECT A.id FROM t AS a`),
			difftest.Q(0, `SELECT a.id FROM t AS A`),
			difftest.Q(0, `SELECT foo.id FROM Foo`),
			difftest.Q(0, `SELECT Foo.id, Foo.N FROM Foo`),
			difftest.Q(0, `WITH c AS (SELECT 1 AS x) SELECT C.x FROM c`),
			difftest.Q(0, `SELECT D.x FROM (SELECT 1 AS x) d`),
			difftest.Q(0, `SELECT a.id FROM t a WHERE EXISTS (SELECT 1 FROM u WHERE u.id = A.id)`),
			difftest.Q(0, `SELECT a.id FROM t a JOIN u b ON B.id = a.id`),
			difftest.Q(0, `SELECT a.id, A.n FROM t a JOIN u A ON A.id = a.id`),
			difftest.S(0, `UPDATE t SET T.n = 3`),
			difftest.S(0, `UPDATE t a SET A.n = 3`),
			difftest.S(0, `UPDATE t SET u.n = 3`),
			difftest.S(0, `UPDATE t a SET a.n = 3 WHERE a.id = 1`),
			difftest.S(0, `DELETE FROM t a WHERE A.id = 0`),
			difftest.S(0, `INSERT INTO t VALUES (1, 2) ON DUPLICATE KEY UPDATE n = T.n + 1`),
			difftest.S(0, `INSERT INTO t VALUES (1, 2) ON DUPLICATE KEY UPDATE T.n = 1`),
			difftest.S(0, `INSERT INTO t VALUES (1, 2) AS new ON DUPLICATE KEY UPDATE n = NEW.n`),
			difftest.S(0, `INSERT INTO Foo VALUES (1, 2) ON DUPLICATE KEY UPDATE n = foo.n + 1`),
			difftest.S(0, `INSERT INTO t VALUES (1, 2) AS T ON DUPLICATE KEY UPDATE n = T.n + t.n`),
			difftest.S(0, `INSERT INTO t VALUES (1, 2) AS New ON DUPLICATE KEY UPDATE n = New.n + 10`),
			difftest.Q(0, `SELECT id, n FROM t ORDER BY id`),
		},
	},
	{
		// The alias T hides the table T, so T.n is the outer row's column
		// and the joined search looks up T(5), clear of the lock on T(1).
		Name: "an alias hides its table's name in a joined locking search",
		Schema: []string{
			`CREATE TABLE t (id INT PRIMARY KEY, n INT NOT NULL)` + binary,
			`CREATE TABLE T (id INT PRIMARY KEY)` + binary,
		},
		Seed: []string{
			`INSERT INTO t VALUES (1, 5)`,
			`INSERT INTO T VALUES (1), (5)`,
		},
		Conns: 2,
		Steps: []difftest.Step{
			difftest.S(1, rr),
			difftest.Q(1, `SELECT id FROM T WHERE id = 1 FOR UPDATE`),
			difftest.S(0, rr),
			difftest.Q(0, `SELECT T.id, t.id FROM t AS T JOIN T AS t ON t.id = T.n WHERE T.id = 1 FOR UPDATE NOWAIT`),
			difftest.S(0, `COMMIT`),
			difftest.S(1, `COMMIT`),
		},
	},
}

// outerKeyCases are locking subqueries ordered by a column of the outer query,
// which MySQL sorts by rather than dropping it as a constant.
func outerKeyCases() []difftest.Case {
	var out []difftest.Case
	for _, c := range []struct{ name, query string }{
		{"column", `SELECT (SELECT t.v FROM t WHERE t.id <= 6 ORDER BY u.w LIMIT 1 FOR UPDATE) FROM u WHERE u.w = 7`},
		{"column before a key", `SELECT (SELECT t.v FROM t WHERE t.id <= 6 ORDER BY u.w, t.id LIMIT 1 FOR UPDATE) FROM u WHERE u.w = 7`},
		{"alias", `SELECT (SELECT u.w AS x FROM t WHERE t.id <= 6 ORDER BY x LIMIT 1 FOR UPDATE) FROM u WHERE u.w = 7`},
	} {
		d := orderKeyWait("a locking subquery ordered by an outer "+c.name, rr, []string{
			`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`,
			`CREATE TABLE u (id INT PRIMARY KEY, w INT NOT NULL)`,
		}, `INSERT INTO t VALUES `+seqRows(6, func(i int) string { return fmt.Sprintf("(%d, %d)", i, i*10) }), c.query, 4)
		d.Seed = append(d.Seed, `INSERT INTO u VALUES (1, 7), (2, 8)`)
		out = append(out, d)
	}
	return out
}

func TestDiff(t *testing.T) {
	for _, c := range slices.Concat(cases, orderKeyCases(), outerKeyCases()) {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			difftest.Run(t, backend{}, c)
		})
	}
}

// orderKeyWait runs query in a transaction of isolation level begin and then,
// on another connection, updates row id, which waits only when the read locked
// it.
func orderKeyWait(name, begin string, schema []string, seed, query string, id int) difftest.Case {
	return difftest.Case{
		Name:   name,
		Schema: schema,
		Seed:   []string{seed},
		Conns:  2,
		Steps: []difftest.Step{
			difftest.S(0, begin),
			difftest.Q(0, query),
			difftest.S(1, fmt.Sprintf(`UPDATE t SET v = v + 1 WHERE id = %d`, id)),
			difftest.S(0, `COMMIT`),
		},
	}
}

// orderKeyCases are the locking reads whose ORDER BY has to be read as the
// server reads it, from the select list or as a constant, to pick the row.
func orderKeyCases() []difftest.Case {
	plain := []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL)`}
	plainSeed := `INSERT INTO t VALUES ` + seqRows(300, func(i int) string { return fmt.Sprintf("(%d, %d)", i, 1000-i) })
	keyed := []string{`CREATE TABLE t (id INT PRIMARY KEY, v INT NOT NULL, k INT NOT NULL, KEY (k))`}
	keyedSeed := `INSERT INTO t VALUES ` + seqRows(300, func(i int) string { return fmt.Sprintf("(%d, %d, %d)", i, 1000-i, i) })
	constSeed := `INSERT INTO t VALUES (1, 30, 9), (2, 20, 8), (3, 10, 7), (50, 5, 6), (100, 4, 5), (200, 3, 4)`
	var out []difftest.Case
	add := func(name, begin string, schema []string, seed, query string, ids ...int) {
		for _, id := range ids {
			out = append(out, orderKeyWait(fmt.Sprintf("%s, updating %d", name, id), begin, schema, seed, query, id))
		}
	}
	add("an alias over a column sorts a range", rr, plain, plainSeed,
		`SELECT -id AS id FROM t WHERE id > 290 ORDER BY id DESC LIMIT 1 FOR UPDATE`, 299, 50)
	add("an alias over a column sorts a range without a LIMIT", rr, plain, plainSeed,
		`SELECT -id AS id FROM t WHERE id > 290 ORDER BY id DESC FOR UPDATE`, 299, 50)
	add("an alias over a column sorts a serializable plain read", ser, plain, plainSeed,
		`SELECT -id AS id FROM t WHERE id > 290 ORDER BY id DESC LIMIT 1`, 299, 50)
	add("an alias of a constant ties a range of a secondary index", rr, keyed, constSeed,
		`SELECT 1 AS id, v FROM t WHERE k >= 1 ORDER BY id DESC LIMIT 1 FOR UPDATE`, 1)
	add("an alias of a constant ties a range of the primary key", rr, keyed, constSeed,
		`SELECT 1 AS id, v FROM t WHERE id >= 1 ORDER BY id DESC LIMIT 1 FOR UPDATE`, 1)
	add("an ORDER BY NULL stops a range of the primary key at its LIMIT", rr, keyed, constSeed,
		`SELECT v FROM t WHERE id >= 1 ORDER BY NULL LIMIT 1 FOR UPDATE`, 200)
	add("a negative constant alias is dropped from the order", rr, plain, plainSeed,
		`SELECT -1 AS id, v FROM t WHERE id >= 1 ORDER BY id DESC LIMIT 1 FOR UPDATE`, 2)
	add("a sum of constants is dropped from the order", rr, plain, plainSeed,
		`SELECT 1 + 1 AS id, v FROM t WHERE id >= 1 ORDER BY id DESC LIMIT 1 FOR UPDATE`, 2)
	add("a key after a constant orders the scan", rr, plain, plainSeed,
		`SELECT -1 AS p, id FROM t WHERE id >= 1 ORDER BY p, id DESC LIMIT 1 FOR UPDATE`, 300, 2)
	add("a negative constant ties a range of a secondary index", rr, keyed, keyedSeed,
		`SELECT id, -1 AS p FROM t WHERE k BETWEEN 200 AND 205 ORDER BY p LIMIT 1 FOR UPDATE`, 200, 205)
	return out
}

// seqRows is n rows, the ith as row gives it, from 1.
func seqRows(n int, row func(i int) string) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = row(i + 1)
	}
	return strings.Join(rows, ", ")
}

// seqList is the integers from lo up to hi, hi left out.
func seqList(lo, hi int) string {
	vals := make([]string, 0, hi-lo)
	for v := lo; v < hi; v++ {
		vals = append(vals, fmt.Sprint(v))
	}
	return strings.Join(vals, ", ")
}
