/**
 * Splendor QC RPC client (read + submit) with multi-URL retry / failover.
 *
 * @deprecated Removed in the next major version. Prefer {@link Connection} / {@link Transport}. SqRpc is the private
 * adapter behind RpcTransport — do not construct it in application code.
 */
import { BridgeError, wrapUnknown } from './errors.js';
import { assertAddress } from './address.js';
import { BRIDGE_CLIENT_VERSION } from './protocol.js';
import { CHAIN_ID } from './derive.js';
import { getDefaultNetwork, isLoopbackOrLocalhostUrl } from './networks.js';
import { MODULE_ROUTER_ADDRESS } from './addresses/index.js';
import type { ModuleCall } from './core/module-call.js';
import { encodeModuleCallHex } from './core/module-call.js';
import type { ChainIo } from './core/chain-io.js';
import { VerifyClient } from './verify.js';
import { ValidatorsClient } from './validators.js';
import { subscribe } from './core/subscribe.js';
import {
  type PrivateRpcOptions,
  type ValidatedPrivateRpc,
  validatePrivateRpcOptions,
  sealOhttpRequest,
  openOhttpResponse,
  encodeBhttpRequest,
  decodeBhttpResponse,
  preparePrivateSignedTx,
  RequestContentType,
  ResponseContentType,
} from './core/transport/sqpl.js';
import { fromUnits, toUnits } from './units.js';
import type {
  EstimateGasRequest,
  EstimateGasResponse,
  GetLogsResponse,
  LogFilter,
  Subscription,
  VerifyContractResponse,
  WsEvent,
  WsEventType,
} from './core/explorer-types.js';

export type RpcOptions = {
  /** Primary RPC URL (used if rpcUrls omitted). */
  rpcUrl?: string;
  /** Failover list for reads; first successful URL sticks for submits after accept. */
  rpcUrls?: string[];
  timeoutMs?: number;
  chainId?: string;
  /** Retries per URL on timeout / 5xx (default from network config). */
  retries?: number;
  /**
   * Allow link-local / cloud-metadata hosts (Node only). Default false.
   * Browser CORS still applies client-side.
   */
  allowPrivateRpcHosts?: boolean;
  /** Allow plain `http://` to non-loopback hosts. Default false. */
  allowInsecureHttp?: boolean;
  /**
   * Send `X-Request-Id` on every RPC call for log correlation. `true` generates a random id
   * per request; a function supplies your own. Default off. Browser apps need a node whose
   * CORS allow-list includes the header.
   */
  requestId?: boolean | (() => string);
  /**
   * SQPL private lane: tunnel allowlisted calls (balance, nonce, receipt, submit) through an
   * Oblivious HTTP relay. When set, `rpcUrl` / `rpcUrls` are ignored — there is never a direct
   * endpoint, failover, retry, or redirect.
   */
  privateRpc?: PrivateRpcOptions;
};

export type { PrivateRpcOptions };

/** Origin only — drops credentials, path and query (which may carry API keys) from error details. */
export function redactRpcUrl(url: string): string {
  try {
    return new URL(url).origin;
  } catch {
    return '[invalid url]';
  }
}

/**
 * IPv4 octets for a dotted host or an IPv4-mapped / compatible IPv6 host
 * (`::ffff:169.254.169.254`, which WHATWG URL normalizes to `::ffff:a9fe:a9fe`).
 */
function ipv4Octets(host: string): number[] | null {
  const dotted = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(host);
  if (dotted) return dotted.slice(1).map(Number);
  const mappedDotted = /^::(?:ffff:)?(\d{1,3}(?:\.\d{1,3}){3})$/.exec(host);
  if (mappedDotted) return ipv4Octets(mappedDotted[1]!);
  const mappedHex = /^::(?:ffff:)?([0-9a-f]{1,4}):([0-9a-f]{1,4})$/.exec(host);
  if (mappedHex) {
    const hi = parseInt(mappedHex[1]!, 16);
    const lo = parseInt(mappedHex[2]!, 16);
    return [hi >> 8, hi & 0xff, lo >> 8, lo & 0xff];
  }
  return null;
}

const METADATA_HOSTS = new Set([
  'metadata',
  'metadata.google.internal',
  'metadata.aws.internal',
  'instance-data',
  'fd00:ec2::254',
]);

/** Block SSRF-prone targets in Node (cloud metadata, link-local, file:). Localhost is allowed for local nodes. */
export function assertSafeRpcUrl(url: string, opts?: { allowPrivateRpcHosts?: boolean }): void {
  let u: URL;
  try {
    u = new URL(url);
  } catch {
    throw BridgeError.rpc(`Invalid RPC URL: ${redactRpcUrl(url)}`);
  }
  if (u.protocol !== 'http:' && u.protocol !== 'https:') {
    throw BridgeError.rpc(`RPC URL scheme blocked (${u.protocol})`);
  }
  const host = u.hostname.toLowerCase().replace(/^\[|\]$/g, '');
  if (opts?.allowPrivateRpcHosts) return;
  const blocked = () => BridgeError.rpc(`RPC host blocked (SSRF/metadata): ${host}`);
  if (METADATA_HOSTS.has(host) || host.endsWith('.internal') || /^0x[0-9a-f]+$/i.test(host)) {
    throw blocked();
  }
  const v4 = ipv4Octets(host);
  if (v4) {
    const [a, b, c, d] = v4;
    // Link-local (AWS/GCP/Azure metadata live here) and Alibaba Cloud metadata.
    if ((a === 169 && b === 254) || (a === 100 && b === 100 && c === 100 && d === 200)) throw blocked();
    return;
  }
  // IPv6 link-local fe80::/10.
  if (/^fe[89ab][0-9a-f]:/.test(host)) throw blocked();
}

