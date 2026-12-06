import { useState, useEffect, type FormEvent } from 'react';
import './App.css';
import { api } from './api/client';
import { ProblemAlert } from './ProblemAlert';
import type { Problem } from './ProblemAlert';

interface HealthData {
  status: string;
  service: string;
  version: string;
  timestamp: string;
}

interface ReadyData {
  status: string;
  service: string;
  database: string;
  timestamp: string;
}

interface Money {
  amount: number;
  currency: string;
}

interface ExceptionItem {
  id: string;
  job_id: string;
  transaction_reference: string;
  type: string;
  status: string;
  ledger_amount: Money;
  gateway_amount: Money;
  difference_amount: Money;
  description: string;
  created_at: string;
}

interface ReconciliationRunData {
  id: string;
  status: 'PENDING' | 'RUNNING' | 'COMPLETED' | 'PARTIAL' | 'FAILED';
  from_time: string;
  to_time: string;
  matched_count: number;
  discrepancy_count: number;
  total_amount_reconciled: Money;
  created_at: string;
  completed_at?: string | null;
  error_message?: string | null;
}

interface UncertainOutcome {
  status?: number;
  code?: string;
  correlationId?: string;
  message: string;
}

type ReconciliationScope = 'ALL' | 'SATNA' | 'PAYA' | 'INTERNAL';

function createInitialWindow() {
  const now = new Date();
  const yesterday = new Date(now.getTime() - 24 * 60 * 60 * 1000);
  return {
    from: yesterday.toISOString(),
    to: now.toISOString(),
  };
}

