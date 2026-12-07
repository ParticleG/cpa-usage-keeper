// @vitest-environment happy-dom

import { act, createRef, StrictMode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '@/i18n';
import type { BillingAccount, BillingBill, BillingExclusionCandidates } from '@/lib/billing';
import type * as API from '@/lib/api';

const api = vi.hoisted(() => ({
  fetchBillingAccounts: vi.fn(), fetchBillingBills: vi.fn(), fetchBillingExclusionCandidates: vi.fn(),
  saveBillingBill: vi.fn(), deleteBillingBill: vi.fn(),
}));
vi.mock('@/lib/api', async (importOriginal) => ({ ...await importOriginal<typeof API>(), ...api }));
import { BillingPage } from '../BillingPage';

const accounts: BillingAccount[] = ['A', 'B'].map((label) => ({
  auth_index: `account-${label}`, name: `Account ${label}`, alias: '', plan: 'Pro', active_start: '2026-07-01T00:00:01Z', active_until: '2026-08-01T00:00:01Z',
}));
const saved: BillingBill = {
  id: 1, auth_index: accounts[0].auth_index, account: accounts[0].name, alias: '', plan: 'Pro', cycle: 1,
  window_start: '2026-07-01T00:00:01Z', window_end: '2026-08-01T00:00:01Z', calculated_at: '2026-08-02T00:00:02Z',
  fee_cents: 101, fee_note: 'Saved fee note', events: 2, total_cost_usd: 3,
  members: [
    { api_key_id: 1, name: 'Participant A', requests: 1, success: 1, failure: 0, total_tokens: 10, input_tokens: 6, output_tokens: 4, reasoning_tokens: 1, cache_read_tokens: 2, cost_usd: 2, share: 2 / 3, amount_cents: 67 },
    { api_key_id: 2, name: 'Participant B', requests: 1, success: 0, failure: 1, total_tokens: 5, input_tokens: 3, output_tokens: 2, reasoning_tokens: 0, cache_read_tokens: 1, cost_usd: 1, share: 1 / 3, amount_cents: 34 },
  ],
};

const exclusionCandidate = (id: number) => ({
  id, timestamp: '2026-08-15T00:00:01Z', model: `model-${id}`, failed: id === 32, total_tokens: 123, cost_usd: null,
});

function button(label: string, scope: ParentNode = document): HTMLButtonElement {
  const result = Array.from(scope.querySelectorAll<HTMLButtonElement>('button')).find((node) => node.textContent?.trim() === label);
  if (!result) throw new Error(`Missing button ${label}`);
  return result;
}

function changeInput(input: HTMLInputElement, value: string) {
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')!.set!.call(input, value);
  input.dispatchEvent(new Event('input', { bubbles: true }));
}

async function chooseAccount(name: string) {
  await act(async () => document.querySelector<HTMLButtonElement>('button[aria-haspopup="listbox"]')!.click());
  const option = Array.from(document.querySelectorAll<HTMLButtonElement>('[role="option"]')).find((node) => node.textContent?.includes(name));
  if (!option) throw new Error(`Missing account ${name}`);
  await act(async () => option.click());
}

describe('BillingPage snapshot lifecycle', () => {
  let root: Root;
  let container: HTMLDivElement;
  const refreshRef = createRef<(() => Promise<void>) | null>();
  const download = vi.fn();
  const render = async (active = true) => {
    await act(async () => root.render(<StrictMode><BillingPage active={active} refreshRef={refreshRef} onDownload={download} /></StrictMode>));
  };

  beforeEach(async () => {
    globalThis.IS_REACT_ACT_ENVIRONMENT = true;
    await i18n.changeLanguage('en');
    Object.values(api).forEach((mock) => mock.mockReset());
    download.mockReset();
    api.fetchBillingAccounts.mockResolvedValue({ accounts });
    api.fetchBillingBills.mockResolvedValue({ bills: [saved] });
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(async () => {
    await act(async () => root.unmount());
    container.remove();
    vi.restoreAllMocks();
  });

  it('retains the snapshot on failed recalculation and replaces it only after successful save', async () => {
    await render();
    expect(container.querySelector('table')?.textContent).toContain('CNY 0.67');
    const failedSave = Promise.withResolvers<BillingBill>();
    api.saveBillingBill.mockReturnValueOnce(failedSave.promise);
    await act(async () => container.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })));
    await act(async () => button('Recalculate and save', document.querySelector('[role="dialog"]')!).click());
    expect(container.querySelector<HTMLButtonElement>('button[aria-haspopup="listbox"]')!.disabled).toBe(true);
    expect(container.querySelector('table')?.textContent).toContain('CNY 0.67');
    await act(async () => failedSave.reject(new Error('Missing model pricing')));
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('Missing model pricing');
    expect(container.querySelector('table')?.textContent).toContain('CNY 0.67');

    const successfulSave = Promise.withResolvers<BillingBill>();
    api.saveBillingBill.mockReturnValueOnce(successfulSave.promise);
    await act(async () => container.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true })));
    await act(async () => button('Recalculate and save', document.querySelector('[role="dialog"]')!).click());
    expect(container.querySelector('table')?.textContent).toContain('CNY 0.67');
    await act(async () => successfulSave.resolve({ ...saved, members: saved.members.map((member, index) => ({ ...member, amount_cents: index === 0 ? 50 : 51 })) }));
    expect(container.querySelector('table')?.textContent).toContain('CNY 0.50');
    expect(container.querySelector('table')?.textContent).not.toContain('CNY 0.67');
  });

  it('saves selections across pages, restores them when reopening the history, and sends an explicit clear on recalculation', async () => {
    api.fetchBillingExclusionCandidates.mockImplementation((_scope, afterId) => Promise.resolve(afterId === 12
      ? { events: [exclusionCandidate(31), exclusionCandidate(32)] }
      : { events: [exclusionCandidate(11), exclusionCandidate(12)], next_cursor: 12 }));
    const cycle2 = {
      ...saved, id: 2, cycle: 2, window_start: saved.window_end, window_end: '2026-09-01T00:00:01Z',
      excluded_event_ids: [11, 12, 32], members: [{ ...saved.members[0], amount_cents: 101 }],
    };
    api.saveBillingBill.mockResolvedValueOnce(cycle2);
    await render();
    await act(async () => button('New billing period', container.querySelector('form')!).click());
    expect(api.fetchBillingExclusionCandidates).not.toHaveBeenCalled();

    const click = async (label: string, scope: ParentNode = container) => act(async () => button(label, scope).click());
    const checkbox = (id: number) => container.querySelector<HTMLInputElement>(`input[aria-label="Exclude request #${id}"]`)!;
    await click('Review unusual requests');
    expect(api.fetchBillingExclusionCandidates).toHaveBeenLastCalledWith(
      expect.objectContaining({ auth_index: 'account-A', cycle: 2, window_start: '2026-08-01T00:00:01Z' }), undefined, expect.any(AbortSignal),
    );
    await click('Select this page');
    await click('Next page');
    expect(api.fetchBillingExclusionCandidates).toHaveBeenLastCalledWith(expect.objectContaining({ cycle: 2 }), 12, expect.any(AbortSignal));
    await click('Select this page');
    expect(container.textContent).toContain('Selected: 4 · Saved for this cycle: 0');
    await click('Clear this page');
    expect(container.textContent).toContain('Selected: 2 · Saved for this cycle: 0');
    expect(checkbox(31).checked).toBe(false);
    await act(async () => checkbox(32).click());
    await click('Previous page');
    expect(checkbox(11).checked).toBe(true);
    expect(checkbox(12).checked).toBe(true);

    await click('Calculate and save');
    expect(api.saveBillingBill).toHaveBeenLastCalledWith(expect.objectContaining({ cycle: 2, excluded_event_ids: [11, 12, 32] }));
    expect(container.textContent).toContain('Selected: 3 · Saved for this cycle: 3');
    expect(container.querySelector('table')?.textContent).not.toContain('Participant B');

    const openCycle = async (cycle: number) => act(async () => {
      Array.from(container.querySelectorAll<HTMLButtonElement>('ul button')).find((node) => node.querySelector('strong')?.textContent === `Cycle ${cycle}`)!.click();
    });
    await openCycle(1);
    expect(container.textContent).toContain('Selected: 0 · Saved for this cycle: 0');
    await openCycle(2);
    await click('Review unusual requests');
    expect(checkbox(11).checked).toBe(true);
    expect(checkbox(12).checked).toBe(true);
    await click('Next page');
    expect(checkbox(31).checked).toBe(false);
    expect(checkbox(32).checked).toBe(true);

    await click('Clear all selections');
    expect(container.textContent).toContain('Selected: 0 · Saved for this cycle: 3');
    const recalculated = Promise.withResolvers<BillingBill>();
    api.saveBillingBill.mockReturnValueOnce(recalculated.promise);
    await click('Recalculate and save');
    await click('Recalculate and save', document.querySelector('[role="dialog"]')!);
    expect(api.saveBillingBill).toHaveBeenLastCalledWith(expect.objectContaining({ cycle: 2, excluded_event_ids: [] }));
    expect(container.textContent).not.toContain('Participant B');
    await act(async () => recalculated.resolve({ ...cycle2, excluded_event_ids: undefined, members: saved.members }));
    expect(container.textContent).toContain('Selected: 0 · Saved for this cycle: 0');
    expect(container.querySelector('table')?.textContent).toContain('Participant B');
  });

  it('discards stale candidates and selections when dates or the cycle change, and exposes a load failure', async () => {
    const late = Promise.withResolvers<BillingExclusionCandidates>();
    api.fetchBillingExclusionCandidates
      .mockResolvedValueOnce({ events: [exclusionCandidate(11)], next_cursor: 11 })
      .mockReturnValueOnce(late.promise)
      .mockRejectedValueOnce(new Error('Connection failed'))
      .mockResolvedValueOnce({ events: [exclusionCandidate(31)] });
    await render();
    const click = async (label: string) => act(async () => button(label, container).click());
    await click('Review unusual requests');
    await click('Select this page');
    await click('Next page');
    const end = container.querySelectorAll<HTMLInputElement>('input[type="datetime-local"]')[1];
    await act(async () => changeInput(end, '2026-08-18T01:02:03'));
    expect(container.textContent).toContain('Selected: 0 · Saved for this cycle: 0');
    expect(api.fetchBillingExclusionCandidates.mock.calls[1][2].aborted).toBe(true);
    await act(async () => late.resolve({ events: [exclusionCandidate(12)] }));
    expect(container.textContent).not.toContain('model-12');
    await click('Review unusual requests');
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('Could not load requests for exclusion: Connection failed');

    await act(async () => button('New billing period', container.querySelector('form')!).click());
    await click('Review unusual requests');
    await click('Select this page');
    expect(container.textContent).toContain('Selected: 1 · Saved for this cycle: 0');
    const cycle = container.querySelector<HTMLInputElement>('input[type="number"]')!;
    await act(async () => changeInput(cycle, '7'));
    api.saveBillingBill.mockResolvedValueOnce({ ...saved, id: 7, cycle: 7 });
    await click('Calculate and save');
    expect(api.saveBillingBill).toHaveBeenLastCalledWith(expect.objectContaining({ cycle: 7 }));
    expect(api.saveBillingBill.mock.calls[0][0]).not.toHaveProperty('excluded_event_ids');
  });

  it('keeps an account snapshot when a late response belongs to another account and when changing tabs', async () => {
    await render();
    const otherAccount = Promise.withResolvers<{ bills: BillingBill[] }>();
    api.fetchBillingBills.mockReturnValueOnce(otherAccount.promise);
    await chooseAccount('Account B');
    expect(container.querySelector('table')).toBeNull();
    await chooseAccount('Account A');
    expect(container.querySelector('table')?.textContent).toContain('CNY 0.67');
    await act(async () => otherAccount.resolve({ bills: [{ ...saved, id: 2, auth_index: accounts[1].auth_index, account: accounts[1].name, cycle: 7, members: [{ ...saved.members[0], name: 'Other account participant', amount_cents: 101 }] }] }));
    expect(container.querySelector('table')?.textContent).not.toContain('Other account participant');
    await render(false);
    await render(true);
    expect(container.querySelector('table')?.textContent).toContain('CNY 0.67');
    await chooseAccount('Account B');
    expect(container.querySelector('table')?.textContent).toContain('Other account participant');
    expect(container.querySelector<HTMLInputElement>('input[type="number"]')?.value).toBe('7');
  });

  it('refreshes the list without silently replacing the selected snapshot and retains it on refresh failure', async () => {
    await render();
    api.fetchBillingBills.mockResolvedValue({ bills: [{ ...saved, fee_note: 'Changed in another session', members: [] }] });
    await act(async () => refreshRef.current?.());
    expect(container.querySelector('table')?.textContent).toContain('Participant A');
    expect(container.textContent).toContain('Saved fee note');
    expect(container.textContent).not.toContain('Changed in another session');
    api.fetchBillingBills.mockRejectedValue(new Error('Connection failed'));
    await act(async () => refreshRef.current?.());
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('Connection failed');
    expect(container.querySelector('table')?.textContent).toContain('Participant A');
    await act(async () => button('Export snapshot CSV').click());
    const [blob] = download.mock.calls[0] as [Blob, string];
    expect(await blob.text()).toContain('Saved fee note');
    expect(await blob.text()).not.toContain('Changed in another session');
  });

  it('confirms deletion of a linked credential bill, preserves it on failure, and removes it from the selected account on success', async () => {
    api.fetchBillingBills.mockResolvedValue({ bills: [{ ...saved, auth_index: 'replaced-credential' }] });
    await render();
    api.deleteBillingBill.mockRejectedValue(new Error('Delete rejected'));
    await act(async () => button('Delete').click());
    await act(async () => button('Cancel', document.querySelector('[role="dialog"]')!).click());
    expect(container.querySelector('table')?.textContent).toContain('Participant A');
    await act(async () => button('Delete', container).click());
    await act(async () => button('Delete', document.querySelector('[role="dialog"]')!).click());
    expect(container.querySelector('[role="alert"]')?.textContent).toBe('Delete rejected');
    expect(container.querySelector('table')?.textContent).toContain('Participant A');
    expect(api.deleteBillingBill).toHaveBeenCalledWith(saved.id);
    api.deleteBillingBill.mockResolvedValue(undefined);
    await act(async () => button('Delete', container).click());
    await act(async () => button('Delete', document.querySelector('[role="dialog"]')!).click());
    expect(container.textContent).toContain(i18n.t('billing.deleted'));
    expect(container.querySelector('table')).toBeNull();
  });
});
