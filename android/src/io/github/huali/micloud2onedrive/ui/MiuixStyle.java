package io.github.huali.micloud2onedrive.ui;

import android.animation.ValueAnimator;
import android.app.Dialog;
import android.content.Context;
import android.content.res.ColorStateList;
import android.content.res.Configuration;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Outline;
import android.graphics.Paint;
import android.graphics.Path;
import android.graphics.RectF;
import android.graphics.Typeface;
import android.graphics.drawable.ColorDrawable;
import android.graphics.drawable.GradientDrawable;
import android.graphics.drawable.RippleDrawable;
import android.view.Gravity;
import android.view.View;
import android.view.ViewOutlineProvider;
import android.view.Window;
import android.view.WindowManager;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.animation.DecelerateInterpolator;
import android.util.TypedValue;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

/** Flat Miuix/Rain-inspired native surfaces; zero framework or hook dependencies. */
public final class MiuixStyle {
    public static final int BLUE = 0xff3482ff, GREEN = 0xff34c759,
            AMBER = 0xffff9500, RED = 0xffff3b30;

    public final boolean dark;
    public final int canvas, card, ink, subInk, secondary, hairline;
    public final int searchBg, switchOff, navActive, navInactive, trackBg, ripple;
    public final int heroMintBg, heroMintGlyph, heroMintInk, heroMintSub;
    public final int heroAmberBg, heroAmberGlyph, heroAmberInk, heroAmberSub;
    public final int heroRedBg, heroRedGlyph, heroRedInk, heroRedSub;

    private final Context context;
    private final float density;

    public MiuixStyle(Context context) {
        this.context = context;
        density = context.getResources().getDisplayMetrics().density;
        dark = (context.getResources().getConfiguration().uiMode & Configuration.UI_MODE_NIGHT_MASK)
                == Configuration.UI_MODE_NIGHT_YES;

        canvas = dark ? Color.BLACK : 0xfff7f7f7;
        card = dark ? 0xff1c1c1e : Color.WHITE;
        ink = dark ? 0xfff5f5f7 : 0xff141416;
        subInk = dark ? 0xffc7c7cc : 0xff4a4a4f;
        secondary = dark ? 0xff8e8e93 : 0xff7f7f85;
        hairline = dark ? 0xff2c2c2e : 0xffededef;
        searchBg = dark ? 0xff1c1c1e : 0xffefefef;
        switchOff = dark ? 0xff3a3a3c : 0xffe5e5ea;
        navActive = dark ? Color.WHITE : 0xff111113;
        navInactive = dark ? 0xff8e8e93 : 0xff8e8e93;
        trackBg = dark ? 0xff2c2c2e : 0xffececef;
        ripple = dark ? 0x20ffffff : 0x10000000;

        heroMintBg = dark ? 0xff142b1a : 0xffe4f9e6;
        heroMintGlyph = dark ? 0xff46a85d : 0xff6ace73;
        heroMintInk = dark ? 0xfff0f7f1 : 0xff141814;
        heroMintSub = dark ? 0xffadc5b0 : 0xff435044;

        heroAmberBg = dark ? 0xff2e2311 : 0xfffff3dc;
        heroAmberGlyph = dark ? 0xffc99031 : 0xfff0b44c;
        heroAmberInk = dark ? 0xfffbf4e8 : 0xff1e180f;
        heroAmberSub = dark ? 0xffcab99a : 0xff5b4d36;

        heroRedBg = dark ? 0xff301616 : 0xfffde8e8;
        heroRedGlyph = dark ? 0xffc85d58 : 0xffec7c77;
        heroRedInk = dark ? 0xfffceeee : 0xff201313;
        heroRedSub = dark ? 0xffcca7a7 : 0xff5f4141;
    }

    public int dp(float n) { return Math.round(n * density); }

    public static int alpha(int color, int a) { return (color & 0xffffff) | (a << 24); }
    public int tint(int color) { return alpha(color, dark ? 48 : 26); }

