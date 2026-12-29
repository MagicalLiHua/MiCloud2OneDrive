package io.github.huali.micloud2onedrive;

import android.content.Context;
import android.net.Uri;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.ParcelFileDescriptor;
import android.os.ProxyFileDescriptorCallback;
import android.os.SystemClock;
import android.os.storage.StorageManager;
import android.system.ErrnoException;
import android.system.OsConstants;
import de.robv.android.xposed.XC_MethodHook;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.XposedHelpers;
import java.io.FileDescriptor;
import java.io.IOException;
import java.lang.reflect.Method;
import java.util.LinkedHashMap;
import java.util.Map;
import org.json.JSONObject;

/**
 * Keep the local key out of the player, URI and intent. Only the in-process
 * player may consume a fresh local playinfo result. The player dup()s the FD
 * before returning; its reads, including seeks, reach authenticated Range GETs.
 */
final class GalleryPlayback {
    private static final Map<String, Grant> recent = new LinkedHashMap<>();
    private static final class Grant {
        final long size;
        final long issued = SystemClock.elapsedRealtime();
        Grant(long size) { this.size = size; }
    }

    static void install(ClassLoader cl) throws Exception {
        Class<?> operation = Class.forName("com.miui.gallery.video.online.PlayUrlOperation", false, cl);
        Method get = operation.getDeclaredMethod("getPlayInfoRequest", String.class);
        if (get.getReturnType() != String.class) throw new IOException("Playback profile mismatch");
        Class<?> player = Class.forName("org.videolan.libvlc.VlcMediaPlayer", false, cl);
        Method source = player.getDeclaredMethod("setDataSource", Context.class, Uri.class, Map.class);
        Method byFd = player.getDeclaredMethod("setDataSource", FileDescriptor.class);
        byFd.setAccessible(true);
        XposedBridge.hookMethod(source, new XC_MethodHook() {
            @Override protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = GalleryHooks.config();
                String url = String.valueOf(param.args[1]);
                if (!cfg.enabled || !url.startsWith(cfg.endpoint + "/")) return;
                try {
                    String path = GalleryWire.mediaPath(cfg.port, url, false);
                    Grant g;
                    synchronized (recent) { g = recent.get(url); }
                    if (g == null || SystemClock.elapsedRealtime() - g.issued > 300000) {
                        throw new IOException("Unbound local media");
                    }
                    Context context = (Context) param.args[0];
                    XposedHelpers.setObjectField(param.thisObject, "mContext", context);
                    try (ParcelFileDescriptor fd = open(context, new LoopbackClient.GalleryReader(
                            cfg.port, cfg.key, path, g.size))) {
                        byFd.invoke(param.thisObject, fd.getFileDescriptor());
                    }
                    param.setResult(null);
                } catch (Throwable ignored) {
                    param.setThrowable(new IOException("Local player unavailable"));
                }
            }
        });
        // Stock logs the whole response. Bind the URL before the player sees
        // it, and never put keys or bearer capabilities in the response.
        XposedBridge.hookMethod(get, new XC_MethodHook() {
            @Override protected void beforeHookedMethod(MethodHookParam param) {
                LocalBridgeConfig cfg = GalleryHooks.config();
                if (!cfg.enabled) return;
                try {
                    String id = (String) param.args[0];
                    if (id == null || !id.matches("[1-9][0-9]{0,18}")) throw new IOException();
                    JSONObject result = new JSONObject(GalleryHooks.forwardControl(cfg, cfg.endpoint
                        + "/mic/gallery/v3/user/full/video/" + id + "/playinfo", false, null));
                    if (result.getInt("code") != 0) throw new IOException();
                    JSONObject data = result.getJSONObject("data");
                    String url = data.getString("play_url");
                    String path = GalleryWire.mediaPath(cfg.port, url, false);
                    String sha = data.getString("sha1");
                    long size = data.getLong("size");
                    if (!sha.matches("[a-f0-9]{40}") || size <= 0 || data.has("encryptInfo")
                            || !(path.equals("/cloudpier-content/" + id)
                            || path.equals("/kss/download/fid_" + sha.substring(0,24)))) throw new IOException();
                    synchronized (recent) {
                        if (recent.size() >= 16) recent.remove(recent.keySet().iterator().next());
                        recent.put(url, new Grant(size));
                    }
                    param.setResult(new JSONObject().put("play_url", url).toString());
                } catch (Throwable ignored) {
                    param.setResult(null);
                }
            }
        });
    }

    private static ParcelFileDescriptor open(Context context, LoopbackClient.GalleryReader reader)
            throws IOException {
        HandlerThread io = new HandlerThread("GalleryMediaRead", android.os.Process.THREAD_PRIORITY_DEFAULT);
        io.start();
        try {
            return context.getSystemService(StorageManager.class).openProxyFileDescriptor(
                ParcelFileDescriptor.MODE_READ_ONLY, new ProxyFileDescriptorCallback() {
                    @Override public long onGetSize() { return reader.size; }
                    @Override public int onRead(long pos, int length, byte[] out) throws ErrnoException {
                        try {
                            return reader.read(pos, length, out);
                        } catch (IOException error) {
                            throw new ErrnoException("read", OsConstants.EIO);
                        }
                    }
                    @Override public void onRelease() { io.quitSafely(); }
                }, new Handler(io.getLooper()));
        } catch (IOException | RuntimeException error) {
            io.quitSafely();
            throw error;
        }
    }
}
