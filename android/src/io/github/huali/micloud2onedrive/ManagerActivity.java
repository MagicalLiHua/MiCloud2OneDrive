package io.github.huali.micloud2onedrive;

import android.app.Activity;
import android.app.Dialog;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.graphics.Typeface;
import android.graphics.drawable.Drawable;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.text.Editable;
import android.text.TextUtils;
import android.text.TextWatcher;
import android.text.format.DateFormat;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.view.WindowInsets;
import android.view.inputmethod.EditorInfo;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.File;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.nio.file.Files;
import java.nio.file.attribute.PosixFilePermissions;
import java.util.ArrayList;
import java.util.Date;
import java.util.HashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;

import io.github.huali.micloud2onedrive.ui.ControlWidgets;
import io.github.huali.micloud2onedrive.ui.CoreServiceManager;
import io.github.huali.micloud2onedrive.ui.DashboardClient;
import io.github.huali.micloud2onedrive.ui.SetupDialogs;
import io.github.huali.micloud2onedrive.ui.DashboardClient.Alert;
import io.github.huali.micloud2onedrive.ui.DashboardClient.Health;
import io.github.huali.micloud2onedrive.ui.DashboardClient.Service;
import io.github.huali.micloud2onedrive.ui.DashboardClient.ServiceStatus;
import io.github.huali.micloud2onedrive.ui.MiuixStyle;
import io.github.huali.micloud2onedrive.ui.MiuixStyle.Glyph;
import io.github.huali.micloud2onedrive.ui.MiuixStyle.NavGlyph;
import io.github.huali.micloud2onedrive.ui.MiuixStyle.PillSwitch;
import io.github.huali.micloud2onedrive.ui.MiuixStyle.Watermark;

import static android.view.ViewGroup.LayoutParams.MATCH_PARENT;
import static android.view.ViewGroup.LayoutParams.WRAP_CONTENT;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.AMBER;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.BLUE;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.GREEN;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.RED;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.Glyph.*;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.NavGlyph.*;

/** Standalone Rain-matched Manager UI; zero dependencies on Xposed or hooked processes. */
public final class ManagerActivity extends Activity {
    private static final int[] TAB_TITLES = {R.string.tab_module, R.string.tab_apps, R.string.tab_settings};
    private static final NavGlyph[] TAB_ICONS = {HOME, APPS, SETTINGS};
    private static final String UNKNOWN = "—";
    private static final Locale ZH = Locale.SIMPLIFIED_CHINESE;
    private static final String AUTO_CONNECT_GRANTED = "auto_connect_granted";
    private static final long FRESH_MS = 15_000L;
    private static final long REFRESH_MS = 60_000L;

    private static final class AppEntry {
        final String name, pkg, role;
        final Glyph fallbackGlyph;
        final boolean excluded;
        final int badgeColor;
        boolean installed;
        String versionName;
        Drawable icon;

        AppEntry(String name, String pkg, String role, Glyph fallbackGlyph, int badgeColor, boolean excluded) {
            this.name = name;
            this.pkg = pkg;
            this.role = role;
            this.fallbackGlyph = fallbackGlyph;
            this.badgeColor = badgeColor;
            this.excluded = excluded;
        }
    }

    private final List<AppEntry> apps = new ArrayList<>();
    private final Map<String, Drawable> iconCache = new HashMap<>();
    private final int[] offsets = new int[3];
    private final ExecutorService statusWorker = Executors.newSingleThreadExecutor();
    private final ExecutorService worker = Executors.newSingleThreadExecutor();
    private final Handler ui = new Handler(Looper.getMainLooper());

    private SharedPreferences prefs;
    private MiuixStyle s;
    private FrameLayout pages;
    private LinearLayout navBar;
    private ScrollView currentScroll;
    private LinearLayout appListContainer;
    private EditText searchInput;
    private View clearBtn;
    private Dialog activeDialog;

    private Future<?> request;
    private int generation, tab, bottomInset;
    private boolean started, live, serviceBusy, cacheBusy;
    private DashboardClient sample = DashboardClient.idle();
    private long sampledAt;
    private String version = UNKNOWN, sampleTime;
    private String searchQuery = "";
    private double previousPercent;

    // Live runtime + admin status state for the Settings overview & rows.
    private int runtimeGen;
    private boolean runtimeQueued, runtimeQueuedManual;
    private static final int REQUEST_PICK_PROXY_YAML = 1042;
    private static final long MAX_PROXY_YAML_BYTES = 4L << 20;
    private boolean runtimeLoaded, runtimeLoading, runtimeDenied, runtimeTimedOut;
    private boolean coreBinPresent, coreRunning, coreAutostart, coreKeyPresent;
    private boolean proxyInstalled, proxyRunning, proxyDisabled, proxyBusy;
    private int proxyNodes;
    private boolean adminStatusOk;
    private long runtimeSampledAt;
    private String runtimeSampleTime;
    private String coreVersion;
    private String coreProvider;
    private boolean authConfigured, authHasRefresh, authHasClientId;
    private String authSource;
    private long authTtlMs = -1L;
    private long authFetchedAt;
    private boolean webdavConfigured, webdavHasPassword;
    private long cacheBytes = -1L, cacheMaxBytes = -1L, cacheItems = -1L;
    private double cacheHitRatio = -1d;
    private boolean cacheMediaEnabled, cacheStateEnabled;
    private String configRegion;
    private long netChunkBytes = -1L, netCacheMaxBytes = -1L;
    private int netConcurrency = -1, netCandidateHosts = -1, netProbeTimeoutMs = -1;
    private String netDohPreset;
    private boolean netHasDoH, netHasProxy;
    private String galleryConfiguredMode, galleryEffectiveMode, galleryReason;
    private boolean galleryAllowChanges, galleryOwnerEdits, netQuickBusy, galleryOptBusy;
    private long galleryMaxFileBytes = -1L;

    @Override protected void onCreate(Bundle state) {
        super.onCreate(state);
        prefs = getSharedPreferences("m2od_ui", MODE_PRIVATE);
        s = new MiuixStyle(this);
        loadVersionAndApps();
        if (state != null) {
            tab = Math.max(0, Math.min(2, state.getInt("tab")));
            offsets[tab] = state.getInt("offset");
            searchQuery = state.getString("query", "");
        }

        if (Build.VERSION.SDK_INT >= 30) {
            getWindow().setDecorFitsSystemWindows(false);
        } else {
            View decor = getWindow().getDecorView();
            decor.setSystemUiVisibility(decor.getSystemUiVisibility()
                    | View.SYSTEM_UI_FLAG_LAYOUT_STABLE
                    | View.SYSTEM_UI_FLAG_LAYOUT_FULLSCREEN
                    | View.SYSTEM_UI_FLAG_LAYOUT_HIDE_NAVIGATION);
        }

        LinearLayout root = s.stack(false);
        root.setBackgroundColor(s.canvas);

        pages = new FrameLayout(this);
        root.addView(pages, new LinearLayout.LayoutParams(MATCH_PARENT, 0, 1f));

        navBar = s.stack(true);
        navBar.setBackgroundColor(s.canvas);
        navBar.setElevation(0);
        navBar.setPadding(0, dp(8), 0, dp(8));
        root.addView(navBar, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));

        root.setOnApplyWindowInsetsListener((view, insets) -> {
            int left, top, right;
            if (Build.VERSION.SDK_INT >= 30) {
                android.graphics.Insets i = insets.getInsets(WindowInsets.Type.systemBars()
                        | WindowInsets.Type.displayCutout());
                left = i.left;
                top = i.top;
                right = i.right;
                bottomInset = i.bottom;
            } else {
                left = insets.getSystemWindowInsetLeft();
                top = insets.getSystemWindowInsetTop();
                right = insets.getSystemWindowInsetRight();
                bottomInset = insets.getSystemWindowInsetBottom();
            }
            view.setPadding(left, top, right, 0);
            navBar.setPadding(0, dp(8), 0, bottomInset + dp(8));
            return insets;
        });

