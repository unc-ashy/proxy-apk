#!/usr/bin/env node
'use strict';

/*
 * One command to run the proxy:
 *
 *     node index.js                 start the proxy (active profile)
 *     node index.js own             start with the "own" profile
 *     node index.js lifeboat        start with the "lifeboat" profile
 *     node index.js add             add an Xbox account
 *     node index.js --setup         only install everything, don't start
 *
 * What it does:
 *   1. finds Go (PATH, GOROOT, usual install folders, ./.go-runtime) and, if
 *      there is none (or it is too old to fetch newer toolchains), downloads
 *      the official Go release into ./.go-runtime - nothing is installed
 *      system-wide;
 *   2. downloads all Go modules the proxy needs (go mod download);
 *   3. starts the proxy (go run .) and passes your arguments on.
 *
 * Needs Node.js 18 or newer and an internet connection for the first run.
 */

const { spawn, spawnSync } = require('child_process');
const fs = require('fs');
const path = require('path');
const { pipeline } = require('stream/promises');
const { Readable } = require('stream');

const ROOT = __dirname;
const LOCAL_DIR = path.join(ROOT, '.go-runtime');
const IS_WIN = process.platform === 'win32';
const EXE = IS_WIN ? '.exe' : '';
const MIN_GO = [1, 21]; // from 1.21 on, Go downloads the toolchain go.mod asks for

const log = (m) => console.log(`[index] ${m}`);
const fail = (m) => {
  console.error(`[index] ERROR: ${m}`);
  process.exit(1);
};

// ---- Go lookup -----------------------------------------------------------

function goVersion(cmd) {
  const r = spawnSync(cmd, ['version'], { encoding: 'utf8', shell: false });
  if (r.error || r.status !== 0) return null;
  const m = /go(\d+)\.(\d+)(?:\.(\d+))?/.exec(r.stdout || '');
  if (!m) return null;
  return [Number(m[1]), Number(m[2]), Number(m[3] || 0)];
}

function atLeast(v, min) {
  return v[0] > min[0] || (v[0] === min[0] && v[1] >= min[1]);
}

function candidates() {
  const list = [];
  if (process.env.GOROOT) list.push(path.join(process.env.GOROOT, 'bin', 'go' + EXE));
  list.push(path.join(LOCAL_DIR, 'go', 'bin', 'go' + EXE));
  list.push('go');
  if (IS_WIN) {
    list.push('C:\\Program Files\\Go\\bin\\go.exe');
    list.push('C:\\Go\\bin\\go.exe');
  } else {
    list.push('/usr/local/go/bin/go', '/usr/lib/go/bin/go');
  }
  return list;
}

function findGo() {
  for (const c of candidates()) {
    const v = goVersion(c);
    if (v && atLeast(v, MIN_GO)) return { cmd: c, version: v };
  }
  return null;
}

// ---- Go download ---------------------------------------------------------

function goDownloadUrl(version, platform = process.platform, arch = process.arch) {
  const osName = { win32: 'windows', darwin: 'darwin', linux: 'linux' }[platform];
  const cpu = { x64: 'amd64', arm64: 'arm64', ia32: '386', arm: 'armv6l' }[arch];
  if (!osName || !cpu) return null;
  const ext = platform === 'win32' ? 'zip' : 'tar.gz';
  return `https://go.dev/dl/${version}.${osName}-${cpu}.${ext}`;
}

async function download(url, dest) {
  const res = await fetch(url, { redirect: 'follow' });
  if (!res.ok || !res.body) throw new Error(`${url} -> HTTP ${res.status}`);
  const total = Number(res.headers.get('content-length') || 0);
  let got = 0;
  let lastPct = -1;
  const body = Readable.fromWeb(res.body);
  body.on('data', (chunk) => {
    got += chunk.length;
    if (total) {
      const pct = Math.floor((got / total) * 100);
      if (pct !== lastPct && pct % 10 === 0) {
        lastPct = pct;
        process.stdout.write(`\r[index] downloading Go... ${pct}%   `);
      }
    }
  });
  await pipeline(body, fs.createWriteStream(dest));
  process.stdout.write('\n');
}

