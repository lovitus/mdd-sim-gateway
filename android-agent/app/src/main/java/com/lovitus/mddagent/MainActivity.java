package com.lovitus.mddagent;

import android.Manifest;
import android.app.AlertDialog;
import android.app.NotificationManager;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.ComponentName;
import android.content.Intent;
import android.content.ServiceConnection;
import android.content.pm.PackageManager;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.hardware.usb.UsbDevice;
import android.hardware.usb.UsbManager;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.IBinder;
import android.os.Looper;
import android.provider.Settings;
import android.text.InputType;
import android.text.TextUtils;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.view.WindowInsets;
import android.view.WindowManager;
import android.view.inputmethod.EditorInfo;
import android.widget.BaseAdapter;
import android.widget.Button;
import android.widget.CheckBox;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ListView;
import android.widget.ScrollView;
import android.widget.Spinner;
import android.widget.TextView;
import android.widget.Toast;

import androidx.appcompat.app.AppCompatActivity;
import androidx.fragment.app.Fragment;

import com.google.android.material.badge.BadgeDrawable;
import com.google.android.material.bottomnavigation.BottomNavigationView;
import com.google.android.material.bottomsheet.BottomSheetDialog;
import com.google.android.material.button.MaterialButton;
import com.google.android.material.checkbox.MaterialCheckBox;
import com.google.android.material.textfield.TextInputEditText;
import com.google.android.material.textfield.TextInputLayout;
import com.google.zxing.integration.android.IntentIntegrator;
import com.google.zxing.integration.android.IntentResult;
import com.lovitus.mddagent.databinding.ActivityMainBinding;
import com.lovitus.mddagent.local.LocalEsimController;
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
import org.json.JSONException;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.Comparator;
import java.util.Date;
import java.util.List;
import java.util.Locale;
import java.util.TreeMap;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.function.Consumer;

/**
 * Material 3 Fragment navigation host & AppBridge owner.
 * Unifies Online Gateway Mode and Offline Local eSIM/VoWiFi Mode without WebView or raw APDU consoles.
 */
public final class MainActivity extends AppCompatActivity implements AppBridge {
    private ActivityMainBinding views;
    private AgentService service;
    private boolean bound, resumed;
    private int tab = TAB_HOME;
    private int renderedTab = -1;
    private String focusIncoming = "";

    // Login draft state (preserved across tab swaps and rotation)
    private EditText server, pin, username, password;
    private CheckBox rememberLogin;
    private TextView draftStatus;
    private boolean certificateExpanded;
    private boolean populatingLogin;
    private volatile boolean loginBusy;
    private volatile long loginVersion;
    private volatile GatewayApi loginRequest;
    private LoginProfile loginProfile;

    // Storage & lifecycle state
    private JSONObject savedConfig = new JSONObject();
    private String storageError = "";
    private boolean storageLoaded, startRequested, resettingStorage;
    private long storageReadVersion, savedStorageEpoch = ConfigStore.currentEpoch();

    // Draft & selection state shared between Calls/Messages
    private String selectedLine = "", selectedCard = "", draftNumber = "", draftMessage = "";
    private int selectedRoute;
    private boolean composingMessage;
    private JSONObject pinnedLine;
    private String replyBannerPeer = "";
    private long composeDraftVersion;

    // Dialog & surface caches
    private String callSurfaceKey = "", messageOperationView = "";
    private RemoteCall renderedCall;
    private boolean renderedAudioControls;
    private AlertDialog activeHistoryDialog, toneDialog;
    private RemoteCall toneOwner;
    private TextView toneStatus;
    private android.widget.GridLayout toneKeys;
    private long historyEpoch, historyAccountEpoch;
    private BottomSheetDialog activeLineSheet;
    private Consumer<String> pendingQrCallback;
    private boolean selectionFromState, selectionInitialized;

    // Test overrides (when service is absent or overridden by M5 instrumentation)
    private UsbPreferences testUsbPrefs;
    private UsbReaderArbiter testArbiter;
    private LocalEsimController testLocalEsim;
    private LocalVowifiController testLocalVowifi;

    private final Handler draftHandler = new Handler(Looper.getMainLooper());
    private final Runnable saveDraft = this::persistLoginDraft;
    private final ExecutorService io = Executors.newSingleThreadExecutor();
    private final Runnable update = this::updateState;

