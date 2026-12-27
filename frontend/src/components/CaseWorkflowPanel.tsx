import { useState, useEffect, type FormEvent } from 'react';
import { api } from '../api/client';
import { ProblemAlert, type Problem } from '../ProblemAlert';
import { formatRials, type CorrectionActionType, type CorrectionProposal, type ExceptionItem } from '../types';

interface Props {
  exception: ExceptionItem;
  authHeaders: () => Record<string, string>;
  onClose: () => void;
  onUpdated: () => Promise<void>;
}

export function CaseWorkflowPanel({ exception, authHeaders, onClose, onUpdated }: Props) {
  const defaultAmount = Math.abs(exception.difference_amount.amount) || exception.ledger_amount.amount || 0;

  const [proposals, setProposals] = useState<CorrectionProposal[]>([]);
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const [actionType, setActionType] = useState<CorrectionActionType>(
    exception.entry_id ? 'LEDGER_REVERSAL' : 'LEDGER_ADJUSTMENT',
  );
  const [amountInput, setAmountInput] = useState<string>(String(defaultAmount));
  const [entryIdInput, setEntryIdInput] = useState<string>(exception.entry_id ?? '');
  const [reason, setReason] = useState<string>('');
  const [proposalKey, setProposalKey] = useState<string>(() => crypto.randomUUID());

  const [decisionNotes, setDecisionNotes] = useState<string>('');
  const [executeKey, setExecuteKey] = useState<string>(() => crypto.randomUUID());

  const fetchProposals = async () => {
    setLoading(true);
    try {
      const { data, error, response } = await api.GET('/api/v1/exceptions/{id}/correction-proposals', {
        headers: authHeaders(),
        params: { path: { id: exception.id }, query: { limit: 50 } },
      });
      if (!response.ok || error) {
        setProblem((error as Problem) ?? { title: `Failed to load proposals (${response.status})`, status: response.status });
        return;
      }
      setProposals((data?.items ?? []) as CorrectionProposal[]);
    } catch {
      setProblem({ title: 'Network Error', detail: 'Unable to load correction proposals.' });
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    fetchProposals();
  }, [exception.id]);

  const handleStartReview = async () => {
    if (busy) return;
    setBusy(true);
    setProblem(null);
    setNotice(null);
    try {
      const { error, response } = await api.POST('/api/v1/exceptions/{id}/review', {
        headers: authHeaders(),
        params: { path: { id: exception.id }, header: { 'Idempotency-Key': crypto.randomUUID() } },
        body: { version: exception.version ?? 1 },
      });
      if (!response.ok || error) {
        setProblem((error as Problem) ?? { title: `Request error (${response.status})`, status: response.status });
        return;
      }
      setNotice('Case moved to UNDER_REVIEW.');
      await onUpdated();
    } catch {
      setProblem({ title: 'Network Error', detail: 'Could not start review.' });
    } finally {
      setBusy(false);
    }
  };

  const handleCreateProposal = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    const parsedAmount = Number(amountInput);
    if (!Number.isInteger(parsedAmount) || parsedAmount <= 0) {
      setProblem({ title: 'Invalid Amount', status: 400, code: 'VALIDATION_ERROR', detail: 'Amount must be a positive integer in IRR.' });
      return;
    }
    setBusy(true);
    setProblem(null);
    setNotice(null);
    try {
      const { data, error, response } = await api.POST('/api/v1/exceptions/{id}/correction-proposals', {
        headers: authHeaders(),
        params: { path: { id: exception.id }, header: { 'Idempotency-Key': proposalKey } },
        body: {
          action_type: actionType,
          amount: { amount: parsedAmount, currency: 'IRR' },
          reason: reason.trim(),
          entry_id: actionType === 'LEDGER_REVERSAL' && entryIdInput.trim() ? entryIdInput.trim() : undefined,
        },
      });
      if (!response.ok || error) {
        setProblem((error as Problem) ?? { title: `Request error (${response.status})`, status: response.status });
        return;
      }
      setProposalKey(crypto.randomUUID());
      setReason('');
      setNotice(`Proposal ${(data as CorrectionProposal)?.id ?? ''} created and awaiting second-operator approval.`);
      await Promise.all([fetchProposals(), onUpdated()]);
    } catch {
      setProblem({ title: 'Network Error', detail: 'Proposal outcome uncertain; retry safely with this form.' });
    } finally {
      setBusy(false);
    }
  };

  const handleDecision = async (proposalId: string, verb: 'approve' | 'reject') => {
    if (busy) return;
    const notes = decisionNotes.trim();
    if (!notes) {
      setProblem({ title: 'Notes Required', status: 400, code: 'VALIDATION_ERROR', detail: 'Enter decision notes before approving or rejecting.' });
      return;
    }
    setBusy(true);
    setProblem(null);
    setNotice(null);
    try {
      const { error, response } =
        verb === 'approve'
          ? await api.POST('/api/v1/correction-proposals/{id}/approve', {
              headers: authHeaders(),
              params: { path: { id: proposalId }, header: { 'Idempotency-Key': crypto.randomUUID() } },
              body: { notes },
            })
          : await api.POST('/api/v1/correction-proposals/{id}/reject', {
              headers: authHeaders(),
              params: { path: { id: proposalId }, header: { 'Idempotency-Key': crypto.randomUUID() } },
              body: { notes },
            });
      if (!response.ok || error) {
        setProblem((error as Problem) ?? { title: `Request error (${response.status})`, status: response.status });
        return;
      }
      setDecisionNotes('');
      setNotice(`Proposal ${verb === 'approve' ? 'approved' : 'rejected'}. Case remains UNDER_REVIEW until posted.`);
      await Promise.all([fetchProposals(), onUpdated()]);
    } catch {
      setProblem({ title: 'Network Error', detail: 'Unable to submit proposal decision.' });
    } finally {
      setBusy(false);
    }
  };

  const handleExecuteApproval = async (approvalId: string) => {
    if (busy) return;
    setBusy(true);
    setProblem(null);
    setNotice(null);
    try {
      const { error, response } = await api.POST('/api/v1/approvals/{id}/execute', {
        headers: authHeaders(),
        params: { path: { id: approvalId }, header: { 'Idempotency-Key': executeKey } },
      });
      if (response.status === 503 || response.status === 504) {
        const prob = error as Problem | undefined;
        setNotice(`Reversal outcome not yet known (HTTP ${response.status}). Retry safely with the same key.`);
        if (prob) setProblem(prob);
        return;
      }
      if (!response.ok || error) {
        setProblem((error as Problem) ?? { title: `Request error (${response.status})`, status: response.status });
        return;
      }
      setExecuteKey(crypto.randomUUID());
      setNotice(`Reversal executed in S2 for approval ${approvalId}. Case marked RESOLVED.`);
      await Promise.all([fetchProposals(), onUpdated()]);
    } catch {
      setNotice('Connection dropped while executing reversal; retry safely with the same form.');
    } finally {
      setBusy(false);
    }
  };

  const handleRevokeApproval = async (approvalId: string) => {
    if (busy) return;
    const notes = decisionNotes.trim() || 'Revoked by operator';
    setBusy(true);
    setProblem(null);
    setNotice(null);
    try {
      const { error, response } = await api.POST('/api/v1/approvals/{id}/revoke', {
        headers: authHeaders(),
        params: { path: { id: approvalId }, header: { 'Idempotency-Key': crypto.randomUUID() } },
        body: { notes },
      });
      if (!response.ok || error) {
        setProblem((error as Problem) ?? { title: `Request error (${response.status})`, status: response.status });
        return;
      }
      setNotice(`Approval ${approvalId} revoked.`);
      await Promise.all([fetchProposals(), onUpdated()]);
    } catch {
      setProblem({ title: 'Network Error', detail: 'Unable to revoke approval.' });
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="reconciliation-form resolve-form" data-testid="case-workflow-panel">
      <div className="card-header" style={{ marginBottom: '0.75rem' }}>
        <div>
          <strong>Correction Proposals & Approvals: {exception.transaction_reference ?? exception.id}</strong>
          <div style={{ fontSize: '0.75rem', color: 'var(--text-secondary)', marginTop: '0.2rem' }}>
            Case: <code className="text-mono">{exception.id}</code> · Status: {exception.status} · Account:{' '}
            {exception.account_id ? <code className="text-mono">{exception.account_id}</code> : <em>Unknown</em>}
          </div>
        </div>
        <div className="form-actions">
          {exception.status === 'OPEN' && (
            <button type="button" className="btn-secondary btn-sm" onClick={handleStartReview} disabled={busy}>
              Start Review
            </button>
          )}
          <button type="button" className="btn-secondary btn-sm" onClick={onClose} disabled={busy}>
            Close
          </button>
        </div>
      </div>

      <ProblemAlert problem={problem} />
      {notice && (
        <div className="status-banner status-banner-info" data-testid="workflow-notice" role="status">
          <strong>{notice}</strong>
        </div>
      )}

      <form onSubmit={handleCreateProposal} style={{ marginBottom: '1rem' }}>
        <div className="form-grid">
          <label className="form-field">
            <span>Action Type</span>
            <select
              aria-label="Proposal Action Type"
              value={actionType}
              onChange={(e) => setActionType(e.target.value as CorrectionActionType)}
              disabled={busy}
            >
              <option value="LEDGER_ADJUSTMENT">LEDGER_ADJUSTMENT</option>
              <option value="LEDGER_REVERSAL">LEDGER_REVERSAL</option>
              <option value="SETTLEMENT_FOLLOW_UP">SETTLEMENT_FOLLOW_UP</option>
            </select>
          </label>
          <label className="form-field">
            <span>Proposal Amount (IRR)</span>
            <input
              type="number"
              aria-label="Proposal Amount"
              value={amountInput}
              onChange={(e) => setAmountInput(e.target.value)}
              disabled={busy}
              required
            />
          </label>
          {actionType === 'LEDGER_REVERSAL' && (
            <label className="form-field">
              <span>Ledger Entry ID</span>
              <input
                type="text"
                aria-label="Ledger Entry ID"
                value={entryIdInput}
                onChange={(e) => setEntryIdInput(e.target.value)}
                disabled={busy}
                required
              />
            </label>
          )}
          <label className="form-field">
            <span>Reason</span>
            <input
              type="text"
              aria-label="Proposal Reason"
              placeholder="Explain the proposed correction..."
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              disabled={busy}
              required
            />
          </label>
        </div>
        <div className="form-actions" style={{ justifyContent: 'flex-end', marginTop: '0.5rem' }}>
          <button type="submit" className="btn-primary btn-sm" disabled={busy}>
            Submit Proposal
          </button>
        </div>
      </form>

      <div>
        <label className="form-field" style={{ marginBottom: '0.5rem' }}>
          <span>Decision Notes (for Approve / Reject / Revoke)</span>
          <input
            type="text"
            aria-label="Decision Notes"
            placeholder="Second-operator verification notes..."
            value={decisionNotes}
            onChange={(e) => setDecisionNotes(e.target.value)}
            disabled={busy}
          />
        </label>

        {loading ? (
          <p style={{ fontSize: '0.85rem', color: 'var(--text-secondary)' }}>Loading proposals...</p>
        ) : proposals.length === 0 ? (
          <p style={{ fontSize: '0.85rem', color: 'var(--text-muted)' }}>No correction proposals yet for this case.</p>
        ) : (
          <div className="kv-list">
            {proposals.map((p) => (
              <div key={p.id} className="kv-item" style={{ flexDirection: 'column', alignItems: 'stretch', gap: '0.4rem' }}>
                <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', flexWrap: 'wrap', gap: '0.5rem' }}>
                  <span>
                    <strong>{p.action_type}</strong> · {formatRials(p.amount.amount)} · by <code>{p.proposed_by}</code>
                  </span>
                  <span className={p.status === 'APPROVED' ? 'badge badge-success' : p.status === 'REJECTED' ? 'badge badge-error' : 'badge badge-warning'}>
                    {p.status}
                  </span>
                </div>
                <div style={{ fontSize: '0.8rem', color: 'var(--text-secondary)' }}>
                  Reason: {p.reason}
                  {p.decided_by ? ` · Decided by ${p.decided_by}` : ''}
                  {p.approval_id ? ` · Approval: ${p.approval_id}` : ''}
                </div>
                <div className="form-actions">
                  {p.status === 'PENDING' && (
                    <>
                      <button type="button" className="btn-primary btn-sm" onClick={() => handleDecision(p.id, 'approve')} disabled={busy}>
                        Approve
                      </button>
                      <button type="button" className="btn-secondary btn-sm" onClick={() => handleDecision(p.id, 'reject')} disabled={busy}>
                        Reject
                      </button>
                    </>
                  )}
                  {p.status === 'APPROVED' && p.approval_id && (
                    <>
                      <button type="button" className="btn-primary btn-sm" onClick={() => handleExecuteApproval(p.approval_id!)} disabled={busy}>
                        Execute Reversal
                      </button>
                      <button type="button" className="btn-secondary btn-sm" onClick={() => handleRevokeApproval(p.approval_id!)} disabled={busy}>
                        Revoke Approval
                      </button>
                    </>
                  )}
                </div>
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
