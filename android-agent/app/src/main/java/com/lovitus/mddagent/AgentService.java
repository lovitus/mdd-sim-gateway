package com.lovitus.mddagent;
import android.app.*;
import android.content.*;
import android.content.pm.ServiceInfo;
import android.hardware.usb.*;
import android.net.*;
import android.os.*;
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
    public final class LocalBinder extends Binder {AgentService service(){return AgentService.this;}}
    final ScheduledExecutorService loop=Executors.newSingleThreadScheduledExecutor();
    private final ExecutorService readerIO=Executors.newSingleThreadExecutor();
    final ExecutorService io=Executors.newFixedThreadPool(4);
    final ExecutorService controlIO=Executors.newSingleThreadExecutor();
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
    private volatile UsbReaderArbiter arbiter;
    private volatile LocalEsimController localEsim;
    private volatile LocalVowifiController localVowifi;
    private final ConcurrentHashMap<Integer,String> deviceIdToReaderKey=new ConcurrentHashMap<>();
    private final ConcurrentHashMap<String,UsbDevice> readerKeyToDevice=new ConcurrentHashMap<>();
    private final ExecutorService usbArbiterIO=Executors.newSingleThreadExecutor();
    private volatile long readerEpoch;
    private final String process=Json.id();
    private ConnectivityManager connectivity;private ConnectivityManager.NetworkCallback networkCallback;
    private ConfigStore store;private volatile JSONObject config;private volatile GatewayApi api;private volatile Link observer,agent;private volatile ReaderHub hub;
    private volatile boolean destroyed,available,sharing,online;volatile boolean readerLinkOnline;private boolean foreground;private boolean localKeepaliveStarted;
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
    private final Set<String> messageChecks=ConcurrentHashMap.newKeySet();
    private GatewayApi messageEventsOwner;
    private String messageEventsKey="";
    private ScheduledFuture<?> healthTask;
    private volatile long configurationEpoch;
    private boolean storageResetting;
    private volatile long sharingIntentEpoch;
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
        if(!PowerManager.ACTION_DEVICE_IDLE_MODE_CHANGED.equals(i.getAction())||!getSystemService(PowerManager.class).isDeviceIdleMode())readerEnvironmentChanged();
    }};
    public IBinder onBind(Intent intent){return new LocalBinder();}
    @Override public void onCreate(){super.onCreate();activeInstance=this;store=new ConfigStore(this);config=new JSONObject();usbAccess=ReaderUsbAccess.android(this);
        initLocalAndArbiterServices();
        ConfigStore.intent(()->{try{JSONObject saved=store.load();main.post(()->{if(destroyed||configurationEpoch!=0)return;config=saved;sharing=saved.optBoolean("share");readerStatus=UiText.of(sharing?R.string.sharing_paused:R.string.sharing_off);changed();});}catch(Exception failure){main.post(()->{if(destroyed||configurationEpoch!=0)return;notice=UiText.of(R.string.settings_unavailable);changed();});}});
        NotificationManager n=getSystemService(NotificationManager.class);
        n.createNotificationChannel(new NotificationChannel("availability",getString(R.string.notification_availability),NotificationManager.IMPORTANCE_LOW));
        NotificationChannel calls=new NotificationChannel("incoming",getString(R.string.notification_events),NotificationManager.IMPORTANCE_HIGH);calls.setLockscreenVisibility(Notification.VISIBILITY_PRIVATE);n.createNotificationChannel(calls);
        connectivity=getSystemService(ConnectivityManager.class);
        networkCallback=new ConnectivityManager.NetworkCallback(){@Override public void onAvailable(Network n){networkChanged();}@Override public void onLost(Network n){networkChanged();}@Override public void onLinkPropertiesChanged(Network n,LinkProperties lp){networkChanged();}};
        connectivity.registerDefaultNetworkCallback(networkCallback);
        IntentFilter permission=new IntentFilter(getPackageName()+".USB_PERMISSION");permission.addDataScheme("mdd-usb-permission");
        IntentFilter attachment=new IntentFilter(UsbManager.ACTION_USB_DEVICE_ATTACHED);attachment.addAction(UsbManager.ACTION_USB_DEVICE_DETACHED);
        for(IntentFilter filter:new IntentFilter[]{permission,attachment}){
            if(Build.VERSION.SDK_INT>=33)registerReceiver(usbReceiver,filter,Context.RECEIVER_NOT_EXPORTED);else registerReceiver(usbReceiver,filter);
        }
        IntentFilter wake=new IntentFilter(Intent.ACTION_SCREEN_ON);wake.addAction(Intent.ACTION_USER_PRESENT);wake.addAction(PowerManager.ACTION_DEVICE_IDLE_MODE_CHANGED);
        if(Build.VERSION.SDK_INT>=33)registerReceiver(readerWakeReceiver,wake,Context.RECEIVER_NOT_EXPORTED);else registerReceiver(readerWakeReceiver,wake);
        syncAttachedUsbWithArbiter(false);
    }
    @Override public int onStartCommand(Intent intent,int flags,int id){
        String action=intent==null?null:intent.getAction();
        boolean mayBeForegroundStart=intent==null||START.equals(action)||RESTORE.equals(action)||ACTION_LOCAL_VOWIFI_KEEPALIVE.equals(action);
        boolean micActive=activeForegroundMic||(call!=null&&call.busy())||(localVowifi!=null&&localVowifi.hasActiveCall());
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
            if(call!=null&&call.audio!=null){call.audio.mute();}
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
                    configurationLoaded=true;intentSaving=false;config=loaded;sharing=loaded.optBoolean("share");
                    if(!loaded.optBoolean("available")){
                        available=false;connection=UiText.of(R.string.paused);readerStatus=UiText.of(sharing?R.string.sharing_paused:R.string.sharing_off);
                        retainLocalKeepaliveOrStopSelf();
                        changed();return;
                    }
                    try{configure();startHealth();}
                    catch(Exception e){connection=UiText.of(R.string.settings_unavailable);changed();}
                });}catch(Exception e){main.post(()->{if(destroyed||expected!=configurationEpoch)return;intentSaving=false;available=false;connection=UiText.of(R.string.settings_unavailable);retainLocalKeepaliveOrStopSelf();changed();});}});
            }catch(Exception failure){intentSaving=false;connection=UiText.of(R.string.availability_failed);available=false;retainLocalKeepaliveOrStopSelf();changed();}
        }
        return (available||localKeepaliveStarted)?START_STICKY:START_NOT_STICKY;
    }
    private void startHealth(){
        if(healthTask!=null)healthTask.cancel(false);
        healthTask=loop.scheduleWithFixedDelay(()->{
            if(!available||destroyed)return;
            if(observer!=null)observer.checkFreshness();
            if(sharing){publishReaderHealth();refreshReaders();}
        },1,10,TimeUnit.SECONDS);
    }
    void prepareLogin(){
        if(accountBusy())throw new IllegalStateException(getString(R.string.account_busy));
        invalidateCall();
        configurationEpoch++;closeLinks();if(api!=null){api.close();api=null;}
        if(healthTask!=null)healthTask.cancel(false);
        resetRemoteIncomingTracking();
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId="";
        snapshot=Json.obj("lines",new JSONArray(),"messages",new JSONArray(),"incoming_lines",new JSONArray(),"cellular_calls",new JSONArray());notice=UiText.EMPTY;
        connection=UiText.of(R.string.signin_original);changed();
    }
    private void configure()throws Exception{
        closeLinks();resetRemoteIncomingTracking();snapshot=Json.obj("lines",new JSONArray(),"messages",new JSONArray(),"cellular_calls",new JSONArray());if(api!=null){api.close();api=null;}
        catalogNumbers=new JSONArray();numbersRequest=null;numbersAttempt=0;
        call=null;
        if(config.optString("token").isEmpty()){connection=UiText.of(R.string.login_required);changed();return;}
        api=new GatewayApi(new Endpoint(config.getString("server"),config.optString("pin")),config.getString("token"),config.getString("csrf"));
        final GatewayApi connectionOwner=api;
        observer=new Link(api,loop,"/v1/mobile/ws","","",process,new Link.Events(){
            public void authenticationRequired(){main.post(()->renewSession(connectionOwner));}
            public void state(int label,boolean yes){if(api!=connectionOwner)return;boolean recovered=yes&&!online;connection=UiText.of(label);online=yes;if(recovered){main.post(()->{if(api!=connectionOwner)return;requestMessageSync(false);refreshLineNumbers(true);if(sharing)syncAttachedUsbWithArbiter(false);});RemoteCall c=call;if(c!=null&&(c.audio==null||c.audio.closed))c.reconcile();}changed();}
            public void message(JSONObject message){if(message.optString("type").equals("mobile.snapshot"))main.post(()->{
                if(api!=connectionOwner)return;snapshot=normalizeSnapshot(Json.object(message,"data"));observeMessageEvents(connectionOwner,Json.array(snapshot,"messages"),false);notifyEvents();changed();
                JSONArray rows=Json.array(snapshot,"lines");
                for(int i=0;i<rows.length();i++){JSONObject row=rows.optJSONObject(i);if(row!=null&&!row.has("number")){refreshLineNumbers(false);break;}}
            });}
        });observer.connect();
        if(sharing&&!config.optString("agent_token").isEmpty())startReaderLink();
        else if(sharing){sharing=false;readerStatus=UiText.of(R.string.enroll_readers);}
        changed();
    }
    private JSONObject normalizeSnapshot(JSONObject data){
        JSONArray lines=Json.array(data,"lines"),calls=Json.array(data,"cellular_calls");
        for(int i=0;i<lines.length();i++){
            JSONObject line=lines.optJSONObject(i);if(line==null)continue;
            line.remove("number");
            for(int j=0;j<catalogNumbers.length();j++){
                JSONObject saved=catalogNumbers.optJSONObject(j);
                if(saved!=null&&!saved.optBoolean("deleted")&&line.optString("id").equals(saved.optString("id"))&&line.optString("card_id").equals(saved.optString("card_id"))){
                    try{line.put("number",Json.object(saved,"sim").optString("msisdn"));}catch(JSONException ignored){}break;
                }
            }
            for(int j=0;j<calls.length();j++){
                JSONObject event=calls.optJSONObject(j);
                if(event!=null&&event.optBoolean("actionable")&&line.optString("id").equals(event.optString("line_id")))
                    try{line.put("cellular_incoming",event);}catch(JSONException ignored){}
            }
        }
        return data;
    }
    void refreshLineNumbers(boolean explicit){
        final GatewayApi owner=api;long now=SystemClock.elapsedRealtime();
        if(owner==null||!online()||numbersRequest==owner||!explicit&&numbersAttempt!=0&&now-numbersAttempt<30000)return;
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

    public void mutateRemoteCardLifecycle(String cardId,String action,Runnable onSuccess,java.util.function.Consumer<String> onError){
        final GatewayApi owner=api;
        String cleanCard=cardId==null?"":cardId.trim();
        if(owner==null||!online()||cleanCard.isEmpty()){
            if(onError!=null)main.post(()->onError.accept(getString(R.string.directory_offline)));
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
    private void renewSession(GatewayApi owner){
        if(!available||destroyed||api!=owner||owner==null)return;
        if(!loginPending.compareAndSet(false,true))return;
        final long epoch=configurationEpoch;final Link link=observer;
        io.execute(()->{
            GatewayApi candidate=null;
            try{
                JSONObject saved=store.load();LoginProfile login=LoginProfile.read(saved);
                if(!login.remember||login.password.isEmpty()||!login.endpoint().origin.equals(owner.endpoint.origin)||!login.username.equals(saved.optString("username")))
                    throw new IllegalStateException("Sign in required");
                candidate=new GatewayApi(owner.endpoint,"","");candidate.login(login.username,login.password);
                final String token=candidate.token,csrf=candidate.csrf;
                ConfigStore.intent(()->{try{
                    JSONObject updated=store.update(current->{
                        if(destroyed||!available||epoch!=configurationEpoch||api!=owner||observer!=link)throw new IllegalStateException("Connection replaced");
                        if(!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");
                        current.put("token",token).put("csrf",csrf);
                    });
                    main.post(()->{try{
                        if(destroyed||!available||epoch!=configurationEpoch||api!=owner||observer!=link)return;
                        config=updated;owner.token=token;owner.csrf=csrf;loginRetry.healthy();link.sessionRenewed();
                    }finally{loginPending.set(false);}});
                }catch(Exception failure){main.post(()->{loginPending.set(false);if(api==owner){connection=UiText.of(R.string.settings_save_failed);changed();}});}});
            }catch(Exception failure){
                boolean retry=failure instanceof java.io.IOException&&!Link.identityFailure(failure)&&
                    (!(failure instanceof GatewayApi.Failure)||((GatewayApi.Failure)failure).status>=500||((GatewayApi.Failure)failure).status==429||((GatewayApi.Failure)failure).status==408);
                main.post(()->{
                    loginPending.set(false);if(destroyed||!available||epoch!=configurationEpoch||api!=owner)return;
                    connection=UiText.of(retry?R.string.link_wait_network:R.string.link_auth_required);changed();
                    if(retry)loginTimer=loop.schedule(()->main.post(()->renewSession(owner)),loginRetry.next(),TimeUnit.MILLISECONDS);
                });
            }finally{if(candidate!=null)candidate.close();}
        });
    }
    private void initLocalAndArbiterServices(){
        if(usbPreferences==null)usbPreferences=new UsbPreferences(this);
        if(notificationStore==null)notificationStore=new LocalEsimNotificationStore(this);
        if(unreadStore==null)unreadStore=new UnreadAttentionStore(this);
        if(localNotificationStore==null)localNotificationStore=new LocalNotificationStore(this);
        io.execute(()->{usbPreferences.preload();notificationStore.preload();localNotificationStore.preload();});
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
        localEsim=new LocalEsimController(this,arbiter,coreBridge,notificationStore);
        localVowifi=new LocalVowifiController(this,arbiter,coreBridge,true);
        seedLocalSmsIds(localVowifi.state().smsMessages);
        seedLocalCallIds(localVowifi.state().callHistory);
        localNotificationDispatcher=new LocalNotificationDispatcher(this,localNotificationStore,localVowifi.proxyPool());
        localVowifi.setExternalCallBusyCheck(()->this.call!=null);
        localVowifi.addListener(st->main.post(()->handleLocalVowifiState(st)));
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
                    if(unreadStore!=null)unreadStore.recordMissedCall(missedTag);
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
        if(st.activeCall!=null||call!=null){
            if(!promote(true)&&st.activeCall!=null&&call==null){
                io.execute(()->{
                    try{
                        LocalVowifiController lv=localVowifi;
                        if(lv!=null)lv.hangup();
                    }catch(Exception ignored){
                    }
                });
            }
        }else if(available||keepLocal){
            if(keepLocal&&!available&&!localKeepaliveStarted&&getBaseContext()!=null){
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
        changed();
    }

    private void retainLocalKeepaliveOrStopSelf(){
        LocalVowifiController lv=localVowifi;
        if(lv!=null&&shouldKeepLocalVowifiAlive(lv.state())){
            localKeepaliveStarted=true;
            promote(false);
        }else{
            localKeepaliveStarted=false;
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
        final boolean canRemoteShare=available&&online&&sharing&&!config.optString("token").isEmpty()&&!config.optString("agent_token").isEmpty();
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
    public LocalVowifiController localVowifi(){return localVowifi;}
    public LocalNotificationStore localNotificationStore(){return localNotificationStore;}
    public LocalNotificationDispatcher localNotificationDispatcher(){return localNotificationDispatcher;}
    public int missedCallCount(){return unreadStore==null?0:unreadStore.missedCallCount();}
    public void clearMissedCalls(){
        if(unreadStore==null)return;
        List<String> cleared=unreadStore.clearMissedCalls();
        if(!cleared.isEmpty()){
            cancelNotificationTags(cleared);
            changed();
        }
    }
    public int unreadSmsCount(){return unreadStore==null?0:unreadStore.unreadSmsCount();}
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
        List<String> removed=unreadStore.clearAllUnreadSms();
        if(!removed.isEmpty()){
            cancelNotificationTags(removed);
            changed();
        }
    }
    private String remoteAccountScope(){
        JSONObject c=config;
        if(c==null)return "";
        String scope=c.optString("account_scope");
        return scope.isEmpty()?c.optString("server"):scope;
    }
    private void resetRemoteIncomingTracking(){
        activeRemoteIncoming.clear();
        handledRemoteIncomingTags.clear();
    }
    private void markRemoteIncomingHandled(String tag){
        if(tag==null||tag.isEmpty())return;
        handledRemoteIncomingTags.add(tag);
        while(handledRemoteIncomingTags.size()>128){
            handledRemoteIncomingTags.remove(handledRemoteIncomingTags.iterator().next());
        }
    }
    private void cancelNotificationTag(String tag){
        if(tag==null||tag.isEmpty()||getBaseContext()==null)return;
        try{
            NotificationManager nm=getSystemService(NotificationManager.class);
            if(nm!=null)nm.cancel(tag,3);
        }catch(RuntimeException ignored){}
    }
    private void cancelNotificationTags(List<String> tags){
        if(tags==null||tags.isEmpty()||getBaseContext()==null)return;
        try{
            NotificationManager nm=getSystemService(NotificationManager.class);
            if(nm==null)return;
            for(String tag:tags){
                if(tag!=null&&!tag.isEmpty())nm.cancel(tag,3);
            }
        }catch(RuntimeException ignored){}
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
        if(destroyed||arbiter==null||usbPreferences==null){
            usbSyncRetryPending.set(false);
            initialUsbSyncCompleted.set(true);
            return;
        }
        final boolean canRemoteShare=available&&online&&sharing&&!config.optString("token").isEmpty()&&!config.optString("agent_token").isEmpty();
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
                    if(destroyed)return;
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
                    if(!destroyed){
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

    private void startReaderLink(){
        if(agent!=null){agent.close();agent=null;}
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
        }
        lastReaders=recoveringReaders();lastReaderAt=0;
        readerUSBFailures=Collections.emptyMap();
        final long epoch=++readerEpoch;scanOwner.set(null);readerLinkOnline=false;
        readerConnection=UiText.of(R.string.link_connecting);
        agent=new Link(api,loop,"/v1/agent/ws",config.optString("agent_id"),config.optString("agent_token"),process,new Link.Events(){
            public void state(int label,boolean connected){if(epoch!=readerEpoch||!sharing)return;readerLinkOnline=connected;readerConnection=UiText.of(label);readerStatus=readerConnection;changed();if(connected){publishReaderHealth();readerEnvironmentChanged();}}
            public void message(JSONObject message){if(epoch!=readerEpoch||!sharing)return;if(message.optString("kind").equals("aka_request")){
                final Link owner=agent;final ReaderHub device=hub;if(owner==null||device==null)return;final long generation=owner.generation();
                readerIO.execute(()->{JSONObject answer=device.authenticate(Json.object(message,"aka_request"));owner.respond(generation,message.optString("request_id"),answer);});
            }else if(message.optString("kind").equals("reader_readback_request")){
                final Link owner=agent;final ReaderHub device=hub;if(owner==null||device==null)return;
                final long generation=owner.generation(),deadline=SystemClock.elapsedRealtime()+15000;
                final JSONObject request=Json.object(message,"reader_readback_request");
                final String requestID=message.optString("request_id");
                if(!requestID.matches("[A-Za-z0-9_.:-]{1,128}"))return;
                java.util.function.BooleanSupplier localOwner=()->epoch==readerEpoch&&hub==device&&agent==owner&&available&&sharing&&!destroyed;
                java.util.function.BooleanSupplier current=()->localOwner.getAsBoolean()&&owner.readerCurrent(generation);
                readerIO.execute(()->{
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
            }}
        });agent.connect();refreshReaders();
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
        ReaderHub device=hub;Link link=agent;long epoch=readerEpoch;if(device==null||link==null)return;
        link.health(()->SystemClock.elapsedRealtime()-lastReaderAt>20000?recoveringReaders():device.retainCurrentIdentities(lastReaders),
            ()->epoch==readerEpoch&&hub==device&&agent==link&&available&&sharing&&!destroyed);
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
            final long expected=++sharingIntentEpoch;readerEpoch++;scanOwner.set(null);sharing=false;readerLinkOnline=false;lastReaders=recoveringReaders();lastReaderAt=0;
            if(agent!=null)agent.close();agent=null;ReaderHub old=hub;hub=null;if(old!=null)readerIO.execute(old::close);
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
        if(!enrollmentPending.compareAndSet(false,true)){notice=UiText.of(R.string.enrollment_busy);changed();return;}
        final long expected=++sharingIntentEpoch,configuration=configurationEpoch;
        notice=UiText.of(R.string.enrolling_readers);changed();final GatewayApi owner=api;
        io.execute(()->{try{String token=config.optString("agent_token"),id=config.optString("agent_id");if(id.isEmpty())id="android-"+Json.id();if(token.isEmpty()){JSONObject response=owner.json("POST","/api/auth/agent-credentials",Json.obj("action","issue","agent_id",id));token=response.getString("agent_token");}
            final String credential=token,identity=id;
            ConfigStore.intent(()->{try{
                if(destroyed||expected!=sharingIntentEpoch||configuration!=configurationEpoch||!available||api!=owner)return;
                JSONObject enrolled=store.update(current->{if(!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");current.put("agent_id",identity);current.put("agent_token",credential);current.put("share",true);});
                main.post(()->{if(destroyed||expected!=sharingIntentEpoch||configuration!=configurationEpoch||!available||api!=owner)return;config=enrolled;sharing=true;promote(false);startReaderLink();syncAttachedUsbWithArbiter(false);notice=UiText.EMPTY;changed();});
            }catch(Exception e){main.post(()->{if(destroyed||expected!=sharingIntentEpoch)return;notice=UiText.of(R.string.enrollment_failed,RemoteCall.safe(e));changed();});}
            finally{enrollmentPending.set(false);changed();}});
        }catch(Exception e){main.post(()->{if(expected==sharingIntentEpoch){notice=UiText.of(R.string.enrollment_failed,RemoteCall.safe(e));changed();}enrollmentPending.set(false);});}});
    }
    JSONObject config(){try{return new JSONObject(config.toString());}catch(Exception e){return new JSONObject();}}
    boolean online(){return available&&online;}
    boolean available(){return available;}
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
        stopConnections();sharing=false;sharingIntentEpoch++;intentSaving=true;storageResetting=true;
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
            boolean muted=c!=null?(c.audio!=null&&c.audio.muted):lvState.audioMuted;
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
            boolean muted=c!=null?(c.audio!=null&&c.audio.muted):lvState.audioMuted;
            PendingIntent hangupPi=PendingIntent.getService(this,10,new Intent(this,AgentService.class).setAction(ACTION_HANGUP),PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
            PendingIntent mutePi=PendingIntent.getService(this,11,new Intent(this,AgentService.class).setAction(ACTION_TOGGLE_MUTE),PendingIntent.FLAG_UPDATE_CURRENT|PendingIntent.FLAG_IMMUTABLE);
            b.setContentText(summary)
                .setCategory(Notification.CATEGORY_CALL)
                .addAction(new Notification.Action.Builder(null,getString(R.string.hangup),hangupPi).build())
                .addAction(new Notification.Action.Builder(null,getString(muted?R.string.unmute:R.string.mute),mutePi).build());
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
    void begin(CallPlan plan)throws Exception{if(!online()||api==null)throw new IllegalStateException(getString(R.string.connect_first));if(call!=null||(localVowifi!=null&&localVowifi.hasActiveCall()))throw new IllegalStateException(getString(R.string.account_busy));
        // The IO owner performs authoritative exact-line validation, including paged lines.
        if(!promote(true))throw new IllegalStateException(getString(R.string.microphone_permission_needed));
        RemoteCall next=new RemoteCall(this,api,plan,io);call=next;notice=UiText.EMPTY;
        if(plan.incoming!=null){
            String handledTag="cellular".equals(plan.mode)
                ?("cell:"+plan.incoming.optString("incoming_event_id"))
                :("call:"+plan.incoming.optString("call_id"));
            if(!handledTag.endsWith(":"))markRemoteIncomingHandled(handledTag);
        }
        try{next.wake=getSystemService(PowerManager.class).newWakeLock(PowerManager.PARTIAL_WAKE_LOCK,"mdd:active-call");next.wake.acquire(2*60*60*1000L);next.start();}
        catch(RuntimeException failure){next.invalidate();releaseWake(next);if(call==next)call=null;if(!destroyed&&available)promote(false);changed();throw failure;}
        changed();}
    boolean ownsCall(RemoteCall owner){return !destroyed&&call==owner;}
    private void invalidateCall(){RemoteCall old=call;if(old!=null)old.invalidate();}
    void microphoneFinished(RemoteCall owner){mainDispatcher.post(()->{releaseWake(owner);if(!destroyed&&available&&(call==owner||call==null))promote(false);});}
    private void releaseWake(RemoteCall owner){if(owner.wake!=null&&owner.wake.isHeld())owner.wake.release();owner.wake=null;}
    void callAudioEnded(RemoteCall owner){microphoneFinished(owner);if(owner.submitted)owner.reconcile();changed();}
    void reconcileSoon(RemoteCall owner){
        if(destroyed)return;
        try{loop.schedule(()->{if(available&&call==owner&&!owner.phase.equals("TERMINAL"))owner.reconcile();},1,TimeUnit.SECONDS);}catch(RejectedExecutionException ignored){}
    }
    void clearCall(RemoteCall owner,UiText message){mainDispatcher.post(()->{if(ownsCall(owner)){releaseWake(owner);notice=message;call=null;readerEnvironmentChanged();changed();}});}
    void hangup(){RemoteCall c=call;if(c!=null)c.hangup();}
    void reject(JSONObject line,String mode,JSONObject incoming,Runnable confirmed){if(!online()||api==null)return;final GatewayApi owner=api;
        if(incoming!=null){
            String handledTag="cellular".equals(mode)
                ?("cell:"+incoming.optString("incoming_event_id"))
                :("call:"+incoming.optString("call_id"));
            if(!handledTag.endsWith(":"))markRemoteIncomingHandled(handledTag);
        }
        io.execute(()->{try{
        JSONObject b=Json.obj("operation_id",Json.id());if(mode.equals("cellular"))b.put("incoming_event_id",incoming.getString("incoming_event_id")).put("expected_card_id",incoming.getString("card_id")).put("sim_session_generation",incoming.getString("sim_session_generation")).put("native_call_index",incoming.getInt("native_call_index")).put("call_occurrence",incoming.getLong("occurrence"));else b.put("call_id",incoming.getString("call_id")).put("reason_code","user_rejected");
        JSONObject result=owner.json("POST","/v1/lines/"+CallPlan.encode(line.getString("id"))+"/"+mode+"/calls/"+(mode.equals("cellular")?"reject":"incoming/reject"),b);
        boolean exact=mode.equals("cellular")?"cellular_incoming_rejected".equals(result.optString("code"))&&incoming.getString("incoming_event_id").equals(result.optString("incoming_event_id")):
            result.optBoolean("accepted")&&"rejected".equals(result.optString("code"))&&incoming.getString("call_id").equals(result.optString("call_id"))&&b.getString("operation_id").equals(result.optString("operation_id"));
        if(!exact)throw new IllegalStateException("Incoming rejection not confirmed");notice=UiText.of(R.string.declined);main.post(()->{if(api==owner)confirmed.run();});
    }catch(Exception e){notice=UiText.of(R.string.decline_unknown);}changed();});}
    void sendSMS(JSONObject line,String mode,String to,String body)throws Exception{
        if(!online()||api==null)throw new IllegalStateException(getString(R.string.connect_first));if(!smsPending.compareAndSet(false,true))throw new IllegalStateException(getString(R.string.message_busy));
        final String id=Json.id();final JSONObject payload;try{payload=CallPlan.sms(line.getString("card_id"),to,body,id);}catch(Exception e){smsPending.set(false);throw e;}
        final String path="/v1/lines/"+CallPlan.encode(line.getString("id"))+"/"+mode+(mode.equals("cellular")?"/messages":"/messages/send");final GatewayApi owner=api;
        // Durable uncertainty marker before side effects, never an automatic resend queue.
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId=id;
        notice=UiText.of(R.string.message_saving);changed();io.execute(()->{
            String scope="";boolean recorded=false,dispatch=false;
            try{
                scope=owner.authenticatedScope();final JSONObject exact=owner.exactLine(line.getString("id"),line.getString("card_id"));GatewayApi.requireReady(exact,mode+"_sms");final String account=scope;
                store.update(current->{if(!owner.token.equals(current.optString("token")))throw new IllegalStateException("Account changed");MessageJournal.begin(current,account,id,exact,mode,payload.getString("recipient"),payload.getString("body"));current.put("account_scope",account);});
                recorded=true;
                refreshPrivateState(owner);
                if(api!=owner||!available)throw new IllegalStateException("Connection owner changed");
                owner.exactLine(line.getString("id"),line.getString("card_id"));
                dispatch=true;
                JSONObject result=owner.json("POST",path,payload);
                store.update(current->MessageJournal.response(current,account,id,result));
                if(api==owner){
                    notice=UiText.of(R.string.message_result_returned);
                    lastSmsNoticeOpId=id;
                    scheduleSmsNoticeAutoClear(id);
                }
            }catch(Exception e){
                if(recorded&&!dispatch){final String account=scope;try{store.update(current->MessageJournal.notDispatched(current,account,id));}catch(Exception ignored){}}
                if(recorded){final String account=scope;try{store.update(current->MessageJournal.failure(current,account,id,e));}catch(Exception ignored){}}
                if(api==owner){
                    cancelPendingSmsNoticeClear();
                    lastSmsNoticeOpId="";
                    notice=dispatch?UiText.of(R.string.message_request_failed,id,RemoteCall.safe(e)):UiText.of(R.string.message_not_dispatched);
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
        io.execute(()->{try{JSONObject page=owner.directory(query);main.post(()->{if(api==owner)success.accept(page);});}catch(Exception e){main.post(()->{if(api==owner)failure.accept(getString(R.string.directory_failed));});}});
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
        for(int i=0;i<catalogNumbers.length();i++){
            JSONObject line=catalogNumbers.optJSONObject(i);
            if(line!=null&&id.equals(line.optString("id"))&&!line.optBoolean("deleted"))return Json.obj("id",id,"card_id",line.optString("card_id"),"name",line.optString("name"),"number",Json.object(line,"sim").optString("msisdn"),"enabled",line.optBoolean("enabled"));
        }
        return Json.obj("id",id,"name",id,"enabled",false);
    }
    void messageReplyLine(String id,String card,long epoch,java.util.function.Consumer<JSONObject> success,java.util.function.Consumer<String> failure){
        GatewayApi owner=api;if(owner==null||!online()||epoch!=configurationEpoch){failure.accept(getString(R.string.connect_first));return;}
        io.execute(()->{try{JSONObject line=owner.exactLine(id,card);main.post(()->{if(api==owner&&epoch==configurationEpoch)success.accept(line);else failure.accept(getString(R.string.history_account_changed));});}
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
            return !meta.callId.isEmpty()&&meta.callId.equals(active.plan.incoming.optString("call_id"));
        }
        return false;
    }
    private void notifyEvents(){
        JSONArray lines=Json.array(snapshot,"lines");
        LinkedHashMap<String,RemoteIncomingMeta> currentIncoming=new LinkedHashMap<>();
        HashSet<String> activeRemoteCallIds=new HashSet<>();
        for(int i=0;i<lines.length();i++){
            JSONObject line=lines.optJSONObject(i);if(line==null)continue;
            JSONObject activeObj=line.optJSONObject("active");
            if(activeObj!=null){
                String activeCid=activeObj.optString("call_id");
                if(!activeCid.isEmpty())activeRemoteCallIds.add(activeCid);
            }
            JSONObject event=Json.object(line,"incoming");
            String callId=event.optString("call_id");
            if(!callId.isEmpty()){
                String tag="call:"+callId;
                String caller=event.optString("caller",event.optString("from",""));
                String lineLabel=line.optString("name",line.optString("id"));
                currentIncoming.put(tag,new RemoteIncomingMeta(caller,lineLabel,line.optString("id"),"vowifi",callId));
                boolean fresh;
                synchronized(announced){fresh=announced.add(tag);}
                if(fresh){
                    announceRemoteIncomingCallNow(tag,caller,line,"vowifi",event);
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
                String lineLabel=matchedLine.optString("name",matchedLine.optString("id"));
                currentIncoming.put(tag,new RemoteIncomingMeta(caller,lineLabel,matchedLine.optString("id"),"cellular",evId));
                boolean fresh;
                synchronized(announced){fresh=announced.add(tag);}
                if(fresh){
                    announceRemoteIncomingCallNow(tag,caller,matchedLine,"cellular",event);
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
        if(!snapshot.optBoolean("incomplete",false)){
            for(Map.Entry<String,RemoteIncomingMeta> prev:activeRemoteIncoming.entrySet()){
                String prevTag=prev.getKey();
                if(currentIncoming.containsKey(prevTag))continue;
                RemoteIncomingMeta meta=prev.getValue();
                cancelNotificationTag(prevTag);
                boolean handled=handledRemoteIncomingTags.remove(prevTag);
                boolean nowActive=(!meta.callId.isEmpty()&&activeRemoteCallIds.contains(meta.callId))
                    ||matchesCurrentRemoteCall(this.call,meta);
                if(!handled&&!nowActive){
                    String missedTag="missed_"+prevTag;
                    if(unreadStore!=null)unreadStore.recordMissedCall(missedTag);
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
                    pendingSms.add(message);
                }
            }
            seenMessages=true;
            while(announced.size()>512)announced.remove(announced.iterator().next());
        }
        String scope=remoteAccountScope();
        for(JSONObject m:pendingSms){
            String id=m.optString("event_id",m.optString("id"));
            String sender=m.optString("peer",m.optString("from",""));
            String body=m.optString("body","");
            String lineId=m.optString("line_id");
            String transport=m.optString("transport");
            JSONObject lineObj=lineId.isEmpty()?null:messageLine(lineId);
            String lineLabel=lineObj==null?"":lineObj.optString("name",lineId);
            String smsKey="sms:"+id;
            if(unreadStore!=null){
                unreadStore.recordUnreadSms(smsKey,UnreadAttentionStore.remoteThreadKey(scope,lineId,transport,sender));
            }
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
    private void announceRemoteIncomingCallNow(String id,String caller,JSONObject line,String mode,JSONObject event){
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
        PendingIntent answerPi=eventIntent(id,true,true,null);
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
        if(Build.VERSION.SDK_INT>=31){
            Person person=new Person.Builder().setName(displayCaller).setImportant(true).build();
            b.setStyle(Notification.CallStyle.forIncomingCall(person,declinePi,answerPi));
        }else{
            b.addAction(new Notification.Action.Builder(null,context.getString(R.string.decline),declinePi).build());
            b.addAction(new Notification.Action.Builder(null,context.getString(R.string.answer),answerPi).build());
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
        if(localEsim!=null)localEsim.updateDnsServers();
        if(localVowifi!=null)localVowifi.onNetworkChanged();
        if(!available)return;Link o=observer,a=agent;if(o!=null)o.networkChanged();if(a!=null)a.networkChanged();RemoteCall c=call;if(c!=null&&c.audio!=null)c.audio.networkChanged();
    }
    private void closeLinks(){if(usbAccess!=null)usbAccess.cancel();if(loginTimer!=null)loginTimer.cancel(false);if(observer!=null)observer.close();if(agent!=null)agent.close();observer=agent=null;online=false;readerLinkOnline=false;}
    private void stopConnections(){
        invalidateCall();
        available=false;readerRecoveryEvent.set(false);configurationEpoch++;configurationLoaded=true;
        if(usbAccess!=null)usbAccess.cancel();
        if(healthTask!=null)healthTask.cancel(false);
        readerEpoch++;scanOwner.set(null);lastReaders=recoveringReaders();lastReaderAt=0;closeLinks();
        ReaderHub old=hub;hub=null;if(old!=null)readerIO.execute(old::close);
        if(arbiter!=null&&!destroyed){try{usbArbiterIO.execute(this::switchRemoteReadersToLocal);}catch(RejectedExecutionException ignored){}}
        if(api!=null){api.close();api=null;}
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId="";
        readerStatus=UiText.of(sharing?R.string.sharing_paused:R.string.sharing_off);notice=UiText.EMPTY;
    }
    void pause(){
        if(accountBusy()||call!=null){notice=UiText.of(R.string.account_busy);changed();return;}
        stopConnections();final long expected=configurationEpoch;intentSaving=true;connection=UiText.of(R.string.saving_pause);changed();
        ConfigStore.intent(()->{try{JSONObject saved=store.update(current->current.put("available",false));main.post(()->{if(destroyed||configurationEpoch!=expected)return;config=saved;intentSaving=false;connection=UiText.of(R.string.paused);stopForeground(STOP_FOREGROUND_REMOVE);clearForegroundState();stopSelf();changed();});}
            catch(Exception e){main.post(()->{if(destroyed||configurationEpoch!=expected)return;intentSaving=false;notice=UiText.of(R.string.pause_save_failed);changed();});}});
    }
    void logout(Runnable complete){
        if(accountBusy()){notice=UiText.of(R.string.account_busy);changed();return;}
        stopConnections();call=null;sharing=false;sharingIntentEpoch++;final long expected=configurationEpoch;intentSaving=true;
        ConfigStore.intent(()->{try{JSONObject saved=store.signOut();main.post(()->{if(destroyed||configurationEpoch!=expected)return;config=saved;intentSaving=false;snapshot=Json.obj("lines",new JSONArray(),"incoming_lines",new JSONArray(),"messages",new JSONArray(),"cellular_calls",new JSONArray());synchronized(announced){announced.clear();}resetRemoteIncomingTracking();connection=UiText.of(R.string.paused);notice=UiText.of(R.string.signed_out_preserved);getSystemService(NotificationManager.class).cancelAll();stopForeground(STOP_FOREGROUND_REMOVE);clearForegroundState();stopSelf();changed();complete.run();});}
            catch(Exception e){main.post(()->{if(destroyed||configurationEpoch!=expected)return;intentSaving=false;notice=UiText.of(R.string.signout_failed);changed();});}});
    }
    @Override public void onDestroy(){
        if(activeInstance==this)activeInstance=null;
        destroyed=true;usbSyncRetryPending.set(false);usbSyncInFlight.set(0);clearForegroundState();readerRecoveryEvent.set(false);invalidateCall();closeLinks();
        cancelPendingSmsNoticeClear();lastSmsNoticeOpId="";lastTileRefreshSig="";
        ScheduledFuture<?> retryTask=usbSyncRetryTask;usbSyncRetryTask=null;if(retryTask!=null)retryTask.cancel(false);
        if(usbAccess!=null)usbAccess.cancel();
        if(call!=null)releaseWake(call);if(api!=null)api.close();
        try{connectivity.unregisterNetworkCallback(networkCallback);}catch(Exception ignored){}
        try{unregisterReceiver(usbReceiver);}catch(Exception ignored){}
        try{unregisterReceiver(readerWakeReceiver);}catch(Exception ignored){}
        ReaderHub old=hub;if(old!=null)readerIO.execute(old::close);
        if(localEsim!=null)localEsim.closeRuntime();
        if(localVowifi!=null)localVowifi.shutdown();
        if(localNotificationDispatcher!=null)localNotificationDispatcher.shutdown();
        if(arbiter!=null)arbiter.shutdown();
        usbArbiterIO.shutdownNow();
        loop.shutdownNow();io.shutdownNow();controlIO.shutdownNow();readerIO.shutdown();super.onDestroy();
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
