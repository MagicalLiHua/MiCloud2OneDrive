package io.github.huali.micloud2onedrive.ui;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.attribute.PosixFilePermissions;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.FutureTask;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.zip.CRC32;
import java.util.zip.ZipEntry;
import java.util.zip.ZipFile;

/**
 * Root-managed lifecycle helper for the bundled m2od-core Go binary
 * (lib/arm64-v8a/libm2od_core.so). Never passes secrets in argv or logs.
 * Operates strictly on /data/adb/m2od/ and /data/adb/service.d/m2od-core.sh.
 */
public final class CoreServiceManager {
    public static final String DATA_DIR = "/data/adb/m2od";
    public static final String SERVICE_SCRIPT = "/data/adb/service.d/m2od-core.sh";
    public static final String CORE_BIN = DATA_DIR + "/bin/m2od-core";
    public static final String KEY_FILE = DATA_DIR + "/local.key";
    public static final String CONFIG_FILE = DATA_DIR + "/m2od-core.json";
    public static final String OAUTH_FILE = DATA_DIR + "/oauth.json";
    public static final int PORT = 16888;

    public static final int TIMEOUT = -2;
    public static final int INVALID_CORE = 10;
    public static final int STOP_TIMEOUT = 11;
    public static final int NOT_READY = 12;

    private static final int ADMIN_TIMEOUT_SEC = 40;
    private static final long MAX_CORE_BYTES = 64L << 20;
    private static final String CORE_ENTRY = "lib/arm64-v8a/libm2od_core.so";
    private static final String STOP_AND_WAIT =
            "pkill -TERM -x m2od-core 2>/dev/null || true\n" +
            "i=0\n" +
            "while pidof m2od-core >/dev/null; do\n" +
            "  [ \"$i\" -lt 20 ] || exit " + STOP_TIMEOUT + "\n" +
            "  sleep 0.5; i=$((i+1))\n" +
            "done\n";

    // Bound the whole retry loop, including a listener that accepts but never responds.
    private static final String WAIT_FOR_HEALTH =
            "pid=$!\n" +
            "toybox timeout 5 /system/bin/sh -c '\n" +
            "  while kill -0 \"$1\" 2>/dev/null; do\n" +
            "    printf \"GET /health HTTP/1.0\\r\\nHost: 127.0.0.1:" + PORT + "\\r\\nConnection: close\\r\\n\\r\\n\" | " +
            "toybox nc -w 1 127.0.0.1 " + PORT + " | toybox grep -q \"^HTTP/1[.][01] 200 \" && exit 0\n" +
            "    sleep 0.25\n" +
            "  done; exit 1\n" +
            "' sh \"$pid\" && kill -0 \"$pid\" 2>/dev/null || exit " + NOT_READY + "\n";

    private static final int MAX_OUT = 32768;

    public static final class Result {
        public final boolean ok;
        public final int exitCode;
        public final String body;

        Result(boolean ok, int exitCode, String body) {
            this.ok = ok;
            this.exitCode = exitCode;
            this.body = body;
        }
    }

    private CoreServiceManager() {}

    public static Result installAndStart(String nativeLibPath, String sourceApkPath) {
        return installAndStart(nativeLibPath, sourceApkPath, null);
    }

