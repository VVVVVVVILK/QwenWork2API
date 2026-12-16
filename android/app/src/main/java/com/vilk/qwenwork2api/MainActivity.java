package com.vilk.qwenwork2api;

import android.Manifest;
import android.annotation.SuppressLint;
import android.app.Activity;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageInfo;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.Message;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.webkit.JavascriptInterface;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceRequest;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

/**
 * QwenWork2API 手机端主界面：
 * - 视觉呼应「宣纸墨绿鎏金」体系（墨绿 #183f32 顶栏 + 宣纸米白 #f4f0e4 主背景）
 * - 内嵌 WebView 加载本地 http://127.0.0.1:8686/ 控制台
 * - 点击 PKCE 设备码外部授权链接（如 gateway.qwenwork.cn）自动拉起手机系统浏览器完成授权
 */
public class MainActivity extends Activity implements GatewayService.StateListener {

    private static final int REQ_POST_NOTIFICATIONS = 1001;
    private static final int REQ_FILE_CHOOSER = 1002;
    private static final String PREFS_RUNTIME = "qwenwork_runtime";
    private static final String KEY_WEB_VER_CODE = "web_version_code";
    private static final String KEY_WEB_VER_NAME = "web_version_name";

    // 宣纸墨绿鎏金配色
    private static final int COLOR_CREAM = Color.parseColor("#f4f0e4");
    private static final int COLOR_GREEN = Color.parseColor("#183f32");
    private static final int COLOR_GREEN_MID = Color.parseColor("#245443");
    private static final int COLOR_GOLD = Color.parseColor("#b48a52");
    private static final int COLOR_GOLD_SOFT = Color.parseColor("#d7bc85");
    private static final int COLOR_INK = Color.parseColor("#27352e");
    private static final int COLOR_MUTED = Color.parseColor("#5f6d64");
    private static final int COLOR_LINE = Color.parseColor("#33183f32");
    private static final int COLOR_LINE_LIGHT = Color.parseColor("#44f4f0e4");
    private static final int COLOR_DANGER = Color.parseColor("#9a3b34");
    private static final int COLOR_OK_DOT = Color.parseColor("#6ee7b7");

    private View statusDot;
    private TextView statusTitle;
    private TextView statusSub;
    private Button btnCopyV1;
    private Button btnToggle;

    private WebView webView;
    private LinearLayout placeholderBox;
    private TextView placeholderTitle;
    private TextView placeholderDesc;
    private Button btnPlaceholderStart;

    private ValueCallback<Uri[]> filePathCallback;
    private boolean webLoaded = false;
    private long appVersionCode = 0L;
    private boolean upgradedWebCacheCleared = false;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        buildUI();
        requestNotificationPermissionIfNeeded();

