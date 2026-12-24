package com.lovitus.mddagent;

import android.app.Service;
import android.app.UiAutomation;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.os.IBinder;
import android.os.SystemClock;
import android.view.View;
import android.view.accessibility.AccessibilityNodeInfo;
import android.widget.EditText;
import android.widget.TextView;
import androidx.test.core.app.ActivityScenario;
import androidx.test.core.app.ApplicationProvider;
import androidx.test.ext.junit.runners.AndroidJUnit4;
import androidx.test.platform.app.InstrumentationRegistry;
import com.lovitus.mddagent.local.LocalHistoryStore;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import okhttp3.Response;
import okhttp3.WebSocket;
import okhttp3.WebSocketListener;
import okhttp3.mockwebserver.*;
import okhttp3.tls.*;
import org.json.*;
import org.junit.Test;
import org.junit.runner.RunWith;
import java.io.File;
import java.util.*;
import java.util.concurrent.*;
import java.util.concurrent.atomic.*;
import static org.junit.Assert.*;

/** PR #12 counterexamples. Runs against the unchanged baseline too; no real SIM or SMS. */
@RunWith(AndroidJUnit4.class)
public class ReviewRegressionTest {
    private final Context context=ApplicationProvider.getApplicationContext();

    @Test public void confirmedFailedSubmissionsRemainResolvedAcrossReopenAndCapacity()throws Exception{
        JSONObject line=Json.obj("id","line","card_id","card");
        char[] body=new char[2048];Arrays.fill(body,'x');
        for(boolean failureFirst:new boolean[]{false,true}){
            JSONObject config=new JSONObject();
            for(int i=0;i<128;i++){
                String id="message-"+i;
                MessageJournal.begin(config,"owner",id,line,"vowifi","+15550100123",new String(body));
                JSONArray failed=new JSONArray().put(Json.obj("line_id","line","message_id",id,"transport","vowifi","kind","delivery","part",1,"state","failed","error","RP cause 38"));
                if(failureFirst)MessageJournal.observe(config,"owner",failed);
                MessageJournal.response(config,"owner",id,Json.obj("message_id",id,"operation_id",id,"accepted",true,"code","sent"));
                MessageJournal.observe(config,"owner",failed);
            }
            config=new JSONObject(config.toString());
            JSONObject retained=MessageJournal.find(config,"owner","message-127");
            assertEquals("failure_observed",retained.getString("state"));
            assertEquals("RP cause 38",retained.getString("failure_detail"));
            assertTrue("N1: delivery failure must not erase whole-submission confirmation",MessageJournal.resolved(retained));
            MessageJournal.begin(config,"owner","new-intent",line,"vowifi","+15550100123","new body");
            assertEquals(128,config.getJSONArray("message_operations").length());
            assertFalse(MessageJournal.resolved(MessageJournal.find(config,"owner","new-intent")));
        }
        JSONObject old=Json.obj("scope","owner","operation_id","legacy","message_id","legacy","line_id","line","transport","vowifi","state","submitted");
        JSONObject migration=Json.obj("message_operations",new JSONArray().put(old));
        MessageJournal.observe(migration,"owner",new JSONArray().put(Json.obj("line_id","line","message_id","legacy","transport","vowifi","kind","delivery","state","failed")));
        assertTrue(MessageJournal.resolved(MessageJournal.find(migration,"owner","legacy")));
        for(String state:new String[]{"failure_observed","submission_observed","unknown"}){
            JSONObject unknown=new JSONObject();
            JSONObject legacy=new JSONObject(old.toString());legacy.remove("submission_state");legacy.put("state",state);
            unknown.put("message_operations",new JSONArray().put(legacy));
            MessageJournal.observe(unknown,"owner",new JSONArray().put(Json.obj("line_id","line","message_id","legacy","transport","vowifi","kind","submitted","state","accepted")));
            assertFalse("Part receipts cannot reconstruct a lost whole response",MessageJournal.resolved(MessageJournal.find(unknown,"owner","legacy")));
        }
        assertFalse(MessageJournal.resolved(Json.obj("state","submitted","submission_state","future-format")));
        JSONObject full=new JSONObject();
        for(int i=0;i<128;i++)MessageJournal.begin(full,"owner","unknown-"+i,line,"vowifi");
        try{MessageJournal.begin(full,"owner","overflow",line,"vowifi");fail("Unknown submissions must remain protected");}catch(IllegalStateException expected){assertEquals(128,full.getJSONArray("message_operations").length());}
    }

