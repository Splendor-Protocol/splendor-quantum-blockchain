/**
 * SQPL — RFC 9458 Oblivious HTTP client over RFC 9180 HPKE (Base mode).
 *
 * Pinned suite (matches internal/sqpl/ohttp.go `pilotSuite`):
 *   KEM  = 0x0020  DHKEM(X25519, HKDF-SHA256)
 *   KDF  = 0x0001  HKDF-SHA256
 *   AEAD = 0x0001  AES-128-GCM
 *
 * Zero new dependencies: @noble/curves (x25519), @noble/hashes (sha256/hkdf), WebCrypto (AES-GCM).
 * AES-GCM is only available asynchronously via WebCrypto, so seal/open are Promise-returning.
 */
import { x25519 } from '@noble/curves/ed25519';
import { sha256 } from '@noble/hashes/sha256';
import { expand as hkdfExpand, extract as hkdfExtract } from '@noble/hashes/hkdf';
import { concatBytes, hexToBytes, randomBytes } from '@noble/hashes/utils';
import { BridgeError } from '../../errors.js';

// ── Wire constants (mirror internal/sqpl/ohttp.go) ──────────────────────────
export const RelayPath = '/sqpl/relay';
export const GatewayPath = '/sqpl/gateway';
export const RequestContentType = 'message/ohttp-req';
export const ResponseContentType = 'message/ohttp-res';
export const OHTTP_REQUEST_LABEL = 'message/bhttp request';
export const OHTTP_RESPONSE_LABEL = 'message/bhttp response';

export const OHTTP_KEM_ID = 0x0020;
export const OHTTP_KDF_ID = 0x0001;
export const OHTTP_AEAD_ID = 0x0001;

const NK = 16; // AES-128 key
const NN = 12; // AES-GCM nonce
const NH = 32; // SHA-256
const NPK = 32; // X25519 public key / enc
const NSECRET = 32; // KEM shared secret
const TAG = 16;
const RESPONSE_NONCE_LEN = Math.max(NK, NN); // RFC 9458 §4.4
const REQUEST_HEADER_LEN = 7;

const te = new TextEncoder();
const VERSION_LABEL = te.encode('HPKE-v1');

function u16(n: number): Uint8Array {
  return Uint8Array.of((n >>> 8) & 0xff, n & 0xff);
}

const SUITE_ID_KEM = concatBytes(te.encode('KEM'), u16(OHTTP_KEM_ID));
const SUITE_ID = concatBytes(
  te.encode('HPKE'),
  u16(OHTTP_KEM_ID),
  u16(OHTTP_KDF_ID),
  u16(OHTTP_AEAD_ID),
);

function bad(msg: string): BridgeError {
  return BridgeError.invalidParams(`SQPL OHTTP: ${msg}`);
}

function bs(u: Uint8Array): BufferSource {
  return u as unknown as BufferSource;
}

function getSubtle(): SubtleCrypto {
  const subtle = (globalThis as { crypto?: Crypto }).crypto?.subtle;
  if (!subtle) throw bad('WebCrypto (crypto.subtle) is unavailable in this runtime');
  return subtle;
}

// ── RFC 9180 §4 labeled KDF ─────────────────────────────────────────────────
function labeledExtract(
  suiteId: Uint8Array,
  salt: Uint8Array | undefined,
  label: string,
  ikm: Uint8Array,
): Uint8Array {
  const labeled = concatBytes(VERSION_LABEL, suiteId, te.encode(label), ikm);
  return hkdfExtract(sha256, labeled, salt);
}

function labeledExpand(
  suiteId: Uint8Array,
  prk: Uint8Array,
  label: string,
  info: Uint8Array,
  length: number,
): Uint8Array {
  const labeled = concatBytes(u16(length), VERSION_LABEL, suiteId, te.encode(label), info);
  return hkdfExpand(sha256, prk, labeled, length);
}

// ── RFC 9180 §4.1 DHKEM(X25519, HKDF-SHA256) ────────────────────────────────
function dh(sk: Uint8Array, pk: Uint8Array): Uint8Array {
  const out = x25519.getSharedSecret(sk, pk);
  let nonZero = 0;
  for (const b of out) nonZero |= b;
  if (nonZero === 0) throw bad('invalid X25519 point (all-zero shared secret)');
  return out;
}

