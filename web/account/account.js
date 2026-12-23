import {
  requestMessage, money, sumMoney, rateLine, stoppedDiskMonthMicros, timeWords, clockTime, fullLocal, shortAddr,
  sandboxState, sandboxSealed, providerState, decisionWord, offersOf, filterOffers, regionsOf, pausedListings, sizeLine,
  imagesOf, cheapestOf, errorSentence, dialogCheck, dialogBody,
} from './lib.js';

const encoder = new TextEncoder();
const hex = (buf) => [...new Uint8Array(buf)].map((b) => b.toString(16).padStart(2, '0')).join('');
const EMPTY_SHA = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855';
const randNonce = () => hex(crypto.getRandomValues(new Uint8Array(16)));

function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') node.className = v;
    else if (k === 'text') node.textContent = v;
    else if (k === 'checked') node.checked = v;
    else if (k === 'value') node.value = v;
    else if (k === 'disabled') node.disabled = v;
    else if (k.startsWith('on')) node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v === true ? '' : String(v));
  }
  for (const c of children.flat(9)) {
    if (c === null || c === undefined || c === false) continue;
    node.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return node;
}

const announceLive = (text) => { document.getElementById('live').textContent = ''; document.getElementById('live').textContent = text; };

const VIEW_ID = document.getElementById('view');
const WALLET_AREA = document.getElementById('wallet-area');
const LAYER = document.getElementById('layer');

const S = {
  providers: new Map(),
  wallet: null,
  address: null,
  signer: '',
  brokerNow: Math.floor(Date.now() / 1000),
  brokerAt: null,
  offers: { phase: 'loading', rows: [], regions: [], paused: [], q: '', region: '', sealedOnly: false, shown: 100, expanded: new Set() },
  acct: { phase: 'gate', data: null, message: '', creating: null },
  admin: { phase: 'gate', data: null, message: '' },
};

async function jfetch(url, options = {}) {
  let res;
  try {
    res = await fetch(url, options);
  } catch {
    return { status: 0, json: null };
  }
  const date = res.headers.get('date');
  if (date) {
    S.brokerNow = Math.floor(new Date(date).getTime() / 1000);
    S.brokerAt = new Date(date);
  }
  let json = null;
  try {
    json = await res.json();
  } catch {
    json = null;
  }
  return { status: res.status, json, ok: res.ok && json !== null };
}

async function signedFetch({ method, target, body }) {
  if (!S.wallet || !S.address) throw Object.assign(new Error('no wallet'), { code: 4001 });
  const bodyText = body === undefined ? '' : JSON.stringify(body);
  const sha = bodyText.length ? hex(await crypto.subtle.digest('SHA-256', encoder.encode(bodyText))) : EMPTY_SHA;
  const message = requestMessage({ method, target, bodySha256: sha, signer: S.signer, nonce: randNonce(), now: S.brokerNow });
  const signature = await S.wallet.provider.request({ method: 'personal_sign', params: ['0x' + hex(encoder.encode(message)), S.address] });
  const headers = {
    'X-Wallet-Address': S.address,
    'X-Signed-Message': btoa(String.fromCharCode(...encoder.encode(message))),
    'X-Wallet-Signature': signature,
  };
  if (bodyText.length) headers['Content-Type'] = 'application/json';
  return jfetch(target, { method, headers, body: bodyText.length ? bodyText : undefined });
}

const isDeclined = (e) => !!(e && (e.code === 4001 || /reject|denied/i.test(String((e && e.message) ?? ''))));

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(String(text));
    announceLive('Copied.');
  } catch {
    announceLive('Copy is not allowed in this browser.');
  }
}

