package scheduler

import (
	"context"
	"database/sql"
	"time"

	"example.com/softwarelab/starter/internal/logging"
	"github.com/google/uuid"
)

// NightlyLockID prevents duplicate nightly runs when multiple replicas share a database.
const NightlyLockID int64 = 60122026

// RunFunc executes one reconciliation run for the given UTC window and scope.
type RunFunc func(ctx context.Context, cid string, fromTime, toTime time.Time, scope string) error

// Scheduler triggers an end-of-day reconciliation run for the previous Asia/Tehran calendar day.
type Scheduler struct {
	db          *sql.DB
	serviceName string
	hour        int
	minute      int
	runFn       RunFunc
	loc         *time.Location
}

// New creates a Scheduler targeting hour:minute in Asia/Tehran.
func New(db *sql.DB, serviceName string, hour, minute int, runFn RunFunc) *Scheduler {
	loc, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		loc = time.FixedZone("Asia/Tehran", 3*3600+1800)
	}
	return &Scheduler{
		db:          db,
		serviceName: serviceName,
		hour:        hour,
		minute:      minute,
		runFn:       runFn,
		loc:         loc,
	}
}

// Start polls once per minute and executes yesterday's Tehran reconciliation when due.
func (s *Scheduler) Start(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			local := now.In(s.loc)
			if local.Hour() < s.hour || (local.Hour() == s.hour && local.Minute() < s.minute) {
				continue
			}
			yesterday := local.AddDate(0, 0, -1)
			date := time.Date(yesterday.Year(), yesterday.Month(), yesterday.Day(), 0, 0, 0, 0, s.loc)
			if _, err := s.RunForDate(ctx, date); err != nil {
				logging.LogJSON("WARN", s.serviceName, "", "nightly reconciliation failed", map[string]any{
					"business_date": date.Format("2006-01-02"),
					"error":         err.Error(),
				})
			}
		}
	}
}

// RunForDate executes reconciliation for one Asia/Tehran business date if not already completed.
// Returns true if a run was executed, false if skipped because another replica locked it or it already ran.
func (s *Scheduler) RunForDate(ctx context.Context, businessDate time.Time) (bool, error) {
	if s.db == nil || s.runFn == nil {
		return false, nil
	}
	local := businessDate.In(s.loc)
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.loc)
	dayEnd := dayStart.AddDate(0, 0, 1)
	dateStr := dayStart.Format("2006-01-02")

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, NightlyLockID).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, nil
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, NightlyLockID) }()

	var exists bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM reconciliation_jobs
			WHERE business_date = $1::date AND scope = 'ALL' AND status IN ('COMPLETED', 'PARTIAL')
		)
	`, dateStr).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}

	cid := "nightly-" + dateStr + "-" + uuid.NewString()[:8]
	ctx = logging.WithCorrelationID(ctx, cid)
	logging.LogJSON("INFO", s.serviceName, cid, "starting nightly reconciliation", map[string]any{
		"business_date": dateStr,
		"from_time":     dayStart.UTC().Format(time.RFC3339),
		"to_time":       dayEnd.UTC().Format(time.RFC3339),
	})
	if err := s.runFn(ctx, cid, dayStart.UTC(), dayEnd.UTC(), "ALL"); err != nil {
		return true, err
	}
	return true, nil
}