    // Preserved exact field name for CommunicationUxTest reflection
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
        Object retained = getLastCustomNonConfigurationInstance();
        if (retained instanceof LoginProfile && ((LoginProfile) retained).storageEpoch == ConfigStore.currentEpoch()) {
            loginProfile = (LoginProfile) retained;
        }
        if (state != null) {
            selectionFromState = state.containsKey("route") || state.containsKey("line") || state.containsKey("card");
            tab = state.getInt("tab");
            focusIncoming = state.getString("incoming", "");
            draftNumber = state.getString("number", "");
            draftMessage = state.getString("message", "");
            selectedLine = state.getString("line", "");
            selectedCard = state.getString("card", "");
            selectedRoute = state.getInt("route");
            composingMessage = state.getBoolean("compose_message");
            replyBannerPeer = state.getString("reply_peer", "");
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

    @Override
    public Object onRetainCustomNonConfigurationInstance() {
        captureLoginDraft();
        return !resettingStorage && loginProfile != null && loginProfile.storageEpoch == ConfigStore.currentEpoch()
            ? loginProfile : null;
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
        views.gatewayStatus.setOnClickListener(v -> {
            if (service != null) showError(service.connection.render(this));
        });
        views.operationNotice.setOnClickListener(v -> {
            if (service != null) showError(service.notice.render(this));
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
                focusIncoming = "";
                render();
            }
            return true;
        });
        views.bottomNavigation.setOnItemReselectedListener(item -> {
            if (tab == TAB_ESIM) {
                int next = tabForMenuId(item.getItemId());
                if (next >= 0) {
                    tab = next;
                    focusIncoming = "";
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
            focusIncoming = event;
            tab = TAB_CALLS;
        }
        if (intent.getBooleanExtra("open_messages", false)) {
            tab = TAB_MESSAGES;
            composingMessage = false;
            composeDraftVersion++;
        }
        intent.removeExtra("incoming_event");
        intent.removeExtra("open_messages");
    }

    @Override
    protected void onNewIntent(Intent intent) {
        super.onNewIntent(intent);
        readNotification(intent);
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
        if (service != null) service.readerEnvironmentChanged();
    }

    @Override
    protected void onPause() {
        resumed = false;
        super.onPause();
    }

    @Override
    protected void onStop() {
        storageReadVersion++;
        captureLoginDraft();
        persistLoginDraft();
        closeHistory();
        dismissLineSheet();
        if (toneDialog != null) toneDialog.dismiss();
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
        cancelLogin();
        draftHandler.removeCallbacks(saveDraft);
        io.shutdown();
        super.onDestroy();
    }

    @Override
    protected void onSaveInstanceState(Bundle state) {
        captureCurrentFragmentDraft();
        state.putBoolean("compose_message", composingMessage);
        state.putInt("tab", tab);
        state.putString("incoming", focusIncoming);
        state.putString("number", draftNumber);
        state.putString("message", draftMessage);
        state.putString("line", selectedLine);
        state.putString("card", selectedCard);
        state.putInt("route", selectedRoute);
        state.putString("reply_peer", replyBannerPeer);
        super.onSaveInstanceState(state);
    }

    @Override
    protected void onActivityResult(int code, int result, Intent data) {
        IntentResult scan = IntentIntegrator.parseActivityResult(code, result, data);
        if (scan != null) {
            if (scan.getContents() != null) {
                Consumer<String> cb = pendingQrCallback;
                pendingQrCallback = null;
                if (cb != null) cb.accept(scan.getContents());
                else importSetup(scan.getContents());
            } else {
                pendingQrCallback = null;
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
                        loginProfile = null;
                        reloadStorage();
                        return;
                    }
                    savedConfig = loaded;
                    savedStorageEpoch = epoch;
                    restoreCallSelection(loaded);
                    if (loginProfile == null || loginProfile.storageEpoch != epoch) {
                        loginProfile = LoginProfile.read(loaded, epoch);
                    }
                    storageError = "";
                    storageLoaded = true;
                    render();
                    resumeSavedAvailability();
                });
            } catch (Exception e) {
                runOnUiThread(() -> {
                    if (!currentStorageRead(version)) return;
                    if (loginProfile != null && loginProfile.storageEpoch != ConfigStore.currentEpoch()) {
                        loginProfile = null;
                    }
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
                            cancelLogin();
                            resettingStorage = true;
                            storageReadVersion++;
                            draftHandler.removeCallbacks(saveDraft);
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
                                    loginProfile = null;
                                    selectedLine = selectedCard = draftNumber = draftMessage = "";
                                    pinnedLine = null;
                                    replyBannerPeer = "";
                                    composeDraftVersion++;
                                    storageError = "";
                                    startRequested = false;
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
        captureLoginDraft();
        dismissLineSheet();

        callSurfaceKey = "";
        views.callSurface.removeAllViews();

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
            refreshCurrentFragment();
            return;
        }
        if (activeHistoryDialog != null && (service == null || service.accountEpoch() != historyAccountEpoch)) {
            closeHistory();
        }

        String statusText;
        int statusCol;
        if (service == null) {
            statusText = getString(R.string.local_service_connecting);
            statusCol = ThemeTokens.neutral(this);
        } else if (!isLoggedIn()) {
            LocalVowifiController lv = localVowifi();
            if (lv != null && lv.state().imsRegistered) {
                statusText = getString(R.string.local_vowifi_label);
                statusCol = ThemeTokens.ok(this);
            } else {
                statusText = getString(R.string.mode_offline_local);
                statusCol = ThemeTokens.primary(this);
            }
        } else {
            statusText = service.connection.render(this);
            statusCol = ThemeTokens.adaptiveStatusColor(this, UiLabels.statusColor(service.connection));
        }
        views.gatewayStatus.setText(statusText);
        UiKit.styleStatusPill(this, views.gatewayStatus, statusCol);

        String noticeText = service == null ? "" : service.notice.render(this);
        views.operationNotice.setText(noticeText);
        views.operationNotice.setVisibility(noticeText.isEmpty() ? View.GONE : View.VISIBLE);
        if (!noticeText.isEmpty() && service != null) {
            int rawNoticeCol = UiLabels.statusColor(service.notice);
            int nCol = ThemeTokens.adaptiveStatusColor(this, rawNoticeCol);
            views.operationNotice.setTextColor(nCol);
            views.operationNotice.setBackground(ThemeTokens.rounded(this,
                rawNoticeCol == UiLabels.ERROR ? ThemeTokens.errorBg(this)
                    : rawNoticeCol == UiLabels.OK ? ThemeTokens.tonalTealBg(this) : ThemeTokens.warningBg(this),
                rawNoticeCol == UiLabels.ERROR ? ThemeTokens.errorStroke(this)
                    : rawNoticeCol == UiLabels.OK ? ThemeTokens.tonalTealStroke(this) : ThemeTokens.warningStroke(this),
                12, 1));
            views.operationNotice.setPadding(ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 8),
                ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 8));
        }

        updateReaderBadge();
        updateCallSurface();
        refreshCurrentFragment();
    }

    private void updateCallSurface() {
        if (views == null) return;
        if (service == null) {
            callSurfaceKey = "";
            views.callSurface.removeAllViews();
            return;
        }
        RemoteCall current = service.call;
        updateToneDialog();
        boolean hasAudio = current != null && current.audio != null && !current.audio.closed;
        if (current != renderedCall || hasAudio != renderedAudioControls) {
            callSurfaceKey = "";
            if (current == null && renderedCall != null && renderedCall.plan.incoming != null) {
                consumeIncoming(renderedCall.plan.mode, renderedCall.plan.incoming);
            }
            renderedCall = current;
            renderedAudioControls = hasAudio;
            if (tab == TAB_CALLS) {
                refreshCurrentFragment();
                return;
            }
        }

        if (current != null) {
            String callState = current.state.render(this);
            String audioState = current.audio == null ? getString(R.string.audio_off) : current.audio.description().render(this);
            String key = "active:" + current.plan.operation + ":" + tab + ":" + callState + ":" + audioState;
            if (key.equals(callSurfaceKey)) return;
            callSurfaceKey = key;
            views.callSurface.removeAllViews();
            if (tab == TAB_CALLS) return;

            LinearLayout summary = ThemeTokens.tonalCard(this);
            summary.setOrientation(LinearLayout.HORIZONTAL);
            summary.setGravity(Gravity.CENTER_VERTICAL);
            String compactIdentity = (current.plan.lineNumber.isEmpty() ? UiLabels.cardSuffix(this, current.plan.card) : current.plan.lineNumber)
                + " · " + current.plan.number + " · " + UiLabels.transport(this, current.plan.mode);
            LinearLayout details = new LinearLayout(this);
            details.setOrientation(LinearLayout.VERTICAL);
            TextView who = ThemeTokens.text(this, compactIdentity, 12f);
            who.setSingleLine(true);
            who.setEllipsize(TextUtils.TruncateAt.END);
            details.addView(who);
            TextView detail = ThemeTokens.text(this, callState, 13.5f);
            detail.setTypeface(null, Typeface.BOLD);
            detail.setTextColor(ThemeTokens.adaptiveStatusColor(this, UiLabels.statusColor(current.state)));
            detail.setMaxLines(2);
            details.addView(detail);
            detail.setOnClickListener(v -> openTab(TAB_CALLS));
            who.setOnClickListener(v -> openTab(TAB_CALLS));
            summary.addView(details, new LinearLayout.LayoutParams(0, -2, 1));

            MaterialButton endCall = ThemeTokens.dangerButton(this, getString(R.string.hangup), 0);
            endCall.setId(R.id.call_hangup);
            endCall.setTextColor(0xFFFFFFFF);
            endCall.setStrokeWidth(0);
            endCall.setBackgroundTintList(ColorStateList.valueOf(ThemeTokens.hangupBg(this)));
            endCall.setOnClickListener(v -> current.hangup());
            LinearLayout.LayoutParams elp = new LinearLayout.LayoutParams(-2, -2);
            elp.setMarginStart(ThemeTokens.dp(this, 8));
            summary.addView(endCall, elp);
            views.callSurface.addView(summary);
            return;
        }

        // Local VoWiFi incoming or active call banner
        LocalVowifiController lv = localVowifi();
        LocalVowifiController.State lvState = lv == null ? null : lv.state();
        if (lvState != null && lvState.pendingIncoming != null) {
            String key = "local_incoming:" + lvState.pendingIncoming.callId;
            if (key.equals(callSurfaceKey)) return;
            callSurfaceKey = key;
            views.callSurface.removeAllViews();
            renderLocalIncomingCard(lv, lvState.pendingIncoming);
            return;
        }
        if (lvState != null && lvState.activeCall != null && tab != TAB_CALLS) {
            String key = "local_active:" + lvState.activeCall.callId + ":" + lvState.activeCall.phase;
            if (key.equals(callSurfaceKey)) return;
            callSurfaceKey = key;
            views.callSurface.removeAllViews();
            LinearLayout summary = ThemeTokens.tonalCard(this);
            summary.setOrientation(LinearLayout.HORIZONTAL);
            summary.setGravity(Gravity.CENTER_VERTICAL);
            LinearLayout details = new LinearLayout(this);
            details.setOrientation(LinearLayout.VERTICAL);
            details.addView(ThemeTokens.text(this, getString(R.string.local_vowifi_label) + " · " + lvState.activeCall.peer, 12.5f));
            TextView st = ThemeTokens.text(this, lvState.activeCall.phase, 13.5f);
            st.setTypeface(null, Typeface.BOLD);
            details.addView(st);
            details.setOnClickListener(v -> openTab(TAB_CALLS));
            summary.addView(details, new LinearLayout.LayoutParams(0, -2, 1));
            MaterialButton endBtn = ThemeTokens.dangerButton(this, getString(R.string.hangup), 0);
            endBtn.setOnClickListener(v -> io.execute(() -> { try { lv.hangup(); } catch (Exception ignored) {} }));
            summary.addView(endBtn);
            views.callSurface.addView(summary);
            return;
        }

        // Remote incoming call banner
        JSONArray rows = Json.array(service.snapshot, service.snapshot.has("incoming_lines") ? "incoming_lines" : "lines");
        for (int i = 0; i < rows.length(); i++) {
            JSONObject line = rows.optJSONObject(i);
            if (line == null) continue;
            JSONObject vowifi = line.optJSONObject("incoming"), cell = line.optJSONObject("cellular_incoming");
            if (vowifi != null && (focusIncoming.isEmpty() || focusIncoming.equals("call:" + vowifi.optString("call_id")))) {
                updateIncomingSurface(line, "vowifi", vowifi);
                return;
            }
            if (cell != null && cell.optBoolean("actionable") && (focusIncoming.isEmpty() || focusIncoming.equals("cell:" + cell.optString("incoming_event_id")))) {
                updateIncomingSurface(line, "cellular", cell);
                return;
            }
        }
        String empty = "empty:" + focusIncoming + ":" + service.snapshot.optBoolean("incoming_more");
        if (empty.equals(callSurfaceKey)) return;
        callSurfaceKey = empty;
        views.callSurface.removeAllViews();
        if (!focusIncoming.isEmpty()) {
            views.callSurface.addView(ThemeTokens.text(this, getString(R.string.incoming_changed), 13.5f));
        }
        if (service.snapshot.optBoolean("incoming_more") || !focusIncoming.isEmpty()) {
            MaterialButton btn = ThemeTokens.outlinedButton(this, getString(R.string.all_incoming));
            btn.setOnClickListener(v -> openIncomingCallsDialog());
            views.callSurface.addView(btn);
        }
    }

    private void renderLocalIncomingCard(LocalVowifiController lv, LocalVowifiController.IncomingCall inc) {
        LinearLayout incCard = ThemeTokens.card(this, ThemeTokens.tonalTealBg(this), ThemeTokens.primary(this), 14, 12, 8);
        TextView badge = ThemeTokens.text(this, getString(R.string.incoming_call) + " · " + getString(R.string.local_vowifi_label), 12.5f);
        badge.setTypeface(null, Typeface.BOLD);
        badge.setTextColor(ThemeTokens.primary(this));
        incCard.addView(badge);
        TextView caller = ThemeTokens.text(this, inc.caller.isEmpty() ? getString(R.string.unknown) : inc.caller, 19f);
        caller.setTypeface(null, Typeface.BOLD);
        incCard.addView(caller);

        LinearLayout row = ThemeTokens.horizontalRow(this, 8, 0);
        MaterialButton ans = ThemeTokens.primaryButton(this, getString(R.string.answer), R.drawable.ic_mdd_call);
        ans.setId(R.id.call_answer);
        ans.setOnClickListener(v -> {
            if (!hasMicrophonePermission()) {
                requestMicrophonePermission();
                showError(getString(R.string.microphone_permission_needed));
                return;
            }
            io.execute(() -> {
                try { lv.answer(inc.callId); }
                catch (Exception e) { runOnUiThread(() -> showError(e.getMessage())); }
            });
        });
        ThemeTokens.addWeighted(row, ans, 0);

        MaterialButton rej = ThemeTokens.dangerButton(this, getString(R.string.reject), 0);
        rej.setId(R.id.call_reject);
        rej.setOnClickListener(v -> io.execute(() -> {
            try { lv.reject(inc.callId); }
            catch (Exception e) { runOnUiThread(() -> showError(e.getMessage())); }
        }));
        ThemeTokens.addWeighted(row, rej, 8);
        incCard.addView(row);
        views.callSurface.addView(incCard);
    }

    private void consumeIncoming(String mode, JSONObject call) {
        String key = mode.equals("cellular") ? "cell:" + call.optString("incoming_event_id") : "call:" + call.optString("call_id");
        if (focusIncoming.equals(key) || focusIncoming.equals("all")) focusIncoming = "";
    }

    private void updateIncomingSurface(JSONObject line, String mode, JSONObject call) {
        String key = Json.obj("owner", service.accountEpoch(), "line", line.optString("id"),
            "card", line.optString("card_id"), "enabled", line.optBoolean("enabled"), "mode", mode, "call", call).toString();
        if (key.equals(callSurfaceKey)) return;
        callSurfaceKey = key;
        views.callSurface.removeAllViews();

        LinearLayout incCard = ThemeTokens.card(this, ThemeTokens.tonalTealBg(this), ThemeTokens.primary(this), 14, 12, 8);
        TextView badge = ThemeTokens.text(this, getString(R.string.incoming_call) + " · " + UiLabels.transport(this, mode), 12.5f);
        badge.setTypeface(null, Typeface.BOLD);
        badge.setTextColor(ThemeTokens.primary(this));
        incCard.addView(badge);

        TextView caller = ThemeTokens.text(this, call.optString("caller", call.optString("number")), 19f);
        caller.setTypeface(null, Typeface.BOLD);
        incCard.addView(caller);

        TextView targetLine = ThemeTokens.text(this, lineLabel(line).replace('\n', ' '), 12f);
        targetLine.setTextColor(ThemeTokens.textSecondary(this));
        incCard.addView(targetLine);

        LinearLayout row = ThemeTokens.horizontalRow(this, 8, 0);
        MaterialButton ans = ThemeTokens.primaryButton(this, getString(R.string.answer), R.drawable.ic_mdd_call);
        ans.setId(R.id.call_answer);
        ans.setOnClickListener(v -> startRemoteCall(line, mode, "", call));
        ThemeTokens.addWeighted(row, ans, 0);

        MaterialButton rej = ThemeTokens.dangerButton(this, getString(R.string.reject), 0);
        rej.setId(R.id.call_reject);
        rej.setOnClickListener(v -> {
            if (service != null) {
                service.reject(line, mode, call, () -> {
                    if (isDestroyed()) return;
                    consumeIncoming(mode, call);
                    updateState();
                });
            }
        });
        ThemeTokens.addWeighted(row, rej, 8);
        incCard.addView(row);
        views.callSurface.addView(incCard);
    }

    private void updateReaderBadge() {
        if (views == null) return;
        UsbManager manager = getSystemService(UsbManager.class);
        int pending = 0;
        if (manager != null) {
            ArrayList<String> attached = new ArrayList<>(), permitted = new ArrayList<>(), scanned = new ArrayList<>();
            for (UsbDevice d : attachedCcidDevices()) {
                String name = "USB-" + d.getVendorId() + "-" + d.getProductId() + "-" + d.getDeviceId() + "-slot0";
                attached.add(name);
                if (manager.hasPermission(d)) permitted.add(name);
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

    // ---- Login & Onboarding (populated into HomeFragment when logged out) ----

    @Override
    public void onHomeDestroyView() {
        captureLoginDraft();
        server = pin = username = password = null;
        rememberLogin = null;
        draftStatus = null;
    }

    @Override
    public void populateLoginSection(LinearLayout host) {
        if (loginProfile == null || loginProfile.storageEpoch != savedStorageEpoch) {
            loginProfile = LoginProfile.read(savedConfig, savedStorageEpoch);
        }
        populatingLogin = true;
        try {
            LinearLayout quickRow = ThemeTokens.horizontalRow(this, 4, 8);
            MaterialButton pastePkg = ThemeTokens.tonalButton(this, getString(R.string.import_enrollment_package), R.drawable.ic_mdd_paste);
            pastePkg.setOnClickListener(v -> openEnrollmentImportDialog());
            ThemeTokens.addWeighted(quickRow, pastePkg, 0);

            MaterialButton scanQr = ThemeTokens.outlinedButton(this, getString(R.string.scan));
            scanQr.setIconResource(R.drawable.ic_mdd_qr);
            scanQr.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
            scanQr.setOnClickListener(v -> launchQrScanner(this::importSetup));
            ThemeTokens.addWeighted(quickRow, scanQr, 8);
            host.addView(quickRow);

            server = addLoginInput(host, R.string.server, false, R.id.gateway_server);
            server.setSaveEnabled(false);
            server.setSaveFromParentEnabled(false);
            server.setInputType(InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI);
            server.setText(loginProfile.address);

            username = addLoginInput(host, R.string.username, false, R.id.gateway_username);
            username.setSaveEnabled(false);
            username.setSaveFromParentEnabled(false);
            username.setText(loginProfile.username);

            password = addLoginInput(host, R.string.password, true, R.id.gateway_password);
            password.setSaveEnabled(false);
            password.setSaveFromParentEnabled(false);
            password.setText(loginProfile.password);
            View pwBox = host.getChildAt(host.getChildCount() - 1);
            if (pwBox instanceof TextInputLayout) {
                ((TextInputLayout) pwBox).setEndIconMode(TextInputLayout.END_ICON_PASSWORD_TOGGLE);
            }

            rememberLogin = new MaterialCheckBox(this);
            rememberLogin.setId(R.id.login_remember);
            rememberLogin.setSaveEnabled(false);
            rememberLogin.setSaveFromParentEnabled(false);
            rememberLogin.setText(R.string.remember_login);
            rememberLogin.setChecked(loginProfile.remember);
            host.addView(rememberLogin);

            draftStatus = ThemeTokens.text(this, "", 12f);
            draftStatus.setId(R.id.login_saved);
            host.addView(draftStatus);

            LinearLayout advRow = ThemeTokens.horizontalRow(this, 4, 6);
            MaterialButton certBtn = ThemeTokens.outlinedButton(this, getString(R.string.certificate_options));
            certBtn.setId(R.id.certificate_options);
            ThemeTokens.addWeighted(advRow, certBtn, 0);

            MaterialButton helpBtn = ThemeTokens.outlinedButton(this, getString(R.string.help));
            helpBtn.setOnClickListener(v -> showError(getString(R.string.help_text)));
            ThemeTokens.addWeighted(advRow, helpBtn, 8);
            host.addView(advRow);

            pin = addLoginInput(host, R.string.fingerprint, false, R.id.gateway_pin);
            pin.setSaveEnabled(false);
            pin.setSaveFromParentEnabled(false);
            pin.setText(loginProfile.manualPin);
            View pinBox = host.getChildAt(host.getChildCount() - 1);
            pinBox.setVisibility(certificateExpanded || !loginProfile.manualPin.isEmpty() ? View.VISIBLE : View.GONE);
            certBtn.setOnClickListener(v -> {
                captureLoginDraft();
                certificateExpanded = !certificateExpanded;
                pinBox.setVisibility(certificateExpanded || !pin.getText().toString().trim().isEmpty() ? View.VISIBLE : View.GONE);
            });

            watchLogin(server, true);
            watchLogin(username, true);
            watchLogin(password, false);
            watchLogin(pin, false);
            rememberLogin.setOnCheckedChangeListener((b, checked) -> {
                if (populatingLogin) return;
                captureLoginDraft();
                loginVersion++;
                if (draftStatus != null) {
                    draftStatus.setText("");
                    draftStatus.setTextColor(ThemeTokens.neutral(this));
                }
                persistLoginDraft();
            });

            MaterialButton connectBtn = ThemeTokens.primaryButton(this, getString(R.string.connect), 0);
            connectBtn.setId(R.id.connect_gateway);
            connectBtn.setOnClickListener(v -> login());
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-1, -2);
            clp.topMargin = ThemeTokens.dp(this, 8);
            host.addView(connectBtn, clp);
            setLoginBusy(loginBusy);
        } finally {
            populatingLogin = false;
        }
    }

    private EditText addLoginInput(LinearLayout parent, int hintRes, boolean secret, int id) {
        TextInputLayout layout = new TextInputLayout(this);
        layout.setBoxBackgroundMode(TextInputLayout.BOX_BACKGROUND_OUTLINE);
        layout.setHint(getString(hintRes));
        layout.setBoxCornerRadii(ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 12));
        TextInputEditText edit = new TextInputEditText(layout.getContext());
        edit.setId(id);
        edit.setSingleLine(true);
        edit.setTextSize(15.5f);
        edit.setInputType(secret ? InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD : InputType.TYPE_CLASS_TEXT);
        edit.setImeOptions(EditorInfo.IME_FLAG_NO_EXTRACT_UI | EditorInfo.IME_FLAG_NO_FULLSCREEN);
        layout.addView(edit, new LinearLayout.LayoutParams(-1, -2));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.bottomMargin = ThemeTokens.dp(this, 8);
        parent.addView(layout, lp);
        return edit;
    }

    private void openEnrollmentImportDialog() {
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(this, 18), ThemeTokens.dp(this, 10), ThemeTokens.dp(this, 18), ThemeTokens.dp(this, 4));
        TextView hint = ThemeTokens.text(this, getString(R.string.import_dialog_hint), 13f);
        hint.setTextColor(ThemeTokens.textSecondary(this));
        box.addView(hint);

        EditText v = new EditText(this);
        v.setHint("{\"kind\":\"mdd-agent-connection\",\"version\":1,…}");
        v.setMinLines(4);
        v.setMaxLines(8);
        v.setGravity(Gravity.TOP | Gravity.START);
        v.setTextSize(13f);
        v.setTypeface(Typeface.MONOSPACE);
        v.setBackground(ThemeTokens.rounded(this, ThemeTokens.bgPage(this), ThemeTokens.strokeCard(this), 10, 1));
        v.setPadding(ThemeTokens.dp(this, 10), ThemeTokens.dp(this, 10), ThemeTokens.dp(this, 10), ThemeTokens.dp(this, 10));
        LinearLayout.LayoutParams vLp = new LinearLayout.LayoutParams(-1, -2);
        vLp.topMargin = ThemeTokens.dp(this, 8);
        box.addView(v, vLp);

        MaterialButton clipBtn = ThemeTokens.tonalButton(this, getString(R.string.paste_from_clipboard), R.drawable.ic_mdd_paste);
        clipBtn.setOnClickListener(btn -> {
            ClipboardManager cm = getSystemService(ClipboardManager.class);
            ClipData clip = cm == null ? null : cm.getPrimaryClip();
            CharSequence item = clip != null && clip.getItemCount() > 0 ? clip.getItemAt(0).coerceToText(this) : "";
            if (item == null || item.toString().trim().isEmpty()) {
                Toast.makeText(this, R.string.clipboard_empty, Toast.LENGTH_SHORT).show();
                return;
            }
            v.setText(item.toString().trim());
            v.setSelection(v.getText().length());
        });
        LinearLayout.LayoutParams cLp = new LinearLayout.LayoutParams(-1, -2);
        cLp.topMargin = ThemeTokens.dp(this, 8);
        box.addView(clipBtn, cLp);

        new AlertDialog.Builder(this)
            .setTitle(R.string.import_enrollment_package)
            .setView(box)
            .setPositiveButton(R.string.confirm, (d, w) -> importSetup(v.getText().toString()))
            .setNegativeButton(R.string.cancel, null)
            .show();
    }

    private void captureLoginDraft() {
        if (loginProfile == null || loginProfile.storageEpoch != ConfigStore.currentEpoch() || server == null) return;
        loginProfile.address = server.getText().toString();
        loginProfile.username = username.getText().toString();
        loginProfile.password = password.getText().toString();
        loginProfile.manualPin = pin.getText().toString();
        loginProfile.remember = rememberLogin.isChecked();
    }

    private void watchLogin(EditText field, boolean identity) {
        field.addTextChangedListener(new android.text.TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int start, int count, int after) {}
            @Override public void onTextChanged(CharSequence s, int start, int before, int count) {
                if (populatingLogin) return;
                if (identity && loginProfile != null) {
                    String currentVal = s == null ? "" : s.toString();
                    String prevVal = field == server ? loginProfile.address : loginProfile.username;
                    if (!currentVal.equals(prevVal)) {
                        password.setText("");
                        if (field == server) {
                            pin.setText("");
                            loginProfile.enrollmentOrigin = loginProfile.agentID = loginProfile.agentToken = "";
                        }
                    }
                }
                captureLoginDraft();
                loginVersion++;
                if (draftStatus != null) {
                    draftStatus.setText("");
                    draftStatus.setTextColor(ThemeTokens.neutral(MainActivity.this));
                }
                draftHandler.removeCallbacks(saveDraft);
                draftHandler.postDelayed(saveDraft, 350);
            }
            @Override public void afterTextChanged(android.text.Editable value) {}
        });
    }

    private void persistLoginDraft() { persistLoginDraft(null); }

    private void persistLoginDraft(Runnable success) {
        draftHandler.removeCallbacks(saveDraft);
        if (resettingStorage || loginProfile == null || loginProfile.storageEpoch != ConfigStore.currentEpoch()
                || !storageError.isEmpty()) return;
        final JSONObject draft = loginProfile.persisted();
        final long version = loginVersion, epoch = loginProfile.storageEpoch;
        ConfigStore.intent(() -> {
            try {
                new ConfigStore(this).update(current -> {
                    if (epoch != ConfigStore.currentEpoch()) throw new IllegalStateException("Login draft owner changed");
                    current.put("login_profile", draft);
                });
                runOnUiThread(() -> {
                    if (isDestroyed() || version != loginVersion || epoch != ConfigStore.currentEpoch()) return;
                    if (draftStatus != null) {
                        boolean remembered = draft.optBoolean("remember");
                        draftStatus.setText(remembered ? R.string.login_saved : R.string.password_not_saved);
                        draftStatus.setTextColor(remembered ? UiLabels.OK : UiLabels.NEUTRAL);
                    }
                    if (success != null) success.run();
                });
            } catch (Exception failure) {
                runOnUiThread(() -> {
                    if (isDestroyed() || version != loginVersion || epoch != ConfigStore.currentEpoch()) return;
                    if (draftStatus != null) {
                        draftStatus.setText(R.string.login_save_failed);
                        draftStatus.setTextColor(UiLabels.ERROR);
                    } else {
                        showError(getString(R.string.login_save_failed));
                    }
                });
            }
        });
    }

    private void setLoginBusy(boolean busy) {
        loginBusy = busy;
        for (EditText f : new EditText[]{server, username, password, pin}) {
            if (f != null) f.setEnabled(!busy);
        }
        if (rememberLogin != null) rememberLogin.setEnabled(!busy);
        Button connect = findViewById(R.id.connect_gateway);
        if (connect != null) {
            connect.setEnabled(!busy);
            connect.setText(busy ? R.string.connecting : R.string.connect);
        }
    }

    private boolean currentLogin(long version) {
        return !isDestroyed() && !isFinishing() && loginBusy && loginVersion == version
            && loginProfile != null && loginProfile.storageEpoch == ConfigStore.currentEpoch();
    }

    private void cancelLogin() {
        loginVersion++;
        setLoginBusy(false);
        GatewayApi req = loginRequest;
        loginRequest = null;
        if (req != null) req.close();
    }

    private void loginFailed(long version, Exception failure) {
        runOnUiThread(() -> {
            if (!currentLogin(version)) return;
            setLoginBusy(false);
            showError(getString(R.string.login_failed) + " " + RemoteCall.safe(failure));
        });
    }

    private void login() {
        if (loginProfile == null || loginProfile.storageEpoch != ConfigStore.currentEpoch()) {
            reloadStorage();
            return;
        }
        captureLoginDraft();
        final Endpoint endpoint;
        try { endpoint = loginProfile.endpoint(); }
        catch (Exception failure) { showError(failure.getMessage()); return; }
        final String user = loginProfile.username.trim(), pass = loginProfile.password;
        if (user.isEmpty() || pass.isEmpty()) {
            showError(getString(R.string.login_credentials_required));
            return;
        }
        final long version = ++loginVersion, epoch = loginProfile.storageEpoch;
        final JSONObject draft = loginProfile.persisted();
        setLoginBusy(true);
        ConfigStore.intent(() -> {
            try {
                JSONObject current = new ConfigStore(this).update(state -> {
                    if (epoch != ConfigStore.currentEpoch() || !currentLogin(version)) throw new IllegalStateException("Login draft owner changed");
                    state.put("login_profile", draft);
                });
                String previous = LoginProfile.pin(current, endpoint.origin);
                io.execute(() -> {
                    try {
                        CertificateProbe.Presented presented = CertificateProbe.inspect(endpoint);
                        runOnUiThread(() -> {
                            if (!currentLogin(version)) return;
                            if (!endpoint.fingerprint.isEmpty() && !endpoint.fingerprint.equals(presented.fingerprint)) {
                                setLoginBusy(false);
                                showError(getString(R.string.certificate_pin_mismatch));
                                return;
                            }
                            if (presented.fingerprint.equals(previous) || previous.isEmpty() && !endpoint.fingerprint.isEmpty()) {
                                authenticate(version, endpoint, user, pass, previous, presented);
                                return;
                            }
                            String details = endpoint.origin + "\n\n"
                                + (previous.isEmpty() ? getString(R.string.certificate_first_warning)
                                    : getString(R.string.certificate_changed_warning) + "\n\n" + getString(R.string.certificate_previous) + "\n" + previous)
                                + "\n\nSHA-256\n" + presented.fingerprint + "\n\n" + presented.subject
                                + "\n" + java.text.DateFormat.getDateInstance().format(new Date(presented.notAfter));
                            AlertDialog dialog = new AlertDialog.Builder(this)
                                .setTitle(previous.isEmpty() ? R.string.certificate_first : R.string.certificate_changed)
                                .setMessage(details)
                                .setNegativeButton(R.string.cancel, (d, w) -> { loginVersion++; setLoginBusy(false); })
                                .setPositiveButton(R.string.certificate_trust, (d, w) -> {
                                    if (currentLogin(version)) authenticate(version, endpoint, user, pass, previous, presented);
                                })
                                .create();
                            dialog.setOnCancelListener(d -> { loginVersion++; setLoginBusy(false); });
                            dialog.show();
                        });
                    } catch (Exception failure) {
                        loginFailed(version, failure);
                    }
                });
            } catch (Exception failure) {
                loginFailed(version, failure);
            }
        });
    }

    private void authenticate(long version, Endpoint original, String user, String pass,
                              String previous, CertificateProbe.Presented certificate) {
        if (!currentLogin(version)) return;
        final String enrollmentOrigin = loginProfile.enrollmentOrigin;
        final String enrolledID = loginProfile.agentID;
        final String enrolledToken = loginProfile.agentToken;
        ConfigStore.intent(() -> {
            try {
                if (!currentLogin(version)) return;
                new ConfigStore(this).update(current -> {
                    if (!currentLogin(version)) throw new IllegalStateException("Login target changed");
                    LoginProfile.acceptPin(current, original.origin, previous, certificate.fingerprint);
                });
                io.execute(() -> {
                    GatewayApi candidate = null;
                    try {
                        if (!currentLogin(version)) return;
                        Endpoint endpoint = new Endpoint(original.origin, certificate.fingerprint);
                        candidate = new GatewayApi(endpoint, "", "");
                        loginRequest = candidate;
                        if (!currentLogin(version)) return;
                        candidate.login(user, pass);
                        if (!currentLogin(version)) return;
                        final String token = candidate.token, csrf = candidate.csrf;
                        final String scope = candidate.authenticatedScope(), accountName = candidate.authenticatedName();
                        ConfigStore.intent(() -> {
                            try {
                                if (!currentLogin(version)) return;
                                JSONObject cfg = new ConfigStore(this).update(current -> {
                                    if (!currentLogin(version)) throw new IllegalStateException("Login target changed");
                                    String prior = current.optString("server");
                                    if (!prior.isEmpty()) prior = new Endpoint(prior, "").origin;
                                    if (!prior.equals(endpoint.origin)) {
                                        current.remove("agent_token");
                                        current.remove("agent_id");
                                        current.remove("share");
                                    }
                                    if (enrollmentOrigin.equals(endpoint.origin) && !enrolledID.isEmpty() && !enrolledToken.isEmpty()) {
                                        current.put("agent_id", enrolledID).put("agent_token", enrolledToken);
                                    }
                                    MessageJournal.adoptConfirmedTrustChange(current, endpoint.origin, endpoint.fingerprint, accountName);
                                    current.put("server", endpoint.origin).put("pin", endpoint.fingerprint)
                                        .put("username", user).put("token", token).put("csrf", csrf)
                                        .put("account_scope", scope).put("account_user", accountName);
                                });
                                runOnUiThread(() -> {
                                    if (!currentLogin(version)) return;
                                    setLoginBusy(false);
                                    requestNotification();
                                    savedConfig = cfg;
                                    startAvailability();
                                    render();
                                });
                            } catch (Exception failure) {
                                loginFailed(version, failure);
                            }
                        });
                    } catch (Exception failure) {
                        loginFailed(version, failure);
                    } finally {
                        if (loginRequest == candidate) loginRequest = null;
                        if (candidate != null) candidate.close();
                    }
                });
            } catch (Exception failure) {
                loginFailed(version, failure);
            }
        });
    }

    private void importSetup(String data) {
        try {
            Setup s = new Setup(data);
            showConfirm(getString(R.string.setup_confirm, s.endpoint.origin,
                    s.endpoint.fingerprint.isEmpty() ? getString(R.string.tls_system) : s.endpoint.fingerprint),
                () -> {
                    captureLoginDraft();
                    loginVersion++;
                    setLoginBusy(false);
                    if (loginProfile == null) loginProfile = LoginProfile.read(savedConfig, savedStorageEpoch);
                    loginProfile.address = s.endpoint.origin;
                    loginProfile.password = "";
                    loginProfile.manualPin = s.endpoint.fingerprint;
                    loginProfile.enrollmentOrigin = s.agentID.isEmpty() ? "" : s.endpoint.origin;
                    loginProfile.agentID = s.agentID;
                    loginProfile.agentToken = s.agentToken;
                    server = pin = username = password = null;
                    persistLoginDraft();
                    render();
                });
        } catch (Exception e) {
            showError(e.getMessage());
        }
    }

    private void requestNotification() {
        if (Build.VERSION.SDK_INT >= 33 && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 21);
        }
    }

    // ---- AppBridge Implementation ----

    @Override public AgentService service() { return service; }
    @Override public ExecutorService ioExecutor() { return io; }
    @Override public boolean isStorageLoaded() { return storageLoaded; }
    @Override public boolean isResettingStorage() { return resettingStorage; }
    @Override public String storageError() { return storageError; }
    @Override public JSONObject savedConfig() { return savedConfig; }
    @Override public boolean isLoggedIn() { return !savedConfig.optString("token").isEmpty(); }
    @Override public boolean isOnline() { return service != null && service.online(); }
    @Override public boolean isAvailable() { return service != null && service.available(); }
    @Override public boolean isSharing() { return service != null && service.sharing(); }

    @Override
    public UsbPreferences usbPreferences() {
        if (testUsbPrefs != null) return testUsbPrefs;
        return service == null ? null : service.usbPreferences();
    }

    @Override
    public UsbReaderArbiter arbiter() {
        if (testArbiter != null) return testArbiter;
        return service == null ? null : service.arbiter();
    }

    @Override
    public LocalEsimController localEsim() {
        if (testLocalEsim != null) return testLocalEsim;
        return service == null ? null : service.localEsim();
    }

    @Override
    public LocalVowifiController localVowifi() {
        if (testLocalVowifi != null) return testLocalVowifi;
        return service == null ? null : service.localVowifi();
    }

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
            focusIncoming = "";
            render();
        }
    }

    @Override public void renderCurrent() { render(); }
    @Override public LinearLayout primaryBar() { return views == null ? null : views.primaryBar; }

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

    @Override
    public void openDiagnostics() {
        AgentDiagnostics snapshot = AgentDiagnostics.capture(this, service);
        TextView body = ThemeTokens.text(this, snapshot.display(this), 13.5f);
        body.setId(R.id.diagnostics_content);
        body.setTextIsSelectable(true);
        body.setPadding(ThemeTokens.dp(this, 20), ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 20), ThemeTokens.dp(this, 12));
        ScrollView scroll = new ScrollView(this);
        scroll.addView(body);
        new AlertDialog.Builder(this)
            .setTitle(R.string.diagnostics_title)
            .setView(scroll)
            .setNegativeButton(R.string.close, null)
            .setNeutralButton(R.string.refresh, (d, w) -> openDiagnostics())
            .setPositiveButton(R.string.share_diagnostics, (d, w) -> {
                Intent share = new Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT, snapshot.share());
                startActivity(Intent.createChooser(share, getString(R.string.diagnostics)));
            })
            .show();
    }

    @Override
    public void openBatterySettings() {
        try {
            startActivity(new Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS));
        } catch (Exception e) {
            startActivity(new Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS, Uri.parse("package:" + getPackageName())));
        }
    }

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
        cancelLogin();
        if (service != null) service.prepareLogin();
        ConfigStore.intent(() -> {
            try {
                new ConfigStore(this).update(current -> {
                    current.remove("token");
                    current.remove("csrf");
                });
                runOnUiThread(() -> {
                    tab = TAB_HOME;
                    reloadStorage();
                });
            } catch (Exception failure) {
                runOnUiThread(() -> showError(getString(R.string.settings_save_failed)));
            }
        });
    }

    @Override
    public void forgetSavedPassword() {
        if (loginProfile == null) loginProfile = LoginProfile.read(savedConfig, savedStorageEpoch);
        loginProfile.password = "";
        loginProfile.remember = false;
        loginVersion++;
        setLoginBusy(false);
        persistLoginDraft(() -> showError(getString(R.string.password_forgotten)));
    }

    @Override
    public void logoutAccount() {
        showConfirm(getString(R.string.logout_confirm), () -> {
            cancelLogin();
            if (service != null) service.logout(this::reloadStorage);
        });
    }

    @Override public void hangupActiveRemoteCall() { if (service != null) service.hangup(); }
    @Override public JSONObject snapshotJson() { return service == null ? new JSONObject() : service.snapshot; }
    @Override public JSONArray linesArray() { return service == null ? new JSONArray() : Json.array(service.snapshot, "lines"); }
    @Override public String lineLabel(JSONObject line) { return UiLabels.line(this, line); }
    @Override public String middleIccid(String cardId) { return UiLabels.middleIccid(cardId); }
    @Override public String cardSuffix(String cardId) { return UiLabels.cardSuffix(this, cardId); }
    @Override public String transportLabel(String mode) { return UiLabels.transport(this, mode); }
    @Override public String callStateLabel(String code) { return UiLabels.callState(this, code); }
    @Override public int callStateColor(String code) { return UiLabels.callColor(code); }
    @Override public String messageStateLabel(String code) { return UiLabels.messageState(this, code); }
    @Override public String messageEventLabel(JSONObject event) { return UiLabels.messageEvent(this, event); }
    @Override public String messageTimeLabel(JSONObject event) { return UiLabels.messageTime(this, event); }
    @Override public String messagePeer(JSONObject event) { return UiLabels.messagePeer(event); }
    @Override public int messageColor(JSONObject event) { return UiLabels.messageColor(event); }
    @Override public String extractOtpCode(String body) { return UiLabels.extractVerificationCode(body); }
    @Override public int routeState(JSONObject line, String mode, boolean sms, boolean online) { return UiLabels.routeState(line, mode, sms, online); }
    @Override public int routeColor(int state) { return UiLabels.routeColor(state); }
    @Override public String readinessReason(JSONObject reason) { return UiLabels.readinessReason(this, reason); }
    @Override public JSONArray messageHistoryRows(JSONArray events) { return MessageJournal.history(events); }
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
        return service == null || service.call == null || service.call.audio == null ? getString(R.string.audio_off)
            : service.call.audio.description().render(this);
    }
    @Override public int activeRemoteCallAudioColor() {
        return service == null || service.call == null || service.call.audio == null ? UiLabels.WARNING
            : UiLabels.statusColor(service.call.audio.description());
    }
    @Override public boolean hasActiveRemoteAudio() { return service != null && service.call != null && service.call.audio != null && !service.call.audio.closed; }
    @Override public boolean isRemoteAudioMuted() { return hasActiveRemoteAudio() && service.call.audio.muted; }
    @Override public boolean isRemoteAudioSpeaker() { return hasActiveRemoteAudio() && service.call.audio.speakerEnabled(); }
    @Override public boolean canSendRemoteDtmf() { return hasActiveRemoteAudio() && service.call.audio.active; }
    @Override public void toggleRemoteMute() { if (hasActiveRemoteAudio()) service.call.audio.mute(); }
    @Override public void toggleRemoteSpeaker() { if (hasActiveRemoteAudio()) service.call.audio.speaker(); }

    @Override
    public void openRemoteDtmfDialog() {
        if (service == null || service.call == null) return;
        RemoteCall owner = service.call;
        if (toneDialog != null) toneDialog.dismiss();
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 8), ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 8));
        toneStatus = ThemeTokens.text(this, "", 14f);
        toneStatus.setId(R.id.dtmf_signal);
        toneStatus.setAccessibilityLiveRegion(View.ACCESSIBILITY_LIVE_REGION_POLITE);
        box.addView(toneStatus);
        android.widget.GridLayout keys = new android.widget.GridLayout(this);
        keys.setColumnCount(3);
        box.addView(keys);
        toneKeys = keys;
        toneOwner = owner;
        AlertDialog dialog = new AlertDialog.Builder(this).setTitle(R.string.call_keypad).setView(box).setNegativeButton(R.string.close, null).create();
        toneDialog = dialog;
        for (String digit : new String[]{"1", "2", "3", "4", "5", "6", "7", "8", "9", "*", "0", "#"}) {
            MaterialButton key = ThemeTokens.outlinedButton(this, digit);
            key.setTextSize(21f);
            key.setContentDescription(getString(R.string.call_send_tone, digit));
            android.widget.GridLayout.LayoutParams size = new android.widget.GridLayout.LayoutParams();
            size.width = 0;
            size.height = ThemeTokens.dp(this, 52);
            size.columnSpec = android.widget.GridLayout.spec(android.widget.GridLayout.UNDEFINED, 1f);
            size.setMargins(ThemeTokens.dp(this, 3), ThemeTokens.dp(this, 3), ThemeTokens.dp(this, 3), ThemeTokens.dp(this, 3));
            keys.addView(key, size);
            key.setOnClickListener(v -> { owner.dtmf(digit); updateToneDialog(); });
        }
        dialog.setOnDismissListener(d -> { if (toneDialog == dialog) { toneDialog = null; toneOwner = null; toneStatus = null; toneKeys = null; } });
        dialog.show();
        updateToneDialog();
    }

    private void updateToneDialog() {
        if (toneDialog == null || toneOwner == null) return;
        boolean avail = service != null && service.call == toneOwner && toneOwner.canSendTone();
        UiText state = toneOwner.toneState;
        if (!avail && state.empty()) state = UiText.of(R.string.dtmf_unavailable);
        toneStatus.setText(state.render(this));
        toneStatus.setTextColor(UiLabels.statusColor(state));
        toneStatus.setVisibility(state.empty() ? View.GONE : View.VISIBLE);
        for (int i = 0; i < toneKeys.getChildCount(); i++) {
            toneKeys.getChildAt(i).setEnabled(avail && !toneOwner.toneBusy());
        }
    }

    @Override public void reconcileRemoteCall() { if (service != null && service.call != null) service.call.reconcile(); }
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

    @Override
    public void openIncomingCallsDialog() {
        if (service == null) return;
        AgentService owner = service;
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8), ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8));
        TextView st = ThemeTokens.text(this, "", 13.5f);
        box.addView(st);
        ListView list = new ListView(this);
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(this, 280)));
        Button more = ThemeTokens.outlinedButton(this, getString(R.string.more_incoming));
        box.addView(more);
        AlertDialog dialog = new AlertDialog.Builder(this).setTitle(getString(R.string.all_incoming)).setView(box).setNegativeButton(R.string.close, null).create();
        ArrayList<JSONObject> rows = new ArrayList<>();
        ArrayList<String> labels = new ArrayList<>();
        String[] after = {""};
        Runnable load = () -> {
            more.setEnabled(false);
            owner.incomingPage(after[0], page -> {
                if (!dialog.isShowing()) return;
                JSONArray items = Json.array(page, "lines");
                for (int i = 0; i < items.length(); i++) {
                    JSONObject line = items.optJSONObject(i);
                    if (line == null) continue;
                    for (String field : new String[]{"incoming", "cellular_incoming"}) {
                        JSONObject event = line.optJSONObject(field);
                        if (event != null) {
                            rows.add(Json.obj("line", line, "mode", field.equals("incoming") ? "vowifi" : "cellular", "event", event));
                            labels.add(lineLabel(line) + " · " + event.optString("caller", event.optString("number")));
                        }
                    }
                }
                after[0] = page.optString("next_after");
                list.setAdapter(new android.widget.ArrayAdapter<>(this, android.R.layout.simple_list_item_1, labels));
                st.setText(getString(R.string.incoming_count, rows.size()));
                more.setEnabled(!after[0].isEmpty());
            }, failure -> {
                if (dialog.isShowing()) { st.setText(failure); more.setEnabled(true); }
            });
        };
        list.setOnItemClickListener((p, v, index, id) -> {
            JSONObject row = rows.get(index), line = Json.object(row, "line"), event = Json.object(row, "event");
            String mode = row.optString("mode");
            new AlertDialog.Builder(this).setTitle(lineLabel(line))
                .setMessage(event.optString("caller", event.optString("number")))
                .setPositiveButton(R.string.answer, (d, w) -> startRemoteCall(line, mode, "", event))
                .setNeutralButton(R.string.reject, (d, w) -> service.reject(line, mode, event, () -> { consumeIncoming(mode, event); updateState(); }))
                .setNegativeButton(R.string.cancel, null).show();
        });
        more.setOnClickListener(v -> load.run());
        dialog.show();
        load.run();
    }

    @Override
    public void openRemoteCallHistoryDialog() {
        if (service == null || !service.online()) { showError(getString(R.string.connect_first)); return; }
        closeHistory();
        AgentService owner = service;
        long epoch = owner.accountEpoch();
        LinearLayout rows = new LinearLayout(this);
        rows.setOrientation(LinearLayout.VERTICAL);
        rows.setPadding(ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8), ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8));
        TextView loading = ThemeTokens.text(this, getString(R.string.reading_history), 14f);
        rows.addView(loading);
        ScrollView scroll = new ScrollView(this);
        scroll.addView(rows);
        AlertDialog dialog = new AlertDialog.Builder(this).setTitle(R.string.call_history).setView(scroll).setNegativeButton(R.string.close, null).create();
        activeHistoryDialog = dialog;
        historyAccountEpoch = epoch;
        dialog.show();
        owner.callHistory(epoch, page -> {
            if (!dialog.isShowing() || service != owner || owner.accountEpoch() != epoch) return;
            rows.removeAllViews();
            JSONArray calls = Json.array(page, "calls");
            if (calls.length() == 0) rows.addView(ThemeTokens.text(this, getString(R.string.no_call_history), 14f));
            for (int i = 0; i < calls.length(); i++) {
                JSONObject c = calls.optJSONObject(i);
                if (c == null) continue;
                TextView row = ThemeTokens.text(this, c.optString("peer") + " · " + UiLabels.callState(this, c.optString("status"))
                    + " · " + UiLabels.transport(this, c.optString("transport")), 13.5f);
                row.setPadding(0, ThemeTokens.dp(this, 6), 0, ThemeTokens.dp(this, 6));
                rows.addView(row);
            }
        }, failure -> {
            if (dialog.isShowing()) { loading.setText(failure); loading.setTextColor(UiLabels.ERROR); }
        });
    }

    @Override
    public void openAllLinesDirectoryDialog(boolean smsMode, Consumer<JSONObject> onSelected) {
        if (service == null) { showError(getString(R.string.connect_first)); return; }
        LinearLayout box = new LinearLayout(this);
        box.setPadding(ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8), ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8));
        box.setOrientation(LinearLayout.VERTICAL);
        EditText query = new EditText(this);
        query.setHint(getString(R.string.search_line_hint));
        query.setSingleLine(true);
        query.setBackground(ThemeTokens.rounded(this, ThemeTokens.bgPage(this), ThemeTokens.strokeCard(this), 12, 1));
        query.setPadding(ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 10), ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 10));
        box.addView(query);
        TextView result = ThemeTokens.text(this, "", 12.5f);
        result.setTextColor(ThemeTokens.textSecondary(this));
        box.addView(result);
        ListView list = new ListView(this);
        list.setDividerHeight(ThemeTokens.dp(this, 6));
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(this, 300)));
        LinearLayout btns = ThemeTokens.horizontalRow(this, 8, 0);
        MaterialButton search = ThemeTokens.outlinedButton(this, getString(R.string.search));
        ThemeTokens.addWeighted(btns, search, 0);
        box.addView(btns);

        AlertDialog dialog = new AlertDialog.Builder(this).setTitle(getString(R.string.all_lines)).setView(box).setNegativeButton(R.string.cancel, null).create();
        ArrayList<JSONObject> found = new ArrayList<>();
        ArrayList<String> labels = new ArrayList<>();
        long[] version = {0};
        Runnable load = () -> {
            long epoch = ++version[0];
            found.clear();
            labels.clear();
            search.setEnabled(false);
            AgentService owner = service;
            if (owner == null) return;
            owner.directory(query.getText().toString(), "", page -> {
                if (!dialog.isShowing() || version[0] != epoch) return;
                JSONArray rows = Json.array(page, "lines");
                for (int i = 0; i < rows.length(); i++) {
                    JSONObject row = rows.optJSONObject(i);
                    if (row != null) { found.add(row); labels.add(lineLabel(row)); }
                }
                list.setAdapter(new android.widget.ArrayAdapter<>(this, android.R.layout.simple_list_item_1, labels));
                search.setEnabled(true);
                result.setText(getString(R.string.line_count, found.size()));
            }, failure -> {
                if (!dialog.isShowing() || version[0] != epoch) return;
                search.setEnabled(true);
                result.setText(failure);
            });
        };
        search.setOnClickListener(v -> load.run());
        list.setOnItemClickListener((p, v, idx, id) -> {
            JSONObject chosen = found.get(idx);
            pinnedLine = chosen;
            replyBannerPeer = "";
            dialog.dismiss();
            if (onSelected != null) onSelected.accept(chosen);
        });
        dialog.show();
        load.run();
    }

    @Override
    public void openAllConversationsDialog() {
        if (service == null) { showError(getString(R.string.connect_first)); return; }
        closeHistory();
        AgentService owner = service;
        long epoch = owner.accountEpoch();
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8), ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8));
        TextView st = ThemeTokens.text(this, getString(R.string.reading_conversations), 13.5f);
        box.addView(st);
        ListView list = new ListView(this);
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(this, 320)));
        AlertDialog dialog = new AlertDialog.Builder(this).setTitle(R.string.all_conversations).setView(box).setNegativeButton(R.string.close, null).create();
        activeHistoryDialog = dialog;
        historyAccountEpoch = epoch;
        dialog.show();
        owner.messageConversations(epoch, page -> {
            if (!dialog.isShowing() || service != owner || owner.accountEpoch() != epoch) return;
            JSONArray rows = Json.array(page, "conversations");
            ArrayList<String> labels = new ArrayList<>();
            ArrayList<JSONObject> items = new ArrayList<>();
            for (int i = 0; i < rows.length(); i++) {
                JSONObject r = rows.optJSONObject(i);
                if (r == null) continue;
                items.add(r);
                labels.add(r.optString("peer") + " · " + UiLabels.transport(this, r.optString("transport")));
            }
            st.setText(getString(R.string.conversation_count, items.size()));
            list.setAdapter(new android.widget.ArrayAdapter<>(this, android.R.layout.simple_list_item_1, labels));
            list.setOnItemClickListener((p, v, idx, id) -> {
                JSONObject r = items.get(idx);
                openConversationThreadDialog(r.optString("line_id"), r.optString("transport"), r.optString("peer"), r.optString("peer"));
            });
        }, failure -> {
            if (dialog.isShowing()) { st.setText(failure); st.setTextColor(ThemeTokens.error(this)); }
        });
    }

    @Override
    public void openLineHistoryDialog() {
        if (selectedLine.isEmpty()) { showError(getString(R.string.line_unavailable)); return; }
        String mode = selectedRoute == 1 ? "cellular" : "vowifi";
        openConversationThreadDialog(selectedLine, mode, selectedLine, "");
    }

    @Override
    public void openConversationThreadDialog(String lineId, String transport, String title, String peer) {
        if (service == null) { showError(getString(R.string.connect_first)); return; }
        closeHistory();
        AgentService owner = service;
        long account = owner.accountEpoch();
        long epoch = ++historyEpoch;
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8), ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8));
        TextView st = ThemeTokens.text(this, getString(R.string.reading_history), 13.5f);
        box.addView(st);
        ListView list = new ListView(this);
        list.setId(R.id.message_history_list);
        list.setDivider(null);
        list.setDividerHeight(ThemeTokens.dp(this, 8));
        box.addView(list, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(this, 320)));
        MaterialButton moreBtn = ThemeTokens.outlinedButton(this, getString(R.string.older_messages));
        moreBtn.setId(R.id.message_history_more);
        moreBtn.setEnabled(false);
        box.addView(moreBtn);

        AlertDialog dialog = new AlertDialog.Builder(this)
            .setTitle(getString(R.string.message_history_title, title))
            .setView(box)
            .setNegativeButton(R.string.close, null)
            .create();
        activeHistoryDialog = dialog;
        historyAccountEpoch = account;
        String[] before = {""};
        ArrayList<JSONObject> retainedEvents = new ArrayList<>();
        final JSONArray[] mergedRef = {new JSONArray()};
        BaseAdapter adapter = new BaseAdapter() {
            @Override public int getCount() { return mergedRef[0].length(); }
            @Override public Object getItem(int position) { return mergedRef[0].optJSONObject(position); }
            @Override public long getItemId(int position) { return position; }
            @Override public View getView(int position, View reuse, ViewGroup parent) {
                JSONObject ev = mergedRef[0].optJSONObject(position);
                LinearLayout bubble = new LinearLayout(MainActivity.this);
                bubble.setOrientation(LinearLayout.VERTICAL);
                if (ev == null) return bubble;
                boolean outbound = !"received".equals(ev.optString("kind"));
                bubble.setBackground(ThemeTokens.chatBubble(MainActivity.this, outbound, "failed".equals(ev.optString("state"))));
                bubble.setPadding(ThemeTokens.dp(MainActivity.this, 10), ThemeTokens.dp(MainActivity.this, 8),
                    ThemeTokens.dp(MainActivity.this, 10), ThemeTokens.dp(MainActivity.this, 8));
                String body = ev.optString("body").trim();
                if (!body.isEmpty()) bubble.addView(ThemeTokens.text(MainActivity.this, body, 14f));
                TextView meta = ThemeTokens.text(MainActivity.this,
                    UiLabels.messageEvent(MainActivity.this, ev) + " · " + UiLabels.messageTime(MainActivity.this, ev), 11f);
                meta.setTextColor(ThemeTokens.textSecondary(MainActivity.this));
                bubble.addView(meta);
                TextView histId = ThemeTokens.text(MainActivity.this, getString(R.string.message_historical_card_unknown), 11f);
                histId.setId(R.id.message_history_identity);
                histId.setTextColor(ThemeTokens.textSecondary(MainActivity.this));
                bubble.addView(histId);
                String targetPeer = UiLabels.messagePeer(ev);
                if (!targetPeer.isEmpty()) {
                    MaterialButton rep = ThemeTokens.chip(MainActivity.this, 0, getString(R.string.message_reply),
                        ThemeTokens.tonalTealText(MainActivity.this), ThemeTokens.tonalTealBg(MainActivity.this),
                        ThemeTokens.tonalTealStroke(MainActivity.this),
                        () -> openReplyLinePickerDialog(ev.optString("transport"), targetPeer, ev));
                    rep.setId(R.id.message_reply);
                    bubble.addView(rep);
                }
                return bubble;
            }
        };
        list.setAdapter(adapter);

        Runnable load = () -> {
            moreBtn.setEnabled(false);
            owner.messageHistory(lineId, transport, peer, before[0], account, page -> {
                if (!dialog.isShowing() || historyEpoch != epoch || service != owner || owner.accountEpoch() != account) return;
                int previous = retainedEvents.size();
                JSONArray items = Json.array(page, "messages");
                ArrayList<JSONObject> pageRows = new ArrayList<>();
                for (int i = 0; i < items.length(); i++) {
                    JSONObject item = items.optJSONObject(i);
                    if (item != null) pageRows.add(item);
                }
                retainedEvents.addAll(0, pageRows);
                before[0] = page.optString("next_before");
                JSONArray merged = MessageJournal.history(new JSONArray(retainedEvents));
                mergedRef[0] = merged;
                adapter.notifyDataSetChanged();
                list.setSelection(previous == 0 ? Math.max(0, merged.length() - 1) : 0);
                st.setText(getString(R.string.message_count, merged.length()));
                moreBtn.setEnabled(!before[0].isEmpty());
            }, failure -> {
                if (dialog.isShowing()) {
                    st.setText(failure);
                    st.setTextColor(ThemeTokens.error(this));
                    moreBtn.setEnabled(!before[0].isEmpty());
                }
            });
        };
        moreBtn.setOnClickListener(v -> load.run());
        dialog.show();
        load.run();
    }

    @Override
    public void openReplyLinePickerDialog(String mode, String target, JSONObject event) {
        if (service == null) { showError(getString(R.string.connect_first)); return; }
        AgentService owner = service;
        long account = owner.accountEpoch();
        owner.directory("", "", page -> {
            if (isDestroyed() || service != owner || owner.accountEpoch() != account) return;
            JSONArray rows = Json.array(page, "lines");
            ArrayList<JSONObject> choices = new ArrayList<>();
            for (int i = 0; i < rows.length(); i++) {
                JSONObject row = rows.optJSONObject(i);
                if (row != null) choices.add(row);
            }
            if (choices.isEmpty()) { showError(getString(R.string.no_lines)); return; }

            final int[] selected = {-1};
            int matches = 0;
            for (int i = 0; i < choices.size(); i++) {
                JSONObject choice = choices.get(i);
                String historical = MessageIdentity.historicalCard(event, choice);
                if (event.optString("line_id").equals(choice.optString("id")) && !historical.isEmpty() && historical.equals(choice.optString("card_id"))) {
                    selected[0] = i;
                    matches++;
                }
            }
            if (matches != 1) selected[0] = -1;
            final int provenIndex = selected[0];

            LinearLayout box = new LinearLayout(this);
            box.setOrientation(LinearLayout.VERTICAL);
            box.setPadding(ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8), ThemeTokens.dp(this, 14), ThemeTokens.dp(this, 8));
            TextView identity = ThemeTokens.text(this, getString(selected[0] < 0 ? R.string.reply_current_card_warning : R.string.reply_original_card_known), 12.5f);
            identity.setTextColor(selected[0] < 0 ? ThemeTokens.warning(this) : ThemeTokens.ok(this));
            identity.setBackground(ThemeTokens.rounded(this,
                selected[0] < 0 ? ThemeTokens.warningBg(this) : ThemeTokens.tonalTealBg(this),
                selected[0] < 0 ? ThemeTokens.warningStroke(this) : ThemeTokens.tonalTealStroke(this), 10, 1));
            identity.setPadding(ThemeTokens.dp(this, 10), ThemeTokens.dp(this, 6), ThemeTokens.dp(this, 10), ThemeTokens.dp(this, 6));
            LinearLayout.LayoutParams idLp = new LinearLayout.LayoutParams(-1, -2);
            idLp.bottomMargin = ThemeTokens.dp(this, 8);
            box.addView(identity, idLp);

            ListView list = new ListView(this);
            list.setId(R.id.reply_line_list);
            list.setChoiceMode(ListView.CHOICE_MODE_SINGLE);
            list.setDivider(null);
            list.setDividerHeight(ThemeTokens.dp(this, 6));
            final boolean online = owner.online();
            list.setAdapter(new BaseAdapter() {
                @Override public int getCount() { return choices.size(); }
                @Override public Object getItem(int position) { return choices.get(position); }
                @Override public long getItemId(int position) { return position; }
                @Override public View getView(int position, View reuse, ViewGroup parent) {
                    UiKit.ReplyLineRowView row = reuse instanceof UiKit.ReplyLineRowView
                        ? (UiKit.ReplyLineRowView) reuse : new UiKit.ReplyLineRowView(MainActivity.this);
                    row.bind(choices.get(position), mode, online, position == provenIndex);
                    return row;
                }
            });
            if (selected[0] >= 0) list.setItemChecked(selected[0], true);
            box.addView(list, new LinearLayout.LayoutParams(-1, Math.min(ThemeTokens.dp(this, 300), getResources().getDisplayMetrics().heightPixels / 2)));

            AlertDialog dialog = new AlertDialog.Builder(this).setTitle(R.string.message_reply_choose).setView(box)
                .setPositiveButton(R.string.confirm, (d, which) -> {
                    if (selected[0] < 0) return;
                    JSONObject choice = choices.get(selected[0]);
                    String id = choice.optString("id"), card = choice.optString("card_id");
                    showConfirm(getString(R.string.message_reply_confirm, lineLabel(choice), target),
                        () -> prepareReply(owner, account, id, card, mode, target));
                })
                .setNegativeButton(R.string.cancel, null).create();
            list.setOnItemClickListener((parent, view, index, id) -> {
                selected[0] = index;
                dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(true);
            });
            dialog.show();
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(selected[0] >= 0);
            if (selected[0] >= 0) list.setSelection(selected[0]);
        }, this::showError);
    }

    private void prepareReply(AgentService owner, long account, String id, String card, String mode, String target) {
        if (service != owner || owner.accountEpoch() != account) {
            showError(getString(R.string.history_account_changed));
            return;
        }
        Runnable prepare = () -> {
            if (service != owner || owner.accountEpoch() != account) {
                showError(getString(R.string.history_account_changed));
                return;
            }
            owner.messageReplyLine(id, card, account, fresh -> {
                if (isDestroyed() || service != owner || owner.accountEpoch() != account) return;
                closeHistory();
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
            }, this::showError);
        };
        captureCurrentFragmentDraft();
        if (!draftMessage.trim().isEmpty()) showConfirm(getString(R.string.message_reply_replace), prepare);
        else prepare.run();
    }

    @Override
    public void openLinePickerSheet(JSONArray snapshot, int currentPos, boolean smsMode, Consumer<Integer> onPicked) {
        dismissLineSheet();
        boolean online = isOnline();
        BottomSheetDialog sheet = new BottomSheetDialog(this);
        activeLineSheet = sheet;
        sheet.setOnDismissListener(d -> { if (activeLineSheet == sheet) activeLineSheet = null; });

        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackground(ThemeTokens.rounded(this, ThemeTokens.bgCard(this), 0, 20, 0));
        root.setPadding(ThemeTokens.dp(this, 16), ThemeTokens.dp(this, 12), ThemeTokens.dp(this, 16), ThemeTokens.dp(this, 18));

        TextView sheetTitle = ThemeTokens.text(this, getString(smsMode ? R.string.select_sms_line_title : R.string.select_call_line_title), 16.5f);
        sheetTitle.setTypeface(null, Typeface.BOLD);
        root.addView(sheetTitle);

        ScrollView listScroll = new ScrollView(this);
        LinearLayout itemsBox = new LinearLayout(this);
        itemsBox.setOrientation(LinearLayout.VERTICAL);
        listScroll.addView(itemsBox, new ViewGroup.LayoutParams(-1, -2));
        root.addView(listScroll, new LinearLayout.LayoutParams(-1, ThemeTokens.dp(this, 320)));

        for (int i = 0; i < snapshot.length(); i++) {
            JSONObject row = snapshot.optJSONObject(i);
            if (row == null) continue;
            final int targetIdx = i;
            LineStatusView itemView = new LineStatusView(this);
            itemView.bind(row, online || row.optBoolean("is_local"), smsMode);
            itemView.setPickerSelection(i == currentPos);
            itemView.setClickable(true);
            itemView.setFocusable(true);
            itemView.setOnClickListener(v -> {
                replyBannerPeer = "";
                if (onPicked != null) onPicked.accept(targetIdx);
                sheet.dismiss();
            });
            LinearLayout.LayoutParams rlp = new LinearLayout.LayoutParams(-1, -2);
            rlp.bottomMargin = ThemeTokens.dp(this, 8);
            itemsBox.addView(itemView, rlp);
        }
        sheet.setContentView(root);
        sheet.show();
    }

    @Override
    public Spinner createRichLineSpinner(Runnable onOpenSheet) {
        UiKit.RichLineSpinner s = new UiKit.RichLineSpinner(this);
        s.openSheet = onOpenSheet;
        return s;
    }

    @Override
    public View createLineStatusRow(JSONObject line, boolean online, boolean smsMode, boolean showChevron) {
        LineStatusView view = new LineStatusView(this);
        view.bind(line, online, smsMode);
        view.setSelectorChrome(showChevron);
        return view;
    }

    @Override public String getDraftNumber() { return draftNumber; }
    @Override public void setDraftNumber(String value) { draftNumber = value == null ? "" : value; }
    @Override public String getDraftMessage() { return draftMessage; }
    @Override public void setDraftMessage(String value) { draftMessage = value == null ? "" : value; }
    @Override public String getSelectedLineId() { return selectedLine; }
    @Override public String getSelectedCardId() { return selectedCard; }
    @Override public void setSelectedLine(String lineId, String cardId) { selectedLine = lineId == null ? "" : lineId; selectedCard = cardId == null ? "" : cardId; }
    @Override public int getSelectedRoute() { return selectedRoute; }
    @Override public void setSelectedRoute(int route) { selectedRoute = route; }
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

    @Override public String usbReaderKey(UsbDevice device) { return UsbPreferences.resolveReaderKey(getSystemService(UsbManager.class), device); }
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

    @Override
    public void requestMicrophonePermission() {
        requestPermissions(new String[]{Manifest.permission.RECORD_AUDIO}, 22);
    }

    @Override
    public boolean hasMicrophonePermission() {
        return checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED;
    }

    @Override
    public void bindRemoteMessageOperations(LinearLayout container, boolean composingMode) {
        if (container == null || service == null) return;
        JSONObject privateState = service.config();
        String scope = privateState.optString("account_scope");
        if (privateState.optString("token").isEmpty() || !privateState.optString("server").equals(savedConfig.optString("server"))) {
            container.removeAllViews();
            messageOperationView = "";
            return;
        }
        JSONArray operations = Json.array(privateState, "message_operations");
        String sig = scope + "|" + operations + "|" + service.canQueryMessages() + "|" + composingMode;
        if (sig.equals(messageOperationView)) return;
        messageOperationView = sig;
        container.removeAllViews();

        for (int i = operations.length() - 1; i >= 0; i--) {
            JSONObject record = operations.optJSONObject(i);
            if (record == null || !scope.equals(record.optString("scope"))) continue;
            if (!composingMode && MessageJournal.resolved(record)) continue;
            String state = record.optString("state");
            String operation = record.optString("operation_id");
            LinearLayout card = ThemeTokens.card(this,
                state.equals("failure_observed") ? ThemeTokens.errorBg(this) : ThemeTokens.warningBg(this),
                state.equals("failure_observed") ? ThemeTokens.errorStroke(this) : ThemeTokens.warningStroke(this),
                12, 10, 8);
            TextView tv = ThemeTokens.text(this,
                UiLabels.messageState(this, state) + " · " + record.optString("recipient"), 13f);
            tv.setTypeface(null, Typeface.BOLD);
            card.addView(tv);
            if (!MessageJournal.resolved(record)) {
                MaterialButton checkBtn = ThemeTokens.outlinedButton(this, getString(R.string.check_original_message));
                checkBtn.setId(R.id.message_reconcile);
                checkBtn.setEnabled(service.canQueryMessages() && !service.messageChecking(scope, operation));
                checkBtn.setOnClickListener(v -> service.reconcileMessage(scope, operation));
                card.addView(checkBtn);
            }
            container.addView(card);
        }
    }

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

    private void closeHistory() {
        historyEpoch++;
        if (activeHistoryDialog != null) { activeHistoryDialog.dismiss(); activeHistoryDialog = null; }
    }

    private void dismissLineSheet() {
        if (activeLineSheet != null) { activeLineSheet.dismiss(); activeLineSheet = null; }
    }

    // ---- Deterministic Test Hooks for M5 Instrumentation & Screenshot Capture ----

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
