/**
 * SQPL private RPC demo — four operations on one Connection (balance, nonce, submit, receipt).
 *
 * Builds on `dist/` — run `npm run build` in `sdk/sqc-sdk` first.
 *
 * ## Live devnet (relay + gateway + node)
 *
 * Pin configuration from the pilot channel, then:
 *
 *   export SQPL_RELAY_URL=https://relay.devnet.example/sqpl/relay
 *   export SQPL_GATEWAY_KEYS_HEX=<ohttp_keys_hex from sqpl-public.json>
 *   export SQPL_TARGET_AUTHORITY=gateway.devnet.example:443
 *   export SQPL_KEY_EXPIRY=2026-12-31T23:59:59Z
 *   export SQPL_CHAIN_ID=splendor-quantum-devnet-1
 *   # optional: compare reads against direct RPC
 *   export SQC_RPC=https://node.devnet.example:8080
 *   # optional: sign a real transfer (WASM); else demo skips submit in live mode
 *   export PQ_SEED=<64-hex ml-dsa seed>
 *   node examples/sqpl-devnet-demo.mjs
 *
 * ## Offline fixture (in-process fake relay + gateway + node)
 *
 *   node examples/sqpl-devnet-demo.mjs --fixture
 *   node examples/sqpl-devnet-demo.mjs --offline-fixture
 *   node examples/sqpl-devnet-demo.mjs --fixture --simulate-unknown-outcome
 *
 * Fixture mode uses a synthetic signed tx JSON string (no WASM). Live mode with `PQ_SEED`
 * uses the Go WASM signer for an exact raw signed JSON string on `submitTransaction`.
 *
 * ## TX_OUTCOME_UNKNOWN
 *
 * Private submit is ambiguous after timeout, network loss, or a bad relay envelope.
 * The SDK throws `BridgeError` with code `TX_OUTCOME_UNKNOWN` — poll `getTxReceipt` with
 * the hash you already have; never blind-resubmit the same signed JSON.
 */
import { createHash } from 'node:crypto';
import http from 'node:http';
import { concatBytes } from '@noble/hashes/utils';
import { x25519 } from '@noble/curves/ed25519';
import { Connection, isBridgeError, CHAIN_ID, SplendorPQBridge } from '../dist/index.js';
import {
  ResponseContentType,
  decodeBhttpRequest,
  encodeVarint,
  openOhttpRequestAsGateway,
  parseOhttpKeys,
  preparePrivateSignedTx,
  sealOhttpResponseAsGateway,
} from '../dist/core/transport/sqpl.js';

const te = new TextEncoder();
const SYNTH_SENDER = 'SQ:00000000000000000000000000000000000000000000000000000000000000aa';
const SYNTH_RECIPIENT = 'SQ:00000000000000000000000000000000000000000000000000000000000000bb';

const fixtureFlag =
  process.argv.includes('--fixture') || process.argv.includes('--offline-fixture');
const simulateUnknown = process.argv.includes('--simulate-unknown-outcome');

function encodeBhttpJsonResponse(status, obj) {
  const body = te.encode(JSON.stringify(obj));
  const emptyHeaders = encodeVarint(0);
  return concatBytes(
    Uint8Array.of(0x01),
    encodeVarint(status),
    emptyHeaders,
    encodeVarint(body.length),
    body,
    encodeVarint(0),
  );
}

function keyConfigHex(id, publicKey) {
  const cfg = new Uint8Array([id, 0x00, 0x20, ...publicKey, 0x00, 0x04, 0x00, 0x01, 0x00, 0x01]);
  const wrapped = new Uint8Array([cfg.length >> 8, cfg.length & 0xff, ...cfg]);
  return Buffer.from(wrapped).toString('hex');
}

function parseAddrFromPath(prefix, path) {
  const i = path.indexOf(prefix);
  if (i === -1) return null;
  const rest = path.slice(i + prefix.length).split(/[/?]/)[0];
  try {
    return decodeURIComponent(rest);
  } catch {
    return rest;
  }
}

/**
 * Minimal in-process SQPL stack: POST /sqpl/relay → open OHTTP → synthetic node → seal response.
 */
