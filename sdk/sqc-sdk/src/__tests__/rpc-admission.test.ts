import { describe, expect, it } from 'vitest';
import { BridgeError } from '../errors.js';
import { classifySubmitThrow } from '../core/rpc-admission.js';

describe('classifySubmitThrow', () => {
  it('treats 202-path duplicate-pending as admitted', () => {
    const e = BridgeError.rpc('SQC RPC /tx/submit: 400 rejected', {
      status: 400,
      error: 'duplicate pending nonce',
    });
    expect(classifySubmitThrow(e)).toEqual({ kind: 'admitted' });
  });

  it('treats definitive validation refusals as definitive_reject', () => {
    const e = BridgeError.rpc('SQC RPC /tx/submit: 400 rejected', {
      status: 400,
      error: 'rejected: fee too low',
    });
    expect(classifySubmitThrow(e)).toEqual({
      kind: 'definitive_reject',
      reason: 'rejected: fee too low',
    });
  });

  it('keeps the reservation on nonce too low', () => {
    const e = BridgeError.rpc('SQC RPC /tx/submit: 400 rejected', {
      status: 400,
      error: 'nonce too low',
    });
    const adm = classifySubmitThrow(e);
    expect(adm.kind).toBe('unknown');
  });

  it('treats timeouts and RPC_UNAVAILABLE as unknown', () => {
    expect(classifySubmitThrow(BridgeError.timeout('timed out')).kind).toBe('unknown');
    expect(classifySubmitThrow(BridgeError.rpcUnavailable('down')).kind).toBe('unknown');
    expect(
      classifySubmitThrow(BridgeError.rpc('5xx', { status: 503, error: 'unavailable' })).kind,
    ).toBe('unknown');
  });

  it('treats 429 as unknown congestion', () => {
    expect(
      classifySubmitThrow(BridgeError.rpc('rate limited', { status: 429 })).kind,
    ).toBe('unknown');
  });

  it('treats an HTTP timeout as an unknown submission outcome', () => {
    const error = BridgeError.rpc('request timed out', { status: 408 });
    expect(classifySubmitThrow(error).kind).toBe('unknown');
  });

  it('treats a 4xx after an ambiguous prior attempt as unknown', () => {
    const e = BridgeError.rpc('SQC RPC /tx/submit: 400 rejected', {
      status: 400,
      error: 'rejected: fee too low',
      priorAttemptAmbiguous: true,
    });
    expect(classifySubmitThrow(e).kind).toBe('unknown');
  });

  it('treats CHAIN_MISMATCH as definitive', () => {
    expect(classifySubmitThrow(BridgeError.chainMismatch('a', 'b'))).toEqual({
      kind: 'definitive_reject',
      reason: 'chain_id mismatch: got a, want b',
    });
  });
});
