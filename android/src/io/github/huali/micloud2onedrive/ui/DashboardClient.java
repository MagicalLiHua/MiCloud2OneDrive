package io.github.huali.micloud2onedrive.ui;

import android.util.JsonReader;
import android.util.JsonToken;
import android.util.JsonWriter;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.io.StringReader;
import java.io.StringWriter;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.EnumMap;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.TimeUnit;

/** A single read-only sample. The root helper handles authentication, not the app. */
public final class DashboardClient {
    public enum State { IDLE, READY, DENIED, OFFLINE, UNAVAILABLE, TIMEOUT, INVALID }
    public enum Code {
        MICLOUDD_DOWN("同步服务离线"), CLOUDPIERD_DOWN("云端网关离线"),
        SERVICE_UNKNOWN("部分服务状态未上报"), KILL_SWITCH("已启用紧急暂停"),
        SYNC_OFF("相册同步已关闭"), GALLERY_FAILED("部分项目同步失败"),
        GALLERY_STUCK("有项目等待超过一小时"), GALLERY_UNKNOWN("相册统计未上报"),
        QUOTA_FULL("云端空间已用尽"), QUOTA_LOW("云端剩余空间不足 5%"),
        AUTH_TTL("授权即将到期或已过期"), GRAPH_ROOT_TTL("根目录授权即将到期或已过期"),
        CACHE_FULL("本地缓存已满");
        public final String label;
        Code(String label) { this.label = label; }
    }

    public static final class Alert {
        public final Code code;
        public final String severity;
        private Alert(Code code, String severity) { this.code = code; this.severity = severity; }
    }

    public enum Service {
        GALLERY("com.miui.gallery.cloud.provider", "相册", true),
        RECORDS("records", "录音机", true),
        NOTES("notes", "笔记", true),
        SMS("sms", "短信", false),
        CALL_LOG("call_log", "通话记录", false),
        CONTACTS("com.android.contacts", "联系人", false),
        AUTOFILL("miui.autofill", "自动填充", false);

        private final String authority;
        public final String label;
        public final boolean oneDrive;

        Service(String authority, String label, boolean oneDrive) {
            this.authority = authority;
            this.label = label;
            this.oneDrive = oneDrive;
        }
    }

    public enum Health { OK, SYNCING, WAITING, ERROR, UNKNOWN }

    public static final class ServiceStatus {
        public final Health health;
        public final String lastSuccess;

        private ServiceStatus(String state, String msg, String lastSuccess) {
            this.lastSuccess = lastSuccess.trim();
            switch (state) {
                case "ACTIVE": case "SYNCING": case "RUNNING":
                    health = Health.SYNCING; break;
                case "PENDING": case "WAITING": case "BACKOFF": case "QUEUED":
                    health = Health.WAITING; break;
                case "ERROR": case "FAILURE": case "FAILED": case "FAIL":
                    health = Health.ERROR; break;
                case "OK": case "SUCCESS": case "SUCCESSFUL":
                    health = Health.OK; break;
                default:
                    if (msg.equalsIgnoreCase("success")) health = Health.OK;
                    else if (msg.matches("(?i)fail(ed|ure)?|.*error|exception")) health = Health.ERROR;
                    else if (state.equals("IDLE") && !this.lastSuccess.isEmpty()) health = Health.OK;
                    else health = Health.UNKNOWN;
            }
        }
    }

    // Shared by awk (ERE) and Java. Require a clock, not an arbitrary numeric ID.
    private static final String SUCCESS_TIME =
            "(([0-9]{4}-)?[0-9]{2}-[0-9]{2} +)?[0-9]{2}:[0-9]{2}(:[0-9]{2}([.][0-9]{1,9})?)?";

