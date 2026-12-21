/**
 * SQDP-1 security: assertChainId fail-closed, submit chain_id, RPC failover/sticky.
 */
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SqRpc } from '../rpc.js';
import { BridgeError, isBridgeError } from '../errors.js';
import { CHAIN_ID } from '../derive.js';
import golden from '../../testdata/golden-vectors.json';

const originalFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = originalFetch;
  vi.restoreAllMocks();
});

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('security-rpc assertChainId', () => {
  it('fails closed when chain_id is missing', async () => {
    globalThis.fetch = vi.fn(async () => jsonResponse({})) as typeof fetch;
    const rpc = new SqRpc({ rpcUrl: 'http://rpc-a.test', chainId: CHAIN_ID, retries: 0 });
    await expect(rpc.assertChainId()).rejects.toMatchObject({
      code: 'CHAIN_MISMATCH',
    });
  });

  it('fails closed when chain_id is empty', async () => {
    globalThis.fetch = vi.fn(async () => jsonResponse({ chain_id: '' })) as typeof fetch;
    const rpc = new SqRpc({ rpcUrl: 'http://rpc-a.test', chainId: CHAIN_ID, retries: 0 });
    await expect(rpc.assertChainId()).rejects.toThrow(BridgeError);
    try {
      await rpc.assertChainId();
    } catch (e) {
      expect(isBridgeError(e)).toBe(true);
      expect((e as BridgeError).code).toBe('CHAIN_MISMATCH');
      expect((e as BridgeError).message).toContain('(missing)');
    }
  });

  it('throws on mismatch with expected vs actual', async () => {
    globalThis.fetch = vi.fn(async () =>
      jsonResponse({ chain_id: 'other-chain' }),
    ) as typeof fetch;
    const rpc = new SqRpc({ rpcUrl: 'http://rpc-a.test', chainId: CHAIN_ID, retries: 0 });
    await expect(rpc.assertChainId()).rejects.toMatchObject({
      code: 'CHAIN_MISMATCH',
      message: expect.stringContaining('other-chain'),
    });
  });

  it('passes when chain_id matches', async () => {
    globalThis.fetch = vi.fn(async () =>
      jsonResponse({ chain_id: golden.chainId }),
    ) as typeof fetch;
    const rpc = new SqRpc({
      rpcUrl: 'http://rpc-a.test',
      chainId: golden.chainId,
      retries: 0,
    });
    await expect(rpc.assertChainId()).resolves.toBeUndefined();
  });
});

