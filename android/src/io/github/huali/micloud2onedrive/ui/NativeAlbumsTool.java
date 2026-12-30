package io.github.huali.micloud2onedrive.ui;

import android.database.Cursor;
import android.database.sqlite.SQLiteDatabase;
import java.io.File;
import java.io.FileOutputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;

/** app_process entry point; intentionally emits only a bounded status token. */
public final class NativeAlbumsTool {
    private static final String QUERY =
        "SELECT COALESCE(serverId, ''), name, localPath, attributes FROM album " +
        "WHERE (attributes & 1) = 1 AND (attributes & 16) = 0 " +
        "AND COALESCE(serverId, '') != '1000' AND name IS NOT NULL AND name != '' " +
        "AND localPath IS NOT NULL AND localPath != '' " +
        "AND (localFlag != 2 OR localFlag IS NULL) ORDER BY _id ASC";

    private NativeAlbumsTool() {}

    public static void main(String[] args) {
        if (args == null || args.length != 2) { report("ARGS"); return; }
        SQLiteDatabase db = null;
        Cursor cursor = null;
        String error = null;
        List<NativeAlbumsSync.AlbumEntry> filtered = null;
        try {
            db = SQLiteDatabase.openDatabase(args[0], null,
                    SQLiteDatabase.OPEN_READONLY | SQLiteDatabase.NO_LOCALIZED_COLLATORS);
        } catch (Throwable t) { error = "DB_OPEN"; }
        if (error == null) {
            try {
                cursor = db.rawQuery(QUERY, null);
                List<NativeAlbumsSync.AlbumEntry> rows = new ArrayList<NativeAlbumsSync.AlbumEntry>();
                while (cursor.moveToNext()) {
                    rows.add(new NativeAlbumsSync.AlbumEntry(cursor.getString(0), cursor.getString(1),
                            cursor.getString(2), cursor.getLong(3)));
                }
                filtered = NativeAlbumsSync.filterAndDedupe(rows);
            } catch (Throwable t) { error = "QUERY"; }
            finally {
                if (cursor != null) try { cursor.close(); } catch (Throwable ignored) {}
                if (db != null) try { db.close(); } catch (Throwable ignored) {}
            }
        } else if (db != null) {
            try { db.close(); } catch (Throwable ignored) {}
        }
        if (error != null) { report(error); return; }
        try {
            writeAtomic(args[1], NativeAlbumsSync.toSnapshotJson(filtered));
        } catch (Throwable t) { report("WRITE"); return; }
        System.out.println("OK:" + filtered.size());
    }

    private static void writeAtomic(String path, String json) throws Exception {
        File target = new File(path);
        File tmp = new File(path + ".tmp");
        byte[] bytes = json.getBytes(StandardCharsets.UTF_8);
        FileOutputStream out = new FileOutputStream(tmp, false);
        try {
            out.write(bytes);
            out.flush();
            out.getFD().sync();
        } finally { out.close(); }
        // app_process runs as root with umask 077; retain owner-only permissions.
        tmp.setReadable(true, true);
        tmp.setWritable(true, true);
        if (!tmp.renameTo(target)) {
            // Android File.renameTo generally replaces atomically; retain a fallback for
            // filesystems that reject replacement, while never exposing a partial JSON.
            if (!target.exists() || !target.delete() || !tmp.renameTo(target)) throw new java.io.IOException();
        }
        target.setReadable(true, true);
        target.setWritable(true, true);
    }

    private static void report(String code) {
        System.out.println("ERR:" + code);
        System.exit(1);
    }
}
