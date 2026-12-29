import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  requestMessage, money, sumMoney, rateLine, rateMicros, stoppedDiskMonthMicros,
  timeWords, clockTime, fullLocal, shortAddr, sandboxState, sandboxSealed, providerState, decisionWord,
  offersOf, sortOffers, filterOffers, regionsOf, pausedListings, sizeLine, imagesOf, cheapestOf,
  errorSentence, notServed, parsePorts, parseEnv, dialogCheck, dialogBody,
  clockSkew, brokerNow, walletByRdns, agoWords, adminAction, codeLine, otherAppsWords, stoppedLine, safeUrl,
  cheapestThatTakes, sealedIsLocked, stoppedReasonWord, stopHint, orderedByLine, ownAccountLine, leftToSpend,
} from './lib.js';

const here = path.dirname(fileURLToPath(import.meta.url));
const fixtures = JSON.parse(fs.readFileSync(path.join(here, 'fixtures.json'), 'utf8'));

test('requestMessage builds one line of JSON with the broker fields', () => {
  const m = requestMessage({ method: 'POST', target: '/api/sandbox?x=1', bodySha256: 'abc', signer: '0xSigner', nonce: 'a'.repeat(32), now: 1000 });
  const parsed = JSON.parse(m);
  assert.equal(parsed.action, 'POST:/api/sandbox?x=1');
  assert.equal(parsed.body_sha256, 'abc');
  assert.equal(parsed.expires_at, 1240);
  assert.equal(parsed.nonce, 'a'.repeat(32));
  assert.deepEqual(parsed.payload, {});
  assert.equal(parsed.provider, '0xSigner');
  assert.equal(parsed.resource_id, '');
  assert.ok(!m.includes('\n'));
  assert.equal(Object.keys(parsed).length, 7);
});

test('money: 0, under $0.0001, four digits under $1, two digits with separators from $1', () => {
  assert.equal(money(0), '$0');
  assert.equal(money(99), 'under $0.0001');
  assert.equal(money(100), '$0.0001');
  assert.equal(money(76320), '$0.0763');
  assert.equal(money(82860), '$0.0829');
  assert.equal(money(36900), '$0.0369');
  assert.equal(money(386460), '$0.3865');
  assert.equal(money(13810), '$0.0138');
  assert.equal(money(4200), '$0.0042');
  assert.equal(money(1000000), '$1.00');
  assert.equal(money(12406310), '$12.41');
  assert.equal(money(1234567890), '$1,234.57');
});

test('sumMoney: two digits, under $0.01 instead of $0.00', () => {
  assert.equal(sumMoney(0), '$0.00');
  assert.equal(sumMoney(400), 'under $0.01');
  assert.equal(sumMoney(421870), '$0.42');
  assert.equal(sumMoney(4982350), '$4.98');
  assert.equal(sumMoney(12406310), '$12.41');
  assert.equal(sumMoney(100000000), '$100.00');
});

test('rate prices: ksec and kmin to per hour and per month', () => {
  const acme = fixtures.listings[1].rate;
  assert.deepEqual(rateMicros(acme), { cpu: 28080, mem: 5040, disk: 1971 });
  assert.equal(rateLine(acme), '$0.0281 per vCPU hour · $0.0050 per GB of memory and hour · $0.0020 per GB of disk and month');
  assert.equal(rateLine(fixtures.listings[0].rate), '$0.0324 per vCPU hour · $0.0045 per GB of memory and hour · $0.0026 per GB of disk and month');
  assert.equal(rateLine(fixtures.listings[3].rate), '$0.0281 per vCPU hour · $0.0050 per GB of memory and hour · $0.0020 per GB of disk and month');
});

test('disk of a stopped sandbox: whole micro-dollars a minute for a month', () => {
  assert.equal(stoppedDiskMonthMicros(10, fixtures.listings[1].rate), 0);
  assert.equal(stoppedDiskMonthMicros(10, fixtures.listings[2].rate), 43800);
  assert.equal(stoppedDiskMonthMicros(10, fixtures.listings[0].rate), 43800);
  assert.equal(sumMoney(stoppedDiskMonthMicros(10, fixtures.listings[2].rate)), '$0.04');
});

