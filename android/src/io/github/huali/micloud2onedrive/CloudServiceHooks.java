package io.github.huali.micloud2onedrive;

import android.app.Application;
import android.content.Context;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import java.io.IOException;
import java.net.URL;
import java.util.LinkedHashMap;
import java.util.Map;
import org.json.JSONArray;
import org.json.JSONObject;

/**
 * Thin opt-in hooks inside com.miui.cloudservice 1.12.0.10.50 (0.6.0):
 * Redirects /mic/status/v2/* quota/overview/level/config calls through micloudd
 * so Settings and system apps display real OneDrive storage space.
 * Strictly inactive until shared_prefs/micloud2od_bridge.xml sets enabled=true.
 * Never intercepts account auth, finddevice, or passwords.
 */
final class CloudServiceHooks {
    private static final String RECORDS_DETAIL_PATH = "/mic/status/v2/user/records/detail";
    private static final ThreadLocal<Boolean> IN_RECORDS_MERGE = new ThreadLocal<Boolean>() {
        @Override
        protected Boolean initialValue() {
            return Boolean.FALSE;
        }
    };
    private static volatile Context appContext;

    private CloudServiceHooks() {}

    static void install(ClassLoader cl) {
        final ProfileResolver.CloudServiceProfile profile;
        try {
            profile = ProfileResolver.resolveCloudService(cl);
        } catch (Throwable e) {
            HookEntry.log("CLOUDSERVICE PROFILE_MISMATCH (fail-closed): " + e.getClass().getSimpleName());
            return;
        }
        HookEntry.log("verified profile=" + profile.id);

        XposedHelpers.findAndHookMethod(Application.class, "onCreate", new XC_MethodHook() {
            @Override
            protected void afterHookedMethod(MethodHookParam param) {
                if (param.thisObject instanceof Context) {
                    appContext = (Context) param.thisObject;
                    LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                    HookEntry.log("cloudservice context ready; bridge enabled=" + cfg.enabled);
                }
            }
        });

        XposedBridge.hookMethod(profile.requestExec, new XC_MethodHook() {
            @Override
            protected void beforeHookedMethod(MethodHookParam param) {
                if (Boolean.TRUE.equals(IN_RECORDS_MERGE.get())) return;
                LocalBridgeConfig cfg = LocalBridgeConfig.load(appContext);
                if (!cfg.enabled) return;
                String rawUrl = (String) param.args[0];
                if (!shouldRedirect(rawUrl)) {
                    logPassThrough(rawUrl);
                    return;
                }
                boolean isPost = !"GET".equalsIgnoreCase(String.valueOf(param.args[1]));
                // X3.f.f(url, method, headers, params, cookies, authToken)
                @SuppressWarnings("unchecked")
                Map<Object, Object> params = (Map<Object, Object>) param.args[3];
                try {
                    URL u = new URL(rawUrl);
                    String rawPath = u.getPath() == null ? "" : u.getPath();
                    String path = rawPath + (u.getQuery() != null ? "?" + u.getQuery() : "");
                    String form = LoopbackClient.encodeForm(params);
                    String pathAndQuery = (!isPost && !form.isEmpty())
                        ? (path + (path.contains("?") ? "&" : "?") + form)
                        : path;
                    if (RECORDS_DETAIL_PATH.equals(rawPath)) {
                        handleRecordsDetail(param, cfg, isPost, pathAndQuery, isPost ? form : null);
                        return;
                    }
                    LoopbackClient.Response resp = LoopbackClient.request(
                        cfg.port, cfg.key, isPost ? "POST" : "GET", pathAndQuery, isPost ? form : null);
                    HookEntry.log("cloudservice redirect " + (isPost ? "POST " : "GET ") + "-> HTTP " + resp.status);
                    if (resp.status >= 200 && resp.status < 600) {
                        param.setResult(resp.body);
                    } else {
                        param.setThrowable(new IOException("micloudd loopback HTTP " + resp.status));
                    }
                } catch (Throwable e) {
                    HookEntry.log("cloudservice request error (fail-closed): " + e.getClass().getSimpleName());
                    param.setThrowable(new IOException("micloudd cloudservice error (fail-closed)", e));
                }
            }
        });
    }

