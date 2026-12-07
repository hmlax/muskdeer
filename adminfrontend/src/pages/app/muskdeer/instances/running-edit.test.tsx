import { act } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from 'antd';
import type { ProColumns } from '@ant-design/pro-components';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import type { MuskdeerInstance } from '@/api/generated/admin/v1';

const running: MuskdeerInstance = {
  id: 1, instanceKey: 'venue/SOLUSDT', strategyType: 'market_maker', implementation: 'depth_maker_v1', symbol: 'SOLUSDT',
  accountId: 'acct-sol', accountLeverage: 10, accountEnabled: true, templateId: 1, templateRevision: 1, marketDataSource: 'binance',
  revision: 2, controlVersion: 10, desiredRunning: true, restartRequired: false, instrumentId: 1,
  parameters: {
    execution: { pollIntervalMs: 200, operationTimeoutMs: 2000, leaseTtlMs: 10000, leverage: 10 },
    marketMaker: { depth: 20, quantityFraction: '0.1', replacementFraction: '0.1', bridgeSlots: 1 },
  },
};

const api = vi.hoisted(() => ({
  get: vi.fn(),
  save: vi.fn(),
}));

vi.mock('@/api/hooks/muskdeer', () => ({
  getMuskdeerInstance: api.get,
  saveMuskdeerInstance: api.save,
  startMuskdeerInstance: vi.fn(),
  stopMuskdeerInstance: vi.fn(),
  cancelMuskdeerOrders: vi.fn(),
  useMuskdeerWrite: (write: (input: unknown) => Promise<unknown>) => ({
    mutateAsync: write,
    isPending: false,
    variables: undefined,
  }),
  muskdeerReaders: {
    instances: vi.fn(async () => ({ items: [running], total: 1 })),
    templates: vi.fn(async () => ({ items: [{ id: 1, name: 'maker', strategyType: 'market_maker', implementation: 'depth_maker_v1', revision: 1 }] })),
    accounts: vi.fn(async () => ({ items: [{ accountId: 'acct-sol', symbol: 'SOLUSDT', leverage: 10 }] })),
    instruments: vi.fn(async () => ({ items: [{ id: 1, symbol: 'SOLUSDT' }] })),
  },
}));
// The table row the mocked list shows; defaults to the running maker.
const row = vi.hoisted(() => ({ current: undefined as MuskdeerInstance | undefined }));
// Codes the signed-in user holds; each test starts with full instance access.
const granted = vi.hoisted(() => new Set<string>());
vi.mock('@/core/access', () => ({ useAccess: () => ({ hasAccessByCodes: (codes: string[]) => codes.some((code) => granted.has(code)) }) }));
vi.mock('../components/MakerCheckDrawer', () => ({ default: () => null }));
// The table itself is out of scope: render the real action column for one running row.
vi.mock('../components/ResourceTable', () => ({
  default: ({ columns }: { columns: ProColumns<MuskdeerInstance>[] }) => {
    const actions = columns.find((column) => column.valueType === 'option');
    const render = actions?.render as ((dom: unknown, row: MuskdeerInstance) => React.ReactNode) | undefined;
    return <div data-testid="row">{render?.(null, row.current ?? running)}</div>;
  },
}));

const { default: Instances } = await import('./index');

const flush = async () => {
  for (let i = 0; i < 10; i += 1) {
    await act(async () => {
 await new Promise((resolve) => setTimeout(resolve, 0)); 
});
  }
};
const button = (label: string) => [...document.querySelectorAll('button')].find((node) => node.textContent?.replace(/\s/g, '') === label);
const input = (id: string) => document.getElementById(id) as HTMLInputElement | null;

