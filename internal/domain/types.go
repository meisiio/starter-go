package domain

import "time"

// Discrepancy types (canonical DB values).
const (
	DiscAmountMismatch      = "AMOUNT_MISMATCH"
	DiscMissingInLedger     = "MISSING_IN_LEDGER"
	DiscMissingInSettlement = "MISSING_IN_SETTLEMENT"
	DiscMissingInPayment    = "MISSING_IN_PAYMENT"
	DiscStatusConflict      = "STATUS_CONFLICT"
	DiscDuplicateEntry      = "DUPLICATE_ENTRY"
	DiscStaleTransfer       = "STALE_TRANSFER"
)

// Supported reconciliation scopes.
const (
	ScopeAll      = "ALL"
	ScopeInternal = "INTERNAL"
	ScopeSatna    = "SATNA"
	ScopePaya     = "PAYA"
)

// MaxReconciliationDays caps how many daily S5 reports a single run may request.
const MaxReconciliationDays = 31

// ReconcileOptions controls scope filtering, boundary grace, and stale transfer detection.
type ReconcileOptions struct {
	Scope          string
	FromTime       time.Time
	ToTime         time.Time
	Now            time.Time
	GracePeriod    time.Duration
	StaleThreshold time.Duration
}

// DetectedDiscrepancy holds a mismatch found during a reconciliation run.
// AccountID is nullable: when no account is known, it is nil (never a placeholder UUID).
type DetectedDiscrepancy struct {
	AccountID        *string
	ReferenceID      string
	EntryID          *string
	DiscrepancyType  string
	ExpectedAmount   int64
	ActualAmount     int64
	DifferenceAmount int64
	Currency         string
	Description      string
}

// ReconciliationOutcome summarizes the comparison between S2, S3, and S5.
type ReconciliationOutcome struct {
	Status                string
	Scope                 string
	TotalChecked          int
	MatchedCount          int
	DiscrepancyCount      int
	DeferredCount         int
	TotalAmountReconciled int64
	Discrepancies         []DetectedDiscrepancy
	MatchedReferences     []string
	MissingSources        []string
	ErrorMessage          string
}