    public int onTint(int color) {
        if (color == BLUE) return dark ? 0xff82b7ff : 0xff1f6de0;
        if (color == GREEN) return dark ? 0xff6ce592 : 0xff1c8a47;
        if (color == AMBER) return dark ? 0xffffbf58 : 0xffa66000;
        if (color == RED) return dark ? 0xffff867f : 0xffc9362e;
        return secondary;
    }

    public GradientDrawable rounded(int color, float radiusDp) {
        GradientDrawable d = new GradientDrawable();
        d.setColor(color);
        d.setCornerRadius(dp(radiusDp));
        return d;
    }

    public void clipRounded(View v, final float radiusDp) {
        v.setOutlineProvider(new ViewOutlineProvider() {
            @Override public void getOutline(View view, Outline outline) {
                outline.setRoundRect(0, 0, view.getWidth(), view.getHeight(), dp(radiusDp));
            }
        });
        v.setClipToOutline(true);
    }

    public void clipOval(View v) {
        v.setOutlineProvider(new ViewOutlineProvider() {
            @Override public void getOutline(View view, Outline outline) {
                outline.setOval(0, 0, view.getWidth(), view.getHeight());
            }
        });
        v.setClipToOutline(true);
    }

    public void clickable(View v, float radiusDp, View.OnClickListener listener) {
        v.setFocusable(true);
        v.setClickable(true);
        v.setOnClickListener(listener);
        v.setForeground(new RippleDrawable(ColorStateList.valueOf(ripple), null,
                rounded(Color.WHITE, radiusDp)));
    }

    public TextView text(CharSequence content, float sp, int color, int weight) {
        TextView v = new TextView(context);
        v.setText(content);
        v.setTextSize(TypedValue.COMPLEX_UNIT_SP, sp);
        v.setTextColor(color);
        v.setTypeface(Typeface.create(Typeface.DEFAULT, weight, false));
        v.setIncludeFontPadding(false);
        v.setGravity(Gravity.CENTER_VERTICAL);
        v.setLineSpacing(dp(2), 1f);
        return v;
    }

    public TextView number(CharSequence content, float sp, int color, int weight) {
        TextView v = text(content, sp, color, weight);
        v.setFontFeatureSettings("tnum");
        v.setMaxLines(1);
        v.setHorizontallyScrolling(false);
        v.setAutoSizeTextTypeUniformWithConfiguration(Math.min(14, (int) sp), (int) sp, 1,
                TypedValue.COMPLEX_UNIT_SP);
        return v;
    }

    public TextView pill(String label, int color) {
        TextView v = text(label, 12, onTint(color), 550);
        v.setBackground(rounded(tint(color), 24));
        v.setGravity(Gravity.CENTER);
        v.setPadding(dp(10), dp(4.5f), dp(10), dp(4.5f));
        return v;
    }

    public LinearLayout stack(boolean horizontal) {
        LinearLayout v = new LinearLayout(context);
        v.setOrientation(horizontal ? LinearLayout.HORIZONTAL : LinearLayout.VERTICAL);
        if (horizontal) v.setGravity(Gravity.CENTER_VERTICAL);
        return v;
    }

    /** Flat Rain-style card surface: crisp contrast against canvas, zero drop shadow. */
    public LinearLayout surface(float radiusDp) {
        LinearLayout v = stack(false);
        v.setBackground(rounded(card, radiusDp));
        v.setElevation(0);
        return v;
    }

    public enum NavGlyph { HOME, APPS, SETTINGS }
    public enum Watermark { CHECK, CLOCK, PAUSE, ALERT }
    public enum Glyph {
        SEARCH, CLEAR, ARROW, PHOTO, MIC, NOTE, ARCHIVE, CONTACT, CHAT, CLOUD, LOCK, PIN, SHIELD
    }

    public View navIcon(NavGlyph glyph, int color) {
        return new NavSymbol(context, glyph, color);
    }

    public View watermark(Watermark kind, int color) {
        return new WatermarkView(context, kind, color);
    }

    public View icon(Glyph glyph, int color) {
        return new Symbol(context, glyph, color);
    }