test('time words', () => {
  assert.equal(timeWords(30), '30 s ago');
  assert.equal(timeWords(59), '59 s ago');
  assert.equal(timeWords(60), '1 min ago');
  assert.equal(timeWords(240), '4 min ago'  );
  assert.equal(timeWords(3599), '59 min ago');
  assert.equal(timeWords(7200), '2 hours ago');
  assert.equal(timeWords(259200), '3 days ago');
});

test('clock time and full local time', () => {
  const d = new Date(2026, 11, 23, 14, 3, 12);
  assert.equal(clockTime(d), '14:03:12');
  assert.equal(fullLocal(d), '2026-12-23 14:03:12');
});

test('short address', () => {
  assert.equal(shortAddr('0xb502f2d58b3b4b7ad4c4e2a1d4c7b8e9f12360d6'), '0xb502…60d6');
  assert.equal(shortAddr('not-an-address'), 'not-an-address');
  assert.equal(shortAddr(''), '');
});

test('sandbox states', () => {
  assert.deepEqual(sandboxState({ state: 'started' }), { word: 'Running', tone: 'green', changing: false });
  assert.deepEqual(sandboxState({ state: 'stopped' }), { word: 'Stopped', tone: 'grey', changing: false, reason: '' });
  assert.deepEqual(sandboxState({ state: 'archived' }), { word: 'Archived', tone: 'grey', changing: false, reason: '' });
  for (const s of ['creating', 'starting', 'stopping', 'archiving', 'restoring', 'pulling_snapshot', 'deleting']) {
    const r = sandboxState({ state: s });
    assert.equal(r.tone, 'orange');
    assert.equal(r.changing, true);
    assert.ok(r.word.endsWith('…'));
  }
  assert.deepEqual(sandboxState({ state: 'pulling_snapshot' }).word, 'Pulling snapshot…');
  const failed = sandboxState({ state: 'error', errorReason: 'Sandbox exited with code 1 during start' });
  assert.equal(failed.word, 'Failed');
  assert.equal(failed.tone, 'red');
  assert.equal(failed.reason, 'Sandbox exited with code 1 during start');
  assert.deepEqual(sandboxState({ state: 'build_failed', errorReason: 'boom' }).word, 'Failed');
  assert.deepEqual(sandboxState({ state: 'unknown' }), { word: 'Provider not answering', tone: 'orange', changing: false });
  const hostile = sandboxState({ state: '<b>new state</b>' });
  assert.equal(hostile.word, '<b>new state</b>');
  assert.equal(hostile.tone, 'grey');
});

test('sealed label', () => {
  assert.equal(sandboxSealed({ labels: { '0g-sealed': 'true' } }), true);
  assert.equal(sandboxSealed({ labels: {} }), false);
  assert.equal(sandboxSealed({}), false);
});

test('provider states', () => {
  assert.deepEqual(providerState({ state: 'listed' }), { word: 'Listed', tone: 'green' });
  assert.deepEqual(providerState({ state: 'pending' }), { word: 'Waits for you', tone: 'orange' });
  assert.deepEqual(providerState({ state: 'suspended', note: 'provider unreachable' }), { word: 'Paused: provider unreachable', tone: 'orange' });
  assert.deepEqual(providerState({ state: 'stopped', note: 'asked to leave' }), { word: 'Stopped: asked to leave', tone: 'grey' });
  assert.equal(providerState({ state: 'weird' }).word, 'weird');
});

test('decision words', () => {
  assert.equal(decisionWord('admit'), 'let in');
  assert.equal(decisionWord('stop'), 'stop');
});

test('offers: one row per image and provider, cheapest first, then image, then provider', () => {
  const rows = offersOf(fixtures.listings);
  assert.equal(rows.length, 8);
  const rates = rows.map((r) => r.hourly);
  assert.deepEqual(rates, [...rates].sort((a, b) => a - b));
  const samePrice = rows.filter((r) => r.hourly === 38160);
  assert.equal(samePrice[0].snapshot, 'node-24');
  assert.equal(samePrice[0].appId, 'acme-sandbox');
  const sealed = rows.find((r) => r.appId === '0g-sandbox-provider');
  assert.equal(sealed.sealedOnly, true);
  assert.equal(rows.find((r) => r.appId === 'north-node'), undefined);
  assert.equal(sizeLine(rows[0]), '1\u00a0vCPU · 1\u00a0GB · 3\u00a0GB');
  assert.equal(sizeLine(rows.find((r) => r.snapshot === 'agentdna-base-09cf0b57' && r.appId === 'acme-sandbox')), '2\u00a0vCPU · 4\u00a0GB · 10\u00a0GB');
});

