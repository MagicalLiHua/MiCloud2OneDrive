package io.github.huali.micloud2onedrive;

import java.io.*;
import java.net.*;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.security.MessageDigest;
import java.util.*;
import java.util.concurrent.*;

/** No Android or device dependency. Synthetic, ephemeral loopback peer only. */
public final class GalleryWireTest {
    private static final String KEY = UUID.randomUUID().toString();
    private static final String CP = "/cloudpier-content/45";
    private static final String THUMB = "/cloudpier-thumb/45";
    private static final String KSS = "/kss/download/fid_0123456789abcdef01234567";
    private static final String UP = "upl_abcdef0123456789abcdef01";
    private static final byte[] BODY = new byte[65536];
    private static final String[] EMPTY = {};

    interface Work { void run() throws Exception; }
    interface Client { void run(int port) throws Exception; }

    private static void check(boolean ok) {
        if (!ok) throw new AssertionError("Gallery bridge mismatch");
    }

    private static void reject(Work work) throws Exception {
        try { work.run(); }
        catch (IOException expected) { return; }
        throw new AssertionError("Gallery accepted malformed input");
    }

    private static void serve(String path, String range, String response, byte[] bytes,
                              Client client) throws Exception {
        try (ServerSocket server = new ServerSocket(0, 1, InetAddress.getByName("127.0.0.1"))) {
            server.setSoTimeout(4000);
            FutureTask<Void> peer = new FutureTask<>(() -> {
                try (Socket socket = server.accept()) {
                    socket.setSoTimeout(4000);
                    BufferedReader input = new BufferedReader(new InputStreamReader(
                        socket.getInputStream(), StandardCharsets.US_ASCII));
                    check(("GET " + path + " HTTP/1.1").equals(input.readLine()));
                    boolean auth = false, seek = false;
                    String line;
                    while ((line = input.readLine()) != null && !line.isEmpty()) {
                        if (line.equals("X-MiCloud-Local-Key: " + KEY)) auth = true;
                        if (line.startsWith("Range:")) {
                            check(line.equals("Range: bytes=" + range));
                            seek = true;
                        }
                    }
                    check(auth && (range != null) == seek);
                    OutputStream out = socket.getOutputStream();
                    out.write(("HTTP/1.1 " + response + "\r\nConnection: close\r\n\r\n")
                        .getBytes(StandardCharsets.US_ASCII));
                    if (bytes != null) out.write(bytes);
                }
                return null;
            });
            Thread t = new Thread(peer, "synthetic-media");
            t.setDaemon(true);
            t.start();
            client.run(server.getLocalPort());
            peer.get(8, TimeUnit.SECONDS);
        }
    }