let dismissMenu = null;
function closeMenus() { if (dismissMenu) dismissMenu(); }
function openMenu(anchor, build) {
  closeMenus();
  const menu = el('div', { class: 'menu', role: 'menu' });
  build(menu);
  document.body.append(menu);
  const place = () => {
    const r = anchor.getBoundingClientRect();
    menu.style.left = `${Math.max(8, Math.min(r.left, window.innerWidth - menu.offsetWidth - 8))}px`;
    menu.style.top = `${Math.min(r.bottom + 4, window.innerHeight - menu.offsetHeight - 8)}px`;
  };
  place();
  const onDoc = (event) => { if (!menu.contains(event.target)) close(); };
  const onKey = (event) => { if (event.key === 'Escape') close(); };
  const onScroll = () => close();
  function close() {
    menu.remove();
    document.removeEventListener('mousedown', onDoc);
    document.removeEventListener('keydown', onKey, true);
    window.removeEventListener('scroll', onScroll, true);
    window.removeEventListener('resize', onScroll);
    if (dismissMenu === close) dismissMenu = null;
    if (anchor instanceof HTMLElement && anchor.offsetParent) anchor.focus();
  }
  document.addEventListener('mousedown', onDoc);
  document.addEventListener('keydown', onKey, true);
  window.addEventListener('scroll', onScroll, true);
  window.addEventListener('resize', onScroll);
  dismissMenu = close;
  const first = menu.querySelector('button');
  if (first) first.focus();
}

function openDialog(title, buildBody, foot) {
  const previous = document.activeElement;
  LAYER.hidden = false;
  const dialog = el('div', { class: 'dialog', role: 'dialog', 'aria-modal': 'true', 'aria-label': title },
    el('h2', { text: title }), buildBody, el('div', { class: 'dialog-foot' }, ...foot.flat(9)));
  LAYER.replaceChildren(dialog);
  const focusables = () => [...dialog.querySelectorAll('button, input, select, textarea')].filter((n) => !n.disabled && n.offsetParent !== null);
  const close = () => {
    LAYER.hidden = true;
    LAYER.replaceChildren();
    LAYER.removeEventListener('keydown', onKey);
    LAYER.removeEventListener('mousedown', onDown);
    if (previous instanceof HTMLElement && previous.isConnected) previous.focus();
  };
  const onKey = (event) => {
    if (event.key === 'Escape') { event.preventDefault(); close(); }
    if (event.key === 'Tab') {
      const list = focusables();
      if (!list.length) return;
      const first = list[0];
      const last = list[list.length - 1];
      if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last.focus(); }
      else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
    }
  };
  const onDown = (event) => { if (event.target === LAYER) close(); };
  LAYER.addEventListener('keydown', onKey);
  LAYER.addEventListener('mousedown', onDown);
  const first = focusables()[0];
  if (first) first.focus();
  return close;
}

function safeUrl(u) {
  try {
    const url = new URL(String(u ?? ''), location.href);
    return url.protocol === 'https:' ? url.href : null;
  } catch {
    return null;
  }
}
function linkOrText(u) {
  const href = safeUrl(u);
  const inner = el('bdi', { text: String(u ?? '') });
  if (href) return el('a', { class: 'safe-link mono', href, rel: 'noopener noreferrer', target: '_blank' }, inner);
  return el('span', { class: 'mono' }, inner);
}
function copyLine(value) {
  return el('span', { class: 'copyline' },
    el('bdi', { class: 'mono', text: String(value ?? '') }),
    el('button', { class: 'copy', type: 'button', text: 'Copy', onClick: () => copyText(value) }));
}

function skeletonRows(n) {
  return el('div', { class: 'skeleton' },
    Array.from({ length: n }, () => el('div', { class: 'sline' }, el('div', { class: 'bar' }))));
}

function walletArea() {
  WALLET_AREA.replaceChildren();
  const btn = S.address
    ? el('button', { class: 'btn small', type: 'button', 'aria-haspopup': 'menu' }, el('span', { class: 'mono', text: shortAddr(S.address) }))
    : el('button', { class: 'btn primary', type: 'button', text: 'Connect wallet' });
  btn.addEventListener('click', () => onTopbarConnect(btn));
  WALLET_AREA.append(btn);
}

