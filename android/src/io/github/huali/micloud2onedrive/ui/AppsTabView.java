package io.github.huali.micloud2onedrive.ui;

import android.graphics.drawable.Drawable;
import android.text.Editable;
import android.text.TextUtils;
import android.text.TextWatcher;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

import java.util.ArrayList;
import java.util.List;
import java.util.Locale;

import io.github.huali.micloud2onedrive.ManagerActivity;
import io.github.huali.micloud2onedrive.ManagerActivity.AppEntry;
import io.github.huali.micloud2onedrive.ManagerActivity.Host;
import io.github.huali.micloud2onedrive.ManagerActivity.UiState;
import io.github.huali.micloud2onedrive.ui.MiuixStyle.PillSwitch;

import static android.view.ViewGroup.LayoutParams.MATCH_PARENT;
import static android.view.ViewGroup.LayoutParams.WRAP_CONTENT;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.RED;
import static io.github.huali.micloud2onedrive.ui.MiuixStyle.Glyph.*;

/** Tab 2: 应用 list/search. */
public final class AppsTabView {
    private final Host host;
    private final MiuixStyle s;
    private final UiState state;
    private LinearLayout list;
    private EditText search;
    private View clear;

    public AppsTabView(Host host) { this.host = host; this.s = host.uiStyle(); this.state = host.uiState(); }