    /** Filled solid silhouettes matching Rain's calm bottom navigation bar. */
    private static final class NavSymbol extends View {
        private final Paint p = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final Path path = new Path();

        NavSymbol(Context context, NavGlyph glyph, int color) {
            super(context);
            setImportantForAccessibility(IMPORTANT_FOR_ACCESSIBILITY_NO);
            p.setStyle(Paint.Style.FILL);
            p.setColor(color);
            path.setFillType(Path.FillType.EVEN_ODD);
            switch (glyph) {
                case HOME: {
                    // Clean solid house with subtle chimney and centered door cutout.
                    path.moveTo(12f, 2.4f);
                    path.lineTo(2.6f, 10.6f);
                    path.quadTo(1.9f, 11.2f, 2.4f, 12.1f);
                    path.quadTo(2.9f, 12.8f, 3.8f, 12.8f);
                    path.lineTo(4.6f, 12.8f);
                    path.lineTo(4.6f, 19.6f);
                    path.quadTo(4.6f, 21.4f, 6.4f, 21.4f);
                    path.lineTo(17.6f, 21.4f);
                    path.quadTo(19.4f, 21.4f, 19.4f, 19.6f);
                    path.lineTo(19.4f, 12.8f);
                    path.lineTo(20.2f, 12.8f);
                    path.quadTo(21.1f, 12.8f, 21.6f, 12.1f);
                    path.quadTo(22.1f, 11.2f, 21.4f, 10.6f);
                    path.close();
                    // Inner door cutout
                    path.addRoundRect(new RectF(9.7f, 14.5f, 14.3f, 21.5f), 1.3f, 1.3f, Path.Direction.CW);
                    break;
                }
                case APPS: {
                    // Balanced 2x2 rounded-square filled app grid.
                    float r = 2.4f;
                    path.addRoundRect(new RectF(3.2f, 3.2f, 10.8f, 10.8f), r, r, Path.Direction.CW);
                    path.addRoundRect(new RectF(13.2f, 3.2f, 20.8f, 10.8f), r, r, Path.Direction.CW);
                    path.addRoundRect(new RectF(3.2f, 13.2f, 10.8f, 20.8f), r, r, Path.Direction.CW);
                    path.addRoundRect(new RectF(13.2f, 13.2f, 20.8f, 20.8f), r, r, Path.Direction.CW);
                    break;
                }
                case SETTINGS: {
                    // Smooth 8-tooth solid cog with circular center hole.
                    int teeth = 8;
                    float cx = 12f, cy = 12f;
                    float rOut = 9.5f, rIn = 6.9f;
                    int steps = teeth * 8;
                    for (int i = 0; i <= steps; i++) {
                        double ang = Math.PI * 2.0 * i / steps - Math.PI / 2.0;
                        double phase = (i % 8) / 8.0;
                        float rad;
                        if (phase < 0.25) rad = rOut;
                        else if (phase < 0.375) rad = rOut - (float) ((phase - 0.25) / 0.125) * (rOut - rIn);
                        else if (phase < 0.75) rad = rIn;
                        else rad = rIn + (float) ((phase - 0.75) / 0.25) * (rOut - rIn);
                        float x = cx + (float) Math.cos(ang) * rad;
                        float y = cy + (float) Math.sin(ang) * rad;
                        if (i == 0) path.moveTo(x, y);
                        else path.lineTo(x, y);
                    }
                    path.close();
                    path.addCircle(cx, cy, 3.0f, Path.Direction.CW);
                    break;
                }
            }
        }

        @Override protected void onDraw(Canvas c) {
            float scale = Math.min(getWidth(), getHeight()) / 24f;
            c.save();
            c.translate(getWidth() / 2f - 12f * scale, getHeight() / 2f - 12f * scale);
            c.scale(scale, scale);
            c.drawPath(path, p);
            c.restore();
        }
    }

    /** Oversized thick ring watermark clipped into the hero card's bottom-right corner. */
    private static final class WatermarkView extends View {
        private final Paint ring = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final Path inner = new Path();
        private final Watermark kind;

