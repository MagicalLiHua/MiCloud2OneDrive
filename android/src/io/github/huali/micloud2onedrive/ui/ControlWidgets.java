package io.github.huali.micloud2onedrive.ui;

import android.content.Context;
import android.graphics.Color;
import android.view.Gravity;
import android.view.View;
import android.widget.LinearLayout;
import android.widget.TextView;

/** Compact native HyperOS/Miuix inline controls so users can act directly without modal nesting. */
public final class ControlWidgets {
    public interface IntPick {
        void onPick(int index);
    }

    private ControlWidgets() {}

    /** Capsule segmented selector (e.g. [ 直连 | DoH 加速 | 独立代理 ]). */
    public static LinearLayout segmented(Context ctx, MiuixStyle s, String[] labels,
                                         int activeIdx, boolean enabled, IntPick onPick) {
        LinearLayout track = s.stack(true);
        track.setBackground(s.rounded(s.trackBg, 14));
        int pad = s.dp(3);
        track.setPadding(pad, pad, pad, pad);
        for (int i = 0; i < labels.length; i++) {
            final int idx = i;
            boolean active = i == activeIdx;
            TextView item = s.text(labels[i], 13f,
                    active ? s.ink : (enabled ? s.secondary : MiuixStyle.alpha(s.secondary, 130)),
                    active ? 600 : 450);
            item.setGravity(Gravity.CENTER);
            item.setMaxLines(1);
            item.setPadding(s.dp(6), s.dp(8.5f), s.dp(6), s.dp(8.5f));
            if (active) {
                item.setBackground(s.rounded(s.dark ? 0xff323236 : Color.WHITE, 11));
                item.setElevation(s.dark ? 0f : s.dp(0.8f));
            }
            if (enabled) {
                s.clickable(item, 11, v -> onPick.onPick(idx));
            }
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f);
            if (i > 0) lp.setMarginStart(s.dp(2));
            track.addView(item, lp);
        }
        return track;
    }

    /** Equal-width inline chip selector for tuning parameters directly inside Settings rows. */
    public static LinearLayout chips(Context ctx, MiuixStyle s, String[] labels,
                                     int activeIdx, boolean enabled, IntPick onPick) {
        LinearLayout row = s.stack(true);
        for (int i = 0; i < labels.length; i++) {
            final int idx = i;
            boolean active = i == activeIdx;
            int bg = active ? s.tint(MiuixStyle.BLUE) : s.trackBg;
            int fg = active ? s.onTint(MiuixStyle.BLUE)
                    : (enabled ? s.subInk : MiuixStyle.alpha(s.secondary, 130));
            TextView chip = s.text(labels[i], 12.5f, fg, active ? 600 : 450);
            chip.setGravity(Gravity.CENTER);
            chip.setMaxLines(1);
            chip.setBackground(s.rounded(bg, 10));
            chip.setPadding(s.dp(6), s.dp(7), s.dp(6), s.dp(7));
            if (enabled) {
                s.clickable(chip, 10, v -> onPick.onPick(idx));
            }
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f);
            if (i > 0) lp.setMarginStart(s.dp(7));
            row.addView(chip, lp);
        }
        return row;
    }

    /** Compact pill button for direct hero/header actions. */
    public static TextView pillButton(MiuixStyle s, String label, int bg, int fg,
                                      boolean enabled, View.OnClickListener onClick) {
        TextView btn = s.text(label, 12.5f, fg, 600);
        btn.setGravity(Gravity.CENTER);
        btn.setMaxLines(1);
        btn.setBackground(s.rounded(bg, 20));
        btn.setPadding(s.dp(13), s.dp(6.5f), s.dp(13), s.dp(6.5f));
        if (enabled && onClick != null) {
            s.clickable(btn, 20, onClick);
        } else {
            btn.setAlpha(0.55f);
        }
        return btn;
    }

    /** Crisp 2x2 quick action tile with accent dot and one-line subtitle. */
    public static LinearLayout actionTile(MiuixStyle s, String title, String sub,
                                          int accent, View.OnClickListener onClick) {
        LinearLayout tile = s.surface(16);
        tile.setPadding(s.dp(15), s.dp(13), s.dp(14), s.dp(13));
        LinearLayout top = s.stack(true);
        View dot = new View(tile.getContext());
        dot.setBackground(s.rounded(accent, 99));
        top.addView(dot, new LinearLayout.LayoutParams(s.dp(8), s.dp(8)));
        TextView tv = s.text(title, 14.5f, s.ink, 600);
        tv.setMaxLines(1);
        LinearLayout.LayoutParams tvLp = new LinearLayout.LayoutParams(0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f);
        tvLp.setMarginStart(s.dp(8));
        top.addView(tv, tvLp);
        tile.addView(top, new LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT));
        TextView subView = s.text(sub, 12f, s.secondary, 400);
        subView.setMaxLines(1);
        LinearLayout.LayoutParams subLp = new LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT);
        subLp.topMargin = s.dp(5);
        tile.addView(subView, subLp);
        s.clickable(tile, 16, onClick);
        return tile;
    }

    /** Minimal thin horizontal progress bar with rounded caps. */
    public static LinearLayout progressBar(MiuixStyle s, float fraction, int color) {
        float clamped = Math.max(0f, Math.min(1f, fraction));
        LinearLayout track = s.stack(true);
        track.setBackground(s.rounded(s.trackBg, 99));
        int h = s.dp(6);
        track.setMinimumHeight(h);
        if (clamped > 0f) {
            View fill = new View(track.getContext());
            fill.setBackground(s.rounded(color, 99));
            track.addView(fill, new LinearLayout.LayoutParams(0, h, clamped));
            if (clamped < 1f) {
                View rest = new View(track.getContext());
                track.addView(rest, new LinearLayout.LayoutParams(0, h, 1f - clamped));
            }
        }
        return track;
    }
}
