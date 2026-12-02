import { describe, expect, it } from 'vitest';
import { bytesToHex, hexToBytes } from '@noble/hashes/utils';
import { x25519 } from '@noble/curves/ed25519';
import {
  decodeBhttpRequest,
  decodeBhttpResponse,
  encodeBhttpRequest,
  openOhttpRequestAsGateway,
  openOhttpResponse,
  parseOhttpKeys,
  preparePrivateSignedTx,
  sealOhttpRequest,
  sealOhttpResponseAsGateway,
  validatePrivateRpcOptions,
} from '../core/transport/sqpl.js';

// RFC 9458 Appendix A (same vector as internal/sqpl/ohttp_test.go).
const SECRET = hexToBytes('3c168975674b2fa8e465970b79c8dcf09f1c741626480bd4c6162fc5b6a98e1a');
const REQUEST = hexToBytes(
  '010020000100014b28f881333e7c164ffc499ad9796f877f4e1051ee6d31bad19dec96c208b4726374e469135906992e1268c594d2a10c695d858c40a026e7965e7d86b83dd440b2c0185204b4d63525',
);
const WANT_REQUEST = '00034745540568747470730b6578616d706c652e636f6d012f';
const WANT_RESPONSE = hexToBytes('c789e7151fcba46158ca84b04464910d86f9013e404feea014e7be4a441f234f857fbd');

function keyConfig(id: number, pk: Uint8Array): string {
  const cfg = new Uint8Array([id, 0x00, 0x20, ...pk, 0x00, 0x04, 0x00, 0x01, 0x00, 0x01]);
  return bytesToHex(new Uint8Array([cfg.length >> 8, cfg.length & 0xff, ...cfg]));
}

describe('SQPL OHTTP (RFC 9458 Appendix A)', () => {
  it('opens the published request and reproduces the published response', async () => {
    const opened = await openOhttpRequestAsGateway(SECRET, REQUEST);
    expect(opened.keyId).toBe(1);
    expect(bytesToHex(opened.plaintext)).toBe(WANT_REQUEST);

    const inner = decodeBhttpRequest(opened.plaintext);
    expect(inner).toMatchObject({ method: 'GET', scheme: 'https', authority: 'example.com', path: '/' });

    const response = hexToBytes('0140c8');
    expect(decodeBhttpResponse(response).status).toBe(200);
    const sealed = await sealOhttpResponseAsGateway(opened.context, response, WANT_RESPONSE.slice(0, 16));
    expect(bytesToHex(sealed)).toBe(bytesToHex(WANT_RESPONSE));

    // The client-side opener must read the same ciphertext given the same context.
    const plain = await openOhttpResponse(opened.context, WANT_RESPONSE);
    expect(bytesToHex(plain)).toBe('0140c8');
  });

  it('round-trips client -> gateway -> client with a deterministic ephemeral key', async () => {
    const pk = x25519.getPublicKey(SECRET);
    const keys = parseOhttpKeys(keyConfig(7, pk));
    expect(keys.keyId).toBe(7);
    const body = encodeBhttpRequest({ method: 'POST', scheme: 'https', authority: 'node.example', path: '/tx/submit', body: new Uint8Array([1, 2, 3]) });
    const { wire, context } = await sealOhttpRequest(keys, body, { ephemeralPrivateKey: new Uint8Array(32).fill(9) });
    const gw = await openOhttpRequestAsGateway(SECRET, wire);
    expect(bytesToHex(gw.plaintext)).toBe(bytesToHex(body));
    const res = await sealOhttpResponseAsGateway(gw.context, hexToBytes('0140c8'));
    expect(bytesToHex(await openOhttpResponse(context, res))).toBe('0140c8');
    // tamper
    res[res.length - 1] ^= 1;
    await expect(openOhttpResponse(context, res)).rejects.toThrow();
  });

  it('rejects wrong suites and malformed collections', () => {
    const pk = x25519.getPublicKey(SECRET);
    const bad = new Uint8Array([1, 0x00, 0x20, ...pk, 0x00, 0x04, 0x00, 0x01, 0x00, 0x02]);
    const hex = bytesToHex(new Uint8Array([0, bad.length, ...bad]));
    expect(() => parseOhttpKeys(hex)).toThrow();
    expect(() => parseOhttpKeys('zz')).toThrow();
    expect(() => parseOhttpKeys(keyConfig(1, pk).slice(0, -4))).toThrow();
  });
});