export class SqRpc {
  readonly rpcUrls: string[];
  readonly timeoutMs: number;
  readonly chainId: string;
  readonly retries: number;
  /** Sticky URL after a successful submit (`stickyOnSuccess`). */
  private stickyUrl: string | null = null;
  /** Consecutive failovers that started on sticky — clear sticky after threshold. */
  private stickyFailStreak = 0;
  /** Coalesce identical in-flight GETs. */
  private inflight = new Map<string, Promise<any>>();
  private readonly requestIdOpt: RpcOptions['requestId'];
  /** Validated SQPL config; non-null switches every request onto the OHTTP relay. */
  private readonly privateMode: ValidatedPrivateRpc | null = null;
  /** Defensive copy of the caller's private options (for the `privateRpc` getter). */
  private readonly privateOptions: PrivateRpcOptions | null = null;

  constructor(options: RpcOptions = {}) {
    const defaults = getDefaultNetwork();
    if (options.privateRpc) {
      const cfg = clonePrivateOptions(options.privateRpc);
      const validated = validatePrivateRpcOptions(clonePrivateOptions(cfg), {
        allowInsecureHttp: options.allowInsecureHttp,
        allowPrivateRpcHosts: options.allowPrivateRpcHosts,
        assertSafeUrl: assertSafeRpcUrl,
      });
      const wantChain = options.chainId?.trim();
      if (wantChain && wantChain !== validated.chainId) {
        throw BridgeError.chainMismatch(wantChain, validated.chainId);
      }
      this.privateMode = validated;
      this.privateOptions = cfg;
      // Never touch the direct RPC defaults in private mode: the relay is the only endpoint.
      this.rpcUrls = [validated.relayUrl];
      this.chainId = validated.chainId;
      this.timeoutMs = options.timeoutMs ?? defaults.timeoutMs;
      this.retries = 0;
      this.requestIdOpt = undefined;
      return;
    }
    let list: string[];
    if (options.rpcUrls !== undefined) {
      list = options.rpcUrls
        .map((u) => String(u).trim().replace(/\/$/, ''))
        .filter(Boolean);
      if (!list.length) {
        throw BridgeError.rpc('rpcUrls must contain at least one non-empty URL');
      }
    } else if (options.rpcUrl !== undefined) {
      list = [options.rpcUrl.trim().replace(/\/$/, '')];
      if (!list[0]) {
        throw BridgeError.rpc('rpcUrl must be a non-empty URL');
      }
    } else {
      list = [...defaults.rpcUrls];
    }
    const isNode =
      typeof process !== 'undefined' &&
      process.versions != null &&
      process.versions.node != null;
    if (isNode) {
      for (const u of list) assertSafeRpcUrl(u, options);
    }
    if (!options.allowInsecureHttp) {
      for (const u of list) {
        if (u.startsWith('https://') || isLoopbackOrLocalhostUrl(u)) continue;
        throw BridgeError.rpc(
          `RPC URL must use https:// for non-loopback hosts (${redactRpcUrl(u)}). Pass allowInsecureHttp: true to override.`,
        );
      }
    }
    this.rpcUrls = list;
    this.timeoutMs = options.timeoutMs ?? defaults.timeoutMs;
    this.chainId = options.chainId || defaults.chainId || CHAIN_ID;
    this.retries = options.retries ?? defaults.retries;
    this.requestIdOpt = options.requestId;
  }

  private nextRequestId(): string | null {
    const opt = this.requestIdOpt;
    if (!opt) return null;
    if (typeof opt === 'function') {
      const id = String(opt()).trim();
      return /^[\w.:-]{1,128}$/.test(id) ? id : null;
    }
    const c = globalThis.crypto;
    if (c && typeof c.randomUUID === 'function') return c.randomUUID();
    const bytes = new Uint8Array(16);
    c?.getRandomValues?.(bytes);
    return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  }

  get rpcUrl(): string {
    return this.stickyUrl || this.rpcUrls[0];
  }

  /** A copy of the configured SQPL options when in private mode, else `undefined`. */
  get privateRpc(): PrivateRpcOptions | undefined {
    return this.privateOptions ? clonePrivateOptions(this.privateOptions) : undefined;
  }

  async getBalance(address: string): Promise<{
    address: string;
    balance: string;
    balance_spld: string;
    unit: string;
  }> {
    const canonical = assertAddress(address);
    const data = await this.get(`/balance/${encodeURIComponent(canonical)}`);
    return { ...data, balance_spld: toSPLD(data.balance) };
  }

  async getNonce(
    address: string,
    timeoutMs?: number,
  ): Promise<{ address: string; nonce: number }> {
    const canonical = assertAddress(address);
    return this.get(`/nonce/${encodeURIComponent(canonical)}`, timeoutMs);
  }

  async getStatus(): Promise<Record<string, unknown>> {
    return this.get('/status');
  }

  /** Connected peer list (Splendor node `/peers`). */
  async getPeers(): Promise<unknown> {
    return this.get('/peers');
  }

