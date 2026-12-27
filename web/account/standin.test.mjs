import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { createRequire } from 'node:module';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { standin, addressOf } from './standin.mjs';
import { requestMessage, errorSentence, notServed, stoppedReasonWord } from './lib.js';

const here = path.dirname(fileURLToPath(import.meta.url));
const ethers = createRequire(import.meta.url)(path.join(here, '../ethers.umd.min.js'));
const user = () => new ethers.Wallet(ethers.id('stand-in user'));

const encoder = new TextEncoder();
const EMPTY_SHA = createHash('sha256').update(new Uint8Array()).digest('hex');

async function start() {
  const srv = standin();
  await new Promise((done) => srv.listen(0, '127.0.0.1', done));
  return [srv, srv.address().port];
}

async function ask(port, wallet, scene, method, target, body) {
  const bodyText = body === undefined ? '' : JSON.stringify(body);
  const info = await (await fetch(`http://127.0.0.1:${port}/api/info`)).json();
  const sha = bodyText ? createHash('sha256').update(encoder.encode(bodyText)).digest('hex') : EMPTY_SHA;
  const message = requestMessage({
    method, target, bodySha256: sha, signer: info.signer,
    nonce: crypto.randomUUID().replace(/-/g, ''), now: Math.floor(Date.now() / 1000),
  });
  const signature = await wallet.signMessage(encoder.encode(message));
  const res = await fetch(`http://127.0.0.1:${port}${target}`, {
    method,
    headers: {
      'Cookie': `scene=${scene}; wallet=user`,
      'X-Wallet-Address': wallet.address.toLowerCase(),
      'X-Signed-Message': Buffer.from(message, 'utf8').toString('base64'),
      'X-Wallet-Signature': signature,
      ...(bodyText ? { 'Content-Type': 'application/json' } : {}),
    },
    body: bodyText || undefined,
  });
  let json = null;
  try { json = await res.json(); } catch { }
  return { status: res.status, json };
}

const pad = (n) => String(n).padStart(2, '0');
const MONTHS = ['January', 'February', 'March', 'April', 'May', 'June', 'July', 'August', 'September', 'October', 'November', 'December'];
const dayMonthAt = (d) => `${d.getDate()} ${MONTHS[d.getMonth()]}, ${pad(d.getHours())}:${pad(d.getMinutes())}`;

test('the stand-in knows the scenes of a payer', async () => {
  const { SCENES } = await import('./standin.mjs');
  assert.ok(SCENES.includes('sponsored'), 'a scene sponsored exists');
  assert.ok(SCENES.includes('resets'), 'a scene resets exists');
});

test('scene sponsored: an account another one pays for', async () => {
  const [srv, port] = await start();
  try {
    const { leftToSpend, paysKey, accountNote } = await import('./lib.js');
    const account = await ask(port, user(), 'sponsored', 'GET', '/v1/account');
    assert.equal(account.status, 200);
    assert.equal(account.json.sponsored, true);
    assert.equal(account.json.left_micros, null);
    assert.equal(account.json.key_address, addressOf('user'));
    assert.equal(account.json.resets_at, 0);
    assert.equal(account.json.account_id.length > 0, true);
    assert.equal(leftToSpend(account.json.left_micros, account.json.sponsored), 'Paid by another account');
    const note = accountNote(account.json);
    assert.deepEqual(note, { id: account.json.account_id, sponsored: true });
    const stopped = account.json.sandboxes.find((s) => s.stop_reason === 'sponsor_cap');
    assert.ok(stopped, 'a sandbox was stopped by the sponsor cap');
    assert.equal(stopped.state, 'stopped');
    assert.equal(stoppedReasonWord(stopped.stop_reason), 'The sponsor limit was reached');
    assert.equal(paysKey(account.json.key_address, account.json.key_id), addressOf('user'));
    const create = await ask(port, user(), 'sponsored', 'POST', '/api/sandbox', { snapshot: 'node-24' });
    assert.equal(create.status, 403);
    assert.equal(create.json.error, 'insufficient_balance');
    assert.equal(create.json.needed_micros, 10000);
    assert.equal('left_micros' in create.json, false);
    assert.equal(errorSentence({ status: create.status, json: create.json }),
      'Not enough money left on the account that pays: the first ten minutes need $0.0100.');
  } finally {
    await new Promise((done) => srv.close(done));
  }
});

test('scene resets: a stop that ends by itself tomorrow at midnight UTC', async () => {
  const [srv, port] = await start();
  try {
    const account = await ask(port, user(), 'resets', 'GET', '/v1/account');
    assert.equal(account.status, 200);
    assert.equal(account.json.serve, false);
    assert.equal(account.json.reason, 'key_budget');
    const tomorrow = new Date();
    tomorrow.setUTCDate(tomorrow.getUTCDate() + 1);
    tomorrow.setUTCHours(0, 0, 0, 0);
    assert.equal(account.json.resets_at, Math.floor(tomorrow.getTime() / 1000));
    const words = dayMonthAt(new Date(account.json.resets_at * 1000));
    assert.equal(notServed(account.json.reason, account.json.resets_at),
      `Your account cannot start sandboxes now: the budget of this key is used up. It goes on by itself on ${words}.`);
  } finally {
    await new Promise((done) => srv.close(done));
  }
});

test('an older broker sends none of the new fields and the page says what it said', async () => {
  const [srv, port] = await start();
  try {
    const { leftToSpend, paysKey, accountNote } = await import('./lib.js');
    const account = await ask(port, user(), 'normal', 'GET', '/v1/account');
    assert.equal(account.status, 200);
    assert.equal('key_address' in account.json, false);
    assert.equal('sponsored' in account.json, false);
    assert.equal('resets_at' in account.json, false);
    assert.equal(account.json.serve, true);
    assert.equal(account.json.left_micros, 4982350);
    assert.equal(leftToSpend(account.json.left_micros, false), '$4.98');
    assert.equal(paysKey(account.json.key_address, account.json.key_id), account.json.key_id);
    assert.deepEqual(accountNote({ ...account.json, account_id: account.json.account_id }), { id: account.json.account_id, sponsored: false });
  } finally {
    await new Promise((done) => srv.close(done));
  }
});