    private static void handleRecordsDetail(
            XC_MethodHook.MethodHookParam param,
            LocalBridgeConfig cfg,
            boolean isPost,
            String pathAndQuery,
            String body) {
        String localBody = null;
        Throwable localErr = null;
        try {
            LoopbackClient.Response resp = LoopbackClient.request(
                cfg.port, cfg.key, isPost ? "POST" : "GET", pathAndQuery, body);
            if (resp.status >= 200 && resp.status < 300 && resp.body != null) {
                localBody = resp.body;
            } else {
                localErr = new IOException("micloudd loopback HTTP " + resp.status);
            }
        } catch (Throwable e) {
            localErr = e;
        }

        String nativeBody = null;
        Throwable nativeErr = null;
        IN_RECORDS_MERGE.set(Boolean.TRUE);
        try {
            Object res = XposedBridge.invokeOriginalMethod(param.method, param.thisObject, param.args);
            if (res instanceof String) {
                nativeBody = (String) res;
            }
        } catch (Throwable e) {
            nativeErr = e;
        } finally {
            IN_RECORDS_MERGE.set(Boolean.FALSE);
        }

        String merged = mergeRecordsDetail(localBody, nativeBody);
        if (merged != null) {
            HookEntry.log("cloudservice records/detail merged (local=" + (localBody != null) + ", native=" + (nativeBody != null) + ")");
            param.setResult(merged);
            return;
        }
        HookEntry.log("cloudservice records/detail merge failed (fail-closed)");
        if (localErr != null) {
            param.setThrowable(new IOException("micloudd records/detail error", localErr));
        } else if (nativeErr != null) {
            param.setThrowable(nativeErr);
        } else {
            param.setThrowable(new IOException("micloudd records/detail empty"));
        }
    }

    private static String mergeRecordsDetail(String localBody, String nativeBody) {
        JSONObject localJson = parseOkJson(localBody);
        JSONObject nativeJson = parseOkJson(nativeBody);
        if (localJson == null && nativeJson == null) return null;
        if (localJson == null) return nativeBody;
        if (nativeJson == null) return localBody;
        try {
            JSONObject localData = localJson.optJSONObject("data");
            JSONObject nativeData = nativeJson.optJSONObject("data");
            if (localData == null) return nativeBody;
            if (nativeData == null) return localBody;
            Map<String, JSONObject> byType = new LinkedHashMap<String, JSONObject>();
            putCountList(byType, nativeData.optJSONArray("countList"));
            // OneDrive-managed types (gallery, recorder, and note once backfilled) override Xiaomi native counts.
            putCountList(byType, localData.optJSONArray("countList"));
            JSONArray mergedList = new JSONArray();
            for (JSONObject entry : byType.values()) {
                mergedList.put(entry);
            }
            localData.put("countList", mergedList);
            localJson.put("data", localData);
            return localJson.toString();
        } catch (Throwable ignored) {
            return localBody;
        }
    }

    private static JSONObject parseOkJson(String raw) {
        if (raw == null || raw.isEmpty()) return null;
        try {
            JSONObject obj = new JSONObject(raw);
            return obj.optInt("code", -1) == 0 ? obj : null;
        } catch (Throwable ignored) {
            return null;
        }
    }

    private static void putCountList(Map<String, JSONObject> map, JSONArray arr) {
        if (arr == null) return;
        for (int i = 0; i < arr.length(); i++) {
            JSONObject entry = arr.optJSONObject(i);
            if (entry == null) continue;
            String type = entry.optString("type", "");
            if (!type.isEmpty()) {
                map.put(type, entry);
            }
        }
    }

    private static boolean shouldRedirect(String rawUrl) {
        if (rawUrl == null || rawUrl.isEmpty()) return false;
        try {
            URL u = new URL(rawUrl);
            String host = u.getHost() == null ? "" : u.getHost().toLowerCase();
            String path = u.getPath() == null ? "" : u.getPath();
            boolean isMiCloud = host.endsWith(".micloud.xiaomi.net") || host.endsWith(".micloud.preview.n.xiaomi.net");
            if (!isMiCloud) return false;
            return path.startsWith("/mic/status/v2");
        } catch (Throwable ignored) {
            return false;
        }
    }

    private static void logPassThrough(String rawUrl) {
        if (rawUrl == null) return;
        if (!rawUrl.contains("micloud.xiaomi.net") && !rawUrl.contains("micloud.preview.n.xiaomi.net")) return;
        try {
            URL u = new URL(rawUrl);
            if (u.getPath() != null && u.getPath().startsWith("/mic/status/")) {
                HookEntry.log("cloudservice PASS-THROUGH micloud");
            }
        } catch (Throwable ignored) {}
    }
}