export default function App() {
  const [health, setHealth] = useState<HealthData | null>(null);
  const [healthLoading, setHealthLoading] = useState<boolean>(false);
  const [healthLatency, setHealthLatency] = useState<number | null>(null);
  const [healthError, setHealthError] = useState<string | null>(null);

  const [ready, setReady] = useState<ReadyData | null>(null);
  const [readyLoading, setReadyLoading] = useState<boolean>(false);
  const [readyError, setReadyError] = useState<string | null>(null);

  const [exceptions, setExceptions] = useState<ExceptionItem[]>([]);
  const [loadingExceptions, setLoadingExceptions] = useState<boolean>(false);
  const [listProblem, setListProblem] = useState<Problem | null>(null);

  // Session 9 (Section 6): Reconciliation form state with stable Idempotency-Key per form instance.
  const [initialWindow] = useState(() => createInitialWindow());
  const [fromTime, setFromTime] = useState<string>(initialWindow.from);
  const [toTime, setToTime] = useState<string>(initialWindow.to);
  const [scope, setScope] = useState<ReconciliationScope>('ALL');
  const [idempotencyKey, setIdempotencyKey] = useState<string>(() => crypto.randomUUID());

  const [reconciling, setReconciling] = useState<boolean>(false);
  const [lastRun, setLastRun] = useState<ReconciliationRunData | null>(null);
  const [recentRuns, setRecentRuns] = useState<ReconciliationRunData[]>([]);
  const [checkingStatus, setCheckingStatus] = useState<boolean>(false);
  const [runUncertain, setRunUncertain] = useState<UncertainOutcome | null>(null);
  const [runProblem, setRunProblem] = useState<Problem | null>(null);

  // Fetch /health (GEN-10)
  const fetchHealth = async () => {
    setHealthLoading(true);
    setHealthError(null);
    const start = performance.now();
    try {
      const { data, response } = await api.GET('/health');
      const latency = Math.round(performance.now() - start);
      setHealthLatency(latency);
      if (!response.ok || !data) {
        throw new Error(`HTTP ${response.status}: ${response.statusText}`);
      }
      setHealth(data as HealthData);
    } catch (err: unknown) {
      setHealthError(err instanceof Error ? err.message : 'Failed to fetch /health');
    } finally {
      setHealthLoading(false);
    }
  };

  // Fetch /ready (GEN-10)
  const fetchReady = async () => {
    setReadyLoading(true);
    setReadyError(null);
    try {
      const { data, response } = await api.GET('/ready');
      if (!response.ok || !data) {
        throw new Error(`HTTP ${response.status}: ${response.statusText}`);
      }
      setReady(data as ReadyData);
    } catch (err: unknown) {
      setReadyError(err instanceof Error ? err.message : 'Failed to fetch /ready');
    } finally {
      setReadyLoading(false);
    }
  };

  // Fetch exceptions
  const fetchExceptions = async () => {
    setLoadingExceptions(true);
    try {
      const { data, error } = await api.GET('/api/v1/exceptions', { params: { query: { limit: 50 } } });
      if (error) {
        setListProblem(error as Problem);
        setExceptions([]);
        return;
      }
      setListProblem(null);
      setExceptions((data?.items ?? []) as ExceptionItem[]);
    } catch (err) {
      console.error('Failed to load exceptions', err);
    } finally {
      setLoadingExceptions(false);
    }
  };

  // Re-check persisted reconciliation runs (used after 503/504 uncertain response)
  const handleCheckRunStatus = async () => {
    setCheckingStatus(true);
    try {
      const { data, response } = await api.GET('/api/v1/reconciliation-runs');
      if (response.ok && data?.items) {
        const items = data.items as ReconciliationRunData[];
        setRecentRuns(items);
        if (items.length > 0) {
          setLastRun(items[0]);
          setRunUncertain(null);
        }
      }
      await fetchExceptions();
    } catch (err) {
      console.error('Unable to refresh reconciliation run status', err);
    } finally {
      setCheckingStatus(false);
    }
  };

  // Reset form for a brand-new reconciliation run -> generates a fresh Idempotency-Key.
  const handleNewForm = () => {
    const win = createInitialWindow();
    setFromTime(win.from);
    setToTime(win.to);
    setScope('ALL');
    setIdempotencyKey(crypto.randomUUID());
    setLastRun(null);
    setRunUncertain(null);
    setRunProblem(null);
  };

  // Submit reconciliation run with the form's stable Idempotency-Key.
  const handleRunReconciliation = async (e?: FormEvent) => {
    if (e) e.preventDefault();
    if (reconciling) return;

    setReconciling(true);
    setRunProblem(null);
    setRunUncertain(null);

    try {
      const { data, error, response } = await api.POST('/api/v1/reconciliation-runs', {
        params: { header: { 'Idempotency-Key': idempotencyKey } },
        body: {
          from_time: fromTime,
          to_time: toTime,
          scope,
        },
      });

      // Session 9 (Section 6): 503 and 504 mean "outcome not yet known", never "Failed".
      if (response.status === 503 || response.status === 504) {
        const prob = error as Problem | undefined;
        setRunUncertain({
          status: response.status,
          code: prob?.code,
          correlationId: prob?.correlation_id,
          message:
            'The outcome is not yet known because an upstream service timed out or was temporarily unavailable. Check the run status before assuming anything went wrong, or safely retry this same form.',
        });
        return;
      }

      if (!response.ok || error) {
        setRunProblem(
          (error as Problem) ?? {
            title: `Request error (${response.status})`,
            status: response.status,
            detail: response.statusText,
          },
        );
        return;
      }

      if (data) {
        setLastRun(data as ReconciliationRunData);
      }
      await fetchExceptions();
    } catch {
      // Network interruption / timeout -> outcome is uncertain, never show as "Failed".
      setRunUncertain({
        message:
          'The connection dropped before a response arrived, so the outcome is not yet known. Check status to see whether the reconciliation run completed, or retry safely using this same form.',
      });
    } finally {
      setReconciling(false);
    }
  };

  useEffect(() => {
    fetchHealth();
    fetchReady();
    fetchExceptions();
  }, []);

  const formatRials = (num: number) => {
    return new Intl.NumberFormat('fa-IR').format(num) + ' ریال';
  };

  const statusBadgeClass = (status: ReconciliationRunData['status']) => {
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
  };

  return (
    <div className="dashboard-container" id="app-root">
      {/* Header */}
      <header className="dashboard-header" id="dashboard-header">
        <div className="brand-section">
          <div className="logo-badge" id="service-badge">RCN</div>
          <div>
            <h1 className="brand-title" id="page-title">LabBank Core Banking</h1>
            <div className="brand-subtitle" id="service-subtitle">
              S6-RCN • Reconciliation & Exceptions Service
            </div>
          </div>
        </div>

        <div className="header-actions">
          {health?.status === 'ok' ? (
            <span className="badge badge-success pulse" id="system-status-badge">
              <span className="badge-dot"></span>
              Backend Online (Port 8086)
            </span>
          ) : (
            <span className="badge badge-error" id="system-status-badge">
              <span className="badge-dot"></span>
              Backend Offline
            </span>
          )}

          <a
            href="http://localhost:8086/swagger/"
            target="_blank"
            rel="noopener noreferrer"
            className="btn-secondary"
            id="link-swagger-ui"
          >
            <span>📜</span> Swagger UI
          </a>
        </div>
      </header>

      {/* Stats Summary */}
      <section className="stats-grid" id="stats-section">
        <div className="stat-card">
          <div className="stat-label">Service Code</div>
          <div className="stat-value" style={{ color: 'var(--accent-cyan)' }}>S6-RCN</div>
          <div className="stat-sub">Reconciliation & Exceptions</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">PostgreSQL Database</div>
          <div className="stat-value" style={{ color: ready?.database === 'connected' ? 'var(--accent-emerald)' : 'var(--accent-amber)' }}>
            {ready?.database === 'connected' ? 'Connected' : 'Connecting...'}
          </div>
          <div className="stat-sub">Container: labbank-postgres:5432</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Open Exceptions</div>
          <div className="stat-value" style={{ color: 'var(--accent-rose)' }}>
            {exceptions.length}
          </div>
          <div className="stat-sub">Active discrepancies</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Response Latency</div>
          <div className="stat-value" style={{ color: 'var(--accent-indigo)' }}>
            {healthLatency !== null ? `${healthLatency} ms` : '--'}
          </div>
          <div className="stat-sub">Local HTTP roundtrip</div>
        </div>
      </section>

      {/* Main Grid: Health Check & Database Readiness */}
      <section className="dashboard-grid">
        {/* GET /health Card */}
        <div className="card glass-panel" id="health-card">
          <div className="card-header">
            <h2 className="card-title">
              <span className="card-icon">🩺</span>
              Process Health Check
            </h2>
            <button
              id="btn-check-health"
              className="btn-primary"
              onClick={fetchHealth}
              disabled={healthLoading}
            >
              {healthLoading ? <div className="spinner"></div> : '🔄 Test GET /health'}
            </button>
          </div>

          <div className="kv-list">
            <div className="kv-item">
              <span className="kv-key">Endpoint</span>
              <span className="kv-value">GET /health</span>
            </div>
            <div className="kv-item">
              <span className="kv-key">Status</span>
              <span className="kv-value">
                {health?.status === 'ok' ? (
                  <span style={{ color: 'var(--accent-emerald)' }}>● 200 OK (Healthy)</span>
                ) : (
                  <span style={{ color: 'var(--accent-rose)' }}>● Error / Down</span>
                )}
              </span>
            </div>
            <div className="kv-item">
              <span className="kv-key">Service Identifier</span>
              <span className="kv-value">{health?.service || 'N/A'}</span>
            </div>
            <div className="kv-item">
              <span className="kv-key">Timestamp (UTC)</span>
              <span className="kv-value">{health?.timestamp || 'N/A'}</span>
            </div>
          </div>

          <div style={{ marginTop: 'auto' }}>
            <div style={{ fontSize: '0.75rem', color: 'var(--text-secondary)', marginBottom: '0.5rem' }}>
              Raw Response Payload:
            </div>
            <pre className="code-container" id="health-json-response">
              {healthLoading
                ? 'Requesting GET /health...'
                : healthError
                ? `Error: ${healthError}`
                : JSON.stringify(health, null, 2)}
            </pre>
          </div>
        </div>

        {/* GET /ready Card */}
        <div className="card glass-panel" id="readiness-card">
          <div className="card-header">
            <h2 className="card-title">
              <span className="card-icon">🗄️</span>
              PostgreSQL Readiness
            </h2>
            <button
              id="btn-check-ready"
              className="btn-secondary"
              onClick={fetchReady}
              disabled={readyLoading}
            >
              {readyLoading ? <div className="spinner"></div> : '🔄 Test GET /ready'}
            </button>
          </div>

          <div className="kv-list">
            <div className="kv-item">
              <span className="kv-key">Endpoint</span>
              <span className="kv-value">GET /ready</span>
            </div>
            <div className="kv-item">
              <span className="kv-key">Database State</span>
              <span className="kv-value">
                {ready?.database === 'connected' ? (
                  <span style={{ color: 'var(--accent-emerald)' }}>● Connected (Active)</span>
                ) : (
                  <span style={{ color: 'var(--accent-amber)' }}>● Offline</span>
                )}
              </span>
            </div>
            <div className="kv-item">
              <span className="kv-key">Data Volume</span>
              <span className="kv-value">labbank_pgdata (Persistent)</span>
            </div>
            <div className="kv-item">
              <span className="kv-key">Standard</span>
              <span className="kv-value">GEN-10 Health & Readiness</span>
            </div>
          </div>

          <div style={{ marginTop: 'auto' }}>
            <div style={{ fontSize: '0.75rem', color: 'var(--text-secondary)', marginBottom: '0.5rem' }}>
              Readiness Response:
            </div>
            <pre className="code-container" id="ready-json-response">
              {readyLoading
                ? 'Requesting GET /ready...'
                : readyError
                ? `Error: ${readyError}`
                : JSON.stringify(ready, null, 2)}
            </pre>
          </div>
        </div>
      </section>

      {/* Reconciliation Run Form & Exceptions Management */}
      <section className="card glass-panel" id="exceptions-section">
        <div className="card-header">
          <div>
            <h2 className="card-title">
              <span className="card-icon">⚖️</span>
              Financial Discrepancy & Exceptions Management
            </h2>
            <p style={{ fontSize: '0.8125rem', color: 'var(--text-secondary)', marginTop: '0.25rem' }}>
              Automated reconciliation matches records across Ledger (S2), Payment (S3), and Settlement Gateway (S5).
            </p>
          </div>

          <button
            type="button"
            id="btn-new-reconciliation-form"
            className="btn-secondary"
            onClick={handleNewForm}
            disabled={reconciling}
          >
            🆕 New Form
          </button>
        </div>

        {/* Idempotent Reconciliation Form (Session 9 Section 6) */}
        <form className="reconciliation-form" id="reconciliation-form" onSubmit={handleRunReconciliation}>
          <div className="form-grid">
            <label className="form-field">
              <span>From (UTC ISO-8601)</span>
              <input
                type="text"
                value={fromTime}
                onChange={(e) => setFromTime(e.target.value)}
                disabled={reconciling}
              />
            </label>
            <label className="form-field">
              <span>To (UTC ISO-8601)</span>
              <input
                type="text"
                value={toTime}
                onChange={(e) => setToTime(e.target.value)}
                disabled={reconciling}
              />
            </label>
            <label className="form-field">
              <span>Scope</span>
              <select
                value={scope}
                onChange={(e) => setScope(e.target.value as ReconciliationScope)}
                disabled={reconciling}
              >
                <option value="ALL">ALL</option>
                <option value="SATNA">SATNA</option>
                <option value="PAYA">PAYA</option>
                <option value="INTERNAL">INTERNAL</option>
              </select>
            </label>
          </div>

          <div className="form-footer">
            <div className="idempotency-hint">
              <span>Idempotency-Key:</span>{' '}
              <code data-testid="form-idempotency-key">{idempotencyKey}</code>
            </div>

            <div className="form-actions">
              <button
                type="button"
                id="btn-check-run-status"
                className="btn-secondary"
                onClick={handleCheckRunStatus}
                disabled={checkingStatus}
              >
                {checkingStatus ? 'Checking...' : '🔎 Check Status'}
              </button>
              <button
                type="submit"
                id="btn-run-reconciliation"
                className="btn-primary"
                disabled={reconciling}
              >
                {reconciling ? <div className="spinner"></div> : '⚡ Run Reconciliation'}
              </button>
            </div>
          </div>
        </form>

        {/* Uncertain outcome panel for 503/504 (never says "Failed") */}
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
            <button
              type="button"
              className="btn-secondary"
              onClick={handleCheckRunStatus}
              disabled={checkingStatus}
            >
              {checkingStatus ? 'Checking...' : 'Check Status Again'}
            </button>
          </div>
        )}

        {/* Explicit 4xx / conflict problem alert (e.g. 409 IDEMPOTENCY_KEY_REUSED) */}
        <ProblemAlert problem={runProblem} />

        {/* Run status card: PARTIAL and intermediate states are displayed as statuses, not errors */}
        {lastRun && (
          <div className="status-banner status-banner-info" data-testid="run-status-card" role="status">
            <div>
              <div className="status-banner-title">
                <strong>Latest Reconciliation Run</strong>
                <span className={statusBadgeClass(lastRun.status)} data-testid="run-status-badge">
                  {lastRun.status}
                </span>
              </div>
              <p>
                Run <code className="text-mono">{lastRun.id}</code> — Matched: {lastRun.matched_count}, Discrepancies:{' '}
                {lastRun.discrepancy_count}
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
          <div className="recent-runs-note">
            Loaded {recentRuns.length} recent reconciliation runs from server.
          </div>
        )}

        <div className="table-responsive">
          <ProblemAlert problem={listProblem} />
          <table className="custom-table" id="exceptions-table">
            <thead>
              <tr>
                <th>Tx Reference</th>
                <th>Discrepancy Type</th>
                <th>Status</th>
                <th>Ledger (S2)</th>
                <th>Gateway (S5)</th>
                <th>Difference</th>
                <th>Description</th>
              </tr>
            </thead>
            <tbody>
              {loadingExceptions ? (
                <tr>
                  <td colSpan={7} style={{ textAlign: 'center', padding: '2rem' }}>
                    Loading exceptions...
                  </td>
                </tr>
              ) : exceptions.length === 0 ? (
                <tr>
                  <td colSpan={7} style={{ textAlign: 'center', padding: '2rem', color: 'var(--text-muted)' }}>
                    No open discrepancies. All accounts in balance!
                  </td>
                </tr>
              ) : (
                exceptions.map((item) => (
                  <tr key={item.id} id={`exception-row-${item.transaction_reference}`}>
                    <td className="text-mono" style={{ fontWeight: 600 }}>{item.transaction_reference}</td>
                    <td>
                      <span className="badge badge-warning">{item.type}</span>
                    </td>
                    <td>
                      <span className="badge badge-error">{item.status}</span>
                    </td>
                    <td className="text-mono">{formatRials(item.ledger_amount.amount)}</td>
                    <td className="text-mono">{formatRials(item.gateway_amount.amount)}</td>
                    <td className="text-mono text-danger">{formatRials(item.difference_amount.amount)}</td>
                    <td style={{ maxWidth: '320px', color: 'var(--text-secondary)' }}>{item.description}</td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  );
}
