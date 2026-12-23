// Walks the whole page in Chromium, takes screenshots and checks the basics.
//
//   node test/ui.mjs
//
// It needs Go, yt-dlp, FFmpeg, python3 and a Playwright install with Chromium.
// Screenshots go to $BOBBIN_UI_OUT (default: a folder in the system temp folder).
// Set AXE_PATH to an axe.min.js to add an accessibility check.
import { spawn, execFileSync } from 'node:child_process';
import { mkdirSync, readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const { chromium } = createRequire(import.meta.url)('playwright');
const root = join(dirname(fileURLToPath(import.meta.url)), '..');
const out = process.env.BOBBIN_UI_OUT || join(tmpdir(), 'bobbin-ui');
mkdirSync(out, { recursive: true });

const failures = [];
const check = (ok, what) => {
  if (!ok) failures.push(what);
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const browser = await chromium.launch();

// A drawn stand-in for a video still, so no one else's picture is used.
const picture = join(out, 'picture.jpg');
{
  const page = await browser.newPage({ viewport: { width: 1280, height: 720 } });
  let squares = '';
  for (let c = 0; c < 32; c++) {
    const h = Math.round(3 + 2.4 * Math.sin(c / 2.6) + 1.6 * Math.cos(c / 1.3));
    for (let r = -h; r <= h; r++) {
      const shade = Math.abs(r) > h * 0.6 ? '#8FC018' : (c * 5 + r * 3) % 7 === 0 ? '#D8FC76' : '#BDF52D';
      squares += `<rect x="${c * 40 + 4}" y="${360 + r * 40 - 18}" width="34" height="34" fill="${shade}"/>`;
    }
  }
  await page.setContent(`<body style="margin:0;background:#20282a"><svg width="1280" height="720">${squares}</svg>`);
  await page.screenshot({ path: picture, type: 'jpeg', quality: 85 });
  await page.close();
}

const binary = join(out, 'bobbin.test');
execFileSync('go', ['test', '-c', '-o', binary, '.'], { cwd: root, stdio: 'inherit' });

const servers = [];
async function serve(port, env) {
  const child = spawn(binary, ['-test.run', '^TestUIServer$', '-test.timeout', '0'], {
    cwd: root,
    env: { ...process.env, BOBBIN_UI_ADDR: `127.0.0.1:${port}`, BOBBIN_UI_PICTURE: picture, BOBBIN_SHIM_RATE: '900K', ...env },
    stdio: ['ignore', 'inherit', 'inherit'],
  });
  servers.push(child);
  const base = `http://127.0.0.1:${port}`;
  for (let i = 0; i < 300; i++) {
    if (await fetch(base + '/healthz').then((r) => r.ok, () => false)) return { base, child };
    await sleep(100);
  }
  throw new Error('the test server did not start');
}

const link = (id) => `https://youtu.be/${id}`;
const axe = process.env.AXE_PATH ? readFileSync(process.env.AXE_PATH, 'utf8') : '';

async function open(base, width, scheme, extra = {}, until = '') {
  const context = await browser.newContext({
    viewport: { width, height: width < 700 ? 780 : 800 },
    colorScheme: scheme,
    acceptDownloads: true,
    ...extra,
  });
  const page = await context.newPage();
  const problems = [];
  page.on('pageerror', (e) => problems.push(String(e)));
  page.on('console', (m) => {
    // Chromium logs every 4xx answer; those are how errors reach the page.
    if (m.type() === 'error' && !/status of 4\d\d|status of 502|status of 503/.test(m.text())) problems.push(m.text());
  });
  page.on('request', (r) => {
    if (!r.url().startsWith(base) && !r.url().startsWith('data:')) problems.push('left this computer: ' + r.url());
  });
  await page.goto(base);
  if (until) await page.waitForSelector(until);
  else await page.waitForFunction(() => !document.querySelector('#url').disabled || document.querySelector('#setup .notice'));
  await page.evaluate(() => document.fonts.ready);
  return { context, page, problems };
}

async function inspect(page, name, { shot = true } = {}) {
  await sleep(250);
  if (shot) await page.screenshot({ path: join(out, name + '.png'), fullPage: true });
  const sizes = await page.evaluate(() => ({ scroll: document.documentElement.scrollWidth, width: document.documentElement.clientWidth }));
  check(sizes.scroll <= sizes.width, `${name}: scrolls sideways (${sizes.scroll} > ${sizes.width})`);
  const small = await page.evaluate(() =>
    [...document.querySelectorAll('a, button, input, summary')]
      .filter((e) => !e.matches('.skip') && e.checkVisibility())
      .map((e) => [e, (e.type === 'radio' || e.type === 'checkbox' ? e.closest('label') : e).getBoundingClientRect()])
      .filter(([, r]) => r.width < 43.5 || r.height < 43.5)
      .map(([e, r]) => `${e.tagName} ${e.id || e.textContent.trim()} ${Math.round(r.width)}x${Math.round(r.height)}`),
  );
  check(!small.length, `${name}: small targets ${small.join('; ')}`);
  if (axe) {
    await page.evaluate(axe);
    const found = await page.evaluate(async () => (await window.axe.run()).violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(', ')}`));
    check(!found.length, `${name}: axe ${found.join(' | ')}`);
  }
}

const top = (page, selector) => page.evaluate((s) => document.querySelector(s).getBoundingClientRect().top + scrollY, selector);

const main = await serve(8765, {});

// Every width gets a server of its own, so that they can run side by side.
await Promise.all([320, 390, 768, 1280].map(async (width, i) => {
  const main = await serve(8771 + i, {});
  for (const scheme of ['light', 'dark']) {
    const tag = `${width}-${scheme}`;
    console.log('screens', tag);
    const { context, page, problems } = await open(main.base, width, scheme);
    await inspect(page, `1-start-${tag}`);

    // Slow the look-up answer down to see the waiting state and measure what moves.
    await page.route('**/api/lookup', async (route) => {
      await sleep(900);
      await route.continue();
    });
    await page.fill('#url', link('slowplain00'));
    await page.press('#url', 'Enter');
    await page.waitForSelector('.preview.loading');
    await inspect(page, `2-looking-${tag}`);
    const before = { thumb: await top(page, '.thumb'), side: await top(page, '.side') };
    await page.waitForSelector('#options:not([hidden])');
    await page.waitForFunction(() => document.querySelector('#thumb').complete && document.querySelector('#thumb').naturalWidth > 0);
    const after = { thumb: await top(page, '.thumb'), side: await top(page, '.side') };
    check(before.thumb === after.thumb, `${tag}: the preview moved by ${after.thumb - before.thumb}px`);
    check(Math.abs(before.side - after.side) <= 1, `${tag}: the panel moved by ${after.side - before.side}px`);
    await inspect(page, `3-choose-${tag}`);

    check(await page.isVisible('#terms'), `${tag}: the words about permission are missing`);
    await page.click('#download');
    await page.waitForFunction(() => parseInt(document.querySelector('#percent').textContent) >= 30, null, { timeout: 40000 });
    await inspect(page, `4-progress-${tag}`);
    await page.waitForSelector('#save:not([hidden])', { timeout: 40000 });
    await inspect(page, `5-done-${tag}`);

    check(!problems.length, `${tag}: ${problems.join('; ')}`);
    await context.close();
  }
}));

await Promise.all([[320, 'light'], [1280, 'dark'], [390, 'dark'], [768, 'light']].map(async ([width, scheme], i) => {
  const main = { base: `http://127.0.0.1:${8771 + i}` };
  const tag = `${width}-${scheme}`;
  console.log('errors and MP3', tag);
  const { context, page, problems } = await open(main.base, width, scheme);
  await page.fill('#url', 'https://vimeo.com/1234');
  await page.press('#url', 'Enter');
  await page.waitForSelector('#find-problem h2');
  check((await page.textContent('#find-problem h2')) === 'Bobbin only works with YouTube links.', `${tag}: other site sentence`);
  await page.fill('#url', link('private0000'));
  await page.press('#url', 'Enter');
  await page.waitForFunction(() => document.querySelector('#find-problem h2')?.textContent === 'This video is private.');
  await page.click('#find-problem summary');
  await inspect(page, `6-error-${tag}`);

  await page.fill('#url', link('dlforbidden') + '?list=PL1');
  await page.press('#url', 'Enter');
  await page.waitForSelector('#options:not([hidden])');
  check((await page.textContent('#url-note')).includes('playlist'), `${tag}: no playlist note`);
  check((await page.textContent('#title')).includes('日本語'), `${tag}: title`);
  await page.click('#download');
  await page.waitForSelector('#job-problem h2');
  check((await page.textContent('#job-problem h2')) === 'YouTube refused to send the video.', `${tag}: job error sentence`);
  await inspect(page, `7-job-error-${tag}`);

  await page.fill('#url', link('longtitle00'));
  await page.press('#url', 'Enter');
  await page.waitForSelector('#options:not([hidden])');
  await page.check('input[value="mp3"]', { force: true });
  await inspect(page, `8-mp3-long-title-${tag}`);
  await page.click('#download');
  await page.waitForSelector('#save:not([hidden])');
  await inspect(page, `9-mp3-done-${tag}`);
  await page.click('#delete');
  await page.waitForSelector('#options:not([hidden])');
  check(!(await page.url()).includes('#job'), `${tag}: hash left after delete`);
  check(!problems.length, `${tag}: ${problems.join('; ')}`);
  await context.close();
}));

console.log('keyboard only');
{
  const { context, page, problems } = await open(main.base, 1280, 'light');
  const focused = () =>
    page.evaluate(() => {
      const e = document.activeElement;
      return e.id || (e.name ? e.name + '=' + e.value : e.className || e.tagName);
    });
  const order = [];
  const tab = async () => {
    await page.keyboard.press('Tab');
    order.push(await focused());
    return order.at(-1);
  };
  const ring = () => page.evaluate(() => {
    const e = document.activeElement;
    const shown = e.type === 'radio' ? e.nextElementSibling : e;
    return getComputedStyle(shown).outlineStyle !== 'none';
  });
  for (let i = 0; i < 10 && (await tab()) !== 'url'; i++) check(await ring(), 'no focus ring on ' + order.at(-1));
  await page.keyboard.type(link('slowplain00'));
  await page.keyboard.press('Enter');
  await page.waitForSelector('#options:not([hidden])');
  check((await tab()) === 'find-button', 'tab after the link box: ' + order.at(-1));
  check((await tab()) === 'format=mp4', 'then the format: ' + order.at(-1));
  await page.keyboard.press('ArrowRight');
  check((await focused()) === 'format=mp3', 'arrows choose the format');
  await page.keyboard.press('ArrowLeft');
  check((await tab()).startsWith('quality='), 'then the quality: ' + order.at(-1));
  check(await ring(), 'no focus ring on the quality');
  await inspect(page, 'k-quality-focus');
  check((await tab()) === 'download', 'then Download: ' + order.at(-1));
  await page.keyboard.press('Enter');
  await page.waitForSelector('#cancel:not([hidden])');
  check((await focused()) === 'cancel', 'focus moves to Cancel: ' + (await focused()));
  await page.waitForFunction(() => parseInt(document.querySelector('#percent').textContent) >= 10);

  // A reload picks the job up again from the address.
  await page.reload();
  await page.waitForFunction(() => parseInt(document.querySelector('#percent').textContent) >= 10);
  check(await page.isDisabled('#url'), 'the link box is locked while downloading');
  check((await page.textContent('#title')) === 'How to turn a bobbin on a small lathe', 'title after reload');

  // So does a connection that drops.
  await context.setOffline(true);
  await page.evaluate(() => dispatchEvent(new Event('offline')));
  await context.setOffline(false);

  await page.focus('#cancel');
  await page.keyboard.press('Enter');
  await page.waitForSelector('#options:not([hidden])');
  check((await focused()) === 'download', 'focus after cancel: ' + (await focused()));
  await page.keyboard.press('Enter');
  await page.waitForSelector('#save:not([hidden])', { timeout: 40000 });
  check((await focused()) === 'save', 'focus moves to Save: ' + (await focused()));
  const [download] = await Promise.all([page.waitForEvent('download'), page.keyboard.press('Enter')]);
  check(download.suggestedFilename() === 'How to turn a bobbin on a small lathe (720p).mp4', 'file name: ' + download.suggestedFilename());
  await page.waitForFunction(() => document.querySelector('#rate').textContent.startsWith('Bobbin deletes its copy'));
  await inspect(page, 'k-saved');
  check(!problems.length, 'keyboard: ' + problems.join('; '));
  console.log('tab order:', order.join(', '));
  await context.close();
}

console.log('reduced motion and a second tab in the queue');
{
  const { context, page } = await open(main.base, 390, 'light', { reducedMotion: 'reduce' });
  await page.route('**/api/lookup', async (route) => {
    await sleep(600);
    await route.continue();
  });
  await page.fill('#url', link('slowplain00'));
  await page.press('#url', 'Enter');
  await page.waitForSelector('.field.waiting');
  check((await page.$eval('.field i', (e) => getComputedStyle(e).animationName)) === 'none', 'motion not reduced');
  // Two downloads fill both places; a third has to wait.
  await page.waitForSelector('#options:not([hidden])');
  const ids = [];
  for (let i = 0; i < 2; i++) {
    const r = await page.evaluate(async () => (await fetch('/api/jobs', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ url: 'https://youtu.be/slowvideo00', format: 'mp4', quality: '720' }) })).json());
    ids.push(r.id);
  }
  await page.click('#download');
  await page.waitForFunction(() => document.querySelector('#stage').textContent === 'Waiting for a turn');
  await inspect(page, 'q-queued-390-light');
  await page.evaluate(async (ids) => {
    for (const id of ids) await fetch('/api/jobs/' + id, { method: 'DELETE', headers: { 'Content-Type': 'application/json' } });
  }, ids);
  await page.waitForSelector('#save:not([hidden])', { timeout: 40000 });
  await context.close();
}