        setContentView(root);
        renderNav();
        renderPage(false);
        root.requestApplyInsets();
    }

    private void loadVersionAndApps() {
        PackageManager pm = getPackageManager();
        try {
            PackageInfo info = pm.getPackageInfo(getPackageName(), 0);
            version = info.versionName + " (" + info.getLongVersionCode() + ")";
        } catch (PackageManager.NameNotFoundException missing) {
            version = UNKNOWN;
        }

        apps.clear();
        apps.add(new AppEntry("小米相册", "com.miui.gallery", "相册项目、原图与预览同步", PHOTO, 0xff2f9dff, false));
        apps.add(new AppEntry("小米录音机", "com.android.soundrecorder", "录音备份与恢复", MIC, 0xffff5f56, false));
        apps.add(new AppEntry("小米便签", "com.miui.notes", "便签、待办与附件同步", NOTE, 0xffffa629, false));
        apps.add(new AppEntry("小米云备份", "com.miui.cloudbackup", "系统设置与应用备份", ARCHIVE, 0xff4c7dff, false));
        apps.add(new AppEntry("小米云同步", "com.miui.micloudsync", "联系人、日历、短信与通话记录桥接", CONTACT, 0xff34c759, false));
        apps.add(new AppEntry("常用语", "com.miui.phrase", "常用短语同步", CHAT, 0xff5ac8fa, false));
        apps.add(new AppEntry("小米云服务", "com.miui.cloudservice", "显示 OneDrive 容量与使用量", CLOUD, 0xff3482ff, false));
        apps.add(new AppEntry("小米密码", "com.miui.passwords", "永久排除 · 不接管密码与凭据", LOCK, RED, true));
        apps.add(new AppEntry("查找设备", "com.xiaomi.finddevice", "永久排除 · 不接管定位与锁机服务", PIN, RED, true));
        apps.add(new AppEntry("小米账号", "com.xiaomi.account", "永久排除 · 不接管登录与账号鉴权", SHIELD, RED, true));

        for (AppEntry entry : apps) {
            try {
                PackageInfo pkg = pm.getPackageInfo(entry.pkg, 0);
                entry.installed = true;
                entry.versionName = pkg.versionName;
                Drawable cached = iconCache.get(entry.pkg);
                if (cached == null) {
                    try {
                        cached = pm.getApplicationIcon(entry.pkg);
                        if (cached != null) iconCache.put(entry.pkg, cached);
                    } catch (PackageManager.NameNotFoundException ignored) {
                        // Fallback vector glyph handles missing icon safely.
                    }
                }
                entry.icon = cached;
            } catch (PackageManager.NameNotFoundException missing) {
                entry.installed = false;
                entry.versionName = null;
                entry.icon = null;
            }
        }
    }

    @Override protected void onSaveInstanceState(Bundle out) {
        super.onSaveInstanceState(out);
        out.putInt("tab", tab);
        out.putInt("offset", currentScroll != null ? currentScroll.getScrollY() : 0);
        out.putString("query", searchQuery);
    }

    @Override protected void onStart() {
        super.onStart();
        started = true;
        if (prefs.getBoolean(AUTO_CONNECT_GRANTED, false)) {
            long now = SystemClock.elapsedRealtime();
            if (sampledAt == 0 || now - sampledAt >= FRESH_MS) {
                refresh(false);
            }
            if (tab != 1 && (runtimeSampledAt == 0 || now - runtimeSampledAt >= FRESH_MS)) {
                refreshRuntime(false);
            }
        }
        ui.post(tick);
    }

    @Override protected void onStop() {
        started = false;
        boolean redraw = live || request != null || runtimeLoading;
        live = false;
        generation++;
        runtimeGen++;
        runtimeLoading = runtimeQueued = runtimeQueuedManual = false;
        ui.removeCallbacks(tick);
        if (request != null) {
            request.cancel(true);
            request = null;
        }
        if (redraw) renderPage(false);
        super.onStop();
    }

    @Override protected void onDestroy() {
        dismissSheet();
        statusWorker.shutdownNow();
        worker.shutdownNow();
        ui.removeCallbacksAndMessages(null);
        super.onDestroy();
    }

    private final Runnable tick = new Runnable() {
        @Override public void run() {
            if (!started) return;
            if (live && sample.ready() && request == null) {
                long age = SystemClock.elapsedRealtime() - sampledAt;
                if (age >= REFRESH_MS) refresh(false);
            }
            ui.postDelayed(this, 1000);
        }
    };

    private void refresh(boolean manual) {
        if (request != null || !started) return;
        final int current = ++generation;
        request = statusWorker.submit(() -> {
            DashboardClient value = DashboardClient.fetch();
            long stamp = SystemClock.elapsedRealtime();
            ui.post(() -> {
                if (generation != current || !started || isFinishing() || isDestroyed()) return;
                request = null;
                previousPercent = percent();
                sample = value;
                if (sample.state() == DashboardClient.State.DENIED) {
                    prefs.edit().putBoolean(AUTO_CONNECT_GRANTED, false).apply();
                } else if (manual && sample.marker() != null) {
                    // A marker proves su ran; a prompt timeout alone is not consent.
                    prefs.edit().putBoolean(AUTO_CONNECT_GRANTED, true).apply();
                }
                if (!sample.ready()) live = false;
                sampledAt = stamp;
                sampleTime = DateFormat.format("HH:mm:ss", new Date()).toString();
                if (tab != 1) renderPage(false);
                if (manual) toast(sample.ready() ? "状态已更新" : connectionHint());
            });
        });
        if (manual && tab != 1) renderPage(false);
    }

    private void renderNav() {
        navBar.removeAllViews();
        for (int i = 0; i < TAB_ICONS.length; i++) {
            final int index = i;
            boolean selected = i == tab;
            int color = selected ? s.navActive : s.navInactive;
            LinearLayout item = s.stack(false);
            item.setGravity(Gravity.CENTER);
            item.setMinimumHeight(dp(50));
            item.setPadding(0, dp(2), 0, dp(2));
            item.setSelected(selected);
            item.setContentDescription(getString(TAB_TITLES[i]));
            item.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_YES);

            item.addView(s.navIcon(TAB_ICONS[i], color), dp(24), dp(24));
            TextView label = s.text(getString(TAB_TITLES[i]), 11, color, selected ? 550 : 450);
            label.setGravity(Gravity.CENTER);
            LinearLayout.LayoutParams lblLp = new LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT);
            lblLp.topMargin = dp(4);
            item.addView(label, lblLp);

            s.clickable(item, 14, v -> {
                if (index == tab) {
                    if (currentScroll != null) currentScroll.smoothScrollTo(0, 0);
                    return;
                }
                if (currentScroll != null) offsets[tab] = currentScroll.getScrollY();
                tab = index;
                renderNav();
                renderPage(true);
                if (tab != 1 && prefs.getBoolean(AUTO_CONNECT_GRANTED, false)
                        && (runtimeSampledAt == 0 || SystemClock.elapsedRealtime() - runtimeSampledAt >= FRESH_MS)) {
                    refreshRuntime(false);
                }
            });
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
            navBar.addView(item, lp);
        }
    }

    private void renderPage(boolean animateSwitch) {
        final View old = pages.getChildCount() > 0 ? pages.getChildAt(0) : null;
        if (currentScroll != null && currentScroll.isLaidOut() && !animateSwitch) {
            offsets[tab] = currentScroll.getScrollY();
        }
        for (int i = pages.getChildCount() - 1; i >= 0; i--) {
            View child = pages.getChildAt(i);
            child.animate().cancel();
            if (child != old || !animateSwitch) pages.removeView(child);
        }
        currentScroll = null;
        appListContainer = null;
        searchInput = null;
        clearBtn = null;

        View page;
        if (tab == 0) page = buildModuleTab();
        else if (tab == 1) page = buildAppsTab();
        else page = buildSettingsTab();

        int maxWidth = getResources().getConfiguration().screenWidthDp > 640 ? dp(640) : MATCH_PARENT;
        pages.addView(page, new FrameLayout.LayoutParams(maxWidth, MATCH_PARENT, Gravity.CENTER_HORIZONTAL));

        final int savedY = offsets[tab];
        final ScrollView scrollRef = currentScroll;
        if (savedY != 0 && scrollRef != null) {
            scrollRef.post(() -> { if (scrollRef == currentScroll) scrollRef.scrollTo(0, savedY); });
        }
        if (old != null && animateSwitch) {
            old.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS);
            old.animate().alpha(0f).setDuration(110).withEndAction(() -> pages.removeView(old));
            page.setAlpha(0f);
            page.animate().alpha(1f).setDuration(170);
        }
    }

    // ==================== TAB 1: 模块 ====================

    private View buildModuleTab() {
        ScrollView scroll = makeScroll();
        currentScroll = scroll;
        LinearLayout body = makeBody();
        scroll.addView(body, new FrameLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));

        addPageTitle(body, "MiCloud2OneDrive", 29.5f, 14);
        add(body, buildHeroCard(), 0);

        // One-tap network mode switcher right on the main console.
        add(body, buildNetworkSwitchCard(), 10);

        // Two crisp side-by-side KPI cards + optional quota progress bar.
        LinearLayout kpiRow = s.stack(true);
        Long liveItems = sample.count("gallery.liveItems");
        Long freeBytes = sample.count("quota.freeBytes");
        Long usedBytes = sample.count("quota.usedBytes");
        Long totalBytes = sample.count("quota.totalBytes");
        LinearLayout leftKpi = buildKpiCard("已同步", count(liveItems), liveItems == null ? s.secondary : s.ink,
                v -> showSyncSheet());
        boolean showFree = sample.ready() && freeBytes != null;
        LinearLayout rightKpi = buildKpiCard(showFree ? "云端剩余" : "已适配",
                showFree ? sizeCompact(freeBytes) : "7", s.ink,
                v -> {
                    if (showFree) showSyncSheet();
                    else {
                        if (currentScroll != null) offsets[tab] = currentScroll.getScrollY();
                        tab = 1;
                        renderNav();
                        renderPage(true);
                    }
                });
        kpiRow.addView(leftKpi, new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f));
        LinearLayout.LayoutParams rightLp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        rightLp.setMarginStart(dp(12));
        kpiRow.addView(rightKpi, rightLp);
        add(body, kpiRow, 10);

        if (sample.ready() && totalBytes != null && totalBytes > 0 && usedBytes != null) {
            LinearLayout qCard = s.surface(18);
            qCard.setPadding(dp(18), dp(13), dp(18), dp(13));
            LinearLayout qHead = s.stack(true);
            fill(s.text("云端空间", 13, s.secondary, 500), qHead, 0);
            double pct = Math.max(0d, Math.min(100d, (usedBytes * 100d) / totalBytes));
            qHead.addView(s.text(sizeCompact(usedBytes) + " / " + sizeCompact(totalBytes) + "  (" + percentLabel(pct) + ")",
                    12.5f, s.ink, 550));
            add(qCard, qHead, 0);
            int barColor = pct >= 90d ? RED : pct >= 75d ? AMBER : BLUE;
            add(qCard, ControlWidgets.progressBar(s, (float) (pct / 100d), barColor), 8);
            s.clickable(qCard, 18, v -> showSyncSheet());
            add(body, qCard, 10);
        }

        // 2x2 quick action tiles for everyday operations.
        LinearLayout qRow1 = s.stack(true);
        qRow1.addView(ControlWidgets.actionTile(s, "一键测速",
                adminStatusOk ? "测试节点与握手延迟" : "需连接核心", BLUE,
                v -> presentSheet(SetupDialogs.showNetProbeDialog(
                        this, s, worker, bottomInset, this::onAdminConfigChanged))),
                new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f));
        LinearLayout.LayoutParams qGap1 = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        qGap1.setMarginStart(dp(10));
        qRow1.addView(ControlWidgets.actionTile(s, "导入代理",
                proxyInstalled ? (proxyNodes > 0 ? proxyNodes + " 节点 · 无 TUN" : "重新提取节点") : "Clash / FlClash 盲导入",
                GREEN, v -> showProxyImportSheet()), qGap1);
        add(body, qRow1, 10);

        LinearLayout qRow2 = s.stack(true);
        String cacheTileSub = adminStatusOk && cacheBytes >= 0 ? "当前 " + sizeCompact(cacheBytes) : "缩略图与视频缓存";
        qRow2.addView(ControlWidgets.actionTile(s, cacheBusy ? "清空中…" : "清理缓存",
                cacheTileSub, AMBER, v -> clearCache()),
                new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f));
        LinearLayout.LayoutParams qGap2 = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        qGap2.setMarginStart(dp(10));
        qRow2.addView(ControlWidgets.actionTile(s, "复制诊断",
                "一键生成脱敏摘要", s.secondary, v -> copySummary()), qGap2);
        add(body, qRow2, 10);

        add(body, buildServicesCard(), 10);

        // Compact grouped device/runtime info card.
        LinearLayout info = s.surface(18);
        info.setPadding(dp(20), dp(14), dp(20), dp(14));
        addInfoItem(info, "同步模式", modeSummary(), true);
        if (hasGalleryStatus()) addInfoItem(info, "相册同步", gallerySummary(), false);
        addInfoItem(info, "模块版本", version + " · API " + Build.VERSION.SDK_INT, false);
        addInfoItem(info, "设备型号", deviceModel(), false);
        add(body, info, 10);

        // Single-row usage guide action card.
        LinearLayout guideCard = s.surface(18);
        guideCard.setOrientation(LinearLayout.HORIZONTAL);
        guideCard.setGravity(Gravity.CENTER_VERTICAL);
        guideCard.setPadding(dp(20), dp(14), dp(16), dp(14));
        LinearLayout guideText = s.stack(false);
        add(guideText, s.text("使用说明", 15, s.ink, 500), 0);
        add(guideText, s.text("查看模块使用与恢复步骤", 13, s.secondary, 400), 2);
        fill(guideText, guideCard, 0);
        guideCard.addView(s.icon(ARROW, s.secondary), dp(18), dp(18));
        s.clickable(guideCard, 18, v -> showUsageSheet());
        add(body, guideCard, 10);

        return scroll;
    }

    private View buildServicesCard() {
        LinearLayout card = s.surface(18);
        card.setPadding(dp(20), dp(16), dp(20), dp(17));
        TextView title = s.text("各服务运行状况", 17, s.ink, 600);
        title.setAccessibilityHeading(true);
        add(card, title, 0);

        for (Service service : Service.values()) {
            ServiceStatus status = sample.service(service);
            LinearLayout row = s.stack(false);
            row.setScreenReaderFocusable(true);
            LinearLayout header = s.stack(true);
            LinearLayout identity = s.stack(true);
            identity.addView(s.text(service.label, 15, s.ink, 500));
            TextView backend = s.text(service.oneDrive ? providerLabel() : "小米原生", 11,
                    service.oneDrive ? s.onTint(BLUE) : s.subInk, 500);
            backend.setBackground(s.rounded(service.oneDrive ? s.tint(BLUE) : s.hairline, 6));
            backend.setPadding(dp(6), dp(2), dp(6), dp(2));
            LinearLayout.LayoutParams badge = new LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT);
            badge.setMarginStart(dp(8));
            identity.addView(backend, badge);
            fill(identity, header, 0);
            TextView pill = healthPill(status == null ? Health.UNKNOWN : status.health);
            pill.setMinWidth(dp(56));
            header.addView(pill);
            add(row, header, 0);

            String last = status == null || status.lastSuccess.isEmpty() ? UNKNOWN : status.lastSuccess;
            add(row, s.text("上次成功  " + last, 12.5f, s.secondary, 400), 3);
            if (service == Service.GALLERY) {
                List<String> stats = new ArrayList<>();
                Long items = sample.count("gallery.liveItems");
                Long pending = sample.count("gallery.pendingItems");
                Long albums = sample.count("gallery.albums");
                if (items != null) stats.add("已同步 " + count(items));
                if (pending != null) stats.add("待处理 " + count(pending));
                if (albums != null) stats.add("相册 " + count(albums));
                if (!stats.isEmpty()) add(row, s.text(TextUtils.join(" · ", stats), 13, s.subInk, 400), 4);
            }
            add(card, row, 14);
        }
        return card;
    }

    private TextView healthPill(Health health) {
        switch (health) {
            case OK: return s.pill("正常", GREEN);
            case SYNCING: return s.pill("同步中", BLUE);
            case WAITING: return s.pill("等待", AMBER);
            case ERROR: return s.pill("异常", RED);
            default: return s.pill(UNKNOWN, s.secondary);
        }
    }

    private View buildHeroCard() {
        int bg, glyphColor, titleColor, subColor;
        String headline, subtitle;
        Watermark wm;

        if (request != null) {
            bg = s.heroAmberBg; glyphColor = s.heroAmberGlyph;
            titleColor = s.heroAmberInk; subColor = s.heroAmberSub;
            headline = "连接中";
            subtitle = "正在请求只读状态…";
            wm = Watermark.CLOCK;
        } else if (sample.ready()) {
            boolean mDown = Boolean.FALSE.equals(sample.flag("services.micloudd.ok"));
            boolean cDown = Boolean.FALSE.equals(sample.flag("services.cloudpierd.ok"));
            if (paused()) {
                bg = s.heroAmberBg; glyphColor = s.heroAmberGlyph;
                titleColor = s.heroAmberInk; subColor = s.heroAmberSub;
                headline = "已暂停";
                subtitle = "紧急暂停已生效，当前保持只读";
                wm = Watermark.PAUSE;
            } else if (mDown || cDown) {
                bg = s.heroRedBg; glyphColor = s.heroRedGlyph;
                titleColor = s.heroRedInk; subColor = s.heroRedSub;
                headline = "服务离线";
                subtitle = "部分守护进程异常，轻点重试";
                wm = Watermark.ALERT;
            } else {
                bg = s.heroMintBg; glyphColor = s.heroMintGlyph;
                titleColor = s.heroMintInk; subColor = s.heroMintSub;
                headline = "工作中";
                subtitle = sample.unifiedCore() ? "一体化核心运行正常" : "云服务与网关运行正常";
                wm = Watermark.CHECK;
            }
        } else if (sample.state() == DashboardClient.State.OFFLINE) {
            bg = s.heroRedBg; glyphColor = s.heroRedGlyph;
            titleColor = s.heroRedInk; subColor = s.heroRedSub;
            headline = "服务离线";
            subtitle = "未检测到本机服务，轻点重试";
            wm = Watermark.ALERT;
        } else {
            bg = s.heroAmberBg; glyphColor = s.heroAmberGlyph;
            titleColor = s.heroAmberInk; subColor = s.heroAmberSub;
            headline = "待连接";
            switch (sample.state()) {
                case DENIED: subtitle = "未获 Root 授权，轻点重试"; break;
                case TIMEOUT: subtitle = "连接超时，轻点重试"; break;
                case INVALID: subtitle = "状态格式不兼容，轻点重试"; break;
                case UNAVAILABLE: subtitle = "服务暂不可用，轻点重试"; break;
                default: subtitle = "轻点此处连接并查看状态"; break;
            }
            wm = Watermark.CLOCK;
        }

        FrameLayout hero = new FrameLayout(this);
        hero.setBackground(s.rounded(bg, 18));
        hero.setMinimumHeight(dp(120));
        s.clipRounded(hero, 18);

        View watermarkView = s.watermark(wm, glyphColor);
        FrameLayout.LayoutParams wmLp = new FrameLayout.LayoutParams(dp(118), dp(118),
                Gravity.BOTTOM | Gravity.END);
        wmLp.rightMargin = -dp(12);
        wmLp.bottomMargin = -dp(24);
        hero.addView(watermarkView, wmLp);

        LinearLayout content = s.stack(false);
        content.setPadding(dp(20), dp(16), dp(88), dp(14));
        TextView head = s.text(headline, 21.5f, titleColor, 550);
        head.setAccessibilityHeading(true);
        add(content, head, 0);
        add(content, s.text(subtitle, 13.5f, subColor, 400), 4);
        String engine = !sample.ready() ? "m2od-core / micloudd"
                : sample.unifiedCore() ? "m2od-core" : "micloudd";
        String foot = sample.ready() && sampleTime != null
                ? providerLabel() + " · " + engine + " · " + sampleTime : providerLabel() + " · " + engine;
        add(content, s.text(foot, 12.5f, subColor, 450), 10);

        // Direct hero control pills so users don't have to hunt in Settings.
        LinearLayout actions = s.stack(true);
        int pillBg = s.dark ? 0x33ffffff : 0x18000000;
        if (runtimeLoaded && coreRunning) {
            actions.addView(ControlWidgets.pillButton(s, serviceBusy ? "处理中…" : "重启核心",
                    pillBg, titleColor, !serviceBusy, v -> manageCore(true)));
            LinearLayout.LayoutParams stopLp = new LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT);
            stopLp.setMarginStart(dp(8));
            actions.addView(ControlWidgets.pillButton(s, "停止", pillBg, titleColor, !serviceBusy,
                    v -> manageCore(false)), stopLp);
        } else if (runtimeLoaded) {
            actions.addView(ControlWidgets.pillButton(s, serviceBusy ? "启动中…" : "启动核心",
                    pillBg, titleColor, !serviceBusy, v -> manageCore(true)));
        } else {
            actions.addView(ControlWidgets.pillButton(s, "连接并刷新",
                    pillBg, titleColor, true, v -> { refresh(true); refreshRuntime(true); }));
        }
        add(content, actions, 12);
        hero.addView(content, new FrameLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));

        hero.setContentDescription(headline + "，" + subtitle);
        s.clickable(hero, 18, v -> { refresh(true); refreshRuntime(true); });
        return hero;
    }

    private View buildNetworkSwitchCard() {
        LinearLayout card = s.surface(18);
        card.setPadding(dp(18), dp(14), dp(18), dp(14));
        LinearLayout head = s.stack(true);
        fill(s.text("网络通道", 14.5f, s.ink, 600), head, 0);
        int active = !adminStatusOk ? -1 : netHasProxy ? 2 : isNetAccelerated() ? 1 : 0;
        String modeLabel = active == 2 ? "代理中" : active == 1 ? "DoH 加速" : active == 0 ? "系统直连" : "未连接";
        int modeColor = active == 2 ? GREEN : active == 1 ? BLUE : active == 0 ? AMBER : s.secondary;
        head.addView(s.pill(netQuickBusy ? "切换中…" : modeLabel, modeColor));
        add(card, head, 0);
        LinearLayout seg = ControlWidgets.segmented(this, s,
                new String[]{"直连", "DoH 加速", "独立代理"},
                active, adminStatusOk && !netQuickBusy && !proxyBusy, this::switchNetworkMode);
        add(card, seg, 10);
        String hint = active == 2
                ? "仅代理 OneDrive/微软流量（含缩略图），不占 VPN 槽位"
                : active == 1 ? "通过加密 DNS 与优选 IP 加速国内直连"
                : active == 0 ? "使用系统默认 DNS 直连（切到「独立代理」可大幅提速大视频）"
                : "连接核心后可一键切换网络通道";
        add(card, s.text(hint, 12f, s.secondary, 400), 8);
        return card;
    }

    private LinearLayout buildKpiCard(String label, String value, int valueColor, View.OnClickListener onClick) {
        LinearLayout box = s.surface(18);
        box.setPadding(dp(19), dp(14), dp(19), dp(14));
        add(box, s.text(label, 13.5f, s.secondary, 400), 0);
        add(box, s.number(value, 28, valueColor, 650), 6);
        s.clickable(box, 18, onClick);
        return box;
    }

    private void addInfoItem(LinearLayout parent, String title, String value, boolean first) {
        add(parent, s.text(title, 14.5f, s.ink, 500), first ? 0 : 11);
        add(parent, s.text(value, 13, s.secondary, 400), 2);
    }

    private void addQuotaItem(LinearLayout parent) {
        add(parent, s.text(providerLabel() + " 空间", 14.5f, s.ink, 500), 11);
        Double usedPct = sample.ratio("quota.percentUsed");
        View bar = s.new QuotaBar(usedPct == null ? 0 : previousPercent, usedPct == null ? 0 : usedPct);
        previousPercent = usedPct == null ? 0 : usedPct;
        LinearLayout.LayoutParams barLp = new LinearLayout.LayoutParams(MATCH_PARENT, dp(5));
        barLp.topMargin = dp(6);
        parent.addView(bar, barLp);

        Long used = sample.count("quota.usedBytes");
        Long total = sample.count("quota.totalBytes");
        String caption;
        if (used != null && total != null) {
            caption = "已用 " + sizeCompact(used) + " / " + sizeCompact(total)
                    + (usedPct != null ? "（" + percentLabel(usedPct) + "）" : "");
        } else {
            caption = UNKNOWN + " / " + UNKNOWN;
        }
        add(parent, s.text(caption, 12.5f, s.secondary, 400), 4);
    }

    // ==================== TAB 2: 应用 ====================

    private View buildAppsTab() {
        LinearLayout container = s.stack(false);

        LinearLayout header = s.stack(false);
        header.setPadding(dp(12), dp(28), dp(12), dp(10));
        TextView title = s.text("应用", 31, s.ink, 400);
        title.setAccessibilityHeading(true);
        LinearLayout.LayoutParams titleLp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
        titleLp.setMarginStart(dp(16));
        titleLp.bottomMargin = dp(14);
        header.addView(title, titleLp);

        // Soft capsule search bar matching Rain.
        LinearLayout searchBox = s.stack(true);
        searchBox.setBackground(s.rounded(s.searchBg, 22));
        searchBox.setMinimumHeight(dp(44));
        searchBox.setPadding(dp(14), 0, dp(10), 0);
        searchBox.addView(s.icon(SEARCH, s.secondary), dp(18), dp(18));

        searchInput = new EditText(this);
        searchInput.setBackground(null);
        searchInput.setSingleLine(true);
        searchInput.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15);
        searchInput.setTextColor(s.ink);
        searchInput.setHintTextColor(s.secondary);
        searchInput.setHint("搜索应用名或包名");
        searchInput.setImeOptions(EditorInfo.IME_ACTION_SEARCH);
        searchInput.setIncludeFontPadding(false);
        searchInput.setPadding(dp(9), dp(8), dp(6), dp(8));
        if (!searchQuery.isEmpty()) searchInput.setText(searchQuery);
        LinearLayout.LayoutParams inputLp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        searchBox.addView(searchInput, inputLp);

        FrameLayout clearWrap = new FrameLayout(this);
        clearWrap.addView(s.icon(CLEAR, s.secondary), new FrameLayout.LayoutParams(dp(17), dp(17), Gravity.CENTER));
        clearWrap.setVisibility(searchQuery.isEmpty() ? View.GONE : View.VISIBLE);
        clearWrap.setContentDescription("清除搜索");
        clearWrap.setOnClickListener(v -> searchInput.setText(""));
        clearBtn = clearWrap;
        searchBox.addView(clearWrap, dp(30), dp(30));

        searchInput.addTextChangedListener(new TextWatcher() {
            @Override public void beforeTextChanged(CharSequence cs, int st, int c, int a) {}
            @Override public void onTextChanged(CharSequence cs, int st, int b, int c) {}
            @Override public void afterTextChanged(Editable e) {
                searchQuery = e == null ? "" : e.toString();
                if (clearBtn != null) clearBtn.setVisibility(searchQuery.isEmpty() ? View.GONE : View.VISIBLE);
                populateAppsList();
            }
        });
        header.addView(searchBox, new LinearLayout.LayoutParams(MATCH_PARENT, dp(44)));
        container.addView(header, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));

        ScrollView scroll = makeScroll();
        currentScroll = scroll;
        appListContainer = s.stack(false);
        appListContainer.setPadding(dp(12), dp(2), dp(12), dp(16));
        scroll.addView(appListContainer, new FrameLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
        container.addView(scroll, new LinearLayout.LayoutParams(MATCH_PARENT, 0, 1f));

        populateAppsList();
        return container;
    }

    private void populateAppsList() {
        if (appListContainer == null) return;
        appListContainer.removeAllViews();
        String q = searchQuery.trim().toLowerCase(Locale.ROOT);
        List<AppEntry> supported = new ArrayList<>();
        List<AppEntry> excluded = new ArrayList<>();
        for (AppEntry entry : apps) {
            if (!q.isEmpty()) {
                boolean match = entry.name.toLowerCase(Locale.ROOT).contains(q)
                        || entry.pkg.toLowerCase(Locale.ROOT).contains(q)
                        || entry.role.toLowerCase(Locale.ROOT).contains(q);
                if (!match) continue;
            }
            if (entry.excluded) excluded.add(entry);
            else supported.add(entry);
        }

        if (supported.isEmpty() && excluded.isEmpty()) {
            LinearLayout empty = s.surface(18);
            empty.setPadding(dp(20), dp(26), dp(20), dp(26));
            empty.setGravity(Gravity.CENTER);
            TextView msg = s.text("未找到匹配的应用", 14.5f, s.secondary, 400);
            msg.setGravity(Gravity.CENTER);
            empty.addView(msg, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
            add(appListContainer, empty, 2);
            return;
        }

        boolean first = true;
        for (AppEntry entry : supported) {
            add(appListContainer, buildAppCard(entry), first ? 2 : 12);
            first = false;
        }
        if (!excluded.isEmpty()) {
            TextView section = s.text("安全红线 · 永不接管", 12.5f, s.secondary, 500);
            section.setPadding(dp(10), 0, 0, 0);
            add(appListContainer, section, first ? 4 : 18);
            for (AppEntry entry : excluded) {
                add(appListContainer, buildAppCard(entry), 8);
            }
        }
    }

    private View buildAppCard(AppEntry entry) {
        LinearLayout card = s.surface(18);
        card.setOrientation(LinearLayout.HORIZONTAL);
        card.setGravity(Gravity.CENTER_VERTICAL);
        card.setPadding(dp(16), dp(14), dp(16), dp(14));

        // Real system app icon or clean circular vector fallback.
        View iconView;
        if (entry.icon != null) {
            ImageView img = new ImageView(this);
            img.setImageDrawable(entry.icon);
            img.setScaleType(ImageView.ScaleType.FIT_CENTER);
            s.clipOval(img);
            iconView = img;
        } else {
            FrameLayout badge = new FrameLayout(this);
            badge.setBackground(s.rounded(entry.badgeColor, 21));
            badge.addView(s.icon(entry.fallbackGlyph, 0xffffffff),
                    new FrameLayout.LayoutParams(dp(22), dp(22), Gravity.CENTER));
            iconView = badge;
        }
        card.addView(iconView, dp(42), dp(42));

        LinearLayout textCol = s.stack(false);
        TextView name = s.text(entry.name, 16, s.ink, 500);
        name.setMaxLines(1);
        name.setEllipsize(TextUtils.TruncateAt.END);
        add(textCol, name, 0);

        TextView pkg = s.text(entry.pkg, 12.5f, s.secondary, 400);
        pkg.setMaxLines(1);
        pkg.setEllipsize(TextUtils.TruncateAt.END);
        add(textCol, pkg, 3);

        String status;
        int statusColor;
        if (entry.excluded) {
            status = "安全红线 · 永不接管" + (entry.installed && entry.versionName != null ? " · v" + entry.versionName : "");
            statusColor = s.onTint(RED);
        } else if (entry.installed) {
            status = "已安装 · 接管中" + (entry.versionName != null ? " · v" + entry.versionName : "");
            statusColor = s.secondary;
        } else {
            status = "未安装 · 已声明作用域";
            statusColor = s.secondary;
        }
        TextView statusView = s.text(status, 12.5f, statusColor, 400);
        statusView.setMaxLines(1);
        statusView.setEllipsize(TextUtils.TruncateAt.END);
        add(textCol, statusView, 3);

        LinearLayout.LayoutParams midLp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        midLp.setMarginStart(dp(13));
        midLp.setMarginEnd(dp(10));
        card.addView(textCol, midLp);

        boolean active = !entry.excluded && entry.installed;
        PillSwitch sw = s.new PillSwitch(active);
        if (entry.excluded) sw.setMuted(true);
        sw.setContentDescription(entry.name + (entry.excluded ? "，安全红线已排除" : active ? "，已声明接管" : "，未安装"));
        sw.setOnClickListener(v -> showAppSheet(entry));
        card.addView(sw, new LinearLayout.LayoutParams(dp(50), dp(28)));

        s.clickable(card, 18, v -> showAppSheet(entry));
        return card;
    }

    // ==================== TAB 3: 设置 ====================

    private View buildSettingsTab() {
        ScrollView scroll = makeScroll();
        currentScroll = scroll;
        LinearLayout body = makeBody();
        scroll.addView(body, new FrameLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));

        addPageTitle(body, "设置", 31, 16);

        // Compact single-line health strip (replaces the tall duplicate overview panel).
        add(body, buildCompactHealthStrip(), 0);

        // 1-2-3 onboarding checklist: shown ONLY when core is not running OR cloud storage is not configured.
        if (!runtimeLoaded || !coreRunning || !cloudConfigured()) {
            add(body, buildOnboardingCard(), 12);
        }

        // Card 1: 核心与同步开关（全部直改 Switch，无需进弹窗）
        LinearLayout core = s.surface(18);
        addCardTitle(core, "核心与同步");

        String coreSub = !runtimeLoaded ? "点击右侧启动或安装本地核心"
                : coreRunning ? (adminStatusOk ? "运行中" + (coreVersion != null ? " · " + coreVersion : "") + " · 点行更新/重启" : "管理接口无响应 · 点行重启")
                : coreBinPresent ? "已停止 · 拨开开关立即启动" : "未安装 · 拨开开关一键部署";
        addToggleRow(core, "核心服务", coreSub, runtimeLoaded && coreRunning, !serviceBusy,
                () -> manageCore(!(runtimeLoaded && coreRunning)),
                v -> showCoreActionSheet());

        String storePillText;
        int storePillColor;
        String storeSub;
        if (adminStatusOk && cloudConfigured()) {
            if ("webdav".equals(coreProvider)) {
                storePillText = "WebDAV";
                storePillColor = GREEN;
                storeSub = "已配置 WebDAV 网盘 · 点此切换或修改";
            } else {
                storePillText = "OneDrive";
                storePillColor = authExpiredNoRefresh() ? RED : GREEN;
                storeSub = oneDriveTtlSubtitle();
            }
        } else if (adminStatusOk) {
            storePillText = "未连接";
            storePillColor = s.secondary;
            storeSub = "连接 OneDrive（推荐设备码）或 WebDAV 网盘";
        } else {
            storePillText = "未检测";
            storePillColor = s.secondary;
            storeSub = "支持微软设备码登录、PKCE、rclone 与 WebDAV";
        }
        addSettingsPillRow(core, "云端存储账号", storeSub, storePillText, storePillColor,
                v -> presentSheet(SetupDialogs.showOAuthDialog(
                        this, s, worker, bottomInset, coreProvider, configRegion,
                        webdavHasPassword, this::onAdminConfigChanged)), false);

        String proxySub = !runtimeLoaded ? "点行管理或从 Clash / FlClash 导入"
                : !proxyInstalled ? "未安装 mihomo · 点行查看导入说明"
                : proxyRunning ? "无 TUN 防套娃" + (proxyNodes > 0 ? " · " + proxyNodes + " 节点" : "") + " · 点行重新导入"
                : (proxyDisabled ? "已暂停" : "已停止") + (proxyNodes > 0 ? " · " + proxyNodes + " 节点就绪" : "");
        addToggleRow(core, "独立代理（OneDrive）", proxySub,
                runtimeLoaded && proxyInstalled && proxyRunning,
                runtimeLoaded && proxyInstalled && !proxyBusy && !netQuickBusy,
                () -> toggleProxyInline(!(runtimeLoaded && proxyInstalled && proxyRunning)),
                v -> showProxySheet());

        String editSub = !adminStatusOk ? "连接核心后可切换（重命名/移动/建相册同步云端账本）"
                : galleryOwnerEdits ? "已允许重命名、移动、复制与建/改相册（仅改账本不删原文件）"
                : "仅同步上传与回收站；开启后允许重命名/移动/建相册";
        addToggleRow(core, "相册编辑同步（OwnerEdits）", editSub,
                adminStatusOk && galleryOwnerEdits, adminStatusOk && !galleryOptBusy,
                () -> toggleOwnerEdits(!galleryOwnerEdits), null);

        addAutoRefreshRow(core);
        add(body, core, 12);

        // Card 2: 传输与缓存调优（一键 Chip 热更新，即时生效）
        LinearLayout tune = s.surface(18);
        addCardTitle(tune, "传输与缓存调优");
        addChipSettingRow(tune, "上传分块", "大网络波动选小块，稳定高速代理可选 5M / 10M",
                new String[]{"1.25M", "2.5M", "5M", "10M"}, chunkIndex(netChunkBytes),
                adminStatusOk && !netQuickBusy, idx -> {
                    long[] vals = {1310720L, 2621440L, 5242880L, 10485760L};
                    applyNetDialQuick(vals[idx], -1, -1L, null, false, "上传分块已切换为 " + new String[]{"1.25M", "2.5M", "5M", "10M"}[idx]);
                });
        addChipSettingRow(tune, "下载并发", "大视频并行 TCP 分片数（代理下推荐 4–8）",
                new String[]{"1", "2", "4", "8"}, concIndex(netConcurrency),
                adminStatusOk && !netQuickBusy, idx -> {
                    int[] vals = {1, 2, 4, 8};
                    applyNetDialQuick(-1L, vals[idx], -1L, null, false, "下载并发已切换为 " + vals[idx]);
                });
        long curMaxB = effectiveCacheMaxBytes();
        String cacheHint = adminStatusOk && cacheBytes >= 0
                ? "当前占用 " + sizeCompact(cacheBytes) + (cacheHitRatio >= 0 ? " · 命中率 " + percentLabel(cacheHitRatio * 100d) : "")
                : "缩略图与最近视频二次打开秒开";
        addChipSettingRow(tune, "媒体缓存上限", cacheHint,
                new String[]{"关", "100M", "200M", "500M"}, cacheIndex(curMaxB),
                adminStatusOk && !netQuickBusy, idx -> {
                    long[] vals = {0L, 100L << 20, 200L << 20, 500L << 20};
                    applyNetDialQuick(-1L, -1, vals[idx], null, false,
                            vals[idx] == 0L ? "已关闭媒体缓存" : "缓存上限已设为 " + new String[]{"关", "100M", "200M", "500M"}[idx]);
                });
        addSettingsRow(tune, cacheBusy ? "正在清空缓存…" : "立即清空本地缓存", "不删除手机相册或云端任何原文件",
                v -> clearCache(), false);
        add(body, tune, 12);

        // Card 3: 代理与诊断（扁平一级入口）
        LinearLayout g1 = s.surface(18);
        addCardTitle(g1, "代理与高级网络");
        addSettingsRow(g1, "从其他代理软件导入", "盲提取 ClashMeta / FlClash / YAML 自动优化",
                v -> showProxyImportSheet(), false);
        addSettingsRow(g1, "网络优选与测速", "自定义 DoH、代理地址与单节点延迟探测",
                v -> presentSheet(SetupDialogs.showNetProbeDialog(
                        this, s, worker, bottomInset, this::onAdminConfigChanged)), false);
        addSettingsRow(g1, "备份策略与空间", "查看同步模式、暂停状态与云端容量",
                v -> showSyncSheet(), false);
        addSettingsRow(g1, "健康检查与告警", "查看授权到期时间、缓存状态与异常提醒",
                v -> showAlertsSheet(), false);
        add(body, g1, 12);

        // Card 3: 排查与帮助
        LinearLayout g2 = s.surface(18);
        addCardTitle(g2, "排查与帮助");
        addSettingsRow(g2, "问题排查报告", "查看脱敏状态数据，不包含账号和密码",
                v -> showDiagnosticsSheet(), false);
        addSettingsRow(g2, "复制脱敏摘要", "一键复制用于反馈问题（不含隐私信息）",
                v -> copySummary(), false);
        addSettingsRow(g2, "使用说明", "查看首次配置步骤与恢复方法",
                v -> showUsageSheet(), false);
        addSettingsRow(g2, "打开 LSPosed 作用域", "在框架中查看或调整勾选应用",
                v -> openScope(), false);
        add(body, g2, 12);

        // Card 4: 关于
        LinearLayout g3 = s.surface(18);
        addSettingsRow(g3, "关于", "版本 v" + version + " · MiCloud2OneDrive",
                v -> showAboutSheet(), true);
        add(body, g3, 12);

        return scroll;
    }

    private View buildRuntimeSummaryCard() {
        LinearLayout card = s.surface(18);
        card.setPadding(dp(20), dp(16), dp(18), dp(14));

        LinearLayout header = s.stack(true);
        TextView heading = s.text("运行总览", 17, s.ink, 600);
        heading.setAccessibilityHeading(true);
        fill(heading, header, 0);
        String hint;
        if (runtimeLoading) {
            hint = "刷新中…";
        } else if (runtimeLoaded && runtimeSampleTime != null) {
            hint = runtimeSampleTime + " · 点按刷新";
        } else if (runtimeDenied) {
            hint = "未授权 · 点按重试";
        } else if (runtimeTimedOut) {
            hint = "已超时 · 点按重试";
        } else {
            hint = "点按检测";
        }
        header.addView(s.text(hint, 12.5f, s.secondary, 450));
        card.addView(header, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));

        // 1. 核心服务
        String cDetail, cPill;
        int cColor;
        if (runtimeLoading && !runtimeLoaded) {
            cDetail = "正在读取运行状态…"; cPill = "未连接"; cColor = s.secondary;
        } else if (!runtimeLoaded) {
            cDetail = runtimeDenied ? "未获 Root 授权，轻点重试"
                    : runtimeTimedOut ? "读取超时，轻点重试"
                    : "轻点此处检测服务、存储与网络状态";
            cPill = "未连接"; cColor = s.secondary;
        } else if (coreRunning && adminStatusOk) {
            cDetail = coreVersion != null ? "运行中 · " + coreVersion : "运行中";
            cPill = "正常"; cColor = GREEN;
        } else if (coreRunning) {
            cDetail = coreKeyPresent ? "运行中 · 管理接口无响应" : "运行中 · 缺少本机密钥";
            cPill = "异常"; cColor = RED;
        } else if (coreBinPresent) {
            cDetail = "已停止";
            cPill = "未开启"; cColor = AMBER;
        } else {
            cDetail = "未安装";
            cPill = "未开启"; cColor = AMBER;
        }
        addSummaryRow(card, "核心服务", cDetail, cPill, cColor, 12);

        // 2. 开机自启
        String aDetail, aPill;
        int aColor;
        if (!runtimeLoaded) {
            aDetail = "待检测"; aPill = "未连接"; aColor = s.secondary;
        } else if (coreAutostart) {
            aDetail = "已开启"; aPill = "正常"; aColor = GREEN;
        } else {
            aDetail = "已关闭"; aPill = "未开启"; aColor = AMBER;
        }
        addSummaryRow(card, "开机自启", aDetail, aPill, aColor, 8);

        // 3. 云端存储
        String sDetail, sPill;
        int sColor;
        if (!adminStatusOk) {
            sDetail = "待连接"; sPill = "未连接"; sColor = s.secondary;
        } else if ("webdav".equals(coreProvider) && webdavConfigured) {
            sDetail = "WebDAV · 已配置"; sPill = "正常"; sColor = GREEN;
        } else if ("onedrive".equals(coreProvider) && authConfigured) {
            long remMs = remainingAuthMs();
            if (authTtlMs >= 0) {
                if (remMs == 0) {
                    if (authHasRefresh) {
                        sDetail = "OneDrive · 自动续期"; sPill = "正常"; sColor = GREEN;
                    } else {
                        sDetail = "OneDrive · 已过期"; sPill = "异常"; sColor = RED;
                    }
                } else {
                    long remMin = Math.max(1L, (remMs + 59999L) / 60000L);
                    sDetail = "OneDrive · " + formatRemainingMinutes(remMin);
                    if (remMin < 5 && !authHasRefresh) {
                        sPill = "即将过期"; sColor = AMBER;
                    } else {
                        sPill = "正常"; sColor = GREEN;
                    }
                }
            } else {
                sDetail = "OneDrive · 已连接"; sPill = "正常"; sColor = GREEN;
            }
        } else {
            sDetail = "未连接"; sPill = "未连接"; sColor = s.secondary;
        }
        addSummaryRow(card, "云端存储", sDetail, sPill, sColor, 8);

        // 4. 网络加速
        String nDetail, nPill;
        int nColor;
        if (!adminStatusOk) {
            nDetail = "待检测"; nPill = "未连接"; nColor = s.secondary;
        } else if (netHasProxy) {
            nDetail = "代理已启用" + (netConcurrency > 0 ? " · " + netConcurrency + " 并发" : "");
            nPill = "正常"; nColor = GREEN;
        } else if (isNetAccelerated()) {
            nDetail = netSummaryValue();
            nPill = "正常"; nColor = GREEN;
        } else {
            nDetail = "系统直连" + (netConcurrency > 0 ? " · " + netConcurrency + " 并发" : "");
            nPill = "未开启"; nColor = AMBER;
        }
        addSummaryRow(card, "网络加速", nDetail, nPill, nColor, 8);
        if (runtimeLoaded && proxyInstalled) {
            String pDetail = proxyRunning
                    ? "运行中 · 无 TUN" + (proxyNodes > 0 ? " · " + proxyNodes + " 节点" : "")
                    : (proxyDisabled ? "已暂停" : "已停止");
            addSummaryRow(card, "独立代理", pDetail, proxyRunning ? "正常" : "未开启",
                    proxyRunning ? GREEN : AMBER, 8);
        }
        if (hasGalleryStatus()) {
            boolean ready = "steady".equals(galleryEffectiveMode) && galleryReason == null;
            addSummaryRow(card, "相册同步", gallerySummary(), ready ? "已就绪" :
                    galleryReason != null ? "未就绪" : "待确认", ready ? GREEN : s.secondary, 8);
        }

        s.clickable(card, 18, v -> refreshRuntime(true));
        return card;
    }

    private void addSummaryRow(LinearLayout parent, String label, String detail,
                               String pillText, int pillColor, int topDp) {
        LinearLayout row = s.stack(true);
        LinearLayout left = s.stack(false);
        left.addView(s.text(label, 12.5f, s.secondary, 450));
        TextView val = s.text(detail, 14.5f, s.ink, 500);
        val.setSingleLine(false);
        LinearLayout.LayoutParams valLp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
        valLp.topMargin = dp(2);
        left.addView(val, valLp);
        fill(left, row, 0);
        TextView pill = s.pill(pillText, pillColor);
        pill.setMinWidth(dp(58));
        LinearLayout.LayoutParams pillLp = new LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT);
        pillLp.setMarginStart(dp(10));
        row.addView(pill, pillLp);
        add(parent, row, topDp);
    }

    private View buildOnboardingCard() {
        LinearLayout card = s.surface(18);
        addCardTitle(card, "快速开始 · 3 步完成配置");
        boolean step1Done = runtimeLoaded && coreRunning && adminStatusOk;
        boolean step2Done = adminStatusOk && cloudConfigured();
        boolean step3Done = adminStatusOk && (netHasProxy || isNetAccelerated());

        addOnboardingStep(card, 1, step1Done, "安装并启动核心服务",
                step1Done ? "核心服务已就绪并运行中" : "首次使用需部署本地服务并开启自启",
                v -> showCoreActionSheet());
        addOnboardingStep(card, 2, step2Done, "连接 OneDrive 或 WebDAV",
                step2Done ? "已连接 " + providerLabel() : "推荐使用微软设备码登录，避免回调报错",
                v -> presentSheet(SetupDialogs.showOAuthDialog(
                        this, s, worker, bottomInset, coreProvider, configRegion,
                        webdavHasPassword, this::onAdminConfigChanged)));
        addOnboardingStep(card, 3, step3Done, "一键测速优选网络",
                step3Done ? "已启用加速配置：" + netSummaryValue() : "自动选择国内更快的 DNS 与连接线路",
                v -> presentSheet(SetupDialogs.showNetProbeDialog(
                        this, s, worker, bottomInset, this::onAdminConfigChanged)));
        return card;
    }

    private void addOnboardingStep(LinearLayout card, int number, boolean done,
                                   String title, String subtitle, View.OnClickListener onClick) {
        LinearLayout row = s.stack(true);
        row.setPadding(dp(20), dp(12), dp(16), dp(13));
        TextView badge = s.text(done ? "✓" : String.valueOf(number), 13.5f,
                done ? s.onTint(GREEN) : s.onTint(BLUE), 700);
        badge.setGravity(Gravity.CENTER);
        badge.setBackground(s.rounded(s.tint(done ? GREEN : BLUE), 14));
        row.addView(badge, dp(26), dp(26));

        LinearLayout textCol = s.stack(false);
        add(textCol, s.text(title, 15, done ? s.secondary : s.ink, 500), 0);
        add(textCol, s.text(subtitle, 12.5f, s.secondary, 400), 2);
        fill(textCol, row, 12);
        row.addView(s.icon(ARROW, s.secondary), dp(18), dp(18));
        s.clickable(row, 18, onClick);
        card.addView(row, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
    }

    private View buildCompactHealthStrip() {
        LinearLayout bar = s.surface(16);
        bar.setOrientation(LinearLayout.HORIZONTAL);
        bar.setGravity(Gravity.CENTER_VERTICAL);
        bar.setPadding(dp(16), dp(11), dp(12), dp(11));
        View dot = new View(this);
        int dotColor = !runtimeLoaded ? s.secondary : (coreRunning && adminStatusOk) ? GREEN : coreRunning ? RED : AMBER;
        dot.setBackground(s.rounded(dotColor, 99));
        bar.addView(dot, new LinearLayout.LayoutParams(dp(8), dp(8)));
        String statusText;
        if (runtimeLoading) statusText = "正在刷新运行状态…";
        else if (!runtimeLoaded) statusText = runtimeDenied ? "未获 Root 授权" : "轻点刷新连接核心服务";
        else {
            String authTag = adminStatusOk && cloudConfigured()
                    ? ("webdav".equals(coreProvider) ? "WebDAV" : "OneDrive") : "未绑定网盘";
            statusText = (coreRunning && adminStatusOk ? "运行中" : coreRunning ? "接口异常" : "已停止")
                    + " · " + authTag + (runtimeSampleTime != null ? " · " + runtimeSampleTime : "");
        }
        TextView tv = s.text(statusText, 13, s.ink, 500);
        tv.setMaxLines(1);
        LinearLayout.LayoutParams tvLp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        tvLp.setMarginStart(dp(10));
        bar.addView(tv, tvLp);
        bar.addView(ControlWidgets.pillButton(s, runtimeLoading ? "刷新中" : "刷新",
                s.trackBg, s.ink, !runtimeLoading, v -> refreshRuntime(true)));
        s.clickable(bar, 16, v -> refreshRuntime(true));
        return bar;
    }

    private void addToggleRow(LinearLayout card, String title, String subtitle,
                              boolean checked, boolean enabled, Runnable onToggle,
                              View.OnClickListener onRowClick) {
        LinearLayout row = s.stack(true);
        row.setPadding(dp(20), dp(13), dp(18), dp(13));
        LinearLayout textCol = s.stack(false);
        add(textCol, s.text(title, 15.5f, s.ink, 500), 0);
        TextView sub = s.text(subtitle, 12.5f, s.secondary, 400);
        sub.setSingleLine(false);
        sub.setMaxLines(2);
        add(textCol, sub, 3);
        fill(textCol, row, 0);
        PillSwitch sw = s.new PillSwitch(checked);
        sw.setContentDescription(title);
        sw.setMuted(!enabled);
        sw.setOnClickListener(v -> {
            if (!enabled) {
                sw.setChecked(checked, false);
                return;
            }
            sw.setChecked(!checked, true);
            onToggle.run();
        });
        LinearLayout.LayoutParams swLp = new LinearLayout.LayoutParams(dp(50), dp(28));
        swLp.setMarginStart(dp(10));
        row.addView(sw, swLp);
        if (onRowClick != null) {
            s.clickable(row, 18, onRowClick);
        } else {
            s.clickable(row, 18, v -> { if (enabled) onToggle.run(); });
        }
        card.addView(row, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
    }

    private void addChipSettingRow(LinearLayout card, String title, String hint,
                                   String[] labels, int activeIdx, boolean enabled,
                                   ControlWidgets.IntPick onPick) {
        LinearLayout block = s.stack(false);
        block.setPadding(dp(20), dp(12), dp(18), dp(12));
        add(block, s.text(title, 15, s.ink, 500), 0);
        add(block, s.text(hint, 12, s.secondary, 400), 2);
        add(block, ControlWidgets.chips(this, s, labels, activeIdx, enabled, onPick), 9);
        card.addView(block, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
    }

    private static int chunkIndex(long bytes) {
        if (bytes <= 0) return -1;
        if (bytes <= 1600000L) return 0;
        if (bytes <= 3200000L) return 1;
        if (bytes <= 7000000L) return 2;
        return 3;
    }

    private static int concIndex(int c) {
        if (c <= 0) return -1;
        if (c == 1) return 0;
        if (c == 2) return 1;
        if (c <= 4) return 2;
        return 3;
    }

    private static int cacheIndex(long maxB) {
        if (maxB < 0) return -1;
        if (maxB == 0L) return 0;
        if (maxB <= (128L << 20)) return 1;
        if (maxB <= (256L << 20)) return 2;
        return 3;
    }

    private void switchNetworkMode(int mode) {
        if (!adminStatusOk || netQuickBusy || proxyBusy) return;
        if (mode == 0) {
            applyNetDialQuick(-1L, -1, -1L, "system", true, "已切为系统直连");
        } else if (mode == 1) {
            netQuickBusy = true;
            renderPage(false);
            toast("正在优选 DoH 加速节点…");
            worker.execute(() -> {
                CoreServiceManager.adminRequest("POST", "/local/admin/netdial",
                        "{\"chunkBytes\":" + (netChunkBytes > 0 ? netChunkBytes : 5242880L)
                                + ",\"dohPreset\":\"alidns\",\"clearProxy\":true}");
                CoreServiceManager.Result opt = CoreServiceManager.adminRequest("POST", "/local/admin/netprobe/optimize",
                        "{\"dohPreset\":\"auto\",\"apply\":true}");
                final boolean ok = opt.ok;
                ui.post(() -> {
                    netQuickBusy = false;
                    if (!started || isFinishing() || isDestroyed()) return;
                    toast(ok ? "已启用 DoH 直连加速" : "已切至直连（优选未完成，请稍后测速）");
                    refreshRuntime(true);
                });
            });
        } else {
            if (!proxyInstalled) {
                showProxyImportSheet();
                return;
            }
            toggleProxyInline(true);
        }
    }

    private void toggleProxyInline(boolean enable) {
        if (proxyBusy || netQuickBusy) return;
        proxyBusy = true;
        renderPage(false);
        toast(enable ? "正在启动独立代理并切换通道…" : "正在停止独立代理并切回直连…");
        worker.execute(() -> {
            CoreServiceManager.Result pr = CoreServiceManager.controlProxy(enable ? "start" : "stop");
            boolean ok = pr.ok;
            if (enable && ok) {
                try { Thread.sleep(1500L); } catch (InterruptedException ignored) { Thread.currentThread().interrupt(); }
                String body = "{\"chunkBytes\":" + (netChunkBytes > 0 ? netChunkBytes : 5242880L)
                        + ",\"downloadConcurrency\":8,\"dohPreset\":\"system\",\"proxyUrl\":\""
                        + CoreServiceManager.PROXY_LOOPBACK_URL + "\"}";
                ok = CoreServiceManager.adminRequest("POST", "/local/admin/netdial", body).ok;
            } else if (!enable) {
                String body = "{\"chunkBytes\":" + (netChunkBytes > 0 ? netChunkBytes : 5242880L)
                        + ",\"dohPreset\":\"system\",\"clearProxy\":true}";
                ok = CoreServiceManager.adminRequest("POST", "/local/admin/netdial", body).ok;
            }
            final boolean fOk = ok;
            ui.post(() -> {
                proxyBusy = false;
                if (!started || isFinishing() || isDestroyed()) return;
                toast(fOk ? (enable ? "已启用独立代理（无 TUN · 防套娃）" : "已停用独立代理并切回直连")
                        : "切换未完全成功，请检查代理节点或核心状态");
                refreshRuntime(true);
            });
        });
    }

    private void toggleOwnerEdits(boolean enable) {
        if (!adminStatusOk || galleryOptBusy) return;
        galleryOptBusy = true;
        renderPage(false);
        worker.execute(() -> {
            CoreServiceManager.Result res = CoreServiceManager.adminRequest(
                    "POST", "/local/admin/gallery/options",
                    "{\"ownerEdits\":" + (enable ? "true" : "false") + "}");
            boolean ok = res.ok && res.http != null;
            if (ok) {
                try {
                    SetupDialogs.decodeAdminResponse(res.http);
                } catch (JSONException | IllegalArgumentException ignored) {
                    ok = false;
                }
            }
            final boolean fOk = ok;
            ui.post(() -> {
                galleryOptBusy = false;
                if (!started || isFinishing() || isDestroyed()) return;
                toast(fOk ? (enable ? "已允许重命名 / 移动 / 建相册同步（即时生效）" : "已关闭相册编辑同步（保留上传与回收站）")
                        : "更新相册编辑开关失败");
                refreshRuntime(true);
            });
        });
    }

    private void applyNetDialQuick(long chunkBytes, int concurrency, long cacheMax,
                                   String dohPreset, boolean clearProxy, String okMsg) {
        if (!adminStatusOk || netQuickBusy) return;
        netQuickBusy = true;
        renderPage(false);
        long useChunk = chunkBytes > 0 ? chunkBytes : (netChunkBytes > 0 ? netChunkBytes : 5242880L);
        StringBuilder sb = new StringBuilder();
        sb.append("{\"chunkBytes\":").append(useChunk);
        if (concurrency > 0) sb.append(",\"downloadConcurrency\":").append(concurrency);
        if (cacheMax >= 0) sb.append(",\"cacheMaxBytes\":").append(cacheMax);
        if (dohPreset != null) sb.append(",\"dohPreset\":\"").append(dohPreset).append("\"");
        if (clearProxy) sb.append(",\"clearProxy\":true");
        sb.append('}');
        final String payload = sb.toString();
        worker.execute(() -> {
            CoreServiceManager.Result res = CoreServiceManager.adminRequest("POST", "/local/admin/netdial", payload);
            boolean ok = res.ok && res.http != null;
            if (ok) {
                try { SetupDialogs.decodeAdminResponse(res.http); }
                catch (JSONException | IllegalArgumentException ignored) { ok = false; }
            }
            final boolean fOk = ok;
            ui.post(() -> {
                netQuickBusy = false;
                if (!started || isFinishing() || isDestroyed()) return;
                toast(fOk ? okMsg : "设置更新失败，请重试");
                refreshRuntime(true);
            });
        });
    }

    private void addCardTitle(LinearLayout card, String title) {
        TextView heading = s.text(title, 15.5f, s.ink, 600);
        heading.setAccessibilityHeading(true);
        heading.setPadding(dp(20), dp(16), dp(16), dp(4));
        add(card, heading, 0);
    }

    private void refreshRuntime(boolean manual) {
        if (!started) return;
        if (runtimeLoading) {
            runtimeQueued = true;
            runtimeQueuedManual |= manual;
            return;
        }
        if (!manual && !prefs.getBoolean(AUTO_CONNECT_GRANTED, false)) return;
        runtimeLoading = true;
        final int current = ++runtimeGen;
        if (manual && tab == 2) renderPage(false);
        statusWorker.execute(() -> {
            CoreServiceManager.Result flags = CoreServiceManager.inspectRuntime();
            boolean gotFlags = flags.ok && flags.body != null && flags.body.contains("CORE_BIN=");
            boolean bin = false, run = false, auto = false, key = false;
            boolean pInst = false, pRun = false, pDis = false;
            int pNodes = 0;
            boolean statusOk = false;
            JSONObject statusData = null;
            if (gotFlags) {
                bin = CoreServiceManager.parseFlag(flags.body, "CORE_BIN");
                run = CoreServiceManager.parseFlag(flags.body, "RUNNING");
                auto = CoreServiceManager.parseFlag(flags.body, "AUTOSTART");
                key = CoreServiceManager.parseFlag(flags.body, "KEY");
                pInst = CoreServiceManager.parseFlag(flags.body, "PROXY_INSTALLED");
                pRun = CoreServiceManager.parseFlag(flags.body, "PROXY_RUNNING");
                pDis = CoreServiceManager.parseFlag(flags.body, "PROXY_DISABLED");
                pNodes = CoreServiceManager.parseIntFlag(flags.body, "PROXY_NODES", 0);
                if (run && key) {
                    CoreServiceManager.Result res = CoreServiceManager.adminRequest("GET", "/local/admin/status", null);
                    if (res.ok && res.http != null) {
                        try {
                            statusData = SetupDialogs.decodeAdminResponse(res.http);
                            statusOk = true;
                        } catch (JSONException | IllegalArgumentException ignored) {
                            statusOk = false;
                        }
                    }
                }
            }
            final boolean fGotFlags = gotFlags, fBin = bin, fRun = run, fAuto = auto, fKey = key;
            final boolean fPInst = pInst, fPRun = pRun, fPDis = pDis;
            final int fPNodes = pNodes;
            final boolean fStatusOk = statusOk;
            final JSONObject fData = statusData;
            final boolean fTimeout = flags.exitCode == CoreServiceManager.TIMEOUT;
            final long stamp = SystemClock.elapsedRealtime();
            ui.post(() -> {
                if (current != runtimeGen || !started || isFinishing() || isDestroyed()) return;
                runtimeLoading = false;
                runtimeSampledAt = stamp;
                if (!fGotFlags) {
                    runtimeLoaded = false;
                    runtimeSampleTime = null;
                    coreBinPresent = coreRunning = coreAutostart = coreKeyPresent = false;
                    proxyInstalled = proxyRunning = proxyDisabled = false;
                    proxyNodes = 0;
                    adminStatusOk = false;
                    applyAdminStatus(null, stamp);
                    runtimeTimedOut = fTimeout;
                    runtimeDenied = !fTimeout;
                    if (runtimeDenied) {
                        prefs.edit().putBoolean(AUTO_CONNECT_GRANTED, false).apply();
                    }
                    if (tab != 1) renderPage(false);
                    drainRuntimeQueue();
                    if (manual) toast(fTimeout ? "状态读取超时，请重试" : "未获 Root 授权，请重试");
                    return;
                }
                if (manual) {
                    // Flags prove su ran; a timeout alone never grants consent.
                    prefs.edit().putBoolean(AUTO_CONNECT_GRANTED, true).apply();
                }
                runtimeLoaded = true;
                runtimeDenied = false;
                runtimeTimedOut = false;
                runtimeSampleTime = DateFormat.format("HH:mm:ss", new Date()).toString();
                coreBinPresent = fBin;
                coreRunning = fRun;
                coreAutostart = fAuto;
                coreKeyPresent = fKey;
                proxyInstalled = fPInst;
                proxyRunning = fPRun;
                proxyDisabled = fPDis;
                proxyNodes = fPNodes;
                adminStatusOk = fStatusOk;
                applyAdminStatus(fData, stamp);
                if (tab != 1) renderPage(false);
                drainRuntimeQueue();
                if (manual) toast("运行状态已更新");
            });
        });
    }

    private void drainRuntimeQueue() {
        if (!runtimeQueued) return;
        boolean manual = runtimeQueuedManual;
        runtimeQueued = runtimeQueuedManual = false;
        refreshRuntime(manual);
    }

    private void applyAdminStatus(JSONObject data, long fetchedAt) {
        // A partial snapshot must never retain settings from another provider.
        configRegion = netDohPreset = null;
        netChunkBytes = netCacheMaxBytes = -1L;
        netConcurrency = netCandidateHosts = netProbeTimeoutMs = -1;
        netHasDoH = netHasProxy = false;
        galleryConfiguredMode = galleryEffectiveMode = galleryReason = null;
        galleryAllowChanges = false;
        galleryOwnerEdits = false;
        galleryMaxFileBytes = -1L;
        if (data == null) {
            coreVersion = null;
            coreProvider = null;
            authConfigured = false;
            authHasRefresh = false;
            authHasClientId = false;
            authSource = null;
            authTtlMs = -1L;
            webdavConfigured = false;
            webdavHasPassword = false;
            cacheBytes = -1L;
            cacheMaxBytes = -1L;
            cacheItems = -1L;
            cacheHitRatio = -1d;
            cacheMediaEnabled = false;
            cacheStateEnabled = false;
            return;
        }
        String ver = data.optString("version", "").trim();
        coreVersion = ver.isEmpty() ? null : ver;
        String prov = data.optString("provider", "").trim();
        coreProvider = ("webdav".equals(prov) || "onedrive".equals(prov)) ? prov : "onedrive";

        JSONObject auth = data.optJSONObject("auth");
        if (auth != null) {
            authConfigured = auth.optBoolean("configured", false);
            authHasRefresh = auth.optBoolean("hasRefresh", false);
            authHasClientId = auth.optBoolean("hasClientId", false);
            String src = auth.optString("source", "").trim();
            authSource = src.isEmpty() ? null : src;
            authTtlMs = auth.has("ttlMs") && !auth.isNull("ttlMs") ? auth.optLong("ttlMs", -1L) : -1L;
            authFetchedAt = fetchedAt;
        } else {
            authConfigured = false;
            authHasRefresh = false;
            authHasClientId = false;
            authSource = null;
            authTtlMs = -1L;
        }

        JSONObject dav = data.optJSONObject("webdav");
        if (dav != null) {
            webdavConfigured = dav.optBoolean("configured", false);
            webdavHasPassword = dav.optBoolean("hasPassword", false);
        } else {
            webdavConfigured = false;
            webdavHasPassword = false;
        }

        JSONObject cache = data.optJSONObject("cache");
        if (cache != null) {
            cacheBytes = cache.has("bytes") ? cache.optLong("bytes", -1L) : -1L;
            cacheMaxBytes = cache.has("maxBytes") ? cache.optLong("maxBytes", -1L) : -1L;
            cacheItems = cache.has("items") ? cache.optLong("items", -1L) : -1L;
            cacheHitRatio = cache.has("hitRatio") && !cache.isNull("hitRatio") ? cache.optDouble("hitRatio", -1d) : -1d;
            cacheMediaEnabled = cache.optBoolean("mediaEnabled", cacheMaxBytes > 0);
            cacheStateEnabled = cache.optBoolean("stateEnabled", false);
        } else {
            cacheBytes = -1L;
            cacheMaxBytes = -1L;
            cacheItems = -1L;
            cacheHitRatio = -1d;
            cacheMediaEnabled = false;
            cacheStateEnabled = false;
        }

        JSONObject cfg = data.optJSONObject("config");
        if (cfg != null) {
            String reg = cfg.optString("region", "").trim();
            configRegion = ("21vianet".equals(reg) || "global".equals(reg)) ? reg : null;
            JSONObject net = cfg.optJSONObject("netDial");
            if (net != null) {
                netChunkBytes = net.has("chunkBytes") ? net.optLong("chunkBytes", -1L) : -1L;
                netCacheMaxBytes = net.has("cacheMaxBytes") ? net.optLong("cacheMaxBytes", -1L) : -1L;
                netConcurrency = net.has("downloadConcurrency") ? net.optInt("downloadConcurrency", -1) : -1;
                netCandidateHosts = net.has("candidateHostCount") ? net.optInt("candidateHostCount", -1) : -1;
                netProbeTimeoutMs = net.has("probeTimeoutMs") ? net.optInt("probeTimeoutMs", -1) : -1;
                String preset = net.optString("dohPreset", "").trim();
                netDohPreset = preset.isEmpty() ? null : preset;
                netHasDoH = net.optBoolean("hasDoH", false);
                netHasProxy = net.optBoolean("hasProxy", false);
            }
            JSONObject gal = cfg.optJSONObject("gallery");
            if (gal != null) {
                galleryConfiguredMode = gal.optString("configuredMode", gal.optString("mode", null));
                galleryEffectiveMode = gal.optString("effectiveMode", null);
                galleryReason = galleryReasonLabel(gal.optString("reason"));
                galleryAllowChanges = gal.optBoolean("allowChanges", false);
                galleryOwnerEdits = gal.optBoolean("ownerEdits", false);
                galleryMaxFileBytes = gal.optLong("maxFileBytes", -1L);
            }
        }
    }

    private boolean hasGalleryStatus() {
        return adminStatusOk && (galleryConfiguredMode != null || galleryEffectiveMode != null || galleryReason != null);
    }

    private String gallerySummary() {
        String configured = galleryModeLabel(galleryConfiguredMode);
        String effective = galleryModeLabel(galleryEffectiveMode);
        return "配置 " + configured + " · 生效 " + effective + (galleryReason == null ? "" : " · " + galleryReason);
    }

    private static String galleryModeLabel(String mode) {
        if (mode == null) return "待确认";
        switch (mode) {
            case "off": return "关闭";
            case "steady": return "稳态";
            case "all": return "全部";
            case "albums": return "指定相册";
            case "rows": case "rows-v2": return "指定项目";
            default: return "未知";
        }
    }

    private static String galleryReasonLabel(String reason) {
        if (reason.isEmpty()) return null;
        if (reason.length() > 48) return "状态未知";
        switch (reason) {
            case "GALLERY_ROOT_INVALID": return "缺少根目录绑定";
            case "GALLERY_MAP_INVALID": return "相册映射异常";
            case "GALLERY_NATIVE_INVALID": return "原生相册快照缺失/无效";
            case "GALLERY_ALBUM_UNBOUND": return "无已绑定同步相册";
            case "GALLERY_CLAIMS_INVALID": return "历史索引校验异常";
            case "GALLERY_INTENT_HELD": return "存在待核对写入";
            case "GALLERY_PENDING_FULL": return "待传队列已满";
            case "GALLERY_REINIT_REQUIRED": return "待重新初始化";
            case "GALLERY_CONFIG_OFF": return "未开启";
            case "GALLERY_CLOSED": return "服务已关闭";
            case "GALLERY_PROVIDER_UNAVAILABLE": return "存储服务不可用";
            case "GALLERY_POLICY_DENIED": return "同步策略受限";
            default: return "状态未知";
        }
    }

    private void showCoreActionSheet() {
        LinearLayout body = s.stack(false);
        addSheetLine(body, "安装状态", !runtimeLoaded ? "待检测" : coreBinPresent ? "已安装" : "未安装");
        addSheetLine(body, "运行状态", !runtimeLoaded ? "待检测"
                : coreRunning ? (adminStatusOk ? "运行中" : "接口异常") : "已停止");
        addSheetLine(body, "开机自启", !runtimeLoaded ? "待检测" : coreAutostart ? "已开启" : "已关闭");
        addSheetLine(body, "核心版本", coreVersion != null ? coreVersion : UNKNOWN);
        add(body, sheetNote("核心服务负责在手机本地安全中转云端请求。停止服务会关闭开机自启，但不会删除已连接的账号或配置。"), 12);

        TextView deployBtn = sheetActionButton(
                coreBinPresent ? "安装 / 更新并启动" : "一键安装并启动", true, () -> {
                    dismissSheet();
                    manageCore(true);
                });
        add(body, deployBtn, 16);

        if (coreBinPresent) {
            TextView restartBtn = sheetActionButton("重启服务", false, () -> {
                dismissSheet();
                manageCore(true);
            });
            add(body, restartBtn, 10);
        }

        if (!runtimeLoaded || coreRunning || coreAutostart) {
            TextView stopBtn = s.text("停止并关闭自启", 15, s.onTint(RED), 550);
            stopBtn.setGravity(Gravity.CENTER);
            stopBtn.setMinHeight(dp(46));
            stopBtn.setBackground(s.rounded(s.tint(RED), 20));
            s.clickable(stopBtn, 20, v -> {
                dismissSheet();
                manageCore(false);
            });
            add(body, stopBtn, 10);
        }

        presentSheet(s.createSheet("核心服务", body, bottomInset, null, null, "关闭", null));
    }

    private void showCacheSheet() {
        LinearLayout body = s.stack(false);
        long maxB = effectiveCacheMaxBytes();
        addSheetLine(body, "当前占用", adminStatusOk && cacheBytes >= 0 ? sizeCompact(cacheBytes) : UNKNOWN);
        addSheetLine(body, "缓存上限", !adminStatusOk ? UNKNOWN : maxB == 0L ? "已关闭" : maxB > 0 ? sizeCompact(maxB) : UNKNOWN);
        addSheetLine(body, "缓存条目", adminStatusOk && cacheItems >= 0 ? count(cacheItems) + " 项" : UNKNOWN);
        addSheetLine(body, "命中率", adminStatusOk && cacheHitRatio >= 0 ? percentLabel(cacheHitRatio * 100d) : UNKNOWN);
        addSheetLine(body, "媒体缓存", !adminStatusOk ? UNKNOWN : (cacheMediaEnabled && maxB != 0L) ? "已开启" : "已关闭");
        addSheetLine(body, "状态缓存", !adminStatusOk ? UNKNOWN : cacheStateEnabled ? "已开启" : "已关闭");
        add(body, sheetNote("缩略图和最近查看的视频会临时缓存在本地，二次打开更快。\n清空缓存不会删除云端或手机相册中的任何原文件。"), 12);

        presentSheet(s.createSheet("本地媒体缓存", body, bottomInset,
                "调整上限", () -> {
                    dismissSheet();
                    presentSheet(SetupDialogs.showNetProbeDialog(
                            this, s, worker, bottomInset, this::onAdminConfigChanged));
                },
                cacheBusy ? "清空中…" : "清空缓存", () -> {
                    dismissSheet();
                    clearCache();
                }));
    }

    private void clearCache() {
        if (cacheBusy) {
            toast("正在清空缓存，请稍候");
            return;
        }
        if (runtimeLoaded && !coreRunning) {
            toast("请先启动核心服务");
            return;
        }
        cacheBusy = true;
        toast("正在清空本地缓存…");
        worker.execute(() -> {
            CoreServiceManager.Result res = CoreServiceManager.adminRequest("POST", "/local/admin/cache/clear", "{}");
            boolean ok = false;
            if (res.ok && res.http != null) {
                try {
                    JSONObject data = SetupDialogs.decodeAdminResponse(res.http);
                    ok = data.optBoolean("cleared", true);
                } catch (JSONException | IllegalArgumentException ignored) {
                    ok = false;
                }
            }
            final boolean fOk = ok;
            final boolean fTimeout = res.exitCode == CoreServiceManager.TIMEOUT;
            ui.post(() -> {
                cacheBusy = false;
                if (isFinishing() || isDestroyed()) return;
                if (fOk) {
                    cacheBytes = 0L;
                    cacheItems = 0L;
                    toast("缓存已清空");
                    if (tab == 2) renderPage(false);
                    refreshRuntime(false);
                } else {
                    toast(fTimeout ? "清空缓存超时，请重试" : "清空缓存失败，请检查服务运行状态");
                }
            });
        });
    }

    private TextView sheetActionButton(String label, boolean primary, Runnable action) {
        TextView btn = s.text(label, 15, primary ? 0xffffffff : s.ink, 550);
        btn.setGravity(Gravity.CENTER);
        btn.setMinHeight(dp(46));
        btn.setBackground(s.rounded(primary ? BLUE : s.trackBg, 20));
        s.clickable(btn, 20, v -> action.run());
        return btn;
    }

    private void manageCore(boolean start) {
        if (serviceBusy) {
            toast("正在处理服务请求，请稍候");
            return;
        }
        serviceBusy = true;
        toast(start ? "正在安装并启动核心服务…" : "正在停止核心服务…");
        worker.execute(() -> {
            String path = getApplicationInfo().nativeLibraryDir + "/libm2od_core.so";
            String apk = getApplicationInfo().sourceDir;
            // Avoid a Root prompt when neither extracted lib nor APK exists.
            if (start && !new File(path).isFile() && (apk == null || !new File(apk).isFile())) {
                serviceResult("未找到核心文件 libm2od_core.so，请检查安装包完整性", false);
                return;
            }
            CoreServiceManager.Result result = start
                    ? CoreServiceManager.installAndStart(path, apk, getCacheDir()) : CoreServiceManager.stop();
            if (result.ok) {
                prefs.edit().putBoolean(AUTO_CONNECT_GRANTED, true).apply();
                serviceResult(start ? "核心服务已就绪，并开启开机自启" : "已停止并关闭开机自启，配置已保留", true);
            } else if (start && result.exitCode == CoreServiceManager.INVALID_CORE) {
                serviceResult("无法读取核心文件，请检查存储空间和安装包完整性", false);
            } else if (result.exitCode == CoreServiceManager.STOP_TIMEOUT) {
                serviceResult("等待核心服务停止超时，请稍后重试", false);
            } else if (start && result.exitCode == CoreServiceManager.ROLLED_BACK) {
                serviceResult("新版未通过健康检查，已恢复并启动上一版本", true);
            } else if (start && result.exitCode == CoreServiceManager.NOT_READY) {
                serviceResult("核心服务未通过健康检查，请重试或查看排查报告", false);
            } else if (result.exitCode == CoreServiceManager.TIMEOUT) {
                serviceResult("服务操作超时，请检查 Root 授权后重试", false);
            } else {
                serviceResult((start ? "启动失败" : "停止失败") + "，请检查 Root 授权后重试", false);
            }
        });
    }

    private void serviceResult(String message, boolean refreshNow) {
        ui.post(() -> {
            serviceBusy = false;
            if (isFinishing() || isDestroyed()) return;
            toast(message);
            if (refreshNow) refreshRuntime(false);
        });
    }

    private void addSettingsRow(LinearLayout card, String title, String subtitle,
                                View.OnClickListener onClick, boolean first) {
        LinearLayout row = s.stack(true);
        row.setPadding(dp(20), first ? dp(17) : dp(13), dp(16), dp(14));
        LinearLayout textCol = s.stack(false);
        add(textCol, s.text(title, 15.5f, s.ink, 500), 0);
        TextView sub = s.text(subtitle, 13, s.secondary, 400);
        sub.setSingleLine(false);
        add(textCol, sub, 3);
        fill(textCol, row, 0);
        row.addView(s.icon(ARROW, s.secondary), dp(18), dp(18));
        s.clickable(row, 18, onClick);
        card.addView(row, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
    }

    private void addSettingsPillRow(LinearLayout card, String title, String subtitle,
                                    String pillText, int pillColor,
                                    View.OnClickListener onClick, boolean first) {
        LinearLayout row = s.stack(true);
        row.setPadding(dp(20), first ? dp(17) : dp(13), dp(14), dp(14));
        LinearLayout textCol = s.stack(false);
        add(textCol, s.text(title, 15.5f, s.ink, 500), 0);
        TextView sub = s.text(subtitle, 12.5f, s.secondary, 400);
        sub.setSingleLine(false);
        sub.setMaxLines(2);
        add(textCol, sub, 3);
        fill(textCol, row, 0);
        TextView pill = s.pill(pillText, pillColor);
        LinearLayout.LayoutParams pillLp = new LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT);
        pillLp.setMarginStart(dp(10));
        row.addView(pill, pillLp);
        LinearLayout.LayoutParams arrowLp = new LinearLayout.LayoutParams(dp(18), dp(18));
        arrowLp.setMarginStart(dp(6));
        row.addView(s.icon(ARROW, s.secondary), arrowLp);
        s.clickable(row, 18, onClick);
        card.addView(row, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
    }

    private void addAutoRefreshRow(LinearLayout card) {
        LinearLayout row = s.stack(true);
        row.setPadding(dp(20), dp(13), dp(18), dp(16));
        LinearLayout textCol = s.stack(false);
        add(textCol, s.text("前台自动刷新", 15.5f, s.ink, 500), 0);
        add(textCol, s.text("连接后每分钟只读查询一次", 13, s.secondary, 400), 3);
        fill(textCol, row, 0);
        PillSwitch sw = s.new PillSwitch(live);
        sw.setContentDescription("前台自动刷新");
        View.OnClickListener toggle = v -> {
            if (!sample.ready()) {
                sw.setChecked(false, false);
                toast("请先在「模块」页轻点状态卡连接");
                return;
            }
            live = !live;
            sw.setChecked(live, true);
        };
        sw.setOnClickListener(toggle);
        LinearLayout.LayoutParams swLp = new LinearLayout.LayoutParams(dp(50), dp(28));
        swLp.setMarginStart(dp(10));
        row.addView(sw, swLp);
        s.clickable(row, 18, toggle);
        card.addView(row, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
    }

    // ==================== DIALOG SHEETS ====================

    private void showAppSheet(AppEntry entry) {
        LinearLayout body = s.stack(false);
        addSheetLine(body, "包名", entry.pkg);
        addSheetLine(body, "安装状态", entry.installed
                ? "已安装" + (entry.versionName != null ? " · v" + entry.versionName : "")
                : "未安装");
        addSheetLine(body, "模块策略", entry.excluded ? "安全红线 · 永不接管" : "已声明 LSPosed 作用域");
        addSheetLine(body, "说明", entry.role);
        String hint = entry.excluded
                ? "该应用属于系统安全红线，模块代码不会 Hook 或代理其数据，不可启用。"
                : "作用域勾选与实际加载状态以 LSPosed 为准。此处只读展示，不直接修改 /data/adb 配置。";
        add(body, sheetNote(hint), 14);
        if (entry.excluded) {
            presentSheet(s.createSheet(entry.name, body, bottomInset, null, null, "知道了", null));
        } else {
            presentSheet(s.createSheet(entry.name, body, bottomInset,
                    "打开 LSPosed", () -> { dismissSheet(); openScope(); }, "知道了", null));
        }
    }

    private void showProxySheet() {
        LinearLayout body = s.stack(false);
        if (!runtimeLoaded) {
            add(body, sheetNote("请先轻点「运行总览」检测代理状态（不会读取或展示任何节点配置）。"), 0);
            presentSheet(s.createSheet("独立代理（OneDrive）", body, bottomInset,
                    "立即检测", () -> { dismissSheet(); refreshRuntime(true); }, "关闭", null));
            return;
        }
        if (!proxyInstalled) {
            add(body, sheetNote("可一键从 ClashMeta / FlClash 或本地 YAML 文件盲提取节点，自动生成无 TUN、防套娃（routing-mark 0x20000）、过滤伪节点并含 svc.ms 缩略图 CDN 的优化配置。前置：需先放置官方 arm64 mihomo 至 /data/adb/m2od/proxy/mihomo。"), 0);
            presentSheet(s.createSheet("独立代理（OneDrive）", body, bottomInset,
                    "从其他代理导入", () -> showProxyImportSheet(), "知道了", null));
            return;
        }
        addSheetLine(body, "运行状态", proxyRunning ? "运行中" : (proxyDisabled ? "已暂停" : "已停止"));
        addSheetLine(body, "模式", "无 TUN · 仅监听本机 127.0.0.1:17890");
        addSheetLine(body, "节点数", proxyNodes > 0 ? proxyNodes + " 个（不展示节点详情）" : "0（文件缺失或未导入）");
        addSheetLine(body, "优化策略", "过滤伪节点/IPv6 · 优先 JP VLESS · 含 svc.ms");
        addSheetLine(body, "VPN 共存", "通过 routing-mark 0x20000 绕开其他 VPN");
        addSettingsRow(body, "从其他代理软件重新导入", "盲提取节点并自动重新生成优化配置与测速",
                v -> showProxyImportSheet(), false);
        add(body, sheetNote("该面板仅管理启停与盲导入，绝不读取或显示订阅链接、节点域名或凭据。停用后请同时在「网络加速与测速」中清除代理地址。"), 10);
        String primaryLabel = proxyRunning ? (proxyBusy ? "处理中…" : "重启代理") : (proxyBusy ? "处理中…" : "启动代理");
        String primaryAction = proxyRunning ? "restart" : "start";
        String secondaryLabel = proxyRunning ? "停止并暂停" : "关闭";
        Runnable secondary = proxyRunning ? () -> runProxyControl("stop") : null;
        presentSheet(s.createSheet("独立代理（OneDrive）", body, bottomInset,
                primaryLabel, () -> runProxyControl(primaryAction), secondaryLabel, secondary));
    }

    private void showProxyImportSheet() {
        dismissSheet();
        toast("正在检测本机代理配置…");
        worker.execute(() -> {
            CoreServiceManager.Result det = CoreServiceManager.detectProxySources();
            boolean hasBin = det.ok && CoreServiceManager.parseFlag(det.body, "MIHOMO_BIN");
            boolean hasCmfa = det.ok && CoreServiceManager.parseFlag(det.body, "CMFA_HAS_YAML");
            boolean hasFlClash = det.ok && CoreServiceManager.parseFlag(det.body, "FLCLASH_HAS_YAML");
            ui.post(() -> {
                if (!started || isFinishing() || isDestroyed()) return;
                LinearLayout body = s.stack(false);
                add(body, sheetNote("全程在 Root Shell 本机无回显提取 proxies: 段，自动应用无 TUN、routing-mark 0x20000 防套娃、伪节点过滤、JP VLESS 优先回退与 svc.ms 缩略图 CDN，并自动将核心切换至 127.0.0.1:17890。绝不显示或上传任何节点/凭据。"), 0);
                if (!hasBin) {
                    add(body, sheetNote("⚠ 未检测到 /data/adb/m2od/proxy/mihomo（请先下载校验过 SHA-256 的官方 MetaCubeX/mihomo android-arm64-v8 放入并 chmod 0700）。"), 10);
                }
                addSheetLine(body, "ClashMeta", hasCmfa ? "检测到可用 YAML 配置" : "未检测到可用配置");
                addSheetLine(body, "FlClash", hasFlClash ? "检测到可用 YAML 配置" : "未检测到可用配置");
                if (hasBin && (hasCmfa || hasFlClash)) {
                    addSettingsRow(body, "自动导入并优化", "优先 ClashMeta，其次 FlClash",
                            v -> runProxyImport("auto", null), false);
                }
                if (hasBin && hasCmfa) {
                    addSettingsRow(body, "仅从 ClashMeta 导入", "盲提取 ClashMeta 缓存配置",
                            v -> runProxyImport("clashmeta", null), false);
                }
                if (hasBin && hasFlClash) {
                    addSettingsRow(body, "仅从 FlClash 导入", "盲提取 FlClash 缓存配置",
                            v -> runProxyImport("flclash", null), false);
                }
                if (hasBin) {
                    addSettingsRow(body, "选择本地 YAML 文件", "从系统文件选择器导入任意 Clash YAML",
                            v -> openProxyYamlPicker(), true);
                }
                presentSheet(s.createSheet("从其他代理导入并优化", body, bottomInset, null, null, "关闭", null));
            });
        });
    }

    private void openProxyYamlPicker() {
        dismissSheet();
        Intent intent = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        intent.addCategory(Intent.CATEGORY_OPENABLE);
        intent.setType("*/*");
        try {
            startActivityForResult(intent, REQUEST_PICK_PROXY_YAML);
        } catch (RuntimeException e) {
            toast("无法打开文件选择器");
        }
    }

    @Override protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        super.onActivityResult(requestCode, resultCode, data);
        if (requestCode != REQUEST_PICK_PROXY_YAML || resultCode != RESULT_OK || data == null || data.getData() == null) {
            return;
        }
        final Uri uri = data.getData();
        worker.execute(() -> {
            File staged = null;
            try {
                staged = File.createTempFile("m2od-proxy-", ".yaml", getCacheDir());
                try {
                    Files.setPosixFilePermissions(staged.toPath(), PosixFilePermissions.fromString("rw-------"));
                } catch (IOException | UnsupportedOperationException ignored) {}
                long total = 0L;
                try (InputStream in = getContentResolver().openInputStream(uri);
                     FileOutputStream out = new FileOutputStream(staged)) {
                    if (in == null) throw new IOException("null_stream");
                    byte[] buf = new byte[16384];
                    int n;
                    while ((n = in.read(buf)) != -1) {
                        total += n;
                        if (total > MAX_PROXY_YAML_BYTES) throw new IOException("yaml_too_large");
                        out.write(buf, 0, n);
                    }
                }
                if (total <= 0L) throw new IOException("empty_yaml");
                final File finalStaged = staged;
                staged = null;
                ui.post(() -> runProxyImport("file", finalStaged));
            } catch (IOException | SecurityException e) {
                if (staged != null) staged.delete();
                ui.post(() -> toast("读取 YAML 文件失败（需 ≤ 4 MB 且非空）"));
            }
        });
    }

    private void runProxyImport(String sourceMode, File stagedYaml) {
        if (proxyBusy) {
            if (stagedYaml != null) stagedYaml.delete();
            return;
        }
        proxyBusy = true;
        dismissSheet();
        toast("正在盲提取节点并自动优化…");
        worker.execute(() -> {
            try {
                String path = stagedYaml == null ? null : stagedYaml.getAbsolutePath();
                CoreServiceManager.Result res = CoreServiceManager.importAndOptimizeProxy(sourceMode, path);
                boolean ok = res.ok && CoreServiceManager.parseFlag(res.body, "OK");
                int nodes = ok ? CoreServiceManager.parseIntFlag(res.body, "PROXY_NODES", 0) : 0;
                String kind = ok ? CoreServiceManager.parseValueFlag(res.body, "SOURCE_KIND") : null;
                boolean switched = false;
                if (ok) {
                    try { Thread.sleep(2000L); } catch (InterruptedException ignored) { Thread.currentThread().interrupt(); }
                    String body = "{\"chunkBytes\":5242880,\"downloadConcurrency\":8,\"dohPreset\":\"system\",\"proxyUrl\":\""
                            + CoreServiceManager.PROXY_LOOPBACK_URL + "\"}";
                    CoreServiceManager.Result nd = CoreServiceManager.adminRequest("POST", "/local/admin/netdial", body);
                    switched = nd.ok;
                }
                final boolean fOk = ok, fSwitched = switched;
                final int fNodes = nodes, fExit = res.exitCode;
                final String fKind = "clashmeta".equals(kind) ? "ClashMeta"
                        : "flclash".equals(kind) ? "FlClash" : "本地 YAML";
                ui.post(() -> {
                    proxyBusy = false;
                    if (!started || isFinishing() || isDestroyed()) return;
                    if (fOk) {
                        String msg = "已从 " + fKind + " 导入 " + fNodes + " 个节点并自动优化"
                                + (fSwitched ? "（已自动切换代理）" : "（请手动刷新网络设置）");
                        toast(msg);
                    } else if (fExit == CoreServiceManager.PROXY_MISSING_BIN) {
                        toast("缺少 /data/adb/m2od/proxy/mihomo 可执行文件");
                    } else if (fExit == CoreServiceManager.PROXY_SOURCE_NOT_FOUND) {
                        toast("未找到包含 proxies: 段的 Clash YAML 配置");
                    } else if (fExit == CoreServiceManager.PROXY_EMPTY) {
                        toast("提取到的节点数为 0");
                    } else if (fExit == CoreServiceManager.PROXY_INVALID) {
                        toast("mihomo -t 校验未通过，未改动现有配置");
                    } else {
                        toast("导入失败（exit=" + fExit + "）");
                    }
                    refreshRuntime(true);
                });
            } finally {
                if (stagedYaml != null) stagedYaml.delete();
            }
        });
    }

    private void runProxyControl(String action) {
        if (proxyBusy) return;
        proxyBusy = true;
        dismissSheet();
        toast("restart".equals(action) ? "正在重启独立代理…"
                : "stop".equals(action) ? "正在停止独立代理…" : "正在启动独立代理…");
        worker.execute(() -> {
            CoreServiceManager.Result res = CoreServiceManager.controlProxy(action);
            ui.post(() -> {
                proxyBusy = false;
                if (!started || isFinishing() || isDestroyed()) return;
                if (res.ok) {
                    toast("restart".equals(action) ? "独立代理已重启"
                            : "stop".equals(action) ? "独立代理已停止" : "独立代理已启动");
                } else {
                    toast("操作失败（exit=" + res.exitCode + "），请检查节点文件");
                }
                refreshRuntime(true);
            });
        });
    }

    private void showSyncSheet() {
        LinearLayout body = s.stack(false);
        addSheetLine(body, "云端存储", adminStatusOk ? providerLabel() : UNKNOWN);
        addSheetLine(body, "同步模式", modeSummary());
        if (hasGalleryStatus()) addSheetLine(body, "相册同步", gallerySummary());
        if (adminStatusOk) {
            addSheetLine(body, "允许云端写入", galleryAllowChanges ? "已允许" : "只读保护");
            if (galleryMaxFileBytes > 0) {
                addSheetLine(body, "单文件上限", sizeCompact(galleryMaxFileBytes));
            }
        }
        Boolean stop = sample.marker();
        addSheetLine(body, "紧急暂停标记", stop == null ? "待核验" : stop ? "已启用" : "未启用");
        if (Boolean.TRUE.equals(sample.flag("sync.killSwitch"))) {
            addSheetLine(body, "服务强制暂停", "已启用");
        }
        Long used = sample.count("quota.usedBytes");
        Long free = sample.count("quota.freeBytes");
        Long total = sample.count("quota.totalBytes");
        Double pct = sample.ratio("quota.percentUsed");
        addSheetLine(body, "已用 / 剩余", sizeCompact(used) + " / " + sizeCompact(free));
        addSheetLine(body, "总容量 / 占比", sizeCompact(total) + " · " + percentLabel(pct));
        addSheetLine(body, "已同步 / 待处理", count(sample.count("gallery.liveItems")) + " / " + count(sample.count("gallery.pendingItems")));
        addSheetLine(body, "失败 / 卡住", count(sample.count("gallery.failedItems")) + " / " + count(sample.count("gallery.stuckItems")));
        add(body, sheetNote(getString(R.string.read_only) + "\n\n阶段记录：R50 旧规则已关闭；云端 1:1 映射与 rows-v2 门禁以受控运维验收为准。"), 14);
        presentSheet(s.createSheet("备份策略与空间", body, bottomInset,
                request != null ? "读取中" : "刷新状态", () -> { dismissSheet(); refresh(true); refreshRuntime(false); }, "知道了", null));
    }

    private void showAlertsSheet() {
        LinearLayout body = s.stack(false);
        long elapsed = SystemClock.elapsedRealtime() - sampledAt;
        Long dashAuthTtl = sample.count("auth.ttlMs");
        if (dashAuthTtl != null) {
            addSheetLine(body, "授权有效期", formatTtl(dashAuthTtl, elapsed));
        } else if (adminStatusOk && authTtlMs >= 0) {
            addSheetLine(body, "授权有效期", formatTtl(authTtlMs, SystemClock.elapsedRealtime() - authFetchedAt));
        } else {
            addSheetLine(body, "授权有效期", UNKNOWN);
        }
        addSheetLine(body, "根目录缓存 TTL", formatTtl(sample.count("graphRoot.ttlMs"), elapsed));
        Long cb = sample.count("cache.bytes");
        if (cb == null && adminStatusOk && cacheBytes >= 0) cb = cacheBytes;
        addSheetLine(body, "本地缓存占用", sizeCompact(cb));
        Double hit = sample.ratio("cache.hitRatio");
        if (hit == null && adminStatusOk && cacheHitRatio >= 0) hit = cacheHitRatio;
        addSheetLine(body, "缓存命中率", hit == null ? UNKNOWN : percentLabel(hit * 100));
        addSheetLine(body, "队列（待/失/卡）", count(sample.count("gallery.pendingItems")) + " / "
                + count(sample.count("gallery.failedItems")) + " / "
                + count(sample.count("gallery.stuckItems")));
        if (!sample.ready() || !sample.hasAlerts()) {
            addSheetLine(body, "活跃告警", sample.ready() ? "未上报" : (adminStatusOk ? "需刷新模块状态" : "待连接"));
        } else if (sample.alerts().isEmpty()) {
            addSheetLine(body, "活跃告警", "全部正常");
        } else {
            for (Alert alert : sample.alerts()) {
                String sev = "critical".equals(alert.severity) ? "严重" : "warn".equals(alert.severity) ? "注意" : "提示";
                addSheetLine(body, sev, alert.code.label);
            }
        }
        add(body, sheetNote("TTL 倒计时基于最近一次只读采样；未上报字段以横线表示。"), 12);
        presentSheet(s.createSheet("健康检查与告警", body, bottomInset,
                request != null ? "读取中" : "刷新状态", () -> { dismissSheet(); refresh(true); refreshRuntime(false); }, "知道了", null));
    }

    private void showDiagnosticsSheet() {
        LinearLayout body = s.stack(false);
        String snapshot = sample.ready() ? sample.json() : (adminStatusOk ? buildSafeAdminSnapshot() : "{}");
        String noteText = sample.ready()
                ? "本机脱敏快照（" + sampleTime + "），仅展示白名单字段，不包含任何密钥或路径。"
                : adminStatusOk
                ? "核心服务脱敏快照（" + runtimeSampleTime + "），不包含任何密钥、地址或密码。"
                : connectionHint();
        add(body, sheetNote(noteText), 0);
        TextView json = s.text(snapshot, 12, s.ink, 400);
        json.setTypeface(Typeface.MONOSPACE);
        json.setBackground(s.rounded(s.canvas, 14));
        json.setPadding(dp(14), dp(14), dp(14), dp(14));
        json.setLineSpacing(dp(2), 1.08f);
        add(body, json, 12);
        presentSheet(s.createSheet("问题排查报告", body, bottomInset,
                "复制脱敏摘要", () -> copySummary(), "知道了", null));
    }

    private void showUsageSheet() {
        LinearLayout body = s.stack(false);
        add(body, sheetNote("1. 查看状态：首次在「模块」页轻点顶部状态卡片并授予 Root 权限。之后打开或返回应用时，若状态已超过 15 秒未更新，将自动只读刷新。"), 0);
        add(body, sheetNote("2. 作用域核对：在「应用」页查看 7 项已声明应用与 3 项永久排除红线；如需调整勾选，请在 LSPosed 管理器中操作，更改后重启对应应用。"), 12);
        add(body, sheetNote("3. 紧急暂停与恢复：同步控制只读；一体化服务的部署、授权和网络设置会写入本机配置。如需暂停或切换写入策略，请通过受控运维流程维护 gallery-steady.disabled。"), 12);
        add(body, sheetNote("4. 隐私与安全：X-MiCloud-Local-Key 不写入 APK、不进入界面、日志或剪贴板。小米密码、查找设备、小米账号永久排除。"), 12);
        presentSheet(s.createSheet("使用说明", body, bottomInset, null, null, "知道了", null));
    }

    private void showAboutSheet() {
        LinearLayout body = s.stack(false);
        addSheetLine(body, "应用名称", getString(R.string.app_name));
        addSheetLine(body, "模块版本", version);
        addSheetLine(body, "包名", getPackageName());
        addSheetLine(body, "构建方式", "原生 Android 控件 · 零第三方 UI 依赖");
        add(body, sheetNote("MiCloud2OneDrive 通过本机回环网关桥接系统云服务至 OneDrive。\n\n本版界面采用简洁卡片与原生控件绘制，不包含任何外部模板代码或素材。"), 14);
        add(body, sheetNote("安全红线：com.miui.passwords、com.xiaomi.finddevice、com.xiaomi.account 永久排除。"), 10);
        presentSheet(s.createSheet("关于", body, bottomInset, null, null, "知道了", null));
    }

    private void presentSheet(Dialog dialog) {
        dismissSheet();
        activeDialog = dialog;
        dialog.setOnDismissListener(d -> { if (activeDialog == d) activeDialog = null; });
        dialog.show();
    }

    private void dismissSheet() {
        if (activeDialog != null) {
            try { activeDialog.dismiss(); } catch (RuntimeException ignored) {}
            activeDialog = null;
        }
    }

    private void addSheetLine(LinearLayout parent, String key, String value) {
        LinearLayout row = s.stack(true);
        row.setPadding(0, dp(7), 0, dp(7));
        TextView k = s.text(key, 13.5f, s.secondary, 400);
        row.addView(k, new LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT));
        TextView v = s.text(value, 14, s.ink, 500);
        v.setGravity(Gravity.END | Gravity.CENTER_VERTICAL);
        v.setFontFeatureSettings("tnum");
        LinearLayout.LayoutParams vLp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        vLp.setMarginStart(dp(14));
        row.addView(v, vLp);
        parent.addView(row, new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
    }

    private TextView sheetNote(String text) {
        TextView v = s.text(text, 13, s.secondary, 400);
        v.setLineSpacing(dp(4), 1.08f);
        return v;
    }

    // ==================== ACTIONS & HELPERS ====================

    private void openScope() {
        Intent launch = new Intent(Intent.ACTION_MAIN)
                .addCategory(Intent.CATEGORY_LAUNCHER)
                .setPackage("org.lsposed.manager")
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
        try {
            startActivity(launch);
        } catch (RuntimeException unavailable) {
            LinearLayout body = s.stack(false);
            add(body, sheetNote("未找到可直接启动的 LSPosed 管理器，请从系统通知或管理器快捷方式进入。\n\n"
                    + getString(R.string.scope_hint)), 0);
            presentSheet(s.createSheet("打开 LSPosed 作用域", body, bottomInset, null, null, "知道了", null));
        }
    }

    private void copySummary() {
        if (!sample.ready() && !adminStatusOk && !runtimeLoaded) {
            toast("请先在「设置」或「模块」页轻点顶部状态卡检测");
            return;
        }
        try {
            ClipboardManager clipboard = getSystemService(ClipboardManager.class);
            if (clipboard == null) { toast("剪贴板不可用"); return; }
            clipboard.setPrimaryClip(ClipData.newPlainText("脱敏诊断摘要", summary()));
            if (Build.VERSION.SDK_INT < 33) toast("已复制脱敏摘要");
        } catch (RuntimeException denied) {
            toast("无法访问剪贴板");
        }
    }

    /** Public aggregate fields only; never copies raw JSON, paths, or credentials. */
    private String summary() {
        if (!sample.ready() && (runtimeLoaded || adminStatusOk)) {
            StringBuilder out = new StringBuilder("MiCloud2OneDrive ").append(version);
            out.append("\n核心服务：").append(coreRunning ? "运行中" : coreBinPresent ? "已停止" : "未安装");
            if (coreVersion != null) out.append("（").append(coreVersion).append("）");
            out.append("\n开机自启：").append(coreAutostart ? "已开启" : "已关闭");
            if (adminStatusOk) {
                out.append("\n云端存储：").append(cloudConfigured() ? providerLabel() + "（已配置）" : "未连接");
                out.append("\n网络加速：").append(netHasProxy ? "代理已启用" : netSummaryValue());
                long maxB = effectiveCacheMaxBytes();
                out.append("\n本地缓存：").append(maxB == 0L ? "已关闭"
                        : sizeCompact(cacheBytes >= 0 ? cacheBytes : 0L)
                        + (maxB > 0 ? " / " + sizeCompact(maxB) : ""));
            }
            return out.toString();
        }
        if (!sample.ready()) return connectionHint();
        StringBuilder result = new StringBuilder("MiCloud2OneDrive ").append(version);
        if (sample.unifiedCore()) {
            result.append("\n核心服务：m2od-core（").append(serviceStatus("services.micloudd.ok")).append("）");
        } else {
            result.append("\n同步服务：").append(serviceStatus("services.micloudd.ok"))
                    .append("\n云端网关：").append(serviceStatus("services.cloudpierd.ok"));
        }
        result.append("\n同步模式：").append(modeSummary())
                .append("\n紧急暂停：").append(paused() ? "已启用" :
                        Boolean.FALSE.equals(sample.marker()) ? "标记未启用" : "待核验")
                .append("\n已同步：").append(count(sample.count("gallery.liveItems")))
                .append("　待处理：").append(count(sample.count("gallery.pendingItems")))
                .append("\n失败：").append(count(sample.count("gallery.failedItems")))
                .append("　卡住：").append(count(sample.count("gallery.stuckItems")))
                .append("\n存储使用率：").append(percentLabel(sample.ratio("quota.percentUsed")))
                .append("\n告警：").append(sample.hasAlerts() ? sample.alerts().size() + " 项" : "未上报");
        for (Alert alert : sample.alerts()) result.append("\n· ").append(alert.code.label);
        return result.toString();
    }

    private String buildSafeAdminSnapshot() {
        try {
            JSONObject root = new JSONObject();
            root.put("version", coreVersion != null ? coreVersion : UNKNOWN);
            root.put("provider", coreProvider != null ? coreProvider : UNKNOWN);
            root.put("coreRunning", coreRunning);
            root.put("autostart", coreAutostart);
            JSONObject auth = new JSONObject();
            auth.put("configured", authConfigured);
            auth.put("hasRefresh", authHasRefresh);
            auth.put("hasClientId", authHasClientId);
            if (authTtlMs >= 0) auth.put("ttlMs", Math.max(0L, remainingAuthMs()));
            root.put("auth", auth);
            JSONObject dav = new JSONObject();
            dav.put("configured", webdavConfigured);
            dav.put("hasPassword", webdavHasPassword);
            root.put("webdav", dav);
            JSONObject net = new JSONObject();
            net.put("dohPreset", netDohPreset != null ? netDohPreset : "system");
            net.put("hasDoH", netHasDoH);
            net.put("hasProxy", netHasProxy);
            net.put("candidateHostCount", Math.max(0, netCandidateHosts));
            net.put("chunkBytes", netChunkBytes);
            net.put("downloadConcurrency", netConcurrency);
            net.put("cacheMaxBytes", effectiveCacheMaxBytes());
            root.put("netDial", net);
            JSONObject cache = new JSONObject();
            cache.put("bytes", cacheBytes);
            cache.put("maxBytes", cacheMaxBytes);
            cache.put("items", cacheItems);
            if (cacheHitRatio >= 0) cache.put("hitRatio", cacheHitRatio);
            cache.put("mediaEnabled", cacheMediaEnabled);
            cache.put("stateEnabled", cacheStateEnabled);
            root.put("cache", cache);
            return root.toString(2);
        } catch (JSONException e) {
            return "{}";
        }
    }

    private String providerLabel() {
        return "webdav".equals(coreProvider) ? "WebDAV" : "OneDrive";
    }

    private boolean cloudConfigured() {
        if ("webdav".equals(coreProvider)) return webdavConfigured;
        return authConfigured;
    }

    private long remainingAuthMs() {
        if (authTtlMs < 0) return -1L;
        long elapsed = Math.max(0L, SystemClock.elapsedRealtime() - authFetchedAt);
        return Math.max(0L, authTtlMs - elapsed);
    }

    private boolean authExpiredNoRefresh() {
        return "onedrive".equals(coreProvider) && authConfigured && authTtlMs >= 0
                && remainingAuthMs() == 0 && !authHasRefresh;
    }

    private void onAdminConfigChanged() {
        // Invoked only after a successful Root-authenticated admin call.
        prefs.edit().putBoolean(AUTO_CONNECT_GRANTED, true).apply();
        refreshRuntime(false);
    }

    private String formatRemainingMinutes(long remMin) {
        if (remMin >= 60) {
            long hr = remMin / 60;
            long mn = remMin % 60;
            return mn > 0 ? "剩 " + hr + " 小时 " + mn + " 分钟" : "剩 " + hr + " 小时";
        }
        return "剩 " + remMin + " 分钟";
    }

    private String oneDriveTtlSubtitle() {
        if (authTtlMs < 0) return "OneDrive 已连接 · 点击可切换或重新登录";
        long remMs = remainingAuthMs();
        if (remMs == 0) return authHasRefresh ? "令牌即将自动续期 · 点击可管理账号" : "授权已过期 · 请重新登录";
        long remMin = Math.max(1L, (remMs + 59999L) / 60000L);
        return formatRemainingMinutes(remMin) + " · 点击可切换或重连";
    }

    private boolean isNetAccelerated() {
        return netCandidateHosts > 0
                || netHasDoH
                || (netDohPreset != null && !"system".equals(netDohPreset));
    }

    private String dohLabel(String preset) {
        if ("alidns".equals(preset)) return "阿里 DoH";
        if ("dnspod".equals(preset)) return "腾讯 DoH";
        if ("custom".equals(preset)) return "自定义 DoH";
        return "系统 DNS";
    }

    private String netSummaryValue() {
        List<String> parts = new ArrayList<>();
        if (netHasProxy) {
            parts.add("代理已启用");
        } else {
            parts.add(dohLabel(netDohPreset));
        }
        if (netCandidateHosts > 0) parts.add(netCandidateHosts + " 节点");
        if (netConcurrency > 0) parts.add(netConcurrency + " 并发");
        return TextUtils.join(" · ", parts);
    }

    private String netRowSubtitle() {
        List<String> parts = new ArrayList<>();
        parts.add(netHasProxy ? "代理模式" : dohLabel(netDohPreset));
        if (netChunkBytes > 0) {
            double mib = netChunkBytes / 1048576.0;
            parts.add("分块 " + (mib == Math.rint(mib) ? ((int) mib) : mib) + " MiB");
        }
        if (netConcurrency > 0) parts.add(netConcurrency + " 并发");
        if (netCandidateHosts > 0) parts.add(netCandidateHosts + " 节点");
        return TextUtils.join(" · ", parts);
    }

    private long effectiveCacheMaxBytes() {
        if (netCacheMaxBytes >= 0) return netCacheMaxBytes;
        return cacheMaxBytes;
    }

    private String connectionHint() {
        if (request != null) return "正在请求只读访问，请在系统提示中确认授权。";
        switch (sample.state()) {
            case IDLE: return "待连接 · 请在「模块」页轻点顶部状态卡片并授予只读 Root 权限。";
            case DENIED: return "待授权 · 请检查 Root 授权后重试。";
            case OFFLINE: return "服务离线 · 未检测到本机同步服务。";
            case TIMEOUT: return "连接超时，请稍后重试。";
            case INVALID: return "状态格式不兼容，已隐藏返回内容。";
            default: return "本机服务暂时不可用，请稍后重试。";
        }
    }

    private String serviceStatus(String key) {
        Boolean ok = sample.flag(key);
        if (ok != null) return ok ? "在线" : "离线";
        switch (sample.state()) {
            case IDLE: case DENIED: return "待授权";
            case OFFLINE: return key.equals("services.micloudd.ok") ? "离线" : "待连接";
            case READY: return "未上报";
            default: return "待连接";
        }
    }

    private String daemonSummary() {
        if (!sample.ready()) return "m2od-core / micloudd";
        if (sample.unifiedCore()) return "m2od-core（" + serviceStatus("services.micloudd.ok") + "）";
        return "micloudd（" + serviceStatus("services.micloudd.ok") + "） · cloudpierd（"
                + serviceStatus("services.cloudpierd.ok") + "）";
    }

    private String modeSummary() {
        String mode = sample.mode();
        if (mode == null) return sample.ready() ? "未上报" : "待连接 · 只读";
        if ("off".equals(mode)) return "OFF（安全只读）";
        if (paused()) return mode + "（已暂停）";
        return mode;
    }

    private String deviceModel() {
        String mfg = Build.MANUFACTURER == null ? "" : Build.MANUFACTURER.trim();
        String model = Build.MODEL == null ? "" : Build.MODEL.trim();
        if (mfg.isEmpty()) return model.isEmpty() ? UNKNOWN : model;
        if (model.toLowerCase(Locale.ROOT).startsWith(mfg.toLowerCase(Locale.ROOT))) return model;
        return mfg + " " + model;
    }

    private boolean paused() {
        return Boolean.TRUE.equals(sample.marker()) || Boolean.TRUE.equals(sample.flag("sync.killSwitch"));
    }

    private double percent() {
        Double n = sample.ratio("quota.percentUsed");
        return n == null ? 0 : n;
    }

    private static String count(Long n) { return n == null ? UNKNOWN : String.format(ZH, "%,d", n); }

    private static String percentLabel(Double n) {
        return n == null ? UNKNOWN : String.format(ZH, n == Math.rint(n) ? "%.0f%%" : "%.1f%%", n);
    }

    private static String sizeCompact(Long n) {
        if (n == null) return UNKNOWN;
        String[] units = {"B", "KB", "MB", "GB", "TB", "PB"};
        int idx = 0;
        double value = n;
        while (value >= 1024 && idx < units.length - 1) { value /= 1024; idx++; }
        return String.format(ZH, value >= 100 || value == Math.rint(value) ? "%.0f %s" : "%.1f %s", value, units[idx]);
    }

    private static String formatTtl(Long ttl, long elapsed) {
        if (ttl == null) return UNKNOWN;
        long ms = Math.max(0, ttl - elapsed);
        long seconds = (ms + 999) / 1000;
        return ms == 0 ? "已过期" : String.format(ZH, "%02d:%02d:%02d",
                seconds / 3600, seconds / 60 % 60, seconds % 60);
    }

    private ScrollView makeScroll() {
        ScrollView scroll = new ScrollView(this);
        scroll.setVerticalScrollBarEnabled(false);
        scroll.setClipToPadding(false);
        scroll.setOverScrollMode(View.OVER_SCROLL_IF_CONTENT_SCROLLS);
        return scroll;
    }

    private LinearLayout makeBody() {
        LinearLayout body = s.stack(false);
        body.setPadding(dp(12), dp(28), dp(12), dp(14));
        return body;
    }

    private void addPageTitle(LinearLayout body, String text, float sp, int bottomMarginDp) {
        TextView title = s.text(text, sp, s.ink, 400);
        title.setAccessibilityHeading(true);
        title.setMaxLines(1);
        title.setEllipsize(TextUtils.TruncateAt.END);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
        lp.setMarginStart(dp(16));
        lp.bottomMargin = dp(bottomMarginDp);
        body.addView(title, lp);
    }

    private void add(LinearLayout parent, View child, int topDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
        lp.topMargin = dp(topDp);
        parent.addView(child, lp);
    }

    private void fill(View child, LinearLayout parent, int startDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        lp.setMarginStart(dp(startDp));
        parent.addView(child, lp);
    }

    private int dp(int n) { return s.dp(n); }
    private void toast(String text) { Toast.makeText(this, text, Toast.LENGTH_SHORT).show(); }
}
