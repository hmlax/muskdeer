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
vi.mock('@/core/access', () => ({ useAccess: () => ({ hasAccessByCodes: () => true }) }));
vi.mock('../components/MakerCheckDrawer', () => ({ default: () => null }));
// The table itself is out of scope: render the real action column for one running row.
vi.mock('../components/ResourceTable', () => ({
  default: ({ columns }: { columns: ProColumns<MuskdeerInstance>[] }) => {
    const actions = columns.find((column) => column.valueType === 'option');
    const render = actions?.render as ((dom: unknown, row: MuskdeerInstance) => React.ReactNode) | undefined;
    return <div data-testid="row">{render?.(null, running)}</div>;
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
const openDetails = async () => {
  await act(async () => {
 root.render(<App><Instances /></App>); 
});
  await act(async () => {
 button('instanceDetails')?.click(); 
});
  await flush();
};

it('edits and saves the maker parameters of a running maker directly in the details drawer', async () => {
  const saved = { ...running, controlVersion: 11, parameters: { ...running.parameters, marketMaker: { ...running.parameters?.marketMaker, quantityFraction: '0.05' } } };
  api.get.mockResolvedValueOnce(running).mockResolvedValueOnce(saved);
  await openDetails();
  const fraction = input('makerParameters_quantityFraction');
  expect(fraction, 'maker multiple is an input in the details drawer').toBeTruthy();
  expect(fraction?.disabled).toBe(false);
  expect(fraction?.value).toBe('0.1');
  expect(button('save')?.disabled, 'nothing to save before a change').toBe(true);
  // Execution settings need a stopped instance, so a running maker offers no full edit.
  expect(button('editAll')).toBeUndefined();
  expect(button('edit')).toBeUndefined();

  await type(fraction as HTMLInputElement, '0.05');
  await flush();
  expect(button('save')?.disabled).toBe(false);
  await act(async () => {
 button('save')?.click(); 
});
  await flush();

  expect(api.save).toHaveBeenCalledTimes(1);
  expect(api.save).toHaveBeenCalledWith({
    current: running,
    draft: { parameters: {
      execution: running.parameters?.execution,
      marketMaker: { depth: 20, quantityFraction: '0.05', replacementFraction: '0.1', bridgeSlots: 1 },
    } },
  });
  expect(api.get).toHaveBeenCalledTimes(2);
  expect(input('makerParameters_quantityFraction')?.value).toBe('0.05');
  expect(document.body.textContent).toContain('11');
});

it('rejects a maker multiple above one without saving', async () => {
  await openDetails();
  await type(input('makerParameters_quantityFraction') as HTMLInputElement, '1.5');
  await act(async () => {
 button('save')?.click(); 
});
  await flush();
  expect(api.save).not.toHaveBeenCalled();
  expect(document.body.textContent).toContain('makerFractionRange');
});

it('keeps other running strategies read-only until stopped', async () => {
  api.get.mockResolvedValue({ ...running, strategyType: 'grid', parameters: { execution: running.parameters?.execution, grid: { gridCount: 10 } } });
  await openDetails();
  expect(input('makerParameters_quantityFraction')).toBeNull();
  expect(button('save')).toBeUndefined();
  expect(button('edit')?.disabled).toBe(true);
});
