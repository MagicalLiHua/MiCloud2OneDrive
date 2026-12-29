package io.github.huali.micloud2onedrive;

import android.content.ContentUris;
import android.content.Context;
import android.database.Cursor;
import android.graphics.Bitmap;
import android.graphics.BitmapFactory;
import android.net.Uri;
import android.os.Process;
import android.provider.MediaStore;
import android.system.Os;
import android.system.OsConstants;
import android.system.StructStat;
import java.io.*;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.security.MessageDigest;
import java.util.*;
import org.json.JSONObject;

/**
 * One-shot native pilot album. Independent of the owner-sync queue: never
 * enqueue, mutate or upload MediaStore originals. Only the three immutable
 * generated test vectors below can reach PUT. Requires both local permits.
 */
final class GalleryPilotAlbum {
    private static final String BASE = "/mic/gallery/v3/user/full";
    private static final String[] NAMES = {"M2OD-R8-G1.png","M2OD-R8-G2.png","M2OD-R8-SEEK.mp4"};
    private static final String[] FIXTURES = {
        "81108087fa040637cc936bae9684eca0759c5162c52f3b1bd6b5dcd68edaf0a4",
        "e0fd946700646f1fa902767c6bd2d1791b2e192d718c157ff2b5ecf680db0b45",
        "49996b5129920f49511d00ebb742fa05fe8d6c8e30da8381aa748615f756b567"
    };

    private final LocalBridgeConfig cfg;
    private final long until;
    private GalleryPilotAlbum(LocalBridgeConfig c,long end){cfg=c;until=end;}

    static void start(Context context,LocalBridgeConfig cfg) throws IOException {
        if (!cfg.enabled || !"com.miui.gallery".equals(context.getPackageName())) return;
        File job = new File(context.getFilesDir().getCanonicalFile(),".m2od-gallery-once");
        if (!job.isFile()) return;
        new Thread(() -> {
            int phase = 1;
            try {
                Path p = job.toPath();
                verifyFile(job,512);
                phase = 2; JSONObject spec = new JSONObject(new String(Files.readAllBytes(p), StandardCharsets.UTF_8));
                String mode=spec.getString("mode");
                require(spec.length()==2 && Arrays.asList("verify","image","video").contains(mode));
                GalleryPilotAlbum pilot=new GalleryPilotAlbum(cfg,spec.getLong("expiresAt"));
                phase = 3; pilot.checkActive();
                phase = 4; if (!Files.deleteIfExists(p)) return;
                if ("verify".equals(mode)) {
                    phase = 5; pilot.verifyExisting(context,354312);
                    phase = 6; pilot.verifyExisting(context,60488);
                } else if ("image".equals(mode)) {
                    phase = 7; pilot.publishFixture(context,0);
                    phase = 8; pilot.publishFixture(context,1);
                } else { phase = 9; pilot.publishFixture(context,2); }
                HookEntry.log("gallery limited album complete");
            } catch (Throwable ex) {
                HookEntry.log("gallery limited album stopped phase=" + phase);
            }
        },"m2od-pilot-album").start();
    }

