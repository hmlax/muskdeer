import type { MuskdeerInstanceParameters } from '@/api/generated/admin/v1';

export const longGridImplementation = 'long_grid_v1';

// Maker quantity and replacement fractions: above 0, at most 1, up to 18 decimals, as the Console validates.
export const makerFractionPattern = /^(0\.(?=\d*[1-9])\d{1,18}|1(\.0{1,18})?)$/;
export const makerMaximumDepth = 20;

// An edit keeps every stored value the form does not show (the WashTrade run
// and quotas, for example): the form returns only its own fields, and a running
// instance applies an edit live only when those fixed values are unchanged.
export function withStoredParameters(stored: MuskdeerInstanceParameters | undefined, edited: MuskdeerInstanceParameters): MuskdeerInstanceParameters {
  if (!stored) return edited;
  return {
    ...edited,
    execution: { ...stored.execution, ...edited.execution },
    marketMaker: { ...stored.marketMaker, ...edited.marketMaker },
    grid: { ...stored.grid, ...edited.grid },
    longGrid: { ...stored.longGrid, ...edited.longGrid },
    washTrade: { ...stored.washTrade, ...edited.washTrade },
  };
}

// Template selection sends exactly one concrete algorithm with full parameters.
export function selectedParameters(kind: string, parameters: MuskdeerInstanceParameters, implementation?: string): MuskdeerInstanceParameters {
  const execution = parameters.execution;
  if (kind === 'market_maker') return { execution, marketMaker: parameters.marketMaker };
  if (kind === 'grid' && implementation === longGridImplementation) {
    // Every long grid opens on start; stopping after a stop loss is the merchant's choice.
    return { execution, longGrid: { ...parameters.longGrid, openOnStart: true, haltAfterStopLoss: !!parameters.longGrid?.haltAfterStopLoss } };
  }
  if (kind === 'grid') return { execution, grid: parameters.grid };
  if (kind === 'wash_trade') return { execution, washTrade: { ...parameters.washTrade, developmentOnly: true } };
  throw new Error('Unknown strategy type');
}
