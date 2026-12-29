package io.github.huali.micloud2onedrive;

import android.app.Application;
import android.content.Context;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import java.io.File;
import org.json.JSONArray;
import java.io.IOException;
import java.io.InputStream;
import java.net.URL;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.json.JSONObject;

/**
 * Thin opt-in hooks inside com.miui.gallery 4.3.1.18 (M3).
 * Routes:
 *   1. CloudUtils.{getFromXiaomi, postToXiaomi} (plaintext NameValuePair/JSONObject)
 *   2. com.xiaomi.micloudsdk.request.utils.Request.execute (statusapi, pdc, MiCloudFileMaster, settings)
 *   3. KssMasterRef.{upload, download} & ThumbnailFileMaster.upload -> micloudd /kss/*
 *
 * Strictly inactive until shared_prefs/micloud2od_bridge.xml sets enabled=true.
 * Fails closed on profile mismatch or loopback failure.
 */
final class GalleryHooks {
    private static volatile Context appContext;

    private GalleryHooks() {}

    static LocalBridgeConfig config() { return LocalBridgeConfig.load(appContext); }

    static void install(ClassLoader cl) {
        final ProfileResolver.GalleryProfile profile;
        try {
            profile = ProfileResolver.resolveGallery(cl);
        } catch (Throwable e) {
            HookEntry.log("GALLERY PROFILE_MISMATCH (fail-closed): " + e.getClass().getSimpleName());
            return;
        }
        HookEntry.log("verified profile=" + profile.id);

        XposedHelpers.findAndHookMethod(Application.class, "onCreate", new XC_MethodHook() {
            @Override
            protected void afterHookedMethod(MethodHookParam param) {
                if (param.thisObject instanceof Context) {
                    appContext = (Context) param.thisObject;
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    HookEntry.log("gallery context ready; bridge enabled=" + cfg.enabled);
                    try { GalleryPilotAlbum.start(appContext, cfg); }
                    catch (Throwable ignored) { HookEntry.log("gallery limited album unavailable"); }
                }
            }
        });

        // 1a. CloudUtils.getFromXiaomi -> JSONObject
        XposedBridge.hookMethod(profile.getFromXiaomi, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                String rawUrl = (String) param.args[0];
                if (!GalleryWire.redirects(rawUrl)) {
                    logPassThrough(rawUrl);
                    return;
                }
                Map<Object, Object> params = nvpListToMap(param.args[1]);
                try {
                    String body = forwardControl(cfg, rawUrl, false, params);
                    param.setResult(new JSONObject(body));
                } catch (Throwable e) {
                    HookEntry.log("gallery GET error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd gallery GET error (fail-closed)", e));
                }
            }
        });

        // 1b. CloudUtils.postToXiaomi -> JSONObject
        XposedBridge.hookMethod(profile.postToXiaomi, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                String rawUrl = (String) param.args[0];
                if (!GalleryWire.redirects(rawUrl)) {
                    logPassThrough(rawUrl);
                    return;
                }
                Map<Object, Object> params = nvpListToMap(param.args[1]);
                if (param.args[2] instanceof JSONObject) {
                    params.put("data", param.args[2].toString());
                }
                try {
                    String body = forwardControl(cfg, rawUrl, true, params);
                    param.setResult(new JSONObject(body));
                } catch (Throwable e) {
                    HookEntry.log("gallery POST error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd gallery POST error (fail-closed)", e));
                }
            }
        });

        // 2. MiCloudSDK Request.execute (catches statusapi, pdc, MiCloudFileMaster, settings)
        XposedBridge.hookMethod(profile.requestExecute, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                String rawUrl = (String) param.args[0];
                if (!GalleryWire.redirects(rawUrl)) {
                    logPassThrough(rawUrl);
                    return;
                }
                boolean isPost = !"GET".equalsIgnoreCase(String.valueOf(param.args[1]));
                // Request.execute(url, method, headers, params, cookies, authToken)
                @SuppressWarnings("unchecked")
                Map<Object, Object> params = (Map<Object, Object>) param.args[3];
                try {
                    param.setResult(forwardControl(cfg, rawUrl, isPost, params));
                } catch (Throwable e) {
                    HookEntry.log("gallery Request.execute error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd gallery request error (fail-closed)", e));
                }
            }
        });

        // 3a. KssMasterRef.upload(UploadContext, UploadFileInfo)
        XposedBridge.hookMethod(profile.kssUpload, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                handleUploadContext(cfg, param, param.args[0], null, null);
            }
        });

        // 3b. ThumbnailFileMaster.upload(UploadContext, KssUploadInfo, KssUploadFile)
        XposedBridge.hookMethod(profile.thumbUpload, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                handleUploadContext(cfg, param, param.args[0], param.args[1], param.args[2]);
            }
        });

        // 3c. KssMasterRef.download(KssDownloadFile, DownloadParameter, MiCloudFileListener, MiCloudTransferStopper, boolean)
        XposedBridge.hookMethod(profile.kssDownload, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                try {
                    Object dlFile = param.args[0];
                    Object dlParam = param.args[1];
                    JSONObject json = (JSONObject) XposedHelpers.callMethod(dlParam, "toJsonObject");
                    if (json == null) throw new IOException("missing local download info");
                    JSONObject kss = json.optJSONObject("kss");
                    if (kss == null) kss = json;
                    if (XposedHelpers.callMethod(dlParam, "getDownloadEncryptInfo") != null) {
                        throw new IOException("Encrypted download unavailable");
                    }
                    String path = GalleryWire.mediaPath(cfg.port, kss.getString("downloadUrl"), false);
                    File dest = (File) XposedHelpers.getObjectField(dlFile, "innerCacheFile");
                    LoopbackClient.galleryOrigin(cfg.port, cfg.key, path, dest, kss.getLong("size"), kss.getString("sha1"));
                    HookEntry.log("gallery kss download ok");
                    param.setResult(null);
                } catch (Throwable e) {
                    HookEntry.log("gallery kss download error: " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("Gallery media transfer unavailable"));
                }
            }
        });

        // The daemon independently enforces scope even for manual requests,
        // stale queues and builds unable to install the query hooks.
        for (String queue : new String[]{"Album", "Cloud", "Thumbnail"}) {
            try { installSelection(cl, queue); }
            catch (Throwable ignored) { HookEntry.log("gallery queue profile unavailable"); }
        }
        try { installThumbnail(cl); }
        catch (Throwable ignored) { HookEntry.log("gallery thumbnail profile unavailable"); }
        try { GalleryPlayback.install(cl); }
        catch (Throwable ignored) { HookEntry.log("gallery player profile unavailable"); }
    }

    private static String[] ids(JSONArray array) throws Exception {
        if (array.length() > 1024) throw new IOException("Invalid album policy");
        String[] ids = new String[array.length()];
        for (int i = 0; i < ids.length; i++) ids[i] = array.getString(i);
        return ids;
    }

    private static void installSelection(ClassLoader cl, String queue) throws Exception {
        Class<?> sync = Class.forName("com.miui.gallery.cloud.owner.SyncOwnerDataFromLocal$SyncOwner"
                + queue + "FromLocal", false, cl);
        XposedBridge.hookMethod(sync.getDeclaredMethod("getSelectionClause"), new XC_MethodHook() {
            @Override protected void afterHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = config();
                if (!cfg.enabled || param.hasThrowable()) return;
                String stock = (String) param.getResult();
                param.setResult("0");
                try {
                    LoopbackClient.Response reply = LoopbackClient.request(cfg.port, cfg.key, "GET",
                        LoopbackClient.GALLERY_ROLLOUT, null);
                    if (reply.status != 200) return;
                    JSONObject policy = new JSONObject(reply.body);
                    String mode = policy.getString("mode");
                    String[] allow = ids(policy.getJSONArray("allowedAlbumIds"));
                    String[] exclude = ids(policy.getJSONArray("excludedAlbumIds"));
                    if ("rows-v2".equals(mode) || policy.has("rows")) {
                        if (!"rows-v2".equals(mode) || policy.length() != 7
                                || !Boolean.TRUE.equals(policy.get("dedupOnly"))
                                || !Boolean.FALSE.equals(policy.get("allowChanges"))) return;
                        JSONArray selectors = policy.getJSONArray("rows");
                        if (selectors.length() > GalleryWire.MAX_ROWS) return;
                        for (int i = 0; i < allow.length; i++) {
                            if (!(policy.getJSONArray("allowedAlbumIds").get(i) instanceof String)) return;
                        }
                        Object[][] rows = new Object[selectors.length()][];
                        for (int i = 0; i < rows.length; i++) {
                            JSONObject r = selectors.getJSONObject(i);
                            boolean pinned = r.has("stockRowId");
                            if (r.length() != (pinned ? 7 : 6)) return;
                            Object[] row = {r.get("albumId"), r.get("sha1"), r.get("size"),
                                r.get("fileName"), r.get("dateTaken"), r.get("type")};
                            rows[i] = pinned ? java.util.Arrays.copyOf(row, 7) : row;
                            if (pinned) rows[i][6] = r.get("stockRowId");
                        }
                        param.setResult(GalleryWire.restrictRowsV2(stock, queue, allow, exclude,
                            policy.get("version"), rows));
                        return;
                    }
                    // Never let a missing, malformed or mislabeled tuple list fall back to albums.
                    if ("rows".equals(mode) || policy.has("allowedDigests")) {
                        if (!"rows".equals(mode) || !Boolean.TRUE.equals(policy.get("dedupOnly"))
                                || !Boolean.FALSE.equals(policy.get("allowChanges"))) return;
                        JSONArray tuples = policy.getJSONArray("allowedDigests");
                        if (tuples.length() > GalleryWire.MAX_ROWS) return;
                        Object[][] rows = new Object[tuples.length()][];
                        for (int i = 0; i < rows.length; i++) {
                            JSONObject r = tuples.getJSONObject(i);
                            if (r.length() != 3) return;
                            rows[i] = new Object[]{r.get("albumId"), r.get("sha1"), r.get("size")};
                        }
                        param.setResult(GalleryWire.restrictRows(stock, queue, allow, exclude, rows));
                        return;
                    }
                    param.setResult(GalleryWire.restrict(stock, queue, mode, allow, exclude,
                        policy.optBoolean("allowChanges", false), policy.optBoolean("dedupOnly", true)));
                } catch (Throwable ignored) { /* No config -> no push candidates. */ }
            }
        });
    }

    private static void installThumbnail(ClassLoader cl) throws Exception {
        Class<?> type = Class.forName("com.miui.gallery.sdk.download.downloader.AbsThumbnailDownloader", false, cl);
        Class<?> item = Class.forName("com.miui.gallery.sdk.download.assist.RequestItem", false, cl);
        XposedBridge.hookMethod(type.getDeclaredMethod("downloadFileItem", item, JSONObject.class),
            new XC_MethodHook() {
                @Override protected void beforeHookedMethod(MethodHookParam param) {
                    LocalBridgeConfig cfg = config();
                    if (!cfg.enabled || param.args[1] == null) return;
                    JSONObject entry = (JSONObject) param.args[1];
                    if (!entry.optBoolean("isUrl")) return;
                    try {
                        if (entry.has("encryptInfo")) throw new IOException("Encrypted thumbnail unavailable");
                        String path = GalleryWire.mediaPath(cfg.port, entry.getString("data"), true);
                        byte[] jpeg = LoopbackClient.galleryThumb(cfg.port, cfg.key, path);
                        // Feed one item at a time to Gallery's built-in inline decoder,
                        // after request logging. Do not retain Base64 in the batch.
                        param.args[1] = new JSONObject().put("isUrl", false).put("data",
                            android.util.Base64.encodeToString(jpeg, android.util.Base64.NO_WRAP));
                    } catch (Throwable ignored) {
                        // Let the SDK signal a missing URL rather than caching an
                        // invalid host as a permanently broken thumbnail.
                        param.args[1] = null;
                    }
                }
            });
    }

    private static void handleUploadContext(
        LocalBridgeConfig cfg,
        XC_MethodHook.MethodHookParam param,
        Object uploadCtx,
        Object thumbnailInfo,
        Object explicitFile
    ) {
        try {
            boolean thumb = param.args.length == 3;
            if (thumb && (thumbnailInfo == null || explicitFile == null)) {
                throw new IOException("incomplete local thumbnail context");
            }
            if (uploadCtx == null) throw new IOException("missing local context");
            // UploadEncryptInfo.Factory.create(false) is a real (non-null)
            // object. Accept only explicit plaintext; never downgrade E2EE.
            Object encryption = XposedHelpers.callMethod(uploadCtx, "getEncryptInfo");
            if (encryption != null && !Boolean.FALSE.equals(XposedHelpers.callMethod(encryption, "isNeedEncrypt"))) {
                throw new IOException("Encrypted Gallery upload unavailable");
            }
            String contextId = (String) XposedHelpers.callMethod(uploadCtx, "getUploadId");
            Object up = XposedHelpers.callMethod(uploadCtx, "getUploadParam");
            String uploadId, itemId = null;
            if (thumb) {
                if (encryption == null) uploadId = TransferGuard.localId(uploadCtx, thumbnailInfo);
                else {
                    uploadId = (String) XposedHelpers.callMethod(thumbnailInfo, "getUploadId");
                    if (up != null || uploadId == null || !uploadId.matches("upl_[a-f0-9]{24}")
                            || (contextId != null && !contextId.isEmpty() && !uploadId.equals(contextId))) {
                        throw new IOException("Invalid thumbnail binding");
                    }
                }
            } else if (up == null) {
                // The SDK already computed UploadFileInfo. Never let a cached
                // Xiaomi task resume network traffic inside this first pass.
                Object info = param.args[1];
                if (info == null || (contextId != null && !contextId.isEmpty())) {
                    throw new IOException("Invalid Gallery preflight");
                }
                XposedHelpers.callMethod(uploadCtx, "setKssString", XposedHelpers.callMethod(info, "getKssString"));
                XposedHelpers.callMethod(uploadCtx, "setSha1", XposedHelpers.callMethod(info, "getSha1"));
                XposedHelpers.callMethod(uploadCtx, "setNeedRequestUpload", true);
                param.setResult(null);
                return;
            } else {
                JSONObject kss = (JSONObject) XposedHelpers.callMethod(up, "toJsonObject");
                itemId = (String) XposedHelpers.callMethod(up, "getUploadId");
                uploadId = GalleryWire.session(contextId, itemId, kss.getString("galleryItemId"),
                    kss.getString("file_meta"), kss.getString("upload_id"), kss.getString("uploadId"));
            }
            Object localFile = explicitFile != null
                ? explicitFile
                : XposedHelpers.callMethod(uploadCtx, "getLocalFile");
            if (localFile == null) throw new IOException("missing upload source");
            long size = XposedHelpers.getLongField(localFile, "fileSize");
            try (InputStream in = (InputStream) XposedHelpers.callMethod(localFile, "getInputStream")) {
                LoopbackClient.Response resp = LoopbackClient.putStream(
                    cfg.port, cfg.key, "/kss/upload/" + uploadId, in, size);
                if (resp.status != 200) {
                    throw new IOException("gallery kss upload HTTP " + resp.status);
                }
                JSONObject data = new JSONObject(resp.body).optJSONObject("data");
                TransferGuard.finish(uploadCtx, uploadId, data, size, thumb);
                // getCommitUploadURL uses the Gallery item ID. The KSS commit
                // string retains the independent upload session and receipt.
                if (!thumb) XposedHelpers.callMethod(uploadCtx, "setUploadId", itemId);
                HookEntry.log("gallery kss upload ok bytes=" + size);
                param.setResult(null);
            }
        } catch (Throwable e) {
            HookEntry.log("gallery kss upload error: " + e.getClass().getSimpleName());
            param.setThrowable(new IOException("Gallery media transfer unavailable"));
        }
    }

    static String forwardControl(
        LocalBridgeConfig cfg,
        String rawUrl,
        boolean isPost,
        Map<Object, Object> params
    ) throws Exception {
        URL u = new URL(rawUrl);
        String path = u.getPath() + (u.getQuery() != null ? "?" + u.getQuery() : "");
        String form = LoopbackClient.encodeForm(params);
        String pathAndQuery = (!isPost && !form.isEmpty())
            ? (path + (path.contains("?") ? "&" : "?") + form)
            : path;
        LoopbackClient.Response resp = LoopbackClient.request(
            cfg.port, cfg.key, isPost ? "POST" : "GET", pathAndQuery, isPost ? form : null);
        HookEntry.log("gallery redirect " + (isPost ? "POST " : "GET ") + "-> HTTP " + resp.status);
        return GalleryWire.control(u.getPath(), resp.status, resp.body);
    }

    private static Map<Object, Object> nvpListToMap(Object obj) {
        Map<Object, Object> map = new HashMap<>();
        if (!(obj instanceof List)) return map;
        for (Object item : (List<?>) obj) {
            if (item == null) continue;
            try {
                Object name = XposedHelpers.callMethod(item, "getName");
                Object value = XposedHelpers.callMethod(item, "getValue");
                if (name != null && value != null) map.put(String.valueOf(name), String.valueOf(value));
            } catch (Throwable ignored) {}
        }
        return map;
    }

    private static void logPassThrough(String rawUrl) {
        if (rawUrl == null) return;
        if (!rawUrl.contains("micloud.xiaomi.net") && !rawUrl.contains("micloud.preview.n.xiaomi.net")) return;
        try {
            URL u = new URL(rawUrl);
            HookEntry.log("gallery PASS-THROUGH micloud");
        } catch (Throwable ignored) {}
    }
}
