package io.github.huali.micloud2onedrive;

import java.io.IOException;
import java.net.URL;
import java.util.Locale;
import java.nio.charset.StandardCharsets;
import java.text.Normalizer;
import java.util.HashSet;
import java.util.Set;

/** Pure validators for Gallery 4.3.1.18. No request, identifier or secret in diagnostics. */
final class GalleryWire {
    private GalleryWire() {}

    static boolean redirects(String raw) {
        try {
            URL u = new URL(raw);
            String host = u.getHost().toLowerCase(Locale.ROOT);
            if (!host.endsWith(".micloud.xiaomi.net") && !host.endsWith(".micloud.preview.n.xiaomi.net")) return false;
            String path = u.getPath();
            return path.startsWith("/mic/gallery/") || path.startsWith("/mic/status/v2/")
                || path.equals("/mic/status/v2") || path.startsWith("/mic/pdc/");
        } catch (Exception ignored) { return false; }
    }

    // Unrecognized server codes, including 503, become NOT_RETRY_ERROR. Use a
    // member of ServerErrorCode.sRetryErrorCode and do not synthesize success.
    static String control(String path, int status, String body) throws IOException {
        if (path.startsWith("/mic/gallery/") && (status == 503 || status == 502 || status == 504)) {
            return "{\"result\":\"error\",\"code\":10001,\"data\":{\"retryAfter\":30}}";
        }
        if (status >= 200 && status < 600) return body;
        throw new IOException("Gallery control unavailable");
    }

    static String mediaPath(int port, String url, boolean thumbnail) throws IOException {
        String origin = "http://127.0.0.1:" + port;
        if (url != null && url.startsWith(origin)) {
            String path = url.substring(origin.length());
            if (path.matches("/kss/download/fid_[0-9a-f]{24}")
                    || path.matches((thumbnail ? "/cloudpier-thumb/" : "/cloudpier-content/") + "[1-9][0-9]{0,18}")) {
                return path;
            }
        }
        throw new IOException("Invalid Gallery media route");
    }

    // The controller overwrites data.upload_id with content.id. The original
    // local session remains in data.kss. Never treat a server ID as a PUT grant.
    static String session(String contextId, String itemId, String boundItemId,
                          String meta, String id, String alternate) throws IOException {
        if (itemId == null || !itemId.matches("[1-9][0-9]{0,18}") || !itemId.equals(boundItemId)
                || (contextId != null && !contextId.isEmpty() && !contextId.equals(itemId))
                || meta == null || !meta.matches("upl_[a-f0-9]{24}")
                || !meta.equals(id) || !meta.equals(alternate)) {
            throw new IOException("Invalid Gallery upload binding");
        }
        return meta;
    }

    private static String ids(String[] ids) throws IOException {
        if (ids == null || ids.length > 1024) throw new IOException("Invalid selection");
        for (String id : ids) {
            if (id == null || !id.matches("[1-9][0-9]{0,17}")) throw new IOException("Invalid album");
        }
        return String.join(",", ids);
    }

    static final int MAX_ROWS = 250;

    // "rows" is deliberately unknown to the legacy album selector. Match a
    // whole tuple, not three independent IN lists. If a second pending row
    // shares its identity, neither row is safe to hand to the stock uploader.
    static String restrictRows(String stock, String queue, String[] allow, String[] exclude,
                               Object[][] rows) throws IOException {
        if (!"Cloud".equals(queue) || stock == null || stock.trim().isEmpty()
                || exclude == null || exclude.length != 0 || rows == null
                || rows.length == 0 || rows.length > MAX_ROWS || ids(allow).isEmpty()) return "0";
        java.util.Set<String> albums = new java.util.HashSet<>(java.util.Arrays.asList(allow));
        if (albums.size() != allow.length || albums.contains("1000")) return "0";
        java.util.Set<String> seen = new java.util.HashSet<>();
        java.util.Set<String> tuples = new java.util.LinkedHashSet<>();
        long remaining = 16L * 1024 * 1024 * 1024;
        for (Object[] row : rows) {
            if (row == null || row.length != 3 || !albums.contains(row[0])
                    || !(row[1] instanceof String) || !((String)row[1]).matches("[a-f0-9]{40}")
                    || !(row[2] instanceof Integer || row[2] instanceof Long)) return "0";
            long size = ((Number)row[2]).longValue();
            if (size <= 0 || size > remaining) return "0";
            remaining -= size;
            seen.add((String)row[0]);
            if (!tuples.add("('" + row[0] + "','" + row[1] + "'," + size + ")")) return "0";
        }
        if (!seen.equals(albums)) return "0";
        return "(" + stock + ") AND localFlag = 7 AND secretKey IS NULL AND serverType IN (1,2)"
            + " AND _id IN (SELECT min(c._id) FROM cloud c JOIN album a ON c.localGroupId=a._id"
            + " WHERE c.localFlag IN (7,8) AND (CAST(a.serverId AS TEXT),lower(c.sha1),c.size)"
            + " IN (VALUES " + String.join(",", tuples) + ")"
            + " GROUP BY CAST(a.serverId AS TEXT),lower(c.sha1),c.size HAVING count(*)=1)";
    }

