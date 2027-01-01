package com.lovitus.mddagent;

import android.Manifest;
import android.app.AlertDialog;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.ComponentName;
import android.content.Intent;
import android.content.ServiceConnection;
import android.content.pm.PackageManager;
import android.content.res.ColorStateList;
import android.hardware.usb.UsbDevice;
import android.hardware.usb.UsbManager;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.IBinder;
import android.provider.Settings;
import android.view.View;
import android.view.WindowInsets;
import android.view.WindowManager;
import android.widget.LinearLayout;
import android.widget.Toast;

import androidx.appcompat.app.AppCompatActivity;
import androidx.fragment.app.Fragment;

import com.google.android.material.badge.BadgeDrawable;
import com.google.zxing.integration.android.IntentIntegrator;
import com.google.zxing.integration.android.IntentResult;
import com.lovitus.mddagent.databinding.ActivityMainBinding;
import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalNotificationDispatcher;
import com.lovitus.mddagent.local.LocalNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.ui.dialer.CallsFragment;
import com.lovitus.mddagent.ui.esim.EsimFragment;
import com.lovitus.mddagent.ui.home.HomeFragment;
import com.lovitus.mddagent.ui.messages.MessagesFragment;
import com.lovitus.mddagent.ui.readers.ReadersFragment;
import com.lovitus.mddagent.ui.settings.SettingsFragment;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.Comparator;
import java.util.Date;
import java.util.List;
import java.util.Locale;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.function.Consumer;

/**
 * Material 3 Fragment navigation host & AppBridge owner.
 * Delegates authentication/onboarding to GatewayAuthController, call/incoming banners to
 * CallSurfaceController, and imperative dialogs/sheets to GatewayDialogs.
 */
public final class MainActivity extends AppCompatActivity implements AppBridge {
    private ActivityMainBinding views;
    private AgentService service;
    private boolean bound, resumed;
    private int tab = TAB_HOME;
    private int renderedTab = -1;

    // Storage & lifecycle state
    private JSONObject savedConfig = new JSONObject();
    private String storageError = "";
    private boolean storageLoaded, startRequested, resettingStorage;
    private long storageReadVersion, savedStorageEpoch = ConfigStore.currentEpoch();

    // Draft & selection state shared between Calls/Messages
    private String selectedLine = "", selectedCard = "", selectedLocalToken = "", draftNumber = "", draftMessage = "";
    private String messageFilterLineId = "", messageFilterCardId = "";
    private int selectedRoute;
    private boolean composingMessage;
    private JSONObject pinnedLine;
    private String replyBannerPeer = "";
    private long composeDraftVersion;
    private boolean selectionFromState, selectionInitialized;

    private Consumer<String> pendingQrCallback;
    private String pendingAnswerLocalCallId = "";
    private boolean startupNotifPrompted;
    private boolean startupBatteryPrompted;
    private boolean gatewaySheetOpen;

    // Test overrides (when service is absent or overridden by instrumentation)
    private UsbPreferences testUsbPrefs;
    private UsbReaderArbiter testArbiter;
    private LocalEsimController testLocalEsim;
    private LocalVowifiController testLocalVowifi;

    // Preserved exact field name for LoginFlowTest reflection
    private final ExecutorService io = Executors.newSingleThreadExecutor();
    private final ExecutorService proxyIo = Executors.newFixedThreadPool(2);
    private final Runnable update = this::updateState;

    private GatewayAuthController auth;
    private CallSurfaceController callSurface;
    private GatewayDialogs dialogs;

    // Preserved exact field name & type for CommunicationUxTest reflection
    private final ServiceConnection binding = new ServiceConnection() {
        @Override
        public void onServiceConnected(ComponentName n, IBinder b) {
            service = ((AgentService.LocalBinder) b).service();
            if (testUsbPrefs != null || testArbiter != null || testLocalEsim != null || testLocalVowifi != null) {
                service.setTestServices(testUsbPrefs, testArbiter, testLocalEsim, testLocalVowifi);
            }
            service.addListener(update);
            render();
            resumeSavedAvailability();
            service.ensureLocalVowifiKeepaliveIfNeeded();
            maybeExecutePendingAnswer();
            if (resumed) service.readerEnvironmentChanged();
        }

        @Override
        public void onServiceDisconnected(ComponentName n) {
            service = null;
            updateState();
        }
    };

    @Override
    public void onCreate(Bundle state) {
        super.onCreate(state);
        initControllers();
        auth.restoreRetained(getLastCustomNonConfigurationInstance());
        if (state != null) {
            selectionFromState = state.containsKey("route") || state.containsKey("line") || state.containsKey("card");
            tab = state.getInt("tab");
            callSurface.setFocusIncoming(state.getString("incoming", ""));
            draftNumber = state.getString("number", "");
            draftMessage = state.getString("message", "");
            selectedLine = state.getString("line", "");
            selectedCard = state.getString("card", "");
            selectedLocalToken = state.getString("local_token", "");
            selectedRoute = state.getInt("route");
            messageFilterLineId = state.getString("message_filter_line", "");
            messageFilterCardId = state.getString("message_filter_card", "");
            composingMessage = state.getBoolean("compose_message");
            replyBannerPeer = state.getString("reply_peer", "");
            startupNotifPrompted = state.getBoolean("startup_notif_prompted", false);
            startupBatteryPrompted = state.getBoolean("startup_battery_prompted", false);
            gatewaySheetOpen = state.getBoolean("gateway_sheet_open", false);
        } else {
            readNotification(getIntent());
        }

        if (Build.VERSION.SDK_INT >= 30) {
            getWindow().setDecorFitsSystemWindows(false);
        }
        getWindow().setSoftInputMode(WindowManager.LayoutParams.SOFT_INPUT_ADJUST_RESIZE);

        views = ActivityMainBinding.inflate(getLayoutInflater());
        setContentView(views.getRoot());
        setupChrome();
        render();
    }

