package io.github.huali.micloud2onedrive;

import java.io.*;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.nio.file.*;
import java.security.MessageDigest;
import java.util.Arrays;
import java.util.Random;
import java.util.UUID;
import java.util.concurrent.*;
import java.util.stream.Stream;

/** Synthetic TCP fixtures only. No Android, device files, or external service. */
public final class VerifiedDownloadTest {
    private static final String PATH = "/kss/download/fid_0123456789abcdef01234567";
    private static final String AUTH = UUID.randomUUID().toString();
    private static final byte[] DATA = new byte[131097];
    private static String sha;

    private interface Work { void run() throws Exception; }
    private interface Client { void use(int port) throws Exception; }

    private static void check(boolean ok) {
        if (!ok) throw new AssertionError("unexpected attachment behavior");
    }

    private static void expectIO(Work task) throws Exception {
        try { task.run(); }
        catch (IOException expected) { return; }
        throw new AssertionError("invalid transfer accepted");
    }

    private static String length() { return "Content-Length: " + DATA.length + "\r\n"; }

    private static void serve(String status, String headers, byte[] body, CountDownLatch ready,
                              Client client) throws Exception {
        try (ServerSocket server = new ServerSocket(0, 2, InetAddress.getByName("127.0.0.1"))) {
            server.setSoTimeout(5000);
            FutureTask<Void> serving = new FutureTask<>(() -> {
                try (Socket peer = server.accept()) {
                    peer.setSoTimeout(5000);
                    BufferedReader reader = new BufferedReader(
                        new InputStreamReader(peer.getInputStream(), StandardCharsets.US_ASCII));
                    check(("GET " + PATH + " HTTP/1.1").equals(reader.readLine()));
                    boolean authorized = false;
                    String line;
                    while ((line = reader.readLine()) != null && !line.isEmpty()) {
                        if (line.equals("X-MiCloud-Local-Key: " + AUTH)) authorized = true;
                    }
                    check(authorized);
                    if (ready != null) {
                        ready.countDown();
                        check(ready.await(5, TimeUnit.SECONDS));
                    }
                    OutputStream out = peer.getOutputStream();
                    String response = "HTTP/1.1 " + status + "\r\nConnection: close\r\n" + headers + "\r\n";
                    out.write(response.getBytes(StandardCharsets.US_ASCII));
                    out.write(body);
                    out.flush();
                }
                return null;
            });
            Thread thread = new Thread(serving, "synthetic-loopback");
            thread.setDaemon(true);
            thread.start();
            client.use(server.getLocalPort());
            serving.get(8, TimeUnit.SECONDS);
        }
    }

    private static void download(int port, Path target) throws IOException {
        LoopbackClient.downloadVerified(port, AUTH, PATH, target.toFile(), DATA.length, sha);
    }

    private static void reject(Path target, String status, String headers, byte[] body) throws Exception {
        serve(status, headers, body, null, port -> expectIO(() -> download(port, target)));
        check(!Files.exists(target));
    }

    private static void noParts(Path folder) throws IOException {
        try (Stream<Path> files = Files.list(folder)) {
            check(files.noneMatch(p -> p.getFileName().toString().endsWith(".part")));
        }
    }

    private static void simultaneous(Path target) throws Exception {
        CountDownLatch ready = new CountDownLatch(2);
        ExecutorService pool = Executors.newFixedThreadPool(2);
        try {
            Callable<Void> task = () -> {
                serve("200 OK", length(), DATA, ready, port -> download(port, target));
                return null;
            };
            Future<Void> a = pool.submit(task);
            Future<Void> b = pool.submit(task);
            a.get(15, TimeUnit.SECONDS);
            b.get(15, TimeUnit.SECONDS);
            check(Arrays.equals(Files.readAllBytes(target), DATA));
        } finally {
            pool.shutdownNow();
        }
    }

