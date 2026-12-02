package com.lovitus.mddagent;
import android.Manifest;
import android.app.*;
import android.content.*;
import android.content.pm.PackageManager;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.hardware.usb.*;
import android.net.Uri;
import android.os.*;
import android.provider.Settings;
import android.text.InputType;
import android.text.SpannableString;
import android.text.Spanned;
import android.text.TextUtils;
import android.text.style.ForegroundColorSpan;
import android.text.style.RelativeSizeSpan;
import android.view.*;
import android.widget.*;
import com.google.android.material.badge.BadgeDrawable;
import com.google.android.material.bottomnavigation.BottomNavigationView;
import com.google.android.material.bottomsheet.BottomSheetDialog;
import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.google.android.material.navigation.NavigationBarView;
import com.google.android.material.textfield.TextInputEditText;
import com.google.android.material.textfield.TextInputLayout;
import com.google.zxing.integration.android.*;
import org.json.*;
import java.util.*;
import java.util.concurrent.*;

/** Native Material 3 communication & gateway companion UI. No WebView, injected JS or raw APDU console. */
public final class MainActivity extends Activity {
    private static final String[][] DIAL_KEYS={
        {"1",""},{"2","ABC"},{"3","DEF"},
        {"4","GHI"},{"5","JKL"},{"6","MNO"},
        {"7","PQRS"},{"8","TUV"},{"9","WXYZ"},
        {"*",""},{"0","+"},{"#",""}
    };
    private AgentService service;private boolean bound,resumed,renderedAudioControls;
    private LinearLayout page,headerBar,content,callBox,primaryBar;
    private TextView status,notice,pageTitle;private BottomNavigationView navigation;private RemoteCall renderedCall;
    private String focusIncoming="";private int tab;private EditText server,pin,username,password,number,message;
    private UiKit.RichLineSpinner lineChoice;private MaterialButtonToggleGroup routeChoice;
    private TextView readerSummary,directoryStatus;private LinearLayout readerItems,usbPermissions;
    private String usbPermissionState="",readerItemsState="";private Button sharingButton;private TextView capability;
    private JSONObject lastData;private LinearLayout messageList,messageOperations;private String messageOperationView="";
    private JSONObject pinnedLine;private String replyBannerPeer="";
    private long historyEpoch,historyAccountEpoch;private AlertDialog activeHistoryDialog;private BottomSheetDialog activeLineSheet;
    private TextView homeConnection,homeAvailability,homeReaders,homeLines,homeDirectoryNotice,homeActivity,homeUsbState,readerUsbState;
    private LinearLayout homeEvents,homeReaderDetailsBox;private MaterialButton homeReaderToggleBtn;
    private boolean readerDetailsExpanded;private long homeEventsRevision=-1;
    private com.google.android.material.materialswitch.MaterialSwitch homeAvailable;
    private boolean updatingAvailability,composingMessage;
    private TextView inboxStatus;private LinearLayout inboxItems;private EditText inboxSearch;
    private JSONArray conversations=new JSONArray();private String inboxSnapshotKey="";private long inboxAccount=-1,inboxVersion;private AgentService inboxOwner;
    private String inboxIdentityKey="",inboxFailure="";
    private boolean inboxLoading;
    private LinearLayout recentCallsBox;private TextView recentCallsStatus;private long recentCallsEpoch=-1,recentCallsVersion;private boolean recentCallsLoaded;
    private JSONObject savedConfig=new JSONObject();private String storageError="";private boolean storageLoaded,startRequested;
    private boolean resettingStorage;private long storageReadVersion,savedStorageEpoch=ConfigStore.currentEpoch();
    private LoginProfile loginProfile;private CheckBox rememberLogin;private TextView draftStatus;private boolean certificateExpanded;private volatile boolean loginBusy;private volatile long loginVersion;
    private volatile GatewayApi loginRequest;
    private String callSurfaceKey="",messageViewKey="";
    private boolean selectionFromState,selectionInitialized;
    private final ArrayList<String> renderedLineLabels=new ArrayList<>();
    private TextView callAudioDetails;
    private AlertDialog toneDialog;private RemoteCall toneOwner;private TextView toneStatus;private GridLayout toneKeys;
    private ScrollView contentScroll;private int renderedTab=-1;
    private final Handler draftHandler=new Handler(Looper.getMainLooper());private final Runnable saveDraft=this::persistLoginDraft;
    private String selectedLine="",selectedCard="",draftNumber="",draftMessage="";private int selectedRoute;private JSONArray selectionSnapshot=new JSONArray();
    private final ExecutorService io=Executors.newSingleThreadExecutor();private final Runnable update=this::updateState;
    private final ServiceConnection binding=new ServiceConnection(){
        public void onServiceConnected(ComponentName n,IBinder b){service=((AgentService.LocalBinder)b).service();service.addListener(update);render();resumeSavedAvailability();if(resumed)service.readerEnvironmentChanged();}
        public void onServiceDisconnected(ComponentName n){service=null;updateState();}
    };

    @Override public void onCreate(Bundle state){
        super.onCreate(state);
        Object retained=getLastNonConfigurationInstance();
        if(retained instanceof LoginProfile&&((LoginProfile)retained).storageEpoch==ConfigStore.currentEpoch())loginProfile=(LoginProfile)retained;
        if(state!=null){
            selectionFromState=state.containsKey("route")||state.containsKey("line")||state.containsKey("card");
            tab=state.getInt("tab");focusIncoming=state.getString("incoming","");
            draftNumber=state.getString("number","");draftMessage=state.getString("message","");
            selectedLine=state.getString("line","");selectedCard=state.getString("card","");
            selectedRoute=state.getInt("route");composingMessage=state.getBoolean("compose_message");
            replyBannerPeer=state.getString("reply_peer","");
        }else readNotification(getIntent());
        if(Build.VERSION.SDK_INT>=30)getWindow().setDecorFitsSystemWindows(false);
        getWindow().setSoftInputMode(WindowManager.LayoutParams.SOFT_INPUT_ADJUST_RESIZE);
        build();
    }

    @Override public Object onRetainNonConfigurationInstance(){
        captureLoginDraft();
        return !resettingStorage&&loginProfile!=null&&loginProfile.storageEpoch==ConfigStore.currentEpoch()?loginProfile:null;
    }

    private void readNotification(Intent intent){
        if(intent==null)return;
        String event=intent.getStringExtra("incoming_event");
        if(event!=null){focusIncoming=event;tab=1;}
        if(intent.getBooleanExtra("open_messages",false)){tab=2;composingMessage=false;}
        intent.removeExtra("incoming_event");intent.removeExtra("open_messages");
    }

    @Override protected void onNewIntent(Intent intent){
        super.onNewIntent(intent);readNotification(intent);render();
        if(UsbManager.ACTION_USB_DEVICE_ATTACHED.equals(intent.getAction())&&service!=null)service.readerEnvironmentChanged();
    }
    @Override protected void onStart(){super.onStart();bound=bindService(new Intent(this,AgentService.class),binding,BIND_AUTO_CREATE);reloadStorage();}
    @Override protected void onResume(){super.onResume();resumed=true;if(service!=null)service.readerEnvironmentChanged();}
    @Override protected void onPause(){resumed=false;super.onPause();}

    private void resumeSavedAvailability(){
        if(!resettingStorage&&storageLoaded&&savedStorageEpoch==ConfigStore.currentEpoch()&&storageError.isEmpty()&&savedConfig.optBoolean("available")&&service!=null&&!service.available()&&!service.hasLoadedConfiguration()&&!startRequested){
            startRequested=true;startForegroundService(new Intent(this,AgentService.class).setAction(AgentService.RESTORE));
        }
    }
    private boolean currentStorageRead(long version){return !isDestroyed()&&!isFinishing()&&!resettingStorage&&version==storageReadVersion;}

    private void reloadStorage(){
        if(resettingStorage)return;long version=++storageReadVersion,epoch=ConfigStore.currentEpoch();
        ConfigStore.intent(()->{try{JSONObject loaded=new ConfigStore(this).retry();runOnUiThread(()->{
            if(!currentStorageRead(version))return;
            if(epoch!=ConfigStore.currentEpoch()){loginProfile=null;reloadStorage();return;}
            savedConfig=loaded;savedStorageEpoch=epoch;restoreCallSelection(loaded);
            if(loginProfile==null||loginProfile.storageEpoch!=epoch)loginProfile=LoginProfile.read(loaded,epoch);
            storageError="";storageLoaded=true;render();resumeSavedAvailability();
        });}catch(Exception e){runOnUiThread(()->{if(!currentStorageRead(version))return;if(loginProfile!=null&&loginProfile.storageEpoch!=ConfigStore.currentEpoch())loginProfile=null;storageError=getString(R.string.settings_unavailable);storageLoaded=true;render();});}});
    }

    private void requestStorageReset(){
        if(resettingStorage||storageError.isEmpty()||service==null)return;
        ConfigStore.requireResettable(savedConfig);
        AgentService owner=service;long account=owner.accountEpoch(),version=storageReadVersion;
        ConfigStore recovery=new ConfigStore(this);
        ConfigStore.intent(()->{try{
            ConfigStore.ResetPlan plan=recovery.prepareReset();
            runOnUiThread(()->{
                if(!currentStorageRead(version)||service!=owner||owner.accountEpoch()!=account)return;
                confirm(getString(R.string.storage_reset_warning),()->confirm(getString(R.string.storage_reset_final),()->{
                    if(!currentStorageRead(version)||storageError.isEmpty()||service!=owner||owner.accountEpoch()!=account){error(getString(R.string.storage_reset_changed));return;}
                    ConfigStore.requireResettable(savedConfig);owner.prepareStorageReset();
                    cancelLogin();resettingStorage=true;storageReadVersion++;draftHandler.removeCallbacks(saveDraft);render();
                    ConfigStore.intent(()->{
                        JSONObject fresh=null;String failure="";
                        try{fresh=recovery.resetAfterConfirmation(plan);}catch(Exception e){failure=RemoteCall.safe(e);}
                        JSONObject result=fresh;String reason=failure;
                        runOnUiThread(()->{
                            owner.finishStorageReset(result);resettingStorage=false;
                            if(isDestroyed()||isFinishing())return;
                            if(result==null){storageError=getString(R.string.storage_reset_failed)+"\n"+reason;render();return;}
                            savedConfig=result;savedStorageEpoch=ConfigStore.currentEpoch();loginProfile=null;selectedLine=selectedCard=draftNumber=draftMessage="";
                            pinnedLine=null;replyBannerPeer="";storageError="";startRequested=false;tab=0;render();
                        });
                    });
                }));
            });
        }catch(Exception failure){runOnUiThread(()->{if(currentStorageRead(version))error(getString(R.string.storage_reset_blocked)+"\n"+RemoteCall.safe(failure));});}});
    }

    private void restoreCallSelection(JSONObject loaded){
        if(selectionInitialized)return;selectionInitialized=true;if(selectionFromState)return;
        JSONObject pending=loaded.optJSONObject("pending_call");if(!selectedLine.isEmpty()||pending==null)return;
        String line=pending.optString("line"),card=pending.optString("card"),mode=pending.optString("mode");
        if(line.isEmpty()||card.isEmpty()||(!mode.equals("cellular")&&!mode.equals("vowifi")))return;
        selectedLine=line;selectedCard=card;selectedRoute=mode.equals("cellular")?1:0;
    }

    @Override protected void onStop(){
        storageReadVersion++;captureLoginDraft();persistLoginDraft();closeHistory();dismissLineSheet();
        if(toneDialog!=null)toneDialog.dismiss();
        if(service!=null)service.removeListener(update);
        if(bound){unbindService(binding);bound=false;}
        service=null;super.onStop();
    }
    @Override protected void onDestroy(){cancelLogin();draftHandler.removeCallbacks(saveDraft);io.shutdown();super.onDestroy();}

    private int dp(int v){return Math.round(v*getResources().getDisplayMetrics().density);}

    private void build(){
        page=new LinearLayout(this);page.setOrientation(LinearLayout.VERTICAL);page.setBackgroundColor(UiKit.BG_PAGE);
        headerBar=new LinearLayout(this);headerBar.setGravity(Gravity.CENTER_VERTICAL);
        headerBar.setPadding(dp(14),dp(8),dp(14),dp(8));headerBar.setMinimumHeight(dp(48));
        pageTitle=text("",18);pageTitle.setId(R.id.page_title);pageTitle.setMaxLines(1);
        pageTitle.setEllipsize(TextUtils.TruncateAt.END);pageTitle.setTypeface(null,Typeface.BOLD);
        pageTitle.setPadding(0,0,dp(8),0);
        headerBar.addView(pageTitle,new LinearLayout.LayoutParams(0,-2,1));

        status=text("",12);status.setId(R.id.gateway_status);status.setSingleLine(true);
        status.setEllipsize(TextUtils.TruncateAt.END);status.setMaxWidth(dp(176));
        status.setTypeface(null,Typeface.BOLD);
        status.setOnClickListener(v->{if(service!=null)error(service.connection.render(this));});
        headerBar.addView(status,new LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT,-2));
        page.addView(headerBar,new LinearLayout.LayoutParams(-1,-2));

        notice=text("",12.5f);notice.setId(R.id.operation_notice);notice.setMaxLines(4);
        notice.setEllipsize(TextUtils.TruncateAt.END);
        notice.setOnClickListener(v->{if(service!=null)error(service.notice.render(this));});
        notice.setTextColor(UiLabels.WARNING);notice.setVisibility(View.GONE);
        LinearLayout.LayoutParams noticeLp=new LinearLayout.LayoutParams(-1,-2);
        noticeLp.setMargins(dp(14),0,dp(14),dp(6));
        page.addView(notice,noticeLp);

        callBox=new LinearLayout(this);callBox.setId(R.id.call_surface);callBox.setOrientation(LinearLayout.VERTICAL);
        LinearLayout.LayoutParams callBoxLp=new LinearLayout.LayoutParams(-1,-2);
        callBoxLp.setMargins(dp(14),0,dp(14),0);
        page.addView(callBox,callBoxLp);

        contentScroll=new ScrollView(this);contentScroll.setFillViewport(true);contentScroll.setClipToPadding(false);
        contentScroll.setPadding(dp(14),dp(2),dp(14),dp(10));
        renderedTab=-1;content=new LinearLayout(this);content.setOrientation(LinearLayout.VERTICAL);
        contentScroll.addView(content,new ViewGroup.LayoutParams(-1,-2));
        page.addView(contentScroll,new LinearLayout.LayoutParams(-1,0,1));

        primaryBar=new LinearLayout(this);primaryBar.setOrientation(LinearLayout.VERTICAL);
        primaryBar.setPadding(dp(14),dp(6),dp(14),dp(8));primaryBar.setBackgroundColor(UiKit.BG_PAGE);
        primaryBar.setVisibility(View.GONE);
        page.addView(primaryBar,new LinearLayout.LayoutParams(-1,-2));

        View navDivider=new View(this);navDivider.setBackgroundColor(0xffdce4e8);
        page.addView(navDivider,new LinearLayout.LayoutParams(-1,Math.max(1,dp(1))));

        navigation=new BottomNavigationView(this);navigation.setId(R.id.bottom_navigation);
        navigation.setBackgroundColor(0xffffffff);navigation.setElevation(0);navigation.setMinimumHeight(dp(64));
        navigation.setItemHorizontalTranslationEnabled(false);
        navigation.setItemActiveIndicatorEnabled(true);
        navigation.setItemActiveIndicatorColor(ColorStateList.valueOf(0xffd6ece9));
        ColorStateList navColors=new ColorStateList(
            new int[][]{new int[]{android.R.attr.state_checked},new int[]{}},
            new int[]{UiLabels.OK,0xff4b5c68});
        navigation.setItemIconTintList(navColors);
        navigation.setItemTextColor(navColors);
        navigation.setLabelVisibilityMode(NavigationBarView.LABEL_VISIBILITY_LABELED);
        navigation.setLabelMaxLines(1);navigation.setItemPaddingTop(dp(6));navigation.setItemPaddingBottom(dp(6));
        navigation.setItemTextAppearanceActive(R.style.NavLabel);navigation.setItemTextAppearanceInactive(R.style.NavLabel);
        int[] labels={R.string.home,R.string.calls,R.string.messages,R.string.readers,R.string.settings};
        int[] ids={R.id.tab_home,R.id.tab_calls,R.id.tab_messages,R.id.tab_readers,R.id.tab_settings};
        int[] icons={R.drawable.ic_mdd_home,R.drawable.ic_mdd_call,R.drawable.ic_mdd_message,R.drawable.ic_mdd_sim_card,R.drawable.ic_mdd_settings};
        for(int i=0;i<ids.length;i++)navigation.getMenu().add(0,ids[i],i,labels[i]).setIcon(icons[i]).setContentDescription(getString(labels[i]));
        navigation.setSelectedItemId(ids[tab]);
        navigation.setOnItemSelectedListener(item->{for(int i=0;i<ids.length;i++)if(item.getItemId()==ids[i]){if(tab!=i){tab=i;focusIncoming="";render();}return true;}return false;});
        page.addView(navigation,new LinearLayout.LayoutParams(-1,-2));