async function startOfflineFixture(chainId) {
  const gatewaySecret = x25519.utils.randomSecretKey();
  const gatewayPublic = x25519.getPublicKey(gatewaySecret);
  const keyId = 9;
  const gatewayKeyConfig = keyConfigHex(keyId, gatewayPublic);
  const expiresAt = new Date(Date.now() + 3600_000).toISOString();
  const targetAuthority = 'fixture-node.local:443';

  const state = {
    balances: new Map([[SYNTH_SENDER, '5000000000000000000']]),
    nonces: new Map([[SYNTH_SENDER, 0]]),
    receipts: new Map(),
    replay: new Set(),
  };

  let breakNextSubmit = false;

  const handleInner = (req) => {
    const { method, authority, path, body } = req;
    if (authority !== targetAuthority) {
      return { status: 403, json: { error: 'wrong target authority' } };
    }
    const pathname = path.includes('?') ? path.slice(0, path.indexOf('?')) : path;
    const query = path.includes('?') ? path.slice(path.indexOf('?') + 1) : '';

    if (method === 'GET' && pathname.startsWith('/balance/')) {
      const addr = parseAddrFromPath('/balance/', path);
      const bal = state.balances.get(addr) ?? '0';
      return { status: 200, json: { address: addr, balance: bal, unit: 'smallest_spld' } };
    }
    if (method === 'GET' && pathname.startsWith('/nonce/')) {
      const addr = parseAddrFromPath('/nonce/', path);
      return { status: 200, json: { address: addr, nonce: state.nonces.get(addr) ?? 0 } };
    }
    if (method === 'GET' && /^\/tx\/[0-9a-fA-F]{64}\/receipt$/.test(pathname)) {
      if (query && query !== 'amounts=string') {
        return { status: 400, json: { error: 'only amounts=string supported on private lane' } };
      }
      const hash = pathname.split('/')[2];
      const rec = state.receipts.get(hash.toLowerCase());
      if (!rec) return { status: 404, json: { error: 'receipt not found' } };
      return { status: 200, json: rec };
    }
    if (method === 'POST' && pathname === '/tx/submit') {
      const raw = new TextDecoder().decode(body);
      let parsed;
      try {
        parsed = JSON.parse(raw);
      } catch {
        return { status: 400, json: { error: 'invalid json' } };
      }
      if (String(parsed.chain_id) !== chainId) {
        return { status: 400, json: { error: 'chain_id mismatch' } };
      }
      const hash = createHash('sha256').update(raw).digest('hex');
      state.nonces.set(SYNTH_SENDER, (state.nonces.get(SYNTH_SENDER) ?? 0) + 1);
      const receipt = {
        status: 1,
        tx_hash: hash,
        amount: '1',
        fee: '1000',
      };
      state.receipts.set(hash, receipt);
      return { status: 202, json: { status: 'accepted', hash } };
    }
    return { status: 404, json: { error: 'route not on private allowlist' } };
  };

  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url ?? '/', 'http://127.0.0.1');
    if (req.method !== 'POST' || url.pathname !== '/sqpl/relay') {
      res.writeHead(404);
      res.end();
      return;
    }
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const wire = Buffer.concat(chunks);

    const digest = createHash('sha256').update(wire).digest('hex');
    if (state.replay.has(digest)) {
      res.writeHead(409, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' });
      res.end(JSON.stringify({ error: 'duplicate sealed envelope' }));
      return;
    }
    state.replay.add(digest);

    try {
      const opened = await openOhttpRequestAsGateway(gatewaySecret, wire);
      const inner = decodeBhttpRequest(opened.plaintext);
      const pathname =
        inner.path.includes('?') ? inner.path.slice(0, inner.path.indexOf('?')) : inner.path;
      if (
        simulateUnknown &&
        breakNextSubmit === false &&
        inner.method === 'POST' &&
        pathname === '/tx/submit'
      ) {
        breakNextSubmit = true;
        res.writeHead(502, { 'Cache-Control': 'no-store' });
        res.end('bad gateway');
        return;
      }
      const { status, json } = handleInner(inner);
      const plain = encodeBhttpJsonResponse(status, json);
      const sealed = await sealOhttpResponseAsGateway(opened.context, plain);
      res.writeHead(200, {
        'Content-Type': ResponseContentType,
        'Cache-Control': 'no-store',
      });
      res.end(Buffer.from(sealed));
    } catch (e) {
      res.writeHead(500, { 'Cache-Control': 'no-store' });
      res.end(String(e?.message ?? e));
    }
  });

  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const port = server.address().port;
  const relayUrl = `http://127.0.0.1:${port}/sqpl/relay`;

  return {
    relayUrl,
    gatewayKeyConfig,
    targetAuthority,
    expiresAt,
    chainId,
    close: () =>
      new Promise((resolve, reject) => server.close((err) => (err ? reject(err) : resolve()))),
  };
}