function extractAndExpand(dhOut: Uint8Array, kemContext: Uint8Array): Uint8Array {
  const eaePrk = labeledExtract(SUITE_ID_KEM, undefined, 'eae_prk', dhOut);
  return labeledExpand(SUITE_ID_KEM, eaePrk, 'shared_secret', kemContext, NSECRET);
}

/** Encap(pkR) with a caller-supplied ephemeral private key. */
function encap(pkR: Uint8Array, skE: Uint8Array): { sharedSecret: Uint8Array; enc: Uint8Array } {
  const enc = x25519.getPublicKey(skE);
  const sharedSecret = extractAndExpand(dh(skE, pkR), concatBytes(enc, pkR));
  return { sharedSecret, enc };
}

/** Decap(enc, skR). */
function decap(enc: Uint8Array, skR: Uint8Array): Uint8Array {
  if (enc.length !== NPK) throw bad('invalid encapsulated key length');
  const pkR = x25519.getPublicKey(skR);
  return extractAndExpand(dh(skR, enc), concatBytes(enc, pkR));
}

// ── RFC 9180 §5.1 Base-mode key schedule ────────────────────────────────────
type HpkeContext = {
  key: Uint8Array;
  baseNonce: Uint8Array;
  exporterSecret: Uint8Array;
};

function keySchedule(sharedSecret: Uint8Array, info: Uint8Array): HpkeContext {
  const empty = new Uint8Array(0);
  const pskIdHash = labeledExtract(SUITE_ID, undefined, 'psk_id_hash', empty);
  const infoHash = labeledExtract(SUITE_ID, undefined, 'info_hash', info);
  const ksContext = concatBytes(Uint8Array.of(0x00), pskIdHash, infoHash); // mode_base = 0
  const secret = labeledExtract(SUITE_ID, sharedSecret, 'secret', empty);
  return {
    key: labeledExpand(SUITE_ID, secret, 'key', ksContext, NK),
    baseNonce: labeledExpand(SUITE_ID, secret, 'base_nonce', ksContext, NN),
    exporterSecret: labeledExpand(SUITE_ID, secret, 'exp', ksContext, NH),
  };
}

function hpkeExport(ctx: HpkeContext, exporterContext: Uint8Array, length: number): Uint8Array {
  return labeledExpand(SUITE_ID, ctx.exporterSecret, 'sec', exporterContext, length);
}

async function aesGcm(
  mode: 'encrypt' | 'decrypt',
  key: Uint8Array,
  nonce: Uint8Array,
  data: Uint8Array,
): Promise<Uint8Array> {
  const subtle = getSubtle();
  const k = await subtle.importKey('raw', bs(key), { name: 'AES-GCM' }, false, [mode]);
  const params = { name: 'AES-GCM', iv: bs(nonce), tagLength: TAG * 8 } as AesGcmParams;
  try {
    const out = await subtle[mode](params, k, bs(data));
    return new Uint8Array(out);
  } catch {
    // Never surface WebCrypto internals; an auth failure is just "bad ciphertext".
    throw bad(mode === 'decrypt' ? 'authentication failed' : 'AEAD seal failed');
  }
}

// ── RFC 9458 §3 key configuration ───────────────────────────────────────────
export type OhttpKeys = { keyId: number; publicKey: Uint8Array };

function toBytes(config: string | Uint8Array): Uint8Array {
  if (typeof config !== 'string') return config;
  const hex = config.trim().replace(/^0x/i, '');
  if (!hex || hex.length % 2 !== 0 || !/^[0-9a-fA-F]+$/.test(hex)) {
    throw bad('gatewayKeyConfig must be a non-empty even-length hex string');
  }
  return hexToBytes(hex);
}

/**
 * Parse an `application/ohttp-keys` collection (a sequence of u16-length-prefixed key
 * configs, RFC 9458 §3) and select the first config that supports the pinned suite.
 */
