package migrations

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

func isolatedDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	schema := "mig_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMigrationsFreshDBHasNoSeedDataAndIsIdempotent(t *testing.T) {
	db := isolatedDB(t)
	ctx := context.Background()
	if err := Run(ctx, db); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	for _, tbl := range []string{"bank_accounts", "reconciliation_jobs", "exceptions", "correction_proposals", "reversal_approvals"} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if n != 0 {
			t.Errorf("fresh migration must not insert demo data: %s has %d rows", tbl, n)
		}
	}
	var migCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&migCount); err != nil || migCount != 6 {
		t.Fatalf("schema_migrations count = %d err=%v, want 6", migCount, err)
	}
	// Re-running is a no-op.
	if err := Run(ctx, db); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	// Verify account_id is nullable and resolved duplicates allow reopening.
	ref := uuid.NewString()
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, status)
		VALUES ($1, NULL, $2, 'AMOUNT_MISMATCH', 100, 50, 50, 'RESOLVED')
	`, uuid.NewString(), ref); err != nil {
		t.Fatalf("insert RESOLVED with NULL account_id: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, status)
		VALUES ($1, NULL, $2, 'AMOUNT_MISMATCH', 100, 50, 50, 'OPEN')
	`, uuid.NewString(), ref); err != nil {
		t.Fatalf("must allow reopening same discrepancy after RESOLVED: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, status)
		VALUES ($1, NULL, $2, 'AMOUNT_MISMATCH', 100, 50, 50, 'OPEN')
	`, uuid.NewString(), ref); err == nil {
		t.Fatal("duplicate active OPEN exception must be rejected by partial unique index")
	}
}

func TestMigration002PreservesResolvedHistoryInArchive(t *testing.T) {
	db := isolatedDB(t)
	ctx := context.Background()
	// Simulate legacy DB before migration 002.
	if _, err := db.Exec(`
		CREATE TABLE reconciliation_jobs (id UUID PRIMARY KEY, business_date DATE NOT NULL DEFAULT CURRENT_DATE, status VARCHAR(20) NOT NULL DEFAULT 'COMPLETED', total_checked INT NOT NULL DEFAULT 0, matched_count INT NOT NULL DEFAULT 0, discrepancy_count INT NOT NULL DEFAULT 0, started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), completed_at TIMESTAMPTZ, error_message TEXT);
		CREATE TABLE exceptions (id UUID PRIMARY KEY, job_id UUID, account_id UUID NOT NULL, reference_id UUID NOT NULL, entry_id UUID, discrepancy_type VARCHAR(40) NOT NULL, expected_amount BIGINT NOT NULL, actual_amount BIGINT NOT NULL, difference_amount BIGINT NOT NULL, currency CHAR(3) NOT NULL DEFAULT 'IRR', status VARCHAR(20) NOT NULL DEFAULT 'OPEN', resolution_notes TEXT, created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(), updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW());
		CREATE TABLE schema_migrations (version INT PRIMARY KEY, name TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW());
		INSERT INTO schema_migrations (version, name) VALUES (1, '001_initial_schema.sql');
	`); err != nil {
		t.Fatal(err)
	}
	ref := uuid.NewString()
	openID, resID := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, status, resolution_notes)
		VALUES
		($1, $3, $4, 'AMOUNT_MISMATCH', 500, 400, 100, 'OPEN', NULL),
		($2, $3, $4, 'AMOUNT_MISMATCH', 500, 400, 100, 'RESOLVED', 'Resolved manually')
	`, openID, resID, uuid.NewString(), ref); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, db); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var keptID, keptStatus string
	if err := db.QueryRow(`SELECT id::text, status FROM exceptions WHERE reference_id = $1`, ref).Scan(&keptID, &keptStatus); err != nil {
		t.Fatal(err)
	}
	if keptID != resID || keptStatus != "RESOLVED" {
		t.Fatalf("expected RESOLVED row %s kept, got %s (%s)", resID, keptID, keptStatus)
	}
	var archived int
	if err := db.QueryRow(`SELECT COUNT(*) FROM exceptions_dedup_archive WHERE id = $1 AND kept_exception_id = $2`, openID, resID).Scan(&archived); err != nil || archived != 1 {
		t.Fatalf("expected open duplicate archived, count=%d err=%v", archived, err)
	}
}

func TestMigration006CleansLegacyDemoSeedData(t *testing.T) {
	db := isolatedDB(t)
	ctx := context.Background()
	if err := Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	realAcct := uuid.NewString()
	realExc := uuid.NewString()
	if _, err := db.Exec(`
		INSERT INTO bank_accounts (account_id, account_number, iban) VALUES
		('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'AC-DEMO-1', 'IR120120000000000000000001'),
		('b1ffcd00-0d1c-4fe9-cc7e-7cc0ce491b22', 'AC-DEMO-2', 'IR120120000000000000000002'),
		($1, 'AC-REAL-1', 'IR120120000000000000000099')
	`, realAcct); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO reconciliation_jobs (id, business_date, status, scope) VALUES
		('0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11', '2026-10-31', 'COMPLETED', 'ALL')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO exceptions (id, job_id, account_id, reference_id, discrepancy_type, expected_amount, actual_amount, difference_amount, status) VALUES
		('e1111111-1111-1111-1111-111111111111', '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'f1111111-1111-1111-1111-111111111111', 'AMOUNT_MISMATCH', 25000000, 24500000, 500000, 'OPEN'),
		('e2222222-2222-2222-2222-222222222222', '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', 'f2222222-2222-2222-2222-222222222222', 'MISSING_IN_SETTLEMENT', 10000000, 0, 10000000, 'UNDER_REVIEW'),
		($1, NULL, $2, $3, 'AMOUNT_MISMATCH', 1000, 900, 100, 'OPEN')
	`, realExc, realAcct, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 6`); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"bank_accounts", "exceptions"} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s count after migration 006 = %d err=%v, want 1 (only real row)", tbl, n, err)
		}
	}
	var jobs int
	if err := db.QueryRow("SELECT COUNT(*) FROM reconciliation_jobs").Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("reconciliation_jobs count after migration 006 = %d err=%v, want 0", jobs, err)
	}
}
