import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import { loadWasmSigner } from '../wasm-loader.js';
import { authPolicyDigest, type AuthPolicyDigestParams } from '../wasm-types.js';

const golden = JSON.parse(readFileSync(new URL('../../../../core/authpolicy/testdata/vectors.json', import.meta.url), 'utf8'));
const common = {
  chain_id: golden.chain_id,
  genesis_hash: golden.genesis_hash,
  caller: golden.caller,
  nonce: golden.nonce,
};

describe('authorization policy digests', () => {
  it.each(['enroll', 'approve', 'revoke'] as const)('matches the shared %s vector', async (action) => {
    const signer = await loadWasmSigner({});
    const params: AuthPolicyDigestParams = action === 'enroll'
      ? { ...common, action,
        mldsa_pubkey: Buffer.from(Array.from({ length: 1952 }, (_, i) => i % 256)).toString('base64'),
        slh_pubkey: Buffer.from(Array.from({ length: 32 }, (_, i) => i + 96)).toString('base64') }
      : { ...common, action, target: golden.target, epoch: golden.epoch, expiry_height: golden.expiry_height };
    expect(authPolicyDigest(signer, params)).toBe(golden.vectors[action].digest);
  }, 60_000);

  it('preserves integers beyond JavaScript Number precision', async () => {
    const signer = await loadWasmSigner({});
    const params = { ...common, action: 'approve' as const, target: golden.target, epoch: golden.epoch, expiry_height: golden.expiry_height };
    expect(authPolicyDigest(signer, { ...params, nonce: '9007199254740992' }))
      .not.toBe(authPolicyDigest(signer, { ...params, nonce: '9007199254740993' }));
    expect(signer.sqAuthPolicyDigest?.(JSON.stringify({ ...params, nonce: 7 })))
      .toEqual({ error: 'invalid auth policy digest params' });
  }, 60_000);

  it('reports an unavailable policy digest on an earlier signer', () => {
    const params = { ...common, action: 'approve' as const, target: golden.target, epoch: golden.epoch, expiry_height: golden.expiry_height };
    expect(() => authPolicyDigest({}, params)).toThrow('does not support authorization policy digests');
  });
});
