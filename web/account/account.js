import {
  requestMessage, money, sumMoney, rateLine, stoppedDiskMonthMicros, clockTime, fullLocal, shortAddr,
  sandboxState, sandboxSealed, providerState, decisionWord, offersOf, filterOffers, regionsOf, pausedListings, sizeLine,
  imagesOf, errorSentence, notServed, dialogCheck, dialogBody, clockSkew, brokerNow,
  stoppedReasonWord, stopHint, orderedByLine, ownAccountLine,
  walletByRdns, agoWords as wordsAgo, adminAction, codeLine, otherAppsWords, stoppedLine,
  safeUrl as safeHref, cheapestThatTakes, sealedIsLocked,
  moneyBlocks, paysKey, accountNote, PAID_BY_LINE,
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
    else if (k.startsWith('on')) node.addEventListener(k.slice(2).toLowerCase(), v);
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
  skew: 0,
  brokerAt: null,
  afterConnect: null,
  offers: { phase: 'loading', rows: [], regions: [], paused: [], q: '', region: '', sealedOnly: false, shown: 100, expanded: new Set() },
  acct: { phase: 'gate', data: null, message: '', creating: [] },
  admin: { phase: 'gate', data: null, message: '' },
};
const nowBroker = () => brokerNow(S.skew);

async function jfetch(url, options = {}) {
  let res;
  try {
    res = await fetch(url, options);
  } catch {
    return { status: 0, json: null };
  }
  const date = res.headers.get('date');
  if (date) {
    const at = new Date(date).getTime();
    if (Number.isFinite(at)) {
      S.skew = clockSkew(at, Date.now());
      S.brokerAt = new Date(at);
    }
  }
  let json = null;
  try {
    json = await res.json();
  } catch {
    json = null;
  }
  return { status: res.status, json, ok: res.ok && json !== null };
}

let infoPromise = null;
function ensureInfo() {
  if (S.signer) return Promise.resolve();
  if (!infoPromise) {
    infoPromise = jfetch('/api/info').then((answer) => {
      infoPromise = null;
      if (answer.json && answer.json.signer) {
        S.signer = String(answer.json.signer);
        return;
      }
      throw Object.assign(new Error('the broker did not say who signs'), { code: 'info' });
    });
  }
  return infoPromise;
}

