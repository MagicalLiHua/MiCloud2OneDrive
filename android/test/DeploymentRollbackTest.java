package io.github.huali.micloud2onedrive.ui;

import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Comparator;
import java.util.concurrent.TimeUnit;
import java.util.stream.Stream;

/** Exercise the real deployment shell in a private tree, without su, a real core or network. */
public final class DeploymentRollbackTest {
    private static final String MOCKS =
            "pkill() { :; }\n" +
            "pidof() { return 1; }\n" +
            "nohup() { :; }\n" +
            "kill() { [ \"$1\" = -0 ]; }\n" +
            "toybox() {\n" +
            "  [ \"$1\" = timeout ] || return 1\n" +
            "  if [ \"$MODE\" = interrupt ]; then command kill -KILL $$; fi\n" +
            "  [ \"$(cat \"$BIN\")\" = good ]\n" +
            "}\n" +
            // Signal the deploying shell after it publishes the boot script and enables it.
            "rm() {\n" +
            "  command rm \"$@\" || return 1\n" +
            "  if [ \"$MODE\" = signal ] && [ \"$2\" = \"$DISABLED\" ]; then command kill -TERM $$; fi\n" +
            "}\n";

    private static void check(boolean ok, String message) {
        if (!ok) throw new AssertionError(message);
    }

    private static String read(Path path) throws Exception {
        return new String(Files.readAllBytes(path), StandardCharsets.UTF_8);
    }

    private static void deploy(Path root, String candidate, String mode, int expected) throws Exception {
        Files.write(root.resolve("candidate"), candidate.getBytes(StandardCharsets.UTF_8));
        String script = CoreServiceManager.deploymentScript("candidate").replace("/data/adb", ".");
        ProcessBuilder pb = new ProcessBuilder("/bin/sh", "-c", MOCKS + script).directory(root.toFile());
        pb.environment().put("MODE", mode);
        Process process = pb.redirectError(ProcessBuilder.Redirect.INHERIT).start();
        if (!process.waitFor(10, TimeUnit.SECONDS)) {
            process.destroyForcibly();
            throw new AssertionError("deployment timed out");
        }
        check(process.exitValue() == expected, mode + ": unexpected exit " + process.exitValue());
        if (!mode.equals("interrupt")) {
            try (Stream<Path> paths = Files.walk(root)) {
                check(paths.noneMatch(p -> p.toString().endsWith(".new") || p.toString().endsWith(".tmp")),
                        "staging files leaked");
            }
        }
    }

    public static void main(String[] args) throws Exception {
        Path root = Files.createTempDirectory("deploy-test-");
        Path bin = root.resolve("m2od/bin/m2od-core");
        Path backup = bin.resolveSibling("m2od-core.bak");
        Path boot = root.resolve("service.d/m2od-core.sh");
        Path bootBackup = bin.resolveSibling("m2od-core.service.bak");
        Path disabled = root.resolve("m2od/service.disabled");
        try {
            deploy(root, "bad", "health", CoreServiceManager.NOT_READY);
            check(Files.notExists(bin) && Files.notExists(boot) && Files.notExists(disabled),
                    "failed first install left core or autostart state");
            deploy(root, "good", "signal", CoreServiceManager.NOT_READY);
            check(Files.notExists(bin) && Files.notExists(boot), "interrupted first install left autostart");

            deploy(root, "good", "install", 0);
            Files.write(boot, "previous boot".getBytes(StandardCharsets.UTF_8));
            Files.createFile(disabled);
            deploy(root, "", "empty", CoreServiceManager.INVALID_CORE);
            check(Files.notExists(backup) && read(bin).equals("good"), "staging failure changed core");
            deploy(root, "bad", "health", CoreServiceManager.ROLLED_BACK);
            check(read(bin).equals("good") && read(boot).equals("previous boot") && Files.exists(disabled),
                    "health failure changed disabled installation");
            deploy(root, "good", "signal", CoreServiceManager.ROLLED_BACK);
            check(read(boot).equals("previous boot") && Files.exists(disabled), "signal changed autostart");

            Files.delete(disabled);
            deploy(root, "unverified", "interrupt", 137);
            check(read(bin).equals("unverified") && read(backup).equals("good"), "missing recovery snapshot");
            deploy(root, "bad", "retry", CoreServiceManager.ROLLED_BACK);
            check(read(bin).equals("good") && read(backup).equals("good"), "retry overwrote fallback");
            check(read(boot).equals("previous boot") && read(bootBackup).equals("previous boot")
                    && Files.notExists(disabled), "retry changed enabled installation");

            Files.delete(bin);
            deploy(root, "bad", "missing-live", CoreServiceManager.ROLLED_BACK);
            check(read(bin).equals("good") && read(backup).equals("good"), "backup alone was not recovered");

            deploy(root, "good", "success", 0);
            check(Files.isExecutable(bin) && Files.isExecutable(boot) && Files.notExists(disabled)
                    && Files.notExists(backup) && Files.notExists(bootBackup), "commit failed");
            System.out.println("deployment rollback / retry / first install: PASS");
        } finally {
            try (Stream<Path> paths = Files.walk(root)) {
                for (Path path : paths.sorted(Comparator.reverseOrder()).toArray(Path[]::new)) Files.delete(path);
            }
        }
    }
}
