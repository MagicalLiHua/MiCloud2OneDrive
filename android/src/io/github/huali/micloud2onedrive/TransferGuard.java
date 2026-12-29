package io.github.huali.micloud2onedrive;

import de.robv.android.xposed.XposedHelpers;
import java.io.IOException;
import org.json.JSONArray;
import org.json.JSONObject;

/** Validate a locally authorized transfer; never translate encrypted uploads to plaintext. */
final class TransferGuard {
    private TransferGuard() {}

    static String localId(Object ctx, Object thumbnailInfo) throws IOException {
        if (XposedHelpers.callMethod(ctx, "getEncryptInfo") != null) {
            throw new IOException("encrypted transfer not supported");
        }
        Object up = XposedHelpers.callMethod(ctx, "getUploadParam");
        String id = (String) XposedHelpers.callMethod(ctx, "getUploadId");
        for (Object source : new Object[] { thumbnailInfo, up }) {
            if (source == null) continue;
            String candidate = (String) XposedHelpers.callMethod(source, "getUploadId");
            if (candidate == null || candidate.isEmpty()) continue;
            if (id != null && !id.isEmpty() && !candidate.equals(id)) {
                throw new IOException("conflicting local sessions");
            }
            id = candidate;
        }
        if ((id == null || id.isEmpty()) && up == null && thumbnailInfo == null) return null;
        if (id == null || !id.matches("upl_[0-9a-f]{24}")) {
            throw new IOException("missing local upload session");
        }
        return id;
    }

    static void finish(Object ctx, String id, JSONObject data, long size, boolean thumb) throws Exception {
        if (data == null || !id.equals(data.getString("uploadId")) || size != data.getLong("size")) {
            throw new IOException("upload receipt mismatch");
        }
        String sha1 = data.getString("sha1");
        String meta = data.getString("commitMeta");
        if (!sha1.matches("[0-9a-f]{40}") || meta.isEmpty()) throw new IOException("invalid upload receipt");
        String kss = new JSONObject().put("file_meta", id)
            .put("commit_metas", new JSONArray().put(new JSONObject().put("commit_meta", meta))).toString();
        XposedHelpers.callMethod(ctx, "setCommitString", kss);
        if (thumb) {
            // ThumbnailUploadController reads this separate JSON in commitMetas.
            String receipt = new JSONObject().put("commit_meta", meta).put("meta", id)
                .put("sha1", sha1).put("size", size).toString();
            XposedHelpers.callMethod(ctx, "setThumbnailCommitString", receipt);
        }
        XposedHelpers.callMethod(ctx, "setUploadId", id);
        XposedHelpers.callMethod(ctx, "setSha1", sha1);
        XposedHelpers.callMethod(ctx, "setNeedRequestUpload", false);
    }
}
