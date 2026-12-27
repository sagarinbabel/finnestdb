// The page uploads an EPUB without its pictures (epubWithoutPictures in
// app.ts). The learner must never notice: the real server has to give the same
// answer for that copy as for the whole file. So this spec does not mock
// /api/import/extract. It runs its own server on a throwaway database, because
// the shared web server may be using a database somebody needs.
import { expect, test, type Cookie, type Page } from '@playwright/test';
import { execFileSync, spawn, type ChildProcess } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { mkdtempSync, rmSync } from 'node:fs';
import { createServer, type AddressInfo } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { crc32, deflateRawSync } from 'node:zlib';

const repo = join(__dirname, '../..');
let dir = '';
let base = '';
let server: ChildProcess;
let session: Cookie[] = [];

test.beforeAll(async ({ request }) => {
  test.setTimeout(180_000);
  dir = mkdtempSync(join(tmpdir(), 'finnestdb-epub-'));
  execFileSync('go', ['build', '-o', join(dir, 'server'), './cmd/server'], { cwd: repo });
  const port = await new Promise<number>((resolve) => {
    const probe = createServer().listen(0, '127.0.0.1', () => {
      const free = (probe.address() as AddressInfo).port;
      probe.close(() => resolve(free));
    });
  });
  base = `http://127.0.0.1:${port}`;
  server = spawn(join(dir, 'server'), ['-addr', `127.0.0.1:${port}`, '-db', join(dir, 'test.db')], { cwd: repo, stdio: 'ignore' });
  await expect.poll(() => request.get(base).then((r) => r.ok(), () => false), { timeout: 30_000 }).toBe(true);
  const account = { email: 'epub@example.test', password: randomBytes(12).toString('hex') };
  expect((await request.post(`${base}/api/auth/register`, { data: account })).ok()).toBe(true);
  session = (await request.storageState()).cookies;
});

test.afterAll(async () => {
  if (server?.kill()) await once(server, 'exit');
  if (dir) rmSync(dir, { recursive: true, force: true });
});

interface Entry {
  name: string;
  data: string | Buffer;
  stored?: boolean;
  flags?: number;
  /** Put sizes and checksum behind the data as well, as streaming writers do. */
  descriptor?: boolean;
  /** Raw changes to the local header and to the directory record. */
  local?: (header: Buffer) => void;
  record?: (record: Buffer) => void;
  /** Extra field of the directory record. */
  extra?: Buffer;
}

function zip(entries: Entry[]): Buffer {
  const files: Buffer[] = [];
  const records: Buffer[] = [];
  let at = 0;
  for (const it of entries) {
    const name = Buffer.from(it.name);
    const raw = Buffer.from(it.data as string);
    const data = it.stored ? raw : deflateRawSync(raw);
    const record = Buffer.alloc(46);
    record.writeUInt32LE(0x02014b50, 0);
    record.writeUInt16LE(20, 6);
    record.writeUInt16LE((it.flags ?? 0) | (it.descriptor ? 8 : 0), 8);
    record.writeUInt16LE(it.stored ? 0 : 8, 10);
    record.writeUInt32LE(crc32(raw), 16);
    record.writeUInt32LE(data.length, 20);
    record.writeUInt32LE(raw.length, 24);
    record.writeUInt16LE(name.length, 28);
    record.writeUInt32LE(at, 42);
    const local = Buffer.alloc(30);
    local.writeUInt32LE(0x04034b50, 0);
    record.copy(local, 4, 6, 30); // version to name length are the same fields
    const extra = it.extra ?? Buffer.alloc(0);
    record.writeUInt16LE(extra.length, 30);
    const behind = Buffer.alloc(it.descriptor ? 16 : 0);
    if (it.descriptor) {
      behind.writeUInt32LE(0x08074b50, 0);
      record.copy(behind, 4, 16, 28);
    }
    it.local?.(local);
    it.record?.(record);
    files.push(local, name, data, behind);
    records.push(record, name, extra);
    at += local.length + name.length + data.length + behind.length;
  }
  const dirSize = records.reduce((n, r) => n + r.length, 0);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(entries.length, 8);
  end.writeUInt16LE(entries.length, 10);
  end.writeUInt32LE(dirSize, 12);
  end.writeUInt32LE(at, 16);
  return Buffer.concat([...files, ...records, end]);
}

const chapter = (n: number): string =>
  `<html><head><title>T${n}</title></head><body><h1>Luku ${n}</h1><p>Kissa numero ${n} juoksee metsässä ja syö leipää.</p></body></html>`;

// The spine reads 3, 1, 2: a server that loses the index falls back to the
// order of the names, and the answer changes.
const index = (title: string): string => `<package><metadata><dc:title>${title}</dc:title><dc:creator>Testi Tekijä</dc:creator></metadata>
<manifest><item id="a" href="text/ch1.xhtml"/><item id="b" href="text/ch2.xhtml"/><item id="c" href="text/ch3.xhtml"/><item id="p" href="images/p1.jpg"/></manifest>
<spine><itemref idref="c"/><itemref idref="a"/><itemref idref="b"/></spine></package>`;

const container = (path = 'OEBPS/content.opf'): Entry => ({
  name: 'META-INF/container.xml',
  data: `<container><rootfiles><rootfile full-path="${path}"/></rootfiles></container>`,
});
const picture = (name: string, size = 150_000): Entry => ({ name: `OEBPS/images/${name}`, data: randomBytes(size), stored: true });

