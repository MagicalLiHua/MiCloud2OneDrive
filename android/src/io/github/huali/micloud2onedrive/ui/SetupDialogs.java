package io.github.huali.micloud2onedrive.ui;

import android.app.Activity;
import android.app.Dialog;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Intent;
import android.net.Uri;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.text.InputType;
import android.text.method.PasswordTransformationMethod;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.view.WindowManager;
import android.view.inputmethod.EditorInfo;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.util.Locale;
import java.util.concurrent.ExecutorService;

import static android.view.ViewGroup.LayoutParams.MATCH_PARENT;
import static android.view.ViewGroup.LayoutParams.WRAP_CONTENT;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.BLUE;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.GREEN;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.RED;

/** One short-lived form per sheet. ManagerActivity owns presentation and dismissal. */
public final class SetupDialogs {
    private static final String[] REGIONS = {"global", "21vianet"};
    private static final String[] REGION_LABELS = {"国际版 (global)", "世纪互联 (21vianet)"};
    private static final String[] CHUNKS = {"1.25", "2.5", "5", "10"};
    private static final int[] CHUNK_BYTES = {1280 << 10, 2560 << 10, 5 << 20, 10 << 20};
    private static final String[] CONCURRENCIES = {"1", "2", "4", "8"};
    private static final int[] CONCURRENCY_VALS = {1, 2, 4, 8};
    private static final String[] DOH_LABELS = {"系统", "阿里", "腾讯", "自定义"};
    private static final String[] DOH_PRESETS = {"system", "alidns", "dnspod", "custom"};
    private static final String[] CACHE_LABELS = {"关闭", "100 MB", "200 MB", "500 MB"};
    private static final long[] CACHE_BYTES = {0L, 100L << 20, 200L << 20, 500L << 20};
    private static final int ALIGN = 320 * 1024;
    private static final int MAX_POLL_ERRORS = 4;
    private static final String SAVED_PROXY_HINT = "代理已保存，留空保留；修改请重填";

    private final Activity activity;
    private final MiuixStyle s;
    private final ExecutorService worker;
    private final Handler ui = new Handler(Looper.getMainLooper());
    private final LinearLayout form;
    private final TextView status;
    private final Dialog dialog;
    private final Runnable onChanged;
    private boolean busy;
    private boolean closed;

    // Device-code polling lifecycle state.
    private boolean polling;
    private boolean pollInFlight;
    private int pollGeneration;
    private int pollIntervalSec = 5;
    private int pollErrorCount;
    private long pollDeadlineElapsed, nextAllowedPollElapsed;
    private String deviceSessionId;
    private Runnable pollTask;

    private SetupDialogs(Activity activity, MiuixStyle style, ExecutorService worker,
                         int inset, String title, Runnable onChanged) {
        this.activity = activity;
        this.s = style;
        this.worker = worker;
        this.onChanged = onChanged;
        form = s.stack(false);
        form.setImportantForAutofill(View.IMPORTANT_FOR_AUTOFILL_NO_EXCLUDE_DESCENDANTS);
        form.setImportantForContentCapture(View.IMPORTANT_FOR_CONTENT_CAPTURE_NO_EXCLUDE_DESCENDANTS);
        status = s.text("", 13.5f, s.subInk, 450);
        status.setSingleLine(false);
        status.setLineSpacing(s.dp(3), 1.1f);
        status.setAccessibilityLiveRegion(View.ACCESSIBILITY_LIVE_REGION_POLITE);
        dialog = s.createSheet(title, form, inset, null, null, "关闭", null);
        if (dialog.getWindow() != null) {
            dialog.getWindow().addFlags(WindowManager.LayoutParams.FLAG_SECURE);
            dialog.getWindow().setSoftInputMode(WindowManager.LayoutParams.SOFT_INPUT_ADJUST_RESIZE);
        }
        // Attach listener survives even if the caller installs its own Dialog.OnDismissListener.
        form.addOnAttachStateChangeListener(new View.OnAttachStateChangeListener() {
            @Override public void onViewAttachedToWindow(View v) {}
            @Override public void onViewDetachedFromWindow(View v) {
                closed = true;
                stopPolling();
            }
        });
    }

    public static Dialog showOAuthDialog(Activity a, MiuixStyle s, ExecutorService worker, int inset) {
        return showOAuthDialog(a, s, worker, inset, null, null, false, null);
    }

    public static Dialog showOAuthDialog(Activity a, MiuixStyle s, ExecutorService worker, int inset,
                                         String currentProvider, String currentRegion,
                                         boolean webdavHasPassword, Runnable onChanged) {
        SetupDialogs sheet = new SetupDialogs(a, s, worker, inset, "连接云端存储", onChanged);
        sheet.new StorageForm(currentProvider, currentRegion, webdavHasPassword);
        return sheet.dialog;
    }

    public static Dialog showNetProbeDialog(Activity a, MiuixStyle s, ExecutorService worker, int inset) {
        return showNetProbeDialog(a, s, worker, inset, null);
    }

    public static Dialog showNetProbeDialog(Activity a, MiuixStyle s, ExecutorService worker, int inset,
                                            Runnable onChanged) {
        SetupDialogs sheet = new SetupDialogs(a, s, worker, inset, "网络加速与测速", onChanged);
        sheet.networkForm();
        return sheet.dialog;
    }

    /** Decodes an authenticated HTTP/1.x admin JSON response into its `data` object. */
    public static JSONObject decodeAdminResponse(String wire) throws JSONException {
        try {
            return decodeAdminResponse(CoreServiceManager.parseHttpResponse(wire.getBytes(StandardCharsets.UTF_8)));
        } catch (IOException invalid) {
            throw new JSONException("HTTP");
        }
    }

    private void add(View view) {
        add(view, form.getChildCount() == 0 ? 0 : 10);
    }

    private void add(View view, int topDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
        lp.topMargin = s.dp(topDp);
        form.addView(view, lp);
    }