describe('security-rpc submitTransaction', () => {
  it('rejects foreign chain_id client-side before POST body accept', async () => {
    const fetchMock = vi.fn(async () =>
      jsonResponse({ status: 'ok', hash: 'h' }),
    ) as typeof fetch;
    globalThis.fetch = fetchMock;
    const rpc = new SqRpc({ rpcUrl: 'http://rpc-a.test', chainId: CHAIN_ID, retries: 0 });
    await expect(
      rpc.submitTransaction({ chain_id: 'evil-chain', type: 'transfer' }),
    ).rejects.toMatchObject({ code: 'CHAIN_MISMATCH' });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('rejects missing chain_id fail-closed', async () => {
    const fetchMock = vi.fn(async () =>
      jsonResponse({ status: 'ok', hash: 'h' }),
    ) as typeof fetch;
    globalThis.fetch = fetchMock;
    const rpc = new SqRpc({ rpcUrl: 'http://rpc-a.test', chainId: CHAIN_ID, retries: 0 });
    await expect(
      rpc.submitTransaction({ type: 'transfer', amount: '1' }),
    ).rejects.toMatchObject({ code: 'CHAIN_MISMATCH', message: expect.stringContaining('(missing)') });
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe('security-rpc failover and sticky submit', () => {
  it('fails over from 5xx primary to secondary URL', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('http://rpc-bad.test')) {
        return jsonResponse({ error: 'down' }, 503);
      }
      return jsonResponse({ chain_id: CHAIN_ID });
    }) as typeof fetch;
    globalThis.fetch = fetchMock;

    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-bad.test', 'http://rpc-good.test'],
      chainId: CHAIN_ID,
      retries: 0,
    });
    await rpc.assertChainId();
    expect(fetchMock).toHaveBeenCalled();
    const urls = (fetchMock as ReturnType<typeof vi.fn>).mock.calls.map((c) => String(c[0]));
    expect(urls.some((u) => u.startsWith('http://rpc-good.test'))).toBe(true);
  });

  it('does not failover on 4xx from URL A to URL B', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('http://rpc-a.test')) {
        return jsonResponse({ error: 'bad request' }, 400);
      }
      return jsonResponse({ chain_id: CHAIN_ID });
    }) as typeof fetch;
    globalThis.fetch = fetchMock;

    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      retries: 0,
    });
    await expect(rpc.assertChainId()).rejects.toMatchObject({ code: 'RPC' });
    const urls = (fetchMock as ReturnType<typeof vi.fn>).mock.calls.map((c) => String(c[0]));
    expect(urls.every((u) => u.startsWith('http://rpc-a.test'))).toBe(true);
    expect(urls.some((u) => u.startsWith('http://rpc-b.test'))).toBe(false);
  });

  it('does not set sticky URL on successful read', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('http://rpc-a.test')) {
        return jsonResponse({ error: 'down' }, 503);
      }
      return jsonResponse({ chain_id: CHAIN_ID });
    }) as typeof fetch;
    globalThis.fetch = fetchMock;

    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      retries: 0,
    });
    await rpc.assertChainId();
    // Read failover succeeded on B, but sticky only applies after submit.
    expect(rpc.rpcUrl).toBe('http://rpc-a.test');
  });

  it('sticks submit to accepting URL', async () => {
    let submitHits = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith('/tx/submit')) {
        submitHits += 1;
        if (url.startsWith('http://rpc-a.test')) {
          return jsonResponse({ error: 'busy' }, 503);
        }
        return jsonResponse({ status: 'ok', hash: 'abc' });
      }
      if (url.startsWith('http://rpc-a.test')) {
        return jsonResponse({ error: 'down' }, 503);
      }
      return jsonResponse({ ok: true });
    }) as typeof fetch;
    globalThis.fetch = fetchMock;

    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      retries: 0,
    });
    const out = await rpc.submitTransaction({
      type: 'transfer',
      amount: '1',
      chain_id: CHAIN_ID,
    });
    expect(out.hash).toBe('abc');
    expect(submitHits).toBeGreaterThanOrEqual(1);
    expect(rpc.rpcUrl).toBe('http://rpc-b.test');

    await rpc.submitTransaction({ type: 'transfer', amount: '2', chain_id: CHAIN_ID });
    const submitUrls = (fetchMock as ReturnType<typeof vi.fn>).mock.calls
      .map((c) => String(c[0]))
      .filter((u) => u.endsWith('/tx/submit'));
    expect(submitUrls[submitUrls.length - 1].startsWith('http://rpc-b.test')).toBe(true);
  });

  it('clears sticky after 3 consecutive sticky URL NETWORK failures', async () => {
    let phase: 'submit' | 'sticky-down' = 'submit';
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (phase === 'submit') {
        if (url.endsWith('/tx/submit')) {
          if (url.startsWith('http://rpc-a.test')) {
            return jsonResponse({ error: 'busy' }, 503);
          }
          return jsonResponse({ status: 'ok', hash: 'sticky-set' });
        }
        return jsonResponse({ chain_id: CHAIN_ID });
      }
      // sticky-down: sticky is rpc-b — fail it with NETWORK; allow rpc-a reads.
      if (url.startsWith('http://rpc-b.test')) {
        throw new TypeError('fetch failed');
      }
      return jsonResponse({ chain_id: CHAIN_ID });
    }) as typeof fetch;
    globalThis.fetch = fetchMock;

    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      retries: 0,
      timeoutMs: 100,
    });
    await rpc.submitTransaction({
      type: 'transfer',
      amount: '1',
      chain_id: CHAIN_ID,
    });
    expect(rpc.rpcUrl).toBe('http://rpc-b.test');

    phase = 'sticky-down';
    await rpc.assertChainId();
    expect(rpc.rpcUrl).toBe('http://rpc-b.test'); // streak 1 — sticky still preferred
    await rpc.assertChainId();
    expect(rpc.rpcUrl).toBe('http://rpc-b.test'); // streak 2
    await rpc.assertChainId();
    // streak 3 → sticky cleared; getter falls back to first list URL
    expect(rpc.rpcUrl).toBe('http://rpc-a.test');
  });

  it('throws RPC_UNAVAILABLE when all endpoints fail', async () => {
    globalThis.fetch = vi.fn(async () => {
      throw BridgeError.network('ECONNREFUSED');
    }) as typeof fetch;
    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      retries: 0,
      timeoutMs: 50,
    });
    await expect(rpc.assertChainId()).rejects.toMatchObject({ code: 'RPC_UNAVAILABLE' });
  });
});

