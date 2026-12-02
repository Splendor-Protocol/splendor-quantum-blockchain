// @vitest-environment node
/**
 * SQPL private lane — SqRpc / Connection behaviour against a fake relay + in-process gateway +
 * fixture node. Codec-level vectors live in sqpl-codec.test.ts; this file is about end-to-end
 * transport semantics:
 *
 *   SDK client ──fetch──▶ fake relay (node:http) ──opaque bytes──▶ in-process gateway ──▶ fixture node
 *
 * The client may only ever contact the relay URL (asserted after every test by a fetch wrapper).
 */
import http from 'node:http';
import { createHash } from 'node:crypto';
import type { AddressInfo } from 'node:net';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { bytesToHex, randomBytes } from '@noble/hashes/utils';
import { x25519 } from '@noble/curves/ed25519';
import { BridgeError } from '../errors.js';
import { SqRpc, type RpcOptions } from '../rpc.js';
import { Connection } from '../core/connection.js';
import { RpcTransport } from '../core/transport/rpc-transport.js';
import { getDefaultNetwork } from '../networks.js';
import {
  RequestContentType,
  ResponseContentType,
  decodeBhttpRequest,
  decodeBhttpResponse,
  encodeBhttpRequest,
  encodeVarint,
  ohttpTestHooks,
  openOhttpResponse,
  parseOhttpKeys,
  sealOhttpRequest,
  type BhttpRequestInput,
  type PrivateRpcOptions,
} from '../core/transport/sqpl.js';

const { openOhttpRequestAsGateway, sealOhttpResponseAsGateway } = ohttpTestHooks;

// ── Constants ───────────────────────────────────────────────────────────────
const CHAIN = 'splendor-test-1';
const AUTHORITY = 'node.sqpl.test:8545';
const KEY_ID = 7;
const ADDR = 'SQ:' + 'ab'.repeat(32);
const ADDR2 = 'SQ:' + 'cd'.repeat(32);
const ADDR_UPSTREAM_500 = 'SQ:' + 'ee'.repeat(32);
const ADDR_UPSTREAM_TEXT = 'SQ:' + 'dd'.repeat(32);
const PRESEED_HASH = 'cd'.repeat(32);
const PRESEED_AMOUNT = '9007199254740993'; // 2^53 + 1
const PRESEED_FEE = '18014398509481985'; // 2^54 + 1
const UNKNOWN_HASH = '0f'.repeat(32);
const CLIENT_MARKER_IP = '203.0.113.9';

// ── Helpers: key config (RFC 9458 §3, same layout as internal/sqpl/keys.go GenerateKey) ──────
function buildKeyConfig(keyId: number, pk: Uint8Array): Uint8Array {
  const cfg = new Uint8Array([keyId, 0x00, 0x20, ...pk, 0x00, 0x04, 0x00, 0x01, 0x00, 0x01]);
  return new Uint8Array([cfg.length >> 8, cfg.length & 0xff, ...cfg]);
}

/** RFC 9292 known-length response encoder (the SDK only ships the decoder). */
function encodeBhttpResponse(status: number, headers: Record<string, string>, body: Uint8Array): Uint8Array {
  const te = new TextEncoder();
  const parts: Uint8Array[] = [];
  for (const [k, v] of Object.entries(headers)) {
    const n = te.encode(k.toLowerCase());
    const val = te.encode(v);
    parts.push(encodeVarint(n.length), n, encodeVarint(val.length), val);
  }
  const section = concat(...parts);
  return concat(
    Uint8Array.of(0x01),
    encodeVarint(status),
    encodeVarint(section.length),
    section,
    encodeVarint(body.length),
    body,
    encodeVarint(0),
  );
}

function concat(...a: Uint8Array[]): Uint8Array {
  const out = new Uint8Array(a.reduce((n, x) => n + x.length, 0));
  let off = 0;
  for (const x of a) {
    out.set(x, off);
    off += x.length;
  }
  return out;
}

const sha256hex = (b: string | Uint8Array) => createHash('sha256').update(b).digest('hex');

function readAll(req: http.IncomingMessage): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    req.on('data', (c: Buffer) => chunks.push(c));
    req.on('end', () => resolve(Buffer.concat(chunks)));
    req.on('error', reject);
  });
}

function listen(server: http.Server): Promise<number> {
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => resolve((server.address() as AddressInfo).port)));
}

function close(server: http.Server): Promise<void> {
  server.closeAllConnections?.();
  return new Promise((resolve) => server.close(() => resolve()));
}

// ── Fixture node ────────────────────────────────────────────────────────────
type NodeHit = { method: string; url: string; headers: http.IncomingHttpHeaders; body: Buffer };

const fixture = {
  server: null as unknown as http.Server,
  port: 0,
  hits: [] as NodeHit[],
  /** hash → raw JSON literals for amount / fee (exactly as submitted). */
  receipts: new Map<string, { amount: string; fee: string }>(),
  /** Number of receipt GETs that answer 404 before a receipt becomes visible. */
  receiptDelay: 0,
  get url() {
    return `http://127.0.0.1:${this.port}`;
  },
  reset() {
    this.hits = [];
    this.receipts = new Map([[PRESEED_HASH, { amount: PRESEED_AMOUNT, fee: PRESEED_FEE }]]);
    this.receiptDelay = 0;
  },
  submits() {
    return this.hits.filter((h) => h.method === 'POST' && h.url === '/tx/submit');
  },
};

function json(res: http.ServerResponse, status: number, text: string, ctype = 'application/json') {
  res.writeHead(status, { 'content-type': ctype });
  res.end(text);
}

function literal(raw: string, asString: boolean): string {
  return asString ? JSON.stringify(raw) : raw;
}

