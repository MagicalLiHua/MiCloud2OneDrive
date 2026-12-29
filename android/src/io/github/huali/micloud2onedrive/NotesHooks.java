package io.github.huali.micloud2onedrive;

import android.app.Application;
import android.content.Context;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.net.URL;
import java.util.Map;
import org.json.JSONObject;

/**
 * Thin opt-in hooks inside com.miui.notes 2.4.0.9 (M4).
 * Routes Request.execute (/mic/note/, /mic/todo/, /mic/pdc/, /mic/open/pdc/, /mic/file/v2/, /mic/status/v2)
 * and KssMasterRef.{upload, download} to local micloudd.
 * Strictly inactive until shared_prefs/micloud2od_bridge.xml sets enabled=true.
 */
final class NotesHooks {
    private static volatile Context appContext;
    private static volatile NotesMediaBridge localMedia;

    private NotesHooks() {}

    static void install(ClassLoader cl) {
        final ProfileResolver.NotesProfile profile;
        try {
            profile = ProfileResolver.resolveNotes(cl);
        } catch (Throwable e) {
            HookEntry.log("NOTES PROFILE_MISMATCH (fail-closed): " + e.getClass().getSimpleName());
            return;
        }
        HookEntry.log("verified profile=" + profile.id);

        XposedHelpers.findAndHookMethod(Application.class, "onCreate", new XC_MethodHook() {
            @Override
            protected void afterHookedMethod(MethodHookParam param) {
                if (param.thisObject instanceof Context) {
                    appContext = (Context) param.thisObject;
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    HookEntry.log("notes context ready; bridge enabled=" + cfg.enabled);
                }
            }
        });

        // Resolve the additional ABI independently so an incompatible media SDK
        // does not disable the already verified text/metadata adapter.
        try {
            final NotesMediaBridge media = new NotesMediaBridge(cl);
            XposedBridge.hookMethod(media.uploadMethod, new XC_MethodHook() {
                @Override protected void beforeHookedMethod(MethodHookParam param) {
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    if (!cfg.enabled) return;
                    try {
                        param.setResult(media.upload(cfg.port, cfg.key, param.args[0]));
                        HookEntry.log("notes attachment upload verified");
                    } catch (Throwable ignored) {
                        param.setThrowable(new IOException("Local attachment upload unavailable"));
                    }
                }
            });
            XposedBridge.hookMethod(media.downloadMethod, new XC_MethodHook() {
                @Override protected void beforeHookedMethod(MethodHookParam param) {
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    if (!cfg.enabled) return;
                    try {
                        param.setResult(media.download(cfg.port, cfg.key, (String) param.args[0],
                            (String) param.args[1], (File) param.args[2]));
                        HookEntry.log("notes attachment download verified");
                    } catch (Throwable ignored) {
                        param.setThrowable(new IOException("Local attachment download unavailable"));
                    }
                }
            });
            localMedia = media;
            HookEntry.log("notes attachment profile ready");
            HookEntry.log("notes attachment publisher ready=" + LoopbackClient.publisherReady());
        } catch (Throwable ignored) {
            HookEntry.log("NOTES_MEDIA PROFILE_MISMATCH");
        }

        XposedBridge.hookMethod(profile.requestExecute, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                String rawUrl = (String) param.args[0];
                if (!shouldRedirect(rawUrl)) {
                    logPassThrough(rawUrl);
                    return;
                }
                boolean isPost = !"GET".equalsIgnoreCase(String.valueOf(param.args[1]));
                // Request.execute(url, method, headers, params, cookies, authToken)
                @SuppressWarnings("unchecked")
                Map<Object, Object> params = (Map<Object, Object>) param.args[3];
                try {
                    URL u = new URL(rawUrl);
                    String path = u.getPath() + (u.getQuery() != null ? "?" + u.getQuery() : "");
                    String form = LoopbackClient.encodeForm(params);
                    String pathAndQuery = (!isPost && !form.isEmpty())
                        ? (path + (path.contains("?") ? "&" : "?") + form)
                        : path;
                    LoopbackClient.Response resp = LoopbackClient.request(
                        cfg.port, cfg.key, isPost ? "POST" : "GET", pathAndQuery, isPost ? form : null);
                    HookEntry.log("notes redirect " + (isPost ? "POST " : "GET ") + "-> HTTP " + resp.status);
                    if (resp.status >= 200 && resp.status < 600) {
                        param.setResult(resp.body);
                        // A separate, opt-in recovery of bridge-owned objects.
                        // Never alter the account check or the vendor reply.
                        if (!isPost && resp.status == 200 && u.getPath().startsWith("/mic/note/v3/")) {
                            NotesLocalRestore.onPull(appContext, cfg, localMedia);
                        }
                    } else {
                        param.setThrowable(new IOException("micloudd loopback HTTP " + resp.status));
                    }
                } catch (Throwable e) {
                    HookEntry.log("notes Request.execute error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd notes error (fail-closed)", e));
                }
            }
        });

        XposedBridge.hookMethod(profile.kssUpload, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                try {
                    Object uploadCtx = param.args[0];
                    if (uploadCtx == null) throw new IOException("missing local context");
                    String uploadId = TransferGuard.localId(uploadCtx, null);
                    if (uploadId == null) return; // SDK first hash pass only
                    Object localFile = XposedHelpers.callMethod(uploadCtx, "getLocalFile");
                    if (localFile == null) throw new IOException("missing upload source");
                    long size = XposedHelpers.getLongField(localFile, "fileSize");
                    try (InputStream in = (InputStream) XposedHelpers.callMethod(localFile, "getInputStream")) {
                        LoopbackClient.Response resp = LoopbackClient.putStream(
                            cfg.port, cfg.key, "/kss/upload/" + uploadId, in, size);
                        if (resp.status != 200) {
                            throw new IOException("notes kss upload HTTP " + resp.status);
                        }
                        JSONObject data = new JSONObject(resp.body).optJSONObject("data");
                        TransferGuard.finish(uploadCtx, uploadId, data, size, false);
                        HookEntry.log("notes kss upload ok bytes=" + size);
                        param.setResult(null);
                    }
                } catch (Throwable e) {
                    HookEntry.log("notes kss upload error: " + e.getClass().getSimpleName());
                    param.setThrowable(e);
                }
            }
        });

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
                    String dlUrl = kss != null
                        ? kss.optString("downloadUrl", "")
                        : json.optString("downloadUrl", "");
                    if (!dlUrl.startsWith(cfg.endpoint + "/kss/download/")) throw new IOException("non-local KSS download");
                    String path = dlUrl.substring(cfg.endpoint.length());
                    File dest = (File) XposedHelpers.getObjectField(dlFile, "innerCacheFile");
                    if (dest == null) {
                        throw new IOException("notes kss download missing innerCacheFile (fail-closed)");
                    }
                    int code = LoopbackClient.downloadToFile(cfg.port, cfg.key, path, dest);
                    if (code != 200) {
                        throw new IOException("notes kss download HTTP " + code);
                    }
                    HookEntry.log("notes kss download ok");
                    param.setResult(null);
                } catch (Throwable e) {
                    HookEntry.log("notes kss download error: " + e.getClass().getSimpleName());
                    param.setThrowable(e);
                }
            }
        });
    }

    private static boolean shouldRedirect(String rawUrl) {
        if (rawUrl == null || rawUrl.isEmpty()) return false;
        try {
            URL u = new URL(rawUrl);
            String host = u.getHost() == null ? "" : u.getHost().toLowerCase();
            String path = u.getPath() == null ? "" : u.getPath();
            boolean isMiCloud = host.endsWith(".micloud.xiaomi.net") || host.endsWith(".micloud.preview.n.xiaomi.net");
            if (!isMiCloud) return false;
            return path.startsWith("/mic/note/")
                || path.startsWith("/mic/todo/")
                || path.startsWith("/mic/pdc/")
                || path.startsWith("/mic/open/pdc/")
                || path.startsWith("/mic/file/v2/")
                || path.startsWith("/mic/status/v2");
        } catch (Throwable ignored) {
            return false;
        }
    }

    private static void logPassThrough(String rawUrl) {
        if (rawUrl == null) return;
        if (!rawUrl.contains("micloud.xiaomi.net") && !rawUrl.contains("micloud.preview.n.xiaomi.net")) return;
        try {
            URL u = new URL(rawUrl);
            HookEntry.log("notes PASS-THROUGH micloud");
        } catch (Throwable ignored) {}
    }
}