describe('waitForConfirmation resilience', () => {
  const from = 'SQ:' + 'ab'.repeat(32);

  it('fails fast with RPC_UNAVAILABLE when receipt polls hit NETWORK', async () => {
    let calls = 0;
    globalThis.fetch = vi.fn(async () => {
      calls += 1;
      throw BridgeError.network('offline');
    }) as typeof fetch;
    const rpc = new SqRpc({
      rpcUrl: 'http://rpc-down.test',
      chainId: CHAIN_ID,
      retries: 0,
      timeoutMs: 100,
    });
    await expect(
      rpc.waitForConfirmation({
        from,
        nonceBefore: 0,
        hash: 'de'.repeat(32),
        timeoutMs: 5_000,
        pollMs: 10,
      }),
    ).rejects.toMatchObject({ code: 'RPC_UNAVAILABLE' });
    expect(calls).toBeGreaterThanOrEqual(3);
    expect(calls).toBeLessThan(30);
  });

  it('does not confirm from a nonce while the requested receipt stays missing', async () => {
    let receiptHits = 0;
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.includes('/receipt')) {
        receiptHits += 1;
        return jsonResponse({ error: 'not found' }, 404);
      }
      if (url.includes('/nonce/')) {
        return jsonResponse({ address: from, nonce: 2 });
      }
      return jsonResponse({ error: 'unexpected' }, 500);
    }) as typeof fetch;
    const rpc = new SqRpc({
      rpcUrl: 'http://rpc.test',
      chainId: CHAIN_ID,
      retries: 0,
      timeoutMs: 200,
    });
    await expect(rpc.waitForConfirmation({
      from,
      nonceBefore: 0,
      hash: 'ca'.repeat(32),
      timeoutMs: 120,
      pollMs: 5,
    })).rejects.toMatchObject({ code: 'TX_NOT_CONFIRMED' });
    expect(receiptHits).toBeGreaterThan(0);
  });
});