    private void label(String title, String subtitle) {
        LinearLayout box = s.stack(false);
        box.addView(s.text(title, 14, s.ink, 550), new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
        if (subtitle != null && !subtitle.isEmpty()) {
            TextView sub = s.text(subtitle, 12.5f, s.secondary, 400);
            sub.setSingleLine(false);
            sub.setLineSpacing(s.dp(2), 1.08f);
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
            lp.topMargin = s.dp(2);
            box.addView(sub, lp);
        }
        add(box, form.getChildCount() == 0 ? 0 : 14);
    }

    private TextView note(String text) {
        TextView view = s.text(text, 13, s.subInk, 450);
        view.setSingleLine(false);
        view.setLineSpacing(s.dp(3), 1.1f);
        add(view);
        return view;
    }

    private EditText field(String hint, boolean sensitive, boolean multiline) {
        return field(hint, sensitive, multiline, false);
    }

    private EditText field(String hint, boolean sensitive, boolean multiline, boolean decimalNumber) {
        EditText input = new EditText(activity);
        input.setHint(hint);
        input.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15);
        input.setTextColor(s.ink);
        input.setHintTextColor(s.secondary);
        input.setBackground(s.rounded(s.trackBg, 14));
        input.setPadding(s.dp(14), s.dp(12), s.dp(14), s.dp(12));
        input.setMinimumHeight(s.dp(46));
        input.setSaveEnabled(false);
        input.setImeOptions(EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING | EditorInfo.IME_FLAG_NO_EXTRACT_UI);
        if (decimalNumber) {
            input.setInputType(InputType.TYPE_CLASS_NUMBER | InputType.TYPE_NUMBER_FLAG_DECIMAL);
            input.setSingleLine(true);
        } else {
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
        }
        if (sensitive) input.setTransformationMethod(PasswordTransformationMethod.getInstance());
        add(input);
        return input;
    }

    private static String value(EditText field) {
        return field.getText() == null ? "" : field.getText().toString().trim();
    }

    private TextView button(String label, boolean primary, Runnable action) {
        TextView b = s.text(label, 15, primary ? 0xffffffff : s.onTint(BLUE), 550);
        b.setGravity(Gravity.CENTER);
        b.setMinHeight(s.dp(46));
        b.setPadding(s.dp(14), s.dp(10), s.dp(14), s.dp(10));
        b.setBackground(s.rounded(primary ? BLUE : s.tint(BLUE), 20));
        s.clickable(b, 20, v -> { if (!busy) action.run(); });
        add(b);
        return b;
    }

    private TextView subtleButton(String label, Runnable action) {
        TextView b = s.text(label, 14.5f, s.ink, 500);
        b.setGravity(Gravity.CENTER);
        b.setMinHeight(s.dp(44));
        b.setPadding(s.dp(14), s.dp(9), s.dp(14), s.dp(9));
        b.setBackground(s.rounded(s.trackBg, 18));
        s.clickable(b, 18, v -> { if (!busy) action.run(); });
        add(b);
        return b;
    }

    private interface Selection { void select(int index); }

    private LinearLayout choices(String[] labels, int selected, Selection action) {
        return choices(labels, selected, 13.5f, action);
    }

