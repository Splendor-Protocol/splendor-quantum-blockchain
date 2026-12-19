/**
 * X402 micropayment protocol helpers.
 */
import { fromSPLD, toSPLD } from '../rpc.js';
import type { Connection } from '../core/connection.js';
import { priorAttemptAmbiguous, rpcHttpStatus } from '../core/rpc-admission.js';
import type { SplendorPQBridge } from '../splendor-wallet.js';
import type { X402PayOpts } from '../types.js';
import { randomNonceHex } from '../encoding.js';
import { assertAddress } from '../address.js';
import { isBridgeError, WalletError } from '../errors.js';

export type PaymentRequirements = {
  pay_to: string;
  amount: string;
  valid_after?: number;
  valid_before?: number;
  description?: string;
};

export type PaymentPayload = {
  version?: number;
  chain_id: string;
  from: string;
  to: string;
  amount: string;
  valid_after: number;
  valid_before: number;
  nonce: string;
  signature?: string | number[];
  /** Payer-signed TxX402 object required for middleware settlement. */
  settlement_tx?: object;
  [key: string]: unknown;
};

export type X402ClientOptions = {
  connection: Connection;
  chainId?: string;
};

export class X402Client {
  readonly connection: Connection;
  readonly chainId: string;

  constructor(opts: X402ClientOptions) {
    this.connection = opts.connection;
    this.chainId = opts.chainId ?? opts.connection.chainId;
  }

  static fromConnection(connection: Connection): X402Client {
    return new X402Client({ connection });
  }

  buildRequirements(payTo: string, amountSPLD: string, windowSecs = 300): PaymentRequirements {
    const now = Math.floor(Date.now() / 1000);
    return {
      pay_to: assertAddress(payTo),
      amount: fromSPLD(amountSPLD),
      valid_after: now - 30,
      valid_before: now + windowSecs,
      description: 'API access payment',
    };
  }

  buildUnsignedPayload(opts: {
    from: string;
    to: string;
    amount: string;
    amountSPLD?: string;
    validWindowSecs?: number;
  }): Omit<PaymentPayload, 'signature'> {
    const now = Math.floor(Date.now() / 1000);
    const window = opts.validWindowSecs ?? 300;
    return {
      version: 1,
      chain_id: this.chainId,
      from: assertAddress(opts.from),
      to: assertAddress(opts.to),
      amount: opts.amountSPLD != null ? fromSPLD(opts.amountSPLD) : opts.amount,
      valid_after: now - 30,
      valid_before: now + window,
      nonce: randomNonceHex(),
    };
  }

  async verify(requirements: PaymentRequirements, payload: PaymentPayload) {
    return this.connection.x402Verify(requirements, payload);
  }

  async settle(
    requirements: PaymentRequirements,
    payload: PaymentPayload,
    settlementTx: object,
  ): Promise<X402SettleResult> {
    return this.connection.x402Settle(requirements, payload, settlementTx);
  }

  /** Full pay flow using a connected wallet (sign + optional verify/settle). */
  async pay(wallet: SplendorPQBridge, opts: X402PayOpts) {
    return wallet.payX402(opts);
  }
}

export type X402SettleResult = {
  success?: boolean;
  status?: 'submitted' | 'confirmed' | 'failed' | string;
  tx_hash?: string;
  error?: string;
};

/** Named policy for payment-gated next(). Default is receipt confirmation. */
export type X402SettlementPolicy = 'receipt' | 'optimistic-submitted';

/**
 * A payment evaluation request as seen by the middleware. Only the fields the
 * middleware consumes are declared; extra request metadata is ignored.
 */
export type X402Request = { path: string; headers: Record<string, string | string[] | undefined> };

