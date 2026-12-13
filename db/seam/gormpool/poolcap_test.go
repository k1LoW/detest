package gormpool_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	glogger "gorm.io/gorm/logger"

	"github.com/k1LoW/detest"
	"github.com/k1LoW/detest/db/postgres"
	"github.com/k1LoW/detest/db/seam/gormpool"
)

// GORM with PrepareStmt on a capped pool, each request fanning out to
// nested workers. The workers are named by their statements, as on a pool
// left to database/sql, so the violation's schedule replays every time.
func TestPreparedStatementsOnACappedPoolReplay(t *testing.T) {
	for _, limit := range []int{0, 2} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			model := func(t *testing.T, s *detest.Sim) {
				sqlDB, store := s.DB("app", postgres.New())
				sqlDB.SetMaxOpenConns(limit)
				if _, err := sqlDB.Exec(`CREATE TABLE counters (id varchar(16) PRIMARY KEY, n int NOT NULL)`); err != nil {
					t.Fatal(err)
				}
				gdb, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: gormpool.New(sqlDB)}), &gorm.Config{DisableAutomaticPing: true, PrepareStmt: true, Logger: glogger.Discard})
				if err != nil {
					t.Fatal(err)
				}
				s.Seed(func() { store.SeedRow("counters", detest.Row{"id": "c", "n": int64(0)}) })
				s.Manual("a", 1, func(p *detest.Proc) error {
					var helpers sync.WaitGroup
					errs := make([]error, 2)
					for i := range 2 {
						helpers.Go(func() {
							var worker sync.WaitGroup
							worker.Go(func() {
								errs[i] = gdb.WithContext(p.Context()).Exec(`UPDATE counters SET n = ? WHERE id = 'c'`, i+1).Error
							})
							worker.Wait()
						})
					}
					helpers.Wait()
					return errors.Join(errs...)
				})
				s.AtQuiescence(func(st *detest.State) error {
					if r, _ := st.Row(store, "counters", "c"); r.Int("n") == 2 {
						return errors.New("worker 2 wrote last")
					}
					return nil
				})
			}
			var schedule string
			detest.Explore(t, func(t *testing.T, s *detest.Sim) {
				model(t, s)
				s.ExpectViolation("worker 2 wrote last")
			}, detest.EagerStart(false), detest.ObserveRuns(func(ri detest.RunInfo) {
				if ri.Reported {
					schedule = ri.Schedule
				}
			}))
			if schedule == "" {
				t.Fatal("no schedule observed")
			}
			for i := range 30 {
				t.Logf("replay %d of %q", i+1, schedule)
				detest.Explore(t, func(t *testing.T, s *detest.Sim) {
					model(t, s)
					s.ExpectViolation("worker 2 wrote last")
				}, detest.EagerStart(false), detest.Replay(schedule))
				if t.Failed() {
					return
				}
			}
		})
	}
}