    /** Prefer an extracted library; otherwise stage the APK entry in private app cache. */
    public static Result installAndStart(String nativeLibPath, String sourceApkPath, File cacheDir) {
        File staged = null;
        try {
            if (nativeLibPath != null && nativeLibPath.endsWith("/libm2od_core.so")) {
                File lib = new File(nativeLibPath);
                if (lib.isFile() && lib.length() > 0 && lib.length() <= MAX_CORE_BYTES) {
                    return deploy(lib);
                }
            }
            if (sourceApkPath == null || !sourceApkPath.endsWith(".apk")) {
                return new Result(false, INVALID_CORE, "missing_core");
            }
            try (ZipFile apk = new ZipFile(sourceApkPath)) {
                ZipEntry entry = apk.getEntry(CORE_ENTRY);
                if (entry == null || entry.getSize() <= 0 || entry.getSize() > MAX_CORE_BYTES) {
                    return new Result(false, INVALID_CORE, "invalid_core");
                }
                staged = File.createTempFile("m2od-core-", ".tmp", cacheDir);
                Files.setPosixFilePermissions(staged.toPath(), PosixFilePermissions.fromString("rw-------"));
                try (InputStream in = apk.getInputStream(entry);
                     OutputStream out = new FileOutputStream(staged)) {
                    byte[] buffer = new byte[32768];
                    CRC32 crc = new CRC32();
                    long remaining = entry.getSize();
                    int n;
                    while ((n = in.read(buffer)) != -1) {
                        if (n > remaining) throw new IOException("oversized_core");
                        out.write(buffer, 0, n);
                        crc.update(buffer, 0, n);
                        remaining -= n;
                    }
                    if (remaining != 0 || crc.getValue() != entry.getCrc()) {
                        throw new IOException("invalid_core");
                    }
                }
            }
            return deploy(staged);
        } catch (IOException | RuntimeException invalid) {
            return new Result(false, INVALID_CORE, "extract_failed");
        } finally {
            if (staged != null) staged.delete();
        }
    }

    private static Result deploy(File lib) {
        String path = lib.getAbsolutePath();
        if (path.contains("'")) return new Result(false, -1, "invalid_lib_path");
        String script =
            "set -e; umask 077\n" +
            "mkdir -p " + DATA_DIR + "/bin " + DATA_DIR + "/staging /data/adb/service.d\n" +
            "trap 'rm -f " + CORE_BIN + ".tmp' EXIT\n" +
            "cp '" + path + "' " + CORE_BIN + ".tmp\n" +
            "[ -s " + CORE_BIN + ".tmp ] || exit " + INVALID_CORE + "\n" +
            "chmod 0700 " + CORE_BIN + ".tmp\n" +
            "mv " + CORE_BIN + ".tmp " + CORE_BIN + "\n" +
            "if [ ! -f " + CONFIG_FILE + " ]; then\n" +
            "  printf '{\"listenAddr\":\"127.0.0.1:16888\",\"dataDir\":\"" + DATA_DIR + "\",\"provider\":\"onedrive\",\"region\":\"global\"}\\n' > " + CONFIG_FILE + ".tmp\n" +
            "  chmod 0600 " + CONFIG_FILE + ".tmp\n" +
            "  mv " + CONFIG_FILE + ".tmp " + CONFIG_FILE + "\n" +
            "fi\n" +
            "cat > " + SERVICE_SCRIPT + ".tmp <<'SH'\n" +
            "#!/system/bin/sh\n" +
            "while [ \"$(getprop sys.boot_completed)\" != \"1\" ]; do sleep 2; done\n" +
            "sleep 5\n" +
            "[ ! -e " + DATA_DIR + "/service.disabled ] || exit 0\n" +
            "BIN=" + CORE_BIN + "\n" +
            "CFG=" + CONFIG_FILE + "\n" +
            "LOG=" + DATA_DIR + "/m2od-core.log\n" +
            STOP_AND_WAIT +
            "[ ! -e " + DATA_DIR + "/service.disabled ] || exit 0\n" +
            "nohup \"$BIN\" serve --config \"$CFG\" > \"$LOG\" 2>&1 </dev/null &\n" +
            "SH\n" +
            "chmod 0755 " + SERVICE_SCRIPT + ".tmp\n" +
            "mv " + SERVICE_SCRIPT + ".tmp " + SERVICE_SCRIPT + "\n" +
            STOP_AND_WAIT +
            "rm -f " + DATA_DIR + "/service.disabled\n" +
            "nohup " + CORE_BIN + " serve --config " + CONFIG_FILE + " > " + DATA_DIR + "/m2od-core.log 2>&1 </dev/null &\n" +
            WAIT_FOR_HEALTH +
            "echo OK\n";
        return runRoot(script, null, 30);
    }