/**
 * Application-level consumption record. The middleware binds each confirmed
 * settlement to the specific service request it pays for, so replaying one real
 * payment cannot silently purchase an unrelated request.
 *
 * `claimOrGet` must be atomic: either insert `entitlementKey` if absent and
 * return it, or return the already-stored entitlement without overwriting.
 * Multi-instance deployments need a datastore primitive such as put-if-absent
 * or compare-and-set; a process-local Map is only safe for a single instance.
 * Split get-then-put adapters are not accepted — concurrent requests can both
 * observe absence and both grant access for the same payment.
 */
export type X402ConsumptionStore = {
  /**
   * Atomically claim `paymentKey` for `entitlementKey`, or return the existing
   * winning entitlement if the payment was already claimed.
   */
  claimOrGet: (paymentKey: string, entitlementKey: string) => Promise<string>;
};

/**
 * Single-process atomic consumption store. Existing Map entries are preserved,
 * so a process upgrade can keep previously recorded claims. Not safe across
 * multiple middleware instances without a shared atomic backend.
 */
export function createInMemoryX402ConsumptionStore(
  initial?: Iterable<readonly [string, string]> | Map<string, string>,
): X402ConsumptionStore & { readonly data: Map<string, string> } {
  const data =
    initial instanceof Map
      ? initial
      : new Map<string, string>(initial ?? []);
  // Serialize claims so two concurrent callers cannot both observe absence.
  let chain: Promise<unknown> = Promise.resolve();
  return {
    data,
    claimOrGet(paymentKey: string, entitlementKey: string): Promise<string> {
      const run = chain.then(() => {
        const existing = data.get(paymentKey);
        if (existing !== undefined) return existing;
        data.set(paymentKey, entitlementKey);
        return entitlementKey;
      });
      chain = run.then(
        () => undefined,
        () => undefined,
      );
      return run;
    },
  };
}

export type X402MiddlewareConfig = {
  payTo: string;
  price: string | Record<string, string>;
  connection: Connection;
  description?: string;
  /**
   * When true (default), verify-only payments are rejected; the X-Payment
   * payload must include `settlement_tx` and settle must succeed before next().
   * Prefer wallet.payX402 on the client to produce a settled payment.
   */
  requireSettlement?: boolean;
  /**
   * How a queued settlement is treated for payment-gated access.
   * - `receipt` (default): call next() only after a successful on-chain receipt
   * - `optimistic-submitted`: call next() after mempool admission (named
   *   optimistic policy; a queued tx is still not described as confirmed)
   */
  settlementPolicy?: X402SettlementPolicy;
  confirmTimeoutMs?: number;
  confirmPollMs?: number;
  /**
   * Optional application-level consumption record. When omitted, the middleware
   * grants access once settlement succeeds without binding it to a request
   * (legacy behaviour). When provided, a confirmed nonce is consumed for exactly
   * one entitlement key; retries of the same request are idempotent, but the
   * same payment used for a different key is rejected.
   *
   * The store must expose atomic `claimOrGet`. Legacy get/put adapters are not
   * accepted and will not silently fall back to a race-prone write path.
   */
  consumptionStore?: X402ConsumptionStore;
  /**
   * Derive the entitlement key for a request. Defaults to req.path.
   * When path alone does not identify the purchased resource (query params,
   * body fields, tenant, etc.), provide a key that uniquely identifies the
   * purchase being authorized.
   */
  requestKey?: (req: X402Request) => string;
};

type ReqLike = { path: string; headers: Record<string, string | string[] | undefined> };
type ResLike = {
  status: (code: number) => ResLike;
  json: (body: unknown) => void;
};
type NextFn = () => void;

function resolvePrice(price: string | Record<string, string>, path: string): string {
  if (typeof price === 'string') return price;
  for (const [pattern, p] of Object.entries(price)) {
    if (path.startsWith(pattern) || path.includes(pattern)) return p;
  }
  const values = Object.values(price);
  if (values.length === 0) {
    throw WalletError.invalidAmount('createX402Middleware: price map is empty');
  }
  return values[0]!;
}