console.log('server gone');
{
  const other = await serve(8766, {});
  const { context, page } = await open(other.base, 390, 'dark');
  await page.fill('#url', link('slowplain00'));
  await page.press('#url', 'Enter');
  await page.waitForSelector('#options:not([hidden])');
  await page.click('#download');
  await page.waitForFunction(() => parseInt(document.querySelector('#percent').textContent) >= 5);
  other.child.kill('SIGKILL');
  await page.waitForFunction(() => document.querySelector('#rate').textContent.startsWith('Lost the connection'));
  await inspect(page, 'x-lost-390-dark');
  const again = await serve(8766, {});
  await page.waitForFunction(() => document.querySelector('#find-problem h2')?.textContent === 'Bobbin no longer has that download.', null, { timeout: 30000 });
  await inspect(page, 'x-gone-390-dark');
  again.child.kill('SIGINT');
  await context.close();
}

console.log('missing tools');
{
  const bare = await serve(8767, { BOBBIN_UI_MISSING: '1' });
  for (const [width, scheme] of [[320, 'dark'], [1280, 'light']]) {
    const { context, page, problems } = await open(bare.base, width, scheme);
    check(await page.isDisabled('#url'), 'link box open without tools');
    await inspect(page, `m-missing-${width}-${scheme}`);
    check(!problems.length, 'missing: ' + problems.join('; '));
    await context.close();
  }
}

