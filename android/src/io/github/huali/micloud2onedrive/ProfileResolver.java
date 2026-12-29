package io.github.huali.micloud2onedrive;

import java.lang.reflect.Method;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import android.accounts.Account;
import org.json.JSONObject;

/**
 * Resolves and verifies the com.miui.cloudbackup 1.12.1.6.62.6 contract before hooking.
 * Fails closed on any mismatch so future HyperOS updates can never silently corrupt backups.
 */
final class ProfileResolver {
    final String id;
    final Class<?> requestClass;
    final Method requestGet;
    final Method requestPost;
    final Class<?> kssMasterClass;
    final Method kssUpload;
    final Method kssDownload;
    final Class<?> checkSpaceTaskClass;

    private ProfileResolver(
        String id,
        Class<?> requestClass, Method requestGet, Method requestPost,
        Class<?> kssMasterClass, Method kssUpload, Method kssDownload,
        Class<?> checkSpaceTaskClass
    ) {
        this.id = id;
        this.requestClass = requestClass;
        this.requestGet = requestGet;
        this.requestPost = requestPost;
        this.kssMasterClass = kssMasterClass;
        this.kssUpload = kssUpload;
        this.kssDownload = kssDownload;
        this.checkSpaceTaskClass = checkSpaceTaskClass;
    }

    static ProfileResolver resolveCloudBackup(ClassLoader cl) throws Throwable {
        // Verify AccountHttpClient$c delegates through d2.f.{l,m} (shared with PDC v4.1 La2/a;.i and LY1/c;)
        Class<?> httpImpl = Class.forName(
            "com.miui.cloudbackup.server.transport.client.AccountHttpClient$c", false, cl);
        Method get = httpImpl.getDeclaredMethod("a", String.class, Map.class, Map.class);
        Method post = httpImpl.getDeclaredMethod("b", String.class, Map.class, Map.class);
        if (get.getReturnType() != String.class || post.getReturnType() != String.class) {
            throw new IllegalStateException("PROFILE_MISMATCH: AccountHttpClient$c return type");
        }

        Class<?> reqClass = Class.forName("d2.f", false, cl);
        Method reqGet = reqClass.getDeclaredMethod("l", String.class, Map.class, Map.class, Map.class);
        Method reqPost = reqClass.getDeclaredMethod("m", String.class, Map.class, Map.class, Map.class);
        if (reqGet.getReturnType() != String.class || reqPost.getReturnType() != String.class) {
            throw new IllegalStateException("PROFILE_MISMATCH: d2.f return type");
        }

        Class<?> kss = Class.forName("y2.d", false, cl);
        Class<?> uploadReq = Class.forName("x2.g", false, cl);
        Class<?> uploadInfo = Class.forName("a0.l", false, cl);
        Method upload = kss.getDeclaredMethod("h", uploadReq, uploadInfo);

        Class<?> dlTarget = Class.forName("U.d", false, cl);
        Class<?> dlReq = Class.forName("x2.b", false, cl);
        Class<?> progress = Class.forName("x2.d", false, cl);
        Class<?> stopper = Class.forName("x2.e", false, cl);
        Method download = kss.getDeclaredMethod("b", dlTarget, dlReq, progress, stopper, boolean.class);

        Class<?> checkSpace = Class.forName("com.miui.cloudbackup.task.CheckSpaceTask", false, cl);
        return new ProfileResolver(
            "houji-cb-1.12.1.6.62.6-v2",
            reqClass, reqGet, reqPost,
            kss, upload, download,
            checkSpace
        );
    }

    static final class PhraseProfile {
        final String id;
        final Method requestExec;
        PhraseProfile(String id, Method requestExec) {
            this.id = id;
            this.requestExec = requestExec;
        }
    }

    static PhraseProfile resolvePhrase(ClassLoader cl) throws Throwable {
        Class<?> reqClass = Class.forName("R0.f", false, cl);
        Method exec = reqClass.getDeclaredMethod("b", String.class, int.class, HashMap.class);
        if (exec.getReturnType() != String.class) {
            throw new IllegalStateException("PROFILE_MISMATCH: R0.f.b return type");
        }
        return new PhraseProfile("houji-phrase-5.7.8-v1", exec);
    }

    static final class GalleryProfile {
        final String id;
        final Method getFromXiaomi;
        final Method postToXiaomi;
        final Method requestExecute;
        final Method kssUpload;
        final Method kssDownload;
        final Method thumbUpload;
        GalleryProfile(
            String id,
            Method getFromXiaomi, Method postToXiaomi, Method requestExecute,
            Method kssUpload, Method kssDownload, Method thumbUpload
        ) {
            this.id = id;
            this.getFromXiaomi = getFromXiaomi;
            this.postToXiaomi = postToXiaomi;
            this.requestExecute = requestExecute;
            this.kssUpload = kssUpload;
            this.kssDownload = kssDownload;
            this.thumbUpload = thumbUpload;
        }
    }