describe('SQPL bHTTP', () => {
  it('round-trips requests and decodes responses with interim 1xx', () => {
    const enc = encodeBhttpRequest({ method: 'GET', scheme: 'https', authority: 'a.b', path: '/balance/x', query: 'amounts=string', headers: { Accept: 'application/json' } });
    expect(decodeBhttpRequest(enc)).toMatchObject({ path: '/balance/x?amounts=string', headers: { accept: 'application/json' } });
  });

  it('decodes a response with 103 interim + body', () => {
    const full = new Uint8Array([
      0x01,
      0x40, 0x67, 0x00, // 103, empty headers
      0x40, 0xc8, // 200
      0x04, 0x01, 0x78, 0x01, 0x79, // header section (4 bytes): x: y
      0x02, 0x68, 0x69, // body "hi"
      0x00, // empty trailers
    ]);
    const d = decodeBhttpResponse(full);
    expect(d.status).toBe(200);
    expect(d.headers).toEqual({ x: 'y' });
    expect(new TextDecoder().decode(d.body)).toBe('hi');
  });
});

describe('SQPL lossless tx JSON', () => {
  const big = '123456789012345678901234567890';
  it('preserves string input byte-for-byte including huge ints', () => {
    const s = `{ "chain_id": "sqc-1", "amount": ${big}, "fee": "0.5", "nonce": 9007199254740993 }`;
    expect(preparePrivateSignedTx(s, 'sqc-1')).toBe(s);
  });
  it('rejects bad amounts, duplicates, chain mismatch, bad JSON', () => {
    expect(() => preparePrivateSignedTx('{"chain_id":"a","amount":-1}', 'a')).toThrow();
    expect(() => preparePrivateSignedTx('{"chain_id":"a","amount":1.5}', 'a')).toThrow();
    expect(() => preparePrivateSignedTx('{"chain_id":"a","amount":1e3}', 'a')).toThrow();
    expect(() => preparePrivateSignedTx('{"chain_id":"a","chain_id":"b"}', 'a')).toThrow();
    expect(() => preparePrivateSignedTx('{"chain_id":"b"}', 'a')).toThrow();
    expect(() => preparePrivateSignedTx('{"amount":1}', 'a')).toThrow();
    expect(() => preparePrivateSignedTx('{"chain_id":"a",}', 'a')).toThrow();
  });
  it('serializes objects exactly', () => {
    const out = preparePrivateSignedTx({ chain_id: 'a', amount: 10n ** 30n, fee: '1.25', nonce: 3 }, 'a');
    expect(out).toBe('{"chain_id":"a","amount":1000000000000000000000000000000,"fee":"1.25","nonce":3}');
    expect(() => preparePrivateSignedTx({ chain_id: 'a', amount: 2 ** 60 }, 'a')).toThrow();
    expect(() => preparePrivateSignedTx({ chain_id: 'a', nonce: 2 ** 60 }, 'a')).toThrow();
  });
});

describe('validatePrivateRpcOptions', () => {
  const pk = x25519.getPublicKey(SECRET);
  const base = {
    relayUrl: 'https://relay.example.com',
    gatewayKeyConfig: keyConfig(1, pk),
    targetAuthority: 'Node.Example.com:443',
    expiresAt: Date.now() + 3600_000,
    chainId: 'sqc-1',
  };
  it('normalizes', () => {
    const v = validatePrivateRpcOptions(base);
    expect(v.relayUrl).toBe('https://relay.example.com/sqpl/relay');
    expect(v.targetAuthority).toBe('node.example.com:443');
    expect(v.keyId).toBe(1);
  });
  it('enforces https, no query, expiry', () => {
    expect(() => validatePrivateRpcOptions({ ...base, relayUrl: 'http://relay.example.com' })).toThrow();
    expect(() => validatePrivateRpcOptions({ ...base, relayUrl: 'http://relay.example.com' }, { allowInsecureHttp: true })).not.toThrow();
    expect(validatePrivateRpcOptions({ ...base, relayUrl: 'http://localhost:8080/sqpl/relay/' }).relayUrl).toBe('http://localhost:8080/sqpl/relay');
    expect(() => validatePrivateRpcOptions({ ...base, relayUrl: 'https://r.example.com/?k=1' })).toThrow();
    expect(() => validatePrivateRpcOptions({ ...base, expiresAt: Date.now() - 1 })).toThrow();
    expect(() => validatePrivateRpcOptions({ ...base, targetAuthority: 'https://x' })).toThrow();
    expect(() => validatePrivateRpcOptions({ ...base, relayUrl: 'https://169.254.169.254' })).toThrow();
  });
});