console.log('first start');
await Promise.all([[320, 'light'], [390, 'dark'], [768, 'light'], [1280, 'dark']].map(async ([width, scheme], i) => {
  const fresh = await serve(8781 + i, { BOBBIN_UI_SETUP: '1' });
  const tag = `${width}-${scheme}`;
  const { context, page, problems } = await open(fresh.base, width, scheme, {}, '#prepare:not([hidden])');
  check(!(await page.isVisible('#find')), `${tag}: the link box shows before Bobbin is ready`);
  await page.waitForFunction(() => parseInt(document.querySelector('#prepare-percent').textContent) >= 35);
  await inspect(page, `s-setup-${tag}`);
  await page.waitForSelector('#setup .notice');
  check((await page.textContent('#setup h2')) === 'Bobbin could not download Deno.', `${tag}: set-up error: ` + (await page.textContent('#setup h2')));
  await inspect(page, `s-setup-error-${tag}`);
  await page.click('#setup button');
  await page.waitForSelector('#prepare:not([hidden])');
  await page.waitForFunction(() => !document.querySelector('#url').disabled && !document.querySelector('#find').hidden && document.querySelector('#prepare').hidden);
  check(!(await page.isVisible('#setup')), `${tag}: the error stays after it worked`);
  check((await page.evaluate(() => document.activeElement.id)) === 'url', `${tag}: focus is not on the link box`);
  await inspect(page, `s-setup-done-${tag}`);
  check(!problems.length, `${tag}: ${problems.join('; ')}`);
  await context.close();
}));

await browser.close();
for (const s of servers) s.kill('SIGINT');
console.log(failures.length ? 'FAILED\n  ' + failures.join('\n  ') : 'all page checks passed');
console.log('screenshots in ' + out);
process.exitCode = failures.length ? 1 : 0;
