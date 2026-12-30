package io.github.huali.micloud2onedrive.ui;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import java.util.concurrent.TimeUnit;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/** Pure-JDK album filtering, snapshot serialization, and root refresh plumbing. */
public final class NativeAlbumsSync {
    private static final Pattern PACKAGE = Pattern.compile("^[a-zA-Z0-9._]+$");
    private static final Pattern OK_LINE = Pattern.compile("OK:([0-9]+)\\n");
    private static final Pattern ERR_LINE = Pattern.compile("ERR:([A-Z0-9_]+)\\n");
    private static final int MAX_STDOUT = 1024;

    private NativeAlbumsSync() {}

    public static final class AlbumEntry {
        public final String serverId;
        public final String name;
        public final String localPath;
        public final long attributes;

        public AlbumEntry(String serverId, String name, String localPath, long attributes) {
            this.serverId = serverId;
            this.name = name;
            this.localPath = localPath;
            this.attributes = attributes;
        }
    }

    public static final class Result {
        public final boolean ok;
        public final int count;
        public final String code;

        private Result(boolean ok, int count, String code) {
            this.ok = ok;
            this.count = count;
            this.code = code;
        }

        public static Result success(int count) { return new Result(true, count, "OK"); }
        public static Result failure(String code) { return new Result(false, 0, code); }
    }

    public static List<AlbumEntry> filterAndDedupe(List<AlbumEntry> raw) {
        List<AlbumEntry> out = new ArrayList<AlbumEntry>();
        if (raw == null) return out;
        Set<String> seen = new HashSet<String>();
        for (AlbumEntry e : raw) {
            if (e == null || e.serverId == null || e.name == null || e.localPath == null) continue;
            if (e.name.length() == 0 || e.localPath.length() == 0 || e.attributes < 0) continue;
            if ((e.attributes & 1L) != 1L) continue;
            if ("1000".equals(e.serverId) || (e.attributes & 16L) != 0L) continue;
            if (hasControl(e.serverId) || hasControl(e.name) || hasControl(e.localPath)) continue;
            if (e.serverId.length() != 0 && !seen.add(e.serverId)) continue;
            out.add(e);
        }
        return out;
    }

    private static boolean hasControl(String value) {
        for (int i = 0; i < value.length(); i++) {
            char c = value.charAt(i);
            if (c < 0x20 || c == 0x7f) return true;
        }
        return false;
    }

    public static String toSnapshotJson(List<AlbumEntry> raw) {
        List<AlbumEntry> albums = filterAndDedupe(raw);
        StringBuilder b = new StringBuilder(64 + albums.size() * 96);
        b.append("{\"version\":1,\"albums\":[");
        for (int i = 0; i < albums.size(); i++) {
            if (i != 0) b.append(',');
            AlbumEntry e = albums.get(i);
            b.append("{\"serverId\":").append(jsonString(e.serverId));
            b.append(",\"name\":").append(jsonString(e.name));
            b.append(",\"localPath\":").append(jsonString(e.localPath));
            b.append(",\"attributes\":").append(e.attributes).append('}');
        }
        return b.append("]}").toString();
    }

    private static String jsonString(String value) {
        StringBuilder b = new StringBuilder(value.length() + 2).append('"');
        for (int i = 0; i < value.length(); i++) {
            char c = value.charAt(i);
            switch (c) {
                case '"': b.append("\\\""); break;
                case '\\': b.append("\\\\"); break;
                case '/': b.append("\\/"); break;
                case '\b': b.append("\\b"); break;
                case '\f': b.append("\\f"); break;
                case '\n': b.append("\\n"); break;
                case '\r': b.append("\\r"); break;
                case '\t': b.append("\\t"); break;
                default:
                    if (c < 0x20 || c == 0x7f) {
                        String h = Integer.toHexString(c);
                        b.append("\\u");
                        for (int n = h.length(); n < 4; n++) b.append('0');
                        b.append(h);
                    } else {
                        b.append(c);
                    }
            }
        }
        return b.append('"').toString();
    }