    private static String serviceSummary() {
        StringBuilder authorities = new StringBuilder();
        for (Service service : Service.values()) {
            if (authorities.length() > 0) authorities.append(' ');
            authorities.append(service.authority);
        }
        // Only fixed constants enter the script. Neither raw dumps nor account fields
        // cross the su pipe. HyperOS 4 prints each authority on Total and state/msg/
        // lastSuccess two lines below on Yestr; check the authority line and up to 3
        // following lines. A missing/slow dumpsys must not block the HTTP request.
        return "toybox timeout 3 /system/bin/dumpsys content | /system/bin/awk '\n" +
                "function pick(line, key, pat,   s, re) {\n" +
                "  re = \"(^|[[:space:],{])\" key \"=\" pat \"([[:space:],}]|$)\";\n" +
                "  if (!match(line, re)) return \"\";\n" +
                "  s = substr(line, RSTART, RLENGTH);\n" +
                "  sub(\"^[[:space:],{]*\" key \"=\", \"\", s);\n" +
                "  sub(\"[[:space:],}]$\", \"\", s);\n" +
                "  return s;\n" +
                "}\n" +
                "function emit(a, line,   st, ms, ls) {\n" +
                "  if (a in seen) return;\n" +
                "  st = pick(line, \"state\", \"[A-Z]{1,32}\");\n" +
                "  ms = pick(line, \"msg\", \"[a-zA-Z0-9_]{1,64}\");\n" +
                "  ls = pick(line, \"lastSuccess\", \"([0-9]{4}-)?[0-9]{2}-[0-9]{2} +[0-9]{2}:[0-9]{2}(:[0-9]{2}([.][0-9]{1,9})?)?\");\n" +
                "  sub(\"[.][0-9]+$\", \"\", ls);\n" +
                "  if (st != \"\" || ms != \"\" || ls != \"\") {\n" +
                "    seen[a] = 1;\n" +
                "    print \"SVC:\" a \"|\" st \"|\" ms \"|\" ls;\n" +
                "  }\n" +
                "}\n" +
                "BEGIN {\n" +
                "  n = split(\"" + authorities + "\", list, \" \");\n" +
                "  for (i = 1; i <= n; i++) want[list[i]] = 1;\n" +
                "}\n" +
                "/^Account / { in_mi = ($NF == \"com.xiaomi\"); auth = \"\"; left = 0; next }\n" +
                "/^(Sync Statistics|Recent Sync History|Active Syncs|Pending Syncs|Periodic Syncs)/ { in_mi = 0; auth = \"\"; left = 0; next }\n" +
                "in_mi && ($1 in want) {\n" +
                "  auth = $1;\n" +
                "  if ($0 ~ /state=|msg=|lastSuccess=/) { emit(auth, $0); auth = \"\"; left = 0 }\n" +
                "  else left = 3;\n" +
                "  next\n" +
                "}\n" +
                "in_mi && left > 0 {\n" +
                "  left--;\n" +
                "  if ($0 ~ /state=|msg=|lastSuccess=/) { emit(auth, $0); auth = \"\"; left = 0 }\n" +
                "}\n" +
                "' | toybox head -n 56\n";
    }

    // Fixed system tools, no app-supplied arguments, no curl configuration, redirect,
    // temporary file, environment variable or argv containing the local credential.
    // Require the deployed root-owned loopback listener (16888 = 0x41F8). Android
    // can present an IPv4 listener as a mapped address in the IPv6 table.
    private static final String COMMAND =
        "exec 2>/dev/null; set +x; PATH=/system/bin; export PATH; umask 077\n" +
        "if [ -f /data/adb/m2od/local.key ] && [ ! -L /data/adb/m2od/local.key ] && [ -r /data/adb/m2od/local.key ] && " +
        "{ [ -f /data/adb/m2od/bin/m2od-core ] && [ ! -e /data/adb/m2od/service.disabled ] " +
        "|| pidof m2od-core >/dev/null; }; then\n" +
        "  cd /data/adb/m2od || exit 1; KEYFILE=local.key; CORE=m2od\n" +
        "else\n" +
        "  cd /data/adb/micloud-onedrive/data || exit 1; KEYFILE=bridge.key; CORE=legacy\n" +
        "fi\n" +
        "[ -f \"$KEYFILE\" ] && [ ! -L \"$KEYFILE\" ] && [ -r \"$KEYFILE\" ] || exit 1\n" +
        "toybox grep -Eq '^[0-9a-fA-F]{64}$' \"$KEYFILE\" || exit 1\n" +
        "if [ -e gallery-steady.disabled ] || [ -L gallery-steady.disabled ]; then echo M2OD:1; else echo M2OD:0; fi\n" +
        "echo \"CORE:$CORE\"\n" +
        serviceSummary() +
        "toybox grep -Eq '^[ ]*[0-9]+: (0000000000000000FFFF0000)?0100007F:41F8 +[^ ]+ +0A +[^ ]+ +[^ ]+ +[^ ]+ +0 +' " +
        "/proc/net/tcp /proc/net/tcp6 || exit 2\n" +
        "{ printf 'GET /status/dashboard HTTP/1.0\\r\\nHost: 127.0.0.1:16888\\r\\nConnection: close\\r\\nX-MiCloud-Local-Key: '; " +
        "toybox grep -Em1 '^[0-9a-fA-F]{64}$' \"$KEYFILE\" | toybox tr -d '\\n'; " +
        "printf '\\r\\n\\r\\n'; } | toybox timeout 5 /system/bin/toybox nc -w 3 127.0.0.1 16888\n";