test('offers: sort ties break by image then provider', () => {
  const sorted = sortOffers([
    { hourly: 100, snapshot: 'b', appId: 'x' },
    { hourly: 100, snapshot: 'a', appId: 'z' },
    { hourly: 100, snapshot: 'a', appId: 'y' },
  ]);
  assert.deepEqual(sorted.map((r) => `${r.snapshot}/${r.appId}`), ['a/y', 'a/z', 'b/x']);
});

test('offers: search, region, sealed only', () => {
  const rows = offersOf(fixtures.listings);
  assert.equal(filterOffers(rows, { q: 'python' }).length, 2);
  assert.equal(filterOffers(rows, { q: 'acme' }).length, 4);
  assert.equal(filterOffers(rows, { q: 'PYTHON' }).length, 2);
  assert.equal(filterOffers(rows, { q: 'daytona' }).length, 1);
  assert.equal(filterOffers(rows, { region: 'eu-central' }).length, 4);
  assert.equal(filterOffers(rows, { region: 'us-central' }).length, 3);
  assert.equal(filterOffers(rows, { sealedOnly: true }).length, 3);
  assert.equal(filterOffers(rows, { region: 'eu-central', sealedOnly: true }).length, 0);
  assert.deepEqual(regionsOf(rows), ['eu-central', 'us-central']);
});

test('paused listings', () => {
  assert.deepEqual(pausedListings(fixtures.listings), ['north-node (provider unreachable)']);
});

test('images and cheapest', () => {
  const rows = offersOf(fixtures.listings);
  assert.deepEqual(imagesOf(rows), ['0g-sealed-harness-v060e', 'agentdna-base-09cf0b57', 'daytonaio/sandbox:0.5.0-slim', 'node-24', 'python-3.13', 'ubuntu-26.04-large']);
  const cheapest = cheapestOf(rows, 'agentdna-base-09cf0b57');
  assert.equal(cheapest.appId, 'acme-sandbox');
  assert.equal(cheapest.hourly, 76320);
  assert.equal(cheapestOf(rows, 'no-such-image'), null);
});

const addr = '0xb502f2d58b3b4b7ad4c4e2a1d4c7b8e9f12360d6';

test('error sentences: keys and account', () => {
  assert.equal(errorSentence({ json: { error: 'unknown_key' }, address: addr }),
    '0xb502…60d6 has no 0G Account. Open one with this wallet, or add the wallet to yours, then try again.');
  assert.equal(errorSentence({ json: { error: 'key_not_usable' } }),
    'This key cannot be used for sandboxes. It has expired, was revoked, or lacks the permission; look at it in your 0G Account.');
  assert.equal(errorSentence({ json: { error: 'insufficient_balance', needed_micros: 13810, left_micros: 4200 } }),
    'Not enough money left: the first ten minutes need $0.0138 and $0.0042 is left.');
  assert.equal(errorSentence({ json: { error: 'account_unavailable' } }),
    'Your account could not be reached. Nothing was changed. Try again in a moment.');
  assert.equal(errorSentence({ json: { error: 'registry_unavailable' } }),
    'The chain does not answer, so the broker cannot tell who its admins are. Try again in a moment.');
  assert.equal(errorSentence({ json: { error: 'not_admin' }, address: addr }),
    '0xb502…60d6 is not an admin of this broker.');
});

