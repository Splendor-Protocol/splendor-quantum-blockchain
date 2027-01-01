import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { BEGIN, END, refreshReadmeTiers, TIERS } from './readme-tiers.mjs';

function fixture(t) {
  const cwd = mkdtempSync(join(tmpdir(), 'sqc-tiers-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  mkdirSync(join(cwd, 'docs'));
  const file = join(cwd, 'docs', 'NETWORK_STATUS.md');
  writeFileSync(file, ['intro', BEGIN, END, 'notes'].join('\r\n'));
  writeFileSync(join(cwd, 'readme.md'), 'Short README');
  const config = { height: 12, badHead: false, change: null };
  const counts = new Map();
  const originalFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = originalFetch; });
  globalThis.fetch = async (url) => {
    const { origin, pathname } = new URL(url);
    const chain = TIERS.find((tier) => tier.rpc === origin).key;
    const reply = (data) => ({ ok: true, json: async () => data });
    if (pathname === '/status') {
      const probe = (counts.get(chain) ?? 0) + 1;
      counts.set(chain, probe);
      const status = {
        chain_id: chain, height: config.height, commit: 'a'.repeat(40), genesis_hash: 'b'.repeat(64),
        voting_set: ['SQ:one'], validator_set_size: 1, validator_set_source: 'authority_amendment',
        head_qc_present: true, head_qc_valid: true, head_qc_votes: 1, head_quorum_required: 1,
        forks: probe % 2 ? { a: 1, b: 2 } : { b: 2, a: 1 },
      };
      if (chain === 'prod' && config.change) return config.change(status, probe) ? reply(status) : { ok: false };
      return reply(status);
    }
    if (pathname === '/block/0') return reply({ header: { validator_addr: Array(32).fill(1) } });
    if (pathname === '/idx/v1/health') return reply({ checkpoint: config.height });
    if (pathname !== '/block/' + config.height) return { ok: false };
    return reply({ header: { chain_id: config.badHead ? 'other' : chain, height: config.height, tx_count: 0 } });
  };
  return { cwd, read: () => readFileSync(file, 'utf8'), config };
}

test('refresh preserves surrounding text, line endings and the separate README', async (t) => {
  const { cwd, read, config } = fixture(t);
  assert.equal(await refreshReadmeTiers({ cwd }), true);
  const first = read();
  assert.ok(first.startsWith('intro\r\n' + BEGIN));
  assert.ok(first.endsWith(END + '\r\nnotes'));
  assert.match(first, /valid, 1 vote, quorum 1/);
  assert.ok(first.includes('| Head transactions | 0 | 0 | 0 |'));
  assert.equal(readFileSync(join(cwd, 'readme.md'), 'utf8'), 'Short README');
  config.height++;
  assert.equal(await refreshReadmeTiers({ cwd, check: true }), false);
  config.change = (s) => { s.forks.c = 7; return true; };
  await assert.rejects(refreshReadmeTiers({ cwd, check: true }), /stale/);
  assert.equal(read(), first);
});

test('mixed identities and missing probes cannot overwrite evidence', async (t) => {
  const { cwd, read, config } = fixture(t);
  const original = read();
  config.change = (s, probe) => { if (probe === 2) s.chain_id = 'other'; return true; };
  await assert.rejects(refreshReadmeTiers({ cwd }), /inconsistent/);
  config.change = (_, probe) => probe !== 5;
  await assert.rejects(refreshReadmeTiers({ cwd }), /Mainnet incomplete/);
  assert.equal(read(), original);
});

test('mismatched head data cannot supply a transaction count', async (t) => {
  const { cwd, read, config } = fixture(t);
  config.badHead = true;
  await refreshReadmeTiers({ cwd });
  assert.ok(read().includes('| Head transactions | — | — | — |'));
});