        WatermarkView(Context context, Watermark kind, int color) {
            super(context);
            this.kind = kind;
            setImportantForAccessibility(IMPORTANT_FOR_ACCESSIBILITY_NO);
            ring.setStyle(Paint.Style.STROKE);
            ring.setStrokeCap(Paint.Cap.ROUND);
            ring.setStrokeJoin(Paint.Join.ROUND);
            ring.setColor(color);
        }

        @Override protected void onDraw(Canvas c) {
            float side = Math.min(getWidth(), getHeight());
            float stroke = side * 0.088f;
            ring.setStrokeWidth(stroke);
            float cx = getWidth() / 2f, cy = getHeight() / 2f;
            float r = (side - stroke) / 2f;
            c.drawCircle(cx, cy, r, ring);
            inner.reset();
            switch (kind) {
                case CHECK:
                    inner.moveTo(cx - r * 0.38f, cy + r * 0.02f);
                    inner.lineTo(cx - r * 0.10f, cy + r * 0.30f);
                    inner.lineTo(cx + r * 0.40f, cy - r * 0.24f);
                    c.drawPath(inner, ring);
                    break;
                case CLOCK:
                    inner.moveTo(cx, cy - r * 0.42f);
                    inner.lineTo(cx, cy + r * 0.04f);
                    inner.lineTo(cx + r * 0.30f, cy + r * 0.22f);
                    c.drawPath(inner, ring);
                    break;
                case PAUSE:
                    c.drawLine(cx - r * 0.20f, cy - r * 0.30f, cx - r * 0.20f, cy + r * 0.30f, ring);
                    c.drawLine(cx + r * 0.20f, cy - r * 0.30f, cx + r * 0.20f, cy + r * 0.30f, ring);
                    break;
                case ALERT:
                    c.drawLine(cx, cy - r * 0.38f, cx, cy + r * 0.12f, ring);
                    c.drawPoint(cx, cy + r * 0.38f, ring);
                    break;
            }
        }
    }

    /** Crisp thin-stroke glyphs for chevrons, search bar, and fallback app icons. */
    private static final class Symbol extends View {
        private final Paint p = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final Path a = new Path();

