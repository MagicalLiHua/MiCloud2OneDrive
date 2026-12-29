package io.github.huali.micloud2onedrive.ui;

import android.app.Activity;
import android.app.Dialog;
import android.content.Intent;
import android.net.Uri;
import android.text.InputType;
import android.text.method.PasswordTransformationMethod;
import android.view.Gravity;
import android.view.View;
import android.view.WindowManager;
import android.view.inputmethod.EditorInfo;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.TextView;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.net.URI;
import java.util.concurrent.ExecutorService;

import static android.view.ViewGroup.LayoutParams.MATCH_PARENT;
import static android.view.ViewGroup.LayoutParams.WRAP_CONTENT;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.BLUE;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.RED;

/** One short-lived form per sheet. ManagerActivity owns presentation and dismissal. */
public final class SetupDialogs {
    private static final String[] REGIONS = {"global", "21vianet"};
    private static final String[] CHUNKS = {"1.25", "2.5", "5", "10"};
    private static final int[] CHUNK_BYTES = {1280 << 10, 2560 << 10, 5 << 20, 10 << 20};
    private static final String[] CONCURRENCIES = {"1", "2", "4", "8"};
    private static final int[] CONCURRENCY_VALS = {1, 2, 4, 8};
    private static final String[] DOH_LABELS = {"系统", "阿里", "腾讯", "自定义"};
    private static final String[] DOH_PRESETS = {"system", "alidns", "dnspod", "custom"};
    private static final int ALIGN = 320 * 1024;

    private final Activity activity;
    private final MiuixStyle s;
    private final ExecutorService worker;
    private final LinearLayout form;
    private final TextView status;
    private final Dialog dialog;
    private boolean busy;

    private SetupDialogs(Activity activity, MiuixStyle style, ExecutorService worker,
                         int inset, String title) {
        this.activity = activity;
        this.s = style;
        this.worker = worker;
        form = s.stack(false);
        form.setImportantForAutofill(View.IMPORTANT_FOR_AUTOFILL_NO_EXCLUDE_DESCENDANTS);
        form.setImportantForContentCapture(View.IMPORTANT_FOR_CONTENT_CAPTURE_NO_EXCLUDE_DESCENDANTS);
        status = s.text("", 14, s.subInk, 450);
        status.setAccessibilityLiveRegion(View.ACCESSIBILITY_LIVE_REGION_POLITE);
        dialog = s.createSheet(title, form, inset, null, null, "关闭", null);
        if (dialog.getWindow() != null) {
            dialog.getWindow().addFlags(WindowManager.LayoutParams.FLAG_SECURE);
            dialog.getWindow().setSoftInputMode(WindowManager.LayoutParams.SOFT_INPUT_ADJUST_RESIZE);
        }
    }

    public static Dialog showOAuthDialog(Activity a, MiuixStyle s, ExecutorService worker, int inset) {
        SetupDialogs sheet = new SetupDialogs(a, s, worker, inset, "连接 OneDrive");
        sheet.new OAuthForm();
        return sheet.dialog;
    }

    public static Dialog showNetProbeDialog(Activity a, MiuixStyle s, ExecutorService worker, int inset) {
        SetupDialogs sheet = new SetupDialogs(a, s, worker, inset, "直连网络测速");
        sheet.networkForm();
        return sheet.dialog;
    }