function onTopbarConnect(anchor) {
  if (S.address) {
    openMenu(anchor, (menu) => {
      menu.append(el('div', { class: 'mutedline mono' }, el('bdi', { text: S.address })));
      menu.append(el('button', { type: 'button', text: 'Copy the address', onClick: () => copyText(S.address) }));
      menu.append(el('div', { class: 'sep' }));
      menu.append(el('button', { type: 'button', text: 'Disconnect', onClick: () => { S.wallet = null; S.address = null; resetUserData(); closeMenus(); render(); if (S.wallet === null && S.address === null) startPoll(); } }));
    });
    return;
  }
  const providers = [...S.providers.values()];
  const stored = localStorage.getItem('walletId');
  if (S.providers.has(stored)) return finishConnect(anchor, S.providers.get(stored));
  if (providers.length === 1) return finishConnect(anchor, providers[0]);
  if (!providers.length) {
    openMenu(anchor, (menu) => menu.append(el('div', { class: 'mutedline', text: 'No wallet was found in this browser. Install one, then reload this page.' })));
    return;
  }
  openMenu(anchor, (menu) => {
    for (const p of providers) {
      menu.append(el('button', { type: 'button', text: p.info.name, onClick: () => { closeMenus(); finishConnect(anchor, p); } }));
    }
  });
}

async function finishConnect(anchor, provider) {
  S.wallet = provider;
  try {
    const accounts = await provider.provider.request({ method: 'eth_requestAccounts' });
    S.address = String(accounts[0] ?? '').toLowerCase();
    try { localStorage.setItem('walletId', provider.info.uuid); } catch {}
    resetUserData();
    render();
    startPoll();
  } catch (err) {
    if (isDeclined(err)) announceLive('Not signed. Nothing was changed.');
    render();
  }
}

let pollTimer = null;
function startPoll() {
  clearInterval(pollTimer);
  pollTimer = setInterval(async () => {
    const wallet = S.wallet;
    if (!wallet) return;
    try {
      const accounts = await wallet.provider.request({ method: 'eth_accounts' });
      const now = String((accounts && accounts[0]) ?? '').toLowerCase();
      if (now !== (S.address ?? '')) throw new Error('changed');
    } catch {
      S.wallet = null;
      S.address = null;
      resetUserData();
      render();
    }
  }, 2000);
}

function resetUserData() {
  S.acct = { phase: 'gate', data: null, message: '', creating: null };
  S.admin = { phase: 'gate', data: null, message: '' };
}

function loadBtn(text, fn) {
  const btn = el('button', { class: 'btn', type: 'button', text });
  btn.addEventListener('click', async () => {
    btn.disabled = true;
    btn.textContent = 'Confirm in your wallet…';
    try {
      await fn(btn);
    } catch (err) {
      if (isDeclined(err)) {
        announceLive('Not signed. Nothing was changed.');
        render();
      } else {
        const st = S.current === 'admin' ? S.admin : S.acct;
        st.phase = 'failed';
        st.message = 'The broker cannot be reached. Check your connection and try again.';
        render();
      }
    }
  });
  return btn;
}

async function loadData(view, waitBtn) {
  const st = S[view];
  const text = waitBtn ? waitBtn.textContent : null;
  st.phase = waitBtn && st.data ? st.phase : 'loading';
  render();
  let answer;
  if (view === 'acct') answer = await signedFetch({ method: 'GET', target: '/v1/account' });
  else answer = await signedFetch({ method: 'GET', target: '/v1/admin/providers' });
  if (!answer.json || answer.json.error) {
    st.phase = 'failed';
    st.message = errorSentence({ status: answer.status, json: answer.json, address: S.address });
    announceLive(st.message);
  } else {
    st.data = answer.json;
    st.phase = 'loaded';
  }
  render();
}