        Symbol(Context context, Glyph glyph, int color) {
            super(context);
            setImportantForAccessibility(IMPORTANT_FOR_ACCESSIBILITY_NO);
            p.setStyle(Paint.Style.STROKE);
            p.setStrokeCap(Paint.Cap.ROUND);
            p.setStrokeJoin(Paint.Join.ROUND);
            p.setStrokeWidth(glyph == Glyph.ARROW ? 1.8f : 1.9f);
            p.setColor(color);
            switch (glyph) {
                case SEARCH:
                    circle(10.8f, 10.8f, 6.6f);
                    line(15.6f, 15.6f, 20.4f, 20.4f);
                    break;
                case CLEAR:
                    circle(12, 12, 8.8f);
                    line(9, 9, 15, 15);
                    line(15, 9, 9, 15);
                    break;
                case ARROW:
                    line(9.5f, 6.5f, 15f, 12f, 9.5f, 17.5f);
                    break;
                case PHOTO:
                    box(3, 3, 21, 21, 4);
                    circle(9, 9, 1.7f);
                    line(3.5f, 17, 9, 13, 12, 15, 16, 11, 21, 15);
                    break;
                case MIC:
                    box(8.5f, 2.5f, 15.5f, 14, 3.5f);
                    a.moveTo(5, 11);
                    a.cubicTo(5, 19.5f, 19, 19.5f, 19, 11);
                    line(12, 18, 12, 21.5f);
                    break;
                case NOTE:
                    box(4, 3, 20, 21, 3);
                    line(8, 8, 16, 8);
                    line(8, 12, 16, 12);
                    line(8, 16, 13, 16);
                    break;
                case ARCHIVE:
                    box(2.5f, 3.5f, 21.5f, 9, 1.5f);
                    line(4.5f, 9, 4.5f, 20, 19.5f, 20, 19.5f, 9);
                    line(10, 13, 14, 13);
                    break;
                case CONTACT:
                    circle(12, 7.5f, 3.8f);
                    a.moveTo(4.5f, 20);
                    a.cubicTo(4.5f, 11.5f, 19.5f, 11.5f, 19.5f, 20);
                    a.close();
                    break;
                case CHAT:
                    line(4, 16, 3, 21, 9, 18, 17, 18);
                    a.quadTo(21, 18, 21, 14);
                    a.lineTo(21, 8);
                    a.quadTo(21, 4, 17, 4);
                    a.lineTo(7, 4);
                    a.quadTo(3, 4, 3, 8);
                    a.lineTo(3, 13);
                    a.quadTo(3, 15, 4, 16);
                    line(8, 11, 16, 11);
                    break;
                case CLOUD:
                    a.moveTo(7, 19);
                    a.cubicTo(0.5f, 19, 0.5f, 9.5f, 6.5f, 9.5f);
                    a.cubicTo(8.2f, 2.5f, 18, 3.5f, 18.6f, 10.2f);
                    a.cubicTo(23.5f, 11, 22.8f, 19, 17, 19);
                    a.close();
                    break;
                case LOCK:
                    box(4.5f, 10, 19.5f, 21, 3);
                    line(7.5f, 10, 7.5f, 7);
                    a.cubicTo(7.5f, 1.5f, 16.5f, 1.5f, 16.5f, 7);
                    a.lineTo(16.5f, 10);
                    line(12, 14, 12, 17);
                    break;
                case PIN:
                    a.moveTo(12, 21.5f);
                    a.cubicTo(2, 11, 3.5f, 3, 12, 3);
                    a.cubicTo(20.5f, 3, 22, 11, 12, 21.5f);
                    circle(12, 10, 2.8f);
                    break;
                case SHIELD:
                    line(12, 2.5f, 20, 5.5f, 20, 11);
                    a.quadTo(20, 18, 12, 21.5f);
                    a.quadTo(4, 18, 4, 11);
                    a.lineTo(4, 5.5f);
                    a.close();
                    line(8.5f, 11.5f, 11, 14, 15.5f, 9.5f);
                    break;
            }
        }

        private void line(float... xy) {
            a.moveTo(xy[0], xy[1]);
            for (int i = 2; i < xy.length; i += 2) a.lineTo(xy[i], xy[i + 1]);
        }

        private void box(float l, float t, float r, float b, float radius) {
            a.addRoundRect(l, t, r, b, radius, radius, Path.Direction.CW);
        }

        private void circle(float x, float y, float r) {
            a.addCircle(x, y, r, Path.Direction.CW);
        }

        @Override protected void onDraw(Canvas c) {
            float scale = Math.min(getWidth(), getHeight()) / 24f;
            c.save();
            c.translate(getWidth() / 2f - 12f * scale, getHeight() / 2f - 12f * scale);
            c.scale(scale, scale);
            c.drawPath(a, p);
            c.restore();
        }
    }

    /** Chunky Miuix/Rain pill switch with crisp proportions across all API levels. */
    public final class PillSwitch extends View {
        private final Paint paint = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final RectF track = new RectF();
        private boolean checked;
        private boolean muted;
        private float progress;
        private ValueAnimator anim;

        public PillSwitch(boolean initialChecked) {
            super(MiuixStyle.this.context);
            checked = initialChecked;
            progress = initialChecked ? 1f : 0f;
            setClickable(true);
            setFocusable(true);
        }

        public boolean isChecked() { return checked; }

        public void setMuted(boolean value) {
            muted = value;
            setAlpha(value ? 0.85f : 1f);
            invalidate();
        }

        public void setChecked(boolean value, boolean animate) {
            if (checked == value && anim == null) return;
            checked = value;
            if (anim != null) { anim.cancel(); anim = null; }
            float target = value ? 1f : 0f;
            if (!animate || !ValueAnimator.areAnimatorsEnabled() || !isAttachedToWindow()) {
                progress = target;
                invalidate();
                return;
            }
            anim = ValueAnimator.ofFloat(progress, target);
            anim.setDuration(170);
            anim.setInterpolator(new DecelerateInterpolator());
            anim.addUpdateListener(a -> {
                progress = (Float) a.getAnimatedValue();
                invalidate();
            });
            anim.start();
        }