function privateRpcFromEnv() {
  const relayUrl = process.env.SQPL_RELAY_URL;
  const gatewayKeyConfig = process.env.SQPL_GATEWAY_KEYS_HEX;
  const targetAuthority = process.env.SQPL_TARGET_AUTHORITY;
  const expiresAt = process.env.SQPL_KEY_EXPIRY;
  const chainId = process.env.SQPL_CHAIN_ID || CHAIN_ID;
  const missing = [];
  if (!relayUrl) missing.push('SQPL_RELAY_URL');
  if (!gatewayKeyConfig) missing.push('SQPL_GATEWAY_KEYS_HEX');
  if (!targetAuthority) missing.push('SQPL_TARGET_AUTHORITY');
  if (!expiresAt) missing.push('SQPL_KEY_EXPIRY');
  if (missing.length) {
    throw new Error(`Live mode requires: ${missing.join(', ')} (or use --fixture)`);
  }
  parseOhttpKeys(gatewayKeyConfig);
  return {
    rpcUrl: relayUrl,
    chainId,
    allowInsecureHttp: /^http:\/\/(localhost|127\.0\.0\.1)/i.test(relayUrl),
    privateRpc: {
      relayUrl,
      gatewayKeyConfig,
      targetAuthority,
      expiresAt,
      chainId,
    },
  };
}

function fixtureSignedTxJson(chainId) {
  return JSON.stringify({
    chain_id: chainId,
    type: 'transfer',
    from: Array.from({ length: 32 }, (_, i) => (i === 31 ? 0xaa : 0)),
    to: Array.from({ length: 32 }, (_, i) => (i === 31 ? 0xbb : 0)),
    amount: '1',
    fee: '1000',
    nonce: 0,
    signature: 'c3ludGhldGljLXNpZ25hdHVyZQ==',
    public_key: 'c3ludGhldGljLXB1YmxpY2tleQ==',
  });
}

async function pollReceipt(conn, hash, attempts = 12) {
  for (let i = 0; i < attempts; i++) {
    try {
      const receipt = await conn.getTxReceipt(hash);
      if (receipt && receipt.status !== undefined) return receipt;
    } catch (e) {
      if (isBridgeError(e) && e.code === 'RPC' && e.details?.status === 404) {
        await new Promise((r) => setTimeout(r, 250));
        continue;
      }
      throw e;
    }
    await new Promise((r) => setTimeout(r, 250));
  }
  throw new Error(`receipt not indexed after ${attempts} polls`);
}

function explainTxOutcomeUnknown() {
  console.log('\n--- TX_OUTCOME_UNKNOWN (private submit) ---');
  console.log(
    'After timeout, network loss, relay 5xx, or an unopenable OHTTP response, submit throws',
  );
  console.log('BridgeError code TX_OUTCOME_UNKNOWN. Poll getTxReceipt with the known hash;');
  console.log('do not auto-retry the same signed JSON (private mode sets retries to 0).');
}

async function maybeCompareDirect(synthAddr, privateBal, privateNonce) {
  const direct = process.env.SQC_RPC;
  if (!direct) return;
  const plain = new Connection({ rpcUrl: direct, chainId: process.env.SQPL_CHAIN_ID || CHAIN_ID });
  try {
    const bal = await plain.getBalance(synthAddr);
    const nonce = await plain.getNonce(synthAddr);
    console.log('\nDirect SQC_RPC comparison:');
    console.log('  balance:', bal.balance, '(private:', privateBal, ')');
    console.log('  nonce:  ', nonce.nonce, '(private:', privateNonce, ')');
  } catch (e) {
    console.warn('SQC_RPC comparison skipped:', e.message);
  }
}