async function fixtureHandler(req: http.IncomingMessage, res: http.ServerResponse) {
  const body = await readAll(req);
  fixture.hits.push({ method: req.method!, url: req.url!, headers: req.headers, body });
  const u = new URL(req.url!, 'http://fixture');
  const path = u.pathname;

  if (req.method === 'GET') {
    let m = /^\/balance\/(SQ:[0-9a-f]{64})$/.exec(path);
    if (m) {
      if (m[1] === ADDR_UPSTREAM_500) return json(res, 500, '{"error":"upstream exploded"}');
      if (m[1] === ADDR_UPSTREAM_TEXT) return json(res, 200, 'definitely not json', 'text/plain');
      return json(res, 200, JSON.stringify({ address: m[1], balance: '1000', unit: 'smallest_spld' }));
    }
    m = /^\/nonce\/(SQ:[0-9a-f]{64})$/.exec(path);
    if (m) return json(res, 200, JSON.stringify({ address: m[1], nonce: 0 }));
    m = /^\/tx\/([0-9a-f]{64})\/receipt$/.exec(path);
    if (m) {
      if (fixture.receiptDelay > 0) {
        fixture.receiptDelay--;
        return json(res, 404, '{"error":"receipt not found"}');
      }
      const r = fixture.receipts.get(m[1]!);
      if (!r) return json(res, 404, '{"error":"receipt not found"}');
      const asString = u.searchParams.get('amounts') === 'string';
      return json(
        res,
        200,
        `{"hash":"${m[1]}","status":1,"block_height":7,"amount":${literal(r.amount, asString)},"fee":${literal(r.fee, asString)}}`,
      );
    }
  }

  if (req.method === 'POST' && path === '/tx/submit') {
    if (req.headers['content-type'] !== 'application/json') return json(res, 415, '{"error":"bad content-type"}');
    let tx: any;
    try {
      tx = JSON.parse(body.toString('utf8'));
    } catch {
      return json(res, 400, '{"error":"invalid JSON"}');
    }
    if (typeof tx.signature !== 'string' || !tx.signature) {
      return json(res, 400, '{"error":"invalid transaction: missing signature"}');
    }
    if (tx.signature === 'respond-garbage') return json(res, 202, 'accepted?', 'text/plain');
    if (tx.signature === 'respond-503') return json(res, 503, '{"error":"mempool full"}');
    const text = body.toString('utf8');
    const lit = (field: string) => new RegExp(`"${field}"\\s*:\\s*("?[0-9.]+"?)`).exec(text)?.[1]?.replace(/"/g, '') ?? '0';
    const hash = sha256hex(body);
    fixture.receipts.set(hash, { amount: lit('amount'), fee: lit('fee') });
    return json(res, 202, JSON.stringify({ status: 'accepted', hash }));
  }

  return json(res, 404, '{"error":"not found"}');
}

// ── In-process gateway ──────────────────────────────────────────────────────
type GatewayResult = { status: number; body: Uint8Array };

const gateway = {
  privateKey: randomBytes(32),
  authority: AUTHORITY,
  replay: new Set<string>(),
  log: [] as string[],
  /** Inner (decoded bHTTP) request header names seen on every request. */
  innerHeaderNames: new Set<string>(),
  outerCalls: 0,
  reset() {
    this.replay = new Set();
    this.log = [];
    this.innerHeaderNames = new Set();
    this.outerCalls = 0;
  },

  /** The ONLY input is the opaque envelope — no client IP or headers can reach the gateway. */
  async handle(wire: Uint8Array): Promise<GatewayResult> {
    this.outerCalls++;
    let opened: Awaited<ReturnType<typeof openOhttpRequestAsGateway>>;
    try {
      opened = await openOhttpRequestAsGateway(this.privateKey, wire, { keyId: KEY_ID });
    } catch {
      this.log.push('outer 400 (cannot open envelope)');
      return { status: 400, body: new Uint8Array(0) };
    }
    const seal = async (status: number, text: string | Uint8Array, headers: Record<string, string> = {}) => {
      const body = typeof text === 'string' ? new TextEncoder().encode(text) : text;
      const inner = encodeBhttpResponse(status, { 'content-type': 'application/json', 'cache-control': 'no-store', ...headers }, body);
      return { status: 200, body: await sealOhttpResponseAsGateway(opened.context, inner) };
    };
    const reject = (status: number, msg: string, label: string) => {
      this.log.push(`${label} -> ${status}`);
      return seal(status, JSON.stringify({ error: msg }));
    };

    let req: ReturnType<typeof decodeBhttpRequest>;
    try {
      req = decodeBhttpRequest(opened.plaintext);
    } catch {
      return reject(400, 'invalid binary HTTP request', 'bhttp-decode');
    }
    for (const k of Object.keys(req.headers)) this.innerHeaderNames.add(k);
    const label = `${req.method} ${req.path}`;

    if (req.scheme !== 'https' || req.authority.toLowerCase() !== this.authority) {
      return reject(403, 'target is outside the private RPC policy', 'target');
    }
    const route = gatewayRoute(req.method, req.path);
    if (!route) return reject(403, 'route is outside the private RPC policy', label);
    if (req.method === 'GET' && req.body.length) return reject(400, 'read request must have an empty body', label);
    if (req.method === 'POST') {
      if (!req.body.length) return reject(400, 'submission requires a body', label);
      const key = bytesToHex(wire);
      if (this.replay.has(key)) return reject(409, 'submission envelope already used', label);
      this.replay.add(key);
    }

    try {
      const up = await nodeRequest(req.method, route, req.method === 'POST' ? req.body : undefined);
      this.log.push(`${label} -> ${up.status}`);
      return seal(up.status, up.body);
    } catch {
      return reject(502, 'node request failed', label);
    }
  },
};

/** Same 4-route policy as internal/sqpl/gateway.go rpcRoute. Returns the upstream path[?query]. */
function gatewayRoute(method: string, rawPath: string): string | null {
  if (rawPath.startsWith('//')) return null;
  const qi = rawPath.indexOf('?');
  const pathname = qi === -1 ? rawPath : rawPath.slice(0, qi);
  const query = qi === -1 ? '' : rawPath.slice(qi + 1);
  const hasQuery = qi !== -1;
  if (method === 'GET') {
    const r = /^\/tx\/(?:0x)?([0-9a-fA-F]{64})\/receipt$/.exec(pathname);
    if (r) {
      if (hasQuery && query !== 'amounts=string') return null;
      return `/tx/${r[1]!.toLowerCase()}/receipt${query ? `?${query}` : ''}`;
    }
    if (hasQuery) return null;
    for (const prefix of ['/balance/', '/nonce/']) {
      if (pathname.startsWith(prefix)) {
        let v: string;
        try {
          v = decodeURIComponent(pathname.slice(prefix.length));
        } catch {
          return null;
        }
        return /^SQ:[0-9a-fA-F]{64}$/.test(v) ? `${prefix}SQ:${v.slice(3).toLowerCase()}` : null;
      }
    }
    return null;
  }
  if (method === 'POST' && !hasQuery && pathname === '/tx/submit') return pathname;
  return null;
}

function nodeRequest(method: string, path: string, body?: Uint8Array): Promise<{ status: number; body: Buffer }> {
  return new Promise((resolve, reject) => {
    const req = http.request(
      {
        host: '127.0.0.1',
        port: fixture.port,
        method,
        path,
        agent: false,
        headers: body ? { 'content-type': 'application/json', 'content-length': String(body.length) } : {},
      },
      (res) => {
        const chunks: Buffer[] = [];
        res.on('data', (c: Buffer) => chunks.push(c));
        res.on('end', () => resolve({ status: res.statusCode ?? 0, body: Buffer.concat(chunks) }));
        res.on('error', reject);
      },
    );
    req.on('error', reject);
    req.end(body ? Buffer.from(body) : undefined);
  });
}

// ── Fake relay ──────────────────────────────────────────────────────────────
type RelayMode =
  | 'ok'
  | 'hang' // never answer, never forward
  | 'forward-then-hang' // gateway processes the request, the answer never arrives (timeout)
  | 'forward-then-drop' // gateway processes the request, the connection is destroyed
  | 'drop'
  | '502'
  | '503'
  | '429'
  | 'redirect'
  | 'garbage' // 200 message/ohttp-res with undecryptable bytes
  | 'wrong-ctype' // 200 with a JSON content type
  | 'empty';

const relay = {
  server: null as unknown as http.Server,
  port: 0,
  mode: 'ok' as RelayMode,
  /** Accepted (well-formed) relay POSTs. */
  requests: 0,
  rejected: 0,
  wires: [] as Buffer[],
  /** Never contains plaintext routes, addresses or tx data. */
  log: [] as string[],
  held: [] as http.ServerResponse[],
  get base() {
    return `http://127.0.0.1:${this.port}`;
  },
  get url() {
    return `${this.base}/sqpl/relay`;
  },
  reset() {
    this.mode = 'ok';
    this.requests = 0;
    this.rejected = 0;
    this.wires = [];
    this.log = [];
    for (const r of this.held) r.destroy();
    this.held = [];
  },
};

async function relayHandler(req: http.IncomingMessage, res: http.ServerResponse) {
  const body = await readAll(req);
  // Only POST /sqpl/relay with the OHTTP request media type is accepted. The rejection log never
  // echoes the offending path (it could be a plaintext route).
  if (req.url !== '/sqpl/relay') {
    relay.rejected++;
    relay.log.push('reject 404');
    return json(res, 404, '', 'text/plain');
  }
  if (req.method !== 'POST') {
    relay.rejected++;
    relay.log.push('reject 405');
    return json(res, 405, '', 'text/plain');
  }
  if ((req.headers['content-type'] ?? '').split(';')[0]!.trim().toLowerCase() !== RequestContentType) {
    relay.rejected++;
    relay.log.push('reject 415');
    return json(res, 415, '', 'text/plain');
  }
  relay.requests++;
  relay.wires.push(body);
  relay.log.push(`relay POST ${body.length}B mode=${relay.mode}`);
  // Client identity headers (x-forwarded-for, user-agent, ...) are deliberately dropped here:
  // only the opaque body is handed to the gateway.
  const forward = () => gateway.handle(new Uint8Array(body));

  switch (relay.mode) {
    case 'hang':
      relay.held.push(res);
      return;
    case 'forward-then-hang':
      await forward();
      relay.held.push(res);
      return;
    case 'forward-then-drop':
      await forward();
      res.destroy();
      return;
    case 'drop':
      res.destroy();
      return;
    case '502':
      return json(res, 502, '', 'text/plain');
    case '503':
      res.writeHead(503, { 'content-type': 'text/plain', 'retry-after': '1' });
      return void res.end();
    case '429':
      return json(res, 429, '', 'text/plain');
    case 'redirect':
      res.writeHead(302, { location: `${fixture.url}/balance/${ADDR}` });
      return void res.end();
    case 'garbage':
      res.writeHead(200, { 'content-type': ResponseContentType });
      return void res.end(Buffer.from(randomBytes(64)));
    case 'wrong-ctype':
      return json(res, 200, '{"balance":"1"}');
    case 'empty':
      res.writeHead(200, { 'content-type': ResponseContentType });
      return void res.end();
    case 'ok': {
      const out = await forward();
      if (out.status !== 200) return json(res, out.status, '', 'text/plain');
      res.writeHead(200, { 'content-type': ResponseContentType });
      return void res.end(Buffer.from(out.body));
    }
  }
}

// ── Client-side fetch recorder ──────────────────────────────────────────────
type ClientCall = { url: string; method: string; headers: Record<string, string>; body?: unknown };

const realFetch = globalThis.fetch;
let clientCalls: ClientCall[] = [];
let fetchHook: ((input: string, init: RequestInit) => Promise<Response>) | null = null;
let directAllowed = false;

function installFetchSpy() {
  clientCalls = [];
  fetchHook = null;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : (input as Request).url;
    const headers: Record<string, string> = {};
    const h = init.headers;
    if (h) {
      const entries = h instanceof Headers ? [...h.entries()] : Array.isArray(h) ? h : Object.entries(h);
      for (const [k, v] of entries) headers[k.toLowerCase()] = String(v);
    }
    clientCalls.push({ url, method: (init.method ?? 'GET').toUpperCase(), headers, body: init.body });
    return fetchHook ? fetchHook(url, init) : realFetch(input as any, init);
  });
}

