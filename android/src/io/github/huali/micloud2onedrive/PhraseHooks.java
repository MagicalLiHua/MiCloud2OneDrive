package io.github.huali.micloud2onedrive;

import android.app.Application;
import android.content.Context;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import java.io.IOException;
import java.net.URL;
import java.util.HashMap;
import java.util.Map;

/**
 * Thin opt-in hooks inside com.miui.phrase (M2, pure PDC v4.1).
 * Verified contract: LR0/f;.b(String url, int method, HashMap params)
 *   method == 1 -> GET, method == 2 -> POST.
 * Strictly inactive until shared_prefs/micloud2od_bridge.xml sets enabled=true.
 */
final class PhraseHooks {
    private static volatile Context appContext;

    private PhraseHooks() {}

    static void install(ClassLoader cl) {
        final ProfileResolver.PhraseProfile profile;
        try {
            profile = ProfileResolver.resolvePhrase(cl);
        } catch (Throwable e) {
            HookEntry.log("PHRASE PROFILE_MISMATCH (fail-closed): " + e.getClass().getSimpleName());
            return;
        }
        HookEntry.log("verified profile=" + profile.id);

        XposedHelpers.findAndHookMethod(Application.class, "onCreate", new XC_MethodHook() {
            @Override
            protected void afterHookedMethod(MethodHookParam param) {
                if (param.thisObject instanceof Context) {
                    appContext = (Context) param.thisObject;
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    HookEntry.log("phrase context ready; bridge enabled=" + cfg.enabled);
                }
            }
        });

        XposedBridge.hookMethod(profile.requestExec, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                String rawUrl = (String) param.args[0];
                if (rawUrl == null || rawUrl.isEmpty()) return;
                if (!shouldRedirect(rawUrl)) {
                    if (rawUrl.contains("micloud.xiaomi.net") || rawUrl.contains("micloud.preview.n.xiaomi.net")) {
                        try {
                            URL u = new URL(rawUrl);
                            HookEntry.log("phrase PASS-THROUGH micloud");
                        } catch (Throwable ignored) {}
                    }
                    return;
                }
                int methodCode = (Integer) param.args[1];
                boolean isPost = methodCode != 1;
                @SuppressWarnings("unchecked")
                Map<Object, Object> params = (Map<Object, Object>) param.args[2];
                try {
                    URL u = new URL(rawUrl);
                    String path = u.getPath() + (u.getQuery() != null ? "?" + u.getQuery() : "");
                    String form = LoopbackClient.encodeForm(params);
                    String pathAndQuery = (!isPost && !form.isEmpty())
                        ? (path + (path.contains("?") ? "&" : "?") + form)
                        : path;
                    LoopbackClient.Response resp = LoopbackClient.request(
                        cfg.port, cfg.key, isPost ? "POST" : "GET", pathAndQuery, isPost ? form : null);
                    HookEntry.log("phrase redirect " + (isPost ? "POST " : "GET ") + "-> HTTP " + resp.status);
                    if (resp.status >= 200 && resp.status < 600) {
                        param.setResult(resp.body);
                    } else {
                        param.setThrowable(new IOException("micloudd loopback HTTP " + resp.status + " (fail-closed)"));
                    }
                } catch (Throwable e) {
                    HookEntry.log("phrase loopback error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd phrase loopback error (fail-closed)", e));
                }
            }
        });
    }

    private static boolean shouldRedirect(String rawUrl) {
        return rawUrl.startsWith("https://pdc.micloud.xiaomi.net/mic/pdc/")
            || rawUrl.startsWith("http://pdcapi.micloud.preview.n.xiaomi.net/mic/pdc/")
            || rawUrl.startsWith("https://statusapi.micloud.xiaomi.net/mic/status/v2");
    }
}
