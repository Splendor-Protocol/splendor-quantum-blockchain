/**
 * SQPL — lossless signed-transaction JSON.
 *
 * A signed tx is POSTed through the private relay byte-for-byte. We must never round-trip it
 * through `JSON.parse` / `JSON.stringify`, which would silently corrupt integers above 2^53.
 *   - string input : validated by a number-agnostic JSON scanner; the ORIGINAL string is returned.
 *   - object input : serialized by a custom writer (bigint / safe integers as exact literals).
 */
import { BridgeError } from '../../errors.js';

const MAX_DEPTH = 64;
const AMOUNT_FIELDS = ['amount', 'fee'] as const;

const INT_LITERAL_RE = /^(0|[1-9]\d*)$/;
const DECIMAL_STRING_RE = /^(0|[1-9]\d*)(\.\d+)?$/;
const JSON_NUMBER_RE = /-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/y;

function bad(msg: string): BridgeError {
  return BridgeError.invalidParams(`SQPL tx: ${msg}`);
}

// ── Number-agnostic JSON scanner ────────────────────────────────────────────
type Member = { kind: 'string' | 'number' | 'other'; raw: string };

class Scanner {
  i = 0;
  readonly top = new Map<string, Member[]>();

  constructor(readonly s: string) {}

  fail(what: string): never {
    throw bad(`invalid JSON (${what} at offset ${this.i})`);
  }

  ws(): void {
    for (;;) {
      const c = this.s.charCodeAt(this.i);
      if (c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) this.i++;
      else return;
    }
  }

  parseDocument(): void {
    this.ws();
    if (this.s[this.i] !== '{') throw bad('transaction must be a JSON object');
    this.value(0, true);
    this.ws();
    if (this.i !== this.s.length) this.fail('trailing data');
  }

  value(depth: number, isTop = false): Member['kind'] {
    if (depth > MAX_DEPTH) this.fail('nesting too deep');
    this.ws();
    const c = this.s[this.i];
    if (c === '{') {
      this.object(depth, isTop);
      return 'other';
    }
    if (c === '[') {
      this.array(depth);
      return 'other';
    }
    if (c === '"') {
      this.string();
      return 'string';
    }
    if (c === '-' || (c !== undefined && c >= '0' && c <= '9')) {
      this.number();
      return 'number';
    }
    for (const lit of ['true', 'false', 'null']) {
      if (this.s.startsWith(lit, this.i)) {
        this.i += lit.length;
        return 'other';
      }
    }
    return this.fail('unexpected token');
  }

  number(): void {
    JSON_NUMBER_RE.lastIndex = this.i;
    const m = JSON_NUMBER_RE.exec(this.s);
    if (!m) this.fail('bad number');
    this.i += m[0].length;
  }

  string(): string {
    const start = this.i;
    this.i++; // opening quote
    for (;;) {
      if (this.i >= this.s.length) this.fail('unterminated string');
      const c = this.s.charCodeAt(this.i);
      if (c === 0x22) {
        this.i++;
        return this.s.slice(start, this.i);
      }
      if (c < 0x20) this.fail('control character in string');
      if (c === 0x5c) {
        const e = this.s[this.i + 1];
        if (e === 'u') {
          if (!/^[0-9a-fA-F]{4}$/.test(this.s.slice(this.i + 2, this.i + 6))) this.fail('bad \\u escape');
          this.i += 6;
        } else if (e !== undefined && '"\\/bfnrt'.includes(e)) {
          this.i += 2;
        } else {
          this.fail('bad escape');
        }
      } else {
        this.i++;
      }
    }
  }

  array(depth: number): void {
    this.i++; // [
    this.ws();
    if (this.s[this.i] === ']') {
      this.i++;
      return;
    }
    for (;;) {
      this.value(depth + 1);
      this.ws();
      const c = this.s[this.i++];
      if (c === ']') return;
      if (c !== ',') this.fail("expected ',' or ']'");
    }
  }

  object(depth: number, isTop: boolean): void {
    this.i++; // {
    this.ws();
    if (this.s[this.i] === '}') {
      this.i++;
      return;
    }
    for (;;) {
      this.ws();
      if (this.s[this.i] !== '"') this.fail('expected object key');
      const keyRaw = this.string();
      this.ws();
      if (this.s[this.i++] !== ':') this.fail("expected ':'");
      this.ws();
      const start = this.i;
      const kind = this.value(depth + 1);
      if (isTop) {
        const key = JSON.parse(keyRaw) as string;
        const list = this.top.get(key) ?? [];
        list.push({ kind, raw: this.s.slice(start, this.i) });
        this.top.set(key, list);
      }
      this.ws();
      const c = this.s[this.i++];
      if (c === '}') return;
      if (c !== ',') this.fail("expected ',' or '}'");
    }
  }
}

function single(top: Map<string, Member[]>, key: string): Member | undefined {
  const list = top.get(key);
  if (!list) return undefined;
  if (list.length > 1) throw bad(`duplicate "${key}" field`);
  return list[0];
}

function normChain(id: string): string {
  return id.trim();
}

function checkChainId(got: string, expected: string): void {
  if (!got) throw BridgeError.chainMismatch('(missing)', expected);
  if (got !== expected) throw BridgeError.chainMismatch(got, expected);
}

function wantChain(expectedChainId: string): string {
  const want = normChain(String(expectedChainId ?? ''));
  if (!want) throw bad('expected chain id is required');
  return want;
}