export function parseOhttpKeys(config: string | Uint8Array): OhttpKeys {
  const buf = toBytes(config);
  if (buf.length === 0 || buf.length > 64 * 1024) throw bad('invalid key configuration size');
  let off = 0;
  let selected: OhttpKeys | null = null;
  while (off < buf.length) {
    if (off + 2 > buf.length) throw bad('truncated key configuration length');
    const len = (buf[off]! << 8) | buf[off + 1]!;
    off += 2;
    if (len === 0 || off + len > buf.length) throw bad('truncated key configuration');
    const cfg = buf.subarray(off, off + len);
    off += len;
    // key_id(1) kem_id(2) public_key(Npk) cipher_suites_len(2) suites(4*n)
    if (cfg.length < 1 + 2 + 2) throw bad('malformed key configuration');
    const keyId = cfg[0]!;
    const kem = (cfg[1]! << 8) | cfg[2]!;
    if (kem !== OHTTP_KEM_ID) continue; // unknown KEM: public key length is unknowable; skip
    if (cfg.length < 3 + NPK + 2) throw bad('malformed key configuration');
    const publicKey = cfg.slice(3, 3 + NPK);
    const suitesLen = (cfg[3 + NPK]! << 8) | cfg[4 + NPK]!;
    if (suitesLen === 0 || suitesLen % 4 !== 0 || 3 + NPK + 2 + suitesLen !== cfg.length) {
      throw bad('malformed key configuration cipher suites');
    }
    let supported = false;
    for (let i = 5 + NPK; i < cfg.length; i += 4) {
      const kdf = (cfg[i]! << 8) | cfg[i + 1]!;
      const aead = (cfg[i + 2]! << 8) | cfg[i + 3]!;
      if (kdf === OHTTP_KDF_ID && aead === OHTTP_AEAD_ID) supported = true;
    }
    if (supported && !selected) selected = { keyId, publicKey };
  }
  if (!selected) {
    throw bad('no key configuration supports X25519-HKDF-SHA256 / HKDF-SHA256 / AES-128-GCM');
  }
  return selected;
}

// ── Client side ─────────────────────────────────────────────────────────────
/** State the client must keep to decrypt the matching response. */
export type OhttpSenderContext = {
  /** Encapsulated ephemeral public key (32 bytes). */
  enc: Uint8Array;
  /** HPKE Export("message/bhttp response", Nk). */
  responseSecret: Uint8Array;
};

function requestHeader(keyId: number): Uint8Array {
  return concatBytes(Uint8Array.of(keyId), u16(OHTTP_KEM_ID), u16(OHTTP_KDF_ID), u16(OHTTP_AEAD_ID));
}

function requestInfo(hdr: Uint8Array): Uint8Array {
  return concatBytes(te.encode(OHTTP_REQUEST_LABEL), Uint8Array.of(0x00), hdr);
}

/**
 * Encapsulate a binary HTTP request:
 *   keyID(1) || kem(2) || kdf(2) || aead(2) || enc(32) || AEAD-Seal(bhttp request)
 *
 * `opts.ephemeralPrivateKey` is a deterministic test hook only — never pass it in production.
 */
export async function sealOhttpRequest(
  keys: OhttpKeys,
  plaintext: Uint8Array,
  opts?: { ephemeralPrivateKey?: Uint8Array },
): Promise<{ wire: Uint8Array; context: OhttpSenderContext }> {
  if (keys.publicKey.length !== NPK) throw bad('invalid gateway public key');
  if (!Number.isInteger(keys.keyId) || keys.keyId < 0 || keys.keyId > 255) throw bad('invalid key id');
  const skE = opts?.ephemeralPrivateKey ?? randomBytes(32);
  if (skE.length !== 32) throw bad('ephemeral private key must be 32 bytes');
  const hdr = requestHeader(keys.keyId);
  const { sharedSecret, enc } = encap(keys.publicKey, skE);
  const ctx = keySchedule(sharedSecret, requestInfo(hdr));
  // Single-message context: seq = 0, so nonce == base_nonce. AAD is empty (RFC 9458 §4.3 passes it to Seal as "").
  const ct = await aesGcm('encrypt', ctx.key, ctx.baseNonce, plaintext);
  return {
    wire: concatBytes(hdr, enc, ct),
    context: { enc, responseSecret: hpkeExport(ctx, te.encode(OHTTP_RESPONSE_LABEL), NK) },
  };
}

