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

func TestNightlySchedulerNotCancelledByShortManualOrPartialRun(t *testing.T) {
	db := isolatedDB(t)
	day := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	loc, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		loc = time.FixedZone("Asia/Tehran", 3*3600+1800)
	}
	dayStart := time.Date(2026, 12, 26, 0, 0, 0, 0, loc)
	dayEnd := dayStart.AddDate(0, 0, 1)

	// 1-hour manual COMPLETED run must NOT cancel the nightly full-day run.
	if _, err := db.Exec(`
		INSERT INTO reconciliation_jobs (id, business_date, status, scope, from_time, to_time)
		VALUES ($1, '2026-12-26', 'COMPLETED', 'ALL', $2, $3)
	`, uuid.NewString(), dayStart.UTC(), dayStart.Add(time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
	// A full-day PARTIAL run must ALSO NOT prevent retrying.
	if _, err := db.Exec(`
		INSERT INTO reconciliation_jobs (id, business_date, status, scope, from_time, to_time, completed_at)
		VALUES ($1, '2026-12-26', 'PARTIAL', 'ALL', $2, $3, NOW() - INTERVAL '20 minutes')
	`, uuid.NewString(), dayStart.UTC(), dayEnd.UTC()); err != nil {
		t.Fatal(err)
	}

	var runs atomic.Int32
	s := New(db, "S6-RCN", 0, 15, func(ctx context.Context, cid string, from, to time.Time, scope string) error {
		runs.Add(1)
		_, err := db.ExecContext(ctx, `
			INSERT INTO reconciliation_jobs (id, business_date, status, scope, from_time, to_time)
			VALUES ($1, '2026-12-26', 'COMPLETED', 'ALL', $2, $3)
		`, uuid.NewString(), from, to)
		return err
	})
	ran, err := s.RunForDate(context.Background(), day)
	if err != nil || !ran || runs.Load() != 1 {
		t.Fatalf("expected nightly run after short manual + PARTIAL runs: ran=%v runs=%d err=%v", ran, runs.Load(), err)
	}
	// Now that full-day COMPLETED exists, a second call skips.
	ran2, err := s.RunForDate(context.Background(), day)
	if err != nil || ran2 || runs.Load() != 1 {
		t.Fatalf("expected skip after full-day COMPLETED: ran=%v runs=%d err=%v", ran2, runs.Load(), err)
	}
}