    private void initControllers() {
        auth = new GatewayAuthController(this, io, new GatewayAuthController.Host() {
            @Override public boolean isResettingStorage() { return resettingStorage; }
            @Override public String storageError() { return storageError; }
            @Override public JSONObject savedConfig() { return savedConfig; }
            @Override public long savedStorageEpoch() { return savedStorageEpoch; }
            @Override public void showError(String message) { MainActivity.this.showError(message); }
            @Override public void showConfirm(String message, Runnable onConfirm) { MainActivity.this.showConfirm(message, onConfirm); }
            @Override public void launchQrScanner(Consumer<String> onResult) { MainActivity.this.launchQrScanner(onResult); }
            @Override public void reloadStorage() { MainActivity.this.reloadStorage(); }
            @Override public void render() { MainActivity.this.render(); }
            @Override public void onAuthenticated(JSONObject cfg) {
                requestNotification();
                String prevScope = savedConfig == null ? "" : savedConfig.optString("account_scope");
                String prevPid = savedConfig == null ? "" : savedConfig.optString("principal_id");
                String nextScope = cfg == null ? "" : cfg.optString("account_scope");
                String nextPid = cfg == null ? "" : cfg.optString("principal_id");
                boolean principalChanged = (!prevScope.isEmpty() && !prevScope.equals(nextScope))
                    || (!prevPid.isEmpty() && !prevPid.equals(nextPid));
                if (principalChanged) {
                    selectedLine = "";
                    selectedCard = "";
                    selectedLocalToken = "";
                    messageFilterLineId = "";
                    messageFilterCardId = "";
                    draftNumber = "";
                    draftMessage = "";
                    pinnedLine = null;
                    replyBannerPeer = "";
                    composeDraftVersion++;
                    dialogs.closeHistory();
                    callSurface.setFocusIncoming("");
                }
                savedConfig = cfg;
                startAvailability();
                MainActivity.this.render();
            }
        });

        callSurface = new CallSurfaceController(this, io, new CallSurfaceController.Host() {
            @Override public void openCallsTab() { openTab(TAB_CALLS); }
            @Override public void refreshCallsTab() { refreshCurrentFragment(); }
            @Override public void openIncomingCallsDialog() { MainActivity.this.openIncomingCallsDialog(); }
            @Override public void startRemoteCall(JSONObject line, String mode, String number, JSONObject incoming) {
                MainActivity.this.startRemoteCall(line, mode, number, incoming);
            }
            @Override public void rejectRemoteIncoming(JSONObject line, String mode, JSONObject incoming) {
                MainActivity.this.rejectRemoteIncoming(line, mode, incoming);
            }
            @Override public void answerLocalIncoming(LocalVowifiController lv, String callId) {
                MainActivity.this.answerLocalIncoming(lv, callId);
            }
            @Override public void rejectLocalIncoming(LocalVowifiController lv, String callId) {
                io.execute(() -> {
                    try { lv.reject(callId); }
                    catch (Exception e) { runOnUiThread(() -> showError(e.getMessage())); }
                });
            }
        });

        dialogs = new GatewayDialogs(this, new GatewayDialogs.Host() {
            @Override public AgentService service() { return service; }
            @Override public boolean isLoggedIn() { return MainActivity.this.isLoggedIn(); }
            @Override public boolean isOnline() { return MainActivity.this.isOnline(); }
            @Override public boolean isAvailable() { return MainActivity.this.isAvailable(); }
            @Override public boolean isMemberRole() { return MainActivity.this.isMemberRole(); }
            @Override public String currentUsername() { return MainActivity.this.currentUsername(); }
            @Override public void openMyUsageDialog() { MainActivity.this.openMyUsageDialog(); }
            @Override public JSONObject savedConfig() { return savedConfig; }
            @Override public JSONArray linesArray() { return MainActivity.this.linesArray(); }
            @Override public void populateLoginSection(LinearLayout container) { auth.populateLoginSection(container); }
            @Override public void onGatewayHubLoginDestroyed(boolean persistDraft) {
                auth.captureLoginDraft();
                if (persistDraft && !auth.isLoginBusy()) auth.persistLoginDraft();
                auth.onLoginContainerDestroyed();
            }
            @Override public long loginFormRevision() { return auth.formRevision(); }
            @Override public void startAvailability() { MainActivity.this.startAvailability(); }
            @Override public void pauseAvailability() { MainActivity.this.pauseAvailability(); }
            @Override public void refreshGatewayStatus() {
                if (service == null) return;
                if (MainActivity.this.isLoggedIn() && !MainActivity.this.isAvailable()) {
                    MainActivity.this.startAvailability();
                } else {
                    MainActivity.this.refreshLineNumbers(true);
                    MainActivity.this.syncMessages();
                    service.syncAttachedUsbWithArbiter(false);
                }
                updateState();
            }
            @Override public void openGatewayBrowser() { MainActivity.this.openGatewayBrowser(); }
            @Override public void openConfirmedRemovedCardsDialog() { MainActivity.this.openConfirmedRemovedCardsDialog(); }
            @Override public void signInAgain() { MainActivity.this.signInAgain(); }
            @Override public void logoutAccount() { MainActivity.this.logoutAccount(); }
            @Override public void onGatewayHubDismissedByUser() { gatewaySheetOpen = false; }
            @Override public void showError(String message) { MainActivity.this.showError(message); }
            @Override public void showConfirm(String message, Runnable onConfirm) { MainActivity.this.showConfirm(message, onConfirm); }
            @Override public void startRemoteCall(JSONObject line, String mode, String number, JSONObject incoming) {
                MainActivity.this.startRemoteCall(line, mode, number, incoming);
            }
            @Override public void rejectRemoteIncoming(JSONObject line, String mode, JSONObject incoming) {
                MainActivity.this.rejectRemoteIncoming(line, mode, incoming);
            }
            @Override public void onPinnedLineSelected(JSONObject chosen) {
                pinnedLine = chosen;
                replyBannerPeer = "";
            }
            @Override public void onLinePickedInSheet() { replyBannerPeer = ""; }
            @Override public void captureCurrentFragmentDraft() { MainActivity.this.captureCurrentFragmentDraft(); }
            @Override public String currentDraftMessage() { return draftMessage; }
            @Override public void onReplyPrepared(JSONObject fresh, String id, String card, String mode, String target) {
                pinnedLine = fresh;
                replyBannerPeer = target;
                selectedLine = id;
                selectedCard = card;
                selectedRoute = mode.equals("cellular") ? 1 : 0;
                draftNumber = target;
                draftMessage = "";
                tab = TAB_MESSAGES;
                composingMessage = true;
                composeDraftVersion++;
                render();
            }
        });
    }

    @Override
    public Object onRetainCustomNonConfigurationInstance() {
        return auth.retainForConfigChange(resettingStorage);
    }

    private void setupChrome() {
        views.mainRoot.setBackgroundColor(ThemeTokens.bgPage(this));
        views.headerBar.setBackgroundColor(ThemeTokens.bgPage(this));
        views.primaryBar.setBackgroundColor(ThemeTokens.bgPage(this));
        views.navDivider.setBackgroundColor(ThemeTokens.divider(this));
        views.bottomNavigation.setBackgroundColor(ThemeTokens.bgCard(this));
        views.bottomNavigation.setItemActiveIndicatorEnabled(true);
        views.bottomNavigation.setItemActiveIndicatorColor(ColorStateList.valueOf(ThemeTokens.tonalTealBg(this)));
        ColorStateList navColors = new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
            new int[]{ThemeTokens.primary(this), ThemeTokens.textSecondary(this)});
        views.bottomNavigation.setItemIconTintList(navColors);
        views.bottomNavigation.setItemTextColor(navColors);

        views.pageTitle.setTextColor(ThemeTokens.textPrimary(this));
        views.gatewayStatus.setOnClickListener(v -> openGatewayHub());
        views.operationNoticeClose.setOnClickListener(v -> {
            if (service != null) service.dismissNotice();
        });
        views.operationNotice.setOnClickListener(v -> {
            if (service == null) return;
            String text = service.notice.render(this);
            if (text.isEmpty()) return;
            new AlertDialog.Builder(this)
                .setMessage(text)
                .setPositiveButton(R.string.dismiss_notice, (d, w) -> {
                    if (service != null) service.dismissNotice();
                })
                .setNegativeButton(R.string.close, null)
                .show();
        });
        views.headerEsimBtn.setBackgroundTintList(ColorStateList.valueOf(ThemeTokens.tonalTealBg(this)));
        views.headerEsimBtn.setTextColor(ThemeTokens.tonalTealText(this));
        views.headerEsimBtn.setIconTint(ColorStateList.valueOf(ThemeTokens.tonalTealText(this)));
        views.headerEsimBtn.setStrokeColor(ColorStateList.valueOf(ThemeTokens.tonalTealStroke(this)));
        views.headerEsimBtn.setStrokeWidth(Math.max(1, ThemeTokens.dp(this, 1)));
        views.headerEsimBtn.setOnClickListener(v -> openEsim());

        views.bottomNavigation.setOnItemSelectedListener(item -> {
            int next = tabForMenuId(item.getItemId());
            if (next >= 0 && tab != next) {
                tab = next;
                if (next == TAB_MESSAGES && unreadSmsCount() > 0) {
                    composingMessage = false;
                }
                callSurface.setFocusIncoming("");
                render();
            }
            return true;
        });
        views.bottomNavigation.setOnItemReselectedListener(item -> {
            if (tab == TAB_ESIM) {
                int next = tabForMenuId(item.getItemId());
                if (next >= 0) {
                    tab = next;
                    callSurface.setFocusIncoming("");
                    render();
                }
            }
        });

