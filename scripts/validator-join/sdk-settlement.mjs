// Optional SDK exercise for the four disposable loopback nodes started by run-native-settlement.sh.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { readFileSync, writeFileSync } from 'node:fs';
import { setTimeout as delay } from 'node:timers/promises';
import { SplendorPQBridge, deployBytecode, deployQRC20, getContract, getToken } from '../../sdk/sqc-sdk/dist/index.js';

const urls = process.argv.slice(2);
assert.equal(urls.length, 4);
for (const url of urls) assert.equal(new URL(url).hostname, '127.0.0.1');
const { LAB, BIN, CHAIN_ID: chainId } = process.env;
assert(chainId.startsWith('splendor-quantum-local-'));
const opts = { rpcUrl: urls[0], chainId, networkId: 'local', retries: 0, timeoutMs: 5000 };
const issuer = new SplendorPQBridge(opts);
const recipient = new SplendorPQBridge(opts);

async function waitFor(work) {
  const end = Date.now() + 30000;
  while (Date.now() < end) {
    const result = await work();
    if (result) return result;
    await delay(250);
  }
  throw new Error('Loopback nodes did not confirm within 30 seconds');
}

async function checkAll(hash) {
  const tx = hash.replace(/^0x/i, '').toLowerCase();
  const receipts = await Promise.all(urls.map(async url => waitFor(async () => {
    const res = await fetch(url + '/tx/' + tx + '/receipt');
    if (res.status === 404) return;
    assert.equal(res.status, 200);
    return res.json();
  })));
  const rc = receipts[0];
  for (const item of receipts) {
    assert.equal(item.status, 1);
    assert.equal(item.tx_hash, tx);
    assert.equal(item.block_hash, rc.block_hash);
  }
  const route = '/block/' + rc.block_height + '/receipt-proof/' + rc.tx_index;
  const proofs = await Promise.all(urls.map(async url => {
    const res = await fetch(url + route);
    assert.equal(res.status, 200);
    return res.json();
  }));
  for (const proof of proofs) {
    assert.equal(Buffer.from(proof.outcome.tx_hash).toString('hex'), tx);
    assert.equal(proof.outcome.status, 1);
    assert.deepEqual(proof, proofs[0]);
  }
  return rc;
}

try {
  await issuer.init();
  await recipient.init();
  await issuer.connectFromSeed(randomBytes(32).toString('hex'));
  await issuer.rpc.assertChainId();
  const addresses = [];
  for (let i = 0; i < 12; i++) {
    await recipient.connectFromSeed(randomBytes(32).toString('hex'));
    addresses.push(recipient.getAddress());
  }
  assert.equal(new Set(addresses).size, addresses.length);
  execFileSync(BIN + '/sqc-wallet', ['send', '-w', LAB + '/keys/A.sqwallet', '--node', urls[0],
    '--chain-id', chainId, '--to', issuer.getAddress(), '--amount', '2', '--fee', '100000000000000000'],
    {input: readFileSync(LAB + '/run/wallet.pass', 'utf8') + '\n', stdio: ['pipe', 'ignore', 'pipe']});
  await waitFor(async () => BigInt((await issuer.getBalance()).balance) > 0n);
  const start = Date.now();
  const payment = await issuer.sendTransfer({to: addresses[0], amount: '17', fee: '100000', waitForConfirmation: true});
  await checkAll(payment.hash);
  const issued = await deployQRC20(issuer, {name: 'Loopback Asset', symbol: 'TST', decimals: 8, totalSupply: '10000', fixedSupply: true}, {fee: '100000', waitForConfirmation: true});
  await checkAll(issued.result.hash);
  const token = getToken(issuer.connection, issued.address);
  assert.equal((await token.tokenInfo()).fixed_supply, true);
  const timings = [], expected = new Map();
  for (let i = 0; i < 24; i++) {
    const addr = addresses[i % addresses.length], amount = BigInt(i + 1);
    const before = Date.now();
    const sent = await token.transfer(issuer, addr, amount.toString());
    await checkAll(sent.hash);
    timings.push(Date.now() - before);
    expected.set(addr, (expected.get(addr) ?? 0n) + amount);
  }
  for (const [addr, total] of expected) assert.equal(await token.balanceOf(addr), total.toString());
  assert.equal(await token.balanceOf(issuer.getAddress()), '9700');
  const beneficiary = addresses[0];
  for (const address of [issued.address, beneficiary]) assert.match(address, /^SQ:[0-9a-f]{64}$/i);
  const sourcePath = LAB + '/local-payout.qsol';
  writeFileSync(sourcePath, `contract LocalPayout {
    uint256 paid;
    function collect() public {
      require(paid == 0);
      paid = 1;
      qrc20Transfer(0x${issued.address.slice(3)}, 0x${beneficiary.slice(3)}, 7);
    }
  }`);
  const bytecode = execFileSync(BIN + '/sqc-solc', ['-hex-only', sourcePath], {encoding: 'utf8'}).trim();
  const reserve = await deployBytecode(issuer, bytecode);
  await checkAll(reserve.result.hash);
  const deposit = await token.transfer(issuer, reserve.address, '17');
  await checkAll(deposit.hash);
  assert.equal(await token.balanceOf(reserve.address), '17');
  const payout = await getContract(issuer.connection, reserve.address).call(issuer, 'collect()', []);
  await checkAll(payout.hash);
  assert.equal(await token.balanceOf(beneficiary), (expected.get(beneficiary) + 7n).toString());
  assert.equal(await token.balanceOf(reserve.address), '10');
  assert.equal(await token.balanceOf(issuer.getAddress()), '9683');
  assert.equal(await token.totalSupply(), '10000');
  timings.sort((a, b) => a - b);
  console.log(JSON.stringify({ confirmedTransactions: 29, validators: urls.length, newTokenHolders: addresses.length,
    reserveDeposited: '17', reservePaid: '7', reserveRemaining: '10', totalSupply: '10000',
    transferMedianMs: timings[12], transferMaxMs: timings.at(-1), elapsedMs: Date.now() - start }));
} finally {
  issuer.disconnect();
  recipient.disconnect();
}
