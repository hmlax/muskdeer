import { describe, expect, it } from 'vitest';
import type { MuskdeerInstanceParameters } from '@/api/generated/admin/v1';
import { longGridImplementation, makerFractionPattern, selectedParameters, withStoredParameters } from './instance-parameters';

describe('strategy template parameter selection', () => {
  const input: MuskdeerInstanceParameters = {
    execution: { leverage: 10 },
    grid: { lowerPrice: '90', upperPrice: '110', perOrderNotional: '100' },
    longGrid: { spacingFraction: '0.01', stopLossFraction: '0.005', orderNotional: '100', maximumPositionNotional: '100', openOnStart: true, haltAfterStopLoss: true },
    washTrade: { developmentOnly: true },
  };
  it('keeps long-only entry/stop values and excludes other algorithms', () => {
    expect(selectedParameters('grid', input, longGridImplementation)).toEqual({ execution: { leverage: 10 }, longGrid: input.longGrid });
  });
  it('keeps the long grid stop-loss switch as chosen and always opens on start', () => {
    const continuing = { ...input, longGrid: { ...input.longGrid, openOnStart: false, haltAfterStopLoss: false } };
    expect(selectedParameters('grid', continuing, longGridImplementation).longGrid).toEqual({ ...input.longGrid, openOnStart: true, haltAfterStopLoss: false });
    const unset = { ...input, longGrid: { ...input.longGrid, haltAfterStopLoss: undefined } };
    expect(selectedParameters('grid', unset, longGridImplementation).longGrid?.haltAfterStopLoss).toBe(false);
  });
  it('switches back to the fixed grid without leaking long-only defaults', () => {
    expect(selectedParameters('grid', input, 'price_grid_v1')).toEqual({ execution: { leverage: 10 }, grid: input.grid });
  });
});

describe('withStoredParameters', () => {
  it('keeps stored values the form does not show and takes every edited one', () => {
    const stored: MuskdeerInstanceParameters = {
      execution: { pollIntervalMs: 200, operationTimeoutMs: 2000, leaseTtlMs: 10000, leverage: 10 },
      washTrade: { developmentOnly: true, mode: 'agg_trade', intervalMs: 0, quantity: '0.01', quantityFraction: '0.1', runId: 'run-1', maximumEvents: 3, maximumNotional: '5' },
    };
    const merged = withStoredParameters(stored, { execution: { pollIntervalMs: 300, leverage: 5 }, washTrade: { quantity: '0.02', mode: 'agg_trade' } });
    expect(selectedParameters('wash_trade', merged)).toEqual({
      execution: { pollIntervalMs: 300, operationTimeoutMs: 2000, leaseTtlMs: 10000, leverage: 5 },
      washTrade: { developmentOnly: true, mode: 'agg_trade', intervalMs: 0, quantity: '0.02', quantityFraction: '0.1', runId: 'run-1', maximumEvents: 3, maximumNotional: '5' },
    });
  });
  it('leaves a new instance as entered', () => {
    const entered: MuskdeerInstanceParameters = { execution: { leverage: 10 }, marketMaker: { depth: 20 } };
    expect(withStoredParameters(undefined, entered)).toBe(entered);
  });
});

describe('makerFractionPattern', () => {
  it('accepts positive fractions up to one with at most 18 decimals', () => {
    for (const value of ['0.05', '0.1', '0.5', '1', '1.0', '0.000000000000000001']) expect(makerFractionPattern.test(value), value).toBe(true);
  });
  it('rejects zero, values above one, signs, exponents and excess precision', () => {
    for (const value of ['0', '0.0', '1.5', '1.01', '2', '-0.1', '.5', '1e-1', '0.0000000000000000001', ' 0.1', '']) expect(makerFractionPattern.test(value), value).toBe(false);
  });
});