async function signWithWasm(chainId, seed) {
  const bridge = new SplendorPQBridge({
    rpcUrl: 'http://127.0.0.1:9',
    chainId,
    privateRpc: undefined,
  });
  await bridge.init();
  await bridge.connectFromSeed(seed);
  const signed = await bridge.signTransferOnly({
    to: SYNTH_RECIPIENT,
    amount: '1',
    fee: '1000',
    nonce: 0,
  });
  const from = bridge.getAddress();
  const raw = preparePrivateSignedTx(signed, chainId);
  bridge.lock();
  return { raw, from };
}

async function runFourOps(conn, chainId, submitJson, label) {
  const addr = SYNTH_SENDER;
  console.log(`\n[${label}] 1) getBalance ${addr}`);
  const bal = await conn.getBalance(addr);
  console.log('   balance:', bal.balance, bal.unit);

  console.log(`[${label}] 2) getNonce`);
  const { nonce } = await conn.getNonce(addr);
  console.log('   nonce:', nonce);

  console.log(`[${label}] 3) submitTransaction (exact signed JSON bytes)`);
  let submit;
  try {
    submit = await conn.submitTransaction(submitJson);
    console.log('   accepted:', submit.status, submit.hash);
  } catch (e) {
    if (isBridgeError(e) && e.code === 'TX_OUTCOME_UNKNOWN') {
      console.error('   TX_OUTCOME_UNKNOWN:', e.message);
      explainTxOutcomeUnknown();
      return null;
    }
    throw e;
  }

  console.log(`[${label}] 4) getTxReceipt (?amounts=string on private lane)`);
  const receipt = await pollReceipt(conn, submit.hash);
  console.log('   receipt status:', receipt.status, 'amount:', receipt.amount);
  return { bal: bal.balance, nonce, submit, receipt };
}

async function main() {
  let fixture;
  let connOpts;
  if (fixtureFlag) {
    const chainId = process.env.SQPL_CHAIN_ID || 'splendor-quantum-devnet-1';
    fixture = await startOfflineFixture(chainId);
    connOpts = {
      chainId,
      allowInsecureHttp: true,
      privateRpc: {
        relayUrl: fixture.relayUrl,
        gatewayKeyConfig: fixture.gatewayKeyConfig,
        targetAuthority: fixture.targetAuthority,
        expiresAt: fixture.expiresAt,
        chainId,
      },
    };
    console.log('SQPL offline fixture at', fixture.relayUrl);
  } else {
    connOpts = privateRpcFromEnv();
    console.log('SQPL live relay', connOpts.privateRpc.relayUrl);
  }

  const conn = new Connection(connOpts);
  await conn.assertChainId();

  const chainId = conn.chainId;
  let submitJson;
  if (fixtureFlag) {
    submitJson = fixtureSignedTxJson(chainId);
    console.log('Using synthetic signed tx (fixture only).');
  } else if (process.env.PQ_SEED) {
    const { raw, from } = await signWithWasm(chainId, process.env.PQ_SEED);
    submitJson = raw;
    console.log('Signed with WASM from PQ_SEED; sender', from);
  } else {
    console.log('Live mode: no PQ_SEED — reads only (set PQ_SEED to exercise submit).');
    const bal = await conn.getBalance(SYNTH_SENDER);
    const { nonce } = await conn.getNonce(SYNTH_SENDER);
    console.log('balance:', bal.balance, 'nonce:', nonce);
    await maybeCompareDirect(SYNTH_SENDER, bal.balance, nonce);
    explainTxOutcomeUnknown();
    return;
  }

  const result = await runFourOps(conn, chainId, submitJson, fixtureFlag ? 'fixture' : 'live');
  if (result) {
    await maybeCompareDirect(SYNTH_SENDER, result.bal, result.nonce);
  }

  explainTxOutcomeUnknown();

  if (fixture) await fixture.close();
  console.log('\nSQPL devnet demo finished.');
}

main().catch((e) => {
  console.error('FAIL:', e);
  process.exit(1);
});