    public static Result installAndStart(String nativeLibPath) {
        return installAndStart(nativeLibPath, null);
    }

    public static Result stop() {
        return runRoot("set -e; umask 077\n" +
                "mkdir -p " + DATA_DIR + "\n" +
                ": > " + DATA_DIR + "/service.disabled\n" +
                "chmod 0600 " + DATA_DIR + "/service.disabled\n" +
                STOP_AND_WAIT + "echo OK\n", null, 15);
    }

    /** Read-only runtime check returning sanitized 0|1 flags only; never leaks secrets or paths. */
    public static Result inspectRuntime() {
        String script =
            "exec 2>/dev/null; set +x; PATH=/system/bin; export PATH; umask 077\n" +
            "if [ -f " + CORE_BIN + " ] && [ -x " + CORE_BIN + " ]; then echo CORE_BIN=1; else echo CORE_BIN=0; fi\n" +
            "if pidof m2od-core >/dev/null 2>&1; then echo RUNNING=1; else echo RUNNING=0; fi\n" +
            "if [ -f " + SERVICE_SCRIPT + " ] && [ ! -e " + DATA_DIR + "/service.disabled ]; then echo AUTOSTART=1; else echo AUTOSTART=0; fi\n" +
            "if [ -f " + KEY_FILE + " ] && [ ! -L " + KEY_FILE + " ] && [ -s " + KEY_FILE + " ]; then echo KEY=1; else echo KEY=0; fi\n";
        return runRoot(script, null, 20);
    }

    /** Parses a KEY=1 line from inspectRuntime() output. */
    public static boolean parseFlag(String body, String key) {
        if (body == null || key == null || key.isEmpty()) return false;
        String target = key + "=1";
        int start = 0;
        int len = body.length();
        while (start < len) {
            int end = body.indexOf('\n', start);
            if (end < 0) end = len;
            if (body.substring(start, end).trim().equals(target)) return true;
            start = end + 1;
        }
        return false;
    }

    /** Calls an authenticated loopback GET or POST admin endpoint without placing secrets in argv. */
    public static Result adminRequest(String method, String path, String jsonBody) {
        if (!("GET".equals(method) || "POST".equals(method))) {
            return new Result(false, -1, "bad_method");
        }
        if (path == null || !path.startsWith("/local/admin/") || path.contains("\r") || path.contains("\n") || path.contains(" ")) {
            return new Result(false, -1, "bad_path");
        }
        byte[] payload = jsonBody == null ? new byte[0] : jsonBody.getBytes(StandardCharsets.UTF_8);
        // Stream body through cat and hold stdin open until the full HTTP response
        // arrives; otherwise toybox nc sends TCP half-close FIN immediately on EOF,
        // which causes Go net/http to cancel r.Context() during outbound netprobe/OAuth.
        String cmd =
            "exec 2>/dev/null; set +x; PATH=/system/bin; export PATH; umask 077\n" +
            "[ -f " + KEY_FILE + " ] && [ ! -L " + KEY_FILE + " ] || exit 1\n" +
            "KEY=$(toybox tr -d '\\r\\n' < " + KEY_FILE + ")\n" +
            "{ printf '" + method + " " + path + " HTTP/1.1\\r\\nHost: 127.0.0.1:" + PORT + "\\r\\n" +
            "Connection: close\\r\\nContent-Type: application/json\\r\\nContent-Length: " + payload.length + "\\r\\n" +
            "X-MiCloud-Local-Key: %s\\r\\n\\r\\n' \"$KEY\"; cat; } | " +
            "toybox timeout " + ADMIN_TIMEOUT_SEC + " /system/bin/toybox nc -w " +
            ADMIN_TIMEOUT_SEC + " 127.0.0.1 " + PORT + "\n";
        Result result = runRoot(cmd, payload, ADMIN_TIMEOUT_SEC, true);
        // timeout may report 124 or the terminated child's SIGTERM status.
        if (result.exitCode == 124 || result.exitCode == 143) return timeout();
        return result;
    }

