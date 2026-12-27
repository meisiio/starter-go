import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import App from './App';
import { api } from './api/client';

// The page talks to the backend only through the generated client, so we replace it.
vi.mock('./api/client', () => ({
  api: { GET: vi.fn(), POST: vi.fn(), PATCH: vi.fn() },
}));

const get = api.GET as unknown as ReturnType<typeof vi.fn>;
const post = api.POST as unknown as ReturnType<typeof vi.fn>;
const patch = api.PATCH as unknown as ReturnType<typeof vi.fn>;
const ok = { ok: true, status: 200, statusText: 'OK' };

function mockBackend(listResult: unknown, runsResult?: unknown) {
  get.mockImplementation(async (path: string) => {
    if (path === '/health') {
      return { data: { status: 'ok', service: 'S6-RCN', version: '1.0.0', timestamp: '2026-11-08T10:00:00Z' }, response: ok };
    }
    if (path === '/ready') {
      return { data: { status: 'ready', service: 'S6-RCN', database: 'connected', timestamp: '2026-11-08T10:00:00Z' }, response: ok };
    }
    if (path === '/api/v1/exceptions') return listResult;
    if (path === '/api/v1/reconciliation-runs') {
      return runsResult ?? { data: { items: [] }, response: ok };
    }
    throw new Error(`unexpected request to ${path}`);
  });
}

// Session 12: the case list is only loaded after the operator has signed in.
async function renderSignedIn() {
  const user = userEvent.setup();
  render(<App />);
  await user.type(screen.getByLabelText(/operator token/i), 'test-operator');
  await user.click(screen.getByRole('button', { name: /sign in/i }));
}

const emptyList = { data: { items: [], next_cursor: null }, response: ok };