    static GalleryProfile resolveGallery(ClassLoader cl) throws Throwable {
        Class<?> cloudUtils = Class.forName("com.miui.gallery.cloud.utils.CloudUtils", false, cl);
        Class<?> extToken = Class.forName("com.miui.gallery.base.syncresult.GalleryExtendedAuthToken", false, cl);
        Method getFrom = cloudUtils.getDeclaredMethod(
            "getFromXiaomi", String.class, List.class, Account.class, extToken, int.class, boolean.class, extToken);
        Method postTo = cloudUtils.getDeclaredMethod(
            "postToXiaomi", String.class, List.class, JSONObject.class, Account.class, extToken, int.class, boolean.class, int.class, extToken);
        if (getFrom.getReturnType() != JSONObject.class || postTo.getReturnType() != JSONObject.class) {
            throw new IllegalStateException("PROFILE_MISMATCH: CloudUtils return type");
        }

        Class<?> reqClass = Class.forName("com.xiaomi.micloudsdk.request.utils.Request", false, cl);
        Class<?> httpMethod = Class.forName("com.xiaomi.micloudsdk.request.utils.HttpUtils$HttpMethod", false, cl);
        Class<?> iAuth = Class.forName("com.xiaomi.micloudsdk.data.IAuthToken", false, cl);
        Method reqExec = reqClass.getDeclaredMethod(
            "execute", String.class, httpMethod, Map.class, Map.class, Map.class, iAuth);

        Class<?> kssMaster = Class.forName("com.xiaomi.opensdk.file.sdk.KssMasterRef", false, cl);
        Class<?> uploadCtx = Class.forName("com.xiaomi.opensdk.file.model.UploadContext", false, cl);
        Class<?> uploadFileInfo = Class.forName("cn.kuaipan.android.kss.upload.UploadFileInfo", false, cl);
        Method kssUp = kssMaster.getDeclaredMethod("upload", uploadCtx, uploadFileInfo);

        Class<?> kssDlFile = Class.forName("cn.kuaipan.android.kss.download.KssDownloadFile", false, cl);
        Class<?> dlParam = Class.forName("com.xiaomi.opensdk.file.model.DownloadParameter", false, cl);
        Class<?> fileListener = Class.forName("com.xiaomi.opensdk.file.model.MiCloudFileListener", false, cl);
        Class<?> stopper = Class.forName("com.xiaomi.opensdk.file.model.MiCloudTransferStopper", false, cl);
        Method kssDl = kssMaster.getDeclaredMethod("download", kssDlFile, dlParam, fileListener, stopper, boolean.class);

        Class<?> thumbMaster = Class.forName("com.xiaomi.micloudsdk.file.ThumbnailFileMaster", false, cl);
        Class<?> kssUploadInfo = Class.forName("cn.kuaipan.android.kss.upload.KssUploadInfo", false, cl);
        Class<?> kssUploadFile = Class.forName("cn.kuaipan.android.kss.upload.KssUploadFile", false, cl);
        Method thumbUp = thumbMaster.getDeclaredMethod("upload", uploadCtx, kssUploadInfo, kssUploadFile);

        return new GalleryProfile("houji-gallery-4.3.1.18-v1", getFrom, postTo, reqExec, kssUp, kssDl, thumbUp);
    }

    static final class SoundRecorderProfile {
        final String id;
        final Method requestExecute;
        final Method kssUpload;
        final Method kssDownload;
        SoundRecorderProfile(String id, Method requestExecute, Method kssUpload, Method kssDownload) {
            this.id = id;
            this.requestExecute = requestExecute;
            this.kssUpload = kssUpload;
            this.kssDownload = kssDownload;
        }
    }

    static SoundRecorderProfile resolveSoundRecorder(ClassLoader cl) throws Throwable {
        Class<?> reqClass = Class.forName("com.xiaomi.micloudsdk.request.utils.Request", false, cl);
        Class<?> httpMethod = Class.forName("com.xiaomi.micloudsdk.request.utils.HttpUtils$HttpMethod", false, cl);
        Class<?> iAuth = Class.forName("com.xiaomi.micloudsdk.data.IAuthToken", false, cl);
        Method reqExec = reqClass.getDeclaredMethod(
            "execute", String.class, httpMethod, Map.class, Map.class, Map.class, iAuth);

        Class<?> kssMaster = Class.forName("com.xiaomi.opensdk.file.sdk.KssMasterRef", false, cl);
        Class<?> uploadCtx = Class.forName("com.xiaomi.opensdk.file.model.UploadContext", false, cl);
        Class<?> uploadFileInfo = Class.forName("t0.m", false, cl);
        Method kssUp = kssMaster.getDeclaredMethod("upload", uploadCtx, uploadFileInfo);

        Class<?> kssDlFile = Class.forName("m0.e", false, cl);
        Class<?> dlParam = Class.forName("com.xiaomi.opensdk.file.model.DownloadParameter", false, cl);
        Class<?> fileListener = Class.forName("com.xiaomi.opensdk.file.model.MiCloudFileListener", false, cl);
        Class<?> stopper = Class.forName("com.xiaomi.opensdk.file.model.MiCloudTransferStopper", false, cl);
        Method kssDl = kssMaster.getDeclaredMethod("download", kssDlFile, dlParam, fileListener, stopper, boolean.class);

        return new SoundRecorderProfile("houji-recorder-7.8.9.3-v1", reqExec, kssUp, kssDl);
    }