    private static void verifyFile(File file,long limit) throws Exception {
        StructStat s = Os.lstat(file.getAbsolutePath());
        require(OsConstants.S_ISREG(s.st_mode) && (s.st_mode&0777)==0600 && s.st_uid==Process.myUid()
                && s.st_nlink==1 && s.st_size>0 && s.st_size<=limit && file.getCanonicalFile().equals(file));
    }
    private static void require(boolean ok) throws IOException {
        if (!ok) throw new IOException("Pilot album unavailable");
    }
    private void checkActive() throws Exception {
        long left=until-System.currentTimeMillis();
        require(left>0 && left<=600000);
        LoopbackClient.Response r=LoopbackClient.request(cfg.port,cfg.key,"GET","/local/native/status",null);
        JSONObject s=new JSONObject(r.body);
        require(r.status==200 && s.getBoolean("galleryActive") && !s.getBoolean("textGuard")
                && !s.getBoolean("imageActive") && !s.getBoolean("audioActive"));
    }
    static String hex(byte[] d){
        StringBuilder s=new StringBuilder();
        for(byte x:d)s.append(Character.forDigit((x&255)>>>4,16)).append(Character.forDigit(x&15,16));
        return s.toString();
    }
    static boolean accepts(int index,byte[] b) throws Exception {
        return index>=0 && index<FIXTURES.length && b!=null
            && FIXTURES[index].equals(hex(MessageDigest.getInstance("SHA-256").digest(b)));
    }
    private JSONObject post(String sub, Map<Object,Object> fields) throws Exception {
        checkActive();
        // forwardControl extracts ONLY path and form, and uses authenticated loopback.
        String body=GalleryHooks.forwardControl(cfg,cfg.endpoint+BASE+sub,true,fields);
        JSONObject r=new JSONObject(body);
        require(r.getInt("code")==0);
        return r.getJSONObject("data");
    }
    private void verifyExisting(Context ctx, int size) throws Exception {
        checkActive();
        Uri images=MediaStore.Images.Media.EXTERNAL_CONTENT_URI;
        long id;
        Map<Object,Object> fields=new HashMap<>();
        try(Cursor c=ctx.getContentResolver().query(images,new String[]{"_id","_display_name","mime_type"},
                "_size=?",new String[]{String.valueOf(size)},null)) {
            require(c!=null && c.getCount()==1 && c.moveToFirst());
            id=c.getLong(0);
            fields.put("fileName",c.getString(1));
            fields.put("mimeType",c.getString(2));
        }
        MessageDigest d=MessageDigest.getInstance("SHA-1");
        try(InputStream in=ctx.getContentResolver().openInputStream(ContentUris.withAppendedId(images,id))){
            byte[] buf=new byte[16384]; int n,total=0;
            while((n=in.read(buf))!=-1){total+=n;require(total<=size);d.update(buf,0,n);}
            require(total==size);
        }
        // Never retain the name, bytes, or MediaStore ID. No KSS call on this branch.
        fields.put("sha1",hex(d.digest()));fields.put("size",size);
        fields.put("verifyOnly","true");
        JSONObject result=post("",fields);
        require(result.getBoolean("verifiedOnly") && result.getBoolean("fileExists")
                && result.getBoolean("sha1Match") && result.getInt("size")==size
                && !result.has("upload_id") && !result.has("uploadId"));
        HookEntry.log("gallery limited album verified existing");
    }
    private void publishFixture(Context ctx,int index) throws Exception {
        File file=new File(ctx.getFilesDir().getCanonicalFile(),NAMES[index]);
        verifyFile(file,8L*1024*1024);
        byte[] bytes=Files.readAllBytes(file.toPath());
        require(accepts(index,bytes));
        String route=transfer(index==2?"/video":"",bytes,NAMES[index],false);
        if(index!=2) {
            Bitmap b=BitmapFactory.decodeByteArray(bytes,0,bytes.length);
            require(b!=null);
            Bitmap small=Bitmap.createScaledBitmap(b,128,Math.max(1,b.getHeight()*128/b.getWidth()),true);
            ByteArrayOutputStream out=new ByteArrayOutputStream();
            require(small.compress(Bitmap.CompressFormat.JPEG,88,out));
            small.recycle();b.recycle();
            transfer(route,out.toByteArray(),null,true);
        }
    }
    private String transfer(String route,byte[] b,String name,boolean thumb) throws Exception {
        String sha=hex(MessageDigest.getInstance("SHA-1").digest(b));
        Map<Object,Object> meta=new HashMap<>();
        meta.put("sha1",sha);meta.put("size",b.length);
        if(thumb){meta.put("resolution","small");meta.put("mimeType","image/jpeg");}
        else {
            boolean video=route.equals("/video");
            meta.put("fileName",name);meta.put("type",video?"video":"image");
            meta.put("mimeType",video?"video/mp4":"image/png");
        }
        JSONObject offer=post(thumb?route+"/create/thumbnail":route,meta);
        require(!offer.getBoolean("fileExists"));
        String upload=offer.getString("upload_id");
        require(upload.matches("upl_[a-f0-9]{24}"));
        if(!thumb){
            String id=offer.getJSONObject("content").getString("id");
            require(id.matches("[1-9][0-9]{0,15}"));
            route+="/"+id;
        }
        checkActive();
        LoopbackClient.Response r=LoopbackClient.putStream(cfg.port,cfg.key,"/kss/upload/"+upload,
            new ByteArrayInputStream(b),b.length);
        JSONObject receipt=new JSONObject(r.body).getJSONObject("data");
        require(r.status==200 && upload.equals(receipt.getString("uploadId")) &&
            sha.equals(receipt.getString("sha1")) && b.length==receipt.getInt("size"));
        Map<Object,Object> commit=new HashMap<>();
        commit.put("uploadId",upload);
        if(thumb)commit.put("resolution","small");
        JSONObject a=post(route+(thumb?"/commit/thumbnail":"/storage"),commit);
        JSONObject result=thumb?a:a.getJSONObject("content");
        require(sha.equals(result.getString("sha1")) && b.length==result.getInt("size"));
        HookEntry.log(thumb?"gallery limited album thumbnail committed":"gallery limited album original committed");
        return route;
    }
}
