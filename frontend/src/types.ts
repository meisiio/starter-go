export interface HealthData {
  status: string;
  service: string;
  version: string;
  timestamp: string;
}

export interface ReadyData {
  status: string;
  service: string;
  database: string;
  timestamp: string;
}

export interface Money {
  amount: number;
  currency: string;
}

export interface ExceptionItem {
  id: string;
  job_id?: string | null;
  account_id?: string | null;
  entry_id?: string | null;
  transaction_reference?: string;
  type: string;
  status: string;
  ledger_amount: Money;
  gateway_amount: Money;
  difference_amount: Money;
  description: string;
  resolution_notes?: string | null;
  resolved_by?: string | null;
  version?: number;
  created_at: string;
}

export type CorrectionActionType = 'LEDGER_ADJUSTMENT' | 'LEDGER_REVERSAL' | 'SETTLEMENT_FOLLOW_UP';

export interface CorrectionProposal {
  id: string;
  exception_id: string;
  action_type: CorrectionActionType;
  amount: Money;
  reason: string;
  status: 'PENDING' | 'APPROVED' | 'REJECTED';
  proposed_by: string;
  decided_by?: string | null;
  decision_notes?: string | null;
  created_at: string;
  decided_at?: string | null;
  entry_id?: string | null;
  approval_id?: string | null;
}

export interface ReconciliationRunData {
  id: string;
  status: 'PENDING' | 'RUNNING' | 'COMPLETED' | 'PARTIAL' | 'FAILED';
  scope?: ReconciliationScope;
  from_time: string;
  to_time: string;
  matched_count: number;
  discrepancy_count: number;
  total_amount_reconciled: Money;
  created_at: string;
  completed_at?: string | null;
  error_message?: string | null;
}

export interface UncertainOutcome {
  status?: number;
  code?: string;
  correlationId?: string;
  message: string;
}

export type ReconciliationScope = 'ALL' | 'SATNA' | 'PAYA' | 'INTERNAL';
export type ExceptionStatusFilter = 'ALL' | 'OPEN' | 'UNDER_REVIEW' | 'RESOLVED' | 'DISMISSED';

export function formatRials(num: number): string {
  return new Intl.NumberFormat('fa-IR').format(num) + ' ریال';
}

export function createInitialWindow() {
  const now = new Date();
  const yesterday = new Date(now.getTime() - 24 * 60 * 60 * 1000);
  return {
    from: yesterday.toISOString(),
    to: now.toISOString(),
  };
}