  async assertChainId(): Promise<void> {
    if (this.privateMode) {
      // /status is not on the private allowlist. The chain id is pinned in the SQPL config and
      // re-checked against every submitted tx, so only local key expiry can fail here.
      this.assertPrivateKeyFresh();
      return;
    }
    const status = await this.getStatus();
    const remote = String(status.chain_id ?? '').trim();
    // Fail-closed: missing/empty chain_id must not pass (SQDP-1).
    if (!remote) {
      throw BridgeError.chainMismatch('(missing)', this.chainId);
    }
    if (remote !== this.chainId) {
      throw BridgeError.chainMismatch(remote, this.chainId);
    }
  }

  async getLatestBlock(): Promise<unknown> {
    return this.get('/block/latest');
  }

  async getBlockByHeight(height: number | string): Promise<unknown> {
    const h = typeof height === 'number' ? (Number.isSafeInteger(height) && height >= 0 ? String(height) : '') : String(height).trim();
    if (!/^(0|[1-9]\d*)$/.test(h)) throw BridgeError.invalidParams('block height must be a non-negative integer');
    return this.get(`/block/${h}`);
  }

  async getBlockByHash(hash: string): Promise<unknown> {
    return this.get(`/block/hash/${encodeURIComponent(hash)}`);
  }

  async submitTransaction(signedTx: string | object): Promise<{ status: string; hash: string }> {
    let body: any;
    if (this.privateMode) {
      // Lossless path: the exact validated JSON text is sent; never JSON.parse/stringify a signed tx.
      body = preparePrivateSignedTx(signedTx, this.chainId);
    } else {
      body = typeof signedTx === 'string' ? JSON.parse(signedTx) : signedTx;
      const remote = body?.chain_id != null ? String(body.chain_id).trim() : '';
      if (!remote) {
        throw BridgeError.chainMismatch('(missing)', this.chainId);
      }
      if (remote !== this.chainId) {
        throw BridgeError.chainMismatch(remote, this.chainId);
      }
    }
    try {
      // A timed-out submit may already be in the mempool: never resend it, to this or another node.
      return await this.request('POST', '/tx/submit', body, true, undefined, false);
    } catch (e) {
      if (e instanceof BridgeError && e.code === 'RPC' && /fee too low/i.test(e.message)) {
        throw new BridgeError(
          'INVALID_FEE',
          e.message,
          e.details,
          'Network is busy — the fee is below the current minimum. Review again for a fresh estimate.',
        );
      }
      if (e instanceof BridgeError && e.code === 'RPC' && /duplicate (transaction|pending nonce)/i.test(e.message)) {
        throw new BridgeError(
          'RPC',
          e.message,
          e.details,
          'This transaction was already submitted — check your activity before sending again.',
        );
      }
      if (e instanceof BridgeError && e.code === 'TIMEOUT') {
        throw new BridgeError(
          'TIMEOUT',
          e.message,
          e.details,
          'The node did not answer in time. The transaction may still go through — check your activity before retrying.',
        );
      }
      throw e;
    }
  }

  async verifyCheck(instruction: object): Promise<{
    valid: boolean;
    reason?: string;
    digest?: string;
    signer?: string;
    instruction_id?: string;
    origin?: string;
    settlement_hint?: string;
    action?: string;
  }> {
    return this.post('/verify/check', instruction, false);
  }

  async verifyProof(instructionId: string, instance: string): Promise<Record<string, unknown>> {
    return new VerifyClient(this.chainIo()).proof(instructionId, instance);
  }

  async verifyAttest(signedTx: object): Promise<{ status: string; hash: string }> {
    return this.post('/verify/attest', { tx: signedTx }, true);
  }

  async verifySettle(signedTx: object): Promise<{ status: string; hash: string }> {
    return this.post('/verify/settle', { tx: signedTx }, true);
  }

  async listValidators(): Promise<{ validators: unknown[]; count: number; bond_spld: number }> {
    return new ValidatorsClient(this.chainIo()).list();
  }

  async getValidator(address: string): Promise<Record<string, unknown>> {
    return new ValidatorsClient(this.chainIo()).get(address);
  }

  /** This client as the get/post/moduleCall slice the verify and validators clients read through. */
  private chainIo(): ChainIo {
    return {
      get: <T>(path: string) => this.get(path) as Promise<T>,
      post: <T>(path: string, body: unknown, sticky = false) => this.post(path, body, sticky) as Promise<T>,
      moduleCall: <T>(envelope: ModuleCall) => this.moduleCall<T>(envelope),
    };
  }

  async x402Verify(
    requirements: object,
    payload: object,
  ): Promise<{ valid: boolean; reason?: string; nonce_used?: boolean }> {
    return this.post('/x402/verify', { requirements, payload }, false);
  }

  /**
   * Settle a verified X402 payment.
   *
   * settlementTx is the payer-signed TxX402 that actually moves the funds. The
   * node admits it to the mempool rather than mutating balances directly, so
   * the payment lands in a block and in the state root like any other
   * transaction. It is required: without it the node returns 400.
   */
  async x402Settle(
    requirements: object,
    payload: object,
    settlementTx: object,
  ): Promise<{
    success?: boolean;
    status?: 'submitted' | 'confirmed' | 'failed' | string;
    tx_hash?: string;
    error?: string;
  }> {
    return this.post('/x402/settle', { requirements, payload, settlement_tx: settlementTx }, true);
  }

  async getTx(hash: string): Promise<Record<string, unknown>> {
    const h = String(hash).replace(/^0x/i, '');
    return this.get(`/tx/${encodeURIComponent(h)}`);
  }