    // getSelectionClause returns only SQL (no selectionArgs). Bind the
    // selector relation as typed VALUES, never splice filename text into SQL.
    private static String nameLiteral(String name) {
        if (name.isEmpty() || name.length() > 255 || ".".equals(name) || "..".equals(name)
                || !Normalizer.isNormalized(name, Normalizer.Form.NFC)
                || name.matches("(?s).*[\\\\/\\x00-\\x1f\\x7f\\uD800-\\uDFFF].*")
                || name.matches("(?s)(?:[\\p{Z}\\uFEFF].*|.*[\\p{Z}\\uFEFF])")) return null;
        String digits = "0123456789abcdef";
        StringBuilder hex = new StringBuilder("CAST(X'");
        for (byte b : name.getBytes(StandardCharsets.UTF_8)) {
            hex.append(digits.charAt((b & 255) >>> 4)).append(digits.charAt(b & 15));
        }
        return hex.append("' AS TEXT)").toString();
    }

    private static long integer(Object value) {
        return value instanceof Integer || value instanceof Long ? ((Number)value).longValue() : -1;
    }

    static String restrictRowsV2(String stock, String queue, String[] allow, String[] exclude,
                                 Object version, Object[][] rows) {
        if (integer(version) != 1 || !"Cloud".equals(queue) || stock == null || stock.trim().isEmpty()
                || exclude == null || exclude.length != 0 || rows == null || rows.length == 0
                || rows.length > MAX_ROWS || allow == null || allow.length == 0 || allow.length > rows.length)
            return "0";
        Set<String> albums = new HashSet<>(), used = new HashSet<>(), pins = new HashSet<>();
        Set<String> pinned = new HashSet<>(), unpinned = new HashSet<>();
        for (String album : allow) {
            if (album == null || !album.matches("[1-9][0-9]{0,17}") || "1000".equals(album)
                    || !albums.add(album)) return "0";
        }
        StringBuilder values = new StringBuilder();
        long remaining = 16L << 30;
        for (int i = 0; i < rows.length; i++) {
            Object[] r = rows[i];
            if (r == null || (r.length != 6 && r.length != 7) || !albums.contains(r[0])
                    || !(r[1] instanceof String) || !((String)r[1]).matches("[a-f0-9]{40}")
                    || !(r[3] instanceof String)) return "0";
            long size = integer(r[2]), date = integer(r[4]);
            int type = "image".equals(r[5]) ? 1 : "video".equals(r[5]) ? 2 : 0;
            String name = nameLiteral((String)r[3]);
            if (size <= 0 || size > remaining || date <= 0 || date > 9007199254740991L
                    || type == 0 || name == null) return "0";
            remaining -= size;
            used.add((String)r[0]);
            String base = "'" + r[0] + "','" + r[1] + "'," + size + "," + name + "," + date + "," + type;
            String pin = "NULL";
            if (r.length == 7) {
                if (!(r[6] instanceof String) || !((String)r[6]).matches("[1-9][0-9]{0,17}")
                        || !pins.add((String)r[6]) || unpinned.contains(base)) return "0";
                pinned.add(base);
                pin = (String)r[6];
            } else if (pinned.contains(base) || !unpinned.add(base)) return "0";
            if (i > 0) values.append(',');
            values.append('(').append(i).append(',').append(base).append(',').append(pin).append(')');
        }
        if (!used.equals(albums)) return "0";
        // Count across both pending flags before applying stock visibility or pagination.
        return "(" + stock + ") AND localFlag = 7 AND secretKey IS NULL AND serverType IN (1,2)"
            + " AND localGroupId IN (SELECT _id FROM album WHERE (attributes & 17)=1)"
            + " AND _id IN (WITH wanted(slot,album,digest,bytes,filename,taken,kind,pin) AS (VALUES "
            + values + ") SELECT min(c._id) FROM cloud c JOIN album a ON c.localGroupId=a._id"
            + " JOIN wanted w ON CAST(a.serverId AS TEXT)=w.album AND lower(c.sha1)=w.digest"
            + " AND c.size=w.bytes AND c.fileName COLLATE BINARY=w.filename"
            + " AND c.dateTaken=w.taken AND c.serverType=w.kind AND (w.pin IS NULL OR c._id=w.pin)"
            + " WHERE c.localFlag IN (7,8) GROUP BY w.slot HAVING count(*)=1)";
    }

    // Narrow only the stock push queries, before pagination. Never update flags
    // or advance a pull cursor to skip a nonselected item.
    static String restrict(String stock, String queue, String mode, String[] allow, String[] exclude,
                           boolean allowChanges, boolean dedupOnly) throws IOException {
        if (stock == null || stock.trim().isEmpty()
                || !("albums".equals(mode) || "all".equals(mode) || "steady".equals(mode))) return "0";
        String allowed = ids(allow);
        String excluded = ids(exclude);
        boolean phase = "albums".equals(mode);
        if ((phase && allowed.isEmpty()) || (!phase && !allowed.isEmpty())) return "0";
        if (dedupOnly && "Thumbnail".equals(queue)) return "0";
        boolean edits = allowChanges && !phase && !dedupOnly && excluded.isEmpty();
        String selector = "serverId > 0 AND serverId <> 1000";
        if (phase) selector += " AND serverId IN (" + allowed + ")";
        if (!excluded.isEmpty()) selector += " AND serverId NOT IN (" + excluded + ")";
        if ("Album".equals(queue)) {
            return edits ? "(" + stock + ") AND (" + selector + ")" : "0";
        }
        if (!"Cloud".equals(queue) && !"Thumbnail".equals(queue)) return "0";
        return "(" + stock + ") AND secretKey IS NULL AND localGroupId IN (SELECT _id FROM album WHERE "
            + selector + ")" + (!edits && "Cloud".equals(queue) ? " AND localFlag = 7" : "");
    }
}
