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
 * Thin opt-in hooks inside com.android.soundrecorder 7.8.9.3 (M4).
 * Routes Request.execute (/mic/pdc/, /mic/open/pdc/, /mic/sfs/, /mic/file/v2/, /mic/status/v2)
 * and KssMasterRef.{upload, download} to local micloudd.
 * Strictly inactive until shared_prefs/micloud2od_bridge.xml sets enabled=true.
 */
final class SoundRecorderHooks {
    private static volatile Context appContext;

    private SoundRecorderHooks() {}

    static void install(ClassLoader cl) {
        final ProfileResolver.SoundRecorderProfile profile;
        try {
            profile = ProfileResolver.resolveSoundRecorder(cl);
        } catch (Throwable e) {
            HookEntry.log("RECORDER PROFILE_MISMATCH (fail-closed): " + e.getClass().getSimpleName());
            return;
        }
        HookEntry.log("verified profile=" + profile.id);

        XposedHelpers.findAndHookMethod(Application.class, "onCreate", new XC_MethodHook() {
            @Override
            protected void afterHookedMethod(MethodHookParam param) {
                if (param.thisObject instanceof Context) {
                    appContext = (Context) param.thisObject;
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    HookEntry.log("recorder context ready; bridge enabled=" + cfg.enabled);
                }
            }
        });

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
                    HookEntry.log("recorder redirect " + (isPost ? "POST " : "GET ") + "-> HTTP " + resp.status);
                    if (resp.status >= 200 && resp.status < 600) {
                        param.setResult(resp.body);
                    } else {
                        param.setThrowable(new IOException("micloudd loopback HTTP " + resp.status));
                    }
                } catch (Throwable e) {
                    HookEntry.log("recorder Request.execute error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd recorder error (fail-closed)", e));
                }
            }
        });

        // KssMasterRef.upload(UploadContext, t0.m) — t0.b.{c (long size), c() (InputStream)}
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
                    long size = XposedHelpers.getLongField(localFile, "c");
                    try (InputStream in = (InputStream) XposedHelpers.callMethod(localFile, "c")) {
                        LoopbackClient.Response resp = LoopbackClient.putStream(
                            cfg.port, cfg.key, "/kss/upload/" + uploadId, in, size);
                        if (resp.status != 200) {
                            throw new IOException("recorder kss upload HTTP " + resp.status);
                        }
                        JSONObject data = new JSONObject(resp.body).optJSONObject("data");
                        TransferGuard.finish(uploadCtx, uploadId, data, size, false);
                        HookEntry.log("recorder kss upload ok bytes=" + size);
                        param.setResult(null);
                    }
                } catch (Throwable e) {
                    HookEntry.log("recorder kss upload error: " + e.getClass().getSimpleName());
                    param.setThrowable(e);
                }
            }
        });

        // KssMasterRef.download(m0.e, DownloadParameter, MiCloudFileListener, MiCloudTransferStopper, boolean)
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
                    File dest = (File) XposedHelpers.getObjectField(dlFile, "a");
                    if (dest == null) {
                        throw new IOException("recorder kss download missing target file (fail-closed)");
                    }
                    int code = LoopbackClient.downloadToFile(cfg.port, cfg.key, path, dest);
                    if (code != 200) {
                        throw new IOException("recorder kss download HTTP " + code);
                    }
                    HookEntry.log("recorder kss download ok");
                    param.setResult(null);
                } catch (Throwable e) {
                    HookEntry.log("recorder kss download error: " + e.getClass().getSimpleName());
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
            return path.startsWith("/mic/pdc/")
                || path.startsWith("/mic/open/pdc/")
                || path.startsWith("/mic/sfs/")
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
            HookEntry.log("recorder PASS-THROUGH micloud");
        } catch (Throwable ignored) {}
    }
}