  async getTxReceipt(hash: string, timeoutMs?: number): Promise<Record<string, unknown>> {
    const h = String(hash).replace(/^0x/i, '');
    // Private lane always asks for string amounts so large values survive JSON.parse intact.
    const qs = this.privateMode ? '?amounts=string' : '';
    return this.get(`/tx/${encodeURIComponent(h)}/receipt${qs}`, timeoutMs);
  }

  async getContractInfo(address: string): Promise<Record<string, unknown>> {
    const canonical = assertAddress(address);
    return this.get(`/contract/${encodeURIComponent(canonical)}`);
  }

  async getSyncStatus(): Promise<Record<string, unknown>> {
    return this.get('/sync');
  }

  /** Read-only view call (eth_call analog). Native module reads return `decoded`. */
  async call(opts: {
    to: string;
    data: string | Uint8Array;
    from?: string;
    encoding?: 'hex' | 'base64';
    value?: string;
  }): Promise<{
    return_data?: string;
    gas_used?: number;
    reverted?: boolean;
    revert_reason?: string;
    decoded?: unknown;
  }> {
    let data: string;
    if (opts.data instanceof Uint8Array) {
      data =
        '0x' +
        Array.from(opts.data)
          .map((b) => b.toString(16).padStart(2, '0'))
          .join('');
    } else if (opts.data.startsWith('0x')) {
      data = opts.data;
    } else {
      data = '0x' + opts.data;
    }
    return this.post(
      '/call',
      {
        to: assertAddress(opts.to),
        data,
        from: opts.from ? assertAddress(opts.from) : undefined,
        encoding: opts.encoding || 'hex',
        value: opts.value || '0',
      },
      false,
    );
  }

  /** Execute a native module read via POST /call to the module router. */
  async moduleCall<T>(envelope: ModuleCall): Promise<T> {
    const res = await this.call({
      to: MODULE_ROUTER_ADDRESS,
      data: encodeModuleCallHex(envelope),
    });
    if (res && typeof res === 'object' && (res as { reverted?: boolean }).reverted === true) {
      const err =
        (res as { error?: string }).error ||
        (res as { revert_reason?: string }).revert_reason ||
        'module call reverted';
      throw BridgeError.rpc(`moduleCall reverted: ${err}`, res);
    }
    if (res == null || typeof res !== 'object' || !('decoded' in (res as object))) {
      throw BridgeError.rpc('moduleCall: missing decoded result', res);
    }
    const decoded = (res as { decoded: unknown }).decoded;
    if (decoded === undefined || decoded === null) {
      throw BridgeError.rpc('moduleCall: decoded result is empty', res);
    }
    return decoded as T;
  }

  async estimateGas(opts: EstimateGasRequest): Promise<EstimateGasResponse> {
    let data: string | undefined;
    if (opts.data instanceof Uint8Array) {
      data =
        '0x' +
        Array.from(opts.data)
          .map((b) => b.toString(16).padStart(2, '0'))
          .join('');
    } else {
      data = opts.data;
    }
    return this.post(
      '/estimate',
      {
        type: opts.type,
        from: opts.from ? assertAddress(opts.from) : undefined,
        to: opts.to ? assertAddress(opts.to) : undefined,
        data,
        encoding: opts.encoding || 'hex',
        value: opts.value || '0',
      },
      false,
    );
  }

  async getLogs(filter: LogFilter = {}): Promise<GetLogsResponse> {
    const params = new URLSearchParams();
    if (filter.address) params.set('address', assertAddress(filter.address));
    if (filter.from_block != null) params.set('from', String(filter.from_block));
    if (filter.to_block != null) params.set('to', String(filter.to_block));
    if (filter.topics?.length) params.set('topics', filter.topics.join(','));
    const qs = params.toString();
    return this.get(`/logs${qs ? `?${qs}` : ''}`);
  }

  async getContractCode(address: string): Promise<Record<string, unknown>> {
    const canonical = assertAddress(address);
    return this.get(`/contract/${encodeURIComponent(canonical)}/code`);
  }

  async getContractStorage(address: string, slot: string): Promise<Record<string, unknown>> {
    const canonical = assertAddress(address);
    const slotEnc = encodeURIComponent(slot.replace(/^0x/i, ''));
    return this.get(`/contract/${encodeURIComponent(canonical)}/storage/${slotEnc}`);
  }

  async verifyContract(
    address: string,
    source: string,
  ): Promise<VerifyContractResponse> {
    return this.post('/contract/verify', { address: assertAddress(address), source }, false);
  }

  async getAiStats(): Promise<Record<string, unknown>> {
    return this.get('/ai/stats');
  }

  subscribe(
    events: WsEventType | WsEventType[],
    onEvent: (ev: WsEvent) => void,
    onError?: (err: unknown) => void,
  ): Subscription {
    if (this.privateMode) throw BridgeError.privateRpcUnsupported('subscribe');
    const urls = this.orderedUrls();
    return subscribe(urls, events, onEvent, onError);
  }

  /** Soft readiness probe — assert chain id against any healthy RPC. */
  async probeNetwork(): Promise<{ ok: true; chainId: string } | { ok: false; error: BridgeError }> {
    try {
      await this.assertChainId();
      return { ok: true, chainId: this.chainId };
    } catch (e) {
      const err = wrapUnknown(e, 'RPC');
      return { ok: false, error: err };
    }
  }

