#!/usr/bin/env node
/**
 * One-shot historical Notes backfill: note.db -> OneDrive MiCloud/notes/{state,media}.json + blobs/*.
 * Strictly dry-run by default; pass --apply only while com.miui.notes and micloudd are stopped.
 * Never prints note titles, subjects, bodies, or attachment filenames.
 */
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import { createRequire } from 'node:module';
import { CloudPierStore } from '../daemon/src/storage/cloudpier-store.mjs';
import { BlobEngine } from '../daemon/src/engines/blob-engine.mjs';

const apply = process.argv.includes('--apply');
const NOTE_DB = '/data/user/0/com.miui.notes/databases/note.db';
const ATT_DIR = '/data/user/0/com.miui.notes/files/attachment';
const BACKUP_DIR = '/data/adb/micloud-onedrive/backups/notes-pre-backfill';
const TOKEN_FILE = '/data/adb/cloudpier/daemon.token';
const CLOUDPIER_URL = 'http://127.0.0.1:47891';
const STAGING_DIR = '/data/adb/micloud-onedrive/data/staging';

const sha1 = (buf) => crypto.createHash('sha1').update(buf).digest('hex');
const md5 = (buf) => crypto.createHash('md5').update(buf).digest('hex');

function main() {
  const { DatabaseSync } = createRequire(import.meta.url)('node:sqlite');
  const db = new DatabaseSync(NOTE_DB, { readOnly: true });
  try {
    const folders = db.prepare(`
      SELECT _id, bg_color_id, alert_date, alert_tag, created_date, modified_date, subject,
             CAST(sync_id AS TEXT) AS sync_id, sync_tag
      FROM note
      WHERE type = 1 AND deletion_tag = 0
      ORDER BY _id ASC
    `).all();
    const notes = db.prepare(`
      SELECT _id, parent_id, bg_color_id, theme_id, alert_date, alert_tag, stick_date,
             created_date, modified_date, title, note_content_type, mind_content,
             mind_content_plain_text, web_images, CAST(sync_id AS TEXT) AS sync_id, sync_tag
      FROM note
      WHERE type = 0 AND deletion_tag = 0 AND parent_id != -3
      ORDER BY _id ASC
    `).all();
    const textRows = db.prepare(`
      SELECT note_id, content FROM data WHERE mime_type = 'vnd.android.cursor.item/text_note'
    `).all();
    const imgRows = db.prepare(`
      SELECT _id, note_id, mime_type, content FROM data WHERE mime_type LIKE 'image/%' ORDER BY _id ASC
    `).all();
    const audioRows = db.prepare(`
      SELECT COUNT(*) AS n FROM data WHERE mime_type LIKE 'audio/%'
    `).get();
    const lockedCount = db.prepare(`
      SELECT COUNT(*) AS n FROM note WHERE parent_id = -2
    `).get();
    if (audioRows.n !== 0 || lockedCount.n !== 0) {
      throw new Error(`UNSUPPORTED_CONTENT audio=${audioRows.n} locked=${lockedCount.n}`);
    }

    const textByNote = new Map();
    for (const r of textRows) {
      if (textByNote.has(r.note_id)) throw new Error(`DUPLICATE_TEXT_ROW note=${r.note_id}`);
      textByNote.set(r.note_id, String(r.content ?? ''));
    }
    const imgsByNote = new Map();
    for (const r of imgRows) {
      if (!imgsByNote.has(r.note_id)) imgsByNote.set(r.note_id, []);
      imgsByNote.get(r.note_id).push(r);
    }

    const activeFolderIds = new Set(folders.map((f) => f._id));
    const uniqueBlobs = new Map();
    const activeImgUpdates = [];
    let replacedTags = 0;

    const preparedNotes = [];
    for (const n of notes) {
      if (!textByNote.has(n._id)) throw new Error(`MISSING_TEXT_ROW note=${n._id}`);
      if (n.parent_id !== 0 && !activeFolderIds.has(n.parent_id)) {
        throw new Error(`UNKNOWN_FOLDER note=${n._id} parent=${n.parent_id}`);
      }
      let content = textByNote.get(n._id);
      const imgs = imgsByNote.get(n._id) || [];
      const dataRefs = [];
      for (const img of imgs) {
        const digest = String(img.content || '').trim().toLowerCase();
        if (!/^[a-f0-9]{40}$/.test(digest)) throw new Error(`BAD_IMG_SHA data=${img._id}`);
        if (!/^(image\/jpeg|image\/png|image\/webp)$/.test(img.mime_type)) {
          throw new Error(`BAD_IMG_MIME data=${img._id}`);
        }
        const filePath = path.join(ATT_DIR, digest);
        if (!fs.existsSync(filePath)) throw new Error(`MISSING_IMG_FILE data=${img._id}`);
        const bytes = fs.readFileSync(filePath);
        if (sha1(bytes) !== digest) throw new Error(`IMG_SHA_MISMATCH data=${img._id}`);
        const fileId = `nm_i_${digest}`;
        uniqueBlobs.set(digest, { sha1: digest, md5: md5(bytes), size: bytes.length, fileId, bytes });
        activeImgUpdates.push({ dataId: img._id, fileId });
        dataRefs.push({ fileId, mimeType: img.mime_type, digest });

        const tagRe = new RegExp(`(<img\\s+fileid="|\u263a\\s+)${digest}(?=["\\s<]|$)`, 'gi');
        let hitCount = 0;
        content = content.replace(tagRe, (_m, p1) => {
          hitCount += 1;
          return `${p1}${fileId}`;
        });
        replacedTags += hitCount;
      }

      preparedNotes.push({
        localId: n._id,
        localParentId: n.parent_id,
        entry: {
          colorId: Number(n.bg_color_id || 0),
          alertTag: Number(n.alert_tag || 0),
          alertDate: Number(n.alert_date || 0),
          createDate: Number(n.created_date || Date.now()),
          modifyDate: Number(n.modified_date || Date.now()),
          type: 'note',
          status: 'normal',
          content,
          contentSHA1: sha1(Buffer.from(content, 'utf8')),
          extraInfo: JSON.stringify({
            title: String(n.title ?? ''),
            note_content_type: String(n.note_content_type || 'common'),
            mind_content: String(n.mind_content ?? ''),
            mind_content_plain_text: String(n.mind_content_plain_text ?? ''),
            web_images: String(n.web_images ?? ''),
          }),
          setting: {
            stickyTime: Number(n.stick_date || 0),
            themeId: Number(n.theme_id || 0),
            data: dataRefs,
          },
        },
      });
    }

    const totalBlobBytes = [...uniqueBlobs.values()].reduce((acc, b) => acc + b.size, 0);
    console.log(JSON.stringify({
      mode: apply ? 'apply' : 'dry-run',
      folders: folders.length,
      activeNotes: preparedNotes.length,
      activeImages: activeImgUpdates.length,
      uniqueBlobs: uniqueBlobs.size,
      totalBlobBytes,
      replacedImgTags: replacedTags,
    }));
    if (replacedTags !== activeImgUpdates.length) {
      throw new Error(`IMG_TAG_COUNT_MISMATCH replaced=${replacedTags} expected=${activeImgUpdates.length}`);
    }

    if (!apply) return;
    return commit(folders, preparedNotes, uniqueBlobs, activeImgUpdates);
  } finally {
    db.close();
  }
}

