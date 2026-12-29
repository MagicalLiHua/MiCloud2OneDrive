package io.github.huali.micloud2onedrive;

import java.io.*;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;
import java.nio.channels.Channels;
import java.nio.channels.FileChannel;
import java.nio.file.*;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.Map;

/**
 * Minimal raw loopback HTTP/1.1 client strictly locked to 127.0.0.1.
 * Avoids Android networkSecurityConfig cleartext restrictions while never
 * leaving the device or touching external hosts.
 */
final class LoopbackClient {
    private static final int CONNECT_TIMEOUT_MS = 5000;
    private static final int READ_TIMEOUT_MS = 210000;
    private static final long MAX_THUMB = 2L << 20;
    private static final long MAX_MEDIA = 256L << 30;
    private static final long MAX_ATTACHMENT = 64L * 1024 * 1024;
    static final String GALLERY_ROLLOUT = "/local/gallery/rollout";
    private static final long MAX_ROLLOUT = 64L * 1024;
    private static final long MAX_CONTROL = 16L * 1024 * 1024;

    static final class Response {
        final int status;
        final String body;
        Response(int status, String body) {
            this.status = status;
            this.body = body;
        }
    }

    private LoopbackClient() {}

    private static Socket connect(int port) throws IOException {
        if (port <= 0 || port > 65535) throw new IOException("Invalid loopback port");
        Socket s = new Socket();
        s.connect(new InetSocketAddress("127.0.0.1", port), CONNECT_TIMEOUT_MS);
        s.setSoTimeout(READ_TIMEOUT_MS);
        return s;
    }

    static String encodeForm(Map<?, ?> params) {
        if (params == null || params.isEmpty()) return "";
        StringBuilder sb = new StringBuilder();
        for (Map.Entry<?, ?> e : params.entrySet()) {
            if (e.getKey() == null) continue;
            if (sb.length() > 0) sb.append('&');
            try {
                sb.append(URLEncoder.encode(String.valueOf(e.getKey()), "UTF-8"));
                sb.append('=');
                sb.append(URLEncoder.encode(e.getValue() == null ? "" : String.valueOf(e.getValue()), "UTF-8"));
            } catch (UnsupportedEncodingException ex) {
                throw new IllegalStateException(ex);
            }
        }
        return sb.toString();
    }

    static Response request(int port, String key, String method, String pathAndQuery, String formBody) throws IOException {
        byte[] bodyBytes = formBody == null ? new byte[0] : formBody.getBytes(StandardCharsets.UTF_8);
        try (Socket s = connect(port)) {
            OutputStream out = new BufferedOutputStream(s.getOutputStream());
            StringBuilder hdr = new StringBuilder();
            hdr.append(method).append(' ').append(pathAndQuery).append(" HTTP/1.1\r\n");
            hdr.append("Host: 127.0.0.1:").append(port).append("\r\n");
            hdr.append("X-MiCloud-Local-Key: ").append(key).append("\r\n");
            hdr.append("Connection: close\r\n");
            if (!"GET".equals(method) && !"HEAD".equals(method)) {
                hdr.append("Content-Type: application/x-www-form-urlencoded; charset=UTF-8\r\n");
                hdr.append("Content-Length: ").append(bodyBytes.length).append("\r\n");
            }
            hdr.append("\r\n");
            out.write(hdr.toString().getBytes(StandardCharsets.US_ASCII));
            if (bodyBytes.length > 0 && !"GET".equals(method)) {
                out.write(bodyBytes);
            }
            out.flush();
            return readTextResponse(new BufferedInputStream(s.getInputStream()),
                GALLERY_ROLLOUT.equals(pathAndQuery) ? MAX_ROLLOUT : MAX_CONTROL);
        }
    }

    static Response putStream(int port, String key, String path, InputStream data, long size) throws IOException {
        try (Socket s = connect(port)) {
            OutputStream out = new BufferedOutputStream(s.getOutputStream());
            StringBuilder hdr = new StringBuilder();
            hdr.append("PUT ").append(path).append(" HTTP/1.1\r\n");
            hdr.append("Host: 127.0.0.1:").append(port).append("\r\n");
            hdr.append("X-MiCloud-Local-Key: ").append(key).append("\r\n");
            hdr.append("Content-Type: application/octet-stream\r\n");
            hdr.append("Content-Length: ").append(size).append("\r\n");
            hdr.append("Connection: close\r\n\r\n");
            out.write(hdr.toString().getBytes(StandardCharsets.US_ASCII));
            byte[] buf = new byte[65536];
            long sent = 0;
            int n;
            while ((n = data.read(buf)) != -1) {
                out.write(buf, 0, n);
                sent += n;
            }
            out.flush();
            if (size >= 0 && sent != size) {
                throw new IOException("Upload size mismatch: sent=" + sent + " expected=" + size);
            }
            return readTextResponse(new BufferedInputStream(s.getInputStream()), MAX_CONTROL);
        }
    }

