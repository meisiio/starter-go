import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import App from './App';
import { api } from './api/client';

// The page talks to the backend only through the generated client, so we replace it.
vi.mock('./api/client', () => ({
  api: { GET: vi.fn(), POST: vi.fn() },
}));

const get = api.GET as unknown as ReturnType<typeof vi.fn>;
const post = api.POST as unknown as ReturnType<typeof vi.fn>;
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

const emptyList = { data: { items: [], next_cursor: null }, response: ok };

describe('App (component tests)', () => {
  beforeEach(() => {
    get.mockReset();
    post.mockReset();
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

    render(<App />);

    expect(await screen.findByText('f1111111-1111-1111-1111-111111111111')).toBeInTheDocument();
    expect(screen.getByText('AMOUNT_MISMATCH')).toBeInTheDocument();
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

    render(<App />);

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

    render(<App />);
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

    render(<App />);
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

    render(<App />);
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

    render(<App />);
    await user.click(await screen.findByRole('button', { name: /run reconciliation/i }));

    const card = await screen.findByTestId('run-status-card');
    expect(card).toHaveTextContent('PARTIAL');
    expect(screen.getByTestId('run-status-badge')).toHaveTextContent('PARTIAL');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });
});
