#!/usr/bin/env node
/**
 * Differential contract test: boots real Node micloudd (local_fs) AND real Go
 * m2od-core (darwin/arm64) on temp loopback ports and verifies wire-level JSON
 * compatibility across shared Xiaomi Cloud endpoints (zero phone involvement).
 */
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { setTimeout as delay } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const M2OD_ROOT = process.env.M2OD_ROOT || path.resolve(SCRIPT_DIR, '..');
const LEGACY_SERVER = process.env.M2OD_LEGACY_SERVER;
if (!LEGACY_SERVER || !fs.existsSync(LEGACY_SERVER)) {
  console.error('Set M2OD_LEGACY_SERVER to the legacy micloudd daemon/src/server.mjs path to run differential contract tests.');
  process.exit(2);
}
const { createMiCloudDaemon } = await import(LEGACY_SERVER);
const BIN = path.join(M2OD_ROOT, 'build', 'm2od-core-darwin');

async function freePort() {
  const net = await import('node:net');
  return new Promise((resolve, reject) => {
    const s = net.createServer();
    s.listen(0, '127.0.0.1', () => {
      const p = s.address().port;
      s.close(() => resolve(p));
    });
    s.on('error', reject);
  });
}

async function req(port, key, method, route, body = null, contentType = 'application/json') {
  const headers = {};
  if (key) headers['X-MiCloud-Local-Key'] = key;
  if (body !== null) headers['Content-Type'] = contentType;
  const res = await fetch(`http://127.0.0.1:${port}${route}`, {
    method,
    headers,
    body: body === null ? undefined : (typeof body === 'string' ? body : JSON.stringify(body)),
  });
  const text = await res.text();
  let json = null;
  try { json = JSON.parse(text); } catch {}
  return { status: res.status, headers: res.headers, text, json };
}