    private static final int MAX_BYTES = 32768;
    private final Map<Service, ServiceStatus> services = new EnumMap<>(Service.class);
    private final State state;
    private final Map<String, Object> fields = new HashMap<>();
    private final List<Alert> alerts = new ArrayList<>();
    private String json = "{}";
    private Boolean marker;
    private boolean unifiedCore;
    private boolean hasAlerts;

    private DashboardClient(State state) { this.state = state; }
    public static DashboardClient idle() { return new DashboardClient(State.IDLE); }
    public State state() { return state; }
    public boolean ready() { return state == State.READY; }
    public String json() { return json; }
    public String mode() { return (String) fields.get("sync.mode"); }
    public Boolean flag(String path) { return (Boolean) fields.get(path); }
    public Long count(String path) { return (Long) fields.get(path); }
    public Double ratio(String path) { return (Double) fields.get(path); }
    public ServiceStatus service(Service service) { return services.get(service); }
    public Boolean marker() { return marker; }
    public boolean unifiedCore() { return unifiedCore; }
    public boolean hasAlerts() { return hasAlerts; }
    public List<Alert> alerts() { return Collections.unmodifiableList(alerts); }

    /** Call only from a worker thread after opt-in. Never log shell output/errors. */
    public static DashboardClient fetch() {
        Process process = null;
        try {
            process = new ProcessBuilder("su", "-c", COMMAND)
                    .redirectError(new File("/dev/null")).start();
            process.getOutputStream().close();
            long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(15);
            try (InputStream stream = process.getInputStream()) {
                ByteArrayOutputStream response = new ByteArrayOutputStream();
                byte[] chunk = new byte[2048];
                boolean done = false;
                for (;;) {
                    if (System.nanoTime() >= deadline) return new DashboardClient(State.TIMEOUT);
                    if (Thread.interrupted()) throw new InterruptedException();
                    int available = stream.available();
                    if (available > 0) {
                        int n = stream.read(chunk, 0, Math.min(available, chunk.length));
                        if (n < 0) break;
                        if (response.size() + n > MAX_BYTES) return new DashboardClient(State.INVALID);
                        response.write(chunk, 0, n);
                    } else if (done) break;
                    else done = process.waitFor(50, TimeUnit.MILLISECONDS);
                }
                return decode(response.toByteArray(), process.exitValue());
            }
        } catch (InterruptedException stopped) {
            Thread.currentThread().interrupt();
            return idle();
        } catch (IOException | RuntimeException unavailable) {
            return new DashboardClient(State.DENIED);
        } finally {
            if (process != null) process.destroy();
        }
    }

    private void readService(String line) {
        String[] parts = line.split("\\|", -1);
        if (parts.length != 4 || !parts[1].matches("[A-Z]{0,32}")
                || !parts[2].matches("[a-zA-Z0-9_]{0,64}")
                || !(parts[3].isEmpty() || parts[3].trim().matches(SUCCESS_TIME))) return;
        for (Service service : Service.values()) {
            if (service.authority.equals(parts[0])) {
                services.putIfAbsent(service, new ServiceStatus(parts[1], parts[2], parts[3]));
                return;
            }
        }
    }