function extract(archive, dir) {
  fs.mkdirSync(dir, { recursive: true });
  // bsdtar (Windows 10+) and GNU tar both unpack .zip / .tar.gz
  let r = spawnSync('tar', ['-xf', archive, '-C', dir], { stdio: 'inherit' });
  if (r.status === 0) return;
  if (IS_WIN) {
    r = spawnSync(
      'powershell',
      ['-NoProfile', '-Command', `Expand-Archive -Force -LiteralPath '${archive}' -DestinationPath '${dir}'`],
      { stdio: 'inherit' }
    );
    if (r.status === 0) return;
  }
  throw new Error('could not unpack the Go archive (is `tar` available?)');
}

async function installGo() {
  if (typeof fetch !== 'function') fail('Node.js 18 or newer is needed to download Go. Install it from https://nodejs.org or install Go yourself: https://go.dev/dl/');
  log('Go was not found (or is too old). Downloading the official Go release into .go-runtime ...');
  const vres = await fetch('https://go.dev/VERSION?m=text');
  if (!vres.ok) throw new Error(`could not read the latest Go version (HTTP ${vres.status})`);
  const version = (await vres.text()).split('\n')[0].trim(); // e.g. go1.26.1
  const url = goDownloadUrl(version);
  if (!url) throw new Error(`no Go build for ${process.platform}/${process.arch}`);
  log(`latest Go is ${version}`);

  fs.rmSync(LOCAL_DIR, { recursive: true, force: true });
  fs.mkdirSync(LOCAL_DIR, { recursive: true });
  const archive = path.join(LOCAL_DIR, path.basename(url));
  await download(url, archive);
  log('unpacking...');
  extract(archive, LOCAL_DIR);
  fs.rmSync(archive, { force: true });

  const cmd = path.join(LOCAL_DIR, 'go', 'bin', 'go' + EXE);
  const v = goVersion(cmd);
  if (!v) throw new Error('the downloaded Go does not run');
  log(`installed Go ${v.join('.')} in ${LOCAL_DIR}`);
  return { cmd, version: v };
}

// ---- run -----------------------------------------------------------------

function run(cmd, args, env) {
  return spawnSync(cmd, args, { cwd: ROOT, stdio: 'inherit', env }).status;
}

async function main() {
  const args = process.argv.slice(2);
  const setupOnly = args.includes('--setup');
  const passArgs = args.filter((a) => a !== '--setup');

  if (!fs.existsSync(path.join(ROOT, 'go.mod'))) fail('go.mod not found - run this from the proxy folder (the one with main.go).');

  let go = findGo();
  if (!go) {
    try {
      go = await installGo();
    } catch (e) {
      fail(`${e.message}\n  Install Go manually from https://go.dev/dl/ and run this again.`);
    }
  } else {
    log(`using Go ${go.version.join('.')} (${go.cmd})`);
  }

  // make sure `go` and its tools are found by the child processes
  const env = { ...process.env };
  const binDir = path.dirname(path.resolve(go.cmd));
  if (go.cmd.includes(path.sep)) {
    env.PATH = binDir + path.delimiter + (env.PATH || env.Path || '');
    if (IS_WIN) env.Path = env.PATH;
  }

  log('downloading the required Go modules (first run can take a minute)...');
  const status = run(go.cmd, ['mod', 'download'], env);
  if (status !== 0) fail('"go mod download" failed - check your internet connection and run again.');

  if (setupOnly) {
    log('everything is installed. Start the proxy with: node index.js');
    return;
  }

  log('starting the proxy...  (Ctrl+C stops it)');
  const child = spawn(go.cmd, ['run', '.', ...passArgs], { cwd: ROOT, stdio: 'inherit', env });
  const stop = (sig) => () => child.kill(sig);
  process.on('SIGINT', stop('SIGINT'));
  process.on('SIGTERM', stop('SIGTERM'));
  child.on('error', (e) => fail(`could not start Go: ${e.message}`));
  child.on('exit', (code, signal) => process.exit(signal ? 0 : code === null ? 1 : code));
}

module.exports = { goDownloadUrl, atLeast };

if (require.main === module) {
  main().catch((e) => fail(e && e.stack ? e.stack : String(e)));
}
