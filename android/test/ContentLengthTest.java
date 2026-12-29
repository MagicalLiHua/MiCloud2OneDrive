package io.github.huali.micloud2onedrive;

import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;

/** Header-only checks: no large bodies or network access. */
public final class ContentLengthTest {
    private static long length(String value, long budget) throws IOException {
        String wire = "HTTP/1.1 200 OK\r\nContent-Length: " + value + "\r\n\r\n";
        return LoopbackClient.readHeaders(new ByteArrayInputStream(wire.getBytes(StandardCharsets.US_ASCII)),
                true, null, budget).contentLength;
    }

    private static void reject(String value, long budget) throws IOException {
        try {
            length(value, budget);
            throw new AssertionError("accepted invalid or over-budget length");
        } catch (IOException expected) {}
    }

    public static void main(String[] args) throws IOException {
        for (long n : new long[]{9_999_999_999L, 10_000_000_000L, 10L << 30, 256L << 30, Long.MAX_VALUE}) {
            if (length(Long.toString(n), n) != n) throw new AssertionError();
        }
        for (String bad : new String[]{"9223372036854775808", "00000000000000000001", "-1", "+1",
                "10\r\ncontent-length: 10", "10\r\nContent-Length: 20", "10, 10"}) {
            reject(bad, Long.MAX_VALUE);
        }
        reject("10000000000", 9_999_999_999L);
        reject("10000000000", 64L << 20);
        System.out.println("content-length: PASS");
    }
}
