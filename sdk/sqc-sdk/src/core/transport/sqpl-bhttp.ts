/**
 * SQPL — RFC 9292 Binary HTTP, known-length messages only.
 *
 * Request framing 0x00, response framing 0x01. Indeterminate-length (0x02/0x03) is rejected.
 * Decoders accept messages whose trailing empty sections were omitted (RFC 9292 §3.8; the
 * RFC 9458 Appendix A messages end right after the control data).
 */
import { concatBytes } from '@noble/hashes/utils';
import { BridgeError } from '../../errors.js';

const te = new TextEncoder();
const td = new TextDecoder('utf-8', { fatal: true });

/** Defensive upper bound on any decoded bHTTP message (the gateway caps responses far lower). */
export const BHTTP_MAX_BYTES = 8 * 1024 * 1024;

function bad(msg: string): BridgeError {
  return BridgeError.invalidParams(`SQPL bHTTP: ${msg}`);
}

// ── QUIC variable-length integers (RFC 9000 §16) ────────────────────────────
export function encodeVarint(n: number): Uint8Array {
  if (!Number.isSafeInteger(n) || n < 0) throw bad('varint out of range');
  if (n < 0x40) return Uint8Array.of(n);
  if (n < 0x4000) return Uint8Array.of(0x40 | (n >>> 8), n & 0xff);
  if (n < 0x40000000) {
    return Uint8Array.of(0x80 | (n >>> 24), (n >>> 16) & 0xff, (n >>> 8) & 0xff, n & 0xff);
  }
  const out = new Uint8Array(8);
  new DataView(out.buffer).setBigUint64(0, BigInt(n));
  out[0] = out[0]! | 0xc0;
  return out;
}

class Reader {
  off = 0;
  constructor(readonly buf: Uint8Array) {}

  get done(): boolean {
    return this.off >= this.buf.length;
  }

  get remaining(): number {
    return this.buf.length - this.off;
  }

  varint(): number {
    if (this.done) throw bad('truncated varint');
    const first = this.buf[this.off]!;
    const len = 1 << (first >> 6);
    if (this.off + len > this.buf.length) throw bad('truncated varint');
    let v = BigInt(first & 0x3f);
    for (let i = 1; i < len; i++) v = (v << 8n) | BigInt(this.buf[this.off + i]!);
    this.off += len;
    if (v > BigInt(Number.MAX_SAFE_INTEGER)) throw bad('varint exceeds safe integer range');
    return Number(v);
  }

  bytes(n: number): Uint8Array {
    if (n > this.remaining) throw bad('truncated field');
    const out = this.buf.subarray(this.off, this.off + n);
    this.off += n;
    return out;
  }

  /** Length-prefixed byte string. */
  lv(): Uint8Array {
    return this.bytes(this.varint());
  }
}

// ── Header sections ─────────────────────────────────────────────────────────
const TOKEN_RE = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;

function encodeFieldSection(headers: Record<string, string> | Headers | undefined): Uint8Array {
  const pairs: Array<[string, string]> = [];
  if (headers) {
    if (typeof Headers !== 'undefined' && headers instanceof Headers) {
      headers.forEach((v, k) => pairs.push([k, v]));
    } else {
      for (const [k, v] of Object.entries(headers as Record<string, string>)) pairs.push([k, v]);
    }
  }
  const lines: Uint8Array[] = [];
  for (const [rawName, value] of pairs) {
    const name = rawName.toLowerCase(); // RFC 9292 §3.6: field names are lowercase
    if (!TOKEN_RE.test(name)) throw bad(`invalid header name "${rawName}"`);
    if (/[\r\n\0]/.test(value)) throw bad(`invalid header value for "${name}"`);
    const n = te.encode(name);
    const v = te.encode(value);
    lines.push(encodeVarint(n.length), n, encodeVarint(v.length), v);
  }
  const body = concatBytes(...lines);
  return concatBytes(encodeVarint(body.length), body);
}