test('error sentences: the account says no', () => {
  const says = {
    no_funds: 'there is no money left on it', closed: 'it is closed', account_budget: 'its budget is used up',
    principal_budget: 'your budget in it is used up', key_budget: 'the budget of this key is used up',
    sponsor_cap: 'the limit its sponsor set is reached', sponsor_ending: 'its sponsor has ended the sponsorship',
    pay_conflict: 'its payment has to be sorted out in your 0G Account', under_review: 'under_review',
  };
  for (const [reason, why] of Object.entries(says)) {
    assert.equal(errorSentence({ status: 403, json: { error: 'verdict', reason } }), `Your account cannot start sandboxes now: ${why}.`);
  }
  assert.equal(notServed(''), 'Your account cannot start sandboxes now: no reason given.');
  assert.equal(errorSentence({ json: { error: 'key_unusable' } }), errorSentence({ json: { error: 'key_not_usable' } }));
  assert.equal(errorSentence({ json: { error: 'code_not_approved', note: 'code unreadable' } }),
    'Nobody can say now which code it runs, so it cannot be let in. Try again in a few minutes.');
});

test('error sentences: no provider', () => {
  assert.equal(errorSentence({ json: { error: 'no_provider', excluded: { max_hourly: 2, sealed: 1 } } }),
    'No provider fits. 2 cost more than you want to pay, 1 takes only sealed sandboxes');
  assert.equal(errorSentence({ json: { error: 'no_provider', excluded: { snapshot: 4 } } }),
    'No provider fits. 4 do not have this image');
  assert.equal(errorSentence({ json: { error: 'no_provider', excluded: { not_listed: 1, sealed_only: 3, regions: 2 } } }),
    'No provider fits. 1 takes no orders now, 3 also take sandboxes that are not sealed, 2 are in another region');
  assert.equal(errorSentence({ json: { error: 'no_provider', excluded: { providers: 5, odd_name: 1 } } }),
    'No provider fits. odd_name: 1');
  assert.equal(errorSentence({ json: { error: 'no_provider' } }), 'No provider fits.');
  const all = { not_listed: 1, sealed: 2, sealed_only: 1, regions: 1, providers: 3, max_rate: 0, snapshot: 1, max_hourly: 1 };
  assert.equal(errorSentence({ json: { error: 'no_provider', excluded: all } }),
    'No provider fits. 1 takes no orders now, 2 take only sealed sandboxes, 1 also takes sandboxes that are not sealed, '
    + '1 is in another region, 1 does not have this image, 1 costs more than you want to pay');
});

test('error sentences: create, provider, admin', () => {
  assert.equal(errorSentence({ json: { error: 'rate_mismatch' } }), 'The price has just changed. Look at the offer again.');
  assert.equal(errorSentence({ json: { error: 'create_unanswered' } }),
    'The provider did not answer in time. Nothing is billed; if a sandbox was made after all, it is deleted.');
  assert.equal(errorSentence({ json: { error: 'size_mismatch' } }),
    'The provider made something else than it offers. That sandbox is deleted, nothing is billed.');
  assert.equal(errorSentence({ json: { error: 'image_mismatch' } }),
    'The provider made something else than it offers. That sandbox is deleted, nothing is billed.');
  assert.equal(errorSentence({ json: { error: 'provider_unreachable' } }), 'The provider does not answer. Try again in a few minutes.');
  assert.equal(errorSentence({ json: { error: 'provider_code_not_approved' } }),
    'This provider runs code that the broker has not approved. Nothing can be started there now.');
  assert.equal(errorSentence({ json: { error: 'not_found' } }), 'This sandbox no longer exists.');
  assert.equal(errorSentence({ json: { error: 'owner_changed' } }), 'The owner is another one since this list was loaded. Refresh and look again.');
  assert.equal(errorSentence({ json: { error: 'code_not_approved' } }), 'Its code is not approved, so it cannot be let in.');
  assert.equal(errorSentence({ json: { error: 'decided_meanwhile' } }), 'Another admin has decided about it in the meantime. Refresh and look again.');
});

test('error sentences: signature, busy, other, transport', () => {
  assert.equal(errorSentence({ json: { error: 'unauthorized' } }),
    'The signature was not accepted. Try again; if it stays, check the clock of this computer.');
  assert.equal(errorSentence({ json: { error: 'busy' } }), 'Too much at once. Try again in a few seconds.');
  assert.equal(errorSentence({ json: { error: 'Sandbox is not stopped' } }), 'The provider says: Sandbox is not stopped');
  assert.equal(errorSentence({ json: { error: 'bad_request' } }), 'The provider says: bad_request');
  assert.equal(errorSentence({ status: 500 }), 'The broker could not answer. Refresh to see what is true now.');
  assert.equal(errorSentence({ status: 503, json: null }), 'The broker could not answer. Refresh to see what is true now.');
  assert.equal(errorSentence({}), 'The broker cannot be reached. Check your connection and try again.');
});