function viewGate(view, note) {
  const st = S[view];
  const showLabel = view === 'admin' ? 'Show providers' : 'Show my sandboxes';
  const parts = [];
  if (note) parts.push(el('p', { class: 'view-sub', text: note }));
  if (!S.providers.size) {
    parts.push(el('div', { class: 'msg' }, el('span', {}, el('bdi', { text: 'No wallet was found in this browser. Install one, then reload this page.' }))));
    return parts;
  }
  if (!S.address) {
    parts.push(el('div', { class: 'msg' },
      el('span', {}, el('bdi', { text: 'Connect a wallet whose address is a key of your 0G Account. Each action asks your wallet for a signature. A signature costs nothing and moves no money.' })),
      loadBtn('Connect wallet', async (btn) => {
        S.current = view;
        const provider = firstProvider();
        await connectThen(btn, provider, view);
      })));
    return parts;
  }
  if (st.phase === 'loading' && !st.data) {
    parts.push(skeletonRows(5));
    return parts;
  }
  if (st.phase === 'failed') {
    parts.push(el('div', { class: 'msg' },
      el('span', {}, el('bdi', { text: st.message })),
      loadBtn('Try again', async () => { S.current = view; await loadData(view); })));
    return parts;
  }
  if (st.phase === 'declined') {
    parts.push(el('div', { class: 'msg' },
      el('span', { text: 'Not signed. Nothing was changed.' }),
      loadBtn(showLabel, async () => { S.current = view; await loadData(view); })));
    return parts;
  }
  parts.push(el('div', { class: 'msg' },
    el('span', { text: 'Asks your wallet for one signature.' }),
    loadBtn(showLabel, async (btn) => { S.current = view; await loadData(view, btn); })));
  return parts;
}

function firstProvider() {
  const stored = localStorage.getItem('walletId');
  return S.providers.get(stored) ?? [...S.providers.values()][0];
}

async function connectThen(btn, provider, view) {
  S.wallet = provider;
  const accounts = await provider.provider.request({ method: 'eth_requestAccounts' });
  S.address = String(accounts[0] ?? '').toLowerCase();
  try { localStorage.setItem('walletId', provider.info.uuid); } catch {}
  resetUserData();
  startPoll();
  S.current = view;
  await loadData(view, btn);
}

async function loadOffers() {
  const answer = await jfetch('/v1/listings');
  if (!answer.json || !Array.isArray(answer.json.listings)) {
    S.offers.phase = 'failed';
    render();
    return;
  }
  S.offers.rows = offersOf(answer.json.listings);
  S.offers.regions = regionsOf(S.offers.rows);
  S.offers.paused = pausedListings(answer.json.listings);
  S.offers.phase = S.offers.rows.length ? 'loaded' : 'empty';
  S.offers.shown = 100;
  S.offers.expanded = new Set();
  render();
}

function tableHead(cells) {
  return el('div', { class: 'tbl-head', role: 'row' },
    ...cells.map((c) => el('span', { class: `cell${c.right ? ' num' : ''}`, role: 'columnheader', text: c.text ?? '' })));
}