function decodeFieldSection(r: Reader): Record<string, string> {
  const out: Record<string, string> = Object.create(null) as Record<string, string>;
  if (r.done) return out; // truncated empty section
  const len = r.varint();
  const section = new Reader(r.bytes(len));
  while (!section.done) {
    const name = td.decode(section.lv()).toLowerCase();
    const value = td.decode(section.lv());
    if (!TOKEN_RE.test(name)) throw bad('invalid header name');
    out[name] = name in out ? `${out[name]}, ${value}` : value;
  }
  return out;
}

function skipPadding(r: Reader): void {
  // RFC 9292 §3.8: trailing zero bytes are padding.
  while (!r.done) {
    if (r.buf[r.off] !== 0) throw bad('unexpected trailing data');
    r.off++;
  }
}

// ── Request ─────────────────────────────────────────────────────────────────
export type BhttpRequestInput = {
  method: string;
  scheme: 'https' | 'http';
  authority: string;
  path: string;
  query?: string;
  headers?: Record<string, string> | Headers;
  body?: Uint8Array;
};

export type BhttpRequest = {
  method: string;
  scheme: string;
  authority: string;
  /** Path including any `?query`. */
  path: string;
  headers: Record<string, string>;
  body: Uint8Array;
};

function lv(s: string): Uint8Array {
  const b = te.encode(s);
  return concatBytes(encodeVarint(b.length), b);
}

export function encodeBhttpRequest(req: BhttpRequestInput): Uint8Array {
  if (!TOKEN_RE.test(req.method)) throw bad('invalid method');
  if (req.scheme !== 'https' && req.scheme !== 'http') throw bad('invalid scheme');
  if (!req.authority || /[\s/@]/.test(req.authority)) throw bad('invalid authority');
  if (!req.path.startsWith('/') || /[\s#]/.test(req.path)) throw bad('invalid path');
  let path = req.path;
  if (req.query) {
    const q = req.query.replace(/^\?/, '');
    if (/[\s#]/.test(q)) throw bad('invalid query');
    if (q) path += `?${q}`;
  }
  const body = req.body ?? new Uint8Array(0);
  if (body.length > BHTTP_MAX_BYTES) throw bad('request body too large');
  return concatBytes(
    Uint8Array.of(0x00), // known-length request
    lv(req.method),
    lv(req.scheme),
    lv(req.authority),
    lv(path),
    encodeFieldSection(req.headers),
    encodeVarint(body.length),
    body,
    encodeVarint(0), // empty trailer section
  );
}

/** Decode a known-length bHTTP request (gateway-side; used for interop tests). */
export function decodeBhttpRequest(bytes: Uint8Array): BhttpRequest {
  if (bytes.length > BHTTP_MAX_BYTES) throw bad('message too large');
  const r = new Reader(bytes);
  const framing = r.varint();
  if (framing !== 0) throw bad(`unsupported request framing indicator ${framing}`);
  const method = td.decode(r.lv());
  const scheme = td.decode(r.lv());
  const authority = td.decode(r.lv());
  const path = td.decode(r.lv());
  const headers = decodeFieldSection(r);
  const body = r.done ? new Uint8Array(0) : r.lv().slice();
  if (!r.done) decodeFieldSection(r); // trailers: validated, discarded
  skipPadding(r);
  return { method, scheme, authority, path, headers, body };
}

// ── Response ────────────────────────────────────────────────────────────────
export type BhttpResponse = {
  status: number;
  headers: Record<string, string>;
  body: Uint8Array;
};

/** Decode a known-length bHTTP response; informational (1xx) responses are skipped. */
export function decodeBhttpResponse(bytes: Uint8Array): BhttpResponse {
  if (bytes.length > BHTTP_MAX_BYTES) throw bad('message too large');
  const r = new Reader(bytes);
  const framing = r.varint();
  if (framing !== 1) throw bad(`unsupported response framing indicator ${framing}`);
  let status = r.varint();
  while (status >= 100 && status <= 199) {
    decodeFieldSection(r); // interim headers discarded
    status = r.varint();
  }
  if (status < 200 || status > 599) throw bad(`invalid status ${status}`);
  const headers = decodeFieldSection(r);
  const body = r.done ? new Uint8Array(0) : r.lv().slice();
  if (!r.done) decodeFieldSection(r); // trailers: validated, discarded
  skipPadding(r);
  return { status, headers, body };
}
