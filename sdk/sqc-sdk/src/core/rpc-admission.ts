/**
 * Classify whether a submit/settle RPC outcome means the signed account nonce
 * was definitely not admitted. Unknown outcomes must keep the local reservation:
 * the write may already be in the mempool.
 */
import { BridgeError, wrapUnknown, type BridgeErrorCode } from '../errors.js';

export type SubmitAdmission =
  | { kind: 'admitted' }
  | { kind: 'definitive_reject'; reason: string }
  | { kind: 'unknown'; cause: BridgeError };

/** True when a prior attempt may have reached the node before a later error. */
export function priorAttemptAmbiguous(details: unknown): boolean {
  if (!details || typeof details !== 'object') return false;
  return (details as { priorAttemptAmbiguous?: unknown }).priorAttemptAmbiguous === true;
}

export function rpcHttpStatus(e: BridgeError): number | undefined {
  const d = e.details;
  if (d && typeof d === 'object' && d !== null && 'status' in d) {
    const s = (d as { status: unknown }).status;
    if (typeof s === 'number') return s;
  }
  return undefined;
}

function errorText(e: BridgeError): string {
  const d = e.details;
  if (d && typeof d === 'object' && d !== null && 'error' in d) {
    const err = (d as { error: unknown }).error;
    if (typeof err === 'string') return err;
  }
  return e.message;
}

function isDuplicatePending(text: string): boolean {
  return /duplicate pending nonce/i.test(text);
}

function isNonceTooLow(text: string): boolean {
  return /nonce too low/i.test(text);
}

const UNKNOWN_CODES: ReadonlySet<BridgeErrorCode> = new Set([
  'NETWORK',
  'TIMEOUT',
  'RPC_UNAVAILABLE',
]);

/**
 * Classify a thrown submit/settle error for local nonce-cursor handling.
 *
 * - admitted: duplicate-pending (lost reply / retry) — keep reservation
 * - definitive_reject: client/validation refusal with no ambiguous prior attempt
 * - unknown: transport, 5xx, 429, or any path where the write may have landed
 */
export function classifySubmitThrow(e: unknown): SubmitAdmission {
  const err = wrapUnknown(e, 'RPC');
  if (priorAttemptAmbiguous(err.details)) {
    return { kind: 'unknown', cause: err };
  }
  if (UNKNOWN_CODES.has(err.code)) {
    return { kind: 'unknown', cause: err };
  }
  if (err.code === 'CHAIN_MISMATCH' || err.code === 'INVALID_FEE' || err.code === 'INVALID_AMOUNT') {
    return { kind: 'definitive_reject', reason: err.message };
  }
  if (err.code !== 'RPC') {
    return { kind: 'unknown', cause: err };
  }
  const status = rpcHttpStatus(err);
  const text = errorText(err);
  if (status === undefined) {
    return { kind: 'unknown', cause: err };
  }
  if (status === 429) {
    return { kind: 'unknown', cause: err };
  }
  if (status >= 500) {
    return { kind: 'unknown', cause: err };
  }
  if (status >= 400 && status < 500) {
    if (isDuplicatePending(text)) {
      return { kind: 'admitted' };
    }
    // Nonce already consumed elsewhere: keep the cursor advanced (do not reuse).
    if (isNonceTooLow(text)) {
      return { kind: 'unknown', cause: err };
    }
    return { kind: 'definitive_reject', reason: text || err.message };
  }
  return { kind: 'unknown', cause: err };
}