    private LinearLayout choices(String[] labels, int selected, float textSp, Selection action) {
        LinearLayout row = s.stack(true);
        row.setBackground(s.rounded(s.trackBg, 15));
        int pad = s.dp(3);
        row.setPadding(pad, pad, pad, pad);
        for (int i = 0; i < labels.length; i++) {
            final int index = i;
            TextView item = s.text(labels[i], textSp, s.subInk, 550);
            item.setGravity(Gravity.CENTER);
            item.setMinHeight(s.dp(42));
            item.setPadding(s.dp(6), s.dp(4), s.dp(6), s.dp(4));
            row.addView(item, new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1));
            s.clickable(item, 12, v -> {
                if (busy || item.isSelected()) return;
                highlight(row, index);
                action.select(index);
            });
        }
        highlight(row, selected);
        add(row, 8);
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
        messageColor(text, error ? s.onTint(RED) : s.subInk);
    }

    private void messageColor(String text, int color) {
        status.setTextColor(color);
        status.setText(text);
        status.post(() -> {
            if (status.isAttachedToWindow()) {
                status.requestRectangleOnScreen(new android.graphics.Rect(0, 0, status.getWidth(), s.dp(48)));
            }
        });
    }

    private void notifyChanged() {
        if (onChanged != null) onChanged.run();
    }

    private void stopPolling() {
        polling = false;
        pollInFlight = false;
        pollGeneration++;
        if (pollTask != null) {
            ui.removeCallbacks(pollTask);
            pollTask = null;
        }
    }

    private interface Reply { void accept(JSONObject data) throws JSONException; }

    private void post(String path, JSONObject payload, Reply reply) {
        request("POST", path, payload, reply);
    }

    private void request(String method, String path, JSONObject payload, Reply reply) {
        if (busy || closed) return;
        busy = true;
        setInputsEnabled(form, false);
        message("正在请求本机服务…", false);
        worker.execute(() -> {
            String body = payload == null ? "" : payload.toString();
            CoreServiceManager.Result result = CoreServiceManager.adminRequest(method, path, body);
            activity.runOnUiThread(() -> {
                if (closed || !dialog.isShowing() || activity.isDestroyed() || activity.isFinishing()) return;
                busy = false;
                setInputsEnabled(form, true);
                if (result.exitCode == CoreServiceManager.TIMEOUT) {
                    message("请求超时，请检查网络和核心服务状态后重试。", true);
                    return;
                }
                if (!result.ok || result.http == null) {
                    message("无法连接核心服务，请确认已启动并授予 Root 权限。", true);
                    return;
                }
                try {
                    reply.accept(decodeAdminResponse(result.http));
                } catch (JSONException | IllegalArgumentException invalid) {
                    // Never echo raw HTTP responses or exception details.
                    message("操作未成功，请检查输入信息及服务版本后重试。", true);
                }
            });
        });
    }

    private static void setInputsEnabled(ViewGroup root, boolean enabled) {
        for (int i = 0; i < root.getChildCount(); i++) {
            View child = root.getChildAt(i);
            if (child instanceof EditText || child.isClickable()) {
                child.setEnabled(enabled);
            }
            if (child instanceof ViewGroup) {
                setInputsEnabled((ViewGroup) child, enabled);
            }
        }
    }

    public static JSONObject decodeAdminResponse(CoreServiceManager.HttpResponse response) throws JSONException {
        if (response.status < 200 || response.status >= 300) throw new JSONException("HTTP");
        String body = response.body.trim();
        if (response.status == 204) return new JSONObject();
        if (body.startsWith("[")) return new JSONObject().put("results", new JSONArray(body));
        JSONObject result = new JSONObject(body);
        if (!result.optBoolean("ok", true) || result.optInt("code", 0) != 0
                || !"ok".equals(result.optString("result", "ok"))) {
            throw new JSONException("admin");
        }
        if (result.optJSONArray("data") != null) {
            return new JSONObject().put("results", result.getJSONArray("data"));
        }
        JSONObject data = result.has("data") ? result.getJSONObject("data") : result;
        if (!data.optBoolean("ok", true)) throw new JSONException("data");
        return data;
    }

    static int slowDownInterval(int current, int serverInterval) {
        return (int) Math.min(Integer.MAX_VALUE, Math.max(current + 5L, serverInterval));
    }

    // A retryable error can also arrive in a non-2xx admin envelope.
    static JSONObject decodePoll(CoreServiceManager.HttpResponse response) throws JSONException {
        try {
            return decodeAdminResponse(response);
        } catch (JSONException invalid) {
            JSONObject root = null;
            try { root = new JSONObject(response.body); }
            catch (JSONException malformed) { /* HTTP status may still indicate a transient failure. */ }
            if (root != null) {
                JSONObject data = root.optJSONObject("data");
                if (data == null) data = root;
                if ("slow_down".equals(data.optString("status"))) return data;
                if (data.optBoolean("retryable") || "transient_error".equals(data.optString("status"))) {
                    return new JSONObject().put("status", "transient_error");
                }
                if (data.has("retryable")) throw invalid;
            }
            if (response.status == 408 || response.status == 429 || response.status >= 500) {
                return new JSONObject().put("status", "transient_error");
            }
            throw invalid;
        }
    }

    // ==================== CLOUD STORAGE FORM (Device Code / More / WebDAV) ====================

    private final class StorageForm {
        private final String currentProvider;
        private final boolean webdavHasPassword;
        private final LinearLayout content;
        private int modeIndex; // 0 = device code (default), 1 = more (PKCE / rclone), 2 = WebDAV
        private int regionIndex;
        private boolean morePkce = true;

        StorageForm(String currentProvider, String currentRegion, boolean webdavHasPassword) {
            this.currentProvider = currentProvider;
            this.webdavHasPassword = webdavHasPassword;
            this.regionIndex = "21vianet".equals(currentRegion) ? 1 : 0;

            choices(new String[]{"设备码登录", "更多方式", "WebDAV"}, 0, 13.5f, index -> {
                stopPolling();
                modeIndex = index;
                renderMode();
            });
            content = s.stack(false);
            add(content, 4);
            renderMode();
        }

        private void clearAndAdd(View v, int topDp) {
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
            lp.topMargin = s.dp(content.getChildCount() == 0 ? 0 : topDp);
            content.addView(v, lp);
        }

        private TextView contentNote(String text) {
            TextView v = s.text(text, 13, s.subInk, 450);
            v.setSingleLine(false);
            v.setLineSpacing(s.dp(3), 1.1f);
            clearAndAdd(v, 8);
            return v;
        }

        private EditText contentField(String hint, boolean sensitive, boolean multiline, boolean decimalNumber) {
            EditText input = new EditText(activity);
            input.setHint(hint);
            input.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15);
            input.setTextColor(s.ink);
            input.setHintTextColor(s.secondary);
            input.setBackground(s.rounded(s.trackBg, 14));
            input.setPadding(s.dp(14), s.dp(12), s.dp(14), s.dp(12));
            input.setMinimumHeight(s.dp(46));
            input.setSaveEnabled(false);
            input.setImeOptions(EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING | EditorInfo.IME_FLAG_NO_EXTRACT_UI);
            if (decimalNumber) {
                input.setInputType(InputType.TYPE_CLASS_NUMBER | InputType.TYPE_NUMBER_FLAG_DECIMAL);
                input.setSingleLine(true);
            } else {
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
            }
            if (sensitive) input.setTransformationMethod(PasswordTransformationMethod.getInstance());
            clearAndAdd(input, 10);
            return input;
        }

        private TextView contentButton(String label, boolean primary, Runnable action) {
            TextView b = s.text(label, 15, primary ? 0xffffffff : s.onTint(BLUE), 550);
            b.setGravity(Gravity.CENTER);
            b.setMinHeight(s.dp(46));
            b.setPadding(s.dp(14), s.dp(10), s.dp(14), s.dp(10));
            b.setBackground(s.rounded(primary ? BLUE : s.tint(BLUE), 20));
            s.clickable(b, 20, v -> { if (!busy) action.run(); });
            clearAndAdd(b, 12);
            return b;
        }

        private LinearLayout contentChoices(String[] labels, int selected, Selection action) {
            LinearLayout row = s.stack(true);
            row.setBackground(s.rounded(s.trackBg, 15));
            int pad = s.dp(3);
            row.setPadding(pad, pad, pad, pad);
            for (int i = 0; i < labels.length; i++) {
                final int idx = i;
                TextView item = s.text(labels[i], 12.5f, s.subInk, 550);
                item.setGravity(Gravity.CENTER);
                item.setMinHeight(s.dp(40));
                item.setPadding(s.dp(6), s.dp(4), s.dp(6), s.dp(4));
                row.addView(item, new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1));
                s.clickable(item, 12, v -> {
                    if (busy || item.isSelected()) return;
                    highlight(row, idx);
                    action.select(idx);
                });
            }
            highlight(row, selected);
            clearAndAdd(row, 10);
            return row;
        }

        private void renderMode() {
            content.removeAllViews();
            status.setText("");
            if (modeIndex == 0) renderDeviceCode();
            else if (modeIndex == 1) renderMore();
            else renderWebDav();
            clearAndAdd(status, 10);
        }

        private void addSwitchToOneDriveIfNeeded() {
            if ("webdav".equals(currentProvider)) {
                TextView info = contentNote("当前正在使用 WebDAV 存储；如需改回 OneDrive，可点下面按钮直接切换。");
                info.setTextColor(s.onTint(BLUE));
                contentButton("切换为 OneDrive", false, () ->
                        post("/local/admin/provider/onedrive", new JSONObject(), data -> {
                            messageColor("已切换为 OneDrive，请继续完成登录授权。", s.onTint(GREEN));
                            notifyChanged();
                        }));
            }
        }

        private String defaultTenant(int rIdx) {
            return rIdx == 1 ? "common" : "consumers";
        }

        private void renderDeviceCode() {
            contentNote("推荐方式：填好自建 Azure 应用的 Client ID，获取设备码后在浏览器粘贴确认，无需处理回调地址，也不会遇到 /common/wrongplace 报错。");
            addSwitchToOneDriveIfNeeded();
            final EditText client = contentField("Client ID（必填）", false, false, false);
            final EditText tenant = contentField("Tenant（选填，默认 " + defaultTenant(regionIndex) + "）", false, false, false);
            contentChoices(REGION_LABELS, regionIndex, idx -> {
                regionIndex = idx;
                tenant.setHint("Tenant（选填，默认 " + defaultTenant(regionIndex) + "）");
            });
            contentButton("获取设备码", true, () -> {
                String id = value(client);
                String dir = value(tenant);
                if (id.isEmpty()) {
                    message("请填写 Client ID。", true);
                    return;
                }
                final int reg = regionIndex;
                String effectiveTenant = dir.isEmpty() ? defaultTenant(reg) : dir;
                try {
                    JSONObject body = new JSONObject()
                            .put("clientId", id)
                            .put("tenant", effectiveTenant)
                            .put("region", REGIONS[reg]);
                    post("/local/admin/oauth/device/start", body, data -> showDeviceWaiting(data, reg));
                } catch (JSONException invalid) {
                    message("参数格式无效，请检查输入。", true);
                }
            });
        }

        private void showDeviceWaiting(JSONObject data, int reg) throws JSONException {
            String sid = data.optString("sessionId", "").trim();
            String userCode = data.optString("userCode", "").trim();
            String verifyRaw = data.optString("verificationUri", "").trim();
            int expiresIn = Math.max(60, Math.min(3600, data.optInt("expiresIn", 900)));
            int interval = Math.max(2, data.optInt("interval", 5));
            if (sid.isEmpty() || userCode.isEmpty() || !validVerificationUri(verifyRaw, reg)) {
                throw new JSONException("device_start");
            }

            final Uri verifyUri = Uri.parse(verifyRaw);
            content.removeAllViews();

            contentNote("请在浏览器打开微软登录页并输入下方设备码完成授权：");

            // Prominent userCode card.
            LinearLayout codeCard = s.stack(false);
            codeCard.setBackground(s.rounded(s.tint(BLUE), 16));
            codeCard.setPadding(s.dp(18), s.dp(16), s.dp(18), s.dp(16));
            codeCard.setGravity(Gravity.CENTER);
            TextView codeText = s.text(userCode, 28, s.onTint(BLUE), 700);
            codeText.setGravity(Gravity.CENTER);
            codeText.setLetterSpacing(0.12f);
            codeText.setFontFeatureSettings("tnum");
            codeCard.addView(codeText, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
            TextView uriHint = s.text(verifyUri.getHost() + (verifyUri.getPath() != null ? verifyUri.getPath() : ""),
                    12.5f, s.subInk, 450);
            uriHint.setGravity(Gravity.CENTER);
            LinearLayout.LayoutParams uriLp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
            uriLp.topMargin = s.dp(8);
            codeCard.addView(uriHint, uriLp);
            clearAndAdd(codeCard, 10);

            contentButton("复制设备码并打开登录页", true, () -> {
                try {
                    ClipboardManager cm = activity.getSystemService(ClipboardManager.class);
                    if (cm != null) {
                        cm.setPrimaryClip(ClipData.newPlainText("OneDrive 设备码", userCode));
                    }
                    if (Build.VERSION.SDK_INT < 33) {
                        Toast.makeText(activity, "已复制设备码", Toast.LENGTH_SHORT).show();
                    }
                } catch (RuntimeException ignored) {
                    // Opening browser still helps even if clipboard is denied.
                }
                try {
                    activity.startActivity(new Intent(Intent.ACTION_VIEW, verifyUri)
                            .addCategory(Intent.CATEGORY_BROWSABLE));
                } catch (RuntimeException unavailable) {
                    message("无法打开浏览器，请手动访问上述网址并输入设备码。", true);
                }
            });

            LinearLayout actions = s.stack(true);
            TextView checkNow = s.text("立即检查一次", 14, s.onTint(BLUE), 550);
            checkNow.setGravity(Gravity.CENTER);
            checkNow.setMinHeight(s.dp(42));
            checkNow.setBackground(s.rounded(s.trackBg, 16));
            s.clickable(checkNow, 16, v -> pollDeviceNow());
            LinearLayout.LayoutParams leftLp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
            leftLp.setMarginEnd(s.dp(8));
            actions.addView(checkNow, leftLp);

            TextView cancel = s.text("取消重来", 14, s.ink, 500);
            cancel.setGravity(Gravity.CENTER);
            cancel.setMinHeight(s.dp(42));
            cancel.setBackground(s.rounded(s.trackBg, 16));
            s.clickable(cancel, 16, v -> {
                stopPolling();
                renderMode();
            });
            actions.addView(cancel, new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f));
            clearAndAdd(actions, 10);

            clearAndAdd(status, 10);

            stopPolling();
            deviceSessionId = sid;
            pollIntervalSec = interval;
            pollErrorCount = 0;
            pollDeadlineElapsed = SystemClock.elapsedRealtime() + expiresIn * 1000L;
            polling = true;
            message("等待浏览器确认登录…（每 " + pollIntervalSec + " 秒自动检查）", false);
            scheduleNextPoll();
        }

        private void showDeviceSuccess() {
            stopPolling();
            content.removeAllViews();
            LinearLayout okCard = s.stack(false);
            okCard.setBackground(s.rounded(s.tint(GREEN), 16));
            okCard.setPadding(s.dp(18), s.dp(18), s.dp(18), s.dp(18));
            okCard.setGravity(Gravity.CENTER);
            TextView heading = s.text("授权成功！", 20, s.onTint(GREEN), 650);
            heading.setGravity(Gravity.CENTER);
            okCard.addView(heading, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
            TextView sub = s.text("OneDrive 账号已连接，状态页会在稍后自动刷新。", 13.5f, s.subInk, 450);
            sub.setGravity(Gravity.CENTER);
            LinearLayout.LayoutParams subLp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
            subLp.topMargin = s.dp(6);
            okCard.addView(sub, subLp);
            clearAndAdd(okCard, 6);
            contentButton("完成", true, dialog::dismiss);
            notifyChanged();
        }

        private void scheduleNextPoll() {
            if (!polling || closed) return;
            long now = SystemClock.elapsedRealtime();
            nextAllowedPollElapsed = now + pollIntervalSec * 1000L;
            if (pollErrorCount >= MAX_POLL_ERRORS) {
                message("检查授权状态连续失败，设备码仍保留。请稍后点「立即检查一次」。", true);
                return;
            }
            long delayMs = Math.min(nextAllowedPollElapsed, pollDeadlineElapsed) - now;
            final int gen = pollGeneration;
            if (pollTask != null) ui.removeCallbacks(pollTask);
            pollTask = () -> {
                if (gen != pollGeneration || !polling || closed) return;
                pollDeviceNow();
            };
            ui.postDelayed(pollTask, Math.max(0L, delayMs));
        }

        private void pollDeviceNow() {
            if (!polling || closed || pollInFlight || deviceSessionId == null) return;
            long now = SystemClock.elapsedRealtime();
            if (now >= pollDeadlineElapsed) {
                stopPolling();
                message("设备码已过期，请点击「取消重来」重新获取。", true);
                return;
            }
            if (now < nextAllowedPollElapsed) {
                long seconds = (nextAllowedPollElapsed - now + 999L) / 1000L;
                message("请在 " + seconds + " 秒后再检查。", false);
                return;
            }
            if (pollTask != null) ui.removeCallbacks(pollTask);
            final int gen = pollGeneration;
            final String sid = deviceSessionId;
            pollInFlight = true;
            worker.execute(() -> {
                String payloadStr;
                try {
                    payloadStr = new JSONObject().put("sessionId", sid).toString();
                } catch (JSONException e) {
                    payloadStr = "{}";
                }
                CoreServiceManager.Result res = CoreServiceManager.adminRequest(
                        "POST", "/local/admin/oauth/device/poll", payloadStr);
                activity.runOnUiThread(() -> {
                    if (gen != pollGeneration || closed || !polling) return;
                    pollInFlight = false;
                    if (!dialog.isShowing() || activity.isFinishing() || activity.isDestroyed()) {
                        stopPolling();
                        return;
                    }
                    if (!res.ok || res.http == null) {
                        pollErrorCount++;
                        message("暂时无法检查状态，将在 " + pollIntervalSec + " 秒后重试…", false);
                        scheduleNextPoll();
                        return;
                    }
                    try {
                        JSONObject data = decodePoll(res.http);
                        pollErrorCount = 0;
                        String st = data.optString("status", "");
                        if ("authorized".equals(st)) {
                            boolean configured = data.optBoolean("configured", true);
                            if (configured) {
                                showDeviceSuccess();
                            } else {
                                stopPolling();
                                message("授权已返回但未完成保存，请重试。", true);
                            }
                        } else if ("slow_down".equals(st)) {
                            pollIntervalSec = slowDownInterval(pollIntervalSec, data.optInt("interval", 0));
                            message("等待浏览器确认登录…（已自动放慢至每 " + pollIntervalSec + " 秒检查）", false);
                            scheduleNextPoll();
                        } else if ("pending".equals(st)) {
                            long remSec = Math.max(0L, (pollDeadlineElapsed - SystemClock.elapsedRealtime()) / 1000L);
                            long remMin = Math.max(1L, (remSec + 59L) / 60L);
                            message("等待浏览器确认登录…（剩余约 " + remMin + " 分钟）", false);
                            scheduleNextPoll();
                        } else if ("transient_error".equals(st) || data.optBoolean("retryable")) {
                            message("暂时无法确认授权，已保留设备码，将在 " + pollIntervalSec + " 秒后重试。", false);
                            scheduleNextPoll();
                        } else {
                            stopPolling();
                            message("设备码已失效或被拒绝，请点击「取消重来」重新获取。", true);
                        }
                    } catch (JSONException invalid) {
                        stopPolling();
                        message("授权会话已失效或被拒绝，请点击「取消重来」重新获取。", true);
                    }
                });
            });
        }

        private void renderMore() {
            addSwitchToOneDriveIfNeeded();
            contentChoices(new String[]{"Azure PKCE", "导入 rclone"}, morePkce ? 0 : 1, idx -> {
                morePkce = idx == 0;
                renderMode();
            });
            final EditText client = contentField("Client ID（必填）", false, false, false);
            final EditText tenant = contentField(morePkce
                    ? "Tenant（默认 " + defaultTenant(regionIndex) + "）"
                    : "Tenant（留空沿用配置段中的值）", false, false, false);
            final TextView help = contentNote(morePkce
                    ? "使用自建 Azure 应用（PKCE）跳转到浏览器授权，再粘贴回调链接。"
                    : "粘贴使用同一 Client ID 导出的 rclone authorize \"onedrive\" JSON 或单个 [remote] 配置段。");
            final EditText token = morePkce ? null : contentField("粘贴授权 JSON 或单个 [remote] 配置段", true, true, false);
            contentChoices(REGION_LABELS, regionIndex, idx -> {
                regionIndex = idx;
                if (morePkce) tenant.setHint("Tenant（默认 " + defaultTenant(regionIndex) + "）");
            });
            contentButton(morePkce ? "获取授权链接" : "导入授权", true, () -> {
                String id = value(client);
                String dir = value(tenant);
                if (id.isEmpty()) {
                    message("请填写 Client ID。", true);
                    return;
                }
                final int reg = regionIndex;
                try {
                    JSONObject body = new JSONObject()
                            .put("clientId", id)
                            .put("region", REGIONS[reg]);
                    if (morePkce || !dir.isEmpty()) {
                        body.put("tenant", dir.isEmpty() ? defaultTenant(reg) : dir);
                    }
                    if (morePkce) {
                        post("/local/admin/oauth/pkce/start", body, data -> beginPkce(data, id, reg));
                    } else {
                        String raw = token == null ? "" : value(token);
                        if (token != null) token.setText("");
                        if (raw.startsWith("[")) {
                            int end = raw.indexOf(']');
                            if (end < 2 || raw.matches("(?s).*\\n\\s*\\[.*")) throw new JSONException("section");
                            body.put("remoteName", raw.substring(1, end).trim()).put("rcloneConf", raw);
                        } else {
                            JSONObject parsed = new JSONObject(raw);
                            if (!parsed.has("access_token") && !parsed.has("refresh_token")) {
                                throw new JSONException("token");
                            }
                            body.put("tokenJson", raw);
                        }
                        post("/local/admin/oauth/import-rclone", body, SetupDialogs.this::showConfigured);
                    }
                } catch (JSONException invalid) {
                    message("请粘贴有效的授权 JSON 或单个 rclone.conf 配置段。", true);
                }
            });
            help.setVisibility(View.VISIBLE);
        }

        private void beginPkce(JSONObject data, String id, int reg) throws JSONException {
            URI link = URI.create(data.optString("authorizeUrl", data.optString("authUrl")));
            String host = reg == 0 ? "login.microsoftonline.com" : "login.chinacloudapi.cn";
            if (!"https".equals(link.getScheme()) || !host.equals(link.getRawAuthority())
                    || !link.getPath().matches("/[A-Za-z0-9.-]+/oauth2/v2\\.0/authorize")
                    || link.getFragment() != null) {
                throw new JSONException("issuer");
            }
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
                    || !"S256".equals(auth.getQueryParameter("code_challenge_method"))) {
                throw new JSONException("authorization");
            }

            content.removeAllViews();
            contentButton("在浏览器中打开授权页", true, () -> {
                try {
                    activity.startActivity(new Intent(Intent.ACTION_VIEW, auth).addCategory(Intent.CATEGORY_BROWSABLE));
                } catch (RuntimeException unavailable) {
                    message("无法打开授权页，请检查默认浏览器。", true);
                }
            });
            contentNote("登录后返回这里，粘贴本次回调的完整网址或授权码。");
            final EditText callback = contentField("回调 URL 或授权码", true, false, false);
            contentButton("完成授权", true, () -> {
                String input = value(callback);
                callback.setText("");
                try {
                    String code = input;
                    if (input.contains("://")) {
                        Uri uri = Uri.parse(input);
                        if (!redirect.equals(uri.buildUpon().clearQuery().fragment(null).build().toString())
                                || uri.getQueryParameters("state").size() != 1
                                || !state.equals(uri.getQueryParameter("state"))) {
                            throw new JSONException("callback");
                        }
                        code = uri.getQueryParameter("code");
                    }
                    if (code == null || code.isEmpty() || code.matches("(?s).*[\\s?#&].*")) {
                        throw new JSONException("code");
                    }
                    JSONObject body = new JSONObject().put("state", state).put("code", code)
                            .put("sessionId", session);
                    post("/local/admin/oauth/pkce/finish", body, result -> {
                        content.removeAllViews();
                        clearAndAdd(status, 6);
                        showConfigured(result);
                    });
                } catch (JSONException | IllegalArgumentException invalid) {
                    message("回调无效或与本次登录不匹配，请重新粘贴。", true);
                }
            });
            contentButton("重新开始", false, () -> {
                callback.setText("");
                renderMode();
            });
            clearAndAdd(status, 10);
            status.setText("");
        }

        private void renderWebDav() {
            contentNote("支持 Alist、坚果云、群晖 NAS、Nextcloud 等兼容 WebDAV 的网盘。密码仅写入本机核心服务，不会回显或进入日志。");
            final EditText endpoint = contentField("服务地址（如 https://dav.example.com/dav）", false, false, false);
            final EditText username = contentField("用户名", false, false, false);
            final EditText password = contentField(webdavHasPassword ? "密码（已保存，如需更新请重填）" : "密码", true, false, false);
            if (webdavHasPassword) contentNote("沿用原账号时，地址、用户名和密码可一起留空。更换地址或用户名请重新输入密码。");
            final EditText rootPath = contentField("远端根目录（选填，留空使用默认 MiCloud）", false, false, false);
            final EditText quotaGb = contentField("容量上限 GB（选填，留空不限）", false, false, true);

            contentButton("保存并切换为 WebDAV", true, () -> {
                String url = value(endpoint);
                String user = value(username);
                String pass = password.getText().toString();
                String root = value(rootPath);
                String quotaStr = value(quotaGb);
                boolean keepAccount = webdavHasPassword && url.isEmpty() && user.isEmpty();
                if (!keepAccount && !validWebDavEndpoint(url)) {
                    message("请输入有效的 http(s):// WebDAV 服务地址（不含账号密码）。", true);
                    return;
                }
                long quotaBytes = 0L;
                if (!quotaStr.isEmpty()) {
                    try {
                        double gb = Double.parseDouble(quotaStr);
                        if (Double.isNaN(gb) || Double.isInfinite(gb) || gb < 0 || gb > 1024 * 1024) {
                            message("容量上限无效，请输入 0 以上的 GB 数值或留空。", true);
                            return;
                        }
                        quotaBytes = Math.round(gb * (1024d * 1024d * 1024d));
                    } catch (NumberFormatException nfe) {
                        message("容量上限无效，请输入数字或留空。", true);
                        return;
                    }
                }
                password.setText("");
                try {
                    JSONObject body = new JSONObject()
                            .put("rootPath", root)
                            .put("quotaBytes", quotaBytes);
                    if (!keepAccount) body.put("endpoint", url).put("username", user);
                    if (!pass.isEmpty()) body.put("password", pass);
                    post("/local/admin/provider/webdav", body, data -> {
                        boolean configured = data.optBoolean("configured", false);
                        if (configured) {
                            messageColor("已切换为 WebDAV 存储，配置已保存。", s.onTint(GREEN));
                            password.setHint("密码（已保存，如需更新请重填）");
                            notifyChanged();
                        } else {
                            message("WebDAV 配置未完成，请检查地址与账号。", true);
                        }
                    });
                } catch (JSONException invalid) {
                    message("WebDAV 参数无效。", true);
                }
            });
        }
    }

    private void showConfigured(JSONObject data) throws JSONException {
        boolean configured = data.getBoolean("configured");
        if (configured) {
            messageColor("OneDrive 授权已配置。", s.onTint(GREEN));
            notifyChanged();
        } else {
            message("OneDrive 授权尚未配置。", true);
        }
    }

    private static boolean validVerificationUri(String raw, int regionIndex) {
        if (raw == null || raw.isEmpty()) return false;
        try {
            URI u = URI.create(raw);
            if (!"https".equals(u.getScheme()) || u.getUserInfo() != null || u.getFragment() != null) return false;
            int port = u.getPort();
            if (port != -1 && port != 443) return false;
            String host = u.getHost();
            if (host == null) return false;
            host = host.toLowerCase(Locale.ROOT);
            if (!host.matches("[a-z0-9.-]+")) return false;
            boolean msHost = host.equals("microsoft.com") || host.endsWith(".microsoft.com")
                    || host.equals("microsoftonline.com") || host.endsWith(".microsoftonline.com");
            boolean cnHost = host.equals("login.chinacloudapi.cn") || host.endsWith(".chinacloudapi.cn")
                    || host.equals("microsoftonline.cn") || host.endsWith(".microsoftonline.cn");
            return regionIndex == 1 ? (cnHost || msHost) : msHost;
        } catch (IllegalArgumentException invalid) {
            return false;
        }
    }

    private static boolean validWebDavEndpoint(String raw) {
        try {
            URI u = URI.create(raw);
            String scheme = u.getScheme();
            return scheme != null && ("https".equalsIgnoreCase(scheme) || "http".equalsIgnoreCase(scheme))
                    && u.getHost() != null && u.getUserInfo() == null && u.getFragment() == null
                    && u.getPort() != 0 && u.getPort() <= 65535;
        } catch (IllegalArgumentException invalid) {
            return false;
        }
    }

    // ==================== NETWORK ACCELERATION & PROBE FORM ====================

    private void networkForm() {
        final int[] chunk = {2560 << 10};
        final int[] concurrency = {4};
        final int[] dohIdx = {0};
        final int[] cacheIdx = {2}; // default 200 MB

        note("一键对比系统 DNS 与国内 DoH 解析，自动挑选连接更快的线路并实时生效（严格保留 HTTPS 证书校验）。");

        final Runnable[] runOptimize = new Runnable[1];
        final Runnable[] runProbe = new Runnable[1];

        button("一键测速并自动优选", true, () -> { if (runOptimize[0] != null) runOptimize[0].run(); });
        subtleButton("仅复测当前速度", () -> { if (runProbe[0] != null) runProbe[0].run(); });

        // Clean rounded result card with unconstrained wrapping (zero clipping).
        LinearLayout resultCard = s.stack(false);
        resultCard.setBackground(s.rounded(s.trackBg, 16));
        resultCard.setPadding(s.dp(14), s.dp(12), s.dp(14), s.dp(12));
        status.setText("正在读取当前网络设置…");
        resultCard.addView(status, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
        add(resultCard, 12);

        label("上传分块大小（MiB）", "弱网选小分块更稳，网络稳选大分块上传更快");
        final LinearLayout chunkRow = choices(CHUNKS, 1, index -> chunk[0] = CHUNK_BYTES[index]);

        label("大文件下载并发", "大视频多并发绕开单连接限速（≥ 4 MiB 自动分片）");
        final LinearLayout concRow = choices(CONCURRENCIES, 2, index -> concurrency[0] = CONCURRENCY_VALS[index]);

        label("DNS 加密解析（DoH）", "国内网络推荐阿里或腾讯 DoH，减少解析慢或超时");
        final EditText doh = field("自定义 DoH 地址（仅 HTTPS）", false, false);
        form.removeView(doh);
        final LinearLayout dohRow = choices(DOH_LABELS, 0, index -> {
            dohIdx[0] = index;
            doh.setVisibility(index == 3 ? View.VISIBLE : View.GONE);
        });
        add(doh, 8);
        doh.setVisibility(View.GONE);

        label("本地缓存上限", "缓存缩略图与最近视频，二次打开秒开；关闭可节省空间");
        final LinearLayout cacheRow = choices(CACHE_LABELS, 2, 12.5f, index -> cacheIdx[0] = index);

        label("网络代理（选填）", "代理地址只写入，不回显。清除已保存的代理后将使用直连。");
        final Boolean[] hasProxy = {null};
        final boolean[] clearProxy = {false};
        final EditText proxy = field("代理地址（HTTP / HTTPS / SOCKS5）", true, false);

        final LinearLayout proxyRow = choices(new String[]{"保留或更新代理", "清除已保存代理"}, 0, index -> {
            clearProxy[0] = index == 1;
            proxy.setVisibility(clearProxy[0] ? View.GONE : View.VISIBLE);
        });
        proxyRow.setVisibility(View.GONE);

        runOptimize[0] = () -> {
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
                    messageColor(optimizeSummary(data), s.ink);
                    notifyChanged();
                });
            } catch (JSONException invalid) {
                message("优选参数无效。", true);
            }
        };

        runProbe[0] = () -> post("/local/admin/netprobe", new JSONObject(),
                data -> messageColor(probeSummary(data.getJSONArray("results")), s.ink));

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
                if (net.opt("hasProxy") instanceof Boolean) hasProxy[0] = net.getBoolean("hasProxy");
                if (Boolean.TRUE.equals(hasProxy[0])) {
                    proxyRow.setVisibility(View.VISIBLE);
                    proxy.setHint(SAVED_PROXY_HINT);
                }
                long maxCache = net.optLong("cacheMaxBytes", -1L);
                if (maxCache < 0) {
                    JSONObject cache = data.optJSONObject("cache");
                    if (cache != null && cache.has("maxBytes")) maxCache = cache.optLong("maxBytes", -1L);
                }
                if (maxCache >= 0) {
                    int cIdx = cacheIndex(maxCache);
                    cacheIdx[0] = cIdx;
                    highlight(cacheRow, cIdx);
                }
                int nodes = net.optInt("candidateHostCount", 0);
                message(nodes > 0 ? "当前已加速 " + nodes + " 个节点，正在复测延迟…" : "正在测试当前网络延迟…", false);
            }
            if (runProbe[0] != null) runProbe[0].run();
        }));

        button("保存并应用设置", true, () -> {
            String preset = DOH_PRESETS[dohIdx[0]];
            String dns = dohIdx[0] == 3 ? value(doh) : "";
            String url = clearProxy[0] ? "" : value(proxy);
            if (hasProxy[0] == null) {
                message("无法确认当前代理设置，请重新打开网络设置。", true);
                return;
            }
            boolean keepExistingProxy = hasProxy[0] && !clearProxy[0] && url.isEmpty();
            if (dohIdx[0] == 3 && (dns.isEmpty() || !validEndpoint(dns, true))) {
                message("请输入不含账号密码的 HTTPS DoH 地址。", true);
                return;
            }
            if (!keepExistingProxy && !validEndpoint(url, false)) {
                message("代理地址应使用 HTTP、HTTPS、SOCKS5 或 SOCKS5H。", true);
                return;
            }
            try {
                long selectedCache = CACHE_BYTES[cacheIdx[0]];
                JSONObject body = new JSONObject()
                        .put("dohPreset", preset)
                        .put("dohUrl", dns)
                        .put("chunkBytes", chunk[0])
                        .put("downloadConcurrency", concurrency[0])
                        .put("cacheMaxBytes", selectedCache);
                if (clearProxy[0]) {
                    body.put("clearProxy", true).put("proxyUrl", "");
                } else if (!keepExistingProxy) {
                    body.put("proxyUrl", url);
                }
                proxy.setText("");
                boolean proxied = keepExistingProxy || (!clearProxy[0] && !url.isEmpty());
                post("/local/admin/netdial", body, data -> {
                    long bytes = data.optLong("chunkBytes", chunk[0]);
                    int dc = data.optInt("downloadConcurrency", concurrency[0]);
                    String cacheLabel = CACHE_LABELS[cacheIdx[0]];
                    messageColor("已保存 · 分块 " + chunkLabel(bytes) + " · 并发 " + dc
                            + " · 缓存 " + cacheLabel, s.onTint(GREEN));
                    boolean actualProxy = data.has("hasProxy") ? data.optBoolean("hasProxy", proxied) : proxied;
                    hasProxy[0] = actualProxy;
                    clearProxy[0] = false;
                    highlight(proxyRow, 0);
                    proxyRow.setVisibility(actualProxy ? View.VISIBLE : View.GONE);
                    proxy.setVisibility(View.VISIBLE);
                    proxy.setHint(actualProxy ? SAVED_PROXY_HINT : "代理地址（HTTP / HTTPS / SOCKS5）");
                    notifyChanged();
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

    private static int cacheIndex(long bytes) {
        if (bytes <= 0L) return 0;
        if (bytes < (150L << 20)) return 1;
        if (bytes < (350L << 20)) return 2;
        return 3;
    }

    private static String optimizeSummary(JSONObject data) throws JSONException {
        JSONArray results = data.getJSONArray("results");
        StringBuilder text = new StringBuilder();
        boolean any = data.optBoolean("anyImproved", false);
        String ranking = data.optString("rankingMode");
        if ("latency".equals(ranking)) text.append("延迟优选 · ");
        if ("throughput".equals(ranking)) text.append("吞吐优选 · ");
        text.append(any ? "已应用优选线路" : "当前直连线路已最优");
        text.append(" · 分块 ").append(chunkLabel(data.optLong("chunkBytes", -1)));
        int nodes = data.optInt("candidateHostCount", 0);
        if (nodes > 0) text.append(" · 已加速 ").append(nodes).append(" 节点");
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
                        .append(best).append(" ms · 选用 ").append(sel).append('/').append(cands).append(" 节点");
            } else {
                text.append("保持直连 · ").append(best > 0 ? best + " ms" : "—")
                        .append("（已测 ").append(cands).append(" 节点）");
            }
        }
        return text.toString();
    }

    private static String knownHost(String host) {
        switch (host) {
            case "login.microsoftonline.com": case "graph.microsoft.com":
            case "my.microsoftpersonalcontent.com": case "login.chinacloudapi.cn":
            case "microsoftgraph.chinacloudapi.cn": case "sharepoint.cn": return host;
            default:
                if (host != null && (host.endsWith(".files.1drv.com") || host.endsWith(".microsoftpersonalcontent.com")
                        || host.endsWith(".svc.ms") || host.endsWith(".sharepoint.com")
                        || host.endsWith(".spo-msedge.net") || host.endsWith(".sharepoint.cn")
                        || host.endsWith(".files.1drv.cn"))) {
                    return "OneDrive 下载节点";
                }
                return "其他节点";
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
        if (bytes <= 0 || bytes > (10 << 20) || bytes % ALIGN != 0) return "—";
        double mib = bytes / 1048576.0;
        return mib == Math.rint(mib) ? ((int) mib) + " MiB" : mib + " MiB";
    }

    // Render only known labels, bounded numbers and machine codes, never raw error text.
    private static String probeSummary(JSONArray results) throws JSONException {
        StringBuilder text = new StringBuilder();
        for (int i = 0; i < results.length() && i < 12; i++) {
            JSONObject row = results.getJSONObject(i);
            String host = knownHost(row.optString("host"));
            String mode = row.optString("mode");
            String modeLabel;
            if ("optimized".equals(mode)) modeLabel = "已优选";
            else if ("proxy".equals(mode)) modeLabel = "代理";
            else if ("direct".equals(mode)) modeLabel = "直连";
            else modeLabel = "—";
            long ms = row.optLong("connectMs", -1);
            long bytes = row.optLong("recommendedChunkBytes", -1);
            if (i > 0) text.append("\n\n");
            boolean ok = row.getBoolean("ok");
            text.append(host).append(" · ").append(modeLabel).append('\n')
                    .append(ok ? "成功" : "失败");
            String code = row.optString("errorCode");
            if (!ok && code.matches("[A-Z][A-Z0-9_]{0,31}")) text.append(" · ").append(code);
            text.append(" · ").append(ms >= 0 && ms <= 60000 ? ms + " ms" : "—")
                    .append(" · 建议分块 ").append(chunkLabel(bytes));
        }
        return text.length() == 0 ? "暂无测速结果。" : text.toString();
    }
}