    public static String buildRootRefreshScript(String modulePackage) {
        if (modulePackage == null || !PACKAGE.matcher(modulePackage).matches()) {
            throw new IllegalArgumentException("invalid module package");
        }
        // Package name is validated above, and is the only interpolated value.
        return "set +x; umask 077; exec 2>/dev/null\n"
            + "PKG='" + modulePackage + "'\n"
            + "TMP=/data/adb/m2od/.albums-tmp.$$\n"
            + "trap 'rm -rf \"$TMP\"' EXIT\n"
            + "LINES=\"$(pm path \"$PKG\" | sed -n 's/^package://p')\"\n"
            + "[ \"$(printf '%s\\n' \"$LINES\" | awk 'NF { n++ } END { print n+0 }')\" = 1 ] || { printf 'ERR:APK\\n'; exit 1; }\n"
            + "APK=\"$LINES\"\n"
            + "case \"$APK\" in /data/app/*.apk) ;; *) printf 'ERR:APK\\n'; exit 1;; esac\n"
            + "[ -f \"$APK\" ] && [ ! -L \"$APK\" ] || { printf 'ERR:APK\\n'; exit 1; }\n"
            + "mkdir -p /data/adb/m2od || { printf 'ERR:TMP\\n'; exit 1; }\n"
            + "(umask 077; mkdir \"$TMP\") || { printf 'ERR:TMP\\n'; exit 1; }\n"
            + "chmod 0700 \"$TMP\" || { printf 'ERR:TMP\\n'; exit 1; }\n"
            + "DB=/data/data/com.miui.gallery/databases/gallery.db\n"
            + "[ -f \"$DB\" ] && [ ! -L \"$DB\" ] || { printf 'ERR:DB\\n'; exit 1; }\n"
            + "cp -p \"$DB\" \"$TMP/gallery.db\" || { printf 'ERR:COPY\\n'; exit 1; }\n"
            + "for S in -wal -shm; do F=\"$DB$S\"; if [ -f \"$F\" ] && [ ! -L \"$F\" ]; then cp -p \"$F\" \"$TMP/gallery.db$S\" || { printf 'ERR:COPY\\n'; exit 1; }; chmod 0400 \"$TMP/gallery.db$S\" || { printf 'ERR:COPY\\n'; exit 1; }; fi; done\n"
            + "chmod 0400 \"$TMP/gallery.db\" || { printf 'ERR:COPY\\n'; exit 1; }\n"
            + "RESULT=\"$(CLASSPATH=\"$APK\" /system/bin/app_process /system/bin io.github.huali.micloud2onedrive.ui.NativeAlbumsTool \"$TMP/gallery.db\" \"$TMP/out.json\")\"\n"
            + "printf '%s\\n' \"$RESULT\" | grep -Eq '^OK:[0-9]+$' || { printf 'ERR:TOOL\\n'; exit 1; }\n"
            + "[ -s \"$TMP/out.json\" ] || { printf 'ERR:OUTPUT\\n'; exit 1; }\n"
            + "chmod 0600 \"$TMP/out.json\" && chown 0:0 \"$TMP/out.json\" || { printf 'ERR:OUTPUT\\n'; exit 1; }\n"
            + "mv -f \"$TMP/out.json\" /data/adb/m2od/gallery-native-albums.json || { printf 'ERR:MOVE\\n'; exit 1; }\n"
            + "printf 'OK:%s\\n' \"${RESULT#OK:}\"\n";
    }

    public static Result parseResult(String stdout, int exitCode) {
        if (stdout == null || stdout.length() > MAX_STDOUT) return Result.failure("BAD_OUTPUT");
        Matcher ok = OK_LINE.matcher(stdout);
        if (ok.matches()) {
            if (exitCode != 0) return Result.failure("BAD_OUTPUT");
            try {
                long count = Long.parseLong(ok.group(1));
                return count <= Integer.MAX_VALUE ? Result.success((int) count) : Result.failure("BAD_OUTPUT");
            } catch (NumberFormatException ex) {
                return Result.failure("BAD_OUTPUT");
            }
        }
        Matcher err = ERR_LINE.matcher(stdout);
        if (err.matches() && exitCode != 0) return Result.failure(err.group(1));
        return Result.failure("BAD_OUTPUT");
    }

    public static Result refreshOnDevice(String modulePackage) {
        final String script;
        try {
            script = buildRootRefreshScript(modulePackage);
        } catch (IllegalArgumentException ex) {
            return Result.failure("BAD_PACKAGE");
        }
        Process process = null;
        final ByteArrayOutputStream output = new ByteArrayOutputStream();
        final boolean[] overflow = new boolean[] { false };
        try {
            ProcessBuilder pb = new ProcessBuilder("su", "-c", script);
            pb.redirectError(new File("/dev/null"));
            process = pb.start();
            final InputStream in = process.getInputStream();
            final Process p = process;
            Thread reader = new Thread(new Runnable() {
                public void run() {
                    try {
                        byte[] buf = new byte[256];
                        int n;
                        while ((n = in.read(buf)) != -1) {
                            if (output.size() + n > MAX_STDOUT) { overflow[0] = true; break; }
                            output.write(buf, 0, n);
                        }
                    } catch (Exception ignored) {
                        // A bounded, discarded stream is intentionally fail-closed.
                    }
                }
            }, "m2od-albums-result");
            reader.setDaemon(true);
            reader.start();
            if (!process.waitFor(20, TimeUnit.SECONDS)) {
                process.destroyForcibly();
                reader.join(1000);
                return Result.failure("TIMEOUT");
            }
            reader.join(1000);
            if (overflow[0]) return Result.failure("BAD_OUTPUT");
            return parseResult(new String(output.toByteArray(), StandardCharsets.UTF_8), process.exitValue());
        } catch (Exception ex) {
            if (process != null) process.destroyForcibly();
            return Result.failure("EXEC");
        }
    }
}