  /**
   * Confirmation: prefer receipt index when `hash` is set; fall back to nonce advance.
   * Receipt path requires status === 1 (success); status === 0 throws TX_FAILED.
   * Transport failures (NETWORK/TIMEOUT/RPC_UNAVAILABLE) fail fast after a few consecutive polls —
   * they are not treated as “not indexed yet”.
   * Caveat (nonce-only path): another tx from the same account can advance the nonce.
   */
  async waitForConfirmation(opts: {
    from: string;
    nonceBefore: number;
    timeoutMs?: number;
    pollMs?: number;
    /** When set, poll GET /tx/{hash}/receipt first. */
    hash?: string;
    /** With `hash`: only a successful receipt confirms (no nonce-advance fallback). */
    requireReceipt?: boolean;
  }): Promise<{ confirmed: true; nonce: number; receipt?: Record<string, unknown> }> {
    const from = assertAddress(opts.from);
    const timeoutMs = opts.timeoutMs ?? 60_000;
    const pollMs = opts.pollMs ?? 1_000;
    const deadline = Date.now() + timeoutMs;
    const hash = opts.hash?.replace(/^0x/i, '');
    /** Cap each poll RPC so confirm wall-clock stays near timeoutMs. */
    const pollRequestTimeoutMs = Math.min(5_000, Math.max(1_500, Math.floor(timeoutMs / 12)));
    const MAX_INFRA = 3;
    const NONCE_FALLBACK_AFTER = 5;
    let consecutiveInfra = 0;
    let receiptMissingStreak = 0;

    const isInfra = (e: unknown): boolean => {
      if (!(e instanceof BridgeError)) return false;
      return (
        e.code === 'NETWORK' ||
        e.code === 'TIMEOUT' ||
        e.code === 'RPC_UNAVAILABLE' ||
        (e.code === 'RPC' && rpcHttpStatus(e) !== undefined && rpcHttpStatus(e)! >= 500)
      );
    };

    const isNotFound = (e: unknown): boolean => {
      if (!(e instanceof BridgeError) || e.code !== 'RPC') return false;
      const status = rpcHttpStatus(e);
      return status === 404;
    };

    while (Date.now() < deadline) {
      const remaining = deadline - Date.now();
      if (remaining <= 0) break;
      const attemptTimeout = Math.min(pollRequestTimeoutMs, remaining);

      if (hash) {
        try {
          const receipt = await this.getTxReceipt(hash, attemptTimeout);
          consecutiveInfra = 0;
          const statusRaw = receipt.status;
          let status: number | undefined;
          if (typeof statusRaw === 'number') {
            status = statusRaw;
          } else if (typeof statusRaw === 'string' && statusRaw !== '') {
            const lower = statusRaw.toLowerCase();
            if (lower === 'failed' || lower === 'failure' || lower === 'error' || lower === 'reverted') {
              status = 0;
            } else if (lower === 'success' || lower === 'ok' || lower === 'confirmed') {
              status = 1;
            } else {
              const n = Number(statusRaw);
              status = Number.isFinite(n) ? n : undefined;
            }
          }

          if (status === 0) {
            const errMsg =
              typeof receipt.error === 'string' && receipt.error
                ? receipt.error
                : 'transaction execution failed';
            throw BridgeError.txFailed(errMsg, receipt);
          }
          if (status === 1) {
            const { nonce } = await this.getNonce(from, attemptTimeout);
            return { confirmed: true, nonce, receipt };
          }
          receiptMissingStreak += 1;
        } catch (e) {
          if (e instanceof BridgeError && e.code === 'TX_FAILED') throw e;
          if (isInfra(e)) {
            consecutiveInfra += 1;
            if (consecutiveInfra >= MAX_INFRA) {
              throw BridgeError.rpcUnavailable(
                `RPC unavailable while confirming ${hash}: ${e instanceof Error ? e.message : String(e)}`,
                { cause: e, hash },
              );
            }
          } else if (isNotFound(e)) {
            consecutiveInfra = 0;
            receiptMissingStreak += 1;
          } else {
            // Other RPC (e.g. malformed) — treat as not indexed yet.
            consecutiveInfra = 0;
            receiptMissingStreak += 1;
          }
        }

        if (!opts.requireReceipt && receiptMissingStreak >= NONCE_FALLBACK_AFTER) {
          try {
            const { nonce } = await this.getNonce(from, attemptTimeout);
            consecutiveInfra = 0;
            if (nonce > opts.nonceBefore) {
              return { confirmed: true, nonce };
            }
          } catch (e) {
            if (isInfra(e)) {
              consecutiveInfra += 1;
              if (consecutiveInfra >= MAX_INFRA) {
                throw BridgeError.rpcUnavailable(
                  `RPC unavailable while confirming (nonce fallback): ${e instanceof Error ? e.message : String(e)}`,
                  { cause: e, hash },
                );
              }
            }
          }
        }
      } else {
        try {
          const { nonce } = await this.getNonce(from, attemptTimeout);
          consecutiveInfra = 0;
          if (nonce > opts.nonceBefore) {
            return { confirmed: true, nonce };
          }
        } catch (e) {
          if (isInfra(e)) {
            consecutiveInfra += 1;
            if (consecutiveInfra >= MAX_INFRA) {
              throw BridgeError.rpcUnavailable(
                `RPC unavailable while confirming: ${e instanceof Error ? e.message : String(e)}`,
                { cause: e },
              );
            }
          } else {
            throw wrapUnknown(e, 'RPC');
          }
        }
      }

      const sleepMs = Math.min(pollMs, Math.max(0, deadline - Date.now()));
      if (sleepMs <= 0) break;
      await new Promise((r) => setTimeout(r, sleepMs));
    }
    throw BridgeError.txNotConfirmed(
      `confirmation for ${from} did not complete within ${timeoutMs}ms` +
        (hash ? ` (hash ${hash})` : ` (nonce still <= ${opts.nonceBefore})`),
    );
  }

