package io.github.huali.micloud2onedrive;

import android.app.Application;
import android.content.Context;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import java.io.File;
import java.io.InputStream;
import java.lang.reflect.Field;
import java.net.URL;
import java.util.Map;
import org.json.JSONArray;
import org.json.JSONObject;

/**
 * Thin opt-in hooks inside com.miui.cloudbackup (M1):
 *   1. Routes appbackupapi / statusapi control-plane requests through LoopbackClient -> micloudd.
 *   2. Routes KssMasterRef (y2.d) file upload/download streams directly to micloudd (bypassing KSS RC4).
 *   3. Reports HAVESPACE in CheckSpaceTask when enabled so Xiaomi's full 5 GB quota does not block backup.
 *
 * Strictly inactive until shared_prefs/micloud2od_bridge.xml sets enabled=true + valid loopback endpoint/key.
 */
final class CloudBackupHooks {
    private static volatile Context appContext;

    private CloudBackupHooks() {}

    static void install(ClassLoader cl) {
        final ProfileResolver profile;
        try {
            profile = ProfileResolver.resolveCloudBackup(cl);
        } catch (Throwable e) {
            HookEntry.log("PROFILE_MISMATCH (fail-closed, zero hooks attached): " + e.getClass().getSimpleName());
            return;
        }
        HookEntry.log("verified profile=" + profile.id);

        // Capture Application context safely without reading any private app data
        XposedHelpers.findAndHookMethod(Application.class, "onCreate", new XC_MethodHook() {
            @Override
            protected void afterHookedMethod(MethodHookParam param) {
                if (param.thisObject instanceof Context) {
                    appContext = (Context) param.thisObject;
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    HookEntry.log("context ready; bridge enabled=" + cfg.enabled);
                }
            }
        });

        // 1. Unified MiCloud Request redirect (d2.f.l = GET, d2.f.m = POST)
        //    Covers AccountHttpClient$c (appbackupapi + statusapi) AND La2/a;.i (PDC v4.1 SYSTEM_SETTINGS).
        XC_MethodHook httpHook = new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                String rawUrl = (String) param.args[0];
                if (rawUrl == null || rawUrl.isEmpty()) return;
                if (!shouldRedirect(rawUrl)) {
                    logUnredirectedMiCloud(rawUrl);
                    return;
                }
                // Verified against d2.f.{l,m,f}, AccountHttpClient$c, and La2/a;.h:
                //   arg[0] = url, arg[1] = headers, arg[2] = params, arg[3] = cookies
                @SuppressWarnings("unchecked")
                Map<Object, Object> params = (Map<Object, Object>) param.args[2];
                boolean isPost = "m".equals(param.method.getName());
                try {
                    URL u = new URL(rawUrl);
                    String path = u.getPath() + (u.getQuery() != null ? "?" + u.getQuery() : "");
                    String form = LoopbackClient.encodeForm(params);
                    String pathAndQuery = (!isPost && !form.isEmpty())
                        ? (path + (path.contains("?") ? "&" : "?") + form)
                        : path;
                    LoopbackClient.Response resp = LoopbackClient.request(
                        cfg.port, cfg.key, isPost ? "POST" : "GET", pathAndQuery, isPost ? form : null);
                    HookEntry.log("redirect " + (isPost ? "POST " : "GET ") + "-> HTTP " + resp.status);
                    if (resp.status >= 200 && resp.status < 600) {
                        param.setResult(resp.body);
                    } else {
                        param.setThrowable(new java.io.IOException("micloudd loopback HTTP " + resp.status + " (fail-closed)"));
                    }
                } catch (Throwable e) {
                    HookEntry.log("loopback control error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new java.io.IOException("micloudd loopback error (fail-closed)", e));
                }
            }
        };
        XposedBridge.hookMethod(profile.requestGet, httpHook);
        XposedBridge.hookMethod(profile.requestPost, httpHook);

