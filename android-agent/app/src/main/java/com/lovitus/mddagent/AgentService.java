package com.lovitus.mddagent;
import android.app.*;
import android.content.*;
import android.content.pm.ServiceInfo;
import android.hardware.usb.*;
import android.net.*;
import android.os.*;
import com.lovitus.mddagent.local.DeviceCallArbiter;
import com.lovitus.mddagent.local.HeadlessNetworkAudioBridge;
import com.lovitus.mddagent.local.HostedVoiceSessionManager;
import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalEsimNotificationStore;
import com.lovitus.mddagent.local.LocalNotificationDispatcher;
import com.lovitus.mddagent.local.LocalNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.local.UnreadAttentionStore;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.*;
import java.util.*;
import java.util.concurrent.*;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

/** One process owner for foreground availability, reader I/O and the current call. */
public final class AgentService extends Service {
    public static final String START="com.lovitus.mddagent.START", RESTORE="com.lovitus.mddagent.RESTORE", PAUSE="com.lovitus.mddagent.PAUSE";
    public static final String ACTION_HANGUP="com.lovitus.mddagent.HANGUP", ACTION_TOGGLE_MUTE="com.lovitus.mddagent.TOGGLE_MUTE", ACTION_DECLINE_INCOMING="com.lovitus.mddagent.DECLINE_INCOMING", ACTION_COPY_OTP="com.lovitus.mddagent.COPY_OTP";
    public static final String ACTION_LOCAL_VOWIFI_KEEPALIVE="com.lovitus.mddagent.LOCAL_VOWIFI_KEEPALIVE", ACTION_LOCAL_VOWIFI_STOP="com.lovitus.mddagent.LOCAL_VOWIFI_STOP";
    static volatile AgentService activeInstance;
    static boolean isServiceRunning(){AgentService s=activeInstance;return s!=null&&!s.destroyed;}
    static boolean onKeepAliveTick(){
        AgentService s=activeInstance;
        if(s==null||s.destroyed)return false;
        return s.handleKeepAliveWakeTick();
    }
    static final long HEALTH_INTERVAL_ACTIVE_MS=10_000L;
    static final long HEALTH_INTERVAL_SCREEN_OFF_MS=50_000L;
    static final long HOSTED_REFRESH_SCREEN_OFF_MIN_MS=10_000L;
    static final long FG_NOTIF_COALESCE_MIN_INTERVAL_MS=2_000L;
    static final long NETWORK_DEBOUNCE_CALL_MS=300L;
    static final long NETWORK_DEBOUNCE_SCREEN_ON_MS=1_200L;
    static final long NETWORK_DEBOUNCE_SCREEN_OFF_MS=2_500L;
    static final long NETWORK_STAGGER_AGENT_SCREEN_ON_MS=400L;
    static final long NETWORK_STAGGER_AGENT_SCREEN_OFF_MS=1_200L;
    static final long NETWORK_STAGGER_VOWIFI_SCREEN_ON_MS=1_000L;
    static final long NETWORK_STAGGER_VOWIFI_SCREEN_OFF_MS=3_000L;
    public final class LocalBinder extends Binder {AgentService service(){return AgentService.this;}}
    final ScheduledExecutorService loop=Executors.newSingleThreadScheduledExecutor();
    private final ExecutorService readerIO=Executors.newSingleThreadExecutor();
    final ExecutorService io=Executors.newFixedThreadPool(4);
    final ExecutorService controlIO=Executors.newSingleThreadExecutor();
    private final ExecutorService hostedLeaseIO=Executors.newSingleThreadExecutor();
    private final ExecutorService hostedSignalIO=Executors.newSingleThreadExecutor();
    private volatile com.lovitus.mddagent.local.WebRtcEngineClient webRtcEngineClient=new com.lovitus.mddagent.local.WebRtcEngineClient.Real();
    private volatile boolean callerHardwareAudioEnabled=true;
    com.lovitus.mddagent.local.WebRtcEngineClient webRtcEngineClient(){return webRtcEngineClient;}
    void setWebRtcEngineClientForTest(com.lovitus.mddagent.local.WebRtcEngineClient client){if(client!=null)this.webRtcEngineClient=client;}
    boolean callerHardwareAudioEnabled(){return callerHardwareAudioEnabled;}
    void setCallerHardwareAudioEnabledForTest(boolean enabled){this.callerHardwareAudioEnabled=enabled;}
    private final Handler main=new Handler(Looper.getMainLooper());
    interface MainDispatcher{boolean post(Runnable task);}
    private volatile MainDispatcher mainDispatcher=main::post;
    void setMainDispatcherForTest(MainDispatcher dispatcher){if(dispatcher!=null)this.mainDispatcher=dispatcher;}
    interface TileRefreshHost{void requestRefresh(Context context);}
    private volatile TileRefreshHost tileRefreshHost=AgentTileService::requestRefresh;
    void setTileRefreshHostForTest(TileRefreshHost host){if(host!=null)this.tileRefreshHost=host;}
    private final AtomicBoolean uiDispatchPending=new AtomicBoolean(false);
    private final Object tileRefreshLock=new Object();
    private volatile String lastTileRefreshSig="";
    private static final long SMS_NOTICE_AUTO_CLEAR_MS=8_000L;
    private volatile long smsNoticeAutoClearMs=SMS_NOTICE_AUTO_CLEAR_MS;
    private volatile String lastSmsNoticeOpId="";
    private volatile ScheduledFuture<?> smsNoticeClearTask;
    void setSmsNoticeAutoClearDelayMsForTest(long delayMs){this.smsNoticeAutoClearMs=Math.max(1L,delayMs);}
    private final CopyOnWriteArrayList<Runnable> listeners=new CopyOnWriteArrayList<>();
    final AgentActivityLog activityLog=new AgentActivityLog();
    private boolean activityObserved,activityAvailable,activityOnline,activitySharing,activityReaderOnline,activityCallPresent;
    private int activityConnection=-1,activityNotice=-1;
    private String activityCallPhase="";
    private final LinkedHashSet<String> announced=new LinkedHashSet<>();
    private final LinkedHashSet<String> seenLocalSmsIds=new LinkedHashSet<>();
    private final LinkedHashSet<String> seenLocalOriginEventIds=new LinkedHashSet<>();
    private final LinkedHashSet<String> seenLocalCallIds=new LinkedHashSet<>();
    private static final class RemoteIncomingMeta{
        final String caller,lineLabel,lineId,mode,callId;
        RemoteIncomingMeta(String caller,String lineLabel,String lineId,String mode,String callId){
            this.caller=caller==null?"":caller;
            this.lineLabel=lineLabel==null?"":lineLabel;
            this.lineId=lineId==null?"":lineId;
            this.mode=mode==null?"":mode;
            this.callId=callId==null?"":callId;
        }
    }
    private final LinkedHashMap<String,RemoteIncomingMeta> activeRemoteIncoming=new LinkedHashMap<>();
    private final LinkedHashSet<String> handledRemoteIncomingTags=new LinkedHashSet<>();
    private final LinkedHashSet<String> revokedRemoteIncomingTags=new LinkedHashSet<>();
    private final LinkedHashMap<String,JSONObject> lastSnapshotLinesById=new LinkedHashMap<>();
    private final ConcurrentHashMap<String,String> activeRemoteSmsNotifLineByTag=new ConcurrentHashMap<>();
    private volatile String activeAccountId="";
    private volatile String activePrincipalId="";
    private volatile String activeRole=UiLabels.ROLE_OWNER;
    private volatile long activeGrantRevision=0L;
    private volatile long lastSnapshotGrantRevision=-1L;
    interface NotificationSink{
        void onRemoteIncomingNotified(String tag,String lineId,boolean canAnswer);
        void onMissedCallNotified(String tag,String lineId);
        void onRemoteSmsNotified(String tag,String lineId,String sender,String body,String otp);
        void onNotificationCancelled(String tag);
    }
    private volatile NotificationSink notificationSinkForTest;
    void setNotificationSinkForTest(NotificationSink sink){this.notificationSinkForTest=sink;}
    private String lastLocalIncomingNotifTag="";
    private String lastLocalFaultKey="";
    private static final class ReaderScan {final ReaderHub hub;final Link link;final long epoch;ReaderScan(ReaderHub hub,Link link,long epoch){this.hub=hub;this.link=link;this.epoch=epoch;}}
    private final java.util.concurrent.atomic.AtomicReference<ReaderScan> scanOwner=new java.util.concurrent.atomic.AtomicReference<>();
    private final AtomicBoolean readerRecoveryEvent=new AtomicBoolean();
    private static final long[] USB_SYNC_RETRY_DELAYS_MS={300L,1000L,2500L,5000L};
    private final AtomicBoolean usbAccessCheckPending=new AtomicBoolean();
    private final AtomicBoolean initialUsbSyncCompleted=new AtomicBoolean();
    private final AtomicBoolean usbSyncRetryPending=new AtomicBoolean();
    private final AtomicInteger usbSyncInFlight=new AtomicInteger();
    private final AtomicInteger usbSyncRetryCount=new AtomicInteger();
    private final java.util.concurrent.atomic.AtomicLong usbSyncEpoch=new java.util.concurrent.atomic.AtomicLong();
    private volatile ScheduledFuture<?> usbSyncRetryTask;
    static final class AttachedCcidInfo{
        final String readerKey,label;
        final boolean permitted;
        final UsbDevice device;
        AttachedCcidInfo(String readerKey,String label,boolean permitted,UsbDevice device){
            this.readerKey=readerKey==null?"":readerKey;
            this.label=label==null?"":label;
            this.permitted=permitted;
            this.device=device;
        }
    }
    interface UsbInventoryHost{
        List<AttachedCcidInfo> listAttachedCcidDevices()throws RuntimeException;
    }
    private volatile UsbInventoryHost usbInventoryHost=()->{
        if(getBaseContext()==null)return Collections.emptyList();
        UsbManager usb=getSystemService(UsbManager.class);
        if(usb==null)return Collections.emptyList();
        List<UsbDevice> ccidDevices=new ArrayList<>();
        for(UsbDevice dev:usb.getDeviceList().values()){
            if(ReaderUsbAccess.isCcidDevice(dev))ccidDevices.add(dev);
        }
        List<AttachedCcidInfo> out=new ArrayList<>(ccidDevices.size());
        for(UsbDevice dev:ccidDevices){
            String key=UsbPreferences.resolveRuntimeReaderKey(usb,dev,ccidDevices);
            String label=UsbPreferences.buildLabel(usb,dev);
            boolean permitted=usb.hasPermission(dev);
            out.add(new AttachedCcidInfo(key,label,permitted,dev));
        }
        return out;
    };
    void setUsbInventoryHostForTest(UsbInventoryHost host){
        if(host!=null){
            this.usbInventoryHost=host;
            this.initialUsbSyncCompleted.set(false);
            this.usbSyncRetryPending.set(false);
            this.usbSyncRetryCount.set(0);
        }
    }
    private ReaderUsbAccess usbAccess;
    private UsbPreferences usbPreferences;
    private LocalEsimNotificationStore notificationStore;
    private volatile UnreadAttentionStore unreadStore;
    private volatile LocalNotificationStore localNotificationStore;
    private volatile LocalNotificationDispatcher localNotificationDispatcher;
    private volatile KeepAliveStateStore keepAliveStateStore;
    private volatile ProcessExitMonitor.AbnormalKill lastAbnormalKill;
    private volatile long latestPowerKillerTsMs=0L;
    private volatile boolean screenInteractive=true;
    private final Object fgNotifLock=new Object();
    private long lastAvailabilityNotifSentMs=-FG_NOTIF_COALESCE_MIN_INTERVAL_MS;
    private int lastAvailabilityBadgeNumber=0;
    private ScheduledFuture<?> deferredAvailabilityNotifTask;
    private final Object netDebounceLock=new Object();
    private final NetworkChangeTracker networkChangeTracker=new NetworkChangeTracker();
    private ScheduledFuture<?> pendingNetworkDebounceTask;
    private ScheduledFuture<?> pendingStaggerAgentTask;
    private volatile java.util.function.LongSupplier elapsedClockForTest;

    static final class NetworkChangeTracker{
        private boolean initialized;
        private boolean lost;
        private String activeNetworkKey="";
        private String activeLinkFingerprint="";

        synchronized boolean onAvailable(String networkKey){
            String key=networkKey==null?"":networkKey.trim();
            if(!initialized){
                initialized=true;
                lost=false;
                activeNetworkKey=key;
                activeLinkFingerprint="";
                return false;
            }
            boolean changed=lost||!key.equals(activeNetworkKey);
            lost=false;
            if(changed){
                activeNetworkKey=key;
                activeLinkFingerprint="";
            }
            return changed;
        }

        synchronized boolean onLinkPropertiesChanged(String networkKey,String linkFingerprint){
            String key=networkKey==null?"":networkKey.trim();
            String fp=linkFingerprint==null?"":linkFingerprint.trim();
            if(!initialized){
                initialized=true;
                lost=false;
                activeNetworkKey=key;
                activeLinkFingerprint=fp;
                return false;
            }
            if(!key.equals(activeNetworkKey)){
                lost=false;
                activeNetworkKey=key;
                activeLinkFingerprint=fp;
                return true;
            }
            if(activeLinkFingerprint.isEmpty()){
                activeLinkFingerprint=fp;
                return false;
            }
            if(fp.equals(activeLinkFingerprint)){
                return false;
            }
            activeLinkFingerprint=fp;
            return true;
        }

        synchronized boolean onLost(String networkKey){
            String key=networkKey==null?"":networkKey.trim();
            if(!initialized)return false;
            if(!activeNetworkKey.isEmpty()&&!key.isEmpty()&&!key.equals(activeNetworkKey)){
                return false;
            }
            if(lost)return false;
            lost=true;
            activeNetworkKey="";
            activeLinkFingerprint="";
            return true;
        }
    }

    private static String linkPropertiesFingerprint(LinkProperties lp){
        if(lp==null)return "";
        StringBuilder sb=new StringBuilder();
        String iface=lp.getInterfaceName();
        if(iface!=null)sb.append(iface);
        List<String> addrs=new ArrayList<>();
        for(LinkAddress la:lp.getLinkAddresses()){
            if(la!=null&&la.getAddress()!=null)addrs.add(la.getAddress().getHostAddress());
        }
        Collections.sort(addrs);
        for(String a:addrs)sb.append('|').append(a);
        return sb.toString();
    }
    private volatile UsbReaderArbiter arbiter;
    private volatile com.lovitus.mddagent.local.InternalSlotEsimPort internalSlotEsimPort;
    private volatile boolean rootInternalEsimEnabled;
    private volatile LocalEsimController localEsim;
    private volatile LocalVowifiController localVowifi;
    private final DeviceCallArbiter deviceCallArbiter=new DeviceCallArbiter();
    private final com.lovitus.mddagent.local.DeviceVoiceCallArbiter audioHalArbiter=new com.lovitus.mddagent.local.DeviceVoiceCallArbiter();
    private volatile com.lovitus.mddagent.local.PhoneLinkCompanionController phoneLinkCompanion;
    private volatile com.lovitus.mddagent.local.CompatibilityPreferences compatibilityPreferences;
    private final com.lovitus.mddagent.local.RootCompatManager rootCompatManager=new com.lovitus.mddagent.local.RootCompatManager();
    private final ExecutorService tinymixIO=Executors.newSingleThreadExecutor(r->new Thread(r,"mdd-tinymix-serial"));
    private final AtomicBoolean tinymixDesiredOn=new AtomicBoolean(false);
    private final java.util.concurrent.atomic.AtomicLong tinymixDesiredEpoch=new java.util.concurrent.atomic.AtomicLong(0L);
    private final AtomicBoolean audioPolicyBindInProgress=new AtomicBoolean(false);
    private final AtomicBoolean rootAppOpsAutoSyncInFlight=new AtomicBoolean(false);
    private volatile long lastRootAppOpsAutoSyncMs=0L;
    private static final long PHONELINK_REBIND_FAST_MS=5_000L;
    private static final long PHONELINK_REBIND_IDLE_MS=15_000L;
    private volatile long phoneLinkRebindFastMs=PHONELINK_REBIND_FAST_MS;
    private volatile long phoneLinkRebindIdleMs=PHONELINK_REBIND_IDLE_MS;
    private final Object phoneLinkRebindLock=new Object();
    private final AtomicBoolean phoneLinkProbeInFlight=new AtomicBoolean(false);
    private volatile ScheduledFuture<?> phoneLinkRebindTask;
    private volatile long phoneLinkRebindScheduledDelayMs=0L;
    private volatile HeadlessNetworkAudioBridge activePhoneLinkHeadlessBridge;
    private final Object phoneLinkMediaClaimLock=new Object();
    private final Map<String,Integer> inFlightPhoneLinkPrepares=new HashMap<>();
    private volatile String activePhoneLinkCallId="";
    private volatile String activePhoneLinkMediaSessionId="";
    private volatile String activePhoneLinkCardId="";
    private final long serviceCreatedWallMs=System.currentTimeMillis();
    private final Set<String> phoneLinkCallIds=ConcurrentHashMap.newKeySet();
    private final ConcurrentHashMap<String,String> phoneLinkCardByCallId=new ConcurrentHashMap<>();
    private final HostedVoiceSessionManager hostedVoice=new HostedVoiceSessionManager();
    private final ConcurrentHashMap<String,JSONObject> pendingHostedVoiceEvents=new ConcurrentHashMap<>();
    private final AtomicBoolean hostedWatchdogInFlight=new AtomicBoolean(false);
    private volatile ScheduledFuture<?> hostedVoiceWatchdogTask;
    private volatile long hostedVoiceWatchdogIntervalMs=1_000L;
    private volatile String remoteCallReservationToken="";
    private final ConcurrentHashMap<Integer,String> deviceIdToReaderKey=new ConcurrentHashMap<>();
    private final ConcurrentHashMap<String,UsbDevice> readerKeyToDevice=new ConcurrentHashMap<>();
    private final ExecutorService usbArbiterIO=Executors.newSingleThreadExecutor();
    private volatile long agentEpoch;
    private volatile long readerEpoch;
    private final java.util.concurrent.atomic.AtomicLong hostedPublicationRevision=new java.util.concurrent.atomic.AtomicLong(0L);
    private final Object hostedStateLock=new Object();
    private String lastHostedReportSignature="";
    private String lastHostedReportJson="";
    private long lastHostedReportRevision=0L;
    private boolean hostedPublishedOnCurrentLink=false;
    private volatile HostedTelephonyWire.HostedLineAckStatus hostedLineAck;
    private final ConcurrentHashMap<String,Long> hostedEventLastSentMs=new ConcurrentHashMap<>();
    private final Set<String> hostedEventPermanentRejects=ConcurrentHashMap.newKeySet();
    private volatile ScheduledFuture<?> hostedRefreshTask;
    private volatile long hostedRefreshIntervalMs=HostedTelephonyWire.REFRESH_INTERVAL_MS;
    private volatile long lastHostedReportSentNanos=0L;
    private final String process=Json.id();
    private ConnectivityManager connectivity;private ConnectivityManager.NetworkCallback networkCallback;
    private ConfigStore store;private volatile JSONObject config;private volatile GatewayApi api;private volatile Link observer,agent;private volatile ReaderHub hub;
    private volatile boolean destroyed,available,sharing,publishLocalLines,online;volatile boolean agentLinkOnline,readerLinkOnline;private boolean foreground;private boolean localKeepaliveStarted;
    private int activeForegroundType=-1;
    private boolean activeForegroundMic;
    private String lastAvailabilityNotifSig="";
    volatile JSONObject snapshot=Json.obj("lines",new JSONArray(),"messages",new JSONArray(),"cellular_calls",new JSONArray());
    private JSONArray catalogNumbers=new JSONArray();
    private GatewayApi numbersRequest;
    private long numbersAttempt;
    volatile UiText connection=UiText.of(R.string.paused),readerStatus=UiText.of(R.string.sharing_off),notice=UiText.EMPTY;volatile RemoteCall call;
    volatile UiText readerConnection=UiText.of(R.string.reader_link_pending);
    private final AtomicBoolean smsPending=new AtomicBoolean(),enrollmentPending=new AtomicBoolean();
    private final AtomicBoolean loginPending=new AtomicBoolean();
    private final Retry loginRetry=new Retry();
    private ScheduledFuture<?> loginTimer;
    private volatile boolean sessionRenewalRetryPending;
    private final Set<String> messageChecks=ConcurrentHashMap.newKeySet();
    private GatewayApi messageEventsOwner;
    private String messageEventsKey="";
    private ScheduledFuture<?> healthTask;
    private volatile long configurationEpoch;
    private boolean storageResetting;
    private volatile long sharingIntentEpoch;
    private volatile long publishIntentEpoch;
    private volatile boolean intentSaving;
    private volatile boolean configurationLoaded;
    private final BroadcastReceiver usbReceiver=new BroadcastReceiver(){public void onReceive(Context c,Intent i){
        if((getPackageName()+".USB_PERMISSION").equals(i.getAction())){
            if(usbAccess!=null&&usbAccess.result(i)){syncAttachedUsbWithArbiter(false);refreshReaders();}
            // A denial or duplicate response must not rearm the USB reset budget.
            changed();return;
        }
        if(!UsbManager.ACTION_USB_DEVICE_ATTACHED.equals(i.getAction())&&!UsbManager.ACTION_USB_DEVICE_DETACHED.equals(i.getAction()))return;
        final android.os.Parcelable extra;
        try{extra=i.getParcelableExtra(UsbManager.EXTRA_DEVICE);}catch(RuntimeException malformed){return;}
        if(!(extra instanceof UsbDevice))return;
        UsbDevice device=(UsbDevice)extra;
        if(UsbManager.ACTION_USB_DEVICE_DETACHED.equals(i.getAction())){
            if(usbAccess!=null)usbAccess.detached(ReaderUsbAccess.key(device));
            String detachedKey=deviceIdToReaderKey.remove(device.getDeviceId());
            if(detachedKey!=null){
                readerKeyToDevice.remove(detachedKey);
                UsbReaderArbiter currentArbiter=arbiter;
                if(currentArbiter!=null)usbArbiterIO.execute(()->currentArbiter.onDetached(detachedKey));
            }
        }else if(UsbManager.ACTION_USB_DEVICE_ATTACHED.equals(i.getAction())&&ReaderUsbAccess.isCcidDevice(device)){
            UsbManager usb=getSystemService(UsbManager.class);
            boolean granted=usb!=null&&usb.hasPermission(device);
            syncAttachedUsbWithArbiter(false);
            if(!granted&&usbAccess!=null&&call==null&&!smsPending.get()){
                usbAccess.reconcile(true,ReaderUsbAccess.key(device));
            }
        }
        readerEnvironmentChanged();changed();
    }};
    private final BroadcastReceiver readerWakeReceiver=new BroadcastReceiver(){public void onReceive(Context c,Intent i){
        String act=i==null?"":i.getAction();
        if(Intent.ACTION_SCREEN_OFF.equals(act)){
            screenInteractive=false;
            rescheduleHealthIfRunning();
            return;
        }
        if(Intent.ACTION_SCREEN_ON.equals(act)||Intent.ACTION_USER_PRESENT.equals(act)){
            screenInteractive=true;
            rescheduleHealthIfRunning();
            readerEnvironmentChanged();
            nudgeRecoveryAfterWakeOrNetwork();
            return;
        }
        PowerManager pm=getSystemService(PowerManager.class);
        if(!PowerManager.ACTION_DEVICE_IDLE_MODE_CHANGED.equals(act)||(pm!=null&&!pm.isDeviceIdleMode())){
            readerEnvironmentChanged();
            nudgeRecoveryAfterWakeOrNetwork();
        }
    }};
    public IBinder onBind(Intent intent){return new LocalBinder();}
    @Override public void onCreate(){super.onCreate();activeInstance=this;store=new ConfigStore(this);config=new JSONObject();usbAccess=ReaderUsbAccess.android(this);
        PowerManager initPm=getSystemService(PowerManager.class);
        screenInteractive=initPm==null||initPm.isInteractive();
        initLocalAndArbiterServices();
        ConfigStore.intent(()->{try{JSONObject saved=store.load();main.post(()->{if(destroyed||configurationEpoch!=0)return;config=saved;sharing=saved.optBoolean("share",false);publishLocalLines=saved.optBoolean("publish_local_lines",false);rootInternalEsimEnabled=saved.optBoolean("root_internal_esim_enabled",false);com.lovitus.mddagent.local.InternalSlotEsimPort esimPort=internalSlotEsimPort;if(esimPort!=null)esimPort.setRootInternalEsimEnabled(rootInternalEsimEnabled);syncPrincipalFromConfig(saved);boolean plVoice=!isMemberRole()&&saved.optBoolean("single_sim_dedicated_voice_enabled",false);com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;if(plc!=null)plc.setSingleSimDedicatedVoiceEnabled(plVoice);readerStatus=UiText.of(sharing?R.string.sharing_paused:R.string.sharing_off);changed();});}catch(Exception failure){main.post(()->{if(destroyed||configurationEpoch!=0)return;notice=UiText.of(R.string.settings_unavailable);changed();});}});
        NotificationManager n=getSystemService(NotificationManager.class);
        n.createNotificationChannel(new NotificationChannel("availability",getString(R.string.notification_availability),NotificationManager.IMPORTANCE_LOW));
        NotificationChannel calls=new NotificationChannel("incoming",getString(R.string.notification_events),NotificationManager.IMPORTANCE_HIGH);calls.setLockscreenVisibility(Notification.VISIBILITY_PRIVATE);n.createNotificationChannel(calls);
        connectivity=getSystemService(ConnectivityManager.class);
        networkCallback=new ConnectivityManager.NetworkCallback(){
            @Override public void onAvailable(Network n){
                if(networkChangeTracker.onAvailable(n==null?"":n.toString()))networkChanged();
            }
            @Override public void onLost(Network n){
                if(networkChangeTracker.onLost(n==null?"":n.toString()))networkChanged();
            }
            @Override public void onLinkPropertiesChanged(Network n,LinkProperties lp){
                if(networkChangeTracker.onLinkPropertiesChanged(n==null?"":n.toString(),linkPropertiesFingerprint(lp))){
                    networkChanged();
                }else{
                    if(localEsim!=null)localEsim.updateDnsServers();
                }
            }
        };
        connectivity.registerDefaultNetworkCallback(networkCallback);
        IntentFilter permission=new IntentFilter(getPackageName()+".USB_PERMISSION");permission.addDataScheme("mdd-usb-permission");
        IntentFilter attachment=new IntentFilter(UsbManager.ACTION_USB_DEVICE_ATTACHED);attachment.addAction(UsbManager.ACTION_USB_DEVICE_DETACHED);
        for(IntentFilter filter:new IntentFilter[]{permission,attachment}){
            if(Build.VERSION.SDK_INT>=33)registerReceiver(usbReceiver,filter,Context.RECEIVER_NOT_EXPORTED);else registerReceiver(usbReceiver,filter);
        }
        IntentFilter wake=new IntentFilter(Intent.ACTION_SCREEN_ON);wake.addAction(Intent.ACTION_SCREEN_OFF);wake.addAction(Intent.ACTION_USER_PRESENT);wake.addAction(PowerManager.ACTION_DEVICE_IDLE_MODE_CHANGED);
        if(Build.VERSION.SDK_INT>=33)registerReceiver(readerWakeReceiver,wake,Context.RECEIVER_NOT_EXPORTED);else registerReceiver(readerWakeReceiver,wake);
        syncAttachedUsbWithArbiter(false);
    }
    @Override public void onTaskRemoved(Intent rootIntent){
        super.onTaskRemoved(rootIntent);
        if(destroyed||getBaseContext()==null)return;
        if(shouldKeepAliveJobActive()){
            KeepAliveJobService.scheduleQuickRecovery(this,KeepAliveJobService.QUICK_RECOVERY_DELAY_MS);
        }
    }
    @Override public int onStartCommand(Intent intent,int flags,int id){
        String action=intent==null?null:intent.getAction();
        boolean mayBeForegroundStart=intent==null||START.equals(action)||RESTORE.equals(action)||ACTION_LOCAL_VOWIFI_KEEPALIVE.equals(action);
        boolean micActive=activeForegroundMic||(call!=null&&call.busy())||(localVowifi!=null&&localVowifi.hasLocalUserActiveCall());
        if(storageResetting){
            if(mayBeForegroundStart){
                promoteInternal(false,true);
                if(foreground){
                    if(getBaseContext()!=null)stopForeground(STOP_FOREGROUND_REMOVE);
                    clearForegroundState();
                }
                if(getBaseContext()!=null)stopSelf();
            }
            return START_NOT_STICKY;
        }
        if(PAUSE.equals(action)){pause();return START_NOT_STICKY;}
        if(ACTION_HANGUP.equals(action)){
            if(call!=null){call.hangup();}
            else if(localVowifi!=null&&localVowifi.hasActiveCall()){
                final LocalVowifiController lv=localVowifi;
                io.execute(()->{try{lv.hangup();}catch(Exception ignored){}});
            }
            changed();
            return available?START_STICKY:START_NOT_STICKY;
        }
        if(ACTION_TOGGLE_MUTE.equals(action)){
            if(call!=null&&call.hasLiveAudio()){call.toggleMute();}
            else if(localVowifi!=null){localVowifi.toggleMute();}
            changed();
            return available?START_STICKY:START_NOT_STICKY;
        }
        if(ACTION_DECLINE_INCOMING.equals(action)){
            handleDeclineAction(
                intent.getStringExtra("notif_tag"),
                intent.getStringExtra("local_call_id"),
                intent.getStringExtra("remote_line_json"),
                intent.getStringExtra("remote_mode"),
                intent.getStringExtra("remote_incoming_json")
            );
            return available?START_STICKY:START_NOT_STICKY;
        }
        if(ACTION_LOCAL_VOWIFI_KEEPALIVE.equals(action)){
            LocalVowifiController lv=localVowifi;
            if(lv!=null&&shouldKeepLocalVowifiAlive(lv.state())){
                localKeepaliveStarted=true;
                promoteInternal(micActive,true);
                syncKeepAliveJobSchedule();
                return START_STICKY;
            }
            localKeepaliveStarted=false;
            // Always invoke Service.startForeground() for this start command before stopping
            // or returning so Android 8-16 never throws ForegroundServiceDidNotStartInTimeException.
            promoteInternal(micActive,true);
            if(!available){
                if(foreground){
                    if(getBaseContext()!=null)stopForeground(STOP_FOREGROUND_REMOVE);
                    clearForegroundState();
                }
                if(getBaseContext()!=null)stopSelf();
            }
            return available?START_STICKY:START_NOT_STICKY;
        }
        if(ACTION_LOCAL_VOWIFI_STOP.equals(action)){
            final LocalVowifiController lv=localVowifi;
            if(lv!=null)io.execute(lv::unregister);
            return available?START_STICKY:START_NOT_STICKY;
        }
        if(intent==null||START.equals(action)||RESTORE.equals(action)){
            // Always invoke Service.startForeground() on EVERY startForegroundService() entry
            // (including re-entrant BootReceiver MY_PACKAGE_REPLACED or busy-call starts) even
            // when already foreground; steady-state updates still deduplicate via promote(false).
            promoteInternal(micActive,true);
            try{
                if(call!=null&&call.busy())return START_STICKY;
                invalidateCall();
                // A bound Service may have been recreated while local reset was committing.
                // Explicit availability admission reads from the current storage owner.
                store=new ConfigStore(this);
                final long expected=++configurationEpoch;final boolean explicit=intent!=null&&START.equals(intent.getAction());available=true;intentSaving=true;notice=UiText.EMPTY;
                ConfigStore.intent(()->{try{JSONObject loaded=explicit?store.update(current->current.put("available",true)):store.load();main.post(()->{
                    if(destroyed||expected!=configurationEpoch)return;
                    configurationLoaded=true;intentSaving=false;config=loaded;sharing=loaded.optBoolean("share",false);publishLocalLines=loaded.optBoolean("publish_local_lines",false);rootInternalEsimEnabled=loaded.optBoolean("root_internal_esim_enabled",false);com.lovitus.mddagent.local.InternalSlotEsimPort esimPortLoaded=internalSlotEsimPort;if(esimPortLoaded!=null)esimPortLoaded.setRootInternalEsimEnabled(rootInternalEsimEnabled);syncPrincipalFromConfig(loaded);
                    boolean plVoice=!isMemberRole()&&loaded.optBoolean("single_sim_dedicated_voice_enabled",false);
                    com.lovitus.mddagent.local.PhoneLinkCompanionController plcLoaded=phoneLinkCompanion;
                    if(plcLoaded!=null)plcLoaded.setSingleSimDedicatedVoiceEnabled(plVoice);
                    if(!loaded.optBoolean("available")){
                        available=false;connection=UiText.of(R.string.paused);readerStatus=UiText.of(sharing?R.string.sharing_paused:R.string.sharing_off);
                        retainLocalKeepaliveOrStopSelf();
                        changed();return;
                    }
                    try{configure();startHealth();syncKeepAliveJobSchedule();}
                    catch(Exception e){connection=UiText.of(R.string.settings_unavailable);changed();}
                });}catch(Exception e){main.post(()->{if(destroyed||expected!=configurationEpoch)return;intentSaving=false;available=false;connection=UiText.of(R.string.settings_unavailable);retainLocalKeepaliveOrStopSelf();changed();});}});
            }catch(Exception failure){intentSaving=false;connection=UiText.of(R.string.availability_failed);available=false;retainLocalKeepaliveOrStopSelf();changed();}
        }
        return (available||localKeepaliveStarted)?START_STICKY:START_NOT_STICKY;
    }
    static long computeHealthIntervalMs(boolean screenInteractive,boolean hasActiveCall){
        return (screenInteractive||hasActiveCall)?HEALTH_INTERVAL_ACTIVE_MS:HEALTH_INTERVAL_SCREEN_OFF_MS;
    }
    static boolean shouldSkipHealthReaderScan(boolean screenInteractive,boolean hasActiveCall,boolean usbRecoveryPending){
        return !screenInteractive&&!hasActiveCall&&!usbRecoveryPending;
    }
    static long computeNetworkDebounceMs(boolean screenInteractive,boolean hasActiveCall){
        if(hasActiveCall)return NETWORK_DEBOUNCE_CALL_MS;
        return screenInteractive?NETWORK_DEBOUNCE_SCREEN_ON_MS:NETWORK_DEBOUNCE_SCREEN_OFF_MS;
    }
    static long computeAgentReconnectStaggerMs(boolean screenInteractive,boolean hasActiveCall){
        if(hasActiveCall)return 0L;
        return screenInteractive?NETWORK_STAGGER_AGENT_SCREEN_ON_MS:NETWORK_STAGGER_AGENT_SCREEN_OFF_MS;
    }
    static long computeLocalVowifiStaggerMs(boolean screenInteractive,boolean hasActiveCall){
        if(hasActiveCall)return 0L;
        return screenInteractive?NETWORK_STAGGER_VOWIFI_SCREEN_ON_MS:NETWORK_STAGGER_VOWIFI_SCREEN_OFF_MS;
    }
    static boolean shouldThrottleForegroundNotify(boolean screenInteractive,boolean urgent,long nowMs,long lastSentMs,long minIntervalMs){
        if(screenInteractive||urgent)return false;
        return (nowMs-lastSentMs)<minIntervalMs;
    }
    boolean hasAnyActiveCall(){
        return call!=null||(localVowifi!=null&&localVowifi.hasActiveCall());
    }
    void setScreenInteractiveForTest(boolean interactive){this.screenInteractive=interactive;}
    void setElapsedClockForTest(java.util.function.LongSupplier clock){this.elapsedClockForTest=clock;}
    private long nowElapsedMs(){
        java.util.function.LongSupplier custom=elapsedClockForTest;
        if(custom!=null)return custom.getAsLong();
        try{return android.os.SystemClock.elapsedRealtime();}catch(Throwable ignored){return System.currentTimeMillis();}
    }
    private boolean shouldKeepAliveJobActive(){
        if(available)return true;
        LocalVowifiController lv=localVowifi;
        return lv!=null&&lv.state()!=null&&lv.state().desiredRegistered;
    }
    private void syncKeepAliveJobSchedule(){
        if(destroyed||getBaseContext()==null)return;
        KeepAliveJobService.syncSchedule(this,shouldKeepAliveJobActive());
    }
    private void startHealth(){
        scheduleNextHealthTick(1_000L);
    }
    private void rescheduleHealthIfRunning(){
        if(!available||destroyed||healthTask==null)return;
        scheduleNextHealthTick(computeHealthIntervalMs(screenInteractive,hasAnyActiveCall()));
    }
    private void scheduleNextHealthTick(long delayMs){
        ScheduledFuture<?> prev=healthTask;
        if(prev!=null)prev.cancel(false);
        if(!available||destroyed)return;
        try{
            healthTask=loop.schedule(()->{
                if(!available||destroyed)return;
                if(observer!=null)observer.checkFreshness();
                if(sharing){
                    publishReaderHealth();
                    if(!shouldSkipHealthReaderScan(screenInteractive,hasAnyActiveCall(),readerRecoveryEvent.get())){
                        refreshReaders();
                    }
                }else if(publishLocalLines){
                    publishHostedOnlyHealth();
                }
                scheduleNextHealthTick(computeHealthIntervalMs(screenInteractive,hasAnyActiveCall()));
            },Math.max(250L,delayMs),TimeUnit.MILLISECONDS);
        }catch(RejectedExecutionException ignored){}
    }
    void prepareLogin(){
        if(accountBusy())throw new IllegalStateException(getString(R.string.account_busy));
        invalidateCall();
        configurationEpoch++;closeLinks();if(api!=null){api.close();api=null;}
        if(healthTask!=null)healthTask.cancel(false);
        cancelAllTrackedRemoteNotifications();
        resetRemoteIncomingTracking();
        lastSnapshotGrantRevision=-1L;lastSnapshotLinesById.clear();activeRemoteSmsNotifLineByTag.clear();seenMessages=false;
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId="";
        snapshot=Json.obj("lines",new JSONArray(),"messages",new JSONArray(),"incoming_lines",new JSONArray(),"cellular_calls",new JSONArray());notice=UiText.EMPTY;
        connection=UiText.of(R.string.signin_original);changed();
    }
    private void syncPrincipalFromConfig(JSONObject cfg){
        if(cfg==null)return;
        activeAccountId=cfg.optString("account_id","default").trim();
        activePrincipalId=cfg.optString("principal_id").trim();
        activeRole=UiLabels.normalizeRole(cfg.optString("role"),activePrincipalId);
        activeGrantRevision=cfg.optLong("grant_revision",0L);
        if(isMemberRole()){
            sharing=false;
            publishLocalLines=false;
        }
    }
    public String currentAccountId(){
        String v=activeAccountId;
        if(!v.isEmpty())return v;
        JSONObject c=config;
        return c==null?"default":c.optString("account_id","default").trim();
    }
    public String currentPrincipalId(){
        String v=activePrincipalId;
        if(!v.isEmpty())return v;
        JSONObject c=config;
        return c==null?"":c.optString("principal_id").trim();
    }
    public String currentRole(){
        JSONObject c=config;
        String cfgPid=c==null?"":c.optString("principal_id").trim();
        String cfgRole=c==null?"":c.optString("role").trim();
        if(!cfgRole.isEmpty()||!cfgPid.isEmpty()){
            String normalizedCfg=UiLabels.normalizeRole(cfgRole,cfgPid);
            if(UiLabels.isMemberRole(normalizedCfg))return normalizedCfg;
        }
        String r=activeRole;
        if(r!=null&&!r.isEmpty())return UiLabels.normalizeRole(r,activePrincipalId);
        return UiLabels.normalizeRole(cfgRole,cfgPid);
    }
    public long currentGrantRevision(){
        long rev=activeGrantRevision;
        if(rev>0L)return rev;
        JSONObject c=config;
        return c==null?0L:c.optLong("grant_revision",0L);
    }
    public boolean isMemberRole(){return UiLabels.isMemberRole(currentRole());}
    public boolean isOwnerRole(){return !isMemberRole();}
    public JSONObject snapshotLine(String lineId){
        if(lineId==null||lineId.isEmpty())return null;
        JSONArray current=Json.array(snapshot,"lines");
        for(int i=0;i<current.length();i++){
            JSONObject line=current.optJSONObject(i);
            if(line!=null&&lineId.equals(line.optString("id")))return line;
        }
        return null;
    }
    private void configure()throws Exception{
        synchronized(netDebounceLock){
            if(pendingNetworkDebounceTask!=null){pendingNetworkDebounceTask.cancel(false);pendingNetworkDebounceTask=null;}
            if(pendingStaggerAgentTask!=null){pendingStaggerAgentTask.cancel(false);pendingStaggerAgentTask=null;}
        }
        closeLinks();resetRemoteIncomingTracking();
        lastSnapshotGrantRevision=-1L;lastSnapshotLinesById.clear();activeRemoteSmsNotifLineByTag.clear();seenMessages=false;
        snapshot=Json.obj("lines",new JSONArray(),"messages",new JSONArray(),"cellular_calls",new JSONArray());if(api!=null){api.close();api=null;}
        catalogNumbers=new JSONArray();numbersRequest=null;numbersAttempt=0;
        call=null;
        syncPrincipalFromConfig(config);
        if(config.optString("token").isEmpty()){connection=UiText.of(R.string.login_required);changed();return;}
        api=new GatewayApi(new Endpoint(config.getString("server"),config.optString("pin")),config.getString("token"),config.getString("csrf"));
        api.seedPrincipal(activeAccountId,activePrincipalId,config.optString("username"),activeRole,activeGrantRevision);
        final GatewayApi connectionOwner=api;
        observer=new Link(api,loop,"/v1/mobile/ws","","",process,new Link.Events(){
            public void authenticationRequired(){main.post(()->renewSession(connectionOwner));}
            public void state(int label,boolean yes){if(api!=connectionOwner)return;boolean recovered=yes&&!online;connection=UiText.of(label);online=yes;if(recovered){main.post(()->{if(api!=connectionOwner)return;requestMessageSync(false);if(!isMemberRole())refreshLineNumbers(true);if(sharing&&isOwnerRole())syncAttachedUsbWithArbiter(false);});RemoteCall c=call;if(c!=null&&!c.hasLiveAudio())c.reconcile();}changed();}
            public void message(JSONObject message){
                if(publishLocalLines&&agentLinkOnline){
                    long elapsedMs=(System.nanoTime()-lastHostedReportSentNanos)/1_000_000L;
                    if(lastHostedReportSentNanos==0L||elapsedMs>=hostedRefreshIntervalMs){
                        try{loop.execute(()->publishHostedLineReport(true));}catch(RejectedExecutionException ignored){}
                    }
                }
                if(message.optString("type").equals("mobile.snapshot"))main.post(()->{
                if(api!=connectionOwner)return;
                applyMobileSnapshot(connectionOwner,Json.object(message,"data"));
            });}
        });observer.connect();
        boolean hasCred=hasAgentCredential();
        if(sharing&&!hasCred){sharing=false;readerStatus=UiText.of(isMemberRole()?R.string.sharing_off:R.string.enroll_readers);}
        if(publishLocalLines&&!hasCred){publishLocalLines=false;}
        if((sharing||publishLocalLines)&&hasCred)reconcileAgentLinks(true);
        changed();
    }
    void applyMobileSnapshot(GatewayApi connectionOwner,JSONObject rawData){
        if(rawData==null)rawData=new JSONObject();
        String snapRole=rawData.optString("role").trim();
        String snapPid=rawData.optString("principal_id").trim();
        long snapGrantRev=rawData.optLong("grant_revision",0L);
        String prevPid=activePrincipalId;
        boolean principalChanged=!snapPid.isEmpty()&&!prevPid.isEmpty()&&!snapPid.equals(prevPid);
        if(!snapPid.isEmpty())activePrincipalId=snapPid;
        if(!snapRole.isEmpty()||!snapPid.isEmpty()){
            activeRole=UiLabels.normalizeRole(snapRole,activePrincipalId);
            if(connectionOwner!=null)connectionOwner.role=activeRole;
        }
        if(snapGrantRev>0L){
            activeGrantRevision=snapGrantRev;
            if(connectionOwner!=null)connectionOwner.grantRevision=snapGrantRev;
        }
        if(isMemberRole()&&(sharing||publishLocalLines||agent!=null)){
            sharing=false;publishLocalLines=false;
            com.lovitus.mddagent.local.PhoneLinkCompanionController plcRole=phoneLinkCompanion;
            if(plcRole!=null&&plcRole.isSingleSimDedicatedVoiceEnabled())plcRole.setSingleSimDedicatedVoiceEnabled(false);
            reconcileAgentLinks(false);
        }
        if(principalChanged){
            cancelAllTrackedRemoteNotifications();
            resetRemoteIncomingTracking();
            lastSnapshotLinesById.clear();
            lastSnapshotGrantRevision=-1L;
            synchronized(announced){announced.clear();}
            seenMessages=false;
        }
        JSONObject normalized=normalizeSnapshot(rawData);
        reconcileGrantRevocation(normalized);
        snapshot=normalized;
        if(connectionOwner!=null)observeMessageEvents(connectionOwner,Json.array(snapshot,"messages"),false);
        notifyEvents();
        changed();
        if(!isMemberRole()){
            JSONArray rows=Json.array(snapshot,"lines");
            for(int i=0;i<rows.length();i++){JSONObject row=rows.optJSONObject(i);if(row!=null&&!row.has("number")){refreshLineNumbers(false);break;}}
        }
    }
    private void cancelAllTrackedRemoteNotifications(){
        for(String tag:new ArrayList<>(activeRemoteIncoming.keySet()))cancelNotificationTag(tag);
        for(String tag:new ArrayList<>(activeRemoteSmsNotifLineByTag.keySet()))cancelNotificationTag(tag);
        activeRemoteSmsNotifLineByTag.clear();
    }
    private void reconcileGrantRevocation(JSONObject nextSnap){
        if(nextSnap==null||nextSnap.optBoolean("incomplete",false))return;
        long nextRev=nextSnap.optLong("grant_revision",0L);
        boolean hadBaseline=!lastSnapshotLinesById.isEmpty()||lastSnapshotGrantRevision>=0L;
        LinkedHashMap<String,JSONObject> nextLines=new LinkedHashMap<>();
        JSONArray arr=Json.array(nextSnap,"lines");
        for(int i=0;i<arr.length();i++){
            JSONObject l=arr.optJSONObject(i);
            if(l!=null&&!l.optString("id").isEmpty())nextLines.put(l.optString("id"),l);
        }
        if(hadBaseline){
            HashSet<String> revokedOrNoRingLines=new HashSet<>();
            HashSet<String> revokedOrNoReadSmsLines=new HashSet<>();
            for(Map.Entry<String,JSONObject> prev:lastSnapshotLinesById.entrySet()){
                String lid=prev.getKey();
                JSONObject cur=nextLines.get(lid);
                if(cur==null){
                    revokedOrNoRingLines.add(lid);
                    revokedOrNoReadSmsLines.add(lid);
                }else{
                    if(!UiLabels.canReceiveIncomingRing(cur))revokedOrNoRingLines.add(lid);
                    if(!UiLabels.canReadReceivedSms(cur))revokedOrNoReadSmsLines.add(lid);
                }
            }
            for(Map.Entry<String,JSONObject> curEntry:nextLines.entrySet()){
                String lid=curEntry.getKey();
                JSONObject cur=curEntry.getValue();
                if(!UiLabels.canReceiveIncomingRing(cur))revokedOrNoRingLines.add(lid);
                if(!UiLabels.canReadReceivedSms(cur))revokedOrNoReadSmsLines.add(lid);
            }
            if(!revokedOrNoRingLines.isEmpty()||(nextRev>0L&&lastSnapshotGrantRevision>=0L&&nextRev>lastSnapshotGrantRevision)){
                for(Map.Entry<String,RemoteIncomingMeta> inc:activeRemoteIncoming.entrySet()){
                    String lid=inc.getValue().lineId;
                    JSONObject cur=nextLines.get(lid);
                    if(revokedOrNoRingLines.contains(lid)||cur==null||!UiLabels.canReceiveIncomingRing(cur)){
                        revokedRemoteIncomingTags.add(inc.getKey());
                        cancelNotificationTag(inc.getKey());
                    }
                }
            }
            if(!revokedOrNoReadSmsLines.isEmpty()){
                String scope=remoteAccountScope();
                for(String lid:revokedOrNoReadSmsLines){
                    for(Iterator<Map.Entry<String,String>> it=activeRemoteSmsNotifLineByTag.entrySet().iterator();it.hasNext();){
                        Map.Entry<String,String> e=it.next();
                        if(lid.equals(e.getValue())){
                            cancelNotificationTag(e.getKey());
                            it.remove();
                        }
                    }
                    if(unreadStore!=null&&!scope.isEmpty()){
                        List<String> removed=unreadStore.clearRemoteLine(scope,lid);
                        if(!removed.isEmpty())cancelNotificationTags(removed);
                    }
                }
            }
        }
        lastSnapshotLinesById.clear();
        lastSnapshotLinesById.putAll(nextLines);
        if(nextRev>0L)lastSnapshotGrantRevision=nextRev;
    }
    JSONObject normalizeSnapshot(JSONObject data){
        JSONArray lines=Json.array(data,"lines"),calls=Json.array(data,"cellular_calls");
        JSONArray voiceRoutes=Json.array(data,"voice_routes"),hostedCalls=Json.array(data,"hosted_calls");
        for(int i=0;i<lines.length();i++){
            JSONObject line=lines.optJSONObject(i);if(line==null)continue;
            // Preserve hosted line metadata (flattening nested "hosted" if present) and snapshot number.
            UiLabels.copyHostedLineFields(line,line,false);
            for(int r=0;r<voiceRoutes.length();r++){
                JSONObject vr=voiceRoutes.optJSONObject(r);
                if(vr==null||!line.optString("id").equals(vr.optString("line_id")))continue;
                if(UiLabels.isAgentHostedLine(line)||"agent_hosted".equals(vr.optString("execution_kind"))){
                    UiLabels.copyHostedLineFields(vr,line,true);
                    try{
                        line.put("voice_ready",vr.optBoolean("voice_ready",false));
                        if(vr.optBoolean("quarantined",false))line.put("quarantined",true);
                        else line.remove("quarantined");
                    }catch(JSONException ignored){}
                    break;
                }
            }
            String snapshotNumber=UiLabels.resolveLineNumber(line);
            boolean matchedCatalog=false;
            for(int j=0;j<catalogNumbers.length();j++){
                JSONObject saved=catalogNumbers.optJSONObject(j);
                if(saved!=null&&!saved.optBoolean("deleted")&&line.optString("id").equals(saved.optString("id"))&&line.optString("card_id").equals(saved.optString("card_id"))){
                    matchedCatalog=true;
                    UiLabels.copyHostedLineFields(saved,line,false);
                    String catNumber=UiLabels.resolveLineNumber(saved);
                    String resolved=!catNumber.isEmpty()?catNumber:snapshotNumber;
                    try{line.put("number",resolved);}catch(JSONException ignored){}
                    break;
                }
            }
            if(!matchedCatalog){
                if(!snapshotNumber.isEmpty()){
                    try{line.put("number",snapshotNumber);}catch(JSONException ignored){}
                }else if(!UiLabels.isAgentHostedLine(line)&&!isMemberRole()){
                    line.remove("number");
                }
            }
            for(int j=0;j<calls.length();j++){
                JSONObject event=calls.optJSONObject(j);
                if(event!=null&&event.optBoolean("actionable")&&line.optString("id").equals(event.optString("line_id")))
                    try{line.put("cellular_incoming",event);}catch(JSONException ignored){}
            }
            line.remove("hosted_incoming");
            for(int j=0;j<hostedCalls.length();j++){
                JSONObject event=hostedCalls.optJSONObject(j);
                if(event!=null&&event.optBoolean("actionable")
                        &&!event.optBoolean("answered_elsewhere",false)
                        &&"ringing_in".equals(event.optString("state"))
                        &&line.optString("id").equals(event.optString("line_id"))){
                    try{line.put("hosted_incoming",event);}catch(JSONException ignored){}
                    break;
                }
            }
        }
        return data;
    }
    void refreshLineNumbers(boolean explicit){
        if(isMemberRole())return;
        final GatewayApi owner=api;long now=SystemClock.elapsedRealtime();
        if(owner==null||owner.isMember()||!online()||numbersRequest==owner||!explicit&&numbersAttempt!=0&&now-numbersAttempt<30000)return;
        numbersRequest=owner;numbersAttempt=now;
        io.execute(()->{try{
            JSONArray rows=Json.array(owner.json("GET","/v1/catalog/lines",null),"lines");
            main.post(()->{
                if(api!=owner||numbersRequest!=owner)return;numbersRequest=null;catalogNumbers=rows;
                try{snapshot=normalizeSnapshot(new JSONObject(snapshot.toString()));}catch(JSONException ignored){}
                changed();
            });
        }catch(Exception failure){main.post(()->{if(api==owner&&numbersRequest==owner)numbersRequest=null;});}});
    }

    boolean isHostOnlyCard(String cardId){
        String cleanCard=cardId==null?"":cardId.trim();
        if(cleanCard.isEmpty())return false;
        JSONArray snapLines=Json.array(snapshot,"lines");
        for(int i=0;i<snapLines.length();i++){
            JSONObject l=snapLines.optJSONObject(i);
            if(l!=null&&cleanCard.equals(l.optString("card_id").trim())&&UiLabels.isHostOnlyLine(l))return true;
        }
        if(catalogNumbers!=null){
            for(int i=0;i<catalogNumbers.length();i++){
                JSONObject l=catalogNumbers.optJSONObject(i);
                if(l!=null&&!l.optBoolean("deleted")&&cleanCard.equals(l.optString("card_id").trim())&&UiLabels.isHostOnlyLine(l))return true;
            }
        }
        return false;
    }

    public void mutateRemoteCardLifecycle(String cardId,String action,Runnable onSuccess,java.util.function.Consumer<String> onError){
        if(isMemberRole()){
            String blocked=getBaseContext()!=null?getString(R.string.error_owner_required):"owner_required";
            if(onError!=null)mainDispatcher.post(()->onError.accept(blocked));
            return;
        }
        final GatewayApi owner=api;
        String cleanCard=cardId==null?"":cardId.trim();
        if(isHostOnlyCard(cleanCard)){
            String blocked=getBaseContext()!=null?getString(R.string.host_only_mutation_blocked)
                :"This line is managed exclusively by its hosting Agent (host-only).";
            if(onError!=null)mainDispatcher.post(()->onError.accept(blocked));
            return;
        }
        if(owner==null||!online()||cleanCard.isEmpty()){
            String offlineMsg=getBaseContext()!=null?getString(R.string.directory_offline):"Offline";
            if(onError!=null)mainDispatcher.post(()->onError.accept(offlineMsg));
            return;
        }
        io.execute(()->{
            try{
                owner.json("POST","/v1/resources/cards/"+CallPlan.encode(cleanCard)+"/lifecycle",Json.obj("action",action));
                main.post(()->{
                    if(onSuccess!=null)onSuccess.run();
                    changed();
                });
            }catch(Exception failure){
                String msg=failure.getMessage()==null?getString(R.string.not_available):failure.getMessage();
                if(onError!=null)main.post(()->onError.accept(msg));
            }
        });
    }

    public void loadConfirmedRemovedCards(java.util.function.Consumer<JSONArray> onLoaded,java.util.function.Consumer<String> onError){
        if(isMemberRole()){
            String blocked=getBaseContext()!=null?getString(R.string.error_owner_required):"owner_required";
            if(onError!=null)mainDispatcher.post(()->onError.accept(blocked));
            return;
        }
        final GatewayApi owner=api;
        if(owner==null||!online()){
            if(onError!=null)main.post(()->onError.accept(getString(R.string.directory_offline)));
            return;
        }
        io.execute(()->{
            try{
                JSONObject payload=owner.json("GET","/v1/resources/lifecycle",null);
                JSONArray allCards=Json.array(payload,"cards");
                JSONArray removed=new JSONArray();
                for(int i=0;i<allCards.length();i++){
                    JSONObject item=allCards.optJSONObject(i);
                    if(item!=null&&item.optBoolean("confirmed_removed"))removed.put(item);
                }
                if(onLoaded!=null)main.post(()->onLoaded.accept(removed));
            }catch(Exception failure){
                String msg=failure.getMessage()==null?getString(R.string.not_available):failure.getMessage();
                if(onError!=null)main.post(()->onError.accept(msg));
            }
        });
    }
    static boolean isRetryableRenewFailure(Throwable failure){
        if(!(failure instanceof java.io.IOException)||Link.identityFailure(failure))return false;
        if(failure instanceof GatewayApi.Failure){
            int status=((GatewayApi.Failure)failure).status;
            return status>=500||status==429||status==408;
        }
        return true;
    }
    static String resolveRememberedRenewUsername(JSONObject saved,Endpoint activeEndpoint){
        if(saved==null||activeEndpoint==null)return "";
        LoginProfile login=LoginProfile.read(saved);
        if(!login.remember||login.password==null||login.password.isEmpty())return "";
        final Endpoint savedEndpoint;
        try{savedEndpoint=login.endpoint();}catch(Exception invalid){return "";}
        if(!savedEndpoint.origin.equals(activeEndpoint.origin))return "";
        String profileUser=login.username==null?"":login.username.trim();
        String activeUser=saved.optString("username").trim();
        if(profileUser.isEmpty()||activeUser.isEmpty()||!profileUser.equals(activeUser))return "";
        return profileUser;
    }
    boolean isRecoveryInProgress(){
        if(destroyed)return false;
        LocalVowifiController lv=localVowifi;
        if(lv!=null&&lv.isReconnectPending())return true;
        if(!available)return false;
        if(loginPending.get()||sessionRenewalRetryPending)return true;
        Link o=observer;
        if(o!=null&&((!o.isConnected()&&!o.isTerminal())||o.isStale()))return true;
        Link a=agent;
        return a!=null&&!a.isConnected()&&!a.isTerminal();
    }
    private boolean handleKeepAliveWakeTick(){
        boolean needed=isRecoveryInProgress();
        nudgeRecoveryAfterWakeOrNetwork();
        return needed;
    }
    private void nudgePendingSessionRenewal(){
        mainDispatcher.post(()->{
            if(destroyed||!available)return;
            GatewayApi owner=api;
            if(sessionRenewalRetryPending&&owner!=null&&!loginPending.get()){
                if(loginTimer!=null){loginTimer.cancel(false);loginTimer=null;}
                renewSession(owner);
            }
        });
    }
    void nudgeRecoveryAfterWakeOrNetwork(){
        mainDispatcher.post(()->{
            if(destroyed)return;
            LocalVowifiController lv=localVowifi;
            if(lv!=null)lv.nudgeReconnectIfDue();
            if(!available)return;
            GatewayApi owner=api;
            if(sessionRenewalRetryPending&&owner!=null&&!loginPending.get()){
                if(loginTimer!=null){loginTimer.cancel(false);loginTimer=null;}
                renewSession(owner);
            }else{
                Link o=observer;
                if(o!=null){
                    o.checkFreshness();
                    o.nudgeIfDisconnected();
                }
            }
            Link a=agent;
            if(a!=null){
                a.nudgeIfDisconnected();
                if(sharing)publishReaderHealth();
                else if(publishLocalLines)publishHostedOnlyHealth();
            }
        });
    }
    private void renewSession(GatewayApi owner){
        if(!available||destroyed||api!=owner||owner==null)return;
        if(!loginPending.compareAndSet(false,true))return;
        sessionRenewalRetryPending=false;
        if(loginTimer!=null){loginTimer.cancel(false);loginTimer=null;}
        final long epoch=configurationEpoch;final Link link=observer;
        io.execute(()->{
            GatewayApi candidate=null;
            try{
                JSONObject saved=store.load();LoginProfile login=LoginProfile.read(saved);
                String renewUser=resolveRememberedRenewUsername(saved,owner.endpoint);
                if(renewUser.isEmpty())
                    throw new IllegalStateException("Sign in required");
                candidate=new GatewayApi(owner.endpoint,"","");candidate.login(renewUser,login.password);
                final String token=candidate.token,csrf=candidate.csrf;
                final String scope=candidate.authenticatedScope(),acctName=candidate.authenticatedName();
                final String acctId=candidate.authenticatedAccountId(),pid=candidate.authenticatedPrincipalId();
                final String nextRole=candidate.authenticatedRole();
                final long nextGrantRev=candidate.authenticatedGrantRevision();
                ConfigStore.intent(()->{try{
                    JSONObject updated=store.update(current->{
                        if(destroyed||!available||epoch!=configurationEpoch||api!=owner||observer!=link)throw new IllegalStateException("Connection replaced");
                        if(!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");
                        current.put("token",token).put("csrf",csrf)
                            .put("account_scope",scope).put("account_user",acctName)
                            .put("account_id",acctId).put("principal_id",pid)
                            .put("role",nextRole).put("grant_revision",nextGrantRev);
                        if(UiLabels.isMemberRole(nextRole)){
                            current.remove("agent_token");current.remove("agent_id");current.remove("agent_owner_principal_id");
                            current.put("share",false).put("publish_local_lines",false);
                        }
                    });
                    main.post(()->{try{
                        if(destroyed||!available||epoch!=configurationEpoch||api!=owner||observer!=link)return;
                        String prevPid=activePrincipalId;
                        config=updated;owner.token=token;owner.csrf=csrf;
                        owner.seedPrincipal(acctId,pid,acctName,nextRole,nextGrantRev);
                        syncPrincipalFromConfig(updated);
                        if(!pid.isEmpty()&&!prevPid.isEmpty()&&!pid.equals(prevPid)){
                            cancelAllTrackedRemoteNotifications();
                            resetRemoteIncomingTracking();
                            lastSnapshotLinesById.clear();
                            lastSnapshotGrantRevision=-1L;
                            synchronized(announced){announced.clear();}
                            seenMessages=false;
                        }
                        if(isMemberRole()){reconcileAgentLinks(false);}
                        sessionRenewalRetryPending=false;
                        loginRetry.healthy();link.sessionRenewed();
                    }finally{loginPending.set(false);}});
                }catch(Exception failure){main.post(()->{loginPending.set(false);if(api==owner){connection=UiText.of(R.string.settings_save_failed);changed();}});}});
            }catch(Exception failure){
                boolean retry=isRetryableRenewFailure(failure);
                main.post(()->{
                    loginPending.set(false);if(destroyed||!available||epoch!=configurationEpoch||api!=owner)return;
                    sessionRenewalRetryPending=retry;
                    connection=UiText.of(retry?R.string.link_wait_network:R.string.link_auth_required);changed();
                    if(retry){
                        if(loginTimer!=null)loginTimer.cancel(false);
                        loginTimer=loop.schedule(()->main.post(()->renewSession(owner)),loginRetry.next(),TimeUnit.MILLISECONDS);
                    }
                });
            }finally{if(candidate!=null)candidate.close();}
        });
    }
    private void initLocalAndArbiterServices(){
        if(usbPreferences==null)usbPreferences=new UsbPreferences(this);
        if(notificationStore==null)notificationStore=new LocalEsimNotificationStore(this);
        if(unreadStore==null)unreadStore=new UnreadAttentionStore(this);
        if(localNotificationStore==null)localNotificationStore=new LocalNotificationStore(this);
        if(keepAliveStateStore==null)keepAliveStateStore=new KeepAliveStateStore(this);
        io.execute(()->{
            usbPreferences.preload();
            notificationStore.preload();
            localNotificationStore.preload();
            keepAliveStateStore.preload();
            inspectAbnormalProcessExits();
        });
        UsbReaderArbiter.CoreBridgeClient coreBridge=new UsbReaderArbiter.RealCoreBridgeClient();
        UsbReaderArbiter.UsbTransportFactory factory=(readerKey,reset)->{
            UsbManager usb=getSystemService(UsbManager.class);
            UsbDevice dev=readerKeyToDevice.get(readerKey);
            if(usb==null||dev==null)throw new java.io.IOException("USB reader not attached");
            if(!usb.hasPermission(dev))throw new java.io.IOException("USB permission required");
            UsbCard card=reset?UsbRecovery.reset(usb,dev):new UsbCard(usb,dev,false);
            return new ReaderHub.UsbCardTransportAdapter(readerKey,card);
        };
        UsbReaderArbiter.RemoteOwnerHooks remoteHooks=new UsbReaderArbiter.RemoteOwnerHooks(){
            @Override public void onRemoteReaderAvailable(String readerKey,UsbReaderArbiter.CardTransport transport){
                main.post(()->{if(!destroyed&&available&&sharing)refreshReaders();else changed();});
            }
            @Override public void onWithdrawRemoteReader(String readerKey){
                ReaderHub h=hub;
                if(h!=null){
                    try{
                        Future<?> f=readerIO.submit(()->{
                            h.withdrawByReaderKey(readerKey);
                            main.post(()->{if(!destroyed){lastReaders=h.retainCurrentIdentities(h.topology());publishReaderHealth();changed();}});
                        });
                        f.get(16,TimeUnit.SECONDS);
                    }catch(InterruptedException interrupted){
                        Thread.currentThread().interrupt();
                    }catch(Exception ignored){}
                }else{
                    main.post(AgentService.this::changed);
                }
            }
            @Override public boolean isRemoteBusy(String readerKey){
                ReaderHub h=hub;return h!=null&&h.isBusy();
            }
        };
        UsbReaderArbiter.LocalOwnerHooks localHooks=new UsbReaderArbiter.LocalOwnerHooks(){
            @Override public void onLocalReaderAvailable(String readerKey){
                io.execute(()->{
                    try{
                        LocalVowifiController lv=localVowifi;
                        if(lv!=null){
                            lv.onLocalReaderAvailable(readerKey);
                        }
                    }catch(Exception ignored){}
                    main.post(AgentService.this::changed);
                });
            }
            @Override public void onTeardownLocalReader(String readerKey,boolean forceEndCall){
                LocalEsimController le=localEsim;
                if(le!=null)le.closeRuntimeForReader(readerKey);
                LocalVowifiController lv=localVowifi;
                if(lv!=null)lv.unregisterForReader(readerKey,forceEndCall);
            }
            @Override public boolean isLocalCallActive(String readerKey){
                LocalVowifiController lv=localVowifi;
                return lv!=null&&lv.isCallActiveForReader(readerKey);
            }
        };
        arbiter=new UsbReaderArbiter(factory,remoteHooks,localHooks);
        arbiter.addListener(snap->main.post(this::changed));
        internalSlotEsimPort=new com.lovitus.mddagent.local.InternalSlotEsimPort(this,()->this.phoneLinkCompanion);
        localEsim=new LocalEsimController(this,arbiter,coreBridge,notificationStore,internalSlotEsimPort);
        localVowifi=new LocalVowifiController(this,arbiter,coreBridge,true);
        localVowifi.setDeviceCallArbiter(deviceCallArbiter);
        localVowifi.setHostedVoiceEventListener(hostedVoiceEventListener);
        seedLocalSmsIds(localVowifi.state().smsMessages);
        seedLocalCallIds(localVowifi.state().callHistory);
        localNotificationDispatcher=new LocalNotificationDispatcher(this,localNotificationStore,localVowifi.proxyPool());
        localVowifi.setExternalCallBusyCheck(()->this.call!=null);
        localVowifi.addListener(st->main.post(()->handleLocalVowifiState(st)));
        compatibilityPreferences=new com.lovitus.mddagent.local.CompatibilityPreferences(this);
        attachPhoneLinkCompanion(new com.lovitus.mddagent.local.PhoneLinkCompanionController(
            this,audioHalArbiter,localVowifi.inboundSmsOutbox()));
        cleanupResidualTinymixControlsAsync();
        if(phoneLinkProbeInFlight.compareAndSet(false,true)){
            try{
                io.execute(()->{
                    try{
                        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
                        if(!destroyed&&plc!=null)plc.probeAndBind();
                    }finally{
                        phoneLinkProbeInFlight.set(false);
                        reconcilePhoneLinkRebindSchedule();
                    }
                });
            }catch(RejectedExecutionException ignored){
                phoneLinkProbeInFlight.set(false);
            }
        }
    }

    void setPhoneLinkRebindIntervalsMsForTest(long fastMs,long idleMs){
        this.phoneLinkRebindFastMs=Math.max(10L,fastMs);
        this.phoneLinkRebindIdleMs=Math.max(10L,idleMs);
        reconcilePhoneLinkRebindSchedule();
    }

    private void stopPhoneLinkRebindSchedule(){
        synchronized(phoneLinkRebindLock){
            ScheduledFuture<?> task=phoneLinkRebindTask;
            phoneLinkRebindTask=null;
            phoneLinkRebindScheduledDelayMs=0L;
            if(task!=null)task.cancel(false);
        }
    }

    private void reconcilePhoneLinkRebindSchedule(){
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(destroyed||plc==null){
            stopPhoneLinkRebindSchedule();
            return;
        }
        com.lovitus.mddagent.local.PhoneLinkCompanionController.State st=plc.state();
        final long desiredMs;
        if(st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.BINDER_DEAD
                ||st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.REBOOT_REQUIRED
                ||st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.INSTALLED_NOT_ACTIVATED){
            desiredMs=phoneLinkRebindFastMs;
        }else if(st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.NOT_INSTALLED){
            desiredMs=phoneLinkRebindIdleMs;
        }else{
            desiredMs=0L;
        }
        synchronized(phoneLinkRebindLock){
            if(destroyed||desiredMs<=0L){
                ScheduledFuture<?> task=phoneLinkRebindTask;
                phoneLinkRebindTask=null;
                phoneLinkRebindScheduledDelayMs=0L;
                if(task!=null)task.cancel(false);
                return;
            }
            if(phoneLinkRebindTask!=null&&!phoneLinkRebindTask.isCancelled()&&!phoneLinkRebindTask.isDone()
                    &&phoneLinkRebindScheduledDelayMs==desiredMs){
                return;
            }
            if(phoneLinkRebindTask!=null){
                phoneLinkRebindTask.cancel(false);
                phoneLinkRebindTask=null;
            }
            phoneLinkRebindScheduledDelayMs=desiredMs;
            try{
                phoneLinkRebindTask=loop.scheduleWithFixedDelay(
                    this::runPhoneLinkRebindTick,desiredMs,desiredMs,TimeUnit.MILLISECONDS);
            }catch(RejectedExecutionException ignored){
                phoneLinkRebindScheduledDelayMs=0L;
            }
        }
    }

    private void runPhoneLinkRebindTick(){
        if(destroyed)return;
        final com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(plc==null)return;
        com.lovitus.mddagent.local.PhoneLinkCompanionController.State st=plc.state();
        boolean needsProbe=st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.BINDER_DEAD
            ||st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.REBOOT_REQUIRED
            ||st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.INSTALLED_NOT_ACTIVATED
            ||st==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.NOT_INSTALLED;
        if(!needsProbe){
            reconcilePhoneLinkRebindSchedule();
            return;
        }
        if(!phoneLinkProbeInFlight.compareAndSet(false,true))return;
        try{
            io.execute(()->{
                try{
                    if(!destroyed&&phoneLinkCompanion==plc){
                        plc.probeAndBind();
                    }
                }finally{
                    phoneLinkProbeInFlight.set(false);
                    reconcilePhoneLinkRebindSchedule();
                }
            });
        }catch(RejectedExecutionException ignored){
            phoneLinkProbeInFlight.set(false);
        }
    }

    private void attachPhoneLinkCompanion(com.lovitus.mddagent.local.PhoneLinkCompanionController controller){
        com.lovitus.mddagent.local.PhoneLinkCompanionController prev=this.phoneLinkCompanion;
        if(prev!=null&&prev!=controller)prev.shutdown();
        this.phoneLinkCompanion=controller;
        if(controller==null){
            stopPhoneLinkRebindSchedule();
            return;
        }
        controller.setListener(new com.lovitus.mddagent.local.PhoneLinkCompanionController.Listener(){
            @Override public void onCompanionChanged(){
                if(controller.state()==com.lovitus.mddagent.local.PhoneLinkCompanionController.State.BINDER_DEAD){
                    String deadCid=activePhoneLinkCallId;
                    tinymixDesiredOn.set(false);
                    tinymixDesiredEpoch.incrementAndGet();
                    if(compatibilityPreferences!=null){
                        boolean tinymixConfigured=com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX
                            .equals(compatibilityPreferences.voiceState().strategy);
                        java.util.List<String> saved=compatibilityPreferences.getSavedTinymixControls();
                        if(tinymixConfigured||!saved.isEmpty()){
                            try{
                                tinymixIO.execute(()->rootCompatManager.resetAnyActiveTinymixControls(saved));
                            }catch(RejectedExecutionException ignored){}
                        }
                    }
                    closeActivePhoneLinkMedia("");
                    if(!deadCid.isEmpty()){
                        hostedVoice.clearActiveLease(deadCid);
                    }
                }
                reconcilePhoneLinkRebindSchedule();
                ReaderHub h=hub;
                if(h!=null&&h.drainExcludedOmapiSlots()){
                    lastReaders=h.topology();
                    if(sharing&&agentLinkOnline)publishReaderHealth();
                }
                if(publishLocalLines&&agentLinkOnline){
                    publishHostedLineReport(false);
                }
                if(controller.isSmsReady()){
                    triggerPhoneLinkSmsCatchUp();
                }
                maybeAutoReapplyRootSmsAppOps(controller);
                changed();
            }
            @Override public void onOemSmsTimeoutObserved(){
                com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences;
                if(cp!=null&&cp.isSmsVerified()
                        &&!com.lovitus.mddagent.local.CompatibilityPreferences.SMS_STRATEGY_ROOT_ISMS.equals(cp.smsState().strategy)){
                    cp.clearSmsVerification();
                    main.post(AgentService.this::changed);
                }
            }
            @Override public void onVoiceUplinkFailedObserved(){
                com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences;
                if(cp!=null&&cp.isVoiceVerified()){
                    cp.clearVoiceVerification();
                    main.post(AgentService.this::changed);
                }
            }
            @Override public void onInboundSmsEnqueued(com.lovitus.mddagent.local.PhoneLinkSmsDeduplicator.DedupeResult res){
                if(publishLocalLines&&agentLinkOnline){
                    flushHostedTelephonyEvents(true);
                }
            }
            @Override public void onSmsDeliveryReceipt(String operationId,String messageId,String cardId,
                                                       int subId,String phase,int partIndex,int partsTotal,
                                                       String deliveryState,String errorCode,long observedAtMs){
                handlePhoneLinkSmsDeliveryReceipt(controller,operationId,messageId,cardId,subId,
                    phase,partIndex,partsTotal,deliveryState,errorCode,observedAtMs);
            }
            @Override public void onVoiceEvent(JSONObject event){
                handlePhoneLinkVoiceEvent(controller,event);
                changed();
            }
            @Override public void onDownlinkPcm8k(String callId,byte[] pcm320){
                if(pcm320==null||pcm320.length!=HeadlessNetworkAudioBridge.PCM_FRAME_BYTES)return;
                HeadlessNetworkAudioBridge headless=activePhoneLinkHeadlessBridge;
                if(headless!=null&&!headless.isClosed()){
                    if(callId==null||callId.isEmpty()||activePhoneLinkCallId.isEmpty()||callId.equals(activePhoneLinkCallId)){
                        headless.onDownlinkPcm(pcm320);
                        return;
                    }
                }
                HostedVoiceSessionManager.WebRtcHostSession rtc=hostedVoice.activeLiveWebRtcHostSession();
                if(rtc!=null&&!rtc.closed&&rtc.webrtcHandle>0L){
                    if(callId==null||callId.isEmpty()||rtc.callId.isEmpty()||callId.equals(rtc.callId)){
                        if(phoneLinkCallIds.contains(rtc.callId)||controller.findLineByCardId(rtc.cardId)!=null){
                            webRtcEngineClient.pushUplinkPcm(rtc.webrtcHandle,pcm320,pcm320.length);
                        }
                    }
                }
            }
        });
        syncCompatConfigToCompanion(controller);
        reconcilePhoneLinkRebindSchedule();
    }

    private void syncCompatConfigToCompanion(com.lovitus.mddagent.local.PhoneLinkCompanionController controller){
        if(controller==null)return;
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences;
        String voiceStrat=cp==null
            ?com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_AUTO
            :cp.voiceState().strategy;
        String smsStrat=cp==null
            ?com.lovitus.mddagent.local.CompatibilityPreferences.SMS_STRATEGY_OEM_GUIDE
            :cp.smsState().strategy;
        controller.setVoiceCompatMode(voiceStrat);
        if(cp!=null){
            controller.setRootSmsOpJournal(new com.lovitus.mddagent.local.PhoneLinkCompanionController.RootSmsOpJournal(){
                @Override public String lookup(String operationId){return cp.lookupPersistedRootSmsOp(operationId);}
                @Override public void recordSync(String operationId,String fingerprint){cp.recordPersistedRootSmsOpSync(operationId,fingerprint);}
                @Override public void removeSync(String operationId){cp.removePersistedRootSmsOpSync(operationId);}
            });
        }
        if(com.lovitus.mddagent.local.CompatibilityPreferences.SMS_STRATEGY_ROOT_ISMS.equals(smsStrat)){
            controller.setRootSmsDispatcher((line,opId,recipient,parts)->{
                String apkPath=getApplicationInfo()==null?"":getApplicationInfo().sourceDir;
                return rootCompatManager.sendSmsViaRootIsms(apkPath,line.subId,recipient,parts);
            });
        }else{
            controller.setRootSmsDispatcher(null);
        }
        controller.setCallAudioCompatHook(new com.lovitus.mddagent.local.PhoneLinkCompanionController.CallAudioCompatHook(){
            @Override public boolean onCallAudioStarting(){
                if(audioPolicyBindInProgress.get())return false;
                com.lovitus.mddagent.local.CompatibilityPreferences prefs=compatibilityPreferences;
                if(prefs==null||!com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX.equals(prefs.voiceState().strategy)){
                    return true;
                }
                final long epoch=tinymixDesiredEpoch.incrementAndGet();
                tinymixDesiredOn.set(true);
                try{
                    java.util.concurrent.Future<Boolean> fut=tinymixIO.submit(()->{
                        if(destroyed||!tinymixDesiredOn.get()||tinymixDesiredEpoch.get()!=epoch){
                            return false;
                        }
                        java.util.List<String> controls=prefs.getSavedTinymixControls();
                        if(controls.isEmpty()){
                            com.lovitus.mddagent.local.RootCompatManager.VoiceDiagResult diag=rootCompatManager.diagnoseVoiceCompat();
                            if(diag.suAvailable&&!diag.tinymixControls.isEmpty()){
                                controls=diag.tinymixControls;
                                prefs.setSavedTinymixControls(controls);
                            }
                        }
                        if(controls.isEmpty())return false;
                        // Commit controls synchronously before flipping hardware mixer ON.
                        prefs.setSavedTinymixControls(controls);
                        if(destroyed||!tinymixDesiredOn.get()||tinymixDesiredEpoch.get()!=epoch){
                            return false;
                        }
                        com.lovitus.mddagent.local.RootCompatManager.ActionResult ar=
                            rootCompatManager.setTinymixIncallControls(controls,true);
                        if(ar.ok&&(destroyed||!tinymixDesiredOn.get()||tinymixDesiredEpoch.get()!=epoch)){
                            rootCompatManager.setTinymixIncallControls(controls,false);
                            return false;
                        }
                        return ar.ok;
                    });
                    return Boolean.TRUE.equals(fut.get(4_000L,TimeUnit.MILLISECONDS));
                }catch(Throwable err){
                    onCallAudioStopped();
                    return false;
                }
            }
            @Override public void onCallAudioStopped(){
                tinymixDesiredOn.set(false);
                tinymixDesiredEpoch.incrementAndGet();
                com.lovitus.mddagent.local.CompatibilityPreferences prefs=compatibilityPreferences;
                if(prefs==null)return;
                boolean tinymixSelected=com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX
                    .equals(prefs.voiceState().strategy);
                java.util.List<String> controls=prefs.getSavedTinymixControls();
                if(!tinymixSelected&&controls.isEmpty())return;
                try{
                    tinymixIO.execute(()->rootCompatManager.resetAnyActiveTinymixControls(controls));
                }catch(RejectedExecutionException ignored){
                    rootCompatManager.resetAnyActiveTinymixControls(controls);
                }
            }
        });
    }

    private void cleanupResidualTinymixControlsAsync(){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences;
        if(cp==null)return;
        boolean tinymixConfigured=com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX
            .equals(cp.voiceState().strategy);
        java.util.List<String> saved=cp.getSavedTinymixControls();
        if(!tinymixConfigured&&saved.isEmpty())return;
        try{
            tinymixIO.execute(()->rootCompatManager.resetAnyActiveTinymixControls(saved));
        }catch(RejectedExecutionException ignored){}
    }

    private void maybeAutoReapplyRootSmsAppOps(com.lovitus.mddagent.local.PhoneLinkCompanionController controller){
        if(destroyed||controller==null||!controller.isActivated()||!controller.isOemSmsSetupNeeded())return;
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences;
        if(cp==null||!com.lovitus.mddagent.local.CompatibilityPreferences.SMS_STRATEGY_ROOT_APPOPS.equals(cp.smsState().strategy)){
            return;
        }
        String pkg=controller.companionPackage();
        if(pkg==null||pkg.isEmpty())return;
        long now=System.currentTimeMillis();
        if(now-lastRootAppOpsAutoSyncMs<30_000L)return;
        if(!rootAppOpsAutoSyncInFlight.compareAndSet(false,true))return;
        lastRootAppOpsAutoSyncMs=now;
        try{
            io.execute(()->{
                try{
                    com.lovitus.mddagent.local.RootCompatManager.AppOpsGrantResult res=
                        rootCompatManager.grantCompanionSmsAppOps(pkg);
                    cp.setSmsDiagnosticSummary(res.detail);
                    if(res.ok){
                        controller.refreshStatus();
                    }
                    main.post(AgentService.this::changed);
                }finally{
                    rootAppOpsAutoSyncInFlight.set(false);
                }
            });
        }catch(RejectedExecutionException ignored){
            rootAppOpsAutoSyncInFlight.set(false);
        }
    }

    private void triggerPhoneLinkSmsCatchUp(){
        if(destroyed||!publishLocalLines)return;
        final com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(plc==null||!plc.isSmsReady())return;
        try{
            io.execute(()->{
                if(destroyed||!publishLocalLines)return;
                com.lovitus.mddagent.local.PhoneLinkCompanionController cur=phoneLinkCompanion;
                if(cur==null||!cur.isSmsReady())return;
                long nowMs=System.currentTimeMillis();
                long sinceMs=Math.max(serviceCreatedWallMs-5_000L,nowMs-1_800_000L);
                int added=cur.reconcileInboundSms(sinceMs,50);
                if(added>0&&agentLinkOnline){
                    flushHostedTelephonyEvents(true);
                }
            });
        }catch(RejectedExecutionException ignored){}
    }

    private void handlePhoneLinkSmsDeliveryReceipt(com.lovitus.mddagent.local.PhoneLinkCompanionController plc,
                                                   String operationId,String messageId,String cardId,
                                                   int subId,String phase,int partIndex,int partsTotal,
                                                   String deliveryState,String errorCode,long observedAtMs){
        if(destroyed||!publishLocalLines||plc==null)return;
        com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line=null;
        if(cardId!=null&&!cardId.isEmpty()){
            line=plc.findLineByCardId(cardId);
        }
        if(line==null&&subId>0){
            line=plc.findLineBySubId(subId);
        }
        if(line==null)return;
        String agentId=config==null?"":config.optString("agent_id").trim();
        if(!HostedTelephonyWire.isValidIdentifier(agentId))return;
        long curRev;
        synchronized(hostedStateLock){curRev=Math.max(1L,lastHostedReportRevision);}
        String originId=HostedTelephonyWire.buildPhoneLinkSmsDeliveryOriginEventId(operationId,phase,partIndex);
        JSONObject env=HostedTelephonyWire.buildPhoneLinkSmsDeliveryEventEnvelope(
            originId,agentId,process,line,curRev,operationId,messageId,
            Math.max(1,partIndex+1),deliveryState,errorCode,observedAtMs);
        if(env==null)return;
        while(pendingHostedVoiceEvents.size()>=64){
            Iterator<String> it=pendingHostedVoiceEvents.keySet().iterator();
            if(!it.hasNext())break;
            pendingHostedVoiceEvents.remove(it.next());
        }
        pendingHostedVoiceEvents.put(originId,env);
        flushHostedTelephonyEvents(true);
    }

    private com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine resolvePhoneLinkLine(
            com.lovitus.mddagent.local.PhoneLinkCompanionController plc,String cardId,String callId){
        if(plc==null)return null;
        if(cardId!=null&&!cardId.isEmpty()){
            com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine found=plc.findLineByCardId(cardId);
            if(found!=null)return found;
        }
        if(callId!=null&&!callId.isEmpty()){
            String mapped=phoneLinkCardByCallId.get(callId);
            if(mapped!=null&&!mapped.isEmpty()){
                com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine found=plc.findLineByCardId(mapped);
                if(found!=null)return found;
            }
        }
        String activeCard=activePhoneLinkCardId;
        if(!activeCard.isEmpty()){
            com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine found=plc.findLineByCardId(activeCard);
            if(found!=null)return found;
        }
        List<com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine> all=plc.publishableLinesExcluding("");
        return all.size()==1?all.get(0):null;
    }

    private void incrementInFlightPhoneLinkPrepareLocked(String callId){
        if(callId==null||callId.isEmpty())return;
        Integer prev=inFlightPhoneLinkPrepares.get(callId);
        inFlightPhoneLinkPrepares.put(callId,prev==null?1:prev+1);
    }

    private void decrementInFlightPhoneLinkPrepareLocked(String callId){
        if(callId==null||callId.isEmpty())return;
        Integer prev=inFlightPhoneLinkPrepares.get(callId);
        if(prev==null||prev<=1){
            inFlightPhoneLinkPrepares.remove(callId);
        }else{
            inFlightPhoneLinkPrepares.put(callId,prev-1);
        }
    }

    private boolean hasInFlightPhoneLinkPrepareLocked(String callId){
        if(callId==null||callId.isEmpty())return false;
        Integer cur=inFlightPhoneLinkPrepares.get(callId);
        return cur!=null&&cur>0;
    }

    private void closeActivePhoneLinkMedia(String callId){
        boolean matchCall=callId==null||callId.isEmpty()||activePhoneLinkCallId.isEmpty()||callId.equals(activePhoneLinkCallId);
        if(matchCall){
            HeadlessNetworkAudioBridge hb=activePhoneLinkHeadlessBridge;
            activePhoneLinkHeadlessBridge=null;
            if(hb!=null){
                try{hb.close();}catch(RuntimeException ignored){}
            }
            String msId=activePhoneLinkMediaSessionId;
            activePhoneLinkMediaSessionId="";
            activePhoneLinkCallId="";
            activePhoneLinkCardId="";
            if(!msId.isEmpty()){
                hostedVoice.stopPrepared(msId);
                hostedVoice.closeWebRtcHostSession(msId);
            }
        }
        HostedVoiceSessionManager.WebRtcHostSession liveRtc=hostedVoice.activeLiveWebRtcHostSession();
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(liveRtc!=null&&(callId==null||callId.isEmpty()||callId.equals(liveRtc.callId))
                &&(phoneLinkCallIds.contains(liveRtc.callId)
                    ||(plc!=null&&plc.findLineByCardId(liveRtc.cardId)!=null))){
            hostedVoice.closeWebRtcHostSession(liveRtc.mediaSessionId);
        }
    }

    private void handlePhoneLinkVoiceEvent(com.lovitus.mddagent.local.PhoneLinkCompanionController plc,JSONObject event){
        if(destroyed||event==null)return;
        String kind=event.optString("kind").trim();
        if("audio_capability_changed".equals(kind))return;
        String callId=event.optString("call_id").trim();
        String incomingEventId=event.optString("incoming_event_id").trim();
        String cardId=event.optString("card_id").trim();
        long observedAtMs=event.optLong("observed_at_ms",System.currentTimeMillis());

        if("incoming_call".equals(kind)){
            com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line=resolvePhoneLinkLine(plc,cardId,callId);
            if(line==null)return;
            if(!callId.isEmpty()){
                phoneLinkCallIds.add(callId);
                phoneLinkCardByCallId.put(callId,line.cardId);
            }
            enqueueAndFlushPhoneLinkVoiceEvent(line,HostedTelephonyWire.KIND_INCOMING_CALL,
                callId,incomingEventId,event.optString("caller").trim(),"","ringing_in","",false,observedAtMs);
            return;
        }
        if("call_state_changed".equals(kind)){
            String callPhase=event.optString("call_phase").trim();
            String reason=event.optString("reason").trim();
            if("active".equals(callPhase)){
                hostedVoice.transitionToActive(callId);
            }else if("ending_unknown".equals(callPhase)){
                closeActivePhoneLinkMedia(callId);
                hostedVoice.enterQuarantine(callId);
                ensureHostedVoiceWatchdogStarted();
                publishHostedLineReport(false);
            }else if("ended".equals(callPhase)||"ended_reconciled".equals(callPhase)
                    ||"answered_elsewhere".equals(callPhase)||"missed".equals(callPhase)
                    ||"rejected".equals(callPhase)||"failed".equals(callPhase)){
                closeActivePhoneLinkMedia(callId);
                hostedVoice.clearActiveLease(callId);
                if("ended_reconciled".equals(callPhase)){
                    hostedVoice.clearQuarantine(callId);
                    publishHostedLineReport(false);
                }
            }
            com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line=resolvePhoneLinkLine(plc,cardId,callId);
            if(line==null)return;
            boolean reconciled="ended_reconciled".equals(callPhase);
            enqueueAndFlushPhoneLinkVoiceEvent(line,HostedTelephonyWire.KIND_CALL_STATE_CHANGED,
                callId,incomingEventId,"","",callPhase,reason,reconciled,observedAtMs);
        }
    }

    private void enqueueAndFlushPhoneLinkVoiceEvent(com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line,
                                                    String kind,String callId,String incomingEventId,
                                                    String caller,String callee,String callState,
                                                    String diagnosticCode,boolean reconciled,long observedAtMs){
        if(destroyed||!publishLocalLines||line==null)return;
        String agentId=config==null?"":config.optString("agent_id").trim();
        if(!HostedTelephonyWire.isValidIdentifier(agentId))return;
        long curRev;
        synchronized(hostedStateLock){curRev=Math.max(1L,lastHostedReportRevision);}
        String originId="plvev-"+Json.id();
        JSONObject env=HostedTelephonyWire.buildPhoneLinkVoiceEventEnvelope(
            originId,kind,agentId,process,line,curRev,
            callId,incomingEventId,caller,callee,callState,diagnosticCode,reconciled,observedAtMs);
        if(env==null)return;
        while(pendingHostedVoiceEvents.size()>=64){
            Iterator<String> it=pendingHostedVoiceEvents.keySet().iterator();
            if(!it.hasNext())break;
            pendingHostedVoiceEvents.remove(it.next());
        }
        pendingHostedVoiceEvents.put(originId,env);
        flushHostedTelephonyEvents(true);
    }

    private void seedLocalSmsIds(List<LocalVowifiController.LocalSmsRecord> list){
        if(list==null)return;
        synchronized(seenLocalSmsIds){
            for(LocalVowifiController.LocalSmsRecord r:list){
                if(r!=null&&r.messageId!=null&&!r.messageId.isEmpty()){
                    seenLocalSmsIds.add(r.messageId);
                }
            }
            while(seenLocalSmsIds.size()>512)seenLocalSmsIds.remove(seenLocalSmsIds.iterator().next());
        }
        synchronized(seenLocalOriginEventIds){
            for(LocalVowifiController.LocalSmsRecord r:list){
                if(r!=null&&r.originEventId!=null&&!r.originEventId.isEmpty()){
                    seenLocalOriginEventIds.add(r.originEventId);
                }
            }
            while(seenLocalOriginEventIds.size()>512)seenLocalOriginEventIds.remove(seenLocalOriginEventIds.iterator().next());
        }
    }

    private void seedLocalCallIds(List<LocalVowifiController.LocalCallRecord> list){
        if(list==null)return;
        synchronized(seenLocalCallIds){
            for(LocalVowifiController.LocalCallRecord r:list){
                if(r!=null&&r.callId!=null&&!r.callId.isEmpty()){
                    seenLocalCallIds.add(r.callId);
                }
            }
            while(seenLocalCallIds.size()>512)seenLocalCallIds.remove(seenLocalCallIds.iterator().next());
        }
    }

    void handleLocalVowifiState(LocalVowifiController.State st){
        if(destroyed||st==null)return;
        String localLabel=getBaseContext()!=null?getString(R.string.local_vowifi_label):"Local VoWiFi";
        if(st.pendingIncoming!=null){
            String tag="local_call:"+st.pendingIncoming.callId;
            lastLocalIncomingNotifTag=tag;
            boolean freshIncoming;
            synchronized(announced){freshIncoming=announced.add(tag);}
            if(freshIncoming){
                announceLocalIncomingCallNow(tag,st.pendingIncoming.callId,st.pendingIncoming.caller);
                dispatchOutboundNotification(
                    "in_"+tag,
                    LocalNotificationStore.EVENT_INCOMING_CALL,
                    false,
                    safeFormatTitle(R.string.notify_incoming_call_title,localLabel),
                    formatCallerBody(st.pendingIncoming.caller,localLabel)
                );
            }
        }else if(!lastLocalIncomingNotifTag.isEmpty()){
            cancelNotificationTag(lastLocalIncomingNotifTag);
            lastLocalIncomingNotifTag="";
        }
        if(st.callHistory!=null){
            for(int i=st.callHistory.size()-1;i>=0;i--){
                LocalVowifiController.LocalCallRecord rec=st.callHistory.get(i);
                if(rec==null||rec.callId==null||rec.callId.isEmpty())continue;
                boolean fresh;
                synchronized(seenLocalCallIds){
                    fresh=seenLocalCallIds.add(rec.callId);
                    while(seenLocalCallIds.size()>512)seenLocalCallIds.remove(seenLocalCallIds.iterator().next());
                }
                if(fresh&&"missed".equalsIgnoreCase(rec.status)){
                    String missedTag="missed_local_call:"+rec.callId;
                    if(unreadStore!=null)unreadStore.recordMissedCall(UnreadAttentionStore.localMissedCallKey(missedTag));
                    announceMissedCall(missedTag,rec.peer,localLabel);
                    dispatchOutboundNotification(
                        missedTag,
                        LocalNotificationStore.EVENT_INCOMING_CALL,
                        false,
                        safeFormatTitle(R.string.notify_missed_call_title,localLabel),
                        formatCallerBody(rec.peer,localLabel)
                    );
                }
            }
        }
        if(st.smsMessages!=null){
            for(int i=st.smsMessages.size()-1;i>=0;i--){
                LocalVowifiController.LocalSmsRecord r=st.smsMessages.get(i);
                if(r==null||r.messageId==null||r.messageId.isEmpty())continue;
                boolean fresh;
                synchronized(seenLocalSmsIds){
                    fresh=seenLocalSmsIds.add(r.messageId);
                    while(seenLocalSmsIds.size()>512)seenLocalSmsIds.remove(seenLocalSmsIds.iterator().next());
                }
                if(r!=null&&r.originEventId!=null&&!r.originEventId.isEmpty()){
                    synchronized(seenLocalOriginEventIds){
                        seenLocalOriginEventIds.add(r.originEventId);
                        while(seenLocalOriginEventIds.size()>512)seenLocalOriginEventIds.remove(seenLocalOriginEventIds.iterator().next());
                    }
                }
                if(fresh&&"received".equals(r.kind)){
                    String smsKey="local_sms:"+r.messageId;
                    if(unreadStore!=null)unreadStore.recordUnreadSms(smsKey,UnreadAttentionStore.localThreadKey(r.peer));
                    announceSms(smsKey,r.peer,localLabel,r.body);
                    dispatchOutboundNotification(
                        smsKey,
                        LocalNotificationStore.EVENT_INCOMING_SMS,
                        false,
                        safeFormatSmsTitle(r.peer,localLabel),
                        r.body==null?"":r.body
                    );
                }
            }
        }
        if(publishLocalLines&&isHostedTelephonyNegotiated()){
            publishHostedLineReport(false);
            flushHostedTelephonyEvents(false);
        }
        if(st.imsRegistered){
            lastLocalFaultKey="";
        }else if(st.registrationState==LocalVowifiController.RegistrationState.FAILED){
            boolean blocking=st.permanentFailure
                ||"pin_required".equals(st.statusCode)
                ||"proxy_binding_invalid".equals(st.statusCode)
                ||"proxy_pool_unreadable".equals(st.statusCode)
                ||"stale_runtime_blocked".equals(st.statusCode)
                ||"pin_required".equals(st.failedLayer)
                ||"proxy_binding_invalid".equals(st.failedLayer);
            boolean sustained=st.reconnectAttempt==3;
            if(blocking||sustained){
                String keyPart=st.permanentFailure?"permanent":(st.statusCode==null||st.statusCode.isEmpty()?(st.failedLayer==null||st.failedLayer.isEmpty()?"vowifi":st.failedLayer):st.statusCode);
                String faultKey="local_fault:"+keyPart;
                if(!faultKey.equals(lastLocalFaultKey)){
                    lastLocalFaultKey=faultKey;
                    String detail=(st.failureDetail==null||st.failureDetail.isEmpty())?st.statusCode:st.failureDetail;
                    dispatchOutboundNotification(
                        faultKey,
                        LocalNotificationStore.EVENT_FAULT_ALERT,
                        false,
                        safeFormatTitle(R.string.notify_fault_title,localLabel),
                        detail
                    );
                }
            }
        }
        boolean keepLocal=shouldKeepLocalVowifiAlive(st);
        boolean localUserNeedsMic=st.activeCall!=null&&!st.activeCall.isRemoteCoreHosted();
        boolean hostedActiveCall=st.activeCall!=null&&st.activeCall.isRemoteCoreHosted();
        if(localUserNeedsMic||call!=null){
            if(!promote(true)&&localUserNeedsMic&&call==null){
                io.execute(()->{
                    try{
                        LocalVowifiController lv=localVowifi;
                        if(lv!=null)lv.hangup();
                    }catch(Exception ignored){
                    }
                });
            }
        }else if(hostedActiveCall||available||keepLocal){
            // Headless remote_core hosted calls NEVER require RECORD_AUDIO / microphone FGS
            // and are explicitly exempt from mic-promotion auto-hangup!
            if((hostedActiveCall||keepLocal)&&!available&&!localKeepaliveStarted&&getBaseContext()!=null){
                try{
                    startService(new Intent(this,AgentService.class).setAction(ACTION_LOCAL_VOWIFI_KEEPALIVE));
                    localKeepaliveStarted=true;
                }catch(RuntimeException ignored){}
            }
            promote(false);
        }else{
            if(foreground){
                if(getBaseContext()!=null)stopForeground(STOP_FOREGROUND_REMOVE);
                clearForegroundState();
            }
            if(localKeepaliveStarted){
                localKeepaliveStarted=false;
                if(getBaseContext()!=null)stopSelf();
            }
        }
        syncKeepAliveJobSchedule();
        changed();
    }

    private void retainLocalKeepaliveOrStopSelf(){
        LocalVowifiController lv=localVowifi;
        if(lv!=null&&shouldKeepLocalVowifiAlive(lv.state())){
            localKeepaliveStarted=true;
            promote(false);
            syncKeepAliveJobSchedule();
        }else{
            localKeepaliveStarted=false;
            syncKeepAliveJobSchedule();
            if(foreground){
                if(getBaseContext()!=null)stopForeground(STOP_FOREGROUND_REMOVE);
                clearForegroundState();
            }
            if(getBaseContext()!=null)stopSelf();
        }
    }

    private void clearForegroundState(){
        foreground=false;
        activeForegroundType=-1;
        activeForegroundMic=false;
        lastAvailabilityNotifSig="";
    }

    private boolean hasPermittedAttachedCcidForLocal(){
        final boolean canRemoteShare=available&&online&&sharing&&hasAgentCredential()&&!config.optString("token").isEmpty();
        try{
            for(AttachedCcidInfo info:usbInventoryHost.listAttachedCcidDevices()){
                if(info==null||!info.permitted||info.readerKey.isEmpty())continue;
                if(usbPreferences==null)return true;
                UsbPreferences.ReaderPref pref=usbPreferences.getReaderPref(info.readerKey,info.label);
                UsbPreferences.TargetMode target=UsbPreferences.resolveTargetMode(pref,canRemoteShare);
                if(target==UsbPreferences.TargetMode.LOCAL_OWNED)return true;
            }
        }catch(RuntimeException ignored){}
        return false;
    }

    private boolean hasAnyPermittedAttachedCcidDevice(){
        try{
            for(AttachedCcidInfo info:usbInventoryHost.listAttachedCcidDevices()){
                if(info!=null&&info.permitted&&!info.readerKey.isEmpty())return true;
            }
        }catch(RuntimeException ignored){}
        return false;
    }

    boolean hasPermittedUsbForegroundDevice(){
        LocalVowifiController lv=localVowifi;
        boolean wantsUsb=sharing||(lv!=null&&lv.state().desiredRegistered);
        return wantsUsb&&hasAnyPermittedAttachedCcidDevice();
    }
    int computeForegroundServiceType(int sdkInt,boolean micGranted){
        int type=0;
        if(sdkInt>=34)type=ServiceInfo.FOREGROUND_SERVICE_TYPE_REMOTE_MESSAGING|(hasPermittedUsbForegroundDevice()?ServiceInfo.FOREGROUND_SERVICE_TYPE_CONNECTED_DEVICE:0);
        if(micGranted&&sdkInt>=30)type|=ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE;
        return type;
    }

    void ensureLocalVowifiKeepaliveIfNeeded(){
        if(destroyed||available)return;
        LocalVowifiController lv=localVowifi;
        if(lv==null||!shouldKeepLocalVowifiAlive(lv.state()))return;
        if(!localKeepaliveStarted&&getBaseContext()!=null){
            try{
                startService(new Intent(this,AgentService.class).setAction(ACTION_LOCAL_VOWIFI_KEEPALIVE));
                localKeepaliveStarted=true;
            }catch(RuntimeException ignored){}
        }
        promote(false);
    }

    boolean shouldKeepLocalVowifiAlive(LocalVowifiController.State st){
        if(st==null||!st.desiredRegistered)return false;
        if(usbSyncRetryPending.get()||usbSyncInFlight.get()>0)return true;
        UsbReaderArbiter current=arbiter;
        if(current==null)return true;
        for(UsbReaderArbiter.ReaderSnapshot snap:current.snapshots()){
            if(snap.attached&&(snap.isLocalOwnedOrRecoverable()
                    ||snap.state==UsbReaderArbiter.ReaderState.ACQUIRING_USB
                    ||(snap.state==UsbReaderArbiter.ReaderState.SWITCHING
                        &&snap.intendedOwnerMode!=UsbReaderArbiter.OwnerMode.REMOTE_SHARED)))return true;
        }
        if(!initialUsbSyncCompleted.get()){
            return hasPermittedAttachedCcidForLocal();
        }
        return false;
    }

    public void setTestServices(UsbPreferences prefs,UsbReaderArbiter customArbiter,
                                LocalEsimController customEsim,LocalVowifiController customVowifi){
        usbSyncEpoch.incrementAndGet();
        ScheduledFuture<?> prevRetry=usbSyncRetryTask;
        usbSyncRetryTask=null;
        if(prevRetry!=null)prevRetry.cancel(false);
        initialUsbSyncCompleted.set(true);
        usbSyncRetryPending.set(false);
        usbSyncInFlight.set(0);
        usbSyncRetryCount.set(0);
        if(prefs!=null)this.usbPreferences=prefs;
        if(customArbiter!=null){
            this.arbiter=customArbiter;
            this.arbiter.addListener(snap->main.post(this::changed));
        }
        if(customEsim!=null)this.localEsim=customEsim;
        if(customVowifi!=null){
            LocalVowifiController prev=this.localVowifi;
            if(prev!=null&&prev!=customVowifi){
                prev.shutdown();
            }
            this.localVowifi=customVowifi;
            this.localVowifi.setDeviceCallArbiter(deviceCallArbiter);
            this.localVowifi.setHostedVoiceEventListener(hostedVoiceEventListener);
            seedLocalSmsIds(customVowifi.state().smsMessages);
            seedLocalCallIds(customVowifi.state().callHistory);
            if(localNotificationDispatcher!=null)localNotificationDispatcher.shutdown();
            if(localNotificationStore!=null){
                localNotificationDispatcher=new LocalNotificationDispatcher(this,localNotificationStore,customVowifi.proxyPool());
            }
            this.localVowifi.setExternalCallBusyCheck(()->this.call!=null);
            this.localVowifi.addListener(st->main.post(()->handleLocalVowifiState(st)));
        }
        changed();
    }

    public UsbPreferences usbPreferences(){return usbPreferences;}
    public UsbReaderArbiter arbiter(){return arbiter;}
    public LocalEsimController localEsim(){return localEsim;}
    public java.util.List<com.lovitus.mddagent.local.InternalSlotEsimPort.InternalSlotInfo> listInternalEsimSlots(){
        LocalEsimController le=localEsim;
        if(le!=null)return le.listInternalEsimSlots();
        com.lovitus.mddagent.local.InternalSlotEsimPort port=internalSlotEsimPort;
        return port==null?Collections.emptyList():port.listInternalSlots();
    }
    public boolean isRootInternalEsimEnabled(){
        com.lovitus.mddagent.local.InternalSlotEsimPort port=internalSlotEsimPort;
        return port!=null?port.isRootInternalEsimEnabled():rootInternalEsimEnabled;
    }
    public boolean isRootSuBinaryPresent(){
        com.lovitus.mddagent.local.InternalSlotEsimPort port=internalSlotEsimPort;
        return port!=null&&port.isSuBinaryPresent();
    }
    public void setRootInternalEsimEnabled(boolean enabled){
        rootInternalEsimEnabled=enabled;
        com.lovitus.mddagent.local.InternalSlotEsimPort port=internalSlotEsimPort;
        if(port!=null)port.setRootInternalEsimEnabled(enabled);
        ConfigStore cs=store;
        if(cs!=null){
            ConfigStore.intent(()->{
                try{
                    JSONObject saved=cs.update(cur->cur.put("root_internal_esim_enabled",enabled));
                    mainDispatcher.post(()->{if(!destroyed){config=saved;changed();}});
                }catch(Exception ignored){}
            });
        }
        changed();
    }
    public LocalVowifiController localVowifi(){return localVowifi;}
    public DeviceCallArbiter deviceCallArbiter(){return deviceCallArbiter;}
    public com.lovitus.mddagent.local.DeviceVoiceCallArbiter audioHalArbiter(){return audioHalArbiter;}
    public com.lovitus.mddagent.local.CompatibilityPreferences compatibilityPreferences(){
        if(compatibilityPreferences==null){
            compatibilityPreferences=new com.lovitus.mddagent.local.CompatibilityPreferences(this);
        }
        return compatibilityPreferences;
    }

    public void setVoiceCompatStrategy(String strategy){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        String prev=cp.voiceState().strategy;
        String next=com.lovitus.mddagent.local.CompatibilityPreferences.normalizeVoiceStrategy(strategy);
        cp.setVoiceStrategy(next);
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        try{
            io.execute(()->{
                if(com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX.equals(prev)
                        &&!com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX.equals(next)){
                    tinymixDesiredOn.set(false);
                    tinymixDesiredEpoch.incrementAndGet();
                    java.util.List<String> saved=cp.getSavedTinymixControls();
                    tinymixIO.execute(()->rootCompatManager.resetAnyActiveTinymixControls(saved));
                }
                if(plc!=null){
                    syncCompatConfigToCompanion(plc);
                }
                main.post(AgentService.this::changed);
            });
        }catch(RejectedExecutionException ignored){
            if(plc!=null)syncCompatConfigToCompanion(plc);
            changed();
        }
    }

    private boolean hasAnyActiveVoiceCallForAudioPolicyGuard(){
        if(this.call!=null)return true;
        if(!activePhoneLinkCallId.isEmpty())return true;
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(plc!=null&&plc.hasActiveVoiceHalLease())return true;
        LocalVowifiController lv=localVowifi;
        return lv!=null&&lv.state().activeCall!=null;
    }

    public void markVoiceCompatVerified(boolean verified){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        if(verified)cp.markVoiceVerified();
        else cp.clearVoiceVerification();
        changed();
    }

    public void runVoiceCompatDiagnostic(java.util.function.Consumer<com.lovitus.mddagent.local.RootCompatManager.VoiceDiagResult> callback){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        try{
            io.execute(()->{
                com.lovitus.mddagent.local.RootCompatManager.VoiceDiagResult res=rootCompatManager.diagnoseVoiceCompat();
                cp.setVoiceDiagnosticSummary(res.summary);
                if(!res.tinymixControls.isEmpty()){
                    cp.setSavedTinymixControls(res.tinymixControls);
                }
                main.post(()->{
                    changed();
                    if(callback!=null)callback.accept(res);
                });
            });
        }catch(RejectedExecutionException ignored){}
    }

    public void applyRuntimeBindAudioPolicy(java.util.function.Consumer<com.lovitus.mddagent.local.RootCompatManager.ActionResult> callback){
        if(!audioPolicyBindInProgress.compareAndSet(false,true)){
            com.lovitus.mddagent.local.RootCompatManager.ActionResult inProg=
                new com.lovitus.mddagent.local.RootCompatManager.ActionResult(false,
                    "Runtime audio policy operation already in progress");
            main.post(()->{if(callback!=null)callback.accept(inProg);});
            return;
        }
        if(hasAnyActiveVoiceCallForAudioPolicyGuard()){
            audioPolicyBindInProgress.set(false);
            com.lovitus.mddagent.local.RootCompatManager.ActionResult busy=
                new com.lovitus.mddagent.local.RootCompatManager.ActionResult(false,
                    "Active voice call or lease in progress; hang up before modifying runtime audio policy");
            main.post(()->{if(callback!=null)callback.accept(busy);});
            return;
        }
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        try{
            io.execute(()->{
                com.lovitus.mddagent.local.RootCompatManager.ActionResult res;
                try{
                    if(hasAnyActiveVoiceCallForAudioPolicyGuard()){
                        res=new com.lovitus.mddagent.local.RootCompatManager.ActionResult(false,
                            "Active voice call started; aborted runtime audio policy bind");
                    }else{
                        res=rootCompatManager.applyRuntimeBindAudioPolicy();
                        cp.setVoiceDiagnosticSummary(res.detail);
                        if(res.ok&&plc!=null){
                            plc.reprobeAudioCapabilities();
                        }
                    }
                }finally{
                    audioPolicyBindInProgress.set(false);
                }
                final com.lovitus.mddagent.local.RootCompatManager.ActionResult finalRes=res;
                main.post(()->{
                    changed();
                    if(callback!=null)callback.accept(finalRes);
                });
            });
        }catch(RejectedExecutionException ignored){
            audioPolicyBindInProgress.set(false);
        }
    }

    public void unmountRuntimeBindAudioPolicy(java.util.function.Consumer<com.lovitus.mddagent.local.RootCompatManager.ActionResult> callback){
        if(!audioPolicyBindInProgress.compareAndSet(false,true)){
            com.lovitus.mddagent.local.RootCompatManager.ActionResult inProg=
                new com.lovitus.mddagent.local.RootCompatManager.ActionResult(false,
                    "Runtime audio policy operation already in progress");
            main.post(()->{if(callback!=null)callback.accept(inProg);});
            return;
        }
        if(hasAnyActiveVoiceCallForAudioPolicyGuard()){
            audioPolicyBindInProgress.set(false);
            com.lovitus.mddagent.local.RootCompatManager.ActionResult busy=
                new com.lovitus.mddagent.local.RootCompatManager.ActionResult(false,
                    "Active voice call or lease in progress; hang up before unmounting runtime audio policy");
            main.post(()->{if(callback!=null)callback.accept(busy);});
            return;
        }
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        try{
            io.execute(()->{
                com.lovitus.mddagent.local.RootCompatManager.ActionResult res;
                try{
                    if(hasAnyActiveVoiceCallForAudioPolicyGuard()){
                        res=new com.lovitus.mddagent.local.RootCompatManager.ActionResult(false,
                            "Active voice call started; aborted runtime audio policy unmount");
                    }else{
                        res=rootCompatManager.unmountRuntimeBindAudioPolicy();
                        cp.setVoiceDiagnosticSummary(res.detail);
                        if(plc!=null){
                            plc.reprobeAudioCapabilities();
                        }
                    }
                }finally{
                    audioPolicyBindInProgress.set(false);
                }
                final com.lovitus.mddagent.local.RootCompatManager.ActionResult finalRes=res;
                main.post(()->{
                    changed();
                    if(callback!=null)callback.accept(finalRes);
                });
            });
        }catch(RejectedExecutionException ignored){
            audioPolicyBindInProgress.set(false);
        }
    }

    public void setSmsCompatStrategy(String strategy){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        cp.setSmsStrategy(strategy);
        if(com.lovitus.mddagent.local.CompatibilityPreferences.SMS_STRATEGY_ROOT_APPOPS.equals(cp.smsState().strategy)){
            lastRootAppOpsAutoSyncMs=0L;
        }
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(plc!=null){
            syncCompatConfigToCompanion(plc);
        }
        changed();
    }

    public void markSmsCompatVerified(boolean verified){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        if(verified)cp.markSmsVerified();
        else cp.clearSmsVerification();
        changed();
    }

    public void runRootSmsAppOpsGrant(java.util.function.Consumer<com.lovitus.mddagent.local.RootCompatManager.AppOpsGrantResult> callback){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        String pkg=(plc!=null&&!plc.companionPackage().isEmpty())
            ?plc.companionPackage()
            :com.lovitus.mddagent.local.PhoneLinkCompanionController.COMPANION_PKG_RELEASE;
        try{
            io.execute(()->{
                com.lovitus.mddagent.local.RootCompatManager.AppOpsGrantResult res=
                    rootCompatManager.grantCompanionSmsAppOps(pkg);
                cp.setSmsDiagnosticSummary(res.detail);
                if(plc!=null)plc.refreshStatus();
                main.post(()->{
                    changed();
                    if(callback!=null)callback.accept(res);
                });
            });
        }catch(RejectedExecutionException ignored){}
    }

    public void runRootIsmsPing(java.util.function.Consumer<JSONObject> callback){
        com.lovitus.mddagent.local.CompatibilityPreferences cp=compatibilityPreferences();
        String apkPath=getApplicationInfo()==null?"":getApplicationInfo().sourceDir;
        try{
            io.execute(()->{
                JSONObject res=rootCompatManager.pingRootIsmsHelper(apkPath);
                String summary=res.optBoolean("ok",false)
                    ?("ISms OK (uid="+res.optInt("uid",-1)+", methods="+res.optJSONArray("methods")+")")
                    :("ISms fail: "+res.optString("error_code","error")+" "+res.optString("reason",""));
                cp.setSmsDiagnosticSummary(summary.trim());
                main.post(()->{
                    changed();
                    if(callback!=null)callback.accept(res);
                });
            });
        }catch(RejectedExecutionException ignored){}
    }

    public com.lovitus.mddagent.local.PhoneLinkCompanionController phoneLinkCompanion(){return phoneLinkCompanion;}
    public void setPhoneLinkCompanionForTest(com.lovitus.mddagent.local.PhoneLinkCompanionController controller){
        attachPhoneLinkCompanion(controller);
    }
    public void setPhoneLinkDedicatedVoiceEnabled(boolean enabled){
        if(enabled&&isMemberRole()){
            notice=UiText.of(R.string.error_owner_required);
            changed();
            return;
        }
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(plc!=null)plc.setSingleSimDedicatedVoiceEnabled(enabled);
        ConfigStore cs=store;
        if(cs!=null){
            ConfigStore.intent(()->{
                try{
                    JSONObject saved=cs.update(cur->cur.put("single_sim_dedicated_voice_enabled",enabled));
                    mainDispatcher.post(()->{if(!destroyed){config=saved;changed();}});
                }catch(Exception ignored){}
            });
        }
        changed();
    }
    public HostedVoiceSessionManager hostedVoiceManager(){return hostedVoice;}
    void setHostedVoiceWatchdogIntervalMsForTest(long intervalMs){
        this.hostedVoiceWatchdogIntervalMs=Math.max(10L,intervalMs);
    }
    private final LocalVowifiController.HostedVoiceEventListener hostedVoiceEventListener=new LocalVowifiController.HostedVoiceEventListener(){
        @Override public void onHostedIncomingCall(LocalVowifiController.HostedLineSnapshot snap,
                                                   String callId,String incomingEventId,String caller,long observedAtMs){
            enqueueAndFlushHostedVoiceEvent(snap,HostedTelephonyWire.KIND_INCOMING_CALL,
                callId,incomingEventId,caller,"","ringing_in","",false,observedAtMs);
        }
        @Override public void onHostedCallStateChanged(LocalVowifiController.HostedLineSnapshot snap,
                                                       String callId,String incomingEventId,String caller,String callee,
                                                       String callState,String diagnosticCode,boolean reconciled,long observedAtMs){
            if("active".equals(callState)){
                hostedVoice.transitionToActive(callId);
            }else if("ending_unknown".equals(callState)){
                hostedVoice.enterQuarantine(callId);
                ensureHostedVoiceWatchdogStarted();
                publishHostedLineReport(false);
            }else if("ended".equals(callState)||"failed".equals(callState)||"rejected".equals(callState)||"missed".equals(callState)){
                hostedVoice.clearActiveLease(callId);
            }else if("ended_reconciled".equals(callState)){
                hostedVoice.clearQuarantine(callId);
                publishHostedLineReport(false);
            }
            enqueueAndFlushHostedVoiceEvent(snap,HostedTelephonyWire.KIND_CALL_STATE_CHANGED,
                callId,incomingEventId,caller,callee,callState,diagnosticCode,reconciled,observedAtMs);
        }
    };
    private void enqueueAndFlushHostedVoiceEvent(LocalVowifiController.HostedLineSnapshot snap,
                                                 String kind,String callId,String incomingEventId,
                                                 String caller,String callee,String callState,
                                                 String diagnosticCode,boolean reconciled,long observedAtMs){
        if(destroyed||!publishLocalLines||snap==null||!snap.publishable)return;
        String agentId=config==null?"":config.optString("agent_id").trim();
        if(!HostedTelephonyWire.isValidIdentifier(agentId))return;
        long curRev;
        synchronized(hostedStateLock){curRev=Math.max(1L,lastHostedReportRevision);}
        String originId="vev-"+Json.id();
        JSONObject env=HostedTelephonyWire.buildVoiceTelephonyEventEnvelope(
            originId,kind,agentId,process,snap,curRev,
            callId,incomingEventId,caller,callee,callState,diagnosticCode,reconciled,observedAtMs);
        if(env==null)return;
        while(pendingHostedVoiceEvents.size()>=64){
            Iterator<String> it=pendingHostedVoiceEvents.keySet().iterator();
            if(!it.hasNext())break;
            pendingHostedVoiceEvents.remove(it.next());
        }
        pendingHostedVoiceEvents.put(originId,env);
        flushHostedTelephonyEvents(true);
    }
    private void ensureHostedVoiceWatchdogStarted(){
        if(destroyed)return;
        if(hostedVoiceWatchdogTask!=null&&!hostedVoiceWatchdogTask.isCancelled())return;
        try{
            hostedVoiceWatchdogTask=loop.scheduleWithFixedDelay(
                this::runHostedVoiceWatchdogTick,
                hostedVoiceWatchdogIntervalMs,hostedVoiceWatchdogIntervalMs,TimeUnit.MILLISECONDS);
        }catch(RejectedExecutionException ignored){}
    }
    private void stopHostedVoiceWatchdog(){
        ScheduledFuture<?> task=hostedVoiceWatchdogTask;
        hostedVoiceWatchdogTask=null;
        if(task!=null)task.cancel(false);
    }
    void runHostedVoiceWatchdogTick(){
        if(destroyed)return;
        HostedVoiceSessionManager.TickDirective dir=hostedVoice.evaluateTick();
        cleanupOrphanedPhoneLinkPrepareCallIds(hostedVoice.drainExpiredPreparedCallIds());
        if(dir.action==HostedVoiceSessionManager.TickActionKind.NONE){
            if(!hostedVoice.needsWatchdogTick()){
                stopHostedVoiceWatchdog();
            }
            return;
        }
        if(!hostedWatchdogInFlight.compareAndSet(false,true))return;
        final LocalVowifiController lv=localVowifi;
        final com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        final boolean isPhoneLink=plc!=null&&(phoneLinkCallIds.contains(dir.callId)
            ||(!activePhoneLinkCallId.isEmpty()&&activePhoneLinkCallId.equals(dir.callId)));
        try{
            io.execute(()->{
                try{
                    if(destroyed)return;
                    if(isPhoneLink){
                        if(dir.action==HostedVoiceSessionManager.TickActionKind.PHYSICAL_CARRIER_HANGUP){
                            closeActivePhoneLinkMedia(dir.callId);
                            JSONObject res=plc.hangupVoiceCall(dir.callId,
                                dir.reason.isEmpty()?"lease_watchdog_hangup":dir.reason);
                            boolean endingUnknown=res.optBoolean("ending_unknown",false)
                                ||"ending_unknown".equals(res.optString("call_phase"));
                            if(endingUnknown){
                                hostedVoice.enterQuarantineFromPeerLoss(dir.callId,dir.peerLostAtMs);
                                publishHostedLineReport(false);
                            }else{
                                hostedVoice.clearActiveLease(dir.callId);
                            }
                        }else if(dir.action==HostedVoiceSessionManager.TickActionKind.PROBE_CARRIER_IDLE){
                            JSONObject probeRes=plc.probeVoiceIdle(dir.callId);
                            String probe=probeRes.optString("status","still_active");
                            HostedVoiceSessionManager.ReconcileResolution res=hostedVoice.observeProbeResult(dir.callId,probe);
                            if(res.resolved){
                                com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line=
                                    resolvePhoneLinkLine(plc,"",res.callId);
                                if(line!=null){
                                    enqueueAndFlushPhoneLinkVoiceEvent(line,HostedTelephonyWire.KIND_CALL_STATE_CHANGED,
                                        res.callId,"","","","ended_reconciled",res.diagnosticCode,true,System.currentTimeMillis());
                                }
                                publishHostedLineReport(false);
                            }else if(res.retryTeardown){
                                plc.hangupVoiceCall(dir.callId,"quarantine_retry_hangup");
                            }
                        }else if(dir.action==HostedVoiceSessionManager.TickActionKind.RESET_CALL_HANDLE){
                            JSONObject hRes=plc.hangupVoiceCall(dir.callId,"ending_unknown_hard_ceiling");
                            JSONObject pRes=plc.probeVoiceIdle(dir.callId);
                            boolean idle="idle".equals(pRes.optString("status"))
                                ||(!hRes.optBoolean("ending_unknown",false)&&hRes.optBoolean("accepted",false));
                            HostedVoiceSessionManager.ReconcileResolution res=hostedVoice.observeHandleResetResult(dir.callId,idle);
                            if(res.resolved){
                                com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine line=
                                    resolvePhoneLinkLine(plc,"",res.callId);
                                if(line!=null){
                                    enqueueAndFlushPhoneLinkVoiceEvent(line,HostedTelephonyWire.KIND_CALL_STATE_CHANGED,
                                        res.callId,"","","","ended_reconciled",res.diagnosticCode,true,System.currentTimeMillis());
                                }
                                publishHostedLineReport(false);
                            }
                        }
                        return;
                    }
                    if(lv==null)return;
                    if(dir.action==HostedVoiceSessionManager.TickActionKind.PHYSICAL_CARRIER_HANGUP){
                        LocalVowifiController.HostedHangupResult res=lv.hangupHosted(dir.callId);
                        if(res.endingUnknown){
                            hostedVoice.enterQuarantineFromPeerLoss(dir.callId,dir.peerLostAtMs);
                            publishHostedLineReport(false);
                        }else{
                            hostedVoice.clearActiveLease(dir.callId);
                        }
                    }else if(dir.action==HostedVoiceSessionManager.TickActionKind.PROBE_CARRIER_IDLE){
                        String probe=lv.probeCarrierIdle(dir.callId);
                        HostedVoiceSessionManager.ReconcileResolution res=hostedVoice.observeProbeResult(dir.callId,probe);
                        if(res.resolved){
                            enqueueAndFlushHostedVoiceEvent(lv.hostedLineSnapshot(),HostedTelephonyWire.KIND_CALL_STATE_CHANGED,
                                res.callId,"","","","ended_reconciled",res.diagnosticCode,true,System.currentTimeMillis());
                            publishHostedLineReport(false);
                        }else if(res.retryTeardown){
                            lv.hangupHosted(dir.callId);
                        }
                    }else if(dir.action==HostedVoiceSessionManager.TickActionKind.RESET_CALL_HANDLE){
                        boolean idle=lv.resetWedgedCallHandleForQuarantine(dir.callId);
                        HostedVoiceSessionManager.ReconcileResolution res=hostedVoice.observeHandleResetResult(dir.callId,idle);
                        if(res.resolved){
                            enqueueAndFlushHostedVoiceEvent(lv.hostedLineSnapshot(),HostedTelephonyWire.KIND_CALL_STATE_CHANGED,
                                res.callId,"","","","ended_reconciled",res.diagnosticCode,true,System.currentTimeMillis());
                            publishHostedLineReport(false);
                        }
                    }
                }finally{
                    hostedWatchdogInFlight.set(false);
                }
            });
        }catch(RejectedExecutionException ignored){
            hostedWatchdogInFlight.set(false);
        }
    }
    HeadlessNetworkAudioBridge openHeadlessMediaBridge(String mediaSessionId,String mediaToken,
                                                       HeadlessNetworkAudioBridge.UplinkSink uplinkSink,
                                                       Runnable onDisconnected)throws java.io.IOException{
        GatewayApi owner=api;
        JSONObject cfg=config;
        if(owner==null||cfg==null||!hasAgentCredential()){
            throw new java.io.IOException("Gateway agent credentials unavailable for headless media");
        }
        okhttp3.Request wsReq=HeadlessNetworkAudioBridge.buildMediaWebSocketRequest(
            owner.request("/v1/agent/media/ws"),
            cfg.optString("agent_id"),
            cfg.optString("agent_token"),
            process,
            mediaSessionId,
            mediaToken
        );
        return new HeadlessNetworkAudioBridge(owner.http,wsReq,mediaSessionId,uplinkSink,onDisconnected);
    }
    public LocalNotificationStore localNotificationStore(){return localNotificationStore;}
    public LocalNotificationDispatcher localNotificationDispatcher(){return localNotificationDispatcher;}
    public ProcessExitMonitor.AbnormalKill lastAbnormalKill(){return lastAbnormalKill;}
    public long latestPowerKillerTsMs(){return latestPowerKillerTsMs;}
    public KeepAliveStateStore.Snapshot keepAliveStateSnapshot(){
        KeepAliveStateStore ks=keepAliveStateStore;
        return ks==null?KeepAliveStateStore.Snapshot.empty():ks.snapshot();
    }
    public PermissionReadiness.KeepAliveReadiness keepAliveReadiness(){
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        String compSummary=plc==null?null:plc.oemSmsMissingSummary();
        return PermissionReadiness.inspect(this,keepAliveStateSnapshot(),latestPowerKillerTsMs,compSummary);
    }
    public void acknowledgeAbnormalKill(){
        ProcessExitMonitor.AbnormalKill kill=lastAbnormalKill;
        if(kill==null)return;
        KeepAliveStateStore ks=keepAliveStateStore;
        if(ks!=null)ks.markExitAcknowledged(kill.timestampMs);
        lastAbnormalKill=null;
        changed();
    }
    public void markMiuiPowerkeeperOpened(){
        KeepAliveStateStore ks=keepAliveStateStore;
        if(ks!=null)ks.markMiuiPowerkeeperOpened(System.currentTimeMillis());
        changed();
    }
    public void confirmMiuiBatteryPolicyUnrestricted(){
        KeepAliveStateStore ks=keepAliveStateStore;
        if(ks!=null)ks.confirmMiuiBatteryPolicy(System.currentTimeMillis());
        changed();
    }
    void inspectAbnormalProcessExits(){
        if(destroyed||getBaseContext()==null)return;
        KeepAliveStateStore ks=keepAliveStateStore;
        KeepAliveStateStore.Snapshot snap=ks==null?KeepAliveStateStore.Snapshot.empty():ks.snapshot();
        List<ProcessExitMonitor.ExitRecord> records=ProcessExitMonitor.readHistoricalExits(this);
        latestPowerKillerTsMs=ProcessExitMonitor.findLatestPowerKillerTimestamp(records);
        ProcessExitMonitor.AbnormalKill kill=ProcessExitMonitor.findLatestUnacknowledgedKill(
            records,snap.lastAcknowledgedExitTsMs);
        lastAbnormalKill=kill;
        if(kill!=null&&kill.timestampMs>snap.lastNotifiedExitTsMs){
            if(ks!=null)ks.markExitNotified(kill.timestampMs);
            String title=getString(R.string.kill_alert_notify_title);
            String body=getString(R.string.kill_alert_notify_body,kill.summaryText());
            dispatchOutboundNotification(
                "process_exit:"+kill.timestampMs,
                LocalNotificationStore.EVENT_FAULT_ALERT,
                false,
                title,
                body
            );
        }
        main.post(this::changed);
    }
    public int missedCallCount(){return unreadStore==null?0:unreadStore.missedCallCountForScopes(true,remoteAccountScope());}
    public void clearMissedCalls(){
        if(unreadStore==null)return;
        List<String> cleared=unreadStore.clearMissedCallsForScopes(true,remoteAccountScope());
        if(!cleared.isEmpty()){
            cancelNotificationTags(cleared);
            changed();
        }
    }
    public int unreadSmsCount(){return unreadStore==null?0:unreadStore.unreadSmsCountForScopes(true,remoteAccountScope());}
    public int unreadSmsCountForLocalThread(String peer){
        return unreadStore==null?0:unreadStore.unreadSmsCountForThread(UnreadAttentionStore.localThreadKey(peer));
    }
    public int unreadSmsCountForRemoteThread(String lineId,String transport,String peer){
        return unreadStore==null?0:unreadStore.unreadSmsCountForThread(
            UnreadAttentionStore.remoteThreadKey(remoteAccountScope(),lineId,transport,peer));
    }
    public void markSmsKeyRead(String smsKey){
        if(unreadStore==null||smsKey==null||smsKey.isEmpty())return;
        if(unreadStore.markSmsRead(smsKey)){
            cancelNotificationTag(smsKey);
            changed();
        }
    }
    public void markLocalSmsThreadRead(String peer){
        if(unreadStore==null)return;
        List<String> removed=unreadStore.markThreadRead(UnreadAttentionStore.localThreadKey(peer));
        if(!removed.isEmpty()){
            cancelNotificationTags(removed);
            changed();
        }
    }
    public void markRemoteSmsThreadRead(String lineId,String transport,String peer){
        if(unreadStore==null)return;
        List<String> removed=unreadStore.markThreadRead(
            UnreadAttentionStore.remoteThreadKey(remoteAccountScope(),lineId,transport,peer));
        if(!removed.isEmpty()){
            cancelNotificationTags(removed);
            changed();
        }
    }
    public void markRemoteSmsLineRead(String lineId,String transport){
        if(unreadStore==null)return;
        List<String> removed=unreadStore.markThreadPrefixRead(
            UnreadAttentionStore.remoteLinePrefix(remoteAccountScope(),lineId,transport));
        if(!removed.isEmpty()){
            cancelNotificationTags(removed);
            changed();
        }
    }
    public void markAllSmsRead(){
        if(unreadStore==null)return;
        List<String> removed=unreadStore.clearUnreadSmsForScopes(true,remoteAccountScope());
        if(!removed.isEmpty()){
            cancelNotificationTags(removed);
            changed();
        }
    }
    private String remoteAccountScope(){
        JSONObject c=config;
        if(c==null)return "";
        String scope=c.optString("account_scope");
        if(!scope.isEmpty())return scope;
        String pid=currentPrincipalId();
        if(!pid.isEmpty()){
            return GatewayApi.principalScope(c.optString("server"),c.optString("pin"),currentAccountId(),pid,c.optString("username"));
        }
        return c.optString("server");
    }
    private void resetRemoteIncomingTracking(){
        activeRemoteIncoming.clear();
        handledRemoteIncomingTags.clear();
        revokedRemoteIncomingTags.clear();
    }
    private void markRemoteIncomingHandled(String tag){
        if(tag==null||tag.isEmpty())return;
        handledRemoteIncomingTags.add(tag);
        while(handledRemoteIncomingTags.size()>128){
            handledRemoteIncomingTags.remove(handledRemoteIncomingTags.iterator().next());
        }
    }
    private void cancelNotificationTag(String tag){
        if(tag==null||tag.isEmpty())return;
        NotificationSink sink=notificationSinkForTest;
        if(sink!=null)sink.onNotificationCancelled(tag);
        if(getBaseContext()==null)return;
        try{
            NotificationManager nm=getSystemService(NotificationManager.class);
            if(nm!=null)nm.cancel(tag,3);
        }catch(RuntimeException ignored){}
    }
    private void cancelNotificationTags(List<String> tags){
        if(tags==null||tags.isEmpty())return;
        for(String tag:tags){
            if(tag==null||tag.isEmpty())continue;
            String normalized=tag;
            int pipe=tag.indexOf('|');
            if(tag.startsWith("remote_missed:")&&pipe>0&&pipe+1<tag.length())normalized=tag.substring(pipe+1);
            else if(tag.startsWith("local_missed:"))normalized=tag.substring("local_missed:".length());
            cancelNotificationTag(normalized);
        }
    }
    private void dispatchOutboundNotification(String eventKey,String eventType,boolean isRemote,String title,String body){
        LocalNotificationDispatcher disp=localNotificationDispatcher;
        if(disp==null)return;
        disp.dispatchEventAsync(eventKey,eventType,isRemote,title,body,()->main.post(this::changed));
    }
    private String safeFormatTitle(int resId,String lineLabel){
        String lbl=safeLineLabel(lineLabel);
        if(getBaseContext()==null)return lbl;
        return getString(resId,lbl);
    }
    private String safeFormatSmsTitle(String sender,String lineLabel){
        String s=safeSender(sender);
        String lbl=safeLineLabel(lineLabel);
        if(getBaseContext()==null)return s+" · "+lbl;
        return getString(R.string.notify_incoming_sms_title,s,lbl);
    }
    private String formatCallerBody(String caller,String lineLabel){
        String c=safeSender(caller);
        String lbl=safeLineLabel(lineLabel);
        if(getBaseContext()==null)return "Caller: "+c+"\nLine: "+lbl;
        return getString(R.string.notify_caller_body,c,lbl);
    }
    private String safeSender(String raw){
        if(raw!=null&&!raw.trim().isEmpty())return raw.trim();
        return getBaseContext()!=null?getString(R.string.unknown):"Unknown";
    }
    private String safeLineLabel(String raw){
        if(raw!=null&&!raw.trim().isEmpty())return raw.trim();
        return getBaseContext()!=null?getString(R.string.remote_tag):"Remote";
    }
    public String connectionText(Context c){return connection.render(c);}
    public int connectionResource(){return connection.resource;}
    public boolean isReaderLinkOnline(){return readerLinkOnline;}
    public String readerStatusText(Context c){return readerStatus.render(c);}
    public String readerConnectionText(Context c){return readerConnection.render(c);}
    public JSONObject publicConfig(){return config();}
    public JSONObject publicReaders(){return readers();}
    public String sharedCardIdForReader(String readerKey){
        ReaderHub h=hub;
        return h==null?"":h.sharedCardIdForReader(readerKey,readers());
    }
    public boolean isIntentSaving(){return intentSaving();}

    private void scheduleUsbSyncRetry(boolean forceAutoConnect){
        if(destroyed)return;
        int attempt=usbSyncRetryCount.incrementAndGet();
        if(attempt>USB_SYNC_RETRY_DELAYS_MS.length){
            ScheduledFuture<?> old=usbSyncRetryTask;
            usbSyncRetryTask=null;
            if(old!=null)old.cancel(false);
            usbSyncRetryPending.set(false);
            usbSyncRetryCount.set(0);
            initialUsbSyncCompleted.set(true);
            main.post(()->{
                ensureLocalVowifiKeepaliveIfNeeded();
                changed();
            });
            return;
        }
        long delayMs=USB_SYNC_RETRY_DELAYS_MS[attempt-1];
        usbSyncRetryPending.set(true);
        initialUsbSyncCompleted.set(false);
        ScheduledFuture<?> prev=usbSyncRetryTask;
        if(prev!=null)prev.cancel(false);
        try{
            usbSyncRetryTask=loop.schedule(()->syncAttachedUsbWithArbiterInternal(forceAutoConnect),delayMs,TimeUnit.MILLISECONDS);
        }catch(RejectedExecutionException ignored){
            usbSyncRetryPending.set(false);
            initialUsbSyncCompleted.set(true);
        }
        main.post(()->{
            ensureLocalVowifiKeepaliveIfNeeded();
            changed();
        });
    }

    public void syncAttachedUsbWithArbiter(boolean forceAutoConnect){
        usbSyncRetryCount.set(0);
        syncAttachedUsbWithArbiterInternal(forceAutoConnect);
    }

    private void syncAttachedUsbWithArbiterInternal(boolean forceAutoConnect){
        final long syncEpoch=usbSyncEpoch.incrementAndGet();
        if(destroyed||arbiter==null||usbPreferences==null){
            usbSyncRetryPending.set(false);
            initialUsbSyncCompleted.set(true);
            return;
        }
        final boolean canRemoteShare=available&&online&&sharing&&hasAgentCredential()&&!config.optString("token").isEmpty();
        final Map<String,AttachedCcidInfo> attachedMap=new LinkedHashMap<>();
        try{
            List<AttachedCcidInfo> discovered=usbInventoryHost.listAttachedCcidDevices();
            if(discovered!=null){
                for(AttachedCcidInfo info:discovered){
                    if(info==null||info.readerKey.isEmpty())continue;
                    if(info.device!=null){
                        deviceIdToReaderKey.put(info.device.getDeviceId(),info.readerKey);
                        readerKeyToDevice.put(info.readerKey,info.device);
                    }
                    attachedMap.put(info.readerKey,info);
                }
            }
        }catch(RuntimeException scanFailure){
            scheduleUsbSyncRetry(forceAutoConnect);
            return;
        }

        usbSyncInFlight.incrementAndGet();
        try{
            usbArbiterIO.execute(()->{
                boolean hadFailure=false;
                try{
                    if(destroyed||usbSyncEpoch.get()!=syncEpoch)return;
                    // Detach readers no longer present
                    for(UsbReaderArbiter.ReaderSnapshot snap:arbiter.snapshots()){
                        if(snap.attached&&!attachedMap.containsKey(snap.readerKey)&&readerKeyToDevice.containsKey(snap.readerKey)){
                            readerKeyToDevice.remove(snap.readerKey);
                            try{arbiter.onDetached(snap.readerKey);}catch(Exception detachErr){hadFailure=true;}
                        }
                    }
                    for(Map.Entry<String,AttachedCcidInfo> entry:attachedMap.entrySet()){
                        String key=entry.getKey();
                        AttachedCcidInfo info=entry.getValue();
                        boolean permitted=info.permitted;
                        String label=info.label;
                        try{
                            UsbPreferences.ReaderPref pref=usbPreferences.getReaderPref(key,label);
                            UsbPreferences.TargetMode target=UsbPreferences.resolveTargetMode(pref,canRemoteShare);
                            UsbReaderArbiter.OwnerMode desired=target==UsbPreferences.TargetMode.REMOTE_SHARED
                                ?UsbReaderArbiter.OwnerMode.REMOTE_SHARED:UsbReaderArbiter.OwnerMode.LOCAL_OWNED;
                            UsbReaderArbiter.ReaderSnapshot snap=arbiter.snapshot(key);
                            boolean needsAttach=snap==null||snap.state==UsbReaderArbiter.ReaderState.DETACHED
                                ||snap.state==UsbReaderArbiter.ReaderState.ACQUIRING_USB
                                ||snap.state==UsbReaderArbiter.ReaderState.ERROR_RECOVERY;
                            if(needsAttach){
                                if(!pref.autoConnect&&!forceAutoConnect)continue;
                                arbiter.onAttached(key,pref.label.isEmpty()?label:pref.label,permitted,desired);
                                if(permitted){
                                    UsbReaderArbiter.ReaderSnapshot after=arbiter.snapshot(key);
                                    if(after==null||after.state==UsbReaderArbiter.ReaderState.ERROR_RECOVERY
                                            ||after.state==UsbReaderArbiter.ReaderState.DETACHED){
                                        hadFailure=true;
                                    }
                                }
                            }else if(permitted&&((pref.preferredMode==UsbPreferences.PreferredMode.AUTO&&snap.ownerMode!=desired)
                                    ||(snap.state==UsbReaderArbiter.ReaderState.REMOTE_SHARED&&!canRemoteShare))){
                                arbiter.switchMode(key,desired,false);
                            }
                        }catch(Exception attachErr){
                            hadFailure=true;
                        }
                    }
                }finally{
                    if(!destroyed&&usbSyncEpoch.get()==syncEpoch){
                        if(hadFailure){
                            scheduleUsbSyncRetry(forceAutoConnect);
                        }else{
                            usbSyncRetryPending.set(false);
                            usbSyncRetryCount.set(0);
                            ScheduledFuture<?> old=usbSyncRetryTask;
                            usbSyncRetryTask=null;
                            if(old!=null)old.cancel(false);
                            initialUsbSyncCompleted.set(true);
                            main.post(()->{
                                ensureLocalVowifiKeepaliveIfNeeded();
                                changed();
                            });
                        }
                    }
                    usbSyncInFlight.decrementAndGet();
                }
            });
        }catch(RejectedExecutionException ignored){
            usbSyncInFlight.decrementAndGet();
            usbSyncRetryPending.set(false);
            initialUsbSyncCompleted.set(true);
        }
    }

    public void switchReaderMode(String readerKey,UsbReaderArbiter.OwnerMode targetMode,boolean force,
                                 java.util.function.Consumer<UsbReaderArbiter.ReaderSnapshot> onSuccess,
                                 java.util.function.Consumer<Exception> onError){
        if(arbiter==null)return;
        usbArbiterIO.execute(()->{
            try{
                if(targetMode==UsbReaderArbiter.OwnerMode.REMOTE_SHARED){
                    if(isMemberRole()){
                        throw new IllegalStateException(getBaseContext()!=null?getString(R.string.error_owner_required):"owner_required");
                    }
                    if(!available||api==null||!online()){
                        throw new IllegalStateException(getString(R.string.connect_first));
                    }
                    if(!sharing){
                        main.post(()->shareReaders(true));
                    }
                }
                UsbReaderArbiter.ReaderSnapshot snap=arbiter.switchMode(readerKey,targetMode,force);
                if(usbPreferences!=null){
                    UsbPreferences.ReaderPref prev=usbPreferences.getReaderPref(readerKey,snap.label);
                    usbPreferences.saveReaderPref(prev.withPreferredMode(
                        targetMode==UsbReaderArbiter.OwnerMode.REMOTE_SHARED
                            ?UsbPreferences.PreferredMode.REMOTE:UsbPreferences.PreferredMode.LOCAL));
                }
                main.post(()->{changed();if(onSuccess!=null)onSuccess.accept(snap);});
            }catch(Exception failure){
                main.post(()->{if(onError!=null)onError.accept(failure);});
            }
        });
    }

    public void resetUsbReader(String readerKey,boolean force,
                               java.util.function.Consumer<UsbReaderArbiter.ReaderSnapshot> onSuccess,
                               java.util.function.Consumer<Exception> onError){
        if(arbiter==null)return;
        usbArbiterIO.execute(()->{
            try{
                UsbReaderArbiter.ReaderSnapshot snap=arbiter.resetReader(readerKey,force);
                main.post(()->{changed();if(onSuccess!=null)onSuccess.accept(snap);});
            }catch(Exception failure){
                main.post(()->{if(onError!=null)onError.accept(failure);});
            }
        });
    }

    static String agentCapabilitiesFor(boolean shareEnabled,boolean publishLocalLinesEnabled){
        StringBuilder sb=new StringBuilder();
        if(shareEnabled)sb.append(Link.DEFAULT_AGENT_CAPABILITIES);
        if(publishLocalLinesEnabled){
            if(sb.length()>0)sb.append(',');
            sb.append(Link.CAP_HOSTED_TELEPHONY).append(',').append(Link.CAP_WEBRTC_MEDIA);
        }
        return sb.toString();
    }

    static JSONObject hostedOnlyTopology(){
        return Json.obj(
            "reader_condition","ready",
            "readers",new JSONArray(),
            "modem_condition","disabled"
        );
    }

    static JSONObject buildDeniedHardwareResponse(String kind,JSONObject envelope){
        JSONObject failure=Json.obj("kind","rejected","code","host_only","retryable",false);
        if("aka_request".equals(kind)){
            JSONObject req=Json.object(envelope,"aka_request");
            return Json.obj(
                "operation_id",req.optString("operation_id"),
                "session_generation",req.optString("session_generation"),
                "failure",failure
            );
        }
        if("reader_readback_request".equals(kind)){
            JSONObject req=Json.object(envelope,"reader_readback_request");
            JSONObject resp=Json.obj(
                "operation_id",req.optString("operation_id"),
                "process_generation",req.optString("process_generation"),
                "reader_name",req.optString("reader_name"),
                "card_id",req.optString("card_id"),
                "sim_session_generation",req.optString("sim_session_generation"),
                "state","failed",
                "error_code","host_only"
            );
            String scope=req.optString("scope");
            if(!scope.isEmpty()){try{resp.put("scope",scope);}catch(JSONException ignored){}}
            return resp;
        }
        if("euicc_profile_request".equals(kind)){
            JSONObject req=Json.object(envelope,"euicc_profile_request");
            return Json.obj(
                "operation_id",req.optString("operation_id"),
                "session_generation",req.optString("session_generation"),
                "eid",req.optString("eid"),
                "iccid",req.optString("iccid"),
                "action",req.optString("action"),
                "changed",false,
                "failure",failure
            );
        }
        if("euicc_download_request".equals(kind)){
            JSONObject req=Json.object(envelope,"euicc_download_request");
            return Json.obj(
                "operation_id",req.optString("operation_id"),
                "session_generation",req.optString("session_generation"),
                "eid",req.optString("eid"),
                "action",req.optString("action"),
                "failure",failure
            );
        }
        if("euicc_discovery_request".equals(kind)){
            JSONObject req=Json.object(envelope,"euicc_discovery_request");
            return Json.obj(
                "operation_id",req.optString("operation_id"),
                "session_generation",req.optString("session_generation"),
                "eid",req.optString("eid"),
                "failure",failure
            );
        }
        if("euicc_notification_request".equals(kind)){
            JSONObject req=Json.object(envelope,"euicc_notification_request");
            return Json.obj(
                "operation_id",req.optString("operation_id"),
                "session_generation",req.optString("session_generation"),
                "eid",req.optString("eid"),
                "failure",failure
            );
        }
        return null;
    }

    private static String responseKindForRequest(String kind){
        if(kind==null||!kind.endsWith("_request"))return "";
        return kind.substring(0,kind.length()-"_request".length())+"_response";
    }

    private void denyHardwareRpc(Link owner,long generation,String kind,String requestID,JSONObject envelope){
        if(owner==null||requestID==null||!requestID.matches("[A-Za-z0-9_.:-]{1,128}"))return;
        String respKind=responseKindForRequest(kind);
        JSONObject payload=buildDeniedHardwareResponse(kind,envelope);
        if(respKind.isEmpty()||payload==null)return;
        owner.respondEnvelope(generation,respKind,requestID,respKind,payload);
    }

    private void startReaderLink(){
        reconcileAgentLinks(true);
    }

    /**
     * Authoritative 4-state (share, publishLocalLines) connection & ReaderHub matrix:
     * - (false, false): /v1/agent/ws closed, zero ReaderHub.
     * - (false, true):  /v1/agent/ws open with hosted-telephony-v1, empty Topology.Readers,
     *                   ZERO ReaderHub creation, ZERO OMAPI probing, explicit hardware RPC denial.
     * - (true, false):  existing reader sharing behavior intact (reader-readback-v1,reader-sim-identity-v1).
     * - (true, true):   existing reader sharing behavior intact + hosted-telephony-v1 advertised.
     */
    void reconcileAgentLinks(boolean forceReopenLink){
        boolean hasCred=hasAgentCredential();
        boolean wantShare=!destroyed&&available&&api!=null&&sharing&&hasCred;
        boolean wantPublish=!destroyed&&available&&api!=null&&publishLocalLines&&hasCred;

        // 1. ReaderHub & readerEpoch strictly owned by share (NEVER created when share=false).
        if(!wantShare){
            readerEpoch++;scanOwner.set(null);readerLinkOnline=false;
            lastReaders=recoveringReaders();lastReaderAt=0;
            readerUSBFailures=Collections.emptyMap();readerRecoveryEvent.set(false);
            ReaderHub old=hub;hub=null;
            if(old!=null)readerIO.execute(old::close);
        }else{
            if(hub==null||hub.closed){
                hub=new ReaderHub(this);
                hub.setRemoteCardPolicy(new ReaderHub.RemoteCardPolicy(){
                    @Override public boolean isRemoteAllowed(UsbDevice device,String readerKey){
                        UsbReaderArbiter current=arbiter;
                        if(current==null)return true;
                        UsbReaderArbiter.ReaderSnapshot snap=current.snapshot(readerKey);
                        return snap!=null&&snap.state==UsbReaderArbiter.ReaderState.REMOTE_SHARED;
                    }
                    @Override public UsbReaderArbiter.CardTransport borrowTransport(String readerKey){
                        UsbReaderArbiter current=arbiter;
                        return current==null?null:current.currentTransport(readerKey);
                    }
                    @Override public UsbReaderArbiter.ApduLease acquireRemoteLease(String readerKey,String owner,long timeoutMs)throws Exception{
                        UsbReaderArbiter current=arbiter;
                        if(current==null)throw new java.io.IOException("USB arbiter unavailable");
                        return current.acquireApduLease(readerKey,owner,UsbReaderArbiter.ApduClass.VOWIFI_AUTH,UsbReaderArbiter.OwnerMode.REMOTE_SHARED,timeoutMs);
                    }
                    @Override public UsbReaderArbiter.CardTransport resetRemoteTransport(String readerKey)throws Exception{
                        UsbReaderArbiter current=arbiter;
                        if(current==null)throw new java.io.IOException("USB arbiter unavailable");
                        return current.resetRemoteTransport(readerKey);
                    }
                });
                hub.setOmapiSlotExclusionPolicy(readerName->{
                    com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
                    return plc!=null&&plc.isOmapiSlotExcluded(readerName);
                });
            }
            lastReaders=recoveringReaders();lastReaderAt=0;
            readerUSBFailures=Collections.emptyMap();
            scanOwner.set(null);
        }

        // 2. /v1/agent/ws Link & agentEpoch (independent from readerEpoch).
        if(!wantShare&&!wantPublish){
            agentEpoch++;
            boolean wasOnline=agentLinkOnline;
            agentLinkOnline=false;readerLinkOnline=false;
            Link oldLink=agent;agent=null;
            stopHostedRefreshLoop();
            if(oldLink!=null){
                closeAgentLinkWithOptionalWithdraw(oldLink,wasOnline);
            }
            return;
        }
        String desiredCaps=agentCapabilitiesFor(wantShare,wantPublish);
        if(!forceReopenLink&&agent!=null&&desiredCaps.equals(agent.capabilities())){
            if(wantShare){
                readerLinkOnline=agentLinkOnline;
                if(agentLinkOnline)publishReaderHealth();
                refreshReaders();
            }else if(agentLinkOnline){
                publishHostedOnlyHealth();
            }
            if(wantPublish&&agentLinkOnline&&agent.hostedTelephony()){
                publishHostedLineReport(false);
                flushHostedTelephonyEvents(false);
                startHostedRefreshLoop(agent,agentEpoch);
            }
            return;
        }
        boolean prevOnline=agentLinkOnline;
        Link oldLink=agent;agent=null;
        stopHostedRefreshLoop();
        if(oldLink!=null){
            closeAgentLinkWithOptionalWithdraw(oldLink,prevOnline&&!wantPublish);
        }
        final long aEpoch=++agentEpoch;
        final long rEpoch=wantShare?++readerEpoch:readerEpoch;
        agentLinkOnline=false;readerLinkOnline=false;
        if(wantShare)readerConnection=UiText.of(R.string.link_connecting);
        Link created=new Link(api,loop,"/v1/agent/ws",config.optString("agent_id"),config.optString("agent_token"),process,desiredCaps,new Link.Events(){
            public void state(int label,boolean connected){
                if(aEpoch!=agentEpoch||(!sharing&&!publishLocalLines))return;
                agentLinkOnline=connected;
                boolean shareActive=sharing&&hub!=null&&rEpoch==readerEpoch;
                readerLinkOnline=connected&&shareActive;
                if(sharing){readerConnection=UiText.of(label);readerStatus=readerConnection;}
                if(connected){
                    if(shareActive){publishReaderHealth();readerEnvironmentChanged();}
                    else if(!sharing&&publishLocalLines){publishHostedOnlyHealth();}
                    Link cur=agent;
                    if(publishLocalLines&&cur!=null&&cur.hostedTelephony()){
                        resetHostedConnectionTracking();
                        publishHostedLineReport(true);
                        flushHostedTelephonyEvents(true);
                        triggerPhoneLinkSmsCatchUp();
                        startHostedRefreshLoop(cur,aEpoch);
                    }
                }else{
                    stopHostedRefreshLoop();
                    resetHostedConnectionTracking();
                }
                changed();
            }
            public void message(JSONObject message){
                if(aEpoch!=agentEpoch||(!sharing&&!publishLocalLines))return;
                final Link owner=agent;if(owner==null)return;
                final long generation=owner.generation();
                String kind=message.optString("kind");
                String requestID=message.optString("request_id");
                if("hosted_line_ack".equals(kind)){
                    handleHostedLineAck(message);
                    return;
                }
                if("telephony_event_ack".equals(kind)){
                    handleTelephonyEventAck(message);
                    return;
                }
                if("telephony_request".equals(kind)){
                    handleTelephonyRequest(owner,aEpoch,generation,requestID,message);
                    return;
                }
                if("media_signal".equals(kind)){
                    handleMediaSignal(owner,aEpoch,generation,message);
                    return;
                }
                if("aka_request".equals(kind)){
                    final ReaderHub device=hub;
                    if(!sharing||device==null||rEpoch!=readerEpoch){
                        denyHardwareRpc(owner,generation,kind,requestID,message);
                        return;
                    }
                    readerIO.execute(()->{
                        if(aEpoch!=agentEpoch||rEpoch!=readerEpoch||!sharing||hub!=device||agent!=owner||destroyed){
                            denyHardwareRpc(owner,generation,kind,requestID,message);
                            return;
                        }
                        JSONObject answer=device.authenticate(Json.object(message,"aka_request"));
                        owner.respond(generation,requestID,answer);
                    });
                }else if("reader_readback_request".equals(kind)){
                    if(!requestID.matches("[A-Za-z0-9_.:-]{1,128}"))return;
                    final ReaderHub device=hub;
                    if(!sharing||device==null||rEpoch!=readerEpoch){
                        denyHardwareRpc(owner,generation,kind,requestID,message);
                        return;
                    }
                    final long deadline=SystemClock.elapsedRealtime()+15000;
                    final JSONObject request=Json.object(message,"reader_readback_request");
                    java.util.function.BooleanSupplier localOwner=()->aEpoch==agentEpoch&&rEpoch==readerEpoch&&hub==device&&agent==owner&&available&&sharing&&!destroyed;
                    java.util.function.BooleanSupplier current=()->localOwner.getAsBoolean()&&owner.readerCurrent(generation);
                    readerIO.execute(()->{
                        if(!localOwner.getAsBoolean()){
                            denyHardwareRpc(owner,generation,kind,requestID,message);
                            return;
                        }
                        if(!owner.readerSIMIdentity()){
                            owner.respondReadback(generation,requestID,()->current.getAsBoolean()?Json.obj(
                                "scope",request.optString("scope"),"operation_id",request.optString("operation_id"),
                                "process_generation",request.optString("process_generation"),"reader_name",request.optString("reader_name"),
                                "card_id",request.optString("card_id"),"sim_session_generation",request.optString("sim_session_generation"),
                                "state","failed","error_code","reader_readback_scope_unsupported"):null);
                            return;
                        }
                        ReaderHub.Readback observation=device.readback(request,process,deadline,current);
                        Runnable withdraw=()->{
                            if(!localOwner.getAsBoolean())return;
                            JSONObject remaining=observation.withdraw(lastReaders);
                            if(remaining!=lastReaders){lastReaders=remaining;publishReaderHealth();changed();}
                        };
                        main.post(()->{
                            withdraw.run();
                            if(!current.getAsBoolean())return;
                            if(observation.facts!=null&&observation.current()){
                                lastReaders=observation.facts;lastReaderAt=observation.observedAt;owner.health(observation.facts,observation::current);changed();
                            }
                            owner.respondReadback(generation,requestID,()->{
                                if(!current.getAsBoolean())return null;
                                if(observation.identityLost())main.post(withdraw);
                                return observation.response();
                            });
                        });
                    });
                }else if("euicc_profile_request".equals(kind)
                        ||"euicc_download_request".equals(kind)
                        ||"euicc_discovery_request".equals(kind)
                        ||"euicc_notification_request".equals(kind)){
                    // Android never exposes remote eUICC hardware mutation; always fail closed.
                    denyHardwareRpc(owner,generation,kind,requestID,message);
                }
            }
        });
        agent=created;
        created.connect();
        if(wantShare)refreshReaders();
    }

    private void publishHostedOnlyHealth(){
        Link link=agent;long aEpoch=agentEpoch;
        if(link==null||sharing||!publishLocalLines)return;
        link.health(AgentService::hostedOnlyTopology,
            ()->aEpoch==agentEpoch&&agent==link&&available&&!sharing&&publishLocalLines&&!destroyed);
    }
    void setHostedRefreshIntervalMsForTest(long intervalMs){
        this.hostedRefreshIntervalMs=Math.max(20L,intervalMs);
    }
    String processGeneration(){return process;}
    long currentHostedPublicationRevision(){
        synchronized(hostedStateLock){return lastHostedReportRevision;}
    }
    public HostedTelephonyWire.HostedLineAckStatus hostedLineAckStatus(){return hostedLineAck;}
    public boolean hasHostedLineProblem(){
        HostedTelephonyWire.HostedLineAckStatus ack=hostedLineAck;
        return ack!=null&&(ack.hasConflict||ack.hasRejection);
    }
    public String hostedLineStatusSummary(Context c){
        HostedTelephonyWire.HostedLineAckStatus ack=hostedLineAck;
        if(ack==null||c==null)return "";
        if(ack.hasConflict){
            String code=ack.primaryProblemCode.isEmpty()?"card_identity_ambiguous":ack.primaryProblemCode;
            return c.getString(R.string.hosted_line_status_conflict,code);
        }
        if(ack.hasRejection){
            String code=ack.primaryProblemCode.isEmpty()?"hosted_line_rejected":ack.primaryProblemCode;
            return c.getString(R.string.hosted_line_status_rejected,code);
        }
        return "";
    }
    String hostLabelForHostedLine(){
        JSONObject c=config;
        if(c!=null){
            String explicit=c.optString("host_label").trim();
            if(!explicit.isEmpty())return HostedTelephonyWire.truncateUtf8(explicit,128);
            String label=c.optString("agent_label").trim();
            if(!label.isEmpty())return HostedTelephonyWire.truncateUtf8(label,128);
            String id=c.optString("agent_id").trim();
            if(!id.isEmpty())return HostedTelephonyWire.truncateUtf8(id,128);
        }
        return "Android Agent";
    }
    private void cleanupOrphanedPhoneLinkPrepareCallIds(Set<String> callIds){
        if(callIds==null||callIds.isEmpty()||destroyed)return;
        final com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        if(plc==null)return;
        final List<String> candidates=new ArrayList<>(callIds);
        try{
            hostedLeaseIO.execute(()->{
                if(destroyed)return;
                for(String cid:candidates){
                    if(cid==null||cid.isEmpty())continue;
                    final boolean shouldHangup;
                    synchronized(phoneLinkMediaClaimLock){
                        shouldHangup=phoneLinkCallIds.contains(cid)
                            &&!cid.equals(activePhoneLinkCallId)
                            &&!hostedVoice.isActiveRemoteCall(cid)
                            &&!hostedVoice.hasPreparedSessionForCall(cid)
                            &&!hasInFlightPhoneLinkPrepareLocked(cid);
                    }
                    if(shouldHangup){
                        plc.hangupVoiceCall(cid,"media_stopped");
                    }
                }
            });
        }catch(RejectedExecutionException ignored){}
    }
    private void resetHostedConnectionTracking(){
        synchronized(hostedStateLock){
            hostedPublishedOnCurrentLink=false;
            lastHostedReportJson="";
        }
        hostedLineAck=null;
        hostedEventLastSentMs.clear();
        hostedEventPermanentRejects.clear();
        cleanupOrphanedPhoneLinkPrepareCallIds(hostedVoice.closeAllPrepared());
    }
    private void stopHostedRefreshLoop(){
        ScheduledFuture<?> task=hostedRefreshTask;
        hostedRefreshTask=null;
        if(task!=null)task.cancel(false);
    }
    private void startHostedRefreshLoop(Link owner,long aEpoch){
        stopHostedRefreshLoop();
        if(destroyed||owner==null)return;
        try{
            hostedRefreshTask=loop.scheduleWithFixedDelay(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner||!agentLinkOnline||!owner.hostedTelephony()){
                    if(destroyed||aEpoch!=agentEpoch||agent!=owner)stopHostedRefreshLoop();
                    return;
                }
                boolean forceHeartbeat=true;
                if(!screenInteractive&&!hasAnyActiveCall()&&lastHostedReportSentNanos!=0L){
                    long elapsedMs=(System.nanoTime()-lastHostedReportSentNanos)/1_000_000L;
                    if(elapsedMs<HOSTED_REFRESH_SCREEN_OFF_MIN_MS){
                        forceHeartbeat=false;
                    }
                }
                publishHostedLineReport(forceHeartbeat);
                flushHostedTelephonyEvents(false);
            },hostedRefreshIntervalMs,hostedRefreshIntervalMs,TimeUnit.MILLISECONDS);
        }catch(RejectedExecutionException ignored){}
    }
    private void closeAgentLinkWithOptionalWithdraw(Link link,boolean shouldWithdraw){
        if(link==null)return;
        boolean hadPublished;
        synchronized(hostedStateLock){hadPublished=hostedPublishedOnCurrentLink;}
        if(shouldWithdraw&&hadPublished&&link.hostedTelephony()){
            long rev=hostedPublicationRevision.incrementAndGet();
            synchronized(hostedStateLock){
                lastHostedReportSignature="withdrawn";
                lastHostedReportJson="";
                lastHostedReportRevision=rev;
                hostedPublishedOnCurrentLink=false;
            }
            JSONObject env=HostedTelephonyWire.buildWithdrawalEnvelope(process,rev);
            resetHostedConnectionTracking();
            if(env!=null){
                link.sendEnvelopeAndClose(link.generation(),env);
                return;
            }
        }
        resetHostedConnectionTracking();
        link.close();
    }
    void publishHostedLineReport(boolean forceHeartbeat){
        Link link=agent;
        long aEpoch=agentEpoch;
        if(destroyed||!available||!publishLocalLines||link==null||!agentLinkOnline||!link.hostedTelephony())return;
        LocalVowifiController lv=localVowifi;
        LocalVowifiController.HostedLineSnapshot snap=lv==null?null:lv.hostedLineSnapshot();
        boolean lvPublishable=snap!=null&&snap.publishable;
        String lvCardId=lvPublishable?snap.cardId:"";

        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        List<com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine> plLines=plc==null
            ?Collections.emptyList():plc.publishableLinesExcluding(lvCardId);
        boolean publishable=lvPublishable||!plLines.isEmpty();
        StringBuilder sigBuilder=new StringBuilder();
        if(lvPublishable)sigBuilder.append("lv:").append(snap.structuralSignature());
        for(com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine pl:plLines){
            if(sigBuilder.length()>0)sigBuilder.append(';');
            sigBuilder.append("pl:").append(pl.structuralSignature());
        }
        String sig=publishable?sigBuilder.toString():"withdrawn";
        final long rev;
        final boolean stateChanged;
        final String cachedJson;
        synchronized(hostedStateLock){
            if(!publishable&&!hostedPublishedOnCurrentLink){
                return;
            }
            stateChanged=lastHostedReportRevision==0L||!sig.equals(lastHostedReportSignature);
            if(!stateChanged&&!forceHeartbeat)return;
            if(stateChanged){
                rev=hostedPublicationRevision.incrementAndGet();
                lastHostedReportSignature=sig;
                lastHostedReportRevision=rev;
                lastHostedReportJson="";
                cachedJson="";
            }else{
                rev=lastHostedReportRevision;
                cachedJson=lastHostedReportJson;
            }
            hostedPublishedOnCurrentLink=publishable;
        }
        if(stateChanged&&!plLines.isEmpty()){
            // Pre-enumeration guardrail: synchronously drain excluded OMAPI slots & flush topology
            // BEFORE publishing PhoneLink HostedLine entries (prevents transient duplicate-ICCID conflict!).
            ReaderHub h=hub;
            if(h!=null&&h.drainExcludedOmapiSlots()){
                lastReaders=h.topology();
                if(sharing&&agentLinkOnline)publishReaderHealth();
            }
        }
        if(aEpoch!=agentEpoch||agent!=link)return;
        if(!stateChanged&&!cachedJson.isEmpty()){
            lastHostedReportSentNanos=System.nanoTime();
            link.sendRawEnvelope(link.generation(),cachedJson);
            return;
        }
        JSONObject env=HostedTelephonyWire.buildHostedLineReportEnvelope(process,rev,snap,plLines,hostLabelForHostedLine());
        if(env!=null){
            String serialized=env.toString();
            synchronized(hostedStateLock){
                if(rev==lastHostedReportRevision&&sig.equals(lastHostedReportSignature)){
                    lastHostedReportJson=serialized;
                }
            }
            lastHostedReportSentNanos=System.nanoTime();
            link.sendRawEnvelope(link.generation(),serialized);
        }
    }
    void handleHostedLineAck(JSONObject envelope){
        HostedTelephonyWire.HostedLineAckStatus parsed=HostedTelephonyWire.parseHostedLineAck(
            Json.object(envelope,"hosted_line_ack"),process);
        if(parsed==null)return;
        HostedTelephonyWire.HostedLineAckStatus prev=hostedLineAck;
        if(prev!=null&&parsed.publicationRevision<prev.publicationRevision)return;
        hostedLineAck=parsed;
        changed();
    }
    void handleTelephonyRequest(Link owner,long aEpoch,long generation,String requestID,JSONObject envelope){
        if(owner==null||requestID==null||!HostedTelephonyWire.isValidIdentifier(requestID))return;
        final JSONObject req=Json.object(envelope,"telephony_request");
        if(req.length()==0)return;
        if(destroyed||!available||!publishLocalLines||!owner.hostedTelephony()){
            JSONObject resp=HostedTelephonyWire.buildTelephonyResponse(
                requestID,req,false,null,"",null,"",
                HostedTelephonyWire.buildRemoteError("rejected","host_only",false));
            if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            return;
        }
        final String action=req.optString("action").trim();
        final LocalVowifiController lv=localVowifi;
        final long currentPubRev;
        synchronized(hostedStateLock){currentPubRev=lastHostedReportRevision;}
        final String expectedAgentId=config==null?"":config.optString("agent_id").trim();

        // Check if this telephony_request targets an active PhoneLink Companion internal-SIM line.
        final String reqCardId=req.optString("card_id").trim();
        final com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        final LocalVowifiController.HostedLineSnapshot lvCheckSnap=lv==null?null:lv.hostedLineSnapshot();
        final boolean isLvCard=lvCheckSnap!=null&&lvCheckSnap.publishable&&reqCardId.equals(lvCheckSnap.cardId);
        final com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine plLine=
            (!isLvCard&&plc!=null)?plc.findLineByCardId(reqCardId):null;
        if(plLine!=null){
            handlePhoneLinkTelephonyRequest(owner,aEpoch,generation,requestID,req,plc,plLine,expectedAgentId,currentPubRev);
            return;
        }

        // Prioritize renew_lease and observe_status on dedicated hostedLeaseIO so slow dial/answer/SMS
        // JNI work on io can NEVER starve 5 s lease renewals!
        if("renew_lease".equals(action)){
            hostedLeaseIO.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,"","",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                LocalVowifiController.HostedLineSnapshot liveSnap=lv==null?null:lv.hostedLineSnapshot();
                String fenceErr=HostedTelephonyWire.verifyFenceMatchesLive(req,expectedAgentId,process,currentPubRev,liveSnap);
                if(!fenceErr.isEmpty()){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,"","",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("conflict",fenceErr,false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                String callId=req.optString("call_id").trim();
                long renewalSeq=req.optLong("renewal_seq",0L);
                int ttlSec=req.optInt("lease_ttl_seconds",15);
                HostedVoiceSessionManager.RenewResult rr=hostedVoice.renewLease(callId,renewalSeq,ttlSec);
                JSONObject failure=rr.accepted?null:HostedTelephonyWire.buildRemoteError(rr.failureKind,rr.failureCode,false);
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,rr.accepted,callId,"",null,null,null,
                    rr.accepted?"active":"", "",null,null,"",
                    rr.accepted?rr.renewalSeq:0L,rr.accepted?rr.leaseExpiresAtMs:0L,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("observe_status".equals(action)){
            hostedLeaseIO.execute(()->{
                LocalVowifiController.HostedLineSnapshot liveSnap=lv==null?null:lv.hostedLineSnapshot();
                String fenceErr=HostedTelephonyWire.verifyFenceMatchesLive(req,expectedAgentId,process,currentPubRev,liveSnap);
                if(!fenceErr.isEmpty()){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,"","",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("conflict",fenceErr,false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                boolean vr=liveSnap.voiceReady&&!hostedVoice.isQuarantined();
                String block=hostedVoice.isQuarantined()?"ending_unknown":liveSnap.blockingReason;
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,true,"","",null,null,null,"",
                    liveSnap.presenceState,liveSnap.smsReady,vr,block,0L,0L,null);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }

        final LocalVowifiController.HostedLineSnapshot liveSnap=lv==null?null:lv.hostedLineSnapshot();
        String fenceErr=HostedTelephonyWire.verifyFenceMatchesLive(req,expectedAgentId,process,currentPubRev,liveSnap);
        if(!fenceErr.isEmpty()){
            JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                requestID,req,false,"","",null,null,null,"","",null,null,"",0L,0L,
                HostedTelephonyWire.buildRemoteError("conflict",fenceErr,false));
            if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            return;
        }

        final JSONObject fence=Json.object(req,"fence");
        final String opId=req.optString("operation_id").trim();
        final String cardId=req.optString("card_id").trim();
        final String rtId=fence.optString("runtime_id").trim();
        final String rtGen=fence.optString("runtime_generation").trim();
        final long owGen=fence.optLong("reader_ownership_generation",0L);
        final long insGen=fence.optLong("sim_session_generation",0L);

        if("send_sms".equals(action)){
            final String msgId=req.optString("message_id").trim();
            final String recipient=req.optString("recipient");
            final String body=req.optString("body");
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner){
                    JSONObject resp=HostedTelephonyWire.buildTelephonyResponse(
                        requestID,req,false,null,"",null,"",
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                LocalVowifiController.HostedSmsExecution exec=lv.executeHostedSendSms(
                    opId,msgId,cardId,rtId,rtGen,owGen,insGen,recipient,body);
                JSONObject smsResult=exec.hasSmsResult
                    ?HostedTelephonyWire.buildSmsResult(opId,msgId,exec):null;
                JSONObject failure=(!exec.accepted&&!exec.failureCode.isEmpty())
                    ?HostedTelephonyWire.buildRemoteError(exec.failureKind,exec.failureCode,exec.retryable):null;
                JSONObject resp=HostedTelephonyWire.buildTelephonyResponse(
                    requestID,req,exec.accepted,smsResult,"",null,"",failure);
                if(resp!=null){
                    owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                }
            });
            return;
        }

        if("prepare_media".equals(action)){
            final String mediaSessionId=req.optString("media_session_id").trim();
            final String mediaToken=req.optString("media_token");
            final String callId=req.optString("call_id").trim();
            final JSONObject audioFmt=req.optJSONObject("audio_format");
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner||lv==null){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                if(!HostedTelephonyWire.isValidHostedAudioFormat(audioFmt)){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("rejected","unsupported_audio_format",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                if(hostedVoice.isQuarantined()||!liveSnap.voiceReady){
                    String code=hostedVoice.isQuarantined()?"ending_unknown":"voice_unavailable";
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,code,0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready",code,false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                HeadlessNetworkAudioBridge bridge=null;
                try{
                    hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    long rtHandle=lv.currentRuntimeHandle();
                    HeadlessNetworkAudioBridge.UplinkSink sink=lv.currentUplinkSinkForHandle(rtHandle,()->{
                        String activeCid=hostedVoice.activeLeaseCallId();
                        if(!activeCid.isEmpty())hostedVoice.recordPeerMedia(activeCid);
                    });
                    bridge=openHeadlessMediaBridge(mediaSessionId,mediaToken,sink,()->{
                        hostedVoice.stopPrepared(mediaSessionId);
                    });
                    bridge.connectAndAwaitReady(10_000L);
                    hostedVoice.registerPrepared(mediaSessionId,callId,bridge);
                    ensureHostedVoiceWatchdogStarted();
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,true,callId,mediaSessionId,null,null,null,"preparing","",null,true,"",0L,0L,null);
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                }catch(Exception ex){
                    if(bridge!=null)bridge.close();
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("transport","prepare_media_failed",true));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                }
            });
            return;
        }

        if("stop_media".equals(action)){
            final String mediaSessionId=req.optString("media_session_id").trim();
            final String callId=req.optString("call_id").trim();
            hostedLeaseIO.execute(()->{
                hostedVoice.stopPrepared(mediaSessionId);
                hostedVoice.closeWebRtcHostSession(mediaSessionId);
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,true,callId,mediaSessionId,null,null,null,"stopped","",null,null,"",0L,0L,null);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }

        if("dial".equals(action)){
            final String callId=req.optString("call_id").trim();
            final String mediaSessionId=req.optString("media_session_id").trim();
            final String callee=req.optString("callee");
            final int ttlSec=req.optInt("lease_ttl_seconds",15);
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner||lv==null){
                    hostedVoice.stopPrepared(mediaSessionId);
                    hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                SelectedHostedMedia selected=claimWinningHostedMedia(mediaSessionId);
                HeadlessNetworkAudioBridge headless=selected.headless;
                HostedVoiceSessionManager.WebRtcHostSession rtcSess=selected.rtcSess;
                if(headless==null&&rtcSess==null){
                    LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                        false,callId,"rejected",0,"not_ready","media_not_prepared","Prepared media session not found",false);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,
                        HostedTelephonyWire.buildDialResult(opId,callId,mediaSessionId,failExec),
                        null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","media_not_prepared",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                LocalVowifiController.HostedVoiceExecution exec;
                if(headless!=null){
                    exec=lv.dialHosted(callId,cardId,rtId,rtGen,owGen,insGen,callee,headless,"hosted-dial:"+callId);
                }else{
                    final HostedVoiceSessionManager.WebRtcHostSession liveRtc=rtcSess;
                    exec=lv.dialHostedWebRtc(callId,cardId,rtId,rtGen,owGen,insGen,callee,
                        ()->webRtcEngineClient.promoteLive(liveRtc.webrtcHandle),
                        ()->hostedVoice.closeWebRtcHostSession(mediaSessionId),
                        "hosted-dial:"+callId);
                }
                long leaseExpMs=0L;
                String callPhase="";
                if(exec.accepted){
                    LocalVowifiController.ActiveCall cur=lv.state().activeCall;
                    boolean isActive=cur!=null&&exec.callId.equals(cur.callId)&&"ACTIVE".equals(cur.phase);
                    leaseExpMs=hostedVoice.admitRemoteLease(exec.callId,mediaSessionId,isActive?"active":"dialing",ttlSec);
                    callPhase=isActive?"active":"dialing";
                    ensureHostedVoiceWatchdogStarted();
                }else if(exec.endingUnknown){
                    hostedVoice.enterQuarantine(exec.callId);
                    callPhase="ending_unknown";
                    ensureHostedVoiceWatchdogStarted();
                    publishHostedLineReport(false);
                }
                JSONObject dialResult=HostedTelephonyWire.buildDialResult(opId,exec.callId,mediaSessionId,exec);
                JSONObject failure=(!exec.accepted&&!exec.failureCode.isEmpty())
                    ?HostedTelephonyWire.buildRemoteError(exec.failureKind,exec.failureCode,false):null;
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,exec.accepted,exec.callId,mediaSessionId,null,
                    dialResult,null,callPhase,"",null,null,"",
                    exec.accepted?1L:0L,leaseExpMs,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }

        if("answer".equals(action)){
            final String callId=req.optString("call_id").trim();
            final String mediaSessionId=req.optString("media_session_id").trim();
            final int ttlSec=req.optInt("lease_ttl_seconds",15);
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner||lv==null){
                    hostedVoice.stopPrepared(mediaSessionId);
                    hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                // Check local-user-wins BEFORE claiming media so answered_elsewhere never leaks prepared bridges!
                LocalVowifiController.ActiveCall existing=lv.state().activeCall;
                if(existing!=null&&!existing.isRemoteCoreHosted()&&callId.equals(existing.callId)){
                    hostedVoice.stopPrepared(mediaSessionId);
                    hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    LocalVowifiController.HostedVoiceExecution elseExec=new LocalVowifiController.HostedVoiceExecution(
                        false,callId,"answered_elsewhere",0,"conflict","answered_elsewhere","Answered locally on host",false);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,
                        HostedTelephonyWire.buildAnswerResult(opId,callId,mediaSessionId,elseExec),
                        "answered_elsewhere","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("conflict","answered_elsewhere",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                SelectedHostedMedia selected=claimWinningHostedMedia(mediaSessionId);
                HeadlessNetworkAudioBridge headless=selected.headless;
                HostedVoiceSessionManager.WebRtcHostSession rtcSess=selected.rtcSess;
                if(headless==null&&rtcSess==null){
                    LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                        false,callId,"pre_answer_failed",0,"not_ready","media_not_prepared","Prepared media session not found",false);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,
                        HostedTelephonyWire.buildAnswerResult(opId,callId,mediaSessionId,failExec),
                        "","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","media_not_prepared",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                LocalVowifiController.HostedVoiceExecution exec;
                if(headless!=null){
                    exec=lv.answerHosted(callId,cardId,rtId,rtGen,owGen,insGen,headless,"hosted-answer:"+callId);
                }else{
                    final HostedVoiceSessionManager.WebRtcHostSession liveRtc=rtcSess;
                    exec=lv.answerHostedWebRtc(callId,cardId,rtId,rtGen,owGen,insGen,
                        ()->webRtcEngineClient.promoteLive(liveRtc.webrtcHandle),
                        ()->hostedVoice.closeWebRtcHostSession(mediaSessionId),
                        "hosted-answer:"+callId);
                }
                long leaseExpMs=0L;
                String callPhase="";
                if(exec.accepted){
                    leaseExpMs=hostedVoice.admitRemoteLease(exec.callId,mediaSessionId,"active",ttlSec);
                    callPhase="active";
                    ensureHostedVoiceWatchdogStarted();
                }else if(exec.endingUnknown){
                    hostedVoice.enterQuarantine(exec.callId);
                    callPhase="ending_unknown";
                    ensureHostedVoiceWatchdogStarted();
                    publishHostedLineReport(false);
                }else if("answered_elsewhere".equals(exec.outcome)){
                    callPhase="answered_elsewhere";
                }
                JSONObject ansResult=HostedTelephonyWire.buildAnswerResult(opId,exec.callId,mediaSessionId,exec);
                JSONObject failure=(!exec.accepted&&!exec.failureCode.isEmpty())
                    ?HostedTelephonyWire.buildRemoteError(exec.failureKind,exec.failureCode,false):null;
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,exec.accepted,exec.callId,mediaSessionId,null,
                    null,ansResult,callPhase,"",null,null,"",
                    exec.accepted?1L:0L,leaseExpMs,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }

        if("reject".equals(action)){
            final String callId=req.optString("call_id").trim();
            final String incomingEventId=req.optString("incoming_event_id").trim();
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner||lv==null){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,"",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                LocalVowifiController.HostedVoiceExecution exec=lv.rejectHosted(
                    callId,incomingEventId,cardId,rtId,rtGen,owGen,insGen);
                JSONObject failure=(!exec.accepted&&!exec.failureCode.isEmpty())
                    ?HostedTelephonyWire.buildRemoteError(exec.failureKind,exec.failureCode,false):null;
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,exec.accepted,exec.callId,"",null,null,null,
                    exec.accepted?"rejected":"", "",null,null,"",0L,0L,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }

        if("hangup".equals(action)){
            final String callId=req.optString("call_id").trim();
            io.execute(()->{
                if(lv==null){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,"",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                LocalVowifiController.HostedHangupResult res=lv.hangupHosted(callId);
                if(res.endingUnknown){
                    hostedVoice.enterQuarantine(callId);
                    ensureHostedVoiceWatchdogStarted();
                    publishHostedLineReport(false);
                }else if(res.accepted){
                    hostedVoice.clearActiveLease(callId);
                }
                JSONObject failure=(!res.accepted&&!res.failureCode.isEmpty())
                    ?HostedTelephonyWire.buildRemoteError(res.failureKind,res.failureCode,false):null;
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,res.accepted,callId,"",null,null,null,
                    res.callPhase,"",null,null,"",0L,0L,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }

        if("dtmf".equals(action)){
            final String callId=req.optString("call_id").trim();
            final String signal=req.optString("dtmf_signal").trim();
            final int durMs=req.optInt("dtmf_duration_ms",160);
            io.execute(()->{
                if(lv==null){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,"",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                LocalVowifiController.HostedVoiceExecution exec=lv.sendDtmfHosted(callId,signal,durMs);
                JSONObject failure=(!exec.accepted&&!exec.failureCode.isEmpty())
                    ?HostedTelephonyWire.buildRemoteError(exec.failureKind,exec.failureCode,false):null;
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,exec.accepted,callId,"",null,null,null,
                    exec.accepted?"active":"", "",null,null,"",0L,0L,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }

        JSONObject resp=HostedTelephonyWire.buildTelephonyResponse(
            requestID,req,false,null,"",null,"",
            HostedTelephonyWire.buildRemoteError("rejected","unsupported_action",false));
        if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
    }

    private static final class SelectedHostedMedia{
        final HeadlessNetworkAudioBridge headless;
        final HostedVoiceSessionManager.WebRtcHostSession rtcSess;
        SelectedHostedMedia(HeadlessNetworkAudioBridge headless,HostedVoiceSessionManager.WebRtcHostSession rtcSess){
            this.headless=headless;
            this.rtcSess=rtcSess;
        }
    }

    private SelectedHostedMedia claimWinningHostedMedia(String mediaSessionId){
        HeadlessNetworkAudioBridge headless=null;
        HostedVoiceSessionManager.WebRtcHostSession rtcSess=null;
        HostedVoiceSessionManager.WebRtcHostSession candidateRtc=hostedVoice.getWebRtcHostSession(mediaSessionId);
        if(candidateRtc!=null&&candidateRtc.preflightReady){
            rtcSess=hostedVoice.claimWebRtcHostSessionForLive(mediaSessionId);
            if(rtcSess!=null){
                hostedVoice.stopPrepared(mediaSessionId);
            }
        }
        if(rtcSess==null){
            headless=hostedVoice.claimPrepared(mediaSessionId);
            if(headless!=null){
                hostedVoice.closeWebRtcHostSession(mediaSessionId);
            }else{
                rtcSess=hostedVoice.claimWebRtcHostSessionForLive(mediaSessionId);
            }
        }
        return new SelectedHostedMedia(headless,rtcSess);
    }

    private void handlePhoneLinkTelephonyRequest(Link owner,long aEpoch,long generation,String requestID,
                                                 JSONObject req,
                                                 com.lovitus.mddagent.local.PhoneLinkCompanionController plc,
                                                 com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine plLine,
                                                 String expectedAgentId,long currentPubRev){
        final String action=req.optString("action").trim();
        String fenceErr=HostedTelephonyWire.verifyFenceMatchesPhoneLink(
            req,expectedAgentId,process,currentPubRev,plLine);
        if(!fenceErr.isEmpty()){
            JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                requestID,req,false,"","",null,null,null,"","",null,null,"",0L,0L,
                HostedTelephonyWire.buildRemoteError("conflict",fenceErr,false));
            if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            return;
        }
        if("observe_status".equals(action)){
            hostedLeaseIO.execute(()->{
                com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine fresh=plc.findLineByCardId(plLine.cardId);
                com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine live=fresh!=null?fresh:plLine;
                boolean vr=live.voiceReady&&!hostedVoice.isQuarantined();
                String block=hostedVoice.isQuarantined()?"ending_unknown":live.blockingReason;
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,true,"","",null,null,null,"",
                    live.presenceState,live.smsReady,vr,block,0L,0L,null);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("renew_lease".equals(action)){
            hostedLeaseIO.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,"","",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                String callId=req.optString("call_id").trim();
                long renewalSeq=req.optLong("renewal_seq",0L);
                int ttlSec=req.optInt("lease_ttl_seconds",15);
                HostedVoiceSessionManager.RenewResult hvRes=hostedVoice.renewLease(callId,renewalSeq,ttlSec);
                if(!hvRes.accepted){
                    JSONObject failure=HostedTelephonyWire.buildRemoteError(hvRes.failureKind,hvRes.failureCode,false);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,"",null,null,null,"","",null,null,"",0L,0L,failure);
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                JSONObject rr=plc.renewVoiceLease(callId,renewalSeq,ttlSec);
                boolean ok=rr.optBoolean("accepted",false);
                long plExp=rr.optLong("lease_expires_at_ms",0L);
                long expMs=hvRes.leaseExpiresAtMs;
                if(plExp>0L&&Math.abs(plExp-expMs)<60_000L){
                    expMs=Math.min(expMs,plExp);
                }
                JSONObject failure=ok?null:HostedTelephonyWire.buildRemoteError(
                    rr.optString("failure_kind","conflict"),rr.optString("error_code","renew_failed"),false);
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,ok,callId,"",null,null,null,ok?"active":"", "",null,null,"",
                    ok?hvRes.renewalSeq:0L,ok?expMs:0L,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("send_sms".equals(action)){
            final String opId=req.optString("operation_id").trim();
            final String msgId=req.optString("message_id").trim();
            final String recipient=req.optString("recipient");
            final String body=req.optString("body");
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner)return;
                JSONObject res=plc.sendSms(opId,msgId,plLine.cardId,recipient,body);
                boolean ok=res.optBoolean("accepted",false);
                JSONObject smsResult=HostedTelephonyWire.buildPhoneLinkSmsResult(opId,msgId,res);
                JSONObject failure=ok?null:HostedTelephonyWire.buildRemoteError(
                    res.optString("failure_kind","failed"),res.optString("error_code","sms_failed"),false);
                JSONObject resp=HostedTelephonyWire.buildTelephonyResponse(
                    requestID,req,ok,smsResult,"",null,"",failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("prepare_media".equals(action)){
            final String opId=req.optString("operation_id").trim();
            final String mediaSessionId=req.optString("media_session_id").trim();
            final String mediaToken=req.optString("media_token");
            final String callId=req.optString("call_id").trim();
            final int ttlSec=req.optInt("lease_ttl_seconds",15);
            final JSONObject audioFmt=req.optJSONObject("audio_format");
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                if(!HostedTelephonyWire.isValidHostedAudioFormat(audioFmt)){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("rejected","unsupported_audio_format",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                if(hostedVoice.isQuarantined()||!plLine.voiceReady){
                    String code=hostedVoice.isQuarantined()?"ending_unknown"
                        :(plLine.blockingReason.isEmpty()?"voice_unavailable":plLine.blockingReason);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,code,0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready",code,false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                final boolean activeCallBusy;
                final boolean phoneLinkAlreadyPrepared;
                boolean prepareReserved=false;
                synchronized(phoneLinkMediaClaimLock){
                    activeCallBusy=!callId.isEmpty()
                        &&(callId.equals(activePhoneLinkCallId)||hostedVoice.isActiveRemoteCall(callId));
                    phoneLinkAlreadyPrepared=!activeCallBusy
                        &&!callId.isEmpty()
                        &&phoneLinkCallIds.contains(callId)
                        &&hostedVoice.hasPreparedSessionForCall(callId);
                    if(!activeCallBusy&&!callId.isEmpty()){
                        incrementInFlightPhoneLinkPrepareLocked(callId);
                        prepareReserved=true;
                    }
                }
                if(activeCallBusy){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"call_busy",0L,0L,
                        HostedTelephonyWire.buildRemoteError("conflict","call_busy",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                HeadlessNetworkAudioBridge bridge=null;
                try{
                    hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    if(!phoneLinkAlreadyPrepared){
                        JSONObject plPrep=plc.prepareVoiceCall(callId,opId,plLine.cardId,ttlSec);
                        if(!plPrep.optBoolean("accepted",false)){
                            final boolean shouldHangup;
                            synchronized(phoneLinkMediaClaimLock){
                                if(prepareReserved){
                                    decrementInFlightPhoneLinkPrepareLocked(callId);
                                    prepareReserved=false;
                                }
                                shouldHangup=!callId.isEmpty()
                                    &&phoneLinkCallIds.contains(callId)
                                    &&!callId.equals(activePhoneLinkCallId)
                                    &&!hostedVoice.isActiveRemoteCall(callId)
                                    &&!hostedVoice.hasPreparedSessionForCall(callId)
                                    &&!hasInFlightPhoneLinkPrepareLocked(callId);
                            }
                            if(shouldHangup){
                                plc.hangupVoiceCall(callId,"media_stopped");
                            }
                            String errCode=plPrep.optString("error_code","prepare_voice_failed");
                            JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                                requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,errCode,0L,0L,
                                HostedTelephonyWire.buildRemoteError(plPrep.optString("failure_kind","not_ready"),errCode,false));
                            if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                            return;
                        }
                        if(!callId.isEmpty()){
                            phoneLinkCallIds.add(callId);
                            phoneLinkCardByCallId.put(callId,plLine.cardId);
                        }
                    }
                    HeadlessNetworkAudioBridge.UplinkSink plSink=(sampleRate,pcm,length)->{
                        if(pcm==null||length!=HeadlessNetworkAudioBridge.PCM_FRAME_BYTES)return;
                        if(sampleRate!=HeadlessNetworkAudioBridge.WIRE_SAMPLE_RATE)return;
                        byte[] pcm8k=(length==pcm.length)?pcm:Arrays.copyOf(pcm,length);
                        String activeCid=hostedVoice.activeLeaseCallId();
                        String targetCid=!activeCid.isEmpty()?activeCid:callId;
                        plc.pushUplinkPcm8k(targetCid,pcm8k);
                        if(!targetCid.isEmpty())hostedVoice.recordPeerMedia(targetCid);
                    };
                    bridge=openHeadlessMediaBridge(mediaSessionId,mediaToken,plSink,()->{
                        hostedVoice.stopPrepared(mediaSessionId);
                    });
                    bridge.connectAndAwaitReady(10_000L);
                    synchronized(phoneLinkMediaClaimLock){
                        hostedVoice.registerPrepared(mediaSessionId,callId,bridge);
                        if(prepareReserved){
                            decrementInFlightPhoneLinkPrepareLocked(callId);
                            prepareReserved=false;
                        }
                    }
                    if(!callId.isEmpty()){
                        phoneLinkCallIds.add(callId);
                        phoneLinkCardByCallId.put(callId,plLine.cardId);
                    }
                    ensureHostedVoiceWatchdogStarted();
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,true,callId,mediaSessionId,null,null,null,"preparing","",null,true,"",0L,0L,null);
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                }catch(Exception ex){
                    if(bridge!=null)bridge.close();
                    final boolean shouldHangup;
                    synchronized(phoneLinkMediaClaimLock){
                        if(prepareReserved){
                            decrementInFlightPhoneLinkPrepareLocked(callId);
                            prepareReserved=false;
                        }
                        shouldHangup=(callId.isEmpty()||phoneLinkCallIds.contains(callId))
                            &&!callId.equals(activePhoneLinkCallId)
                            &&!hostedVoice.isActiveRemoteCall(callId)
                            &&!hostedVoice.hasPreparedSessionForCall(callId)
                            &&!hasInFlightPhoneLinkPrepareLocked(callId);
                    }
                    if(shouldHangup){
                        plc.hangupVoiceCall(callId,"media_stopped");
                    }
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("transport","prepare_media_failed",true));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                }finally{
                    if(prepareReserved){
                        synchronized(phoneLinkMediaClaimLock){
                            decrementInFlightPhoneLinkPrepareLocked(callId);
                            prepareReserved=false;
                        }
                    }
                }
            });
            return;
        }
        if("stop_media".equals(action)){
            final String mediaSessionId=req.optString("media_session_id").trim();
            final String callId=req.optString("call_id").trim();
            hostedLeaseIO.execute(()->{
                hostedVoice.stopPrepared(mediaSessionId);
                hostedVoice.closeWebRtcHostSession(mediaSessionId);
                if(!mediaSessionId.isEmpty()&&mediaSessionId.equals(activePhoneLinkMediaSessionId)){
                    closeActivePhoneLinkMedia(callId);
                }
                final boolean shouldHangup;
                synchronized(phoneLinkMediaClaimLock){
                    shouldHangup=(callId.isEmpty()||phoneLinkCallIds.contains(callId))
                        &&!callId.equals(activePhoneLinkCallId)
                        &&!hostedVoice.isActiveRemoteCall(callId)
                        &&!hostedVoice.hasPreparedSessionForCall(callId)
                        &&!hasInFlightPhoneLinkPrepareLocked(callId);
                }
                if(shouldHangup){
                    plc.hangupVoiceCall(callId,"media_stopped");
                }
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,true,callId,mediaSessionId,null,null,null,"stopped","",null,null,"",0L,0L,null);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("dial".equals(action)){
            final String opId=req.optString("operation_id").trim();
            final String callId=req.optString("call_id").trim();
            final String mediaSessionId=req.optString("media_session_id").trim();
            final String callee=req.optString("callee");
            final int ttlSec=req.optInt("lease_ttl_seconds",15);
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner){
                    hostedVoice.stopPrepared(mediaSessionId);
                    hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    plc.hangupVoiceCall(callId,"media_stopped");
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                final SelectedHostedMedia selected;
                synchronized(phoneLinkMediaClaimLock){
                    selected=claimWinningHostedMedia(mediaSessionId);
                    if(selected.headless!=null||selected.rtcSess!=null){
                        activePhoneLinkCallId=callId;
                        activePhoneLinkMediaSessionId=mediaSessionId;
                        activePhoneLinkCardId=plLine.cardId;
                        phoneLinkCallIds.add(callId);
                        phoneLinkCardByCallId.put(callId,plLine.cardId);
                    }
                }
                HeadlessNetworkAudioBridge headless=selected.headless;
                HostedVoiceSessionManager.WebRtcHostSession rtcSess=selected.rtcSess;
                if(headless==null&&rtcSess==null){
                    final boolean shouldHangup;
                    synchronized(phoneLinkMediaClaimLock){
                        shouldHangup=(callId.isEmpty()||phoneLinkCallIds.contains(callId))
                            &&!callId.equals(activePhoneLinkCallId)
                            &&!hostedVoice.isActiveRemoteCall(callId)
                            &&!hostedVoice.hasPreparedSessionForCall(callId)
                            &&!hasInFlightPhoneLinkPrepareLocked(callId);
                    }
                    if(shouldHangup){
                        plc.hangupVoiceCall(callId,"media_stopped");
                    }
                    LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                        false,callId,"rejected",0,"not_ready","media_not_prepared","Prepared media session not found",false);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,
                        HostedTelephonyWire.buildDialResult(opId,callId,mediaSessionId,failExec),
                        null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","media_not_prepared",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                if(headless!=null){
                    headless.switchToLiveCall();
                    activePhoneLinkHeadlessBridge=headless;
                }else{
                    boolean promoted=false;
                    try{
                        String promoteRaw=webRtcEngineClient.promoteLive(rtcSess.webrtcHandle);
                        promoted=new JSONObject(promoteRaw==null?"{}":promoteRaw).optBoolean("ok",false);
                    }catch(Exception ignored){}
                    if(!promoted){
                        closeActivePhoneLinkMedia(callId);
                        plc.hangupVoiceCall(callId,"media_stopped");
                        LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                            false,callId,"rejected",0,"not_ready","webrtc_promote_failed","WebRTC promoteLive failed",false);
                        JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                            requestID,req,false,callId,mediaSessionId,null,
                            HostedTelephonyWire.buildDialResult(opId,callId,mediaSessionId,failExec),
                            null,"","",null,null,"",0L,0L,
                            HostedTelephonyWire.buildRemoteError("not_ready","webrtc_promote_failed",false));
                        if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                        return;
                    }
                    activePhoneLinkHeadlessBridge=null;
                }

                JSONObject plResp=plc.dialVoiceCall(callId,opId,plLine.cardId,callee);
                boolean accepted=plResp.optBoolean("accepted",false);
                long leaseExpMs=0L;
                String callPhase="";
                JSONObject dialResult;
                JSONObject failure=null;
                if(accepted){
                    leaseExpMs=hostedVoice.admitRemoteLease(callId,mediaSessionId,"dialing",ttlSec);
                    callPhase="dialing";
                    ensureHostedVoiceWatchdogStarted();
                    LocalVowifiController.HostedVoiceExecution okExec=new LocalVowifiController.HostedVoiceExecution(
                        true,callId,plResp.optString("code","admitted"),0,"","","",false);
                    dialResult=HostedTelephonyWire.buildDialResult(opId,callId,mediaSessionId,okExec);
                }else{
                    closeActivePhoneLinkMedia(callId);
                    String errCode=plResp.optString("error_code","dial_voice_failed");
                    String failKind=plResp.optString("failure_kind","rejected");
                    LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                        false,callId,"rejected",0,failKind,errCode,errCode,false);
                    dialResult=HostedTelephonyWire.buildDialResult(opId,callId,mediaSessionId,failExec);
                    failure=HostedTelephonyWire.buildRemoteError(failKind,errCode,false);
                }
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,accepted,callId,mediaSessionId,null,
                    dialResult,null,callPhase,"",null,null,"",
                    accepted?1L:0L,leaseExpMs,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("answer".equals(action)){
            final String opId=req.optString("operation_id").trim();
            final String callId=req.optString("call_id").trim();
            final String mediaSessionId=req.optString("media_session_id").trim();
            final String incomingEventId=req.optString("incoming_event_id").trim();
            final int ttlSec=req.optInt("lease_ttl_seconds",15);
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner){
                    hostedVoice.stopPrepared(mediaSessionId);
                    hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    plc.hangupVoiceCall(callId,"media_stopped");
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                final SelectedHostedMedia selected;
                synchronized(phoneLinkMediaClaimLock){
                    selected=claimWinningHostedMedia(mediaSessionId);
                    if(selected.headless!=null||selected.rtcSess!=null){
                        activePhoneLinkCallId=callId;
                        activePhoneLinkMediaSessionId=mediaSessionId;
                        activePhoneLinkCardId=plLine.cardId;
                        phoneLinkCallIds.add(callId);
                        phoneLinkCardByCallId.put(callId,plLine.cardId);
                    }
                }
                HeadlessNetworkAudioBridge headless=selected.headless;
                HostedVoiceSessionManager.WebRtcHostSession rtcSess=selected.rtcSess;
                if(headless==null&&rtcSess==null){
                    final boolean shouldHangup;
                    synchronized(phoneLinkMediaClaimLock){
                        shouldHangup=(callId.isEmpty()||phoneLinkCallIds.contains(callId))
                            &&!callId.equals(activePhoneLinkCallId)
                            &&!hostedVoice.isActiveRemoteCall(callId)
                            &&!hostedVoice.hasPreparedSessionForCall(callId)
                            &&!hasInFlightPhoneLinkPrepareLocked(callId);
                    }
                    if(shouldHangup){
                        plc.hangupVoiceCall(callId,"media_stopped");
                    }
                    LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                        false,callId,"pre_answer_failed",0,"not_ready","media_not_prepared","Prepared media session not found",false);
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,mediaSessionId,null,null,
                        HostedTelephonyWire.buildAnswerResult(opId,callId,mediaSessionId,failExec),
                        "","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","media_not_prepared",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                if(headless!=null){
                    headless.switchToLiveCall();
                    activePhoneLinkHeadlessBridge=headless;
                }else{
                    boolean promoted=false;
                    try{
                        String promoteRaw=webRtcEngineClient.promoteLive(rtcSess.webrtcHandle);
                        promoted=new JSONObject(promoteRaw==null?"{}":promoteRaw).optBoolean("ok",false);
                    }catch(Exception ignored){}
                    if(!promoted){
                        closeActivePhoneLinkMedia(callId);
                        plc.hangupVoiceCall(callId,"media_stopped");
                        LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                            false,callId,"pre_answer_failed",0,"not_ready","webrtc_promote_failed","WebRTC promoteLive failed",false);
                        JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                            requestID,req,false,callId,mediaSessionId,null,null,
                            HostedTelephonyWire.buildAnswerResult(opId,callId,mediaSessionId,failExec),
                            "","",null,null,"",0L,0L,
                            HostedTelephonyWire.buildRemoteError("not_ready","webrtc_promote_failed",false));
                        if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                        return;
                    }
                    activePhoneLinkHeadlessBridge=null;
                }

                JSONObject plResp=plc.answerVoiceCall(callId,opId,incomingEventId,plLine.cardId);
                boolean accepted=plResp.optBoolean("accepted",false);
                long leaseExpMs=0L;
                String callPhase="";
                JSONObject answerResult;
                JSONObject failure=null;
                if(accepted){
                    leaseExpMs=hostedVoice.admitRemoteLease(callId,mediaSessionId,"active",ttlSec);
                    callPhase="active";
                    ensureHostedVoiceWatchdogStarted();
                    LocalVowifiController.HostedVoiceExecution okExec=new LocalVowifiController.HostedVoiceExecution(
                        true,callId,plResp.optString("code","accepted"),0,"","","",false);
                    answerResult=HostedTelephonyWire.buildAnswerResult(opId,callId,mediaSessionId,okExec);
                }else{
                    closeActivePhoneLinkMedia(callId);
                    String errCode=plResp.optString("error_code","answer_voice_failed");
                    String failKind=plResp.optString("failure_kind","conflict");
                    String outcome="answered_elsewhere".equals(errCode)?"answered_elsewhere":"pre_answer_failed";
                    if("answered_elsewhere".equals(outcome))callPhase="answered_elsewhere";
                    LocalVowifiController.HostedVoiceExecution failExec=new LocalVowifiController.HostedVoiceExecution(
                        false,callId,outcome,0,failKind,errCode,errCode,false);
                    answerResult=HostedTelephonyWire.buildAnswerResult(opId,callId,mediaSessionId,failExec);
                    failure=HostedTelephonyWire.buildRemoteError(failKind,errCode,false);
                }
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,accepted,callId,mediaSessionId,null,
                    null,answerResult,callPhase,"",null,null,"",
                    accepted?1L:0L,leaseExpMs,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("reject".equals(action)){
            final String callId=req.optString("call_id").trim();
            final String incomingEventId=req.optString("incoming_event_id").trim();
            io.execute(()->{
                if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner){
                    JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                        requestID,req,false,callId,"",null,null,null,"","",null,null,"",0L,0L,
                        HostedTelephonyWire.buildRemoteError("not_ready","host_offline",false));
                    if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
                    return;
                }
                JSONObject res=plc.rejectVoiceCall(callId,incomingEventId,plLine.cardId);
                boolean ok=res.optBoolean("accepted",false);
                JSONObject failure=ok?null:HostedTelephonyWire.buildRemoteError(
                    res.optString("failure_kind","conflict"),res.optString("error_code","reject_voice_failed"),false);
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,ok,callId,"",null,null,null,ok?"rejected":"",
                    "",null,null,"",0L,0L,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        if("hangup".equals(action)){
            final String callId=req.optString("call_id").trim();
            io.execute(()->{
                closeActivePhoneLinkMedia(callId);
                JSONObject res=plc.hangupVoiceCall(callId,"remote_hangup");
                boolean ok=res.optBoolean("accepted",false);
                boolean endingUnknown=res.optBoolean("ending_unknown",false)
                    ||"ending_unknown".equals(res.optString("call_phase"));
                if(endingUnknown){
                    hostedVoice.enterQuarantine(callId);
                    ensureHostedVoiceWatchdogStarted();
                    publishHostedLineReport(false);
                }else if(ok){
                    hostedVoice.clearActiveLease(callId);
                }
                JSONObject failure=ok?null:HostedTelephonyWire.buildRemoteError(
                    res.optString("failure_kind","transport"),res.optString("error_code","ending_unknown"),false);
                JSONObject resp=HostedTelephonyWire.buildVoiceTelephonyResponse(
                    requestID,req,ok,callId,"",null,null,null,
                    res.optString("call_phase",endingUnknown?"ending_unknown":"ended"),
                    "",null,null,"",0L,0L,failure);
                if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
            });
            return;
        }
        JSONObject resp=HostedTelephonyWire.buildTelephonyResponse(
            requestID,req,false,null,"",null,"",
            HostedTelephonyWire.buildRemoteError("rejected","unsupported_action",false));
        if(resp!=null)owner.respondEnvelope(generation,"telephony_response",requestID,"telephony_response",resp);
    }

    /**
     * Handles Phase 3 {@code webrtc-media-v1} {@code media_signal} frames on dedicated
     * low-priority {@code hostedSignalIO} so SDP/ICE work NEVER starves {@code renew_lease}
     * or {@code hangup} on {@code hostedLeaseIO}.
     */
    void handleMediaSignal(Link owner,long aEpoch,long generation,JSONObject envelope){
        if(owner==null||destroyed||!available||!publishLocalLines||!owner.webrtcMedia())return;
        final JSONObject sig=Json.object(envelope,"media_signal");
        if(sig.length()==0)return;
        final String sigKind=sig.optString("kind").trim();
        final String mediaSessionId=sig.optString("media_session_id").trim();
        if(sigKind.isEmpty()||!HostedTelephonyWire.isValidIdentifier(mediaSessionId))return;

        if("fallback_wss".equals(sigKind)){
            hostedLeaseIO.execute(()->{
                hostedVoice.closeWebRtcHostSession(mediaSessionId);
                hostedVoice.refreshPreparedExpiry(mediaSessionId);
            });
            return;
        }
        if("terminate".equals(sigKind)){
            final String sigCallId=sig.optString("call_id").trim();
            hostedLeaseIO.execute(()->{
                HostedVoiceSessionManager.WebRtcHostSession prev=hostedVoice.getWebRtcHostSession(mediaSessionId);
                hostedVoice.closeWebRtcHostSession(mediaSessionId);
                if(prev!=null&&!prev.live){
                    String cid=!sigCallId.isEmpty()?sigCallId:(prev.callId==null?"":prev.callId);
                    com.lovitus.mddagent.local.PhoneLinkCompanionController p=phoneLinkCompanion;
                    final boolean shouldHangup;
                    synchronized(phoneLinkMediaClaimLock){
                        shouldHangup=p!=null&&(phoneLinkCallIds.contains(cid)||p.findLineByCardId(prev.cardId)!=null)
                            &&!cid.equals(activePhoneLinkCallId)
                            &&!hostedVoice.isActiveRemoteCall(cid)
                            &&!hostedVoice.hasPreparedSessionForCall(cid)
                            &&!hasInFlightPhoneLinkPrepareLocked(cid);
                    }
                    if(shouldHangup){
                        p.hangupVoiceCall(cid,"terminate");
                    }
                }
            });
            return;
        }

        hostedSignalIO.execute(()->{
            if(destroyed||!available||!publishLocalLines||aEpoch!=agentEpoch||agent!=owner)return;
            final LocalVowifiController lv=localVowifi;
            final com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
            if(lv==null&&plc==null)return;
            final String callId=sig.optString("call_id").trim();
            final String opId=sig.optString("operation_id").trim();
            final String cardId=sig.optString("card_id").trim();
            final JSONObject fence=Json.object(sig,"fence");
            final long mediaEpoch=sig.optLong("media_epoch",1L);
            final long iceRestartEpoch=sig.optLong("ice_restart_epoch",0L);

            if("prepare_webrtc".equals(sigKind)){
                final long currentPubRev;
                synchronized(hostedStateLock){currentPubRev=lastHostedReportRevision;}
                final String expectedAgentId=config==null?"":config.optString("agent_id").trim();
                LocalVowifiController.HostedLineSnapshot liveSnap=lv==null?null:lv.hostedLineSnapshot();
                boolean isLvCard=liveSnap!=null&&liveSnap.publishable&&cardId.equals(liveSnap.cardId);
                com.lovitus.mddagent.local.PhoneLinkCompanionController.HostedSimLine plLine=
                    (!isLvCard&&plc!=null)?plc.findLineByCardId(cardId):null;

                final String policy=sig.optString("media_privacy_policy","direct_allowed").trim();
                final boolean peerEncReq=sig.optBoolean("peer_encryption_required",false);
                final String challenge=sig.optString("preflight_challenge").trim();
                final JSONArray iceServers=sig.optJSONArray("ice_servers");

                com.lovitus.mddagent.nativebridge.MddCoreBridge.AudioCallbacks audioCb=null;
                long rtHandle=0L;
                final boolean isPhoneLinkTarget=(plLine!=null);
                boolean phoneLinkAlreadyPrepared=false;
                boolean phoneLinkPrepareReserved=false;
                try{
                    if(isPhoneLinkTarget){
                        String fenceErr=HostedTelephonyWire.verifyFenceMatchesPhoneLink(sig,expectedAgentId,process,currentPubRev,plLine);
                        if(!fenceErr.isEmpty()||hostedVoice.isQuarantined()||!plLine.voiceReady){
                            String reason=!fenceErr.isEmpty()?fenceErr:(hostedVoice.isQuarantined()?"ending_unknown"
                                :(plLine.blockingReason.isEmpty()?"voice_unavailable":plLine.blockingReason));
                            sendHostMediaSignal(owner,generation,callId,opId,cardId,fence,mediaSessionId,mediaEpoch,
                                iceRestartEpoch,"transport_state","","","",0,"",
                                "","",false,"",false,"","",reason);
                            return;
                        }
                        final boolean activeCallBusy;
                        synchronized(phoneLinkMediaClaimLock){
                            activeCallBusy=!callId.isEmpty()
                                &&(callId.equals(activePhoneLinkCallId)||hostedVoice.isActiveRemoteCall(callId));
                            phoneLinkAlreadyPrepared=!activeCallBusy
                                &&!callId.isEmpty()
                                &&phoneLinkCallIds.contains(callId)
                                &&hostedVoice.hasPreparedSessionForCall(callId);
                            if(!activeCallBusy&&!callId.isEmpty()){
                                incrementInFlightPhoneLinkPrepareLocked(callId);
                                phoneLinkPrepareReserved=true;
                            }
                        }
                        if(activeCallBusy){
                            sendHostMediaSignal(owner,generation,callId,opId,cardId,fence,mediaSessionId,mediaEpoch,
                                iceRestartEpoch,"transport_state","","","",0,"",
                                "",policy,peerEncReq,"",false,"","","call_busy");
                            return;
                        }
                        hostedVoice.closeWebRtcHostSession(mediaSessionId);
                        if(!phoneLinkAlreadyPrepared){
                            JSONObject plPrep=plc.prepareVoiceCall(callId,opId,plLine.cardId,15);
                            if(!plPrep.optBoolean("accepted",false)){
                                final boolean shouldHangup;
                                synchronized(phoneLinkMediaClaimLock){
                                    if(phoneLinkPrepareReserved){
                                        decrementInFlightPhoneLinkPrepareLocked(callId);
                                        phoneLinkPrepareReserved=false;
                                    }
                                    shouldHangup=!callId.isEmpty()
                                        &&phoneLinkCallIds.contains(callId)
                                        &&!callId.equals(activePhoneLinkCallId)
                                        &&!hostedVoice.isActiveRemoteCall(callId)
                                        &&!hostedVoice.hasPreparedSessionForCall(callId)
                                        &&!hasInFlightPhoneLinkPrepareLocked(callId);
                                }
                                if(shouldHangup){
                                    plc.hangupVoiceCall(callId,"media_stopped");
                                }
                                sendHostMediaSignal(owner,generation,callId,opId,cardId,fence,mediaSessionId,mediaEpoch,
                                    iceRestartEpoch,"transport_state","","","",0,"",
                                    "",policy,peerEncReq,"",false,"","",plPrep.optString("error_code","prepare_voice_failed"));
                                return;
                            }
                            if(!callId.isEmpty()){
                                phoneLinkCallIds.add(callId);
                                phoneLinkCardByCallId.put(callId,plLine.cardId);
                            }
                        }
                        audioCb=new com.lovitus.mddagent.nativebridge.MddCoreBridge.AudioCallbacks(){
                            @Override public void onAudioFormat(int sampleRate,int channels){}
                            @Override public void onDownlinkPcm(byte[] pcm){
                                if(pcm==null||pcm.length!=HeadlessNetworkAudioBridge.PCM_FRAME_BYTES)return;
                                String activeCid=hostedVoice.activeLeaseCallId();
                                String targetCid=!activeCid.isEmpty()?activeCid:callId;
                                plc.pushUplinkPcm8k(targetCid,pcm);
                                if(!targetCid.isEmpty())hostedVoice.recordPeerMedia(targetCid);
                            }
                        };
                    }else{
                        String fenceErr=HostedTelephonyWire.verifyFenceMatchesLive(sig,expectedAgentId,process,currentPubRev,liveSnap);
                        rtHandle=lv==null?0L:lv.currentRuntimeHandle();
                        if(!fenceErr.isEmpty()||hostedVoice.isQuarantined()||liveSnap==null||!liveSnap.voiceReady||rtHandle<=0L){
                            String reason=!fenceErr.isEmpty()?fenceErr:(hostedVoice.isQuarantined()?"ending_unknown":"voice_unavailable");
                            sendHostMediaSignal(owner,generation,callId,opId,cardId,fence,mediaSessionId,mediaEpoch,
                                iceRestartEpoch,"transport_state","","","",0,"",
                                "","",false,"",false,"","",reason);
                            return;
                        }
                        hostedVoice.closeWebRtcHostSession(mediaSessionId);
                    }

                    JSONObject cfg=new JSONObject();
                    try{
                        cfg.put("role","host");
                        cfg.put("media_privacy_policy",policy.isEmpty()?"direct_allowed":policy);
                        cfg.put("peer_encryption_required",peerEncReq);
                        cfg.put("preflight_challenge",challenge);
                        if(!isPhoneLinkTarget){
                            cfg.put("bound_runtime_handle",rtHandle);
                        }
                        if(iceServers!=null)cfg.put("ice_servers",iceServers);
                        String dnsJson=webRtcEngineClient.activeDnsServersJson(this);
                        cfg.put("dns_servers",new JSONArray(dnsJson));
                    }catch(JSONException ignored){}

                    long netHandle=webRtcEngineClient.activeNetworkHandle(this);
                    com.lovitus.mddagent.nativebridge.MddCoreBridge.DnsCallbacks dnsCb=webRtcEngineClient.networkScopedDns(this);
                    final java.util.concurrent.atomic.AtomicReference<HostedVoiceSessionManager.WebRtcHostSession> sessRef=
                        new java.util.concurrent.atomic.AtomicReference<>();
                    com.lovitus.mddagent.nativebridge.MddCoreBridge.EventCallbacks evCb=eventJson->{
                        HostedVoiceSessionManager.WebRtcHostSession s=sessRef.get();
                        if(s==null||s.closed||eventJson==null||destroyed||aEpoch!=agentEpoch||agent!=owner)return;
                        try{
                            JSONObject ev=new JSONObject(eventJson);
                            String evKind=ev.optString("kind");
                            if("local_candidate".equals(evKind)){
                                String cand=ev.optString("candidate");
                                if("relay_only".equals(s.mediaPrivacyPolicy)&&!cand.contains(" typ relay"))return;
                                sendHostMediaSignal(owner,generation,s.callId,s.operationId,s.cardId,
                                    new JSONObject(s.fenceJson),s.mediaSessionId,s.mediaEpoch,s.iceRestartEpoch,
                                    "ice_candidate","",cand,ev.optString("sdp_mid","0"),
                                    ev.optInt("sdp_mline_index",0),ev.optString("username_fragment"),
                                    s.transportTier,s.mediaPrivacyPolicy,s.peerEncryptionRequired,
                                    "",s.preflightReady,s.selectedLocalType,s.selectedRemoteType,"");
                            }else if("peer_media".equals(evKind)){
                                String activeCid=hostedVoice.activeLeaseCallId();
                                String targetCid=!activeCid.isEmpty()?activeCid:s.callId;
                                if(!targetCid.isEmpty())hostedVoice.recordPeerMedia(targetCid);
                                long nowMs=hostedVoice.nowMs();
                                if(s.live&&nowMs-s.lastTransportStateSentMs>=3_000L){
                                    s.lastTransportStateSentMs=nowMs;
                                    sendHostMediaSignal(owner,generation,s.callId,s.operationId,s.cardId,
                                        new JSONObject(s.fenceJson),s.mediaSessionId,s.mediaEpoch,s.iceRestartEpoch,
                                        "transport_state","","","",0,"",
                                        s.transportTier,s.mediaPrivacyPolicy,s.peerEncryptionRequired,
                                        "",s.preflightReady,s.selectedLocalType,s.selectedRemoteType,"peer_media_active");
                                }
                            }else if("connection_state".equals(evKind)){
                                String st=ev.optString("state").trim();
                                if("connected".equals(st)||"disconnected".equals(st)||"failed".equals(st)||"closed".equals(st)){
                                    sendHostMediaSignal(owner,generation,s.callId,s.operationId,s.cardId,
                                        new JSONObject(s.fenceJson),s.mediaSessionId,s.mediaEpoch,s.iceRestartEpoch,
                                        "transport_state","","","",0,"",
                                        s.transportTier,s.mediaPrivacyPolicy,s.peerEncryptionRequired,
                                        "",s.preflightReady,s.selectedLocalType,s.selectedRemoteType,st);
                                }
                            }
                        }catch(JSONException ignored){}
                    };

                    long handle=webRtcEngineClient.create(audioCb,evCb,dnsCb,netHandle,cfg.toString());
                    if(handle<=0L){
                        if(isPhoneLinkTarget){
                            final boolean shouldHangup;
                            synchronized(phoneLinkMediaClaimLock){
                                if(phoneLinkPrepareReserved){
                                    decrementInFlightPhoneLinkPrepareLocked(callId);
                                    phoneLinkPrepareReserved=false;
                                }
                                shouldHangup=(callId.isEmpty()||phoneLinkCallIds.contains(callId))
                                    &&!callId.equals(activePhoneLinkCallId)
                                    &&!hostedVoice.isActiveRemoteCall(callId)
                                    &&!hostedVoice.hasPreparedSessionForCall(callId)
                                    &&!hasInFlightPhoneLinkPrepareLocked(callId);
                            }
                            if(shouldHangup){
                                plc.hangupVoiceCall(callId,"media_stopped");
                            }
                        }
                        sendHostMediaSignal(owner,generation,callId,opId,cardId,fence,mediaSessionId,mediaEpoch,
                            iceRestartEpoch,"transport_state","","","",0,"",
                            "",policy,peerEncReq,"",false,"","","webrtc_create_failed");
                        return;
                    }
                    HostedVoiceSessionManager.WebRtcHostSession rtcSess=new HostedVoiceSessionManager.WebRtcHostSession(
                        mediaSessionId,callId,opId,cardId,fence.toString(),mediaEpoch,iceRestartEpoch,
                        policy,peerEncReq,challenge,handle,()->webRtcEngineClient.destroy(handle),
                        hostedVoice.nowMs()+hostedVoice.prepareTtlMs());
                    sessRef.set(rtcSess);
                    if(isPhoneLinkTarget){
                        synchronized(phoneLinkMediaClaimLock){
                            hostedVoice.registerWebRtcHostSession(rtcSess);
                            if(phoneLinkPrepareReserved){
                                decrementInFlightPhoneLinkPrepareLocked(callId);
                                phoneLinkPrepareReserved=false;
                            }
                        }
                        if(!callId.isEmpty()){
                            phoneLinkCallIds.add(callId);
                            phoneLinkCardByCallId.put(callId,plLine.cardId);
                        }
                    }else{
                        hostedVoice.registerWebRtcHostSession(rtcSess);
                    }
                    ensureHostedVoiceWatchdogStarted();

                    try{
                        JSONObject offer=new JSONObject(webRtcEngineClient.createOffer(handle));
                        if(!offer.optBoolean("ok",false)){
                            throw new java.io.IOException(offer.optString("error","createOffer failed"));
                        }
                        sendHostMediaSignal(owner,generation,callId,opId,cardId,fence,mediaSessionId,mediaEpoch,
                            rtcSess.iceRestartEpoch,"offer",offer.getString("sdp"),"","",0,
                            offer.optString("username_fragment"),rtcSess.transportTier,
                            rtcSess.mediaPrivacyPolicy,rtcSess.peerEncryptionRequired,"",false,"","","");
                    }catch(Exception ex){
                        hostedVoice.closeWebRtcHostSession(mediaSessionId);
                        if(isPhoneLinkTarget){
                            final boolean shouldHangup;
                            synchronized(phoneLinkMediaClaimLock){
                                if(phoneLinkPrepareReserved){
                                    decrementInFlightPhoneLinkPrepareLocked(callId);
                                    phoneLinkPrepareReserved=false;
                                }
                                shouldHangup=(callId.isEmpty()||phoneLinkCallIds.contains(callId))
                                    &&!callId.equals(activePhoneLinkCallId)
                                    &&!hostedVoice.isActiveRemoteCall(callId)
                                    &&!hostedVoice.hasPreparedSessionForCall(callId)
                                    &&!hasInFlightPhoneLinkPrepareLocked(callId);
                            }
                            if(shouldHangup){
                                plc.hangupVoiceCall(callId,"media_stopped");
                            }
                        }
                        sendHostMediaSignal(owner,generation,callId,opId,cardId,fence,mediaSessionId,mediaEpoch,
                            iceRestartEpoch,"transport_state","","","",0,"",
                            "",policy,peerEncReq,"",false,"","","create_offer_failed");
                    }
                }finally{
                    if(phoneLinkPrepareReserved){
                        synchronized(phoneLinkMediaClaimLock){
                            decrementInFlightPhoneLinkPrepareLocked(callId);
                            phoneLinkPrepareReserved=false;
                        }
                    }
                }
                return;
            }

            HostedVoiceSessionManager.WebRtcHostSession rtcSess=hostedVoice.getWebRtcHostSession(mediaSessionId);
            if(rtcSess==null||rtcSess.closed)return;

            if("answer".equals(sigKind)){
                String sdp=sig.optString("sdp");
                if(sdp.isEmpty())return;
                try{
                    JSONObject res=new JSONObject(webRtcEngineClient.acceptAnswer(rtcSess.webrtcHandle,sdp));
                    if(!res.optBoolean("ok",false))return;
                }catch(Exception ignored){
                    return;
                }
                if(!rtcSess.live&&!rtcSess.preflightStarted){
                    rtcSess.preflightStarted=true;
                    io.execute(()->runHostWebRtcPreflight(owner,aEpoch,generation,rtcSess));
                }
                return;
            }

            if("ice_candidate".equals(sigKind)){
                String cand=sig.optString("candidate");
                if(cand.isEmpty())return;
                if("relay_only".equals(rtcSess.mediaPrivacyPolicy)&&!cand.contains(" typ relay"))return;
                JSONObject cObj=Json.obj(
                    "candidate",cand,
                    "sdp_mid",sig.optString("sdp_mid","0"),
                    "sdp_mline_index",sig.optInt("sdp_mline_index",0),
                    "username_fragment",sig.optString("username_fragment")
                );
                webRtcEngineClient.addCandidate(rtcSess.webrtcHandle,cObj.toString());
                return;
            }

            if("ice_restart".equals(sigKind)){
                long nextEpoch=Math.max(rtcSess.iceRestartEpoch+1L,iceRestartEpoch);
                rtcSess.iceRestartEpoch=nextEpoch;
                try{
                    JSONObject offer=new JSONObject(webRtcEngineClient.restartIce(rtcSess.webrtcHandle));
                    if(offer.optBoolean("ok",false)){
                        sendHostMediaSignal(owner,generation,rtcSess.callId,rtcSess.operationId,rtcSess.cardId,
                            new JSONObject(rtcSess.fenceJson),rtcSess.mediaSessionId,rtcSess.mediaEpoch,nextEpoch,
                            "offer",offer.getString("sdp"),"","",0,offer.optString("username_fragment"),
                            rtcSess.transportTier,rtcSess.mediaPrivacyPolicy,rtcSess.peerEncryptionRequired,
                            "",rtcSess.preflightReady,rtcSess.selectedLocalType,rtcSess.selectedRemoteType,
                            sig.optString("reason","ice_restart"));
                    }
                }catch(Exception ignored){}
            }
        });
    }

    private void runHostWebRtcPreflight(Link owner,long aEpoch,long generation,
                                        HostedVoiceSessionManager.WebRtcHostSession rtcSess){
        if(destroyed||rtcSess.closed||aEpoch!=agentEpoch||agent!=owner)return;
        try{
            JSONObject pf=new JSONObject(webRtcEngineClient.runPreflight(
                rtcSess.webrtcHandle,rtcSess.preflightChallenge,10_000));
            if(destroyed||rtcSess.closed||aEpoch!=agentEpoch||agent!=owner)return;
            boolean ok=pf.optBoolean("ok",false)&&pf.optBoolean("ready",false);
            String localType=pf.optString("local_type").trim();
            String remoteType=pf.optString("remote_type").trim();
            String tier=("relay".equals(localType)||"relay".equals(remoteType)||"relay_only".equals(rtcSess.mediaPrivacyPolicy))
                ?"webrtc_turn":"webrtc_direct";
            rtcSess.selectedLocalType=localType;
            rtcSess.selectedRemoteType=remoteType;
            rtcSess.transportTier=tier;
            rtcSess.preflightReady=ok;
            sendHostMediaSignal(owner,generation,rtcSess.callId,rtcSess.operationId,rtcSess.cardId,
                new JSONObject(rtcSess.fenceJson),rtcSess.mediaSessionId,rtcSess.mediaEpoch,rtcSess.iceRestartEpoch,
                "preflight_evidence","","","",0,"",
                tier,rtcSess.mediaPrivacyPolicy,rtcSess.peerEncryptionRequired,
                rtcSess.preflightChallenge,ok,localType,remoteType,ok?"":pf.optString("error","preflight_failed"));
        }catch(Exception ignored){}
    }

    private void triggerHostWebRtcIceRestart(HostedVoiceSessionManager.WebRtcHostSession rtcSess,String reason){
        Link owner=agent;
        long aEpoch=agentEpoch;
        if(destroyed||owner==null||!agentLinkOnline||!owner.webrtcMedia()||rtcSess==null||rtcSess.closed)return;
        long nowMs=hostedVoice.nowMs();
        if(nowMs-rtcSess.lastIceRestartRequestedMs<2_000L)return;
        rtcSess.lastIceRestartRequestedMs=nowMs;
        final long generation=owner.generation();
        hostedSignalIO.execute(()->{
            if(destroyed||rtcSess.closed||aEpoch!=agentEpoch||agent!=owner)return;
            long nextEpoch=rtcSess.iceRestartEpoch+1L;
            rtcSess.iceRestartEpoch=nextEpoch;
            try{
                JSONObject offer=new JSONObject(webRtcEngineClient.restartIce(rtcSess.webrtcHandle));
                if(offer.optBoolean("ok",false)){
                    sendHostMediaSignal(owner,generation,rtcSess.callId,rtcSess.operationId,rtcSess.cardId,
                        new JSONObject(rtcSess.fenceJson),rtcSess.mediaSessionId,rtcSess.mediaEpoch,nextEpoch,
                        "offer",offer.getString("sdp"),"","",0,offer.optString("username_fragment"),
                        rtcSess.transportTier,rtcSess.mediaPrivacyPolicy,rtcSess.peerEncryptionRequired,
                        "",rtcSess.preflightReady,rtcSess.selectedLocalType,rtcSess.selectedRemoteType,reason);
                }
            }catch(Exception ignored){}
        });
    }

    private void sendHostMediaSignal(Link owner,long generation,String callId,String opId,String cardId,
                                     JSONObject fence,String mediaSessionId,long mediaEpoch,long iceRestartEpoch,
                                     String kind,String sdp,String candidate,String sdpMid,int sdpMLineIndex,
                                     String usernameFragment,String transportTier,String mediaPrivacyPolicy,
                                     boolean peerEncryptionRequired,String preflightChallenge,boolean preflightReady,
                                     String selectedLocalType,String selectedRemoteType,String reason){
        JSONObject env=HostedTelephonyWire.buildMediaSignalEnvelope(
            Json.id(),callId,opId,cardId,fence,mediaSessionId,mediaEpoch,iceRestartEpoch,
            "host",kind,sdp,candidate,sdpMid,sdpMLineIndex,usernameFragment,
            transportTier,mediaPrivacyPolicy,peerEncryptionRequired,preflightChallenge,
            preflightReady,selectedLocalType,selectedRemoteType,reason);
        if(env!=null)owner.sendEnvelope(generation,env);
    }
    void flushHostedTelephonyEvents(boolean ignoreCooldown){
        Link link=agent;
        long aEpoch=agentEpoch;
        LocalVowifiController lv=localVowifi;
        if(destroyed||!available||!publishLocalLines||link==null||!agentLinkOnline||!link.hostedTelephony())return;
        String agentId=config==null?"":config.optString("agent_id").trim();
        if(!HostedTelephonyWire.isValidIdentifier(agentId))return;
        long curRev;
        synchronized(hostedStateLock){curRev=Math.max(1L,lastHostedReportRevision);}
        long nowMs=System.currentTimeMillis();
        int sent=0;
        for(Map.Entry<String,JSONObject> ve:pendingHostedVoiceEvents.entrySet()){
            if(sent>=64)break;
            String originId=ve.getKey();
            JSONObject env=ve.getValue();
            if(originId==null||env==null||hostedEventPermanentRejects.contains(originId))continue;
            Long lastAt=hostedEventLastSentMs.get(originId);
            if(!ignoreCooldown&&lastAt!=null&&nowMs-lastAt<HostedTelephonyWire.EVENT_RETRY_INTERVAL_MS)continue;
            if(aEpoch!=agentEpoch||agent!=link)return;
            hostedEventLastSentMs.put(originId,nowMs);
            link.sendEnvelope(link.generation(),env);
            sent++;
        }
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        com.lovitus.mddagent.local.LocalInboundSmsOutboxStore outbox=lv!=null?lv.inboundSmsOutbox()
            :(plc!=null?plc.inboundSmsOutbox():null);
        if(outbox==null)return;
        LocalVowifiController.HostedLineSnapshot liveSnap=lv==null?null:lv.hostedLineSnapshot();
        List<com.lovitus.mddagent.local.LocalInboundSmsOutboxStore.OutboxEntry> pending=outbox.pendingEntries();
        for(com.lovitus.mddagent.local.LocalInboundSmsOutboxStore.OutboxEntry entry:pending){
            if(sent>=64)break;
            if(entry==null||entry.originEventId.isEmpty())continue;
            if(hostedEventPermanentRejects.contains(entry.originEventId))continue;
            Long lastAt=hostedEventLastSentMs.get(entry.originEventId);
            if(!ignoreCooldown&&lastAt!=null&&nowMs-lastAt<HostedTelephonyWire.EVENT_RETRY_INTERVAL_MS)continue;
            JSONObject env=HostedTelephonyWire.buildTelephonyEventEnvelope(entry,agentId,process,liveSnap,curRev);
            if(env==null)continue;
            if(aEpoch!=agentEpoch||agent!=link)return;
            hostedEventLastSentMs.put(entry.originEventId,nowMs);
            link.sendEnvelope(link.generation(),env);
            sent++;
        }
    }
    void handleTelephonyEventAck(JSONObject envelope){
        JSONObject ack=Json.object(envelope,"telephony_event_ack");
        String originEventId=ack.optString("origin_event_id").trim();
        if(originEventId.isEmpty())return;
        hostedEventLastSentMs.remove(originEventId);
        boolean accepted=ack.optBoolean("accepted",false);
        boolean duplicate=ack.optBoolean("duplicate",false);
        boolean retryable=ack.optBoolean("retryable",false);
        String code=ack.optString("code").trim();
        LocalVowifiController lv=localVowifi;
        com.lovitus.mddagent.local.PhoneLinkCompanionController plc=phoneLinkCompanion;
        com.lovitus.mddagent.local.LocalInboundSmsOutboxStore outbox=lv!=null?lv.inboundSmsOutbox()
            :(plc!=null?plc.inboundSmsOutbox():null);
        if(accepted||duplicate){
            pendingHostedVoiceEvents.remove(originEventId);
            hostedEventPermanentRejects.remove(originEventId);
            synchronized(seenLocalOriginEventIds){
                seenLocalOriginEventIds.add(originEventId);
                while(seenLocalOriginEventIds.size()>512)seenLocalOriginEventIds.remove(seenLocalOriginEventIds.iterator().next());
            }
            if(outbox!=null){
                try{outbox.markAckedChecked(originEventId,System.currentTimeMillis());}catch(Exception ignored){}
            }
            changed();
            return;
        }
        if(outbox!=null){
            outbox.recordFlushError(originEventId,code.isEmpty()?"rejected":code);
        }
        if(!retryable){
            pendingHostedVoiceEvents.remove(originEventId);
            hostedEventPermanentRejects.add(originEventId);
        }
    }
    void refreshReaders(){refreshReaders(false);}
    void readerEnvironmentChanged(){
        syncAttachedUsbWithArbiter(false);
        if(destroyed||!available||!sharing)return;readerRecoveryEvent.set(true);refreshReaders();
    }
    void refreshReaderMetadata(){readerRecoveryEvent.set(true);refreshReaders(true);}
    private boolean readerRecoveryAllowed(){return available&&sharing&&!destroyed&&!intentSaving&&call==null&&!smsPending.get();}
    void requestReaderAccess(String attachment){
        if(destroyed||usbAccess==null||attachment==null||attachment.isEmpty())return;
        if(call!=null||smsPending.get()){notice=UiText.of(R.string.account_busy);changed();return;}
        usbAccess.reconcile(true,attachment);changed();
    }
    int readerAccessStatus(UsbDevice device){return usbAccess==null?R.string.reader_usb_wait_permission:usbAccess.status(ReaderUsbAccess.key(device));}
    boolean readerAccessCanRequest(String attachment){return !destroyed&&call==null&&!smsPending.get()&&usbAccess!=null&&usbAccess.canRequest(attachment);}
    private void refreshReaders(boolean explicitMetadata){
        if(destroyed||!available||!sharing)return;
        if(usbAccessCheckPending.compareAndSet(false,true))main.post(()->{
            try{if(usbAccess!=null){usbAccess.reconcile(readerRecoveryAllowed(),null);changed();}}
            finally{usbAccessCheckPending.set(false);}
        });
        ReaderHub owner=hub;Link link=agent;long epoch=readerEpoch;
        if(owner==null)return;
        ReaderScan ticket=new ReaderScan(owner,link,epoch);
        if(!scanOwner.compareAndSet(null,ticket))return;
        try{readerIO.execute(()->{
            try{
                if(ticket.epoch!=readerEpoch||ticket.hub!=hub||ticket.link!=agent||destroyed||!available||!sharing){scanOwner.compareAndSet(ticket,null);return;}
                boolean recheck=readerRecoveryAllowed()&&readerRecoveryEvent.getAndSet(false);
                owner.scan(explicitMetadata,recheck,()->ticket.epoch==readerEpoch&&ticket.hub==hub&&ticket.link==agent&&readerRecoveryAllowed());JSONObject fresh=owner.topology();Map<String,UiText> failures=owner.usbFailures();
                if(!main.post(()->{
                    if(scanOwner.get()!=ticket)return;
                    try{
                        if(ticket.epoch==readerEpoch&&ticket.hub==hub&&ticket.link==agent&&available&&sharing&&!owner.closed){
                            lastReaders=owner.retainCurrentIdentities(fresh);readerUSBFailures=failures;lastReaderAt=android.os.SystemClock.elapsedRealtime();readerStatus=owner.diagnostic;publishReaderHealth();changed();
                        }
                    }finally{scanOwner.compareAndSet(ticket,null);}
                }))scanOwner.compareAndSet(ticket,null);
            }catch(RuntimeException failure){
                owner.diagnostic=UiText.of(R.string.reader_usb_unavailable);
                if(!main.post(()->{
                    if(scanOwner.get()!=ticket)return;
                    try{
                        if(ticket.epoch==readerEpoch&&ticket.hub==hub&&ticket.link==agent&&available&&sharing&&!owner.closed){
                            lastReaders=recoveringReaders();lastReaderAt=0;readerStatus=owner.diagnostic;changed();
                        }
                    }finally{scanOwner.compareAndSet(ticket,null);}
                }))scanOwner.compareAndSet(ticket,null);
            }
        });}catch(RejectedExecutionException rejected){scanOwner.compareAndSet(ticket,null);}
    }
    private void publishReaderHealth(){
        ReaderHub device=hub;Link link=agent;long rEpoch=readerEpoch;long aEpoch=agentEpoch;if(device==null||link==null)return;
        link.health(()->SystemClock.elapsedRealtime()-lastReaderAt>20000?recoveringReaders():device.retainCurrentIdentities(lastReaders),
            ()->aEpoch==agentEpoch&&rEpoch==readerEpoch&&hub==device&&agent==link&&available&&sharing&&!destroyed);
    }
    JSONObject readers(){ReaderHub h=hub;return h==null?Json.obj("readers",new JSONArray()):h.retainCurrentIdentities(lastReaders);}
    volatile long lastReaderAt;
    private static JSONObject recoveringReaders(){return Json.obj("reader_condition","recovering","reader_detail","Fresh reader observation required","readers",new JSONArray(),"modem_condition","disabled");}
    volatile JSONObject lastReaders=recoveringReaders();
    volatile Map<String,UiText> readerUSBFailures=Collections.emptyMap();
    void shareReaders(boolean enabled){if(call!=null){notice=UiText.of(R.string.sharing_call_busy);changed();return;}
        if(!enabled){
            if(usbAccess!=null)usbAccess.cancel();
            readerUSBFailures=Collections.emptyMap();readerRecoveryEvent.set(false);
            final long expected=++sharingIntentEpoch;sharing=false;
            reconcileAgentLinks(false);
            if(arbiter!=null)usbArbiterIO.execute(()->{
                for(UsbReaderArbiter.ReaderSnapshot snap:arbiter.snapshots()){
                    if(snap.state==UsbReaderArbiter.ReaderState.REMOTE_SHARED){
                        try{arbiter.switchMode(snap.readerKey,UsbReaderArbiter.OwnerMode.LOCAL_OWNED,false);}catch(Exception ignored){}
                    }
                }
            });
            readerStatus=UiText.of(R.string.sharing_off);notice=UiText.EMPTY;if(available)promote(false);changed();
            ConfigStore.intent(()->{try{JSONObject saved=store.update(current->current.put("share",false));main.post(()->{if(destroyed||expected!=sharingIntentEpoch)return;config=saved;changed();});}
                catch(Exception failure){main.post(()->{if(destroyed||expected!=sharingIntentEpoch)return;notice=UiText.of(R.string.sharing_save_failed);changed();});}});return;
        }
        if(!available||api==null){notice=UiText.of(R.string.connect_first);changed();return;}
        if(isMemberRole()){notice=UiText.of(R.string.error_owner_required);changed();return;}
        if(!enrollmentPending.compareAndSet(false,true)){notice=UiText.of(R.string.enrollment_busy);changed();return;}
        final long expected=++sharingIntentEpoch,configuration=configurationEpoch;
        notice=UiText.of(R.string.enrolling_readers);changed();final GatewayApi owner=api;
        final String ownerPid=currentPrincipalId().isEmpty()?UiLabels.ROLE_OWNER:currentPrincipalId();
        io.execute(()->{try{String token=config.optString("agent_token"),id=config.optString("agent_id");if(id.isEmpty())id="android-"+Json.id();if(token.isEmpty()){JSONObject response=owner.json("POST","/api/auth/agent-credentials",Json.obj("action","issue","agent_id",id));token=response.getString("agent_token");}
            final String credential=token,identity=id;
            ConfigStore.intent(()->{try{
                if(destroyed||expected!=sharingIntentEpoch||configuration!=configurationEpoch||!available||api!=owner)return;
                JSONObject enrolled=store.update(current->{if(!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");current.put("agent_id",identity);current.put("agent_token",credential);current.put("agent_owner_principal_id",ownerPid);current.put("share",true);});
                main.post(()->{if(destroyed||expected!=sharingIntentEpoch||configuration!=configurationEpoch||!available||api!=owner)return;config=enrolled;sharing=true;promote(false);reconcileAgentLinks(true);syncAttachedUsbWithArbiter(false);notice=UiText.EMPTY;changed();});
            }catch(Exception e){main.post(()->{if(destroyed||expected!=sharingIntentEpoch)return;notice=UiText.of(R.string.enrollment_failed,RemoteCall.safe(e));changed();});}
            finally{enrollmentPending.set(false);changed();}});
        }catch(Exception e){main.post(()->{if(expected==sharingIntentEpoch){notice=UiText.of(R.string.enrollment_failed,RemoteCall.safe(e));changed();}enrollmentPending.set(false);});}});
    }
    public boolean hasAgentCredential(){
        if(isMemberRole())return false;
        JSONObject c=config;
        if(c==null)return false;
        if(c.optString("agent_id").trim().isEmpty()||c.optString("agent_token").trim().isEmpty())return false;
        String ownerPid=c.optString("agent_owner_principal_id").trim();
        String curPid=currentPrincipalId();
        return ownerPid.isEmpty()||curPid.isEmpty()||ownerPid.equals(curPid);
    }
    public boolean publishLocalLines(){return !isMemberRole()&&publishLocalLines;}
    public boolean isAgentLinkOnline(){return agentLinkOnline;}
    public boolean isHostedTelephonyNegotiated(){Link a=agent;return a!=null&&agentLinkOnline&&a.hostedTelephony();}
    public void setPublishLocalLines(boolean enabled){
        if(destroyed||storageResetting)return;
        if(enabled&&isMemberRole()){
            notice=UiText.of(R.string.error_owner_required);
            changed();
            return;
        }
        if(enabled&&!hasAgentCredential()){
            changed();
            return;
        }
        final long expected=++publishIntentEpoch;
        publishLocalLines=enabled;
        reconcileAgentLinks(false);
        changed();
        if(store==null)return;
        ConfigStore.intent(()->{
            try{
                JSONObject saved=store.update(current->current.put("publish_local_lines",enabled));
                main.post(()->{
                    if(destroyed||expected!=publishIntentEpoch)return;
                    config=saved;
                    changed();
                });
            }catch(Exception failure){
                main.post(()->{
                    if(destroyed||expected!=publishIntentEpoch)return;
                    notice=UiText.of(R.string.publish_local_lines_save_failed);
                    changed();
                });
            }
        });
    }
    public void enrollAndSetPublishLocalLines(boolean enabled){
        if(destroyed||storageResetting)return;
        if(enabled&&isMemberRole()){
            notice=UiText.of(R.string.error_owner_required);
            changed();
            return;
        }
        if(!enabled||hasAgentCredential()){
            setPublishLocalLines(enabled);
            return;
        }
        if(!available||api==null){
            notice=UiText.of(R.string.connect_first);
            changed();
            return;
        }
        if(!enrollmentPending.compareAndSet(false,true)){
            notice=UiText.of(R.string.enrollment_busy);
            changed();
            return;
        }
        final long expected=++publishIntentEpoch,configuration=configurationEpoch;
        notice=UiText.of(R.string.enrolling_readers);
        changed();
        final GatewayApi owner=api;
        final String ownerPid=currentPrincipalId().isEmpty()?UiLabels.ROLE_OWNER:currentPrincipalId();
        io.execute(()->{
            try{
                String curOwnerPid=config==null?"":config.optString("agent_owner_principal_id").trim();
                boolean sameOwner=curOwnerPid.isEmpty()||curOwnerPid.equals(ownerPid);
                String id=(sameOwner&&config!=null)?config.optString("agent_id").trim():"";
                if(id.isEmpty())id="android-"+Json.id();
                JSONObject response=owner.json("POST","/api/auth/agent-credentials",
                    Json.obj("action","issue","agent_id",id));
                final String credential=response.getString("agent_token"),identity=id;
                final ConfigStore cs=store;
                if(cs!=null){
                    ConfigStore.intent(()->{
                        try{
                            if(destroyed||expected!=publishIntentEpoch||configuration!=configurationEpoch||!available||api!=owner)return;
                            JSONObject enrolled=cs.update(current->{
                                if(!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");
                                current.put("agent_id",identity);
                                current.put("agent_token",credential);
                                current.put("agent_owner_principal_id",ownerPid);
                                current.put("publish_local_lines",true);
                                if(!current.has("share"))current.put("share",false);
                            });
                            mainDispatcher.post(()->{
                                if(destroyed||expected!=publishIntentEpoch||configuration!=configurationEpoch||!available||api!=owner)return;
                                config=enrolled;
                                publishLocalLines=true;
                                reconcileAgentLinks(true);
                                notice=UiText.EMPTY;
                                changed();
                            });
                        }catch(Exception e){
                            mainDispatcher.post(()->{
                                if(destroyed||expected!=publishIntentEpoch)return;
                                notice=UiText.of(R.string.enrollment_failed,RemoteCall.safe(e));
                                changed();
                            });
                        }finally{
                            enrollmentPending.set(false);
                            changed();
                        }
                    });
                }else{
                    mainDispatcher.post(()->{
                        try{
                            if(destroyed||expected!=publishIntentEpoch||configuration!=configurationEpoch||!available||api!=owner)return;
                            JSONObject next=config();
                            next.put("agent_id",identity);
                            next.put("agent_token",credential);
                            next.put("agent_owner_principal_id",ownerPid);
                            next.put("publish_local_lines",true);
                            if(!next.has("share"))next.put("share",false);
                            config=next;
                            publishLocalLines=true;
                            reconcileAgentLinks(true);
                            notice=UiText.EMPTY;
                        }catch(Exception e){
                            notice=UiText.of(R.string.enrollment_failed,RemoteCall.safe(e));
                        }finally{
                            enrollmentPending.set(false);
                            changed();
                        }
                    });
                }
            }catch(Exception e){
                mainDispatcher.post(()->{
                    if(expected==publishIntentEpoch){
                        notice=UiText.of(R.string.enrollment_failed,RemoteCall.safe(e));
                        changed();
                    }
                    enrollmentPending.set(false);
                });
            }
        });
    }
    JSONObject config(){try{return new JSONObject(config.toString());}catch(Exception e){return new JSONObject();}}
    boolean online(){return available&&online;}
    public boolean available(){return available;}
    boolean hasLoadedConfiguration(){return configurationLoaded;}
    boolean sharing(){return sharing;}
    String readerLinkDiagnostic(){Link current=agent;return current==null?"":current.diagnostic();}
    boolean intentSaving(){return intentSaving||enrollmentPending.get();}
    boolean messageBusy(){return smsPending.get();}
    boolean accountBusy(){return call!=null&&call.busy()||smsPending.get()||enrollmentPending.get();}
    void prepareStorageReset(){
        // Any call object can still own an unknown remote operation, even while not busy.
        if(call!=null||accountBusy()||intentSaving()||loginPending.get())throw new IllegalStateException(getString(R.string.account_busy));
        ConfigStore.requireResettable(config);
        stopConnections();sharing=false;publishLocalLines=false;sharingIntentEpoch++;publishIntentEpoch++;intentSaving=true;storageResetting=true;
        connection=UiText.of(R.string.paused);stopForeground(STOP_FOREGROUND_REMOVE);clearForegroundState();changed();
    }
    void finishStorageReset(JSONObject fresh){
        if(destroyed)return;
        store=new ConfigStore(this);intentSaving=false;storageResetting=false;
        if(fresh!=null){
            config=fresh;catalogNumbers=new JSONArray();
            snapshot=Json.obj("lines",new JSONArray(),"incoming_lines",new JSONArray(),"messages",new JSONArray(),"cellular_calls",new JSONArray());
            synchronized(announced){announced.clear();}
            resetRemoteIncomingTracking();
            getSystemService(NotificationManager.class).cancelAll();
        }
        notice=UiText.of(fresh==null?R.string.settings_unavailable:R.string.storage_reset_done);changed();
    }
    void addListener(Runnable l){listeners.addIfAbsent(l);}
    void removeListener(Runnable l){listeners.remove(l);}
    private synchronized void captureActivity(){
        String phase=call==null?"":call.phase;
        if(!activityObserved){activityObserved=true;activityAvailable=available;activityOnline=online;activitySharing=sharing;activityReaderOnline=readerLinkOnline;activityConnection=connection.resource;activityNotice=notice.resource;activityCallPresent=call!=null;activityCallPhase=phase;return;}
        if(activityAvailable!=available)activityLog.add(available?R.string.activity_agent_started:R.string.activity_agent_paused);
        if(activityOnline!=online)activityLog.add(online?R.string.activity_gateway_connected:R.string.activity_gateway_disconnected);
        if(activityConnection!=connection.resource&&connection.resource==R.string.link_upgrade)activityLog.add(R.string.activity_core_mobile_404);
        if(activityNotice!=notice.resource){int event=activityForNotice(notice.resource);if(event!=0)activityLog.add(event);}
        if(activitySharing!=sharing)activityLog.add(sharing?R.string.activity_reader_sharing_started:R.string.activity_reader_sharing_stopped);
        if(activityReaderOnline!=readerLinkOnline)activityLog.add(readerLinkOnline?R.string.activity_reader_connected:R.string.activity_reader_disconnected);
        if(activityCallPresent!= (call!=null))activityLog.add(call==null?R.string.activity_call_cleared:R.string.activity_call_recovery);
        else if(call!=null&&!phase.equals(activityCallPhase)){
            if(phase.equals("ACTIVE"))activityLog.add(R.string.activity_call_active);
            else if(phase.equals("ENDING"))activityLog.add(R.string.activity_call_ending);
            else if(phase.equals("TERMINAL"))activityLog.add(R.string.activity_call_terminal);
        }
        activityAvailable=available;activityOnline=online;activitySharing=sharing;activityReaderOnline=readerLinkOnline;activityConnection=connection.resource;activityNotice=notice.resource;activityCallPresent=call!=null;activityCallPhase=phase;
    }
    private static int activityForNotice(int resource){
        if(resource==R.string.message_saving)return R.string.activity_sms_started;
        if(resource==R.string.message_result_returned)return R.string.activity_sms_result_returned;
        if(resource==R.string.message_not_dispatched)return R.string.activity_sms_not_dispatched;
        if(resource==R.string.message_unknown_id)return R.string.activity_sms_unconfirmed;
        if(resource==R.string.message_sync_failed)return R.string.activity_sms_sync_failed;
        if(resource==R.string.message_sync_gap)return R.string.activity_sms_sync_gap;
        return 0;
    }
    private void cancelPendingSmsNoticeClear(){
        ScheduledFuture<?> task=smsNoticeClearTask;
        smsNoticeClearTask=null;
        if(task!=null)task.cancel(false);
    }
    void scheduleSmsNoticeAutoClear(String opId){
        cancelPendingSmsNoticeClear();
        if(destroyed||opId==null||opId.isEmpty())return;
        try{
            smsNoticeClearTask=loop.schedule(()->{
                if(destroyed)return;
                if(opId.equals(lastSmsNoticeOpId)&&notice.resource==R.string.message_result_returned){
                    notice=UiText.EMPTY;
                    lastSmsNoticeOpId="";
                    smsNoticeClearTask=null;
                    changed();
                }
            },smsNoticeAutoClearMs,TimeUnit.MILLISECONDS);
        }catch(RejectedExecutionException ignored){}
    }
    public void dismissNotice(){
        notice=UiText.EMPTY;
        lastSmsNoticeOpId="";
        cancelPendingSmsNoticeClear();
        changed();
    }
    boolean reconcileSmsNoticeFromEvents(JSONArray received){
        String trackedOpId=lastSmsNoticeOpId;
        if(trackedOpId==null||trackedOpId.isEmpty()||received==null)return false;
        boolean sawFailed=false;
        boolean sawSubmittedOrDelivery=false;
        for(int i=0;i<received.length();i++){
            JSONObject ev=received.optJSONObject(i);
            if(ev==null)continue;
            if(!trackedOpId.equals(ev.optString("message_id")))continue;
            String state=ev.optString("state");
            String kind=ev.optString("kind");
            if("failed".equals(state)){
                sawFailed=true;
                break;
            }
            if("delivery".equals(kind)||"submitted".equals(kind)){
                sawSubmittedOrDelivery=true;
            }
        }
        if(!sawFailed&&!sawSubmittedOrDelivery)return false;
        if(!trackedOpId.equals(lastSmsNoticeOpId))return false;
        lastSmsNoticeOpId="";
        cancelPendingSmsNoticeClear();
        if(sawFailed){
            notice=UiText.of(R.string.message_failure_observed);
        }else if(notice.resource==R.string.message_result_returned||notice.resource==R.string.message_saving){
            notice=UiText.EMPTY;
        }
        changed();
        return true;
    }
    void changed(){
        captureActivity();
        String tileSig=available+"|"+isCallBusyForTile()+"|"+isEuiccBusyForTile();
        boolean refreshTile;
        synchronized(tileRefreshLock){
            if(!tileSig.equals(lastTileRefreshSig)){
                lastTileRefreshSig=tileSig;
                refreshTile=true;
            }else{
                refreshTile=false;
            }
        }
        if(refreshTile)tileRefreshHost.requestRefresh(this);
        if(uiDispatchPending.compareAndSet(false,true)){
            boolean posted=mainDispatcher.post(()->{
                uiDispatchPending.set(false);
                if(destroyed)return;
                for(Runnable l:listeners)l.run();
                updateForegroundNotificationIfChanged();
            });
            if(!posted)uiDispatchPending.set(false);
        }
    }
    void updateForegroundNotificationIfChanged(){
        if(destroyed||!foreground)return;
        ForegroundHost host=foregroundHost;
        if(!host.hasPostNotificationsPermission())return;
        String sig=availabilityNotificationSignature();
        if(sig.equals(lastAvailabilityNotifSig))return;
        int curBadge=Math.max(0,unreadSmsCount())+Math.max(0,missedCallCount());
        boolean urgent=sig.startsWith("call|")||lastAvailabilityNotifSig.startsWith("call|")||curBadge>lastAvailabilityBadgeNumber;
        long nowMs=nowElapsedMs();
        synchronized(fgNotifLock){
            if(shouldThrottleForegroundNotify(screenInteractive,urgent,nowMs,lastAvailabilityNotifSentMs,FG_NOTIF_COALESCE_MIN_INTERVAL_MS)){
                if(deferredAvailabilityNotifTask==null||deferredAvailabilityNotifTask.isDone()){
                    long waitMs=Math.max(100L,FG_NOTIF_COALESCE_MIN_INTERVAL_MS-(nowMs-lastAvailabilityNotifSentMs));
                    try{
                        deferredAvailabilityNotifTask=loop.schedule(()->{
                            if(destroyed)return;
                            mainDispatcher.post(this::updateForegroundNotificationIfChanged);
                        },waitMs,TimeUnit.MILLISECONDS);
                    }catch(RejectedExecutionException ignored){}
                }
                return;
            }
            if(deferredAvailabilityNotifTask!=null){
                deferredAvailabilityNotifTask.cancel(false);
                deferredAvailabilityNotifTask=null;
            }
            lastAvailabilityNotifSentMs=nowMs;
            lastAvailabilityBadgeNumber=curBadge;
        }
        Notification note=host.buildAvailabilityNotification();
        try{
            host.notifyAvailability(1,note);
            lastAvailabilityNotifSig=sig;
        }catch(RuntimeException ignored){}
    }
    static final class NotificationSummary{
        final String title;
        final String oneLineText;
        final String expandedText;
        final String gatewayPart;
        final String localPart;
        final String unreadPart;
        final int readyCount;
        final int attachedCount;
        final int totalCount;
        final int unreadSms;
        final int missedCalls;
        final int badgeNumber;
        final String signature;
        NotificationSummary(String title,String oneLineText,String expandedText,
                            String gatewayPart,String localPart,String unreadPart,
                            int readyCount,int attachedCount,int totalCount,
                            int unreadSms,int missedCalls,String signature){
            this.title=title;
            this.oneLineText=oneLineText;
            this.expandedText=expandedText;
            this.gatewayPart=gatewayPart;
            this.localPart=localPart;
            this.unreadPart=unreadPart;
            this.readyCount=readyCount;
            this.attachedCount=attachedCount;
            this.totalCount=totalCount;
            this.unreadSms=unreadSms;
            this.missedCalls=missedCalls;
            this.badgeNumber=unreadSms+missedCalls;
            this.signature=signature;
        }
    }
    static NotificationSummary buildNotificationSummary(boolean available,boolean online,String connectionLabel,
                                                        JSONArray lines,LocalVowifiController.State localState,
                                                        boolean hasLocalReader,boolean hasSharedReader,
                                                        boolean sharing,boolean waitingUsbPermission,
                                                        int unreadSms,int missedCalls){
        int[] counts=UiLabels.countRemoteLineReadiness(lines,available&&online);
        int readyCount=counts[0],attachedCount=counts[1],totalCount=counts[2];
        int safeUnreadSms=Math.max(0,unreadSms);
        int safeMissedCalls=Math.max(0,missedCalls);
        int badgeNumber=safeUnreadSms+safeMissedCalls;
        String cleanConn=connectionLabel==null?"":connectionLabel.trim();

        String gatewayPart;
        String gatewayTitle;
        if(!available){
            gatewayPart="Offline Local Mode";
            gatewayTitle="Offline Local Mode";
        }else if(online){
            if(attachedCount>0){
                gatewayPart="Gateway online · "+readyCount+"/"+attachedCount;
                gatewayTitle="Gateway online ("+readyCount+"/"+attachedCount+")";
            }else if(totalCount>0){
                gatewayPart="Gateway online · 0/"+totalCount;
                gatewayTitle="Gateway online (0/"+totalCount+")";
            }else{
                String base=cleanConn.isEmpty()?"Gateway online":cleanConn;
                gatewayPart=base;
                gatewayTitle=base;
            }
        }else{
            String base=cleanConn.isEmpty()?"Connecting":cleanConn;
            gatewayPart=base;
            gatewayTitle=base;
        }

        String simTag="";
        if(localState!=null){
            String carrier="";
            if(localState.simIdentity!=null){
                if(localState.simIdentity.efSpn!=null&&!localState.simIdentity.efSpn.trim().isEmpty()){
                    carrier=localState.simIdentity.efSpn.trim();
                }else if(localState.simIdentity.carrierProfile!=null&&!localState.simIdentity.carrierProfile.trim().isEmpty()){
                    carrier=localState.simIdentity.carrierProfile.trim();
                }
            }
            String rawIccid=(localState.sessionIccid!=null&&!localState.sessionIccid.isEmpty())
                ?localState.sessionIccid:(localState.simIdentity==null?"":localState.simIdentity.iccid);
            String shortIccid=UiLabels.middleIccid(rawIccid);
            simTag=!carrier.isEmpty()?carrier:shortIccid;
        }

        String localPart;
        String localStateKey;
        String localTitle;
        if(localState!=null&&localState.imsRegistered){
            localPart=simTag.isEmpty()?"Local VoWiFi Ready":("Local VoWiFi Ready · "+simTag);
            localTitle="Local VoWiFi Ready";
            localStateKey="reg|"+simTag+"|"+(localState.localIp==null?"":localState.localIp);
        }else if(localState!=null&&localState.desiredRegistered
                &&(localState.reconnecting
                    ||(localState.registrationState==LocalVowifiController.RegistrationState.REGISTERING&&localState.reconnectAttempt>0))){
            int attempt=Math.max(1,localState.reconnectAttempt);
            localPart="Local VoWiFi Reconnecting (#"+attempt+")";
            localTitle="Local VoWiFi Reconnecting";
            localStateKey="recon|"+attempt;
        }else if(localState!=null&&localState.registrationState==LocalVowifiController.RegistrationState.REGISTERING){
            localPart="Local VoWiFi Registering";
            localTitle="Local VoWiFi Registering";
            localStateKey="registering";
        }else if(waitingUsbPermission){
            localPart="USB access required";
            localTitle="Offline Local Mode";
            localStateKey="usb_perm";
        }else if(sharing&&hasSharedReader){
            localPart="Shared";
            localTitle="Offline Local Mode";
            localStateKey="shared";
        }else if(sharing){
            localPart="Reader sharing on";
            localTitle="Offline Local Mode";
            localStateKey="sharing";
        }else if(hasLocalReader){
            localPart=simTag.isEmpty()?"Local reader ready":("Local SIM · "+simTag);
            localTitle="Offline Local Mode";
            localStateKey="local_idle|"+simTag;
        }else{
            localPart="No local reader";
            localTitle="Offline Local Mode";
            localStateKey="no_reader";
        }

        String unreadPart;
        if(safeUnreadSms>0&&safeMissedCalls>0){
            unreadPart=safeUnreadSms+" unread SMS · "+safeMissedCalls+" missed";
        }else if(safeUnreadSms>0){
            unreadPart=safeUnreadSms+" unread SMS";
        }else if(safeMissedCalls>0){
            unreadPart=safeMissedCalls+" missed call"+(safeMissedCalls==1?"":"s");
        }else{
            unreadPart="";
        }

        String headline=available?gatewayTitle:localTitle;
        String title="MDD · "+headline+(badgeNumber>0?(" · "+badgeNumber+" new"):"");
        String oneLine=(available?(gatewayPart+" · "+localPart):(localPart+" · "+gatewayPart))
            +(unreadPart.isEmpty()?"":(" · "+unreadPart));
        StringBuilder expanded=new StringBuilder();
        expanded.append("Gateway: ").append(gatewayPart);
        if(available&&online&&totalCount>attachedCount){
            expanded.append(" (").append(totalCount-attachedCount).append(" offline)");
        }
        expanded.append("\nLocal SIM: ").append(localPart);
        if(!unreadPart.isEmpty()){
            expanded.append("\nAttention: ").append(unreadPart);
        }
        String signature="idle|a="+available
            +"|o="+online
            +"|c="+cleanConn
            +"|l="+readyCount+"/"+attachedCount+"/"+totalCount
            +"|loc="+localStateKey
            +"|u="+safeUnreadSms+"/"+safeMissedCalls
            +"|s="+sharing+"/"+hasSharedReader+"/"+hasLocalReader
            +"|w="+waitingUsbPermission;
        return new NotificationSummary(title,oneLine,expanded.toString(),
            gatewayPart,localPart,unreadPart,readyCount,attachedCount,totalCount,
            safeUnreadSms,safeMissedCalls,signature);
    }
    NotificationSummary currentNotificationSummary(){
        boolean hasCtx=getBaseContext()!=null;
        String connPart=hasCtx?connection.render(this):("res:"+connection.resource);
        boolean waiting=usbAccess!=null&&usbAccess.waiting();
        boolean hasLocalReader=false;
        boolean hasSharedReader=false;
        UsbReaderArbiter currentArbiter=arbiter;
        if(currentArbiter!=null){
            for(UsbReaderArbiter.ReaderSnapshot snap:currentArbiter.snapshots()){
                if(!snap.attached)continue;
                if(snap.state==UsbReaderArbiter.ReaderState.LOCAL_OWNED)hasLocalReader=true;
                else if(snap.state==UsbReaderArbiter.ReaderState.REMOTE_SHARED)hasSharedReader=true;
            }
        }
        LocalVowifiController.State lvState=localVowifi==null?null:localVowifi.state();
        JSONArray lines=Json.array(snapshot,"lines");
        return buildNotificationSummary(available,online,connPart,lines,lvState,
            hasLocalReader,hasSharedReader,sharing,waiting,unreadSmsCount(),missedCallCount());
    }
    String availabilityNotificationSignature(){
        RemoteCall c=call;
        LocalVowifiController.State lvState=localVowifi==null?null:localVowifi.state();
        LocalVowifiController.ActiveCall localActive=lvState==null?null:lvState.activeCall;
        boolean hasCall=c!=null||localActive!=null;
        boolean hasCtx=getBaseContext()!=null;
        if(hasCall){
            String summary;
            if(c!=null){
                summary=hasCtx?c.state.render(this):("rc:"+c.state.resource);
            }else{
                summary="lv:"+(localActive.peer==null?"":localActive.peer);
            }
            boolean muted=c!=null?c.isAudioMuted():lvState.audioMuted;
            return "call|"+summary+"|m="+muted;
        }
        return currentNotificationSummary().signature;
    }
    boolean isCallBusyForTile(){return call!=null||(localVowifi!=null&&localVowifi.hasActiveCall());}
    boolean isEuiccBusyForTile(){return arbiter!=null&&arbiter.hasAnyEuiccWriteBarrier();}
    boolean isBusyForTileToggle(){return isCallBusyForTile()||isEuiccBusyForTile();}
    LocalEsimNotificationStore notificationStore(){return notificationStore;}
    private PendingIntent openIntent(int id){return PendingIntent.getActivity(this,id,new Intent(this,MainActivity.class).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP),PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);}
    private Notification notification(){
        RemoteCall c=call;
        LocalVowifiController.State lvState=localVowifi==null?null:localVowifi.state();
        LocalVowifiController.ActiveCall localActive=lvState==null?null:lvState.activeCall;
        boolean hasCall=c!=null||localActive!=null;
        Notification publicNote=new Notification.Builder(this,"availability")
            .setSmallIcon(com.lovitus.mddagent.R.drawable.ic_agent)
            .setContentTitle(getString(R.string.app_name))
            .setContentText(getString(hasCall?R.string.ongoing_call_privacy:R.string.service_running_privacy))
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .build();
        Notification.Builder b=new Notification.Builder(this,"availability")
            .setSmallIcon(com.lovitus.mddagent.R.drawable.ic_agent)
            .setContentTitle(getString(R.string.app_name))
            .setContentIntent(openIntent(1))
            .setOngoing(true)
            .setVisibility(Notification.VISIBILITY_PRIVATE)
            .setPublicVersion(publicNote);
        if(hasCall){
            String summary=c!=null?c.state.render(this):(getString(R.string.local_vowifi_label)+" · "+(localActive.peer.isEmpty()?getString(R.string.unknown):localActive.peer));
            boolean muted=c!=null?c.isAudioMuted():lvState.audioMuted;
            PendingIntent hangupPi=PendingIntent.getService(this,10,new Intent(this,AgentService.class).setAction(ACTION_HANGUP),PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
            b.setContentText(summary)
                .setCategory(Notification.CATEGORY_CALL)
                .addAction(new Notification.Action.Builder(null,getString(R.string.hangup),hangupPi).build());
            if(c!=null||(localActive!=null&&!localActive.isRemoteCoreHosted())){
                PendingIntent mutePi=PendingIntent.getService(this,11,new Intent(this,AgentService.class).setAction(ACTION_TOGGLE_MUTE),PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
                b.addAction(new Notification.Action.Builder(null,getString(muted?R.string.unmute:R.string.mute),mutePi).build());
            }
        }else{
            NotificationSummary summary=currentNotificationSummary();
            b.setContentTitle(summary.title)
                .setContentText(summary.oneLineText)
                .setStyle(new Notification.BigTextStyle().bigText(summary.expandedText))
                .setNumber(summary.badgeNumber)
                .setCategory(Notification.CATEGORY_SERVICE);
            if(!available&&lvState!=null&&lvState.desiredRegistered){
                PendingIntent stopLocalPi=PendingIntent.getService(this,12,new Intent(this,AgentService.class).setAction(ACTION_LOCAL_VOWIFI_STOP),PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
                b.addAction(new Notification.Action.Builder(null,getString(R.string.local_vowifi_unregister),stopLocalPi).build());
            }else{
                PendingIntent pausePi=PendingIntent.getService(this,1,new Intent(this,AgentService.class).setAction(PAUSE),PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
                b.addAction(new Notification.Action.Builder(null,getString(R.string.pause),pausePi).build());
            }
        }
        return b.build();
    }
    interface ForegroundHost{
        boolean hasRecordAudioPermission();
        boolean hasPostNotificationsPermission();
        Notification buildAvailabilityNotification();
        void startAvailabilityForeground(int id,Notification note,int type);
        void notifyAvailability(int id,Notification note);
    }
    private volatile ForegroundHost foregroundHost=new ForegroundHost(){
        @Override public boolean hasRecordAudioPermission(){return checkSelfPermission(android.Manifest.permission.RECORD_AUDIO)==android.content.pm.PackageManager.PERMISSION_GRANTED;}
        @Override public boolean hasPostNotificationsPermission(){return Build.VERSION.SDK_INT<33||checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)==android.content.pm.PackageManager.PERMISSION_GRANTED;}
        @Override public Notification buildAvailabilityNotification(){return notification();}
        @Override public void startAvailabilityForeground(int id,Notification note,int type){if(Build.VERSION.SDK_INT>=29)startForeground(id,note,type);else startForeground(id,note);}
        @Override public void notifyAvailability(int id,Notification note){if(note==null)return;if(Build.VERSION.SDK_INT>=33&&checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)!=android.content.pm.PackageManager.PERMISSION_GRANTED)return;NotificationManager nm=getSystemService(NotificationManager.class);if(nm!=null)nm.notify(id,note);}
    };
    void setForegroundHostForTest(ForegroundHost host){if(host!=null)this.foregroundHost=host;}
    boolean isForeground(){return foreground;}
    private static boolean isForegroundStartDenied(RuntimeException ex){
        if(ex instanceof SecurityException)return true;
        if(Build.VERSION.SDK_INT>=31&&ex instanceof ForegroundServiceStartNotAllowedException)return true;
        return "android.app.ForegroundServiceStartNotAllowedException".equals(ex.getClass().getName());
    }
    boolean promote(boolean microphone){
        return promoteInternal(microphone,false);
    }
    private boolean promoteInternal(boolean microphone,boolean forceStartCall){
        ForegroundHost host=foregroundHost;
        boolean micGranted=microphone&&host.hasRecordAudioPermission();
        int type=computeForegroundServiceType(Build.VERSION.SDK_INT,micGranted);
        String sig=availabilityNotificationSignature();
        boolean typeChanged=(type!=activeForegroundType)||(micGranted!=activeForegroundMic);
        if(!forceStartCall&&foreground&&!typeChanged){
            if(!sig.equals(lastAvailabilityNotifSig)&&host.hasPostNotificationsPermission()){
                Notification note=host.buildAvailabilityNotification();
                try{
                    host.notifyAvailability(1,note);
                    lastAvailabilityNotifSig=sig;
                }catch(RuntimeException ignored){}
            }
            return !microphone||micGranted;
        }
        Notification note=host.buildAvailabilityNotification();
        try{
            host.startAvailabilityForeground(1,note,type);
            foreground=true;
            activeForegroundType=type;
            activeForegroundMic=micGranted;
            lastAvailabilityNotifSig=sig;
            synchronized(fgNotifLock){
                lastAvailabilityNotifSentMs=nowElapsedMs();
                lastAvailabilityBadgeNumber=Math.max(0,unreadSmsCount())+Math.max(0,missedCallCount());
                if(deferredAvailabilityNotifTask!=null){
                    deferredAvailabilityNotifTask.cancel(false);
                    deferredAvailabilityNotifTask=null;
                }
            }
            return !microphone||micGranted;
        }catch(RuntimeException denied){
            if(!isForegroundStartDenied(denied))throw denied;
            if(microphone){
                promoteInternal(false,true);
                return false;
            }
            if(foreground&&host.hasPostNotificationsPermission()){
                try{
                    host.notifyAvailability(1,note);
                    lastAvailabilityNotifSig=sig;
                }catch(RuntimeException ignored){}
            }
            return false;
        }
    }
    void begin(CallPlan plan)throws Exception{
        if(!online()||api==null)throw new IllegalStateException(getString(R.string.connect_first));
        JSONObject snapLine=snapshotLine(plan.line);
        if(plan.incoming==null&&snapLine!=null&&!UiLabels.canDialOutbound(snapLine)){
            throw new IllegalStateException(getBaseContext()!=null?getString(R.string.capability_dial_not_granted):"Outbound dialing not granted");
        }
        if(plan.incoming!=null&&snapLine!=null&&!UiLabels.canAnswerIncoming(snapLine)){
            throw new IllegalStateException(getBaseContext()!=null?getString(R.string.capability_answer_not_granted):"Answering incoming calls not granted");
        }
        if(call!=null||(localVowifi!=null&&localVowifi.hasActiveCall()))throw new IllegalStateException(getString(R.string.account_busy));
        String resToken="remote-call:"+plan.operation;
        if(!deviceCallArbiter.tryAcquire(resToken,DeviceCallArbiter.OwnerKind.REMOTE_CALL)){
            throw new IllegalStateException(getString(R.string.account_busy));
        }
        // The IO owner performs authoritative exact-line validation, including paged lines.
        if(!promote(true)){
            deviceCallArbiter.release(resToken);
            throw new IllegalStateException(getString(R.string.microphone_permission_needed));
        }
        RemoteCall next=new RemoteCall(this,api,plan,io);call=next;remoteCallReservationToken=resToken;notice=UiText.EMPTY;
        if(plan.incoming!=null){
            String handledTag=plan.hosted
                ?("hosted:"+plan.incomingEventId)
                :("cellular".equals(plan.mode)
                    ?("cell:"+plan.incoming.optString("incoming_event_id"))
                    :("call:"+plan.incoming.optString("call_id")));
            if(!handledTag.endsWith(":"))markRemoteIncomingHandled(handledTag);
        }
        try{next.wake=getSystemService(PowerManager.class).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK,"mdd:active-call");next.wake.acquire(2*60*60*1000L);next.start();}
        catch(RuntimeException failure){next.invalidate();releaseWake(next);if(call==next){call=null;releaseRemoteCallReservation();}if(!destroyed&&available)promote(false);changed();throw failure;}
        changed();}
    private void releaseRemoteCallReservation(){
        String tok=remoteCallReservationToken;
        remoteCallReservationToken="";
        if(!tok.isEmpty())deviceCallArbiter.release(tok);
    }
    boolean ownsCall(RemoteCall owner){return !destroyed&&call==owner;}
    private void invalidateCall(){RemoteCall old=call;if(old!=null)old.invalidate();releaseRemoteCallReservation();}
    void microphoneFinished(RemoteCall owner){mainDispatcher.post(()->{releaseWake(owner);if(!destroyed&&available&&(call==owner||call==null))promote(false);});}
    private void releaseWake(RemoteCall owner){if(owner.wake!=null&&owner.wake.isHeld())owner.wake.release();owner.wake=null;}
    void callAudioEnded(RemoteCall owner){microphoneFinished(owner);if(owner.submitted)owner.reconcile();changed();}
    void reconcileSoon(RemoteCall owner){
        if(destroyed)return;
        try{loop.schedule(()->{if(available&&call==owner&&!owner.phase.equals("TERMINAL"))owner.reconcile();},1,TimeUnit.SECONDS);}catch(RejectedExecutionException ignored){}
    }
    void clearCall(RemoteCall owner,UiText message){mainDispatcher.post(()->{if(ownsCall(owner)){releaseWake(owner);notice=message;call=null;releaseRemoteCallReservation();readerEnvironmentChanged();changed();}});}
    void hangup(){RemoteCall c=call;if(c!=null)c.hangup();}
    void reject(JSONObject line,String mode,JSONObject incoming,Runnable confirmed){if(!online()||api==null)return;final GatewayApi owner=api;
        boolean hosted=UiLabels.isAgentHostedLine(line);
        if(incoming!=null){
            String handledTag=hosted
                ?("hosted:"+incoming.optString("incoming_event_id",incoming.optString("call_id")))
                :("cellular".equals(mode)
                    ?("cell:"+incoming.optString("incoming_event_id"))
                    :("call:"+incoming.optString("call_id")));
            if(!handledTag.endsWith(":"))markRemoteIncomingHandled(handledTag);
        }
        io.execute(()->{try{
        if(hosted){
            String lineId=line.getString("id");
            String cardId=line.optString("card_id");
            String incomingEventId=incoming.optString("incoming_event_id");
            String callId=incoming.optString("call_id",incomingEventId);
            String opId=Json.id();
            JSONObject prepReq=Json.obj(
                "line_id",lineId,
                "expected_card_id",cardId,
                "direction","in",
                "incoming_event_id",incomingEventId,
                "call_id",callId,
                "operation_id",opId,
                "client_instance","android-"+process
            );
            long rev=line.optLong("execution_revision",incoming.optLong("execution_revision",0L));
            if(rev>0L)prepReq.put("expected_execution_revision",rev);
            JSONObject adm=owner.json("POST","/v1/calls/admissions",prepReq);
            String admId=adm.getString("admission_id");
            String leaseId=adm.getString("owner_lease_id");
            try{
                JSONObject actRes=owner.json("POST","/v1/calls/admissions/"+CallPlan.encode(admId)+"/actions",Json.obj(
                    "action","reject",
                    "operation_id",Json.id(),
                    "owner_lease_id",leaseId,
                    "reason_code","user_rejected",
                    "incoming_event_id",incomingEventId
                ));
                String code=actRes.optString("code");
                String st=actRes.optString("state");
                if(!"rejected".equals(code)&&!"rejected".equals(st)&&!"ended".equals(st)){
                    throw new IllegalStateException("Hosted incoming rejection not confirmed");
                }
            }catch(Exception actErr){
                try{owner.json("DELETE","/v1/calls/admissions/"+CallPlan.encode(admId),null);}catch(Exception ignored){}
                throw actErr;
            }
            notice=UiText.of(R.string.declined);
            mainDispatcher.post(()->{if(api==owner)confirmed.run();});
            return;
        }
        JSONObject b=Json.obj("operation_id",Json.id());if(mode.equals("cellular"))b.put("incoming_event_id",incoming.getString("incoming_event_id")).put("expected_card_id",incoming.getString("card_id")).put("sim_session_generation",incoming.getString("sim_session_generation")).put("native_call_index",incoming.getInt("native_call_index")).put("call_occurrence",incoming.getLong("occurrence"));else b.put("call_id",incoming.getString("call_id")).put("reason_code","user_rejected");
        JSONObject result=owner.json("POST","/v1/lines/"+CallPlan.encode(line.getString("id"))+"/"+mode+"/calls/"+(mode.equals("cellular")?"reject":"incoming/reject"),b);
        boolean exact=mode.equals("cellular")?"cellular_incoming_rejected".equals(result.optString("code"))&&incoming.getString("incoming_event_id").equals(result.optString("incoming_event_id")):
            result.optBoolean("accepted")&&"rejected".equals(result.optString("code"))&&incoming.getString("call_id").equals(result.optString("call_id"))&&b.getString("operation_id").equals(result.optString("operation_id"));
        if(!exact)throw new IllegalStateException("Incoming rejection not confirmed");notice=UiText.of(R.string.declined);mainDispatcher.post(()->{if(api==owner)confirmed.run();});
    }catch(Exception e){notice=UiText.of(R.string.decline_unknown);}changed();});}
    void sendSMS(JSONObject line,String mode,String to,String body)throws Exception{
        if(!online()||api==null)throw new IllegalStateException(getString(R.string.connect_first));
        if(!UiLabels.canSendSms(line))throw new IllegalStateException(getBaseContext()!=null?getString(R.string.capability_send_sms_not_granted):"SMS sending not granted");
        if(!smsPending.compareAndSet(false,true))throw new IllegalStateException(getString(R.string.message_busy));
        final String id=Json.id();final JSONObject payload;try{payload=CallPlan.sms(line.getString("card_id"),to,body,id);}catch(Exception e){smsPending.set(false);throw e;}
        final String path="/v1/lines/"+CallPlan.encode(line.getString("id"))+"/"+mode+(mode.equals("cellular")?"/messages":"/messages/send");final GatewayApi owner=api;
        final JSONObject cachedLine=snapshotLine(line.getString("id"));
        // Durable uncertainty marker before side effects, never an automatic resend queue.
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId=id;
        notice=UiText.of(R.string.message_saving);changed();io.execute(()->{
            String scope="";boolean recorded=false,dispatch=false;
            try{
                scope=owner.authenticatedScope();final JSONObject exact=owner.exactLine(line.getString("id"),line.getString("card_id"),cachedLine!=null?cachedLine:line);GatewayApi.requireReady(exact,mode+"_sms");
                if(!UiLabels.canSendSms(exact)){
                    throw new GatewayApi.Failure(403,Json.obj("code","grant_revoked","layer","authorization","dispatch_state","not_dispatched","dispatched",false,"line_id",line.getString("id"),"capability","send_sms"));
                }
                final String account=scope;
                store.update(current->{if(!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");MessageJournal.begin(current,account,id,exact,mode,payload.getString("recipient"),payload.getString("body"));current.put("account_scope",account);});
                recorded=true;
                refreshPrivateState(owner);
                if(api!=owner||!available)throw new IllegalStateException("Connection owner changed");
                owner.exactLine(line.getString("id"),line.getString("card_id"),exact);
                dispatch=true;
                JSONObject result=owner.json("POST",path,payload);
                store.update(current->MessageJournal.response(current,account,id,result));
                if(api==owner){
                    notice=UiText.of(R.string.message_result_returned);
                    lastSmsNoticeOpId=id;
                    scheduleSmsNoticeAutoClear(id);
                }
            }catch(Exception e){
                boolean provenNotDispatched=!dispatch||(e instanceof GatewayApi.Failure&&((GatewayApi.Failure)e).isProvenNotDispatched());
                if(recorded&&provenNotDispatched){final String account=scope;try{store.update(current->MessageJournal.notDispatched(current,account,id));}catch(Exception ignored){}}
                if(recorded){final String account=scope;try{store.update(current->MessageJournal.failure(current,account,id,e));}catch(Exception ignored){}}
                if(api==owner){
                    cancelPendingSmsNoticeClear();
                    lastSmsNoticeOpId="";
                    if(e instanceof GatewayApi.Failure&&((GatewayApi.Failure)e).isProvenNotDispatched()){
                        notice=UiLabels.failureUiText(e);
                    }else{
                        notice=dispatch?UiText.of(R.string.message_request_failed,id,RemoteCall.safe(e)):UiText.of(R.string.message_not_dispatched);
                    }
                }
            }finally{smsPending.set(false);refreshPrivateState(owner);observeMessageEvents(owner,Json.array(snapshot,"messages"),true);}
        });
    }

    private void refreshPrivateState(GatewayApi owner){ConfigStore.intent(()->{try{JSONObject saved=store.load();main.post(()->{if(destroyed||api!=owner)return;config=saved;changed();});}catch(Exception failure){main.post(()->{if(api==owner){notice=UiText.of(R.string.message_state_unreadable);changed();}});}});}
    private void observeMessageEvents(GatewayApi owner,JSONArray events,boolean force){
        final String encoded=events.toString();
        mainDispatcher.post(()->{
            if(destroyed||!available||api!=owner)return;
            if(!force&&messageEventsOwner==owner&&encoded.equals(messageEventsKey))return;
            messageEventsOwner=owner;messageEventsKey=encoded;
            ConfigStore.intent(()->{
                try{
                    JSONArray received=new JSONArray(encoded);
                    JSONObject current=store.load();requireMessageOwner(current,owner);
                    String scope=current.optString("account_scope");
                    if(!scope.isEmpty()&&MessageJournal.observe(current,scope,received)){
                        store.update(saved->{
                            requireMessageOwner(saved,owner);
                            if(!scope.equals(saved.optString("account_scope")))throw new IllegalStateException("Account changed");
                            MessageJournal.observe(saved,scope,received);
                        });
                        refreshPrivateState(owner);
                    }
                    if(!lastSmsNoticeOpId.isEmpty()){
                        mainDispatcher.post(()->{
                            if(destroyed||!available||api!=owner)return;
                            reconcileSmsNoticeFromEvents(received);
                        });
                    }
                }catch(Exception failure){mainDispatcher.post(()->{if(api==owner&&available){notice=UiText.of(R.string.message_state_unreadable);changed();}});}
            });
        });
    }
    public long accountEpoch(){return configurationEpoch;}
    public boolean canQueryMessages(){return available&&!destroyed&&api!=null;}
    public boolean messageChecking(String scope,String operation){return messageChecks.contains(scope+"\n"+operation);}
    public void reconcileMessage(String scope,String operation){
        final GatewayApi owner=api;if(!canQueryMessages()||owner==null)return;
        final String key=scope+"\n"+operation;if(!messageChecks.add(key))return;
        io.execute(()->{try{
            if(!scope.equals(owner.authenticatedScope()))throw new IllegalStateException("Account changed");
            JSONObject original=MessageJournal.find(store.load(),scope,operation);
            JSONObject page=owner.json("GET","/v1/messages?line_id="+CallPlan.encode(original.getString("line_id"))+"&transport="+original.getString("transport")+"&limit=100",null);
            store.update(current->{requireMessageOwner(current,owner);MessageJournal.observe(current,scope,Json.array(page,"messages"));});
            JSONObject retained=MessageJournal.find(store.load(),scope,operation);
            if(api==owner)notice=UiText.of(retained.optString("state").equals("failure_observed")?R.string.message_failure_observed:R.string.message_retained_unknown);
        }catch(Exception failure){notice=UiText.of(R.string.history_failed);}
        finally{messageChecks.remove(key);refreshPrivateState(owner);}});
    }

    void directory(String query,String after,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        final GatewayApi owner=api;if(owner==null){failure.accept(getString(R.string.connect_first));return;}
        final JSONArray snapLines=Json.array(snapshot,"lines");
        io.execute(()->{try{JSONObject page=owner.directory(query,snapLines);main.post(()->{if(api==owner)success.accept(page);});}catch(Exception e){main.post(()->{if(api==owner)failure.accept(getString(R.string.directory_failed));});}});
    }
    public void loadMyUsage(long expectedEpoch,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        final GatewayApi owner=api;
        if(owner==null||!online()||configurationEpoch!=expectedEpoch){
            if(failure!=null)mainDispatcher.post(()->failure.accept(getBaseContext()!=null?getString(R.string.connect_first):"Connect first"));
            return;
        }
        io.execute(()->{
            try{
                JSONObject usage=owner.usageMe();
                mainDispatcher.post(()->{
                    if(api==owner&&configurationEpoch==expectedEpoch){
                        if(success!=null)success.accept(usage);
                    }else if(failure!=null){
                        failure.accept(getBaseContext()!=null?getString(R.string.history_account_changed):"Account changed");
                    }
                });
            }catch(Exception e){
                mainDispatcher.post(()->{
                    if(failure!=null)failure.accept(RemoteCall.safe(e));
                });
            }
        });
    }
    void incomingPage(String after,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        if(!online()){failure.accept(getString(R.string.connect_first));return;}
        success.accept(Json.obj("lines",Json.array(snapshot,"lines"),"next_after",""));
    }
    void messageHistory(String line,String mode,String peer,String before,long expectedEpoch,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        messagePageRequest("/v1/messages?page=true&line_id="+CallPlan.encode(line)+"&transport="+mode+"&peer="+CallPlan.encode(peer)+"&limit=50&before="+CallPlan.encode(before),expectedEpoch,success,failure);
    }
    void callHistory(long expectedEpoch,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        messagePageRequest("/v1/calls?limit=100",expectedEpoch,success,failure);
    }
    void messageConversations(long expectedEpoch,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){messagePageRequest("/v1/messages/conversations?all=true",expectedEpoch,success,failure);}
    JSONObject messageLine(String id){
        JSONArray current=Json.array(snapshot,"lines");
        for(int i=0;i<current.length();i++){JSONObject line=current.optJSONObject(i);if(line!=null&&id.equals(line.optString("id")))return line;}
        if(!isMemberRole()){
            for(int i=0;i<catalogNumbers.length();i++){
                JSONObject line=catalogNumbers.optJSONObject(i);
                if(line!=null&&id.equals(line.optString("id"))&&!line.optBoolean("deleted")){
                    JSONObject out=Json.obj("id",id,"card_id",line.optString("card_id"),"name",line.optString("name"),"number",UiLabels.resolveLineNumber(line),"enabled",line.optBoolean("enabled"));
                    UiLabels.copyHostedLineFields(line,out,false);
                    return out;
                }
            }
        }
        return Json.obj("id",id,"name",id,"enabled",false);
    }
    void messageReplyLine(String id,String card,long epoch,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        GatewayApi owner=api;if(owner==null||!online()||epoch!=configurationEpoch){failure.accept(getString(R.string.connect_first));return;}
        final JSONObject cached=snapshotLine(id);
        io.execute(()->{try{JSONObject line=owner.exactLine(id,card,cached);main.post(()->{if(api==owner&&epoch==configurationEpoch)success.accept(line);else failure.accept(getString(R.string.history_account_changed));});}
            catch(Exception e){main.post(()->failure.accept(getString(R.string.message_reply_unavailable)+"\n"+RemoteCall.safe(e)));}});
    }
    private void messagePageRequest(String path,long expectedEpoch,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        final GatewayApi owner=api;if(owner==null||configurationEpoch!=expectedEpoch){failure.accept(getString(R.string.history_account_changed));return;}
        io.execute(()->{try{JSONObject page=owner.json("GET",path,null);main.post(()->{if(api==owner&&configurationEpoch==expectedEpoch){if(page.has("messages"))observeMessageEvents(owner,Json.array(page,"messages"),true);success.accept(page);}else failure.accept(getString(R.string.history_account_changed));});}catch(Exception e){main.post(()->failure.accept(getString(api==owner&&configurationEpoch==expectedEpoch?R.string.history_failed:R.string.history_account_changed)));}});
    }
    private boolean seenMessages;
    private static boolean matchesCurrentRemoteCall(RemoteCall active,RemoteIncomingMeta meta){
        if(active==null||active.plan==null||active.plan.incoming==null||meta==null)return false;
        if("cellular".equals(meta.mode)&&"cellular".equals(active.plan.mode)){
            return !meta.callId.isEmpty()&&meta.callId.equals(active.plan.incoming.optString("incoming_event_id"));
        }
        if("vowifi".equals(meta.mode)&&"vowifi".equals(active.plan.mode)){
            return !meta.callId.isEmpty()&&(meta.callId.equals(active.plan.incoming.optString("call_id"))
                ||meta.callId.equals(active.plan.incoming.optString("incoming_event_id")));
        }
        return false;
    }
    boolean isLocalOriginEcho(JSONObject message){
        if(message==null)return false;
        String originEventId=message.optString("origin_event_id").trim();
        String originProducerId=message.optString("origin_producer_id").trim();
        String msgId=message.optString("message_id").trim();
        String cardId=message.optString("card_id").trim();
        LocalVowifiController lv=localVowifi;
        if(lv!=null&&lv.isLocalInboundOrigin(originEventId,msgId,cardId))return true;
        if(!originEventId.isEmpty()){
            synchronized(seenLocalOriginEventIds){
                if(seenLocalOriginEventIds.contains(originEventId))return true;
            }
            String myAgentId=config==null?"":config.optString("agent_id").trim();
            if(!myAgentId.isEmpty()&&myAgentId.equals(originProducerId))return true;
        }
        return false;
    }
    void notifyEvents(){
        JSONArray lines=Json.array(snapshot,"lines");
        LinkedHashMap<String,JSONObject> linesById=new LinkedHashMap<>();
        for(int i=0;i<lines.length();i++){
            JSONObject line=lines.optJSONObject(i);
            if(line!=null&&!line.optString("id").isEmpty())linesById.put(line.optString("id"),line);
        }
        LinkedHashMap<String,RemoteIncomingMeta> currentIncoming=new LinkedHashMap<>();
        HashSet<String> activeRemoteCallIds=new HashSet<>();
        for(int i=0;i<lines.length();i++){
            JSONObject line=lines.optJSONObject(i);if(line==null)continue;
            JSONObject activeObj=line.optJSONObject("active");
            if(activeObj!=null){
                String activeCid=activeObj.optString("call_id");
                if(!activeCid.isEmpty())activeRemoteCallIds.add(activeCid);
            }
            if(!UiLabels.canReceiveIncomingRing(line))continue;
            JSONObject event=Json.object(line,"incoming");
            String callId=event.optString("call_id");
            if(!callId.isEmpty()){
                String tag="call:"+callId;
                String caller=event.optString("caller",event.optString("from",""));
                String lineLabel=line.optString("name",line.optString("id"));
                boolean canAnswer=UiLabels.canAnswerIncoming(line);
                currentIncoming.put(tag,new RemoteIncomingMeta(caller,lineLabel,line.optString("id"),"vowifi",callId));
                boolean fresh;
                synchronized(announced){fresh=announced.add(tag);}
                if(fresh){
                    announceRemoteIncomingCallNow(tag,caller,line,"vowifi",event,canAnswer);
                    dispatchOutboundNotification(
                        "in_"+tag,
                        LocalNotificationStore.EVENT_INCOMING_CALL,
                        true,
                        safeFormatTitle(R.string.notify_incoming_call_title,lineLabel),
                        formatCallerBody(caller,lineLabel)
                    );
                }
            }
        }
        JSONArray cellular=Json.array(snapshot,"cellular_calls");
        for(int i=0;i<cellular.length();i++){
            JSONObject event=cellular.optJSONObject(i);if(event==null)continue;
            if(!event.optBoolean("actionable"))continue;
            String evId=event.optString("incoming_event_id");
            if(!evId.isEmpty()){
                String tag="cell:"+evId;
                String caller=event.optString("caller",event.optString("from",""));
                JSONObject matchedLine=findLineByCardOrId(lines,event.optString("card_id"),event.optString("line_id"));
                boolean linePresent=linesById.containsKey(matchedLine.optString("id"));
                if((isMemberRole()&&!linePresent)||!UiLabels.canReceiveIncomingRing(matchedLine))continue;
                boolean canAnswer=UiLabels.canAnswerIncoming(matchedLine);
                String lineLabel=matchedLine.optString("name",matchedLine.optString("id"));
                currentIncoming.put(tag,new RemoteIncomingMeta(caller,lineLabel,matchedLine.optString("id"),"cellular",evId));
                boolean fresh;
                synchronized(announced){fresh=announced.add(tag);}
                if(fresh){
                    announceRemoteIncomingCallNow(tag,caller,matchedLine,"cellular",event,canAnswer);
                    dispatchOutboundNotification(
                        "in_"+tag,
                        LocalNotificationStore.EVENT_INCOMING_CALL,
                        true,
                        safeFormatTitle(R.string.notify_incoming_call_title,lineLabel),
                        formatCallerBody(caller,lineLabel)
                    );
                }
            }
        }
        JSONArray hostedCalls=Json.array(snapshot,"hosted_calls");
        String myAgentId=config==null?"":config.optString("agent_id").trim();
        LocalVowifiController lvCheck=localVowifi;
        LocalVowifiController.IncomingCall localInc=lvCheck==null?null:lvCheck.state().pendingIncoming;
        for(int i=0;i<hostedCalls.length();i++){
            JSONObject event=hostedCalls.optJSONObject(i);if(event==null)continue;
            if(!event.optBoolean("actionable")||event.optBoolean("answered_elsewhere",false)
                    ||!"ringing_in".equals(event.optString("state")))continue;
            String evId=event.optString("incoming_event_id");
            String callId=event.optString("call_id");
            // Echo suppression: if THIS device is hosting the call and already ringing locally, don't double-notify.
            if(!myAgentId.isEmpty()&&myAgentId.equals(event.optString("host_agent_id"))
                    &&localInc!=null&&callId.equals(localInc.callId))continue;
            if(!evId.isEmpty()){
                String tag="hosted:"+evId;
                String caller=event.optString("caller","");
                JSONObject matchedLine=findLineByCardOrId(lines,event.optString("card_id"),event.optString("line_id"));
                boolean linePresent=linesById.containsKey(matchedLine.optString("id"));
                if((isMemberRole()&&!linePresent)||!UiLabels.canReceiveIncomingRing(matchedLine))continue;
                boolean canAnswer=UiLabels.canAnswerIncoming(matchedLine);
                String lineLabel=matchedLine.optString("name",matchedLine.optString("id"));
                currentIncoming.put(tag,new RemoteIncomingMeta(caller,lineLabel,matchedLine.optString("id"),"vowifi",callId.isEmpty()?evId:callId));
                boolean fresh;
                synchronized(announced){fresh=announced.add(tag);}
                if(fresh){
                    announceRemoteIncomingCallNow(tag,caller,matchedLine,"vowifi",event,canAnswer);
                    dispatchOutboundNotification(
                        "in_"+tag,
                        LocalNotificationStore.EVENT_INCOMING_CALL,
                        true,
                        safeFormatTitle(R.string.notify_incoming_call_title,lineLabel),
                        formatCallerBody(caller,lineLabel)
                    );
                }
            }
        }
        String scope=remoteAccountScope();
        if(!snapshot.optBoolean("incomplete",false)){
            for(Map.Entry<String,RemoteIncomingMeta> prev:activeRemoteIncoming.entrySet()){
                String prevTag=prev.getKey();
                if(currentIncoming.containsKey(prevTag))continue;
                RemoteIncomingMeta meta=prev.getValue();
                cancelNotificationTag(prevTag);
                boolean handled=handledRemoteIncomingTags.remove(prevTag);
                boolean revoked=revokedRemoteIncomingTags.remove(prevTag);
                JSONObject curLine=linesById.get(meta.lineId);
                if(curLine==null||!UiLabels.canReceiveIncomingRing(curLine)){
                    // Line disappeared or lost receive_incoming_ring (grant revoked): NEVER create phantom missed call!
                    revoked=true;
                }
                boolean nowActive=(!meta.callId.isEmpty()&&activeRemoteCallIds.contains(meta.callId))
                    ||matchesCurrentRemoteCall(this.call,meta);
                if(!handled&&!nowActive&&!revoked){
                    String missedTag="missed_"+prevTag;
                    if(unreadStore!=null)unreadStore.recordMissedCall(UnreadAttentionStore.remoteMissedCallKey(scope,missedTag));
                    NotificationSink sink=notificationSinkForTest;
                    if(sink!=null)sink.onMissedCallNotified(missedTag,meta.lineId);
                    announceMissedCall(missedTag,meta.caller,meta.lineLabel);
                    dispatchOutboundNotification(
                        missedTag,
                        LocalNotificationStore.EVENT_INCOMING_CALL,
                        true,
                        safeFormatTitle(R.string.notify_missed_call_title,meta.lineLabel),
                        formatCallerBody(meta.caller,meta.lineLabel)
                    );
                }
            }
            activeRemoteIncoming.clear();
            activeRemoteIncoming.putAll(currentIncoming);
        }
        JSONArray messages=Json.array(snapshot,"messages");
        List<JSONObject> pendingSms=new ArrayList<>();
        synchronized(announced){
            for(int i=messages.length()-1;i>=0;i--){
                JSONObject message=messages.optJSONObject(i);if(message==null)continue;
                String id=message.optString("event_id",message.optString("id"));if(id.isEmpty())continue;
                if(!seenMessages){
                    announced.add("sms:"+id);
                }else if("received".equals(message.optString("kind"))&&announced.add("sms:"+id)){
                    // Origin-aware echo suppression BEFORE notifications, unread counts, and outbound forwarding.
                    if(isLocalOriginEcho(message))continue;
                    pendingSms.add(message);
                }
            }
            seenMessages=true;
            while(announced.size()>512)announced.remove(announced.iterator().next());
        }
        for(JSONObject m:pendingSms){
            String id=m.optString("event_id",m.optString("id"));
            String sender=m.optString("sender",m.optString("peer",m.optString("from","")));
            String body=m.optString("body","");
            String lineId=m.optString("line_id");
            String transport=m.optString("transport");
            JSONObject lineObj=lineId.isEmpty()?null:linesById.get(lineId);
            if(lineObj==null&&!isMemberRole()&&!lineId.isEmpty())lineObj=messageLine(lineId);
            // Strict send-only SMS isolation: ZERO OTP copy, ZERO preview, ZERO unread badge, ZERO forwarding!
            boolean canReadSms=lineObj!=null?UiLabels.canReadReceivedSms(lineObj):!isMemberRole();
            if(!canReadSms)continue;
            String lineLabel=lineObj==null?"":lineObj.optString("name",lineId);
            String smsKey="sms:"+id;
            activeRemoteSmsNotifLineByTag.put(smsKey,lineId);
            if(unreadStore!=null){
                unreadStore.recordUnreadSms(smsKey,UnreadAttentionStore.remoteThreadKey(scope,lineId,transport,sender));
            }
            NotificationSink sink=notificationSinkForTest;
            if(sink!=null)sink.onRemoteSmsNotified(smsKey,lineId,sender,body,UiLabels.extractVerificationCode(body));
            announceSms(smsKey,sender,lineLabel,body);
            dispatchOutboundNotification(
                smsKey,
                LocalNotificationStore.EVENT_INCOMING_SMS,
                true,
                safeFormatSmsTitle(sender,lineLabel),
                body
            );
        }
    }
    private JSONObject findLineByCardOrId(JSONArray lines,String cardId,String lineId){
        for(int i=0;i<lines.length();i++){
            JSONObject l=lines.optJSONObject(i);if(l==null)continue;
            if((!cardId.isEmpty()&&cardId.equals(l.optString("card_id")))||(!lineId.isEmpty()&&lineId.equals(l.optString("id")))){
                return l;
            }
        }
        return Json.obj("id",lineId,"card_id",cardId);
    }
    void syncMessages(){requestMessageSync(true);}
    private void requestMessageSync(boolean manual){
        if(!manual)return; // Live updates already arrive through the existing mobile snapshot.
        final GatewayApi owner=api;if(!canQueryMessages()||owner==null)return;
        io.execute(()->{try{
            JSONObject result=owner.json("GET","/v1/messages?limit=50",null);
            main.post(()->{if(api!=owner||!available)return;try{
                JSONObject next=new JSONObject(snapshot.toString());next.put("messages",Json.array(result,"messages"));snapshot=next;observeMessageEvents(owner,Json.array(result,"messages"),true);notifyEvents();changed();
            }catch(JSONException failure){notice=UiText.of(R.string.history_failed);changed();}});
        }catch(Exception failure){main.post(()->{if(api==owner){notice=UiText.of(R.string.history_failed);changed();}});}});
    }
    private void requireMessageOwner(JSONObject current,GatewayApi owner){
        if(destroyed||!available||api!=owner||owner.token.isEmpty()||!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");
    }
    static final class IncomingCallActionSpec{
        final String id;
        final String openAction;
        final int openRequestCode;
        final boolean openAutoAnswer=false;
        final String answerAction;
        final int answerRequestCode;
        final boolean answerAutoAnswer=true;
        final String localCallId;
        final String declineAction=ACTION_DECLINE_INCOMING;
        final int declineRequestCode;
        final Class<?> declineReceiver=NotificationActionReceiver.class;
        final String remoteLineJson;
        final String remoteMode;
        final String remoteIncomingJson;
        final boolean setsFullScreenIntent=true;

        private IncomingCallActionSpec(String pkg,String id,String localCallId,
                                       String remoteLineJson,String remoteMode,String remoteIncomingJson){
            this.id=id;
            String sha=Json.sha(id.getBytes(java.nio.charset.StandardCharsets.UTF_8));
            this.openAction=pkg+".OPEN."+sha;
            this.openRequestCode=("open:"+id).hashCode();
            this.answerAction=pkg+".ANSWER."+sha;
            this.answerRequestCode=("ans:"+id).hashCode();
            this.localCallId=localCallId==null?"":localCallId;
            this.declineRequestCode=("dec:"+id).hashCode();
            this.remoteLineJson=remoteLineJson==null?"":remoteLineJson;
            this.remoteMode=remoteMode==null?"":remoteMode;
            this.remoteIncomingJson=remoteIncomingJson==null?"":remoteIncomingJson;
        }

        static IncomingCallActionSpec forLocal(String pkg,String id,String localCallId){
            return new IncomingCallActionSpec(pkg,id,localCallId,"","","");
        }

        static IncomingCallActionSpec forRemote(String pkg,String id,JSONObject line,String mode,JSONObject event){
            return new IncomingCallActionSpec(
                pkg,
                id,
                "",
                line==null?"{}":line.toString(),
                mode==null?"vowifi":mode,
                event==null?"{}":event.toString()
            );
        }
    }

    void handleDeclineAction(String tag,String localCid,String lineJson,String mode,String incJson){
        if(tag!=null&&!tag.isEmpty()){
            markRemoteIncomingHandled(tag);
            cancelNotificationTag(tag);
        }
        if(localCid!=null&&!localCid.isEmpty()&&localVowifi!=null){
            final LocalVowifiController lv=localVowifi;
            io.execute(()->{try{lv.reject(localCid);}catch(Exception ignored){}});
        }else if(lineJson!=null&&!lineJson.isEmpty()&&mode!=null&&incJson!=null){
            try{reject(new JSONObject(lineJson),mode,new JSONObject(incJson),this::changed);}catch(JSONException ignored){}
        }
    }

    private PendingIntent eventIntent(String id,boolean call,boolean autoAnswer,String localCallId){
        String sha=Json.sha(id.getBytes(java.nio.charset.StandardCharsets.UTF_8));
        String action=getPackageName()+(call&&autoAnswer?".ANSWER.":".OPEN.")+sha;
        int reqCode=((call?(autoAnswer?"ans:":"open:"):"msg:")+id).hashCode();
        Intent intent=new Intent(this,MainActivity.class).setAction(action).addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP);
        if(call){
            intent.putExtra("incoming_event",id);
            if(autoAnswer){
                intent.putExtra("answer_incoming",true);
                if(localCallId!=null&&!localCallId.isEmpty()){
                    intent.putExtra("local_call_id",localCallId);
                }
            }
        }else{
            intent.putExtra("open_messages",true);
        }
        return PendingIntent.getActivity(this,reqCode,intent,PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
    }
    private void announceLocalIncomingCallNow(String id,String localCallId,String caller){
        if(getBaseContext()==null)return;
        if(Build.VERSION.SDK_INT>=33&&checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)!=android.content.pm.PackageManager.PERMISSION_GRANTED)return;
        IncomingCallActionSpec spec=IncomingCallActionSpec.forLocal(getPackageName(),id,localCallId);
        Intent declineIntent=new Intent(this,spec.declineReceiver)
            .setAction(spec.declineAction)
            .putExtra("notif_tag",spec.id)
            .putExtra("local_call_id",spec.localCallId);
        PendingIntent declinePi=PendingIntent.getBroadcast(this,spec.declineRequestCode,declineIntent,PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
        PendingIntent openIncomingPi=eventIntent(id,true,false,localCallId);
        PendingIntent answerPi=eventIntent(id,true,true,localCallId);
        Notification n=buildIncomingCallNotification(this,caller,openIncomingPi,answerPi,declinePi);
        NotificationManager nm=getSystemService(NotificationManager.class);
        if(nm!=null)nm.notify(id,3,n);
    }
    private void announceRemoteIncomingCallNow(String id,String caller,JSONObject line,String mode,JSONObject event,boolean canAnswer){
        NotificationSink sink=notificationSinkForTest;
        if(sink!=null)sink.onRemoteIncomingNotified(id,line==null?"":line.optString("id"),canAnswer);
        if(getBaseContext()==null)return;
        if(Build.VERSION.SDK_INT>=33&&checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)!=android.content.pm.PackageManager.PERMISSION_GRANTED)return;
        IncomingCallActionSpec spec=IncomingCallActionSpec.forRemote(getPackageName(),id,line,mode,event);
        Intent declineIntent=new Intent(this,spec.declineReceiver)
            .setAction(spec.declineAction)
            .putExtra("notif_tag",spec.id)
            .putExtra("remote_line_json",spec.remoteLineJson)
            .putExtra("remote_mode",spec.remoteMode)
            .putExtra("remote_incoming_json",spec.remoteIncomingJson);
        PendingIntent declinePi=PendingIntent.getBroadcast(this,spec.declineRequestCode,declineIntent,PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
        PendingIntent openIncomingPi=eventIntent(id,true,false,null);
        PendingIntent answerPi=canAnswer?eventIntent(id,true,true,null):null;
        Notification n=buildIncomingCallNotification(this,caller,openIncomingPi,answerPi,declinePi);
        NotificationManager nm=getSystemService(NotificationManager.class);
        if(nm!=null)nm.notify(id,3,n);
    }
    private void announceMissedCall(String id,String caller,String lineLabel){
        if(getBaseContext()==null)return;
        if(Build.VERSION.SDK_INT>=33&&checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)!=android.content.pm.PackageManager.PERMISSION_GRANTED)return;
        String displayCaller=(caller==null||caller.trim().isEmpty())?getString(R.string.unknown):caller.trim();
        String body=(lineLabel==null||lineLabel.trim().isEmpty())?displayCaller:(displayCaller+" · "+lineLabel.trim());
        String sha=Json.sha(id.getBytes(java.nio.charset.StandardCharsets.UTF_8));
        Intent openCallsIntent=new Intent(this,MainActivity.class)
            .setAction(getPackageName()+".MISSED."+sha)
            .addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP)
            .putExtra("open_calls",true);
        PendingIntent openPi=PendingIntent.getActivity(this,("missed:"+id).hashCode(),openCallsIntent,PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
        Notification publicNote=new Notification.Builder(this,"incoming")
            .setSmallIcon(R.drawable.ic_agent)
            .setContentTitle(getString(R.string.missed_call_title))
            .setContentText(getString(R.string.missed_call_privacy))
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .build();
        Notification note=new Notification.Builder(this,"incoming")
            .setSmallIcon(R.drawable.ic_agent)
            .setContentTitle(getString(R.string.missed_call_title))
            .setContentText(body)
            .setContentIntent(openPi)
            .setAutoCancel(true)
            .setOnlyAlertOnce(true)
            .setCategory(Notification.CATEGORY_MISSED_CALL)
            .setVisibility(Notification.VISIBILITY_PRIVATE)
            .setPublicVersion(publicNote)
            .build();
        NotificationManager nm=getSystemService(NotificationManager.class);
        if(nm!=null)nm.notify(id,3,note);
    }
    static Notification buildIncomingCallNotification(Context context,String caller,
                                                    PendingIntent openIncomingPi,
                                                    PendingIntent answerPi,
                                                    PendingIntent declinePi){
        String displayCaller=(caller==null||caller.trim().isEmpty())?context.getString(R.string.unknown):caller.trim();
        Notification publicNote=new Notification.Builder(context,"incoming")
            .setSmallIcon(R.drawable.ic_agent)
            .setContentTitle(context.getString(R.string.incoming_call))
            .setContentText(context.getString(R.string.incoming_call_privacy))
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .build();
        Notification.Builder b=new Notification.Builder(context,"incoming")
            .setSmallIcon(R.drawable.ic_agent)
            .setContentTitle(context.getString(R.string.incoming_call))
            .setContentText(displayCaller)
            .setContentIntent(openIncomingPi)
            .setFullScreenIntent(openIncomingPi,true)
            .setAutoCancel(true)
            .setOnlyAlertOnce(true)
            .setTimeoutAfter(60000)
            .setCategory(Notification.CATEGORY_CALL)
            .setVisibility(Notification.VISIBILITY_PRIVATE)
            .setPublicVersion(publicNote);
        if(answerPi!=null){
            if(Build.VERSION.SDK_INT>=31){
                Person person=new Person.Builder().setName(displayCaller).setImportant(true).build();
                b.setStyle(Notification.CallStyle.forIncomingCall(person,declinePi,answerPi));
            }else{
                b.addAction(new Notification.Action.Builder(null,context.getString(R.string.decline),declinePi).build());
                b.addAction(new Notification.Action.Builder(null,context.getString(R.string.answer),answerPi).build());
            }
        }else{
            // Ring-only access (receive_incoming_ring=true, answer_incoming=false): NEVER expose an Answer action.
            b.setContentText(displayCaller+" · "+context.getString(R.string.ring_only_incoming_notice));
            b.addAction(new Notification.Action.Builder(null,context.getString(R.string.decline),declinePi).build());
        }
        return b.build();
    }
    private void announceSms(String id,String sender,String lineLabel,String body){
        if(getBaseContext()==null)return;
        if(Build.VERSION.SDK_INT>=33&&checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)!=android.content.pm.PackageManager.PERMISSION_GRANTED)return;
        String cleanSender=(sender==null||sender.trim().isEmpty())?getString(R.string.incoming_sms):sender.trim();
        String title=(lineLabel==null||lineLabel.isEmpty())?cleanSender:(cleanSender+" · "+lineLabel);
        String preview=body==null?"":body.trim();
        if(preview.length()>160)preview=preview.substring(0,157)+"…";
        if(preview.isEmpty())preview=getString(R.string.tap_open);
        Notification publicNote=new Notification.Builder(this,"incoming")
            .setSmallIcon(R.drawable.ic_agent)
            .setContentTitle(getString(R.string.incoming_sms))
            .setContentText(getString(R.string.incoming_sms_privacy))
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .build();
        Notification.Builder b=new Notification.Builder(this,"incoming")
            .setSmallIcon(R.drawable.ic_agent)
            .setContentTitle(title)
            .setContentText(preview)
            .setContentIntent(eventIntent(id,false,false,null))
            .setAutoCancel(true)
            .setOnlyAlertOnce(true)
            .setTimeoutAfter(600000)
            .setCategory(Notification.CATEGORY_MESSAGE)
            .setVisibility(Notification.VISIBILITY_PRIVATE)
            .setPublicVersion(publicNote);
        String otp=UiLabels.extractVerificationCode(body==null?"":body);
        if(!otp.isEmpty()){
            Intent copyIntent=new Intent(this,NotificationActionReceiver.class)
                .setAction(ACTION_COPY_OTP)
                .putExtra("otp",otp)
                .putExtra("sms_unread_key",id);
            PendingIntent copyPi=PendingIntent.getBroadcast(this,("otp:"+id).hashCode(),copyIntent,PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
            b.addAction(new Notification.Action.Builder(null,getString(R.string.copy_otp_action,otp),copyPi).build());
        }
        NotificationManager nm=getSystemService(NotificationManager.class);
        if(nm!=null)nm.notify(id,3,b.build());
    }
    private void networkChanged(){
        if(destroyed)return;
        long debounceMs=computeNetworkDebounceMs(screenInteractive,hasAnyActiveCall());
        synchronized(netDebounceLock){
            if(pendingNetworkDebounceTask!=null)pendingNetworkDebounceTask.cancel(false);
            try{
                pendingNetworkDebounceTask=loop.schedule(this::runDebouncedNetworkChange,debounceMs,TimeUnit.MILLISECONDS);
            }catch(RejectedExecutionException ignored){}
        }
    }
    private void runDebouncedNetworkChange(){
        if(destroyed)return;
        boolean interactive=screenInteractive;
        boolean activeCall=hasAnyActiveCall();
        if(localEsim!=null)localEsim.updateDnsServers();
        if(localVowifi!=null){
            localVowifi.onNetworkChanged(computeLocalVowifiStaggerMs(interactive,activeCall));
        }
        if(!available)return;
        nudgePendingSessionRenewal();
        Link o=observer;
        if(o!=null)o.networkChanged();
        RemoteCall c=call;if(c!=null)c.networkChanged();
        HostedVoiceSessionManager.WebRtcHostSession activeRtc=hostedVoice.activeLiveWebRtcHostSession();
        if(activeRtc!=null)triggerHostWebRtcIceRestart(activeRtc,"network_changed");

        long agentStaggerMs=computeAgentReconnectStaggerMs(interactive,activeCall);
        Link a=agent;
        if(a!=null){
            if(agentStaggerMs<=0L){
                a.networkChanged();
            }else{
                synchronized(netDebounceLock){
                    if(pendingStaggerAgentTask!=null)pendingStaggerAgentTask.cancel(false);
                    final Link targetAgent=a;
                    try{
                        pendingStaggerAgentTask=loop.schedule(()->{
                            if(!destroyed&&available&&agent==targetAgent){
                                targetAgent.networkChanged();
                            }
                        },agentStaggerMs,TimeUnit.MILLISECONDS);
                    }catch(RejectedExecutionException ignored){}
                }
            }
        }
    }
    private void closeLinks(){
        if(usbAccess!=null)usbAccess.cancel();
        sessionRenewalRetryPending=false;
        if(loginTimer!=null){loginTimer.cancel(false);loginTimer=null;}
        stopHostedRefreshLoop();
        if(observer!=null)observer.close();
        Link oldAgent=agent;
        boolean withdraw=publishLocalLines&&agentLinkOnline&&oldAgent!=null&&oldAgent.hostedTelephony();
        observer=agent=null;online=false;agentLinkOnline=false;readerLinkOnline=false;
        if(oldAgent!=null)closeAgentLinkWithOptionalWithdraw(oldAgent,withdraw);
    }
    private void stopConnections(){
        invalidateCall();
        available=false;readerRecoveryEvent.set(false);configurationEpoch++;configurationLoaded=true;
        if(usbAccess!=null)usbAccess.cancel();
        if(healthTask!=null)healthTask.cancel(false);
        agentEpoch++;readerEpoch++;scanOwner.set(null);lastReaders=recoveringReaders();lastReaderAt=0;closeLinks();
        ReaderHub old=hub;hub=null;if(old!=null)readerIO.execute(old::close);
        if(arbiter!=null&&!destroyed){try{usbArbiterIO.execute(this::switchRemoteReadersToLocal);}catch(RejectedExecutionException ignored){}}
        if(api!=null){api.close();api=null;}
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId="";
        readerStatus=UiText.of(sharing?R.string.sharing_paused:R.string.sharing_off);notice=UiText.EMPTY;
    }
    void pause(){
        if(accountBusy()||call!=null){notice=UiText.of(R.string.account_busy);changed();return;}
        stopConnections();final long expected=configurationEpoch;intentSaving=true;connection=UiText.of(R.string.saving_pause);changed();
        ConfigStore.intent(()->{try{JSONObject saved=store.update(current->current.put("available",false));main.post(()->{if(destroyed||configurationEpoch!=expected)return;config=saved;intentSaving=false;connection=UiText.of(R.string.paused);syncKeepAliveJobSchedule();stopForeground(STOP_FOREGROUND_REMOVE);clearForegroundState();stopSelf();changed();});}
            catch(Exception e){main.post(()->{if(destroyed||configurationEpoch!=expected)return;intentSaving=false;notice=UiText.of(R.string.pause_save_failed);changed();});}});
    }
    void logout(Runnable complete){
        if(accountBusy()){notice=UiText.of(R.string.account_busy);changed();return;}
        stopConnections();call=null;sharing=false;publishLocalLines=false;sharingIntentEpoch++;publishIntentEpoch++;final long expected=configurationEpoch;intentSaving=true;
        ConfigStore.intent(()->{try{JSONObject saved=store.signOut();main.post(()->{if(destroyed||configurationEpoch!=expected)return;config=saved;activeAccountId="";activePrincipalId="";activeRole=UiLabels.ROLE_OWNER;activeGrantRevision=0L;lastSnapshotGrantRevision=-1L;lastSnapshotLinesById.clear();activeRemoteSmsNotifLineByTag.clear();seenMessages=false;intentSaving=false;snapshot=Json.obj("lines",new JSONArray(),"incoming_lines",new JSONArray(),"messages",new JSONArray(),"cellular_calls",new JSONArray());synchronized(announced){announced.clear();}resetRemoteIncomingTracking();connection=UiText.of(R.string.paused);notice=UiText.of(R.string.signed_out_preserved);syncKeepAliveJobSchedule();getSystemService(NotificationManager.class).cancelAll();stopForeground(STOP_FOREGROUND_REMOVE);clearForegroundState();stopSelf();changed();complete.run();});}
            catch(Exception e){main.post(()->{if(destroyed||configurationEpoch!=expected)return;intentSaving=false;notice=UiText.of(R.string.signout_failed);changed();});}});
    }
    @Override public void onDestroy(){
        if(activeInstance==this)activeInstance=null;
        destroyed=true;usbSyncRetryPending.set(false);usbSyncInFlight.set(0);clearForegroundState();readerRecoveryEvent.set(false);invalidateCall();closeLinks();
        synchronized(fgNotifLock){if(deferredAvailabilityNotifTask!=null){deferredAvailabilityNotifTask.cancel(false);deferredAvailabilityNotifTask=null;}}
        synchronized(netDebounceLock){
            if(pendingNetworkDebounceTask!=null){pendingNetworkDebounceTask.cancel(false);pendingNetworkDebounceTask=null;}
            if(pendingStaggerAgentTask!=null){pendingStaggerAgentTask.cancel(false);pendingStaggerAgentTask=null;}
        }
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId="";lastTileRefreshSig="";
        ScheduledFuture<?> retryTask=usbSyncRetryTask;usbSyncRetryTask=null;if(retryTask!=null)retryTask.cancel(false);
        if(usbAccess!=null)usbAccess.cancel();
        if(call!=null)releaseWake(call);if(api!=null)api.close();
        try{connectivity.unregisterNetworkCallback(networkCallback);}catch(Exception ignored){}
        try{unregisterReceiver(usbReceiver);}catch(Exception ignored){}
        try{unregisterReceiver(readerWakeReceiver);}catch(Exception ignored){}
        ReaderHub old=hub;if(old!=null)readerIO.execute(old::close);
        if(localEsim!=null)localEsim.closeRuntime();
        if(internalSlotEsimPort!=null)internalSlotEsimPort.close();
        tinymixDesiredOn.set(false);
        tinymixDesiredEpoch.incrementAndGet();
        if(compatibilityPreferences!=null){
            boolean tinymixConfigured=com.lovitus.mddagent.local.CompatibilityPreferences.VOICE_STRATEGY_ROOT_TINYMIX
                .equals(compatibilityPreferences.voiceState().strategy);
            java.util.List<String> saved=compatibilityPreferences.getSavedTinymixControls();
            if(tinymixConfigured||!saved.isEmpty()){
                try{
                    tinymixIO.execute(()->rootCompatManager.resetAnyActiveTinymixControls(saved));
                }catch(RejectedExecutionException ignored){}
            }
        }
        tinymixIO.shutdown();
        try{tinymixIO.awaitTermination(5_000L,TimeUnit.MILLISECONDS);}catch(InterruptedException ignored){Thread.currentThread().interrupt();}
        tinymixIO.shutdownNow();
        closeActivePhoneLinkMedia("");
        stopPhoneLinkRebindSchedule();
        if(phoneLinkCompanion!=null)phoneLinkCompanion.shutdown();
        if(localVowifi!=null)localVowifi.shutdown();
        if(localNotificationDispatcher!=null)localNotificationDispatcher.shutdown();
        if(arbiter!=null)arbiter.shutdown();
        stopHostedVoiceWatchdog();
        hostedVoice.closeAllPrepared();
        usbArbiterIO.shutdownNow();
        loop.shutdownNow();io.shutdownNow();controlIO.shutdownNow();hostedLeaseIO.shutdownNow();hostedSignalIO.shutdownNow();readerIO.shutdown();super.onDestroy();
    }
    private void switchRemoteReadersToLocal(){
        UsbReaderArbiter current=arbiter;
        if(current==null||destroyed)return;
        for(UsbReaderArbiter.ReaderSnapshot snap:current.snapshots()){
            if(snap.state==UsbReaderArbiter.ReaderState.REMOTE_SHARED){
                try{current.switchMode(snap.readerKey,UsbReaderArbiter.OwnerMode.LOCAL_OWNED,false);}catch(Exception ignored){}
            }
        }
    }
}