test('ports: parsing, duplicates, reserved, range, count', () => {
  assert.deepEqual(parsePorts('8080, 3000').ports, [8080, 3000]);
  assert.equal(parsePorts('').ports.length, 0);
  assert.equal(parsePorts('8080,8080').error, 'Port 8080 is in the list twice.');
  assert.equal(parsePorts('2280').error, 'Port 2280 is kept by the broker.');
  assert.equal(parsePorts('22222').error, 'Port 22222 is kept by the broker.');
  assert.equal(parsePorts('33333').error, 'Port 33333 is kept by the broker.');
  assert.equal(parsePorts('0').error, 'Ports are whole numbers from 1 to 65535, separated by commas.');
  assert.equal(parsePorts('70000').error, 'Ports are whole numbers from 1 to 65535, separated by commas.');
  assert.equal(parsePorts('x').error, 'Ports are whole numbers from 1 to 65535, separated by commas.');
  assert.equal(parsePorts(Array(17).fill('8080').join(',')).error, 'No more than 16 ports.');
  assert.equal(parsePorts('8080, 8081').ports.length, 2);
});

test('environment lines', () => {
  assert.deepEqual(parseEnv('KEY=value').env, { KEY: 'value' });
  assert.deepEqual(parseEnv('A=1\nB=two words').env, { A: '1', B: 'two words' });
  assert.deepEqual(parseEnv('').env, {});
  assert.deepEqual(parseEnv('\n\n').env, {});
  assert.equal(parseEnv('1BAD=x').error, 'A line of the environment is NAME=value; the name is letters, digits and _ and starts with no digit.');
  assert.equal(parseEnv('no-equals').error, 'A line of the environment is NAME=value; the name is letters, digits and _ and starts with no digit.');
  assert.equal(parseEnv('A-B=x').error, 'A line of the environment is NAME=value; the name is letters, digits and _ and starts with no digit.');
});

test('dialog checks: every wrong field', () => {
  assert.equal(dialogCheck({ image: '', priceText: '0.08', sealed: false, portsText: '', envText: '' }).errors.image, 'Choose an image.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '', sealed: false, portsText: '', envText: '' }).errors.price, 'The price must be a number above 0.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '0', sealed: false, portsText: '', envText: '' }).errors.price, 'The price must be a number above 0.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: 'abc', sealed: false, portsText: '', envText: '' }).errors.price, 'The price must be a number above 0.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '-1', sealed: false, portsText: '', envText: '' }).errors.price, 'The price must be a number above 0.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '0.08', sealed: false, portsText: 'abc', envText: '' }).errors.ports, 'Ports are whole numbers from 1 to 65535, separated by commas.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '0.08', sealed: false, portsText: '8080,8080', envText: '' }).errors.ports, 'Port 8080 is in the list twice.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '0.08', sealed: true, portsText: '3000', envText: '' }).errors.sealed,
    'A sealed sandbox is reached on 8080, so 8080 has to be in the list.');
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '0.08', sealed: true, portsText: '8080', envText: '' }).errors.sealed, undefined);
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '0.08', sealed: true, portsText: '', envText: '' }).errors.sealed, undefined);
  assert.equal(dialogCheck({ image: 'python-3.13', priceText: '0.08', sealed: false, portsText: '', envText: '1X=y' }).errors.env,
    'A line of the environment is NAME=value; the name is letters, digits and _ and starts with no digit.');
  const ok = dialogCheck({ image: 'python-3.13', priceText: '$0.0763', sealed: false, portsText: '8080, 3000', envText: 'A=1' });
  assert.deepEqual(ok.errors, {});
  assert.deepEqual(ok.ports, [8080, 3000]);
  assert.deepEqual(ok.env, { A: '1' });
  assert.equal(ok.priceMicros, 76300);
});