    @Test public void historyWithoutCardRequiresSelectionAndRechecksAfterConfirmation()throws Exception{
        ConfigStore store=new ConfigStore(context);store.clear();
        HeldCertificate certificate=new HeldCertificate.Builder().addSubjectAlternativeName("localhost").build();
        AtomicReference<String> card=new AtomicReference<>("card-B");AtomicInteger posts=new AtomicInteger();
        CountDownLatch linked=new CountDownLatch(1);
        JSONObject event=Json.obj("line_id","line","message_id","received-on-A","kind","received","sender","+15550100999","transport","vowifi","body","old message","received_at","2026-09-27T00:00:00Z");
        assertFalse("Keep the actual history contract",event.has("card_id"));
        try(MockWebServer gateway=new MockWebServer()){
            gateway.useHttps(new HandshakeCertificates.Builder().heldCertificate(certificate).build().sslSocketFactory(),false);
            gateway.setDispatcher(new okhttp3.mockwebserver.Dispatcher(){
                private JSONObject line(){return Json.obj("id","line","line_id","line","name","Current fixture SIM","card_id",card.get(),"enabled",true,"sim",Json.obj("msisdn","+15550100123"),"operations",Json.obj("vowifi_sms",Json.obj("ready",true)));}
                @Override public MockResponse dispatch(RecordedRequest request){
                    if(!"GET".equals(request.getMethod()))posts.incrementAndGet();
                    String path=request.getPath();
                    if(path.equals("/v1/mobile/ws"))return new MockResponse().withWebSocketUpgrade(new WebSocketListener(){@Override public void onOpen(WebSocket socket,Response response){socket.send(Json.obj("type","mobile.snapshot","schema_version",1,"sequence",1,"data",Json.obj("lines",new JSONArray().put(line()),"messages",new JSONArray().put(event),"incoming_lines",new JSONArray(),"cellular_calls",new JSONArray())).toString());linked.countDown();}});
                    if(path.equals("/api/auth/status"))return json(Json.obj("authenticated",true,"username","fixture-admin","token","fixture-session","csrf","fixture-csrf"));
                    if(path.equals("/v1/catalog/lines")||path.equals("/v1/lines"))return json(Json.obj("lines",new JSONArray().put(line())));
                    if(path.equals("/v1/catalog/lines/line")||path.equals("/v1/lines/line"))return json(line());
                    return new MockResponse().setResponseCode(404).setBody("{}");
                }
            });gateway.start();
            store.save(Json.obj("server",gateway.url("/").toString().replaceAll("/$",""),"pin",Json.sha(certificate.certificate().getEncoded()),"token","fixture-session","csrf","fixture-csrf","available",true));
            try(ActivityScenario<MainActivity> scene=ActivityScenario.launch(MainActivity.class)){
                assertTrue(linked.await(10,TimeUnit.SECONDS));
                click(scene,R.id.tab_messages);scene.onActivity(a->{int id=context.getResources().getIdentifier("message_compose","id",context.getPackageName());if(id!=0&&a.findViewById(id)!=null)a.findViewById(id).performClick();});await(scene,a->a.findViewById(R.id.message_reply)!=null);
                scene.onActivity(a->{TextView identity=a.findViewById(R.id.message_history_identity);assertNotNull("N2: historical identity must be distinguished from the current SIM",identity);assertTrue(identity.getText().toString().contains(context.getString(R.string.message_historical_card_unknown)));((EditText)a.findViewById(R.id.message_body)).setText("keep my draft");});
                click(scene,R.id.message_reply);waitText(context.getString(R.string.message_reply_choose));clickText("Current fixture SIM");
                confirmSelectionIfPresent();
                // Rebind while the user is reading the first confirmation.
                card.set("card-C");dialogButton(true);dialogButton(true);
                waitText(context.getString(R.string.message_reply_unavailable));dialogButton(true);
                scene.onActivity(a->assertEquals("keep my draft",((EditText)a.findViewById(R.id.message_body)).getText().toString()));
                assertEquals(0,posts.get());
                click(scene,R.id.message_reply);waitText(context.getString(R.string.message_reply_choose));clickText("Current fixture SIM");confirmSelectionIfPresent();dialogButton(true);dialogButton(true);
                await(scene,a->((EditText)a.findViewById(R.id.message_body)).getText().length()==0);
                scene.onActivity(a->assertEquals("+15550100999",((EditText)a.findViewById(R.id.dial_number)).getText().toString()));
                assertEquals("Reply only prepares a new intent; never sends",0,posts.get());
            }finally{stopAgent();}
        }finally{new ConfigStore(context).clear();}
    }