async function main() {
  assert.ok(fs.existsSync(BIN), `missing ${BIN}; build it first`);
  const tmpNode = fs.mkdtempSync(path.join(os.tmpdir(), 'diff-node-'));
  const tmpGo = fs.mkdtempSync(path.join(os.tmpdir(), 'diff-go-'));
  const goKey = randomBytes(32).toString('hex');
  const goPort = await freePort();
  const cfgPath = path.join(tmpGo, 'm2od-core.json');
  fs.writeFileSync(path.join(tmpGo, 'local.key'), goKey + '\n', { mode: 0o600 });
  fs.writeFileSync(cfgPath, JSON.stringify({
    listenAddr: `127.0.0.1:${goPort}`,
    dataDir: tmpGo,
    provider: 'onedrive',
    region: 'global',
  }), { mode: 0o600 });

  const daemon = createMiCloudDaemon({
    backend: 'local_fs',
    dataDir: tmpNode,
    port: 0,
    apiKey: randomBytes(32).toString('hex'),
  });
  const { port: nodePort, apiKey: nodeKey } = await daemon.listen();

  const goProc = spawn(BIN, ['serve', '--config', cfgPath], { stdio: ['ignore', 'pipe', 'pipe'] });
  let goLogs = '';
  goProc.stdout.on('data', (d) => { goLogs += d.toString(); });
  goProc.stderr.on('data', (d) => { goLogs += d.toString(); });

  try {
    let up = false;
    for (let i = 0; i < 40; i++) {
      try {
        const r = await req(goPort, null, 'GET', '/health');
        if (r.status === 200) { up = true; break; }
      } catch {}
      await delay(100);
    }
    assert.ok(up, `m2od-core failed to start:\n${goLogs}`);

    const checks = [];
    const ok = (name, fn) => checks.push({ name, fn });

    ok('health unauthenticated shape', async () => {
      const n = await req(nodePort, null, 'GET', '/health');
      const g = await req(goPort, null, 'GET', '/health');
      assert.equal(n.status, 200);
      assert.equal(g.status, 200);
      assert.equal(n.json.ok, true);
      assert.equal(g.json.ok, true);
      assert.equal(typeof g.json.version, 'string');
      assert.equal(g.json.onedriveConfigured, false);
    });

    ok('unauthorized returns 401 on both', async () => {
      const n = await req(nodePort, 'bad', 'GET', '/status/dashboard');
      const g = await req(goPort, 'bad', 'GET', '/status/dashboard');
      assert.equal(n.status, 401);
      assert.equal(g.status, 401);
    });

    ok('dashboard secret-free projection + no-store', async () => {
      const n = await req(nodePort, nodeKey, 'GET', '/status/dashboard');
      const g = await req(goPort, goKey, 'GET', '/status/dashboard');
      assert.equal(n.status, 200);
      assert.equal(g.status, 200);
      assert.equal(n.headers.get('cache-control'), 'no-store');
      assert.equal(g.headers.get('cache-control'), 'no-store');
      const nKeys = Object.keys(n.json.data).sort();
      const gKeys = Object.keys(g.json.data).sort();
      assert.deepEqual(gKeys, nKeys, `dashboard keys drift: go=${gKeys} node=${nKeys}`);
      assert.ok(!g.text.includes(goKey));
    });

    ok('status level & videoplay/level parity', async () => {
      for (const route of ['/mic/status/v2/user/level', '/mic/status/v2/user/videoplay/level', '/mic/status/v2/user/scene/config']) {
        const n = await req(nodePort, nodeKey, 'GET', route);
        const g = await req(goPort, goKey, 'GET', route);
        assert.equal(n.status, 200, `${route} node`);
        assert.equal(g.status, 200, `${route} go`);
        assert.equal(g.json.code, 0, `${route} go code`);
        assert.equal(g.json.result, n.json.result, `${route} result`);
        if (route.endsWith('/level') && !route.includes('videoplay')) {
          assert.equal(typeof g.json.ts, 'number');
          assert.equal(typeof g.json.data.ts, 'number');
        }
        if (route.includes('videoplay')) {
          assert.equal(g.json.data.level, n.json.data.level);
        }
      }
    });

    ok('duplicate JSON key rejected with 400 on write route', async () => {
      const body = '{"groupId":"1","groupId":"2"}';
      const n = await req(nodePort, nodeKey, 'POST', '/mic/gallery/v3/user/full', body);
      const g = await req(goPort, goKey, 'POST', '/mic/gallery/v3/user/full', body);
      assert.equal(n.status, 400);
      assert.equal(g.status, 400);
    });

    ok('legacy gallery v2.1 full_v2 returns 501 on both', async () => {
      const n = await req(nodePort, nodeKey, 'POST', '/mic/gallery/v2.1/user/full_v2', {});
      const g = await req(goPort, goKey, 'POST', '/mic/gallery/v2.1/user/full_v2', {});
      assert.equal(n.status, 501);
      assert.equal(g.status, 501);
    });

    ok('gallery cardinfo & virtual sync parity', async () => {
      const n1 = await req(nodePort, nodeKey, 'GET', '/mic/gallery/v3/user/cardinfo?syncTag=0');
      const g1 = await req(goPort, goKey, 'GET', '/mic/gallery/v3/user/cardinfo?syncTag=0');
      assert.equal(n1.status, 200);
      assert.equal(g1.status, 200);
      assert.deepEqual(g1.json.data, n1.json.data);

      const n2 = await req(nodePort, nodeKey, 'POST', '/mic/gallery/virtual/v1/album/sync', { type: 'PEOPLE', syncToken: '0', limit: 20 });
      const g2 = await req(goPort, goKey, 'POST', '/mic/gallery/virtual/v1/album/sync', { type: 'PEOPLE', syncToken: '0', limit: 20 });
      assert.equal(n2.status, 200);
      assert.equal(g2.status, 200);
      assert.deepEqual(g2.json.data, n2.json.data);
    });

    ok('admin status & netdial reject bad chunkBytes', async () => {
      const st = await req(goPort, goKey, 'GET', '/local/admin/status');
      assert.equal(st.status, 200);
      assert.equal(st.json.code, 0);
      assert.ok(!st.text.includes(goKey));
      const bad = await req(goPort, goKey, 'POST', '/local/admin/netdial', { dohUrl: '', proxyUrl: '', chunkBytes: 12345 });
      assert.equal(bad.status, 400);
      const good = await req(goPort, goKey, 'POST', '/local/admin/netdial', { dohUrl: '', proxyUrl: '', chunkBytes: 2560 * 1024 });
      assert.equal(good.status, 200);
      const persisted = JSON.parse(fs.readFileSync(cfgPath, 'utf8'));
      assert.equal(persisted.netDial.chunkBytes, 2560 * 1024);
    });

    let failed = 0;
    for (const c of checks) {
      try {
        await c.fn();
        console.log('PASS:', c.name);
      } catch (e) {
        failed += 1;
        console.error('FAIL:', c.name, '->', e.message);
      }
    }
    if (failed) {
      console.error('GO LOGS:\n' + goLogs);
      process.exitCode = 1;
    } else {
      console.log(`ALL ${checks.length}/${checks.length} DIFFERENTIAL CHECKS PASSED`);
    }
  } finally {
    goProc.kill('SIGTERM');
    await new Promise((r) => goProc.once('exit', r));
    await daemon.close();
    fs.rmSync(tmpNode, { recursive: true, force: true });
    fs.rmSync(tmpGo, { recursive: true, force: true });
  }
}

main().catch((e) => {
  console.error(e);
  process.exit(1);
});