function defaultRpcHosts(): string[] {
  try {
    return getDefaultNetwork().rpcUrls.map((u) => new URL(u).host);
  } catch {
    return [];
  }
}

/** The relay is the only destination, and only the OHTTP media headers are sent. */
function expectOnlyRelay(expectedCalls?: number) {
  if (expectedCalls !== undefined) expect(clientCalls).toHaveLength(expectedCalls);
  const defaults = defaultRpcHosts();
  for (const c of clientCalls) {
    expect(c.url).toBe(relay.url);
    expect(c.method).toBe('POST');
    expect(Object.keys(c.headers).sort()).toEqual(['accept', 'content-type']);
    expect(c.headers['content-type']).toBe(RequestContentType);
    expect(c.headers['accept']).toBe(ResponseContentType);
    for (const host of defaults) expect(c.url).not.toContain(host);
  }
}

// ── Test factories ──────────────────────────────────────────────────────────
const gatewayPublicKey = () => x25519.getPublicKey(gateway.privateKey);
const KEY_HEX = () => bytesToHex(buildKeyConfig(KEY_ID, gatewayPublicKey()));

function privateOpts(over: Partial<PrivateRpcOptions> = {}): PrivateRpcOptions {
  return {
    relayUrl: relay.base, // normalized to <base>/sqpl/relay
    gatewayKeyConfig: KEY_HEX(),
    targetAuthority: AUTHORITY,
    expiresAt: Date.now() + 3_600_000,
    chainId: CHAIN,
    ...over,
  };
}

function mkRpc(over: Partial<RpcOptions> = {}, po: Partial<PrivateRpcOptions> = {}): SqRpc {
  return new SqRpc({ privateRpc: privateOpts(po), timeoutMs: 3_000, ...over });
}

const RAW_TX = `{"chain_id":"${CHAIN}","type":"transfer","from":"${ADDR}","to":"${ADDR2}","amount":9007199254740993,"fee":1000,"nonce":0,"signature":"aa"}`;
const RAW_TX_HASH = sha256hex(RAW_TX);

async function rawEnvelope(req: BhttpRequestInput, ephemeralPrivateKey: Uint8Array = randomBytes(32)) {
  const keys = parseOhttpKeys(KEY_HEX());
  return sealOhttpRequest(keys, encodeBhttpRequest(req), { ephemeralPrivateKey });
}

async function sendRaw(wire: Uint8Array, headers: Record<string, string> = {}) {
  return realFetch(relay.url, {
    method: 'POST',
    redirect: 'error',
    headers: { 'content-type': RequestContentType, ...headers },
    body: wire as unknown as BodyInit,
  });
}

async function openInner(context: Parameters<typeof openOhttpResponse>[0], res: Response) {
  expect(res.status).toBe(200);
  expect(res.headers.get('content-type')).toBe(ResponseContentType);
  return decodeBhttpResponse(await openOhttpResponse(context, new Uint8Array(await res.arrayBuffer())));
}

async function rejection(p: Promise<unknown>): Promise<BridgeError> {
  try {
    await p;
  } catch (e) {
    expect(e).toBeInstanceOf(BridgeError);
    return e as BridgeError;
  }
  throw new Error('expected promise to reject');
}

// ── Lifecycle ───────────────────────────────────────────────────────────────
let directServer: http.Server;
let directPort = 0;
let directHits: Array<{ method: string; url: string; headers: http.IncomingHttpHeaders; body: string }> = [];

beforeAll(async () => {
  fixture.server = http.createServer((q, s) => void fixtureHandler(q, s));
  fixture.port = await listen(fixture.server);
  relay.server = http.createServer((q, s) => void relayHandler(q, s));
  relay.port = await listen(relay.server);
  directServer = http.createServer(async (req, res) => {
    const body = (await readAll(req)).toString('utf8');
    directHits.push({ method: req.method!, url: req.url!, headers: req.headers, body });
    if (req.url === '/status') return json(res, 200, JSON.stringify({ chain_id: CHAIN, height: 5 }));
    if (req.url === '/block/latest') return json(res, 200, '{"height":5}');
    if (req.url?.startsWith('/balance/')) {
      return json(res, 200, JSON.stringify({ address: req.url.slice(9), balance: '42', unit: 'smallest_spld' }));
    }
    if (req.method === 'POST' && req.url === '/tx/submit') {
      return json(res, 202, JSON.stringify({ status: 'accepted', hash: sha256hex(body) }));
    }
    return json(res, 404, '{"error":"nope"}');
  });
  directPort = await listen(directServer);
});

afterAll(async () => {
  relay.reset();
  await Promise.all([close(relay.server), close(fixture.server), close(directServer)]);
});

beforeEach(() => {
  fixture.reset();
  relay.reset();
  gateway.reset();
  directHits = [];
  directAllowed = false;
  installFetchSpy();
});

afterEach(() => {
  try {
    if (!directAllowed) expectOnlyRelay(); // global invariant: the relay is the only client destination
  } finally {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    relay.reset();
  }
});

