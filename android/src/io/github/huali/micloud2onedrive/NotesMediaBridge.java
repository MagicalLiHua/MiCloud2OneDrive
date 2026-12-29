package io.github.huali.micloud2onedrive;

import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.lang.reflect.Method;
import java.lang.reflect.Modifier;
import java.util.HashMap;
import java.util.Locale;
import java.util.Map;
import org.json.JSONObject;

/**
 * Typed adapter for the ordinary in-memory Notes image and audio SDK models.
 * No account, transport internals, source filenames or network URLs are needed.
 * The daemon must authorize an attachment before the first destructive read.
 */
final class NotesMediaBridge {
    private static final String NS = "com.xiaomi.micloudsdk.micloudrichmedia.";
    private static final String API = "/local/note-media/";
    private static final int MAX = 64 * 1024 * 1024;
    final Method uploadMethod;
    final Method downloadMethod;
    final Class<?> uploadData;
    private final Method typeOf, digestOf, lengthOf, offsetOf, nextChunk, resultFactory;
    private final Object downloaded;

    NotesMediaBridge(ClassLoader cl) throws ReflectiveOperationException {
        Class<?> manager = Class.forName(NS + "MiCloudRichMediaManager2", false, cl);
        Class<?> entity = Class.forName(NS + "UploadEntity", false, cl);
        uploadData = Class.forName(NS + "UploadData", false, cl);
        Class<?> result = Class.forName(NS + "UploadResult", false, cl);
        Class<?> status = Class.forName(NS + "MicloudDownload$Result", false, cl);
        uploadMethod = manager.getDeclaredMethod("upload", entity);
        downloadMethod = manager.getDeclaredMethod("download2", String.class, String.class, File.class);
        resultFactory = result.getMethod("fromJson", JSONObject.class);
        typeOf = entity.getMethod("getType");
        digestOf = entity.getMethod("getHexDigest");
        lengthOf = uploadData.getDeclaredMethod("getLength");
        offsetOf = entity.getDeclaredMethod("getOffset");
        nextChunk = uploadData.getDeclaredMethod("getData", int.class);
        if (!entity.isAssignableFrom(uploadData) || uploadMethod.getReturnType() != result
                || downloadMethod.getReturnType() != status || !status.isEnum()
                || !Modifier.isStatic(resultFactory.getModifiers()) || resultFactory.getReturnType() != result
                || typeOf.getReturnType() != String.class || digestOf.getReturnType() != String.class
                || lengthOf.getReturnType() != int.class || offsetOf.getReturnType() != int.class
                || nextChunk.getReturnType() != byte[].class) {
            throw new NoSuchMethodException("Notes attachment profile mismatch");
        }
        lengthOf.setAccessible(true);
        offsetOf.setAccessible(true);
        nextChunk.setAccessible(true);
        downloaded = status.getField("OK").get(null);
    }

    private static void check(boolean condition) throws IOException {
        if (!condition) throw new IOException("Local attachment not verified");
    }

    private static String prefix(String type) throws IOException {
        if ("note_img".equals(type)) return "nm_i_";
        if ("note_rec".equals(type)) return "nm_r_";
        throw new IOException("Unsupported attachment type");
    }

    private static JSONObject data(LoopbackClient.Response response) throws Exception {
        check(response.status == 200);
        JSONObject result = new JSONObject(response.body);
        check("ok".equals(result.getString("result")) && result.getInt("code") == 0);
        return result.getJSONObject("data");
    }

    private static JSONObject post(int port, String key, String op, Map<String,String> fields) throws Exception {
        return data(LoopbackClient.request(port, key, "POST", API + op, LoopbackClient.encodeForm(fields)));
    }

    // SDK getData consumes sequential chunks and advances its own offset. Never
    // rewind it or silently retry a partially consumed source.
    private final class Chunks extends InputStream {
        private final Object value;
        private int remaining;
        Chunks(Object value, int size) { this.value = value; this.remaining = size; }

        @Override public int read(byte[] buf, int pos, int len) throws IOException {
            if (len == 0) return 0;
            if (remaining == 0) return -1;
            int count = Math.min(len, remaining);
            try {
                byte[] part = (byte[]) nextChunk.invoke(value, count);
                check(part != null && part.length > 0 && part.length <= count);
                System.arraycopy(part, 0, buf, pos, part.length);
                remaining -= part.length;
                return part.length;
            } catch (ReflectiveOperationException e) {
                throw new IOException("Local attachment stream failed");
            }
        }
        @Override public int read() throws IOException {
            byte[] b = new byte[1];
            return read(b, 0, 1) < 0 ? -1 : b[0] & 255;
        }
    }

    Object upload(int port, String key, Object source) throws Exception {
        check(source != null && source.getClass() == uploadData);
        String type = (String) typeOf.invoke(source);
        String tag = prefix(type);
        JSONObject policy = data(LoopbackClient.request(port, key, "GET", API + "policy?type=" + type, null));
        check(policy.getBoolean("active"));
        int size = (Integer) lengthOf.invoke(source);
        check(size > 0 && size <= MAX && (Integer) offsetOf.invoke(source) == 0);
        String digest = (String) digestOf.invoke(source);
        check(digest != null && digest.matches("[A-Fa-f0-9]{40}"));
        digest = digest.toLowerCase(Locale.ROOT);
        Map<String,String> fields = new HashMap<>();
        fields.put("type", type);
        fields.put("size", String.valueOf(size));
        fields.put("sha1", digest);
        JSONObject reply = post(port, key, "request", fields);
        if (!reply.getBoolean("existed")) {
            String id = reply.getString("uploadId");
            check(id.matches("upl_[0-9a-f]{24}"));
            String path = "/kss/upload/" + id;
            check(("http://127.0.0.1:" + port + path).equals(reply.getString("uploadUrl")));
            JSONObject receipt;
            try (InputStream in = new Chunks(source, size)) {
                receipt = data(LoopbackClient.putStream(port, key, path, in, size));
            }
            check((Integer) offsetOf.invoke(source) == size);
            check(id.equals(receipt.getString("uploadId")) && size == receipt.getLong("size")
                    && digest.equals(receipt.getString("sha1")));
            String commit = receipt.getString("commitMeta");
            check(!commit.isEmpty());
            fields.clear();
            fields.put("type", type);
            fields.put("uploadId", id);
            fields.put("commitMeta", commit);
            reply = post(port, key, "commit", fields);
        }
        String fileId = reply.getString("fileId");
        check(fileId.equals(tag + digest) && type.equals(reply.getString("type"))
                && size == reply.getLong("size") && digest.equals(reply.getString("sha1")));
        JSONObject nativeReply = new JSONObject().put("fileId", fileId)
            .put("shareId", "").put("expireAt", 0L).put("downloadurl", "");
        Object result = resultFactory.invoke(null, nativeReply);
        check(result != null);
        return result;
    }

    Object download(int port, String key, String id, String type, File destination) throws Exception {
        String tag = prefix(type);
        check(id != null && id.matches(tag + "[0-9a-f]{40}"));
        String expected = id.substring(tag.length());
        JSONObject storage = data(LoopbackClient.request(port, key, "GET",
            API + "storage?type=" + type + "&fileId=" + id, null));
        long size = storage.getLong("size");
        check(size > 0 && size <= MAX && expected.equals(storage.getString("sha1")));
        String path = "/kss/download/fid_" + expected.substring(0, 24);
        check(("http://127.0.0.1:" + port + path).equals(storage.getString("downloadUrl")));
        LoopbackClient.downloadVerified(port, key, path, destination, size, expected);
        return downloaded;
    }
}