    /** Publish a complete local attachment or leave the original destination untouched. */
    static void downloadVerified(int port, String key, String path, File dest,
                                  long expectedSize, String expectedSha1) throws IOException {
        if (port <= 0 || port > 65535 || key == null || !key.matches("[!-~]+")
                || path == null || !path.matches("/kss/download/fid_[a-f0-9]{24}")
                || expectedSize <= 0 || expectedSize > MAX_ATTACHMENT || dest == null
                || expectedSha1 == null || !expectedSha1.matches("[a-fA-F0-9]{40}")) {
            throw new IOException("Invalid local attachment request");
        }
        Path target = dest.toPath().toAbsolutePath();
        Path parent = target.getParent();
        if (parent == null) throw new IOException("Missing attachment directory");
        if (Files.exists(target, LinkOption.NOFOLLOW_LINKS)) {
            checkExisting(target, expectedSize, expectedSha1);
            return;
        }
        Files.createDirectories(parent);
        try (Socket socket = connect(port)) {
            String request = "GET " + path + " HTTP/1.1\r\n"
                + "Host: 127.0.0.1:" + port + "\r\n"
                + "X-MiCloud-Local-Key: " + key + "\r\nConnection: close\r\n\r\n";
            OutputStream out = socket.getOutputStream();
            out.write(request.getBytes(StandardCharsets.US_ASCII));
            out.flush();
            BufferedInputStream in = new BufferedInputStream(socket.getInputStream());
            HeaderResult hr = readHeaders(in, true, null, expectedSize);
            if (hr.status != 200 || hr.contentLength != expectedSize) {
                throw new IOException("Unexpected local attachment response");
            }
            Path temp = Files.createTempFile(parent, ".m2od-", ".part");
            try {
                try (FileChannel file = FileChannel.open(temp, StandardOpenOption.WRITE, LinkOption.NOFOLLOW_LINKS)) {
                    copyVerified(in, Channels.newOutputStream(file), expectedSize, expectedSha1);
                    file.force(true);
                }
                try {
                    publishExclusive(temp, target);
                } catch (FileAlreadyExistsException race) {
                    checkExisting(target, expectedSize, expectedSha1);
                } catch (UnsupportedOperationException unsupported) {
                    throw new IOException("Atomic attachment publish unavailable");
                }
            } finally {
                Files.deleteIfExists(temp);
            }
        }
    }

    // OriginDownloader creates an empty SHA1.localRowId staging file before
    // invoking KSS. Never replace an existing inode or touch a final media path.
    static void galleryOrigin(int port, String key, String path, File dest,
                              long size, String sha1) throws IOException {
        if (size <= 0 || size > MAX_MEDIA || sha1 == null || !sha1.matches("[0-9a-fA-F]{40}")
                || dest == null || !dest.getName().matches("(?i)" + sha1 + "[.][0-9]+")
                || !(path.matches("/cloudpier-content/[1-9][0-9]{0,18}")
                    || path.equals("/kss/download/fid_" + sha1.substring(0,24).toLowerCase(java.util.Locale.ROOT)))) {
            throw new IOException("Invalid Gallery staging binding");
        }
        Path target = dest.toPath();
        if (!Files.isRegularFile(target, LinkOption.NOFOLLOW_LINKS)) throw new IOException("Missing staging file");
        if (Files.size(target) > 0) {
            checkExisting(target, size, sha1);
            return;
        }
        try (Socket socket = connect(port)) {
            InputStream in = galleryGet(socket, port, key, path, "");
            if (readHeaders(in, true, null, size).contentLength != size) throw new IOException("Incorrect Gallery length");
            try (FileChannel channel = FileChannel.open(target, StandardOpenOption.WRITE, LinkOption.NOFOLLOW_LINKS);
                 java.nio.channels.FileLock lock = channel.tryLock()) {
                if (lock == null || channel.size() != 0) throw new IOException("Staging file busy");
                try {
                    copyVerified(in, Channels.newOutputStream(channel), size, sha1);
                    channel.force(true);
                } catch (IOException failed) {
                    channel.truncate(0);
                    throw failed;
                }
            }
        }
    }

