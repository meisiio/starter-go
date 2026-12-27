import { ProblemAlert, type Problem } from '../ProblemAlert';
import { formatRials, type ExceptionItem, type ExceptionStatusFilter } from '../types';

interface Props {
  exceptions: ExceptionItem[];
  loading: boolean;
  loadingMore: boolean;
  nextCursor: string | null;
  statusFilter: ExceptionStatusFilter;
  listProblem: Problem | null;
  onStatusFilterChange: (status: ExceptionStatusFilter) => void;
  onLoadMore: () => void;
  onSelectResolve: (item: ExceptionItem) => void;
  onSelectWorkflow: (item: ExceptionItem) => void;
}

export function ExceptionsTable({
  exceptions,
  loading,
  loadingMore,
  nextCursor,
  statusFilter,
  listProblem,
  onStatusFilterChange,
  onLoadMore,
  onSelectResolve,
  onSelectWorkflow,
}: Props) {
  return (
    <div className="table-responsive">
      <div style={{ display: 'flex', justifyContent: 'flex-end', marginBottom: '0.5rem' }}>
        <label className="form-field" style={{ flexDirection: 'row', alignItems: 'center', gap: '0.5rem' }}>
          <span>Status</span>
          <select
            aria-label="Filter by Status"
            value={statusFilter}
            onChange={(e) => onStatusFilterChange(e.target.value as ExceptionStatusFilter)}
          >
            <option value="ALL">ALL</option>
            <option value="OPEN">OPEN</option>
            <option value="UNDER_REVIEW">UNDER_REVIEW</option>
            <option value="RESOLVED">RESOLVED</option>
            <option value="DISMISSED">DISMISSED</option>
          </select>
        </label>
      </div>

      <ProblemAlert problem={listProblem} />
      <table className="custom-table" id="exceptions-table">
        <thead>
          <tr>
            <th>Tx Reference</th>
            <th>Account</th>
            <th>Discrepancy Type</th>
            <th>Status</th>
            <th>Version</th>
            <th>Ledger (S2)</th>
            <th>Gateway (S5)</th>
            <th>Difference</th>
            <th>Description / Resolution</th>
            <th>Action</th>
          </tr>
        </thead>
        <tbody>
          {loading ? (
            <tr>
              <td colSpan={10} style={{ textAlign: 'center', padding: '2rem' }}>
                Loading exceptions...
              </td>
            </tr>
          ) : exceptions.length === 0 ? (
            <tr>
              <td colSpan={10} style={{ textAlign: 'center', padding: '2rem', color: 'var(--text-muted)' }}>
                No discrepancies matching this filter.
              </td>
            </tr>
          ) : (
            exceptions.map((item) => (
              <tr key={item.id} id={`exception-row-${item.transaction_reference ?? item.id}`}>
                <td className="text-mono" style={{ fontWeight: 600 }}>
                  {item.transaction_reference ?? item.id}
                </td>
                <td className="text-mono" style={{ fontSize: '0.75rem' }}>
                  {item.account_id ? item.account_id.slice(0, 8) + '…' : <em>Unknown</em>}
                </td>
                <td>
                  <span className="badge badge-warning">{item.type}</span>
                </td>
                <td>
                  <span className={item.status === 'RESOLVED' || item.status === 'DISMISSED' ? 'badge badge-success' : 'badge badge-error'}>
                    {item.status}
                  </span>
                </td>
                <td className="text-mono">v{item.version ?? 1}</td>
                <td className="text-mono">{formatRials(item.ledger_amount.amount)}</td>
                <td className="text-mono">{formatRials(item.gateway_amount.amount)}</td>
                <td className="text-mono text-danger">{formatRials(item.difference_amount.amount)}</td>
                <td style={{ maxWidth: '300px', color: 'var(--text-secondary)' }}>
                  <div>{item.description}</div>
                  {item.resolution_notes && (
                    <div className="resolution-note-line">
                      <strong>Resolution:</strong> {item.resolution_notes}
                      {item.resolved_by ? ` (${item.resolved_by})` : ''}
                    </div>
                  )}
                </td>
                <td>
                  {item.status === 'OPEN' || item.status === 'UNDER_REVIEW' ? (
                    <div style={{ display: 'flex', gap: '0.35rem', flexWrap: 'wrap' }}>
                      <button type="button" className="btn-secondary btn-sm" onClick={() => onSelectWorkflow(item)}>
                        Proposals
                      </button>
                      <button type="button" className="btn-secondary btn-sm" onClick={() => onSelectResolve(item)}>
                        Resolve
                      </button>
                    </div>
                  ) : (
                    <span style={{ fontSize: '0.75rem', color: 'var(--text-muted)' }}>Closed</span>
                  )}
                </td>
              </tr>
            ))
          )}
        </tbody>
      </table>
      {nextCursor && (
        <button type="button" className="btn-secondary btn-sm" onClick={onLoadMore} disabled={loadingMore}>
          {loadingMore ? 'Loading…' : 'Load more'}
        </button>
      )}
    </div>
  );
}