describe('App (component tests)', () => {
  beforeEach(() => {
    get.mockReset();
    post.mockReset();
    patch.mockReset();
  });

  it('shows the exceptions returned by the API', async () => {
    mockBackend({
      data: {
        items: [
          {
            id: 'e1111111-1111-1111-1111-111111111111',
            job_id: '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
            transaction_reference: 'f1111111-1111-1111-1111-111111111111',
            type: 'AMOUNT_MISMATCH',
            status: 'OPEN',
            ledger_amount: { amount: 25000000, currency: 'IRR' },
            gateway_amount: { amount: 24500000, currency: 'IRR' },
            difference_amount: { amount: 500000, currency: 'IRR' },
            description: 'AMOUNT_MISMATCH: expected 25000000 IRR, actual 24500000',
            resolution_notes: null,
            resolved_by: null,
            created_at: '2026-11-08T08:00:00Z',
          },
        ],
        next_cursor: null,
      },
      response: ok,
    });

    await renderSignedIn();

    expect(await screen.findByText('f1111111-1111-1111-1111-111111111111')).toBeInTheDocument();
    expect(screen.getByText('AMOUNT_MISMATCH')).toBeInTheDocument();
  });

  it('loads the next page with the cursor and then hides the button', async () => {
    const item = (ref: string) => ({
      id: ref,
      transaction_reference: ref,
      type: 'AMOUNT_MISMATCH',
      status: 'OPEN',
      version: 1,
      ledger_amount: { amount: 2, currency: 'IRR' },
      gateway_amount: { amount: 1, currency: 'IRR' },
      difference_amount: { amount: 1, currency: 'IRR' },
      description: 'd',
      created_at: '2026-11-08T08:00:00Z',
    });
    mockBackend(undefined);
    const base = get.getMockImplementation() as (...args: unknown[]) => Promise<unknown>;
    get.mockImplementation(async (path: string, options?: { params?: { query?: { cursor?: string } } }) => {
      if (path !== '/api/v1/exceptions') return base(path, options);
      const second = options?.params?.query?.cursor === 'c1';
      return { data: { items: [item(second ? 'ref-2' : 'ref-1')], next_cursor: second ? null : 'c1' }, response: ok };
    });

    await renderSignedIn();
    await userEvent.click(await screen.findByRole('button', { name: 'Load more' }));

    expect(await screen.findByText('ref-2')).toBeInTheDocument();
    expect(screen.getByText('ref-1')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument();
  });

  it('shows a readable message when the API answers with Problem Details', async () => {
    mockBackend({
      error: {
        type: 'https://errors.labbank.example/validation-error',
        title: 'Invalid limit',
        status: 400,
        code: 'VALIDATION_ERROR',
        detail: 'limit must not exceed 200',
        correlation_id: 'abc-123',
      },
      response: { ok: false, status: 400, statusText: 'Bad Request' },
    });

    await renderSignedIn();

    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('limit must not exceed 200');
    expect(alert).toHaveTextContent('abc-123');
  });

  // Session 9 Section 6: Stable Idempotency-Key reused on resubmit; new key only on fresh form.
  it('reuses the same Idempotency-Key on resubmit and rotates only on a fresh form', async () => {
    const user = userEvent.setup();
    mockBackend(emptyList);
    post.mockResolvedValue({
      data: {
        id: '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        status: 'COMPLETED',
        from_time: '2026-12-05T00:00:00Z',
        to_time: '2026-12-06T00:00:00Z',
        matched_count: 10,
        discrepancy_count: 0,
        total_amount_reconciled: { amount: 100000, currency: 'IRR' },
        created_at: '2026-12-06T00:00:00Z',
      },
      response: { ok: true, status: 201, statusText: 'Created' },
    });

    await renderSignedIn();
    const submitBtn = await screen.findByRole('button', { name: /run reconciliation/i });

    await user.click(submitBtn);
    await user.click(submitBtn);

    expect(post).toHaveBeenCalledTimes(2);
    const key1 = post.mock.calls[0][1].params.header['Idempotency-Key'];
    const key2 = post.mock.calls[1][1].params.header['Idempotency-Key'];
    expect(key1).toBeTruthy();
    expect(key2).toBe(key1);

    // Click "New Form" -> fresh Idempotency-Key
    await user.click(screen.getByRole('button', { name: /new form/i }));
    await user.click(submitBtn);

    expect(post).toHaveBeenCalledTimes(3);
    const key3 = post.mock.calls[2][1].params.header['Idempotency-Key'];
    expect(key3).not.toBe(key1);
  });

  // Session 9 Section 6: Submit button is disabled while request is in flight.
  it('disables the submit button while reconciliation request is pending', async () => {
    const user = userEvent.setup();
    mockBackend(emptyList);

    let resolvePost!: (val: unknown) => void;
    post.mockImplementation(
      () =>
        new Promise((resolve) => {
          resolvePost = resolve;
        }),
    );

    await renderSignedIn();
    const submitBtn = await screen.findByRole('button', { name: /run reconciliation/i });
    expect(submitBtn).not.toBeDisabled();

    await user.click(submitBtn);
    expect(submitBtn).toBeDisabled();

    resolvePost({
      data: {
        id: '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
        status: 'COMPLETED',
        from_time: '2026-12-05T00:00:00Z',
        to_time: '2026-12-06T00:00:00Z',
        matched_count: 1,
        discrepancy_count: 0,
        total_amount_reconciled: { amount: 1000, currency: 'IRR' },
        created_at: '2026-12-06T00:00:00Z',
      },
      response: { ok: true, status: 201, statusText: 'Created' },
    });

    await waitFor(() => expect(submitBtn).not.toBeDisabled());
  });

  // Session 9 Section 6: 504 / 503 displays "result not yet known" (not "Failed") + lets user check status.
  it('handles 504/503 as uncertain outcome and allows re-checking run status', async () => {
    const user = userEvent.setup();
    mockBackend(emptyList, {
      data: {
        items: [
          {
            id: '0192a7e4-9999-7c3e-9a41-2f5d8e0b7c99',
            status: 'COMPLETED',
            from_time: '2026-12-05T00:00:00Z',
            to_time: '2026-12-06T00:00:00Z',
            matched_count: 5,
            discrepancy_count: 0,
            total_amount_reconciled: { amount: 500000, currency: 'IRR' },
            created_at: '2026-12-06T00:00:00Z',
          },
        ],
      },
      response: ok,
    });

    post.mockResolvedValue({
      error: {
        type: 'https://errors.labbank.example/upstream-timeout',
        title: 'Upstream Timeout',
        status: 504,
        code: 'UPSTREAM_TIMEOUT',
        detail: 'S2 did not respond in time',
        correlation_id: 'cid-504',
      },
      response: { ok: false, status: 504, statusText: 'Gateway Timeout' },
    });

    await renderSignedIn();
    await user.click(await screen.findByRole('button', { name: /run reconciliation/i }));

    const notice = await screen.findByTestId('run-uncertain-notice');
    expect(notice).toHaveTextContent(/not yet known/i);
    expect(notice).toHaveTextContent('504');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();

    // User clicks "Check Status Again" -> fetches persisted runs and renders status card.
    await user.click(screen.getByRole('button', { name: /check status again/i }));
    const card = await screen.findByTestId('run-status-card');
    expect(card).toHaveTextContent('0192a7e4-9999-7c3e-9a41-2f5d8e0b7c99');
    expect(screen.getByTestId('run-status-badge')).toHaveTextContent('COMPLETED');
  });

  // Session 9 Section 6: PARTIAL is shown as a status, not an error alert.
  it('renders PARTIAL run result as a status card rather than an error alert', async () => {
    const user = userEvent.setup();
    mockBackend(emptyList);
    post.mockResolvedValue({
      data: {
        id: '0192a7e4-7777-7c3e-9a41-2f5d8e0b7c77',
        status: 'PARTIAL',
        from_time: '2026-12-05T00:00:00Z',
        to_time: '2026-12-06T00:00:00Z',
        matched_count: 2,
        discrepancy_count: 0,
        total_amount_reconciled: { amount: 35000000, currency: 'IRR' },
        created_at: '2026-12-06T00:00:00Z',
        error_message: 'Partial reconciliation: unavailable upstream(s): S5-STL',
      },
      response: { ok: true, status: 201, statusText: 'Created' },
    });

    await renderSignedIn();
    await user.click(await screen.findByRole('button', { name: /run reconciliation/i }));

    const card = await screen.findByTestId('run-status-card');
    expect(card).toHaveTextContent('PARTIAL');
    expect(screen.getByTestId('run-status-badge')).toHaveTextContent('PARTIAL');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  // Session 10 Section 6: Resolve form sends version, handles 409 with readable Problem Details detail, and reloads exceptions.
  it('sends version when resolving an exception and reloads on 409 Conflict with readable detail', async () => {
    const user = userEvent.setup();
    let listCalls = 0;
    const openItem = {
      id: 'e1111111-1111-1111-1111-111111111111',
      job_id: '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
      transaction_reference: 'f1111111-1111-1111-1111-111111111111',
      type: 'AMOUNT_MISMATCH',
      status: 'OPEN',
      ledger_amount: { amount: 25000000, currency: 'IRR' },
      gateway_amount: { amount: 24500000, currency: 'IRR' },
      difference_amount: { amount: 500000, currency: 'IRR' },
      description: 'AMOUNT_MISMATCH: expected 25000000 IRR, actual 24500000',
      resolution_notes: null,
      resolved_by: null,
      version: 1,
      created_at: '2026-12-13T08:00:00Z',
    };
    const resolvedItem = {
      ...openItem,
      status: 'RESOLVED',
      resolution_notes: 'Settled by auditor_tab1',
      resolved_by: 'auditor_tab1',
      version: 2,
    };

    get.mockImplementation(async (path: string) => {
      if (path === '/health') {
        return { data: { status: 'ok', service: 'S6-RCN', version: '1.0.0', timestamp: '2026-12-13T10:00:00Z' }, response: ok };
      }
      if (path === '/ready') {
        return { data: { status: 'ready', service: 'S6-RCN', database: 'connected', timestamp: '2026-12-13T10:00:00Z' }, response: ok };
      }
      if (path === '/api/v1/exceptions') {
        listCalls += 1;
        return { data: { items: [listCalls === 1 ? openItem : resolvedItem], next_cursor: null }, response: ok };
      }
      return { data: { items: [] }, response: ok };
    });

    patch.mockResolvedValue({
      error: {
        type: 'https://errors.labbank.example/conflict',
        title: 'Exception Already Modified',
        status: 409,
        code: 'CONFLICT',
        detail: 'Exception e1111111-1111-1111-1111-111111111111 was already updated by auditor_tab1 (current status: RESOLVED, version: 2). Reload to view the latest state.',
        correlation_id: 'cid-409',
      },
      response: { ok: false, status: 409, statusText: 'Conflict' },
    });

    await renderSignedIn();
    const resolveBtn = await screen.findByRole('button', { name: /^resolve$/i });
    await user.click(resolveBtn);

    expect(screen.getByTestId('resolve-form-version')).toHaveTextContent('v1');
    await user.type(screen.getByLabelText(/resolution notes/i), 'Resolution from tab 2');
    await user.click(screen.getByRole('button', { name: /save resolution/i }));

    expect(patch).toHaveBeenCalledWith('/api/v1/exceptions/{id}/resolve', {
      headers: { Authorization: 'Bearer test-operator' },
      params: { path: { id: openItem.id } },
      body: {
        action: 'RESOLVED',
        notes: 'Resolution from tab 2',
        version: 1,
      },
    });

    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent(/already updated by auditor_tab1/i);
    expect(alert).toHaveTextContent('CONFLICT');
    // Reloaded fresh data so tab 2 now displays the actual winning resolution from tab 1.
    expect(await screen.findByText(/Settled by auditor_tab1/i)).toBeInTheDocument();
    expect(listCalls).toBeGreaterThanOrEqual(2);
  });

  // Session 10 Section 6: Resolve submit button is disabled while PATCH is in flight (double-click guard).
  it('disables Save Resolution while request is in flight', async () => {
    const user = userEvent.setup();
    mockBackend({
      data: {
        items: [
          {
            id: 'e1111111-1111-1111-1111-111111111111',
            job_id: '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
            transaction_reference: 'f1111111-1111-1111-1111-111111111111',
            type: 'AMOUNT_MISMATCH',
            status: 'OPEN',
            ledger_amount: { amount: 25000000, currency: 'IRR' },
            gateway_amount: { amount: 24500000, currency: 'IRR' },
            difference_amount: { amount: 500000, currency: 'IRR' },
            description: 'AMOUNT_MISMATCH',
            version: 1,
            created_at: '2026-12-13T08:00:00Z',
          },
        ],
        next_cursor: null,
      },
      response: ok,
    });

    let finishPatch!: (val: unknown) => void;
    patch.mockImplementation(
      () =>
        new Promise((resolve) => {
          finishPatch = resolve;
        }),
    );

    await renderSignedIn();
    await user.click(await screen.findByRole('button', { name: /^resolve$/i }));
    await user.type(screen.getByLabelText(/resolution notes/i), 'Verified adjustment');
    const saveBtn = screen.getByRole('button', { name: /save resolution/i });

    await user.click(saveBtn);
    expect(saveBtn).toBeDisabled();
    expect(patch).toHaveBeenCalledTimes(1);

    finishPatch({
      data: { id: 'e1111111-1111-1111-1111-111111111111', status: 'RESOLVED', version: 2 },
      response: ok,
    });

    await waitFor(() => expect(screen.getByTestId('resolve-success-notice')).toBeInTheDocument());
  });

  it('asks for a token first and keeps it out of web storage', async () => {
    mockBackend(emptyList);
    render(<App />);
    expect(get).not.toHaveBeenCalledWith('/api/v1/exceptions', expect.anything());

    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/operator token/i), 'secret-token');
    await user.click(screen.getByRole('button', { name: /sign in/i }));

    await waitFor(() =>
      expect(get).toHaveBeenCalledWith('/api/v1/exceptions', {
        headers: { Authorization: 'Bearer secret-token' },
        params: { query: { limit: 50 } },
      }),
    );
    expect(JSON.stringify({ ...localStorage })).not.toContain('secret-token');
    expect(JSON.stringify({ ...sessionStorage })).not.toContain('secret-token');
    expect(window.location.href).not.toContain('secret-token');
  });

  it('shows server open_count and ignores resolved items in Open Exceptions', async () => {
    mockBackend({
      data: {
        items: [
          {
            id: 'e1',
            transaction_reference: 'ref-open',
            type: 'AMOUNT_MISMATCH',
            status: 'OPEN',
            version: 1,
            ledger_amount: { amount: 1000, currency: 'IRR' },
            gateway_amount: { amount: 500, currency: 'IRR' },
            difference_amount: { amount: 500, currency: 'IRR' },
            description: 'open',
            created_at: '2026-12-27T08:00:00Z',
          },
          {
            id: 'e2',
            transaction_reference: 'ref-done',
            type: 'AMOUNT_MISMATCH',
            status: 'RESOLVED',
            version: 2,
            ledger_amount: { amount: 1000, currency: 'IRR' },
            gateway_amount: { amount: 1000, currency: 'IRR' },
            difference_amount: { amount: 0, currency: 'IRR' },
            description: 'done',
            created_at: '2026-12-27T09:00:00Z',
          },
        ],
        next_cursor: null,
        open_count: 7,
      },
      response: ok,
    });

    await renderSignedIn();
    expect(await screen.findByText('ref-open')).toBeInTheDocument();
    expect(screen.getByTestId('open-exceptions-count')).toHaveTextContent('7');
  });

  it('supports proposing, approving, rejecting, and executing a reversal in the case workflow panel', async () => {
    const user = userEvent.setup();
    const exc = {
      id: 'e1111111-1111-1111-1111-111111111111',
      entry_id: '0192a7e4-6b1d-7c3e-9a41-2f5d8e0b7c11',
      transaction_reference: 'f1111111-1111-1111-1111-111111111111',
      type: 'AMOUNT_MISMATCH',
      status: 'UNDER_REVIEW',
      version: 2,
      ledger_amount: { amount: 500000, currency: 'IRR' },
      gateway_amount: { amount: 0, currency: 'IRR' },
      difference_amount: { amount: 500000, currency: 'IRR' },
      description: 'mismatch',
      created_at: '2026-12-27T08:00:00Z',
    };
    const pendingProp = {
      id: 'p-1',
      exception_id: exc.id,
      action_type: 'LEDGER_REVERSAL',
      amount: { amount: 500000, currency: 'IRR' },
      reason: 'duplicate posting',
      status: 'PENDING',
      proposed_by: 'ali',
      created_at: '2026-12-27T08:05:00Z',
      entry_id: exc.entry_id,
      approval_id: null,
    };
    const approvedProp = {
      ...pendingProp,
      status: 'APPROVED',
      decided_by: 'sara',
      approval_id: 'a-1',
    };

    let stage = 0;
    get.mockImplementation(async (path: string) => {
      if (path === '/health') return { data: { status: 'ok', service: 'S6-RCN', version: '1.0.0', timestamp: '2026-12-27T10:00:00Z' }, response: ok };
      if (path === '/ready') return { data: { status: 'ready', service: 'S6-RCN', database: 'connected', timestamp: '2026-12-27T10:00:00Z' }, response: ok };
      if (path === '/api/v1/exceptions') return { data: { items: [exc], next_cursor: null, open_count: 1 }, response: ok };
      if (path === '/api/v1/exceptions/{id}/correction-proposals') {
        return { data: { items: stage === 0 ? [] : stage === 1 ? [pendingProp] : [approvedProp], next_cursor: null }, response: ok };
      }
      return { data: { items: [] }, response: ok };
    });

    post.mockImplementation(async (path: string) => {
      if (path === '/api/v1/exceptions/{id}/correction-proposals') {
        stage = 1;
        return { data: pendingProp, response: { ok: true, status: 201, statusText: 'Created' } };
      }
      if (path === '/api/v1/correction-proposals/{id}/approve') {
        stage = 2;
        return { data: approvedProp, response: ok };
      }
      if (path === '/api/v1/approvals/{id}/execute') {
        return { data: { reversal_entry_id: 'rev-1' }, response: { ok: true, status: 201, statusText: 'Created' } };
      }
      return { data: {}, response: ok };
    });

    await renderSignedIn();
    await user.click(await screen.findByRole('button', { name: /^proposals$/i }));
    await user.type(screen.getByLabelText(/proposal reason/i), 'duplicate posting');
    await user.click(screen.getByRole('button', { name: /submit proposal/i }));

    expect(post).toHaveBeenCalledWith('/api/v1/exceptions/{id}/correction-proposals', expect.objectContaining({
      headers: { Authorization: 'Bearer test-operator' },
      params: expect.objectContaining({ path: { id: exc.id } }),
      body: expect.objectContaining({
        action_type: 'LEDGER_REVERSAL',
        amount: { amount: 500000, currency: 'IRR' },
        reason: 'duplicate posting',
      }),
    }));

    expect(await screen.findByRole('button', { name: /^approve$/i })).toBeInTheDocument();
    await user.type(screen.getByLabelText(/decision notes/i), 'verified by second operator');
    await user.click(screen.getByRole('button', { name: /^approve$/i }));

    expect(await screen.findByRole('button', { name: /execute reversal/i })).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /execute reversal/i }));

    expect(post).toHaveBeenCalledWith('/api/v1/approvals/{id}/execute', expect.objectContaining({
      headers: { Authorization: 'Bearer test-operator' },
      params: expect.objectContaining({ path: { id: 'a-1' }, header: expect.objectContaining({ 'Idempotency-Key': expect.any(String) }) }),
    }));
    expect(await screen.findByTestId('workflow-notice')).toHaveTextContent(/RESOLVED/i);
  });

  it('displays 403 problem details when self-approval is rejected', async () => {
    const user = userEvent.setup();
    const exc = {
      id: 'e1111111-1111-1111-1111-111111111111',
      transaction_reference: 'ref-403',
      type: 'AMOUNT_MISMATCH',
      status: 'UNDER_REVIEW',
      version: 2,
      ledger_amount: { amount: 500000, currency: 'IRR' },
      gateway_amount: { amount: 0, currency: 'IRR' },
      difference_amount: { amount: 500000, currency: 'IRR' },
      description: 'mismatch',
      created_at: '2026-12-27T08:00:00Z',
    };
    const pendingProp = {
      id: 'p-403',
      exception_id: exc.id,
      action_type: 'LEDGER_ADJUSTMENT',
      amount: { amount: 500000, currency: 'IRR' },
      reason: 'fee',
      status: 'PENDING',
      proposed_by: 'ali',
      created_at: '2026-12-27T08:05:00Z',
    };
    get.mockImplementation(async (path: string) => {
      if (path === '/health') return { data: { status: 'ok', service: 'S6-RCN', version: '1.0.0', timestamp: '2026-12-27T10:00:00Z' }, response: ok };
      if (path === '/ready') return { data: { status: 'ready', service: 'S6-RCN', database: 'connected', timestamp: '2026-12-27T10:00:00Z' }, response: ok };
      if (path === '/api/v1/exceptions') return { data: { items: [exc], next_cursor: null, open_count: 1 }, response: ok };
      if (path === '/api/v1/exceptions/{id}/correction-proposals') return { data: { items: [pendingProp], next_cursor: null }, response: ok };
      return { data: { items: [] }, response: ok };
    });
    post.mockResolvedValue({
      error: { title: 'Self Approval Not Allowed', status: 403, code: 'FORBIDDEN', detail: 'A correction proposal must be approved by an operator other than its author' },
      response: { ok: false, status: 403, statusText: 'Forbidden' },
    });

    await renderSignedIn();
    await user.click(await screen.findByRole('button', { name: /^proposals$/i }));
    await user.type(screen.getByLabelText(/decision notes/i), 'trying self-approve');
    await user.click(await screen.findByRole('button', { name: /^approve$/i }));

    expect(await screen.findByRole('alert')).toHaveTextContent(/other than its author/i);
  });
});