function offersView() {
  const head = el('div', { class: 'view-head' },
    el('h1', { class: 'view-title', text: 'Sandboxes you can rent' }),
    el('p', { class: 'view-sub', text: 'Every provider here runs a release of 0G Private Sandbox that this broker has approved. The broker checks it every ten minutes.' }));
  if (S.offers.phase === 'loading') return el('div', {}, head, skeletonRows(5));
  if (S.offers.phase === 'failed') {
    return el('div', {}, head, el('div', { class: 'msg' },
      el('span', { text: 'The offers could not be loaded.' }),
      loadBtn('Try again', async () => { S.offers.phase = 'loading'; render(); await loadOffers(); })));
  }
  if (S.offers.phase === 'empty') {
    return el('div', {}, head, el('div', { class: 'msg' }, el('span', { text: 'No provider takes orders right now.' })));
  }

  const count = el('span', { class: 'count', 'aria-live': 'polite' });
  const body = el('div', {});
  const repaint = (keepFocus) => {
    const rows = filterOffers(S.offers.rows, S.offers);
    count.textContent = `${rows.length} offer${rows.length === 1 ? '' : 's'}`;
    body.replaceChildren();
    if (!rows.length) {
      body.append(el('div', { class: 'msg' },
        el('span', { text: 'Nothing fits these filters.' }),
        el('button', { class: 'btn', type: 'button', text: 'Clear filters', onclick: () => { S.offers.q = ''; S.offers.region = ''; S.offers.sealedOnly = false; S.offers.shown = 100; render(); } })));
      return;
    }
    const tbl = el('div', { class: 'tbl', role: 'table' },
      tableHead([{ text: 'Image' }, { text: 'Size' }, { text: 'Provider' }, { text: 'Per hour', right: true }, { text: '' }]));
    for (const r of rows.slice(0, S.offers.shown)) tbl.append(...offerRow(r));
    body.append(tbl);
    if (rows.length > S.offers.shown) {
      body.append(el('button', { class: 'btn more', type: 'button', text: `Show ${Math.min(100, rows.length - S.offers.shown)} more`, onclick: () => { S.offers.shown += 100; repaint(); } }));
    }
    if (S.offers.paused.length) {
      body.append(el('p', { class: 'paused' }, el('bdi', { text: `Paused at the moment: ${S.offers.paused.join(', ')}` })));
    }
  };

  const search = el('input', {
    type: 'search', class: 'grow', placeholder: 'Search image or provider',
    'aria-label': 'Search image or provider', value: S.offers.q,
  });
  let searchTimer = null;
  search.addEventListener('input', () => {
    S.offers.q = search.value;
    S.offers.shown = 100;
    clearTimeout(searchTimer);
    searchTimer = setTimeout(repaint, 40);
  });
  const regionSel = el('select', { 'aria-label': 'Region' });
  regionSel.append(el('option', { value: '', text: 'Any region' }));
  for (const r of S.offers.regions) regionSel.append(el('option', { value: r, text: r }));
  regionSel.value = S.offers.region;
  regionSel.addEventListener('change', () => { S.offers.region = regionSel.value; S.offers.shown = 100; repaint(); });
  const sealedId = 'sealed-only-filter';
  const sealedCheck = el('input', { type: 'checkbox', id: sealedId });
  sealedCheck.checked = S.offers.sealedOnly;
  sealedCheck.addEventListener('change', () => { S.offers.sealedOnly = sealedCheck.checked; S.offers.shown = 100; repaint(); });

  const wrap = el('div', {}, head,
    el('div', { class: 'controls' },
      search, regionSel,
      el('label', { class: 'check', for: sealedId }, sealedCheck, 'Sealed only'),
      count),
    body);
  repaint();
  return wrap;
}

