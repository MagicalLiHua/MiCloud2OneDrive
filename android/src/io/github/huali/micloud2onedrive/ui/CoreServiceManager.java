package io.github.huali.micloud2onedrive.ui;

import java.io.ByteArrayOutputStream;
import java.io.EOFException;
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
    public static final String PROXY_DIR = DATA_DIR + "/proxy";
    public static final String PROXY_SCRIPT = "/data/adb/service.d/m2od-proxy.sh";
    public static final String PROXY_PROVIDER = PROXY_DIR + "/providers/onedrive.yaml";
    public static final String PROXY_DISABLED = PROXY_DIR + "/service.disabled";
    public static final String CORE_BIN = DATA_DIR + "/bin/m2od-core";
    public static final String KEY_FILE = DATA_DIR + "/local.key";
    public static final String CONFIG_FILE = DATA_DIR + "/m2od-core.json";
    public static final String OAUTH_FILE = DATA_DIR + "/oauth.json";
    public static final int PORT = 16888;

    public static final int TIMEOUT = -2;
    public static final int INVALID_CORE = 10;
    public static final int STOP_TIMEOUT = 11;
    public static final int NOT_READY = 12;
    public static final int ROLLED_BACK = 13;

    private static final int ADMIN_TIMEOUT_SEC = 40;
    private static final long MAX_CORE_BYTES = 64L << 20;
    private static final String CORE_ENTRY = "lib/arm64-v8a/libm2od_core.so";
    private static final String STOP_AND_WAIT =
            "pkill -TERM -x m2od-core 2>/dev/null || true\n" +
            "i=0\n" +
            "while pidof m2od-core >/dev/null; do\n" +
            "  [ \"$i\" -lt 60 ] || exit " + STOP_TIMEOUT + "\n" +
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
            "' sh \"$pid\" && kill -0 \"$pid\" 2>/dev/null\n";

    private static final int MAX_OUT = 32768;

    public static final class Result {
        public final boolean ok;
        public final int exitCode;
        public final String body;
        public final HttpResponse http;

        Result(boolean ok, int exitCode, String body) {
            this(ok, exitCode, body, null);
        }

        private Result(boolean ok, int exitCode, String body, HttpResponse http) {
            this.http = http;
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
        // Allow two full drains and both health checks.
        return runRoot(deploymentScript(path), null, 90);
    }

    static String deploymentScript(String path) {
        return "set -e; umask 077\n" +
            "BIN=" + CORE_BIN + "\n" +
            "SERVICE=" + SERVICE_SCRIPT + "\n" +
            "DISABLED=" + DATA_DIR + "/service.disabled\n" +
            "PROMOTED=0 HAD_OLD_BIN=0 HAD_SERVICE=0 HAD_DISABLED=0 DEPLOY_OK=0\n" +
            "start_core() {\n" +
            "  LOG=" + DATA_DIR + "/m2od-core.log\n" +
            "  if [ -f \"$LOG\" ] && [ \"$(wc -c < \"$LOG\" 2>/dev/null || echo 0)\" -gt 2097152 ]; then mv -f \"$LOG\" \"$LOG.old\"; fi\n" +
            "  nohup " + CORE_BIN + " serve --config " + CONFIG_FILE + " > \"$LOG\" 2>&1 </dev/null &\n" +
            WAIT_FOR_HEALTH +
            "}\n" +
            // Link, never move, the recovery copy: even a second failed deploy must keep it.
            "restore() {\n" +
            "  [ \"$1\" -ef \"$2\" ] || { ln \"$1\" \"$2.tmp\" && mv -f \"$2.tmp\" \"$2\"; }\n" +
            "}\n" +
            "cleanup() {\n" +
            "  trap ':' HUP INT TERM\n" +
            "  set +e\n" +
            "  rm -f \"$BIN.new\" \"$BIN.tmp\" \"$SERVICE.tmp\" " + CONFIG_FILE + ".tmp\n" +
            "  [ \"$DEPLOY_OK\" = 0 ] && [ \"$PROMOTED\" = 1 ] || return 0\n" +
            "  restored=1\n" +
            "  if [ \"$HAD_DISABLED\" = 1 ]; then touch \"$DISABLED\"; else rm -f \"$DISABLED\"; fi || restored=0\n" +
            "  if [ \"$HAD_SERVICE\" = 1 ]; then restore \"$BIN.service.bak\" \"$SERVICE\"; else rm -f \"$SERVICE\"; fi || restored=0\n" +
            "  if [ \"$HAD_OLD_BIN\" = 1 ]; then restore \"$BIN.bak\" \"$BIN\"; else rm -f \"$BIN\"; fi || restored=0\n" +
            "  rm -f \"$BIN.tmp\" \"$SERVICE.tmp\"\n" +
            // Restore disk state before waiting for an unhealthy process to drain.
            STOP_AND_WAIT +
            "  if [ \"$restored\" = 1 ] && [ \"$HAD_OLD_BIN\" = 1 ] && [ -x \"$BIN\" ] && start_core; then exit " + ROLLED_BACK + "; fi\n" +
            "  exit " + NOT_READY + "\n" +
            "}\n" +
            "trap cleanup EXIT\n" +
            "trap 'exit 1' HUP INT TERM\n" +
            "mkdir -p " + DATA_DIR + "/bin " + DATA_DIR + "/staging /data/adb/service.d\n" +
            "rm -f \"$BIN.new\" \"$SERVICE.tmp\" " + CONFIG_FILE + ".tmp\n" +
            "cp '" + path + "' " + CORE_BIN + ".new\n" +
            "[ -s " + CORE_BIN + ".new ] || exit " + INVALID_CORE + "\n" +
            "chmod 0700 " + CORE_BIN + ".new\n" +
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
            "if [ -f \"$LOG\" ] && [ \"$(wc -c < \"$LOG\" 2>/dev/null || echo 0)\" -gt 2097152 ]; then mv -f \"$LOG\" \"$LOG.old\"; fi\n" +
            "nohup \"$BIN\" serve --config \"$CFG\" > \"$LOG\" 2>&1 </dev/null &\n" +
            "SH\n" +
            // An interrupted deployment may have left an unverified live binary.
            "if [ -f \"$BIN\" ] && [ ! -e \"$BIN.bak\" ]; then ln \"$BIN\" \"$BIN.bak\"; fi\n" +
            "if [ -f \"$SERVICE\" ] && [ ! -e \"$BIN.service.bak\" ]; then ln \"$SERVICE\" \"$BIN.service.bak\"; fi\n" +
            "if [ -f \"$BIN.bak\" ]; then HAD_OLD_BIN=1; fi\n" +
            "if [ -f \"$BIN.service.bak\" ]; then HAD_SERVICE=1; fi\n" +
            "if [ -e \"$DISABLED\" ]; then HAD_DISABLED=1; fi\n" +
            STOP_AND_WAIT +
            // Arm rollback before the rename so a signal cannot slip between them.
            "PROMOTED=1\n" +
            "mv -f \"$BIN.new\" \"$BIN\"\n" +
            "start_core || exit " + NOT_READY + "\n" +
            "chmod 0755 \"$SERVICE.tmp\"\n" +
            "mv -f \"$SERVICE.tmp\" \"$SERVICE\"\n" +
            "rm -f \"$DISABLED\"\n" +
            "DEPLOY_OK=1\n" +
            "rm -f \"$BIN.bak\" \"$BIN.service.bak\"\n" +
            "echo OK\n";
    }

    public static Result installAndStart(String nativeLibPath) {
        return installAndStart(nativeLibPath, null);
    }

    public static Result stop() {
        return runRoot("set -e; umask 077\n" +
                "mkdir -p " + DATA_DIR + "\n" +
                ": > " + DATA_DIR + "/service.disabled\n" +
                "chmod 0600 " + DATA_DIR + "/service.disabled\n" +
                STOP_AND_WAIT + "echo OK\n", null, 45);
    }

    /** Read-only runtime check returning sanitized 0|1 flags only; never leaks secrets or paths. */
    public static Result inspectRuntime() {
        String script =
            "exec 2>/dev/null; set +x; PATH=/system/bin; export PATH; umask 077\n" +
            "if [ -f " + CORE_BIN + " ] && [ -x " + CORE_BIN + " ]; then echo CORE_BIN=1; else echo CORE_BIN=0; fi\n" +
            "if pidof m2od-core >/dev/null 2>&1; then echo RUNNING=1; else echo RUNNING=0; fi\n" +
            "if [ -f " + SERVICE_SCRIPT + " ] && [ ! -e " + DATA_DIR + "/service.disabled ]; then echo AUTOSTART=1; else echo AUTOSTART=0; fi\n" +
            "if [ -f " + KEY_FILE + " ] && [ ! -L " + KEY_FILE + " ] && [ -s " + KEY_FILE + " ]; then echo KEY=1; else echo KEY=0; fi\n" +
            "if [ -x " + PROXY_SCRIPT + " ] && [ -x " + PROXY_DIR + "/mihomo ]; then echo PROXY_INSTALLED=1; else echo PROXY_INSTALLED=0; fi\n" +
            "if " + PROXY_SCRIPT + " status >/dev/null 2>&1; then echo PROXY_RUNNING=1; else echo PROXY_RUNNING=0; fi\n" +
            "if [ -e " + PROXY_DISABLED + " ]; then echo PROXY_DISABLED=1; else echo PROXY_DISABLED=0; fi\n" +
            "if [ -f " + PROXY_PROVIDER + " ] && [ ! -L " + PROXY_PROVIDER + " ]; then\n" +
            "  n=$(grep -cE '^[[:space:]]*-[[:space:]]' " + PROXY_PROVIDER + " 2>/dev/null || echo 0)\n" +
            "  echo PROXY_NODES=$n\n" +
            "else echo PROXY_NODES=0; fi\n";
        return runRoot(script, null, 20);
    }

    /** Controls standalone TUN-less proxy without ever reading config or provider files. */
    public static Result controlProxy(String action) {
        if (!("start".equals(action) || "stop".equals(action) || "restart".equals(action))) {
            return new Result(false, -1, "bad_action");
        }
        String script;
        if ("stop".equals(action)) {
            script = "set -e; umask 077\n" +
                    "mkdir -p " + PROXY_DIR + "\n" +
                    ": > " + PROXY_DISABLED + "\n" +
                    "chmod 0600 " + PROXY_DISABLED + "\n" +
                    PROXY_SCRIPT + " stop\n";
        } else {
            script = "set -e; umask 077\n" +
                    "rm -f " + PROXY_DISABLED + "\n" +
                    PROXY_SCRIPT + " " + action + "\n";
        }
        return runRoot(script, null, 30);
    }

    /** Parses an integer KEY=N line from inspectRuntime() output, returning fallback on missing/invalid. */
    public static int parseIntFlag(String body, String key, int fallback) {
        if (body == null || key == null || key.isEmpty()) return fallback;
        String prefix = key + "=";
        int start = 0;
        int len = body.length();
        while (start < len) {
            int end = body.indexOf('\n', start);
            if (end < 0) end = len;
            String line = body.substring(start, end).trim();
            if (line.startsWith(prefix)) {
                try {
                    return Math.max(0, Integer.parseInt(line.substring(prefix.length()).trim()));
                } catch (NumberFormatException ignored) {
                    return fallback;
                }
            }
            start = end + 1;
        }
        return fallback;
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
            "{ toybox timeout " + ADMIN_TIMEOUT_SEC + " /system/bin/toybox nc -w " +
            // Signal nc EOF even when the shell still waits on cat. NUL is not valid JSON.
            ADMIN_TIMEOUT_SEC + " 127.0.0.1 " + PORT + "; rc=$?; printf '\\000'; exit \"$rc\"; }\n";
        Result result = runRoot(cmd, payload, ADMIN_TIMEOUT_SEC, true);
        // timeout may report 124 or the terminated child's SIGTERM status.
        if (result.exitCode == 124 || result.exitCode == 143) return timeout();
        return result;
    }

    private static Result timeout() {
        return new Result(false, TIMEOUT, "timeout");
    }

    public static final class HttpResponse {
        public final int status;
        public final String body;

        private HttpResponse(int status, byte[] data, int offset, int length) {
            this.status = status;
            this.body = new String(data, offset, length, StandardCharsets.UTF_8);
        }
    }

    public static HttpResponse parseHttpResponse(byte[] wire) throws IOException {
        HttpResponse response = parseFrame(wire, true);
        if (response == null) throw new EOFException("incomplete_http");
        return response;
    }

    // One bounded response. null means more bytes (or EOF for close framing) are needed.
    static HttpResponse parseFrame(byte[] data, boolean eof) throws IOException {
        if (data.length > MAX_OUT) throw new IOException("too_large");
        // One character per byte: chunk boundaries may split a UTF-8 code point.
        String wire = new String(data, StandardCharsets.ISO_8859_1);
        int pos = 0;
        while (true) {
            int end = wire.indexOf("\r\n\r\n", pos);
            if (end < 0) return null;
            String[] lines = wire.substring(pos, end).split("\r\n");
            if (!lines[0].matches("HTTP/1\\.[01] [1-5][0-9]{2}(?: .*|$)")) throw new IOException("status");
            int status = Integer.parseInt(lines[0].substring(9, 12));
            pos = end + 4;
            if (status < 200 && status != 101 && (pos < data.length || !eof)) continue;
            boolean empty = status < 200 || status == 204 || status == 304;
            long length = -1;
            boolean chunked = false;
            for (int i = 1; i < lines.length; i++) {
                String line = lines[i];
                int colon = line.indexOf(':');
                if (colon <= 0 || !line.substring(0, colon).matches("[!#$%&'*+.^_`|~0-9a-zA-Z-]+")) {
                    throw new IOException("header");
                }
                String value = line.substring(colon + 1).trim();
                if (line.regionMatches(true, 0, "Content-Length:", 0, 15)) {
                    if (length >= 0 || chunked || !value.matches("[0-9]{1,19}")) throw new IOException("length");
                    try {
                        length = Long.parseLong(value);
                    } catch (NumberFormatException overflow) {
                        throw new IOException("length");
                    }
                } else if (line.regionMatches(true, 0, "Transfer-Encoding:", 0, 18)) {
                    if (length >= 0 || chunked || !"chunked".equalsIgnoreCase(value)) throw new IOException("encoding");
                    chunked = true;
                }
            }
            if (empty) length = 0;
            else if (chunked) return parseChunks(status, data, wire, pos);
            else if (length < 0) {
                if (!eof) return null;
                length = data.length - pos;
            }
            if (length > MAX_OUT - pos) throw new IOException("too_large");
            if (length > data.length - pos) return null;
            if (length < data.length - pos) throw new IOException("trailing_bytes");
            return new HttpResponse(status, data, pos, (int) length);
        }
    }

    private static HttpResponse parseChunks(int status, byte[] data, String wire, int pos) throws IOException {
        ByteArrayOutputStream body = new ByteArrayOutputStream();
        while (true) {
            int end = wire.indexOf("\r\n", pos);
            if (end < 0) return null;
            String size = wire.substring(pos, end);
            int semi = size.indexOf(';');
            if (semi >= 0) size = size.substring(0, semi);
            if (!size.matches("[0-9a-fA-F]{1,16}")) throw new IOException("chunk_size");
            long n;
            try {
                n = Long.parseLong(size, 16);
            } catch (NumberFormatException overflow) {
                throw new IOException("chunk_size");
            }
            pos = end + 2;
            if (n == 0) {
                while (true) {
                    end = wire.indexOf("\r\n", pos);
                    if (end < 0) return null;
                    if (end == pos) break;
                    if (wire.substring(pos, end).indexOf(':') <= 0) throw new IOException("trailer");
                    pos = end + 2;
                }
                if (pos + 2 != data.length) throw new IOException("trailing_bytes");
                return new HttpResponse(status, body.toByteArray(), 0, body.size());
            }
            if (n > MAX_OUT - pos - 2) throw new IOException("too_large");
            if (pos + n + 2 > data.length) return null;
            body.write(data, pos, (int) n);
            pos += (int) n;
            if (!wire.startsWith("\r\n", pos)) throw new IOException("chunk_end");
            pos += 2;
        }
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
                        if (n == 0) continue;
                        boolean peerClosed = holdStdin && chunk[n - 1] == 0;
                        if (peerClosed) n--;
                        if (buf.size() + n > MAX_OUT) return new Result(false, -3, "too_large");
                        buf.write(chunk, 0, n);
                        if (holdStdin && stdin != null && (peerClosed || parseFrame(buf.toByteArray(), false) != null)) {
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
                HttpResponse http = holdStdin && rc == 0 ? parseHttpResponse(buf.toByteArray()) : null;
                return new Result(rc == 0, rc, buf.toString(StandardCharsets.UTF_8.name()), http);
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
