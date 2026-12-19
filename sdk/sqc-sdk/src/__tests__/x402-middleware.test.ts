import { describe, expect, it, vi } from 'vitest';
import {
  createInMemoryX402ConsumptionStore,
  createX402Middleware,
} from '../x402/client.js';
import type { Connection } from '../core/connection.js';
import { BridgeError } from '../errors.js';

const PAY_TO = 'SQ:' + 'aa'.repeat(32);

function mockConnection(opts: {
  verifyValid?: boolean;
  nonceUsed?: boolean;
  settleStatus?: 'submitted' | 'confirmed' | 'failed';
  settleSuccess?: boolean;
  wait?: boolean | Error;
}): Connection {
  const settleStatus =
    opts.settleStatus ?? (opts.settleSuccess === false ? 'failed' : 'submitted');
  const settleSuccess = settleStatus === 'confirmed';
  return {
    chainId: 'splendor-quantum-1',
    x402Verify: vi.fn(async () => ({
      valid: opts.verifyValid !== false && !opts.nonceUsed,
      reason: opts.nonceUsed ? 'payment nonce already used' : undefined,
      nonce_used: opts.nonceUsed === true,
    })),
    x402Settle: vi.fn(async () =>
      settleStatus === 'failed'
        ? { success: false, status: 'failed', error: 'settle failed' }
        : { success: settleSuccess, status: settleStatus, tx_hash: 'aa'.repeat(32) },
    ),
    waitForConfirmation:
      opts.wait instanceof Error
        ? vi.fn(async () => {
            throw opts.wait;
          })
        : opts.wait === false
          ? undefined
          : vi.fn(async () => ({ confirmed: true as const, nonce: 1 })),
  } as unknown as Connection;
}

/** Payment shape matching wallet.payX402 / WASM signer wire fields. */
const paidHeader = {
  'x-payment': JSON.stringify({
    version: 1,
    chain_id: 'splendor-quantum-1',
    from: PAY_TO,
    to: PAY_TO,
    amount: '10000000000000000',
    valid_after: 0,
    valid_before: 9e9,
    nonce: 'ab'.repeat(32),
    signature: 'YQ==',
    settlement_tx: { type: 5, chain_id: 'splendor-quantum-1' },
  }),
};

