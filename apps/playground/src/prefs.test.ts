import { beforeEach, describe, expect, it } from 'vitest';
import { BETA_TEMPLATE_IDS, SHOW_BETA_KEY, readShowBeta, writeShowBeta } from './prefs';

describe('prefs', () => {
  beforeEach(() => localStorage.clear());

  it('defaults Show beta to off', () => {
    expect(readShowBeta()).toBe(false);
  });

  it('persists Show beta', () => {
    writeShowBeta(true);
    expect(localStorage.getItem(SHOW_BETA_KEY)).toBe('1');
    expect(readShowBeta()).toBe(true);
    writeShowBeta(false);
    expect(localStorage.getItem(SHOW_BETA_KEY)).toBeNull();
    expect(readShowBeta()).toBe(false);
  });

  it('lists beta-heavy templates', () => {
    expect(BETA_TEMPLATE_IDS.has('nft-drop')).toBe(true);
    expect(BETA_TEMPLATE_IDS.has('nft-membership')).toBe(true);
    expect(BETA_TEMPLATE_IDS.has('contract-app')).toBe(true);
    expect(BETA_TEMPLATE_IDS.has('wallet-dashboard')).toBe(false);
  });
});
