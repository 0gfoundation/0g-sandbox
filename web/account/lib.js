export function clockSkew(serverMs, localMs) {
  return Math.floor(serverMs / 1000) - Math.floor(localMs / 1000);
}

export function brokerNow(skew, localMs = Date.now()) {
  return Math.floor(localMs / 1000) + Math.round(skew);
}

export function requestMessage({ method, target, bodySha256, signer, nonce, now }) {
  return JSON.stringify({ action: `${method}:${target}`, body_sha256: bodySha256, expires_at: now + 240, nonce, payload: {}, provider: signer, resource_id: '' });
}

const twoDigits = (n) => n.toLocaleString('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
const fourDigits = (n) => n.toLocaleString('en-US', { minimumFractionDigits: 4, maximumFractionDigits: 4 });

export function money(micros) {
  if (!Number.isFinite(micros)) return '';
  micros = Math.round(micros);
  if (micros <= 0) return '$0';
  if (micros < 100) return 'under $0.0001';
  const dollars = micros / 1e6;
  return '$' + (dollars < 1 ? fourDigits(dollars) : twoDigits(dollars));
}

export function sumMoney(micros) {
  if (!Number.isFinite(micros)) return '';
  micros = Math.round(micros);
  if (micros <= 0) return '$0.00';
  const text = '$' + twoDigits(micros / 1e6);
  return text === '$0.00' ? 'under $0.01' : text;
}

export const rateMicros = (rate) => ({
  cpu: Math.round((rate.cpu_ksec_micros || 0) * 3.6),
  mem: Math.round((rate.mem_gb_ksec_micros || 0) * 3.6),
  disk: Math.round((rate.disk_gb_kmin_micros || 0) * 0.06 * 730),
});

export function rateLine(rate) {
  const r = rateMicros(rate);
  return `${money(r.cpu)} per vCPU hour · ${money(r.mem)} per GB of memory and hour · ${money(r.disk)} per GB of disk and month`;
}

export function stoppedDiskMonthMicros(diskGb, rate) {
  return Math.round(diskGb * (rate.disk_gb_kmin_micros || 0) / 1000) * 43800;
}

export function walletByRdns(providers, rdns) {
  if (!rdns) return null;
  for (const p of providers || []) if (p?.info?.rdns === rdns) return p;
  return null;
}

export function agoWords(at, now) {
  const t = Number(at || 0);
  if (!t) return { text: 'never', title: '' };
  return { text: timeWords(Math.max(0, now - t)), title: fullLocal(new Date(t * 1000)) };
}

export function adminAction(admissionState) {
  if (admissionState === 'admitted') return 'Stop';
  if (admissionState === 'pending') return 'Refuse';
  return 'Let in again';
}

export function codeLine(code, checkedAt) {
  const c = String(code || '');
  if (c) return `${c}, approved`;
  return Number(checkedAt || 0) ? 'not approved' : 'not checked yet';
}

export function otherAppsWords(apps, checkedAt) {
  if (apps.length) return `The machine has also started: ${apps.join(', ')}. They can reach into this provider's containers.`;
  return Number(checkedAt || 0) ? 'The machine has started nothing else since it booted.' : 'Nobody has looked at its machine yet.';
}

export function stoppedLine(diskMicros) {
  return diskMicros ? `While it is stopped only its disk is billed: ${sumMoney(diskMicros)} a month.` : 'While it is stopped it costs nothing.';
}

export function safeUrl(u) {
  try {
    const url = new URL(String(u ?? ''));
    return url.protocol === 'https:' ? url.href : null;
  } catch {
    return null;
  }
}

export function cheapestThatTakes(rows, image, sealed) {
  let best = null;
  for (const r of rows || []) {
    if (r.snapshot !== image) continue;
    if (!sealed && r.sealedOnly) continue;
    if (best === null || r.hourly < best.hourly) best = r;
  }
  return best;
}

export function sealedIsLocked(named, withImage) {
  if (named) return named.sealedOnly;
  return (withImage || []).length > 0 && withImage.every((r) => r.sealedOnly);
}

export function timeWords(diffSeconds) {
  const s = Math.max(0, Math.round(diffSeconds));
  if (s < 60) return `${s} s ago`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m} min ago`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h} hour${h === 1 ? '' : 's'} ago`;
  const d = Math.floor(h / 24);
  return `${d} day${d === 1 ? '' : 's'} ago`;
}

