#!/usr/bin/env python3
"""Read-only helper to export Xiaomi Gallery native album switches from gallery.db.

Usage (on host with adb connected):
  python3 tools/export_native_albums.py --adb /path/to/adb --out gallery-native-albums.json
  # Or push directly to /data/adb/m2od/gallery-native-albums.json with --push

Reads only (serverId, name, localPath, attributes) where (attributes & 1) = 1.
Never modifies gallery.db and never prints private album names.
"""
import argparse
import json
import os
import shutil
import sqlite3
import subprocess
import tempfile
from pathlib import Path


def pull_gallery_db(adb: str, work: Path) -> Path:
    db_path = work / "gallery.db"
    for suffix in ("", "-wal", "-shm"):
        cmd = [adb, "shell", f'su -c "cat /data/data/com.miui.gallery/databases/gallery.db{suffix} 2>/dev/null || true"']
        raw = subprocess.check_output(cmd)
        if suffix == "" and not raw:
            raise RuntimeError("Failed to read gallery.db from device")
        if raw:
            (work / f"gallery.db{suffix}").write_bytes(raw)
    return db_path


def export_albums(db_path: Path) -> dict:
    conn = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    try:
        rows = conn.execute(
            """
            SELECT COALESCE(serverId, ''), name, localPath, attributes
            FROM album
            WHERE (attributes & 1) = 1
              AND name IS NOT NULL AND name != ''
              AND localPath IS NOT NULL AND localPath != ''
              AND (localFlag != 2 OR localFlag IS NULL)
            ORDER BY _id ASC
            """
        ).fetchall()
    finally:
        conn.close()
    albums = []
    seen = set()
    for server_id, name, local_path, attrs in rows:
        sid = str(server_id)
        if sid and sid in seen:
            continue
        if sid:
            seen.add(sid)
        albums.append({
            "serverId": sid,
            "name": str(name),
            "localPath": str(local_path),
            "attributes": int(attrs),
        })
    return {"version": 1, "albums": albums}


def main() -> None:
    parser = argparse.ArgumentParser(description="Export Xiaomi Gallery native album snapshot (read-only).")
    parser.add_argument("--adb", default=shutil.which("adb") or "adb", help="Path to adb binary")
    parser.add_argument("--db", help="Optional local gallery.db copy instead of pulling via adb")
    parser.add_argument("--out", help="Write snapshot JSON to local path (0600)")
    parser.add_argument("--push", action="store_true", help="Push snapshot to /data/adb/m2od/gallery-native-albums.json (0600)")
    args = parser.parse_args()

    with tempfile.TemporaryDirectory() as td:
        work = Path(td)
        db = Path(args.db) if args.db else pull_gallery_db(args.adb, work)
        doc = export_albums(db)
        payload = json.dumps(doc, ensure_ascii=False, separators=(",", ":")).encode("utf-8")

        if args.out:
            out_path = Path(args.out)
            out_path.write_bytes(payload)
            os.chmod(out_path, 0o600)
        if args.push:
            staged = work / "gallery-native-albums.json"
            staged.write_bytes(payload)
            subprocess.check_call([args.adb, "push", str(staged), "/data/local/tmp/m2od-albums.tmp"])
            subprocess.check_call([
                args.adb, "shell",
                'su -c "mv /data/local/tmp/m2od-albums.tmp /data/adb/m2od/gallery-native-albums.json && '
                'chown 0:0 /data/adb/m2od/gallery-native-albums.json && '
                'chmod 0600 /data/adb/m2od/gallery-native-albums.json"'
            ])
        print(f"Exported {len(doc['albums'])} auto-upload enabled albums (names omitted).")


if __name__ == "__main__":
    main()
