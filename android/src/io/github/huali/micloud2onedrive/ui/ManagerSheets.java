package io.github.huali.micloud2onedrive.ui;

import android.app.Dialog;
import android.graphics.Typeface;
import android.view.Gravity;
import android.view.View;
import android.widget.LinearLayout;
import android.widget.TextView;

import io.github.huali.micloud2onedrive.ManagerActivity;
import io.github.huali.micloud2onedrive.ManagerActivity.AppEntry;
import io.github.huali.micloud2onedrive.ManagerActivity.Host;
import io.github.huali.micloud2onedrive.ManagerActivity.UiState;
import io.github.huali.micloud2onedrive.ui.DashboardClient.Alert;

import static android.view.ViewGroup.LayoutParams.MATCH_PARENT;
import static android.view.ViewGroup.LayoutParams.WRAP_CONTENT;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.BLUE;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.RED;

/** Bottom sheets owned by the manager UI. They never retain a global Activity reference. */
public final class ManagerSheets {
    private final Host host;
    private final MiuixStyle s;
    private final UiState state;

    public ManagerSheets(Host host) { this.host=host; this.s=host.uiStyle(); this.state=host.uiState(); }

    public void showCoreActionSheet() {
        LinearLayout body=s.stack(false);
        line(body,"安装状态",!state.runtimeLoaded?"待检测":state.coreBinPresent?"已安装":"未安装");
        line(body,"运行状态",!state.runtimeLoaded?"待检测":state.coreRunning?(state.adminStatusOk?"运行中":"接口异常"):"已停止");
        line(body,"开机自启",!state.runtimeLoaded?"待检测":state.coreAutostart?"已开启":"已关闭");
        line(body,"核心版本",state.coreVersion!=null?state.coreVersion:"—");
        add(body,note("核心服务负责在手机本地安全中转云端请求。停止服务会关闭开机自启，但不会删除已连接的账号或配置。"),12);
        add(body,button(state.coreBinPresent?"安装 / 更新并启动":"一键安装并启动",true,()->{host.dismissSheet();host.onManageCore(true);}),16);
        if(state.coreBinPresent)add(body,button("重启服务",false,()->{host.dismissSheet();host.onManageCore(true);}),10);
        if(!state.runtimeLoaded||state.coreRunning||state.coreAutostart){TextView stop=s.text("停止并关闭自启",15,s.onTint(RED),550);stop.setGravity(Gravity.CENTER);stop.setMinHeight(host.dp(46));stop.setBackground(s.rounded(s.tint(RED),20));s.clickable(stop,20,v->{host.dismissSheet();host.onManageCore(false);});add(body,stop,10);}
        present(s.createSheet("核心服务",body,state.bottomInset,null,null,"关闭",null));
    }

    public void showCacheSheet(){
        LinearLayout body=s.stack(false);long max=state.netCacheMaxBytes>=0?state.netCacheMaxBytes:state.cacheMaxBytes;
        line(body,"当前占用",state.adminStatusOk&&state.cacheBytes>=0?ManagerActivity.sizeCompact(state.cacheBytes):"—");
        line(body,"缓存上限",!state.adminStatusOk?"—":max==0?"已关闭":max>0?ManagerActivity.sizeCompact(max):"—");
        line(body,"缓存条目",state.adminStatusOk&&state.cacheItems>=0?ManagerActivity.count(state.cacheItems)+" 项":"—");
        line(body,"命中率",state.adminStatusOk&&state.cacheHitRatio>=0?ManagerActivity.percentLabel(state.cacheHitRatio*100d):"—");
        line(body,"媒体缓存",!state.adminStatusOk?"—":(state.cacheMediaEnabled&&max!=0)?"已开启":"已关闭");
        line(body,"状态缓存",!state.adminStatusOk?"—":state.cacheStateEnabled?"已开启":"已关闭");
        add(body,note("缩略图和最近查看的视频会临时缓存在本地，二次打开更快。\n清空缓存不会删除云端或手机相册中的任何原文件。"),12);
        present(s.createSheet("本地媒体缓存",body,state.bottomInset,"调整上限",()->{host.dismissSheet();host.onShowNetProbeDialog();},state.cacheBusy?"清空中…":"清空缓存",()->{host.dismissSheet();host.onClearCache();}));
    }