  private orderedUrls(): string[] {
    if (this.stickyUrl) {
      return [this.stickyUrl, ...this.rpcUrls.filter((u) => u !== this.stickyUrl)];
    }
    return [...this.rpcUrls];
  }

  private async get(path: string, timeoutMs?: number): Promise<any> {
    if (timeoutMs != null) {
      return this.request('GET', path, undefined, false, timeoutMs);
    }
    const key = `GET:${path}`;
    const existing = this.inflight.get(key);
    if (existing) return existing;
    const p = this.request('GET', path, undefined, false).finally(() => {
      this.inflight.delete(key);
    });
    this.inflight.set(key, p);
    return p;
  }

  private async post(path: string, body: unknown, stickyOnSuccess: boolean): Promise<any> {
    return this.request('POST', path, body, stickyOnSuccess);
  }

  /** Public GET for Transport adapters. */
  async transportGet<T>(path: string): Promise<T> {
    return this.get(path) as Promise<T>;
  }

  /** Public POST for Transport adapters. */
  async transportPost<T>(path: string, body: unknown, stickyOnSuccess = false): Promise<T> {
    return this.post(path, body, stickyOnSuccess) as Promise<T>;
  }

  /** Fail-closed local expiry check for the pinned gateway key (zero network). */
  private assertPrivateKeyFresh(): ValidatedPrivateRpc {
    const pm = this.privateMode;
    if (!pm) throw BridgeError.invalidParams('SQPL private RPC is not configured');
    if (Date.now() >= pm.expiresAtMs) {
      throw BridgeError.invalidParams(
        'SQPL private RPC: gateway key has expired — fetch a fresh key config',
      );
    }
    return pm;
  }

  /**
   * One OHTTP round trip through the relay. No retries, no failover, no redirects, no bridge /
   * request-id headers. A POST /tx/submit whose fate cannot be determined throws TX_OUTCOME_UNKNOWN.
   */
  private async privateRequest(
    method: 'GET' | 'POST',
    path: string,
    body: unknown | undefined,
    _stickyOnSuccess: boolean,
    timeoutOverrideMs?: number,
    _retryOnTimeout?: boolean,
  ): Promise<any> {
    const pm = this.assertPrivateKeyFresh();
    const target = normalizePrivatePath(method, path);
    const isSubmit = method === 'POST';

    let bodyBytes: Uint8Array | undefined;
    if (isSubmit) {
      // Exact validated text → UTF-8; never JSON.stringify (that would re-encode a string body).
      const raw = preparePrivateSignedTx(body as string | object, pm.chainId);
      bodyBytes = new TextEncoder().encode(raw);
    }

    const plain = encodeBhttpRequest({
      method,
      scheme: 'https',
      authority: pm.targetAuthority,
      path: target.pathname,
      query: target.query,
      headers: isSubmit ? { 'Content-Type': 'application/json' } : undefined,
      body: bodyBytes,
    });
    const { wire, context } = await sealOhttpRequest(
      { keyId: pm.keyId, publicKey: pm.publicKey },
      plain,
    );

    // Anything below may have reached the gateway: a submit is ambiguous unless proven otherwise.
    const unknownOutcome = (reason: string, msg: string, extra?: Record<string, unknown>) =>
      BridgeError.txOutcomeUnknown(`SQPL private submit outcome unknown: ${msg}`, {
        reason,
        relay: redactRpcUrl(pm.relayUrl),
        ...extra,
      });

    const timeoutMs = timeoutOverrideMs ?? this.timeoutMs;
    let res: Response;
    let resBytes: Uint8Array;
    try {
      ({ res, bytes: resBytes } = await fetchBytesWithTimeout(
        pm.relayUrl,
        {
          method: 'POST',
          redirect: 'error',
          headers: { 'Content-Type': RequestContentType, Accept: ResponseContentType },
          body: wire as unknown as BodyInit,
        },
        timeoutMs,
      ));
    } catch (e) {
      if (isSubmit && e instanceof BridgeError && (e.code === 'TIMEOUT' || e.code === 'NETWORK')) {
        throw unknownOutcome(e.code === 'TIMEOUT' ? 'timeout' : 'network', e.message);
      }
      throw e;
    }

    const status = res.status;
    if (status >= 500) {
      if (isSubmit) throw unknownOutcome('relay_5xx', `relay answered ${status}`, { status });
      throw BridgeError.rpc(`SQPL relay ${target.pathname} failed (${status})`, { status });
    }
    if (status >= 400) {
      throw BridgeError.rpc(
        status === 409
          ? 'SQPL relay rejected the request (409): duplicate or replayed sealed envelope'
          : `SQPL relay rejected ${method} ${target.pathname} (${status})`,
        { status },
      );
    }
    const ctype = (res.headers.get('content-type') ?? '').split(';')[0]!.trim().toLowerCase();
    if (!res.ok || ctype !== ResponseContentType) {
      if (isSubmit) throw unknownOutcome('bad_response', 'relay answer was not an OHTTP response', { status });
      throw BridgeError.rpc(`SQPL relay ${target.pathname}: unexpected non-OHTTP response (${status})`, {
        status,
      });
    }

    let inner: ReturnType<typeof decodeBhttpResponse>;
    try {
      inner = decodeBhttpResponse(await openOhttpResponse(context, resBytes));
    } catch {
      if (isSubmit) throw unknownOutcome('unopenable', 'could not open the sealed response', { status });
      throw BridgeError.rpc(`SQPL ${target.pathname}: could not open the sealed response`, { status });
    }

    const text = new TextDecoder().decode(inner.body);
    let json: any;
    let parsed = false;
    try {
      json = JSON.parse(text);
      parsed = true;
    } catch {
      /* handled below */
    }

    if (inner.status < 200 || inner.status > 299) {
      const short =
        parsed && json && typeof json === 'object' && typeof json.error === 'string'
          ? String(json.error).slice(0, 120)
          : undefined;
      if (inner.status === 409) {
        throw BridgeError.rpc(
          `SQPL gateway rejected ${target.pathname} (409): duplicate or replayed sealed envelope` +
            (short ? ` — ${short}` : ''),
          { status: 409 },
        );
      }
      throw BridgeError.rpc(
        short
          ? `SQC RPC ${target.pathname}: ${inner.status} ${short}`
          : `SQC RPC ${target.pathname} failed (${inner.status})`,
        { status: inner.status },
      );
    }
    if (!parsed) {
      if (isSubmit) {
        throw unknownOutcome('bad_json', 'gateway answered 2xx with a non-JSON body', {
          status: inner.status,
        });
      }
      throw BridgeError.rpc(`SQC RPC ${target.pathname} returned invalid JSON (${inner.status})`, {
        status: inner.status,
      });
    }
    return json;
  }