    @Test public void interruptedFirstWriteHasCancelableArchivedPausedRecovery()throws Exception{
        AndroidStateIO files=new AndroidStateIO();File base=new File(context.getNoBackupFilesDir(),"private-state-v1");
        ConfigStore store=new ConfigStore(context);store.clear();store.save(Json.obj("fixture","original"));
        byte[] original=files.read(base);File owned=new File(base+".owned"),staged=new File(base+".new"),marker=new File(base+".reset");
        byte[] originalMarker=marker.exists()?files.read(marker):null;
        try{
            for(String shape:new String[]{"key-only","marker-only","partial-new"}){
                stopAgent();remove(base);remove(owned);remove(staged);remove(marker);
                if(!shape.equals("key-only"))files.writeSynced(owned,new byte[]{1});
                if(shape.equals("partial-new"))files.writeSynced(staged,new byte[]{1,2,3});
                assertFalse(shape+": no late writer may restore base",base.exists());
                assertEquals(shape+": ownership marker",!shape.equals("key-only"),owned.exists());
                assertEquals(shape+": staged candidate",shape.equals("partial-new"),staged.exists());
                try(ActivityScenario<MainActivity> scene=ActivityScenario.launch(MainActivity.class)){
                    await(scene,a->a.findViewById(R.id.storage_reset)!=null);
                    click(scene,R.id.storage_reset);dialogButton(false);
                    assertFalse("Cancel cannot initialize state",base.exists());
                    click(scene,R.id.storage_reset);dialogButton(true);dialogButton(false);
                    assertFalse("Second confirmation can also be cancelled",base.exists());
                    click(scene,R.id.storage_reset);dialogButton(true);dialogButton(true);
                    await(scene,a->a.isStorageLoaded()&&a.storageError().isEmpty()&&a.findViewById(R.id.storage_reset)==null&&a.findViewById(R.id.gateway_status)!=null);
                    click(scene,R.id.gateway_status);
                    await(scene,a->a.findGatewayHubView(R.id.connect_gateway)!=null);
                    JSONObject fresh=new ConfigStore(context).load();
                    assertFalse(fresh.optBoolean("available",true));assertFalse(fresh.optBoolean("share",true));assertFalse(fresh.has("token"));
                    File archive=new File(context.getNoBackupFilesDir(),fresh.getString("retained_recovery_archive"));
                    assertTrue(new File(archive,"manifest.json").isFile());
                    if(shape.equals("partial-new"))assertArrayEquals(new byte[]{1,2,3},files.read(new File(archive,"1-private-state-v1.new")));
                    if(!shape.equals("key-only"))assertArrayEquals(new byte[]{1},files.read(new File(archive,"2-private-state-v1.owned")));
                    JSONObject manifest=new JSONObject(new String(files.read(new File(archive,"manifest.json")),java.nio.charset.StandardCharsets.UTF_8));
                    assertFalse(manifest.getJSONArray("files").getJSONObject(0).getBoolean("present"));
                    ConfigStore cleared=new ConfigStore(context);cleared.clear();
                    assertEquals(archive.getName(),cleared.load().getString("retained_recovery_archive"));
                }
            }
            stopAgent();remove(base);remove(owned);remove(staged);remove(marker);
            try(ActivityScenario<MainActivity> scene=ActivityScenario.launch(MainActivity.class)){
                click(scene,R.id.storage_reset);dialogButton(true);
                files.writeSynced(owned,new byte[]{7});
                dialogButton(true);await(scene,a->a.findViewById(R.id.storage_reset)!=null);
                assertFalse("Changed confirmation material must not be overwritten",base.exists());
                assertArrayEquals(new byte[]{7},files.read(owned));

                click(scene,R.id.storage_reset);dialogButton(true);
                CountDownLatch entered=new CountDownLatch(1),release=new CountDownLatch(1);
                Future<?> gate=ConfigStore.intent(()->{entered.countDown();try{assertTrue(release.await(10,TimeUnit.SECONDS));}catch(InterruptedException e){throw new AssertionError(e);}});
                assertTrue(entered.await(10,TimeUnit.SECONDS));
                Future<?> late;
                try{
                    dialogButton(true);
                    // This writer is admitted before reset, but constructs its store afterwards.
                    late=ConfigStore.intent(()->new ConfigStore(context).save(Json.obj("token","stale-login")));
                }finally{release.countDown();}
                gate.get(10,TimeUnit.SECONDS);
                try{late.get(10,TimeUnit.SECONDS);fail("Pre-reset queued writer must not resurrect credentials");}catch(ExecutionException expected){assertTrue(expected.getCause() instanceof IllegalStateException);}
                await(scene,a->a.isStorageLoaded()&&a.storageError().isEmpty()&&a.findViewById(R.id.storage_reset)==null&&a.findViewById(R.id.gateway_status)!=null);
                click(scene,R.id.gateway_status);
                await(scene,a->a.findGatewayHubView(R.id.connect_gateway)!=null);
                assertFalse(new ConfigStore(context).load().has("token"));
                try{store.save(Json.obj("token","stale-instance"));fail("Old store must not write after reset");}catch(IllegalStateException expected){assertFalse(new ConfigStore(context).load().has("token"));}
            }
            stopAgent();
            ConfigStore current=new ConfigStore(context);
            current.update(saved->saved.put("message_operations",new JSONArray().put(Json.obj("operation_id","unknown","state","failure_observed"))));
            File backup=new File(base+".bak");files.writeSynced(backup,files.read(base));files.writeSynced(base,new byte[]{3});
            try(ActivityScenario<MainActivity> scene=ActivityScenario.launch(MainActivity.class)){
                click(scene,R.id.storage_reset);waitText(context.getString(R.string.storage_reset_blocked));dialogButton(true);
                assertArrayEquals(new byte[]{3},files.read(base));
                assertTrue("Known unresolved material must survive",backup.isFile());
            }finally{stopAgent();remove(backup);}
        }finally{stopAgent();remove(staged);remove(marker);files.writeSynced(owned,new byte[]{1});files.writeSynced(base,original);if(originalMarker!=null)files.writeSynced(marker,originalMarker);new ConfigStore(context).retry();new ConfigStore(context).clear();}
    }