        @Override protected void onMeasure(int widthMeasureSpec, int heightMeasureSpec) {
            setMeasuredDimension(resolveSize(dp(50), widthMeasureSpec),
                    resolveSize(dp(28), heightMeasureSpec));
        }

        @Override protected void onDetachedFromWindow() {
            if (anim != null) { anim.cancel(); anim = null; }
            super.onDetachedFromWindow();
        }

        @Override public void onInitializeAccessibilityNodeInfo(AccessibilityNodeInfo info) {
            super.onInitializeAccessibilityNodeInfo(info);
            info.setClassName("android.widget.Switch");
            info.setCheckable(true);
            info.setChecked(checked);
        }

        @Override protected void onDraw(Canvas c) {
            float w = getWidth(), h = getHeight();
            float r = h / 2f;
            track.set(0, 0, w, h);
            paint.setStyle(Paint.Style.FILL);
            paint.setColor(blend(switchOff, muted ? alpha(BLUE, 150) : BLUE, progress));
            c.drawRoundRect(track, r, r, paint);

            float inset = dp(3);
            float thumbR = (h - inset * 2f) / 2f;
            float cx = inset + thumbR + progress * (w - (inset + thumbR) * 2f);
            float cy = h / 2f;

            // Subtle contact ring keeps the white thumb crisp against light gray off track.
            if (!dark) {
                paint.setColor(0x14000000);
                c.drawCircle(cx, cy + dp(0.5f), thumbR + dp(0.4f), paint);
            }
            paint.setColor(Color.WHITE);
            c.drawCircle(cx, cy, thumbR, paint);
        }

        private int blend(int c1, int c2, float t) {
            float inv = 1f - t;
            int a = Math.round(Color.alpha(c1) * inv + Color.alpha(c2) * t);
            int r = Math.round(Color.red(c1) * inv + Color.red(c2) * t);
            int g = Math.round(Color.green(c1) * inv + Color.green(c2) * t);
            int b = Math.round(Color.blue(c1) * inv + Color.blue(c2) * t);
            return Color.argb(a, r, g, b);
        }
    }

    /** Thin minimal #3482FF progress bar for OneDrive capacity. */
    public final class QuotaBar extends View {
        private final Paint paint = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final float target;
        private float progress;
        private ValueAnimator animator;

        public QuotaBar(double from, double to) {
            super(MiuixStyle.this.context);
            progress = Math.max(0f, Math.min(1f, (float) from / 100f));
            target = Math.max(0f, Math.min(1f, (float) to / 100f));
            setImportantForAccessibility(IMPORTANT_FOR_ACCESSIBILITY_NO);
        }

        @Override protected void onAttachedToWindow() {
            super.onAttachedToWindow();
            if (progress == target || !ValueAnimator.areAnimatorsEnabled()) { progress = target; return; }
            animator = ValueAnimator.ofFloat(progress, target);
            animator.setDuration(480);
            animator.setInterpolator(new DecelerateInterpolator());
            animator.addUpdateListener(a -> { progress = (Float) a.getAnimatedValue(); invalidate(); });
            animator.start();
        }

        @Override protected void onDetachedFromWindow() {
            if (animator != null) { animator.cancel(); animator = null; }
            super.onDetachedFromWindow();
        }

        @Override protected void onDraw(Canvas c) {
            float h = getHeight(), r = h / 2f;
            paint.setColor(trackBg);
            c.drawRoundRect(0, 0, getWidth(), h, r, r, paint);
            if (progress > 0f) {
                paint.setColor(BLUE);
                float fillW = Math.max(h, progress * getWidth());
                c.drawRoundRect(0, 0, Math.min(getWidth(), fillW), h, r, r, paint);
            }
        }
    }