let container: HTMLDivElement;
let root: ReturnType<typeof createRoot>;

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
  window.matchMedia ??= ((query: string) => ({
    matches: false, media: query, onchange: null, addListener: vi.fn(), removeListener: vi.fn(),
    addEventListener: vi.fn(), removeEventListener: vi.fn(), dispatchEvent: () => false,
  })) as typeof window.matchMedia;
  row.current = undefined;
  granted.clear();
  ['view', 'update', 'start', 'stop', 'cancel', 'create'].forEach((action) => granted.add(`muskdeer:instance:${action}`));
  api.get.mockResolvedValue(running);
  api.save.mockResolvedValue({});
  container = document.createElement('div');
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(async () => {
  await act(async () => {
 root.unmount(); 
});
  container.remove();
  document.body.innerHTML = '';
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

const type = async (element: HTMLInputElement, value: string) => {
  const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set;
  await act(async () => {
    setter?.call(element, value);
    element.dispatchEvent(new Event('input', { bubbles: true }));
  });
};
const render = async () => {
  await act(async () => {
 root.render(<App><Instances /></App>); 
});
};
const click = async (label: string) => {
  await act(async () => {
 button(label)?.click(); 
});
  await flush();
};

it('keeps the details drawer read-only even for users who may edit', async () => {
  await render();
  await click('instanceDetails');
  expect(document.body.textContent).toContain('readOnlyParametersNotice');
  expect(document.querySelector('.ant-drawer input')).toBeNull();
  expect(button('save')).toBeUndefined();
  // Only the row's own edit action remains; the drawer offers none.
  expect(document.querySelectorAll('.ant-drawer button').length).toBeGreaterThan(0);
  expect([...document.querySelectorAll('.ant-drawer button')].map((node) => node.textContent?.replace(/\s/g, ''))).not.toContain('edit');
});

it('edits and saves the maker and execution parameters of a running maker from the separate edit action', async () => {
  // The account leverage differs from the stored snapshot: a live edit keeps the snapshot.
  const levered = { ...running, accountLeverage: 5 };
  row.current = levered;
  api.get.mockResolvedValue(levered);
  await render();
  expect(button('edit')?.disabled).toBe(false);
  await click('edit');
  expect(api.get).toHaveBeenCalledWith(1);
  const fraction = input('parameters_marketMaker_quantityFraction');
  expect(fraction, 'maker multiple is editable').toBeTruthy();
  expect(fraction?.disabled).toBe(false);
  const poll = input('parameters_execution_pollIntervalMs');
  expect(poll?.disabled, 'execution timing is editable while running').toBe(false);

  await type(fraction as HTMLInputElement, '0.05');
  await type(poll as HTMLInputElement, '300');
  await click('save');

  expect(api.save).toHaveBeenCalledTimes(1);
  expect(api.save.mock.calls[0][0]).toMatchObject({
    current: levered,
    draft: { parameters: {
      execution: { pollIntervalMs: 300, operationTimeoutMs: 2000, leaseTtlMs: 10000, leverage: 10 },
      marketMaker: { depth: 20, quantityFraction: '0.05', replacementFraction: '0.1', bridgeSlots: 1 },
    } },
  });
});

it('rejects a maker multiple above one without saving', async () => {
  await render();
  await click('edit');
  await type(input('parameters_marketMaker_quantityFraction') as HTMLInputElement, '1.5');
  await click('save');
  expect(api.save).not.toHaveBeenCalled();
  expect(document.body.textContent).toContain('makerFractionRange');
});

it('lets a view-only user open details but not edit', async () => {
  granted.clear();
  granted.add('muskdeer:instance:view');
  await render();
  expect(button('instanceDetails')).toBeTruthy();
  expect(button('edit')).toBeUndefined();
});

it('edits a running WashTrade live, keeping its mode, run and quotas', async () => {
  const wash: MuskdeerInstance = {
    ...running, id: 2, instanceKey: 'wash/SOLUSDT', strategyType: 'wash_trade', implementation: 'wash_trade_v1',
    parameters: {
      execution: running.parameters?.execution,
      washTrade: { developmentOnly: true, mode: 'agg_trade', intervalMs: 0, quantity: '0.01', quantityFraction: '0.1', runId: 'run-1', maximumEvents: 0, maximumNotional: '0' },
    },
  };
  row.current = wash;
  api.get.mockResolvedValue(wash);
  await render();
  expect(button('edit')?.disabled).toBe(false);
  await click('edit');
  expect(input('parameters_washTrade_mode')?.disabled, 'the mode needs a stopped instance').toBe(true);
  await type(input('parameters_washTrade_quantity') as HTMLInputElement, '0.02');
  await click('save');
  expect(api.save).toHaveBeenCalledTimes(1);
  expect(api.save.mock.calls[0][0]).toMatchObject({
    draft: { parameters: {
      execution: running.parameters?.execution,
      washTrade: { developmentOnly: true, mode: 'agg_trade', intervalMs: 0, quantity: '0.02', quantityFraction: '0.1', runId: 'run-1', maximumEvents: 0, maximumNotional: '0' },
    } },
  });
});

it('opens a running grid for editing', async () => {
  const grid = { ...running, strategyType: 'grid', parameters: { execution: running.parameters?.execution, grid: { gridCount: 10 } } };
  row.current = grid;
  api.get.mockResolvedValue(grid);
  await render();
  expect(button('edit')?.disabled).toBe(false);
});