    @Test public void rebuiltActivityCannotRestorePreResetCredentialDraft()throws Exception{
        stopAgent();ConfigStore store=new ConfigStore(context);store.clear();
        store.save(Json.obj("login_profile",Json.obj("server","https://gateway.example","username","old-user","password","old-fixture-password","remember",true,"enrollment_origin","https://gateway.example","agent_id","old-reader","agent_token","old-fixture-reader-token")));
        File base=new File(context.getNoBackupFilesDir(),"private-state-v1");AndroidStateIO files=new AndroidStateIO();
        byte[] original=files.read(base);File marker=new File(base+".reset");byte[] originalMarker=marker.exists()?files.read(marker):null;
        try(ActivityScenario<MainActivity> scene=ActivityScenario.launch(MainActivity.class)){
            await(scene,a->a.isStorageLoaded()&&a.storageError().isEmpty()&&a.findViewById(R.id.gateway_status)!=null);
            click(scene,R.id.gateway_status);
            await(scene,a->a.findGatewayHubView(R.id.gateway_password)!=null);
            scene.recreate();await(scene,a->a.findGatewayHubView(R.id.gateway_password)!=null);
            scene.onActivity(a->assertEquals("Ordinary recreation keeps the valid draft","old-fixture-password",((EditText)a.findGatewayHubView(R.id.gateway_password)).getText().toString()));
            scene.moveToState(androidx.lifecycle.Lifecycle.State.CREATED);
            ConfigStore.intent(()->{}).get(10,TimeUnit.SECONDS);
            files.writeSynced(base,new byte[]{3});
            scene.moveToState(androidx.lifecycle.Lifecycle.State.RESUMED);
            click(scene,R.id.storage_reset);dialogButton(true);
            CountDownLatch entered=new CountDownLatch(1),release=new CountDownLatch(1);
            Future<?> barrier=ConfigStore.intent(()->{entered.countDown();try{assertTrue(release.await(10,TimeUnit.SECONDS));}catch(InterruptedException e){throw new AssertionError(e);}});
            assertTrue(entered.await(10,TimeUnit.SECONDS));
            try{dialogButton(true);scene.recreate();}finally{release.countDown();}
            barrier.get(10,TimeUnit.SECONDS);ConfigStore.intent(()->{}).get(10,TimeUnit.SECONDS);
            // A read admitted before reset may be correctly rejected. Retry from the new UI owner.
            AtomicBoolean retry=new AtomicBoolean();
            await(scene,a->a.findViewById(R.id.storage_reset)!=null||(a.isStorageLoaded()&&a.storageError().isEmpty()&&a.findViewById(R.id.gateway_status)!=null));
            scene.onActivity(a->retry.set(a.findViewById(R.id.storage_reset)!=null));
            if(retry.get())clickText(context.getString(R.string.storage_retry));
            await(scene,a->a.isStorageLoaded()&&a.storageError().isEmpty()&&a.findViewById(R.id.gateway_status)!=null);
            scene.onActivity(a->{if(a.findGatewayHubView(R.id.gateway_password)==null)a.findViewById(R.id.gateway_status).performClick();});
            await(scene,a->a.findGatewayHubView(R.id.gateway_password)!=null);
            scene.onActivity(a->{
                assertEquals("N3: reset invalidates retained credentials","",((EditText)a.findGatewayHubView(R.id.gateway_password)).getText().toString());
                assertEquals("",((EditText)a.findGatewayHubView(R.id.gateway_username)).getText().toString());
            });
            scene.moveToState(androidx.lifecycle.Lifecycle.State.CREATED);
            ConfigStore.intent(()->{}).get(10,TimeUnit.SECONDS);
            JSONObject fresh=new ConfigStore(context).load(),draft=Json.object(fresh,"login_profile");
            assertEquals("",draft.optString("password"));assertEquals("",draft.optString("agent_token"));
            assertFalse(fresh.optBoolean("available"));assertFalse(fresh.optBoolean("share"));
        }finally{stopAgent();remove(new File(base+".new"));remove(marker);files.writeSynced(base,original);if(originalMarker!=null)files.writeSynced(marker,originalMarker);new ConfigStore(context).retry();new ConfigStore(context).clear();}
    }

