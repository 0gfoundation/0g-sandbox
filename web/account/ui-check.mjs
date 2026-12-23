import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { execFileSync } from 'node:child_process';

const here = path.dirname(fileURLToPath(import.meta.url));
const files = ['index.html', 'account.js', 'lib.js', 'account.css'];
const problems = [];
const read = (f) => fs.readFileSync(path.join(here, f), 'utf8');

const bytes = files.reduce((n, f) => n + fs.statSync(path.join(here, f)).size, 0);
if (bytes > 90 * 1024) problems.push(`the four files are ${bytes} bytes, over the budget of 92160`);

const index = read('index.html');
if (/<style|\sstyle=|\son[a-z]+=|<script(?![^>]*src)/i.test(index)) problems.push('index.html has inline script or style');
const served = { '/static/logo.svg': '../logo.svg', '/static/account.js': 'account.js', '/static/lib.js': 'lib.js', '/static/account.css': 'account.css' };
for (const m of index.match(/(?:src|href|action)\s*=\s*"([^"#]*)"/g) ?? []) {
  const target = m.replace(/^[^"]*"/, '').replace(/"$/, '');
  if (target === '') continue;
  const file = served[target];
  if (!file || !fs.existsSync(path.join(here, file))) problems.push(`index.html points at ${target}, which the broker does not serve`);
}

for (const f of ['account.js', 'lib.js']) {
  const text = read(f);
  if (/\/\*|(^|\s)\/\/(?!!)/m.test(text)) problems.push(`${f} has comments`);
  if (/innerHTML|insertAdjacentHTML|document\.write/.test(text)) problems.push(`${f} writes html`);
  if (/javascript:/.test(text)) problems.push(`${f} has a javascript: url`);
  try {
    execFileSync(process.execPath, ['--check', path.join(here, f)]);
  } catch {
    problems.push(`${f} does not parse`);
  }
}

const css = read('account.css');
if (/url\(/i.test(css)) problems.push('account.css loads something from another host');
if (!/prefers-reduced-motion/.test(css)) problems.push('account.css ignores reduced motion');

const screenCode = read('account.js');
const stores = [...screenCode.matchAll(/localStorage\.(setItem|getItem|removeItem)\(([^)]*)\)/g)].map((m) => `${m[1]} ${m[2]}`);
const writes = stores.filter((s) => s.startsWith('setItem'));
if (writes.some((w) => !/^setItem 'walletId'/.test(w))) problems.push(`account.js persists more than the chosen wallet's id: ${writes.join(', ')}`);
if (/sessionStorage\.|document\.cookie|indexedDB/.test(screenCode)) problems.push('account.js stores something outside localStorage of the wallet id');

const dashboard = fs.readFileSync(path.join(here, '../dashboard.html'), 'utf8');
const dashRoot = dashboard.match(/:root\{([^}]*)\}/)?.[1] ?? '';
const ourRoot = read('account.css').match(/:root\{([^}]*)\}/)?.[1] ?? '';
const allowed = new Set(['--sans', '--mono', '--pd']);
const flat = (text) => text.replace(/\s+/g, '');
for (const m of dashRoot.matchAll(/(--[a-z0-9-]+):\s*([^;]+);/g)) {
  const [, name, value] = m;
  if (allowed.has(name)) continue;
  if (!flat(ourRoot).includes(flat(`${name}:${value}`))) problems.push(`account.css does not carry the dashboard token ${name} by value`);
}
if (/SSH|coming later|not yet offered by the broker/i.test(read('account.js'))) problems.push('account.js mentions SSH or a left placeholder');

try {
  await import(pathToFileURL(path.join(here, 'lib.js')).href);
} catch (err) {
  problems.push(`lib.js cannot be imported: ${err.message}`);
}

console.log(problems.length ? `ui-check: ${problems.length} problem(s)\n  ${problems.join('\n  ')}` : 'ui-check: the page files pass');
process.exit(problems.length ? 1 : 0);
