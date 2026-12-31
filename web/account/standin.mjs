// A stand-in for the broker, to build and test the page: node web/account/standin.mjs [port]
// http://localhost:8700/?scene=<name>&wallet=<name> picks what it answers; both stay for the page's later requests.
// It checks each signature by the broker's rules and keeps what the page changes until it is restarted.
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import { createRequire } from 'node:module';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const here = path.dirname(fileURLToPath(import.meta.url));
const ethers = createRequire(import.meta.url)(path.join(here, '../ethers.umd.min.js'));
function fixtures() {
  const raw = fs.readFileSync(path.join(here, 'fixtures.json'), 'utf8');
  const late = Math.floor(Date.now() / 1000) - JSON.parse(raw).now;
  return JSON.parse(raw, (key, value) => (/(^|_)at$/.test(key) && value > 0 ? value + late : value));
}
// The broker names every rule, also those that left nobody out.
const leftOut = (n) => ({ not_listed: 0, sealed: 0, sealed_only: 0, regions: 0, providers: 0, max_rate: 0, snapshot: 0, max_hourly: 0, ...n });

export const SCENES = ['normal', 'empty', 'many', 'slow', 'down', 'unknown_key', 'key_not_usable', 'broke', 'closed', 'refused', 'unanswered', 'silent', 'hostile', 'sponsored', 'balance', 'resets'];
export const WALLETS = ['user', 'admin', 'none', 'refuses', 'locked'];
const keyOf = (who) => ethers.id(`stand-in ${who}`);
export const addressOf = (who) => new ethers.Wallet(keyOf(who)).address.toLowerCase();

const CSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";
const files = {
  '/static/account.js': ['account.js', 'text/javascript; charset=utf-8'],
  '/static/lib.js': ['lib.js', 'text/javascript; charset=utf-8'],
  '/static/account.css': ['account.css', 'text/css; charset=utf-8'],
  '/static/logo.svg': ['../logo.svg', 'image/svg+xml'],
  '/standin/ethers.js': ['../ethers.umd.min.js', 'text/javascript; charset=utf-8'],
};

const walletScript = (who) => `(() => {
  const who = ${JSON.stringify(who)};
  if (who === 'none') return;
  const wallets = ${JSON.stringify({ user: keyOf('user'), admin: keyOf('admin') })};
  let wallet = new ethers.Wallet(wallets[who === 'admin' ? 'admin' : 'user']);
  const heard = {};
  let open = sessionStorage.getItem('standin-connected') === '1';
  const refuse = () => Object.assign(new Error('User rejected the request.'), { code: 4001 });
  const human = () => new Promise((done) => setTimeout(done, 600));
  const provider = {
    signatures: 0,
    on(name, call) { (heard[name] ??= new Set()).add(call); return provider; },
    removeListener(name, call) { heard[name]?.delete(call); return provider; },
    // What a person does in the wallet itself: ethereum.switchTo('admin') or ethereum.switchTo('user') in the console.
    switchTo(to) { wallet = new ethers.Wallet(wallets[to]); if (open) for (const call of heard.accountsChanged ?? []) call([wallet.address]); },
    async request({ method, params = [] }) {
      if (method === 'eth_accounts') return open ? [wallet.address] : [];
      if (method === 'eth_chainId') return '0x40da';
      if (method === 'eth_requestAccounts') {
        await human();
        if (who === 'locked') throw refuse();
        open = true;
        sessionStorage.setItem('standin-connected', '1');
        return [wallet.address];
      }
      if (method === 'personal_sign') {
        await human();
        if (who === 'refuses' || !open) throw refuse();
        if (String(params[1]).toLowerCase() !== wallet.address.toLowerCase()) throw new Error('unknown account');
        provider.signatures += 1;
        return wallet.signMessage(ethers.getBytes(params[0]));
      }
      throw Object.assign(new Error('unsupported method ' + method), { code: 4200 });
    },
  };
  window.ethereum = provider;
  const uuid = crypto.randomUUID();
  const announce = () => window.dispatchEvent(new CustomEvent('eip6963:announceProvider', { detail: Object.freeze({
    info: { uuid, name: 'Stand-in Wallet', icon: 'data:,', rdns: 'example.standin' }, provider }) }));
  window.addEventListener('eip6963:requestProvider', announce);
  announce();
})();`;

function manyListings(one) {
  const regions = ['us-east', 'us-central', 'eu-west', 'asia-southeast', ''];
  return Array.from({ length: 200 }, (_, i) => ({
    ...one, app_id: `provider-${String(i + 1).padStart(3, '0')}`, url: `https://p${i + 1}.example.com`, region: regions[i % regions.length], sealed_only: i % 3 === 0,
    snapshots: Array.from({ length: 10 }, (_, k) => ({ ...one.snapshots[k % one.snapshots.length], name: `image-${k + 1}`, hourly_micros: 30000 + ((i * 37 + k * 911) % 90000) })),
  }));
}