  private async request(
    method: 'GET' | 'POST',
    path: string,
    body: unknown | undefined,
    stickyOnSuccess: boolean,
    timeoutOverrideMs?: number,
    retryOnTimeout = true,
  ): Promise<any> {
    if (this.privateMode) {
      return this.privateRequest(method, path, body, stickyOnSuccess, timeoutOverrideMs, retryOnTimeout);
    }
    const urls = this.orderedUrls();
    let lastError: unknown;
    const timeoutMs = timeoutOverrideMs ?? this.timeoutMs;
    const stickyAtStart = this.stickyUrl;
    const requestId = this.nextRequestId();

    for (const base of urls) {
      for (let attempt = 0; attempt <= this.retries; attempt++) {
        try {
          const init: RequestInit = {
            method,
            // A redirect could bounce a vetted RPC URL to a metadata or internal host.
            redirect: 'error',
            headers: {
              Accept: 'application/json',
              'X-SQC-Bridge': BRIDGE_CLIENT_VERSION,
              ...(requestId ? { 'X-Request-Id': requestId } : {}),
              ...(method === 'POST'
                ? { 'Content-Type': 'application/json' }
                : {}),
            },
          };
          if (method === 'POST') init.body = JSON.stringify(body);

          const { res, text } = await fetchTextWithTimeout(base + path, init, timeoutMs);

          if (res.status >= 500 && attempt < this.retries) {
            await sleep(retryDelay(attempt));
            continue;
          }

          const json = parseResponse(res, text, path);
          if (stickyOnSuccess) {
            this.stickyUrl = base;
            this.stickyFailStreak = 0;
          } else if (!stickyAtStart || base === stickyAtStart) {
            // Success on sticky (or no sticky) clears the fail streak.
            // Success after failover away from sticky must NOT reset the streak —
            // three consecutive sticky failovers clear sticky preference.
            this.stickyFailStreak = 0;
          }
          return json;
        } catch (e) {
          lastError = e;
          if (e instanceof BridgeError && e.code === 'RPC') {
            const status = rpcHttpStatus(e);
            if (status !== undefined && status >= 400 && status < 500) {
              throw e;
            }
            if (status !== undefined && status >= 500) {
              if (attempt < this.retries) {
                await sleep(retryDelay(attempt));
                continue;
              }
              break;
            }
            throw e;
          }
          if (!retryOnTimeout && e instanceof BridgeError && e.code === 'TIMEOUT') throw e;
          const retryable =
            e instanceof BridgeError &&
            (e.code === 'TIMEOUT' || e.code === 'NETWORK');
          if (retryable && attempt < this.retries) {
            await sleep(retryDelay(attempt));
            continue;
          }
          if (retryable) {
            break;
          }
          throw wrapUnknown(e, 'RPC');
        }
      }
      // Failed over away from sticky — track streak.
      if (stickyAtStart && base === stickyAtStart) {
        this.stickyFailStreak += 1;
        if (this.stickyFailStreak >= 3) {
          this.stickyUrl = null;
          this.stickyFailStreak = 0;
        }
      }
    }
    throw BridgeError.rpcUnavailable(
      `All RPC endpoints failed for ${method} ${path}` +
        (lastError instanceof Error ? `: ${lastError.message}` : ''),
      { tried: urls.map(redactRpcUrl), cause: lastError },
    );
  }
}

export function toSPLD(units: string | number | bigint): string {
  // Display helper: up to 6 fraction digits (same trimming rules as pre-harden).
  const full = toUnits(units, 18);
  const [whole, frac = '0'] = full.split('.');
  const frac18 = frac.padEnd(18, '0').slice(0, 18);
  const fracStr = frac18.replace(/0+$/, '') || '0';
  return `${whole}.${fracStr.slice(0, 6)}`;
}

export function fromSPLD(spld: string | number): string {
  return fromUnits(spld, 18);
}

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

