import { act, renderHook, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { beforeEach, describe, expect, it } from 'vitest';
import { BETA_TEMPLATE_IDS, SHOW_BETA_KEY } from '../prefs';
import { RegistryProvider, useRegistry } from './index';

function wrap(showBeta?: boolean) {
  return function Wrapper({ children }: { children: ReactNode }) {
    return <RegistryProvider initialShowBeta={showBeta}>{children}</RegistryProvider>;
  };
}

describe('RegistryProvider stable-first', () => {
  beforeEach(() => localStorage.clear());

  it('hides beta catalog entries and templates by default', async () => {
    const { result } = renderHook(() => useRegistry(), { wrapper: wrap(false) });
    await waitFor(() => expect(result.current.catalog.length).toBeGreaterThan(0));
    expect(result.current.showBeta).toBe(false);
    expect(result.current.catalog.every((e) => e.status === 'stable')).toBe(true);
    expect(result.current.catalog.some((e) => e.status !== 'stable')).toBe(false);
    expect(result.current.all.some((e) => e.status !== 'stable')).toBe(true);
    for (const id of BETA_TEMPLATE_IDS) {
      expect(result.current.templates.find((t) => t.id === id)).toBeUndefined();
    }
    expect(result.current.templates.some((t) => t.id === 'wallet-dashboard')).toBe(true);
    expect(result.current.templates.some((t) => t.id === 'token-project')).toBe(true);
  });

  it('reveals beta entries when Show beta is on and persists the preference', async () => {
    const { result } = renderHook(() => useRegistry(), { wrapper: wrap(false) });
    await waitFor(() => expect(result.current.catalog.length).toBeGreaterThan(0));
    const stableCount = result.current.catalog.length;
    act(() => result.current.setShowBeta(true));
    expect(result.current.showBeta).toBe(true);
    expect(localStorage.getItem(SHOW_BETA_KEY)).toBe('1');
    expect(result.current.catalog.length).toBeGreaterThan(stableCount);
    expect(result.current.catalog.some((e) => e.status === 'beta')).toBe(true);
    expect(result.current.templates.some((t) => t.id === 'nft-drop')).toBe(true);
  });
});