const pad = (n) => String(n).padStart(2, '0');
const MONTHS = ['January', 'February', 'March', 'April', 'May', 'June', 'July', 'August', 'September', 'October', 'November', 'December'];
export function clockTime(date) {
  const d = date instanceof Date ? date : new Date(date);
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}
export function fullLocal(date) {
  const d = date instanceof Date ? date : new Date(date);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${clockTime(d)}`;
}

export function shortAddr(a) {
  const s = String(a ?? '');
  if (!/^0x[0-9a-fA-F]{12,}$/.test(s)) return s;
  return `${s.slice(0, 6)}…${s.slice(-4)}`;
}

const CHANGING = new Set(['creating', 'starting', 'stopping', 'archiving', 'restoring', 'pulling_snapshot', 'deleting']);
const CHANGING_WORDS = { creating: 'Creating', starting: 'Starting', stopping: 'Stopping', archiving: 'Archiving', restoring: 'Restoring', pulling_snapshot: 'Pulling snapshot', deleting: 'Deleting' };

export function sandboxState(sandbox) {
  const state = String(sandbox?.state ?? '');
  if (sandbox?.stop_asked_at && state !== 'stopped' && state !== 'archived') {
    return { word: 'Stopping…', tone: 'orange', changing: false };
  }
  if (state === 'started') return { word: 'Running', tone: 'green', changing: false };
  if (state === 'stopped') return { word: 'Stopped', tone: 'grey', changing: false, reason: stoppedReasonWord(sandbox?.stop_reason) };
  if (state === 'archived') return { word: 'Archived', tone: 'grey', changing: false, reason: stoppedReasonWord(sandbox?.stop_reason) };
  if (CHANGING.has(state)) return { word: `${CHANGING_WORDS[state]}…`, tone: 'orange', changing: true };
  if (state === 'error' || state === 'build_failed') {
    const reason = sandbox.errorReason || sandbox.error_reason || sandbox.reason || '';
    return { word: 'Failed', tone: 'red', changing: false, reason: String(reason) };
  }
  if (state === 'unknown') return { word: 'Provider not answering', tone: 'orange', changing: false };
  if (!state) return { word: 'Unknown', tone: 'grey', changing: false };
  return { word: state, tone: 'grey', changing: false };
}

export function sandboxSealed(sandbox) {
  const labels = sandbox?.labels || {};
  return String(labels['0g-sealed'] ?? '') === 'true' || sandbox?.sealed === true;
}

export function providerState(provider) {
  const state = String(provider?.state ?? '');
  const note = String(provider?.note ?? provider?.refresh_note ?? '');
  if (state === 'listed') return { word: 'Listed', tone: 'green' };
  if (state === 'pending') return { word: 'Waits for you', tone: 'orange' };
  if (state === 'suspended') return { word: `Paused: ${note || 'paused'}`, tone: 'orange' };
  if (state === 'stopped') return { word: `Stopped: ${note || 'asked to leave'}`, tone: 'grey' };
  return { word: state || 'Unknown', tone: 'grey' };
}

export function decisionWord(action) {
  if (action === 'admit') return 'let in';
  if (action === 'stop') return 'stop';
  return String(action || '?');
}

export function offersOf(listings) {
  const rows = [];
  for (const l of listings || []) {
    if (!l || l.state !== 'listed') continue;
    for (const s of l.snapshots || []) {
      rows.push({
        appId: String(l.app_id ?? ''),
        url: String(l.url ?? ''),
        owner: String(l.owner ?? ''),
        region: String(l.region ?? ''),
        sealedOnly: l.sealed_only === true,
        code: String(l.code ?? ''),
        rate: l.rate || {},
        snapshot: String(s.name ?? ''),
        imageHash: String(s.image_hash ?? ''),
        cpu: s.cpu, mem: s.mem_gb, disk: s.disk_gb,
        hourly: Math.round(s.hourly_micros ?? 0),
      });
    }
  }
  return sortOffers(rows);
}

export function sortOffers(rows) {
  return [...rows].sort((a, b) =>
    a.hourly - b.hourly
    || (a.snapshot < b.snapshot ? -1 : a.snapshot > b.snapshot ? 1 : 0)
    || (a.appId < b.appId ? -1 : a.appId > b.appId ? 1 : 0));
}

export function filterOffers(rows, { q = '', region = '', sealedOnly = false } = {}) {
  const needle = String(q).trim().toLowerCase();
  return rows.filter((r) =>
    (!needle || r.snapshot.toLowerCase().includes(needle) || r.appId.toLowerCase().includes(needle))
    && (!region || r.region === region)
    && (!sealedOnly || r.sealedOnly));
}

export function regionsOf(rows) {
  const set = new Set();
  for (const r of rows) if (r.region) set.add(r.region);
  return [...set].sort();
}

export function pausedListings(listings) {
  return (listings || [])
    .filter((l) => l && l.state === 'suspended')
    .map((l) => `${l.app_id || '?'} (${l.refresh_note || l.note || 'paused'})`);
}

export function sizeLine(s) {
  return `${s.cpu}\u00a0vCPU · ${s.mem}\u00a0GB · ${s.disk}\u00a0GB`;
}

export function imagesOf(offers) {
  const names = new Set();
  for (const r of offers || []) names.add(r.snapshot);
  return [...names].sort();
}

export function cheapestOf(offers, image) {
  let best = null;
  for (const r of offers || []) if (r.snapshot === image && (best === null || r.hourly < best.hourly)) best = r;
  return best;
}

const NO_PROVIDER_PARTS = {
  max_hourly: ['costs more than you want to pay', 'cost more than you want to pay'],
  sealed: ['takes only sealed sandboxes', 'take only sealed sandboxes'],
  snapshot: ['does not have this image', 'do not have this image'],
  not_listed: ['takes no orders now', 'take no orders now'],
  sealed_only: ['also takes sandboxes that are not sealed', 'also take sandboxes that are not sealed'],
  regions: ['is in another region', 'are in another region'],
};

const NOT_SERVED = {
  no_funds: 'there is no money left on it',
  closed: 'it is closed',
  account_budget: 'its budget is used up',
  principal_budget: 'your budget in it is used up',
  key_budget: 'the budget of this key is used up',
  sponsor_cap: 'the limit its sponsor set is reached',
  sponsor_ending: 'its sponsor has ended the sponsorship',
  pay_conflict: 'its payment has to be sorted out in your 0G Account',
};

export function goesOnAt(atSecs) {
  const d = new Date(atSecs * 1000);
  return `${d.getDate()} ${MONTHS[d.getMonth()]}, ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function notServed(reason, resetsAt) {
  const why = NOT_SERVED[reason] ?? (reason ? String(reason) : 'no reason given');
  let sentence = `Your account cannot start sandboxes now: ${why}.`;
  const at = Number(resetsAt || 0);
  if (at > Math.floor(Date.now() / 1000)) sentence += ` It goes on by itself on ${goesOnAt(at)}.`;
  return sentence;
}

export const PAID_BY_LINE = 'Paid by another 0G account';

export const LEFT_HIDDEN_FROM_MEMBER = "Only the account's owner sees what is left";

export function leftToSpend(micros, sponsored) {
  if (micros === null || micros === undefined) return sponsored === true ? 'Paid by another account' : LEFT_HIDDEN_FROM_MEMBER;
  return sumMoney(micros);
}

// moneyBlocks: what the account holds and what sandboxes may use of it now; one line when the broker names no balance.
export function moneyBlocks(account) {
  const left = leftToSpend(account.left_micros, account.sponsored);
  if (!Number.isFinite(account.balance_micros)) return [['Left to spend', left]];
  const balance = account.balance_micros < 0 ? `-${money(-account.balance_micros)}` : sumMoney(account.balance_micros);
  return [['Balance', balance], ['For sandboxes now', account.left_micros == null ? 'All of it' : left]];
}

export function paysKey(address, id) {
  if (typeof address === 'string' && address) return address;
  return typeof id === 'string' ? id : '';
}

export function accountNote(account) {
  const id = typeof account?.account_id === 'string' ? account.account_id : '';
  if (!id) return null;
  return { id, sponsored: account?.sponsored === true };
}

export function errorSentence({ status, json, address } = {}) {
  if (json && typeof json === 'object' && json.error !== undefined) {
    const code = json.error;
    const short = shortAddr(address);
    switch (code) {
      case 'unknown_key': return `${short} has no 0G Account. Open one with this wallet, or add the wallet to yours, then try again.`;
      case 'verdict': return notServed(json.reason, json.resets_at);
      case 'key_unusable':
      case 'key_not_usable': return 'This key cannot be used for sandboxes. It has expired, was revoked, or lacks the permission; look at it in your 0G Account.';
      case 'ordered_by_app': return `This sandbox belongs to ${json.app_id ?? 'an app'}. Start it there.`;
      case 'start_under_way': return 'It is being started already. Look again in a moment.';
      case 'stopped_since': return 'It was stopped after you asked for the start, so it was not started. Start it again if you want it to run.';
      case 'insufficient_balance': return Number.isFinite(json.left_micros)
        ? `Not enough money left: the first ten minutes need ${money(json.needed_micros)} and ${money(json.left_micros)} is left.`
        : `Not enough money left on the account that pays: the first ten minutes need ${money(json.needed_micros)}.`;
      case 'no_provider': {
        const parts = [];
        for (const [name, n] of Object.entries(json.excluded || {})) {
          if (!n || name === 'providers') continue;
          const words = NO_PROVIDER_PARTS[name];
          parts.push(words ? `${n} ${n === 1 ? words[0] : words[1]}` : `${name}: ${n}`);
        }
        return parts.length ? `No provider fits. ${parts.join(', ')}` : 'No provider fits.';
      }
      case 'not_found': return 'This sandbox no longer exists.';
      case 'owner_changed': return 'The owner is another one since this list was loaded. Refresh and look again.';
      case 'decided_meanwhile': return 'Another admin has decided about it in the meantime. Refresh and look again.';
      case 'rate_mismatch': return 'The price has just changed. Look at the offer again.';
      case 'create_unanswered': return 'The provider did not answer in time. Nothing is billed; if a sandbox was made after all, it is deleted.';
      case 'size_mismatch':
      case 'image_mismatch': return 'The provider made something else than it offers. That sandbox is deleted, nothing is billed.';
      case 'provider_unreachable': return 'The provider does not answer. Try again in a few minutes.';
      case 'provider_code_not_approved': return 'This provider runs code that the broker has not approved. Nothing can be started there now.';
      case 'account_unavailable': return 'Your account could not be reached. Nothing was changed. Try again in a moment.';
      case 'registry_unavailable': return 'The chain does not answer, so the broker cannot tell who its admins are. Try again in a moment.';
      case 'code_not_approved': return json.note === 'code unreadable'
        ? 'Nobody can say now which code it runs, so it cannot be let in. Try again in a few minutes.'
        : 'Its code is not approved, so it cannot be let in.';
      case 'unauthorized': return 'The signature was not accepted. Try again; if it stays, check the clock of this computer.';
      case 'busy': return 'Too much at once. Try again in a few seconds.';
      case 'not_admin': return `${short} is not an admin of this broker.`;
      default: return `The provider says: ${String(code)}`;
    }
  }
  if (status >= 500) return 'The broker could not answer. Refresh to see what is true now.';
  if (status) return `The provider says: ${status}`;
  return 'The broker cannot be reached. Check your connection and try again.';
}

export function parsePorts(text) {
  const parts = String(text ?? '').split(',').map((p) => p.trim()).filter(Boolean);
  if (parts.length > 16) return { error: 'No more than 16 ports.' };
  const seen = new Set();
  const ports = [];
  for (const p of parts) {
    if (!/^\d+$/.test(p) || +p < 1 || +p > 65535) return { error: 'Ports are whole numbers from 1 to 65535, separated by commas.' };
    const n = +p;
    if (n === 2280 || n === 22222 || n === 33333) return { error: `Port ${n} is kept by the broker.` };
    if (seen.has(n)) return { error: `Port ${n} is in the list twice.` };
    seen.add(n);
    ports.push(n);
  }
  return { ports };
}

export function parseEnv(text) {
  const env = {};
  for (const line of String(text ?? '').split('\n')) {
    const t = line.trim();
    if (!t) continue;
    const eq = t.indexOf('=');
    if (eq < 1 || !/^[A-Za-z_][A-Za-z0-9_]*$/.test(t.slice(0, eq))) {
      return { error: 'A line of the environment is NAME=value; the name is letters, digits and _ and starts with no digit.' };
    }
    env[t.slice(0, eq)] = t.slice(eq + 1);
  }
  return { env };
}

export function dialogCheck({ image, priceText, sealed, portsText, envText }) {
  const errors = {};
  if (!image) errors.image = 'Choose an image.';
  const price = String(priceText ?? '').replace(/^\$\s*/, '').trim();
  const n = Number(price);
  if (price === '' || !Number.isFinite(n) || n <= 0) errors.price = 'The price must be a number above 0.';
  const ports = parsePorts(portsText);
  if (ports.error) errors.ports = ports.error;
  else if (sealed && ports.ports.length && !ports.ports.includes(8080)) {
    errors.sealed = 'A sealed sandbox is reached on 8080, so 8080 has to be in the list.';
  }
  const env = parseEnv(envText);
  if (env.error) errors.env = env.error;
  return { errors, ports: ports.ports || [], env: env.env || {}, priceMicros: n > 0 && Number.isFinite(n) ? Math.round(n * 1e6) : 0 };
}

export function dialogBody({ image, priceMicros, name, sealed, providerAppId, ports, env }) {
  const body = { snapshot: image, max_hourly_micros: priceMicros };
  const n = String(name ?? '').trim();
  if (n) body.name = n;
  if (sealed) body.sealed = true;
  if (providerAppId) body.provider_app_id = providerAppId;
  if (ports && ports.length) body.publicPorts = ports.map(Number);
  if (env && Object.keys(env).length) body.env = env;
  return body;
}

const STOP_REASON_WORDS = {
  no_funds: 'The account ran out of money',
  closed: 'The account is closed',
  account_budget: 'The account budget ran out',
  principal_budget: 'Your budget ran out',
  key_budget: 'The key budget ran out',
  sponsor_cap: 'The sponsor limit was reached',
  sponsor_ending: 'The sponsor stopped paying',
  pay_conflict: 'Payment must be sorted out',
  key_unusable: 'The key that pays was suspended or has expired',
  account_unreachable: 'The account service did not answer',
};

export function stoppedReasonWord(reason) {
  if (!reason || reason === 'stop_asked') return '';
  return STOP_REASON_WORDS[reason] ?? String(reason);
}

export function stopHint(runChargedUntil) {
  return `Running is charged until ${clockTime(new Date(runChargedUntil * 1000))}`;
}

export function orderedByLine(appId) {
  return `Ordered by ${appId}`;
}

// A wallet that is a key of an account by now still has what it ordered from its user's own account. The broker marks
// those with that account.
export function ownAccountLine(accountId) {
  return accountId ? 'Paid by the 0G Account you sign in to with this wallet' : '';
}