describe('createX402Middleware', () => {
  it('rejects verify-only payments when settlement is required (default)', async () => {
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection: mockConnection({}),
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw(
      {
        path: '/api',
        headers: {
          'x-payment': JSON.stringify({
            chain_id: 'splendor-quantum-1',
            from: PAY_TO,
            to: PAY_TO,
            amount: '1',
            valid_after: 0,
            valid_before: 9e9,
            nonce: 'ab'.repeat(32),
            signature: 'YQ==',
          }),
        },
      },
      res as never,
      next,
    );
    expect(res.status).toHaveBeenCalledWith(402);
    expect(json).toHaveBeenCalledWith(
      expect.objectContaining({ error: 'Settlement Required' }),
    );
    expect(next).not.toHaveBeenCalled();
  });

  it('does not call next on submitted-only settle without a receipt', async () => {
    const connection = mockConnection({ wait: false });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api', headers: paidHeader }, res as never, next);
    expect(next).not.toHaveBeenCalled();
    expect(res.status).toHaveBeenCalledWith(402);
    expect(json).toHaveBeenCalledWith(
      expect.objectContaining({ error: 'Settlement Unconfirmed', status: 'submitted' }),
    );
  });

  it('calls next after a successful receipt for a submitted settlement', async () => {
    const connection = mockConnection({ settleStatus: 'submitted' });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api', headers: paidHeader }, res as never, next);
    expect(connection.waitForConfirmation).toHaveBeenCalled();
    expect(next).toHaveBeenCalled();
  });

  it('calls next immediately when settle reports confirmed', async () => {
    const connection = mockConnection({ settleStatus: 'confirmed' });
    const wait = connection.waitForConfirmation as ReturnType<typeof vi.fn>;
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api', headers: paidHeader }, res as never, next);
    expect(next).toHaveBeenCalled();
    expect(wait).not.toHaveBeenCalled();
  });

  it('grants on submitted when settlementPolicy is optimistic-submitted', async () => {
    const connection = mockConnection({ settleStatus: 'submitted', wait: false });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
      settlementPolicy: 'optimistic-submitted',
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api', headers: paidHeader }, res as never, next);
    expect(next).toHaveBeenCalled();
  });

  it('treats a consumed nonce as idempotent confirmed payment', async () => {
    const connection = mockConnection({ nonceUsed: true, settleStatus: 'confirmed' });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api', headers: paidHeader }, res as never, next);
    expect(next).toHaveBeenCalled();
  });

  it('binds a confirmed payment to the request when a consumptionStore is configured', async () => {
    const store = createInMemoryX402ConsumptionStore();
    const claimOrGet = vi.spyOn(store, 'claimOrGet');
    const connection = mockConnection({ settleStatus: 'confirmed' });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
      consumptionStore: store,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();

    await mw({ path: '/api/once', headers: paidHeader }, res as never, next);
    expect(next).toHaveBeenCalled();
    expect(claimOrGet).toHaveBeenCalledWith(
      `x402:payment:${PAY_TO}:${'ab'.repeat(32)}`,
      '/api/once',
    );
    expect(store.data.get(`x402:payment:${PAY_TO}:${'ab'.repeat(32)}`)).toBe('/api/once');

    // The same payment replayed for the same request is idempotent...
    next.mockClear();
    json.mockClear();
    await mw({ path: '/api/once', headers: paidHeader }, res as never, next);
    expect(next).toHaveBeenCalled();

    // ...but the same payment used for a different request is rejected.
    next.mockClear();
    json.mockClear();
    await mw({ path: '/api/other', headers: paidHeader }, res as never, next);
    expect(next).not.toHaveBeenCalled();
    expect(res.status).toHaveBeenCalledWith(402);
    expect(json).toHaveBeenCalledWith(
      expect.objectContaining({ error: 'Payment Already Consumed' }),
    );
  });

  it('preserves existing claim records when upgrading to an in-memory store', async () => {
    const prior = new Map([[`x402:payment:${PAY_TO}:${'ab'.repeat(32)}`, '/api/prior']]);
    const store = createInMemoryX402ConsumptionStore(prior);
    const connection = mockConnection({ settleStatus: 'confirmed' });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
      consumptionStore: store,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api/new', headers: paidHeader }, res as never, next);
    expect(next).not.toHaveBeenCalled();
    expect(json).toHaveBeenCalledWith(
      expect.objectContaining({ error: 'Payment Already Consumed' }),
    );
    expect(store.data.get(`x402:payment:${PAY_TO}:${'ab'.repeat(32)}`)).toBe('/api/prior');
  });

  it('grants only one entitlement under concurrent distinct claims', async () => {
    const store = createInMemoryX402ConsumptionStore();
    const connection = mockConnection({ settleStatus: 'confirmed' });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
      consumptionStore: store,
    });
    const results = await Promise.all([
      (async () => {
        const next = vi.fn();
        const json = vi.fn();
        const res = { status: vi.fn(() => ({ json })), json };
        await mw({ path: '/api/a', headers: paidHeader }, res as never, next);
        return { next, json, res };
      })(),
      (async () => {
        const next = vi.fn();
        const json = vi.fn();
        const res = { status: vi.fn(() => ({ json })), json };
        await mw({ path: '/api/b', headers: paidHeader }, res as never, next);
        return { next, json, res };
      })(),
    ]);

    const granted = results.filter((r) => r.next.mock.calls.length > 0);
    const denied = results.filter((r) => r.next.mock.calls.length === 0);
    expect(granted).toHaveLength(1);
    expect(denied).toHaveLength(1);
    expect(denied[0]!.json).toHaveBeenCalledWith(
      expect.objectContaining({ error: 'Payment Already Consumed' }),
    );
    expect([...store.data.values()]).toHaveLength(1);
  });

  it('does not consume a payment that never confirmed', async () => {
    const store = createInMemoryX402ConsumptionStore();
    const claimOrGet = vi.spyOn(store, 'claimOrGet');
    const connection = mockConnection({ settleStatus: 'failed' });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
      consumptionStore: store,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api', headers: paidHeader }, res as never, next);
    expect(next).not.toHaveBeenCalled();
    expect(claimOrGet).not.toHaveBeenCalled();
  });

  it('fails closed with 503 when the consumption store is unavailable', async () => {
    const store = {
      claimOrGet: vi.fn(async () => {
        throw new Error('internal storage endpoint unavailable');
      }),
    };
    const connection = mockConnection({ settleStatus: 'confirmed' });
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
      consumptionStore: store,
    });
    const json = vi.fn();
    const res = { status: vi.fn(() => ({ json })), json };
    const next = vi.fn();
    await mw({ path: '/api', headers: paidHeader }, res as never, next);
    expect(next).not.toHaveBeenCalled();
    expect(res.status).toHaveBeenCalledWith(503);
    expect(json).toHaveBeenCalledWith({
      error: 'Consumption Store Unavailable',
      reason: 'consumption store claim failed',
    });
  });

  it.each([
    ['x402Verify', BridgeError.rpcUnavailable('internal verification endpoint unavailable')],
    ['x402Settle', BridgeError.timeout('internal settlement timeout')],
    ['x402Settle', BridgeError.rpc('rate limited', { status: 429 })],
    ['x402Settle', BridgeError.rpc('later rejection', { status: 402, priorAttemptAmbiguous: true })],
  ] as const)('reports an uncertain %s outcome as unavailable', async (method, error) => {
    const connection = mockConnection({ settleStatus: 'confirmed' });
    vi.mocked(connection[method]).mockRejectedValueOnce(error);
    const store = createInMemoryX402ConsumptionStore();
    const mw = createX402Middleware({
      payTo: PAY_TO,
      price: '0.01',
      connection,
      consumptionStore: store,
    });
    const json = vi.fn();
    const res = { status: vi.fn().mockReturnThis(), json };
    const next = vi.fn();

    await mw({ path: '/api', headers: paidHeader }, res, next);

    expect(res.status).toHaveBeenCalledWith(503);
    expect(json).toHaveBeenCalledWith({ error: 'Payment RPC Unavailable' });
    expect(store.data.size).toBe(0);
    expect(next).not.toHaveBeenCalled();
  });

  it('preserves a definitive payment refusal from settlement', async () => {
    const connection = mockConnection({ settleStatus: 'confirmed' });
    vi.mocked(connection.x402Settle).mockRejectedValueOnce(
      BridgeError.rpc('payment rejected by the server', { status: 402 }),
    );
    const mw = createX402Middleware({ payTo: PAY_TO, price: '0.01', connection });
    const json = vi.fn();
    const res = { status: vi.fn().mockReturnThis(), json };
    const next = vi.fn();

    await mw({ path: '/api', headers: paidHeader }, res, next);

    expect(res.status).toHaveBeenCalledWith(402);
    expect(json).toHaveBeenCalledWith({ error: 'Invalid Payment' });
    expect(next).not.toHaveBeenCalled();
  });

  it('rejects legacy get/put consumption stores at construction', () => {
    const legacy = {
      get: async () => undefined,
      put: async () => undefined,
    };
    expect(() =>
      createX402Middleware({
        payTo: PAY_TO,
        price: '0.01',
        connection: mockConnection({ settleStatus: 'confirmed' }),
        consumptionStore: legacy as never,
      }),
    ).toThrow(/claimOrGet/);
  });
});