async function signedFetch({ method, target, body, onSigned }) {
  if (!S.wallet || !S.address) throw Object.assign(new Error('no wallet'), { code: 4001 });
  await ensureInfo();
  const who = S.address;
  const bodyText = body === undefined ? '' : JSON.stringify(body);
  const sha = bodyText.length ? hex(await crypto.subtle.digest('SHA-256', encoder.encode(bodyText))) : EMPTY_SHA;
  const message = requestMessage({ method, target, bodySha256: sha, signer: S.signer, nonce: randNonce(), now: nowBroker() });
  const signature = await S.wallet.provider.request({ method: 'personal_sign', params: ['0x' + hex(encoder.encode(message)), S.address] });
  if (onSigned) onSigned();
  const headers = {
    'X-Wallet-Address': S.address,
    'X-Signed-Message': btoa(String.fromCharCode(...encoder.encode(message))),
    'X-Wallet-Signature': signature,
  };
  if (bodyText.length) headers['Content-Type'] = 'application/json';
  const answer = await jfetch(target, { method, headers, body: bodyText.length ? bodyText : undefined });
  return String(S.address ?? '') === String(who ?? '') ? answer : { ...answer, stale: true };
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
  for (const item of menu.querySelectorAll('button')) item.setAttribute('role', 'menuitem');
  document.body.append(menu);
  const place = () => {
    const r = anchor.getBoundingClientRect();
    menu.style.left = `${Math.max(8, Math.min(r.left, window.innerWidth - menu.offsetWidth - 8))}px`;
    menu.style.top = `${Math.max(8, Math.min(r.bottom + 4, window.innerHeight - menu.offsetHeight - 8))}px`;
  };
  place();
  const onDoc = (event) => { if (!menu.contains(event.target)) close(); };
  const onKey = (event) => { if (event.key === 'Escape') close(); };
  const onMove = () => place();
  function close() {
    menu.remove();
    document.removeEventListener('mousedown', onDoc);
    document.removeEventListener('keydown', onKey, true);
    window.removeEventListener('scroll', onMove, true);
    window.removeEventListener('resize', onMove);
    if (dismissMenu === close) dismissMenu = null;
    if (anchor instanceof HTMLElement && anchor.offsetParent) anchor.focus();
  }
  document.addEventListener('mousedown', onDoc);
  document.addEventListener('keydown', onKey, true);
  window.addEventListener('scroll', onMove, true);
  window.addEventListener('resize', onMove);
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

function linkOrText(u) {
  const href = safeHref(u);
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

function connectButton(look) {
  return el('button', { class: look, type: 'button', text: S.connecting ? 'Confirm in your wallet…' : 'Connect wallet', disabled: !!S.connecting });
}

function walletArea() {
  WALLET_AREA.replaceChildren();
  const btn = S.address
    ? el('button', { class: 'btn small', type: 'button', 'aria-haspopup': 'menu' }, el('span', { class: 'mono', text: shortAddr(S.address) }))
    : connectButton('btn primary');
  btn.addEventListener('click', () => chooseWallet(btn));
  WALLET_AREA.append(btn);
}

function storedWallet() {
  return walletByRdns([...S.providers.values()], localStorage.getItem('walletRdns'));
}

const rememberWallet = (provider) => { try { localStorage.setItem('walletRdns', String(provider.info.rdns ?? '')); } catch {} };

let watchedWallet = null;
function onAccountsChanged(accounts) {
  const next = String((accounts && accounts[0]) || '').toLowerCase();
  if (next === String(S.address ?? '')) return;
  if (!next) { S.wallet = null; S.address = null; }
  else S.address = next;
  resetUserData();
  render();
  if (!S.wallet) startPoll();
}
function watchWallet(provider) {
  if (watchedWallet === provider) return;
  if (watchedWallet && watchedWallet.provider.removeListener) watchedWallet.provider.removeListener('accountsChanged', onAccountsChanged);
  watchedWallet = provider;
  if (provider.provider.on) provider.provider.on('accountsChanged', onAccountsChanged);
}

function chooseWallet(anchor) {
  if (S.address) {
    openMenu(anchor, (menu) => {
      menu.append(el('div', { class: 'mutedline mono' }, el('bdi', { text: S.address })));
      menu.append(el('button', { type: 'button', text: 'Copy the address', onClick: () => copyText(S.address) }));
      menu.append(el('div', { class: 'sep' }));
      menu.append(el('button', { type: 'button', text: 'Disconnect', onClick: () => { S.wallet = null; S.address = null; watchedWallet = null; resetUserData(); closeMenus(); render(); if (S.wallet === null && S.address === null) startPoll(); } }));
    });
    return;
  }
  const stored = storedWallet();
  if (stored) return connectWallet(stored);
  const providers = [...S.providers.values()];
  if (!providers.length) {
    openMenu(anchor, (menu) => menu.append(el('div', { class: 'mutedline', text: 'No wallet was found in this browser. Install one, then reload this page.' })));
    return;
  }
  if (providers.length === 1) return connectWallet(providers[0]);
  openMenu(anchor, (menu) => {
    for (const p of providers) {
      menu.append(el('button', { type: 'button', text: p.info.name, onClick: () => { closeMenus(); connectWallet(p); } }));
    }
  });
}

async function connectWallet(provider) {
  S.wallet = provider;
  watchWallet(provider);
  if (S.connecting) return;
  S.connecting = true;
  render();
  try {
    const accounts = await provider.provider.request({ method: 'eth_requestAccounts' }).finally(() => { S.connecting = false; });
    S.address = String(accounts[0] ?? '').toLowerCase();
    rememberWallet(provider);
    resetUserData();
    render();
    const hook = S.afterConnect;
    S.afterConnect = null;
    if (hook) await hook();
    else startPoll();
    if ('pendingOffer' in S) {
      const offer = S.pendingOffer;
      delete S.pendingOffer;
      openCreateDialog(offer);
    }
  } catch (err) {
    if (isDeclined(err)) {
      announceLive('Not signed. Nothing was changed.');
      const st = S[S.current];
      if (st && !st.data) st.phase = 'declined';
    }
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
  S.acct = { phase: 'gate', data: null, message: '', creating: [] };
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
        S[S.current].phase = 'declined';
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
  delete st.notice;
  st.refreshing = true;
  if (!st.data) st.phase = 'loading';
  render();
  let answer;
  try {
    if (view === 'acct') answer = await signedFetch({ method: 'GET', target: '/v1/account' });
    else answer = await signedFetch({ method: 'GET', target: '/v1/admin/providers' });
  } catch (err) {
    st.refreshing = false;
    const sentence = isDeclined(err) ? DECLINED_TEXT : 'The broker cannot be reached. Check your connection and try again.';
    if (!st.data) { st.phase = 'declined'; st.message = sentence; }
    else st.notice = sentence;
    announceLive(sentence);
    render();
    return;
  }
  st.refreshing = false;
  if (answer.stale) return;
  if (!answer.json || answer.json.error) {
    st.phase = 'failed';
    st.message = errorSentence({ status: answer.status, json: answer.json, address: S.address });
    announceLive(st.message);
  } else {
    st.data = answer.json;
    st.phase = 'loaded';
    st.shown = 100;
    st.expanded = new Set();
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
    if (st.phase === 'declined') {
      parts.push(el('div', { class: 'msg' }, el('span', { text: 'Not signed. Nothing was changed.' })));
    }
    parts.push(el('div', { class: 'msg' },
      el('span', {}, el('bdi', { text: 'Connect the wallet you sign in to your 0G Account with, or one that is a key of it. Each action asks your wallet for a signature. A signature costs nothing and moves no money.' })),
      (() => {
        const gateBtn = connectButton('btn primary');
        gateBtn.addEventListener('click', async () => {
          S.current = view;
          S.afterConnect = () => loadData(view);
          await chooseWallet(gateBtn);
        });
        return gateBtn;
      })()));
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

function loadOffers(background = false) {
  if (!S.offers.pending) {
    S.offers.pending = (async () => {
      if (!background) {
        S.offers.phase = 'loading';
        render();
      }
      const answer = await jfetch('/v1/listings');
      S.offers.pending = null;
      if (!answer.json || !Array.isArray(answer.json.listings)) {
        if (!background || !S.offers.rows.length) {
          S.offers.phase = 'failed';
          announceLive('The offers could not be loaded.');
        }
        render();
        return;
      }
      S.offers.rows = offersOf(answer.json.listings);
      S.offers.regions = regionsOf(S.offers.rows);
      S.offers.paused = pausedListings(answer.json.listings);
      S.offers.phase = S.offers.rows.length ? 'loaded' : 'empty';
      S.offers.shown = 100;
      S.offers.expanded = new Set();
      S.offers.loadedAt = Date.now();
      render();
    })();
  }
  return S.offers.pending;
}

function tableHead(cells) {
  return el('div', { class: 'tbl-head', role: 'row' },
    ...cells.map((c) => el('span', { class: `cell${c.right ? ' num' : ''}`, role: 'columnheader' },
      c.srOnly ? el('span', { class: 'visually-hidden', text: c.text }) : document.createTextNode(c.text ?? ''))));
}

function offersView() {
  const head = el('div', { class: 'view-head' },
    el('h1', { class: 'view-title', text: 'Sandboxes you can rent' }),
    el('p', { class: 'view-sub', text: 'Every provider here runs a release of 0G Private Sandbox that this broker has approved. The broker checks it every ten minutes.' }));
  if (S.offers.phase === 'loading') return el('div', {}, head, skeletonRows(5));
  if (S.offers.phase === 'failed') {
    return el('div', {}, head, el('div', { class: 'msg' },
      el('span', { text: 'The offers could not be loaded.' }),
      el('button', {
        class: 'btn', type: 'button', text: 'Try again',
        onclick: async () => { S.offers.phase = 'loading'; render(); await loadOffers(); },
      })));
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
    const tbl = el('div', { class: 'tbl tbl-offers', role: 'table' },
      tableHead([{ text: 'Image' }, { text: 'Size' }, { text: 'Provider' }, { text: 'Per hour', right: true }, { text: 'Actions', srOnly: true }]));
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
  const main = el('div', { class: 'row', role: 'row', 'data-row-key': key },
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
    el('div', { class: 'cell', role: 'cell' },
    el('dl', {},
      el('dt', { text: 'Image' }),
      el('dd', {},
        r.imageHash ? copyLine(r.imageHash) : el('span', { class: 'row-hint', text: 'no hash given' }),
        r.imageHash ? el('div', { class: 'row-hint', text: 'The certificate of a sealed sandbox names this hash.' }) : null),
      el('dt', { text: 'Prices' }), el('dd', { text: rateLine(r.rate) }),
      el('dt', { text: 'While stopped' }),
      el('dd', { text: stoppedLine(diskMicros) }),
      el('dt', { text: 'Code' }), el('dd', {}, el('bdi', { text: r.code || 'not approved' })),
      el('dt', { text: 'Owner' }), el('dd', {}, copyLine(r.owner)),
      el('dt', { text: 'Url' }), el('dd', {}, linkOrText(r.url)))));
  return [main, detail];
}

function adminNoteView() {
  return 'For the people who run this broker.';
}

function sandboxesView() {
  const st = S.acct;
  const gate = viewGate('acct');
  if (!st.data) {
    const wrap = el('div', {}, el('div', { class: 'view-head' }, el('h1', { class: 'view-title', text: 'My sandboxes' })));
    wrap.append(...gate);
    if (st.phase === 'loading' || st.phase === 'gate' || st.phase === 'declined' || st.phase === 'failed') return wrap;
    return wrap;
  }
  const account = st.data;
  const sandboxes = st.data.sandboxes ?? [];
  const asOf = clockTime(new Date(nowBroker() * 1000));
  const head = el('div', { class: 'view-head' },
    el('div', { class: 'headline' },
      el('h1', { class: 'view-title', text: 'My sandboxes' }),
      el('span', { class: 'asof', title: fullLocal(new Date(nowBroker() * 1000)) }, `as of ${asOf}`),
      el('button', {
        class: 'btn small', type: 'button', text: st.refreshing ? 'Refreshing…' : 'Refresh', disabled: st.refreshing,
        onclick: () => { st.shown = 100; loadData('acct').catch(() => {}); },
      }),
      st.notice ? el('span', { class: 'notice' }, el('bdi', { text: st.notice })) : null,
      el('button', { class: 'btn primary small', type: 'button', text: 'New sandbox', onclick: () => openCreateDialog(null) })));
  const stats = el('div', { class: 'stats' },
    ...moneyBlocks(account).map(([label, value]) => statBlock(label, value)),
    statBlock('Running now', `${money(account.running_hourly_micros ?? 0)} per hour`),
    statBlock('Today', sumMoney(account.spent?.today_micros ?? 0)),
    statBlock('This month', sumMoney(account.spent?.month_micros ?? 0)));
  const note = accountNote(account);
  const wrap = el('div', {}, head);
  if (st.refreshing) wrap.append(el('p', { class: 'view-note', text: 'Refreshing…' }));
  if (st.phase === 'failed' && st.data) {
    wrap.append(el('div', { class: 'msg bad' }, el('span', {}, el('bdi', { text: st.message }))));
  }
  if (account.serve === false) {
    wrap.append(el('div', { class: 'msg warn' }, el('span', {}, el('bdi', { text: notServed(account.reason, account.resets_at) }))));
  }
  wrap.append(stats);
  if (note) wrap.append(el('div', { class: 'account-line' },
    el('span', { class: 'account-line-k', text: 'Account' }),
    copyLine(note.id),
    note.sponsored ? el('span', { class: 'account-line-note' }, el('bdi', { text: PAID_BY_LINE })) : null));
  if (!sandboxes.length && !(st.creating ?? []).length) {
    wrap.append(el('div', { class: 'msg' },
      el('span', { text: 'Nothing runs on your account.' }),
      el('button', { class: 'btn primary', type: 'button', text: 'New sandbox', onclick: () => openCreateDialog(null) })));
    return wrap;
  }
  const tbl = el('div', { class: 'tbl tbl-mine', role: 'table' },
    tableHead([{ text: 'Name' }, { text: 'State' }, { text: 'Size' }, { text: 'Provider' }, { text: 'Per hour', right: true }, { text: 'Actions', srOnly: true }]));
  for (const pending of st.creating ?? []) tbl.append(creatingRow(pending));
  const providerRegion = {};
  for (const r of S.offers.rows) providerRegion[r.appId] = r.region;
  for (const sb of sandboxes.slice(0, st.shown ?? 100)) tbl.append(...sandboxRow(sb, providerRegion));
  wrap.append(tbl);
  if (sandboxes.length > (st.shown ?? 100)) {
    wrap.append(el('button', {
      class: 'btn more', type: 'button',
      text: `Show ${Math.min(100, sandboxes.length - (st.shown ?? 100))} more`,
      onclick: () => { st.shown = (st.shown ?? 100) + 100; render(); },
    }));
  }
  return wrap;
}

function statBlock(label, value) {
  return el('div', { class: 'stat' },
    el('div', { class: 'k', text: label }),
    el('div', { class: 'v' }, el('bdi', { text: value })));
}

function creatingRow(pending) {
  const stateCell = pending.error
    ? el('div', { class: 'row-error' },
        el('bdi', { text: pending.error }),
        el('button', {
          class: 'btn small', type: 'button', text: 'Dismiss',
          onclick: () => { S.acct.creating = (S.acct.creating ?? []).filter((e) => e !== pending); render(); },
        }))
    : el('span', { class: 'state orange' }, el('span', { class: 'dot' }), el('bdi', { text: 'Creating…' }));
  return el('div', { class: 'row', role: 'row', 'data-row-key': pending.id },
    el('span', { class: 'cell', role: 'cell' }, el('bdi', { text: pending.name || 'New sandbox' })),
    el('span', { class: 'cell', role: 'cell' }, stateCell),
    el('span', { class: 'cell', role: 'cell', text: pending.size || '' }),
    el('span', { class: 'cell', role: 'cell', text: '' }),
    el('span', { class: 'cell num', role: 'cell', text: pending.price || '' }),
    el('span', { class: 'actions', role: 'cell' }));
}

function sandboxRow(sb, providerRegion) {
  const state = sandboxState(sb);
  const isOpen = S.acct.expanded?.has(sb.id);
  const region = providerRegion[sb.provider_app_id];
  const diskMicros = stoppedDiskMonthMicros(sb.disk, sb.rate || {});
  const priceText = state.word === 'Running' || state.changing
    ? money(sb.hourly_micros ?? 0)
    : (sb.state === 'stopped' || sb.state === 'archived' || sb.stop_asked_at) ? (diskMicros ? `${sumMoney(diskMicros)} a month` : 'disk free') : '';
  const actions = [];
  const busy = S.acct.busy?.[sb.id];
  if (sb.state === 'started' && !sb.stop_asked_at) {
    actions.push(actionButton(sb, 'Stop', 'stop', 'Stopping…'));
  } else if ((sb.state === 'stopped' || sb.state === 'archived') && !sb.ordered_by) {
    actions.push(actionButton(sb, 'Start', 'start', 'Starting…'));
  }
  const menuBtn = el('button', {
    class: 'btn small', type: 'button', 'aria-haspopup': 'menu', 'aria-label': `More actions for ${sb.name}`,
    text: '⋯', disabled: !!S.acct.busy?.[sb.id],
  });
  menuBtn.addEventListener('click', () => {
    openMenu(menuBtn, (menu) => {
      if (sb.state === 'stopped') {
        menu.append(el('button', { type: 'button', text: 'Archive', onclick: () => { closeMenus(); sandboxAction(sb, 'POST', `/api/sandbox/${encodeURIComponent(sb.id)}/archive`, undefined, 'Archiving…', null); } }));
      }
      menu.append(el('button', { type: 'button', text: 'Delete', onclick: () => { closeMenus(); deleteDialog(sb); } }));
      menu.append(el('button', { type: 'button', text: 'Copy id', onclick: () => { closeMenus(); copyText(sb.id); } }));
    });
  });
  actions.push(menuBtn);
  const stateCell = el('span', { class: 'cell', role: 'cell' },
    el('span', { class: `state ${state.tone}` }, el('span', { class: 'dot' }), el('bdi', { text: state.word })),
    state.reason ? el('div', { class: 'row-hint' }, el('bdi', { text: state.reason })) : null,
    state.changing ? el('div', { class: 'row-hint', text: 'Refresh to see the result' }) : null,
    sb.stop_asked_at && sb.state !== 'stopped' && sb.state !== 'archived'
      ? el('div', { class: 'row-hint' }, el('bdi', { text: stopHint(sb.run_charged_until ?? sb.stop_asked_at) })) : null,
    sb.__note ? el('div', { class: 'row-hint' }, el('bdi', { text: sb.__note })) : null,
    sb.__error ? el('div', { class: 'row-error' }, el('bdi', { text: sb.__error })) : null,
    busy ? el('div', { class: 'row-hint', text: busy }) : null);
  const main = el('div', { class: 'row', role: 'row', 'data-row-key': sb.id },
    el('span', { class: 'cell image-cell', role: 'cell' },
      el('button', {
        class: 'expand', type: 'button', 'aria-expanded': isOpen ? 'true' : 'false',
        'aria-label': isOpen ? `Close ${sb.name}` : `Open ${sb.name}`,
        onclick: () => {
          S.acct.expanded = S.acct.expanded || new Set();
          if (isOpen) S.acct.expanded.delete(sb.id); else S.acct.expanded.add(sb.id);
          render();
        },
      }, isOpen ? '▾' : '▸'),
      el('div', { class: 'cell' },
        el('bdi', { text: sb.name || sb.id }),
        sb.ordered_by ? el('div', { class: 'line2' }, el('bdi', { text: orderedByLine(sb.ordered_by) })) : null,
        sb.account_id ? el('div', { class: 'line2', text: ownAccountLine(sb.account_id) }) : null)),
    stateCell,
    el('span', { class: 'cell', role: 'cell', text: sizeLine({ cpu: sb.cpu, mem: sb.memory ?? sb.mem, disk: sb.disk }) }),
    el('span', { class: 'cell', role: 'cell' },
      el('bdi', { text: sb.provider_app_id || '' }),
      region ? el('span', { class: 'line2', text: ` · ${region}` }) : null),
    el('span', { class: 'cell num', role: 'cell', text: priceText }),
    el('span', { class: 'actions', role: 'cell' }, ...actions));
  if (!isOpen) return [main];
  const labels = sb.labels || {};
  const sealed = sandboxSealed(sb);
  const detail = el('div', { class: 'detail', role: 'row' },
    el('div', { class: 'cell', role: 'cell' },
    el('dl', {},
      el('dt', { text: 'Id' }), el('dd', {}, copyLine(sb.id)),
      el('dt', { text: 'Image' }), el('dd', {}, el('bdi', { class: 'mono', text: sb.snapshot || '' })),
      el('dt', { text: 'Sealed' }), el('dd', { text: sealed ? 'Sealed: nobody can open a shell in it' : 'Not sealed' }),
      sealed && labels['0g-seal-id'] ? el('dt', { text: 'Seal id' }) : null,
      sealed && labels['0g-seal-id'] ? el('dd', {}, copyLine(labels['0g-seal-id'])) : null,
      el('dt', { text: 'Created' }), el('dd', { text: sb.createdAt ? fullLocal(sb.createdAt) : '' }),
      el('dt', { text: 'Key' }), el('dd', {}, copyLine(paysKey(S.acct.data?.key_address, S.acct.data?.key_id))))));
  return [main, detail];
}

function actionButton(sb, label, verb, busyText) {
  const busy = S.acct.busy?.[sb.id];
  const btn = el('button', { class: 'btn small', type: 'button', text: busy || label, disabled: !!busy });
  btn.addEventListener('click', () => {
    sandboxAction(sb, 'POST', `/api/sandbox/${encodeURIComponent(sb.id)}/${verb}`, undefined, busyText, btn);
  });
  return btn;
}

async function sandboxAction(sb, method, target, body, busyText, btn) {
  if (btn) { btn.disabled = true; btn.textContent = 'Confirm in your wallet…'; }
  delete sb.__error;
  S.acct.busy = S.acct.busy || {};
  try {
    const answer = await signedFetch({ method, target, body, onSigned: () => { if (btn) btn.textContent = busyText; S.acct.busy[sb.id] = busyText; render(); } });
    if (S.acct.busy) delete S.acct.busy[sb.id];
    if (answer.stale) return;
    if (answer.json && answer.json.error) {
      if (answer.json.error === 'not_found') {
        S.acct.data.sandboxes = (S.acct.data.sandboxes ?? []).filter((x) => x.id !== sb.id);
        announceLive(errorSentence({ status: answer.status, json: answer.json, address: S.address }));
      } else {
        sb.__error = errorSentence({ status: answer.status, json: answer.json, address: S.address });
        announceLive(sb.__error);
      }
      render();
      return;
    }
    if (!answer.json) {
      sb.__error = errorSentence({ status: answer.status, json: null, address: S.address });
      announceLive(sb.__error);
      render();
      return;
    }
    if (answer.status === 202) {
      if (answer.json?.state !== 'stopping') sb.__note = 'The provider has not confirmed it yet.';
      Object.assign(sb, answer.json);
    } else {
      delete sb.__note;
      Object.assign(sb, answer.json);
      announceLive(`${sb.name || sb.id}: ${sandboxState(sb).word}`);
    }
    render();
  } catch (err) {
    if (S.acct.busy) delete S.acct.busy[sb.id];
    if (isDeclined(err)) { sb.__error = 'Not signed. Nothing was changed.'; announceLive(sb.__error); }
    else { sb.__error = 'The broker cannot be reached. Check your connection and try again.'; announceLive(sb.__error); }
    render();
  }
}

const DECLINED_TEXT = 'Not signed. Nothing was changed.';
function dialogErr(btn, errLine, label, sentence, control) {
  if (control) setErr(control, errLine, sentence);
  else errLine.textContent = sentence;
  announceLive(sentence);
  btn.disabled = false;
  btn.textContent = label;
}

function deleteDialog(sb) {
  const errLine = el('div', { class: 'err', role: 'alert' });
  const close = openDialog(`Delete ${sb.name || sb.id}`,
    el('div', { class: 'fields' },
      el('p', {}, el('bdi', { text: `Delete ${sb.name || sb.id}? Its disk is deleted with it. This cannot be undone.` })),
      errLine),
    [
      el('button', { class: 'btn', type: 'button', text: 'Keep it', onclick: () => close() }),
      (() => {
        const btn = el('button', { class: 'btn danger solid', type: 'button', text: 'Delete' });
        btn.addEventListener('click', async () => {
          btn.disabled = true;
          btn.textContent = 'Confirm in your wallet…';
          errLine.textContent = '';
          try {
            const answer = await signedFetch({ method: 'DELETE', target: `/api/sandbox/${encodeURIComponent(sb.id)}`, onSigned: () => { btn.textContent = 'Deleting…'; } });
            if (answer.stale) { close(); return; }
            if (answer.json && answer.json.error) {
              const sentence = errorSentence({ status: answer.status, json: answer.json, address: S.address });
              if (answer.json.error === 'not_found') {
                S.acct.data.sandboxes = (S.acct.data.sandboxes ?? []).filter((x) => x.id !== sb.id);
                announceLive(sentence);
                close();
                render();
                return;
              }
              dialogErr(btn, errLine, 'Delete', sentence);
              return;
            }
            if (!answer.json) {
              dialogErr(btn, errLine, 'Delete', errorSentence({ status: answer.status, json: null, address: S.address }));
              return;
            }
            if (answer.status === 202) {
              sb.__note = 'The provider has not confirmed it yet.';
              Object.assign(sb, answer.json);
              announceLive(`${sb.name || sb.id}: Deleting…`);
              close();
              render();
              return;
            }
            S.acct.data.sandboxes = (S.acct.data.sandboxes ?? []).filter((x) => x.id !== sb.id);
            announceLive(`${sb.name || sb.id} is deleted.`);
            close();
            render();
          } catch (err) {
            dialogErr(btn, errLine, 'Delete', isDeclined(err) ? DECLINED_TEXT : 'The broker cannot be reached. Check your connection and try again.');
          }
        });
        return btn;
      })(),
    ]);
}

function adminView() {
  const st = S.admin;
  const gate = viewGate('admin', adminNoteView());
  const wrap = el('div', {}, el('div', { class: 'view-head' }, el('h1', { class: 'view-title', text: 'Admin' })));
  if (!st.data) {
    wrap.append(...gate);
    return wrap;
  }
  const data = st.data;
  const head = el('div', { class: 'view-head' },
    el('div', { class: 'headline' },
      el('h1', { class: 'view-title', text: 'Admin' }),
      el('span', { class: 'asof', title: fullLocal(new Date(nowBroker() * 1000)) }, `as of ${clockTime(new Date(nowBroker() * 1000))}`),
      el('button', {
        class: 'btn small', type: 'button', text: st.refreshing ? 'Refreshing…' : 'Refresh', disabled: st.refreshing,
        onclick: () => loadData('admin').catch(() => {}),
      }),
      st.notice ? el('span', { class: 'notice' }, el('bdi', { text: st.notice })) : null));
  wrap.replaceChildren(head);
  if (st.phase === 'failed' && st.data) {
    wrap.append(el('div', { class: 'msg bad' }, el('span', {}, el('bdi', { text: st.message }))));
  }
  if (data.auto_admit) {
    wrap.append(el('p', { class: 'view-note', text: 'New providers with approved code are let in automatically.' }));
  }
  const now = nowBroker();
  const pending = (data.providers ?? []).filter((p) => p.state === 'pending');
  if (pending.length) {
    wrap.append(el('p', { class: 'view-note', text: pending.length === 1 ? '1 provider waits for you' : `${pending.length} providers wait for you` }));
    for (const p of pending) wrap.append(pendingCard(p, now, data.releases ?? []));
  }
  const tableProviders = (data.providers ?? []).filter((p) => p.state !== 'pending');
  if (tableProviders.length) {
    wrap.append(el('h2', { class: 'section-title', text: 'All providers' }));
    const tbl = el('div', { class: 'tbl tbl-admin', role: 'table' },
      tableHead([
        { text: 'Provider' }, { text: 'State' }, { text: 'Code' },
        { text: 'Sandboxes', right: true }, { text: 'Checked in' }, { text: 'Reported' }, { text: 'Actions', srOnly: true },
      ]));
    for (const p of tableProviders) tbl.append(...providerRow(p, now, data.releases ?? []));
    wrap.append(tbl);
  }
  return wrap;
}

function otherAppsLine(p) {
  const apps = p.other_apps ?? [];
  const words = otherAppsWords(apps, p.checked_at);
  return apps.length
    ? el('div', { class: 'msg warn' }, el('span', {}, el('bdi', { text: words })))
    : el('div', { class: 'hint', text: words });
}

function pendingCard(p, now, releases) {
  const code = String(p.code || '');
  const firstSeen = wordsAgo(p.first_seen_at, now);
  return el('div', { class: 'card' },
    el('h2', {}, el('bdi', { text: p.app_id }), firstSeen.text ? el('span', { class: 'sub' }, ` first seen ${firstSeen.text}`) : null),
    el('p', { class: 'sub' }, linkOrText(p.url), el('span', {}, p.region ? el('span', { class: 'sub' }, ` · ${p.region} (as they say)`) : null)),
    el('dl', {},
      el('dt', { text: 'Code' }), el('dd', { text: codeLine(code, p.checked_at) }),
      el('dt', { text: 'Owner' }), el('dd', {}, copyLine(p.owner)),
      el('dt', { text: 'Prices' }), el('dd', { text: rateLine(p.rate || {}) }),
      el('dt', { text: 'Offers' }), el('dd', {}, el('bdi', { text: (p.snapshots ?? []).map((s) => s.name).join(' · ') || 'none' })),
      el('dt', { text: 'Machines' }), el('dd', {}, otherAppsLine(p))),
    el('div', { class: 'foot' },
      el('button', { class: 'btn primary', type: 'button', text: 'Let in', onclick: () => admitDialog(p) }),
      el('button', { class: 'btn', type: 'button', text: 'Refuse', onclick: () => reasonDialog('refuse', p) })));
}

function providerRow(p, now, releases) {
  const state = providerState(p);
  const isOpen = S.admin.expanded?.has(p.app_id);
  const code = String(p.code || '');
  const checkin = wordsAgo(p.last_checkin_at, now);
  const reported = wordsAgo(p.last_report_at, now);
  const admission = String(p.admission?.state ?? '');
  const actionWord = adminAction(admission);
  const action = actionWord === 'Stop'
    ? el('button', { class: 'btn small', type: 'button', text: 'Stop', onclick: () => reasonDialog('stop', p) })
    : actionWord === 'Refuse'
      ? el('button', { class: 'btn small', type: 'button', text: 'Refuse', onclick: () => reasonDialog('refuse', p) })
      : el('button', { class: 'btn small', type: 'button', text: 'Let in again', onclick: () => admitDialog(p, true) });
  const main = el('div', { class: 'row', role: 'row', 'data-row-key': p.app_id },
    el('span', { class: 'cell image-cell', role: 'cell' },
      el('button', {
        class: 'expand', type: 'button', 'aria-expanded': isOpen ? 'true' : 'false',
        'aria-label': isOpen ? `Close ${p.app_id}` : `Open ${p.app_id}`,
        onclick: () => {
          S.admin.expanded = S.admin.expanded || new Set();
          if (isOpen) S.admin.expanded.delete(p.app_id); else S.admin.expanded.add(p.app_id);
          render();
        },
      }, isOpen ? '▾' : '▸'),
      el('bdi', { text: p.app_id })),
    el('span', { class: 'cell', role: 'cell' },
      el('span', { class: `state ${state.tone}` }, el('span', { class: 'dot' }), el('bdi', { text: state.word }))),
    el('span', { class: 'cell', role: 'cell' }, el('bdi', { text: codeLine(code, p.checked_at) })),
    el('span', { class: 'cell num', role: 'cell', text: String(p.open_orders ?? 0) }),
    el('span', { class: 'cell', role: 'cell', title: checkin.title }, el('bdi', { text: checkin.text })),
    el('span', { class: 'cell', role: 'cell', title: reported.title }, el('bdi', { text: reported.text })),
    el('span', { class: 'actions', role: 'cell' }, action));
  if (!isOpen) return [main];
  return [main, providerDetail(p, now, releases)];
}

function providerDetail(p, now, releases) {
  const machines = p.running_code ?? [];
  const machineBlock = (m) => {
    const hashList = el('dl', {},
      ...Object.entries(m.images ?? {}).flatMap(([k, v]) => [el('dt', { text: k }), el('dd', {}, copyLine(v))]),
      ...Object.entries(m.files ?? {}).flatMap(([k, v]) => [el('dt', { text: `file ${k}` }), el('dd', {}, copyLine(v))]));
    return el('div', { class: 'fields' },
      el('div', {}, copyLine(m.node)),
      el('div', { class: 'hint' }, `${wordsAgo(m.at, now).text} · ${m.release || 'not on the list'}${m.result && m.result !== 'success' ? ` · ${m.result}` : ''}`),
      el('div', {}, copyLine(m.compose_hash)),
      el('details', { class: 'panel' },
        el('summary', { text: 'Images and files' }),
        hashList,
        el('button', { class: 'btn small', type: 'button', text: 'Copy as JSON', onclick: () => copyText(JSON.stringify(m)) })));
  };
  const onList = (releases ?? []).filter((r) => !r.retired).map((r) => r.name).join(', ');
  const dl = el('dl', {},
    el('dt', { text: 'Url' }), el('dd', {}, linkOrText(p.url)),
    el('dt', { text: 'Owner' }), el('dd', {}, copyLine(p.owner)),
    el('dt', { text: 'Paid to' }), el('dd', {}, el('bdi', { text: p.payout ? p.payout : 'the owner' })),
    el('dt', { text: 'Region' }), el('dd', {}, el('bdi', { text: p.region || 'none' })),
    el('dt', { text: 'Prices' }), el('dd', { text: rateLine(p.rate || {}) }),
    el('dt', { text: 'Sealed only' }), el('dd', { text: p.sealed_only ? 'This provider takes only sealed sandboxes.' : 'It takes sandboxes that are not sealed too.' }),
    el('dt', { text: 'Offers' }), el('dd', {}, el('bdi', { text: (p.snapshots ?? []).map((s) => `${s.name} · ${sizeLine({ cpu: s.cpu, mem: s.mem_gb, disk: s.disk_gb })} · ${money(s.hourly_micros)} per hour`).join(' · ') || 'none' })),
    el('dt', { text: 'First seen' }), el('dd', { text: wordsAgo(p.first_seen_at, now).text, title: wordsAgo(p.first_seen_at, now).title }),
    el('dt', { text: 'Decisions' }),
    el('dd', {}, (p.decisions ?? []).length
      ? (p.decisions ?? []).map((d) =>
        el('div', {}, el('bdi', { text: `${shortDate(d.at)} · ${shortAddr(d.by)}: ${decisionWord(d.action)}${d.reason ? ` — ${d.reason}` : ''}` })))
      : el('span', { text: 'none' })),
    el('dt', { text: 'Machines started' }),
    el('dd', {}, otherAppsLine(p), ...machines.map(machineBlock)),
  );
  if (!p.code) {
    dl.append(
      el('dt', { text: 'Code note' }), el('dd', {}, el('bdi', { text: p.code_note || '' })),
      el('dt', { text: 'Releases on the list' }), el('dd', { text: onList }));
  }
  return el('div', { class: 'detail', role: 'row' }, el('div', { class: 'cell', role: 'cell' }, dl));
}

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
const shortDate = (at) => {
  const d = new Date(Number(at) * 1000);
  return `${d.getUTCDate()} ${MONTHS[d.getUTCMonth()]}`;
};

function admitDialog(p, again = false) {
  const label = again ? 'Let in again' : 'Let in';
  const errLine = el('div', { class: 'err', role: 'alert' });
  const close = openDialog(`Let ${p.app_id} in${again ? ' again' : ''}`,
    el('div', { class: 'fields' },
      el('p', {}, el('bdi', { text: `Let ${p.app_id} in${again ? ' again' : ''}? It gets orders from now on, as long as its code is approved. If its owner changes, it waits for you again.` })),
      errLine),
    [
      el('button', { class: 'btn', type: 'button', text: 'Cancel', onclick: () => close() }),
      (() => {
        const btn = el('button', { class: 'btn primary', type: 'button', text: label });
        btn.addEventListener('click', async () => {
          btn.disabled = true;
          btn.textContent = 'Confirm in your wallet…';
          errLine.textContent = '';
          try {
            const answer = await signedFetch({
              method: 'POST', target: `/v1/admin/providers/${encodeURIComponent(p.app_id)}/admit`,
              body: { owner: p.owner }, onSigned: () => { btn.textContent = 'Letting in…' },
            });
            if (answer.stale) { close(); return; }
            if (answer.json && !answer.json.error) {
              close();
              takeProviderAnswer(answer, p);
              return;
            }
            dialogErr(btn, errLine, label, answer.json ? errorSentence({ status: answer.status, json: answer.json, address: S.address }) : 'The broker cannot be reached. Check your connection and try again.');
          } catch (err) {
            dialogErr(btn, errLine, label, isDeclined(err) ? DECLINED_TEXT : 'The broker cannot be reached. Check your connection and try again.');
          }
        });
        return btn;
      })(),
    ]);
}

function reasonDialog(kind, p) {
  const label = kind === 'stop' ? 'Stop' : 'Refuse';
  const input = el('textarea', { id: 'dlg-reason', rows: '2', maxlength: '200' });
  const errLine = el('div', { class: 'err', role: 'alert', id: 'dlg-reason-err' });
  const count = (p.open_orders ?? 0);
  const sentence = kind === 'stop'
    ? `Stop ${p.app_id}? It gets no new orders from now on.${count ? ` The ${count} sandbox${count === 1 ? '' : 'es'} there go${count === 1 ? 'es' : ''} on and ${count === 1 ? 'is' : 'are'} billed. ` : ' '}The provider sees your reason.`
    : `Refuse ${p.app_id}? It gets no orders from now on. The provider sees your reason.`;
  const close = openDialog(`${label} ${p.app_id}`,
    el('div', { class: 'fields' },
      el('p', {}, el('bdi', { text: sentence })),
      fieldBlock('Reason', input, errLine, '1 to 200 characters, needed'),
    ),
    [
      el('button', { class: 'btn', type: 'button', text: 'Cancel', onclick: () => close() }),
      (() => {
        const btn = el('button', { class: `btn${kind === 'stop' ? ' danger solid' : ''}`, type: 'button', text: label });
        btn.addEventListener('click', async () => {
          setErr(input, errLine, '');
          const reason = input.value.trim();
          if (reason.length < 1 || reason.length > 200) {
            setErr(input, errLine, 'The reason is needed, 1 to 200 characters.');
            return;
          }
          btn.disabled = true;
          btn.textContent = 'Confirm in your wallet…';
          try {
            const answer = await signedFetch({
              method: 'POST', target: `/v1/admin/providers/${encodeURIComponent(p.app_id)}/stop`,
              body: { reason }, onSigned: () => { btn.textContent = label === 'Stop' ? 'Stopping…' : 'Refusing…'; },
            });
            if (answer.stale) { close(); return; }
            if (answer.json && !answer.json.error) {
              close();
              takeProviderAnswer(answer, p);
              return;
            }
            dialogErr(btn, errLine, label, answer.json ? errorSentence({ status: answer.status, json: answer.json, address: S.address }) : 'The broker cannot be reached. Check your connection and try again.', input);
          } catch (err) {
            dialogErr(btn, errLine, label, isDeclined(err) ? DECLINED_TEXT : 'The broker cannot be reached. Check your connection and try again.', input);
          }
        });
        return btn;
      })(),
    ]);
  return close;
}

function takeProviderAnswer(answer, p) {
  if (answer.json && !answer.json.error) {
    const list = S.admin.data?.providers ?? [];
    const i = list.findIndex((x) => x.app_id === p.app_id);
    if (i >= 0) list.splice(i, 1, answer.json);
    else list.unshift(answer.json);
    S.admin.data.providers = list;
    announceLive(`${answer.json.app_id}: ${providerState(answer.json).word}`);
  } else {
    const sentence = errorSentence({ status: answer.status, json: answer.json, address: S.address });
    announceLive(sentence);
  }
  render();
}

async function openCreateDialog(offer) {
  if (!S.address) {
    S.pendingOffer = offer ?? null;
    location.hash = '#sandboxes';
    render();
    return;
  }
  if (S.offers.phase === 'failed') {
    const retry = el('button', { class: 'btn primary', type: 'button', text: 'Try again' });
    const close = openDialog('New sandbox',
      el('div', { class: 'fields' }, el('p', {}, el('bdi', { text: 'The offers could not be loaded.' }))),
      [
        el('button', { class: 'btn', type: 'button', text: 'Cancel', onclick: () => close() }),
        retry,
      ]);
    retry.addEventListener('click', async () => {
      retry.disabled = true;
      retry.textContent = 'Loading…';
      await loadOffers();
      close();
      openCreateDialog(offer);
    });
    return;
  }
  if (S.offers.phase === 'loading') {
    await loadOffers();
    if (S.offers.phase !== 'loaded') return openCreateDialog(offer);
  }
  if (S.offers.phase === 'loaded' && Date.now() - (S.offers.loadedAt ?? 0) > 60000) loadOffers(true);
  const rows = S.offers.rows;
  const images = imagesOf(rows);
  const D = {
    image: offer ? offer.snapshot : '',
    mode: offer ? 'this' : 'cheapest',
    name: '',
    sealed: offer ? offer.sealedOnly : false,
    price: '',
    priceDirty: false,
    ports: '',
    env: '',
  };
  const chosenOffer = () => (offer && D.image === offer.snapshot ? offer : null);

  let close = null;
  let dialogClosed = false;
  const errorLine = el('div', { class: 'err', role: 'alert' });
  const imageSel = el('select', { id: 'dlg-image', 'aria-label': 'Image' });
  const sizeLineEl = el('span', { class: 'hint' });
  const providerChoices = el('div', { class: 'choices', role: 'radiogroup', 'aria-label': 'Provider' });
  const nameInput = el('input', { type: 'text', id: 'dlg-name', placeholder: 'optional' });
  const sealedCheck = el('input', { type: 'checkbox', id: 'dlg-sealed', 'aria-describedby': 'dlg-sealed-hint dlg-sealed-err' });
  const sealedHint = el('span', { class: 'hint', id: 'dlg-sealed-hint', text: 'Nobody can open a shell in a sealed sandbox, neither you nor the provider.' });
  const priceInput = el('input', { type: 'text', id: 'dlg-price', 'aria-label': 'Pay at most, in dollars per hour' });
  const portsInput = el('input', { type: 'text', id: 'dlg-ports', placeholder: '8080, 3000' });
  const envInput = el('textarea', { id: 'dlg-env', rows: '3', placeholder: 'KEY=value, one a line' });
  const imageErr = el('div', { class: 'err' });
  const priceErr = el('div', { class: 'err' });
  const portsErr = el('div', { class: 'err' });
  const sealedErr = el('div', { class: 'err', id: 'dlg-sealed-err' });
  const envErr = el('div', { class: 'err', id: 'dlg-env-err' });
  const footArea = el('div', {});
  sizeLineEl.id = 'dlg-image-hint';
  imageErr.id = 'dlg-image-err';
  imageSel.setAttribute('aria-describedby', 'dlg-image-hint dlg-image-err');
  priceErr.id = 'dlg-price-err';
  priceInput.setAttribute('aria-describedby', 'dlg-price-hint dlg-price-err');

  const cheapestFits = () => cheapestThatTakes(rows, D.image, D.sealed);
  const defaultPrice = () => {
    const p = D.mode === 'this' && chosenOffer() ? chosenOffer().hourly : cheapestFits()?.hourly;
    if (p === undefined || p === null) return '';
    return String(p / 1e6);
  };
  const syncProvider = () => {
    const thisOne = chosenOffer();
    if (!thisOne && D.mode === 'this') D.mode = 'cheapest';
    providerChoices.replaceChildren();
    const make = (value, label) => {
      const id = `dlg-provider-${value}`;
      const radio = el('input', { type: 'radio', id, name: 'dlg-provider', value });
      radio.checked = D.mode === value;
      radio.addEventListener('change', () => {
        D.mode = value;
        if (!D.priceDirty) D.price = defaultPrice(), priceInput.value = D.price;
        syncProvider();
      });
      return el('label', { class: 'choice', for: id }, radio, el('span', {}, el('bdi', { text: label })));
    };
    if (thisOne) {
      providerChoices.append(make('this', `${thisOne.appId}${thisOne.region ? ` · ${thisOne.region}` : ''} · ${money(thisOne.hourly)} per hour`));
    }
    providerChoices.append(make('cheapest', D.image ? `the cheapest that has this image (${money(cheapestFits()?.hourly ?? 0)} per hour)` : 'the cheapest that has this image'));
    const named = D.mode === 'this' ? thisOne : null;
    const withImage = rows.filter((r) => r.snapshot === D.image);
    const locked = sealedIsLocked(named, withImage);
    sealedCheck.disabled = locked;
    sealedCheck.checked = locked || D.sealed;
    if (locked) { D.sealed = true; }
    sealedHint.textContent = locked
      ? (named ? 'This provider takes only sealed sandboxes.' : 'Everybody who has this image takes only sealed sandboxes.')
      : 'Nobody can open a shell in a sealed sandbox, neither you nor the provider.';
  };
  imageSel.append(el('option', { value: '', text: 'Choose an image', disabled: true }));
  for (const image of images) imageSel.append(el('option', { value: image, text: image }));
  imageSel.value = D.image;
  imageSel.addEventListener('change', () => {
    D.image = imageSel.value;
    const c = cheapestFits();
    sizeLineEl.textContent = c ? sizeLine(c) : 'no provider has this image';
    syncProvider();
    if (!D.priceDirty) { D.price = defaultPrice(); priceInput.value = D.price; }
  });
  if (D.image) {
    const c = cheapestFits();
    sizeLineEl.textContent = c ? sizeLine(c) : '';
  }
  nameInput.addEventListener('input', () => { D.name = nameInput.value; });
  sealedCheck.addEventListener('change', () => {
    D.sealed = sealedCheck.checked;
    syncProvider();
    if (!D.priceDirty) { D.price = defaultPrice(); priceInput.value = D.price; }
  });
  priceInput.addEventListener('input', () => { D.price = priceInput.value; D.priceDirty = true; });
  portsInput.addEventListener('input', () => { D.ports = portsInput.value; });
  envInput.addEventListener('input', () => { D.env = envInput.value; });
  D.price = defaultPrice();
  priceInput.value = D.price;
  syncProvider();

  const fields = el('div', { class: 'fields' },
    fieldBlock('Image', el('div', { class: 'field-row' }, imageSel, sizeLineEl), imageErr),
    fieldBlock('Provider', providerChoices),
    fieldBlock('Name', nameInput),
    el('div', { class: 'field' },
      el('label', { class: 'check', for: 'dlg-sealed' }, sealedCheck, 'Sealed', el('br'), sealedHint),
      sealedErr),
    fieldBlock('Pay at most', el('span', {}, priceInput, el('span', { class: 'hint', id: 'dlg-price-hint', text: ' dollars per hour' })), priceErr),
    el('details', { class: 'panel' },
      el('summary', { text: 'Ports and environment' }),
      el('div', { class: 'fields' },
        fieldBlock('Open to everyone', portsInput, portsErr, 'up to 16 ports; empty: none'),
        fieldBlock('Environment', envInput, envErr))),
    errorLine,
    footArea);

  const cancelButton = el('button', { class: 'btn', type: 'button', text: 'Cancel', onclick: () => close() });
  const createButton = el('button', { class: 'btn primary', type: 'button', text: 'Create' });
  createButton.addEventListener('click', async () => {
    setErr(imageSel, imageErr, '');
    setErr(priceInput, priceErr, '');
    setErr(portsInput, portsErr, '');
    setErr(sealedCheck, sealedErr, '');
    setErr(envInput, envErr, '');
    errorLine.textContent = '';
    const check = dialogCheck({ image: D.image, priceText: D.price, sealed: D.sealed, portsText: D.ports, envText: D.env });
    if (Object.keys(check.errors).length) {
      setErr(imageSel, imageErr, check.errors.image || '');
      setErr(priceInput, priceErr, check.errors.price || '');
      setErr(portsInput, portsErr, check.errors.ports || '');
      setErr(sealedCheck, sealedErr, check.errors.sealed || '');
      setErr(envInput, envErr, check.errors.env || '');
      return;
    }
    const providerAppId = D.mode === 'this' && chosenOffer() ? chosenOffer().appId : '';
    const body = dialogBody({
      image: D.image,
      priceMicros: check.priceMicros,
      name: D.name,
      sealed: D.sealed,
      providerAppId,
      ports: check.ports,
      env: check.env,
    });
    createButton.disabled = true;
    cancelButton.disabled = true;
    createButton.textContent = 'Confirm in your wallet…';
    try {
      const entry = {
        id: randNonce(),
        name: D.name || 'New sandbox',
        size: sizeLine(cheapestFits() ?? {}),
        price: money(check.priceMicros),
        error: null,
      };
      const dropEntry = () => { S.acct.creating = (S.acct.creating ?? []).filter((e) => e !== entry); };
      const answer = await signedFetch({
        method: 'POST', target: '/api/sandbox', body,
        onSigned: () => {
          S.acct.creating = [...(S.acct.creating ?? []), entry];
          createButton.textContent = 'Creating…';
          sentPanel();
        },
      });
      if (answer.stale) { dropEntry(); return; }
      if (answer.json && answer.json.error) {
        const sentence = errorSentence({ status: answer.status, json: answer.json, address: S.address });
        announceLive(sentence);
        if (!dialogClosed) {
          dropEntry();
          errorLine.textContent = sentence;
          createButton.disabled = false;
          cancelButton.disabled = false;
          createButton.textContent = 'Create';
        } else {
          entry.error = sentence;
          render();
        }
        return;
      }
      if (!answer.json) {
        const sentence = errorSentence({ status: answer.status, json: null, address: S.address });
        announceLive(sentence);
        if (!dialogClosed) {
          dropEntry();
          errorLine.textContent = sentence;
          createButton.disabled = false;
          cancelButton.disabled = false;
          createButton.textContent = 'Create';
        } else {
          entry.error = sentence;
          render();
        }
        return;
      }
      dropEntry();
      if (S.acct.data) {
        S.acct.data.sandboxes = [answer.json, ...(S.acct.data.sandboxes ?? [])];
      }
      announceLive(`${answer.json.name || answer.json.id} is running.`);
      if (!dialogClosed) donePanel(answer.json);
      render();
    } catch (err) {
      const sentence = isDeclined(err) ? DECLINED_TEXT : 'The broker cannot be reached. Check your connection and try again.';
      announceLive(sentence);
      if (!dialogClosed) {
        errorLine.textContent = sentence;
        createButton.disabled = false;
        cancelButton.disabled = false;
        createButton.textContent = 'Create';
      }
      render();
    }
  });

  const sentPanel = () => {
    footArea.replaceChildren(el('p', { class: 'hint', text: 'Creating… this can take up to three minutes.' }));
    cancelButton.textContent = 'Hide';
    cancelButton.disabled = false;
    cancelButton.onclick = () => { close(); render(); };
  };
  const donePanel = (sandbox) => {
    fields.replaceChildren(
      el('p', {}, el('bdi', { text: `${sandbox.name || sandbox.id} is running.` })),
      el('div', { class: 'fields' },
        ...Object.entries(sandbox.preview_urls || {}).map(([port, url]) =>
          el('div', { class: 'field-row' },
            el('span', { class: 'hint', text: `Port ${port}:` }),
            linkOrText(url)))));
    footArea.replaceChildren();
    cancelButton.replaceWith(el('button', { class: 'btn primary', type: 'button', text: 'Done', onclick: () => { close(); } }));
    createButton.remove();
  };

  const baseClose = openDialog('New sandbox', fields, [cancelButton, createButton]);
  close = () => { dialogClosed = true; baseClose(); };
}

let fieldSeq = 0;
function setErr(control, err, text) {
  err.textContent = text;
  if (text) control.setAttribute('aria-invalid', 'true');
  else control.removeAttribute('aria-invalid');
}

function fieldBlock(label, control, err, hint) {
  const field = el('div', { class: 'field' });
  const hintEl = hint ? el('div', { class: 'hint', text: hint }) : null;
  if (control instanceof HTMLElement && /^(INPUT|SELECT|TEXTAREA)$/.test(control.tagName)) {
    if (!control.id) control.id = `fld-${++fieldSeq}`;
    const descs = [hintEl, err].filter(Boolean);
    for (const [k, d] of descs.entries()) if (!d.id) d.id = `${control.id}-d${k}`;
    if (descs.length) control.setAttribute('aria-describedby', descs.map((d) => d.id).join(' '));
    field.append(...[el('label', { for: control.id, text: label }), control, hintEl, err].filter(Boolean));
  } else {
    field.append(...[el('label', { text: label }), control, hintEl, err].filter(Boolean));
  }
  return field;
}

const VIEWS = { offers: offersView, sandboxes: sandboxesView, admin: adminView };

function currentHash() {
  const name = (location.hash || '#offers').slice(1) || 'offers';
  return VIEWS[name] ? name : 'offers';
}

function focusFootprint(el) {
  if (!el || el === document.body || !el.isConnected || !VIEW_ID.contains(el)) return null;
  const row = el.closest('[data-row-key]');
  const idx = row ? [...row.querySelectorAll('button, input, select, textarea')].indexOf(el) : -1;
  return {
    rowKey: row ? row.getAttribute('data-row-key') : null,
    tag: el.tagName,
    name: el.getAttribute('aria-label') || el.textContent.trim(),
    idx,
  };
}

function nameOf(n) { return n.getAttribute('aria-label') || n.textContent.trim(); }

// A button is disabled while its action runs, and a disabled button gives the focus away. This is where it was.
let lastFocus = null;
document.addEventListener('focusin', (event) => { lastFocus = focusFootprint(event.target); });
document.addEventListener('pointerdown', (event) => { if (!event.target.closest('button, input, select, textarea, a')) lastFocus = null; });

function restoreFocus(f) {
  if (!f) return;
  const row = f.rowKey ? VIEW_ID.querySelector(`[data-row-key="${CSS.escape(f.rowKey)}"]`) : null;
  if (row) {
    const list = [...row.querySelectorAll('button, input, select, textarea')];
    const same = list.find((n) => n.tagName === f.tag && nameOf(n) === f.name && !n.disabled)
      ?? (f.idx >= 0 && list[f.idx] && list[f.idx].tagName === f.tag && !list[f.idx].disabled ? list[f.idx] : null);
    if (same) { same.focus({ preventScroll: true }); return; }
    row.setAttribute('tabindex', '-1');
    row.focus({ preventScroll: true });
    return;
  }
  const loose = [...VIEW_ID.querySelectorAll('button, input, select, textarea')].find((n) => n.tagName === f.tag && nameOf(n) === f.name && !n.disabled);
  if (loose) loose.focus({ preventScroll: true });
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
  const active = document.activeElement;
  const footprint = focusFootprint(active) ?? (!active || active === document.body ? lastFocus : null);
  walletArea();
  VIEW_ID.replaceChildren();
  VIEW_ID.append(VIEWS[name]());
  restoreFocus(footprint);
  if (name === 'offers' && S.offers.phase === 'loaded' && !S.offers.pending && Date.now() - (S.offers.loadedAt ?? 0) > 60000) loadOffers(true);
}

window.addEventListener('hashchange', () => { closeMenus(); render(); });
window.addEventListener('eip6963:announceProvider', (event) => {
  const { info, provider } = event.detail || {};
  if (info && provider) S.providers.set(info.uuid, { info, provider });
  render();
});
window.addEventListener('beforeunload', (event) => {
  if ((S.acct.creating ?? []).some((e) => !e.error)) { event.preventDefault(); event.returnValue = ''; }
});

async function init() {
  window.dispatchEvent(new Event('eip6963:requestProvider'));
  setTimeout(() => { S.providersHadAnnounced = true; walletArea(); render(); }, 120);
  await ensureInfo().catch(() => {});
  render();
  const stored = S.address ? null : storedWallet();
  if (stored) {
    try {
      const accounts = await stored.provider.request({ method: 'eth_accounts' });
      if (!S.address && accounts && accounts[0]) {
        S.wallet = stored;
        watchWallet(stored);
        S.address = String(accounts[0]).toLowerCase();
        resetUserData();
        render();
        startPoll();
      }
    } catch {}
  }
  await loadOffers();
}

init();