test('dialog body: only what is set', () => {
  assert.deepEqual(dialogBody({ image: 'python-3.13', priceMicros: 76300 }), { snapshot: 'python-3.13', max_hourly_micros: 76300 });
  assert.deepEqual(
    dialogBody({ image: 'python-3.13', priceMicros: 76300, name: '  research-agent ', sealed: true, providerAppId: 'acme-sandbox', ports: ['8080'], env: { A: '1' } }),
    { snapshot: 'python-3.13', max_hourly_micros: 76300, name: 'research-agent', sealed: true, provider_app_id: 'acme-sandbox', publicPorts: [8080], env: { A: '1' } },
  );
  assert.deepEqual(
    dialogBody({ image: 'x', priceMicros: 1, name: '', sealed: false, providerAppId: '', ports: [], env: {} }),
    { snapshot: 'x', max_hourly_micros: 1 },
  );
});

test('P1.2 the kept wallet is found by its rdns, and only by it', () => {
  const wallets = [
    { info: { uuid: 'u1', rdns: 'com.alpha.wallet' } },
    { info: { uuid: 'u2', rdns: 'io.beta.wallet' } },
  ];
  assert.equal(walletByRdns(wallets, 'io.beta.wallet'), wallets[1]);
  assert.equal(walletByRdns(wallets, 'u2'), null);
  assert.equal(walletByRdns(wallets, ''), null);
  assert.equal(walletByRdns([], 'x'), null);
});

test('P1.3 the clock difference is kept at every answer and rides on Date.now()', () => {
  const skew = clockSkew(1_740_000_000_000, 1_739_999_000_000);
  assert.equal(skew, 1000);
  assert.ok(Math.abs(brokerNow(skew) - Date.now() / 1000 - 1000) < 2);
  const later = brokerNow(skew, 1_739_999_120_000);
  assert.equal(later, 1_740_000_120);
  const again = clockSkew(1_740_000_500_000, 1_739_999_100_000);
  assert.equal(again, 1400);
  assert.equal(brokerNow(again, 1_739_999_100_000), 1_740_000_500);
});

test('P3.1 sealed is fixed only when nobody who could take the order takes an unsealed one', () => {
  const rows = [
    { snapshot: 'img', hourly: 20000, sealedOnly: false },
    { snapshot: 'img', hourly: 10000, sealedOnly: true },
  ];
  assert.equal(sealedIsLocked(null, rows), false);
  assert.equal(sealedIsLocked({ sealedOnly: true }, rows), true);
  assert.equal(sealedIsLocked({ sealedOnly: false }, rows), false);
  assert.equal(sealedIsLocked(null, [{ snapshot: 'img', sealedOnly: true }]), true);
  assert.equal(cheapestThatTakes(rows, 'img', false).hourly, 20000);
  assert.equal(cheapestThatTakes(rows, 'img', true).hourly, 10000);
  assert.equal(cheapestThatTakes(rows, 'other', true), null);
});

test('P3.3 a disk that costs nothing says so', () => {
  assert.equal(stoppedLine(0), 'While it is stopped it costs nothing.');
  assert.equal(stoppedLine(100000), 'While it is stopped only its disk is billed: $0.10 a month.');
});

test('P3.4 the admin button follows admission.state', () => {
  assert.equal(adminAction('admitted'), 'Stop');
  assert.equal(adminAction('pending'), 'Refuse');
  assert.equal(adminAction('stopped'), 'Let in again');
  assert.equal(adminAction(''), 'Let in again');
});

test('P3.5 code not empty reads approved', () => {
  assert.equal(codeLine('provider 0.5.4, provider 0.6.0'), 'provider 0.5.4, provider 0.6.0, approved');
  assert.equal(codeLine('provider 0.6.0'), 'provider 0.6.0, approved');
  assert.equal(codeLine('', 1740000000), 'not approved');
});