async function commit(folders, preparedNotes, uniqueBlobs, activeImgUpdates) {
  const store = new CloudPierStore({
    baseUrl: CLOUDPIER_URL,
    tokenFile: TOKEN_FILE,
    localStagingDir: STAGING_DIR,
    jsonCacheTtlMs: 0,
  });
  const blobs = new BlobEngine(store, { localStagingDir: STAGING_DIR });

  // 1. Read existing OneDrive documents fresh.
  const state = await store.readJson('notes/state.json', { tagCounter: 0, idCounter: 300000, entries: {} }, { fresh: true });
  const media = await store.readJson('notes/media.json', { files: {} }, { fresh: true });
  const blobIdx = await blobs.loadIndex();
  if (!state?.entries || typeof state.entries !== 'object') throw new Error('BAD_NOTES_STATE');
  if (!media?.files || typeof media.files !== 'object') throw new Error('BAD_MEDIA_STATE');

  const activeExisting = Object.values(state.entries).filter((e) => e && e.status !== 'deleted').length;
  if (activeExisting > 0) {
    throw new Error(`REFUSE_NONEMPTY_REMOTE activeExisting=${activeExisting}`);
  }

  // 2. Upload unique image blobs & update blobs/index.json + notes/media.json.
  let uploadedBlobs = 0;
  let reusedBlobs = 0;
  for (const b of uniqueBlobs.values()) {
    const rel = blobs.blobPath(b.sha1);
    const exists = await store.exists(rel);
    if (!exists) {
      await store.writeBufferAtomic(rel, b.bytes, { expectedSha1: b.sha1 });
      uploadedBlobs += 1;
    } else {
      reusedBlobs += 1;
    }
    const existingFid = blobIdx.sha1ToFileId[b.sha1];
    const blobFileId = existingFid || `fid_${b.sha1.slice(0, 24)}`;
    const prev = blobIdx.files[blobFileId];
    if (prev && (prev.sha1 !== b.sha1 || prev.size !== b.size)) {
      throw new Error(`BLOB_INDEX_CONFLICT fid=${blobFileId}`);
    }
    blobIdx.files[blobFileId] = {
      ...(prev || { fileId: blobFileId, sha1: b.sha1, md5: b.md5, size: b.size, createdAt: Date.now() }),
      refs: (prev?.refs ?? 0) + (media.files[b.fileId] ? 0 : 1),
    };
    blobIdx.sha1ToFileId[b.sha1] = blobFileId;
    blobIdx.md5ToFileId[b.md5] = blobFileId;
    if (!media.files[b.fileId]) {
      media.files[b.fileId] = { type: 'note_img', blobId: blobFileId, sha1: b.sha1, size: b.size };
    }
  }
  await store.writeJsonAtomic('blobs/index.json', blobIdx);
  await store.writeJsonAtomic('notes/media.json', media);

  // 3. Assign sequential cloud IDs & tags cleanly above existing counters.
  let idCounter = Math.max(300000, Number(state.idCounter || 300000));
  let tagCounter = Math.max(0, Number(state.tagCounter || 0));
  const folderIdMap = new Map();
  const noteMappings = [];

  for (const f of folders) {
    idCounter += 1;
    tagCounter += 1;
    folderIdMap.set(f._id, idCounter);
    const rec = {
      colorId: Number(f.bg_color_id || 0),
      alertTag: Number(f.alert_tag || 0),
      alertDate: Number(f.alert_date || 0),
      folderId: 0,
      extraInfo: '{}',
      subject: String(f.subject ?? ''),
      id: idCounter,
      type: 'folder',
      tag: String(tagCounter),
      status: 'normal',
      createDate: Number(f.created_date || Date.now()),
      modifyDate: Number(f.modified_date || Date.now()),
    };
    state.entries[String(idCounter)] = rec;
    noteMappings.push({ localId: f._id, syncId: String(idCounter), syncTag: String(tagCounter) });
  }

  for (const item of preparedNotes) {
    idCounter += 1;
    tagCounter += 1;
    const mappedFolder = item.localParentId === 0 ? 0 : folderIdMap.get(item.localParentId);
    if (mappedFolder === undefined) throw new Error(`UNMAPPED_FOLDER localId=${item.localId}`);
    const rec = {
      ...item.entry,
      folderId: mappedFolder,
      id: idCounter,
      tag: String(tagCounter),
    };
    state.entries[String(idCounter)] = rec;
    noteMappings.push({ localId: item.localId, syncId: String(idCounter), syncTag: String(tagCounter) });
  }

  state.idCounter = idCounter;
  state.tagCounter = tagCounter;
  await store.writeJsonAtomic('notes/state.json', state);

  // 4. Readback verify notes/state.json & notes/media.json from OneDrive.
  const verifyState = await store.readJson('notes/state.json', null, { fresh: true });
  const verifyMedia = await store.readJson('notes/media.json', null, { fresh: true });
  const verifyEntries = Object.values(verifyState?.entries || {});
  const activeCount = verifyEntries.filter((e) => e && e.type === 'note' && e.status !== 'deleted').length;
  const folderCount = verifyEntries.filter((e) => e && e.type === 'folder' && e.status !== 'deleted').length;
  if (activeCount !== preparedNotes.length || folderCount !== folders.length || verifyState.tagCounter !== tagCounter) {
    throw new Error(`REMOTE_VERIFY_MISMATCH notes=${activeCount} folders=${folderCount} tag=${verifyState?.tagCounter}`);
  }
  for (const b of uniqueBlobs.values()) {
    if (!verifyMedia?.files?.[b.fileId]) throw new Error(`MEDIA_VERIFY_MISSING fid=${b.fileId}`);
  }

  // 5. Update local note.db atomically inside a transaction (backup already made by caller).
  const { DatabaseSync } = createRequire(import.meta.url)('node:sqlite');
  const db = new DatabaseSync(NOTE_DB);
  try {
    db.exec('BEGIN IMMEDIATE');
    const updNote = db.prepare('UPDATE note SET sync_id = ?, sync_tag = ?, local_modified = 0 WHERE _id = ?');
    for (const m of noteMappings) {
      const r = updNote.run(Number(m.syncId), m.syncTag, m.localId);
      if (r.changes !== 1) throw new Error(`NOTE_UPDATE_FAILED localId=${m.localId}`);
    }
    const updData = db.prepare('UPDATE data SET file_id = ?, dirty = 0, need_update = 0, need_push = 0 WHERE _id = ?');
    for (const u of activeImgUpdates) {
      const r = updData.run(u.fileId, u.dataId);
      if (r.changes !== 1) throw new Error(`DATA_UPDATE_FAILED dataId=${u.dataId}`);
    }
    const accRow = db.prepare('SELECT data FROM account WHERE _id = 1').get();
    const accJson = JSON.parse(accRow.data);
    accJson.syncTag = String(tagCounter);
    db.prepare('UPDATE account SET data = ? WHERE _id = 1').run(JSON.stringify(accJson));
    db.exec('COMMIT');
  } catch (e) {
    try { db.exec('ROLLBACK'); } catch {}
    throw e;
  } finally {
    db.close();
  }

  console.log(JSON.stringify({
    applied: true,
    uploadedBlobs,
    reusedBlobs,
    finalTagCounter: tagCounter,
    finalIdCounter: idCounter,
    verifiedActiveNotes: activeCount,
    verifiedFolders: folderCount,
    verifiedMediaCount: Object.keys(verifyMedia.files).length,
    updatedLocalNotes: noteMappings.length,
    updatedLocalImageRows: activeImgUpdates.length,
  }));
}

Promise.resolve(main()).catch((err) => {
  console.error('BACKFILL_FAILED:', err.message);
  process.exit(1);
});
