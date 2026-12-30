package io.github.huali.micloud2onedrive.ui;

import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

import io.github.huali.micloud2onedrive.ManagerActivity;
import io.github.huali.micloud2onedrive.ManagerActivity.Host;
import io.github.huali.micloud2onedrive.ManagerActivity.UiState;

import static android.view.ViewGroup.LayoutParams.MATCH_PARENT;
import static android.view.ViewGroup.LayoutParams.WRAP_CONTENT;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.AMBER;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.BLUE;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.GREEN;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.RED;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.Glyph.ARROW;
import io.github.huali.micloud2onedrive.ui.MiuixStyle.PillSwitch;

/** Tab 3: 设置. Inline toggles/chips stay in this class; effects remain in Host. */
public final class SettingsTabView {
    private final Host host; private final MiuixStyle s; private final UiState state;
    public SettingsTabView(Host host){this.host=host;this.s=host.uiStyle();this.state=host.uiState();}

    public View build(){
        ScrollView scroll=host.makeScroll(); LinearLayout body=host.makeBody(); scroll.addView(body,new android.widget.FrameLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));
        addTitle(body,"设置",31,16); host.add(body,healthStrip(),0);
        if(!state.runtimeLoaded||!state.coreRunning||!state.cloudConfigured)host.add(body,onboarding(),12);
        LinearLayout core=s.surface(18); cardTitle(core,"核心与同步");
        String coreSub=!state.runtimeLoaded?"点击右侧启动或安装本地核心":state.coreRunning?(state.adminStatusOk?"运行中"+(state.coreVersion!=null?" · "+state.coreVersion:"")+" · 点行更新/重启":"管理接口无响应 · 点行重启"):state.coreBinPresent?"已停止 · 拨开开关立即启动":"未安装 · 拨开开关一键部署";
        toggle(core,"核心服务",coreSub,state.runtimeLoaded&&state.coreRunning,!state.serviceBusy,()->host.onManageCore(!(state.runtimeLoaded&&state.coreRunning)),v->host.onShowCoreActionSheet());
        String storeText,storeSub;int storeColor;
        if(state.adminStatusOk&&state.cloudConfigured){if("webdav".equals(state.coreProvider)){storeText="WebDAV";storeColor=GREEN;storeSub="已配置 WebDAV 网盘 · 点此切换或修改";}else{storeText="OneDrive";storeColor=state.authExpiredNoRefresh?RED:GREEN;storeSub=state.oneDriveTtlSubtitle;}}
        else if(state.adminStatusOk){storeText="未连接";storeColor=s.secondary;storeSub="连接 OneDrive（推荐设备码）或 WebDAV 网盘";}else{storeText="未检测";storeColor=s.secondary;storeSub="支持微软设备码登录、PKCE、rclone 与 WebDAV";}
        pillRow(core,"云端存储账号",storeSub,storeText,storeColor,v->host.onShowOAuthDialog(),false);
        String proxySub=!state.runtimeLoaded?"点行管理或从 Clash / FlClash 导入":!state.proxyInstalled?"未安装 mihomo · 点行查看导入说明":state.proxyRunning?"无 TUN 防套娃"+(state.proxyNodes>0?" · "+state.proxyNodes+" 节点":"")+" · 点行重新导入":(state.proxyDisabled?"已暂停":"已停止")+(state.proxyNodes>0?" · "+state.proxyNodes+" 节点就绪":"");
        toggle(core,"独立代理（OneDrive）",proxySub,state.runtimeLoaded&&state.proxyInstalled&&state.proxyRunning,state.runtimeLoaded&&state.proxyInstalled&&!state.proxyBusy&&!state.netQuickBusy,()->host.onToggleProxy(!(state.runtimeLoaded&&state.proxyInstalled&&state.proxyRunning)),v->host.onShowProxySheet());
        String editSub=!state.adminStatusOk?"连接核心后可切换（重命名/移动/建相册同步云端账本）":state.galleryOwnerEdits?"已允许重命名、移动、复制与建/改相册（仅改账本不删原文件）":"仅同步上传与回收站；开启后允许重命名/移动/建相册";
        toggle(core,"相册编辑同步（OwnerEdits）",editSub,state.adminStatusOk&&state.galleryOwnerEdits,state.adminStatusOk&&!state.galleryOptBusy,()->host.onToggleOwnerEdits(!state.galleryOwnerEdits),null);
        row(core,state.albumsBusy?"正在刷新相册开关…":"刷新相册同步开关","手机端只读提取 Gallery 自动备份相册（自动跳过私密相册）",v->host.onRefreshNativeAlbums(),false);
        autoRefresh(core);host.add(body,core,12);