export function standin() {
  let state = fixtures();
  const seen = new Set();
  const micros = (s) => s.hourly_micros;

  function world(scene) {
    if (scene === 'empty') return { ...state, listings: [], sandboxes: [], admin: { ...state.admin, providers: [] }, account: { ...state.account, open_orders: 0, running_hourly_micros: 0, left_micros: null, spent: { today_micros: 0, month_micros: 0 } } };
    if (scene === 'closed') return { ...state, account: { ...state.account, serve: false, reason: 'closed' } };
    if (scene === 'sponsored') return {
      ...state,
      account: { ...state.account, key_address: addressOf('user'), sponsored: true, left_micros: null, resets_at: 0 },
      sandboxes: state.sandboxes.map((s, i) => (i === 0 ? { ...s, state: 'stopped', stop_reason: 'sponsor_cap' } : s)),
    };
    if (scene === 'balance') return { ...state, account: { ...state.account, key_address: addressOf('user'), sponsored: false, resets_at: 0, balance_micros: 19929400 } };
    if (scene === 'resets') {
      const tomorrow = new Date();
      tomorrow.setUTCDate(tomorrow.getUTCDate() + 1);
      tomorrow.setUTCHours(0, 0, 0, 0);
      return { ...state, account: { ...state.account, serve: false, reason: 'key_budget', resets_at: Math.floor(tomorrow.getTime() / 1000), key_address: addressOf('user') } };
    }
    if (scene === 'many') return { ...state, listings: manyListings(state.listings[0]), sandboxes: Array.from({ length: 300 }, (_, i) => ({ ...state.sandboxes[i % state.sandboxes.length], id: `many-${i + 1}`, name: `job-${i + 1}` })) };
    if (scene === 'hostile') {
      const h = state.hostile;
      const listing = { ...state.listings[0], ...h.listing, snapshots: [{ ...state.listings[0].snapshots[0], ...h.snapshot }] };
      return { ...state, listings: [listing, ...state.listings], sandboxes: [{ ...state.sandboxes[0], ...h.sandbox }, ...state.sandboxes],
        admin: { ...state.admin, providers: [{ ...state.admin.providers[0], ...h.provider }, ...state.admin.providers] } };
    }
    return state;
  }

  function verify(req, body) {
    const wallet = String(req.headers['x-wallet-address'] ?? '').toLowerCase();
    const b64 = req.headers['x-signed-message'], signature = req.headers['x-wallet-signature'];
    if (!wallet || !b64 || !signature) return { why: 'a signature header is missing' };
    const raw = Buffer.from(b64, 'base64');
    let m;
    try { m = JSON.parse(raw.toString('utf8')); } catch { return { why: 'the message is no JSON' }; }
    const now = Math.floor(Date.now() / 1000);
    if (m.action !== `${req.method}:${req.url}`) return { why: `action ${m.action}` };
    if (String(m.provider).toLowerCase() !== state.info.signer) return { why: 'provider is not the signer of /api/info' };
    if (!Number.isInteger(m.expires_at) || m.expires_at <= now || m.expires_at > now + 300) return { why: `expires_at ${m.expires_at}, now ${now}` };
    if (String(m.body_sha256).toLowerCase().replace(/^0x/, '') !== createHash('sha256').update(body).digest('hex')) return { why: 'body_sha256 is not that of the body' };
    if (!m.nonce || seen.has(m.nonce)) return { why: 'the nonce is empty or used' };
    if ('type' in m) return { why: 'a request carries no type' };
    let signer = '';
    try { signer = ethers.verifyMessage(raw, signature).toLowerCase(); } catch { return { why: 'the signature is malformed' }; }
    if (signer !== wallet) return { why: 'signed by another address' };
    seen.add(m.nonce);
    return { wallet };
  }

  function admin(w, method, parts, body) {
    if (method === 'GET' && !parts.length) return [200, w.admin];
    const provider = state.admin.providers.find((p) => p.app_id === decodeURIComponent(parts[0] ?? ''));
    if (!provider) return [404, { error: 'not_found' }];
    const by = addressOf('admin'), at = Math.floor(Date.now() / 1000);
    if (method === 'POST' && parts[1] === 'admit') {
      if (body.owner?.toLowerCase() !== provider.owner) return [409, { error: 'owner_changed', owner: provider.owner }];
      if (!provider.code) return [409, { error: 'code_not_approved', note: provider.code_note }];
      if (provider.admission.state !== 'admitted') provider.decisions.unshift({ at, by, action: 'admit', reason: '', owner: provider.owner });
      Object.assign(provider, { state: 'listed', note: '', admission: { state: 'admitted', by, at, reason: '' } });
      return [200, provider];
    }
    if (method === 'POST' && parts[1] === 'stop') {
      const reason = String(body.reason ?? '').trim();
      if (!reason || reason.length > 200) return [400, { error: 'bad_request' }];
      provider.decisions.unshift({ at, by, action: 'stop', reason, owner: provider.owner });
      Object.assign(provider, { state: 'stopped', note: reason, admission: { state: 'stopped', by, at, reason } });
      return [200, provider];
    }
    return [403, { error: 'not_offered' }];
  }

  // A provider that heard nothing learns of a stop with its next report: the look after this one shows the sandbox stopped.
  function mine(w) {
    const now = w.sandboxes.map(({ told, ...s }) => s);
    for (const s of w.sandboxes.filter((x) => x.told)) {
      Object.assign(s, { state: 'stopped', stop_reason: 'stop_asked' });
      delete s.told;
    }
    return now;
  }

  function user(w, scene, method, parts, body) {
    if (method === 'GET' && !parts.length) return [200, mine(w)];
    if (method === 'POST' && !parts.length) return create(w, scene, body);
    const id = decodeURIComponent(parts[0]);
    const sandbox = w.sandboxes.find((s) => s.id === id);
    if (!sandbox) return [404, { error: 'not_found' }];
    if (method === 'DELETE' && parts.length === 1) {
      state.sandboxes = state.sandboxes.filter((s) => s.id !== id);
      return sandbox.state === 'unknown' ? [202, { id, state: 'deleting' }] : [200, { id }];
    }
    if (sandbox.state === 'unknown') return [502, { error: 'provider_unreachable' }];
    if (method === 'GET' && parts.length === 1) return [200, sandbox];
    if (parts[1] === 'start' && sandbox.ordered_by) return [409, { error: 'ordered_by_app', app_id: sandbox.ordered_by }];
    if (parts[1] === 'stop' && scene === 'silent') {
      const now = Math.floor(Date.now() / 1000);
      // Nobody confirmed it, so it counts from two minutes after the start at the earliest.
      const from = Math.max(now, (sandbox.started_at ?? 0) + 120);
      Object.assign(sandbox, { stop_asked_at: now, run_charged_until: from, told: true });
      return [202, { id, state: 'stopping' }];
    }
    const next = { start: 'started', stop: 'stopped', archive: 'archiving' }[parts[1]];
    if (method !== 'POST' || !next || parts.length !== 2) return [403, { error: 'not_offered' }];
    if (parts[1] === 'start' && scene === 'closed') return [403, { error: 'verdict', reason: 'closed' }];
    if (parts[1] === 'start' && scene === 'broke') return [403, { error: 'insufficient_balance', needed_micros: 13810, left_micros: 4200 }];
    if (parts[1] === 'archive' && sandbox.state !== 'stopped') return [400, { error: 'Sandbox is not stopped' }];
    sandbox.state = next;
    if (next === 'started') {
      sandbox.started_at = Math.floor(Date.now() / 1000);
      delete sandbox.stop_asked_at;
      delete sandbox.run_charged_until;
      delete sandbox.stop_reason;
    }
    return [200, sandbox];
  }

  function create(w, scene, body) {
    if (scene === 'closed') return [403, { error: 'verdict', reason: 'closed' }];
    if (scene === 'sponsored') return [403, { error: 'insufficient_balance', needed_micros: 10000 }];
    if (scene === 'broke') return [403, { error: 'insufficient_balance', needed_micros: 13810, left_micros: 4200 }];
    if (scene === 'unanswered') return [504, { error: 'create_unanswered', provider_app_id: w.listings[0].app_id }];
    if (scene === 'refused') return [409, { error: 'no_provider', excluded: leftOut({ max_hourly: 2, sealed: 1 }) }];
    const offers = w.listings.filter((l) => l.state === 'listed' && (!body.provider_app_id || l.app_id === body.provider_app_id) && (body.sealed || !l.sealed_only))
      .flatMap((l) => l.snapshots.filter((s) => s.name === body.snapshot).map((s) => ({ l, s })))
      .filter(({ s }) => body.max_hourly_micros === undefined || micros(s) <= body.max_hourly_micros).sort((a, b) => micros(a.s) - micros(b.s));
    if (!body.snapshot) return [400, { error: 'the create must name a snapshot' }];
    if (!offers.length) return [409, { error: 'no_provider', excluded: leftOut({ snapshot: w.listings.length }) }];
    const { l, s } = offers[0];
    const id = crypto.randomUUID();
    const sandbox = { id, name: body.name || id, state: 'started', snapshot: s.name, cpu: s.cpu, memory: s.mem_gb, disk: s.disk_gb, labels: body.sealed ? { '0g-sealed': 'true' } : {},
      provider_app_id: l.app_id, rate: l.rate, hourly_micros: s.hourly_micros, createdAt: new Date().toISOString() };
    state.sandboxes.unshift(sandbox);
    const ports = body.publicPorts ?? (body.sealed ? [8080] : []);
    return [200, { ...sandbox, preview_urls: Object.fromEntries(ports.map((p) => [p, `https://${p}-${id}.preview.example.com`])) }];
  }

  function answer(req, body, scene) {
    const { pathname } = new URL(req.url, 'http://localhost');
    const w = world(scene);
    if (req.method === 'GET' && pathname === '/api/info') return [200, w.info];
    if (req.method === 'GET' && pathname === '/v1/listings') return scene === 'down' ? [500, null] : [200, { listings: w.listings, status: 200 }];
    const parts = pathname.split('/').slice(1);
    const isAdmin = pathname.startsWith('/v1/admin/providers'), isAccount = pathname === '/v1/account', isSandbox = parts[0] === 'api' && parts[1] === 'sandbox';
    if (!isAdmin && !isAccount && !isSandbox) return [403, { error: 'not_offered' }];
    const signed = verify(req, body);
    if (signed.why) {
      console.error(`401 ${req.method} ${req.url}: ${signed.why}`);
      return [401, { error: 'unauthorized' }];
    }
    let json = {};
    if (body.length) try { json = JSON.parse(body); } catch { return [400, { error: 'bad_request' }]; }
    if (isAdmin) {
      if (scene === 'down') return [503, { error: 'registry_unavailable' }];
      return signed.wallet === addressOf('admin') ? admin(w, req.method, parts.slice(3), json) : [403, { error: 'not_admin' }];
    }
    if (scene === 'down') return [503, { error: 'account_unavailable' }];
    if (scene === 'unknown_key' || signed.wallet !== addressOf('user')) return [403, { error: 'unknown_key' }];
    if (scene === 'key_not_usable') return [403, { error: 'key_not_usable' }];
    if (isAccount) return [200, { ...w.account, key_id: signed.wallet, sandboxes: mine(w) }];
    return user(w, scene, req.method, parts.slice(2), json);
  }

  return http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://localhost');
    const cookies = Object.fromEntries((req.headers.cookie ?? '').split(/;\s*/).map((c) => c.split('=')));
    const send = (status, type, body, more = {}) => {
      res.writeHead(status, { 'Content-Type': type, 'Content-Security-Policy': CSP, 'X-Content-Type-Options': 'nosniff', 'Referrer-Policy': 'no-referrer', 'Cache-Control': 'no-store', ...more });
      res.end(body);
    };
    if (req.method === 'GET' && url.pathname === '/') {
      const scene = SCENES.includes(url.searchParams.get('scene')) ? url.searchParams.get('scene') : 'normal';
      const wallet = WALLETS.includes(url.searchParams.get('wallet')) ? url.searchParams.get('wallet') : 'user';
      if (url.searchParams.has('fresh')) state = fixtures();
      const page = fs.readFileSync(path.join(here, 'index.html'), 'utf8').replace('</head>', '<script src="/standin/ethers.js"></script><script src="/standin/wallet.js"></script></head>');
      return send(200, 'text/html; charset=utf-8', page, { 'Set-Cookie': [`scene=${scene}; Path=/`, `wallet=${wallet}; Path=/`] });
    }
    if (req.method === 'GET' && url.pathname === '/standin/wallet.js') return send(200, 'text/javascript; charset=utf-8', walletScript(cookies.wallet ?? 'user'));
    if (req.method === 'GET' && files[url.pathname]) {
      const [file, type] = files[url.pathname];
      return send(200, type, fs.readFileSync(path.join(here, file)));
    }
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const scene = cookies.scene ?? 'normal';
    if (scene === 'slow') await new Promise((done) => setTimeout(done, 4000));
    const [status, json] = answer(req, Buffer.concat(chunks), scene);
    return send(status, 'application/json', json === null ? '' : JSON.stringify(json));
  });
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const port = Number(process.argv[2] ?? 8700);
  standin().listen(port, () => console.log(`http://localhost:${port}/?scene=normal&wallet=user   scenes: ${SCENES.join(' ')}   wallets: ${WALLETS.join(' ')}`));
}
