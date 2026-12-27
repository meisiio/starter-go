package scheduler

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"example.com/softwarelab/starter/internal/migrations"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

func isolatedDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "sch_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := migrations.Run(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestNightlySchedulerRunsOncePerTehranDay(t *testing.T) {
	db := isolatedDB(t)
	var runs atomic.Int32
	s := New(db, "S6-RCN", 0, 15, func(ctx context.Context, cid string, from, to time.Time, scope string) error {
		runs.Add(1)
		if scope != "ALL" || !to.After(from) {
			t.Errorf("unexpected window/scope: %v %v %s", from, to, scope)
		}
		_, err := db.ExecContext(ctx, `
			INSERT INTO reconciliation_jobs (id, business_date, status, scope, from_time, to_time)
			VALUES ($1, '2026-12-26', 'COMPLETED', 'ALL', $2, $3)
		`, uuid.NewString(), from, to)
		return err
	})
	day := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ran1, err := s.RunForDate(context.Background(), day)
	if err != nil || !ran1 {
		t.Fatalf("first RunForDate: ran=%v err=%v", ran1, err)
	}
	ran2, err := s.RunForDate(context.Background(), day)
	if err != nil || ran2 || runs.Load() != 1 {
		t.Fatalf("second RunForDate must skip: ran=%v runs=%d err=%v", ran2, runs.Load(), err)
	}
}