    static DashboardClient decode(byte[] bytes, int exit) {
        if (bytes.length > MAX_BYTES) return new DashboardClient(State.INVALID);
        String wire = new String(bytes, StandardCharsets.UTF_8);
        if (!(wire.startsWith("M2OD:0\n") || wire.startsWith("M2OD:1\n")))
            return new DashboardClient(State.DENIED);
        int http = 7;
        boolean coreM2od = false;
        if (wire.startsWith("CORE:m2od\n", http)) {
            coreM2od = true;
            http += "CORE:m2od\n".length();
        } else if (wire.startsWith("CORE:legacy\n", http)) {
            http += "CORE:legacy\n".length();
        }
        int svcStart = http;
        while (wire.startsWith("SVC:", http)) {
            int end = wire.indexOf('\n', http);
            if (end < 0) return new DashboardClient(State.INVALID);
            http = end + 1;
        }
        DashboardClient sample;
        if (exit == 2 && wire.length() == http) sample = new DashboardClient(State.OFFLINE);
        else if (exit != 0 || wire.length() == http) sample = new DashboardClient(State.UNAVAILABLE);
        else {
            try {
                int split = wire.indexOf("\r\n\r\n", http);
                if (split < 0 || split - http > 4096) throw new IOException();
                String[] headers = wire.substring(http, split).split("\r\n");
                if (headers[0].matches("HTTP/1\\.[01] 40[13] .*")) sample = new DashboardClient(State.DENIED);
                else if (!headers[0].matches("HTTP/1\\.[01] 200 .*")) sample = new DashboardClient(State.UNAVAILABLE);
                else {
                    int length = -1;
                    for (String h : headers) {
                        if (h.regionMatches(true, 0, "Transfer-Encoding:", 0, 18)) throw new IOException();
                        if (h.regionMatches(true, 0, "Content-Length:", 0, 15)) {
                            if (length != -1) throw new IOException();
                            length = Integer.parseInt(h.substring(15).trim());
                        }
                    }
                    String body = wire.substring(split + 4);
                    if (length != body.getBytes(StandardCharsets.UTF_8).length) throw new IOException();
                    sample = new DashboardClient(State.READY);
                    sample.project(body);
                }
            } catch (IOException | RuntimeException badResponse) {
                sample = new DashboardClient(State.INVALID);
            }
        }
        sample.marker = wire.charAt(5) == '1';
        sample.unifiedCore = coreM2od;
        if (sample.state != State.DENIED) {
            for (int pos = svcStart; pos < http; ) {
                int end = wire.indexOf('\n', pos);
                sample.readService(wire.substring(pos + 4, end));
                pos = end + 1;
            }
        }
        return sample;
    }

    // Rebuild the diagnostic view as we parse. No original JSON object, free text,
    // paths, version strings, server errors or account identifiers reach the UI.
    private void project(String body) throws IOException {
        StringWriter safe = new StringWriter();
        try (JsonReader in = new JsonReader(new StringReader(body));
             JsonWriter out = new JsonWriter(safe)) {
            in.setLenient(false);
            out.setIndent("  ");
            boolean ok = false, zero = false, data = false;
            Set<String> seen = new HashSet<>();
            in.beginObject();
            while (in.hasNext()) {
                String key = unique(in, seen);
                switch (key) {
                    case "result": ok = in.peek() == JsonToken.STRING && "ok".equals(in.nextString());
                        if (!ok) throw new IOException();
                        break;
                    case "code": zero = in.peek() == JsonToken.NUMBER && "0".equals(in.nextString());
                        if (!zero) throw new IOException();
                        break;
                    case "data": readGroup(in, out, ""); data = true; break;
                    default: in.skipValue();
                }
            }
            in.endObject();
            if (!ok || !zero || !data || fields.isEmpty() || in.peek() != JsonToken.END_DOCUMENT)
                throw new IOException();
        }
        json = safe.toString();
    }