        if (GatewayService.getState() == GatewayService.STATE_STOPPED) {
            GatewayService.startGateway(this);
        }
    }

    @Override
    protected void onStart() {
        super.onStart();
        GatewayService.addListener(this);
        onGatewayStateChanged(GatewayService.getState(), GatewayService.getMessage());
    }

    @Override
    protected void onStop() {
        GatewayService.removeListener(this);
        super.onStop();
    }

    @Override
    protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        if (requestCode == REQ_FILE_CHOOSER) {
            if (filePathCallback != null) {
                Uri[] results = null;
                if (resultCode == RESULT_OK && data != null) {
                    if (data.getClipData() != null) {
                        int count = data.getClipData().getItemCount();
                        results = new Uri[count];
                        for (int i = 0; i < count; i++) {
                            results[i] = data.getClipData().getItemAt(i).getUri();
                        }
                    } else if (data.getData() != null) {
                        results = new Uri[]{data.getData()};
                    }
                }
                filePathCallback.onReceiveValue(results);
                filePathCallback = null;
            }
            return;
        }
        super.onActivityResult(requestCode, resultCode, data);
    }

    @Override
    public void onBackPressed() {
        if (webView != null && webView.getVisibility() == View.VISIBLE && webView.canGoBack()) {
            webView.goBack();
            return;
        }
        moveTaskToBack(true);
    }

    @Override
    protected void onDestroy() {
        if (filePathCallback != null) {
            filePathCallback.onReceiveValue(null);
            filePathCallback = null;
        }
        if (webView != null) {
            webView.destroy();
            webView = null;
        }
        super.onDestroy();
    }

    private void requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
                requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, REQ_POST_NOTIFICATIONS);
            }
        }
    }

    private int dp(int v) {
        return Math.round(TypedValue.applyDimension(
                TypedValue.COMPLEX_UNIT_DIP, v, getResources().getDisplayMetrics()));
    }

    private GradientDrawable makeBox(int fill, int stroke, int strokeDp, int radiusDp) {
        GradientDrawable d = new GradientDrawable();
        d.setColor(fill);
        d.setCornerRadius(dp(radiusDp));
        if (strokeDp > 0) {
            d.setStroke(dp(strokeDp), stroke);
        }
        return d;
    }

    @SuppressLint({"SetJavaScriptEnabled", "AddJavascriptInterface"})
    private void buildUI() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(COLOR_CREAM);
        root.setLayoutParams(new ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        // 顶部松柏墨绿原生控制条
        LinearLayout topBar = new LinearLayout(this);
        topBar.setOrientation(LinearLayout.HORIZONTAL);
        topBar.setGravity(Gravity.CENTER_VERTICAL);
        topBar.setBackgroundColor(COLOR_GREEN);
        topBar.setPadding(dp(12), dp(8), dp(12), dp(8));

        statusDot = new View(this);
        LinearLayout.LayoutParams dotLp = new LinearLayout.LayoutParams(dp(10), dp(10));
        dotLp.setMarginEnd(dp(8));
        statusDot.setLayoutParams(dotLp);
        statusDot.setBackground(makeBox(COLOR_GOLD_SOFT, COLOR_LINE_LIGHT, 1, 5));
        topBar.addView(statusDot);

        LinearLayout titleCol = new LinearLayout(this);
        titleCol.setOrientation(LinearLayout.VERTICAL);
        LinearLayout.LayoutParams titleColLp = new LinearLayout.LayoutParams(
                0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        titleCol.setLayoutParams(titleColLp);

        statusTitle = new TextView(this);
        statusTitle.setText("QwenWork2API");
        statusTitle.setTextColor(COLOR_CREAM);
        statusTitle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
        statusTitle.setTypeface(Typeface.SERIF, Typeface.BOLD);
        titleCol.addView(statusTitle);

        statusSub = new TextView(this);
        statusSub.setText(GatewayService.LISTEN_ADDR);
        statusSub.setTextColor(COLOR_GOLD_SOFT);
        statusSub.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
        statusSub.setTypeface(Typeface.MONOSPACE);
        titleCol.addView(statusSub);
        topBar.addView(titleCol);

        btnCopyV1 = new Button(this);
        btnCopyV1.setText("复制 /v1");
        btnCopyV1.setAllCaps(false);
        btnCopyV1.setTextColor(COLOR_GOLD_SOFT);
        btnCopyV1.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
        btnCopyV1.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
        btnCopyV1.setPadding(dp(10), dp(4), dp(10), dp(4));
        btnCopyV1.setMinHeight(0);
        btnCopyV1.setMinimumHeight(0);
        btnCopyV1.setMinWidth(0);
        btnCopyV1.setMinimumWidth(0);
        btnCopyV1.setBackground(makeBox(COLOR_GREEN_MID, COLOR_GOLD_SOFT, 1, 2));
        LinearLayout.LayoutParams copyLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, dp(32));
        copyLp.setMarginEnd(dp(6));
        btnCopyV1.setLayoutParams(copyLp);
        btnCopyV1.setOnClickListener(v -> copyToClipboard(GatewayService.API_V1_URL, "已复制 " + GatewayService.API_V1_URL));
        topBar.addView(btnCopyV1);

        btnToggle = new Button(this);
        btnToggle.setText("启动");
        btnToggle.setAllCaps(false);
        btnToggle.setTextColor(COLOR_GREEN);
        btnToggle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 11);
        btnToggle.setTypeface(Typeface.MONOSPACE, Typeface.BOLD);
        btnToggle.setPadding(dp(12), dp(4), dp(12), dp(4));
        btnToggle.setMinHeight(0);
        btnToggle.setMinimumHeight(0);
        btnToggle.setMinWidth(0);
        btnToggle.setMinimumWidth(0);
        btnToggle.setBackground(makeBox(COLOR_CREAM, COLOR_CREAM, 1, 2));
        btnToggle.setLayoutParams(new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, dp(32)));
        btnToggle.setOnClickListener(v -> toggleGateway());
        topBar.addView(btnToggle);

        root.addView(topBar);

        View divider = new View(this);
        divider.setBackgroundColor(COLOR_GOLD);
        divider.setLayoutParams(new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, dp(1)));
        root.addView(divider);

        // 主体容器
        FrameLayout body = new FrameLayout(this);
        body.setLayoutParams(new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f));

        webView = new WebView(this);
        webView.setBackgroundColor(COLOR_CREAM);
        webView.setLayoutParams(new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));
        configureWebView(webView);
        clearWebCacheOnUpgradeIfNeeded(webView);
        webView.setVisibility(View.INVISIBLE);
        body.addView(webView);

        placeholderBox = new LinearLayout(this);
        placeholderBox.setOrientation(LinearLayout.VERTICAL);
        placeholderBox.setGravity(Gravity.CENTER);
        placeholderBox.setBackgroundColor(COLOR_CREAM);
        placeholderBox.setPadding(dp(28), dp(24), dp(28), dp(24));
        placeholderBox.setLayoutParams(new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        placeholderTitle = new TextView(this);
        placeholderTitle.setText("QwenWork2API 启动中...");
        placeholderTitle.setTextColor(COLOR_GREEN);
        placeholderTitle.setTextSize(TypedValue.COMPLEX_UNIT_SP, 18);
        placeholderTitle.setTypeface(Typeface.SERIF, Typeface.BOLD);
        placeholderTitle.setGravity(Gravity.CENTER);
        placeholderBox.addView(placeholderTitle);

        placeholderDesc = new TextView(this);
        placeholderDesc.setText("监听地址: " + GatewayService.BASE_URL + "\n正在等待本地服务就绪");
        placeholderDesc.setTextColor(COLOR_MUTED);
        placeholderDesc.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        placeholderDesc.setGravity(Gravity.CENTER);
        LinearLayout.LayoutParams descLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        descLp.topMargin = dp(10);
        descLp.bottomMargin = dp(18);
        placeholderDesc.setLayoutParams(descLp);
        placeholderBox.addView(placeholderDesc);

        btnPlaceholderStart = new Button(this);
        btnPlaceholderStart.setText("启动本地网关");
        btnPlaceholderStart.setAllCaps(false);
        btnPlaceholderStart.setTextColor(COLOR_CREAM);
        btnPlaceholderStart.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
        btnPlaceholderStart.setTypeface(Typeface.SERIF, Typeface.BOLD);
        btnPlaceholderStart.setPadding(dp(22), dp(10), dp(22), dp(10));
        btnPlaceholderStart.setBackground(makeBox(COLOR_GREEN, COLOR_LINE, 1, 2));
        btnPlaceholderStart.setOnClickListener(v -> GatewayService.startGateway(this));
        btnPlaceholderStart.setVisibility(View.GONE);
        placeholderBox.addView(btnPlaceholderStart);

        body.addView(placeholderBox);
        root.addView(body);
        setContentView(root);
    }

    @SuppressLint({"SetJavaScriptEnabled", "AddJavascriptInterface"})
    private void configureWebView(WebView wv) {
        wv.setOverScrollMode(View.OVER_SCROLL_NEVER);
        wv.setHorizontalScrollBarEnabled(false);
        WebSettings s = wv.getSettings();
        s.setJavaScriptEnabled(true);
        s.setDomStorageEnabled(true);
        s.setDatabaseEnabled(true);
        s.setUseWideViewPort(true);
        s.setLoadWithOverviewMode(true);
        s.setSupportZoom(false);
        s.setBuiltInZoomControls(false);
        s.setDisplayZoomControls(false);
        s.setSupportMultipleWindows(true);
        s.setJavaScriptCanOpenWindowsAutomatically(true);
        s.setCacheMode(WebSettings.LOAD_NO_CACHE);
        s.setTextZoom(100);
        String ua = s.getUserAgentString();
        if (ua != null && !ua.contains("QwenWorkAndroid")) {
            s.setUserAgentString(ua + " QwenWorkAndroid");
        }

        AndroidBridge bridge = new AndroidBridge();
        wv.addJavascriptInterface(bridge, "QwenWorkAndroid");
        wv.addJavascriptInterface(bridge, "AndroidBridge");

        wv.setWebViewClient(new WebViewClient() {
            @Override
            public void onPageFinished(WebView view, String url) {
                super.onPageFinished(view, url);
                if (view != null) {
                    view.evaluateJavascript(
                            "document.documentElement.classList.add('is-android-webview');",
                            null
                    );
                }
            }

            @Override
            public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
                Uri uri = request.getUrl();
                if (isExternalUrl(uri)) {
                    openInSystemBrowser(uri.toString());
                    return true;
                }
                return false;
            }

            @Override
            @SuppressWarnings("deprecation")
            public boolean shouldOverrideUrlLoading(WebView view, String url) {
                if (url != null && isExternalUrl(Uri.parse(url))) {
                    openInSystemBrowser(url);
                    return true;
                }
                return false;
            }
        });

        wv.setWebChromeClient(new WebChromeClient() {
            @Override
            public boolean onCreateWindow(WebView view, boolean isDialog, boolean isUserGesture, Message resultMsg) {
                WebView.HitTestResult hit = view.getHitTestResult();
                if (hit != null && hit.getExtra() != null && isExternalUrl(Uri.parse(hit.getExtra()))) {
                    openInSystemBrowser(hit.getExtra());
                    return false;
                }
                WebView tmp = new WebView(MainActivity.this);
                tmp.setWebViewClient(new WebViewClient() {
                    @Override
                    public boolean shouldOverrideUrlLoading(WebView v, WebResourceRequest req) {
                        if (req != null && req.getUrl() != null) {
                            openInSystemBrowser(req.getUrl().toString());
                        }
                        v.destroy();
                        return true;
                    }

                    @Override
                    @SuppressWarnings("deprecation")
                    public boolean shouldOverrideUrlLoading(WebView v, String url) {
                        if (url != null) {
                            openInSystemBrowser(url);
                        }
                        v.destroy();
                        return true;
                    }
                });
                WebView.WebViewTransport transport = (WebView.WebViewTransport) resultMsg.obj;
                transport.setWebView(tmp);
                resultMsg.sendToTarget();
                return true;
            }

            @Override
            public boolean onShowFileChooser(WebView webView, ValueCallback<Uri[]> filePathCallback, FileChooserParams fileChooserParams) {
                if (MainActivity.this.filePathCallback != null) {
                    MainActivity.this.filePathCallback.onReceiveValue(null);
                }
                MainActivity.this.filePathCallback = filePathCallback;
                try {
                    Intent intent = fileChooserParams.createIntent();
                    intent.putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true);
                    startActivityForResult(intent, REQ_FILE_CHOOSER);
                    return true;
                } catch (Exception e) {
                    MainActivity.this.filePathCallback = null;
                    Toast.makeText(MainActivity.this, "无法打开文件选择器", Toast.LENGTH_SHORT).show();
                    return false;
                }
            }
        });
    }

    private boolean isExternalUrl(Uri uri) {
        if (uri == null) {
            return false;
        }
        String scheme = uri.getScheme();
        if (!"http".equalsIgnoreCase(scheme) && !"https".equalsIgnoreCase(scheme)) {
            return false;
        }
        String host = uri.getHost();
        if (host == null) {
            return false;
        }
        return !("127.0.0.1".equals(host) || "localhost".equalsIgnoreCase(host));
    }

    private void openInSystemBrowser(String url) {
        try {
            Intent intent = new Intent(Intent.ACTION_VIEW, Uri.parse(url));
            intent.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            startActivity(intent);
        } catch (Exception e) {
            Toast.makeText(this, "无法打开系统浏览器，请复制链接后手动访问", Toast.LENGTH_LONG).show();
        }
    }

    private void copyToClipboard(String text, String toastMsg) {
        ClipboardManager cm = (ClipboardManager) getSystemService(Context.CLIPBOARD_SERVICE);
        if (cm != null) {
            cm.setPrimaryClip(ClipData.newPlainText("QwenWork2API", text));
            Toast.makeText(this, toastMsg, Toast.LENGTH_SHORT).show();
        }
    }

    private void toggleGateway() {
        int st = GatewayService.getState();
        if (st == GatewayService.STATE_RUNNING || st == GatewayService.STATE_STARTING) {
            GatewayService.stopGateway(this);
        } else {
            GatewayService.startGateway(this);
        }
    }

    @Override
    public void onGatewayStateChanged(int state, String message) {
        switch (state) {
            case GatewayService.STATE_RUNNING:
                statusDot.setBackground(makeBox(COLOR_OK_DOT, COLOR_LINE_LIGHT, 1, 5));
                statusSub.setText("运行中 · " + GatewayService.LISTEN_ADDR);
                statusSub.setTextColor(COLOR_GOLD_SOFT);
                btnToggle.setText("停止");
                btnToggle.setTextColor(COLOR_CREAM);
                btnToggle.setBackground(makeBox(COLOR_DANGER, COLOR_LINE_LIGHT, 1, 2));
                btnToggle.setEnabled(true);

                placeholderBox.setVisibility(View.GONE);
                webView.setVisibility(View.VISIBLE);
                if (!webLoaded) {
                    webLoaded = true;
                    String url = GatewayService.BASE_URL + "/";
                    if (upgradedWebCacheCleared && appVersionCode > 0) {
                        url = GatewayService.BASE_URL + "/?v=" + appVersionCode;
                    }
                    webView.loadUrl(url);
                }
                break;

            case GatewayService.STATE_STARTING:
                statusDot.setBackground(makeBox(COLOR_GOLD_SOFT, COLOR_LINE_LIGHT, 1, 5));
                statusSub.setText("正在启动本地网关...");
                statusSub.setTextColor(COLOR_GOLD_SOFT);
                btnToggle.setText("启动中");
                btnToggle.setEnabled(false);

                placeholderTitle.setText("QwenWork2API 启动中...");
                placeholderDesc.setText("正在拉起本地核心网关 " + GatewayService.BASE_URL + "\n请稍候 1~2 秒");
                btnPlaceholderStart.setVisibility(View.GONE);
                placeholderBox.setVisibility(View.VISIBLE);
                webView.setVisibility(View.INVISIBLE);
                break;

            case GatewayService.STATE_ERROR:
                webLoaded = false;
                statusDot.setBackground(makeBox(COLOR_DANGER, COLOR_LINE_LIGHT, 1, 5));
                statusSub.setText("启动异常");
                statusSub.setTextColor(COLOR_GOLD_SOFT);
                btnToggle.setText("启动");
                btnToggle.setTextColor(COLOR_GREEN);
                btnToggle.setBackground(makeBox(COLOR_CREAM, COLOR_CREAM, 1, 2));
                btnToggle.setEnabled(true);

                placeholderTitle.setText("本地网关未能启动");
                placeholderDesc.setText(message != null && !message.isEmpty() ? message : "请检查端口占用后重试");
                btnPlaceholderStart.setText("重新启动");
                btnPlaceholderStart.setVisibility(View.VISIBLE);
                placeholderBox.setVisibility(View.VISIBLE);
                webView.setVisibility(View.INVISIBLE);
                break;

            default:
                webLoaded = false;
                statusDot.setBackground(makeBox(COLOR_MUTED, COLOR_LINE_LIGHT, 1, 5));
                statusSub.setText("已停止 · " + GatewayService.LISTEN_ADDR);
                statusSub.setTextColor(COLOR_GOLD_SOFT);
                btnToggle.setText("启动");
                btnToggle.setTextColor(COLOR_GREEN);
                btnToggle.setBackground(makeBox(COLOR_CREAM, COLOR_CREAM, 1, 2));
                btnToggle.setEnabled(true);

                placeholderTitle.setText("QwenWork2API 已停止");
                placeholderDesc.setText("点击下方或右上角「启动」拉起本地网关\n接口地址: " + GatewayService.API_V1_URL);
                btnPlaceholderStart.setText("启动本地网关");
                btnPlaceholderStart.setVisibility(View.VISIBLE);
                placeholderBox.setVisibility(View.VISIBLE);
                webView.setVisibility(View.INVISIBLE);
                break;
        }
    }

    private void clearWebCacheOnUpgradeIfNeeded(WebView wv) {
        try {
            PackageInfo pi = getPackageManager().getPackageInfo(getPackageName(), 0);
            long curCode = Build.VERSION.SDK_INT >= Build.VERSION_CODES.P ? pi.getLongVersionCode() : pi.versionCode;
            String curName = pi.versionName != null ? pi.versionName : "";
            appVersionCode = curCode;

            SharedPreferences prefs = getSharedPreferences(PREFS_RUNTIME, MODE_PRIVATE);
            long prevCode = prefs.getLong(KEY_WEB_VER_CODE, -1L);
            String prevName = prefs.getString(KEY_WEB_VER_NAME, "");
            if (prevCode != curCode || !curName.equals(prevName)) {
                // 仅清理旧版 WebView 磁盘缓存，完整保留登录 Cookie、localStorage 及 filesDir 下的用户配置与凭据
                wv.clearCache(true);
                upgradedWebCacheCleared = true;
                prefs.edit()
                        .putLong(KEY_WEB_VER_CODE, curCode)
                        .putString(KEY_WEB_VER_NAME, curName)
                        .apply();
            }
        } catch (Exception ignored) {
        }
    }

    private class AndroidBridge {
        @JavascriptInterface
        public void copyText(String text) {
            runOnUiThread(() -> copyToClipboard(text == null ? "" : text, "已复制到剪贴板"));
        }

        @JavascriptInterface
        public void openExternalUrl(String url) {
            if (url != null && !url.trim().isEmpty()) {
                runOnUiThread(() -> openInSystemBrowser(url.trim()));
            }
        }

        @JavascriptInterface
        public boolean isAndroidApp() {
            return true;
        }
    }
}
