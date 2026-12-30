package io.github.huali.micloud2onedrive.ui;

import java.util.ArrayList;
import java.util.List;

/** Standalone pure-JDK tests for native album filtering and root refresh safety. */
public final class NativeAlbumsSyncTest {
    private static void check(boolean ok, String message) {
        if (!ok) throw new AssertionError(message);
    }

    private static NativeAlbumsSync.AlbumEntry a(String id, String name, String path, long attrs) {
        return new NativeAlbumsSync.AlbumEntry(id, name, path, attrs);
    }

    public static void main(String[] args) {
        List<NativeAlbumsSync.AlbumEntry> raw = new ArrayList<NativeAlbumsSync.AlbumEntry>();
        raw.add(a("sid-1", "旅行 \"CJK相册\"", "/DCIM/a\\b", 1));
        raw.add(a("sid-1", "duplicate", "/DCIM/duplicate", 1));
        raw.add(a("", "empty id one", "/DCIM/one", 1));
        raw.add(a("", "empty id two", "/DCIM/two", 1));
        raw.add(a("1000", "private", "/secret/private", 1));
        raw.add(a("x16", "private-bit", "/DCIM/x", 17));
        raw.add(a("x16only", "private-bit", "/DCIM/x2", 16));
        raw.add(a("off", "off", "/DCIM/off", 0));
        raw.add(a("off2", "off", "/DCIM/off2", 2));
        raw.add(a("ctl", "bad\nname", "/DCIM/ctl", 1));
        raw.add(a("empty-name", "", "/DCIM/x", 1));
        raw.add(a("empty-path", "x", "", 1));
        raw.add(a("negative", "x", "/DCIM/x", -1));
        raw.add(a("secret-name", "secret", "/DCIM/secret", 1)); // legitimate: no attribute bit 16
        List<NativeAlbumsSync.AlbumEntry> filtered = NativeAlbumsSync.filterAndDedupe(raw);
        check(filtered.size() == 4, "filter count");
        check("sid-1".equals(filtered.get(0).serverId), "first order");
        check("secret-name".equals(filtered.get(3).serverId), "literal secret album retained");

        String json = NativeAlbumsSync.toSnapshotJson(raw);
        check(json.startsWith("{\"version\":1,\"albums\":["), "version/schema");
        check(json.endsWith("]}"), "compact JSON");
        check(json.contains("\\\"CJK相册\\\""), "quote/CJK escaping");
        check(json.contains("\\/DCIM\\/a\\\\b"), "slash and backslash escaping");
        check(!json.contains("private"), "private rows excluded");
        check(json.indexOf("\"serverId\"") == json.lastIndexOf("\"serverId\"") || json.contains("\"serverId\":\"\""), "keys emitted per row");
        // Every emitted row has exactly the four schema keys in fixed order.
        String[] entries = json.substring(json.indexOf('[') + 1, json.length() - 2).split("(?<=\\}),(?=\\{)");
        for (String entry : entries) {
            check(entry.startsWith("{\"serverId\":") && entry.contains(",\"name\":") &&
                    entry.contains(",\"localPath\":") && entry.contains(",\"attributes\":") && entry.endsWith("}"), "exact row keys");
        }

        String script = NativeAlbumsSync.buildRootRefreshScript("io.github.huali.micloud2onedrive");
        check(script.contains("umask 077") && script.contains("chmod 0700") && script.contains("chmod 0600") && script.contains("mkdir \"$TMP\"") , "permissions");
        check(script.contains("trap 'rm -rf \"$TMP\"' EXIT"), "cleanup trap");
        check(!script.contains("sqlite3"), "must use app_process, not sqlite3");
        check(script.contains("app_process") && script.contains("NativeAlbumsTool"), "app_process tool");
        check(!script.contains("旅行") && !script.contains("private"), "no album names in script");
        try { NativeAlbumsSync.buildRootRefreshScript("bad;id"); throw new AssertionError("package injection"); }
        catch (IllegalArgumentException expected) {}
        try { NativeAlbumsSync.buildRootRefreshScript("bad/id"); throw new AssertionError("package slash"); }
        catch (IllegalArgumentException expected) {}

        NativeAlbumsSync.Result ok = NativeAlbumsSync.parseResult("OK:61\n", 0);
        check(ok.ok && ok.count == 61 && "OK".equals(ok.code), "parse OK");
        check(!NativeAlbumsSync.parseResult("OK:61", 0).ok, "missing newline rejected");
        check(!NativeAlbumsSync.parseResult("OK:61\nnoise\n", 0).ok, "extra lines rejected");
        check(!NativeAlbumsSync.parseResult("OK:x\n", 0).ok, "bad count rejected");
        NativeAlbumsSync.Result err = NativeAlbumsSync.parseResult("ERR:DB_OPEN\n", 1);
        check(!err.ok && "DB_OPEN".equals(err.code), "parse error");
        check(!NativeAlbumsSync.parseResult("ERR:DB_OPEN\n", 0).ok, "error exit required");
        check(!NativeAlbumsSync.parseResult("OK:1\nERR:X\n", 0).ok, "multi-line rejected");
        System.out.println("native albums sync/filter/schema/script/result: PASS");
    }
}