// ── String path ─────────────────────────────────────────────────────────────
function prepareString(text: string, expectedChainId: string): string {
  const want = wantChain(expectedChainId);
  const sc = new Scanner(text);
  sc.parseDocument();

  const chain = single(sc.top, 'chain_id');
  if (!chain) throw BridgeError.chainMismatch('(missing)', want);
  if (chain.kind === 'string') checkChainId(normChain(JSON.parse(chain.raw) as string), want);
  else if (chain.kind === 'number' && INT_LITERAL_RE.test(chain.raw)) checkChainId(chain.raw, want);
  else throw bad('chain_id must be a string or integer literal');

  for (const field of AMOUNT_FIELDS) {
    const m = single(sc.top, field);
    if (!m) continue;
    if (m.kind === 'number') {
      if (!INT_LITERAL_RE.test(m.raw)) throw bad(`${field} must be a non-negative integer literal`);
    } else if (m.kind === 'string') {
      if (!DECIMAL_STRING_RE.test(JSON.parse(m.raw) as string)) {
        throw bad(`${field} must be a strict non-negative decimal string`);
      }
    } else {
      throw bad(`${field} must be an integer literal or decimal string`);
    }
  }
  return text; // exact bytes preserved
}

// ── Object path ─────────────────────────────────────────────────────────────
function writeNumber(n: number, path: string): string {
  if (!Number.isFinite(n)) throw bad(`${path} is not a finite number`);
  if (Number.isInteger(n) && !Number.isSafeInteger(n)) {
    throw bad(`${path} is an unsafe Number — pass a bigint or a decimal string`);
  }
  return Object.is(n, -0) ? '0' : JSON.stringify(n);
}

function writeValue(v: unknown, depth: number, path: string): string | undefined {
  if (depth > MAX_DEPTH) throw bad('nesting too deep');
  if (v === null) return 'null';
  switch (typeof v) {
    case 'string':
      return JSON.stringify(v);
    case 'boolean':
      return v ? 'true' : 'false';
    case 'number':
      return writeNumber(v, path);
    case 'bigint':
      return v.toString(10);
    case 'undefined':
      return undefined;
    case 'object':
      break;
    default:
      throw bad(`${path} has unsupported type ${typeof v}`);
  }
  const obj = v as object;
  if (ArrayBuffer.isView(obj) || obj instanceof ArrayBuffer) throw bad(`${path} must not be binary data`);
  const toJSON = (obj as { toJSON?: unknown }).toJSON;
  if (typeof toJSON === 'function') {
    return writeValue((toJSON as () => unknown).call(obj), depth + 1, path);
  }
  if (Array.isArray(obj)) {
    const parts = obj.map((x, i) => writeValue(x, depth + 1, `${path}[${i}]`) ?? 'null');
    return `[${parts.join(',')}]`;
  }
  const parts: string[] = [];
  for (const key of Object.keys(obj)) {
    const out = writeValue((obj as Record<string, unknown>)[key], depth + 1, `${path}.${key}`);
    if (out !== undefined) parts.push(`${JSON.stringify(key)}:${out}`);
  }
  return `{${parts.join(',')}}`;
}

function writeAmount(field: string, v: unknown): string {
  if (typeof v === 'bigint') {
    if (v < 0n) throw bad(`${field} must be non-negative`);
    return v.toString(10);
  }
  if (typeof v === 'number') {
    if (!Number.isSafeInteger(v) || v < 0 || Object.is(v, -0)) {
      throw bad(`${field} must be a non-negative safe integer — pass a bigint or decimal string`);
    }
    return String(v);
  }
  if (typeof v === 'string') {
    if (!DECIMAL_STRING_RE.test(v)) throw bad(`${field} must be a strict non-negative decimal string`);
    return JSON.stringify(v);
  }
  throw bad(`${field} must be a bigint, safe integer, or decimal string`);
}

function prepareObject(tx: object, expectedChainId: string): string {
  const want = wantChain(expectedChainId);
  if (tx === null || Array.isArray(tx) || typeof tx !== 'object') throw bad('transaction must be an object');
  const rec = tx as Record<string, unknown>;

  const rawChain = rec.chain_id;
  if (rawChain == null || !['string', 'number', 'bigint'].includes(typeof rawChain)) {
    throw BridgeError.chainMismatch('(missing)', want);
  }
  checkChainId(normChain(String(rawChain)), want);

  const parts: string[] = [];
  for (const key of Object.keys(rec)) {
    const value = rec[key];
    if (value === undefined) continue;
    const out = (AMOUNT_FIELDS as readonly string[]).includes(key)
      ? writeAmount(key, value)
      : writeValue(value, 1, key);
    if (out !== undefined) parts.push(`${JSON.stringify(key)}:${out}`);
  }
  return `{${parts.join(',')}}`;
}

/**
 * Produce the exact JSON request body for `/tx/submit` without number precision loss.
 * Throws BridgeError on malformed JSON, chain mismatch, or invalid amount/fee.
 */
export function preparePrivateSignedTx(signedTx: string | object, expectedChainId: string): string {
  if (typeof signedTx === 'string') return prepareString(signedTx, expectedChainId);
  if (signedTx && typeof signedTx === 'object') return prepareObject(signedTx, expectedChainId);
  throw bad('signedTx must be a JSON string or object');
}