function book(change: { index?: string; extra?: Entry[]; pictureSize?: number; each?: (it: Entry) => Entry } = {}): Entry[] {
  const path = change.index ?? 'OEBPS/content.opf';
  const entries: Entry[] = [
    { name: 'mimetype', data: 'application/epub+zip', stored: true },
    container(path),
    picture('p1.jpg', change.pictureSize),
    { name: 'OEBPS/text/ch1.xhtml', data: chapter(1) },
    picture('p2.PNG', change.pictureSize),
    { name: 'OEBPS/text/ch2.xhtml', data: chapter(2) },
    { name: 'OEBPS/fonts/f.woff2', data: randomBytes(change.pictureSize ?? 150_000), stored: true },
    { name: 'OEBPS/style.css', data: 'p { margin: 0 }' },
    { name: 'OEBPS/text/ch3.xhtml', data: chapter(3) },
    { name: path, data: index('Koekirja') },
    ...(change.extra ?? []),
  ];
  return change.each ? entries.map(change.each) : entries;
}
const only = (name: string, change: Partial<Entry>) => (it: Entry): Entry => (it.name === name ? { ...it, ...change } : it);

const whole = zip(book());
const books: Array<{ name: string; file: Buffer; sent: 'text' | 'whole'; status?: number }> = [
  { name: 'ordinary book', file: whole, sent: 'text' },
  { name: 'sizes behind the data', file: zip(book({ each: (it) => ({ ...it, descriptor: true }) })), sent: 'text' },
  { name: 'two chapters of one name', file: zip(book({ extra: [{ name: 'OEBPS/text/ch1.xhtml', data: chapter(9) }] })), sent: 'text' },
  { name: 'chapter marked as encrypted', file: zip(book({ each: only('OEBPS/text/ch2.xhtml', { flags: 1 }) })), sent: 'text' },
  { name: 'chapter that cannot be unpacked', file: zip(book({ each: only('OEBPS/text/ch2.xhtml', { record: (r) => r.writeUInt32LE(1, 16) }) })), sent: 'text' },
  { name: 'no chapters', file: zip(book({ each: (it) => ({ ...it, name: it.name.replace('.xhtml', '.txt') }) })), sent: 'text', status: 400 },
  { name: 'small pictures', file: zip(book({ pictureSize: 5_000 })), sent: 'whole' },
  // The index is opened under any name; without it the chapters change places.
  { name: 'index named like a picture', file: zip(book({ index: 'OEBPS/kirja.svg', extra: [{ name: 'OEBPS/other.opf', data: index('Toinen') }] })), sent: 'whole' },
  { name: 'two container files', file: zip([container('OEBPS/images/p9.jpg'), ...book(), { name: 'OEBPS/images/p9.jpg', data: index('Kuva') }]), sent: 'whole' },
  { name: 'no container file', file: zip(book().filter((it) => it.name !== 'META-INF/container.xml')), sent: 'whole' },
  // The server finds a chapter through its local header, 400 bytes too far here.
  { name: 'local header of another length', file: zip(book({ each: only('OEBPS/text/ch2.xhtml', { stored: true, local: (h) => h.writeUInt16LE(400, 28), record: (r) => r.writeUInt32LE(0, 16) }) })), sent: 'whole' },
  // The server refuses a book for a damaged Zip64 field, even on a picture.
  { name: 'Zip64 mark on a picture', file: zip(book({ each: only('OEBPS/images/p1.jpg', { record: (r) => r.writeUInt32LE(0xffffffff, 24), extra: Buffer.from([1, 0, 4, 0, 9, 9, 9, 9]) }) })), sent: 'whole', status: 400 },
  { name: 'entries in one place', file: zip(book({ each: only('OEBPS/images/p1.jpg', { record: (r) => r.writeUInt32LE(0, 42) }) })), sent: 'whole' },
  { name: 'bytes in front of the zip', file: Buffer.concat([Buffer.from('#!/bin/sh\n'), whole]), sent: 'whole' },
  { name: 'bytes behind the zip', file: Buffer.concat([whole, Buffer.from('\n')]), sent: 'whole' },
  { name: 'cut in half', file: whole.subarray(0, whole.length / 2), sent: 'whole', status: 400 },
  { name: 'not a zip', file: randomBytes(200_000), sent: 'whole', status: 400 },
];

async function checkBook(page: Page, file: Buffer, sent: 'text' | 'whole', status = 200): Promise<void> {
  await page.route((url) => url.origin !== base, (route) => route.abort()); // web fonts
  await page.context().addCookies(session);
  const upload = { name: 'Kirja.epub', mimeType: 'application/epub+zip', buffer: file };
  const expected = await page.request.post(`${base}/api/import/extract`, { multipart: { file: upload } });
  expect(expected.status()).toBe(status);

  await page.addInitScript(() => {
    const send = window.fetch;
    window.fetch = (url, init) => {
      if (init?.body instanceof FormData) (window as any).sentBytes = (init.body.get('file') as File).size;
      return send(url, init);
    };
  });
  await page.goto(`${base}/#/inspect`);
  const answered = page.waitForResponse('**/api/import/extract');
  await page.locator('#inspect-file').setInputFiles(upload);
  const answer = await answered;
  expect(answer.status()).toBe(status);
  expect(await answer.text()).toBe(await expected.text());
  const bytes = await page.evaluate(() => (window as any).sentBytes);
  if (sent === 'whole') expect(bytes).toBe(file.length);
  else expect(bytes).toBeLessThan(5_000);
  if (status === 200) await expect(page.locator('.loaded-filename')).toBeVisible();
}

for (const { name, file, sent, status } of books) {
  test(`same answer as for the whole file: ${name}`, async ({ page }) => {
    await checkBook(page, file, sent, status);
  });
}

for (const missing of ['DecompressionStream', 'Blob.prototype.arrayBuffer']) {
  test(`a browser without ${missing} sends the whole file`, async ({ page }) => {
    await page.addInitScript(`delete ${missing.includes('.') ? missing : `window.${missing}`}`);
    await checkBook(page, whole, 'whole');
  });
}