    private static InputStream galleryGet(Socket socket, int port, String key, String path, String range)
            throws IOException {
        if (key == null || !key.matches("[!-~]+")) throw new IOException("Invalid loopback key");
        String request = "GET " + path + " HTTP/1.1\r\nHost: 127.0.0.1:" + port
            + "\r\nX-MiCloud-Local-Key: " + key + "\r\n" + range + "Connection: close\r\n\r\n";
        socket.getOutputStream().write(request.getBytes(StandardCharsets.US_ASCII));
        return new BufferedInputStream(socket.getInputStream());
    }

    static byte[] galleryThumb(int port, String key, String path) throws IOException {
        if (!path.matches("/(cloudpier-thumb/[1-9][0-9]{0,18}|kss/download/fid_[a-f0-9]{24})")) {
            throw new IOException("Invalid thumbnail route");
        }
        try (Socket socket = connect(port)) {
            InputStream in = galleryGet(socket, port, key, path, "");
            HeaderResult h = readHeaders(in, false, null, MAX_THUMB);
            if (h.status != 200 || (!h.chunked && h.contentLength < 1)) throw new IOException("No thumbnail");
            ByteArrayOutputStream bytes = new ByteArrayOutputStream();
            copyBody(in, bytes, h.chunked, h.contentLength, MAX_THUMB);
            byte[] b = bytes.toByteArray();
            if (b.length < 12 || !((b[0] == -1 && b[1] == -40 && b[2] == -1)
                    || (b[0] == -119 && b[1] == 'P' && b[2] == 'N' && b[3] == 'G')
                    || (b[0] == 'R' && b[1] == 'I' && b[2] == 'F' && b[3] == 'F'
                        && b[8] == 'W' && b[9] == 'E' && b[10] == 'B' && b[11] == 'P'))) {
                throw new IOException("Invalid thumbnail");
            }
            return b;
        }
    }

    // One bounded cache per active player. A failed read never populates it.
    static final class GalleryReader {
        private final int port;
        private final String key, path;
        final long size;
        private byte[] block;
        private long base;

        GalleryReader(int port, String key, String path, long size) throws IOException {
            if (size <= 0 || size > MAX_MEDIA
                    || !path.matches("/(cloudpier-content/[1-9][0-9]{0,18}|kss/download/fid_[a-f0-9]{24})")) {
                throw new IOException("Invalid video source");
            }
            this.port = port;
            this.key = key;
            this.path = path;
            this.size = size;
        }

        synchronized int read(long pos, int length, byte[] out) throws IOException {
            if (pos < 0 || length < 0 || length > out.length) throw new IOException("Invalid range");
            if (pos >= size || length == 0) return 0;
            int total = 0;
            while (total < length && pos < size) {
                if (block == null || pos < base || pos >= base + block.length) load(pos);
                int offset = (int) (pos - base);
                int copied = Math.min(length - total, block.length - offset);
                System.arraycopy(block, offset, out, total, copied);
                total += copied;
                pos += copied;
            }
            return total;
        }

        private void load(long pos) throws IOException {
            int count = (int) Math.min(1024 * 1024L, size - pos);
            String span = pos + "-" + (pos + count - 1);
            try (Socket s = connect(port)) {
                s.setSoTimeout(30000);
                InputStream in = galleryGet(s, port, key, path, "Range: bytes=" + span + "\r\n");
                HeaderResult h = readHeaders(in, true, "bytes " + span + "/" + size, count);
                if (h.contentLength != count) throw new IOException("Incorrect video range length");
                byte[] fresh = new byte[count];
                new DataInputStream(in).readFully(fresh);
                if (in.read() != -1) throw new IOException("Extra video bytes");
                block = fresh;
                base = pos;
            }
        }
    }

    private static native int renameExclusive(byte[] parent, byte[] source, byte[] target);

    private static final class Publisher {
        static final boolean ANDROID = "Dalvik".equals(System.getProperty("java.vm.name"));
        static final boolean READY = load();
        private static boolean load() {
            if (!ANDROID) return false;
            try {
                System.loadLibrary("m2od_publish");
                return true;
            } catch (LinkageError | SecurityException unavailable) { return false; }
        }
    }

    static boolean publisherReady() { return Publisher.READY; }

    // Use standard UTF-8, not JNI modified UTF-8 (non-BMP filenames differ).
    private static byte[] encoded(Path path) throws IOException {
        String name = path.toString();
        byte[] bytes = name.getBytes(StandardCharsets.UTF_8);
        if (!name.equals(new String(bytes, StandardCharsets.UTF_8))) {
            throw new IOException("Invalid attachment path");
        }
        return bytes;
    }

