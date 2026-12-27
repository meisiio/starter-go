import type { FormEvent } from 'react';
import { ProblemAlert, type Problem } from '../ProblemAlert';
import type { ReconciliationRunData, ReconciliationScope, UncertainOutcome } from '../types';

interface Props {
  fromTime: string;
  toTime: string;
  scope: ReconciliationScope;
  idempotencyKey: string;
  reconciling: boolean;
  checkingStatus: boolean;
  runUncertain: UncertainOutcome | null;
  runProblem: Problem | null;
  lastRun: ReconciliationRunData | null;
  recentRuns: ReconciliationRunData[];
  onFromTimeChange: (v: string) => void;
  onToTimeChange: (v: string) => void;
  onScopeChange: (v: ReconciliationScope) => void;
  onSubmit: (e?: FormEvent) => void;
  onCheckStatus: () => void;
}

function statusBadgeClass(status: ReconciliationRunData['status']) {
  switch (status) {
    case 'COMPLETED':
      return 'badge badge-success';
    case 'PARTIAL':
      return 'badge badge-warning';
    case 'PENDING':
    case 'RUNNING':
      return 'badge badge-info';
    default:
      return 'badge badge-error';
  }
}

export function ReconciliationPanel({
  fromTime,
  toTime,
  scope,
  idempotencyKey,
  reconciling,
  checkingStatus,
  runUncertain,
  runProblem,
  lastRun,
  recentRuns,
  onFromTimeChange,
  onToTimeChange,
  onScopeChange,
  onSubmit,
  onCheckStatus,
}: Props) {
  return (
    <>
      <form className="reconciliation-form" id="reconciliation-form" onSubmit={onSubmit}>
        <div className="form-grid">
          <label className="form-field">
            <span>From (UTC ISO-8601)</span>
            <input type="text" value={fromTime} onChange={(e) => onFromTimeChange(e.target.value)} disabled={reconciling} />
          </label>
          <label className="form-field">
            <span>To (UTC ISO-8601)</span>
            <input type="text" value={toTime} onChange={(e) => onToTimeChange(e.target.value)} disabled={reconciling} />
          </label>
          <label className="form-field">
            <span>Scope</span>
            <select value={scope} onChange={(e) => onScopeChange(e.target.value as ReconciliationScope)} disabled={reconciling}>
              <option value="ALL">ALL</option>
              <option value="SATNA">SATNA</option>
              <option value="PAYA">PAYA</option>
              <option value="INTERNAL">INTERNAL</option>
            </select>
          </label>
        </div>

        <div className="form-footer">
          <div className="idempotency-hint">
            <span>Idempotency-Key:</span> <code data-testid="form-idempotency-key">{idempotencyKey}</code>
          </div>
          <div className="form-actions">
            <button type="button" id="btn-check-run-status" className="btn-secondary" onClick={onCheckStatus} disabled={checkingStatus}>
              {checkingStatus ? 'Checking...' : '🔎 Check Status'}
            </button>
            <button type="submit" id="btn-run-reconciliation" className="btn-primary" disabled={reconciling}>
              {reconciling ? <div className="spinner"></div> : '⚡ Run Reconciliation'}
            </button>
          </div>
        </div>
      </form>

      {runUncertain && (
        <div className="status-banner status-banner-uncertain" data-testid="run-uncertain-notice" role="status">
          <div>
            <strong>Result is not yet known{runUncertain.status ? ` (HTTP ${runUncertain.status})` : ''}</strong>
            <p>{runUncertain.message}</p>
            {(runUncertain.code || runUncertain.correlationId) && (
              <small>
                {runUncertain.code && <span>Code: {runUncertain.code}</span>}
                {runUncertain.correlationId && <span> · Correlation ID: {runUncertain.correlationId}</span>}
              </small>
            )}
          </div>
          <button type="button" className="btn-secondary" onClick={onCheckStatus} disabled={checkingStatus}>
            {checkingStatus ? 'Checking...' : 'Check Status Again'}
          </button>
        </div>
      )}

      <ProblemAlert problem={runProblem} />

      {lastRun && (
        <div className="status-banner status-banner-info" data-testid="run-status-card" role="status">
          <div>
            <div className="status-banner-title">
              <strong>Latest Reconciliation Run</strong>
              <span className={statusBadgeClass(lastRun.status)} data-testid="run-status-badge">
                {lastRun.status}
              </span>
              {lastRun.scope && <span className="badge badge-info">{lastRun.scope}</span>}
            </div>
            <p>
              Run <code className="text-mono">{lastRun.id}</code> — Matched: {lastRun.matched_count}, Discrepancies: {lastRun.discrepancy_count}
            </p>
            {lastRun.status === 'PARTIAL' && (
              <p className="status-subtext">
                Partial reconciliation completed while one or more upstream sources were unavailable (RCN-NFR-03).
                {lastRun.error_message ? ` (${lastRun.error_message})` : ''}
              </p>
            )}
          </div>
        </div>
      )}

      {recentRuns.length > 1 && (
        <div className="recent-runs-note">Loaded {recentRuns.length} recent reconciliation runs from server.</div>
      )}
    </>
  );
}