function offerRow(r) {
  const key = `${r.appId}|${r.snapshot}`;
  const isOpen = S.offers.expanded.has(key);
  const providerCell = el('span', { class: 'cell', role: 'cell' },
    el('bdi', {}, el('bdi', { text: r.appId })),
    r.region && !r.sealedOnly ? el('span', { class: 'line2', text: ` · ${r.region}` }) : null,
    r.sealedOnly ? el('div', { class: 'line2' }, el('bdi', { text: `${r.region ? `${r.region} · ` : ''}sealed only` })) : null);
  const main = el('div', { class: 'row', role: 'row' },
    el('span', { class: 'cell image-cell', role: 'cell' },
      el('button', {
        class: 'expand', type: 'button', 'aria-expanded': isOpen ? 'true' : 'false', 'aria-label': isOpen ? `Close ${r.snapshot} at ${r.appId}` : `Open ${r.snapshot} at ${r.appId}`,
        onclick: () => { if (isOpen) S.offers.expanded.delete(key); else S.offers.expanded.add(key); render(); },
      }, isOpen ? '▾' : '▸'),
      el('bdi', { class: 'mono', text: r.snapshot })),
    el('span', { class: 'cell', role: 'cell', text: sizeLine(r) }),
    providerCell,
    el('span', { class: 'cell num', role: 'cell', text: money(r.hourly) }),
    el('span', { class: 'actions', role: 'cell' },
      el('button', { class: 'btn small', type: 'button', text: 'Create', onclick: () => openCreateDialog(r) })));
  if (!isOpen) return [main];
  const diskMicros = stoppedDiskMonthMicros(r.disk, r.rate);
  const detail = el('div', { class: 'detail', role: 'row' },
    el('dl', {},
      el('dt', { text: 'Image' }),
      el('dd', {},
        r.imageHash ? copyLine(r.imageHash) : el('span', { class: 'row-hint', text: 'no hash given' }),
        r.imageHash ? el('div', { class: 'row-hint', text: 'The certificate of a sealed sandbox names this hash.' }) : null),
      el('dt', { text: 'Prices' }), el('dd', { text: rateLine(r.rate) }),
      el('dt', { text: 'While stopped' }),
      el('dd', { text: diskMicros ? `While it is stopped only its disk is billed: ${sumMoney(diskMicros)} a month.` : 'While it is stopped only its disk is billed: nothing while it is stopped.' }),
      el('dt', { text: 'Code' }), el('dd', {}, el('bdi', { text: r.code || 'not approved' })),
      el('dt', { text: 'Owner' }), el('dd', {}, copyLine(r.owner)),
      el('dt', { text: 'Url' }), el('dd', {}, linkOrText(r.url))));
  return [main, detail];
}

function adminNoteView() {
  return 'For the people who run this broker.';
}

function sandboxesView() {
  const parts = el('div', {});
  parts.append(...viewGate('acct'));
  return parts;
}

function adminView() {
  const parts = el('div', {});
  parts.append(...viewGate('admin', adminNoteView()));
  return parts;
}

function openCreateDialog(offer) { }

const VIEWS = { offers: offersView, sandboxes: sandboxesView, admin: adminView };

function currentHash() {
  const name = (location.hash || '#offers').slice(1) || 'offers';
  return VIEWS[name] ? name : 'offers';
}

function render() {
  const name = currentHash();
  S.current = name === 'admin' ? 'admin' : name === 'sandboxes' ? 'acct' : name;
  for (const id of ['offers', 'sandboxes', 'admin']) {
    const link = document.getElementById(`nav-${id}`);
    if (link) {
      if (id === name) link.setAttribute('aria-current', 'page');
      else link.removeAttribute('aria-current');
    }
  }
  walletArea();
  VIEW_ID.replaceChildren();
  VIEW_ID.append(VIEWS[name]());
}

window.addEventListener('hashchange', () => { closeMenus(); render(); });
window.addEventListener('eip6963:announceProvider', (event) => {
  const { info, provider } = event.detail || {};
  if (info && provider) S.providers.set(info.uuid, { info, provider });
  render();
});
window.addEventListener('beforeunload', (event) => {
  if (S.acct.creating) { event.preventDefault(); event.returnValue = ''; }
});

async function init() {
  window.dispatchEvent(new Event('eip6963:requestProvider'));
  setTimeout(() => { S.providersHadAnnounced = true; walletArea(); render(); }, 120);
  const info = await jfetch('/api/info');
  if (info.json && info.json.signer) S.signer = String(info.json.signer);
  render();
  const storedId = localStorage.getItem('walletId');
  if (storedId && S.providers.has(storedId)) { S.wallet = S.providers.get(storedId); startPoll(); }
  await loadOffers();
}

init();
