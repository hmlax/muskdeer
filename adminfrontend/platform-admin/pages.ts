import type { ComponentType } from 'react';

export const pageModules = import.meta.glob<{ default: ComponentType }>([
  '../src/pages/app/**/*.tsx',
  // Component tests live beside pages; they are never routes.
  '!../src/pages/app/**/*.test.tsx',
  '!../src/pages/app/muskdeer/{instances,accounts,orders,cancellations,synthetic,snapshot,account-bindings}/**',
]);