    private static Result timeout() {
        return new Result(false, TIMEOUT, "timeout");
    }

    private static boolean httpResponseComplete(byte[] data) {
        int split = -1;
        for (int i = 0; i + 3 < data.length; i++) {
            if (data[i] == '\r' && data[i + 1] == '\n' && data[i + 2] == '\r' && data[i + 3] == '\n') {
                split = i;
                break;
            }
        }
        if (split < 0) return false;
        String head = new String(data, 0, split, StandardCharsets.UTF_8);
        int contentLength = -1;
        for (String line : head.split("\r\n")) {
            if (line.regionMatches(true, 0, "Content-Length:", 0, 15)) {
                try {
                    contentLength = Integer.parseInt(line.substring(15).trim());
                } catch (NumberFormatException ignored) {
                    return false;
                }
                break;
            }
        }
        return contentLength >= 0 && data.length >= split + 4 + contentLength;
    }

    private static Result runRoot(String script, byte[] stdinBytes, int timeoutSec) {
        return runRoot(script, stdinBytes, timeoutSec, false);
    }

    private static Result runRoot(String script, byte[] stdinBytes, int timeoutSec, boolean holdStdin) {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(timeoutSec);
        Process p = null;
        OutputStream stdin = null;
        try {
            p = new ProcessBuilder("su", "-c", script)
                .redirectError(new File("/dev/null"))
                .start();
            stdin = p.getOutputStream();
            final OutputStream outRef = stdin;
            if (stdinBytes == null || stdinBytes.length == 0) {
                if (!holdStdin) {
                    stdin.close();
                    stdin = null;
                }
            } else {
                // A large import can fill the pipe while su is waiting for approval.
                FutureTask<Void> write = new FutureTask<>(() -> {
                    outRef.write(stdinBytes);
                    outRef.flush();
                    if (!holdStdin) outRef.close();
                    return null;
                });
                new Thread(write, "m2od-admin-input").start();
                write.get(deadline - System.nanoTime(), TimeUnit.NANOSECONDS);
                if (!holdStdin) stdin = null;
            }
            try (InputStream in = p.getInputStream()) {
                ByteArrayOutputStream buf = new ByteArrayOutputStream();
                byte[] chunk = new byte[2048];
                boolean done = false;
                for (;;) {
                    if (System.nanoTime() >= deadline) return timeout();
                    int avail = in.available();
                    if (avail > 0) {
                        int n = in.read(chunk, 0, Math.min(avail, chunk.length));
                        if (n < 0) break;
                        if (buf.size() + n > MAX_OUT) return new Result(false, -3, "too_large");
                        buf.write(chunk, 0, n);
                        if (holdStdin && stdin != null && httpResponseComplete(buf.toByteArray())) {
                            try { stdin.close(); } catch (IOException ignored) {}
                            stdin = null;
                        }
                    } else if (done) {
                        break;
                    } else {
                        done = p.waitFor(50, TimeUnit.MILLISECONDS);
                    }
                }
                int rc = p.exitValue();
                return new Result(rc == 0, rc, buf.toString(StandardCharsets.UTF_8.name()));
            }
        } catch (TimeoutException expired) {
            return timeout();
        } catch (InterruptedException ie) {
            Thread.currentThread().interrupt();
            return new Result(false, -4, "interrupted");
        } catch (IOException | ExecutionException | RuntimeException e) {
            return new Result(false, -5, "exec_failed");
        } finally {
            if (stdin != null) {
                try { stdin.close(); } catch (IOException ignored) {}
            }
            if (p != null) p.destroy();
        }
    }
}
