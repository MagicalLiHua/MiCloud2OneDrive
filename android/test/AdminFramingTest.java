package io.github.huali.micloud2onedrive.ui;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.Arrays;
import org.json.JSONException;
import org.json.JSONObject;

public final class AdminFramingTest {
    private static final String OK = "HTTP/1.1 200 OK\r\n";
    private static final String CHUNKED = OK + "Transfer-Encoding: chunked\r\n\r\n";

    private static byte[] bytes(String s) {
        return s.getBytes(StandardCharsets.UTF_8);
    }

    private static void check(boolean ok) {
        if (!ok) throw new AssertionError();
    }

    private static void reject(String s) {
        try {
            CoreServiceManager.parseHttpResponse(bytes(s));
            throw new AssertionError("accepted broken frame");
        } catch (IOException expected) {}
    }

    private static void complete(String wire, int code, String body) throws IOException {
        byte[] data = bytes(wire);
        for (int i = 0; i < data.length; i++) {
            check(CoreServiceManager.parseFrame(Arrays.copyOf(data, i), false) == null);
        }
        check(CoreServiceManager.parseFrame(data, false) != null);
        CoreServiceManager.HttpResponse result = CoreServiceManager.parseHttpResponse(data);
        check(result.status == code && body.equals(result.body));
    }

    public static void main(String[] args) throws Exception {
        String fixed = OK + "Content-Length: 3\r\n\r\n好";
        complete(fixed, 200, "好");
        complete("HTTP/1.1 204 No Content\r\n\r\n", 204, "");
        complete("HTTP/1.1 304 Not Modified\r\nContent-Length: 200000\r\n\r\n", 304, "");
        check(CoreServiceManager.parseHttpResponse(bytes("HTTP/1.1 103 Early Hints\r\n\r\n")).status == 103);
        complete("HTTP/1.1 100 Continue\r\n\r\n" + fixed, 200, "好");
        complete(CHUNKED + "2;ext=x\r\nab\r\n1\r\nc\r\n0\r\nX-End: yes\r\n\r\n", 200, "abc");
        byte[] split = (CHUNKED + "1\r\n\u00e5\r\n2\r\n\u00a5\u00bd\r\n0\r\n\r\n")
                .getBytes(StandardCharsets.ISO_8859_1);
        check("好".equals(CoreServiceManager.parseHttpResponse(split).body));
        byte[] close = bytes(OK + "\r\n{}");
        check(CoreServiceManager.parseFrame(close, false) == null);
        check("{}".equals(CoreServiceManager.parseHttpResponse(close).body));
        reject(OK + "Content-Length: 3\r\n\r\nab");
        reject(OK + "Content-Length: 3\r\nContent-Length: 3\r\n\r\nabc");
        reject(OK + "Content-Length: 0\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n");
        reject(OK + "Content-Length: 9223372036854775808\r\n\r\n");
        reject(OK + "Content-Length: 32769\r\n\r\n");
        reject(OK + "\r\n" + new String(new char[32768]));
        reject(CHUNKED + "2\r\nab\r\n");
        reject(CHUNKED + "2\r\nab\r\n0\r\n");
        reject(CHUNKED + "8000\r\n");
        reject(CHUNKED + "z\r\n");
        reject(CHUNKED + "1\r\naXX0\r\n\r\n");
        check(SetupDialogs.decodeAdminResponse(CHUNKED + "2\r\n{}\r\n0\r\n\r\n").length() == 0);
        check(SetupDialogs.decodeAdminResponse("HTTP/1.1 204 No Content\r\n\r\n").length() == 0);
        check(SetupDialogs.slowDownInterval(60, 2) == 65);
        check(SetupDialogs.slowDownInterval(65, 90) == 90);
        check(SetupDialogs.slowDownInterval(Integer.MAX_VALUE, 0) == Integer.MAX_VALUE);
        for (String wire : new String[]{"HTTP/1.1 503 Busy\r\n\r\n",
                "HTTP/1.1 400 Bad Request\r\n\r\n{\"data\":{\"retryable\":true}}",
                OK + "\r\n{\"data\":{\"status\":\"transient_error\"}}"}) {
            JSONObject data = SetupDialogs.decodePoll(CoreServiceManager.parseHttpResponse(bytes(wire)));
            check("transient_error".equals(data.optString("status")));
        }
        try {
            SetupDialogs.decodePoll(CoreServiceManager.parseHttpResponse(bytes(
                    "HTTP/1.1 400 Bad Request\r\n\r\n{\"data\":{\"status\":\"expired_token\",\"retryable\":false}}")));
            throw new AssertionError("terminal failure treated as retryable");
        } catch (JSONException expected) {}
        System.out.println("admin-framing / device-poll: PASS");
    }
}
