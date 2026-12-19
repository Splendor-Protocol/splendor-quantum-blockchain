import { afterEach, describe, expect, it, vi } from 'vitest';
import { MIN_FEE, SplendorPQBridge, CHAIN_ID, resetWasmLoader } from '../index.js';
import { WasmSession } from '../wallet/wasm-session.js';
import golden from '../../testdata/golden-vectors.json';

const GOLDEN_SEED = golden.seedHex;
const GOLDEN_ADDRESS = golden.address;
const originalFetch = globalThis.fetch;
const wallets: SplendorPQBridge[] = [];

afterEach(() => {
  globalThis.fetch = originalFetch;
  vi.restoreAllMocks();
  for (const w of wallets) {
    try {
      w.disconnect();
    } catch {
      /* ignore */
    }
  }
  wallets.length = 0;
  resetWasmLoader();
});

function track(w: SplendorPQBridge): SplendorPQBridge {
  wallets.push(w);
  return w;
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('WasmSession.releaseNonceReservation', () => {
  it('rolls back only the owned tip reservation', async () => {
    const s = new WasmSession();
    s.reserveNonce(10);
    s.releaseNonceReservation(10);
    expect(await s.nextAccountNonce(0)).toBe(10);
  });

  it('does not drop a higher offline reservation', async () => {
    const s = new WasmSession();
    s.reserveNonce(10);
    s.reserveNonce(11);
    s.releaseNonceReservation(10);
    expect(await s.nextAccountNonce(0)).toBe(12);
  });
});

describe('wallet nonce reservation on submit', () => {
  it('keeps an offline reservation when a retry is rejected after an ambiguous submission', async () => {
    const rpcUrl = 'http://rpc-signed-nonce.test';
    let submits = 0;
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      switch (new URL(String(input)).pathname) {
        case '/status':
          return jsonResponse({ chain_id: CHAIN_ID });
        case `/nonce/${encodeURIComponent(GOLDEN_ADDRESS)}`:
          return jsonResponse({ address: GOLDEN_ADDRESS, nonce: 7 });
        case '/tx/submit':
          submits += 1;
          if (submits === 1) throw new TypeError('connection lost');
          return jsonResponse({ error: 'rejected: fee too low' }, 400);
        default:
          throw new Error(`Unexpected RPC URL: ${input}`);
      }
    });
    const w = track(new SplendorPQBridge({
      rpcUrl,
      chainId: CHAIN_ID,
      retries: 0,
      allowUnpinnedWasm: true,
    }));
    await w.connectFromSeed(GOLDEN_SEED);
    const tx = { type: 'transfer', to: GOLDEN_ADDRESS, amount: '1', fee: MIN_FEE } as const;
    const signed = await w.signTransaction(tx);
    expect(signed.nonce).toBe(7);

    await expect(w.sendTransaction(signed)).rejects.toMatchObject({ code: 'RPC_UNAVAILABLE' });
    await expect(w.sendTransaction(signed)).rejects.toMatchObject({ code: 'RPC' });

    expect((await w.signTransaction(tx)).nonce).toBe(8);
  }, 60_000);

  it('reuses the nonce after a definitive submit rejection', async () => {
    let submits = 0;
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/status')) return jsonResponse({ chain_id: CHAIN_ID });
      if (url.includes('/nonce')) return jsonResponse({ address: GOLDEN_ADDRESS, nonce: 5 });
      if (url.includes('/tx/submit')) {
        submits += 1;
        if (submits === 1) {
          return jsonResponse({ error: 'rejected: fee too low' }, 400);
        }
        return jsonResponse({ status: 'accepted', hash: 'ab'.repeat(32) }, 202);
      }
      return jsonResponse({ error: `unexpected ${url}` }, 404);
    }) as typeof fetch;

    const w = track(
      new SplendorPQBridge({
        rpcUrl: 'http://rpc-nonce-reject.test',
        chainId: CHAIN_ID,
        retries: 0,
        allowUnpinnedWasm: true,
      }),
    );
    await w.connectFromSeed(GOLDEN_SEED);

    await expect(
      w.sendTransfer({ to: GOLDEN_ADDRESS, amount: '1', fee: MIN_FEE }),
    ).rejects.toMatchObject({ code: 'RPC' });

    const ok = await w.sendTransfer({ to: GOLDEN_ADDRESS, amount: '1', fee: MIN_FEE });
    expect(ok.hash).toBe('ab'.repeat(32));

    const bodies = (globalThis.fetch as ReturnType<typeof vi.fn>).mock.calls
      .filter((c) => String(c[0]).includes('/tx/submit'))
      .map((c) => JSON.parse(String((c[1] as RequestInit).body)));
    expect(bodies).toHaveLength(2);
    expect(bodies[0].nonce).toBe(5);
    expect(bodies[1].nonce).toBe(5);
  }, 60_000);

  it('keeps the reservation after an ambiguous unavailable outcome', async () => {
    let submits = 0;
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/status')) return jsonResponse({ chain_id: CHAIN_ID });
      if (url.includes('/nonce')) return jsonResponse({ address: GOLDEN_ADDRESS, nonce: 7 });
      if (url.includes('/tx/submit')) {
        submits += 1;
        if (submits === 1) {
          throw new TypeError('network down');
        }
        return jsonResponse({ status: 'accepted', hash: 'cd'.repeat(32) }, 202);
      }
      return jsonResponse({ error: `unexpected ${url}` }, 404);
    }) as typeof fetch;

    const w = track(
      new SplendorPQBridge({
        rpcUrl: 'http://rpc-nonce-unknown.test',
        chainId: CHAIN_ID,
        retries: 0,
        allowUnpinnedWasm: true,
      }),
    );
    await w.connectFromSeed(GOLDEN_SEED);

    await expect(
      w.sendTransfer({ to: GOLDEN_ADDRESS, amount: '1', fee: MIN_FEE }),
    ).rejects.toMatchObject({ code: 'RPC_UNAVAILABLE' });

    const ok = await w.sendTransfer({ to: GOLDEN_ADDRESS, amount: '1', fee: MIN_FEE });
    expect(ok.hash).toBe('cd'.repeat(32));

    const bodies = (globalThis.fetch as ReturnType<typeof vi.fn>).mock.calls
      .filter((c) => String(c[0]).includes('/tx/submit'))
      .map((c) => JSON.parse(String((c[1] as RequestInit).body)));
    expect(bodies[0].nonce).toBe(7);
    expect(bodies[1].nonce).toBe(8);
  }, 60_000);

  it('keeps the reservation on duplicate-pending', async () => {
    let submits = 0;
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/status')) return jsonResponse({ chain_id: CHAIN_ID });
      if (url.includes('/nonce')) return jsonResponse({ address: GOLDEN_ADDRESS, nonce: 3 });
      if (url.includes('/tx/submit')) {
        submits += 1;
        if (submits === 1) {
          return jsonResponse({ error: 'duplicate pending nonce' }, 400);
        }
        return jsonResponse({ status: 'accepted', hash: 'ef'.repeat(32) }, 202);
      }
      return jsonResponse({ error: `unexpected ${url}` }, 404);
    }) as typeof fetch;

    const w = track(
      new SplendorPQBridge({
        rpcUrl: 'http://rpc-nonce-dup.test',
        chainId: CHAIN_ID,
        retries: 0,
        allowUnpinnedWasm: true,
      }),
    );
    await w.connectFromSeed(GOLDEN_SEED);

    await expect(
      w.sendTransfer({ to: GOLDEN_ADDRESS, amount: '1', fee: MIN_FEE }),
    ).rejects.toMatchObject({ code: 'RPC' });

    const ok = await w.sendTransfer({ to: GOLDEN_ADDRESS, amount: '1', fee: MIN_FEE });
    expect(ok.hash).toBe('ef'.repeat(32));

    const bodies = (globalThis.fetch as ReturnType<typeof vi.fn>).mock.calls
      .filter((c) => String(c[0]).includes('/tx/submit'))
      .map((c) => JSON.parse(String((c[1] as RequestInit).body)));
    expect(bodies[0].nonce).toBe(3);
    expect(bodies[1].nonce).toBe(4);
  }, 60_000);
});