    private static void publishExclusive(Path temp, Path target) throws IOException {
        if (!temp.getParent().equals(target.getParent())) throw new IOException("Directory mismatch");
        if (!Publisher.ANDROID) {
            // Portable host JVM fixtures only. Android never relies on hard links.
            Files.createLink(target, temp);
            return;
        }
        if (!publisherReady()) throw new IOException("Attachment publisher unavailable");
        // ATOMIC_MOVE may replace a concurrent writer. No check-then-rename,
        // direct copy, or non-exclusive fallback on unsupported filesystems.
        final int status;
        try {
            status = renameExclusive(encoded(target.getParent()), encoded(temp.getFileName()),
                    encoded(target.getFileName()));
        } catch (LinkageError unavailable) {
            throw new IOException("Attachment publisher unavailable");
        }
        if (status == 1) throw new FileAlreadyExistsException("Attachment destination exists");
        if (status != 0) throw new IOException("Atomic attachment publish unavailable");
    }

    private static void checkExisting(Path target, long size, String sha1) throws IOException {
        if (!Files.isRegularFile(target, LinkOption.NOFOLLOW_LINKS) || Files.size(target) != size) {
            throw new IOException("Attachment destination conflict");
        }
        try (InputStream in = Files.newInputStream(target, LinkOption.NOFOLLOW_LINKS)) {
            copyVerified(in, null, size, sha1);
        }
    }

    // Only used with a regular file or the dedicated Connection: close socket.
    private static void copyVerified(InputStream in, OutputStream out, long size, String sha1) throws IOException {
        MessageDigest hash;
        try { hash = MessageDigest.getInstance("SHA-1"); }
        catch (NoSuchAlgorithmException missing) { throw new IOException("Digest unavailable"); }
        byte[] bytes = new byte[65536];
        long remaining = size;
        int n;
        while ((n = in.read(bytes)) != -1) {
            if (n > remaining) throw new IOException("Excess attachment bytes");
            remaining -= n;
            hash.update(bytes, 0, n);
            if (out != null) out.write(bytes, 0, n);
        }
        if (remaining != 0) throw new EOFException("Incomplete attachment");
        StringBuilder actual = new StringBuilder(40);
        for (byte b : hash.digest()) {
            actual.append(Character.forDigit((b & 255) >>> 4, 16));
            actual.append(Character.forDigit(b & 15, 16));
        }
        if (!sha1.equalsIgnoreCase(actual.toString())) throw new IOException("Attachment digest mismatch");
    }

    static int downloadToFile(int port, String key, String path, File dest) throws IOException {
        File parent = dest.getParentFile();
        if (parent != null && !parent.isDirectory()) parent.mkdirs();
        File tmp = new File(parent, "." + dest.getName() + ".micloud_tmp");
        try (Socket s = connect(port)) {
            OutputStream out = new BufferedOutputStream(s.getOutputStream());
            String req = "GET " + path + " HTTP/1.1\r\n"
                + "Host: 127.0.0.1:" + port + "\r\n"
                + "X-MiCloud-Local-Key: " + key + "\r\n"
                + "Connection: close\r\n\r\n";
            out.write(req.getBytes(StandardCharsets.US_ASCII));
            out.flush();
            BufferedInputStream in = new BufferedInputStream(s.getInputStream());
            HeaderResult hr = readHeaders(in, false, null, MAX_MEDIA);
            if (hr.status != 200) {
                return hr.status;
            }
            try (FileOutputStream fos = new FileOutputStream(tmp)) {
                copyBody(in, fos, hr.chunked, hr.contentLength, MAX_MEDIA);
                fos.getFD().sync();
            }
            if (!tmp.renameTo(dest)) {
                throw new IOException("Failed to rename downloaded file");
            }
            return 200;
        } finally {
            if (tmp.exists()) tmp.delete();
        }
    }

    static final class HeaderResult {
        final int status;
        final long contentLength;
        final boolean chunked;
        HeaderResult(int status, long contentLength, boolean chunked) {
            this.status = status;
            this.contentLength = contentLength;
            this.chunked = chunked;
        }
    }

    private static String readLineAscii(InputStream in) throws IOException {
        ByteArrayOutputStream bos = new ByteArrayOutputStream();
        int b;
        while ((b = in.read()) != -1) {
            if (b == '\n') break;
            if (bos.size() >= 16384) throw new IOException("Oversized HTTP line");
            if (b != '\r') bos.write(b);
        }
        if (b == -1 && bos.size() == 0) return null;
        return new String(bos.toByteArray(), StandardCharsets.US_ASCII);
    }

