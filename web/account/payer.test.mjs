import { test } from 'node:test';
import assert from 'node:assert/strict';
import { notServed, errorSentence, stoppedReasonWord } from './lib.js';

const pad = (n) => String(n).padStart(2, '0');
const MONTHS = ['January', 'February', 'March', 'April', 'May', 'June', 'July', 'August', 'September', 'October', 'November', 'December'];
const dayMonthAt = (d) => `${d.getDate()} ${MONTHS[d.getMonth()]}, ${pad(d.getHours())}:${pad(d.getMinutes())}`;
const futureAt = Math.floor(Date.now() / 1000) + 86400;

test('the page knows the payer: new helpers exist', async () => {
  const L = await import('./lib.js');
  assert.equal(typeof L.leftToSpend, 'function');
  assert.equal(typeof L.paysKey, 'function');
  assert.equal(typeof L.accountNote, 'function');
  assert.equal(L.PAID_BY_LINE, 'Paid by another 0G account');
});

test('Left to spend: not shown to you, and another account that pays', async () => {
  const { leftToSpend } = await import('./lib.js');
  assert.equal(leftToSpend(null, false), "Only the account's owner sees what is left");
  assert.equal(leftToSpend(undefined, false), "Only the account's owner sees what is left");
  assert.equal(leftToSpend(null, true), 'Paid by another account');
  assert.equal(leftToSpend(4982350, false), '$4.98');
  assert.equal(leftToSpend(4982350, true), '$4.98');
});

test('the money: what the account holds and what sandboxes may use of it now', async () => {
  const { moneyBlocks } = await import('./lib.js');
  assert.deepEqual(moneyBlocks({ balance_micros: 19962609, left_micros: 4990652, sponsored: false }), [['Balance', '$19.96'], ['For sandboxes now', '$4.99']]);
  assert.deepEqual(moneyBlocks({ balance_micros: 19962609, left_micros: null, sponsored: false }), [['Balance', '$19.96'], ['For sandboxes now', 'All of it']]);
  assert.deepEqual(moneyBlocks({ balance_micros: 0, left_micros: 0, sponsored: false }), [['Balance', '$0.00'], ['For sandboxes now', '$0.00']]);
  assert.deepEqual(moneyBlocks({ balance_micros: -1500, left_micros: 0, sponsored: false }), [['Balance', '-$0.0015'], ['For sandboxes now', '$0.00']]);
  for (const balance of [null, undefined, 'x']) {
    assert.deepEqual(moneyBlocks({ balance_micros: balance, left_micros: 4982350, sponsored: false }), [['Left to spend', '$4.98']]);
    assert.deepEqual(moneyBlocks({ balance_micros: balance, left_micros: null, sponsored: true }), [['Left to spend', 'Paid by another account']]);
  }
});

test('the Account line: the id, and who pays, only when the fields are readable', async () => {
  const { accountNote } = await import('./lib.js');
  assert.deepEqual(accountNote({ account_id: '5b1f0c1e', sponsored: true }), { id: '5b1f0c1e', sponsored: true });
  assert.deepEqual(accountNote({ account_id: '5b1f0c1e' }), { id: '5b1f0c1e', sponsored: false });
  assert.deepEqual(accountNote({ account_id: '5b1f0c1e', sponsored: 'yes' }), { id: '5b1f0c1e', sponsored: false });
  assert.equal(accountNote({}), null);
  assert.equal(accountNote({ account_id: 17 }), null);
  assert.equal(accountNote(null), null);
});

test('the Key of a sandbox shows the wallet, and falls back to the old id', async () => {
  const { paysKey } = await import('./lib.js');
  assert.equal(paysKey('0xabc1230000000000000000000000000000000000', 'key-9'), '0xabc1230000000000000000000000000000000000');
  assert.equal(paysKey(undefined, 'key-9'), 'key-9');
  assert.equal(paysKey('', 'key-9'), 'key-9');
  assert.equal(paysKey(42, 'key-9'), 'key-9');
  assert.equal(paysKey({ a: 1 }, 'key-9'), 'key-9');
  assert.equal(paysKey(undefined, undefined), '');
});

test('notServed: it says when a stop goes on by itself', async () => {
  const words = dayMonthAt(new Date(futureAt * 1000));
  assert.equal(notServed('key_budget', futureAt),
    `Your account cannot start sandboxes now: the budget of this key is used up. It goes on by itself on ${words}.`);
  assert.equal(notServed('key_budget', 0), 'Your account cannot start sandboxes now: the budget of this key is used up.');
  assert.equal(notServed('key_budget'), 'Your account cannot start sandboxes now: the budget of this key is used up.');
  assert.equal(notServed('key_budget', Math.floor(Date.now() / 1000) - 600),
    'Your account cannot start sandboxes now: the budget of this key is used up.');
  assert.equal(notServed(''), 'Your account cannot start sandboxes now: no reason given.');
});

test('a 403 verdict hands its resets_at over', () => {
  const words = dayMonthAt(new Date(futureAt * 1000));
  assert.equal(errorSentence({ status: 403, json: { error: 'verdict', reason: 'sponsor_cap', resets_at: futureAt } }),
    `Your account cannot start sandboxes now: the limit its sponsor set is reached. It goes on by itself on ${words}.`);
  assert.equal(errorSentence({ status: 403, json: { error: 'verdict', reason: 'sponsor_cap', resets_at: 0 } }),
    'Your account cannot start sandboxes now: the limit its sponsor set is reached.');
  assert.equal(errorSentence({ status: 403, json: { error: 'verdict', reason: 'sponsor_cap' } }),
    'Your account cannot start sandboxes now: the limit its sponsor set is reached.');
});

test('not enough money on the account that pays, without a left that may be shown', () => {
  assert.equal(errorSentence({ status: 403, json: { error: 'insufficient_balance', needed_micros: 10000 } }),
    'Not enough money left on the account that pays: the first ten minutes need $0.0100.');
  assert.equal(errorSentence({ status: 403, json: { error: 'insufficient_balance', needed_micros: 10000, left_micros: null } }),
    'Not enough money left on the account that pays: the first ten minutes need $0.0100.');
  assert.equal(errorSentence({ status: 403, json: { error: 'insufficient_balance', needed_micros: 13810, left_micros: '4200' } }),
    'Not enough money left on the account that pays: the first ten minutes need $0.0138.');
});

test('not enough money with a left that may be shown stays as it was', () => {
  assert.equal(errorSentence({ status: 403, json: { error: 'insufficient_balance', needed_micros: 13810, left_micros: 4200 } }),
    'Not enough money left: the first ten minutes need $0.0138 and $0.0042 is left.');
});

test('the words of every stop reason the page knows', () => {
  const words = {
    closed: 'The account is closed',
    account_budget: 'The account budget ran out',
    principal_budget: 'Your budget ran out',
    key_budget: 'The key budget ran out',
    sponsor_cap: 'The sponsor limit was reached',
    sponsor_ending: 'The sponsor stopped paying',
    pay_conflict: 'Payment must be sorted out',
  };
  for (const [reason, want] of Object.entries(words)) {
    assert.equal(stoppedReasonWord(reason), want);
    assert.ok(want.split(' ').length <= 5, `${reason} says it in at most five words`);
  }
  assert.equal(stoppedReasonWord('no_funds'), 'The account ran out of money');
  assert.equal(stoppedReasonWord('key_unusable'), 'The key that pays was suspended or has expired');
  assert.equal(stoppedReasonWord('stop_asked'), '');
  assert.equal(stoppedReasonWord('from_the_future'), 'from_the_future');
});