        views.mainRoot.setOnApplyWindowInsetsListener((view, insets) -> {
            if (Build.VERSION.SDK_INT >= 30) {
                android.graphics.Insets bars = insets.getInsets(WindowInsets.Type.systemBars());
                boolean imeVisible = insets.isVisible(WindowInsets.Type.ime());
                int bottom = Math.max(bars.bottom, insets.getInsets(WindowInsets.Type.ime()).bottom);
                views.headerBar.setPadding(ThemeTokens.dp(this, 16) + bars.left,
                    ThemeTokens.dp(this, 8) + bars.top, ThemeTokens.dp(this, 16) + bars.right,
                    ThemeTokens.dp(this, 8));
                views.primaryBar.setPadding(ThemeTokens.dp(this, 16) + bars.left,
                    ThemeTokens.dp(this, 6), ThemeTokens.dp(this, 16) + bars.right,
                    imeVisible ? ThemeTokens.dp(this, 6) + bottom : ThemeTokens.dp(this, 8));
                views.bottomNavigation.setVisibility(imeVisible ? View.GONE : View.VISIBLE);
                views.bottomNavigation.setPadding(bars.left, 0, bars.right, bars.bottom);
                return WindowInsets.CONSUMED;
            }
            return insets.consumeSystemWindowInsets();
        });
    }

    private static int tabForMenuId(int id) {
        if (id == R.id.tab_home) return TAB_HOME;
        if (id == R.id.tab_calls) return TAB_CALLS;
        if (id == R.id.tab_messages) return TAB_MESSAGES;
        if (id == R.id.tab_readers) return TAB_READERS;
        if (id == R.id.tab_settings) return TAB_SETTINGS;
        return -1;
    }

    private void readNotification(Intent intent) {
        if (intent == null) return;
        String event = intent.getStringExtra("incoming_event");
        if (event != null) {
            callSurface.setFocusIncoming(event);
            tab = TAB_CALLS;
            android.app.NotificationManager nm = getSystemService(android.app.NotificationManager.class);
            if (nm != null) nm.cancel(event, 3);
        }
        if (intent.getBooleanExtra("answer_incoming", false)) {
            String localCid = intent.getStringExtra("local_call_id");
            if (localCid != null && !localCid.isEmpty()) {
                pendingAnswerLocalCallId = localCid;
            }
        }
        if (intent.getBooleanExtra("open_calls", false)) {
            tab = TAB_CALLS;
        }
        if (intent.getBooleanExtra("open_messages", false)) {
            tab = TAB_MESSAGES;
            composingMessage = false;
            composeDraftVersion++;
        }
        intent.removeExtra("incoming_event");
        intent.removeExtra("answer_incoming");
        intent.removeExtra("local_call_id");
        intent.removeExtra("open_calls");
        intent.removeExtra("open_messages");
    }

    private void maybeExecutePendingAnswer() {
        String cid = pendingAnswerLocalCallId;
        if (cid == null || cid.isEmpty()) return;
        LocalVowifiController lv = localVowifi();
        if (lv == null) return;
        LocalVowifiController.State st = lv.state();
        if (st.pendingIncoming != null && cid.equals(st.pendingIncoming.callId)) {
            pendingAnswerLocalCallId = "";
            answerLocalIncoming(lv, cid);
        }
    }

    @Override
    protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        readNotification(intent);
        maybeExecutePendingAnswer();
        render();
        if (UsbManager.ACTION_USB_DEVICE_ATTACHED.equals(intent.getAction()) && service != null) {
            service.readerEnvironmentChanged();
        }
    }

    @Override
    protected void onStart() {
        super.onStart();
        bound = bindService(new Intent(this, AgentService.class), binding, BIND_AUTO_CREATE);
        reloadStorage();
    }

    @Override
    protected void onResume() {
        super.onResume();
        resumed = true;
        maybePromptStartupPermissions();
        if (service != null) service.readerEnvironmentChanged();
        updateState();
    }

    @Override
    public void onRequestPermissionsResult(int requestCode, String[] permissions, int[] grantResults) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults);
        updateState();
    }

    private void maybePromptStartupPermissions() {
        if (PermissionReadiness.isInstrumentationTestProcess()) return;
        if (!startupNotifPrompted && Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            startupNotifPrompted = true;
            requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 21);
            return;
        }
        if (!startupBatteryPrompted && !PermissionReadiness.isIgnoringBatteryOptimizations(this)) {
            startupBatteryPrompted = true;
            PermissionReadiness.openBatteryExemptionOrSettings(this, true);
        }
    }

    @Override
    protected void onPause() {
        resumed = false;
        super.onPause();
    }

    @Override
    protected void onStop() {
        storageReadVersion++;
        auth.onStop();
        dialogs.closeAll();
        if (service != null) service.removeListener(update);
        if (bound) {
            unbindService(binding);
            bound = false;
        }
        service = null;
        super.onStop();
    }

    @Override
    protected void onDestroy() {
        auth.onDestroy();
        io.shutdown();
        proxyIo.shutdownNow();
        super.onDestroy();
    }

    @Override
    protected void onSaveInstanceState(Bundle state) {
        captureCurrentFragmentDraft();
        state.putBoolean("compose_message", composingMessage);
        state.putInt("tab", tab);
        state.putString("incoming", callSurface.focusIncoming());
        state.putString("number", draftNumber);
        state.putString("message", draftMessage);
        state.putString("line", selectedLine);
        state.putString("card", selectedCard);
        state.putString("local_token", selectedLocalToken);
        state.putInt("route", selectedRoute);
        state.putString("message_filter_line", messageFilterLineId);
        state.putString("message_filter_card", messageFilterCardId);
        state.putString("reply_peer", replyBannerPeer);
        state.putBoolean("startup_notif_prompted", startupNotifPrompted);
        state.putBoolean("startup_battery_prompted", startupBatteryPrompted);
        state.putBoolean("gateway_sheet_open", gatewaySheetOpen);
        super.onSaveInstanceState(state);
    }

    @Override
    protected void onActivityResult(int code, int result, Intent data) {
        IntentResult scan = IntentIntegrator.parseActivityResult(code, result, data);
        if (scan != null) {
            Consumer<String> cb = pendingQrCallback;
            pendingQrCallback = null;
            if (scan.getContents() != null) {
                if (cb != null) cb.accept(scan.getContents());
                else auth.importSetup(scan.getContents());
            }
        } else {
            super.onActivityResult(code, result, data);
        }
    }

    private void resumeSavedAvailability() {
        if (!resettingStorage && storageLoaded && savedStorageEpoch == ConfigStore.currentEpoch()
                && storageError.isEmpty() && savedConfig.optBoolean("available")
                && service != null && !service.available() && !service.hasLoadedConfiguration()
                && !startRequested) {
            startRequested = true;
            startForegroundService(new Intent(this, AgentService.class).setAction(AgentService.RESTORE));
        }
    }

    private boolean currentStorageRead(long version) {
        return !isDestroyed() && !isFinishing() && !resettingStorage && version == storageReadVersion;
    }

    @Override
    public void reloadStorage() {
        if (resettingStorage) return;
        long version = ++storageReadVersion;
        long epoch = ConfigStore.currentEpoch();
        ConfigStore.intent(() -> {
            try {
                JSONObject loaded = new ConfigStore(this).retry();
                runOnUiThread(() -> {
                    if (!currentStorageRead(version)) return;
                    if (epoch != ConfigStore.currentEpoch()) {
                        auth.resetOnStorageReset();
                        reloadStorage();
                        return;
                    }
                    savedConfig = loaded;
                    savedStorageEpoch = epoch;
                    restoreCallSelection(loaded);
                    auth.onStorageLoaded(loaded, epoch);
                    storageError = "";
                    storageLoaded = true;
                    render();
                    resumeSavedAvailability();
                });
            } catch (Exception e) {
                runOnUiThread(() -> {
                    if (!currentStorageRead(version)) return;
                    auth.clearProfileIfEpochChanged();
                    storageError = getString(R.string.settings_unavailable);
                    storageLoaded = true;
                    render();
                });
            }
        });
    }

    private void restoreCallSelection(JSONObject loaded) {
        if (selectionInitialized) return;
        selectionInitialized = true;
        if (selectionFromState) return;
        JSONObject pending = loaded.optJSONObject("pending_call");
        if (!selectedLine.isEmpty() || pending == null) return;
        String line = pending.optString("line"), card = pending.optString("card"), mode = pending.optString("mode");
        if (line.isEmpty() || card.isEmpty() || (!mode.equals("cellular") && !mode.equals("vowifi"))) return;
        selectedLine = line;
        selectedCard = card;
        selectedRoute = mode.equals("cellular") ? 1 : 0;
    }

    @Override
    public void requestStorageReset() {
        if (resettingStorage || storageError.isEmpty() || service == null) return;
        ConfigStore.requireResettable(savedConfig);
        AgentService owner = service;
        long account = owner.accountEpoch();
        long version = storageReadVersion;
        ConfigStore recovery = new ConfigStore(this);
        ConfigStore.intent(() -> {
            try {
                ConfigStore.ResetPlan plan = recovery.prepareReset();
                runOnUiThread(() -> {
                    if (!currentStorageRead(version) || service != owner || owner.accountEpoch() != account) return;
                    showConfirm(getString(R.string.storage_reset_warning), () ->
                        showConfirm(getString(R.string.storage_reset_final), () -> {
                            if (!currentStorageRead(version) || storageError.isEmpty()
                                    || service != owner || owner.accountEpoch() != account) {
                                showError(getString(R.string.storage_reset_changed));
                                return;
                            }
                            ConfigStore.requireResettable(savedConfig);
                            owner.prepareStorageReset();
                            auth.cancelLogin();
                            resettingStorage = true;
                            storageReadVersion++;
                            auth.cancelPendingDraftSave();
                            render();
                            ConfigStore.intent(() -> {
                                JSONObject fresh = null;
                                String failure = "";
                                try {
                                    fresh = recovery.resetAfterConfirmation(plan);
                                } catch (Exception e) {
                                    failure = RemoteCall.safe(e);
                                }
                                JSONObject result = fresh;
                                String reason = failure;
                                runOnUiThread(() -> {
                                    owner.finishStorageReset(result);
                                    resettingStorage = false;
                                    if (isDestroyed() || isFinishing()) return;
                                    if (result == null) {
                                        storageError = getString(R.string.storage_reset_failed) + "\n" + reason;
                                        render();
                                        return;
                                    }
                                    savedConfig = result;
                                    savedStorageEpoch = ConfigStore.currentEpoch();
                                    auth.resetOnStorageReset();
                                    selectedLine = selectedCard = draftNumber = draftMessage = "";
                                    pinnedLine = null;
                                    replyBannerPeer = "";
                                    composeDraftVersion++;
                                    storageError = "";
                                    startRequested = false;
                                    gatewaySheetOpen = false;
                                    dialogs.dismissGatewayHub(false);
                                    tab = TAB_HOME;
                                    render();
                                });
                            });
                        }));
                });
            } catch (Exception failure) {
                runOnUiThread(() -> {
                    if (currentStorageRead(version)) {
                        showError(getString(R.string.storage_reset_blocked) + "\n" + RemoteCall.safe(failure));
                    }
                });
            }
        });
    }

    private void captureCurrentFragmentDraft() {
        Fragment current = getSupportFragmentManager().findFragmentById(R.id.fragment_container);
        if (current instanceof CallsFragment) ((CallsFragment) current).captureDraft();
        else if (current instanceof MessagesFragment) ((MessagesFragment) current).captureDraft();
    }

    private void render() {
        if (views == null) return;
        captureCurrentFragmentDraft();
        auth.captureLoginDraft();
        dialogs.dismissLineSheet();
        callSurface.resetSurface(views.callSurface);

        int[] titles = {R.string.home, R.string.calls, R.string.messages, R.string.readers, R.string.settings, R.string.esim};
        String[] slugs = {"home", "calls", "messages", "readers", "settings", "esim"};
        int safeTab = (tab >= 0 && tab < titles.length) ? tab : TAB_HOME;
        views.pageTitle.setText("MDD · " + getString(titles[safeTab]));
        views.pageTitle.setContentDescription("page:" + slugs[safeTab]);

        int[] navIds = {R.id.tab_home, R.id.tab_calls, R.id.tab_messages, R.id.tab_readers, R.id.tab_settings};
        if (safeTab < navIds.length) {
            views.bottomNavigation.getMenu().findItem(navIds[safeTab]).setChecked(true);
        }

        if (renderedTab != safeTab || getSupportFragmentManager().findFragmentById(R.id.fragment_container) == null) {
            views.primaryBar.removeAllViews();
            views.primaryBar.setVisibility(View.GONE);
            renderedTab = safeTab;
            Fragment next;
            switch (safeTab) {
                case TAB_CALLS: next = new CallsFragment(); break;
                case TAB_MESSAGES: next = new MessagesFragment(); break;
                case TAB_READERS: next = new ReadersFragment(); break;
                case TAB_SETTINGS: next = new SettingsFragment(); break;
                case TAB_ESIM: next = new EsimFragment(); break;
                default: next = new HomeFragment(); break;
            }
            getSupportFragmentManager().beginTransaction()
                .replace(R.id.fragment_container, next)
                .commitNow();
        } else {
            refreshCurrentFragment();
        }
        updateState();
    }

    private void refreshCurrentFragment() {
        Fragment current = getSupportFragmentManager().findFragmentById(R.id.fragment_container);
        if (current instanceof HomeFragment) ((HomeFragment) current).refreshState();
        else if (current instanceof CallsFragment) ((CallsFragment) current).refreshState();
        else if (current instanceof MessagesFragment) ((MessagesFragment) current).refreshState();
        else if (current instanceof ReadersFragment) ((ReadersFragment) current).refreshState();
        else if (current instanceof SettingsFragment) ((SettingsFragment) current).refreshState();
        else if (current instanceof EsimFragment) ((EsimFragment) current).refreshState();
    }

    private void updateState() {
        if (views == null) return;
        if (!storageLoaded || !storageError.isEmpty()) {
            if (!storageError.isEmpty()) {
                gatewaySheetOpen = false;
                dialogs.dismissGatewayHub(false);
            }
            refreshCurrentFragment();
            return;
        }
        dialogs.checkAccountEpoch(service);

        String statusText;
        int statusCol;
        if (service == null) {
            statusText = getString(R.string.local_service_connecting);
            statusCol = ThemeTokens.neutral(this);
        } else if (!isLoggedIn()) {
            statusText = getString(R.string.gateway_pill_connect);
            statusCol = ThemeTokens.primary(this);
        } else if (isOnline()) {
            int[] counts = UiLabels.countRemoteLineReadiness(linesArray(), true);
            if (counts != null && counts.length >= 2 && counts[1] > 0) {
                statusText = getString(R.string.gateway_online_counts, counts[0], counts[1]);
            } else {
                statusText = service.connection.render(this);
            }
            statusCol = ThemeTokens.adaptiveStatusColor(this, UiLabels.statusColor(service.connection));
        } else {
            statusText = service.connection.render(this);
            statusCol = ThemeTokens.adaptiveStatusColor(this, UiLabels.statusColor(service.connection));
        }
        views.gatewayStatus.setText(statusText);
        ThemeTokens.styleStatusPill(this, views.gatewayStatus, statusCol);

        String noticeText = service == null ? "" : service.notice.render(this);
        views.operationNotice.setText(noticeText);
        int noticeVis = noticeText.isEmpty() ? View.GONE : View.VISIBLE;
        views.operationNoticeBar.setVisibility(noticeVis);
        views.operationNotice.setVisibility(noticeVis);
        if (!noticeText.isEmpty() && service != null) {
            int rawNoticeCol = UiLabels.statusColor(service.notice);
            int noticeFg = ThemeTokens.adaptiveStatusColor(this, rawNoticeCol);
            views.operationNotice.setTextColor(noticeFg);
            views.operationNoticeClose.setImageTintList(ColorStateList.valueOf(noticeFg));
            views.operationNoticeBar.setBackground(ThemeTokens.rounded(this,
                rawNoticeCol == UiLabels.ERROR ? ThemeTokens.errorBg(this)
                    : rawNoticeCol == UiLabels.OK ? ThemeTokens.tonalTealBg(this) : ThemeTokens.warningBg(this),
                rawNoticeCol == UiLabels.ERROR ? ThemeTokens.errorStroke(this)
                    : rawNoticeCol == UiLabels.OK ? ThemeTokens.tonalTealStroke(this) : ThemeTokens.warningStroke(this),
                12, 1));
        }

        if (gatewaySheetOpen && !isFinishing() && !isDestroyed()) {
            if (!dialogs.isGatewayHubShowing()) {
                dialogs.openGatewayHubSheet();
            } else {
                dialogs.updateGatewayHubSheet();
            }
        }

        if (tab == TAB_CALLS && resumed && service != null && service.missedCallCount() > 0) {
            service.clearMissedCalls();
        }
        updateReaderBadge();
        updateCommunicationBadges();
        dialogs.updateToneDialog(service);
        callSurface.update(views.callSurface, service, localVowifi(), tab);
        refreshCurrentFragment();
    }

    private void updateCommunicationBadges() {
        if (views == null) return;
        applyRedCountBadge(R.id.tab_calls, missedCallCount(), R.string.calls, R.string.missed_call_accessibility);
        applyRedCountBadge(R.id.tab_messages, unreadSmsCount(), R.string.messages, R.string.unread_sms_accessibility);
    }

    private void applyRedCountBadge(int menuId, int count, int baseLabelRes, int accessibilityRes) {
        android.view.MenuItem item = views.bottomNavigation.getMenu().findItem(menuId);
        if (count <= 0) {
            if (views.bottomNavigation.getBadge(menuId) != null) {
                views.bottomNavigation.removeBadge(menuId);
            }
            if (item != null) item.setContentDescription(getString(baseLabelRes));
            return;
        }
        BadgeDrawable badge = views.bottomNavigation.getOrCreateBadge(menuId);
        badge.setBackgroundColor(0xFFB3261E);
        badge.setBadgeTextColor(0xFFFFFFFF);
        badge.setNumber(Math.min(count, 99));
        badge.setVisible(true);
        if (item != null) item.setContentDescription(getString(accessibilityRes, count));
    }

    private void updateReaderBadge() {
        if (views == null) return;
        UsbManager manager = getSystemService(UsbManager.class);
        int pending = 0;
        if (manager != null) {
            UsbReaderArbiter arb = arbiter();
            java.util.HashSet<String> healthyLocalKeys = new java.util.HashSet<>();
            if (arb != null) {
                for (UsbReaderArbiter.ReaderSnapshot s : arb.snapshots()) {
                    if (s.attached && s.hasPermission && s.state == UsbReaderArbiter.ReaderState.LOCAL_OWNED) {
                        healthyLocalKeys.add(s.readerKey);
                    }
                }
            }
            ArrayList<String> attached = new ArrayList<>(), permitted = new ArrayList<>(), scanned = new ArrayList<>();
            for (UsbDevice d : attachedCcidDevices()) {
                boolean hasPerm = manager.hasPermission(d);
                if (hasPerm && healthyLocalKeys.contains(usbReaderKey(d))) {
                    // Healthy LOCAL_OWNED readers are intentionally used locally and need zero attention.
                    continue;
                }
                String name = "USB-" + d.getVendorId() + "-" + d.getProductId() + "-" + d.getDeviceId() + "-slot0";
                attached.add(name);
                if (hasPerm) permitted.add(name);
            }
            if (service != null) {
                JSONArray rows = Json.array(service.readers(), "readers");
                for (int i = 0; i < rows.length(); i++) {
                    JSONObject row = rows.optJSONObject(i);
                    if (row != null) scanned.add(row.optString("reader_name"));
                }
                pending = ReaderAttention.pending(attached, permitted, scanned, service.sharing(), service.readerLinkOnline);
            }
        }
        android.view.MenuItem item = views.bottomNavigation.getMenu().findItem(R.id.tab_readers);
        if (pending <= 0) {
            if (views.bottomNavigation.getBadge(R.id.tab_readers) != null) {
                views.bottomNavigation.removeBadge(R.id.tab_readers);
            }
            if (item != null) item.setContentDescription(getString(R.string.readers));
            return;
        }
        BadgeDrawable badge = views.bottomNavigation.getOrCreateBadge(R.id.tab_readers);
        badge.setBackgroundColor(0xFFB3261E);
        badge.setBadgeTextColor(0xFFFFFFFF);
        badge.setNumber(Math.min(pending, 99));
        badge.setVisible(true);
        if (item != null) item.setContentDescription(getString(R.string.reader_attention_accessibility, pending));
    }

    private void rejectRemoteIncoming(JSONObject line, String mode, JSONObject incoming) {
        if (service != null) {
            service.reject(line, mode, incoming, () -> {
                if (isDestroyed()) return;
                callSurface.consumeIncoming(mode, incoming);
                updateState();
            });
        }
    }

    private void answerLocalIncoming(LocalVowifiController lv, String callId) {
        if (!hasMicrophonePermission()) {
            requestMicrophonePermission();
            showError(getString(R.string.microphone_permission_needed));
            return;
        }
        io.execute(() -> {
            try { lv.answer(callId); }
            catch (Exception e) { runOnUiThread(() -> showError(e.getMessage())); }
        });
    }

    private void requestNotification() {
        if (Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 21);
        }
    }

    // ---- AppBridge Implementation ----

    @Override public AgentService service() { return service; }
    @Override public ExecutorService ioExecutor() { return io; }
    @Override public ExecutorService proxyExecutor() { return proxyIo; }
    @Override public boolean isStorageLoaded() { return storageLoaded; }
    @Override public boolean isResettingStorage() { return resettingStorage; }
    @Override public String storageError() { return storageError; }
    @Override public JSONObject savedConfig() { return savedConfig; }
    @Override public boolean isLoggedIn() { return !savedConfig.optString("token").isEmpty(); }
    @Override public boolean isOnline() { return service != null && service.online(); }
    @Override public boolean isAvailable() { return service != null && service.available(); }
    @Override public boolean isSharing() { return service != null && service.sharing(); }
    @Override public String currentRole() {
        if (service != null && isLoggedIn()) return service.currentRole();
        return UiLabels.normalizeRole(savedConfig.optString("role"), savedConfig.optString("principal_id"));
    }
    @Override public boolean isMemberRole() {
        return isLoggedIn() && UiLabels.isMemberRole(currentRole());
    }
    @Override public boolean isOwnerRole() { return !isMemberRole(); }
    @Override public String currentUsername() {
        String acct = savedConfig.optString("account_user").trim();
        return acct.isEmpty() ? savedConfig.optString("username").trim() : acct;
    }
    @Override public long currentGrantRevision() {
        if (service != null) return service.currentGrantRevision();
        return savedConfig.optLong("grant_revision", 0L);
    }
    @Override public void openMyUsageDialog() { dialogs.openMyUsageDialog(service); }
    @Override public void loadMyUsage(Consumer<JSONObject> onLoaded, Consumer<String> onError) {
        if (service == null) {
            if (onError != null) onError.accept(getString(R.string.connect_first));
            return;
        }
        service.loadMyUsage(service.accountEpoch(), onLoaded, onError);
    }
    @Override public void clearPinnedLine() {
        pinnedLine = null;
        replyBannerPeer = "";
    }
    @Override public boolean isPublishLocalLines() {
        if (isMemberRole()) return false;
        return service != null ? service.publishLocalLines() : savedConfig.optBoolean("publish_local_lines", false);
    }
    @Override public boolean hasAgentCredential() {
        if (isMemberRole()) return false;
        if (service != null) return service.hasAgentCredential();
        if (savedConfig.optString("agent_id").trim().isEmpty()
                || savedConfig.optString("agent_token").trim().isEmpty()) {
            return false;
        }
        String ownerPid = savedConfig.optString("agent_owner_principal_id").trim();
        String curPid = savedConfig.optString("principal_id").trim();
        return ownerPid.isEmpty() || curPid.isEmpty() || ownerPid.equals(curPid);
    }
    @Override public void setPublishLocalLines(boolean enabled) {
        if (service != null) service.enrollAndSetPublishLocalLines(enabled);
    }
    @Override public com.lovitus.mddagent.local.PhoneLinkCompanionController phoneLinkCompanion() {
        return service == null ? null : service.phoneLinkCompanion();
    }
    @Override public void setPhoneLinkDedicatedVoiceEnabled(boolean enabled) {
        if (service != null) service.setPhoneLinkDedicatedVoiceEnabled(enabled);
    }
    @Override public boolean isRootInternalEsimEnabled() {
        if (service != null) return service.isRootInternalEsimEnabled();
        return savedConfig.optBoolean("root_internal_esim_enabled", false);
    }
    @Override public boolean isRootSuBinaryPresent() {
        return service != null && service.isRootSuBinaryPresent();
    }
    @Override public void setRootInternalEsimEnabled(boolean enabled) {
        if (service != null) service.setRootInternalEsimEnabled(enabled);
    }
    @Override public com.lovitus.mddagent.local.CompatibilityPreferences compatibilityPreferences() {
        return service == null ? null : service.compatibilityPreferences();
    }
    @Override public void setVoiceCompatStrategy(String strategy) {
        if (service != null) service.setVoiceCompatStrategy(strategy);
    }
    @Override public void markVoiceCompatVerified(boolean verified) {
        if (service != null) service.markVoiceCompatVerified(verified);
    }
    @Override public void runVoiceCompatDiagnostic(Consumer<com.lovitus.mddagent.local.RootCompatManager.VoiceDiagResult> callback) {
        if (service != null) service.runVoiceCompatDiagnostic(callback);
    }
    @Override public void applyRuntimeBindAudioPolicy(Consumer<com.lovitus.mddagent.local.RootCompatManager.ActionResult> callback) {
        if (service != null) service.applyRuntimeBindAudioPolicy(callback);
    }
    @Override public void unmountRuntimeBindAudioPolicy(Consumer<com.lovitus.mddagent.local.RootCompatManager.ActionResult> callback) {
        if (service != null) service.unmountRuntimeBindAudioPolicy(callback);
    }
    @Override public void setSmsCompatStrategy(String strategy) {
        if (service != null) service.setSmsCompatStrategy(strategy);
    }
    @Override public void markSmsCompatVerified(boolean verified) {
        if (service != null) service.markSmsCompatVerified(verified);
    }
    @Override public void runRootSmsAppOpsGrant(Consumer<com.lovitus.mddagent.local.RootCompatManager.AppOpsGrantResult> callback) {
        if (service != null) service.runRootSmsAppOpsGrant(callback);
    }
    @Override public void runRootIsmsPing(Consumer<JSONObject> callback) {
        if (service != null) service.runRootIsmsPing(callback);
    }
    private boolean pendingOpenAdvancedCompatDialog = false;

    @Override public void openAdvancedCompatSettings() {
        pendingOpenAdvancedCompatDialog = true;
        openTab(TAB_SETTINGS);
        if (views != null) {
            views.getRoot().post(() -> {
                Fragment current = getSupportFragmentManager().findFragmentById(R.id.fragment_container);
                if (current instanceof SettingsFragment && current.isAdded() && consumePendingOpenAdvancedCompatDialog()) {
                    ((SettingsFragment) current).openAdvancedCompatDialog();
                }
            });
        }
    }

    @Override public boolean consumePendingOpenAdvancedCompatDialog() {
        if (!pendingOpenAdvancedCompatDialog) return false;
        pendingOpenAdvancedCompatDialog = false;
        return true;
    }

    @Override public UsbPreferences usbPreferences() { return testUsbPrefs != null ? testUsbPrefs : service == null ? null : service.usbPreferences(); }
    @Override public UsbReaderArbiter arbiter() { return testArbiter != null ? testArbiter : service == null ? null : service.arbiter(); }
    @Override public LocalEsimController localEsim() { return testLocalEsim != null ? testLocalEsim : service == null ? null : service.localEsim(); }
    @Override public List<com.lovitus.mddagent.local.InternalSlotEsimPort.InternalSlotInfo> listInternalEsimSlots() {
        LocalEsimController le = localEsim();
        if (le != null) return le.listInternalEsimSlots();
        return service == null ? Collections.emptyList() : service.listInternalEsimSlots();
    }
    @Override public LocalVowifiController localVowifi() { return testLocalVowifi != null ? testLocalVowifi : service == null ? null : service.localVowifi(); }

    @Override
    public void openTab(int target) {
        if (target == TAB_ESIM) {
            openEsim();
            return;
        }
        int[] ids = {R.id.tab_home, R.id.tab_calls, R.id.tab_messages, R.id.tab_readers, R.id.tab_settings};
        if (target >= 0 && target < ids.length && views != null) {
            views.bottomNavigation.setSelectedItemId(ids[target]);
        }
    }

    @Override
    public void openEsim() {
        if (tab != TAB_ESIM) {
            tab = TAB_ESIM;
            callSurface.setFocusIncoming("");
            render();
        }
    }

    @Override public void renderCurrent() { render(); }
    @Override public LinearLayout primaryBar() { return views == null ? null : views.primaryBar; }

    @Override
    public void openGatewayHub() {
        if (!storageLoaded || resettingStorage || !storageError.isEmpty() || isFinishing() || isDestroyed()) {
            return;
        }
        gatewaySheetOpen = true;
        dialogs.openGatewayHubSheet();
    }

    android.app.Dialog gatewayHubDialog() {
        return dialogs == null ? null : dialogs.gatewayHubDialog();
    }

    View findGatewayHubView(int id) {
        android.app.Dialog d = gatewayHubDialog();
        return (d != null && d.isShowing()) ? d.findViewById(id) : null;
    }

    @Override public void populateLoginSection(LinearLayout container) { auth.populateLoginSection(container); }
    @Override public void onHomeDestroyView() {
        if (dialogs == null || !dialogs.isGatewayHubShowing()) {
            auth.onHomeDestroyView();
        }
    }

    @Override
    public void showError(String message) {
        new AlertDialog.Builder(this)
            .setMessage(message == null ? getString(R.string.not_available) : message)
            .setPositiveButton(android.R.string.ok, null)
            .show();
    }

    @Override
    public void showConfirm(String message, Runnable onConfirm) {
        new AlertDialog.Builder(this)
            .setMessage(message)
            .setPositiveButton(R.string.confirm, (d, w) -> {
                try { onConfirm.run(); }
                catch (Exception e) { showError(e.getMessage()); }
            })
            .setNegativeButton(R.string.cancel, null)
            .show();
    }

    @Override
    public void copyToClipboard(String label, String value) {
        ClipboardManager cm = getSystemService(ClipboardManager.class);
        if (cm != null) {
            cm.setPrimaryClip(ClipData.newPlainText(label, value));
            Toast.makeText(this, R.string.copied_toast, Toast.LENGTH_SHORT).show();
        }
    }

    @Override
    public void startAvailability() {
        requestNotification();
        if (savedConfig.optString("token").isEmpty()) {
            tab = TAB_HOME;
            render();
            return;
        }
        startForegroundService(new Intent(this, AgentService.class).setAction(AgentService.START));
    }

    @Override public void pauseAvailability() { if (service != null) service.pause(); }
    @Override public void refreshLineNumbers(boolean explicit) { if (service != null) service.refreshLineNumbers(explicit); }
    @Override public void syncMessages() { if (service != null) service.syncMessages(); }
    @Override public void openDiagnostics() { dialogs.openDiagnostics(service); }

    @Override
    public void openBatterySettings() {
        PermissionReadiness.openBatteryExemptionOrSettings(this, true);
    }

    @Override
    public boolean hasNotificationPermission() {
        return PermissionReadiness.hasNotificationPermission(this);
    }

    @Override
    public boolean isIgnoringBatteryOptimizations() {
        return PermissionReadiness.isIgnoringBatteryOptimizations(this);
    }

    @Override
    public PermissionReadiness.KeepAliveReadiness keepAliveReadiness() {
        if (service != null) {
            return service.keepAliveReadiness();
        }
        return PermissionReadiness.inspect(this, KeepAliveStateStore.Snapshot.empty(), 0L, null);
    }

    @Override
    public ProcessExitMonitor.AbnormalKill lastAbnormalKill() {
        return service == null ? null : service.lastAbnormalKill();
    }

    @Override
    public void acknowledgeAbnormalKill() {
        if (service != null) service.acknowledgeAbnormalKill();
        updateState();
    }

    @Override
    public void openAutoStartSettings(String targetPackage) {
        PermissionReadiness.KeepAliveReadiness kr = keepAliveReadiness();
        String pkg = (targetPackage == null || targetPackage.trim().isEmpty())
            ? getPackageName() : targetPackage.trim();
        PermissionReadiness.openAutoStartSettings(this, kr.vendor, pkg);
    }

    @Override
    public void openVendorBatteryPolicySettings(String targetPackage, String targetLabel) {
        PermissionReadiness.KeepAliveReadiness kr = keepAliveReadiness();
        String pkg = (targetPackage == null || targetPackage.trim().isEmpty())
            ? getPackageName() : targetPackage.trim();
        if (kr.isMiui() && pkg.equals(getPackageName()) && service != null) {
            service.markMiuiPowerkeeperOpened();
        }
        PermissionReadiness.openVendorBatteryPolicySettings(this, kr.vendor, pkg, targetLabel);
    }

    @Override
    public void confirmMiuiBatteryPolicyUnrestricted() {
        if (service != null) service.confirmMiuiBatteryPolicyUnrestricted();
        updateState();
    }

    @Override
    public void requestNotificationPermissionOrSettings() {
        if (Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            if (!startupNotifPrompted || shouldShowRequestPermissionRationale(Manifest.permission.POST_NOTIFICATIONS)) {
                startupNotifPrompted = true;
                requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 21);
                return;
            }
        }
        PermissionReadiness.openAppNotificationSettings(this);
    }

    @Override public int missedCallCount() { return service == null ? 0 : service.missedCallCount(); }
    @Override public int unreadSmsCount() { return service == null ? 0 : service.unreadSmsCount(); }
    @Override public int unreadSmsCountForLocalThread(String peer) { return service == null ? 0 : service.unreadSmsCountForLocalThread(peer); }
    @Override public int unreadSmsCountForRemoteThread(String lineId, String transport, String peer) { return service == null ? 0 : service.unreadSmsCountForRemoteThread(lineId, transport, peer); }
    @Override public void markLocalSmsThreadRead(String peer) { if (service != null) service.markLocalSmsThreadRead(peer); }
    @Override public void markAllSmsRead() { if (service != null) service.markAllSmsRead(); }
    @Override public LocalNotificationStore localNotificationStore() { return service == null ? null : service.localNotificationStore(); }
    @Override public LocalNotificationDispatcher localNotificationDispatcher() { return service == null ? null : service.localNotificationDispatcher(); }

    @Override
    public void openGatewayBrowser() {
        String srv = savedConfig.optString("server");
        if (!srv.isEmpty()) startActivity(new Intent(Intent.ACTION_VIEW, Uri.parse(srv)));
    }

    @Override
    public void signInAgain() {
        if (service != null && service.accountBusy()) {
            showError(getString(R.string.account_busy));
            return;
        }
        auth.cancelLogin();
        if (service != null) service.prepareLogin();
        ConfigStore.intent(() -> {
            try {
                new ConfigStore(this).update(current -> {
                    current.remove("token");
                    current.remove("csrf");
                });
                runOnUiThread(() -> {
                    tab = TAB_HOME;
                    gatewaySheetOpen = true;
                    reloadStorage();
                });
            } catch (Exception failure) {
                runOnUiThread(() -> showError(getString(R.string.settings_save_failed)));
            }
        });
    }

    @Override public void forgetSavedPassword() { auth.forgetSavedPassword(); }

    @Override
    public void logoutAccount() {
        showConfirm(getString(R.string.logout_confirm), () -> {
            auth.cancelLogin();
            gatewaySheetOpen = false;
            messageFilterLineId = "";
            messageFilterCardId = "";
            dialogs.dismissGatewayHub(false);
            if (service != null) service.logout(this::reloadStorage);
        });
    }

    @Override public void hangupActiveRemoteCall() { if (service != null) service.hangup(); }
    @Override public JSONObject snapshotJson() { return service == null ? new JSONObject() : service.snapshot; }
    @Override public JSONArray linesArray() { return service == null ? new JSONArray() : Json.array(service.snapshot, "lines"); }
    @Override public JSONObject messageLine(String lineId) { return service == null ? Json.obj("id", lineId, "name", lineId, "enabled", false) : service.messageLine(lineId); }

    @Override public boolean hasActiveRemoteCall() { return service != null && service.call != null; }
    @Override public String activeRemoteCallSummary() { return service == null || service.call == null ? "" : service.call.state.render(this); }
    @Override public String activeRemoteCallIdentity() {
        if (service == null || service.call == null) return "";
        RemoteCall c = service.call;
        return c.plan.lineName + "\n" + (c.plan.lineNumber.isEmpty() ? getString(R.string.number_unavailable) : c.plan.lineNumber)
            + " · " + UiLabels.cardSuffix(this, c.plan.card) + "\n" + c.plan.number + " · " + UiLabels.transport(this, c.plan.mode);
    }
    @Override public String activeRemoteCallAudioDescription() {
        return service == null || service.call == null ? getString(R.string.audio_off)
            : service.call.audioDescription().render(this);
    }
    @Override public int activeRemoteCallAudioColor() {
        return service == null || service.call == null ? UiLabels.WARNING
            : UiLabels.statusColor(service.call.audioDescription());
    }
    @Override public boolean hasActiveRemoteAudio() { return service != null && service.call != null && service.call.hasLiveAudio(); }
    @Override public boolean isRemoteAudioMuted() { return hasActiveRemoteAudio() && service.call.isAudioMuted(); }
    @Override public boolean isRemoteAudioSpeaker() { return hasActiveRemoteAudio() && service.call.isAudioSpeaker(); }
    @Override public boolean canSendRemoteDtmf() { return hasActiveRemoteAudio() && service.call.isAudioActive(); }
    @Override public void toggleRemoteMute() { if (hasActiveRemoteAudio()) service.call.toggleMute(); }
    @Override public void toggleRemoteSpeaker() { if (hasActiveRemoteAudio()) service.call.toggleSpeaker(); }
    @Override public void openRemoteDtmfDialog() { dialogs.openRemoteDtmfDialog(service); }
    @Override public void reconcileRemoteCall() { if (service != null && service.call != null) service.call.reconcile(); }
    @Override public boolean canDismissUnavailableRemoteCall() { return service != null && service.call != null && service.call.canDismissUnavailable(); }
    @Override public void dismissUnavailableRemoteCall() { if (service != null && service.call != null) service.call.dismissUnavailable(); }
    @Override public void hangupRemoteCall() { if (service != null && service.call != null) service.call.hangup(); }

    @Override
    public void startRemoteCall(JSONObject line, String mode, String number, JSONObject incoming) {
        if (!hasMicrophonePermission()) {
            requestMicrophonePermission();
            showError(getString(R.string.microphone_permission_needed));
            return;
        }
        try {
            if (service == null) throw new IllegalStateException(getString(R.string.connect_first));
            service.begin(new CallPlan(line, mode, number, incoming));
        } catch (Exception e) {
            showError(e.getMessage());
        }
    }

    @Override
    public void sendRemoteSms(JSONObject line, String mode, String to, String body) throws Exception {
        if (service == null) throw new IllegalStateException(getString(R.string.connect_first));
        service.sendSMS(line, mode, to, body);
    }

    @Override public void openIncomingCallsDialog() { dialogs.openIncomingCallsDialog(service); }
    @Override public void openRemoteCallHistoryDialog() { dialogs.openRemoteCallHistoryDialog(service); }
    @Override public void openAllLinesDirectoryDialog(boolean smsMode, Consumer<JSONObject> onSelected) { dialogs.openAllLinesDirectoryDialog(service, onSelected); }
    @Override public void openAllConversationsDialog() { dialogs.openAllConversationsDialog(service); }
    @Override public void openLineHistoryDialog() {
        if (selectedLine.isEmpty()) { showError(getString(R.string.line_unavailable)); return; }
        openConversationThreadDialog(selectedLine, selectedRoute == 1 ? "cellular" : "vowifi", selectedLine, "");
    }
    @Override public void openConversationThreadDialog(String lineId, String transport, String title, String peer) { dialogs.openConversationThreadDialog(service, lineId, transport, title, peer); }
    @Override public void openReplyLinePickerDialog(String mode, String target, JSONObject event) { dialogs.openReplyLinePickerDialog(service, mode, target, event); }
    @Override public void openLinePickerSheet(JSONArray snapshot, int currentIndex, boolean smsMode, Consumer<Integer> onPicked) {
        dialogs.openLinePickerSheet(snapshot, currentIndex, smsMode, isOnline(), null, onPicked);
    }
    @Override public void openLinePickerSheet(JSONArray snapshot, int currentIndex, boolean smsMode,
                                              String customTitle, Consumer<Integer> onPicked) {
        dialogs.openLinePickerSheet(snapshot, currentIndex, smsMode, isOnline(), customTitle, onPicked);
    }

    @Override public String getDraftNumber() { return draftNumber; }
    @Override public void setDraftNumber(String value) { draftNumber = value == null ? "" : value; }
    @Override public String getDraftMessage() { return draftMessage; }
    @Override public void setDraftMessage(String value) { draftMessage = value == null ? "" : value; }
    @Override public String getSelectedLineId() { return selectedLine; }
    @Override public String getSelectedCardId() { return selectedCard; }
    @Override public String getSelectedLocalToken() { return selectedLocalToken; }
    @Override public void setSelectedLine(String lineId, String cardId) {
        setSelectedLine(lineId, cardId, "");
    }
    @Override public void setSelectedLine(String lineId, String cardId, String localToken) {
        selectedLine = lineId == null ? "" : lineId;
        selectedCard = cardId == null ? "" : cardId;
        selectedLocalToken = localToken == null ? "" : localToken;
    }
    @Override public int getSelectedRoute() { return selectedRoute; }
    @Override public void setSelectedRoute(int route) { selectedRoute = route; }
    @Override public String getMessageFilterLineId() { return messageFilterLineId; }
    @Override public String getMessageFilterCardId() { return messageFilterCardId; }
    @Override public void setMessageFilterLine(String lineId, String cardId) {
        messageFilterLineId = lineId == null ? "" : lineId;
        messageFilterCardId = cardId == null ? "" : cardId;
    }
    @Override public void openCallsForLine(String lineId, String cardId, String localToken, int preferredRoute) {
        selectionInitialized = true;
        setSelectedLine(lineId, cardId, localToken);
        setSelectedRoute(preferredRoute);
        openTab(TAB_CALLS);
        renderCurrent();
    }
    @Override public void openMessagesForLine(String lineId, String cardId, String localToken, int preferredRoute) {
        selectionInitialized = true;
        setMessageFilterLine(lineId, cardId);
        setSelectedLine(lineId, cardId, localToken);
        setSelectedRoute(preferredRoute);
        composingMessage = false;
        replyBannerPeer = "";
        pinnedLine = null;
        composeDraftVersion++;
        openTab(TAB_MESSAGES);
        renderCurrent();
    }
    @Override public boolean isComposingMessage() { return composingMessage; }
    @Override public void setComposingMessage(boolean composing) { composingMessage = composing; }
    @Override public String getReplyBannerPeer() { return replyBannerPeer; }
    @Override public JSONObject getPinnedLine() { return pinnedLine; }
    @Override public void clearPinnedReply() { replyBannerPeer = ""; }
    @Override public long getComposeDraftVersion() { return composeDraftVersion; }
    @Override public void prepareLocalReply(String peer) {
        pinnedLine = null;
        replyBannerPeer = "";
        draftNumber = peer == null ? "" : peer;
        draftMessage = "";
        tab = TAB_MESSAGES;
        composingMessage = true;
        composeDraftVersion++;
        render();
    }

    @Override
    public List<UsbDevice> attachedCcidDevices() {
        UsbManager manager = getSystemService(UsbManager.class);
        ArrayList<UsbDevice> result = new ArrayList<>();
        if (manager == null) return result;
        for (UsbDevice device : manager.getDeviceList().values()) {
            if (ReaderUsbAccess.isCcidDevice(device)) result.add(device);
        }
        result.sort(Comparator.comparingInt(UsbDevice::getDeviceId));
        return result;
    }

    @Override
    public String usbReaderKey(UsbDevice device) {
        return UsbPreferences.resolveRuntimeReaderKey(getSystemService(UsbManager.class), device, attachedCcidDevices());
    }

    @Override
    public void confirmRemoveRemoteCard(String cardId, String displayName) {
        if (service == null || cardId == null || cardId.trim().isEmpty()) return;
        String label = (displayName == null || displayName.trim().isEmpty()) ? UiLabels.middleIccid(cardId) : displayName.trim();
        showConfirm(getString(R.string.confirm_remove_offline_card_msg, label), () ->
            service.mutateRemoteCardLifecycle(cardId, "confirm_remove", () -> {
                if (isFinishing() || isDestroyed()) return;
                Toast.makeText(this, R.string.card_confirmed_removed_toast, Toast.LENGTH_SHORT).show();
                updateState();
            }, this::showError)
        );
    }

    @Override
    public void openConfirmedRemovedCardsDialog() {
        if (service == null || !service.online()) {
            showError(getString(R.string.directory_offline));
            return;
        }
        service.loadConfirmedRemovedCards(removed -> {
            if (isFinishing() || isDestroyed()) return;
            if (removed == null || removed.length() == 0) {
                new AlertDialog.Builder(this)
                    .setTitle(R.string.confirmed_removed_cards_title)
                    .setMessage(R.string.confirmed_removed_cards_empty)
                    .setPositiveButton(android.R.string.ok, null)
                    .show();
                return;
            }
            String[] labels = new String[removed.length()];
            for (int i = 0; i < removed.length(); i++) {
                JSONObject item = removed.optJSONObject(i);
                String name = item == null ? "" : item.optString("line_name").trim();
                String cid = item == null ? "" : item.optString("card_id").trim();
                String num = item == null ? "" : item.optString("msisdn").trim();
                String head = name.isEmpty() ? UiLabels.middleIccid(cid) : name;
                labels[i] = head + (num.isEmpty() ? "" : " · " + num) + " (" + UiLabels.middleIccid(cid) + ")";
            }
            new AlertDialog.Builder(this)
                .setTitle(R.string.confirmed_removed_cards_title)
                .setItems(labels, (dialog, which) -> {
                    JSONObject chosen = removed.optJSONObject(which);
                    String cid = chosen == null ? "" : chosen.optString("card_id").trim();
                    if (cid.isEmpty() || service == null) return;
                    service.mutateRemoteCardLifecycle(cid, "restore", () -> {
                        if (isFinishing() || isDestroyed()) return;
                        Toast.makeText(this, R.string.card_restored_toast, Toast.LENGTH_SHORT).show();
                        updateState();
                    }, this::showError);
                })
                .setNegativeButton(R.string.close, null)
                .show();
        }, this::showError);
    }
    @Override public String usbLegacyAttachmentKey(UsbDevice device) { return ReaderUsbAccess.key(device); }
    @Override public boolean hasUsbPermission(UsbDevice device) { UsbManager m = getSystemService(UsbManager.class); return m != null && m.hasPermission(device); }
    @Override public int readerAccessStatusRes(UsbDevice device) { return service == null ? R.string.reader_usb_wait_permission : service.readerAccessStatus(device); }
    @Override public boolean readerAccessCanRequest(String attachment) { return service != null && service.readerAccessCanRequest(attachment); }
    @Override public void requestReaderAccess(String attachment) { if (service != null) service.requestReaderAccess(attachment); }
    @Override public void shareReaders(boolean enabled) { if (service != null) service.shareReaders(enabled); }
    @Override public void refreshReaderMetadata() { if (service != null) service.refreshReaderMetadata(); }

    @Override public long activityLogRevision() { return service == null ? 0 : service.activityLog.revision(); }

    @Override
    public List<String[]> recentActivityEntries(android.content.Context context) {
        if (service == null) return Collections.emptyList();
        List<AgentActivityLog.Entry> entries = service.activityLog.recent();
        List<String[]> out = new ArrayList<>();
        java.text.DateFormat time = android.text.format.DateFormat.getTimeFormat(context);
        for (int i = 0; i < Math.min(3, entries.size()); i++) {
            AgentActivityLog.Entry e = entries.get(i);
            out.add(new String[]{time.format(new Date(e.timestamp)), context.getString(e.message)});
        }
        return out;
    }

    @Override
    public void launchQrScanner(Consumer<String> onResult) {
        pendingQrCallback = onResult;
        new IntentIntegrator(this)
            .setDesiredBarcodeFormats(IntentIntegrator.QR_CODE)
            .setBeepEnabled(false)
            .setPrompt(getString(R.string.setup_title))
            .initiateScan();
    }

    @Override public void requestMicrophonePermission() { requestPermissions(new String[]{Manifest.permission.RECORD_AUDIO}, 22); }
    @Override public boolean hasMicrophonePermission() { return checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED; }

    @Override
    public void loadRemoteCallHistory(Consumer<JSONArray> onLoaded, Consumer<String> onError) {
        if (service == null || !service.online()) { onError.accept(getString(R.string.connect_first)); return; }
        service.callHistory(service.accountEpoch(), page -> onLoaded.accept(Json.array(page, "calls")), onError);
    }

    @Override
    public void loadRemoteConversations(Consumer<JSONArray> onLoaded, Consumer<String> onError) {
        if (service == null || !service.online()) { onError.accept(getString(R.string.directory_offline)); return; }
        service.messageConversations(service.accountEpoch(), page -> onLoaded.accept(Json.array(page, "conversations")), onError);
    }

    @Override public long accountEpoch() { return service == null ? 0 : service.accountEpoch(); }
    @Override public boolean messageBusy() { return service != null && service.messageBusy(); }

    // ---- Deterministic Test Hooks for Instrumentation & Screenshot Capture ----

    public void setTestServices(UsbPreferences prefs, UsbReaderArbiter customArbiter,
                                LocalEsimController customEsim, LocalVowifiController customVowifi) {
        this.testUsbPrefs = prefs;
        this.testArbiter = customArbiter;
        this.testLocalEsim = customEsim;
        this.testLocalVowifi = customVowifi;
        if (service != null) {
            service.setTestServices(prefs, customArbiter, customEsim, customVowifi);
        }
        render();
    }

    public void openScreenForTest(String screenName) {
        if (screenName == null) return;
        switch (screenName.toLowerCase(Locale.ROOT)) {
            case "login":
            case "home":
                tab = TAB_HOME;
                break;
            case "calls":
                tab = TAB_CALLS;
                break;
            case "messages":
                tab = TAB_MESSAGES;
                break;
            case "esim":
                tab = TAB_ESIM;
                break;
            case "readers":
                tab = TAB_READERS;
                break;
            case "settings":
                tab = TAB_SETTINGS;
                break;
            default:
                return;
        }
        render();
    }
}