    public void showAppSheet(AppEntry e){
        LinearLayout body=s.stack(false);line(body,"包名",e.pkg);line(body,"安装状态",e.installed?("已安装"+(e.versionName!=null?" · v"+e.versionName:"")):"未安装");line(body,"模块策略",e.excluded?"安全红线 · 永不接管":"已声明 LSPosed 作用域");line(body,"说明",e.role);
        add(body,note(e.excluded?"该应用属于系统安全红线，模块代码不会 Hook 或代理其数据，不可启用。":"作用域勾选与实际加载状态以 LSPosed 为准。此处只读展示，不直接修改 /data/adb 配置。"),14);
        if(e.excluded)present(s.createSheet(e.name,body,state.bottomInset,null,null,"知道了",null));else present(s.createSheet(e.name,body,state.bottomInset,"打开 LSPosed",()->{host.dismissSheet();host.onOpenScope();},"知道了",null));
    }

    public void showProxySheet(){
        LinearLayout body=s.stack(false);
        if(!state.runtimeLoaded){add(body,note("请先轻点「运行总览」检测代理状态（不会读取或展示任何节点配置）。"),0);present(s.createSheet("独立代理（OneDrive）",body,state.bottomInset,"立即检测",()->{host.dismissSheet();host.onRefreshRuntime(true);},"关闭",null));return;}
        if(!state.proxyInstalled){add(body,note("可一键从 ClashMeta / FlClash 或本地 YAML 文件盲提取节点，自动生成无 TUN、防套娃（routing-mark 0x20000）、过滤伪节点并含 svc.ms 缩略图 CDN 的优化配置。前置：需先放置官方 arm64 mihomo 至 /data/adb/m2od/proxy/mihomo。"),0);present(s.createSheet("独立代理（OneDrive）",body,state.bottomInset,"从其他代理导入",()->host.onShowProxyImportSheet(),"知道了",null));return;}
        line(body,"运行状态",state.proxyRunning?"运行中":(state.proxyDisabled?"已暂停":"已停止"));line(body,"模式","无 TUN · 仅监听本机 127.0.0.1:17890");line(body,"节点数",state.proxyNodes>0?state.proxyNodes+" 个（不展示节点详情）":"0（文件缺失或未导入）");line(body,"优化策略","过滤伪节点/IPv6 · 优先 JP VLESS · 含 svc.ms");line(body,"VPN 共存","通过 routing-mark 0x20000 绕开其他 VPN");
        row(body,"从其他代理软件重新导入","盲提取节点并自动重新生成优化配置与测速",v->host.onShowProxyImportSheet(),false);add(body,note("该面板仅管理启停与盲导入，绝不读取或显示订阅链接、节点域名或凭据。停用后请同时在「网络加速与测速」中清除代理地址。"),10);
        String primary=state.proxyRunning?(state.proxyBusy?"处理中…":"重启代理"):(state.proxyBusy?"处理中…":"启动代理");String action=state.proxyRunning?"restart":"start";present(s.createSheet("独立代理（OneDrive）",body,state.bottomInset,primary,()->host.onRunProxyControl(action),state.proxyRunning?"停止并暂停":"关闭",state.proxyRunning?()->host.onRunProxyControl("stop"):null));
    }

    public void showProxyImportSheet(){
        LinearLayout body=s.stack(false);add(body,note("全程在 Root Shell 本机无回显提取 proxies: 段，自动应用无 TUN、routing-mark 0x20000 防套娃、伪节点过滤、JP VLESS 优先回退与 svc.ms 缩略图 CDN，并自动将核心切换至 127.0.0.1:17890。绝不显示或上传任何节点/凭据。"),0);
        add(body,note("选择来源后将盲导入并优化现有配置；找不到配置时不会改动现有文件。"),10);
        row(body,"自动导入并优化","优先 ClashMeta，其次 FlClash",v->host.onRunProxyImport("auto",null),false);
        row(body,"仅从 ClashMeta 导入","盲提取 ClashMeta 缓存配置",v->host.onRunProxyImport("clashmeta",null),false);
        row(body,"仅从 FlClash 导入","盲提取 FlClash 缓存配置",v->host.onRunProxyImport("flclash",null),false);
        row(body,"选择本地 YAML 文件","从系统文件选择器导入任意 Clash YAML",v->host.onOpenProxyYamlPicker(),true);
        present(s.createSheet("从其他代理导入并优化",body,state.bottomInset,null,null,"关闭",null));
    }

