package io.github.huali.micloud2onedrive;

import android.os.Process;
import android.util.Base64;
import java.io.BufferedReader;
import java.io.File;
import java.io.InputStreamReader;
import java.nio.file.Files;
import java.util.Arrays;
import java.security.MessageDigest;
import java.util.Locale;

/** Android-only device probe. SDK value objects, synthetic stdin fixtures and an
 * isolated loopback daemon; no app context, user DB or account session involved.
 * This source is not included by build.py.
 */
public final class NotesMediaDeviceProbe {
    static void check(boolean ok) {
        if (!ok) throw new IllegalStateException("probe mismatch");
    }
    static String digest(byte[] b) throws Exception {
        StringBuilder hex = new StringBuilder();
        for (byte n : MessageDigest.getInstance("SHA-1").digest(b))
            hex.append(String.format(Locale.ROOT, "%02x", n & 255));
        return hex.toString();
    }
    static String step = "init";
    public static void main(String[] args) {
        try {
            check(Process.myUid() == 2000);
            BufferedReader in = new BufferedReader(new InputStreamReader(System.in, "UTF-8"));
            int port = Integer.parseInt(in.readLine());
            String key = in.readLine();
            File dir = new File(args[0]);
            check(dir.isDirectory() && dir.getCanonicalFile().getParent().equals("/data/local/tmp"));
            step = "sdk";
            NotesMediaBridge adapter = new NotesMediaBridge(NotesMediaDeviceProbe.class.getClassLoader());
            System.out.println("SDK_READY");
            String[] types = { "note_img", "note_rec" };
            for (int k=0;k<types.length;k++) {
                step = "fixture";
                byte[] bytes=Base64.decode(in.readLine(),Base64.DEFAULT);
                check(bytes.length>0 && bytes.length<1048576);
                String type=types[k], ext=k==0?".png":".mp3";
                String expected=(k==0?"nm_i_":"nm_r_")+digest(bytes);
                for (int i=0; i<2; i++) {
                    step = "new";
                    Object src = adapter.uploadData.getConstructor(byte[].class,String.class,String.class)
                        .newInstance(bytes,type,ext);
                    step = "digest";
                    String sha=(String)adapter.uploadData.getMethod("getHexDigest").invoke(src);
                    check(sha!=null && sha.equalsIgnoreCase(digest(bytes)));
                    step = i==0?"send":"dedup";
                    Object result=adapter.upload(port,key,src);
                    step = "result";
                    check(result!=null && adapter.uploadMethod.getReturnType().isInstance(result));
                    check(expected.equals(result.getClass().getField("fileId").get(result)));
                }
                step = "receive";
                File dest = new File(dir,"result-"+k+".tmp");
                try {
                    Object status=adapter.download(port,key,expected,type,dest);
                    check("OK".equals(((Enum<?>)status).name()));
                    step = "compare";
                    check(Arrays.equals(bytes,Files.readAllBytes(dest.toPath())));
                } finally { Files.deleteIfExists(dest.toPath()); }
                System.out.println(k==0?"IMAGE_ROUNDTRIP":"AUDIO_ROUNDTRIP");
            }
            step="negative";
            Object unlisted=adapter.uploadData.getConstructor(byte[].class,String.class,String.class)
                .newInstance(new byte[]{1,2,3},"note_img",".png");
            try {
                adapter.upload(port,key,unlisted);
                throw new IllegalStateException("unexpected acceptance");
            } catch (java.io.IOException refused) {
                java.lang.reflect.Method offset = adapter.uploadData.getSuperclass().getDeclaredMethod("getOffset");
                offset.setAccessible(true);
                check(((Number)offset.invoke(unlisted)).intValue()==0);
            }
            System.out.println("UNLISTED_REFUSED");
        } catch (Throwable e) {
            System.out.println("PROBE_FAIL " + step + " " + e.getClass().getSimpleName());
            System.exit(1);
        }
    }
}