    private void add(View view) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
        lp.topMargin = s.dp(form.getChildCount() == 0 ? 0 : 10);
        form.addView(view, lp);
    }

    private void note(String text) {
        TextView view = s.text(text, 13, s.subInk, 450);
        view.setSingleLine(false);
        view.setMaxLines(8);
        view.setLineSpacing(s.dp(2), 1.08f);
        add(view);
    }

    private EditText field(String hint, boolean sensitive, boolean multiline) {
        EditText input = new EditText(activity);
        input.setHint(hint);
        input.setTextSize(15);
        input.setTextColor(s.ink);
        input.setHintTextColor(s.secondary);
        input.setBackground(s.rounded(s.trackBg, 14));
        input.setPadding(s.dp(14), s.dp(12), s.dp(14), s.dp(12));
        input.setMinimumHeight(s.dp(48));
        input.setSaveEnabled(false);
        input.setImeOptions(EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING | EditorInfo.IME_FLAG_NO_EXTRACT_UI);
        input.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
                | (multiline ? InputType.TYPE_TEXT_FLAG_MULTI_LINE : 0)
                | (sensitive ? InputType.TYPE_TEXT_VARIATION_PASSWORD : 0));
        if (multiline) {
            input.setGravity(Gravity.START | Gravity.TOP);
            input.setMinLines(3);
            input.setMaxLines(5);
        } else {
            input.setSingleLine(true);
        }
        if (sensitive) input.setTransformationMethod(PasswordTransformationMethod.getInstance());
        add(input);
        return input;
    }

    private static String value(EditText field) {
        return field.getText().toString().trim();
    }

    private TextView button(String label, Runnable action) {
        TextView b = s.text(label, 15, s.onTint(BLUE), 550);
        b.setGravity(Gravity.CENTER);
        b.setMinHeight(s.dp(48));
        b.setBackground(s.rounded(s.tint(BLUE), 20));
        s.clickable(b, 20, v -> { if (!busy) action.run(); });
        add(b);
        return b;
    }

    private interface Selection { void select(int index); }

    private LinearLayout choices(String[] labels, int selected, Selection action) {
        LinearLayout row = s.stack(true);
        row.setBackground(s.rounded(s.trackBg, 15));
        int pad = s.dp(3);
        row.setPadding(pad, pad, pad, pad);
        for (int i = 0; i < labels.length; i++) {
            final int index = i;
            TextView item = s.text(labels[i], 14, s.subInk, 550);
            item.setGravity(Gravity.CENTER);
            item.setMinHeight(s.dp(44));
            row.addView(item, new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1));
            s.clickable(item, 12, v -> {
                if (busy || item.isSelected()) return;
                highlight(row, index);
                action.select(index);
            });
        }
        highlight(row, selected);
        add(row);
        return row;
    }

    private void highlight(LinearLayout row, int index) {
        for (int i = 0; i < row.getChildCount(); i++) {
            TextView item = (TextView) row.getChildAt(i);
            item.setSelected(i == index);
            item.setTextColor(i == index ? s.onTint(BLUE) : s.subInk);
            item.setBackground(i == index ? s.rounded(s.card, 12) : null);
        }
    }

    private void message(String text, boolean error) {
        status.setTextColor(error ? s.onTint(RED) : s.subInk);
        status.setText(text);
        status.post(() -> {
            if (status.isAttachedToWindow())
                status.requestRectangleOnScreen(new android.graphics.Rect(0, 0, status.getWidth(), s.dp(48)));
        });
    }

    private interface Reply { void accept(JSONObject data) throws JSONException; }

    private void post(String path, JSONObject payload, Reply reply) {
        request("POST", path, payload, reply);
    }

    private void request(String method, String path, JSONObject payload, Reply reply) {
        if (busy) return;
        busy = true;
        setInputsEnabled(false);
        message("正在请求本机服务…", false);
        worker.execute(() -> {
            String body = payload == null ? "" : payload.toString();
            CoreServiceManager.Result result = CoreServiceManager.adminRequest(method, path, body);
            activity.runOnUiThread(() -> {
                if (!dialog.isShowing() || activity.isDestroyed() || activity.isFinishing()) return;
                busy = false;
                setInputsEnabled(true);
                if (result.exitCode == CoreServiceManager.TIMEOUT) {
                    message("请求超时，请检查网络和本机服务后重试。", true);
                    return;
                }
                if (!result.ok || result.body.isEmpty()) {
                    message("无法连接，请检查 Root 授权和 m2od-core 运行状态。", true);
                    return;
                }
                try {
                    reply.accept(decode(result.body));
                } catch (JSONException | IllegalArgumentException invalid) {
                    // Neither HTTP errors nor parser exceptions are safe to display.
                    message("请求未成功，请检查输入和服务版本后重试。", true);
                }
            });
        });
    }

    private void setInputsEnabled(boolean enabled) {
        for (int i = 0; i < form.getChildCount(); i++) {
            View child = form.getChildAt(i);
            if (child instanceof EditText || child.isClickable()) child.setEnabled(enabled);
        }
    }

    // adminRequest returns the entire HTTP/1.x response, not just a JSON body.
    private static JSONObject decode(String wire) throws JSONException {
        int split = wire.indexOf("\r\n\r\n");
        if (split < 0 || !wire.substring(0, wire.indexOf("\r\n")).matches("HTTP/1\\.[01] 2\\d\\d .*"))
            throw new JSONException("HTTP");
        String body = wire.substring(split + 4).trim();
        if (body.isEmpty() && wire.startsWith("204 ", 9)) return new JSONObject();
        if (body.startsWith("[")) return new JSONObject().put("results", new JSONArray(body));
        JSONObject result = new JSONObject(body);
        if (!result.optBoolean("ok", true) || result.optInt("code", 0) != 0
                || !"ok".equals(result.optString("result", "ok")))
            throw new JSONException("admin");
        if (result.optJSONArray("data") != null)
            return new JSONObject().put("results", result.getJSONArray("data"));
        JSONObject data = result.has("data") ? result.getJSONObject("data") : result;
        if (!data.optBoolean("ok", true)) throw new JSONException("data");
        return data;
    }

    private final class OAuthForm {
        private final EditText client, tenant, token;
        private final TextView submit, help;
        private int regionIndex;
        private boolean pkce;

        OAuthForm() {
            choices(new String[]{"导入 rclone 授权", "Azure PKCE"}, 0, index -> mode(index == 1));
            client = field("Client ID（必填）", false, false);
            tenant = field("Tenant", false, false);
            help = s.text("", 13, s.subInk, 450);
            add(help);
            token = field("粘贴 JSON 或单个 [remote] 配置段", true, true);
            choices(REGIONS, 0, index -> regionIndex = index);
            submit = button("", this::submit);
            add(status);
            mode(false);
        }

        private void mode(boolean usePkce) {
            pkce = usePkce;
            token.setText("");
            token.setVisibility(pkce ? View.GONE : View.VISIBLE);
            tenant.setHint(pkce ? "Tenant（默认 consumers）" : "Tenant（留空沿用配置段中的值）");
            help.setText(pkce ? "自填 Azure Client ID（PKCE） · 选择区域"
                    : "选择区域，使用同一 Client ID 的 rclone authorize \"onedrive\" 输出或 rclone.conf 配置段。");
            submit.setText(pkce ? "获取授权链接" : "导入授权");
            status.setText("");
        }

        private void submit() {
            String id = value(client);
            String directory = value(tenant);
            if (id.isEmpty()) {
                message("请填写自己的 Client ID。", true);
                return;
            }
            try {
                JSONObject body = new JSONObject().put("clientId", id)
                        .put("region", REGIONS[regionIndex]);
                if (pkce || !directory.isEmpty()) {
                    body.put("tenant", directory.isEmpty() ? "consumers" : directory);
                }
                if (pkce) {
                    post("/local/admin/oauth/pkce/start", body, data -> begin(data, id, regionIndex));
                } else {
                    String raw = value(token);
                    token.setText("");
                    if (raw.startsWith("[")) {
                        int end = raw.indexOf(']');
                        if (end < 2 || raw.matches("(?s).*\\n\\s*\\[.*"))
                            throw new JSONException("section");
                        body.put("remoteName", raw.substring(1, end).trim()).put("rcloneConf", raw);
                    } else {
                        JSONObject parsed = new JSONObject(raw);
                        if (!parsed.has("access_token") && !parsed.has("refresh_token"))
                            throw new JSONException("token");
                        body.put("tokenJson", raw);
                    }
                    post("/local/admin/oauth/import-rclone", body, SetupDialogs.this::showConfigured);
                }
            } catch (JSONException invalid) {
                message("请粘贴有效的授权 JSON 或单个 rclone.conf 配置段。", true);
            }
        }
    }

    private void showConfigured(JSONObject data) throws JSONException {
        boolean configured = data.getBoolean("configured");
        message(configured ? "OneDrive 授权已配置。" : "OneDrive 授权尚未配置。", !configured);
    }

    private void begin(JSONObject data, String id, int regionIndex) throws JSONException {
        URI link = URI.create(data.optString("authorizeUrl", data.optString("authUrl")));
        String host = regionIndex == 0 ? "login.microsoftonline.com" : "login.chinacloudapi.cn";
        if (!"https".equals(link.getScheme()) || !host.equals(link.getRawAuthority())
                || !link.getPath().matches("/[A-Za-z0-9.-]+/oauth2/v2\\.0/authorize")
                || link.getFragment() != null) throw new JSONException("issuer");
        Uri auth = Uri.parse(link.toASCIIString());
        String urlState = auth.getQueryParameter("state");
        String state = data.has("state") ? data.optString("state") : urlState;
        String redirect = auth.getQueryParameter("redirect_uri");
        String session = data.optString("sessionId");
        if (auth.getQueryParameter("code") != null || auth.getQueryParameter("access_token") != null
                || auth.getQueryParameter("refresh_token") != null || auth.getQueryParameter("client_secret") != null
                || !(data.opt("sessionId") instanceof String) || session.trim().isEmpty()
                || (data.has("state") && !(data.opt("state") instanceof String))
                || state == null || state.trim().isEmpty() || !state.equals(urlState)
                || auth.getQueryParameters("state").size() != 1 || redirect == null || redirect.isEmpty()
                || !id.equals(auth.getQueryParameter("client_id"))
                || !"S256".equals(auth.getQueryParameter("code_challenge_method")))
            throw new JSONException("authorization");

        form.removeAllViews();
        button("在浏览器中打开授权页", () -> {
            try {
                activity.startActivity(new Intent(Intent.ACTION_VIEW, auth).addCategory(Intent.CATEGORY_BROWSABLE));
            } catch (RuntimeException unavailable) {
                message("无法打开授权页，请检查默认浏览器。", true);
            }
        });
        note("登录后返回这里，粘贴本次回调的完整网址或授权码。");
        EditText callback = field("回调 URL 或授权码", true, false);
        button("完成授权", () -> {
            String input = value(callback);
            callback.setText("");
            try {
                String code = input;
                if (input.contains("://")) {
                    Uri uri = Uri.parse(input);
                    if (!redirect.equals(uri.buildUpon().clearQuery().fragment(null).build().toString())
                            || uri.getQueryParameters("state").size() != 1
                            || !state.equals(uri.getQueryParameter("state")))
                        throw new JSONException("callback");
                    code = uri.getQueryParameter("code");
                }
                if (code == null || code.isEmpty() || code.matches("(?s).*[\\s?#&].*"))
                    throw new JSONException("code");
                JSONObject body = new JSONObject().put("state", state).put("code", code)
                        .put("sessionId", session);
                post("/local/admin/oauth/pkce/finish", body, result -> {
                    form.removeAllViews();
                    add(status);
                    showConfigured(result);
                });
            } catch (JSONException | IllegalArgumentException invalid) {
                message("回调无效或与本次登录不匹配，请重新粘贴。", true);
            }
        });
        button("重新开始", () -> {
            callback.setText("");
            form.removeAllViews();
            new OAuthForm();
        });
        add(status);
        status.setText("");
    }

    private void networkForm() {
        final int[] chunk = {2560 << 10};
        final int[] concurrency = {4};
        final int[] dohIdx = {0};

        note("自动对比系统 DNS 与国内 DoH 节点，选出最快 TLS IP 并实时生效（严格保留证书校验）。");
        LinearLayout chunkRow;
        LinearLayout concRow;
        LinearLayout dohRow;

        final Runnable[] runProbe = new Runnable[1];
        TextView optBtn = button("一键优选并应用（DoH + 加速节点）", () -> {});
        button("重新测速（使用当前配置）", () -> { if (runProbe[0] != null) runProbe[0].run(); });
        add(status);

        note("上传分块（MiB）");
        chunkRow = choices(CHUNKS, 1, index -> chunk[0] = CHUNK_BYTES[index]);

        note("大文件下载并发（>= 4 MiB 自动分片）");
        concRow = choices(CONCURRENCIES, 2, index -> concurrency[0] = CONCURRENCY_VALS[index]);

        note("DoH 解析预设");
        EditText doh = field("自定义 DoH 地址（仅 HTTPS）", false, false);
        dohRow = choices(DOH_LABELS, 0, index -> {
            dohIdx[0] = index;
            doh.setVisibility(index == 3 ? View.VISIBLE : View.GONE);
        });
        // Keep selector right above custom input by swapping order visually via layout.
        form.removeView(doh);
        add(doh);
        doh.setVisibility(View.GONE);

        EditText proxy = field("代理地址（留空直连，仅写入不回显）", true, false);

        optBtn.setOnClickListener(v -> {
            if (busy) return;
            String preset = DOH_PRESETS[dohIdx[0]];
            if ("system".equals(preset)) preset = "auto";
            String customUrl = dohIdx[0] == 3 ? value(doh) : "";
            if ("custom".equals(preset) && (customUrl.isEmpty() || !validEndpoint(customUrl, true))) {
                message("请输入不含账号密码的 HTTPS DoH 地址。", true);
                return;
            }
            try {
                JSONObject req = new JSONObject().put("dohPreset", preset).put("apply", true);
                if ("custom".equals(preset)) req.put("dohUrl", customUrl);
                post("/local/admin/netprobe/optimize", req, data -> {
                    long bytes = data.optLong("chunkBytes", chunk[0]);
                    int ci = chunkIndex(bytes);
                    if (ci >= 0) { chunk[0] = CHUNK_BYTES[ci]; highlight(chunkRow, ci); }
                    int di = presetIndex(data.optString("dohPreset", ""));
                    if (di >= 0) {
                        dohIdx[0] = di;
                        highlight(dohRow, di);
                        doh.setVisibility(di == 3 ? View.VISIBLE : View.GONE);
                    }
                    if (di == 3) doh.setHint("自定义 DoH 已启用，再次保存需重填");
                    message(optimizeSummary(data), false);
                });
            } catch (JSONException invalid) {
                message("优选参数无效。", true);
            }
        });

        runProbe[0] = () -> post("/local/admin/netprobe", new JSONObject(),
                data -> message(probeSummary(data.getJSONArray("results")), false));

        dialog.setOnShowListener(d -> request("GET", "/local/admin/status", null, data -> {
            JSONObject cfg = data.optJSONObject("config");
            JSONObject net = cfg == null ? null : cfg.optJSONObject("netDial");
            if (net != null) {
                int ci = chunkIndex(net.optLong("chunkBytes", chunk[0]));
                if (ci >= 0) { chunk[0] = CHUNK_BYTES[ci]; highlight(chunkRow, ci); }
                int ki = concurrencyIndex(net.optInt("downloadConcurrency", concurrency[0]));
                if (ki >= 0) { concurrency[0] = CONCURRENCY_VALS[ki]; highlight(concRow, ki); }
                String preset = net.optString("dohPreset", net.optBoolean("hasDoH", false) ? "custom" : "system");
                int di = presetIndex(preset);
                if (di >= 0) {
                    dohIdx[0] = di;
                    highlight(dohRow, di);
                    doh.setVisibility(di == 3 ? View.VISIBLE : View.GONE);
                }
                if (di == 3) doh.setHint("自定义 DoH 已启用，再次保存需重填");
                if (net.optBoolean("hasProxy", false)) {
                    proxy.setHint("代理已启用，再次保存需重填");
                }
                int nodes = net.optInt("candidateHostCount", 0);
                message(nodes > 0 ? "已启用 " + nodes + " 个节点加速 · 正在复测延迟…" : "正在读取实时延迟…", false);
            }
            // Trigger fresh latency probe immediately after hydrating controls.
            if (runProbe[0] != null) runProbe[0].run();
        }));

        note("保存会应用分块、并发、DoH 与代理设置；代理留空即恢复直连。");
        button("保存网络设置", () -> {
            String preset = DOH_PRESETS[dohIdx[0]];
            String dns = dohIdx[0] == 3 ? value(doh) : "";
            String url = value(proxy);
            if (dohIdx[0] == 3 && (dns.isEmpty() || !validEndpoint(dns, true))) {
                message("请输入不含账号密码的 HTTPS DoH 地址。", true);
                return;
            }
            if (!validEndpoint(url, false)) {
                message("代理地址应使用 HTTP、HTTPS、SOCKS5 或 SOCKS5H。", true);
                return;
            }
            try {
                JSONObject body = new JSONObject()
                        .put("dohPreset", preset)
                        .put("dohUrl", dns)
                        .put("proxyUrl", url)
                        .put("chunkBytes", chunk[0])
                        .put("downloadConcurrency", concurrency[0]);
                proxy.setText("");
                boolean proxied = !url.isEmpty();
                post("/local/admin/netdial", body, data -> {
                    long bytes = data.getLong("chunkBytes");
                    int dc = data.optInt("downloadConcurrency", concurrency[0]);
                    message("已保存 · 分块 " + chunkLabel(bytes) + " · 并发 " + dc + "，可重新测速。", false);
                    proxy.setHint(proxied ? "代理已保存，再次保存需重填" : "代理地址（留空直连，仅写入不回显）");
                });
            } catch (JSONException invalid) {
                message("网络设置无效。", true);
            }
        });
    }

    private static int chunkIndex(long bytes) {
        for (int i = 0; i < CHUNK_BYTES.length; i++) if (CHUNK_BYTES[i] == bytes) return i;
        return -1;
    }

    private static int concurrencyIndex(int value) {
        for (int i = 0; i < CONCURRENCY_VALS.length; i++) if (CONCURRENCY_VALS[i] == value) return i;
        return -1;
    }

    private static int presetIndex(String preset) {
        for (int i = 0; i < DOH_PRESETS.length; i++) if (DOH_PRESETS[i].equals(preset)) return i;
        return -1;
    }

    private static String optimizeSummary(JSONObject data) throws JSONException {
        JSONArray results = data.getJSONArray("results");
        StringBuilder text = new StringBuilder();
        boolean any = data.optBoolean("anyImproved", false);
        text.append(any ? "已应用优选节点" : "当前系统直连已最优");
        text.append(" · 分块 ").append(chunkLabel(data.optLong("chunkBytes", -1)));
        int nodes = data.optInt("candidateHostCount", 0);
        if (nodes > 0) text.append(" · 已加速 ").append(nodes).append(" 主机");
        for (int i = 0; i < results.length() && i < 12; i++) {
            JSONObject row = results.getJSONObject(i);
            String host = knownHost(row.optString("host"));
            long direct = row.optLong("directMs", 0);
            long best = row.optLong("bestMs", 0);
            int cands = row.optInt("candidateCount", 0);
            int sel = row.optInt("selectedCount", 0);
            boolean improved = row.optBoolean("improved", false);
            text.append("\n\n").append(host).append('\n');
            String code = row.optString("errorCode");
            if (!code.isEmpty() && code.matches("[A-Z][A-Z0-9_]{0,31}")) {
                text.append("跳过 · ").append(code);
            } else if (improved) {
                text.append(direct > 0 ? direct + " ms → " : "直连失败 → ")
                        .append(best).append(" ms · 选用 ").append(sel).append('/').append(cands).append(" IP");
            } else {
                text.append("保持直连 · ").append(best > 0 ? best + " ms" : "—")
                        .append("（已测 ").append(cands).append(" IP）");
            }
        }
        return text.toString();
    }

    private static String knownHost(String host) {
        switch (host) {
            case "login.microsoftonline.com": case "graph.microsoft.com":
            case "my.microsoftpersonalcontent.com": case "login.chinacloudapi.cn":
            case "microsoftgraph.chinacloudapi.cn": case "sharepoint.cn": return host;
            default: return "其他节点";
        }
    }

    private static boolean validEndpoint(String url, boolean doh) {
        if (url.isEmpty()) return true;
        try {
            URI u = URI.create(url);
            return u.getHost() != null && u.getFragment() == null && u.getPort() != 0 && u.getPort() <= 65535
                    && (doh ? "https".equals(u.getScheme()) && u.getUserInfo() == null
                            : u.getScheme() != null && u.getScheme().matches("https?|socks5h?"));
        } catch (IllegalArgumentException invalid) {
            return false;
        }
    }

    private static String chunkLabel(long bytes) {
        return bytes > 0 && bytes <= (10 << 20) && bytes % ALIGN == 0
                ? bytes / 1048576.0 + " MiB" : "—";
    }

    // Render only known labels, bounded numbers and machine codes, never raw error text.
    private static String probeSummary(JSONArray results) throws JSONException {
        StringBuilder text = new StringBuilder();
        for (int i = 0; i < results.length() && i < 12; i++) {
            JSONObject row = results.getJSONObject(i);
            String host = knownHost(row.optString("host"));
            String mode = row.optString("mode");
            if (!mode.matches("direct|optimized|proxy")) mode = "—";
            long ms = row.optLong("connectMs", -1);
            long bytes = row.optLong("recommendedChunkBytes", -1);
            if (i > 0) text.append("\n\n");
            boolean ok = row.getBoolean("ok");
            text.append(host).append(" · ").append(mode).append('\n')
                    .append(ok ? "成功" : "失败");
            String code = row.optString("errorCode");
            if (!ok && code.matches("[A-Z][A-Z0-9_]{0,31}")) text.append(" · ").append(code);
            text.append(" · ").append(ms >= 0 && ms <= 60000 ? ms + " ms" : "—")
                    .append(" · 建议分块 ").append(chunkLabel(bytes));
        }
        return text.length() == 0 ? "暂无测速结果。" : text.toString();
    }
}