/**
 * Framework-agnostic X402 middleware factory (works with Express-style handlers).
 *
 * Default behaviour requires on-chain settlement (`settlement_tx` in the payment
 * payload). Verify-only access is not granted — use `wallet.payX402` to pay.
 */
export function createX402Middleware(config: X402MiddlewareConfig) {
  if (!config.payTo) {
    throw new WalletError('INVALID_ADDRESS', 'createX402Middleware: payTo is required');
  }
  assertAtomicConsumptionStore(config.consumptionStore);
  const client = X402Client.fromConnection(config.connection);
  const requireSettlement = config.requireSettlement !== false;
  const settlementPolicy: X402SettlementPolicy = config.settlementPolicy ?? 'receipt';

  return async function x402Middleware(req: ReqLike, res: ResLike, next: NextFn) {
    const header = req.headers['x-payment'];
    const paymentHeader = Array.isArray(header) ? header[0] : header;

    if (!paymentHeader) {
      const price = resolvePrice(config.price, req.path);
      const requirements = client.buildRequirements(config.payTo, price);
      return res.status(402).json({ error: 'Payment Required', requirements });
    }

    let payload: PaymentPayload;
    try {
      payload = JSON.parse(paymentHeader) as PaymentPayload;
    } catch {
      return res.status(400).json({ error: 'Malformed X-Payment header' });
    }

    try {
      const price = resolvePrice(config.price, req.path);
      const requirements = client.buildRequirements(config.payTo, price);
      const verifyResult = (await client.verify(requirements, payload)) as {
        valid?: boolean;
        reason?: string;
        nonce_used?: boolean;
      };
      const nonceUsed = verifyResult.nonce_used === true || isNonceAlreadyUsed(verifyResult.reason);

      if (!verifyResult.valid && !(nonceUsed && requireSettlement)) {
        return res.status(402).json({
          error: 'Invalid Payment',
          reason: verifyResult.reason,
        });
      }

      if (requireSettlement) {
        const settlementTx = payload.settlement_tx;
        if (!settlementTx || typeof settlementTx !== 'object') {
          return res.status(402).json({
            error: 'Settlement Required',
            reason:
              'X-Payment must include settlement_tx after verify; use wallet.payX402 to settle on-chain',
            requirements,
          });
        }
        const settleResult = await client.settle(requirements, payload, settlementTx);
        const granted = await grantAfterSettle(config, payload, settleResult, settlementPolicy);
        if (granted === true) {
          const consumptionError = await consumePayment(config, payload, req);
          if (consumptionError) {
            const status = consumptionError.error === 'Consumption Store Unavailable' ? 503 : 402;
            return res.status(status).json(consumptionError);
          }
          next();
          return;
        }
        return res.status(402).json(granted);
      }

      next();
    } catch (e) {
      if (isBridgeError(e)) {
        const status = rpcHttpStatus(e);
        if (
          priorAttemptAmbiguous(e.details) ||
          e.code === 'RPC_UNAVAILABLE' ||
          e.code === 'NETWORK' ||
          e.code === 'TIMEOUT' ||
          status === 408 ||
          status === 429 ||
          (status !== undefined && status >= 500)
        ) {
          return res.status(503).json({ error: 'Payment RPC Unavailable' });
        }
        if (status === 402) {
          return res.status(402).json({ error: 'Invalid Payment' });
        }
      }
      return res.status(400).json({ error: 'Malformed X-Payment header' });
    }
  };
}

function assertAtomicConsumptionStore(store: X402ConsumptionStore | undefined): void {
  if (!store) return;
  if (typeof store.claimOrGet !== 'function') {
    throw new WalletError(
      'INVALID_AMOUNT',
      'createX402Middleware: consumptionStore must implement atomic claimOrGet; ' +
        'legacy get/put adapters are not accepted because concurrent claims can double-grant',
    );
  }
}

function isNonceAlreadyUsed(reason?: string): boolean {
  return typeof reason === 'string' && /nonce already used/i.test(reason);
}