        LinearLayout tune=s.surface(18);cardTitle(tune,"传输与缓存调优");
        chips(tune,"上传分块","大网络波动选小块，稳定高速代理可选 5M / 10M",new String[]{"1.25M","2.5M","5M","10M"},chunkIndex(state.netChunkBytes),state.adminStatusOk&&!state.netQuickBusy,idx->{long[] v={1310720L,2621440L,5242880L,10485760L};host.onApplyNetDialQuick(v[idx],-1,-1L,null,false,"上传分块已切换为 "+new String[]{"1.25M","2.5M","5M","10M"}[idx]);});
        chips(tune,"下载并发","大视频并行 TCP 分片数（代理下推荐 4–8）",new String[]{"1","2","4","8"},concIndex(state.netConcurrency),state.adminStatusOk&&!state.netQuickBusy,idx->{int[] v={1,2,4,8};host.onApplyNetDialQuick(-1L,v[idx],-1L,null,false,"下载并发已切换为 "+v[idx]);});
        long max=state.netCacheMaxBytes>=0?state.netCacheMaxBytes:state.cacheMaxBytes;String hint=state.adminStatusOk&&state.cacheBytes>=0?"当前占用 "+ManagerActivity.sizeCompact(state.cacheBytes)+(state.cacheHitRatio>=0?" · 命中率 "+ManagerActivity.percentLabel(state.cacheHitRatio*100d):""):"缩略图与最近视频二次打开秒开";
        chips(tune,"媒体缓存上限",hint,new String[]{"关","100M","200M","500M"},cacheIndex(max),state.adminStatusOk&&!state.netQuickBusy,idx->{long[] v={0L,100L<<20,200L<<20,500L<<20};host.onApplyNetDialQuick(-1L,-1,v[idx],null,false,v[idx]==0L?"已关闭媒体缓存":"缓存上限已设为 "+new String[]{"关","100M","200M","500M"}[idx]);});
        row(tune,state.cacheBusy?"正在清空缓存…":"立即清空本地缓存","不删除手机相册或云端任何原文件",v->host.onClearCache(),false);host.add(body,tune,12);