    private static String unique(JsonReader in, Set<String> seen) throws IOException {
        String key = in.nextName();
        if (!seen.add(key)) throw new IOException();
        return key;
    }

    private void readGroup(JsonReader in, JsonWriter out, String prefix) throws IOException {
        Set<String> seen = new HashSet<>();
        in.beginObject();
        out.beginObject();
        while (in.hasNext()) {
            String key = unique(in, seen);
            if (key.indexOf('.') >= 0) { in.skipValue(); continue; }
            String path = prefix + key;
            switch (path) {
                case "services": case "services.micloudd": case "services.cloudpierd":
                case "sync": case "quota": case "gallery": case "auth": case "graphRoot": case "cache":
                    out.name(key);
                    readGroup(in, out, path + ".");
                    break;
                case "alerts":
                    out.name("alerts");
                    readAlerts(in, out);
                    break;
                case "services.micloudd.ok": case "services.cloudpierd.ok": case "sync.killSwitch":
                    if (nullable(in, out, key)) break;
                    if (in.peek() != JsonToken.BOOLEAN) throw new IOException();
                    boolean b = in.nextBoolean();
                    fields.put(path, b);
                    out.name(key).value(b);
                    break;
                case "sync.mode":
                    if (nullable(in, out, key)) break;
                    if (in.peek() != JsonToken.STRING) throw new IOException();
                    String mode = in.nextString();
                    if (!mode.matches("off|steady|rows-v2|rows|albums|all")) throw new IOException();
                    fields.put(path, mode);
                    out.name(key).value(mode);
                    break;
                case "quota.percentUsed": case "cache.hitRatio":
                    if (nullable(in, out, key)) break;
                    if (in.peek() != JsonToken.NUMBER) throw new IOException();
                    double ratio = in.nextDouble();
                    if (!(ratio >= 0 && ratio <= (path.equals("cache.hitRatio") ? 1 : 100))) throw new IOException();
                    fields.put(path, ratio);
                    out.name(key).value(ratio);
                    break;
                case "services.micloudd.uptimeMs": case "services.cloudpierd.uptimeMs":
                case "gallery.liveItems": case "gallery.pendingItems": case "gallery.failedItems":
                case "gallery.stuckItems": case "gallery.albums": case "quota.usedBytes":
                case "quota.freeBytes": case "quota.totalBytes": case "cache.bytes":
                case "cache.maxBytes": case "graphRoot.ttlMs": case "auth.ttlMs":
                    if (nullable(in, out, key)) break;
                    if (in.peek() != JsonToken.NUMBER) throw new IOException();
                    long n = Long.parseLong(in.nextString());
                    if (n < 0 || n > 9007199254740991L) throw new IOException();
                    fields.put(path, n);
                    out.name(key).value(n);
                    break;
                default: in.skipValue();
            }
        }
        in.endObject();
        out.endObject();
    }

    private static boolean nullable(JsonReader in, JsonWriter out, String key) throws IOException {
        if (in.peek() != JsonToken.NULL) return false;
        in.nextNull();
        out.name(key).nullValue();
        return true;
    }

    private void readAlerts(JsonReader in, JsonWriter out) throws IOException {
        in.beginArray();
        out.beginArray();
        Set<Code> codes = new HashSet<>();
        while (in.hasNext()) {
            Code code = null;
            String severity = null;
            Set<String> seen = new HashSet<>();
            in.beginObject();
            while (in.hasNext()) {
                String key = unique(in, seen);
                if ("severity".equals(key) && in.peek() == JsonToken.STRING) severity = in.nextString();
                else if ("code".equals(key) && in.peek() == JsonToken.STRING) code = Code.valueOf(in.nextString());
                else in.skipValue();
            }
            in.endObject();
            if (code == null || !codes.add(code) || severity == null || !severity.matches("info|warn|critical"))
                throw new IOException();
            alerts.add(new Alert(code, severity));
            out.beginObject().name("code").value(code.name()).name("severity").value(severity).endObject();
        }
        in.endArray();
        out.endArray();
        hasAlerts = true;
    }
}
