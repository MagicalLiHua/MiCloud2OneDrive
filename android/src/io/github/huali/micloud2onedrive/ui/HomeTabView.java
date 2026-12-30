package io.github.huali.micloud2onedrive.ui;

import android.graphics.Typeface;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

import java.util.ArrayList;
import java.util.List;

import io.github.huali.micloud2onedrive.ManagerActivity;
import io.github.huali.micloud2onedrive.ManagerActivity.Host;
import io.github.huali.micloud2onedrive.ManagerActivity.UiState;
import io.github.huali.micloud2onedrive.ui.DashboardClient.Health;
import io.github.huali.micloud2onedrive.ui.DashboardClient.Service;
import io.github.huali.micloud2onedrive.ui.DashboardClient.ServiceStatus;

import static android.view.ViewGroup.LayoutParams.MATCH_PARENT;
import static android.view.ViewGroup.LayoutParams.WRAP_CONTENT;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.AMBER;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.BLUE;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.GREEN;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.RED;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.Glyph.*;

/** Tab 1: Home / 模块 Control Center. Pure view code; all effects cross Host. */
public final class HomeTabView {
    private final Host host;
    private final MiuixStyle s;
    private UiState state;

    public HomeTabView(Host host) {
        this.host = host;
        this.s = host.uiStyle();
    }

    public View build() {
        state = host.uiState();
        ScrollView scroll = host.makeScroll();
        LinearLayout body = host.makeBody();
        scroll.addView(body, new FrameLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT));
        addTitle(body, "MiCloud2OneDrive", 29.5f, 14);
        host.add(body, buildHeroCard(), 0);
        if (state.showProxyWarning) host.add(body, healingBanner("独立代理未运行",
                "当前已配置代理通道，核心请求可能失败", "拉起代理", AMBER,
                () -> host.onToggleProxy(true)), 8);
        if (state.showAuthWarning) host.add(body, healingBanner("云端授权即将到期",
                "请重新授权以避免同步中断", "去重新授权", BLUE,
                host::onShowOAuthDialog), 8);
        host.add(body, buildNetworkSwitchCard(), 10);

