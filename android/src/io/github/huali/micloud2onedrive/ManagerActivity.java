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
import io.github.huali.micloud2onedrive.ui.ManagerSheets;
import io.github.huali.micloud2onedrive.ui.NativeAlbumsSync;
import io.github.huali.micloud2onedrive.ui.HomeTabView;
import io.github.huali.micloud2onedrive.ui.AppsTabView;
import io.github.huali.micloud2onedrive.ui.SettingsTabView;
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

    public static final class AppEntry {
        public final String name, pkg, role;
        public final Glyph fallbackGlyph;
        public final boolean excluded;
        public final int badgeColor;
        public boolean installed;
        public String versionName;
        public Drawable icon;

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

    // Foreground-only warm-up retry for partial dashboard snapshots.
    private int dashboardRetryCount;
    private final Runnable dashboardRetry = () -> {
        if (!started || dashboardRetryCount >= 2) return;
        refresh(false);
    };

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
    private boolean galleryAllowChanges, galleryOwnerEdits, netQuickBusy, galleryOptBusy, albumsBusy;
    private long galleryMaxFileBytes = -1L;

    private final Host viewHost = new Host() {
        public Activity uiActivity() { return ManagerActivity.this; }
        public MiuixStyle uiStyle() { return s; }
        public UiState uiState() { return buildUiState(); }
        public int dp(int n) { return ManagerActivity.this.dp(n); }
        public ScrollView makeScroll() { return ManagerActivity.this.makeScroll(); }
        public LinearLayout makeBody() { return ManagerActivity.this.makeBody(); }
        public void add(LinearLayout p, View v, int top) { ManagerActivity.this.add(p, v, top); }
        public void fill(View v, LinearLayout p, int start) { ManagerActivity.this.fill(v, p, start); }
        public TextView healthPill(Health h) { return healthPillInternal(h); }
        public void onRefresh(boolean m) { refresh(m); }
        public void onRefreshRuntime(boolean m) { refreshRuntime(m); }
        public void onGoApps() { ManagerActivity.this.onGoApps(); }
        public void onSearchQueryChanged(String q) { ManagerActivity.this.onSearchQueryChanged(q); }
        public void onSetLive(boolean enabled) { live = enabled; }
        public void onShowSyncSheet() { showSyncSheet(); }
        public void onShowAlertsSheet() { showAlertsSheet(); }
        public void onShowDiagnosticsSheet() { showDiagnosticsSheet(); }
        public void onShowGuideSheet() { showUsageSheet(); }
        public void onShowAboutSheet() { showAboutSheet(); }
        public void onShowProxyImportSheet() { showProxyImportSheet(); }
        public void onShowProxySheet() { showProxySheet(); }
        public void onShowCoreActionSheet() { showCoreActionSheet(); }
        public void onShowAppSheet(AppEntry e) { showAppSheet(e); }
        public void onShowOAuthDialog() { ManagerActivity.this.onShowOAuthDialog(); }
        public void onShowNetProbeDialog() { ManagerActivity.this.onShowNetProbeDialog(); }
        public void onManageCore(boolean start) { manageCore(start); }
        public void onToggleProxy(boolean enable) { toggleProxyInline(enable); }
        public void onToggleOwnerEdits(boolean enable) { toggleOwnerEdits(enable); }
        public void onRefreshNativeAlbums() { refreshNativeAlbums(); }
        public void onSwitchNetworkMode(int mode) { switchNetworkMode(mode); }
        public void onApplyNetDialQuick(long a,int b,long c,String d,boolean e,String f) { applyNetDialQuick(a,b,c,d,e,f); }
        public void onClearCache() { clearCache(); }
        public void onCopySummary() { copySummary(); }
        public void onOpenScope() { openScope(); }
        public void onRunProxyImport(String a,File b) { runProxyImport(a,b); }
        public void onOpenProxyYamlPicker() { openProxyYamlPicker(); }
        public void onRunProxyControl(String a) { runProxyControl(a); }
        public void presentSheet(Dialog d) { ManagerActivity.this.presentSheet(d); }
        public void dismissSheet() { dismissActiveSheet(); }
        public String safeAdminSnapshot() { return buildSafeAdminSnapshot(); }
        public void toast(String text) { ManagerActivity.this.toast(text); }
    };

    /** Public, immutable-at-render-time dashboard/runtime state consumed by tab views and sheets. */
    public static final class UiState {
        public DashboardClient sample;
        public boolean request, started, live, serviceBusy, cacheBusy;
        public long sampledAt;
        public String sampleTime, version, searchQuery;
        public double previousPercent;
        public List<AppEntry> apps;
        public int bottomInset;
        public boolean runtimeLoaded, runtimeLoading, runtimeDenied, runtimeTimedOut;
        public boolean coreBinPresent, coreRunning, coreAutostart, coreKeyPresent;
        public boolean proxyInstalled, proxyRunning, proxyDisabled, proxyBusy;
        public int proxyNodes;
        public boolean adminStatusOk;
        public long runtimeSampledAt;
        public String runtimeSampleTime, coreVersion, coreProvider;
        public boolean authConfigured, authHasRefresh, authHasClientId;
        public String authSource;
        public long authTtlMs, authFetchedAt;
        public boolean webdavConfigured, webdavHasPassword;
        public long cacheBytes, cacheMaxBytes, cacheItems;
        public double cacheHitRatio;
        public boolean cacheMediaEnabled, cacheStateEnabled;
        public String configRegion;
        public long netChunkBytes, netCacheMaxBytes;
        public int netConcurrency, netCandidateHosts, netProbeTimeoutMs;
        public String netDohPreset;
        public boolean netHasDoH, netHasProxy;
        public String galleryConfiguredMode, galleryEffectiveMode, galleryReason;
        public boolean galleryAllowChanges, galleryOwnerEdits, netQuickBusy, galleryOptBusy, albumsBusy;
        public long galleryMaxFileBytes;
        public boolean netAccelerated, cloudConfigured, authExpiredNoRefresh, hasGalleryStatus;
        public String providerLabel, gallerySummary, modeSummary, deviceModel, connectionHint;
        public String netSummaryValue, netRowSubtitle, oneDriveTtlSubtitle;
        public boolean showProxyWarning, showAuthWarning;
    }

    /** Host boundary for focused UI classes. No static singleton or Activity reference is retained by them. */
    public interface Host {
        Activity uiActivity();
        MiuixStyle uiStyle();
        UiState uiState();
        int dp(int n);
        ScrollView makeScroll();
        LinearLayout makeBody();
        void add(LinearLayout parent, View child, int topDp);
        void fill(View child, LinearLayout parent, int startDp);
        TextView healthPill(Health health);
        void onRefresh(boolean manual);
        void onRefreshRuntime(boolean manual);
        void onGoApps();
        void onSearchQueryChanged(String query);
        void onSetLive(boolean enabled);
        void onShowSyncSheet();
        void onShowAlertsSheet();
        void onShowDiagnosticsSheet();
        void onShowGuideSheet();
        void onShowAboutSheet();
        void onShowProxyImportSheet();
        void onShowProxySheet();
        void onShowCoreActionSheet();
        void onShowAppSheet(AppEntry entry);
        void onShowOAuthDialog();
        void onShowNetProbeDialog();
        void onManageCore(boolean start);
        void onToggleProxy(boolean enable);
        void onToggleOwnerEdits(boolean enable);
        void onRefreshNativeAlbums();
        void onSwitchNetworkMode(int mode);
        void onApplyNetDialQuick(long chunkBytes, int concurrency, long cacheMax,
                                 String dohPreset, boolean clearProxy, String okMsg);
        void onClearCache();
        void onCopySummary();
        void onOpenScope();
        void onRunProxyImport(String sourceMode, File stagedYaml);
        void onOpenProxyYamlPicker();
        void onRunProxyControl(String action);
        void presentSheet(Dialog dialog);
        void dismissSheet();
        String safeAdminSnapshot();
        void toast(String text);
    }

    private UiState buildUiState() {
        UiState out = new UiState();
        out.sample = sample; out.request = request != null; out.started = started; out.live = live;
        out.serviceBusy = serviceBusy; out.cacheBusy = cacheBusy; out.sampledAt = sampledAt;
        out.sampleTime = sampleTime; out.version = version; out.searchQuery = searchQuery;
        out.previousPercent = previousPercent; out.apps = new ArrayList<>(apps); out.bottomInset = bottomInset;
        out.runtimeLoaded = runtimeLoaded; out.runtimeLoading = runtimeLoading; out.runtimeDenied = runtimeDenied;
        out.runtimeTimedOut = runtimeTimedOut; out.coreBinPresent = coreBinPresent; out.coreRunning = coreRunning;
        out.coreAutostart = coreAutostart; out.coreKeyPresent = coreKeyPresent; out.proxyInstalled = proxyInstalled;
        out.proxyRunning = proxyRunning; out.proxyDisabled = proxyDisabled; out.proxyBusy = proxyBusy;
        out.proxyNodes = proxyNodes; out.adminStatusOk = adminStatusOk; out.runtimeSampledAt = runtimeSampledAt;
        out.runtimeSampleTime = runtimeSampleTime; out.coreVersion = coreVersion; out.coreProvider = coreProvider;
        out.authConfigured = authConfigured; out.authHasRefresh = authHasRefresh; out.authHasClientId = authHasClientId;
        out.authSource = authSource; out.authTtlMs = authTtlMs; out.authFetchedAt = authFetchedAt;
        out.webdavConfigured = webdavConfigured; out.webdavHasPassword = webdavHasPassword;
        out.cacheBytes = cacheBytes; out.cacheMaxBytes = cacheMaxBytes; out.cacheItems = cacheItems;
        out.cacheHitRatio = cacheHitRatio; out.cacheMediaEnabled = cacheMediaEnabled; out.cacheStateEnabled = cacheStateEnabled;
        out.configRegion = configRegion; out.netChunkBytes = netChunkBytes; out.netCacheMaxBytes = netCacheMaxBytes;
        out.netConcurrency = netConcurrency; out.netCandidateHosts = netCandidateHosts; out.netProbeTimeoutMs = netProbeTimeoutMs;
        out.netDohPreset = netDohPreset; out.netHasDoH = netHasDoH; out.netHasProxy = netHasProxy;
        out.galleryConfiguredMode = galleryConfiguredMode; out.galleryEffectiveMode = galleryEffectiveMode;
        out.galleryReason = galleryReason; out.galleryAllowChanges = galleryAllowChanges; out.galleryOwnerEdits = galleryOwnerEdits;
        out.netQuickBusy = netQuickBusy; out.galleryOptBusy = galleryOptBusy; out.albumsBusy = albumsBusy; out.galleryMaxFileBytes = galleryMaxFileBytes;
        out.netAccelerated = isNetAccelerated(); out.cloudConfigured = cloudConfigured();
        out.authExpiredNoRefresh = authExpiredNoRefresh(); out.hasGalleryStatus = hasGalleryStatus();
        out.providerLabel = providerLabel(); out.gallerySummary = gallerySummary(); out.modeSummary = modeSummary();
        out.deviceModel = deviceModel(); out.connectionHint = connectionHint(); out.netSummaryValue = netSummaryValue();
        out.netRowSubtitle = netRowSubtitle(); out.oneDriveTtlSubtitle = oneDriveTtlSubtitle();
        out.showProxyWarning = runtimeLoaded && coreRunning && proxyInstalled && !proxyRunning && netHasProxy;
        out.showAuthWarning = false;
        if (sample.ready() && sample.alerts() != null) {
            for (DashboardClient.Alert alert : sample.alerts()) {
                if (alert.code == DashboardClient.Code.AUTH_TTL) { out.showAuthWarning = true; break; }
            }
        }
        return out;
    }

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
        resetDashboardRetry();
        if (request != null) {
            request.cancel(true);
            request = null;
        }
        if (redraw) renderPage(false);
        super.onStop();
    }

    @Override protected void onDestroy() {
        dismissActiveSheet();
        statusWorker.shutdownNow();
        worker.shutdownNow();
        ui.removeCallbacks(dashboardRetry);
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
        if (!started) return;
        if (manual) resetDashboardRetry();
        if (request != null) return;
        final int current = ++generation;
        request = statusWorker.submit(() -> {
            DashboardClient value = DashboardClient.fetch();
            long stamp = SystemClock.elapsedRealtime();
            ui.post(() -> {
                if (generation != current || !started || isFinishing() || isDestroyed()) return;
                request = null;
                previousPercent = percent();
                sample = value;
                if (sample.ready() && sample.count("gallery.liveItems") != null
                        && sample.count("quota.freeBytes") != null) {
                    resetDashboardRetry();
                } else if (sample.ready()) {
                    scheduleDashboardRetry();
                } else {
                    resetDashboardRetry();
                }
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

    private void scheduleDashboardRetry() {
        if (!started || dashboardRetryCount >= 2) return;
        ui.removeCallbacks(dashboardRetry);
        long delay = dashboardRetryCount == 0 ? 2500L : 5000L;
        dashboardRetryCount++;
        ui.postDelayed(dashboardRetry, delay);
    }

    private void resetDashboardRetry() {
        dashboardRetryCount = 0;
        ui.removeCallbacks(dashboardRetry);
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

    // UI tabs are intentionally kept in focused classes; this activity owns only coordination.
    private View buildModuleTab() { return new HomeTabView(viewHost).build(); }
    private View buildAppsTab() { return new AppsTabView(viewHost).build(); }
    private View buildSettingsTab() { return new SettingsTabView(viewHost).build(); }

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

    private void refreshNativeAlbums() {
        if (albumsBusy) return;
        albumsBusy = true;
        renderPage(false);
        final String pkg = getPackageName();
        worker.execute(() -> {
            NativeAlbumsSync.Result res = NativeAlbumsSync.refreshOnDevice(pkg);
            ui.post(() -> {
                albumsBusy = false;
                if (!started || isFinishing() || isDestroyed()) return;
                if (res.ok) {
                    toast("已刷新 " + res.count + " 个自动同步相册（免电脑）");
                } else {
                    toast("刷新相册同步开关失败（" + res.code + "）");
                }
                refresh(false);
                refreshRuntime(false);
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

    private void showCoreActionSheet() { sheets().showCoreActionSheet(); }
    private void showCacheSheet() { sheets().showCacheSheet(); }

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
                if (!started || isFinishing() || isDestroyed()) return;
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
            if (!started || isFinishing() || isDestroyed()) return;
            toast(message);
            if (refreshNow) refreshRuntime(false);
        });
    }

    private ManagerSheets sheets() {
        return new ManagerSheets(viewHost);
    }

    private void openProxyYamlPicker() {
        dismissActiveSheet();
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
        dismissActiveSheet();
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
        dismissActiveSheet();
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


    private void showAppSheet(AppEntry entry) { sheets().showAppSheet(entry); }
    private void showProxySheet() { sheets().showProxySheet(); }
    private void showProxyImportSheet() { sheets().showProxyImportSheet(); }
    private void showSyncSheet() { sheets().showSyncSheet(); }
    private void showAlertsSheet() { sheets().showAlertsSheet(); }
    private void showDiagnosticsSheet() { sheets().showDiagnosticsSheet(); }
    private void showUsageSheet() { sheets().showGuideSheet(); }
    private void showAboutSheet() { sheets().showAboutSheet(); }

    // ==================== ACTIONS & HELPERS ====================

    private TextView sheetNote(String text) {
        TextView v = s.text(text, 13, s.secondary, 400);
        v.setLineSpacing(dp(4), 1.08f);
        return v;
    }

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

    public static String count(Long n) { return n == null ? UNKNOWN : String.format(ZH, "%,d", n); }

    public static String percentLabel(Double n) {
        return n == null ? UNKNOWN : String.format(ZH, n == Math.rint(n) ? "%.0f%%" : "%.1f%%", n);
    }

    public static String sizeCompact(Long n) {
        if (n == null) return UNKNOWN;
        String[] units = {"B", "KB", "MB", "GB", "TB", "PB"};
        int idx = 0;
        double value = n;
        while (value >= 1024 && idx < units.length - 1) { value /= 1024; idx++; }
        return String.format(ZH, value >= 100 || value == Math.rint(value) ? "%.0f %s" : "%.1f %s", value, units[idx]);
    }

    public static String formatTtl(Long ttl, long elapsed) {
        if (ttl == null) return UNKNOWN;
        long ms = Math.max(0, ttl - elapsed);
        long seconds = (ms + 999) / 1000;
        return ms == 0 ? "已过期" : String.format(ZH, "%02d:%02d:%02d",
                seconds / 3600, seconds / 60 % 60, seconds % 60);
    }

    public ScrollView makeScroll() {
        ScrollView scroll = new ScrollView(this);
        scroll.setVerticalScrollBarEnabled(false);
        scroll.setClipToPadding(false);
        scroll.setOverScrollMode(View.OVER_SCROLL_IF_CONTENT_SCROLLS);
        currentScroll = scroll;
        return scroll;
    }

    public LinearLayout makeBody() {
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

    public void add(LinearLayout parent, View child, int topDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT);
        lp.topMargin = dp(topDp);
        parent.addView(child, lp);
    }

    public void fill(View child, LinearLayout parent, int startDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        lp.setMarginStart(dp(startDp));
        parent.addView(child, lp);
    }

    public Activity uiActivity() { return this; }
    public MiuixStyle uiStyle() { return s; }
    public UiState uiState() { return buildUiState(); }
    public int dp(int n) { return s.dp(n); }
    public TextView healthPill(Health health) { return healthPillInternal(health); }
    private TextView healthPillInternal(Health health) {
        switch (health) {
            case OK: return s.pill("正常", GREEN);
            case SYNCING: return s.pill("同步中", BLUE);
            case WAITING: return s.pill("等待", AMBER);
            case ERROR: return s.pill("异常", RED);
            default: return s.pill(UNKNOWN, s.secondary);
        }
    }
    public void onRefresh(boolean manual) { refresh(manual); }
    public void onRefreshRuntime(boolean manual) { refreshRuntime(manual); }
    public void onSearchQueryChanged(String query) { searchQuery = query == null ? "" : query; }
    public void onSetLive(boolean enabled) { live = enabled; }
    public void onGoApps() {
        if (currentScroll != null) offsets[tab] = currentScroll.getScrollY();
        tab = 1; renderNav(); renderPage(true);
    }
    public void onShowSyncSheet() { showSyncSheet(); }
    public void onShowAlertsSheet() { showAlertsSheet(); }
    public void onShowDiagnosticsSheet() { showDiagnosticsSheet(); }
    public void onShowGuideSheet() { showUsageSheet(); }
    public void onShowAboutSheet() { showAboutSheet(); }
    public void onShowProxyImportSheet() { showProxyImportSheet(); }
    public void onShowProxySheet() { showProxySheet(); }
    public void onShowCoreActionSheet() { showCoreActionSheet(); }
    public void onShowAppSheet(AppEntry entry) { showAppSheet(entry); }
    public void onShowOAuthDialog() {
        presentSheet(SetupDialogs.showOAuthDialog(this, s, worker, bottomInset, coreProvider, configRegion,
                webdavHasPassword, this::onAdminConfigChanged));
    }
    public void onShowNetProbeDialog() {
        presentSheet(SetupDialogs.showNetProbeDialog(this, s, worker, bottomInset, this::onAdminConfigChanged));
    }
    public void onManageCore(boolean start) { manageCore(start); }
    public void onToggleProxy(boolean enable) { toggleProxyInline(enable); }
    public void onToggleOwnerEdits(boolean enable) { toggleOwnerEdits(enable); }
    public void onSwitchNetworkMode(int mode) { switchNetworkMode(mode); }
    public void onApplyNetDialQuick(long chunkBytes, int concurrency, long cacheMax,
                                               String dohPreset, boolean clearProxy, String okMsg) {
        applyNetDialQuick(chunkBytes, concurrency, cacheMax, dohPreset, clearProxy, okMsg);
    }
    public void onClearCache() { clearCache(); }
    public void onCopySummary() { copySummary(); }
    public void onOpenScope() { openScope(); }
    public void onRunProxyImport(String sourceMode, File stagedYaml) { runProxyImport(sourceMode, stagedYaml); }
    public void onOpenProxyYamlPicker() { openProxyYamlPicker(); }
    public void onRunProxyControl(String action) { runProxyControl(action); }
    public void presentSheet(Dialog dialog) {
        if (activeDialog != null) { try { activeDialog.dismiss(); } catch (RuntimeException ignored) {} }
        activeDialog = dialog;
        dialog.setOnDismissListener(d -> { if (activeDialog == d) activeDialog = null; });
        dialog.show();
    }
    public void dismissSheet() { dismissActiveSheet(); }
    private void dismissActiveSheet() {
        if (activeDialog != null) { try { activeDialog.dismiss(); } catch (RuntimeException ignored) {} activeDialog = null; }
    }
    public String safeAdminSnapshot() { return buildSafeAdminSnapshot(); }
    public void toast(String text) { Toast.makeText(this, text, Toast.LENGTH_SHORT).show(); }
}