    public void showSyncSheet(){
        LinearLayout body=s.stack(false);line(body,"云端存储",state.adminStatusOk?state.providerLabel:"—");line(body,"同步模式",state.modeSummary);if(state.hasGalleryStatus)line(body,"相册同步",state.gallerySummary);if(state.adminStatusOk){line(body,"允许云端写入",state.galleryAllowChanges?"已允许":"只读保护");if(state.galleryMaxFileBytes>0)line(body,"单文件上限",ManagerActivity.sizeCompact(state.galleryMaxFileBytes));}
        Boolean stop=state.sample.marker();line(body,"紧急暂停标记",stop==null?"待核验":stop?"已启用":"未启用");if(Boolean.TRUE.equals(state.sample.flag("sync.killSwitch")))line(body,"服务强制暂停","已启用");
        line(body,"已用 / 剩余",ManagerActivity.sizeCompact(state.sample.count("quota.usedBytes"))+" / "+ManagerActivity.sizeCompact(state.sample.count("quota.freeBytes")));line(body,"总容量 / 占比",ManagerActivity.sizeCompact(state.sample.count("quota.totalBytes"))+" · "+ManagerActivity.percentLabel(state.sample.ratio("quota.percentUsed")));line(body,"已同步 / 待处理",ManagerActivity.count(state.sample.count("gallery.liveItems"))+" / "+ManagerActivity.count(state.sample.count("gallery.pendingItems")));line(body,"失败 / 卡住",ManagerActivity.count(state.sample.count("gallery.failedItems"))+" / "+ManagerActivity.count(state.sample.count("gallery.stuckItems")));
        add(body,note(host.uiActivity().getString(io.github.huali.micloud2onedrive.R.string.read_only)+"\n\n阶段记录：R50 旧规则已关闭；云端 1:1 映射与 rows-v2 门禁以受控运维验收为准。"),14);present(s.createSheet("备份策略与空间",body,state.bottomInset,state.request?"读取中":"刷新状态",()->{host.dismissSheet();host.onRefresh(true);host.onRefreshRuntime(false);},"知道了",null));
    }

    public void showAlertsSheet(){
        LinearLayout body=s.stack(false);long elapsed=android.os.SystemClock.elapsedRealtime()-state.sampledAt;Long ttl=state.sample.count("auth.ttlMs");line(body,"授权有效期",ttl!=null?ManagerActivity.formatTtl(ttl,elapsed):state.adminStatusOk&&state.authTtlMs>=0?ManagerActivity.formatTtl(state.authTtlMs,android.os.SystemClock.elapsedRealtime()-state.authFetchedAt):"—");line(body,"根目录缓存 TTL",ManagerActivity.formatTtl(state.sample.count("graphRoot.ttlMs"),elapsed));Long cb=state.sample.count("cache.bytes");if(cb==null&&state.adminStatusOk&&state.cacheBytes>=0)cb=state.cacheBytes;line(body,"本地缓存占用",ManagerActivity.sizeCompact(cb));Double hit=state.sample.ratio("cache.hitRatio");if(hit==null&&state.adminStatusOk&&state.cacheHitRatio>=0)hit=state.cacheHitRatio;line(body,"缓存命中率",hit==null?"—":ManagerActivity.percentLabel(hit*100));line(body,"队列（待/失/卡）",ManagerActivity.count(state.sample.count("gallery.pendingItems"))+" / "+ManagerActivity.count(state.sample.count("gallery.failedItems"))+" / "+ManagerActivity.count(state.sample.count("gallery.stuckItems")));
        if(!state.sample.ready()||!state.sample.hasAlerts())line(body,"活跃告警",state.sample.ready()?"未上报":(state.adminStatusOk?"需刷新模块状态":"待连接"));else if(state.sample.alerts().isEmpty())line(body,"活跃告警","全部正常");else for(Alert a:state.sample.alerts())line(body,"critical".equals(a.severity)?"严重":"warn".equals(a.severity)?"注意":"提示",a.code.label);
        add(body,note("TTL 倒计时基于最近一次只读采样；未上报字段以横线表示。"),12);present(s.createSheet("健康检查与告警",body,state.bottomInset,"刷新状态",()->{host.dismissSheet();host.onRefresh(true);host.onRefreshRuntime(false);},"知道了",null));
    }

