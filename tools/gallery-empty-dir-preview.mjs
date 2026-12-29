#!/usr/bin/env node
// Strictly read-only dry-run preview CLI wrapping gallery-empty-dir-cleaner.mjs.
// Zero delete capability: never passes a delete hook, never calls confirm/execute,
// never writes files, and never emits private album/folder names or raw paths/IDs.
import { createHash } from 'node:crypto';
import { constants } from 'node:fs';
import { open } from 'node:fs/promises';
import { pathToFileURL } from 'node:url';
import { gunzipSync } from 'node:zlib';
import { createEmptyDirCleaner } from '../src/plugins/gallery-empty-dir-cleaner.mjs';

const DAY_MS = 86_400_000;
const MAX_BYTES = 128 * 1024 * 1024;
const ALLOWED_TOP_KEYS = new Set([
  'driveId',
  'sourceRoot',
  'protectedRoots',
  'soakMs',
  'now',
  'roots',
  'references',
]);
const ALLOWED_REF_KEYS = new Set([
  'complete',
  'state',
  'map',
  'pending',
  'holds',
  'itemParents',
]);
const REASONS = ['protected', 'unproven', 'referenced', 'child'];

const isDict = v => v !== null && typeof v === 'object' && !Array.isArray(v);
const sha256 = v => createHash('sha256').update(String(v)).digest('hex');
const normPath = p => String(p).normalize('NFC').toUpperCase().toLowerCase().normalize('NFC');

function fail(code) {
  throw new Error(code);
}

function safeErrorCode(error) {
  const msg = typeof error?.message === 'string' ? error.message : '';
  return /^(EMPTY_DIR_[A-Z_]+|INVALID_ARGS|INPUT_ERROR)$/.test(msg) ? msg : 'INPUT_ERROR';
}

function validateSnapshot(snapshot, { soakDays } = {}) {
  if (!isDict(snapshot)) fail('INPUT_ERROR');
  for (const key of Object.keys(snapshot)) {
    if (!ALLOWED_TOP_KEYS.has(key)) fail('EMPTY_DIR_POLICY');
  }
  if (!isDict(snapshot.references)) fail('EMPTY_DIR_REFERENCES');
  for (const key of Object.keys(snapshot.references)) {
    if (!ALLOWED_REF_KEYS.has(key)) fail('EMPTY_DIR_REFERENCES');
  }
  let soakMs = snapshot.soakMs;
  if (soakDays !== undefined) {
    if (!Number.isSafeInteger(soakDays) || soakDays <= 0 || !Number.isSafeInteger(soakDays * DAY_MS)) {
      fail('INVALID_ARGS');
    }
    soakMs = soakDays * DAY_MS;
  }
  const now = snapshot.now === undefined ? Date.now() : snapshot.now;
  if (!Number.isSafeInteger(now) || now < 0) fail('EMPTY_DIR_CLOCK');
  return {
    driveId: snapshot.driveId,
    sourceRoot: snapshot.sourceRoot,
    protectedRoots: snapshot.protectedRoots ?? [],
    soakMs,
    now,
    roots: snapshot.roots,
    references: snapshot.references,
  };
}

