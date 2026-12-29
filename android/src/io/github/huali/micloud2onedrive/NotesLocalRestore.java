package io.github.huali.micloud2onedrive;

import android.content.Context;
import android.os.Process;
import android.system.Os;
import android.system.OsConstants;
import android.system.StructStat;
import java.io.File;
import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.Path;
import java.nio.charset.StandardCharsets;
import org.json.JSONArray;
import org.json.JSONObject;

/** Explicit local-namespace repair, not a Xiaomi download or a vendor ID translation.
 * No scan of user data. Only a single marked note, one JPEG and an absent destination.
 * A private, short-lived one-shot request must accompany the active daemon pilot.
 */
final class NotesLocalRestore {
    private NotesLocalRestore() {}

    static boolean valid(String marker, String digest, long bytes, long expiresAt, long now) {
        return marker != null && marker.matches("M2OD-R[0-9]+-NOTE-[A-Z0-9]{5,16}")
            && digest != null && digest.matches("[a-f0-9]{40}") && bytes > 0 && bytes <= 64L * 1024 * 1024
            && now > 0 && expiresAt > now && expiresAt - now <= 300000;
    }

    private static JSONObject read(LocalBridgeConfig cfg, String route) throws Exception {
        LoopbackClient.Response reply = LoopbackClient.request(cfg.port, cfg.key, "GET", route, null);
        if (reply.status != 200) throw new IOException();
        return new JSONObject(reply.body);
    }

    private static boolean enabled(LocalBridgeConfig cfg) throws Exception {
        JSONObject st = read(cfg, "/local/native/status");
        return st.getBoolean("textGuard") && st.getBoolean("imageActive")
            && !st.getBoolean("audioActive") && !st.getBoolean("galleryActive");
    }

    private static boolean hasEncryption(JSONObject ref) {
        if (ref.has("encryptInfo") || ref.has("encryptionInfo")
                || ref.has("encryptType") || ref.has("encryption")) return true;
        if (ref.has("encrypted") && !ref.isNull("encrypted")
                && !Boolean.FALSE.equals(ref.opt("encrypted"))) return true;
        return ref.has("isEncrypted") && !ref.isNull("isEncrypted")
            && !Boolean.FALSE.equals(ref.opt("isEncrypted"));
    }

    static boolean matches(JSONObject payload, String marker, String digest) throws Exception {
        if (payload.getInt("code") != 0 || !"ok".equals(payload.getString("result"))) return false;
        JSONObject data = payload.getJSONObject("data");
        JSONArray entries = data.getJSONArray("entries");
        if (entries.length() != 1 || !data.getBoolean("lastPage")) return false;
        JSONObject note = entries.getJSONObject(0);
        if (!"note".equals(note.getString("type")) || !"normal".equals(note.getString("status"))
            || !(marker + " V1").equals(new JSONObject(note.getString("extraInfo")).getString("title"))) return false;
        JSONArray refs = note.getJSONObject("setting").getJSONArray("data");
        if (refs.length() != 1) return false;
        JSONObject ref = refs.getJSONObject(0);
        if (hasEncryption(ref)) return false;
        return ("nm_i_" + digest).equals(ref.getString("fileId")) && digest.equals(ref.getString("digest"))
            && "image/jpeg".equals(ref.getString("mimeType"));
    }

    static void onPull(Context context, LocalBridgeConfig cfg, NotesMediaBridge bridge) {
        if (context == null || bridge == null || !cfg.enabled) return;
        try {
            File files = context.getFilesDir().getCanonicalFile();
            Path permit = new File(files, ".m2od-restore-once").toPath();
            if (!Files.isRegularFile(permit, LinkOption.NOFOLLOW_LINKS)) return;
            StructStat st = Os.lstat(permit.toString());
            if (!OsConstants.S_ISREG(st.st_mode) || st.st_uid != Process.myUid()
                || (st.st_mode & 0777) != 0600 || st.st_nlink != 1 || st.st_size > 512) return;
            JSONObject job = new JSONObject(new String(Files.readAllBytes(permit), StandardCharsets.UTF_8));
            String marker = job.getString("marker"), sha = job.getString("sha1");
            long size = job.getLong("size"), end = job.getLong("expiresAt");
            if (job.length() != 4 || !valid(marker,sha,size,end,System.currentTimeMillis())) return;
            File dir = new File(files, "attachment");
            File dest = new File(dir, sha);
            if (!dir.isDirectory() || !dir.equals(dir.getCanonicalFile())
                || !Files.notExists(dest.toPath(), LinkOption.NOFOLLOW_LINKS) || !enabled(cfg)) return;
            if (!matches(read(cfg,"/mic/note/v3/user/full?syncTag=0&limit=2"),marker,sha)) return;
            String id = "nm_i_" + sha;
            JSONObject meta = read(cfg,"/local/note-media/storage?type=note_img&fileId=" + id).getJSONObject("data");
            if (meta.getLong("size") != size || !sha.equals(meta.getString("sha1"))
                || !enabled(cfg) || !valid(marker,sha,size,end,System.currentTimeMillis())
                || !Files.notExists(dest.toPath(), LinkOption.NOFOLLOW_LINKS)
                || !Files.deleteIfExists(permit)) return;
            bridge.download(cfg.port,cfg.key,id,"note_img",dest);
            HookEntry.log("notes local JPEG recovery verified");
        } catch (Throwable failure) {
            // Failure must never affect the normal synchronization response.
            HookEntry.log("notes local JPEG recovery unavailable");
        }
    }
}