    /** Builds a calm bottom-anchored Miuix-style rounded dialog. */
    public Dialog createSheet(String title, View bodyContent, int bottomInset,
                              String secondaryLabel, Runnable secondaryAction,
                              String primaryLabel, Runnable primaryAction) {
        final Dialog dialog = new Dialog(context);
        dialog.requestWindowFeature(Window.FEATURE_NO_TITLE);

        FrameLayout outer = new FrameLayout(context);
        LinearLayout sheet = stack(false);
        sheet.setBackground(rounded(card, 26));
        sheet.setPadding(dp(22), dp(22), dp(22), dp(20));

        TextView heading = text(title, 19, ink, 600);
        heading.setAccessibilityHeading(true);
        heading.setGravity(Gravity.START | Gravity.CENTER_VERTICAL);
        sheet.addView(heading, new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT));

        final int maxBodyHeight = Math.round(context.getResources().getDisplayMetrics().heightPixels * 0.56f);
        ScrollView scroll = new ScrollView(context) {
            @Override protected void onMeasure(int widthMeasureSpec, int heightMeasureSpec) {
                int capped = MeasureSpec.makeMeasureSpec(maxBodyHeight, MeasureSpec.AT_MOST);
                super.onMeasure(widthMeasureSpec, capped);
            }
        };
        scroll.setVerticalScrollBarEnabled(false);
        scroll.setOverScrollMode(View.OVER_SCROLL_IF_CONTENT_SCROLLS);
        scroll.addView(bodyContent, new FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.WRAP_CONTENT));
        LinearLayout.LayoutParams bodyLp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT);
        bodyLp.topMargin = dp(14);
        bodyLp.bottomMargin = dp(18);
        sheet.addView(scroll, bodyLp);

        LinearLayout buttons = stack(true);
        if (secondaryLabel != null) {
            TextView sec = sheetButton(secondaryLabel, false, v -> {
                if (secondaryAction != null) secondaryAction.run();
                else dialog.dismiss();
            });
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(0, dp(46), 1f);
            lp.setMarginEnd(dp(10));
            buttons.addView(sec, lp);
        }
        TextView pri = sheetButton(primaryLabel != null ? primaryLabel : "知道了", true, v -> {
            if (primaryAction != null) primaryAction.run();
            else dialog.dismiss();
        });
        LinearLayout.LayoutParams priLp = new LinearLayout.LayoutParams(
                secondaryLabel != null ? 0 : LinearLayout.LayoutParams.MATCH_PARENT, dp(46),
                secondaryLabel != null ? 1f : 0f);
        buttons.addView(pri, priLp);
        sheet.addView(buttons, new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT));

        FrameLayout.LayoutParams sheetLp = new FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.WRAP_CONTENT,
                Gravity.BOTTOM | Gravity.CENTER_HORIZONTAL);
        sheetLp.setMargins(dp(14), dp(24), dp(14), Math.max(dp(14), bottomInset + dp(10)));
        outer.addView(sheet, sheetLp);

        dialog.setContentView(outer);
        dialog.setCanceledOnTouchOutside(true);
        Window window = dialog.getWindow();
        if (window != null) {
            window.setBackgroundDrawable(new ColorDrawable(Color.TRANSPARENT));
            window.setLayout(WindowManager.LayoutParams.MATCH_PARENT,
                    WindowManager.LayoutParams.WRAP_CONTENT);
            window.setGravity(Gravity.BOTTOM);
            window.setDimAmount(dark ? 0.56f : 0.32f);
            window.addFlags(WindowManager.LayoutParams.FLAG_DIM_BEHIND);
            WindowManager.LayoutParams attr = window.getAttributes();
            attr.width = WindowManager.LayoutParams.MATCH_PARENT;
            window.setAttributes(attr);
        }
        return dialog;
    }

    private TextView sheetButton(String label, boolean primary, View.OnClickListener onClick) {
        TextView btn = text(label, 15, primary ? Color.WHITE : ink, 550);
        btn.setGravity(Gravity.CENTER);
        btn.setBackground(rounded(primary ? BLUE : (dark ? 0xff2c2c2e : 0xffefefF1), 23));
        clickable(btn, 23, onClick);
        return btn;
    }
}