    public static void main(String[] args) throws Exception {
        Path dir = Paths.get(args[0]);
        boolean android = "Dalvik".equals(System.getProperty("java.vm.name"));
        if (android) check(LoopbackClient.publisherReady());
        new Random(214L).nextBytes(DATA);
        StringBuilder hex = new StringBuilder();
        for (byte b : MessageDigest.getInstance("SHA-1").digest(DATA)) hex.append(String.format("%02x", b & 255));
        sha = hex.toString();
        Path target = dir.resolve("result");
        for (String bad : new String[] { "https://invalid.invalid" + PATH, PATH + "?x=1", PATH + "\r\nX: y",
                                         "/kss/download/../test", PATH + "/suffix" }) {
            expectIO(() -> LoopbackClient.downloadVerified(1, AUTH, bad, target.toFile(), DATA.length, sha));
        }
        expectIO(() -> LoopbackClient.downloadVerified(1, AUTH, PATH, target.toFile(), 0, sha));
        expectIO(() -> LoopbackClient.downloadVerified(1, AUTH, PATH, target.toFile(), 67108865L, sha));
        expectIO(() -> LoopbackClient.downloadVerified(1, AUTH, PATH, target.toFile(), 1, "not-a-hash"));
        for (String status : new String[] { "302 Found", "206 Partial Content", "500 Internal Server Error" }) {
            reject(target, status, length(), new byte[0]);
        }
        for (String headers : new String[] { "", length() + length(), "Content-Length: 1\r\n",
                "Content-Length: invalid\r\n", length() + "Transfer-Encoding: chunked\r\n" }) {
            reject(target, "200 OK", headers, new byte[0]);
        }
        byte[] corrupt = DATA.clone();
        corrupt[65540] ^= 1;
        reject(target, "200 OK", length() + "X-Blob-Sha1: " + sha + "\r\n", corrupt);
        reject(target, "200 OK", length(), Arrays.copyOf(DATA, DATA.length - 1));
        reject(target, "200 OK", length(), Arrays.copyOf(DATA, DATA.length + 1));
        noParts(dir);
        Files.write(target, corrupt);
        expectIO(() -> download(1, target));
        check(Arrays.equals(Files.readAllBytes(target), corrupt));
        Files.delete(target);
        serve("200 OK", length(), DATA, null, port -> download(port, target));
        check(Arrays.equals(Files.readAllBytes(target), DATA));
        download(1, target); // Idempotence: matching file requires no network.
        // Delete only our own verified fixture. Require a second real socket
        // request for the missing target rather than reusing the initial copy.
        Files.delete(target);
        check(Files.notExists(target, LinkOption.NOFOLLOW_LINKS));
        serve("200 OK", length(), DATA, null, port -> download(port, target));
        check(Arrays.equals(Files.readAllBytes(target), DATA));
        if (args.length < 2 || !"fuse".equals(args[1])) {
            Path symlink = dir.resolve("link");
            Files.createSymbolicLink(symlink, target.getFileName());
            expectIO(() -> download(1, symlink));
            check(Files.isSymbolicLink(symlink));
        }
        // A competing file arrives *after* the absence check, before publish.
        Path conflict = dir.resolve("conflict-测试-🌿");
        CountDownLatch held = new CountDownLatch(2);
        serve("200 OK", length(), DATA, held, port -> {
            FutureTask<Void> attempt = new FutureTask<>(() -> {
                expectIO(() -> download(port, conflict));
                return null;
            });
            Thread t = new Thread(attempt, "competing-publisher");
            t.setDaemon(true);
            t.start();
            long stop = System.nanoTime() + TimeUnit.SECONDS.toNanos(3);
            while (held.getCount() == 2 && System.nanoTime() < stop) Thread.sleep(5);
            check(held.getCount() == 1);
            Files.write(conflict, corrupt, StandardOpenOption.CREATE_NEW);
            held.countDown();
            attempt.get(6, TimeUnit.SECONDS);
        });
        check(Arrays.equals(Files.readAllBytes(conflict), corrupt));
        Files.delete(conflict);
        serve("200 OK", length(), DATA, null, port -> download(port, conflict));
        check(Arrays.equals(Files.readAllBytes(conflict), DATA));
        simultaneous(dir.resolve("race"));
        noParts(dir);
        serve("200 OK", "Content-Length: 20000000\r\n", new byte[0], null,
              port -> expectIO(() -> LoopbackClient.request(port, AUTH, "GET", PATH, null)));
        System.out.println("verified-download: PASS");
    }
}