    @Test public void storageIntentAdmissionDoesNotBlockTheMainThread()throws Exception{
        stopAgent();ConfigStore store=new ConfigStore(context);store.clear();
        CountDownLatch entered=new CountDownLatch(1),release=new CountDownLatch(1),uiProgress=new CountDownLatch(1);
        Future<?> writing=ConfigStore.intent(()->store.update(saved->{entered.countDown();assertTrue(release.await(10,TimeUnit.SECONDS));}));
        assertTrue(entered.await(10,TimeUnit.SECONDS));boolean responsive;
        try{
            android.os.Handler main=new android.os.Handler(android.os.Looper.getMainLooper());
            main.post(()->{new ConfigStore(context);ConfigStore.intent(()->{});main.post(uiProgress::countDown);});
            responsive=uiProgress.await(2,TimeUnit.SECONDS);
        }finally{release.countDown();}
        writing.get(10,TimeUnit.SECONDS);assertTrue(uiProgress.await(10,TimeUnit.SECONDS));
        ConfigStore.intent(()->{}).get(10,TimeUnit.SECONDS);
        assertTrue("N3: snapshot/admission must not wait for the disk writer lock",responsive);
    }

    @Test public void localVowifiServiceRecreationRestoresPersistedSessionAcrossUsbRetryAndRealForegroundService()throws Exception{
        stopAgent();
        AndroidStateIO files=new AndroidStateIO();
        File base=new File(context.getNoBackupFilesDir(),"private-state-v1");
        ConfigStore store=new ConfigStore(context);store.clear();store.save(Json.obj("available",false));
        byte[] original=files.read(base);
        File sessionFile=new File(context.getNoBackupFilesDir(),"local-vowifi-session-v1.json");
        File slotFile=new File(context.getNoBackupFilesDir(),"local-vowifi-session-v1.json.policy-slot");
        File dirtyFile=new File(context.getNoBackupFilesDir(),"local-vowifi-session-v1.json.policy-dirty");
        File incompleteFile=new File(context.getNoBackupFilesDir(),"local-vowifi-session-v1.json.policy-incomplete");
        ServiceConnection conn1=null;
        ServiceConnection conn=null;
        LocalVowifiController customLv=null;
        try{
            remove(slotFile);remove(dirtyFile);remove(incompleteFile);
            JSONObject legacyV339=Json.obj(
                "desired_registered",true,
                "reader_key","2ce3:9563",
                "desired_card_id","8944110000000002420",
                "manual_stop_reader_key","",
                "manual_stop_iccid","",
                "pending_policy_cards",new JSONArray(),
                "active_carrier_sessions",Json.obj("card:8944110000000002420","6482e3e06b5e4ca1bffc8e220d58f22c"),
                "committed_guard_txs",new JSONArray(),
                "carrier_holdoffs",new JSONObject(),
                "permanent_failures",new JSONObject()
            );
            files.writeSynced(sessionFile,legacyV339.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8));
            // Corrupt remote ConfigStore so START_STICKY null-intent recreation hits ConfigStore load failure!
            files.writeSynced(base,new byte[]{3});

            // Phase A: Real Android framework Service creation -> destroy -> recreation WITHOUT injecting
            // test doubles, verifying production AgentService.onCreate() -> initLocalAndArbiterServices()
            // loads the persisted legacy v339 session cleanly without Policy Journal Corrupt lockout.
            AtomicReference<AgentService> firstSvcRef=new AtomicReference<>();
            CountDownLatch firstConnected=new CountDownLatch(1);
            conn1=new ServiceConnection(){
                @Override public void onServiceConnected(ComponentName name,IBinder binder){
                    firstSvcRef.set(((AgentService.LocalBinder)binder).service());
                    firstConnected.countDown();
                }
                @Override public void onServiceDisconnected(ComponentName name){}
            };
            assertTrue(context.bindService(new Intent(context,AgentService.class),conn1,Context.BIND_AUTO_CREATE));
            assertTrue(firstConnected.await(5,TimeUnit.SECONDS));
            AgentService svc1=firstSvcRef.get();
            assertNotNull(svc1);
            assertNotNull("Production AgentService.onCreate() must initialize LocalVowifiController",svc1.localVowifi());
            assertFalse("Production onCreate() must NOT lock legacy v339 session as policyStorageUnrecoverable",
                svc1.localVowifi().state().policyStorageUnrecoverable);
            assertTrue("Production onCreate() must preserve persisted desired_registered intent",
                svc1.localVowifi().state().desiredRegistered);

            context.unbindService(conn1);
            conn1=null;
            context.stopService(new Intent(context,AgentService.class));
            java.lang.reflect.Field destroyedField=AgentService.class.getDeclaredField("destroyed");
            destroyedField.setAccessible(true);
            long destroyDeadline=SystemClock.elapsedRealtime()+5000L;
            while(!destroyedField.getBoolean(svc1)&&SystemClock.elapsedRealtime()<destroyDeadline){
                SystemClock.sleep(50L);
                InstrumentationRegistry.getInstrumentation().waitForIdleSync();
            }
            assertTrue("First AgentService instance must be destroyed by Android framework before recreation",
                destroyedField.getBoolean(svc1));

            // Re-seed legacy JSON simulating unclean kill before unregister, then bind a brand-new Service instance.
            files.writeSynced(sessionFile,legacyV339.toString().getBytes(java.nio.charset.StandardCharsets.UTF_8));
            AtomicReference<AgentService> boundSvc=new AtomicReference<>();
            CountDownLatch connected=new CountDownLatch(1);
            conn=new ServiceConnection(){
                @Override public void onServiceConnected(ComponentName name,IBinder binder){
                    boundSvc.set(((AgentService.LocalBinder)binder).service());
                    connected.countDown();
                }
                @Override public void onServiceDisconnected(ComponentName name){}
            };
            assertTrue(context.bindService(new Intent(context,AgentService.class),conn,Context.BIND_AUTO_CREATE));
            assertTrue(connected.await(5,TimeUnit.SECONDS));
            AgentService svc=boundSvc.get();
            assertNotNull(svc);
            assertNotSame("Android framework must construct a fresh AgentService instance",svc1,svc);
            assertFalse("Recreated production AgentService.onCreate() must stay healthy",
                svc.localVowifi().state().policyStorageUnrecoverable);
            assertTrue("Recreated production AgentService.onCreate() must retain desired_registered",
                svc.localVowifi().state().desiredRegistered);

            // Phase B: Real Service.startForeground() (API 28 + API 35 CONNECTED_DEVICE) + corrupted ConfigStore
            // START_STICKY null-intent handling + transient USB scan/attach retries on the recreated Service.
            FakeMddCoreBridge fakeBridge=new FakeMddCoreBridge();
            AtomicInteger scanAttempts=new AtomicInteger();
            AtomicInteger openAttempts=new AtomicInteger();
            AtomicReference<LocalVowifiController> ctrlRef=new AtomicReference<>();
            UsbReaderArbiter customArbiter=new UsbReaderArbiter(
                (key,reset)->{
                    if(openAttempts.incrementAndGet()==1){
                        throw new java.io.IOException("transient ccid power-on failure");
                    }
                    return new MockUsbCardTransport(key);
                },
                null,
                new UsbReaderArbiter.LocalOwnerHooks(){
                    @Override public void onLocalReaderAvailable(String key){
                        svc.io.execute(()->{
                            LocalVowifiController lv=ctrlRef.get();
                            if(lv!=null)lv.onLocalReaderAvailable(key);
                        });
                    }
                    @Override public void onTeardownLocalReader(String key,boolean forceEndCall){
                        LocalVowifiController lv=ctrlRef.get();
                        if(lv!=null)lv.unregisterForReader(key,forceEndCall);
                    }
                    @Override public boolean isLocalCallActive(String key){
                        LocalVowifiController lv=ctrlRef.get();
                        return lv!=null&&lv.isCallActiveForReader(key);
                    }
                }
            );
            customLv=new LocalVowifiController(context,customArbiter,fakeBridge,false,
                LocalHistoryStore.inMemory(),LocalProxyPoolStore.inMemory(),null,sessionFile);
            ctrlRef.set(customLv);
            assertFalse("Legacy v339 active_carrier_sessions must not lock policyStorageUnrecoverable",
                customLv.state().policyStorageUnrecoverable);
            assertTrue("Persisted desired_registered must survive reload",customLv.state().desiredRegistered);

            final LocalVowifiController finalLv=customLv;
            AtomicInteger startReturn=new AtomicInteger(-1);
            InstrumentationRegistry.getInstrumentation().runOnMainSync(()->{
                svc.setTestServices(UsbPreferences.inMemory(),customArbiter,null,finalLv);
                svc.setUsbInventoryHostForTest(()->{
                    if(scanAttempts.incrementAndGet()==1){
                        throw new RuntimeException("transient usb manager failure");
                    }
                    return Collections.singletonList(
                        new AgentService.AttachedCcidInfo("2ce3:9563","Alcorlink CCID",true,null));
                });
                svc.syncAttachedUsbWithArbiter(false);
                // Simulate Android START_STICKY null-intent recreation with real Service.startForeground()!
                startReturn.set(svc.onStartCommand(null,0,1));
            });
            assertEquals("START_STICKY null-intent recreation must keep START_STICKY for local VoWiFi",
                Service.START_STICKY,startReturn.get());

            long deadline=SystemClock.elapsedRealtime()+10000L;
            while(SystemClock.elapsedRealtime()<deadline){
                if(customLv.state().imsRegistered&&svc.isForeground()
                        &&svc.connectionResource()==R.string.settings_unavailable){
                    break;
                }
                SystemClock.sleep(100L);
            }
            assertTrue("Expected USB scan retry after initial failure",scanAttempts.get()>=3);
            assertTrue("Expected USB transport open retry after ERROR_RECOVERY",openAttempts.get()>=2);
            assertEquals("Remote ConfigStore load error should surface without killing local VoWiFi",
                R.string.settings_unavailable,svc.connectionResource());
            assertTrue("Real Android Service.startForeground() must keep AgentService foreground (including API 34+ CONNECTED_DEVICE)",
                svc.isForeground());
            assertFalse(customLv.state().policyStorageUnrecoverable);
            assertEquals(LocalVowifiController.RegistrationState.REGISTERED,customLv.state().registrationState);
            assertTrue("Persisted local VoWiFi session must auto-restore after START_STICKY recreation",
                customLv.state().imsRegistered);
        }finally{
            if(customLv!=null){try{customLv.unregister();}catch(Exception ignored){}}
            if(conn1!=null){try{context.unbindService(conn1);}catch(Exception ignored){}}
            if(conn!=null){try{context.unbindService(conn);}catch(Exception ignored){}}
            stopAgent();
            remove(slotFile);remove(dirtyFile);remove(incompleteFile);remove(sessionFile);
            files.writeSynced(base,original);
            new ConfigStore(context).retry();new ConfigStore(context).clear();
        }
    }

    private void stopAgent()throws Exception{
        context.stopService(new Intent(context,AgentService.class));
        InstrumentationRegistry.getInstrumentation().waitForIdleSync();
        // Activity.onStop persists the setup draft asynchronously. Drain it before corrupting fixtures.
        ConfigStore.intent(()->{}).get(10,TimeUnit.SECONDS);
        InstrumentationRegistry.getInstrumentation().waitForIdleSync();
    }
    private static void remove(File file)throws Exception{if(file.exists()&&!file.delete())throw new java.io.IOException("Cannot remove fixture "+file.getName());}
    private static MockResponse json(JSONObject value){return new MockResponse().setHeader("Content-Type","application/json").setBody(value.toString());}
    private static void click(ActivityScenario<MainActivity> scene,int id)throws Exception{await(scene,a->a.findViewById(id)!=null);scene.onActivity(a->a.findViewById(id).performClick());}
    private static void await(ActivityScenario<MainActivity> scene,java.util.function.Predicate<MainActivity> predicate)throws Exception{
        long end=SystemClock.elapsedRealtime()+10000;AtomicBoolean found=new AtomicBoolean();
        while(!found.get()&&SystemClock.elapsedRealtime()<end){InstrumentationRegistry.getInstrumentation().waitForIdleSync();scene.onActivity(a->found.set(predicate.test(a)));if(!found.get())SystemClock.sleep(100);}
        assertTrue("Native review regression did not reach its required state",found.get());
    }
    private static UiAutomation automation(){UiAutomation ui=InstrumentationRegistry.getInstrumentation().getUiAutomation();android.accessibilityservice.AccessibilityServiceInfo info=ui.getServiceInfo();info.flags|=android.accessibilityservice.AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS;ui.setServiceInfo(info);return ui;}
    private static AccessibilityNodeInfo waitNode(String query,boolean id)throws Exception{
        UiAutomation ui=automation();long end=SystemClock.elapsedRealtime()+10000;
        while(SystemClock.elapsedRealtime()<end){ui.waitForIdle(100,5000);AccessibilityNodeInfo root=ui.getRootInActiveWindow();if(root!=null){List<AccessibilityNodeInfo> found=id?root.findAccessibilityNodeInfosByViewId(query):root.findAccessibilityNodeInfosByText(query);for(AccessibilityNodeInfo node:found)if(node.isVisibleToUser())return node;}SystemClock.sleep(100);}
        throw new AssertionError("Native dialog missing: "+query);
    }
    private static void dialogButton(boolean positive)throws Exception{assertTrue(waitNode("android:id/button"+(positive?"1":"2"),true).performAction(AccessibilityNodeInfo.ACTION_CLICK));automation().waitForIdle(200,5000);}
    private static void clickText(String value)throws Exception{AccessibilityNodeInfo node=waitNode(value,false);while(node!=null&&!node.isClickable())node=node.getParent();assertNotNull(node);assertTrue(node.performAction(AccessibilityNodeInfo.ACTION_CLICK));automation().waitForIdle(200,5000);}
    private static void waitText(String value)throws Exception{assertNotNull(waitNode(value,false));}
    private void confirmSelectionIfPresent()throws Exception{
        int id=context.getResources().getIdentifier("reply_line_list","id",context.getPackageName());
        if(id!=0)dialogButton(true);
    }
}
