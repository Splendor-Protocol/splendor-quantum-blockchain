/**
 * SQPL (Splendor Quantum Private Lane) — zero-dependency client codec.
 *
 * Public surface consumed by rpc.ts:
 *   - PrivateRpcOptions / validatePrivateRpcOptions
 *   - OHTTP + HPKE   (./sqpl-ohttp.ts)
 *   - Binary HTTP    (./sqpl-bhttp.ts)
 *   - lossless tx JSON (./sqpl-json.ts)
 *
 * IMPORT RULE: this module must never import `rpc.ts` (rpc.ts imports it). Only errors.ts and
 * networks.ts — both leaf modules — are used. SSRF host policy is injected via `assertSafeUrl`
 * (rpc.ts passes `assertSafeRpcUrl`); a minimal built-in check applies when none is supplied.
 */
import { BridgeError } from '../../errors.js';
import { isLoopbackOrLocalhostUrl } from '../../networks.js';
import {
  OHTTP_AEAD_ID,
  OHTTP_KDF_ID,
  OHTTP_KEM_ID,
  RelayPath,
  parseOhttpKeys,
} from './sqpl-ohttp.js';

export * from './sqpl-ohttp.js';
export * from './sqpl-bhttp.js';
export * from './sqpl-json.js';

export type PrivateRpcOptions = {
  /** Relay base URL; normalized to end at `/sqpl/relay`. */
  relayUrl: string;
  /** RFC 9458 `application/ohttp-keys` collection: hex string (`ohttp_keys_hex`) or raw bytes. */
  gatewayKeyConfig: string | Uint8Array;
  /** Fixed target authority the gateway proxies to (`host[:port]`). */
  targetAuthority: string;
  /** Gateway key expiry (ISO string, Date, or epoch milliseconds). */
  expiresAt: string | Date | number;
  /** Expected chain id; every private submission is checked against it. */
  chainId: string;
};

export type ValidatePrivateRpcOptions = {
  /** Allow plain `http://` to non-loopback relays. Default false. */
  allowInsecureHttp?: boolean;
  /** Skip the cloud-metadata / link-local host block. Default false. */
  allowPrivateRpcHosts?: boolean;
  /** Host-safety hook; rpc.ts should pass `assertSafeRpcUrl`. Throws to reject. */
  assertSafeUrl?: (url: string, opts?: { allowPrivateRpcHosts?: boolean }) => void;
  /** Clock override for tests (epoch ms). */
  now?: number;
};

export type ValidatedPrivateRpc = {
  /** Normalized relay URL, always `<origin><prefix>/sqpl/relay`. */
  relayUrl: string;
  keyId: number;
  publicKey: Uint8Array;
  /** Lowercased `host[:port]`. */
  targetAuthority: string;
  expiresAtMs: number;
  chainId: string;
  /** Pinned HPKE suite. */
  suite: { kem: number; kdf: number; aead: number };
};

const AUTHORITY_RE =
  /^(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*|\[[0-9a-f:.]+\])(?::\d{1,5})?$/;

function bad(msg: string): BridgeError {
  return BridgeError.invalidParams(`SQPL private RPC: ${msg}`);
}

/** Minimal Node-side SSRF guard (scheme + cloud-metadata / link-local hosts). */
function defaultAssertSafeUrl(url: string, opts?: { allowPrivateRpcHosts?: boolean }): void {
  const u = new URL(url);
  if (u.protocol !== 'http:' && u.protocol !== 'https:') throw bad(`relay scheme blocked (${u.protocol})`);
  if (opts?.allowPrivateRpcHosts) return;
  const host = u.hostname.toLowerCase().replace(/^\[|\]$/g, '');
  const blocked =
    host === 'metadata' ||
    host === 'instance-data' ||
    host.endsWith('.internal') ||
    host === 'fd00:ec2::254' ||
    /^0x[0-9a-f]+$/i.test(host) ||
    /^169\.254\./.test(host) ||
    /^100\.100\.100\.200$/.test(host) ||
    /^fe[89ab][0-9a-f]:/.test(host) ||
    /^::(?:ffff:)?(?:169\.254\.|a9fe:)/.test(host);
  if (blocked) throw bad(`relay host blocked (SSRF/metadata): ${host}`);
}

function parseExpiresAt(v: string | Date | number): number {
  let ms: number;
  if (v instanceof Date) ms = v.getTime();
  else if (typeof v === 'number') ms = v;
  else if (typeof v === 'string' && v.trim()) ms = Date.parse(v.trim());
  else ms = NaN;
  if (!Number.isFinite(ms) || ms <= 0) throw bad('expiresAt is not a valid time');
  return Math.trunc(ms);
}

function normalizeRelayUrl(raw: string, allowInsecureHttp: boolean): string {
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    throw bad('relayUrl is not a valid URL');
  }
  if (u.username || u.password) throw bad('relayUrl must not contain credentials');
  if (u.search || u.hash) throw bad('relayUrl must not contain a query or fragment');
  if (u.protocol === 'https:') {
    // ok
  } else if (u.protocol === 'http:') {
    if (!allowInsecureHttp && !isLoopbackOrLocalhostUrl(u.href)) {
      throw bad('relayUrl must use https:// (pass allowInsecureHttp for non-loopback http)');
    }
  } else {
    throw bad(`relayUrl scheme not allowed (${u.protocol})`);
  }
  let path = u.pathname.replace(/\/+$/, '');
  if (!path.endsWith(RelayPath)) path += RelayPath;
  return `${u.origin}${path}`;
}

/**
 * Validate and normalize private-RPC options. Pure and synchronous; throws BridgeError.
 * Fail-closed: an expired gateway key is rejected up-front.
 */
export function validatePrivateRpcOptions(
  opts: PrivateRpcOptions,
  vopts: ValidatePrivateRpcOptions = {},
): ValidatedPrivateRpc {
  if (!opts || typeof opts !== 'object') throw bad('options are required');
  if (typeof opts.relayUrl !== 'string' || !opts.relayUrl.trim()) throw bad('relayUrl is required');

  const relayUrl = normalizeRelayUrl(opts.relayUrl.trim(), vopts.allowInsecureHttp === true);
  const safe = vopts.assertSafeUrl ?? defaultAssertSafeUrl;
  safe(relayUrl, { allowPrivateRpcHosts: vopts.allowPrivateRpcHosts });

  const chainId = typeof opts.chainId === 'string' ? opts.chainId.trim() : '';
  if (!chainId) throw bad('chainId is required');

  const authority = typeof opts.targetAuthority === 'string' ? opts.targetAuthority.trim().toLowerCase() : '';
  if (!authority || !AUTHORITY_RE.test(authority)) {
    throw bad('targetAuthority must be host[:port] with no scheme, path or credentials');
  }
  const port = /:(\d{1,5})$/.exec(authority)?.[1];
  if (port !== undefined && (Number(port) < 1 || Number(port) > 65535)) throw bad('targetAuthority port out of range');

  const expiresAtMs = parseExpiresAt(opts.expiresAt);
  if (expiresAtMs <= (vopts.now ?? Date.now())) throw bad('gateway key has expired — fetch a fresh key config');

  const { keyId, publicKey } = parseOhttpKeys(opts.gatewayKeyConfig);

  return {
    relayUrl,
    keyId,
    publicKey,
    targetAuthority: authority,
    expiresAtMs,
    chainId,
    suite: { kem: OHTTP_KEM_ID, kdf: OHTTP_KDF_ID, aead: OHTTP_AEAD_ID },
  };
}