    static final class NotesProfile {
        final String id;
        final Method requestExecute;
        final Method kssUpload;
        final Method kssDownload;
        NotesProfile(String id, Method requestExecute, Method kssUpload, Method kssDownload) {
            this.id = id;
            this.requestExecute = requestExecute;
            this.kssUpload = kssUpload;
            this.kssDownload = kssDownload;
        }
    }

    static NotesProfile resolveNotes(ClassLoader cl) throws Throwable {
        Class<?> reqClass = Class.forName("com.xiaomi.micloudsdk.request.utils.Request", false, cl);
        Class<?> httpMethod = Class.forName("com.xiaomi.micloudsdk.request.utils.HttpUtils$HttpMethod", false, cl);
        Class<?> iAuth = Class.forName("com.xiaomi.micloudsdk.data.IAuthToken", false, cl);
        Method reqExec = reqClass.getDeclaredMethod(
            "execute", String.class, httpMethod, Map.class, Map.class, Map.class, iAuth);

        Class<?> kssMaster = Class.forName("com.xiaomi.opensdk.file.sdk.KssMasterRef", false, cl);
        Class<?> uploadCtx = Class.forName("com.xiaomi.opensdk.file.model.UploadContext", false, cl);
        Class<?> uploadFileInfo = Class.forName("cn.kuaipan.android.kss.upload.UploadFileInfo", false, cl);
        Method kssUp = kssMaster.getDeclaredMethod("upload", uploadCtx, uploadFileInfo);

        Class<?> kssDlFile = Class.forName("cn.kuaipan.android.kss.download.KssDownloadFile", false, cl);
        Class<?> dlParam = Class.forName("com.xiaomi.opensdk.file.model.DownloadParameter", false, cl);
        Class<?> fileListener = Class.forName("com.xiaomi.opensdk.file.model.MiCloudFileListener", false, cl);
        Class<?> stopper = Class.forName("com.xiaomi.opensdk.file.model.MiCloudTransferStopper", false, cl);
        Method kssDl = kssMaster.getDeclaredMethod("download", kssDlFile, dlParam, fileListener, stopper, boolean.class);

        return new NotesProfile("houji-notes-2.4.0.9-v1", reqExec, kssUp, kssDl);
    }

    static final class MiCloudSyncProfile {
        final String id;
        final Method requestExec;
        MiCloudSyncProfile(String id, Method requestExec) {
            this.id = id;
            this.requestExec = requestExec;
        }
    }

    static MiCloudSyncProfile resolveMiCloudSync(ClassLoader cl) throws Throwable {
        Class<?> reqClass = Class.forName("e0.f", false, cl);
        Class<?> methodEnum = Class.forName("e0.e$a", false, cl);
        Class<?> authTok = Class.forName("W.b", false, cl);
        Method exec = reqClass.getDeclaredMethod(
            "g", String.class, methodEnum, Map.class, Map.class, Map.class, authTok);
        if (exec.getReturnType() != String.class) {
            throw new IllegalStateException("PROFILE_MISMATCH: e0.f.g return type");
        }
        exec.setAccessible(true);
        return new MiCloudSyncProfile("houji-micloudsync-1.12.0.2.10-v1", exec);
    }

    static final class CloudServiceProfile {
        final String id;
        final Method requestExec;
        CloudServiceProfile(String id, Method requestExec) {
            this.id = id;
            this.requestExec = requestExec;
        }
    }

    static CloudServiceProfile resolveCloudService(ClassLoader cl) throws Throwable {
        Class<?> reqClass = Class.forName("X3.f", false, cl);
        Class<?> methodEnum = Class.forName("X3.e$a", false, cl);
        Class<?> authTok = Class.forName("S3.b", false, cl);
        Method exec = reqClass.getDeclaredMethod(
            "f", String.class, methodEnum, Map.class, Map.class, Map.class, authTok);
        if (exec.getReturnType() != String.class) {
            throw new IllegalStateException("PROFILE_MISMATCH: X3.f.f return type");
        }
        exec.setAccessible(true);
        return new CloudServiceProfile("houji-cloudservice-1.12.0.10.50-v1", exec);
    }
}