    public static void main(String[] args) throws Exception {
        final String album = "https://galleryapi.micloud.xiaomi.net/mic/gallery/";
        for (String route : new String[]{"v3/user/full", "v2.1/user/full_v2", "share/v2", "face/v1",
                "search/v1", "virtual/v1"}) check(GalleryWire.redirects(album + route));
        check(GalleryWire.redirects("https://statusapi.micloud.xiaomi.net/mic/status/v2/user/videoplay/level"));
        check(!GalleryWire.redirects("https://galleryapi.micloud.xiaomi.net.invalid/mic/gallery/v3"));
        check(!GalleryWire.redirects("https://example.invalid/mic/gallery/v3"));
        for (int code : new int[]{502, 503, 504}) {
            String mapped = GalleryWire.control("/mic/gallery/v3/user/full", code, "denied");
            check(mapped.contains("\"code\":10001") && mapped.contains("\"retryAfter\":30"));
        }
        check(GalleryWire.control("/mic/gallery/v3/user/full", 501, "unsupported").equals("unsupported"));
        check(GalleryWire.control("/mic/status/v2", 503, "paused").equals("paused"));
        String[] allowed = {"12","23"}, excluded = {"23"};
        String stock = "localFlag = 7 OR localFlag = 8";
        String scoped = GalleryWire.restrict(stock, "Cloud", "albums", allowed, excluded, false, false);
        check(scoped.startsWith("(" + stock + ") AND secretKey IS NULL AND localGroupId IN (SELECT _id FROM album WHERE "));
        check(scoped.contains("serverId <> 1000") && scoped.contains("serverId IN (12,23)")
            && scoped.contains("serverId NOT IN (23)") && scoped.endsWith("AND localFlag = 7"));
        check(!GalleryWire.restrict("1","Thumbnail","albums", allowed, EMPTY,false,false).contains("localFlag"));
        check(GalleryWire.restrict(stock,"Album","albums",allowed, EMPTY,false,false).equals("0"));
        check(GalleryWire.restrict(stock,"Cloud","off",allowed, EMPTY,false,false).equals("0"));
        check(GalleryWire.restrict(stock,"Cloud","albums", EMPTY, EMPTY,false,false).equals("0"));
        check(GalleryWire.restrict(stock,"Cloud","all",allowed, EMPTY,false,false).equals("0"));
        check(GalleryWire.restrict(stock,"Cloud","all",EMPTY, excluded,false,false).contains("serverId NOT IN (23)"));
        reject(() -> GalleryWire.restrict(stock,"Cloud","albums",new String[]{"2) OR 1=1"}, EMPTY,false,false));
        check(GalleryWire.restrict("1","Thumbnail","albums",allowed,EMPTY,false,true).equals("0"));
        check(GalleryWire.restrict("1","Cloud","all",EMPTY,EMPTY,false,false).contains("localFlag = 7"));
        check(!GalleryWire.restrict("1","Cloud","all",EMPTY,EMPTY,true,false).contains("localFlag"));
        check(!GalleryWire.restrict("1","Album","all",EMPTY,EMPTY,true,false).equals("0"));
        check(UP.equals(GalleryWire.session(null,"45","45",UP,UP,UP)));
        reject(() -> GalleryWire.session("44","45","45",UP,UP,UP));
        reject(() -> GalleryWire.session(null,"45","46",UP,UP,UP));
        reject(() -> GalleryWire.session(null,"45","45",UP,UP,"45"));
        reject(() -> GalleryWire.session(null,"45","45","45","45","45"));

        String origin = "http://127.0.0.1:4666";
        check(GalleryWire.mediaPath(4666, origin + CP, false).equals(CP));
        check(GalleryWire.mediaPath(4666, origin + THUMB, true).equals(THUMB));
        check(GalleryWire.mediaPath(4666, origin + KSS, true).equals(KSS));
        reject(() -> GalleryWire.mediaPath(4666, origin + THUMB, false));
        for (String bad : new String[]{"/../x",KSS+"?q=1", CP+"\r\nX:x", "/cloudpier-content/1/../2"}) {
            reject(() -> GalleryWire.mediaPath(4666, origin + bad, false));
        }
        String rollout = "/local/gallery/rollout";
        serve(rollout,null,"200 OK\r\nContent-Length: 65536",BODY,port ->
            check(LoopbackClient.request(port,KEY,"GET",rollout,null).body.length() == 65536));
        serve(rollout,null,"200 OK\r\nContent-Length: 65537",null,port ->
            reject(() -> LoopbackClient.request(port,KEY,"GET",rollout,null)));
        new Random(42).nextBytes(BODY);
        BODY[0]=(byte)0xff; BODY[1]=(byte)0xd8; BODY[2]=(byte)0xff;
        StringBuilder hex = new StringBuilder();
        for (byte b : MessageDigest.getInstance("SHA-1").digest(BODY)) hex.append(String.format("%02x", b & 255));
        String sha1 = hex.toString();
        Path dir = Files.createTempDirectory("gallery-wire-");
        Path target = dir.resolve(sha1 + ".101");
        String full = "200 OK\r\nContent-Length: " + BODY.length;
        try {
            Files.createFile(target);
            byte[] corrupt = BODY.clone(); corrupt[456] ^= 1;
            serve(CP,null,full,corrupt,port -> reject(() ->
                LoopbackClient.galleryOrigin(port,KEY,CP,target.toFile(),BODY.length,sha1)));
            check(Files.size(target) == 0);
            serve(CP,null,full,BODY,port ->
                LoopbackClient.galleryOrigin(port,KEY,CP,target.toFile(),BODY.length,sha1));
            check(Arrays.equals(Files.readAllBytes(target), BODY));
            Files.write(target, corrupt);
            reject(() -> LoopbackClient.galleryOrigin(1,KEY,CP,target.toFile(),BODY.length,sha1));
            check(Arrays.equals(Files.readAllBytes(target), corrupt));
            reject(() -> LoopbackClient.galleryOrigin(1,KEY,CP,dir.resolve("x").toFile(),BODY.length,sha1));
        } finally {
            Files.deleteIfExists(target);
            Files.deleteIfExists(dir);
        }
        serve(THUMB,null,full,BODY,port -> check(Arrays.equals(BODY,LoopbackClient.galleryThumb(port,KEY,THUMB))));
        serve(KSS,null,"200 OK\r\nContent-Length: 2097153",null,port ->
            reject(() -> LoopbackClient.galleryThumb(port,KEY,KSS)));
        String span = "61440-65535";
        byte[] tail = Arrays.copyOfRange(BODY,61440,65536);
        String good = "206 Partial Content\r\nContent-Length: 4096\r\nContent-Range: bytes " + span + "/65536";
        for (String path : new String[]{KSS,CP}) {
            serve(path,span,good,tail,port -> {
                LoopbackClient.GalleryReader reader = new LoopbackClient.GalleryReader(port,KEY,path,65536);
                byte[] out = new byte[4096];
                check(reader.read(61440,4096,out) == 4096 && Arrays.equals(out,tail));
                check(reader.read(65534,8,out) == 2 && out[1] == tail[4095]);
                check(reader.read(65536,8,out) == 0);
            });
            for (String bad : new String[]{full,good.replace("65536","65537"),
                    good+"\r\nContent-Length: 4096","206 Partial Content\r\nContent-Length: 4096",good}) {
                serve(path,span,bad,null,port -> reject(() ->
                    new LoopbackClient.GalleryReader(port,KEY,path,65536).read(61440,16,new byte[16])));
            }
        }
        System.out.println("Gallery wire: PASS");
    }
}