test('P3.5a a provider nobody has looked at yet is not called unapproved', () => {
  assert.equal(codeLine('', 0), 'not checked yet');
  assert.equal(codeLine('provider 0.6.0', 0), 'provider 0.6.0, approved');
  assert.equal(otherAppsWords([], 0), 'Nobody has looked at its machine yet.');
  assert.equal(otherAppsWords([], 1740000000), 'The machine has started nothing else since it booted.');
  assert.equal(otherAppsWords(['miner', 'x'], 1740000000),
    "The machine has also started: miner, x. They can reach into this provider's containers.");
});

test('P3.6 a time of 0 is never', () => {
  assert.equal(agoWords(0, 1740000000).text, 'never');
  assert.equal(agoWords(0, 1740000000).title, '');
  assert.equal(agoWords(1740000000 - 240, 1740000000).text, '4 min ago');
});

test('P3.7 safeUrl takes only a whole address', () => {
  assert.equal(safeUrl('kiwi'), null);
  assert.equal(safeUrl('javascript:alert(1)'), null);
  assert.equal(safeUrl('http://example.com'), null);
  assert.equal(safeUrl('https://p1.example.com/x?y=1'), 'https://p1.example.com/x?y=1');
  assert.equal(safeUrl(null), null);
});

test('a stop in force reads Stopping…, and the row keeps the stopped price and no stop button', () => {
  const asked = fixtures.sandboxes.find((s) => s.state === 'started' && s.stop_asked_at);
  assert.ok(asked, 'fixtures have a row that was told to stop');
  const state = sandboxState(asked);
  assert.equal(state.word, 'Stopping…');
  assert.equal(state.tone, 'orange');
  assert.equal(state.changing, false);
  assert.ok(asked.run_charged_until > asked.stop_asked_at, 'nobody confirmed it, so it counts later than it was asked');
  assert.equal(stopHint(asked.run_charged_until), `Running is charged until ${clockTime(new Date(asked.run_charged_until * 1000))}`);
});

test('a stopped row tells its reason in words', () => {
  const noFunds = fixtures.sandboxes.find((s) => s.stop_reason === 'no_funds');
  assert.ok(noFunds);
  const state = sandboxState(noFunds);
  assert.equal(state.word, 'Stopped');
  assert.equal(state.reason, 'The account ran out of money');
  const keySt = fixtures.sandboxes.find((s) => s.stop_reason === 'key_unusable');
  assert.equal(sandboxState(keySt).reason, 'The key that pays was suspended or has expired');
  assert.equal(stoppedReasonWord('account_unreachable'), 'The account service did not answer');
  assert.equal(stoppedReasonWord('stop_asked'), '');
  assert.equal(stoppedReasonWord('from_the_future'), 'from_the_future');
  assert.equal(stoppedReasonWord(''), '');
});

test('a row ordered by an app names its orderer and refuses a start by the key', () => {
  const ordered = fixtures.sandboxes.find((s) => s.ordered_by);
  assert.ok(ordered);
  assert.equal(orderedByLine(ordered.ordered_by), 'Ordered by 0g-agentic-id');
  assert.equal(ownAccountLine(ordered.account_id), '');
  assert.equal(ownAccountLine('01a2c05f-0000-7000-8000-000000000001'), 'Paid by the 0G Account you sign in to with this wallet');
  const sentence = errorSentence({ status: 409, json: { error: 'ordered_by_app', app_id: '0g-agentic-id' }, address: '0xAbC' });
  assert.equal(sentence, 'This sandbox belongs to 0g-agentic-id. Start it there.');
});

test('a start that another word overtook says which', () => {
  const said = (error) => errorSentence({ status: 409, json: { error }, address: '0xAbC' });
  assert.equal(said('start_under_way'), 'It is being started already. Look again in a moment.');
  assert.equal(said('stopped_since'), 'It was stopped after you asked for the start, so it was not started. Start it again if you want it to run.');
});

test('leftToSpend: null is not shown to you, not "no limit"', () => {
  assert.equal(leftToSpend(null, false), "Only the account's owner sees what is left");
  assert.equal(leftToSpend(undefined, false), "Only the account's owner sees what is left");
  assert.equal(leftToSpend(null, true), 'Paid by another account');
  assert.equal(leftToSpend(0, false), sumMoney(0));
  assert.equal(leftToSpend(123456, false), sumMoney(123456));
  assert.equal(leftToSpend(123456, true), sumMoney(123456));
});