/** Linear retry delay with up to 50% jitter so many clients do not retry in lockstep. */
function retryDelay(attempt: number): number {
  const base = 100 * (attempt + 1);
  return Math.round(base + Math.random() * base * 0.5);
}

/** The deadline covers the body too, so a node that stalls mid-response cannot hang the caller. */
async function fetchTextWithTimeout(
  url: string,
  options: RequestInit,
  timeoutMs: number,
): Promise<{ res: Response; text: string }> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const res = await fetch(url, { ...options, signal: controller.signal });
    const text = await Promise.race([
      res.text(),
      new Promise<never>((_, reject) => {
        if (controller.signal.aborted) reject(abortError());
        controller.signal.addEventListener('abort', () => reject(abortError()), { once: true });
      }),
    ]);
    return { res, text };
  } catch (e) {
    if (e instanceof Error && e.name === 'AbortError') {
      throw BridgeError.timeout(`RPC request timed out after ${timeoutMs}ms`);
    }
    throw BridgeError.network(e instanceof Error ? e.message : String(e));
  } finally {
    clearTimeout(timer);
  }
}

/** Same deadline semantics as {@link fetchTextWithTimeout}, but the body is read as raw bytes. */
async function fetchBytesWithTimeout(
  url: string,
  options: RequestInit,
  timeoutMs: number,
): Promise<{ res: Response; bytes: Uint8Array }> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const res = await fetch(url, { ...options, signal: controller.signal });
    const buf = await Promise.race([
      res.arrayBuffer(),
      new Promise<never>((_, reject) => {
        if (controller.signal.aborted) reject(abortError());
        controller.signal.addEventListener('abort', () => reject(abortError()), { once: true });
      }),
    ]);
    return { res, bytes: new Uint8Array(buf) };
  } catch (e) {
    if (e instanceof Error && e.name === 'AbortError') {
      throw BridgeError.timeout(`RPC request timed out after ${timeoutMs}ms`);
    }
    throw BridgeError.network(e instanceof Error ? e.message : String(e));
  } finally {
    clearTimeout(timer);
  }
}

function clonePrivateOptions(o: PrivateRpcOptions): PrivateRpcOptions {
  return {
    ...o,
    gatewayKeyConfig:
      o.gatewayKeyConfig instanceof Uint8Array ? o.gatewayKeyConfig.slice() : o.gatewayKeyConfig,
    expiresAt: o.expiresAt instanceof Date ? new Date(o.expiresAt.getTime()) : o.expiresAt,
  };
}

// Addresses may arrive URL-encoded (`SQ%3A…`) because callers use encodeURIComponent.
const PRIVATE_ADDR = 'SQ(?::|%3[Aa])[0-9a-fA-F]{64}';
const PRIVATE_BALANCE_RE = new RegExp(`^/balance/${PRIVATE_ADDR}$`);
const PRIVATE_NONCE_RE = new RegExp(`^/nonce/${PRIVATE_ADDR}$`);
const PRIVATE_RECEIPT_RE = /^\/tx\/[0-9a-fA-F]{64}\/receipt$/;
const PRIVATE_RECEIPT_QUERY = 'amounts=string';

/**
 * Allowlist for the private lane: balance, nonce, receipt (`?amounts=string` enforced) and submit.
 * Anything else throws {@link BridgeError.privateRpcUnsupported} before any network I/O.
 */
function normalizePrivatePath(
  method: 'GET' | 'POST',
  path: string,
): { pathname: string; query?: string } {
  const shown = (p: unknown) => `${method} ${String(p).slice(0, 64)}`;
  if (typeof path !== 'string' || path.includes('#')) throw BridgeError.privateRpcUnsupported(shown(path));
  const qi = path.indexOf('?');
  const pathname = qi === -1 ? path : path.slice(0, qi);
  const query = qi === -1 ? undefined : path.slice(qi + 1);

  if (method === 'GET') {
    if (PRIVATE_RECEIPT_RE.test(pathname)) {
      if (query !== undefined && query !== PRIVATE_RECEIPT_QUERY) {
        throw BridgeError.privateRpcUnsupported(shown(path));
      }
      return { pathname, query: PRIVATE_RECEIPT_QUERY };
    }
    if ((PRIVATE_BALANCE_RE.test(pathname) || PRIVATE_NONCE_RE.test(pathname)) && query === undefined) {
      return { pathname };
    }
  } else if (method === 'POST' && pathname === '/tx/submit' && query === undefined) {
    return { pathname };
  }
  throw BridgeError.privateRpcUnsupported(shown(pathname));
}

function rpcHttpStatus(e: BridgeError): number | undefined {
  const d = e.details;
  if (d && typeof d === 'object' && d !== null && 'status' in d) {
    const s = (d as { status: unknown }).status;
    if (typeof s === 'number') return s;
  }
  return undefined;
}

function abortError(): Error {
  const e = new Error('aborted');
  e.name = 'AbortError';
  return e;
}

function parseResponse(res: Response, text: string, path: string): any {
  let json: any;
  try {
    json = JSON.parse(text);
  } catch {
    throw BridgeError.rpc(`SQC RPC ${path} failed (${res.status})`, {
      status: res.status,
    });
  }
  if (!res.ok) {
    const short =
      json && typeof json === 'object' && typeof json.error === 'string'
        ? String(json.error).slice(0, 120)
        : undefined;
    throw BridgeError.rpc(
      short ? `SQC RPC ${path}: ${res.status} ${short}` : `SQC RPC ${path} failed (${res.status})`,
      { status: res.status },
    );
  }
  return json;
}