describe('security-rpc genesis identity', () => {
  const pin = 'd865193d3bd88fb4446626940e63b5658275342a0153638079cf9e962332a257';

  it('rejects a matching chain_id on a different genesis', async () => {
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith('/status')) {
        return jsonResponse({ chain_id: CHAIN_ID, genesis_hash: '11'.repeat(32) });
      }
      return jsonResponse({ balance: '1' });
    }) as typeof fetch;
    const rpc = new SqRpc({
      rpcUrl: 'http://rpc-a.test',
      chainId: CHAIN_ID,
      genesisHash: pin,
      retries: 0,
    });
    await expect(rpc.getStatus()).rejects.toMatchObject({ code: 'CHAIN_MISMATCH' });
  });

  it('reads block 0 when status omits genesis_hash', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith('/status')) return jsonResponse({ chain_id: CHAIN_ID });
      if (url.endsWith('/block/0')) {
        return jsonResponse({ hash: pin.match(/../g)!.map((b) => Number.parseInt(b, 16)) });
      }
      return jsonResponse({ chain_id: CHAIN_ID, genesis_hash: pin });
    }) as typeof fetch;
    globalThis.fetch = fetchMock;
    const rpc = new SqRpc({
      rpcUrl: 'http://rpc-a.test',
      chainId: CHAIN_ID,
      genesisHash: pin,
      retries: 0,
    });
    await expect(rpc.assertChainId()).resolves.toBeUndefined();
    const urls = fetchMock.mock.calls.map((c) => String(c[0]));
    expect(urls.some((u) => u.endsWith('/block/0'))).toBe(true);
  });

  it('skips an endpoint whose status probe returns 404', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === 'http://rpc-a.test/status') return jsonResponse({ error: 'not found' }, 404);
      if (url === 'http://rpc-b.test/status') {
        return jsonResponse({ chain_id: CHAIN_ID, genesis_hash: pin });
      }
      return jsonResponse({ height: 4 });
    });
    globalThis.fetch = fetchMock;
    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      genesisHash: pin,
      retries: 0,
    });
    await expect(rpc.getLatestBlock()).resolves.toMatchObject({ height: 4 });
    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual([
      'http://rpc-a.test/status',
      'http://rpc-b.test/status',
      'http://rpc-b.test/block/latest',
    ]);
  });

  it('keeps a caller request 4xx terminal after qualification', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) =>
      String(input).endsWith('/status')
        ? jsonResponse({ chain_id: CHAIN_ID, genesis_hash: pin })
        : jsonResponse({ error: 'bad request' }, 400),
    );
    globalThis.fetch = fetchMock;
    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      genesisHash: pin,
      retries: 0,
    });
    await expect(rpc.getLatestBlock()).rejects.toMatchObject({
      code: 'RPC',
      details: { status: 400 },
    });
    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual([
      'http://rpc-a.test/status',
      'http://rpc-a.test/block/latest',
    ]);
  });

  it('preserves an uncertain submission when a backup fails identity qualification', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      switch (String(input)) {
        case 'http://rpc-a.test/status':
          return jsonResponse({ chain_id: CHAIN_ID, genesis_hash: pin });
        case 'http://rpc-a.test/tx/submit':
          throw new TypeError('connection closed');
        case 'http://rpc-b.test/status':
          return jsonResponse({ chain_id: CHAIN_ID, genesis_hash: '11'.repeat(32) });
        default:
          throw new Error(`unexpected RPC URL: ${input}`);
      }
    });
    globalThis.fetch = fetchMock;
    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-a.test', 'http://rpc-b.test'],
      chainId: CHAIN_ID,
      genesisHash: pin,
      retries: 0,
    });
    await expect(rpc.submitTransaction({ chain_id: CHAIN_ID })).rejects.toMatchObject({
      code: 'CHAIN_MISMATCH',
      details: { priorAttemptAmbiguous: true },
    });
    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual([
      'http://rpc-a.test/status',
      'http://rpc-a.test/tx/submit',
      'http://rpc-b.test/status',
    ]);
  });

  it('fails over away from a mismatched genesis to a pinned endpoint', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.startsWith('http://rpc-wrong.test')) {
        if (url.endsWith('/status')) {
          return jsonResponse({ chain_id: CHAIN_ID, genesis_hash: '22'.repeat(32) });
        }
        return jsonResponse({ balance: '9' });
      }
      if (url.endsWith('/status')) {
        return jsonResponse({ chain_id: CHAIN_ID, genesis_hash: pin });
      }
      return jsonResponse({ chain_id: CHAIN_ID, height: 4 });
    }) as typeof fetch;
    globalThis.fetch = fetchMock;
    const rpc = new SqRpc({
      rpcUrls: ['http://rpc-wrong.test', 'http://rpc-right.test'],
      chainId: CHAIN_ID,
      genesisHash: pin,
      retries: 0,
    });
    await expect(rpc.getStatus()).resolves.toMatchObject({ genesis_hash: pin });
    const urls = fetchMock.mock.calls.map((c) => String(c[0]));
    expect(urls.some((u) => u.startsWith('http://rpc-right.test') && u.endsWith('/status'))).toBe(true);
  });
});
