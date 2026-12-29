package io.github.huali.micloud2onedrive;

import android.content.Context;
import android.content.SharedPreferences;

/**
 * Reads per-process opt-in bridge configuration from shared_prefs/micloud2od_bridge.xml.
 * Defaults strictly to disabled so installing the module never alters live Xiaomi Cloud
 * until the user explicitly enables it with a valid loopback endpoint and capability key.
 */
final class LocalBridgeConfig {
    private static final String PREF = "micloud2od_bridge";

    final boolean enabled;
    final String endpoint;
    final int port;
    final String key;

    private LocalBridgeConfig(boolean enabled, String endpoint, int port, String key) {
        this.enabled = enabled;
        this.endpoint = endpoint;
        this.port = port;
        this.key = key;
    }

    static LocalBridgeConfig load(Context ctx) {
        if (ctx == null) return disabled();
        try {
            Context app = ctx.getApplicationContext();
            SharedPreferences sp = (app != null ? app : ctx).getSharedPreferences(PREF, Context.MODE_PRIVATE);
            boolean enabled = sp.getBoolean("enabled", false);
            String endpoint = sp.getString("endpoint", "").trim();
            String key = sp.getString("key", "").trim();
            if (!enabled || !endpoint.startsWith("http://127.0.0.1:") || key.length() < 16) {
                return disabled();
            }
            String rest = endpoint.substring("http://127.0.0.1:".length());
            int slash = rest.indexOf('/');
            String portStr = slash >= 0 ? rest.substring(0, slash) : rest;
            int port = Integer.parseInt(portStr);
            if (port <= 0 || port > 65535) return disabled();
            return new LocalBridgeConfig(true, "http://127.0.0.1:" + port, port, key);
        } catch (Throwable ignored) {
            return disabled();
        }
    }

    static LocalBridgeConfig disabled() {
        return new LocalBridgeConfig(false, "", -1, "");
    }
}