        Long liveItems = state.sample.count("gallery.liveItems");
        Long freeBytes = state.sample.count("quota.freeBytes");
        Long totalBytes = state.sample.count("quota.totalBytes");
        Long usedBytes = state.sample.count("quota.usedBytes");
        LinearLayout kpiRow = s.stack(true);
        kpiRow.addView(buildKpiCard("已同步", ManagerActivity.count(liveItems),
                liveItems == null ? s.secondary : s.ink, v -> host.onShowSyncSheet()),
                new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f));
        boolean showFree = state.sample.ready() && freeBytes != null;
        LinearLayout right = buildKpiCard(showFree ? "云端剩余" : "已适配",
                showFree ? ManagerActivity.sizeCompact(freeBytes) : "7", s.ink, v -> {
                    if (showFree) host.onShowSyncSheet(); else host.onGoApps();
                });
        LinearLayout.LayoutParams rightLp = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        rightLp.setMarginStart(host.dp(12));
        kpiRow.addView(right, rightLp);
        host.add(body, kpiRow, 10);

        if (state.sample.ready() && totalBytes != null && totalBytes > 0 && usedBytes != null) {
            LinearLayout qCard = s.surface(18);
            qCard.setPadding(host.dp(18), host.dp(13), host.dp(18), host.dp(13));
            LinearLayout qHead = s.stack(true);
            host.fill(s.text("云端空间", 13, s.secondary, 500), qHead, 0);
            double pct = Math.max(0d, Math.min(100d, (usedBytes * 100d) / totalBytes));
            qHead.addView(s.text(ManagerActivity.sizeCompact(usedBytes) + " / "
                    + ManagerActivity.sizeCompact(totalBytes) + "  ("
                    + ManagerActivity.percentLabel(pct) + ")", 12.5f, s.ink, 550));
            host.add(qCard, qHead, 0);
            host.add(qCard, ControlWidgets.progressBar(s, (float) (pct / 100d),
                    pct >= 90d ? RED : pct >= 75d ? AMBER : BLUE), 8);
            s.clickable(qCard, 18, v -> host.onShowSyncSheet());
            host.add(body, qCard, 10);
        }

        LinearLayout qRow1 = s.stack(true);
        qRow1.addView(ControlWidgets.actionTile(s, "一键测速",
                state.adminStatusOk ? "测试节点与握手延迟" : "需连接核心", BLUE,
                v -> host.onShowNetProbeDialog()), new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f));
        LinearLayout.LayoutParams gap1 = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        gap1.setMarginStart(host.dp(10));
        qRow1.addView(ControlWidgets.actionTile(s, "导入代理",
                state.proxyInstalled ? (state.proxyNodes > 0 ? state.proxyNodes + " 节点 · 无 TUN" : "重新提取节点")
                        : "Clash / FlClash 盲导入", GREEN,
                v -> host.onShowProxyImportSheet()), gap1);
        host.add(body, qRow1, 10);

        LinearLayout qRow2 = s.stack(true);
        qRow2.addView(ControlWidgets.actionTile(s, state.cacheBusy ? "清空中…" : "清理缓存",
                state.adminStatusOk && state.cacheBytes >= 0 ? "当前 " + ManagerActivity.sizeCompact(state.cacheBytes)
                        : "缩略图与视频缓存", AMBER, v -> host.onClearCache()),
                new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f));
        LinearLayout.LayoutParams gap2 = new LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f);
        gap2.setMarginStart(host.dp(10));
        qRow2.addView(ControlWidgets.actionTile(s, "复制诊断", "一键生成脱敏摘要", s.secondary,
                v -> host.onCopySummary()), gap2);
        host.add(body, qRow2, 10);

        host.add(body, buildServicesCard(), 10);
        LinearLayout info = s.surface(18);
        info.setPadding(host.dp(20), host.dp(14), host.dp(20), host.dp(14));
        addInfoItem(info, "同步模式", state.modeSummary, true);
        if (state.hasGalleryStatus) addInfoItem(info, "相册同步", state.gallerySummary, false);
        addInfoItem(info, "模块版本", state.version + " · API " + android.os.Build.VERSION.SDK_INT, false);
        addInfoItem(info, "设备型号", state.deviceModel, false);
        host.add(body, info, 10);

        LinearLayout guide = s.surface(18);
        guide.setOrientation(LinearLayout.HORIZONTAL); guide.setGravity(Gravity.CENTER_VERTICAL);
        guide.setPadding(host.dp(20), host.dp(14), host.dp(16), host.dp(14));
        LinearLayout guideText = s.stack(false);
        host.add(guideText, s.text("使用说明", 15, s.ink, 500), 0);
        host.add(guideText, s.text("查看模块使用与恢复步骤", 13, s.secondary, 400), 2);
        host.fill(guideText, guide, 0);
        guide.addView(s.icon(ARROW, s.secondary), host.dp(18), host.dp(18));
        s.clickable(guide, 18, v -> host.onShowGuideSheet());
        host.add(body, guide, 10);
        return scroll;
    }

    private View healingBanner(String title, String subtitle, String action, int color, final Runnable run) {
        LinearLayout card = s.surface(16);
        card.setBackground(s.rounded(s.tint(color), 16));
        card.setPadding(host.dp(16), host.dp(11), host.dp(12), host.dp(11));
        View dot = new View(host.uiActivity());
        dot.setBackground(s.rounded(color, 99));
        card.addView(dot, new LinearLayout.LayoutParams(host.dp(8), host.dp(8)));
        LinearLayout text = s.stack(false);
        host.add(text, s.text(title, 14.5f, s.ink, 600), 0);
        host.add(text, s.text(subtitle, 12, s.secondary, 400), 2);
        host.fill(text, card, 10);
        TextView button = ControlWidgets.pillButton(s, action, s.tint(color), s.onTint(color), true,
                v -> run.run());
        card.addView(button, new LinearLayout.LayoutParams(WRAP_CONTENT, WRAP_CONTENT));
        return card;
    }

    private View buildHeroCard() {
        int bg, glyphColor, titleColor, subColor; String headline, subtitle; MiuixStyle.Watermark wm;
        if (state.request) {
            bg=s.heroAmberBg; glyphColor=s.heroAmberGlyph; titleColor=s.heroAmberInk; subColor=s.heroAmberSub;
            headline="连接中"; subtitle="正在请求只读状态…"; wm=MiuixStyle.Watermark.CLOCK;
        } else if (state.sample.ready()) {
            boolean mDown = Boolean.FALSE.equals(state.sample.flag("services.micloudd.ok"));
            boolean cDown = Boolean.FALSE.equals(state.sample.flag("services.cloudpierd.ok"));
            if (Boolean.TRUE.equals(state.sample.marker()) || Boolean.TRUE.equals(state.sample.flag("sync.killSwitch"))) {
                bg=s.heroAmberBg; glyphColor=s.heroAmberGlyph; titleColor=s.heroAmberInk; subColor=s.heroAmberSub;
                headline="已暂停"; subtitle="紧急暂停已生效，当前保持只读"; wm=MiuixStyle.Watermark.PAUSE;
            } else if (mDown || cDown) {
                bg=s.heroRedBg; glyphColor=s.heroRedGlyph; titleColor=s.heroRedInk; subColor=s.heroRedSub;
                headline="服务离线"; subtitle="部分守护进程异常，轻点重试"; wm=MiuixStyle.Watermark.ALERT;
            } else {
                bg=s.heroMintBg; glyphColor=s.heroMintGlyph; titleColor=s.heroMintInk; subColor=s.heroMintSub;
                headline="工作中"; subtitle=state.sample.unifiedCore() ? "一体化核心运行正常" : "云服务与网关运行正常";
                wm=MiuixStyle.Watermark.CHECK;
            }
        } else if (state.sample.state() == DashboardClient.State.OFFLINE) {
            bg=s.heroRedBg; glyphColor=s.heroRedGlyph; titleColor=s.heroRedInk; subColor=s.heroRedSub;
            headline="服务离线"; subtitle="未检测到本机服务，轻点重试"; wm=MiuixStyle.Watermark.ALERT;
        } else {
            bg=s.heroAmberBg; glyphColor=s.heroAmberGlyph; titleColor=s.heroAmberInk; subColor=s.heroAmberSub;
            headline="待连接";
            switch (state.sample.state()) {
                case DENIED: subtitle="未获 Root 授权，轻点重试"; break;
                case TIMEOUT: subtitle="连接超时，轻点重试"; break;
                case INVALID: subtitle="状态格式不兼容，轻点重试"; break;
                case UNAVAILABLE: subtitle="服务暂不可用，轻点重试"; break;
                default: subtitle="轻点此处连接并查看状态"; break;
            }
            wm=MiuixStyle.Watermark.CLOCK;
        }
        FrameLayout hero = new FrameLayout(host.uiActivity());
        hero.setBackground(s.rounded(bg, 18)); hero.setMinimumHeight(host.dp(120)); s.clipRounded(hero, 18);
        View watermark = s.watermark(wm, glyphColor);
        FrameLayout.LayoutParams wmLp = new FrameLayout.LayoutParams(host.dp(118), host.dp(118), Gravity.BOTTOM|Gravity.END);
        wmLp.rightMargin=-host.dp(12); wmLp.bottomMargin=-host.dp(24); hero.addView(watermark, wmLp);
        LinearLayout content=s.stack(false); content.setPadding(host.dp(20),host.dp(16),host.dp(88),host.dp(14));
        TextView head=s.text(headline,21.5f,titleColor,550); head.setAccessibilityHeading(true); host.add(content,head,0);
        host.add(content,s.text(subtitle,13.5f,subColor,400),4);
        String engine=!state.sample.ready()?"m2od-core / micloudd":state.sample.unifiedCore()?"m2od-core":"micloudd";
        String foot=state.sample.ready()&&state.sampleTime!=null?state.providerLabel+" · "+engine+" · "+state.sampleTime:state.providerLabel+" · "+engine;
        host.add(content,s.text(foot,12.5f,subColor,450),10);
        LinearLayout actions=s.stack(true); int pillBg=s.dark?0x33ffffff:0x18000000;
        if (state.runtimeLoaded&&state.coreRunning) {
            actions.addView(ControlWidgets.pillButton(s,state.serviceBusy?"处理中…":"重启核心",pillBg,titleColor,!state.serviceBusy,v->host.onManageCore(true)));
            LinearLayout.LayoutParams stop=new LinearLayout.LayoutParams(WRAP_CONTENT,WRAP_CONTENT); stop.setMarginStart(host.dp(8));
            actions.addView(ControlWidgets.pillButton(s,"停止",pillBg,titleColor,!state.serviceBusy,v->host.onManageCore(false)),stop);
        } else if (state.runtimeLoaded) actions.addView(ControlWidgets.pillButton(s,state.serviceBusy?"启动中…":"启动核心",pillBg,titleColor,!state.serviceBusy,v->host.onManageCore(true)));
        else actions.addView(ControlWidgets.pillButton(s,"连接并刷新",pillBg,titleColor,true,v->{host.onRefresh(true);host.onRefreshRuntime(true);}));
        host.add(content,actions,12); hero.addView(content,new FrameLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));
        hero.setContentDescription(headline+"，"+subtitle); s.clickable(hero,18,v->{host.onRefresh(true);host.onRefreshRuntime(true);});
        return hero;
    }

    private View buildNetworkSwitchCard() {
        LinearLayout card=s.surface(18); card.setPadding(host.dp(18),host.dp(14),host.dp(18),host.dp(14));
        LinearLayout head=s.stack(true); host.fill(s.text("网络通道",14.5f,s.ink,600),head,0);
        int active=!state.adminStatusOk?-1:state.netHasProxy?2:state.netAccelerated?1:0;
        String label=active==2?"代理中":active==1?"DoH 加速":active==0?"系统直连":"未连接";
        head.addView(s.pill(state.netQuickBusy?"切换中…":label,active==2?GREEN:active==1?BLUE:active==0?AMBER:s.secondary)); host.add(card,head,0);
        host.add(card,ControlWidgets.segmented(host.uiActivity(),s,new String[]{"直连","DoH 加速","独立代理"},active,
                state.adminStatusOk&&!state.netQuickBusy&&!state.proxyBusy,host::onSwitchNetworkMode),10);
        String hint=active==2?"仅代理 OneDrive/微软流量（含缩略图），不占 VPN 槽位":active==1?"通过加密 DNS 与优选 IP 加速国内直连":active==0?"使用系统默认 DNS 直连（切到「独立代理」可大幅提速大视频）":"连接核心后可一键切换网络通道";
        host.add(card,s.text(hint,12f,s.secondary,400),8); return card;
    }

    private LinearLayout buildKpiCard(String label,String value,int color,View.OnClickListener click){
        LinearLayout box=s.surface(18); box.setPadding(host.dp(19),host.dp(14),host.dp(19),host.dp(14));
        host.add(box,s.text(label,13.5f,s.secondary,400),0); host.add(box,s.number(value,28,color,650),6); s.clickable(box,18,click); return box;
    }
    private void addInfoItem(LinearLayout p,String title,String value,boolean first){host.add(p,s.text(title,14.5f,s.ink,500),first?0:11);host.add(p,s.text(value,13,s.secondary,400),2);}

    private View buildServicesCard(){
        LinearLayout card=s.surface(18);card.setPadding(host.dp(20),host.dp(16),host.dp(20),host.dp(17));
        TextView title=s.text("各服务运行状况",17,s.ink,600);title.setAccessibilityHeading(true);host.add(card,title,0);
        for(Service service:Service.values()){
            ServiceStatus status=state.sample.service(service); LinearLayout row=s.stack(false);row.setScreenReaderFocusable(true);
            LinearLayout header=s.stack(true), identity=s.stack(true); identity.addView(s.text(service.label,15,s.ink,500));
            TextView backend=s.text(service.oneDrive?state.providerLabel:"小米原生",11,service.oneDrive?s.onTint(BLUE):s.subInk,500);
            backend.setBackground(s.rounded(service.oneDrive?s.tint(BLUE):s.hairline,6));backend.setPadding(host.dp(6),host.dp(2),host.dp(6),host.dp(2));
            LinearLayout.LayoutParams badge=new LinearLayout.LayoutParams(WRAP_CONTENT,WRAP_CONTENT);badge.setMarginStart(host.dp(8));identity.addView(backend,badge);host.fill(identity,header,0);
            TextView pill=host.healthPill(status==null?Health.UNKNOWN:status.health);pill.setMinWidth(host.dp(56));header.addView(pill);host.add(row,header,0);
            host.add(row,s.text("上次成功  "+(status==null||status.lastSuccess.isEmpty()?"—":status.lastSuccess),12.5f,s.secondary,400),3);
            if(service==Service.GALLERY){List<String> stats=new ArrayList<>();Long items=state.sample.count("gallery.liveItems"),pending=state.sample.count("gallery.pendingItems"),albums=state.sample.count("gallery.albums");if(items!=null)stats.add("已同步 "+ManagerActivity.count(items));if(pending!=null)stats.add("待处理 "+ManagerActivity.count(pending));if(albums!=null)stats.add("相册 "+ManagerActivity.count(albums));if(!stats.isEmpty())host.add(row,s.text(TextUtils.join(" · ",stats),13,s.subInk,400),4);}
            host.add(card,row,14);
        } return card;
    }

    private void addTitle(LinearLayout body,String text,float sp,int bottom){TextView title=s.text(text,sp,s.ink,400);title.setAccessibilityHeading(true);title.setMaxLines(1);title.setEllipsize(TextUtils.TruncateAt.END);LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT);lp.setMarginStart(host.dp(16));lp.bottomMargin=host.dp(bottom);body.addView(title,lp);}
}
