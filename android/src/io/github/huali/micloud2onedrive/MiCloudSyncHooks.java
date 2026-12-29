package io.github.huali.micloud2onedrive;

import android.app.Application;
import android.content.Context;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import java.io.IOException;
import java.net.URL;
import java.util.Map;

/**
 * Thin opt-in hooks inside com.miui.micloudsync 1.12.0.2.10 (M5):
 * Covers all 6 core sync adapters (Contacts, CallLog, SMS/MMS, AntiSpam, Calendar, PersonalAssistant)
 * via single Request.execute equivalent: e0.f.g(String, e0.e$a, Map, Map, Map, W.b).
 * Strictly inactive until shared_prefs/micloud2od_bridge.xml sets enabled=true.
 * Never touches com.miui.passwords, com.xiaomi.finddevice, or com.xiaomi.account.
 */
final class MiCloudSyncHooks {
    private static volatile Context appContext;

    private MiCloudSyncHooks() {}

    static void install(ClassLoader cl) {
        final ProfileResolver.MiCloudSyncProfile profile;
        try {
            profile = ProfileResolver.resolveMiCloudSync(cl);
        } catch (Throwable e) {
            HookEntry.log("MICLOUDSYNC PROFILE_MISMATCH (fail-closed): " + e.getClass().getSimpleName());
            return;
        }
        HookEntry.log("verified profile=" + profile.id);

        XposedHelpers.findAndHookMethod(Application.class, "onCreate", new XC_MethodHook() {
            @Override
            protected void afterHookedMethod(MethodHookParam param) {
                if (param.thisObject instanceof Context) {
                    appContext = (Context) param.thisObject;
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    HookEntry.log("micloudsync context ready; bridge enabled=" + cfg.enabled);
                }
            }
        });

        XposedBridge.hookMethod(profile.requestExec, new XC_MethodHook() {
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
                // e0.f.g(url, method, headers, params, cookies, authToken)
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
                    HookEntry.log("sync redirect " + (isPost ? "POST " : "GET ") + "-> HTTP " + resp.status);
                    if (resp.status >= 200 && resp.status < 600) {
                        param.setResult(resp.body);
                    } else {
                        param.setThrowable(new IOException("micloudd loopback HTTP " + resp.status));
                    }
                } catch (Throwable e) {
                    HookEntry.log("sync request error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd sync error (fail-closed)", e));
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
            // SMS and CallLog pass straight through to native Xiaomi Cloud (5 GB)
            // instead of hitting default-closed OneDrive guards.
            return path.startsWith("/mic/contact/")
                || path.startsWith("/mic/micard/")
                || path.startsWith("/mic/card/")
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
            HookEntry.log("sync PASS-THROUGH micloud");
        } catch (Throwable ignored) {}
    }
}