    static HeaderResult readHeaders(InputStream in, boolean fixedAttachment, String range, long budget)
            throws IOException {
        boolean gotRange = false;
        String statusLine = readLineAscii(in);
        if (statusLine == null) throw new IOException("Empty HTTP response");
        if (fixedAttachment && !statusLine.matches("HTTP/1\\.[01] " + (range == null ? "200" : "206") + "(?: .*|$)")) {
            throw new IOException("Attachment request failed");
        }
        String[] parts = statusLine.split(" ");
        int status = parts.length >= 2 ? Integer.parseInt(parts[1]) : 500;
        long len = -1;
        boolean chunked = false;
        String line;
        int count = 0;
        while ((line = readLineAscii(in)) != null && !line.isEmpty()) {
            if (++count > 128) throw new IOException("Too many HTTP headers");
            int colon = line.indexOf(':');
            if (colon <= 0 || !line.substring(0, colon).matches("[!#$%&'*+.^_`|~0-9a-zA-Z-]+")) {
                throw new IOException("Invalid HTTP header");
            }
            String low = line.toLowerCase(java.util.Locale.ROOT);
            if (range != null && low.startsWith("content-range:")) {
                if (gotRange || !range.equals(line.substring(14).trim())) throw new IOException("Invalid video range");
                gotRange = true;
                continue;
            }
            if (fixedAttachment && (low.startsWith("transfer-encoding:") || low.startsWith("content-range:")
                    || low.startsWith("content-encoding:"))) throw new IOException("Unexpected attachment framing");
            if (low.startsWith("content-length:")) {
                String length = line.substring(15).trim();
                if (len >= 0 || chunked || !length.matches("[0-9]{1,19}")) {
                    throw new IOException("Invalid HTTP length");
                }
                try {
                    len = Long.parseLong(length);
                } catch (NumberFormatException overflow) {
                    throw new IOException("Invalid HTTP length");
                }
                if (len > budget) throw new IOException("Oversized HTTP response");
            } else if (low.startsWith("transfer-encoding:")) {
                if (len >= 0 || chunked || !"chunked".equals(low.substring(18).trim())) {
                    throw new IOException("Invalid HTTP framing");
                }
                chunked = true;
            }
        }
        if (line == null) throw new EOFException("Truncated HTTP headers");
        if (range != null && !gotRange) throw new IOException("Missing video range");
        return new HeaderResult(status, len, chunked);
    }

    private static void copyBody(InputStream in, OutputStream out, boolean chunked, long contentLength, long budget) throws IOException {
        if (contentLength > budget) throw new IOException("Oversized HTTP response");
        byte[] buf = new byte[65536];
        if (chunked) {
            while (true) {
                String szLine = readLineAscii(in);
                if (szLine == null) throw new EOFException("Missing final HTTP chunk");
                int semi = szLine.indexOf(';');
                if (semi >= 0) szLine = szLine.substring(0, semi);
                int chunkLen = Integer.parseInt(szLine.trim(), 16);
                if (chunkLen < 0) throw new IOException("Invalid chunk size");
                if (chunkLen == 0) {
                    readLineAscii(in);
                    break;
                }
                if (chunkLen > budget) throw new IOException("Oversized HTTP response");
                budget -= chunkLen;
                int rem = chunkLen;
                while (rem > 0) {
                    int r = in.read(buf, 0, Math.min(buf.length, rem));
                    if (r == -1) throw new EOFException("Unexpected EOF in chunked body");
                    out.write(buf, 0, r);
                    rem -= r;
                }
                if (!"".equals(readLineAscii(in))) throw new EOFException("Incomplete chunk");
            }
        } else if (contentLength >= 0) {
            long rem = contentLength;
            while (rem > 0) {
                int r = in.read(buf, 0, (int) Math.min(buf.length, rem));
                if (r == -1) throw new EOFException("Unexpected EOF in fixed body");
                out.write(buf, 0, r);
                rem -= r;
            }
        } else {
            int r;
            while ((r = in.read(buf)) != -1) {
                if (r > budget) throw new IOException("Oversized HTTP response");
                budget -= r;
                out.write(buf, 0, r);
            }
        }
    }

    private static Response readTextResponse(InputStream in, long budget) throws IOException {
        HeaderResult hr = readHeaders(in, false, null, budget);
        ByteArrayOutputStream bos = new ByteArrayOutputStream();
        copyBody(in, bos, hr.chunked, hr.contentLength, budget);
        return new Response(hr.status, new String(bos.toByteArray(), StandardCharsets.UTF_8));
    }
}