function settleConfirmed(result: X402SettleResult): boolean {
  return result.status === 'confirmed' || (result.success === true && result.status !== 'submitted');
}

function settleSubmitted(result: X402SettleResult): boolean {
  return result.status === 'submitted';
}

async function grantAfterSettle(
  config: X402MiddlewareConfig,
  payload: PaymentPayload,
  settleResult: X402SettleResult,
  policy: X402SettlementPolicy,
): Promise<true | { error: string; reason: string; status?: string }> {
  if (settleResult.status === 'failed' || (settleResult.error && !settleConfirmed(settleResult) && !settleSubmitted(settleResult))) {
    return {
      error: 'Settlement Failed',
      reason: settleResult.error || 'settle returned unsuccessful',
      status: settleResult.status,
    };
  }
  if (settleConfirmed(settleResult)) {
    return true;
  }
  if (settleSubmitted(settleResult) || settleResult.success === false) {
    if (policy === 'optimistic-submitted') {
      return true;
    }
    const wait = config.connection.waitForConfirmation;
    if (typeof wait !== 'function' || !settleResult.tx_hash || !payload.from) {
      return {
        error: 'Settlement Unconfirmed',
        reason:
          'settlement is only submitted (queued); payment-gated access requires a successful receipt unless settlementPolicy is optimistic-submitted',
        status: 'submitted',
      };
    }
    try {
      await wait.call(config.connection, {
        from: String(payload.from),
        nonceBefore: 0,
        hash: settleResult.tx_hash,
        timeoutMs: config.confirmTimeoutMs,
        pollMs: config.confirmPollMs,
      });
      return true;
    } catch (e) {
      return {
        error: 'Settlement Unconfirmed',
        reason: e instanceof Error ? e.message : 'settlement receipt not confirmed',
        status: 'submitted',
      };
    }
  }
  return {
    error: 'Settlement Failed',
    reason: settleResult.error || 'settle returned unsuccessful',
    status: settleResult.status,
  };
}

/**
 * Bind a confirmed payment to the specific service request it is purchasing.
 *
 * The consumption key is the payment's identity (payer + nonce); the stored
 * value is the entitlement key derived from the request. A retry of the same
 * request maps to the same entitlement key and is idempotent, but a confirmed
 * payment pointed at a different entitlement key is rejected — one real payment
 * cannot silently purchase repeated/unrelated requests.
 *
 * Claiming uses atomic claimOrGet so two concurrent distinct entitlements
 * cannot both observe absence and both grant access.
 */
async function consumePayment(
  config: X402MiddlewareConfig,
  payload: PaymentPayload,
  req: ReqLike,
): Promise<{ error: string; reason: string } | undefined> {
  const store = config.consumptionStore;
  if (!store) {
    // Legacy: no application-level consumption record configured.
    return undefined;
  }
  // The caller invokes this only after grantAfterSettle returned true, i.e. the
  // payment is confirmed (receipt policy) or admitted under the optimistic
  // policy. Do NOT re-derive confirmation from a settle result here: the result
  // is the pre-wait "submitted" admission, so re-checking it under the default
  // receipt policy would skip the consumption record and let a second request
  // re-claim the same confirmed payment.
  const expectedEntitlement = config.requestKey
    ? config.requestKey(req)
    : req.path;
  const consumptionKey = `x402:payment:${payload.from}:${payload.nonce}`;

  let winner: string;
  try {
    winner = await store.claimOrGet(consumptionKey, expectedEntitlement);
  } catch {
    return {
      error: 'Consumption Store Unavailable',
      reason: 'consumption store claim failed',
    };
  }

  if (winner === expectedEntitlement) {
    return undefined;
  }
  return {
    error: 'Payment Already Consumed',
    reason:
      'this payment identity was already consumed for a different request; it cannot purchase this request',
  };
}

export { fromSPLD, toSPLD };
export type { X402PayOpts };
