import { useState, useEffect, useRef, type FormEvent } from 'react';
import './App.css';
import { api } from './api/client';
import { ProblemAlert, type Problem } from './ProblemAlert';
import { ReconciliationPanel } from './components/ReconciliationPanel';
import { CaseWorkflowPanel } from './components/CaseWorkflowPanel';
import { ExceptionsTable } from './components/ExceptionsTable';
import {
  createInitialWindow,
  type ExceptionItem,
  type ExceptionStatusFilter,
  type HealthData,
  type ReadyData,
  type ReconciliationRunData,
  type ReconciliationScope,
  type UncertainOutcome,
} from './types';

export default function App() {
  // Operator token lives only in React state (never web storage or URL).
  const [token, setToken] = useState('');
  const [tokenInput, setTokenInput] = useState('');
  const authHeaders = () => ({ Authorization: `Bearer ${token}` });

  const [health, setHealth] = useState<HealthData | null>(null);
  const [healthLoading, setHealthLoading] = useState(false);
  const [healthLatency, setHealthLatency] = useState<number | null>(null);
  const [healthError, setHealthError] = useState<string | null>(null);

  const [ready, setReady] = useState<ReadyData | null>(null);
  const [readyLoading, setReadyLoading] = useState(false);
  const [readyError, setReadyError] = useState<string | null>(null);

  const [exceptions, setExceptions] = useState<ExceptionItem[]>([]);
  const [openCount, setOpenCount] = useState<number>(0);
  const [statusFilter, setStatusFilter] = useState<ExceptionStatusFilter>('ALL');
  const [loadingExceptions, setLoadingExceptions] = useState(false);
  const [listProblem, setListProblem] = useState<Problem | null>(null);
  const [nextCursor, setNextCursor] = useState<string | null>(null);
  const [loadingMore, setLoadingMore] = useState(false);
  const listVersion = useRef(0);

  const [initialWindow] = useState(() => createInitialWindow());
  const [fromTime, setFromTime] = useState(initialWindow.from);
  const [toTime, setToTime] = useState(initialWindow.to);
  const [scope, setScope] = useState<ReconciliationScope>('ALL');
  const [idempotencyKey, setIdempotencyKey] = useState(() => crypto.randomUUID());

  const [reconciling, setReconciling] = useState(false);
  const [lastRun, setLastRun] = useState<ReconciliationRunData | null>(null);
  const [recentRuns, setRecentRuns] = useState<ReconciliationRunData[]>([]);
  const [checkingStatus, setCheckingStatus] = useState(false);
  const [runUncertain, setRunUncertain] = useState<UncertainOutcome | null>(null);
  const [runProblem, setRunProblem] = useState<Problem | null>(null);

  const [selectedException, setSelectedException] = useState<ExceptionItem | null>(null);
  const [workflowException, setWorkflowException] = useState<ExceptionItem | null>(null);
  const [resolveAction, setResolveAction] = useState<'RESOLVED' | 'DISMISSED'>('RESOLVED');
  const [resolveNotes, setResolveNotes] = useState('');
  const [resolvePostingRef, setResolvePostingRef] = useState('');
  const [resolving, setResolving] = useState(false);
  const [resolveProblem, setResolveProblem] = useState<Problem | null>(null);
  const [resolveSuccess, setResolveSuccess] = useState<string | null>(null);

  const fetchHealth = async () => {
    setHealthLoading(true);
    setHealthError(null);
    const start = performance.now();
    try {
      const { data, response } = await api.GET('/health');
      setHealthLatency(Math.round(performance.now() - start));
      if (!response.ok || !data) throw new Error(`HTTP ${response.status}: ${response.statusText}`);
      setHealth(data as HealthData);
    } catch (err: unknown) {
      setHealthError(err instanceof Error ? err.message : 'Failed to fetch /health');
    } finally {
      setHealthLoading(false);
    }
  };

  const fetchReady = async () => {
    setReadyLoading(true);
    setReadyError(null);
    try {
      const { data, response } = await api.GET('/ready');
      if (!response.ok || !data) throw new Error(`HTTP ${response.status}: ${response.statusText}`);
      setReady(data as ReadyData);
    } catch (err: unknown) {
      setReadyError(err instanceof Error ? err.message : 'Failed to fetch /ready');
    } finally {
      setReadyLoading(false);
    }
  };

  const computeOpenCount = (items: ExceptionItem[], serverOpenCount?: number) => {
    if (typeof serverOpenCount === 'number') return serverOpenCount;
    return items.filter((e) => e.status === 'OPEN' || e.status === 'UNDER_REVIEW').length;
  };

  const fetchExceptions = async (filter: ExceptionStatusFilter = statusFilter) => {
    listVersion.current += 1;
    setLoadingExceptions(true);
    try {
      const query: { limit: number; status?: 'OPEN' | 'UNDER_REVIEW' | 'RESOLVED' | 'DISMISSED' } = { limit: 50 };
      if (filter !== 'ALL') query.status = filter;
      const { data, error, response } = await api.GET('/api/v1/exceptions', {
        headers: authHeaders(),
        params: { query },
      });
      if (error) {
        if (response?.status === 401) setToken('');
        setListProblem(error as Problem);
        setExceptions([]);
        setOpenCount(0);
        setNextCursor(null);
        return;
      }
      const items = (data?.items ?? []) as ExceptionItem[];
      setListProblem(null);
      setExceptions(items);
      setOpenCount(computeOpenCount(items, (data as { open_count?: number } | undefined)?.open_count));
      setNextCursor(data?.next_cursor ?? null);
    } catch (err) {
      console.error('Failed to load exceptions', err);
    } finally {
      setLoadingExceptions(false);
    }
  };

  const loadMoreExceptions = async () => {
    if (!nextCursor || loadingMore) return;
    const version = listVersion.current;
    setLoadingMore(true);
    try {
      const query: { limit: number; cursor: string; status?: 'OPEN' | 'UNDER_REVIEW' | 'RESOLVED' | 'DISMISSED' } = {
        limit: 50,
        cursor: nextCursor,
      };
      if (statusFilter !== 'ALL') query.status = statusFilter;
      const { data, error } = await api.GET('/api/v1/exceptions', {
        headers: authHeaders(),
        params: { query },
      });
      if (version !== listVersion.current) return;
      if (error) {
        setListProblem(error as Problem);
        return;
      }
      setListProblem(null);
      const nextItems = (data?.items ?? []) as ExceptionItem[];
      setExceptions((prev) => {
        const merged = [...prev, ...nextItems];
        setOpenCount(computeOpenCount(merged, (data as { open_count?: number } | undefined)?.open_count));
        return merged;
      });
      setNextCursor(data?.next_cursor ?? null);
    } catch (err) {
      console.error('Failed to load more exceptions', err);
    } finally {
      setLoadingMore(false);
    }
  };

  const handleCheckRunStatus = async () => {
    setCheckingStatus(true);
    try {
      const [{ data, response }] = await Promise.all([
        api.GET('/api/v1/reconciliation-runs', { headers: authHeaders() }),
        fetchExceptions(),
      ]);
      if (response.ok && data?.items) {
        const items = data.items as ReconciliationRunData[];
        setRecentRuns(items);
        if (items.length > 0) {
          setLastRun(items[0]);
          setRunUncertain(null);
        }
      }
    } catch (err) {
      console.error('Unable to refresh reconciliation run status', err);
    } finally {
      setCheckingStatus(false);
    }
  };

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

  const handleRunReconciliation = async (e?: FormEvent) => {
    if (e) e.preventDefault();
    if (reconciling) return;
    setReconciling(true);
    setRunProblem(null);
    setRunUncertain(null);
    try {
      const { data, error, response } = await api.POST('/api/v1/reconciliation-runs', {
        headers: authHeaders(),
        params: { header: { 'Idempotency-Key': idempotencyKey } },
        body: { from_time: fromTime, to_time: toTime, scope },
      });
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
        const prob = error as Problem | undefined;
        setRunProblem(
          prob ?? {
            title: response.status === 409 ? 'Conflict' : `Request error (${response.status})`,
            status: response.status,
            code: response.status === 409 ? 'CONFLICT' : undefined,
            detail:
              response.status === 409
                ? 'This request is already being processed or conflicts with a recent change. Data has been refreshed.'
                : response.statusText,
          },
        );
        if (response.status === 409) await fetchExceptions();
        return;
      }
      if (data) setLastRun(data as ReconciliationRunData);
      await fetchExceptions();
    } catch {
      setRunUncertain({
        message:
          'The connection dropped before a response arrived, so the outcome is not yet known. Check status to see whether the reconciliation run completed, or retry safely using this same form.',
      });
    } finally {
      setReconciling(false);
    }
  };

  const handleSubmitResolve = async (e: FormEvent) => {
    e.preventDefault();
    if (!selectedException || resolving) return;
    setResolving(true);
    setResolveProblem(null);
    setResolveSuccess(null);
    try {
      const resolveBody: {
        action: 'RESOLVED' | 'DISMISSED';
        notes: string;
        version: number;
        posting_reference?: string;
      } = { action: resolveAction, notes: resolveNotes.trim(), version: selectedException.version ?? 1 };
      if (resolvePostingRef.trim()) resolveBody.posting_reference = resolvePostingRef.trim();
      const { data, error, response } = await api.PATCH('/api/v1/exceptions/{id}/resolve', {
        headers: authHeaders(),
        params: { path: { id: selectedException.id } },
        body: resolveBody,
      });
      if (response.status === 409) {
        const prob = error as Problem | undefined;
        setResolveProblem({
          title: prob?.title ?? 'Exception Already Modified',
          status: 409,
          code: prob?.code ?? 'CONFLICT',
          correlation_id: prob?.correlation_id,
          detail:
            prob?.detail ??
            'Someone else already updated or resolved this exception while you were viewing it. The list has been refreshed with the latest state.',
        });
        setSelectedException(null);
        await fetchExceptions();
        return;
      }
      if (!response.ok || error) {
        setResolveProblem((error as Problem) ?? { title: `Request error (${response.status})`, status: response.status, detail: response.statusText });
        return;
      }
      const updated = data as ExceptionItem | undefined;
      setResolveSuccess(
        `Exception ${selectedException.transaction_reference ?? selectedException.id} marked as ${updated?.status ?? resolveAction} (version ${updated?.version ?? (selectedException.version ?? 1) + 1}).`,
      );
      setSelectedException(null);
      await fetchExceptions();
    } catch {
      setResolveProblem({ title: 'Network Error', detail: 'Unable to reach the server to save resolution.' });
    } finally {
      setResolving(false);
    }
  };

  useEffect(() => {
    fetchHealth();
    fetchReady();
  }, []);

  useEffect(() => {
    if (token) fetchExceptions(statusFilter);
  }, [token, statusFilter]);

  const handleSignIn = (e: FormEvent) => {
    e.preventDefault();
    setListProblem(null);
    setToken(tokenInput.trim());
    setTokenInput('');
  };

  const handleSignOut = () => {
    listVersion.current += 1;
    setToken('');
    setExceptions([]);
    setOpenCount(0);
    setNextCursor(null);
    setSelectedException(null);
    setWorkflowException(null);
    setLastRun(null);
    setRecentRuns([]);
    setRunProblem(null);
    setRunUncertain(null);
    setResolveProblem(null);
    setResolveSuccess(null);
  };

  return (
    <div className="dashboard-container" id="app-root">
      <header className="dashboard-header" id="dashboard-header">
        <div className="brand-section">
          <div className="logo-badge" id="service-badge">RCN</div>
          <div>
            <h1 className="brand-title" id="page-title">LabBank Core Banking</h1>
            <div className="brand-subtitle" id="service-subtitle">S6-RCN • Reconciliation & Exceptions Service</div>
          </div>
        </div>
        <div className="header-actions">
          {health?.status === 'ok' ? (
            <span className="badge badge-success pulse" id="system-status-badge"><span className="badge-dot"></span>Backend Online (Port 8086)</span>
          ) : (
            <span className="badge badge-error" id="system-status-badge"><span className="badge-dot"></span>Backend Offline</span>
          )}
          <a href="http://localhost:8086/swagger/" target="_blank" rel="noopener noreferrer" className="btn-secondary" id="link-swagger-ui">
            <span>📜</span> Swagger UI
          </a>
        </div>
      </header>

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
          <div className="stat-value" data-testid="open-exceptions-count" style={{ color: 'var(--accent-rose)' }}>
            {openCount}
          </div>
          <div className="stat-sub">OPEN & UNDER_REVIEW across all pages</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Response Latency</div>
          <div className="stat-value" style={{ color: 'var(--accent-indigo)' }}>
            {healthLatency !== null ? `${healthLatency} ms` : '--'}
          </div>
          <div className="stat-sub">Local HTTP roundtrip</div>
        </div>
      </section>

      <section className="dashboard-grid">
        <div className="card glass-panel" id="health-card">
          <div className="card-header">
            <h2 className="card-title"><span className="card-icon">🩺</span>Process Health Check</h2>
            <button id="btn-check-health" className="btn-primary" onClick={fetchHealth} disabled={healthLoading}>
              {healthLoading ? <div className="spinner"></div> : '🔄 Test GET /health'}
            </button>
          </div>
          <pre className="code-container" id="health-json-response">
            {healthLoading ? 'Requesting GET /health...' : healthError ? `Error: ${healthError}` : JSON.stringify(health, null, 2)}
          </pre>
        </div>

        <div className="card glass-panel" id="readiness-card">
          <div className="card-header">
            <h2 className="card-title"><span className="card-icon">🗄️</span>PostgreSQL Readiness</h2>
            <button id="btn-check-ready" className="btn-secondary" onClick={fetchReady} disabled={readyLoading}>
              {readyLoading ? <div className="spinner"></div> : '🔄 Test GET /ready'}
            </button>
          </div>
          <pre className="code-container" id="ready-json-response">
            {readyLoading ? 'Requesting GET /ready...' : readyError ? `Error: ${readyError}` : JSON.stringify(ready, null, 2)}
          </pre>
        </div>
      </section>

      {!token ? (
        <section className="card glass-panel" id="sign-in-section">
          <form className="reconciliation-form" onSubmit={handleSignIn}>
            <h2 className="card-title">Operator sign-in</h2>
            <ProblemAlert problem={listProblem} />
            <div className="form-grid">
              <label className="form-field">
                <span>Operator Token</span>
                <input type="password" autoComplete="off" value={tokenInput} onChange={(e) => setTokenInput(e.target.value)} required />
              </label>
            </div>
            <div className="form-actions">
              <button type="submit" className="btn-primary">Sign in</button>
            </div>
          </form>
        </section>
      ) : (
        <>
          <button type="button" className="btn-secondary" id="btn-sign-out" onClick={handleSignOut}>Sign out</button>
          <section className="card glass-panel" id="exceptions-section">
            <div className="card-header">
              <div>
                <h2 className="card-title"><span className="card-icon">⚖️</span>Financial Discrepancy & Exceptions Management</h2>
                <p style={{ fontSize: '0.8125rem', color: 'var(--text-secondary)', marginTop: '0.25rem' }}>
                  Reconciles Ledger (S2), Payment (S3), and Settlement Gateway (S5).
                </p>
              </div>
              <button type="button" id="btn-new-reconciliation-form" className="btn-secondary" onClick={handleNewForm} disabled={reconciling}>
                🆕 New Form
              </button>
            </div>

            <ReconciliationPanel
              fromTime={fromTime}
              toTime={toTime}
              scope={scope}
              idempotencyKey={idempotencyKey}
              reconciling={reconciling}
              checkingStatus={checkingStatus}
              runUncertain={runUncertain}
              runProblem={runProblem}
              lastRun={lastRun}
              recentRuns={recentRuns}
              onFromTimeChange={setFromTime}
              onToTimeChange={setToTime}
              onScopeChange={setScope}
              onSubmit={handleRunReconciliation}
              onCheckStatus={handleCheckRunStatus}
            />

            <ProblemAlert problem={resolveProblem} />
            {resolveSuccess && (
              <div className="status-banner status-banner-info" data-testid="resolve-success-notice" role="status">
                <strong>{resolveSuccess}</strong>
              </div>
            )}

            {selectedException && (
              <form className="reconciliation-form resolve-form" id="resolve-exception-form" data-testid="resolve-exception-form" onSubmit={handleSubmitResolve}>
                <div className="card-header" style={{ marginBottom: '0.75rem' }}>
                  <div>
                    <strong>Resolve Exception: {selectedException.transaction_reference ?? selectedException.id}</strong>
                    <div style={{ fontSize: '0.75rem', color: 'var(--text-secondary)', marginTop: '0.2rem' }}>
                      ID: <code className="text-mono">{selectedException.id}</code> · Status: {selectedException.status} · Version:{' '}
                      <code data-testid="resolve-form-version">v{selectedException.version ?? 1}</code>
                    </div>
                  </div>
                  <button type="button" className="btn-secondary" onClick={() => setSelectedException(null)} disabled={resolving}>Cancel</button>
                </div>
                <div className="form-grid">
                  <label className="form-field">
                    <span>Action</span>
                    <select aria-label="Resolution Action" value={resolveAction} onChange={(e) => setResolveAction(e.target.value as 'RESOLVED' | 'DISMISSED')} disabled={resolving}>
                      <option value="RESOLVED">RESOLVED</option>
                      <option value="DISMISSED">DISMISSED</option>
                    </select>
                  </label>
                  <label className="form-field">
                    <span>Resolution Notes</span>
                    <input type="text" aria-label="Resolution Notes" placeholder="Enter resolution explanation..." value={resolveNotes} onChange={(e) => setResolveNotes(e.target.value)} disabled={resolving} required />
                  </label>
                  <label className="form-field">
                    <span>Posting Reference (required for approved adjustment)</span>
                    <input type="text" aria-label="Posting Reference" placeholder="S2 journal entry UUID (optional)" value={resolvePostingRef} onChange={(e) => setResolvePostingRef(e.target.value)} disabled={resolving} />
                  </label>
                </div>
                <div className="form-actions" style={{ justifyContent: 'flex-end' }}>
                  <button type="submit" id="btn-submit-resolution" className="btn-primary" disabled={resolving}>
                    {resolving ? 'Saving...' : 'Save Resolution'}
                  </button>
                </div>
              </form>
            )}

            {workflowException && (
              <CaseWorkflowPanel
                exception={workflowException}
                authHeaders={authHeaders}
                onClose={() => setWorkflowException(null)}
                onUpdated={() => fetchExceptions(statusFilter)}
              />
            )}

            <ExceptionsTable
              exceptions={exceptions}
              loading={loadingExceptions}
              loadingMore={loadingMore}
              nextCursor={nextCursor}
              statusFilter={statusFilter}
              listProblem={listProblem}
              onStatusFilterChange={setStatusFilter}
              onLoadMore={loadMoreExceptions}
              onSelectResolve={(item) => {
                setWorkflowException(null);
                setSelectedException(item);
                setResolveAction('RESOLVED');
                setResolveNotes('');
                setResolvePostingRef('');
                setResolveProblem(null);
                setResolveSuccess(null);
              }}
              onSelectWorkflow={(item) => {
                setSelectedException(null);
                setWorkflowException(item);
              }}
            />
          </section>
        </>
      )}
    </div>
  );
}