        // 2. Data-plane upload stream bypass (y2.d.h(x2.g, a0.l))
        XposedBridge.hookMethod(profile.kssUpload, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                try {
                    Object req = param.args[0];
                    Object uploadHolder = XposedHelpers.callMethod(req, "n"); // x2.h
                    if (uploadHolder == null) return; // pre-upload hash calculation: let original y2.d.h run
                    String uploadId = (String) XposedHelpers.callMethod(uploadHolder, "a");
                    if (uploadId == null || uploadId.isEmpty()) return;
                    Object fileBody = XposedHelpers.callMethod(req, "g"); // a0.b
                    if (fileBody == null) return;
                    long size = XposedHelpers.getLongField(fileBody, "c");
                    try (InputStream in = (InputStream) XposedHelpers.callMethod(fileBody, "b")) {
                        LoopbackClient.Response resp = LoopbackClient.putStream(
                            cfg.port, cfg.key, "/kss/upload/" + uploadId, in, size);
                        if (resp.status != 200) {
                            throw new IllegalStateException("kss upload HTTP " + resp.status);
                        }
                        JSONObject data = new JSONObject(resp.body).optJSONObject("data");
                        String commitMeta = data == null ? "{}" : data.optString("commitMeta", "{}");
                        String kssCommit = new JSONObject()
                            .put("file_meta", uploadId)
                            .put("commit_metas", new JSONArray().put(commitMeta))
                            .toString();
                        // Verified live against Lx2/a;.c() + Lx2/g;.{p,u,s}:
                        //   s(false) = upload done, p(kssCommitJson) -> field h (kss JSON), u(uploadId) -> field i (uploadId)
                        XposedHelpers.callMethod(req, "s", false);
                        XposedHelpers.callMethod(req, "p", kssCommit);
                        XposedHelpers.callMethod(req, "u", uploadId);
                        HookEntry.log("kss upload ok bytes=" + size);
                        param.setResult(null);
                    }
                } catch (Throwable e) {
                    HookEntry.log("kss upload hook error: " + e.getClass().getSimpleName());
                    param.setThrowable(e);
                }
            }
        });

        // 3. Data-plane download stream bypass (y2.d.b(U.d, x2.b, x2.d, x2.e, boolean))
        XposedBridge.hookMethod(profile.kssDownload, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                try {
                    Object dlTarget = param.args[0]; // U.d
                    Object dlReq = param.args[1];    // x2.b
                    JSONObject json = (JSONObject) XposedHelpers.callMethod(dlReq, "e");
                    if (json == null) return;
                    JSONObject kss = json.optJSONObject("kss");
                    String dlUrl = kss != null
                        ? kss.optString("downloadUrl", "")
                        : json.optString("downloadUrl", "");
                    if (!dlUrl.startsWith(cfg.endpoint + "/kss/download/")) return;
                    String path = dlUrl.substring(cfg.endpoint.length());
                    File dest = (File) XposedHelpers.getObjectField(dlTarget, "a");
                    int code = LoopbackClient.downloadToFile(cfg.port, cfg.key, path, dest);
                    if (code != 200) {
                        throw new IllegalStateException("kss download HTTP " + code);
                    }
                    HookEntry.log("kss download ok");
                    param.setResult(null);
                } catch (Throwable e) {
                    HookEntry.log("kss download hook error: " + e.getClass().getSimpleName());
                    param.setThrowable(e);
                }
            }
        });

        // 4. Space check gate override when bridge is explicitly enabled
        XposedHelpers.findAndHookMethod(profile.checkSpaceTaskClass, "doInBackground", Void[].class, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                try {
                    Field f = profile.checkSpaceTaskClass.getDeclaredField("HAVESPACE");
                    f.setAccessible(true);
                    param.setResult(f.getInt(null));
                } catch (Throwable ignored) {}
            }
        });
    }

    private static boolean shouldRedirect(String rawUrl) {
        if (rawUrl == null || rawUrl.isEmpty()) return false;
        return rawUrl.startsWith("https://appbackupapi.micloud.xiaomi.net/mic/appbackup/")
            || rawUrl.startsWith("http://appbackupapi.micloud.preview.n.xiaomi.net/mic/appbackup/")
            || rawUrl.startsWith("https://statusapi.micloud.xiaomi.net/mic/status/v2")
            || rawUrl.startsWith("https://pdc.micloud.xiaomi.net/mic/pdc/")
            || rawUrl.startsWith("http://pdcapi.micloud.preview.n.xiaomi.net/mic/pdc/");
    }

    private static void logUnredirectedMiCloud(String rawUrl) {
        if (!rawUrl.contains("micloud.xiaomi.net") && !rawUrl.contains("micloud.preview.n.xiaomi.net")) return;
        try {
            URL u = new URL(rawUrl);
            HookEntry.log("PASS-THROUGH micloud");
        } catch (Throwable ignored) {}
    }
}