        page.setOnApplyWindowInsetsListener((view,insets)->{
            if(Build.VERSION.SDK_INT>=30){
                android.graphics.Insets bars=insets.getInsets(WindowInsets.Type.systemBars());
                boolean imeVisible=insets.isVisible(WindowInsets.Type.ime());
                int bottom=Math.max(bars.bottom,insets.getInsets(WindowInsets.Type.ime()).bottom);
                headerBar.setPadding(dp(14)+bars.left,dp(6)+bars.top,dp(14)+bars.right,dp(6));
                contentScroll.setPadding(dp(14)+bars.left,dp(2),dp(14)+bars.right,dp(10));
                primaryBar.setPadding(dp(14)+bars.left,dp(6),dp(14)+bars.right,imeVisible?dp(6)+bottom:dp(8));
                if(navigation!=null){
                    navigation.setVisibility(imeVisible?View.GONE:View.VISIBLE);
                    navigation.setPadding(bars.left,0,bars.right,bars.bottom);
                }
                return WindowInsets.CONSUMED;
            }
            return insets.consumeSystemWindowInsets();
        });
        setContentView(page);render();
    }

    private TextView text(String value,float size){
        TextView view=new TextView(this);view.setText(value);view.setTextSize(size);
        view.setTextColor(UiKit.TEXT_PRIMARY);view.setPadding(0,dp(2),0,dp(2));return view;
    }
    private void label(ViewGroup parent,String value){parent.addView(text(value,14.5f));}

    private MaterialButton command(String name){
        MaterialButton button=new MaterialButton(this);button.setText(name);button.setAllCaps(false);button.setTextSize(13.5f);
        button.setMinHeight(dp(44));button.setMinimumHeight(dp(44));button.setMinimumWidth(0);button.setMinWidth(0);
        button.setMaxLines(2);button.setEllipsize(TextUtils.TruncateAt.END);
        button.setInsetTop(dp(2));button.setInsetBottom(dp(2));
        button.setPadding(dp(12),dp(6),dp(12),dp(6));
        button.setCornerRadius(dp(12));button.setElevation(0);button.setStateListAnimator(null);
        button.setBackgroundTintList(ColorStateList.valueOf(0xffffffff));
        button.setStrokeWidth(Math.max(1,dp(1)));button.setStrokeColor(ColorStateList.valueOf(0xffc5d4dc));
        button.setTextColor(new ColorStateList(new int[][]{new int[]{android.R.attr.state_enabled},new int[]{}},new int[]{0xff1e475a,0xff829199}));
        button.setIconTint(button.getTextColors());
        button.setIconSize(dp(18));button.setIconPadding(dp(6));
        return button;
    }

    private MaterialButton tonalCommand(String name,int iconRes){
        MaterialButton b=command(name);
        b.setStrokeColor(ColorStateList.valueOf(UiKit.STROKE_TONAL_TEAL));
        b.setBackgroundTintList(new ColorStateList(new int[][]{new int[]{android.R.attr.state_enabled},new int[]{}},new int[]{UiKit.BG_TONAL_TEAL,0xffedf1f3}));
        b.setTextColor(new ColorStateList(new int[][]{new int[]{android.R.attr.state_enabled},new int[]{}},new int[]{UiLabels.OK,0xff829199}));
        b.setIconTint(b.getTextColors());
        if(iconRes!=0){b.setIconResource(iconRes);b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);}
        return b;
    }

    private Button button(LinearLayout parent,String name,Runnable action){
        MaterialButton button=command(name);
        button.setOnClickListener(v->{try{action.run();}catch(Exception e){error(e.getMessage());}});
        if(parent.getOrientation()==LinearLayout.HORIZONTAL){
            LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(0,-2,1);
            if(parent.getChildCount()>0)lp.setMarginStart(dp(8));
            parent.addView(button,lp);
        }else{
            LinearLayout.LayoutParams lp=new LinearLayout.LayoutParams(-1,-2);
            if(parent.getChildCount()>0)lp.topMargin=dp(6);
            parent.addView(button,lp);
        }
        return button;
    }

    private Button button(int name,Runnable action){
        boolean primary=name==R.string.dial||name==R.string.send||name==R.string.connect||name==R.string.hangup;
        MaterialButton b=(MaterialButton)button(primary?primaryBar:content,getString(name),action);
        if(primary){
            primaryBar.setVisibility(View.VISIBLE);b.setStrokeWidth(0);b.setCornerRadius(dp(14));
            b.setMinHeight(dp(48));b.setMinimumHeight(dp(48));b.setTextSize(15f);b.setTypeface(null,Typeface.BOLD);
            b.setTextColor(new ColorStateList(new int[][]{new int[]{android.R.attr.state_enabled},new int[]{}},new int[]{0xffffffff,0xff6b7c85}));
            b.setIconTint(b.getTextColors());
            b.setBackgroundTintList(new ColorStateList(new int[][]{new int[]{android.R.attr.state_enabled},new int[]{}},new int[]{UiLabels.OK,0xffdce5e8}));
        }
        if(name==R.string.dial){b.setId(R.id.call_dial);b.setIconResource(R.drawable.ic_mdd_call);b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);}
        if(name==R.string.send){b.setId(R.id.message_send);b.setIconResource(R.drawable.ic_mdd_message);b.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);}
        if(name==R.string.hangup){b.setId(R.id.call_hangup);b.setBackgroundTintList(ColorStateList.valueOf(0xffb3261e));}
        if(name==R.string.share)b.setId(R.id.reader_share);if(name==R.string.gateway)b.setId(R.id.gateway_manage);
        if(name==R.string.resume||name==R.string.pause)b.setId(R.id.availability_toggle);
        return b;
    }

    private ImageButton tool(int icon,String title,Runnable action){
        ImageButton button=new ImageButton(this);button.setImageResource(icon);
        button.setImageTintList(ColorStateList.valueOf(0xff2c556b));
        button.setPadding(dp(10),dp(10),dp(10),dp(10));button.setContentDescription(title);button.setTooltipText(title);
        android.util.TypedValue value=new android.util.TypedValue();
        getTheme().resolveAttribute(android.R.attr.selectableItemBackgroundBorderless,value,true);
        button.setBackgroundResource(value.resourceId);
        button.setOnClickListener(v->{try{action.run();}catch(Exception e){error(e.getMessage());}});
        return button;
    }

    private EditText input(ViewGroup parent,int hint,boolean secret){
        TextInputLayout layout=new TextInputLayout(this);
        layout.setBoxBackgroundMode(TextInputLayout.BOX_BACKGROUND_OUTLINE);
        layout.setHint(getString(hint));
        layout.setBoxCornerRadii(dp(12),dp(12),dp(12),dp(12));
        layout.setBoxBackgroundColor(0xffffffff);
        TextInputEditText edit=new TextInputEditText(layout.getContext());
        edit.setSingleLine(true);edit.setTextSize(15.5f);
        edit.setInputType(secret?InputType.TYPE_CLASS_TEXT|InputType.TYPE_TEXT_VARIATION_PASSWORD:InputType.TYPE_CLASS_TEXT);
        edit.setImeOptions(android.view.inputmethod.EditorInfo.IME_FLAG_NO_EXTRACT_UI|android.view.inputmethod.EditorInfo.IME_FLAG_NO_FULLSCREEN);
        if(hint==R.string.server)edit.setId(R.id.gateway_server);
        if(hint==R.string.fingerprint)edit.setId(R.id.gateway_pin);
        if(hint==R.string.username)edit.setId(R.id.gateway_username);
        if(hint==R.string.password)edit.setId(R.id.gateway_password);
        if(hint==R.string.number)edit.setId(R.id.dial_number);
        if(hint==R.string.sms_body)edit.setId(R.id.message_body);
        layout.addView(edit,new LinearLayout.LayoutParams(-1,-2));
        LinearLayout.LayoutParams params=new LinearLayout.LayoutParams(-1,-2);
        params.bottomMargin=dp(8);
        parent.addView(layout,params);
        return edit;
    }

    private void copyToClipboard(String labelText,String value){
        ClipboardManager cm=getSystemService(ClipboardManager.class);
        if(cm!=null){cm.setPrimaryClip(ClipData.newPlainText(labelText,value));Toast.makeText(this,R.string.copied_toast,Toast.LENGTH_SHORT).show();}
    }

    private void error(String message){new AlertDialog.Builder(this).setMessage(message==null?getString(R.string.not_available):message).setPositiveButton(android.R.string.ok,null).show();}
    private void confirm(String message,Runnable action){new AlertDialog.Builder(this).setMessage(message).setPositiveButton(R.string.confirm,(d,w)->{try{action.run();}catch(Exception e){error(e.getMessage());}}).setNegativeButton(R.string.cancel,null).show();}
    private void startAvailability(){if(savedConfig.optString("token").isEmpty()){tab=0;render();return;}startForegroundService(new Intent(this,AgentService.class).setAction(AgentService.START));}

    private void render(){
        if(content==null)return;
        captureDraft();captureLoginDraft();dismissLineSheet();
        content.removeAllViews();primaryBar.removeAllViews();primaryBar.setVisibility(View.GONE);
        callSurfaceKey="";callBox.removeAllViews();callAudioDetails=null;
        messageList=null;messageOperations=null;messageOperationView="";
        readerSummary=null;readerItems=null;usbPermissions=null;usbPermissionState="";readerItemsState="";sharingButton=null;
        capability=null;directoryStatus=null;
        homeConnection=homeAvailability=homeReaders=homeLines=homeActivity=null;
        homeEvents=null;homeReaderDetailsBox=null;homeReaderToggleBtn=null;homeEventsRevision=-1;
        number=message=null;lineChoice=null;routeChoice=null;
        server=pin=username=password=null;rememberLogin=null;draftStatus=null;
        homeDirectoryNotice=homeUsbState=readerUsbState=null;homeAvailable=null;
        inboxStatus=null;inboxItems=null;inboxSearch=null;inboxVersion++;inboxLoading=false;inboxSnapshotKey="";
        recentCallsBox=null;recentCallsStatus=null;recentCallsVersion++;recentCallsLoaded=false;
        if(renderedTab!=tab){renderedTab=tab;contentScroll.scrollTo(0,0);}
        int[] titles={R.string.home,R.string.calls,R.string.messages,R.string.readers,R.string.settings};
        int[] tabs={R.id.tab_home,R.id.tab_calls,R.id.tab_messages,R.id.tab_readers,R.id.tab_settings};
        pageTitle.setText("MDD · "+getString(titles[tab]));
        pageTitle.setContentDescription("page:"+new String[]{"home","calls","messages","readers","settings"}[tab]);
        navigation.getMenu().findItem(tabs[tab]).setChecked(true);

        if(!storageLoaded||resettingStorage){
            LinearLayout waitCard=UiKit.surfaceCard(this);
            label(waitCard,getString(R.string.reading_settings));
            content.addView(waitCard);return;
        }
        if(!storageError.isEmpty()){
            LinearLayout errCard=UiKit.card(this,UiKit.BG_ERROR,UiKit.STROKE_ERROR,16,14,10);
            TextView errText=text(storageError,14.5f);errText.setTextColor(UiLabels.ERROR);errCard.addView(errText);
            button(errCard,getString(R.string.storage_retry),this::reloadStorage);
            button(errCard,getString(R.string.storage_reset),this::requestStorageReset).setId(R.id.storage_reset);
            if(service!=null&&service.call!=null)button(errCard,getString(R.string.end_known_call),service::hangup);
            content.addView(errCard);return;
        }
        JSONObject config=savedConfig;
        if(config.optString("token").isEmpty()&&tab==0){setup(config);updateState();return;}
        if(config.optString("token").isEmpty()){
            LinearLayout signInBanner=UiKit.card(this,UiKit.BG_WARNING,UiKit.STROKE_WARNING,14,12,10);
            TextView bTitle=text(getString(R.string.unauthenticated_banner_title),14.5f);
            bTitle.setTypeface(null,Typeface.BOLD);bTitle.setTextColor(UiLabels.WARNING);signInBanner.addView(bTitle);
            TextView bBody=text(getString(R.string.unauthenticated_banner_body),12.5f);
            bBody.setTextColor(UiKit.TEXT_SECONDARY);signInBanner.addView(bBody);
            MaterialButton goConnect=tonalCommand(getString(R.string.connect),0);
            goConnect.setOnClickListener(v->{tab=0;render();});
            LinearLayout.LayoutParams btnLp=new LinearLayout.LayoutParams(-1,-2);btnLp.topMargin=dp(8);
            signInBanner.addView(goConnect,btnLp);
            content.addView(signInBanner);
        }
        switch(tab){case 1:callPage();break;case 2:messagePage();break;case 3:readerPage();break;case 4:settingsPage(config);break;default:homePage(config);}
        updateState();
    }

    private void setup(JSONObject config){
        if(loginProfile==null||loginProfile.storageEpoch!=savedStorageEpoch)loginProfile=LoginProfile.read(config,savedStorageEpoch);

        LinearLayout hero=UiKit.card(this,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,16,14,10);
        TextView hTitle=text(getString(R.string.onboarding_hero_title),17f);
        hTitle.setTypeface(null,Typeface.BOLD);hTitle.setTextColor(0xff084c47);hero.addView(hTitle);
        TextView hSub=text(getString(R.string.onboarding_hero_subtitle),13f);
        hSub.setTextColor(0xff23534f);hero.addView(hSub);
        if(!loginProfile.agentID.isEmpty()&&!loginProfile.enrollmentOrigin.isEmpty()){
            TextView badge=text(getString(R.string.enrollment_imported_banner,loginProfile.enrollmentOrigin,loginProfile.agentID),12f);
            badge.setTypeface(null,Typeface.BOLD);badge.setTextColor(UiLabels.OK);
            badge.setBackground(UiKit.rounded(this,0xffffffff,UiKit.STROKE_TONAL_TEAL,10,1));
            badge.setPadding(dp(10),dp(6),dp(10),dp(6));
            LinearLayout.LayoutParams blp=new LinearLayout.LayoutParams(-1,-2);blp.topMargin=dp(8);
            hero.addView(badge,blp);
        }else if(!loginProfile.address.trim().isEmpty()&&!loginProfile.manualPin.trim().isEmpty()){
            TextView badge=text(getString(R.string.enrollment_server_imported_banner,loginProfile.address.trim()),12f);
            badge.setTypeface(null,Typeface.BOLD);badge.setTextColor(UiLabels.OK);
            badge.setBackground(UiKit.rounded(this,0xffffffff,UiKit.STROKE_TONAL_TEAL,10,1));
            badge.setPadding(dp(10),dp(6),dp(10),dp(6));
            LinearLayout.LayoutParams blp=new LinearLayout.LayoutParams(-1,-2);blp.topMargin=dp(8);
            hero.addView(badge,blp);
        }
        content.addView(hero);

        LinearLayout quickCard=UiKit.surfaceCard(this);
        TextView qTitle=text(getString(R.string.onboarding_quick_import_section),13.5f);
        qTitle.setTypeface(null,Typeface.BOLD);qTitle.setTextColor(UiKit.TEXT_SECONDARY);quickCard.addView(qTitle);
        LinearLayout quickRow=UiKit.horizontalRow(this,6,0);
        MaterialButton pastePkg=tonalCommand(getString(R.string.import_enrollment_package),R.drawable.ic_mdd_paste);
        pastePkg.setOnClickListener(v->openEnrollmentImportDialog());
        UiKit.addWeighted(quickRow,pastePkg,0);
        MaterialButton scanQr=command(getString(R.string.scan));
        scanQr.setIconResource(R.drawable.ic_mdd_qr);scanQr.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
        scanQr.setOnClickListener(v->new IntentIntegrator(this).setDesiredBarcodeFormats(IntentIntegrator.QR_CODE).setBeepEnabled(false).setPrompt(getString(R.string.setup_title)).initiateScan());
        UiKit.addWeighted(quickRow,scanQr,8);
        quickCard.addView(quickRow);
        content.addView(quickCard);

        LinearLayout formCard=UiKit.surfaceCard(this);
        TextView aTitle=text(getString(R.string.onboarding_account_section),13.5f);
        aTitle.setTypeface(null,Typeface.BOLD);aTitle.setTextColor(UiKit.TEXT_SECONDARY);
        LinearLayout.LayoutParams atLp=new LinearLayout.LayoutParams(-1,-2);atLp.bottomMargin=dp(6);
        formCard.addView(aTitle,atLp);

        server=input(formCard,R.string.server,false);server.setInputType(InputType.TYPE_CLASS_TEXT|InputType.TYPE_TEXT_VARIATION_URI);server.setText(loginProfile.address);
        username=input(formCard,R.string.username,false);username.setText(loginProfile.username);
        password=input(formCard,R.string.password,true);password.setSaveEnabled(false);password.setSaveFromParentEnabled(false);password.setText(loginProfile.password);
        View passwordBox=formCard.getChildAt(formCard.getChildCount()-1);
        ((TextInputLayout)passwordBox).setEndIconMode(TextInputLayout.END_ICON_PASSWORD_TOGGLE);

        rememberLogin=new com.google.android.material.checkbox.MaterialCheckBox(this);
        rememberLogin.setId(R.id.login_remember);rememberLogin.setText(R.string.remember_login);
        rememberLogin.setChecked(loginProfile.remember);formCard.addView(rememberLogin);

        draftStatus=text("",12f);draftStatus.setId(R.id.login_saved);formCard.addView(draftStatus);

        LinearLayout advRow=UiKit.horizontalRow(this,4,0);
        Button certificate=button(advRow,getString(R.string.certificate_options),()->{captureLoginDraft();certificateExpanded=!certificateExpanded;render();});
        certificate.setId(R.id.certificate_options);
        button(advRow,getString(R.string.help),()->error(getString(R.string.help_text)));
        formCard.addView(advRow);

        pin=input(formCard,R.string.fingerprint,false);pin.setText(loginProfile.manualPin);
        View pinBox=formCard.getChildAt(formCard.getChildCount()-1);
        pinBox.setVisibility(certificateExpanded||!loginProfile.manualPin.isEmpty()?View.VISIBLE:View.GONE);
        LinearLayout.LayoutParams pinLp=(LinearLayout.LayoutParams)pinBox.getLayoutParams();pinLp.topMargin=dp(8);

        content.addView(formCard);

        watchLogin(server,true);watchLogin(username,true);watchLogin(password,false);watchLogin(pin,false);
        rememberLogin.setOnCheckedChangeListener((button,checked)->{captureLoginDraft();loginVersion++;draftStatus.setText("");draftStatus.setTextColor(UiLabels.NEUTRAL);persistLoginDraft();});
        Button connect=button(R.string.connect,this::login);connect.setId(R.id.connect_gateway);setLoginBusy(loginBusy);
    }

    private void openEnrollmentImportDialog(){
        LinearLayout box=new LinearLayout(this);box.setOrientation(LinearLayout.VERTICAL);box.setPadding(dp(18),dp(10),dp(18),dp(4));
        TextView hint=text(getString(R.string.import_dialog_hint),13f);hint.setTextColor(UiKit.TEXT_SECONDARY);box.addView(hint);
        EditText v=new EditText(this);
        v.setHint("{\"kind\":\"mdd-agent-connection\",\"version\":1,…}");
        v.setMinLines(4);v.setMaxLines(8);v.setGravity(Gravity.TOP|Gravity.START);
        v.setTextSize(13f);v.setTypeface(Typeface.MONOSPACE);
        v.setBackground(UiKit.rounded(this,UiKit.BG_PAGE,UiKit.STROKE_CARD,10,1));
        v.setPadding(dp(10),dp(10),dp(10),dp(10));
        LinearLayout.LayoutParams vLp=new LinearLayout.LayoutParams(-1,-2);vLp.topMargin=dp(8);
        box.addView(v,vLp);

        MaterialButton clipBtn=tonalCommand(getString(R.string.paste_from_clipboard),R.drawable.ic_mdd_paste);
        clipBtn.setOnClickListener(btn->{
            ClipboardManager cm=getSystemService(ClipboardManager.class);
            ClipData clip=cm==null?null:cm.getPrimaryClip();
            CharSequence item=clip!=null&&clip.getItemCount()>0?clip.getItemAt(0).coerceToText(this):"";
            if(item==null||item.toString().trim().isEmpty()){Toast.makeText(this,R.string.clipboard_empty,Toast.LENGTH_SHORT).show();return;}
            v.setText(item.toString().trim());v.setSelection(v.getText().length());
        });
        LinearLayout.LayoutParams cLp=new LinearLayout.LayoutParams(-1,-2);cLp.topMargin=dp(8);
        box.addView(clipBtn,cLp);

        new AlertDialog.Builder(this)
            .setTitle(R.string.import_enrollment_package)
            .setView(box)
            .setPositiveButton(R.string.confirm,(d,w)->importSetup(v.getText().toString()))
            .setNegativeButton(R.string.cancel,null)
            .show();
    }

    private void captureLoginDraft(){if(loginProfile==null||loginProfile.storageEpoch!=ConfigStore.currentEpoch()||server==null)return;loginProfile.address=server.getText().toString();loginProfile.username=username.getText().toString();loginProfile.password=password.getText().toString();loginProfile.manualPin=pin.getText().toString();loginProfile.remember=rememberLogin.isChecked();}
    private void watchLogin(EditText field,boolean identity){field.addTextChangedListener(new android.text.TextWatcher(){public void beforeTextChanged(CharSequence s,int start,int count,int after){}public void onTextChanged(CharSequence s,int start,int before,int count){if(identity){password.setText("");if(field==server){pin.setText("");loginProfile.enrollmentOrigin=loginProfile.agentID=loginProfile.agentToken="";}}captureLoginDraft();loginVersion++;draftStatus.setText("");draftStatus.setTextColor(UiLabels.NEUTRAL);draftHandler.removeCallbacks(saveDraft);draftHandler.postDelayed(saveDraft,350);}public void afterTextChanged(android.text.Editable value){}});}
    private void persistLoginDraft(){persistLoginDraft(null);}
    private void persistLoginDraft(Runnable success){
        draftHandler.removeCallbacks(saveDraft);
        if(resettingStorage||loginProfile==null||loginProfile.storageEpoch!=ConfigStore.currentEpoch()||!storageError.isEmpty())return;
        final JSONObject draft=loginProfile.persisted();final long version=loginVersion,epoch=loginProfile.storageEpoch;
        ConfigStore.intent(()->{
            try{
                new ConfigStore(this).update(current->{if(epoch!=ConfigStore.currentEpoch())throw new IllegalStateException("Login draft owner changed");current.put("login_profile",draft);});
                runOnUiThread(()->{
                    if(isDestroyed()||version!=loginVersion||epoch!=ConfigStore.currentEpoch())return;
                    if(draftStatus!=null){
                        boolean remembered=draft.optBoolean("remember");
                        draftStatus.setText(remembered?R.string.login_saved:R.string.password_not_saved);
                        draftStatus.setTextColor(remembered?UiLabels.OK:UiLabels.NEUTRAL);
                    }
                    if(success!=null)success.run();
                });
            }catch(Exception failure){
                runOnUiThread(()->{
                    if(isDestroyed()||version!=loginVersion||epoch!=ConfigStore.currentEpoch())return;
                    if(draftStatus!=null){draftStatus.setText(R.string.login_save_failed);draftStatus.setTextColor(UiLabels.ERROR);}
                    else error(getString(R.string.login_save_failed));
                });
            }
        });
    }
    private void setLoginBusy(boolean busy){loginBusy=busy;for(EditText field:new EditText[]{server,username,password,pin})if(field!=null)field.setEnabled(!busy);if(rememberLogin!=null)rememberLogin.setEnabled(!busy);Button connect=findViewById(R.id.connect_gateway);if(connect!=null){connect.setEnabled(!busy);connect.setText(busy?R.string.connecting:R.string.connect);}}
    private boolean currentLogin(long version){return !isDestroyed()&&!isFinishing()&&loginBusy&&loginVersion==version&&loginProfile!=null&&loginProfile.storageEpoch==ConfigStore.currentEpoch();}
    private void cancelLogin(){loginVersion++;setLoginBusy(false);GatewayApi request=loginRequest;loginRequest=null;if(request!=null)request.close();}
    private void loginFailed(long version,Exception failure){runOnUiThread(()->{if(!currentLogin(version))return;setLoginBusy(false);error(getString(R.string.login_failed)+" "+RemoteCall.safe(failure));});}

    private void login(){
        if(loginProfile==null||loginProfile.storageEpoch!=ConfigStore.currentEpoch()){reloadStorage();return;}
        captureLoginDraft();final Endpoint endpoint;try{endpoint=loginProfile.endpoint();}catch(Exception failure){error(failure.getMessage());return;}
        final String user=loginProfile.username.trim(),pass=loginProfile.password;if(user.isEmpty()||pass.isEmpty()){error(getString(R.string.login_credentials_required));return;}
        final long version=++loginVersion,epoch=loginProfile.storageEpoch;final JSONObject draft=loginProfile.persisted();setLoginBusy(true);
        ConfigStore.intent(()->{try{JSONObject current=new ConfigStore(this).update(state->{if(epoch!=ConfigStore.currentEpoch()||!currentLogin(version))throw new IllegalStateException("Login draft owner changed");state.put("login_profile",draft);});String previous=LoginProfile.pin(current,endpoint.origin);
            io.execute(()->{try{CertificateProbe.Presented presented=CertificateProbe.inspect(endpoint);runOnUiThread(()->{
                if(!currentLogin(version))return;
                if(!endpoint.fingerprint.isEmpty()&&!endpoint.fingerprint.equals(presented.fingerprint)){setLoginBusy(false);error(getString(R.string.certificate_pin_mismatch));return;}
                if(presented.fingerprint.equals(previous)||previous.isEmpty()&&!endpoint.fingerprint.isEmpty()){authenticate(version,endpoint,user,pass,previous,presented);return;}
                String details=endpoint.origin+"\n\n"+(previous.isEmpty()?getString(R.string.certificate_first_warning):getString(R.string.certificate_changed_warning)+"\n\n"+getString(R.string.certificate_previous)+"\n"+previous)+"\n\nSHA-256\n"+presented.fingerprint+"\n\n"+presented.subject+"\n"+java.text.DateFormat.getDateInstance().format(new Date(presented.notAfter));
                AlertDialog dialog=new AlertDialog.Builder(this).setTitle(previous.isEmpty()?R.string.certificate_first:R.string.certificate_changed).setMessage(details).setNegativeButton(R.string.cancel,(d,w)->{loginVersion++;setLoginBusy(false);}).setPositiveButton(R.string.certificate_trust,(d,w)->{if(currentLogin(version))authenticate(version,endpoint,user,pass,previous,presented);}).create();dialog.setOnCancelListener(d->{loginVersion++;setLoginBusy(false);});dialog.show();
            });}catch(Exception failure){loginFailed(version,failure);}});
        }catch(Exception failure){loginFailed(version,failure);}});
    }

    private void authenticate(long version,Endpoint original,String user,String pass,String previous,CertificateProbe.Presented certificate){
        if(!currentLogin(version))return;
        final String enrollmentOrigin=loginProfile.enrollmentOrigin,enrolledID=loginProfile.agentID,enrolledToken=loginProfile.agentToken;
        ConfigStore.intent(()->{try{
            if(!currentLogin(version))return;new ConfigStore(this).update(current->{if(!currentLogin(version))throw new IllegalStateException("Login target changed");LoginProfile.acceptPin(current,original.origin,previous,certificate.fingerprint);});
            io.execute(()->{GatewayApi candidate=null;try{
                if(!currentLogin(version))return;Endpoint endpoint=new Endpoint(original.origin,certificate.fingerprint);candidate=new GatewayApi(endpoint,"","");loginRequest=candidate;if(!currentLogin(version))return;candidate.login(user,pass);if(!currentLogin(version))return;
                final String token=candidate.token,csrf=candidate.csrf,scope=candidate.authenticatedScope(),accountName=candidate.authenticatedName();
                ConfigStore.intent(()->{try{if(!currentLogin(version))return;JSONObject cfg=new ConfigStore(this).update(current->{
                    if(!currentLogin(version))throw new IllegalStateException("Login target changed");
                    String prior=current.optString("server");if(!prior.isEmpty())prior=new Endpoint(prior,"").origin;
                    if(!prior.equals(endpoint.origin)){current.remove("agent_token");current.remove("agent_id");current.remove("share");}
                    if(enrollmentOrigin.equals(endpoint.origin)&&!enrolledID.isEmpty()&&!enrolledToken.isEmpty())current.put("agent_id",enrolledID).put("agent_token",enrolledToken);
                    MessageJournal.adoptConfirmedTrustChange(current,endpoint.origin,endpoint.fingerprint,accountName);
                    current.put("server",endpoint.origin).put("pin",endpoint.fingerprint).put("username",user).put("token",token).put("csrf",csrf).put("account_scope",scope).put("account_user",accountName);
                });runOnUiThread(()->{if(!currentLogin(version))return;setLoginBusy(false);requestNotification();savedConfig=cfg;startAvailability();render();});}catch(Exception failure){loginFailed(version,failure);}});
            }catch(Exception failure){loginFailed(version,failure);}finally{if(loginRequest==candidate)loginRequest=null;if(candidate!=null)candidate.close();}});
        }catch(Exception failure){loginFailed(version,failure);}});
    }

    private void importSetup(String data){
        try{
            Setup s=new Setup(data);
            confirm(getString(R.string.setup_confirm,s.endpoint.origin,s.endpoint.fingerprint.isEmpty()?getString(R.string.tls_system):s.endpoint.fingerprint),()->{
                captureLoginDraft();loginVersion++;setLoginBusy(false);
                loginProfile.address=s.endpoint.origin;loginProfile.password="";
                loginProfile.manualPin=s.endpoint.fingerprint;
                loginProfile.enrollmentOrigin=s.agentID.isEmpty()?"":s.endpoint.origin;
                loginProfile.agentID=s.agentID;loginProfile.agentToken=s.agentToken;
                server=pin=username=password=null;persistLoginDraft();render();
            });
        }catch(Exception e){error(e.getMessage());}
    }

    @Override protected void onActivityResult(int code,int result,Intent data){
        IntentResult scan=IntentIntegrator.parseActivityResult(code,result,data);
        if(scan!=null){if(scan.getContents()!=null)importSetup(scan.getContents());}
        else super.onActivityResult(code,result,data);
    }
    private void requestNotification(){if(Build.VERSION.SDK_INT>=33&&checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS)!=PackageManager.PERMISSION_GRANTED)requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS},21);}

    private void homePage(JSONObject c){
        LinearLayout hero=UiKit.card(this,UiKit.BG_CARD,UiKit.STROKE_TONAL_TEAL,16,14,10);
        LinearLayout heroTop=UiKit.horizontalRow(this,0,2);
        LinearLayout heroTitles=new LinearLayout(this);heroTitles.setOrientation(LinearLayout.VERTICAL);
        homeConnection=text("",18f);homeConnection.setId(R.id.home_connection_state);
        homeConnection.setTypeface(null,Typeface.BOLD);heroTitles.addView(homeConnection);
        TextView address=text(c.optString("server")+" · "+getString(c.optString("pin").isEmpty()?R.string.tls_system:R.string.tls_pinned),12f);
        address.setTextColor(UiKit.TEXT_SECONDARY);heroTitles.addView(address);
        heroTop.addView(heroTitles,new LinearLayout.LayoutParams(0,-2,1));
        ImageButton quickRefresh=tool(R.drawable.ic_mdd_refresh,getString(R.string.home_reconnect_refresh),()->{
            if(service==null)return;
            if(!service.available()){requestNotification();startAvailability();}
            else{service.refreshLineNumbers(true);service.syncMessages();updateHomePage();}
        });
        heroTop.addView(quickRefresh,new LinearLayout.LayoutParams(dp(42),dp(42)));
        hero.addView(heroTop);

        View heroDiv=new View(this);heroDiv.setBackgroundColor(0xffe6eef1);
        LinearLayout.LayoutParams divLp=new LinearLayout.LayoutParams(-1,Math.max(1,dp(1)));divLp.setMargins(0,dp(8),0,dp(6));
        hero.addView(heroDiv,divLp);

        homeAvailable=new com.google.android.material.materialswitch.MaterialSwitch(this);
        homeAvailable.setId(R.id.home_availability_toggle);
        homeAvailable.setText(R.string.stay_connected);homeAvailable.setTextSize(14f);homeAvailable.setMinHeight(dp(44));
        hero.addView(homeAvailable,new LinearLayout.LayoutParams(-1,-2));
        homeAvailable.setOnCheckedChangeListener((v,checked)->{if(updatingAvailability||service==null)return;if(checked){requestNotification();startAvailability();}else service.pause();updateHomePage();});
        homeAvailability=text("",12f);homeAvailability.setId(R.id.home_availability_state);hero.addView(homeAvailability);
        content.addView(hero);

        LinearLayout commCard=UiKit.surfaceCard(this);
        TextView commTitle=cardSectionTitle(R.string.home_communications);commCard.addView(commTitle);
        homeLines=text("",14.5f);homeLines.setId(R.id.home_line_state);homeLines.setTypeface(null,Typeface.BOLD);
        commCard.addView(homeLines);

        homeDirectoryNotice=text("",12.5f);homeDirectoryNotice.setId(R.id.home_directory_notice);
        homeDirectoryNotice.setTextColor(UiLabels.WARNING);
        homeDirectoryNotice.setBackground(UiKit.rounded(this,UiKit.BG_WARNING,UiKit.STROKE_WARNING,10,1));
        homeDirectoryNotice.setPadding(dp(10),dp(6),dp(10),dp(6));
        homeDirectoryNotice.setVisibility(View.GONE);
        LinearLayout.LayoutParams warnLp=new LinearLayout.LayoutParams(-1,-2);warnLp.topMargin=dp(6);
        commCard.addView(homeDirectoryNotice,warnLp);

        LinearLayout lineActions=UiKit.horizontalRow(this,8,6);
        MaterialButton calls=tonalCommand(getString(R.string.calls),R.drawable.ic_mdd_call);
        calls.setId(R.id.home_open_calls);calls.setOnClickListener(v->openTab(1));
        UiKit.addWeighted(lineActions,calls,0);
        MaterialButton messages=tonalCommand(getString(R.string.messages),R.drawable.ic_mdd_message);
        messages.setId(R.id.home_open_messages);messages.setOnClickListener(v->openTab(2));
        UiKit.addWeighted(lineActions,messages,8);
        commCard.addView(lineActions);

        homeActivity=text("",12f);homeActivity.setId(R.id.home_activity_state);commCard.addView(homeActivity);
        content.addView(commCard);

        LinearLayout readerCard=UiKit.card(this,UiKit.BG_TONAL_SLATE,UiKit.STROKE_TONAL_SLATE,14,12,10);
        LinearLayout readerHeader=UiKit.horizontalRow(this,0,2);
        TextView rTitle=cardSectionTitle(R.string.home_readers_optional);
        readerHeader.addView(rTitle,new LinearLayout.LayoutParams(0,-2,1));
        homeReaderToggleBtn=UiKit.chip(this,0,getString(R.string.toggle_details),UiKit.TEXT_SECONDARY,0xffffffff,UiKit.STROKE_CARD,()->{
            readerDetailsExpanded=!readerDetailsExpanded;
            syncReaderCollapse();
        });
        readerHeader.addView(homeReaderToggleBtn);
        readerCard.addView(readerHeader);

        homeReaders=text("",13f);homeReaders.setId(R.id.home_reader_state);readerCard.addView(homeReaders);
        TextView optNote=text(getString(R.string.optional_reader_note),11.5f);optNote.setTextColor(UiKit.TEXT_SECONDARY);
        readerCard.addView(optNote);

        homeReaderDetailsBox=new LinearLayout(this);homeReaderDetailsBox.setOrientation(LinearLayout.VERTICAL);
        homeUsbState=text("",12.5f);homeUsbState.setId(R.id.home_usb_state);homeReaderDetailsBox.addView(homeUsbState);
        MaterialButton readers=(MaterialButton)button(homeReaderDetailsBox,getString(R.string.readers),()->openTab(3));
        readers.setId(R.id.home_open_readers);readers.setIconResource(R.drawable.ic_mdd_sim_card);
        readerCard.addView(homeReaderDetailsBox);
        content.addView(readerCard);

        LinearLayout eventsCard=UiKit.surfaceCard(this);
        eventsCard.addView(cardSectionTitle(R.string.home_recent_events_section));
        homeEvents=new LinearLayout(this);homeEvents.setId(R.id.home_recent_events);homeEvents.setOrientation(LinearLayout.VERTICAL);
        eventsCard.addView(homeEvents);
        LinearLayout tools=UiKit.horizontalRow(this,8,0);
        button(tools,getString(R.string.diagnostics),this::diagnostics).setId(R.id.home_diagnostics);
        MaterialButton settings=(MaterialButton)button(tools,getString(R.string.settings),()->openTab(4));
        settings.setId(R.id.home_settings);settings.setIconResource(R.drawable.ic_mdd_settings);
        eventsCard.addView(tools);
        content.addView(eventsCard);
        updateHomePage();
    }

    private void syncReaderCollapse(){
        if(homeReaderDetailsBox==null||homeReaderToggleBtn==null)return;
        homeReaderDetailsBox.setVisibility(readerDetailsExpanded?View.VISIBLE:View.GONE);
        homeReaderToggleBtn.setText(readerDetailsExpanded?R.string.hide_details:R.string.toggle_details);
    }

    private TextView cardSectionTitle(int titleRes){
        TextView label=text(getString(titleRes),13.5f);
        label.setTypeface(null,Typeface.BOLD);label.setTextColor(0xff2c4959);
        label.setPadding(0,0,0,dp(4));return label;
    }

    private void openTab(int target){int[] ids={R.id.tab_home,R.id.tab_calls,R.id.tab_messages,R.id.tab_readers,R.id.tab_settings};if(target>=0&&target<ids.length&&navigation!=null)navigation.setSelectedItemId(ids[target]);}

    private void updateHomePage(){
        if(homeConnection==null)return;
        updateUsbReaderStatus(homeUsbState);
        if(homeAvailable!=null){updatingAvailability=true;homeAvailable.setChecked(service!=null&&service.available());homeAvailable.setEnabled(service!=null&&!service.intentSaving());updatingAvailability=false;}
        if(service==null){
            homeConnection.setText(R.string.local_service_connecting);homeConnection.setTextColor(UiLabels.NEUTRAL);
            for(TextView view:new TextView[]{homeAvailability,homeReaders,homeLines,homeActivity}){view.setText(R.string.not_available);view.setTextColor(UiLabels.NEUTRAL);}
            homeDirectoryNotice.setText("");homeDirectoryNotice.setTextColor(UiLabels.WARNING);homeDirectoryNotice.setVisibility(View.GONE);
            syncReaderCollapse();updateHomeEvents();return;
        }
        homeConnection.setText(service.connection.render(this));
        homeConnection.setTextColor(UiLabels.statusColor(service.connection));
        homeAvailability.setText(getString(R.string.home_availability_status,getString(service.available()?R.string.availability_on:R.string.paused)));
        homeAvailability.setTextColor(service.available()?UiLabels.OK:UiLabels.NEUTRAL);
        int attached=attachedCcidReaders().size(),pending=pendingReaderCount();
        if(attached>0||service.sharing())readerDetailsExpanded=true;
        syncReaderCollapse();
        String readerState=!service.available()?(service.sharing()?getString(R.string.sharing_paused):getString(R.string.sharing_off)):
            service.sharing()?(service.readerLinkOnline?service.readerStatus.render(this):service.readerConnection.render(this)):getString(R.string.sharing_off);
        homeReaders.setText(attached==0&&!service.sharing()?getString(R.string.no_local_reader_needed):getString(R.string.home_reader_status,readerState,attached,pending));
        homeReaders.setTextColor(attached==0&&!service.sharing()?UiLabels.NEUTRAL:service.sharing()&&!service.readerLinkOnline?UiLabels.statusColor(service.readerConnection):pending>0?UiLabels.WARNING:UiLabels.statusColor(service.readerStatus));
        JSONArray lines=Json.array(service.snapshot,"lines");int calls=0,sms=0;
        for(int i=0;i<lines.length();i++){JSONObject line=lines.optJSONObject(i);if(line==null)continue;
            if(UiLabels.routeState(line,"vowifi",false,service.online())==R.string.route_ready||UiLabels.routeState(line,"cellular",false,service.online())==R.string.route_ready)calls++;
            if(UiLabels.routeState(line,"vowifi",true,service.online())==R.string.route_ready||UiLabels.routeState(line,"cellular",true,service.online())==R.string.route_ready)sms++;
        }
        homeLines.setText(getString(R.string.home_ready_lines,calls,sms,lines.length()));
        homeLines.setTextColor(!service.online()||calls+sms==0?UiLabels.WARNING:UiLabels.OK);
        String directoryNote="";
        if(!service.online())directoryNote=getString(service.connection.resource==R.string.link_upgrade?R.string.core_mobile_endpoint_required:R.string.directory_offline);
        else if(lines.length()==0)directoryNote=getString(R.string.directory_empty);
        if(service.snapshot.optBoolean("incomplete"))directoryNote+=(directoryNote.isEmpty()?"":"\n")+getString(R.string.status_partial);
        homeDirectoryNotice.setText(directoryNote);homeDirectoryNotice.setTextColor(UiLabels.WARNING);
        homeDirectoryNotice.setVisibility(directoryNote.isEmpty()?View.GONE:View.VISIBLE);
        JSONObject privateState=service.config();JSONArray operations=Json.array(privateState,"message_operations");int unresolved=0;
        for(int i=0;i<operations.length();i++){JSONObject row=operations.optJSONObject(i);if(row!=null&&!MessageJournal.resolved(row))unresolved++;}
        String call=service.call==null?getString(R.string.call_recovery_none):service.call.state.render(this);
        homeActivity.setText(getString(R.string.home_recovery_status,unresolved,call));
        homeActivity.setTextColor(unresolved>0?UiLabels.WARNING:service.call==null?UiLabels.NEUTRAL:UiLabels.statusColor(service.call.state));
        renderReaderBadge(pending);
        updateHomeEvents();
    }

    private void updateHomeEvents(){
        if(homeEvents==null)return;
        long revision=service==null?0:service.activityLog.revision();if(revision==homeEventsRevision)return;homeEventsRevision=revision;homeEvents.removeAllViews();
        List<AgentActivityLog.Entry> events=service==null?Collections.emptyList():service.activityLog.recent();
        if(events.isEmpty()){TextView empty=text(getString(R.string.home_recent_events_empty),12.5f);empty.setTextColor(UiKit.TEXT_SECONDARY);homeEvents.addView(empty);return;}
        java.text.DateFormat time=android.text.format.DateFormat.getTimeFormat(this);
        for(AgentActivityLog.Entry event:events.subList(0,Math.min(3,events.size()))){
            LinearLayout row=new LinearLayout(this);row.setGravity(Gravity.TOP);row.setPadding(0,dp(2),0,dp(2));
            TextView at=text(time.format(new java.util.Date(event.timestamp)),12f);at.setTextColor(0xff667a80);
            row.addView(at,new LinearLayout.LayoutParams(dp(68),-2));
            TextView detail=text(getString(event.message),12.5f);detail.setTextColor(UiLabels.statusColor(UiText.of(event.message)));
            row.addView(detail,new LinearLayout.LayoutParams(0,-2,1));homeEvents.addView(row);
        }
    }

    private ArrayList<UsbDevice> attachedCcidReaders(){
        UsbManager manager=getSystemService(UsbManager.class);ArrayList<UsbDevice> result=new ArrayList<>();if(manager==null)return result;
        for(UsbDevice device:manager.getDeviceList().values()){boolean ccid=false;for(int i=0;i<device.getInterfaceCount();i++)ccid|=device.getInterface(i).getInterfaceClass()==11;if(ccid)result.add(device);}
        result.sort(Comparator.comparingInt(UsbDevice::getDeviceId));return result;
    }
    private static String usbReaderName(UsbDevice device){return "USB-"+device.getVendorId()+"-"+device.getProductId()+"-"+device.getDeviceId()+"-slot0";}
    private int pendingReaderCount(){
        UsbManager manager=getSystemService(UsbManager.class);if(manager==null)return 0;ArrayList<String> attached=new ArrayList<>(),permitted=new ArrayList<>(),scanned=new ArrayList<>();
        for(UsbDevice device:attachedCcidReaders()){String name=usbReaderName(device);attached.add(name);if(manager.hasPermission(device))permitted.add(name);}
        if(service!=null){JSONArray rows=Json.array(service.readers(),"readers");for(int i=0;i<rows.length();i++){JSONObject row=rows.optJSONObject(i);if(row!=null)scanned.add(row.optString("reader_name"));}}
        return ReaderAttention.pending(attached,permitted,scanned,service!=null&&service.sharing(),service!=null&&service.readerLinkOnline);
    }
    private void updateReaderBadge(){renderReaderBadge(pendingReaderCount());}
    void renderReaderBadge(int pending){
        if(navigation==null)return;android.view.MenuItem item=navigation.getMenu().findItem(R.id.tab_readers);
        if(pending<=0){if(navigation.getBadge(R.id.tab_readers)!=null)navigation.removeBadge(R.id.tab_readers);item.setContentDescription(getString(R.string.readers));return;}
        BadgeDrawable badge=navigation.getOrCreateBadge(R.id.tab_readers);badge.setBackgroundColor(0xffb3261e);badge.setBadgeTextColor(0xffffffff);badge.setNumber(Math.min(pending,99));badge.setVisible(true);
        item.setContentDescription(getString(R.string.reader_attention_accessibility,pending));
    }

    private String lineLabel(JSONObject line){return UiLabels.line(this,line);}
    private JSONArray lines(){return service==null?new JSONArray():Json.array(service.snapshot,"lines");}

    private void dismissLineSheet(){if(activeLineSheet!=null){activeLineSheet.dismiss();activeLineSheet=null;}}

    private void selectors(){
        if(service!=null)service.refreshLineNumbers(true);
        selectionSnapshot=new JSONArray();
        LinearLayout card=UiKit.surfaceCard(this);
        LinearLayout header=UiKit.horizontalRow(this,0,4);
        TextView hdrTitle=text(getString(R.string.active_line_header)+" · "+getString(R.string.switch_line_hint),12.5f);
        hdrTitle.setTypeface(null,Typeface.BOLD);hdrTitle.setTextColor(UiKit.TEXT_SECONDARY);
        header.addView(hdrTitle,new LinearLayout.LayoutParams(0,-2,1));
        ImageButton dirBtn=tool(R.drawable.ic_mdd_search,getString(R.string.search_lines),this::directoryDialog);
        header.addView(dirBtn,new LinearLayout.LayoutParams(dp(36),dp(36)));
        card.addView(header);

        lineChoice=new UiKit.RichLineSpinner(this);
        lineChoice.setId(R.id.line_selector);
        lineChoice.openSheet=this::openLinePickerBottomSheet;
        renderedLineLabels.clear();
        card.addView(lineChoice,new LinearLayout.LayoutParams(-1,-2));

        routeChoice=new MaterialButtonToggleGroup(this);
        routeChoice.setId(R.id.route_selector);routeChoice.setSingleSelection(true);routeChoice.setSelectionRequired(true);
        for(int i=0;i<2;i++){
            MaterialButton b=command(i==0?"VoWiFi":getString(R.string.cellular));
            b.setId(i==0?R.id.route_vowifi:R.id.route_cellular);b.setCheckable(true);b.setMinHeight(dp(40));b.setMinimumHeight(dp(40));
            b.setBackgroundTintList(new ColorStateList(new int[][]{new int[]{android.R.attr.state_checked},new int[]{}},new int[]{0xffd9eeeb,0xffffffff}));
            b.setTextColor(new ColorStateList(new int[][]{new int[]{android.R.attr.state_checked},new int[]{}},new int[]{0xff084c47,0xff4b5c68}));
            routeChoice.addView(b,new LinearLayout.LayoutParams(0,-2,1));
        }
        routeChoice.check(selectedRoute==1?R.id.route_cellular:R.id.route_vowifi);
        LinearLayout.LayoutParams rtLp=new LinearLayout.LayoutParams(-1,-2);rtLp.topMargin=dp(8);
        card.addView(routeChoice,rtLp);

        capability=text("",12f);capability.setPadding(dp(2),dp(6),dp(2),0);card.addView(capability);
        directoryStatus=text("",12.5f);directoryStatus.setId(R.id.directory_status);
        directoryStatus.setVisibility(View.GONE);card.addView(directoryStatus);
        content.addView(card);

        lineChoice.setOnItemSelectedListener(new AdapterView.OnItemSelectedListener(){
            public void onItemSelected(AdapterView<?> parent,View view,int position,long id){updateCapability();}
            public void onNothingSelected(AdapterView<?> parent){updateCapability();}
        });
        routeChoice.addOnButtonCheckedListener((group,id,checked)->{if(checked){selectedRoute=id==R.id.route_cellular?1:0;updateCapability();}});
        updateSelection();
    }

    private void openLinePickerBottomSheet(){
        dismissLineSheet();
        boolean sms=tab==2,online=service!=null&&service.online();
        if(selectionSnapshot.length()==0){directoryDialog();return;}
        BottomSheetDialog sheet=new BottomSheetDialog(this);
        activeLineSheet=sheet;
        sheet.setOnDismissListener(d->{if(activeLineSheet==sheet)activeLineSheet=null;});

        LinearLayout root=new LinearLayout(this);root.setOrientation(LinearLayout.VERTICAL);
        root.setBackground(UiKit.rounded(this,UiKit.BG_CARD,0,20,0));
        root.setPadding(dp(16),dp(10),dp(16),dp(18));

        View handle=new View(this);handle.setBackground(UiKit.rounded(this,0xffcbd5dc,0,999,0));
        LinearLayout.LayoutParams hLp=new LinearLayout.LayoutParams(dp(36),dp(4));
        hLp.gravity=Gravity.CENTER_HORIZONTAL;hLp.bottomMargin=dp(10);
        root.addView(handle,hLp);

        LinearLayout titleRow=UiKit.horizontalRow(this,0,8);
        TextView sheetTitle=text(getString(sms?R.string.select_sms_line_title:R.string.select_call_line_title),16.5f);
        sheetTitle.setTypeface(null,Typeface.BOLD);
        titleRow.addView(sheetTitle,new LinearLayout.LayoutParams(0,-2,1));
        MaterialButton allDirBtn=UiKit.chip(this,R.drawable.ic_mdd_search,getString(R.string.all_lines),UiLabels.OK,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,()->{sheet.dismiss();directoryDialog();});
        titleRow.addView(allDirBtn);
        root.addView(titleRow);

        EditText filter=new EditText(this);
        filter.setSingleLine(true);filter.setTextSize(14f);filter.setHint(R.string.search_line_hint);
        filter.setBackground(UiKit.rounded(this,UiKit.BG_PAGE,UiKit.STROKE_CARD,12,1));
        filter.setPadding(dp(12),dp(10),dp(12),dp(10));
        LinearLayout.LayoutParams fLp=new LinearLayout.LayoutParams(-1,-2);fLp.bottomMargin=dp(10);
        root.addView(filter,fLp);

        ScrollView listScroll=new ScrollView(this);
        LinearLayout itemsBox=new LinearLayout(this);itemsBox.setOrientation(LinearLayout.VERTICAL);
        listScroll.addView(itemsBox,new ViewGroup.LayoutParams(-1,-2));
        int maxSheetHeight=(int)(getResources().getDisplayMetrics().heightPixels*0.52f);
        root.addView(listScroll,new LinearLayout.LayoutParams(-1,Math.min(dp(360),maxSheetHeight)));

        final int currentPos=lineChoice==null?0:lineChoice.getSelectedItemPosition();
        Runnable populate=()->{
            itemsBox.removeAllViews();
            String q=filter.getText().toString().trim().toLowerCase(Locale.ROOT);
            int shown=0;
            for(int i=0;i<selectionSnapshot.length();i++){
                JSONObject row=selectionSnapshot.optJSONObject(i);if(row==null)continue;
                String haystack=(row.optString("name")+" "+row.optString("id")+" "+row.optString("number")+" "+row.optString("card_id")).toLowerCase(Locale.ROOT);
                if(!q.isEmpty()&&!haystack.contains(q))continue;
                final int targetIndex=i;
                LineStatusView itemView=new LineStatusView(this);
                itemView.bind(row,online,sms);
                itemView.setPickerSelection(i==currentPos);
                itemView.setClickable(true);itemView.setFocusable(true);
                itemView.setOnClickListener(v->{
                    if(lineChoice!=null)lineChoice.setSelection(targetIndex);
                    replyBannerPeer="";
                    updateCapability();
                    sheet.dismiss();
                });
                LinearLayout.LayoutParams rowLp=new LinearLayout.LayoutParams(-1,-2);
                rowLp.bottomMargin=dp(8);
                itemsBox.addView(itemView,rowLp);
                shown++;
            }
            if(shown==0){
                TextView empty=text(getString(R.string.no_lines),13.5f);empty.setTextColor(UiKit.TEXT_SECONDARY);
                itemsBox.addView(empty);
            }
        };
        filter.addTextChangedListener(new android.text.TextWatcher(){
            public void beforeTextChanged(CharSequence s,int start,int count,int after){}
            public void onTextChanged(CharSequence s,int start,int before,int count){populate.run();}
            public void afterTextChanged(android.text.Editable s){}
        });
        populate.run();
        sheet.setContentView(root);
        sheet.show();
    }

    private JSONObject selected(){int index=lineChoice==null?-1:lineChoice.getSelectedItemPosition();JSONObject l=selectionSnapshot.optJSONObject(index);if(l==null||!l.optBoolean("enabled"))throw new IllegalArgumentException(getString(R.string.line_unavailable));selectedLine=l.optString("id");try{return new JSONObject(l.toString());}catch(Exception e){throw new IllegalArgumentException(e);}}
    private String route(){return routeChoice!=null&&routeChoice.getCheckedButtonId()==R.id.route_cellular?"cellular":"vowifi";}

    private void callPage(){
        if(service!=null&&service.call!=null){
            RemoteCall current=service.call;button(R.string.hangup,current::hangup);
            LinearLayout activeCard=UiKit.card(this,UiKit.BG_CARD,UiKit.STROKE_TONAL_TEAL,16,16,10);
            TextView peerNum=text(current.plan.number+" · "+UiLabels.transport(this,current.plan.mode),20f);
            peerNum.setTypeface(null,Typeface.BOLD);activeCard.addView(peerNum);
            TextView identity=text(callLineIdentity(current)+"\n"+current.plan.number+" · "+UiLabels.transport(this,current.plan.mode),13.5f);
            identity.setId(R.id.call_line_identity);identity.setTextColor(UiKit.TEXT_SECONDARY);activeCard.addView(identity);
            callAudioDetails=text("",13f);callAudioDetails.setId(R.id.call_audio_state);activeCard.addView(callAudioDetails);

            if(current.audio!=null&&!current.audio.closed){
                LinearLayout media=UiKit.horizontalRow(this,10,4);
                MaterialButton mute=(MaterialButton)button(media,getString(R.string.mute),()->{if(current.audio!=null&&!current.audio.closed)current.audio.mute();});mute.setId(R.id.call_mute);mute.setCheckable(true);
                MaterialButton speaker=(MaterialButton)button(media,getString(R.string.speaker),()->{if(current.audio!=null&&!current.audio.closed)current.audio.speaker();});speaker.setId(R.id.call_speaker);speaker.setCheckable(true);
                styleAudioToggle(mute,R.drawable.ic_mdd_mic);styleAudioToggle(speaker,R.drawable.ic_mdd_volume_up);
                MaterialButton tones=(MaterialButton)button(media,getString(R.string.call_keypad),()->callKeypad(current));tones.setId(R.id.call_dtmf);styleAudioToggle(tones,R.drawable.ic_mdd_dialpad);tones.setContentDescription(getString(R.string.call_keypad));tones.setTooltipText(getString(R.string.call_keypad));
                activeCard.addView(media);
            }
            content.addView(activeCard);

            LinearLayout checkRow=UiKit.horizontalRow(this,0,8);
            button(checkRow,getString(R.string.check_call),current::reconcile).setId(R.id.call_reconcile);
            button(checkRow,getString(R.string.check_gateway),()->startActivity(new Intent(Intent.ACTION_VIEW,Uri.parse(savedConfig.optString("server")))));
            content.addView(checkRow);
            return;
        }

        selectors();

        LinearLayout dialCard=UiKit.surfaceCard(this);
        LinearLayout entry=new LinearLayout(this);entry.setGravity(Gravity.CENTER_VERTICAL);
        entry.setBackground(UiKit.rounded(this,UiKit.BG_PAGE,UiKit.STROKE_CARD,12,1));
        entry.setPadding(dp(12),dp(2),dp(4),dp(2));
        number=new EditText(this);number.setId(R.id.dial_number);number.setHint(R.string.number);
        number.setSingleLine(true);number.setInputType(InputType.TYPE_CLASS_PHONE);
        number.setImeOptions(android.view.inputmethod.EditorInfo.IME_FLAG_NO_EXTRACT_UI|android.view.inputmethod.EditorInfo.IME_FLAG_NO_FULLSCREEN);
        number.setTextSize(20f);number.setTypeface(null,Typeface.BOLD);number.setBackground(null);
        number.setMinHeight(dp(46));number.setText(draftNumber);
        entry.addView(number,new LinearLayout.LayoutParams(0,-2,1));

        ImageButton jumpSms=tool(R.drawable.ic_mdd_message,getString(R.string.sms_number_action),()->{
            captureDraft();composingMessage=true;tab=2;render();
        });
        entry.addView(jumpSms,new LinearLayout.LayoutParams(dp(40),dp(40)));

        ImageButton erase=tool(R.drawable.ic_mdd_backspace,getString(R.string.erase_digit),()->{int end=number.getSelectionEnd();if(end>0)number.getText().delete(end-1,end);});
        erase.setId(R.id.dial_backspace);
        erase.setOnLongClickListener(v->{number.setText("");return true;});
        entry.addView(erase,new LinearLayout.LayoutParams(dp(42),dp(42)));
        LinearLayout.LayoutParams entryLp=new LinearLayout.LayoutParams(-1,-2);entryLp.bottomMargin=dp(8);
        dialCard.addView(entry,entryLp);

        dialPad(dialCard);
        content.addView(dialCard);

        button(R.string.dial,()->{JSONObject l=selected();String mode=route(),target=number.getText().toString();confirm(getString(R.string.call_confirm)+"\n\n"+lineLabel(l)+" · "+UiLabels.transport(this,mode)+"\n"+target,()->startCall(l,mode,target,null));});

        LinearLayout actions=UiKit.horizontalRow(this,0,8);
        button(actions,getString(R.string.call_history),this::callHistoryDialog);
        button(actions,getString(R.string.all_incoming),this::incomingDialog).setId(R.id.all_incoming);
        button(actions,getString(R.string.device_dial),()->{try{startActivity(new Intent(Intent.ACTION_DIAL,Uri.fromParts("tel",CallPlan.dialTarget(number.getText().toString()),null)));}catch(Exception e){error(getString(R.string.system_dialer_unavailable));}});
        content.addView(actions);

        LinearLayout recentsCard=UiKit.surfaceCard(this);
        LinearLayout recHeader=UiKit.horizontalRow(this,0,4);
        recHeader.addView(cardSectionTitle(R.string.recent_calls_section),new LinearLayout.LayoutParams(0,-2,1));
        MaterialButton viewAll=UiKit.chip(this,0,getString(R.string.view_all_calls),UiLabels.OK,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,this::callHistoryDialog);
        recHeader.addView(viewAll);
        recentsCard.addView(recHeader);
        recentCallsStatus=text("",12.5f);recentCallsStatus.setTextColor(UiKit.TEXT_SECONDARY);recentsCard.addView(recentCallsStatus);
        recentCallsBox=new LinearLayout(this);recentCallsBox.setOrientation(LinearLayout.VERTICAL);recentsCard.addView(recentCallsBox);
        content.addView(recentsCard);
        loadInlineRecentCalls();
    }

    private void loadInlineRecentCalls(){
        if(recentCallsBox==null)return;
        if(service==null||!service.online()){
            recentCallsStatus.setText(R.string.connect_first);
            recentCallsStatus.setVisibility(View.VISIBLE);
            return;
        }
        AgentService owner=service;long epoch=owner.accountEpoch();
        if(recentCallsLoaded&&recentCallsEpoch==epoch)return;
        recentCallsEpoch=epoch;recentCallsLoaded=true;
        final long version=++recentCallsVersion;
        recentCallsStatus.setText(R.string.reading_history);recentCallsStatus.setVisibility(View.VISIBLE);
        owner.callHistory(epoch,page->{
            if(isDestroyed()||recentCallsBox==null||version!=recentCallsVersion||service!=owner||owner.accountEpoch()!=epoch)return;
            recentCallsBox.removeAllViews();
            JSONArray calls=Json.array(page,"calls");
            if(calls.length()==0){
                recentCallsStatus.setText(R.string.no_call_history);
                recentCallsStatus.setVisibility(View.VISIBLE);
                return;
            }
            recentCallsStatus.setVisibility(View.GONE);
            int count=Math.min(6,calls.length());
            for(int i=0;i<count;i++){
                JSONObject call=calls.optJSONObject(i);if(call==null)continue;
                recentCallsBox.addView(buildCallLogItem(call,owner,null));
                if(i+1<count){
                    View div=new View(this);div.setBackgroundColor(0xffe7eef2);
                    recentCallsBox.addView(div,new LinearLayout.LayoutParams(-1,Math.max(1,dp(1))));
                }
            }
        },failure->{
            if(isDestroyed()||recentCallsStatus==null||version!=recentCallsVersion)return;
            recentCallsStatus.setText(failure);recentCallsStatus.setVisibility(View.VISIBLE);
        });
    }

    private View buildCallLogItem(JSONObject call,AgentService owner,AlertDialog parentDialog){
        LinearLayout row=new LinearLayout(this);row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);row.setPadding(dp(4),dp(9),dp(4),dp(9));

        String direction=call.optString("direction"),state=call.optString("status"),peer=call.optString("peer").trim();
        String transport=call.optString("transport"),lineId=call.optString("line_id");
        boolean missed="missed".equals(state)||"failed".equals(state)||"interrupted".equals(state);
        int iconRes=missed?R.drawable.ic_mdd_call_missed:"in".equals(direction)?R.drawable.ic_mdd_call_received:R.drawable.ic_mdd_call_made;
        int toneColor=UiLabels.callColor(state);

        ImageView dirIcon=new ImageView(this);dirIcon.setImageResource(iconRes);
        dirIcon.setPadding(dp(8),dp(8),dp(8),dp(8));
        dirIcon.setBackground(UiKit.rounded(this,(toneColor&0x00ffffff)|0x1a000000,(toneColor&0x00ffffff)|0x38000000,999,1));
        dirIcon.setImageTintList(ColorStateList.valueOf(toneColor));
        LinearLayout.LayoutParams icLp=new LinearLayout.LayoutParams(dp(34),dp(34));icLp.setMarginEnd(dp(10));
        row.addView(dirIcon,icLp);

        LinearLayout mid=new LinearLayout(this);mid.setOrientation(LinearLayout.VERTICAL);
        LinearLayout top=new LinearLayout(this);top.setOrientation(LinearLayout.HORIZONTAL);top.setGravity(Gravity.CENTER_VERTICAL);
        TextView peerView=text(peer.isEmpty()?getString(R.string.number_unavailable):peer,14.5f);
        peerView.setTypeface(null,Typeface.BOLD);peerView.setSingleLine(true);peerView.setEllipsize(TextUtils.TruncateAt.END);
        if(missed)peerView.setTextColor(UiLabels.ERROR);
        top.addView(peerView,new LinearLayout.LayoutParams(0,-2,1));

        String at=call.optString("started_at");
        try{at=android.text.format.DateUtils.formatDateTime(this,java.time.Instant.parse(at).toEpochMilli(),android.text.format.DateUtils.FORMAT_SHOW_DATE|android.text.format.DateUtils.FORMAT_SHOW_TIME|android.text.format.DateUtils.FORMAT_ABBREV_ALL);}catch(Exception ignored){}
        TextView timeView=text(at,11f);timeView.setTextColor(UiKit.TEXT_SECONDARY);timeView.setSingleLine(true);
        top.addView(timeView,new LinearLayout.LayoutParams(-2,-2));
        mid.addView(top,new LinearLayout.LayoutParams(-1,-2));

        JSONObject line=owner.messageLine(lineId);
        String lineName=line.optString("name",lineId);if(lineName.isEmpty())lineName=lineId;
        String card=line.optString("card_id");
        String badgeText=(direction.equals("in")?getString(R.string.call_direction_in):direction.equals("out")?getString(R.string.call_direction_out):getString(R.string.unknown))
            +" · "+UiLabels.callState(this,state)+" · "+lineName+(card.isEmpty()?"":" ("+UiLabels.middleIccid(card)+")")+" · "+UiLabels.transport(this,transport);
        TextView subView=text(badgeText,12f);subView.setTextColor(UiKit.TEXT_SECONDARY);
        subView.setMaxLines(2);subView.setEllipsize(TextUtils.TruncateAt.END);
        mid.addView(subView);
        row.addView(mid,new LinearLayout.LayoutParams(0,-2,1));

        if(!peer.isEmpty()){
            ImageButton fillBtn=tool(R.drawable.ic_mdd_call,getString(R.string.fill_number_action),()->{
                if(parentDialog!=null)parentDialog.dismiss();
                applyCallTargetToUi(peer,line,transport,false);
            });
            row.addView(fillBtn,new LinearLayout.LayoutParams(dp(38),dp(38)));
            ImageButton smsBtn=tool(R.drawable.ic_mdd_message,getString(R.string.sms_number_action),()->{
                if(parentDialog!=null)parentDialog.dismiss();
                applyCallTargetToUi(peer,line,transport,true);
            });
            row.addView(smsBtn,new LinearLayout.LayoutParams(dp(38),dp(38)));
            row.setOnClickListener(v->fillBtn.performClick());
        }
        return row;
    }

    private void applyCallTargetToUi(String peer,JSONObject line,String transport,boolean jumpToSms){
        draftNumber=peer;
        if(line!=null&&!line.optString("card_id").isEmpty()){
            selectedLine=line.optString("id");selectedCard=line.optString("card_id");
        }
        if("cellular".equals(transport)||"vowifi".equals(transport)){
            selectedRoute="cellular".equals(transport)?1:0;
        }
        if(jumpToSms){
            tab=2;composingMessage=true;render();
        }else{
            tab=1;if(number!=null){number.setText(peer);number.setSelection(peer.length());}
            render();contentScroll.smoothScrollTo(0,0);
            Toast.makeText(this,R.string.number_filled_toast,Toast.LENGTH_SHORT).show();
        }
    }

    private void callHistoryDialog(){
        if(service==null||!service.online()){error(getString(R.string.connect_first));return;}
        closeHistory();AgentService owner=service;long epoch=owner.accountEpoch();
        LinearLayout rows=new LinearLayout(this);rows.setOrientation(LinearLayout.VERTICAL);rows.setPadding(dp(14),dp(8),dp(14),dp(8));
        TextView loading=text(getString(R.string.reading_history),14f);rows.addView(loading);
        ScrollView scroll=new ScrollView(this);scroll.addView(rows);
        AlertDialog dialog=new AlertDialog.Builder(this).setTitle(R.string.call_history).setView(scroll).setNegativeButton(R.string.close,null).create();
        activeHistoryDialog=dialog;historyAccountEpoch=epoch;dialog.show();
        owner.callHistory(epoch,page->{
            if(!dialog.isShowing()||service!=owner||owner.accountEpoch()!=epoch)return;
            rows.removeAllViews();JSONArray calls=Json.array(page,"calls");
            if(calls.length()==0)rows.addView(text(getString(R.string.no_call_history),14f));
            for(int i=0;i<calls.length();i++){
                JSONObject call=calls.optJSONObject(i);if(call==null)continue;
                rows.addView(buildCallLogItem(call,owner,dialog));
                if(i+1<calls.length()){
                    View div=new View(this);div.setBackgroundColor(0xffe7eef2);
                    rows.addView(div,new LinearLayout.LayoutParams(-1,Math.max(1,dp(1))));
                }
            }
        },failure->{if(dialog.isShowing()){loading.setText(failure);loading.setTextColor(UiLabels.ERROR);}});
    }

    private void dialPad(LinearLayout host){
        GridLayout grid=new GridLayout(this);grid.setColumnCount(3);
        for(String[] entry:DIAL_KEYS){
            String digit=entry[0],sub=entry[1];
            MaterialButton key=command(digit);
            key.setContentDescription(digit);key.setStrokeWidth(0);key.setCornerRadius(dp(14));
            key.setBackgroundTintList(ColorStateList.valueOf(0xffeaf1f4));
            key.setTextColor(0xff152232);
            if("0".equals(digit)){
                SpannableString label=new SpannableString("0 +");
                label.setSpan(new RelativeSizeSpan(0.62f),2,3,Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                label.setSpan(new ForegroundColorSpan(UiLabels.OK),2,3,Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                key.setTextSize(20f);key.setText(label);
                key.setContentDescription(getString(R.string.international_plus));
                key.setTooltipText(getString(R.string.international_plus));
                key.setOnLongClickListener(v->{if(number!=null){int start=Math.max(0,number.getSelectionStart()),end=Math.max(0,number.getSelectionEnd());number.getText().replace(Math.min(start,end),Math.max(start,end),"+");}return true;});
            }else if(!sub.isEmpty()){
                SpannableString label=new SpannableString(digit+"  "+sub);
                label.setSpan(new RelativeSizeSpan(0.46f),digit.length()+2,label.length(),Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                label.setSpan(new ForegroundColorSpan(0xff5a6d79),digit.length()+2,label.length(),Spanned.SPAN_EXCLUSIVE_EXCLUSIVE);
                key.setTextSize(20f);key.setText(label);
            }else{
                key.setTextSize(20f);
            }
            key.setSingleLine(true);
            key.setPadding(dp(6),dp(2),dp(6),dp(2));key.setInsetTop(dp(2));key.setInsetBottom(dp(2));
            GridLayout.LayoutParams lp=new GridLayout.LayoutParams();
            lp.width=0;lp.height=dp(46);
            lp.columnSpec=GridLayout.spec(GridLayout.UNDEFINED,1f);
            lp.setMargins(dp(3),dp(2),dp(3),dp(2));
            key.setLayoutParams(lp);
            key.setOnClickListener(v->{if(number!=null)number.getText().insert(Math.max(0,number.getSelectionStart()),digit);});
            grid.addView(key);
        }
        host.addView(grid,new LinearLayout.LayoutParams(-1,-2));
    }

    private void callKeypad(RemoteCall owner){
        if(toneDialog!=null)toneDialog.dismiss();
        LinearLayout box=new LinearLayout(this);box.setOrientation(LinearLayout.VERTICAL);box.setPadding(dp(12),dp(8),dp(12),dp(8));
        toneStatus=text("",14f);toneStatus.setId(R.id.dtmf_signal);toneStatus.setAccessibilityLiveRegion(View.ACCESSIBILITY_LIVE_REGION_POLITE);box.addView(toneStatus);
        GridLayout keys=new GridLayout(this);keys.setColumnCount(3);keys.setPadding(dp(8),dp(8),dp(8),dp(8));
        box.addView(keys);toneKeys=keys;toneOwner=owner;
        AlertDialog dialog=new AlertDialog.Builder(this).setTitle(R.string.call_keypad).setView(box).setNegativeButton(R.string.close,null).create();toneDialog=dialog;
        for(String digit:new String[]{"1","2","3","4","5","6","7","8","9","*","0","#"}){
            MaterialButton key=command(digit);key.setTextSize(21f);key.setContentDescription(getString(R.string.call_send_tone,digit));
            GridLayout.LayoutParams size=new GridLayout.LayoutParams();size.width=0;size.height=dp(52);
            size.columnSpec=GridLayout.spec(GridLayout.UNDEFINED,1f);size.setMargins(dp(3),dp(3),dp(3),dp(3));
            keys.addView(key,size);
            key.setOnClickListener(v->{owner.dtmf(digit);updateToneDialog();});
        }
        dialog.setOnDismissListener(d->{if(toneDialog==dialog){toneDialog=null;toneOwner=null;toneStatus=null;toneKeys=null;}});
        dialog.show();updateToneDialog();
    }

    private void updateToneDialog(){
        if(toneDialog==null||toneOwner==null)return;
        boolean available=service!=null&&service.call==toneOwner&&toneOwner.canSendTone();
        UiText state=toneOwner.toneState;
        if(!available&&state.empty())state=UiText.of(R.string.dtmf_unavailable);
        toneStatus.setText(state.render(this));toneStatus.setTextColor(UiLabels.statusColor(state));
        toneStatus.setVisibility(state.empty()?View.GONE:View.VISIBLE);
        for(int i=0;i<toneKeys.getChildCount();i++)toneKeys.getChildAt(i).setEnabled(available&&!toneOwner.toneBusy());
    }

    private void startCall(JSONObject l,String mode,String number,JSONObject incoming){
        if(checkSelfPermission(Manifest.permission.RECORD_AUDIO)!=PackageManager.PERMISSION_GRANTED){requestPermissions(new String[]{Manifest.permission.RECORD_AUDIO},22);error(getString(R.string.microphone_permission_needed));return;}
        try{if(service==null)throw new IllegalStateException(getString(R.string.connect_first));service.begin(new CallPlan(l,mode,number,incoming));}catch(Exception e){error(e.getMessage());}
    }

    private void messagePage(){
        MaterialButtonToggleGroup views=new MaterialButtonToggleGroup(this);views.setSingleSelection(true);views.setSelectionRequired(true);
        for(int i=0;i<2;i++){
            MaterialButton item=command(getString(i==0?R.string.message_inbox:R.string.message_compose));
            item.setId(i==0?R.id.message_inbox:R.id.message_compose);item.setCheckable(true);item.setMinHeight(dp(42));item.setMinimumHeight(dp(42));
            item.setBackgroundTintList(new ColorStateList(new int[][]{new int[]{android.R.attr.state_checked},new int[]{}},new int[]{0xffd9eeeb,0xffffffff}));
            item.setTextColor(new ColorStateList(new int[][]{new int[]{android.R.attr.state_checked},new int[]{}},new int[]{0xff084c47,0xff4b5c68}));
            views.addView(item,new LinearLayout.LayoutParams(0,-2,1));
        }
        views.check(composingMessage?R.id.message_compose:R.id.message_inbox);
        LinearLayout.LayoutParams vLp=new LinearLayout.LayoutParams(-1,-2);vLp.bottomMargin=dp(10);
        content.addView(views,vLp);
        views.addOnButtonCheckedListener((group,id,checked)->{if(checked){captureDraft();composingMessage=id==R.id.message_compose;render();}});
        if(!composingMessage){inboxPage();return;}

        if(!replyBannerPeer.isEmpty()&&pinnedLine!=null){
            LinearLayout replyBanner=UiKit.card(this,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,12,8,8);
            String simSummary=pinnedLine.optString("name",pinnedLine.optString("id"))+" · "+UiLabels.middleIccid(pinnedLine.optString("card_id"));
            TextView rbText=text(getString(R.string.reply_pinned_banner,replyBannerPeer,simSummary),12.5f);
            rbText.setTypeface(null,Typeface.BOLD);rbText.setTextColor(0xff084c47);
            replyBanner.addView(rbText);
            content.addView(replyBanner);
        }

        selectors();

        LinearLayout composeCard=UiKit.surfaceCard(this);
        number=input(composeCard,R.string.number,false);number.setInputType(InputType.TYPE_CLASS_PHONE);number.setText(draftNumber);
        message=input(composeCard,R.string.sms_body,false);message.setSingleLine(false);message.setMinLines(3);message.setMaxLines(6);
        message.setGravity(Gravity.TOP|Gravity.START);message.setText(draftMessage);
        content.addView(composeCard);

        button(R.string.send,()->{JSONObject l=selected();String mode=route(),target=number.getText().toString(),body=message.getText().toString();confirm(getString(R.string.sms_confirm)+"\n\n"+lineLabel(l)+" · "+UiLabels.transport(this,mode)+"\n"+target,()->{try{if(service==null)throw new IllegalStateException(getString(R.string.connect_first));service.sendSMS(l,mode,target,body);}catch(Exception e){error(e.getMessage());}});});

        LinearLayout smsTools=UiKit.horizontalRow(this,0,8);
        button(smsTools,getString(R.string.all_conversations),this::conversationDialog).setId(R.id.message_conversations);
        button(smsTools,getString(R.string.line_history),this::historyDialog).setId(R.id.message_history);
        button(smsTools,getString(R.string.sync_messages),()->{if(service!=null)service.syncMessages();}).setId(R.id.message_sync);
        content.addView(smsTools);

        messageOperations=new LinearLayout(this);messageOperations.setId(R.id.message_operations);messageOperations.setOrientation(LinearLayout.VERTICAL);content.addView(messageOperations);updateMessageOperations();

        LinearLayout recentSmsCard=UiKit.surfaceCard(this);
        recentSmsCard.addView(cardSectionTitle(R.string.recent_messages));
        messageList=new LinearLayout(this);messageList.setOrientation(LinearLayout.VERTICAL);
        recentSmsCard.addView(messageList);
        content.addView(recentSmsCard);
        updateMessages();
    }

    private void inboxPage(){
        LinearLayout searchBar=new LinearLayout(this);searchBar.setGravity(Gravity.CENTER_VERTICAL);
        searchBar.setBackground(UiKit.rounded(this,UiKit.BG_CARD,UiKit.STROKE_CARD,999,1));
        searchBar.setPadding(dp(12),dp(2),dp(4),dp(2));
        ImageView sIcon=new ImageView(this);sIcon.setImageResource(R.drawable.ic_mdd_search);
        sIcon.setImageTintList(ColorStateList.valueOf(UiKit.TEXT_SECONDARY));
        LinearLayout.LayoutParams sLp=new LinearLayout.LayoutParams(dp(20),dp(20));sLp.setMarginEnd(dp(8));
        searchBar.addView(sIcon,sLp);

        inboxSearch=new EditText(this);inboxSearch.setId(R.id.message_search);inboxSearch.setSingleLine(true);
        inboxSearch.setTextSize(14f);inboxSearch.setHint(R.string.search_messages);inboxSearch.setBackground(null);
        searchBar.addView(inboxSearch,new LinearLayout.LayoutParams(0,dp(42),1));

        ImageButton refresh=tool(R.drawable.ic_mdd_refresh,getString(R.string.sync_messages),()->loadInbox(true));
        refresh.setId(R.id.message_sync);
        searchBar.addView(refresh,new LinearLayout.LayoutParams(dp(40),dp(40)));
        LinearLayout.LayoutParams sbLp=new LinearLayout.LayoutParams(-1,-2);sbLp.bottomMargin=dp(6);
        content.addView(searchBar,sbLp);

        inboxStatus=text("",12f);inboxStatus.setId(R.id.message_inbox_status);
        inboxStatus.setPadding(dp(4),0,dp(4),dp(6));
        content.addView(inboxStatus);

        messageOperations=new LinearLayout(this);messageOperations.setId(R.id.message_operations);
        messageOperations.setOrientation(LinearLayout.VERTICAL);content.addView(messageOperations);

        inboxItems=new LinearLayout(this);inboxItems.setId(R.id.message_conversation_list);
        inboxItems.setOrientation(LinearLayout.VERTICAL);content.addView(inboxItems);
        inboxSearch.addTextChangedListener(new android.text.TextWatcher(){
            public void beforeTextChanged(CharSequence s,int start,int count,int after){}
            public void onTextChanged(CharSequence s,int start,int before,int count){renderInbox();}
            public void afterTextChanged(android.text.Editable value){}
        });
        loadInbox(false);
    }

    private void loadInbox(boolean manual){
        if(inboxItems==null||service==null)return;
        AgentService owner=service;long account=owner.accountEpoch();
        if(inboxOwner!=owner||inboxAccount!=account){inboxOwner=owner;inboxAccount=account;inboxVersion++;inboxLoading=false;conversations=new JSONArray();inboxSnapshotKey="";inboxIdentityKey="";inboxFailure="";renderInbox();}
        StringBuilder identities=new StringBuilder();for(int i=0;i<conversations.length();i++){JSONObject row=conversations.optJSONObject(i);if(row!=null)identities.append(lineLabel(owner.messageLine(row.optString("line_id"))));}
        if(!inboxIdentityKey.equals(identities.toString())){inboxIdentityKey=identities.toString();renderInbox();}
        if(!owner.online()){inboxStatus.setText(R.string.directory_offline);inboxStatus.setTextColor(UiLabels.WARNING);return;}
        String key=Json.array(owner.snapshot,"messages").toString();
        if(inboxLoading||!manual&&key.equals(inboxSnapshotKey))return;
        inboxSnapshotKey=key;inboxLoading=true;inboxFailure="";long version=++inboxVersion;
        inboxStatus.setText(R.string.reading_conversations);inboxStatus.setTextColor(UiLabels.NEUTRAL);
        owner.messageConversations(account,page->{
            if(isDestroyed()||version!=inboxVersion||inboxItems==null||service!=owner||account!=owner.accountEpoch())return;
            inboxLoading=false;conversations=Json.array(page,"conversations");renderInbox();loadInbox(false);
        },failure->{if(version!=inboxVersion||inboxStatus==null||service!=owner||account!=owner.accountEpoch())return;inboxLoading=false;inboxFailure=failure;inboxStatus.setText(failure);inboxStatus.setTextColor(UiLabels.ERROR);});
    }

    private void renderInbox(){
        if(inboxItems==null||service==null)return;inboxItems.removeAllViews();
        AgentService owner=service;long account=owner.accountEpoch();
        String query=inboxSearch==null?"":inboxSearch.getText().toString().trim().toLowerCase(Locale.ROOT);int visible=0;
        for(int i=0;i<conversations.length();i++){
            JSONObject conversation=conversations.optJSONObject(i);if(conversation==null)continue;
            JSONObject last=Json.object(conversation,"last"),line=owner.messageLine(conversation.optString("line_id"));
            String peer=conversation.optString("peer"),body=last.optString("body"),card=line.optString("card_id");
            if(!(peer+" "+body+" "+lineLabel(line)+" "+card).toLowerCase(Locale.ROOT).contains(query))continue;
            visible++;

            LinearLayout cardRow=UiKit.card(this,UiKit.BG_CARD,UiKit.STROKE_CARD,12,11,8);
            LinearLayout outer=new LinearLayout(this);outer.setOrientation(LinearLayout.HORIZONTAL);outer.setGravity(Gravity.TOP);

            TextView avatar=new TextView(this);
            String cleanDigits=peer.replaceAll("[^0-9A-Za-z]","");
            avatar.setText(cleanDigits.isEmpty()?"#":cleanDigits.substring(Math.max(0,cleanDigits.length()-2)));
            avatar.setTextSize(13f);avatar.setTypeface(null,Typeface.BOLD);avatar.setTextColor(UiLabels.OK);
            avatar.setGravity(Gravity.CENTER);
            avatar.setBackground(UiKit.rounded(this,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,999,1));
            LinearLayout.LayoutParams avLp=new LinearLayout.LayoutParams(dp(40),dp(40));
            avLp.setMarginEnd(dp(10));avLp.topMargin=dp(2);
            outer.addView(avatar,avLp);

            LinearLayout stack=new LinearLayout(this);stack.setOrientation(LinearLayout.VERTICAL);
            LinearLayout top=new LinearLayout(this);top.setOrientation(LinearLayout.HORIZONTAL);top.setGravity(Gravity.CENTER_VERTICAL);
            TextView title=text(peer.isEmpty()?getString(R.string.number_unavailable):peer,15.5f);
            title.setTypeface(null,Typeface.BOLD);title.setSingleLine(true);title.setEllipsize(TextUtils.TruncateAt.END);
            top.addView(title,new LinearLayout.LayoutParams(0,-2,1));
            TextView at=text(UiLabels.messageTime(this,last)+" · "+getString(R.string.history_event_count,conversation.optInt("count")),11f);
            at.setTextColor(UiKit.TEXT_SECONDARY);at.setSingleLine(true);
            top.addView(at,new LinearLayout.LayoutParams(-2,-2));
            stack.addView(top,new LinearLayout.LayoutParams(-1,-2));

            TextView preview=text(body.isEmpty()?UiLabels.messageEvent(this,last):body,14f);
            preview.setMaxLines(2);preview.setEllipsize(TextUtils.TruncateAt.END);
            preview.setTextColor(0xff263747);
            stack.addView(preview);

            String lineName=line.optString("name",line.optString("id"));if(lineName.isEmpty())lineName=line.optString("id");
            String lineNum=line.optString("number").trim();
            String chipStr=lineName+(lineNum.isEmpty()?"":" · "+lineNum)+(card.isEmpty()?"":" · "+UiLabels.middleIccid(card))+" · "+UiLabels.transport(this,conversation.optString("transport"));
            TextView lineChip=text(chipStr,11f);lineChip.setTextColor(0xff0b5c56);
            lineChip.setMaxLines(2);lineChip.setEllipsize(TextUtils.TruncateAt.END);
            lineChip.setBackground(UiKit.rounded(this,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,10,1));
            lineChip.setPadding(dp(8),dp(3),dp(8),dp(3));
            LinearLayout.LayoutParams chipLp=new LinearLayout.LayoutParams(-2,-2);chipLp.topMargin=dp(4);
            stack.addView(lineChip,chipLp);

            outer.addView(stack,new LinearLayout.LayoutParams(0,-2,1));
            cardRow.addView(outer);
            cardRow.setClickable(true);cardRow.setFocusable(true);
            cardRow.setOnClickListener(v->{if(service!=owner||account!=owner.accountEpoch()){error(getString(R.string.history_account_changed));return;}historyDialog(conversation.optString("line_id"),conversation.optString("transport"),peer,peer);});
            inboxItems.addView(cardRow);
        }
        inboxStatus.setText(inboxFailure.isEmpty()?getString(R.string.inbox_count,visible,conversations.length()):inboxFailure);
        inboxStatus.setTextColor(inboxFailure.isEmpty()?UiLabels.NEUTRAL:UiLabels.ERROR);
        if(!owner.online()){inboxStatus.setText(R.string.directory_offline);inboxStatus.setTextColor(UiLabels.WARNING);}
        if(visible==0){
            LinearLayout emptyCard=UiKit.surfaceCard(this);
            TextView emptyText=text(getString(R.string.no_conversations),13.5f);emptyText.setTextColor(UiKit.TEXT_SECONDARY);
            emptyCard.addView(emptyText);inboxItems.addView(emptyCard);
        }
    }

    private void updateMessageOperations(){
        if(messageOperations==null||service==null)return;
        View sync=findViewById(R.id.message_sync);if(sync!=null)sync.setEnabled(service.canQueryMessages());
        JSONObject privateState=service.config();String scope=privateState.optString("account_scope");
        if(privateState.optString("token").isEmpty()||!privateState.optString("server").equals(savedConfig.optString("server"))||!savedConfig.optString("account_scope").isEmpty()&&!scope.equals(savedConfig.optString("account_scope"))){messageOperations.removeAllViews();messageOperationView="";return;}
        JSONArray operations=Json.array(privateState,"message_operations");StringBuilder version=new StringBuilder(scope).append(operations).append(service.canQueryMessages()).append(Json.array(service.snapshot,"messages"));for(int i=0;i<operations.length();i++){JSONObject row=operations.optJSONObject(i);if(row!=null)version.append(service.messageChecking(scope,row.optString("operation_id"))).append(lineLabel(service.messageLine(row.optString("line_id"))));}
        boolean notifications=getSystemService(NotificationManager.class).areNotificationsEnabled();version.append(notifications).append(privateState.optJSONObject("last_sms"));
        if(version.toString().equals(messageOperationView))return;messageOperationView=version.toString();messageOperations.removeAllViews();int other=privateState.optJSONObject("last_sms")==null?0:1;
        for(int i=operations.length()-1;i>=0;i--){JSONObject record=operations.optJSONObject(i);if(record==null)continue;if(!scope.equals(record.optString("scope"))){if(!MessageJournal.resolved(record))other++;continue;}
            if(!composingMessage&&MessageJournal.resolved(record))continue;
            String state=record.optString("state"),label=UiLabels.messageState(this,state);
            String operation=record.optString("operation_id"),name=record.optString("line_name");if(name.isEmpty())name=record.optString("line_id");
            String from=record.optString("line_number"),body=record.optString("body"),card=record.optString("card_id");
            JSONObject current=service.messageLine(record.optString("line_id"));if(from.isEmpty()&&card.equals(current.optString("card_id")))from=current.optString("number");
            if(body.isEmpty()){
                JSONArray recent=Json.array(service.snapshot,"messages");TreeMap<Integer,JSONObject> parts=new TreeMap<>();
                for(int j=0;j<recent.length();j++){JSONObject event=recent.optJSONObject(j);if(event!=null&&record.optString("message_id").equals(event.optString("message_id"))&&record.optString("line_id").equals(event.optString("line_id"))&&record.optString("transport").equals(event.optString("transport"))&&event.optString("kind").equals("submitted")&&!event.optString("body").isEmpty())parts.put(event.optInt("part"),event);}
                StringBuilder retained=new StringBuilder();for(JSONObject part:parts.values()){if(retained.length()>0)retained.append("\n");if(part.optInt("part")>0)retained.append(UiLabels.messageEvent(this,part)).append("\n");retained.append(part.optString("body"));}body=retained.toString();
            }
            LinearLayout opCard=UiKit.card(this,MessageJournal.resolved(record)?UiKit.BG_CARD:UiKit.BG_WARNING,MessageJournal.resolved(record)?UiKit.STROKE_CARD:UiKit.STROKE_WARNING,12,10,8);
            TextView detail=text(label+" · "+UiLabels.transport(this,record.optString("transport")),13.5f);
            detail.setTypeface(null,Typeface.BOLD);detail.setTextColor(UiLabels.messageColor(Json.obj("kind",state)));
            detail.setContentDescription("sms-operation:"+operation+":"+state);opCard.addView(detail);
            TextView receipt=text(getString(R.string.message_from,from.isEmpty()?getString(R.string.number_unavailable):from)+"\n"+getString(R.string.message_to,record.optString("recipient"))+"\n"+getString(R.string.message_line,name+" · "+UiLabels.cardSuffix(this,card))+"\n"+(body.isEmpty()?getString(R.string.message_body_unavailable):body),13.5f);
            receipt.setTextIsSelectable(true);opCard.addView(receipt);
            if(!record.optString("failure_detail").isEmpty()){
                TextView failure=text(record.optString("failure_detail"),12.5f);failure.setTextColor(UiLabels.ERROR);failure.setTextIsSelectable(true);opCard.addView(failure);
            }
            if(!MessageJournal.resolved(record)){
                Button check=button(opCard,getString(R.string.check_original_message),()->service.reconcileMessage(scope,operation));
                check.setId(R.id.message_reconcile);check.setContentDescription("reconcile:"+operation);
                check.setEnabled(service.canQueryMessages()&&!record.optString("body").isEmpty()&&!service.messageChecking(scope,operation));
                if(record.optString("body").isEmpty())opCard.addView(text(getString(R.string.message_legacy_payload_missing),12f));
            }
            messageOperations.addView(opCard);
        }
        if(other>0)messageOperations.addView(text(getString(R.string.other_message_records,other),12f));
        if(operations.length()>0&&!service.canQueryMessages())button(messageOperations,getString(R.string.resume_for_message_check),()->{requestNotification();startAvailability();});
        if(!notifications){TextView sup=text(getString(R.string.notifications_suppressed),12f);sup.setTextColor(UiKit.TEXT_SECONDARY);messageOperations.addView(sup);}
    }

    private void historyDialog(){JSONObject line=selected();historyDialog(line.optString("id"),route(),"",line.optString("name",line.optString("id")));}
    private void closeHistory(){historyEpoch++;if(activeHistoryDialog!=null){activeHistoryDialog.dismiss();activeHistoryDialog=null;}}
    private void bindHistory(AlertDialog dialog,long account){activeHistoryDialog=dialog;historyAccountEpoch=account;dialog.setOnDismissListener(d->{if(activeHistoryDialog==dialog){activeHistoryDialog=null;historyEpoch++;}});}

    private void conversationDialog(){
        if(service==null)return;closeHistory();AgentService owner=service;long account=owner.accountEpoch();
        ListView list=new ListView(this);list.setId(R.id.message_conversation_list);list.setDividerHeight(dp(6));
        TextView st=text(getString(R.string.reading_conversations),13f);
        LinearLayout box=new LinearLayout(this);box.setOrientation(LinearLayout.VERTICAL);box.setPadding(dp(14),dp(8),dp(14),dp(8));
        box.addView(st);
        box.addView(list,new LinearLayout.LayoutParams(-1,Math.min(dp(360),getResources().getDisplayMetrics().heightPixels*3/5)));
        AlertDialog dialog=new AlertDialog.Builder(this).setTitle(getString(R.string.all_conversations)).setView(box).setNegativeButton(getString(R.string.close),null).create();
        bindHistory(dialog,account);dialog.show();
        owner.messageConversations(account,page->{
            if(!dialog.isShowing()||owner!=service||account!=owner.accountEpoch())return;
            JSONArray rows=Json.array(page,"conversations");
            ArrayList<String> labels=new ArrayList<>();
            for(int i=0;i<rows.length();i++){
                JSONObject row=rows.optJSONObject(i);if(row==null)continue;
                JSONObject ln=owner.messageLine(row.optString("line_id"));
                labels.add(row.optString("peer")+" · "+UiLabels.transport(this,row.optString("transport"))+"\n"+lineLabel(ln)+"\n"+getString(R.string.message_count,row.optInt("count")));
            }
            list.setAdapter(new ArrayAdapter<>(this,android.R.layout.simple_list_item_1,labels));
            st.setText(getString(R.string.conversation_count,rows.length()));st.setTextColor(UiLabels.OK);
            list.setOnItemClickListener((parent,view,index,id)->{JSONObject row=rows.optJSONObject(index);if(row==null)return;dialog.dismiss();historyDialog(row.optString("line_id"),row.optString("transport"),row.optString("peer"),row.optString("peer"));});
        },failure->{if(dialog.isShowing()){st.setText(failure);st.setTextColor(UiLabels.ERROR);}});
    }

    private void historyDialog(String line,String mode,String peer,String title){
        if(service==null)return;closeHistory();AgentService owner=service;final long account=owner.accountEpoch();
        LinearLayout box=new LinearLayout(this);box.setOrientation(LinearLayout.VERTICAL);
        box.setBackgroundColor(UiKit.BG_PAGE);box.setPadding(dp(12),dp(8),dp(12),dp(8));

        JSONObject lnObj=owner.messageLine(line);
        String lnSummary=lnObj.optString("name",line)+(lnObj.optString("number").isEmpty()?"":" · "+lnObj.optString("number"))+(lnObj.optString("card_id").isEmpty()?"":" · "+UiLabels.middleIccid(lnObj.optString("card_id")))+" · "+UiLabels.transport(this,mode);
        TextView lnChip=text(lnSummary,11.5f);lnChip.setTextColor(0xff084c47);
        lnChip.setBackground(UiKit.rounded(this,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,10,1));
        lnChip.setPadding(dp(10),dp(4),dp(10),dp(4));
        box.addView(lnChip,new LinearLayout.LayoutParams(-1,-2));

        LinearLayout topCtrl=UiKit.horizontalRow(this,6,4);
        TextView st=text(getString(R.string.reading_history),12.5f);
        topCtrl.addView(st,new LinearLayout.LayoutParams(0,-2,1));
        MaterialButton more=UiKit.chip(this,0,getString(R.string.older_messages),UiLabels.OK,0xffffffff,UiKit.STROKE_CARD,()->{});
        more.setId(R.id.message_history_more);
        topCtrl.addView(more);
        box.addView(topCtrl);

        ListView list=new ListView(this);list.setId(R.id.message_history_list);
        list.setDivider(null);list.setDividerHeight(0);
        int threadHeight=Math.min(dp(420),(int)(getResources().getDisplayMetrics().heightPixels*0.56f));
        box.addView(list,new LinearLayout.LayoutParams(-1,threadHeight));

        final JSONObject[] latestReceived={null};
        if(!peer.isEmpty()&&("vowifi".equals(mode)||"cellular".equals(mode))){
            MaterialButton quickReply=tonalCommand(getString(R.string.thread_quick_reply),R.drawable.ic_mdd_message);
            quickReply.setOnClickListener(v->{
                if(service!=owner||owner.accountEpoch()!=account){error(getString(R.string.history_account_changed));return;}
                final String target;try{target=CallPlan.dialTarget(peer);}catch(Exception e){error(getString(R.string.message_reply_unavailable));return;}
                JSONObject ref=latestReceived[0]!=null?latestReceived[0]:Json.obj("line_id",line);
                chooseReplyLine(owner,account,mode,target,ref);
            });
            LinearLayout.LayoutParams qrLp=new LinearLayout.LayoutParams(-1,-2);qrLp.topMargin=dp(6);
            box.addView(quickReply,qrLp);
        }

        AlertDialog dialog=new AlertDialog.Builder(this)
            .setTitle(getString(R.string.message_history_title,title))
            .setView(box)
            .setNegativeButton(getString(R.string.close),null)
            .create();
        bindHistory(dialog,account);

        String[] before={""};ArrayList<JSONObject> messages=new ArrayList<>();long epoch=++historyEpoch;
        Runnable load=()->{
            if(owner!=service||account!=owner.accountEpoch()){dialog.dismiss();return;}
            more.setEnabled(false);
            owner.messageHistory(line,mode,peer,before[0],account,page->{
                if(!dialog.isShowing()||historyEpoch!=epoch)return;
                JSONArray rows=Json.array(page,"messages");ArrayList<JSONObject> older=new ArrayList<>();
                for(int i=0;i<rows.length();i++){JSONObject m=rows.optJSONObject(i);if(m!=null)older.add(m);}
                int previous=messages.size();messages.addAll(0,older);before[0]=page.optString("next_before");
                JSONArray visible=MessageJournal.history(new JSONArray(messages));
                for(int i=visible.length()-1;i>=0;i--){
                    JSONObject ev=visible.optJSONObject(i);
                    if(ev!=null&&"received".equals(ev.optString("kind"))){latestReceived[0]=ev;break;}
                }
                list.setAdapter(new BaseAdapter(){
                    public int getCount(){return visible.length();}
                    public Object getItem(int position){return visible.optJSONObject(position);}
                    public long getItemId(int position){return position;}
                    public View getView(int position,View reuse,ViewGroup parent){return messageRow(visible.optJSONObject(position),owner,account);}
                });
                list.setSelection(previous==0?Math.max(0,visible.length()-1):0);
                more.setEnabled(!before[0].isEmpty());
                st.setText(getString(R.string.message_count,visible.length()));st.setTextColor(UiLabels.OK);
            },failure->{if(dialog.isShowing()&&historyEpoch==epoch){st.setText(failure);st.setTextColor(UiLabels.ERROR);more.setEnabled(true);}});
        };
        more.setOnClickListener(v->load.run());dialog.show();load.run();
    }

    private View messageRow(JSONObject event,AgentService owner,long account){
        boolean inbound="received".equals(event.optString("kind"));
        boolean failed="failed".equals(event.optString("state"))||"failed".equals(event.optString("kind"));
        LinearLayout outer=new LinearLayout(this);outer.setOrientation(LinearLayout.VERTICAL);
        outer.setGravity(inbound?Gravity.START:Gravity.END);
        outer.setPadding(inbound?dp(2):dp(14),dp(5),inbound?dp(14):dp(2),dp(5));

        LinearLayout bubble=new LinearLayout(this);bubble.setOrientation(LinearLayout.VERTICAL);
        bubble.setBackground(UiKit.chatBubble(this,!inbound,failed));
        bubble.setPadding(dp(10),dp(9),dp(10),dp(9));

        String peer=UiLabels.messagePeer(event),mode=event.optString("transport"),lineID=event.optString("line_id");
        JSONObject line=owner.messageLine(lineID);String card=MessageIdentity.historicalCard(event,line);

        TextView state=text(UiLabels.messageEvent(this,event)+" · "+UiLabels.transport(this,mode)+" · "+UiLabels.messageTime(this,event),11f);
        state.setTextColor(UiLabels.messageColor(event));bubble.addView(state);

        if(messageList!=null){
            TextView from=text(getString(inbound?R.string.message_from:R.string.message_to,peer.isEmpty()?getString(R.string.number_unavailable):peer),12.5f);
            from.setTypeface(null,Typeface.BOLD);from.setTextIsSelectable(true);bubble.addView(from);
        }

        String msgBody=event.optString("body");
        TextView body=text(msgBody,15.5f);body.setTextColor(UiKit.TEXT_PRIMARY);
        body.setTextIsSelectable(true);bubble.addView(body);

        String reason=event.optString("error",event.optString("error_code"));
        if(!reason.isEmpty()){
            TextView detail=text(reason,12f);detail.setTextColor(UiLabels.messageColor(event));
            detail.setTextIsSelectable(true);bubble.addView(detail);
        }

        String identity=card.isEmpty()?getString(R.string.message_historical_card_unknown):getString(R.string.message_historical_card,UiLabels.middleIccid(card));
        String compactLine=line.optString("name",lineID)+(line.optString("number").isEmpty()?"":" · "+line.optString("number"));
        TextView destination=text(identity+" · "+getString(R.string.message_current_line,compactLine),11f);
        destination.setId(R.id.message_history_identity);destination.setTextColor(UiKit.TEXT_SECONDARY);
        destination.setTextIsSelectable(true);bubble.addView(destination);

        LinearLayout chipRow=new LinearLayout(this);chipRow.setOrientation(LinearLayout.HORIZONTAL);
        chipRow.setGravity(Gravity.CENTER_VERTICAL);
        LinearLayout.LayoutParams crLp=new LinearLayout.LayoutParams(-2,-2);crLp.topMargin=dp(6);

        String otp=UiLabels.extractVerificationCode(msgBody);
        if(!otp.isEmpty()){
            MaterialButton otpChip=UiKit.chip(this,R.drawable.ic_mdd_copy,getString(R.string.copy_otp_code,otp),UiLabels.OK,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,()->copyToClipboard("OTP",otp));
            LinearLayout.LayoutParams oLp=new LinearLayout.LayoutParams(-2,-2);oLp.setMarginEnd(dp(6));
            chipRow.addView(otpChip,oLp);
        }
        if(!msgBody.isEmpty()){
            MaterialButton copyChip=UiKit.chip(this,R.drawable.ic_mdd_copy,getString(R.string.copy_text),UiKit.TEXT_SECONDARY,0xffffffff,UiKit.STROKE_CARD,()->copyToClipboard("SMS",msgBody));
            LinearLayout.LayoutParams cLp=new LinearLayout.LayoutParams(-2,-2);cLp.setMarginEnd(dp(6));
            chipRow.addView(copyChip,cLp);
        }
        if(inbound){
            MaterialButton reply=UiKit.chip(this,0,getString(R.string.message_reply),UiLabels.OK,0xffffffff,UiKit.STROKE_TONAL_TEAL,()->{
                if(service!=owner||owner.accountEpoch()!=account){error(getString(R.string.history_account_changed));return;}
                if(!mode.equals("vowifi")&&!mode.equals("cellular")){error(getString(R.string.message_reply_unavailable));return;}
                final String target;try{target=CallPlan.dialTarget(peer);}catch(Exception e){error(getString(R.string.message_reply_unavailable));return;}
                chooseReplyLine(owner,account,mode,target,event);
            });
            reply.setId(R.id.message_reply);
            chipRow.addView(reply,new LinearLayout.LayoutParams(-2,-2));
        }
        if(chipRow.getChildCount()>0)bubble.addView(chipRow,crLp);
        outer.addView(bubble,new LinearLayout.LayoutParams(-1,-2));
        return outer;
    }

    private void chooseReplyLine(AgentService owner,long account,String mode,String target,JSONObject event){
        owner.directory("","",result->{
            if(isDestroyed()||service!=owner||owner.accountEpoch()!=account)return;
            ArrayList<JSONObject> choices=new ArrayList<>();
            JSONArray lines=Json.array(result,"lines");
            for(int i=0;i<lines.length();i++){
                JSONObject line=lines.optJSONObject(i);
                if(line!=null&&line.optBoolean("enabled")&&!line.optString("card_id").isEmpty())choices.add(line);
            }
            if(choices.isEmpty()){error(getString(R.string.message_reply_unavailable));return;}
            int[] selected={-1};int matches=0;
            for(int i=0;i<choices.size();i++){
                JSONObject choice=choices.get(i);
                String historical=MessageIdentity.historicalCard(event,choice);
                if(event.optString("line_id").equals(choice.optString("id"))&&!historical.isEmpty()&&historical.equals(choice.optString("card_id"))){selected[0]=i;matches++;}
            }
            if(matches!=1)selected[0]=-1;
            final int provenIndex=selected[0];

            LinearLayout box=new LinearLayout(this);box.setOrientation(LinearLayout.VERTICAL);box.setPadding(dp(14),dp(8),dp(14),dp(8));
            TextView identity=text(getString(selected[0]<0?R.string.reply_current_card_warning:R.string.reply_original_card_known),12.5f);
            identity.setTextColor(selected[0]<0?UiLabels.WARNING:UiLabels.OK);
            identity.setBackground(UiKit.rounded(this,selected[0]<0?UiKit.BG_WARNING:UiKit.BG_TONAL_TEAL,selected[0]<0?UiKit.STROKE_WARNING:UiKit.STROKE_TONAL_TEAL,10,1));
            identity.setPadding(dp(10),dp(6),dp(10),dp(6));
            LinearLayout.LayoutParams idLp=new LinearLayout.LayoutParams(-1,-2);idLp.bottomMargin=dp(8);
            box.addView(identity,idLp);

            ListView list=new ListView(this);list.setId(R.id.reply_line_list);list.setChoiceMode(ListView.CHOICE_MODE_SINGLE);
            list.setDivider(null);list.setDividerHeight(dp(6));
            final boolean online=owner.online();
            list.setAdapter(new BaseAdapter(){
                public int getCount(){return choices.size();}
                public Object getItem(int position){return choices.get(position);}
                public long getItemId(int position){return position;}
                public View getView(int position,View reuse,ViewGroup parent){
                    UiKit.ReplyLineRowView row=reuse instanceof UiKit.ReplyLineRowView?(UiKit.ReplyLineRowView)reuse:new UiKit.ReplyLineRowView(MainActivity.this);
                    row.bind(choices.get(position),mode,online,position==provenIndex);
                    return row;
                }
            });
            if(selected[0]>=0)list.setItemChecked(selected[0],true);
            box.addView(list,new LinearLayout.LayoutParams(-1,Math.min(dp(300),getResources().getDisplayMetrics().heightPixels/2)));
            AlertDialog dialog=new AlertDialog.Builder(this).setTitle(R.string.message_reply_choose).setView(box)
                .setPositiveButton(R.string.confirm,(d,which)->{
                    if(selected[0]<0)return;JSONObject choice=choices.get(selected[0]);
                    String id=choice.optString("id"),card=choice.optString("card_id");
                    confirm(getString(R.string.message_reply_confirm,lineLabel(choice),target),()->prepareReply(owner,account,id,card,mode,target));
                }).setNegativeButton(R.string.cancel,null).create();
            list.setOnItemClickListener((parent,view,index,id)->{selected[0]=index;dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(true);});
            dialog.show();dialog.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(selected[0]>=0);
            if(selected[0]>=0)list.setSelection(selected[0]);
        },this::error);
    }

    private void prepareReply(AgentService owner,long account,String id,String card,String mode,String target){
        if(service!=owner||owner.accountEpoch()!=account){error(getString(R.string.history_account_changed));return;}
        Runnable prepare=()->{
            if(service!=owner||owner.accountEpoch()!=account){error(getString(R.string.history_account_changed));return;}
            // All human confirmations precede the exact identity check, not the other way round.
            owner.messageReplyLine(id,card,account,fresh->{
                if(isDestroyed()||service!=owner||owner.accountEpoch()!=account)return;
                closeHistory();number=message=null;lineChoice=null;routeChoice=null;
                pinnedLine=fresh;replyBannerPeer=target;selectedLine=id;selectedCard=card;selectedRoute=mode.equals("cellular")?1:0;
                draftNumber=target;draftMessage="";tab=2;composingMessage=true;render();contentScroll.scrollTo(0,0);message.requestFocus();
            },this::error);
        };
        captureDraft();if(!draftMessage.trim().isEmpty())confirm(getString(R.string.message_reply_replace),prepare);else prepare.run();
    }

    private void updateMessages(){
        if(messageList==null||service==null)return;
        JSONArray messages=MessageJournal.history(Json.array(service.snapshot,"messages"));
        StringBuilder key=new StringBuilder(messages.toString()).append(service.accountEpoch());
        for(int i=0;i<messages.length();i++){JSONObject event=messages.optJSONObject(i);if(event!=null)key.append(lineLabel(service.messageLine(event.optString("line_id"))));}
        if(messageList.getChildCount()>0&&key.toString().equals(messageViewKey))return;
        messageViewKey=key.toString();messageList.removeAllViews();
        if(messages.length()==0){
            TextView empty=text(getString(R.string.no_conversations),13f);empty.setTextColor(UiKit.TEXT_SECONDARY);
            messageList.addView(empty);return;
        }
        for(int i=0;i<messages.length();i++){JSONObject event=messages.optJSONObject(i);if(event!=null)messageList.addView(messageRow(event,service,service.accountEpoch()));}
    }

    private void captureDraft(){
        if(number!=null)draftNumber=number.getText().toString();
        if(message!=null)draftMessage=message.getText().toString();
        if(routeChoice!=null)selectedRoute=routeChoice.getCheckedButtonId()==R.id.route_cellular?1:0;
        if(lineChoice!=null){JSONObject row=selectionSnapshot.optJSONObject(lineChoice.getSelectedItemPosition());if(row!=null){selectedLine=row.optString("id");selectedCard=row.optString("card_id");}}
    }

    @Override protected void onSaveInstanceState(Bundle state){
        captureDraft();state.putBoolean("compose_message",composingMessage);state.putInt("tab",tab);
        state.putString("incoming",focusIncoming);state.putString("number",draftNumber);state.putString("message",draftMessage);
        state.putString("line",selectedLine);state.putString("card",selectedCard);state.putInt("route",selectedRoute);
        state.putString("reply_peer",replyBannerPeer);super.onSaveInstanceState(state);
    }

    private void updateCapability(){
        if(capability==null||lineChoice==null)return;JSONObject line=selectionSnapshot.optJSONObject(lineChoice.getSelectedItemPosition());
        boolean connected=service!=null&&service.online(),ready=line!=null&&UiLabels.routeState(line,route(),tab==2,connected)==R.string.route_ready;
        capability.setText(!connected?R.string.connect_first:ready?(tab==2?R.string.transport_sms_ready:R.string.transport_call_ready):R.string.transport_unavailable);
        capability.setTextColor(!connected?UiLabels.WARNING:ready?UiLabels.OK:UiLabels.ERROR);
        JSONObject readiness=Json.object(Json.object(line,"operations"),route()+(tab==2?"_sms":"_call"));
        JSONArray blocked=Json.array(readiness,"blocked"),facts=Json.array(readiness,"facts");
        if(connected&&!ready)for(int i=0;i<Math.min(3,blocked.length());i++){
            String layer=blocked.optString(i);JSONObject reason=Json.obj("layer",layer);
            for(int j=0;j<facts.length();j++){JSONObject fact=facts.optJSONObject(j);if(fact!=null&&layer.equals(fact.optString("layer"))){reason=fact;break;}}
            capability.append("\n"+UiLabels.readinessReason(this,reason));
        }
        View action=findViewById(tab==2?R.id.message_send:R.id.call_dial);
        if(action!=null)action.setEnabled(connected&&ready&&(tab==2?!service.messageBusy():service.call==null));
    }

    private void updateSelection(){
        if(lineChoice==null)return;JSONObject prior=selectionSnapshot.optJSONObject(lineChoice.getSelectedItemPosition());
        String id=prior==null?selectedLine:prior.optString("id"),card=prior==null?selectedCard:prior.optString("card_id");
        JSONArray list=lines(),next=new JSONArray();ArrayList<String> labels=new ArrayList<>();int selected=-1;
        boolean online=service!=null&&service.online();
        for(int i=0;i<list.length();i++){JSONObject l=list.optJSONObject(i);if(l==null)continue;if(l.optString("id").equals(id)&&l.optString("card_id").equals(card))selected=next.length();next.put(l);labels.add(lineLabel(l)+"\n"+getString(UiLabels.routeState(l,"vowifi",tab==2,online))+" / "+getString(UiLabels.routeState(l,"cellular",tab==2,online)));}
        if(!id.isEmpty()&&selected<0){
            JSONObject retained=pinnedLine!=null&&id.equals(pinnedLine.optString("id"))&&card.equals(pinnedLine.optString("card_id"))?pinnedLine:prior;
            boolean truncated=service!=null&&service.snapshot.optBoolean("incomplete");
            if(retained!=null&&(truncated||pinnedLine==retained)){selected=next.length();next.put(retained);labels.add(lineLabel(retained)+" · "+getString(R.string.revalidate_line));}
            else{selected=next.length();next.put(Json.obj("id",id,"card_id",card,"enabled",false,"name",getString(R.string.line_unavailable)));labels.add(getString(R.string.line_unavailable));}
        }
        if(labels.isEmpty())labels.add(getString(R.string.no_lines));selectionSnapshot=next;
        if(!renderedLineLabels.equals(labels)||lineChoice.getAdapter()==null){renderedLineLabels.clear();renderedLineLabels.addAll(labels);lineChoice.setAdapter(lineAdapter(labels,next,online,tab==2,true));}
        int position=Math.max(0,selected);if(lineChoice.getSelectedItemPosition()!=position)lineChoice.setSelection(position);
        updateDirectoryStatus();
        updateCapability();
    }

    private void updateDirectoryStatus(){
        if(directoryStatus==null)return;
        JSONArray list=lines();
        int message=service==null||!service.online()?
            (service!=null&&service.connection.resource==R.string.link_upgrade?R.string.core_mobile_endpoint_required:R.string.directory_offline):
            list.length()==0?R.string.directory_empty:0;
        if(message==0){directoryStatus.setVisibility(View.GONE);return;}
        directoryStatus.setText(message);
        directoryStatus.setTextColor(message==R.string.core_mobile_endpoint_required?0xffb3261e:message==R.string.directory_offline?0xff9b5b00:0xff5b6875);
        directoryStatus.setVisibility(View.VISIBLE);
    }

    private ArrayAdapter<String> lineAdapter(ArrayList<String> labels,JSONArray rows,boolean online,boolean sms,boolean selectorHeader){
        return new ArrayAdapter<String>(this,android.R.layout.simple_spinner_item,android.R.id.text1,new ArrayList<>(labels)){
            private View row(int position,View reuse,boolean chevron){
                JSONObject line=rows.optJSONObject(position);
                if(line==null){TextView empty=text(getString(R.string.no_lines),14f);empty.setPadding(dp(12),dp(10),dp(12),dp(10));return empty;}
                LineStatusView view=reuse instanceof LineStatusView?(LineStatusView)reuse:new LineStatusView(MainActivity.this);
                view.bind(line,online,sms);view.setSelectorChrome(chevron);return view;
            }
            @Override public View getView(int position,View convert,ViewGroup parent){return row(position,convert,selectorHeader);}
            @Override public View getDropDownView(int position,View convert,ViewGroup parent){return row(position,convert,false);}
        };
    }

    private void styleAudioToggle(MaterialButton button,int icon){
        button.setText("");button.setIconResource(icon);button.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);button.setIconPadding(0);button.setIconSize(dp(22));button.setMinimumHeight(dp(46));
        int[][] states={new int[]{-android.R.attr.state_enabled},new int[]{android.R.attr.state_checked},new int[]{}};
        button.setIconTint(new ColorStateList(states,new int[]{0xff7b898f,0xff0c6b64,0xff244e63}));
        button.setBackgroundTintList(new ColorStateList(states,new int[]{0xffedf0f2,0xffdfefed,0xffffffff}));
    }

    private String callLineIdentity(RemoteCall call){return call.plan.lineName+"\n"+(call.plan.lineNumber.isEmpty()?getString(R.string.number_unavailable):call.plan.lineNumber)+" · "+UiLabels.cardSuffix(this,call.plan.card);}

    private void directoryDialog(){
        if(service==null){error(getString(R.string.connect_first));return;}
        LinearLayout box=new LinearLayout(this);box.setPadding(dp(14),dp(8),dp(14),dp(8));box.setOrientation(LinearLayout.VERTICAL);
        EditText query=new EditText(this);query.setHint(getString(R.string.search_line_hint));query.setSingleLine(true);
        query.setBackground(UiKit.rounded(this,UiKit.BG_PAGE,UiKit.STROKE_CARD,12,1));query.setPadding(dp(12),dp(10),dp(12),dp(10));
        box.addView(query);
        TextView result=text("",12.5f);result.setTextColor(UiKit.TEXT_SECONDARY);box.addView(result);
        ListView list=new ListView(this);list.setDividerHeight(dp(6));
        box.addView(list,new LinearLayout.LayoutParams(-1,dp(300)));
        LinearLayout btns=UiKit.horizontalRow(this,8,0);
        Button search=button(btns,getString(R.string.search),()->{});
        Button more=button(btns,getString(R.string.more),()->{});more.setEnabled(false);
        box.addView(btns);

        AlertDialog dialog=new AlertDialog.Builder(this).setTitle(getString(R.string.all_lines)).setView(box).setNegativeButton(R.string.cancel,null).create();
        ArrayList<JSONObject> found=new ArrayList<>();ArrayList<String> labels=new ArrayList<>();String[] after={""},searchText={""};long[] version={0};
        java.util.function.Consumer<Boolean> load=next->{long epoch=++version[0];if(!next){found.clear();labels.clear();after[0]="";searchText[0]=query.getText().toString();}
            search.setEnabled(false);more.setEnabled(false);AgentService owner=service;if(owner==null)return;
            owner.directory(searchText[0],after[0],page->{if(!dialog.isShowing()||version[0]!=epoch)return;JSONArray rows=Json.array(page,"lines");for(int i=0;i<rows.length();i++){JSONObject row=rows.optJSONObject(i);if(row!=null){found.add(row);labels.add(lineLabel(row));}}after[0]=page.optString("next_after");list.setAdapter(lineAdapter(labels,new JSONArray(found),owner.online(),tab==2,false));search.setEnabled(true);more.setEnabled(!after[0].isEmpty());result.setText(getString(R.string.line_count,found.size()));},failure->{if(!dialog.isShowing()||version[0]!=epoch)return;search.setEnabled(true);result.setText(failure);});};
        search.setOnClickListener(v->load.accept(false));more.setOnClickListener(v->load.accept(true));
        list.setOnItemClickListener((parent,view,index,rowID)->{JSONObject chosen=found.get(index);captureDraft();pinnedLine=chosen;replyBannerPeer="";selectedLine=chosen.optString("id");selectedCard=chosen.optString("card_id");lineChoice=null;dialog.dismiss();render();});
        dialog.show();load.accept(false);
    }

    private void readerPage(){
        LinearLayout infoCard=UiKit.card(this,UiKit.BG_TONAL_SLATE,UiKit.STROKE_TONAL_SLATE,14,12,10);
        TextView note=text(getString(R.string.optional_reader_note),12.5f);note.setTextColor(UiKit.TEXT_SECONDARY);
        infoCard.addView(note);
        content.addView(infoCard);

        LinearLayout statusCard=UiKit.surfaceCard(this);
        statusCard.addView(cardSectionTitle(R.string.home_readers_optional));
        readerSummary=text("",14.5f);readerSummary.setId(R.id.reader_status_summary);
        readerSummary.setTypeface(null,Typeface.BOLD);statusCard.addView(readerSummary);
        readerUsbState=text("",13f);readerUsbState.setId(R.id.reader_usb_state);statusCard.addView(readerUsbState);

        sharingButton=(MaterialButton)button(statusCard,getString(R.string.share),()->{if(service==null)return;if(service.sharing())service.shareReaders(false);else confirm(getString(R.string.consent_share),()->service.shareReaders(true));});
        sharingButton.setId(R.id.reader_share);
        content.addView(statusCard);

        LinearLayout devicesCard=UiKit.surfaceCard(this);
        usbPermissions=new LinearLayout(this);usbPermissions.setOrientation(LinearLayout.VERTICAL);devicesCard.addView(usbPermissions);
        readerItems=new LinearLayout(this);readerItems.setId(R.id.reader_items);readerItems.setOrientation(LinearLayout.VERTICAL);devicesCard.addView(readerItems);
        LinearLayout tools=UiKit.horizontalRow(this,8,0);
        button(tools,getString(R.string.refresh),()->{if(service!=null)service.refreshReaderMetadata();});
        button(tools,getString(R.string.help),()->error(getString(R.string.help_text)));
        devicesCard.addView(tools);
        content.addView(devicesCard);
        updateReaderPage();
    }

    private void updateReaderPage(){
        if(readerSummary==null)return;
        updateUsbReaderStatus(readerUsbState);
        if(service==null){readerSummary.setText(R.string.local_service_connecting);sharingButton.setEnabled(false);return;}
        ArrayList<UsbDevice> devices=attachedCcidReaders();UsbManager usb=getSystemService(UsbManager.class);int pending=pendingReaderCount();
        String readerStateText=!service.available()?(service.sharing()?getString(R.string.sharing_paused):getString(R.string.sharing_off)):
            service.sharing()&&!service.readerLinkOnline?service.readerConnection.render(this):
            service.sharing()?service.readerStatus.render(this):getString(devices.isEmpty()?R.string.sharing_off:R.string.reader_usb_not_shared);
        if(service.sharing()&&!service.readerLinkOnline&&!service.readerLinkDiagnostic().isEmpty())readerStateText+="\n"+service.readerLinkDiagnostic();
        boolean usbFault=service.readerUSBFailures.values().stream().anyMatch(failure->failure.resource!=R.string.reader_usb_recovering);
        readerSummary.setText(getString(R.string.reader_status_summary,readerStateText,devices.size(),pending));
        readerSummary.setTextColor(usbFault?UiLabels.ERROR:!service.readerUSBFailures.isEmpty()?UiLabels.WARNING:service.sharing()&&!service.readerLinkOnline?UiLabels.statusColor(service.readerConnection):pending>0?UiLabels.WARNING:UiLabels.statusColor(service.readerStatus));
        sharingButton.setText(service.sharing()?getString(R.string.stop_sharing):getString(R.string.share));
        sharingButton.setEnabled(!service.intentSaving()&&(service.available()||service.sharing()));
        StringBuilder key=new StringBuilder();
        for(UsbDevice device:devices)key.append(device.getDeviceId()).append(':').append(device.getVendorId()).append(':').append(device.getProductId()).append(':').append(usb.hasPermission(device)).append(':').append(service.readerAccessStatus(device)).append(':').append(service.readerAccessCanRequest(ReaderUsbAccess.key(device))).append(';');
        if(usbPermissions!=null&&!key.toString().equals(usbPermissionState)){
            usbPermissionState=key.toString();usbPermissions.removeAllViews();
            for(UsbDevice device:devices){boolean ccid=false;for(int i=0;i<device.getInterfaceCount();i++)ccid|=device.getInterface(i).getInterfaceClass()==11;if(!ccid||usb.hasPermission(device))continue;button(usbPermissions,getString(R.string.usb_permission)+" · "+device.getVendorId()+":"+device.getProductId(),()->{if(service!=null)service.requestReaderAccess(ReaderUsbAccess.key(device));}).setEnabled(service.readerAccessCanRequest(ReaderUsbAccess.key(device)));}
        }
        JSONArray readers=Json.array(service.readers(),"readers");String itemState=key+"|"+service.sharing()+"|"+service.available()+"|"+service.readerLinkOnline+"|"+readers;
        Map<String,UiText> failures=service.readerUSBFailures;
        for(UsbDevice device:devices){UiText failure=failures.get(usbReaderName(device));if(failure!=null)itemState+="|"+device.getDeviceId()+":"+failure.render(this);}
        if(itemState.equals(readerItemsState))return;readerItemsState=itemState;readerItems.removeAllViews();Set<String> scanned=new HashSet<>();
        for(int i=0;i<readers.length();i++){JSONObject row=readers.optJSONObject(i);if(row!=null)scanned.add(row.optString("reader_name"));}
        for(UsbDevice device:devices){String name=usbReaderName(device);if(scanned.contains(name))continue;
            int stateText=!usb.hasPermission(device)?service.readerAccessStatus(device):
                !service.available()?R.string.reader_usb_paused:
                !service.sharing()?R.string.reader_usb_not_shared:
                !service.readerLinkOnline?R.string.reader_usb_wait_link:R.string.reader_usb_wait_scan;
            UiText failure=failures.get(name);
            String description=failure!=null&&usb.hasPermission(device)&&service.available()&&service.sharing()?failure.render(this):getString(stateText);
            TextView pendingRow=text(getString(R.string.reader_usb_detected,device.getVendorId(),device.getProductId())+"\n"+description,14f);
            pendingRow.setTextColor(failure!=null&&failure.resource!=R.string.reader_usb_recovering?UiLabels.ERROR:UiLabels.WARNING);
            readerItems.addView(pendingRow);
        }
        for(int i=0;i<readers.length();i++){
            JSONObject reader=readers.optJSONObject(i);if(reader==null)continue;String card=reader.optString("card_id");JSONObject sim=Json.object(reader,"sim");
            String state=sim.optString("identity_state"),description=getString(state.equals("ready")?R.string.reader_identity_ready:state.equals("partial")?R.string.reader_identity_partial:state.equals("pin_required")?R.string.reader_identity_pin:R.string.reader_identity_unavailable);
            String details=reader.optString("reader_name")+" · "+UiLabels.middleIccid(card)+"\n"+description+"\n"+getString(R.string.reader_identity_local_only);
            if(!service.readerLinkOnline)details+="\n"+getString(R.string.reader_usb_wait_link);
            TextView row=text(details,14f);
            row.setTextColor(!service.readerLinkOnline?UiLabels.WARNING:state.equals("ready")?UiLabels.OK:state.equals("unavailable")?UiLabels.ERROR:UiLabels.WARNING);
            row.setOnClickListener(v->error(sim.optString("error_code",description)));readerItems.addView(row);
        }
    }

    private void updateUsbReaderStatus(TextView view){
        if(view==null)return;
        if(service==null){view.setText(R.string.local_service_connecting);view.setTextColor(UiLabels.NEUTRAL);return;}
        ArrayList<UsbDevice> devices=attachedCcidReaders();
        if(devices.isEmpty()){view.setText(R.string.reader_usb_none);view.setTextColor(UiLabels.NEUTRAL);return;}
        UsbManager usb=getSystemService(UsbManager.class);
        JSONArray readers=Json.array(service.readers(),"readers");
        Map<String,UiText> failures=service.readerUSBFailures;
        StringBuilder details=new StringBuilder();boolean fault=false,pending=false;
        for(UsbDevice device:devices){
            String name=usbReaderName(device);JSONObject matched=null;
            for(int i=0;i<readers.length();i++){JSONObject row=readers.optJSONObject(i);if(row!=null&&name.equals(row.optString("reader_name"))){matched=row;break;}}
            UiText failure=failures.get(name);String state;
            if(!usb.hasPermission(device)){state=getString(service.readerAccessStatus(device));pending=true;}
            else if(!service.available()){state=getString(R.string.reader_usb_paused);pending=true;}
            else if(!service.sharing()){state=getString(R.string.reader_usb_not_shared);pending=true;}
            else if(failure!=null){state=failure.render(this);if(failure.resource==R.string.reader_usb_recovering)pending=true;else fault=true;}
            else if(matched!=null){
                String identity=Json.object(matched,"sim").optString("identity_state");
                int label=identity.equals("ready")?R.string.reader_identity_ready:identity.equals("pin_required")?R.string.reader_identity_pin:identity.equals("partial")?R.string.reader_identity_partial:R.string.reader_identity_unavailable;
                state=getString(label)+" · "+UiLabels.cardSuffix(this,matched.optString("card_id"));
                pending|=!identity.equals("ready");
            }else{state=getString(service.readerLinkOnline?R.string.reader_usb_wait_scan:R.string.reader_usb_wait_link);pending=true;}
            if(service.available()&&service.sharing()&&!service.readerLinkOnline&&(matched!=null||failure!=null)){state+="\n"+getString(R.string.reader_usb_wait_link);pending=true;}
            if(details.length()>0)details.append("\n\n");
            details.append(getString(R.string.reader_usb_detected,device.getVendorId(),device.getProductId())).append("\n").append(state);
        }
        if(fault)details.append("\n").append(getString(R.string.reader_usb_reconnect_hint));
        view.setText(details);view.setTextColor(fault?UiLabels.ERROR:pending?UiLabels.WARNING:UiLabels.OK);
    }

    private void diagnostics(){
        AgentDiagnostics snapshot=AgentDiagnostics.capture(this,service);TextView body=text(snapshot.display(this),13.5f);body.setId(R.id.diagnostics_content);body.setTextIsSelectable(true);body.setPadding(dp(20),dp(12),dp(20),dp(12));
        ScrollView scroll=new ScrollView(this);scroll.addView(body);
        new AlertDialog.Builder(this).setTitle(R.string.diagnostics_title).setView(scroll).setNegativeButton(R.string.close,null)
            .setNeutralButton(R.string.refresh,(dialog,which)->diagnostics()).setPositiveButton(R.string.share_diagnostics,(dialog,which)->{
                Intent share=new Intent(Intent.ACTION_SEND).setType("text/plain").putExtra(Intent.EXTRA_TEXT,snapshot.share());startActivity(Intent.createChooser(share,getString(R.string.diagnostics)));
            }).show();
    }

    private void settingsPage(JSONObject c){
        LinearLayout connCard=UiKit.surfaceCard(this);
        connCard.addView(cardSectionTitle(R.string.connection_section));
        if(!c.optString("server").isEmpty()){
            TextView srv=text(c.optString("server"),15f);srv.setTypeface(null,Typeface.BOLD);connCard.addView(srv);
        }
        TextView tls=text(getString(c.optString("pin").isEmpty()?R.string.tls_system:R.string.tls_pinned),12.5f);
        tls.setTextColor(UiKit.TEXT_SECONDARY);connCard.addView(tls);
        MaterialButton gwBtn=tonalCommand(getString(R.string.gateway),0);
        gwBtn.setId(R.id.gateway_manage);
        gwBtn.setOnClickListener(v->{if(!c.optString("server").isEmpty())startActivity(new Intent(Intent.ACTION_VIEW,Uri.parse(c.optString("server"))));});
        LinearLayout.LayoutParams gwLp=new LinearLayout.LayoutParams(-1,-2);gwLp.topMargin=dp(8);
        connCard.addView(gwBtn,gwLp);
        content.addView(connCard);

        LinearLayout devCard=UiKit.surfaceCard(this);
        devCard.addView(cardSectionTitle(R.string.device_section));
        devCard.addView(text(AgentDiagnostics.version(this),14f));
        String revision=getString(R.string.source_revision);
        TextView rev=text(getString(R.string.revision_label,revision.equals("unknown")?getString(R.string.unknown):revision.substring(0,12)),12.5f);
        rev.setTextColor(UiKit.TEXT_SECONDARY);devCard.addView(rev);
        LinearLayout devBtns=UiKit.horizontalRow(this,8,0);
        button(devBtns,getString(R.string.diagnostics),this::diagnostics).setId(R.id.diagnostics_open);
        button(devBtns,getString(R.string.battery),()->{try{startActivity(new Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS));}catch(Exception e){startActivity(new Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS,Uri.parse("package:"+getPackageName())));}});
        devCard.addView(devBtns);
        content.addView(devCard);

        LinearLayout acctCard=UiKit.surfaceCard(this);
        acctCard.addView(cardSectionTitle(R.string.account_section));
        LinearLayout acctRow=UiKit.horizontalRow(this,4,0);
        button(acctRow,getString(R.string.sign_in_again),()->{if(service!=null&&service.accountBusy()){error(getString(R.string.account_busy));return;}cancelLogin();if(service!=null)service.prepareLogin();ConfigStore.intent(()->{try{new ConfigStore(this).update(current->{current.remove("token");current.remove("csrf");});runOnUiThread(()->{tab=0;reloadStorage();});}catch(Exception failure){runOnUiThread(()->error(getString(R.string.settings_save_failed)));}});}).setId(R.id.sign_in_again);
        button(acctRow,getString(R.string.forget_login),()->{if(loginProfile==null)loginProfile=LoginProfile.read(savedConfig,savedStorageEpoch);loginProfile.password="";loginProfile.remember=false;loginVersion++;setLoginBusy(false);persistLoginDraft(()->error(getString(R.string.password_forgotten)));}).setId(R.id.forget_login);
        acctCard.addView(acctRow);

        MaterialButton logoutBtn=(MaterialButton)button(acctCard,getString(R.string.logout),()->confirm(getString(R.string.logout_confirm),()->{cancelLogin();if(service!=null)service.logout(this::reloadStorage);}));
        logoutBtn.setId(R.id.logout);
        logoutBtn.setTextColor(UiLabels.ERROR);logoutBtn.setStrokeColor(ColorStateList.valueOf(UiKit.STROKE_ERROR));
        logoutBtn.setBackgroundTintList(ColorStateList.valueOf(UiKit.BG_ERROR));
        button(acctCard,getString(R.string.help),()->error(getString(R.string.help_text)));
        content.addView(acctCard);
    }

    private void updateState(){
        if(status==null)return;
        if(!storageLoaded||!storageError.isEmpty())return;
        if(activeHistoryDialog!=null&&(service==null||service.accountEpoch()!=historyAccountEpoch))closeHistory();
        String statusText=service==null?getString(R.string.local_service_connecting):service.connection.render(this);
        int statusCol=service==null?UiLabels.NEUTRAL:UiLabels.statusColor(service.connection);
        status.setText(statusText);
        UiKit.styleStatusPill(this,status,statusCol);

        String noticeText=service==null?"":service.notice.render(this);
        notice.setText(noticeText);
        notice.setVisibility(noticeText.isEmpty()?View.GONE:View.VISIBLE);
        if(!noticeText.isEmpty()){
            int nCol=service==null?UiLabels.NEUTRAL:UiLabels.statusColor(service.notice);
            notice.setTextColor(nCol);
            notice.setBackground(UiKit.rounded(this,nCol==UiLabels.ERROR?UiKit.BG_ERROR:nCol==UiLabels.OK?UiKit.BG_TONAL_TEAL:UiKit.BG_WARNING,
                nCol==UiLabels.ERROR?UiKit.STROKE_ERROR:nCol==UiLabels.OK?UiKit.STROKE_TONAL_TEAL:UiKit.STROKE_WARNING,12,1));
            notice.setPadding(dp(12),dp(8),dp(12),dp(8));
        }

        updateDirectoryStatus();updateCapability();updateReaderPage();updateReaderBadge();updateHomePage();updateMessageOperations();
        if(service==null){callSurfaceKey="";callBox.removeAllViews();return;}
        int availabilityLabel=service.available()?R.string.pause:R.string.resume;
        for(int id:new int[]{R.id.availability_toggle}){
            Button availability=findViewById(id);if(availability!=null){availability.setText(availabilityLabel);availability.setEnabled(!service.intentSaving());}
        }
        updateSelection();
        if(lastData!=service.snapshot){lastData=service.snapshot;if(tab==0){updateHomePage();}else{updateMessages();}}
        loadInbox(false);
        if(tab==1&&service.online()&&!recentCallsLoaded)loadInlineRecentCalls();

        RemoteCall current=service.call;
        updateToneDialog();
        boolean hasAudio=current!=null&&current.audio!=null&&!current.audio.closed;
        if(current!=renderedCall||hasAudio!=renderedAudioControls){
            callSurfaceKey="";
            if(current==null&&renderedCall!=null&&renderedCall.plan.incoming!=null)consumeIncoming(renderedCall.plan.mode,renderedCall.plan.incoming);
            renderedCall=current;renderedAudioControls=hasAudio;
            if(tab==1){render();return;}
        }
        if(hasAudio){
            MaterialButton mute=findViewById(R.id.call_mute),speaker=findViewById(R.id.call_speaker);View dtmf=findViewById(R.id.call_dtmf);
            if(mute!=null){boolean checked=current.audio.muted;mute.setChecked(checked);mute.setIconResource(checked?R.drawable.ic_mdd_mic_off:R.drawable.ic_mdd_mic);mute.setContentDescription(getString(checked?R.string.unmute:R.string.mute));mute.setTooltipText(mute.getContentDescription());}
            if(speaker!=null){boolean checked=current.audio.speakerEnabled();speaker.setChecked(checked);speaker.setIconResource(checked?R.drawable.ic_mdd_volume_up:R.drawable.ic_mdd_hearing);speaker.setContentDescription(getString(checked?R.string.earpiece:R.string.speaker));speaker.setTooltipText(speaker.getContentDescription());}
            if(dtmf!=null)dtmf.setEnabled(current.audio.active);
        }
        if(current!=null){
            String callState=current.state.render(this),audioState=current.audio==null?getString(R.string.audio_off):current.audio.description().render(this);
            if(callAudioDetails!=null){callAudioDetails.setText(audioState);callAudioDetails.setTextColor(current.audio==null?UiLabels.WARNING:UiLabels.statusColor(current.audio.description()));callAudioDetails.setVisibility(audioState.isEmpty()?View.GONE:View.VISIBLE);}
            String key="active:"+current.plan.operation+":"+tab+":"+callState+":"+audioState;if(key.equals(callSurfaceKey))return;callSurfaceKey=key;callBox.removeAllViews();
            if(tab==1)return;
            LinearLayout summary=UiKit.card(this,UiKit.BG_TONAL_TEAL,UiKit.STROKE_TONAL_TEAL,12,10,8);
            summary.setOrientation(LinearLayout.HORIZONTAL);summary.setGravity(Gravity.CENTER_VERTICAL);
            String identity=callLineIdentity(current);
            String compactIdentity=(current.plan.lineNumber.isEmpty()?UiLabels.cardSuffix(this,current.plan.card):current.plan.lineNumber)+" · "+current.plan.number+" · "+UiLabels.transport(this,current.plan.mode);
            LinearLayout details=new LinearLayout(this);details.setOrientation(LinearLayout.VERTICAL);
            TextView who=text(compactIdentity,12f);who.setSingleLine(true);who.setEllipsize(TextUtils.TruncateAt.END);details.addView(who);
            TextView detail=text(callState,13.5f);detail.setTypeface(null,Typeface.BOLD);detail.setTextColor(UiLabels.statusColor(current.state));detail.setMaxLines(2);detail.setEllipsize(TextUtils.TruncateAt.END);details.addView(detail);
            detail.setOnClickListener(v->{tab=1;render();});
            who.setOnClickListener(v->detail.performClick());
            summary.addView(details,new LinearLayout.LayoutParams(0,-2,1));
            MaterialButton endCall=command(getString(R.string.hangup));endCall.setId(R.id.call_hangup);
            endCall.setTextColor(0xffffffff);endCall.setStrokeWidth(0);endCall.setBackgroundTintList(ColorStateList.valueOf(0xffb3261e));
            endCall.setOnClickListener(v->current.hangup());
            LinearLayout.LayoutParams endLp=new LinearLayout.LayoutParams(-2,-2);endLp.setMarginStart(dp(8));
            summary.addView(endCall,endLp);
            callBox.addView(summary);return;
        }
        JSONArray rows=Json.array(service.snapshot,service.snapshot.has("incoming_lines")?"incoming_lines":"lines");
        for(int i=0;i<rows.length();i++){JSONObject line=rows.optJSONObject(i);if(line==null)continue;
            JSONObject vowifi=line.optJSONObject("incoming"),cell=line.optJSONObject("cellular_incoming");
            if(vowifi!=null&&(focusIncoming.isEmpty()||focusIncoming.equals("call:"+vowifi.optString("call_id")))){updateIncomingSurface(line,"vowifi",vowifi);return;}
            if(cell!=null&&cell.optBoolean("actionable")&&(focusIncoming.isEmpty()||focusIncoming.equals("cell:"+cell.optString("incoming_event_id")))){updateIncomingSurface(line,"cellular",cell);return;}
        }
        String empty="empty:"+focusIncoming+":"+service.snapshot.optBoolean("incoming_more");if(empty.equals(callSurfaceKey))return;callSurfaceKey=empty;callBox.removeAllViews();
        if(!focusIncoming.isEmpty())callBox.addView(text(getString(R.string.incoming_changed),13.5f));
        if(service.snapshot.optBoolean("incoming_more")||!focusIncoming.isEmpty())button(callBox,getString(R.string.all_incoming),this::incomingDialog);
    }

    private void incomingDialog(){
        if(service==null)return;AgentService owner=service;LinearLayout box=new LinearLayout(this);box.setOrientation(LinearLayout.VERTICAL);box.setPadding(dp(14),dp(8),dp(14),dp(8));
        TextView st=text("",13.5f);box.addView(st);ListView list=new ListView(this);box.addView(list,new LinearLayout.LayoutParams(-1,dp(280)));
        Button more=command(getString(R.string.more_incoming));box.addView(more);
        AlertDialog dialog=new AlertDialog.Builder(this).setTitle(getString(R.string.all_incoming)).setView(box).setNegativeButton(R.string.close,null).create();
        ArrayList<JSONObject> rows=new ArrayList<>();ArrayList<String> labels=new ArrayList<>();String[] after={""};
        Runnable load=()->{more.setEnabled(false);owner.incomingPage(after[0],page->{if(!dialog.isShowing())return;JSONArray items=Json.array(page,"lines");for(int i=0;i<items.length();i++){JSONObject line=items.optJSONObject(i);if(line!=null){for(String field:new String[]{"incoming","cellular_incoming"}){JSONObject event=line.optJSONObject(field);if(event!=null){rows.add(Json.obj("line",line,"mode",field.equals("incoming")?"vowifi":"cellular","event",event));labels.add(lineLabel(line)+" · "+event.optString("caller",event.optString("number")));}}}}after[0]=page.optString("next_after");list.setAdapter(new ArrayAdapter<>(this,android.R.layout.simple_list_item_1,labels));st.setText(getString(R.string.incoming_count,rows.size()));more.setEnabled(!after[0].isEmpty());},failure->{if(dialog.isShowing()){st.setText(failure);more.setEnabled(true);}});};
        list.setOnItemClickListener((parent,view,index,id)->{JSONObject row=rows.get(index),line=Json.object(row,"line"),event=Json.object(row,"event");String mode=row.optString("mode");new AlertDialog.Builder(this).setTitle(lineLabel(line)).setMessage(event.optString("caller",event.optString("number"))).setPositiveButton(R.string.answer,(d,w)->startCall(line,mode,"",event)).setNeutralButton(R.string.reject,(d,w)->rejectIncoming(line,mode,event)).setNegativeButton(R.string.cancel,null).show();});
        more.setOnClickListener(v->load.run());dialog.show();load.run();
    }

    private void consumeIncoming(String mode,JSONObject call){String key=mode.equals("cellular")?"cell:"+call.optString("incoming_event_id"):"call:"+call.optString("call_id");if(focusIncoming.equals(key)||focusIncoming.equals("all"))focusIncoming="";}
    private void updateIncomingSurface(JSONObject line,String mode,JSONObject call){String key=Json.obj("owner",service.accountEpoch(),"line",line.optString("id"),"card",line.optString("card_id"),"enabled",line.optBoolean("enabled"),"mode",mode,"call",call).toString();if(key.equals(callSurfaceKey))return;callSurfaceKey=key;callBox.removeAllViews();incoming(line,mode,call);}
    private void rejectIncoming(JSONObject line,String mode,JSONObject call){if(service!=null)service.reject(line,mode,call,()->{if(isDestroyed())return;consumeIncoming(mode,call);updateState();});}

    private void incoming(JSONObject line,String mode,JSONObject call){
        LinearLayout incCard=UiKit.card(this,UiKit.BG_TONAL_TEAL,0xff0c6b64,14,12,8);
        TextView badge=text(getString(R.string.incoming_call)+" · "+UiLabels.transport(this,mode),12.5f);
        badge.setTypeface(null,Typeface.BOLD);badge.setTextColor(UiLabels.OK);incCard.addView(badge);
        TextView caller=text(call.optString("caller",call.optString("number")),19f);
        caller.setTypeface(null,Typeface.BOLD);incCard.addView(caller);
        TextView targetLine=text(lineLabel(line).replace('\n',' '),12f);targetLine.setTextColor(UiKit.TEXT_SECONDARY);
        incCard.addView(targetLine);
        LinearLayout row=UiKit.horizontalRow(this,8,0);
        MaterialButton ans=tonalCommand(getString(R.string.answer),R.drawable.ic_mdd_call);
        ans.setId(R.id.call_answer);ans.setBackgroundTintList(ColorStateList.valueOf(UiLabels.OK));
        ans.setTextColor(0xffffffff);ans.setIconTint(ColorStateList.valueOf(0xffffffff));ans.setStrokeWidth(0);
        ans.setOnClickListener(v->startCall(line,mode,"",call));
        UiKit.addWeighted(row,ans,0);
        MaterialButton rej=command(getString(R.string.reject));
        rej.setId(R.id.call_reject);rej.setTextColor(UiLabels.ERROR);
        rej.setStrokeColor(ColorStateList.valueOf(UiKit.STROKE_ERROR));
        rej.setBackgroundTintList(ColorStateList.valueOf(0xffffffff));
        rej.setOnClickListener(v->rejectIncoming(line,mode,call));
        UiKit.addWeighted(row,rej,8);
        incCard.addView(row);
        callBox.addView(incCard);
    }
}
