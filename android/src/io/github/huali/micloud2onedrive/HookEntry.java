package io.github.huali.micloud2onedrive;

import de.robv.android.xposed.IXposedHookLoadPackage;
import de.robv.android.xposed.XposedBridge;
import de.robv.android.xposed.callbacks.XC_LoadPackage;

/**
 * Strict scope-gated LSPosed entry for MiCloud2OneDrive (M1).
 * Only activates inside com.miui.cloudbackup and com.miui.cloudservice;
 * explicitly never hooks passwords, finddevice, or xiaomi account auth.
 */
public final class HookEntry implements IXposedHookLoadPackage {
    static final String TAG = "MiCloud2OD";
    static final String PKG_CLOUDBACKUP = "com.miui.cloudbackup";
    static final String PKG_CLOUDSERVICE = "com.miui.cloudservice";
    static final String PKG_PHRASE = "com.miui.phrase";
    static final String PKG_GALLERY = "com.miui.gallery";
    static final String PKG_RECORDER = "com.android.soundrecorder";
    static final String PKG_NOTES = "com.miui.notes";
    static final String PKG_MICLOUDSYNC = "com.miui.micloudsync";

    static void log(String msg) {
        try {
            XposedBridge.log(TAG + ": " + msg);
        } catch (Throwable ignored) {}
    }

    @Override
    public void handleLoadPackage(XC_LoadPackage.LoadPackageParam lpparam) {
        if (lpparam == null || lpparam.packageName == null) return;
        String pkg = lpparam.packageName;
        if (PKG_CLOUDBACKUP.equals(pkg)) {
            CloudBackupHooks.install(lpparam.classLoader);
        } else if (PKG_PHRASE.equals(pkg)) {
            PhraseHooks.install(lpparam.classLoader);
        } else if (PKG_GALLERY.equals(pkg)) {
            GalleryHooks.install(lpparam.classLoader);
        } else if (PKG_RECORDER.equals(pkg)) {
            SoundRecorderHooks.install(lpparam.classLoader);
        } else if (PKG_NOTES.equals(pkg)) {
            NotesHooks.install(lpparam.classLoader);
        } else if (PKG_MICLOUDSYNC.equals(pkg)) {
            MiCloudSyncHooks.install(lpparam.classLoader);
        } else if (PKG_CLOUDSERVICE.equals(pkg)) {
            CloudServiceHooks.install(lpparam.classLoader);
        }
    }
}