    public View build() {
        LinearLayout container = s.stack(false);
        LinearLayout header = s.stack(false); header.setPadding(host.dp(12),host.dp(28),host.dp(12),host.dp(10));
        TextView title=s.text("应用",31,s.ink,400); title.setAccessibilityHeading(true);
        LinearLayout.LayoutParams titleLp=new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT);titleLp.setMarginStart(host.dp(16));titleLp.bottomMargin=host.dp(14);header.addView(title,titleLp);
        LinearLayout box=s.stack(true);box.setBackground(s.rounded(s.searchBg,22));box.setMinimumHeight(host.dp(44));box.setPadding(host.dp(14),0,host.dp(10),0);box.addView(s.icon(SEARCH,s.secondary),host.dp(18),host.dp(18));
        search=new EditText(host.uiActivity());search.setBackground(null);search.setSingleLine(true);search.setTextSize(TypedValue.COMPLEX_UNIT_SP,15);search.setTextColor(s.ink);search.setHintTextColor(s.secondary);search.setHint("搜索应用名或包名");search.setImeOptions(android.view.inputmethod.EditorInfo.IME_ACTION_SEARCH);search.setIncludeFontPadding(false);search.setPadding(host.dp(9),host.dp(8),host.dp(6),host.dp(8));
        if(state.searchQuery!=null&&!state.searchQuery.isEmpty())search.setText(state.searchQuery);
        box.addView(search,new LinearLayout.LayoutParams(0,WRAP_CONTENT,1f));
        FrameLayout clearWrap=new FrameLayout(host.uiActivity());clearWrap.addView(s.icon(CLEAR,s.secondary),new FrameLayout.LayoutParams(host.dp(17),host.dp(17),Gravity.CENTER));clearWrap.setVisibility(state.searchQuery==null||state.searchQuery.isEmpty()?View.GONE:View.VISIBLE);clearWrap.setContentDescription("清除搜索");clearWrap.setOnClickListener(v->search.setText(""));clear=clearWrap;box.addView(clearWrap,host.dp(30),host.dp(30));
        search.addTextChangedListener(new TextWatcher(){public void beforeTextChanged(CharSequence c,int st,int count,int after){}public void onTextChanged(CharSequence c,int st,int before,int count){}public void afterTextChanged(Editable e){state.searchQuery=e==null?"":e.toString();host.onSearchQueryChanged(state.searchQuery);clear.setVisibility(e==null||e.length()==0?View.GONE:View.VISIBLE);populate();}});
        header.addView(box,new LinearLayout.LayoutParams(MATCH_PARENT,host.dp(44)));container.addView(header,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));
        ScrollView scroll=host.makeScroll();list=s.stack(false);list.setPadding(host.dp(12),host.dp(2),host.dp(12),host.dp(16));scroll.addView(list,new FrameLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));container.addView(scroll,new LinearLayout.LayoutParams(MATCH_PARENT,0,1f));
        populate(); return container;
    }

    private void populate(){
        if(list==null)return; list.removeAllViews(); String q=state.searchQuery==null?"":state.searchQuery.trim().toLowerCase(Locale.ROOT); List<AppEntry> supported=new ArrayList<>(),excluded=new ArrayList<>();
        for(AppEntry e:state.apps){if(!q.isEmpty()&&!e.name.toLowerCase(Locale.ROOT).contains(q)&&!e.pkg.toLowerCase(Locale.ROOT).contains(q)&&!e.role.toLowerCase(Locale.ROOT).contains(q))continue;(e.excluded?excluded:supported).add(e);}
        if(supported.isEmpty()&&excluded.isEmpty()){LinearLayout empty=s.surface(18);empty.setPadding(host.dp(20),host.dp(26),host.dp(20),host.dp(26));empty.setGravity(Gravity.CENTER);TextView msg=s.text("未找到匹配的应用",14.5f,s.secondary,400);msg.setGravity(Gravity.CENTER);empty.addView(msg,new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT));add(empty,2);return;}
        boolean first=true;for(AppEntry e:supported){add(card(e),first?2:12);first=false;}if(!excluded.isEmpty()){TextView section=s.text("安全红线 · 永不接管",12.5f,s.secondary,500);section.setPadding(host.dp(10),0,0,0);add(section,first?4:18);for(AppEntry e:excluded)add(card(e),8);}
    }
    private void add(View v,int top){LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(MATCH_PARENT,WRAP_CONTENT);lp.topMargin=host.dp(top);list.addView(v,lp);}

    private View card(final AppEntry e){
        LinearLayout card=s.surface(18);card.setOrientation(LinearLayout.HORIZONTAL);card.setGravity(Gravity.CENTER_VERTICAL);card.setPadding(host.dp(16),host.dp(14),host.dp(16),host.dp(14));
        View icon;if(e.icon!=null){ImageView img=new ImageView(host.uiActivity());img.setImageDrawable(e.icon);img.setScaleType(ImageView.ScaleType.FIT_CENTER);s.clipOval(img);icon=img;}else{FrameLayout badge=new FrameLayout(host.uiActivity());badge.setBackground(s.rounded(e.badgeColor,21));badge.addView(s.icon(e.fallbackGlyph,0xffffffff),new FrameLayout.LayoutParams(host.dp(22),host.dp(22),Gravity.CENTER));icon=badge;}card.addView(icon,host.dp(42),host.dp(42));
        LinearLayout text=s.stack(false);TextView name=s.text(e.name,16,s.ink,500);name.setMaxLines(1);name.setEllipsize(TextUtils.TruncateAt.END);host.add(text,name,0);TextView pkg=s.text(e.pkg,12.5f,s.secondary,400);pkg.setMaxLines(1);pkg.setEllipsize(TextUtils.TruncateAt.END);host.add(text,pkg,3);
        String status=e.excluded?"安全红线 · 永不接管"+(e.installed&&e.versionName!=null?" · v"+e.versionName:""):e.installed?"已安装 · 接管中"+(e.versionName!=null?" · v"+e.versionName:""):"未安装 · 已声明作用域";TextView sv=s.text(status,12.5f,e.excluded?s.onTint(RED):s.secondary,400);sv.setMaxLines(1);sv.setEllipsize(TextUtils.TruncateAt.END);host.add(text,sv,3);
        LinearLayout.LayoutParams mid=new LinearLayout.LayoutParams(0,WRAP_CONTENT,1f);mid.setMarginStart(host.dp(13));mid.setMarginEnd(host.dp(10));card.addView(text,mid);
        boolean active=!e.excluded&&e.installed;PillSwitch sw=s.new PillSwitch(active);if(e.excluded)sw.setMuted(true);sw.setContentDescription(e.name+(e.excluded?"，安全红线已排除":active?"，已声明接管":"，未安装"));sw.setOnClickListener(v->host.onShowAppSheet(e));card.addView(sw,new LinearLayout.LayoutParams(host.dp(50),host.dp(28)));s.clickable(card,18,v->host.onShowAppSheet(e));return card;
    }
}
