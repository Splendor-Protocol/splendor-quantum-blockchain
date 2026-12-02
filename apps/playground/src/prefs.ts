/**
 * Playground UI preferences persisted in localStorage.
 * Stable-first by default: beta widgets, blocks and templates stay hidden until opted in.
 */

export const SHOW_BETA_KEY = 'sqc-playground-show-beta';

/** Project templates that rely on beta widgets/blocks (NFT, forms, contract kits). */
export const BETA_TEMPLATE_IDS = new Set(['nft-drop', 'nft-membership', 'contract-app']);

export function readShowBeta(): boolean {
  try {
    return localStorage.getItem(SHOW_BETA_KEY) === '1';
  } catch {
    return false;
  }
}

export function writeShowBeta(on: boolean): void {
  try {
    if (on) localStorage.setItem(SHOW_BETA_KEY, '1');
    else localStorage.removeItem(SHOW_BETA_KEY);
  } catch {
    /* storage blocked: in-memory toggle still works for the session */
  }
}
