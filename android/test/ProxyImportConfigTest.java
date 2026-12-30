package io.github.huali.micloud2onedrive.ui;

import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.concurrent.TimeUnit;

/** Verify generated mihomo config and blind proxy import script without root or secrets. */
public final class ProxyImportConfigTest {
    private static void check(boolean ok, String msg) {
        if (!ok) throw new AssertionError(msg);
    }

    private static String read(Path p) throws Exception {
        return new String(Files.readAllBytes(p), StandardCharsets.UTF_8);
    }

    public static void main(String[] args) throws Exception {
        // 1. Validate generated optimized config invariants.
        String cfg = CoreServiceManager.buildOptimizedProxyConfig();
        check(cfg.contains("tun:\n  enable: false"), "TUN must stay disabled");
        check(cfg.contains("routing-mark: 131072"), "routing-mark 0x20000 required for VPN bypass");
        check(cfg.contains("bind-address: \"127.0.0.1\""), "must bind loopback only");
        check(cfg.contains("allow-lan: false"), "allow-lan must stay false");
        check(cfg.contains("DOMAIN-SUFFIX,svc.ms,OneDrive"), "svc.ms thumbnail CDN required");
        check(cfg.contains("DOMAIN-SUFFIX,spo-msedge.net,OneDrive"), "spo-msedge.net CDN required");
        check(cfg.contains("MATCH,REJECT"), "must reject non-Microsoft domains");
        check(cfg.contains("exclude-filter:"), "must exclude fake/info and IPv6 nodes");
        check(cfg.contains("onedrive-vless-jp"), "must include JP VLESS priority provider");
        check(!cfg.contains("YOUR_SUBSCRIPTION_URL_HERE"), "file mode must not hold placeholder URL");

        // 2. Reject invalid/injectable file paths.
        check(CoreServiceManager.proxyImportScript("file", "/tmp/bad'path.yaml") == null, "must reject quote");
        check(CoreServiceManager.proxyImportScript("file", "/tmp/bad\npath.yaml") == null, "must reject newline");
        check(CoreServiceManager.proxyImportScript("file", "") == null, "must reject empty path");

        // 3. Exercise blind file-mode import script in an isolated temp dir with mock mihomo/runner.
        Path root = Files.createTempDirectory("proxy-import-test-");
        try {
            Path bin = root.resolve("m2od/proxy/mihomo");
            Path script = root.resolve("service.d/m2od-proxy.sh");
            Files.createDirectories(bin.getParent());
            Files.createDirectories(script.getParent());
            Files.write(bin, ("#!/bin/sh\n" +
                    "if [ \"$1\" = \"-t\" ]; then\n" +
                    "  grep -q 'routing-mark: 131072' \"$5\" && exit 0 || exit 1\n" +
                    "fi\nexit 0\n").getBytes(StandardCharsets.UTF_8));
            bin.toFile().setExecutable(true);
            Files.write(script, "#!/bin/sh\nexit 0\n".getBytes(StandardCharsets.UTF_8));
            script.toFile().setExecutable(true);

            String dummySecret = "DUMMY_TEST_PASSWORD_9999";
            String dummyYaml = "mixed-port: 7890\r\n" +
                    "proxies:\r\n" +
                    "  - {name: dummy-jp-vless, type: vless, server: node.invalid, port: 443, uuid: " + dummySecret + "}\r\n" +
                    "  - {name: dummy-sg-trojan, type: trojan, server: node2.invalid, port: 443, password: " + dummySecret + "}\r\n" +
                    "proxy-groups:\r\n" +
                    "  - {name: G, type: select, proxies: [dummy-jp-vless]}\r\n";
            Path src = root.resolve("src.yaml");
            Files.write(src, dummyYaml.getBytes(StandardCharsets.UTF_8));

            String sh = CoreServiceManager.proxyImportScript("file", src.toAbsolutePath().toString())
                    .replace("/data/adb", root.toAbsolutePath().toString());
            ProcessBuilder pb = new ProcessBuilder("/bin/sh", "-c", sh).redirectErrorStream(true);
            Process proc = pb.start();
            java.io.ByteArrayOutputStream bos = new java.io.ByteArrayOutputStream();
            byte[] buf = new byte[4096];
            int n;
            while ((n = proc.getInputStream().read(buf)) != -1) bos.write(buf, 0, n);
            byte[] outBytes = bos.toByteArray();
            check(proc.waitFor(10, TimeUnit.SECONDS), "import script timed out");
            String out = new String(outBytes, StandardCharsets.UTF_8);
            check(proc.exitValue() == 0, "expected exit 0, got " + proc.exitValue() + " out=" + out);
            check(out.contains("SOURCE_KIND=file"), "missing SOURCE_KIND=file");
            check(out.contains("PROXY_NODES=2"), "expected PROXY_NODES=2, got " + out);
            check(out.contains("OK=1"), "missing OK=1");
            check(!out.contains(dummySecret), "secret leaked to stdout!");
            check(!out.contains("node.invalid"), "server leaked to stdout!");
            check(!out.contains("dummy-jp-vless"), "node name leaked to stdout!");

            Path prov = root.resolve("m2od/proxy/providers/onedrive.yaml");
            String provText = read(prov);
            check(provText.startsWith("proxies:\n"), "provider must start with proxies:");
            check(!provText.contains("proxy-groups:"), "must extract only proxies: block");
            check(!provText.contains("\r"), "must strip CR characters");
            check(read(root.resolve("m2od/proxy/config.yaml")).contains("routing-mark: 131072"), "config missing mark");

            // 4. Empty/missing proxies: block must fail closed with PROXY_SOURCE_NOT_FOUND.
            Path badSrc = root.resolve("bad.yaml");
            Files.write(badSrc, "mixed-port: 7890\nrules:\n  - MATCH,DIRECT\n".getBytes(StandardCharsets.UTF_8));
            String badSh = CoreServiceManager.proxyImportScript("file", badSrc.toAbsolutePath().toString())
                    .replace("/data/adb", root.toAbsolutePath().toString());
            Process badProc = new ProcessBuilder("/bin/sh", "-c", badSh).start();
            check(badProc.waitFor(10, TimeUnit.SECONDS), "bad import timed out");
            check(badProc.exitValue() == CoreServiceManager.PROXY_SOURCE_NOT_FOUND, "expected PROXY_SOURCE_NOT_FOUND");
        } finally {
            try (java.util.stream.Stream<Path> s = Files.walk(root)) {
                s.sorted(java.util.Comparator.reverseOrder()).forEach(p -> p.toFile().delete());
            }
        }
        System.out.println("proxy import config / blind extraction / secret isolation: PASS");
    }
}