    public void showDiagnosticsSheet(){
        LinearLayout body=s.stack(false);String snapshot=state.sample.ready()?state.sample.json():host.safeAdminSnapshot();String note=state.sample.ready()?"本机脱敏快照（"+state.sampleTime+"），仅展示白名单字段，不包含任何密钥或路径。":state.adminStatusOk?"核心服务脱敏快照（"+state.runtimeSampleTime+"），不包含任何密钥、地址或密码。":state.connectionHint;add(body,note(note),0);TextView json=s.text(snapshot,12,s.ink,400);json.setTypeface(Typeface.MONOSPACE);json.setBackground(s.rounded(s.canvas,14));json.setPadding(host.dp(14),host.dp(14),host.dp(14),host.dp(14));json.setLineSpacing(host.dp(2),1.08f);add(body,json,12);present(s.createSheet("问题排查报告",body,state.bottomInset,"复制脱敏摘要",()->host.onCopySummary(),"知道了",null));
    }

    public void showGuideSheet(){
        LinearLayout body=s.stack(false);add(body,note("1. 查看状态：首次在「模块」页轻点顶部状态卡片并授予 Root 权限。之后打开或返回应用时，若状态已超过 15 秒未更新，将自动只读刷新。"),0);add(body,note("2. 作用域核对：在「应用」页查看 7 项已声明应用与 3 项永久排除红线；如需调整勾选，请在 LSPosed 管理器中操作，更改后重启对应应用。"),12);add(body,note("3. 紧急暂停与恢复：同步控制只读；一体化服务的部署、授权和网络设置会写入本机配置。如需暂停或切换写入策略，请通过受控运维流程维护 gallery-steady.disabled。"),12);add(body,note("4. 隐私与安全：X-MiCloud-Local-Key 不写入 APK、不进入界面、日志或剪贴板。小米密码、查找设备、小米账号永久排除。"),12);present(s.createSheet("使用说明",body,state.bottomInset,null,null,"知道了",null));
    }

    public void showAboutSheet(){LinearLayout body=s.stack(false);line(body,"应用名称",host.uiActivity().getString(io.github.huali.micloud2onedrive.R.string.app_name));line(body,"模块版本",state.version);line(body,"包名",host.uiActivity().getPackageName());line(body,"构建方式","原生 Android 控件 · 零第三方 UI 依赖");add(body,note("MiCloud2OneDrive 通过本机回环网关桥接系统云服务至 OneDrive。\n\n本版界面采用简洁卡片与原生控件绘制，不包含任何外部模板代码或素材。"),14);add(body,note("安全红线：com.miui.passwords、com.xiaomi.finddevice、com.xiaomi.account 永久排除。"),10);present(s.createSheet("关于",body,state.bottomInset,null,null,"知道了",null));}

    private void present(Dialog d){host.presentSheet(d);}
    private void add(LinearLayout p,View v,int top){LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT);lp.topMargin=host.dp(top);p.addView(v,lp);}
    private void line(LinearLayout p,String k,String v){LinearLayout r=s.stack(true);r.setPadding(0,host.dp(7),0,host.dp(7));r.addView(s.text(k,13.5f,s.secondary,400),new LinearLayout.LayoutParams(WRAP_CONTENT,WRAP_CONTENT));TextView val=s.text(v,14,s.ink,500);val.setGravity(Gravity.END|Gravity.CENTER_VERTICAL);val.setFontFeatureSettings("tnum");LinearLayout.LayoutParams vp=new LinearLayout.LayoutParams(0,WRAP_CONTENT,1f);vp.setMarginStart(host.dp(14));r.addView(val,vp);p.addView(r,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));}
    private TextView note(String text){TextView v=s.text(text,13,s.secondary,400);v.setLineSpacing(host.dp(4),1.08f);return v;}
    private TextView button(String label,boolean primary,final Runnable run){TextView b=s.text(label,15,primary?0xffffffff:s.ink,550);b.setGravity(Gravity.CENTER);b.setMinHeight(host.dp(46));b.setBackground(s.rounded(primary?BLUE:s.trackBg,20));s.clickable(b,20,v->run.run());return b;}
    private void row(LinearLayout card,String title,String subtitle,View.OnClickListener click,boolean first){LinearLayout r=s.stack(true);r.setPadding(host.dp(20),first?host.dp(17):host.dp(13),host.dp(16),host.dp(14));LinearLayout col=s.stack(false);host.add(col,s.text(title,15.5f,s.ink,500),0);host.add(col,s.text(subtitle,13,s.secondary,400),3);host.fill(col,r,0);r.addView(s.icon(MiuixStyle.Glyph.ARROW,s.secondary),host.dp(18),host.dp(18));s.clickable(r,18,click);card.addView(r,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));}
}