        LinearLayout net=s.surface(18);cardTitle(net,"代理与高级网络");row(net,"从其他代理软件导入","盲提取 ClashMeta / FlClash / YAML 自动优化",v->host.onShowProxyImportSheet(),false);row(net,"网络优选与测速","自定义 DoH、代理地址与单节点延迟探测",v->host.onShowNetProbeDialog(),false);row(net,"备份策略与空间","查看同步模式、暂停状态与云端容量",v->host.onShowSyncSheet(),false);row(net,"健康检查与告警","查看授权到期时间、缓存状态与异常提醒",v->host.onShowAlertsSheet(),false);host.add(body,net,12);
        LinearLayout help=s.surface(18);cardTitle(help,"排查与帮助");row(help,"问题排查报告","查看脱敏状态数据，不包含账号和密码",v->host.onShowDiagnosticsSheet(),false);row(help,"复制脱敏摘要","一键复制用于反馈问题（不含隐私信息）",v->host.onCopySummary(),false);row(help,"使用说明","查看首次配置步骤与恢复方法",v->host.onShowGuideSheet(),false);row(help,"打开 LSPosed 作用域","在框架中查看或调整勾选应用",v->host.onOpenScope(),false);host.add(body,help,12);
        LinearLayout about=s.surface(18);row(about,"关于","版本 v"+state.version+" · MiCloud2OneDrive",v->host.onShowAboutSheet(),true);host.add(body,about,12);return scroll;
    }

    private View healthStrip(){LinearLayout bar=s.surface(16);bar.setOrientation(LinearLayout.HORIZONTAL);bar.setGravity(Gravity.CENTER_VERTICAL);bar.setPadding(host.dp(16),host.dp(11),host.dp(12),host.dp(11));View dot=new View(host.uiActivity());int c=!state.runtimeLoaded?s.secondary:(state.coreRunning&&state.adminStatusOk)?GREEN:state.coreRunning?RED:AMBER;dot.setBackground(s.rounded(c,99));bar.addView(dot,new LinearLayout.LayoutParams(host.dp(8),host.dp(8)));String text;if(state.runtimeLoading)text="正在刷新运行状态…";else if(!state.runtimeLoaded)text=state.runtimeDenied?"未获 Root 授权":"轻点刷新连接核心服务";else{text=(state.coreRunning&&state.adminStatusOk?"运行中":state.coreRunning?"接口异常":"已停止")+" · "+(state.adminStatusOk&&state.cloudConfigured?("webdav".equals(state.coreProvider)?"WebDAV":"OneDrive"):"未绑定网盘")+(state.runtimeSampleTime!=null?" · "+state.runtimeSampleTime:"");}TextView tv=s.text(text,13,s.ink,500);tv.setMaxLines(1);LinearLayout.LayoutParams tlp=new LinearLayout.LayoutParams(0,WRAP_CONTENT,1f);tlp.setMarginStart(host.dp(10));bar.addView(tv,tlp);bar.addView(ControlWidgets.pillButton(s,state.runtimeLoading?"刷新中":"刷新",s.trackBg,s.ink,!state.runtimeLoading,v->host.onRefreshRuntime(true)));s.clickable(bar,16,v->host.onRefreshRuntime(true));return bar;}

    private View onboarding(){LinearLayout card=s.surface(18);cardTitle(card,"快速开始 · 3 步完成配置");boolean a=state.runtimeLoaded&&state.coreRunning&&state.adminStatusOk,b=state.adminStatusOk&&state.cloudConfigured,c=state.adminStatusOk&&(state.netHasProxy||state.netAccelerated);step(card,1,a,"安装并启动核心服务",a?"核心服务已就绪并运行中":"首次使用需部署本地服务并开启自启",v->host.onShowCoreActionSheet());step(card,2,b,"连接 OneDrive 或 WebDAV",b?"已连接 "+state.providerLabel:"推荐使用微软设备码登录，避免回调报错",v->host.onShowOAuthDialog());step(card,3,c,"一键测速优选网络",c?"已启用加速配置："+state.netSummaryValue:"自动选择国内更快的 DNS 与连接线路",v->host.onShowNetProbeDialog());return card;}
    private void step(LinearLayout card,int n,boolean done,String title,String sub,View.OnClickListener click){LinearLayout row=s.stack(true);row.setPadding(host.dp(20),host.dp(12),host.dp(16),host.dp(13));TextView badge=s.text(done?"✓":String.valueOf(n),13.5f,done?s.onTint(GREEN):s.onTint(BLUE),700);badge.setGravity(Gravity.CENTER);badge.setBackground(s.rounded(s.tint(done?GREEN:BLUE),14));row.addView(badge,host.dp(26),host.dp(26));LinearLayout col=s.stack(false);host.add(col,s.text(title,15,done?s.secondary:s.ink,500),0);host.add(col,s.text(sub,12.5f,s.secondary,400),2);host.fill(col,row,12);row.addView(s.icon(ARROW,s.secondary),host.dp(18),host.dp(18));s.clickable(row,18,click);card.addView(row,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));}

    private void toggle(LinearLayout card,String title,String subtitle,boolean checked,boolean enabled,Runnable onToggle,View.OnClickListener click){LinearLayout row=s.stack(true);row.setPadding(host.dp(20),host.dp(13),host.dp(18),host.dp(13));LinearLayout col=s.stack(false);host.add(col,s.text(title,15.5f,s.ink,500),0);TextView sub=s.text(subtitle,12.5f,s.secondary,400);sub.setSingleLine(false);sub.setMaxLines(2);host.add(col,sub,3);host.fill(col,row,0);PillSwitch sw=s.new PillSwitch(checked);sw.setContentDescription(title);sw.setMuted(!enabled);sw.setOnClickListener(v->{if(!enabled){sw.setChecked(checked,false);return;}sw.setChecked(!checked,true);onToggle.run();});LinearLayout.LayoutParams slp=new LinearLayout.LayoutParams(host.dp(50),host.dp(28));slp.setMarginStart(host.dp(10));row.addView(sw,slp);s.clickable(row,18,click!=null?click:v->{if(enabled)onToggle.run();});card.addView(row,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));}
    private void autoRefresh(LinearLayout card){
        LinearLayout row=s.stack(true);row.setPadding(host.dp(20),host.dp(13),host.dp(18),host.dp(16));
        LinearLayout col=s.stack(false);host.add(col,s.text("前台自动刷新",15.5f,s.ink,500),0);host.add(col,s.text("连接后每分钟只读查询一次",13,s.secondary,400),3);host.fill(col,row,0);
        PillSwitch sw=s.new PillSwitch(state.live);sw.setContentDescription("前台自动刷新");
        View.OnClickListener click=v->{if(!state.sample.ready()){sw.setChecked(false,false);host.toast("请先在「模块」页轻点状态卡连接");return;}state.live=!state.live;host.onSetLive(state.live);sw.setChecked(state.live,true);};
        sw.setOnClickListener(click);LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(host.dp(50),host.dp(28));lp.setMarginStart(host.dp(10));row.addView(sw,lp);s.clickable(row,18,click);card.addView(row,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));
    }
    private void chips(LinearLayout card,String title,String hint,String[] labels,int active,boolean enabled,ControlWidgets.IntPick pick){LinearLayout block=s.stack(false);block.setPadding(host.dp(20),host.dp(12),host.dp(18),host.dp(12));host.add(block,s.text(title,15,s.ink,500),0);host.add(block,s.text(hint,12,s.secondary,400),2);host.add(block,ControlWidgets.chips(host.uiActivity(),s,labels,active,enabled,pick),9);card.addView(block,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));}
    private void row(LinearLayout card,String title,String subtitle,View.OnClickListener click,boolean first){LinearLayout r=s.stack(true);r.setPadding(host.dp(20),first?host.dp(17):host.dp(13),host.dp(16),host.dp(14));LinearLayout col=s.stack(false);host.add(col,s.text(title,15.5f,s.ink,500),0);TextView sub=s.text(subtitle,13,s.secondary,400);sub.setSingleLine(false);host.add(col,sub,3);host.fill(col,r,0);r.addView(s.icon(ARROW,s.secondary),host.dp(18),host.dp(18));s.clickable(r,18,click);card.addView(r,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));}
    private void pillRow(LinearLayout card,String title,String subtitle,String pill,int color,View.OnClickListener click,boolean first){LinearLayout r=s.stack(true);r.setPadding(host.dp(20),first?host.dp(17):host.dp(13),host.dp(14),host.dp(14));LinearLayout col=s.stack(false);host.add(col,s.text(title,15.5f,s.ink,500),0);TextView sub=s.text(subtitle,12.5f,s.secondary,400);sub.setSingleLine(false);sub.setMaxLines(2);host.add(col,sub,3);host.fill(col,r,0);TextView p=s.pill(pill,color);LinearLayout.LayoutParams plp=new LinearLayout.LayoutParams(WRAP_CONTENT,WRAP_CONTENT);plp.setMarginStart(host.dp(10));r.addView(p,plp);LinearLayout.LayoutParams al=new LinearLayout.LayoutParams(host.dp(18),host.dp(18));al.setMarginStart(host.dp(6));r.addView(s.icon(ARROW,s.secondary),al);s.clickable(r,18,click);card.addView(r,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));}
    private void cardTitle(LinearLayout card,String title){TextView h=s.text(title,15.5f,s.ink,600);h.setAccessibilityHeading(true);h.setPadding(host.dp(20),host.dp(16),host.dp(16),host.dp(4));host.add(card,h,0);}
    private void addTitle(LinearLayout body,String text,float sp,int bottom){TextView t=s.text(text,sp,s.ink,400);t.setAccessibilityHeading(true);t.setMaxLines(1);t.setEllipsize(TextUtils.TruncateAt.END);LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT);lp.setMarginStart(host.dp(16));lp.bottomMargin=host.dp(bottom);body.addView(t,lp);}
    private static int chunkIndex(long b){if(b<=0)return -1;if(b<=1600000L)return 0;if(b<=3200000L)return 1;if(b<=7000000L)return 2;return 3;}
    private static int concIndex(int c){if(c<=0)return -1;if(c==1)return 0;if(c==2)return 1;if(c<=4)return 2;return 3;}
    private static int cacheIndex(long b){if(b<0)return -1;if(b==0)return 0;if(b<=(128L<<20))return 1;if(b<=(256L<<20))return 2;return 3;}
}