function responseAead(enc: Uint8Array, responseSecret: Uint8Array, responseNonce: Uint8Array) {
  const prk = hkdfExtract(sha256, responseSecret, concatBytes(enc, responseNonce));
  return {
    key: hkdfExpand(sha256, prk, te.encode('key'), NK),
    nonce: hkdfExpand(sha256, prk, te.encode('nonce'), NN),
  };
}

/** Decrypt `response_nonce(16) || ct` into the bHTTP response bytes. */
export async function openOhttpResponse(
  context: OhttpSenderContext,
  wire: Uint8Array,
): Promise<Uint8Array> {
  if (wire.length < RESPONSE_NONCE_LEN + TAG) throw bad('response too short');
  const responseNonce = wire.subarray(0, RESPONSE_NONCE_LEN);
  const ct = wire.subarray(RESPONSE_NONCE_LEN);
  const { key, nonce } = responseAead(context.enc, context.responseSecret, responseNonce);
  return aesGcm('decrypt', key, nonce, ct);
}

// ── Gateway-side helpers (test hooks; used to verify RFC 9458 Appendix A) ────
/** Gateway-side state needed to seal a response. Mirrors twoway.RequestOpener. */
export type OhttpGatewayContext = OhttpSenderContext;

/**
 * Decrypt an OHTTP request with the gateway private key (RFC 9458 §4.3).
 * Test/interop helper — not used by the SDK transport path.
 */
export async function openOhttpRequestAsGateway(
  privateKey: Uint8Array,
  wire: Uint8Array,
  expect?: { keyId?: number },
): Promise<{ keyId: number; plaintext: Uint8Array; context: OhttpGatewayContext }> {
  if (wire.length < REQUEST_HEADER_LEN + NPK + TAG) throw bad('request too short');
  const hdr = wire.subarray(0, REQUEST_HEADER_LEN);
  const kem = (hdr[1]! << 8) | hdr[2]!;
  const kdf = (hdr[3]! << 8) | hdr[4]!;
  const aead = (hdr[5]! << 8) | hdr[6]!;
  if (kem !== OHTTP_KEM_ID || kdf !== OHTTP_KDF_ID || aead !== OHTTP_AEAD_ID) {
    throw bad('unsupported HPKE suite');
  }
  const keyId = hdr[0]!;
  if (expect?.keyId !== undefined && expect.keyId !== keyId) throw bad('unexpected key id');
  const enc = wire.slice(REQUEST_HEADER_LEN, REQUEST_HEADER_LEN + NPK);
  const ct = wire.subarray(REQUEST_HEADER_LEN + NPK);
  const ctx = keySchedule(decap(enc, privateKey), requestInfo(hdr));
  const plaintext = await aesGcm('decrypt', ctx.key, ctx.baseNonce, ct);
  return {
    keyId,
    plaintext,
    context: { enc, responseSecret: hpkeExport(ctx, te.encode(OHTTP_RESPONSE_LABEL), NK) },
  };
}

/**
 * Seal a response: `response_nonce(16) || ct`. `responseNonce` is injectable so the
 * Appendix A vector (fixed nonce) can be reproduced; otherwise it is random.
 */
export async function sealOhttpResponseAsGateway(
  context: OhttpGatewayContext,
  plaintext: Uint8Array,
  responseNonce?: Uint8Array,
): Promise<Uint8Array> {
  const nonce = responseNonce ?? randomBytes(RESPONSE_NONCE_LEN);
  if (nonce.length !== RESPONSE_NONCE_LEN) throw bad('response nonce must be 16 bytes');
  const { key, nonce: aeadNonce } = responseAead(context.enc, context.responseSecret, nonce);
  const ct = await aesGcm('encrypt', key, aeadNonce, plaintext);
  return concatBytes(nonce, ct);
}

/** Deterministic hooks for RFC 9458 Appendix A / cross-implementation tests. */
export const ohttpTestHooks = {
  openOhttpRequestAsGateway,
  sealOhttpResponseAsGateway,
} as const;