// ═════════════════════════════════════════════════════════════════════════════
describe('harness sanity (fake relay + gateway + fixture)', () => {
  it('relay accepts only POST /sqpl/relay with message/ohttp-req and never logs paths', async () => {
    const base = relay.base;
    expect((await realFetch(`${base}/sqpl/relay`)).status).toBe(405);
    expect((await realFetch(`${base}/balance/${ADDR}`)).status).toBe(404);
    expect((await realFetch(`${base}/sqpl/relay`, { method: 'POST', body: 'x' })).status).toBe(415);
    expect(relay.requests).toBe(0);
    expect(relay.rejected).toBe(3);
    expect(relay.log.join('\n')).not.toContain('balance');
  });

  it('gateway enforces the 4-route policy with inner 403/400 answers', async () => {
    const send = async (req: BhttpRequestInput) => {
      const { wire, context } = await rawEnvelope(req);
      return openInner(context, await sendRaw(wire));
    };
    const base = { scheme: 'https' as const, authority: AUTHORITY };
    expect((await send({ ...base, method: 'GET', path: '/status' })).status).toBe(403);
    expect((await send({ ...base, method: 'GET', path: '/block/latest' })).status).toBe(403);
    expect((await send({ ...base, method: 'GET', path: `/balance/${ADDR}`, query: 'x=1' })).status).toBe(403);
    expect((await send({ ...base, method: 'GET', path: '/balance/not-an-address' })).status).toBe(403);
    expect((await send({ ...base, method: 'GET', path: `/tx/${PRESEED_HASH}/receipt`, query: 'amounts=number' })).status).toBe(403);
    expect((await send({ ...base, method: 'POST', path: '/call', body: new Uint8Array([1]) })).status).toBe(403);
    expect((await send({ ...base, method: 'POST', path: '/tx/submit', query: 'x=1', body: new Uint8Array([1]) })).status).toBe(403);
    expect((await send({ ...base, method: 'POST', path: '/tx/submit' })).status).toBe(400);
    expect((await send({ ...base, authority: 'evil.example:8545', method: 'GET', path: `/balance/${ADDR}` })).status).toBe(403);
    expect((await send({ ...base, scheme: 'http', method: 'GET', path: `/balance/${ADDR}` })).status).toBe(403);
    expect(fixture.hits).toHaveLength(0);

    // The four allowed routes pass through (query-less receipt is allowed by the gateway).
    expect((await send({ ...base, method: 'GET', path: `/balance/${ADDR}` })).status).toBe(200);
    expect((await send({ ...base, method: 'GET', path: `/nonce/${ADDR}` })).status).toBe(200);
    const bare = await send({ ...base, method: 'GET', path: `/tx/${PRESEED_HASH}/receipt` });
    expect(bare.status).toBe(200);
    // Without ?amounts=string the node emits a JSON number that JSON.parse corrupts.
    expect(new TextDecoder().decode(bare.body)).toContain(`"amount":${PRESEED_AMOUNT},`);
    expect(JSON.parse(new TextDecoder().decode(bare.body)).amount).not.toBe(PRESEED_AMOUNT);
  });

  it('gateway rejects an envelope sealed to the wrong key without touching the node', async () => {
    const wrong = parseOhttpKeys(bytesToHex(buildKeyConfig(KEY_ID, x25519.getPublicKey(randomBytes(32)))));
    const { wire } = await sealOhttpRequest(
      wrong,
      encodeBhttpRequest({ method: 'GET', scheme: 'https', authority: AUTHORITY, path: `/balance/${ADDR}` }),
    );
    expect((await sendRaw(wire)).status).toBe(400);
    expect(fixture.hits).toHaveLength(0);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('A. relay is the only client destination', () => {
  it('reads: balance, nonce and receipt go through the relay only', async () => {
    const rpc = mkRpc();
    expect(rpc.rpcUrls).toEqual([relay.url]);
    expect(rpc.retries).toBe(0);

    const bal = await rpc.getBalance(ADDR);
    expect(bal).toMatchObject({ address: ADDR, balance: '1000', unit: 'smallest_spld' });
    expect(await rpc.getNonce(ADDR)).toEqual({ address: ADDR, nonce: 0 });
    const rcpt = await rpc.getTxReceipt(PRESEED_HASH);
    expect(rcpt.amount).toBe(PRESEED_AMOUNT);

    expectOnlyRelay(3);
    expect(relay.requests).toBe(3);
    expect(fixture.hits.map((h) => `${h.method} ${h.url}`)).toEqual([
      `GET /balance/${ADDR}`,
      `GET /nonce/${ADDR}`,
      `GET /tx/${PRESEED_HASH}/receipt?amounts=string`,
    ]);
  });

  it('submit + receipt poll (waitForConfirmation) stay on the relay', async () => {
    const rpc = mkRpc();
    const nonceBefore = (await rpc.getNonce(ADDR)).nonce;
    const sub = await rpc.submitTransaction(RAW_TX);
    expect(sub).toEqual({ status: 'accepted', hash: RAW_TX_HASH });

    fixture.receiptDelay = 2; // two 404s before the receipt is indexed
    const conf = await rpc.waitForConfirmation({
      from: ADDR,
      nonceBefore,
      hash: sub.hash,
      requireReceipt: true,
      pollMs: 10,
      timeoutMs: 5_000,
    });
    expect(conf.confirmed).toBe(true);
    expect(conf.receipt?.amount).toBe('9007199254740993');

    const receiptGets = fixture.hits.filter((h) => h.url.includes('/receipt'));
    expect(receiptGets).toHaveLength(3);
    expectOnlyRelay();
    expect(clientCalls.length).toBe(relay.requests);
  });

  it('timeout simulation: no retry, no failover, still only the relay', async () => {
    relay.mode = 'hang';
    const rpc = mkRpc({ timeoutMs: 150 });
    const err = await rejection(rpc.getBalance(ADDR));
    expect(err.code).toBe('TIMEOUT');
    await new Promise((r) => setTimeout(r, 120));
    expect(relay.requests).toBe(1);
    expectOnlyRelay(1);
    expect(fixture.hits).toHaveLength(0);
  });

  it('malformed relay answers (garbage ciphertext / empty / wrong content-type) are rejected', async () => {
    const rpc = mkRpc();
    for (const mode of ['garbage', 'empty', 'wrong-ctype'] as const) {
      relay.mode = mode;
      const err = await rejection(rpc.getBalance(ADDR));
      expect(err.code).toBe('RPC');
      expect(err.message).toMatch(mode === 'wrong-ctype' ? /non-OHTTP response/ : /could not open the sealed response/);
    }
    expectOnlyRelay(3);
    expect(fixture.hits).toHaveLength(0);
  });

  it('expired gateway key: zero network requests (ctor and post-construction expiry)', async () => {
    const e1 = await rejection(Promise.resolve().then(() => mkRpc({}, { expiresAt: Date.now() - 1_000 })));
    expect(e1.code).toBe('INVALID_PARAMS');
    expect(e1.message).toMatch(/expired/);

    const expiresAt = Date.now() + 60_000;
    const rpc = mkRpc({}, { expiresAt });
    vi.spyOn(Date, 'now').mockReturnValue(expiresAt + 1);
    for (const op of [() => rpc.getBalance(ADDR), () => rpc.getNonce(ADDR), () => rpc.getTxReceipt(PRESEED_HASH), () => rpc.submitTransaction(RAW_TX)]) {
      const err = await rejection(op());
      expect(err.code).toBe('INVALID_PARAMS');
      expect(err.message).toMatch(/gateway key has expired/);
    }
    expect((await rejection(rpc.assertChainId())).message).toMatch(/expired/);
    expect(clientCalls).toHaveLength(0);
    expect(relay.requests).toBe(0);
  });

  it.each([
    ['502', 502],
    ['503', 503],
  ] as const)('relay %s: reads fail with RPC status and are not retried', async (mode, status) => {
    relay.mode = mode;
    const rpc = mkRpc();
    const err = await rejection(rpc.getBalance(ADDR));
    expect(err.code).toBe('RPC');
    expect((err.details as any).status).toBe(status);
    expect(relay.requests).toBe(1);
    expectOnlyRelay(1);
  });

  it('relay 4xx (429) is a definitive RPC error', async () => {
    relay.mode = '429';
    const err = await rejection(mkRpc().getNonce(ADDR));
    expect(err.code).toBe('RPC');
    expect((err.details as any).status).toBe(429);
    expectOnlyRelay(1);
  });

  it('relay 302 redirect is rejected (redirect: "error") and never followed', async () => {
    relay.mode = 'redirect';
    const rpc = mkRpc();
    const err = await rejection(rpc.getBalance(ADDR));
    expect(err.code).toBe('NETWORK');
    const err2 = await rejection(rpc.submitTransaction(RAW_TX));
    expect(err2.code).toBe('TX_OUTCOME_UNKNOWN');
    expect((err2.details as any).reason).toBe('network');
    expect(fixture.hits).toHaveLength(0); // Location target never contacted
    expect(relay.requests).toBe(2);
    expectOnlyRelay(2);
    expect(clientCalls.every((c) => !c.url.includes(String(fixture.port)))).toBe(true);
  });

  it('every request is issued with redirect: "error" and no bridge/request-id headers', async () => {
    const seen: RequestInit[] = [];
    fetchHook = async (url, init) => {
      seen.push(init);
      return realFetch(url, init);
    };
    const rpc = mkRpc({ requestId: true });
    await rpc.getBalance(ADDR);
    await rpc.submitTransaction(RAW_TX);
    expect(seen).toHaveLength(2);
    for (const init of seen) expect(init.redirect).toBe('error');
    for (const c of clientCalls) {
      expect(c.headers['x-sqc-bridge']).toBeUndefined();
      expect(c.headers['x-request-id']).toBeUndefined();
    }
  });

  it('upstream errors: node 500 / non-JSON 2xx / 404 surface as RPC errors, never retried', async () => {
    const rpc = mkRpc();
    const e500 = await rejection(rpc.getBalance(ADDR_UPSTREAM_500));
    expect(e500.code).toBe('RPC');
    expect((e500.details as any).status).toBe(500);
    expect(e500.message).toMatch(/upstream exploded/);

    const eText = await rejection(rpc.getBalance(ADDR_UPSTREAM_TEXT));
    expect(eText.code).toBe('RPC');
    expect(eText.message).toMatch(/invalid JSON/);

    const e404 = await rejection(rpc.getTxReceipt(UNKNOWN_HASH));
    expect(e404.code).toBe('RPC');
    expect((e404.details as any).status).toBe(404);

    expect(fixture.hits).toHaveLength(3); // exactly one node hit each
    expectOnlyRelay(3);
  });

  it('submit upstream outcomes: definitive inner 5xx → RPC; 2xx non-JSON → TX_OUTCOME_UNKNOWN', async () => {
    const rpc = mkRpc();
    const mk = (sig: string) => RAW_TX.replace('"signature":"aa"', `"signature":"${sig}"`);
    const e503 = await rejection(rpc.submitTransaction(mk('respond-503')));
    expect(e503.code).toBe('RPC');
    expect((e503.details as any).status).toBe(503);

    const eGarbage = await rejection(rpc.submitTransaction(mk('respond-garbage')));
    expect(eGarbage.code).toBe('TX_OUTCOME_UNKNOWN');
    expect((eGarbage.details as any).reason).toBe('bad_json');
    expect(fixture.submits()).toHaveLength(2);
    expectOnlyRelay(2);
  });

  it('relay URL is normalized and credentials / queries / plaintext non-loopback are refused', () => {
    expect(new SqRpc({ privateRpc: privateOpts({ relayUrl: relay.base + '/' }) }).rpcUrls).toEqual([relay.url]);
    expect(new SqRpc({ privateRpc: privateOpts({ relayUrl: relay.url }) }).rpcUrls).toEqual([relay.url]);
    for (const relayUrl of ['http://user:pw@127.0.0.1:1', `${relay.base}?x=1`, 'http://relay.example.com', 'ftp://relay.example.com']) {
      expect(() => new SqRpc({ privateRpc: privateOpts({ relayUrl }) })).toThrow(BridgeError);
    }
    // https relay on a public host is fine; nothing is fetched at construction time.
    expect(new SqRpc({ privateRpc: privateOpts({ relayUrl: 'https://relay.example.com' }) }).rpcUrls).toEqual([
      'https://relay.example.com/sqpl/relay',
    ]);
    expect(clientCalls).toHaveLength(0);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('B. unsupported routes reject locally with zero network requests', () => {
  const ops: Array<[string, (rpc: SqRpc) => unknown]> = [
    ['getStatus', (r) => r.getStatus()],
    ['getPeers', (r) => r.getPeers()],
    ['getLatestBlock', (r) => r.getLatestBlock()],
    ['getBlockByHeight', (r) => r.getBlockByHeight(1)],
    ['getBlockByHash', (r) => r.getBlockByHash('00'.repeat(32))],
    ['getTx (non-receipt)', (r) => r.getTx(PRESEED_HASH)],
    ['getContractInfo', (r) => r.getContractInfo(ADDR)],
    ['getSyncStatus', (r) => r.getSyncStatus()],
    ['call', (r) => r.call({ to: ADDR, data: '0x00' })],
    ['moduleCall', (r) => r.moduleCall({ module: 'bank', method: 'x', params: {} } as any)],
    ['estimateGas', (r) => r.estimateGas({ type: 1, from: ADDR, to: ADDR2 })],
    ['getLogs', (r) => r.getLogs({})],
    ['getContractCode', (r) => r.getContractCode(ADDR)],
    ['getContractStorage', (r) => r.getContractStorage(ADDR, '0x01')],
    ['verifyContract', (r) => r.verifyContract(ADDR, 'src')],
    ['getAiStats', (r) => r.getAiStats()],
    ['verifyCheck', (r) => r.verifyCheck({ id: 'x' })],
    ['verifyAttest', (r) => r.verifyAttest({})],
    ['verifySettle', (r) => r.verifySettle({})],
    ['x402Verify', (r) => r.x402Verify({}, {})],
    ['x402Settle', (r) => r.x402Settle({}, {}, {})],
    ['transportGet /status', (r) => r.transportGet('/status')],
    ['transportGet balance + query', (r) => r.transportGet(`/balance/${ADDR}?x=1`)],
    ['transportGet balance bad addr', (r) => r.transportGet('/balance/SQ:1234')],
    ['transportGet receipt amounts=number', (r) => r.transportGet(`/tx/${PRESEED_HASH}/receipt?amounts=number`)],
    ['transportGet receipt bad hash', (r) => r.transportGet('/tx/abc/receipt')],
    ['transportGet fragment', (r) => r.transportGet(`/balance/${ADDR}#frag`)],
    ['transportPost /call', (r) => r.transportPost('/call', {})],
    ['transportPost submit + query', (r) => r.transportPost('/tx/submit?x=1', RAW_TX)],
  ];

  it.each(ops)('%s → INVALID_PARAMS before any I/O', async (_name, op) => {
    const rpc = mkRpc();
    const err = await rejection(Promise.resolve().then(() => op(rpc)));
    expect(err.code).toBe('INVALID_PARAMS');
    expect(err.message).toMatch(/does not support|SQPL/);
    expect(clientCalls).toHaveLength(0);
    expect(relay.requests).toBe(0);
    expect(fixture.hits).toHaveLength(0);
  });

  it('subscribe() throws synchronously and opens no socket', () => {
    const rpc = mkRpc();
    const WS = vi.fn();
    vi.stubGlobal('WebSocket', WS);
    expect(() => rpc.subscribe('block' as any, () => {})).toThrow(/does not support subscribe/);
    expect(() => new Connection({ privateRpc: privateOpts() }).subscribe('block' as any, () => {})).toThrow(BridgeError);
    expect(WS).not.toHaveBeenCalled();
    expect(clientCalls).toHaveLength(0);
  });

  it('assertChainId / probeNetwork are purely local in private mode', async () => {
    const rpc = mkRpc();
    await expect(rpc.assertChainId()).resolves.toBeUndefined();
    await expect(rpc.probeNetwork()).resolves.toEqual({ ok: true, chainId: CHAIN });
    expect(clientCalls).toHaveLength(0);
  });

  it('unsupported operations through Connection / RpcTransport also fail locally', async () => {
    const conn = new Connection({ privateRpc: privateOpts() });
    for (const op of [() => conn.getStatus(), () => conn.getLatestBlock(), () => conn.getTx(PRESEED_HASH), () => conn.getLogs(), () => conn.call({ to: ADDR, data: '0x00' } as any), () => conn.estimateGas({ to: ADDR })]) {
      expect((await rejection(Promise.resolve().then(op))).code).toBe('INVALID_PARAMS');
    }
    expect(clientCalls).toHaveLength(0);
  });

  it('malformed addresses / hashes never reach the network', async () => {
    const rpc = mkRpc();
    expect((await rejection(rpc.getBalance('SQ:1234'))).code).toBe('INVALID_ADDRESS');
    expect((await rejection(rpc.getNonce('0x' + 'ab'.repeat(32)))).code).toBe('INVALID_ADDRESS');
    expect((await rejection(rpc.getTxReceipt('zz'))).code).toBe('INVALID_PARAMS');
    expect(clientCalls).toHaveLength(0);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('C. direct mode (no privateRpc) is unchanged', () => {
  it('uses the configured endpoint, bridge headers and JSON body — never the relay', async () => {
    directAllowed = true;
    const base = `http://127.0.0.1:${directPort}`;
    const rpc = new SqRpc({ rpcUrl: base, chainId: CHAIN, retries: 0, timeoutMs: 3_000 });
    expect(rpc.privateRpc).toBeUndefined();
    expect(rpc.rpcUrls).toEqual([base]);

    expect((await rpc.getStatus()).chain_id).toBe(CHAIN);
    await rpc.assertChainId();
    expect((await rpc.getLatestBlock()) as any).toEqual({ height: 5 });
    expect((await rpc.getBalance(ADDR)).balance).toBe('42');
    const sub = await rpc.submitTransaction(RAW_TX);
    expect(sub.status).toBe('accepted');

    expect(clientCalls.map((c) => c.url)).toEqual([
      `${base}/status`,
      `${base}/status`,
      `${base}/block/latest`,
      `${base}/balance/${encodeURIComponent(ADDR)}`,
      `${base}/tx/submit`,
    ]);
    for (const c of clientCalls) expect(c.headers['x-sqc-bridge']).toBeTruthy();
    expect(clientCalls.at(-1)!.headers['content-type']).toBe('application/json');
    expect(clientCalls.at(-1)!.method).toBe('POST');
    expect(relay.requests).toBe(0);
    expect(gateway.outerCalls).toBe(0);
    // Direct mode re-serialises through JSON.parse/stringify (pre-existing behaviour): lossy for 2^53+1.
    expect(directHits.at(-1)!.body).not.toContain('9007199254740993');
  });

  it('direct mode still validates chain_id locally and allows non-allowlisted routes', async () => {
    directAllowed = true;
    const base = `http://127.0.0.1:${directPort}`;
    const rpc = new SqRpc({ rpcUrl: base, chainId: CHAIN, retries: 0 });
    const err = await rejection(rpc.submitTransaction(RAW_TX.replace(CHAIN, 'other-chain')));
    expect(err.code).toBe('CHAIN_MISMATCH');
    expect(directHits).toHaveLength(0);
    await expect(rpc.getTx(PRESEED_HASH)).rejects.toMatchObject({ code: 'RPC' }); // 404 from the tiny server, but it was *sent*
    expect(directHits).toHaveLength(1);
  });

  it('direct mode rejects https-only violations and ignores nothing about privateRpc absence', () => {
    expect(() => new SqRpc({ rpcUrl: 'http://rpc.example.com' })).toThrow(BridgeError);
    expect(new SqRpc({ rpcUrl: 'http://rpc.example.com', allowInsecureHttp: true }).privateRpc).toBeUndefined();
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('D. Connection / toRpcOptions / RpcTransport preserve private mode', () => {
  it('Connection({ privateRpc }) pins the relay and ignores rpcUrl / rpcUrls', async () => {
    const conn = new Connection({
      privateRpc: privateOpts(),
      rpcUrl: 'http://127.0.0.1:1/never',
      rpcUrls: ['http://127.0.0.1:2/never'],
      timeoutMs: 3_000,
    });
    expect(conn.transport).toBeInstanceOf(RpcTransport);
    expect(conn.rpcUrls).toEqual([relay.url]);
    expect(conn.rpcUrl).toBe(relay.url);
    expect(conn.chainId).toBe(CHAIN);
    expect((conn.transport as RpcTransport).retries).toBe(0);

    expect((await conn.getBalance(ADDR)).balance).toBe('1000');
    expect((await conn.getNonce(ADDR)).nonce).toBe(0);
    expect((await conn.getTxReceipt(PRESEED_HASH)).amount).toBe(PRESEED_AMOUNT);
    expect((await conn.submitTransaction(RAW_TX)).hash).toBe(RAW_TX_HASH);
    expectOnlyRelay(4);
  });

  it('toRpcOptions() round-trips private mode and carries no direct endpoint', async () => {
    const conn = new Connection({ privateRpc: privateOpts({ relayUrl: relay.url }) });
    const opts = conn.toRpcOptions();
    expect(opts.privateRpc).toMatchObject({ relayUrl: relay.url, targetAuthority: AUTHORITY, chainId: CHAIN });
    expect(opts.rpcUrls).toEqual([relay.url]);
    expect(opts.rpcUrl).toBe(relay.url);
    expect(opts.retries).toBe(0);

    const again = new Connection(opts);
    expect(again.transport.privateRpc).toBeDefined();
    expect(again.rpcUrls).toEqual([relay.url]);
    expect((await again.getBalance(ADDR)).balance).toBe('1000');
    expect((await rejection(Promise.resolve().then(() => again.getStatus()))).code).toBe('INVALID_PARAMS');
    expectOnlyRelay(1);

    const rpc2 = new SqRpc(opts);
    expect(rpc2.privateRpc?.relayUrl).toBe(relay.url);
    expect((await rpc2.getNonce(ADDR)).nonce).toBe(0);
  });

  it('direct Connection.toRpcOptions() has no privateRpc key', () => {
    const conn = new Connection({ rpcUrl: 'http://127.0.0.1:1', chainId: CHAIN });
    expect('privateRpc' in conn.toRpcOptions()).toBe(false);
    expect(conn.transport.privateRpc).toBeUndefined();
  });

  it('RpcTransport / fromSqRpc / existingRpc / deprecated .rpc all stay private', async () => {
    const t = new RpcTransport({ privateRpc: privateOpts() });
    expect(t.privateRpc).toBeDefined();
    expect(t.rpcUrls).toEqual([relay.url]);
    expect((await t.getBalance(ADDR)).balance).toBe('1000');

    const rpc = mkRpc();
    const viaFrom = Connection.fromSqRpc(rpc);
    const viaExisting = new Connection({ existingRpc: rpc });
    for (const c of [viaFrom, viaExisting]) {
      expect(c.transport.privateRpc).toBeDefined();
      expect(c.rpc).toBe(rpc);
      expect(c.rpcUrls).toEqual([relay.url]);
      expect((await c.getNonce(ADDR)).nonce).toBe(0);
    }
    expect(RpcTransport.fromSqRpc(rpc).privateRpc?.chainId).toBe(CHAIN);
    expectOnlyRelay(3);
  });

  it('never touches the default RPC URLs, even when no rpcUrl is given', async () => {
    const hosts = defaultRpcHosts();
    const conn = new Connection({ privateRpc: privateOpts() });
    expect(conn.rpcUrls).toHaveLength(1);
    for (const h of hosts) expect(conn.rpcUrls.join()).not.toContain(h);
    await conn.getBalance(ADDR);
    for (const c of clientCalls) for (const h of hosts) expect(c.url).not.toContain(h);
    expectOnlyRelay(1);
  });

  it('privateRpc getter / constructor take defensive copies', async () => {
    const input = privateOpts({ gatewayKeyConfig: buildKeyConfig(KEY_ID, gatewayPublicKey()) });
    const conn = new Connection({ privateRpc: input });
    (input as any).chainId = 'mutated';
    (input.gatewayKeyConfig as Uint8Array).fill(0);
    const got = conn.transport.privateRpc!;
    expect(got.chainId).toBe(CHAIN);
    got.chainId = 'mutated-again';
    (got.gatewayKeyConfig as Uint8Array).fill(0);
    expect(conn.transport.privateRpc!.chainId).toBe(CHAIN);
    expect((await conn.getBalance(ADDR)).balance).toBe('1000'); // pinned key still intact
  });

  it('options.chainId must agree with privateRpc.chainId', () => {
    expect(() => mkRpc({ chainId: 'other-chain' })).toThrow(/chain_id mismatch/);
    expect(mkRpc({ chainId: CHAIN }).chainId).toBe(CHAIN);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('E. lossless submission', () => {
  it('raw signed JSON string reaches the node byte-for-byte (amount 2^53+1)', async () => {
    const rpc = mkRpc();
    const res = await rpc.submitTransaction(RAW_TX);
    expect(res).toEqual({ status: 'accepted', hash: RAW_TX_HASH });
    const [hit] = fixture.submits();
    expect(hit!.body.toString('utf8')).toBe(RAW_TX);
    expect(hit!.body.equals(Buffer.from(RAW_TX))).toBe(true);
    expect(hit!.body.toString()).toContain('"amount":9007199254740993,');
    expect(hit!.headers['content-type']).toBe('application/json');
    expect(fixture.submits()).toHaveLength(1);
    expectOnlyRelay(1);
  });

  it('preserves exact whitespace, key order and unicode of a string tx', async () => {
    const odd = `{ "signature" : "\\u00e9é",\n  "amount" : 9007199254740993 , "chain_id" : "${CHAIN}",\t"fee":"18014398509481985" }`;
    await mkRpc().submitTransaction(odd);
    expect(fixture.submits()[0]!.body.toString('utf8')).toBe(odd);
  });

  it('object with bigint / string / safe-number amounts is serialised losslessly', async () => {
    const rpc = mkRpc();
    const tx = {
      chain_id: CHAIN,
      type: 'transfer',
      from: ADDR,
      to: ADDR2,
      amount: 9007199254740993n,
      fee: '1000',
      nonce: 3,
      signature: 'aa',
      memo: undefined,
    };
    const res = await rpc.submitTransaction(tx);
    const want =
      `{"chain_id":"${CHAIN}","type":"transfer","from":"${ADDR}","to":"${ADDR2}",` +
      `"amount":9007199254740993,"fee":"1000","nonce":3,"signature":"aa"}`;
    expect(fixture.submits()[0]!.body.toString('utf8')).toBe(want);
    expect(res.hash).toBe(sha256hex(want));

    // Bigint fee and a string amount with a fractional part.
    await rpc.submitTransaction({ ...tx, amount: '12.5', fee: 18014398509481985n, signature: 'bb' });
    expect(fixture.submits()[1]!.body.toString('utf8')).toContain('"amount":"12.5","fee":18014398509481985');
    expectOnlyRelay(2);
  });

  it('receipt for the submitted tx reports exact string amount and fee', async () => {
    const rpc = mkRpc();
    const { hash } = await rpc.submitTransaction({
      chain_id: CHAIN,
      from: ADDR,
      amount: 9007199254740993n,
      fee: 18014398509481985n,
      signature: 'aa',
    });
    const r = await rpc.getTxReceipt(hash);
    expect(r.amount).toBe('9007199254740993');
    expect(r.fee).toBe('18014398509481985');
    expect((await rpc.getTxReceipt('0x' + hash.toUpperCase())).amount).toBe('9007199254740993');
  });

  it('chain_id mismatch / missing rejects locally (string and object)', async () => {
    const rpc = mkRpc();
    for (const tx of [
      RAW_TX.replace(CHAIN, 'wrong-chain'),
      RAW_TX.replace(`"chain_id":"${CHAIN}",`, ''),
      { chain_id: 'wrong-chain', amount: 1, signature: 'aa' },
      { amount: 1, signature: 'aa' },
    ]) {
      const err = await rejection(rpc.submitTransaction(tx));
      expect(err.code).toBe('CHAIN_MISMATCH');
    }
    expect(clientCalls).toHaveLength(0);
    expect(fixture.hits).toHaveLength(0);
  });

  it('unsafe Number amounts / fields reject locally', async () => {
    const rpc = mkRpc();
    const base = { chain_id: CHAIN, signature: 'aa' };
    const bad: object[] = [
      { ...base, amount: 9007199254740993 }, // literal evaluates to 2^53 (unsafe)
      { ...base, amount: 2 ** 60 },
      { ...base, fee: 1.5 },
      { ...base, amount: -1 },
      { ...base, amount: -1n },
      { ...base, amount: 'abc' },
      { ...base, nonce: 2 ** 60 }, // unsafe integer in a non-amount field
      { ...base, nested: { x: Number.MAX_SAFE_INTEGER + 2 } },
      { ...base, amount: NaN },
    ];
    for (const tx of bad) {
      const err = await rejection(rpc.submitTransaction(tx));
      expect(err.code).toBe('INVALID_PARAMS');
    }
    expect(clientCalls).toHaveLength(0);
    expect(fixture.hits).toHaveLength(0);
  });

  it('syntactically invalid JSON strings reject locally', async () => {
    const rpc = mkRpc();
    for (const s of ['', '{', '[]', '{"chain_id":"' + CHAIN + '"} trailing', '{"chain_id":"' + CHAIN + '","amount":1.5e3}', `{"chain_id":"${CHAIN}","amount":1,"amount":2}`]) {
      const err = await rejection(rpc.submitTransaction(s));
      expect(['INVALID_PARAMS', 'CHAIN_MISMATCH']).toContain(err.code);
    }
    expect(clientCalls).toHaveLength(0);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('F. malformed submission is a definitive inner 400 (no retry)', () => {
  it('fixture 400 propagates as RPC error with status 400 and is sent exactly once', async () => {
    const rpc = mkRpc();
    const err = await rejection(rpc.submitTransaction(`{"chain_id":"${CHAIN}","amount":5}`)); // no signature
    expect(err.code).toBe('RPC');
    expect((err.details as any).status).toBe(400);
    expect(err.message).toMatch(/400 invalid transaction: missing signature/);
    expect(err.code).not.toBe('TX_OUTCOME_UNKNOWN');

    await new Promise((r) => setTimeout(r, 100));
    expect(fixture.submits()).toHaveLength(1);
    expect(relay.requests).toBe(1);
    expectOnlyRelay(1);
    expect(fixture.receipts.size).toBe(1); // only the preseeded receipt: nothing was accepted
  });

  it('same inner 400 shape as a direct node would give (message + status)', async () => {
    directAllowed = true;
    const bad = `{"chain_id":"${CHAIN}","amount":5}`;
    const direct = new SqRpc({ rpcUrl: fixture.url, chainId: CHAIN, retries: 0 });
    const dErr = await rejection(direct.submitTransaction(bad));
    const pErr = await rejection(mkRpc().submitTransaction(bad));
    expect(pErr.code).toBe(dErr.code);
    expect((pErr.details as any).status).toBe((dErr.details as any).status);
    expect(pErr.message.replace(/ \/tx\/submit/, '')).toBe(dErr.message.replace(/ \/tx\/submit/, ''));
    // Only the private call went through the relay.
    expect(clientCalls.filter((c) => c.url === relay.url)).toHaveLength(1);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('G. lost / timed-out submit → TX_OUTCOME_UNKNOWN', () => {
  async function expectUnknown(p: Promise<unknown>, reason: string) {
    const err = await rejection(p);
    expect(err.code).toBe('TX_OUTCOME_UNKNOWN');
    const d = err.details as any;
    expect(d.outcome).toBe('unknown');
    expect(d.ambiguous).toBe(true);
    expect(d.retryable).toBe(false);
    expect(d.reason).toBe(reason);
    expect(d.relay).toBe(relay.base); // origin only, no path
    return err;
  }

  it('timeout after the gateway accepted the tx: no auto-retry, receipt poll recovers', async () => {
    relay.mode = 'forward-then-hang';
    const rpc = mkRpc({ timeoutMs: 200 });
    await expectUnknown(rpc.submitTransaction(RAW_TX), 'timeout');
    await new Promise((r) => setTimeout(r, 400)); // any hidden retry would show up by now

    expect(relay.requests).toBe(1);
    expect(fixture.submits()).toHaveLength(1);
    expectOnlyRelay(1);

    // The node did accept it; look the outcome up by full hash through the protected route.
    relay.mode = 'ok';
    const receipt = await rpc.getTxReceipt(RAW_TX_HASH);
    expect(receipt).toMatchObject({ hash: RAW_TX_HASH, status: 1, amount: '9007199254740993', fee: '1000' });
    expect(fixture.submits()).toHaveLength(1);
    expectOnlyRelay(2);
  });

  it('connection dropped after forwarding → reason "network"; still no retry', async () => {
    relay.mode = 'forward-then-drop';
    const rpc = mkRpc();
    await expectUnknown(rpc.submitTransaction(RAW_TX), 'network');
    await new Promise((r) => setTimeout(r, 150));
    expect(relay.requests).toBe(1);
    expect(fixture.submits()).toHaveLength(1);
    expectOnlyRelay(1);
  });

  it('request lost before it reached the gateway is equally ambiguous (and not resent)', async () => {
    relay.mode = 'hang';
    const rpc = mkRpc({ timeoutMs: 150 });
    await expectUnknown(rpc.submitTransaction(RAW_TX), 'timeout');
    await new Promise((r) => setTimeout(r, 250));
    expect(relay.requests).toBe(1);
    expect(gateway.outerCalls).toBe(0);
    expect(fixture.hits).toHaveLength(0);
    // Not accepted → receipt lookup is a clean 404 over the same protected route.
    relay.mode = 'ok';
    const err = await rejection(rpc.getTxReceipt(RAW_TX_HASH));
    expect((err.details as any).status).toBe(404);
  });

  it.each([
    ['502', 'relay_5xx'],
    ['503', 'relay_5xx'],
    ['wrong-ctype', 'bad_response'],
    ['garbage', 'unopenable'],
    ['empty', 'unopenable'],
    ['drop', 'network'],
    ['redirect', 'network'],
  ] as const)('relay mode %s → reason %s', async (mode, reason) => {
    relay.mode = mode;
    await expectUnknown(mkRpc().submitTransaction(RAW_TX), reason);
    expect(relay.requests).toBe(1);
    expect(fixture.hits).toHaveLength(0);
    expectOnlyRelay(1);
  });

  it('reads (balance/receipt) never produce TX_OUTCOME_UNKNOWN on the same failures', async () => {
    const rpc = mkRpc({ timeoutMs: 120 });
    for (const mode of ['hang', 'drop', '502', 'garbage'] as const) {
      relay.mode = mode;
      const err = await rejection(rpc.getTxReceipt(PRESEED_HASH));
      expect(err.code).not.toBe('TX_OUTCOME_UNKNOWN');
    }
    expect(relay.requests).toBe(4);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('H. replayed sealed envelope → inner 409, node hit once', () => {
  it('duplicating network: identical envelope delivered twice, SDK surfaces the inner 409', async () => {
    // Model an on-path duplicator: the identical wire is sent twice, the SDK sees the 2nd answer.
    // Same wire ⇒ same HPKE context ⇒ the client can open the (sealed) 409.
    fetchHook = async (url, init) => {
      await realFetch(url, init); // first delivery → gateway accepts and forwards
      return realFetch(url, init); // replay → gateway answers 409
    };
    const rpc = mkRpc();
    const err = await rejection(rpc.submitTransaction(RAW_TX));
    expect(err.code).toBe('RPC');
    expect((err.details as any).status).toBe(409);
    expect(err.message).toMatch(/409.*duplicate or replayed sealed envelope/);
    expect(fixture.submits()).toHaveLength(1);
    expect(relay.requests).toBe(2);
    expect(relay.wires[0]!.equals(relay.wires[1]!)).toBe(true);
    expect(gateway.log.filter((l) => l.includes('-> 409'))).toHaveLength(1);
    expectOnlyRelay(1); // the SDK itself made exactly one call
  });

  it('harness level: same envelope twice → 202 then inner 409; new envelope of same tx is fresh', async () => {
    const req: BhttpRequestInput = {
      method: 'POST',
      scheme: 'https',
      authority: AUTHORITY,
      path: '/tx/submit',
      headers: { 'content-type': 'application/json' },
      body: new TextEncoder().encode(RAW_TX),
    };
    const fixedEph = new Uint8Array(32).fill(5);
    const a = await rawEnvelope(req, fixedEph);
    const first = await openInner(a.context, await sendRaw(a.wire));
    expect(first.status).toBe(202);
    expect(JSON.parse(new TextDecoder().decode(first.body)).hash).toBe(RAW_TX_HASH);

    const second = await openInner(a.context, await sendRaw(a.wire));
    expect(second.status).toBe(409);
    expect(new TextDecoder().decode(second.body)).toMatch(/already used/);
    expect(fixture.submits()).toHaveLength(1);

    // Replay protection is per exact envelope: a freshly sealed copy is a different envelope.
    const b = await rawEnvelope(req);
    expect((await openInner(b.context, await sendRaw(b.wire))).status).toBe(202);
    expect(fixture.submits()).toHaveLength(2);
  });

  it('replayed GETs are not blocked (replay set covers POST /tx/submit only)', async () => {
    const a = await rawEnvelope({ method: 'GET', scheme: 'https', authority: AUTHORITY, path: `/nonce/${ADDR}` }, new Uint8Array(32).fill(6));
    expect((await openInner(a.context, await sendRaw(a.wire))).status).toBe(200);
    expect((await openInner(a.context, await sendRaw(a.wire))).status).toBe(200);
    expect(fixture.hits).toHaveLength(2);
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('I. private vs direct receipt parity', () => {
  it('private receipt equals the direct ?amounts=string receipt; plain direct is lossy', async () => {
    directAllowed = true;
    const direct = new SqRpc({ rpcUrl: fixture.url, chainId: CHAIN, retries: 0 });
    const priv = mkRpc();

    const directStrings = await direct.transportGet<Record<string, unknown>>(`/tx/${PRESEED_HASH}/receipt?amounts=string`);
    const privateReceipt = await priv.getTxReceipt(PRESEED_HASH);
    expect(privateReceipt).toEqual(directStrings);
    expect(privateReceipt.amount).toBe(PRESEED_AMOUNT);
    expect(privateReceipt.fee).toBe(PRESEED_FEE);
    expect(typeof privateReceipt.amount).toBe('string');

    // Plain direct call (no query) yields JSON numbers → precision silently lost.
    const directNumbers = await direct.getTxReceipt(PRESEED_HASH);
    expect(typeof directNumbers.amount).toBe('number');
    expect(String(directNumbers.amount)).not.toBe(PRESEED_AMOUNT);
    expect(BigInt(directNumbers.amount as number)).toBe(9007199254740992n);

    // Query strings the node saw: private always forced amounts=string.
    const receiptUrls = fixture.hits.filter((h) => h.url.includes('/receipt')).map((h) => h.url);
    expect(receiptUrls).toEqual([
      `/tx/${PRESEED_HASH}/receipt?amounts=string`,
      `/tx/${PRESEED_HASH}/receipt?amounts=string`,
      `/tx/${PRESEED_HASH}/receipt`,
    ]);
  });

  it('parity for a freshly submitted tx (exact amount + fee strings)', async () => {
    directAllowed = true;
    const priv = mkRpc();
    const direct = new SqRpc({ rpcUrl: fixture.url, chainId: CHAIN, retries: 0 });
    const { hash } = await priv.submitTransaction(RAW_TX);
    const p = await priv.getTxReceipt(hash);
    const d = await direct.transportGet<Record<string, unknown>>(`/tx/${hash}/receipt?amounts=string`);
    expect(p).toEqual(d);
    expect(p).toMatchObject({ amount: '9007199254740993', fee: '1000', status: 1 });
  });
});

// ═════════════════════════════════════════════════════════════════════════════
describe('J. relay / gateway log separation', () => {
  const RELAY_FORBIDDEN = [
    'SQ:', 'SQ%3A', 'ab'.repeat(32), 'cd'.repeat(32), '/balance', '/nonce', '/tx/', 'receipt', 'submit',
    'amount', 'fee', 'chain_id', 'signature', CHAIN, AUTHORITY, 'node.sqpl.test', '9007199254740993',
    RAW_TX_HASH, PRESEED_HASH, 'smallest_spld', 'application/json',
  ];
  const GATEWAY_FORBIDDEN = [
    '127.0.0.1', '::1', 'localhost', CLIENT_MARKER_IP, 'x-forwarded-for', 'forwarded', 'x-real-ip',
    'user-agent', 'authorization', 'cookie', 'x-request-id', 'x-sqc-bridge', 'origin', 'referer',
    String(relay.port || 'relay-port'),
  ];

  async function exercise() {
    const rpc = mkRpc({ requestId: true });
    await rpc.getBalance(ADDR);
    await rpc.getNonce(ADDR);
    await rpc.submitTransaction(RAW_TX);
    await rpc.getTxReceipt(RAW_TX_HASH);
    await rejection(rpc.getBalance(ADDR_UPSTREAM_500));
    // Hostile-ish raw client: spoofed identity headers straight at the relay.
    const { wire, context } = await rawEnvelope({ method: 'GET', scheme: 'https', authority: AUTHORITY, path: `/nonce/${ADDR2}` });
    const res = await sendRaw(wire, {
      'x-forwarded-for': CLIENT_MARKER_IP,
      'x-real-ip': CLIENT_MARKER_IP,
      forwarded: `for=${CLIENT_MARKER_IP}`,
      authorization: 'Bearer secret-token',
      cookie: 'sid=abc',
      'user-agent': 'sqpl-test-agent/1.0',
      origin: 'https://dapp.example',
      referer: 'https://dapp.example/wallet',
    });
    expect((await openInner(context, res)).status).toBe(200);
  }

  it('relay log contains only opaque envelope metadata (no routes, addresses or tx payloads)', async () => {
    await exercise();
    expect(relay.log.length).toBeGreaterThanOrEqual(6);
    const text = relay.log.join('\n');
    for (const needle of RELAY_FORBIDDEN) expect(text, `relayLog leaked ${needle}`).not.toContain(needle);
    for (const line of relay.log) expect(line).toMatch(/^relay POST \d+B mode=ok$/);
  });

  it('relay never sees plaintext on the wire either (envelope bytes are opaque)', async () => {
    await exercise();
    for (const w of relay.wires) {
      const latin = w.toString('latin1');
      for (const needle of ['balance', 'nonce', 'receipt', 'SQ:', CHAIN, '9007199254740993', 'chain_id', AUTHORITY]) {
        expect(latin).not.toContain(needle);
      }
    }
  });

  it('gateway log has no client IP / identity headers, and inner requests carry none', async () => {
    await exercise();
    expect(gateway.log.length).toBeGreaterThanOrEqual(6);
    const text = gateway.log.join('\n').toLowerCase();
    for (const needle of GATEWAY_FORBIDDEN) expect(text, `gatewayLog leaked ${needle}`).not.toContain(needle.toLowerCase());
    // The gateway sees routes (it must) — but only method, path and inner status.
    for (const line of gateway.log) expect(line).toMatch(/^(GET|POST) \/\S* -> \d{3}$/);
    // Inner bHTTP headers: nothing but content-type on submits.
    expect([...gateway.innerHeaderNames]).toEqual(['content-type']);
  });

  it('spoofed identity headers on the outer request do not reach the fixture node', async () => {
    await exercise();
    for (const h of fixture.hits) {
      for (const k of ['x-forwarded-for', 'x-real-ip', 'forwarded', 'authorization', 'cookie', 'origin', 'referer', 'x-request-id', 'x-sqc-bridge']) {
        expect(h.headers[k], `${k} reached the node`).toBeUndefined();
      }
      expect(h.headers['user-agent']).toBeUndefined();
    }
  });

  it('the SDK client sends the relay nothing but OHTTP media headers', async () => {
    await exercise();
    const sdkCalls = clientCalls; // recorder only sees SDK fetches (sendRaw uses the real fetch)
    expect(sdkCalls.length).toBe(5);
    expectOnlyRelay(5);
    for (const c of sdkCalls) expect(c.body).toBeInstanceOf(Uint8Array);
  });
});