// Returns a redacted dry-run summary containing hashes and counts only.
// No confirm(), no execute(), no deleteEmptyDir hook, and no raw names/paths/IDs.
export function previewEmptyDirs(snapshot, { soakDays } = {}) {
  const input = validateSnapshot(snapshot, { soakDays });
  const cleaner = createEmptyDirCleaner({
    driveId: input.driveId,
    sourceRoot: input.sourceRoot,
    protectedRoots: input.protectedRoots,
    ...(input.soakMs === undefined ? {} : { soakMs: input.soakMs }),
    clock: () => input.now,
  });
  const { dryRun, plan, digest } = cleaner.preview({
    roots: input.roots,
    references: input.references,
  });
  if (dryRun !== true) fail('EMPTY_DIR_POLICY');

  const refusedByReason = Object.fromEntries(REASONS.map(r => [r, 0]));
  const refused = plan.refused.map(entry => {
    const reason = REASONS.includes(entry.reason) ? entry.reason : 'unproven';
    refusedByReason[reason]++;
    return {
      itemHash: sha256(`${plan.policy.driveId}\0${entry.itemId}`),
      reason,
    };
  });

  const candidates = plan.steps.map(step => ({
    itemHash: sha256(`${step.driveId}\0${step.itemId}`),
    parentHash: sha256(`${step.driveId}\0${step.parentId}`),
    pathHash: sha256(normPath(step.path)),
    childCount: step.children.length,
    ageMs: input.now - step.emptySinceMs,
  }));

  const refs = input.references;
  return {
    ok: true,
    dryRun: true,
    deleteCapability: false,
    planDigest: digest,
    policy: {
      driveIdHash: sha256(plan.policy.driveId),
      sourceRootHash: sha256(plan.policy.sourceRoot),
      protectedRootCount: plan.policy.protectedRoots.length,
      soakMs: plan.policy.soakMs,
    },
    counts: {
      roots: input.roots.length,
      visitedDirs: plan.steps.length + plan.refused.length,
      eligible: plan.steps.length,
      refused: plan.refused.length,
      refusedByReason,
      referenceSources: {
        ledgerAlbums: Object.keys(refs.state.albums).length,
        ledgerItems: Object.keys(refs.state.items).length,
        mapAlbums: Object.keys(refs.map.albums).length,
        mapPublished: Object.keys(refs.map.published).length,
        pending: refs.pending.length,
        holds: refs.holds.length,
        itemParents: Object.keys(refs.itemParents).length,
      },
    },
    candidates,
    refused,
  };
}

async function readSnapshotFile(file) {
  const flags = constants.O_RDONLY | (constants.O_NOFOLLOW || 0);
  const handle = await open(file, flags);
  try {
    const st = await handle.stat();
    if (!st.isFile() || st.size < 1 || st.size > MAX_BYTES) fail('INPUT_ERROR');
    let bytes = await handle.readFile();
    if (bytes.length > MAX_BYTES) fail('INPUT_ERROR');
    if (bytes[0] === 0x1f && bytes[1] === 0x8b) {
      bytes = gunzipSync(bytes, { maxOutputLength: MAX_BYTES });
    }
    const text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
    if (Buffer.byteLength(text) > MAX_BYTES) fail('INPUT_ERROR');
    return JSON.parse(text);
  } finally {
    await handle.close();
  }
}

export function parsePreviewArgs(argv) {
  let file;
  let soakDays;
  for (const arg of argv) {
    if (arg.startsWith('--soak-days=')) {
      if (soakDays !== undefined) fail('INVALID_ARGS');
      const raw = arg.slice('--soak-days='.length);
      if (!/^[1-9]\d{0,4}$/.test(raw)) fail('INVALID_ARGS');
      soakDays = Number(raw);
      if (!Number.isSafeInteger(soakDays) || !Number.isSafeInteger(soakDays * DAY_MS)) fail('INVALID_ARGS');
      continue;
    }
    // Strictly reject --delete and any other flag.
    if (arg.startsWith('-')) fail('INVALID_ARGS');
    if (file !== undefined) fail('INVALID_ARGS');
    file = arg;
  }
  if (!file) fail('INVALID_ARGS');
  return { file, soakDays };
}

if (import.meta.url === pathToFileURL(process.argv[1] || '').href) {
  try {
    const { file, soakDays } = parsePreviewArgs(process.argv.slice(2));
    const snapshot = await readSnapshotFile(file);
    const report = previewEmptyDirs(snapshot, { soakDays });
    console.log(JSON.stringify(report));
    process.exitCode = 0;
  } catch (error) {
    console.log(JSON.stringify({
      ok: false,
      dryRun: true,
      deleteCapability: false,
      error: safeErrorCode(error),
    }));
    process.exitCode = 2;
  }
}
