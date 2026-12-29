package com.lovitus.mddagent;
import android.content.Context;
import android.hardware.usb.*;
import android.se.omapi.*;
import android.util.Base64;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;
import org.json.*;
import java.util.*;
import java.util.concurrent.*;
import java.nio.charset.StandardCharsets;
/** One serialized I/O owner per Hub. Readiness is never inferred from USB presence alone. */
final class ReaderHub implements AutoCloseable {
    interface RemoteCardPolicy {
        boolean isRemoteAllowed(UsbDevice device, String readerKey);
        UsbReaderArbiter.CardTransport borrowTransport(String readerKey);
        UsbReaderArbiter.ApduLease acquireRemoteLease(String readerKey, String owner, long timeoutMs) throws Exception;
        UsbReaderArbiter.CardTransport resetRemoteTransport(String readerKey) throws Exception;
    }

    static final class UsbDeviceDescriptor {
        final UsbDevice device;
        final String readerKey;
        final String name;
        final String usbPortPath;
        final String usbVendorProduct;
        final String usbSerial;
        final boolean usbSerialVerified;

        UsbDeviceDescriptor(UsbDevice device, String readerKey, String name) {
            this(device, readerKey, name, "", "", "", false);
        }

        UsbDeviceDescriptor(UsbDevice device, String readerKey, String name,
                            String usbPortPath, String usbVendorProduct,
                            String usbSerial, boolean usbSerialVerified) {
            this.device = device;
            this.readerKey = readerKey;
            this.name = name;
            this.usbPortPath = usbPortPath == null ? "" : usbPortPath;
            this.usbVendorProduct = usbVendorProduct == null ? "" : usbVendorProduct;
            this.usbSerial = usbSerial == null ? "" : usbSerial;
            this.usbSerialVerified = usbSerialVerified;
        }
    }

    interface UsbPort {
        List<UsbDeviceDescriptor> listPermittedCcidDevices();
        SimProtocol.Card openCard(UsbDeviceDescriptor dev) throws Exception;
        SimProtocol.Card resetCard(UsbDeviceDescriptor dev) throws Exception;
        long insertionGeneration(SimProtocol.Card card);
    }

    static final class UsbCardTransportAdapter implements UsbReaderArbiter.CardTransport, SimProtocol.Card {
        final UsbCard card;
        final String readerKey;

        UsbCardTransportAdapter(String readerKey, UsbCard card) {
            this.readerKey = readerKey;
            this.card = card;
        }

        @Override public byte[] transmit(byte[] command) throws Exception { return card.transmit(command); }
        @Override public void select(String application) throws Exception { card.select(application); }
        @Override public byte[] getAtr() { return card.atr; }
        @Override public long getInsertionGeneration() { return card.insertion.get(); }
        @Override public boolean isClosed() { return card.closed; }
        @Override public void status() throws Exception { card.status(); }
        @Override public void close() { card.close(); }
    }

    private static final class TransportCardWrapper implements SimProtocol.Card {
        final String readerKey;
        final RemoteCardPolicy policy;
        final UsbReaderArbiter.CardTransport transport;
        final java.util.concurrent.atomic.AtomicLong insertionMirror = new java.util.concurrent.atomic.AtomicLong(1);

        TransportCardWrapper(String readerKey, RemoteCardPolicy policy, UsbReaderArbiter.CardTransport transport) {
            this.readerKey = readerKey;
            this.policy = policy;
            this.transport = transport;
            this.insertionMirror.set(transport.getInsertionGeneration());
        }

        @Override public byte[] transmit(byte[] command) throws Exception {
            if (policy == null) return transport.transmit(command);
            try (UsbReaderArbiter.ApduLease lease = policy.acquireRemoteLease(readerKey, "remote-hub", 15000L)) {
                return lease.transport().transmit(command);
            }
        }

        @Override public void select(String application) throws Exception {
            if (policy == null) {
                transport.select(application);
                return;
            }
            try (UsbReaderArbiter.ApduLease lease = policy.acquireRemoteLease(readerKey, "remote-hub", 15000L)) {
                lease.transport().select(application);
            }
        }

        void status() throws Exception {
            if (policy == null) {
                transport.status();
                return;
            }
            try (UsbReaderArbiter.ApduLease lease = policy.acquireRemoteLease(readerKey, "remote-hub", 15000L)) {
                lease.transport().status();
            }
        }

        @Override public void close() {
            // Owned by UsbReaderArbiter; ReaderHub withdrawal does not close a transport already closed by arbiter,
            // and arbiter closes it during switch/detach.
        }
    }

    private final UsbPort usbPort;private SEService se;private final ConcurrentNavigableMap<String,Entry> entries=new ConcurrentSkipListMap<>();
    volatile boolean closed;volatile UiText diagnostic=UiText.of(R.string.reader_permission_missing);
    private volatile long topologyRevision;
    private volatile RemoteCardPolicy remotePolicy;
    interface OmapiSlotExclusionPolicy { boolean isOmapiSlotExcluded(String readerName); }
    private volatile OmapiSlotExclusionPolicy omapiSlotExclusion;
    void setOmapiSlotExclusionPolicy(OmapiSlotExclusionPolicy policy){this.omapiSlotExclusion=policy;}
    long topologyRevision(){return topologyRevision;}
    synchronized boolean drainExcludedOmapiSlots(){
        OmapiSlotExclusionPolicy policy=omapiSlotExclusion;
        if(policy==null)return false;
        boolean drained=false;
        for(String name:new ArrayList<>(entries.keySet())){
            if(name!=null&&name.startsWith("OMAPI-")&&policy.isOmapiSlotExcluded(name)){
                remove(name);
                drained=true;
            }
        }
        return drained;
    }
    synchronized String registerOmapiEntryForTest(String name,String cardId,SimProtocol.Card card){
        Entry e=new Entry(name,card);
        e.id=cardId;
        e.sim=Json.obj("identity_state","ready");
        entries.put(name,e);
        topologyRevision++;
        return e.generation;
    }
    private volatile boolean operationBusy;
    private Map<String,UiText> usbFailures=Collections.emptyMap();
    private final Map<String,UsbRecovery> usbRecovery=new HashMap<>();
    synchronized Map<String,UiText> usbFailures(){return new HashMap<>(usbFailures);}
    private final LinkedHashMap<String,Receipt> receipts=new LinkedHashMap<>();
    private static final class Entry{
        volatile String name,generation=Json.id(),id="",readerKey="",usbPortPath="",usbVendorProduct="",usbSerial="";
        volatile boolean usbSerialVerified;
        volatile JSONObject sim;final SimProtocol.Card card;
        final java.util.concurrent.atomic.AtomicLong insertionSource;
        volatile boolean valid=true;volatile long insertion;long metadataNext;int metadataAttempts;
        Entry(String name,SimProtocol.Card card){
            this.name=name;this.card=card;
            if(card instanceof UsbCard)insertionSource=((UsbCard)card).insertion;
            else if(card instanceof UsbCardTransportAdapter)insertionSource=((UsbCardTransportAdapter)card).card.insertion;
            else if(card instanceof TransportCardWrapper)insertionSource=((TransportCardWrapper)card).insertionMirror;
            else insertionSource=new java.util.concurrent.atomic.AtomicLong();
        }
    }
    private static final class Receipt{String fingerprint;JSONObject response;Receipt(String f,JSONObject r){fingerprint=f;response=r;}}
    ReaderHub(Context context){this(androidUsbPort(context.getSystemService(UsbManager.class)));try{se=new SEService(context,Runnable::run,()->{});}catch(Exception ignored){}}
    ReaderHub(UsbPort usbPort){this.usbPort=usbPort;}
    private static UsbPort androidUsbPort(final UsbManager usb){
        return new UsbPort(){
            @Override public List<UsbDeviceDescriptor> listPermittedCcidDevices(){
                if(usb==null)return Collections.emptyList();
                List<UsbDevice> allCcid=new ArrayList<>();
                for(UsbDevice d:usb.getDeviceList().values()){
                    boolean ccid=false;
                    for(int i=0;i<d.getInterfaceCount();i++)ccid|=d.getInterface(i).getInterfaceClass()==11;
                    if(ccid)allCcid.add(d);
                }
                List<UsbDeviceDescriptor> out=new ArrayList<>();
                for(UsbDevice d:allCcid){
                    if(!usb.hasPermission(d))continue;
                    String stableKey=UsbPreferences.resolveRuntimeReaderKey(usb,d,allCcid);
                    String portPath=UsbPreferences.extractUsbPortPath(d);
                    String vp=UsbPreferences.extractVendorProduct(d);
                    String rawSerial=UsbPreferences.extractRawSerial(usb,d);
                    boolean serialVerified=UsbPreferences.isPlausibleHardwareSerial(rawSerial)&&!stableKey.contains("@usb:");
                    String name="USB-"+d.getVendorId()+"-"+d.getProductId()+"-"+d.getDeviceId()+"-slot0";
                    out.add(new UsbDeviceDescriptor(d,stableKey,name,portPath,vp,rawSerial,serialVerified));
                }
                return out;
            }
            @Override public SimProtocol.Card openCard(UsbDeviceDescriptor dev)throws Exception{return new UsbCard(usb,dev.device);}
            @Override public SimProtocol.Card resetCard(UsbDeviceDescriptor dev)throws Exception{return UsbRecovery.reset(usb,dev.device);}
            @Override public long insertionGeneration(SimProtocol.Card card){return card instanceof UsbCard?((UsbCard)card).insertion.get():1L;}
        };
    }
    void setRemoteCardPolicy(RemoteCardPolicy policy){this.remotePolicy=policy;}
    boolean isBusy(){return operationBusy;}

    synchronized void withdrawByReaderKey(String readerKey){
        if(readerKey==null||readerKey.isEmpty())return;
        for(Map.Entry<String,Entry> item:new ArrayList<>(entries.entrySet())){
            Entry e=item.getValue();
            if(e!=null&&readerKey.equals(e.readerKey)){
                remove(item.getKey());
            }
        }
        diagnostic=entries.isEmpty()?UiText.EMPTY:UiText.of(R.string.reader_count,entries.size());
    }

    /**
     * Returns the live verified ICCID (card_id) for a REMOTE_SHARED reader identified by its
     * persistent arbiter readerKey, verified against current insertion generation and published
     * reader topology. Returns empty string if unverified or not present.
     */
    synchronized String sharedCardIdForReader(String readerKey, JSONObject publishedTopology){
        if(closed||readerKey==null||readerKey.isEmpty())return "";
        for(Entry e:entries.values()){
            if(e==null||!e.valid||!readerKey.equals(e.readerKey))continue;
            if(e.insertionSource.get()!=e.insertion)continue;
            String cid=e.id==null?"":e.id.trim();
            if(cid.isEmpty())continue;
            if(publishedTopology!=null){
                JSONArray rows=Json.array(publishedTopology,"readers");
                for(int i=0;i<rows.length();i++){
                    JSONObject row=rows.optJSONObject(i);
                    if(row!=null&&e.name.equals(row.optString("reader_name"))
                            &&cid.equals(row.optString("card_id"))
                            &&e.generation.equals(row.optString("session_generation"))){
                        return cid;
                    }
                }
            }
            return cid;
        }
        return "";
    }

    synchronized void scan(boolean explicitMetadata,boolean recheck,java.util.function.BooleanSupplier canRecover){if(closed)return;
        operationBusy=true;
        try{
        Set<String> seen=new HashSet<>();Map<String,UiText> failures=new LinkedHashMap<>();boolean omapiFailed=false;
        RemoteCardPolicy policy=remotePolicy;
        if(usbPort!=null)for(UsbDeviceDescriptor d:usbPort.listPermittedCcidDevices()){
            String stableKey=d.readerKey;
            if(policy!=null&&!policy.isRemoteAllowed(d.device,stableKey)){
                // Reader is LOCAL_OWNED or SWITCHING in UsbReaderArbiter: strictly do NOT claim or scan here!
                continue;
            }
            String name=d.name;seen.add(name);
            UsbRecovery recovery=usbRecovery.computeIfAbsent(name,ignored->new UsbRecovery());
            if(recheck)recovery.recheck();
            try{
                Entry e=entries.get(name);
                if(e!=null&&!e.valid){remove(name);e=null;}
                if(e!=null){
                    if(e.card instanceof UsbCard){
                        UsbCard c=(UsbCard)e.card;c.status();
                        if(c.insertion.get()!=e.insertion){remove(name);e=null;}else repairMetadata(e,explicitMetadata);
                    }else if(e.card instanceof TransportCardWrapper){
                        TransportCardWrapper w=(TransportCardWrapper)e.card;
                        if(w.transport.isClosed()){remove(name);e=null;}
                        else{
                            w.status();
                            w.insertionMirror.set(w.transport.getInsertionGeneration());
                            if(w.insertionMirror.get()!=e.insertion){remove(name);e=null;}else repairMetadata(e,explicitMetadata);
                        }
                    }
                }
                if(e==null&&!canRecover.getAsBoolean()){failures.put(name,UiText.of(R.string.reader_usb_recovery_busy));continue;}
                if(e==null&&entries.size()<8){
                    SimProtocol.Card openedCard;
                    long ins;
                    if(policy!=null){
                        UsbReaderArbiter.CardTransport borrowed=policy.borrowTransport(stableKey);
                        if(borrowed==null||borrowed.isClosed()){continue;}
                        TransportCardWrapper wrapper=new TransportCardWrapper(stableKey,policy,borrowed);
                        wrapper.status();
                        wrapper.insertionMirror.set(borrowed.getInsertionGeneration());
                        openedCard=wrapper;
                        ins=wrapper.insertionMirror.get();
                    }else{
                        openedCard=usbPort.openCard(d);
                        ins=usbPort.insertionGeneration(openedCard);
                    }
                    e=new Entry(name,openedCard);e.readerKey=stableKey;e.usbPortPath=d.usbPortPath;e.usbVendorProduct=d.usbVendorProduct;e.usbSerial=d.usbSerial;e.usbSerialVerified=d.usbSerialVerified;entries.put(name,e);discover(e);e.insertion=ins;
                }
                if(e!=null)recovery.healthy(android.os.SystemClock.elapsedRealtime());
            }catch(Exception failure){remove(name);
                UiText detail=failure instanceof UsbCard.WriteFailure?UiText.of(R.string.reader_usb_write_failed,((UsbCard.WriteFailure)failure).transferred):UiText.of(R.string.reader_usb_unavailable);
                if(failure instanceof UsbCard.TransportFailure){
                    UsbCard.TransportFailure transport=(UsbCard.TransportFailure)failure;
                    if(!(failure instanceof UsbCard.WriteFailure))detail=UiText.of(transport.phase.equals("read")?R.string.reader_usb_read_failed:R.string.reader_usb_native_failed,transport.transferred);
                }
                if(!recovery.failureReported){
                    recovery.failureReported=true;
                    String diagnostic="USB first scan failure class="+failure.getClass().getSimpleName();
                    if(failure instanceof UsbCard.TransportFailure){
                        UsbCard.TransportFailure transport=(UsbCard.TransportFailure)failure;
                        diagnostic+=" phase="+transport.phase+" command="+transport.command+" result="+transport.transferred+" elapsed_ms="+transport.elapsedMillis;
                    }
                    android.util.Log.i("MDDUSB",diagnostic);
                }
                boolean transportFailure=failure instanceof UsbCard.TransportFailure&&!"native_library".equals(((UsbCard.TransportFailure)failure).phase);
                if(canRecover.getAsBoolean()&&recovery.failed(transportFailure,android.os.SystemClock.elapsedRealtime())){
                    try{
                        Entry restored;
                        long ins;
                        if(policy!=null){
                            UsbReaderArbiter.CardTransport transport=policy.resetRemoteTransport(stableKey);
                            if(transport==null||transport.isClosed()){
                                throw new java.io.IOException("USB transport unavailable after reset");
                            }
                            TransportCardWrapper wrapper=new TransportCardWrapper(stableKey,policy,transport);
                            restored=new Entry(name,wrapper);
                            ins=wrapper.insertionMirror.get();
                        }else{
                            SimProtocol.Card card=usbPort.resetCard(d);
                            restored=new Entry(name,card);
                            ins=usbPort.insertionGeneration(card);
                        }
                        restored.readerKey=stableKey;restored.usbPortPath=d.usbPortPath;restored.usbVendorProduct=d.usbVendorProduct;restored.usbSerial=d.usbSerial;restored.usbSerialVerified=d.usbSerialVerified;entries.put(name,restored);
                        discover(restored);restored.insertion=ins;
                        recovery.resetResult=0;recovery.resetStage="";recovery.healthy(android.os.SystemClock.elapsedRealtime());
                        android.util.Log.i("MDDUSB","USB port recovery result=0 stage=identified");
                        continue;
                    }catch(Exception recoveryFailure){
                        remove(name);UsbRecovery.Failure reason=UsbRecovery.Failure.at("identity",recoveryFailure);
                        recovery.resetResult=reason.code;recovery.resetStage=reason.stage;
                        Throwable cause=reason.getCause()==null?reason:reason.getCause();
                        android.util.Log.i("MDDUSB","USB port recovery result="+reason.code+" stage="+reason.stage+" failure="+cause.getClass().getSimpleName()+" retry_pending="+recovery.retryPending());
                    }
                }
                if(recovery.resetResult!=0){
                    boolean unsupported="device_shape".equals(recovery.resetStage)||"native_library".equals(recovery.resetStage);
                    int message=unsupported?R.string.reader_usb_recovery_unsupported:recovery.retryPending()?R.string.reader_usb_recovery_retrying:R.string.reader_usb_recovery_failed;
                    detail=UiText.of(R.string.reader_scan_details,detail,UiText.of(message,recovery.resetResult,recovery.resetStage));
                }else if(recovery.retryPending()||recovery.exhausted()){
                    int message=recovery.retryPending()?R.string.reader_usb_recovery_unstable_retrying:R.string.reader_usb_recovery_unstable_stopped;
                    detail=UiText.of(R.string.reader_scan_details,detail,UiText.of(message));
                }
                failures.put(name,detail);
            }
        }
        usbRecovery.keySet().retainAll(seen);
        if(se!=null&&se.isConnected())for(Reader reader:se.getReaders()){
            String name="OMAPI-"+reader.getName();
            OmapiSlotExclusionPolicy exclusion=omapiSlotExclusion;
            if(exclusion!=null&&exclusion.isOmapiSlotExcluded(name)){
                remove(name);
                continue;
            }
            seen.add(name);
            try{Entry e=entries.get(name);if(e!=null&&!e.valid){remove(name);e=null;}if(!reader.isSecureElementPresent()){remove(name);continue;}
                if(e==null&&entries.size()<8){e=new Entry(name,new OmapiCard(reader));entries.put(name,e);discover(e);}else if(e!=null)repairMetadata(e,explicitMetadata);
            }catch(Exception failure){remove(name);omapiFailed=true;}
        }
        for(String name:new ArrayList<>(entries.keySet()))if(!seen.contains(name))remove(name);
        usbFailures=failures;
        diagnostic=entries.isEmpty()?UiText.EMPTY:UiText.of(R.string.reader_count,entries.size());
        for(UiText failure:failures.values())diagnostic=diagnostic.empty()?failure:UiText.of(R.string.reader_scan_details,diagnostic,failure);
        if(omapiFailed){UiText failure=UiText.of(R.string.reader_omapi_blocked);diagnostic=diagnostic.empty()?failure:UiText.of(R.string.reader_scan_details,diagnostic,failure);}
        if(diagnostic.empty())diagnostic=UiText.of(R.string.reader_permission_missing);
        }finally{operationBusy=false;}
    }
    private void discover(Entry e)throws Exception{JSONObject identity=SimProtocol.identity(e.card);e.id=identity.getString("card_id");e.sim=identity.getJSONObject("sim");e.metadataNext=android.os.SystemClock.elapsedRealtime()+60000;topologyRevision++;}
    private void repairMetadata(Entry e,boolean explicit)throws Exception{
        String state=e.sim==null?"unavailable":e.sim.optString("identity_state");
        if(state.equals("ready")||state.equals("pin_required")&&!explicit)return;
        long now=android.os.SystemClock.elapsedRealtime();
        if(explicit){e.metadataAttempts=0;e.metadataNext=0;}
        if(e.metadataAttempts>=3||now<e.metadataNext)return;
        e.metadataAttempts++;e.metadataNext=now+(1L<<e.metadataAttempts)*30000;
        JSONObject identity=SimProtocol.identity(e.card);
        if(!e.id.equals(identity.getString("card_id")))throw new java.io.IOException("Card identity changed during metadata read");
        e.sim=identity.getJSONObject("sim");topologyRevision++;
    }
    private void invalidate(Entry e){if(e.valid){e.valid=false;topologyRevision++;}}
    private void remove(String n){Entry e=entries.remove(n);if(e!=null){invalidate(e);e.card.close();}}
    private static JSONObject readerFactJson(Entry e, JSONObject sim) {
        JSONObject obj = Json.obj("reader_name", e.name, "card_present", true,
            "session_generation", e.generation, "card_id", e.id, "identity_state", "identified", "sim", sim);
        try {
            if (e.usbPortPath != null && !e.usbPortPath.isEmpty()) obj.put("usb_port_path", e.usbPortPath);
            if (e.usbVendorProduct != null && !e.usbVendorProduct.isEmpty()) obj.put("usb_vendor_product", e.usbVendorProduct);
            if (e.usbSerial != null && !e.usbSerial.isEmpty()) obj.put("usb_serial", e.usbSerial);
        } catch (JSONException ignored) {}
        return obj;
    }

    synchronized JSONObject topology(){JSONArray readers=new JSONArray();for(Entry e:entries.values()){
        if(!e.valid||e.insertionSource.get()!=e.insertion)continue;
        readers.put(readerFactJson(e, e.sim));}
        return Json.obj("reader_condition","ready","readers",readers,"modem_condition","disabled");
    }
    // Cache publication must not wait for card I/O, or resurrect an identity
    // disproved on the I/O owner while a Link reconnects.
    JSONObject retainCurrentIdentities(JSONObject previous){
        JSONArray rows=Json.array(previous,"readers"),kept=new JSONArray();
        for(int i=0;i<rows.length();i++){
            JSONObject row=rows.optJSONObject(i);if(row==null)continue;
            Entry e=entries.get(row.optString("reader_name"));
            if(!closed&&e!=null&&e.valid&&e.insertionSource.get()==e.insertion&&
                row.optString("card_id").equals(e.id)&&row.optString("session_generation").equals(e.generation))kept.put(row);
        }
        if(kept.length()==rows.length())return previous;
        JSONObject next=new JSONObject();for(Iterator<String> keys=previous.keys();keys.hasNext();){String key=keys.next();try{next.put(key,previous.get(key));}catch(JSONException invalid){throw new IllegalStateException(invalid);}}
        try{next.put("readers",kept);}catch(JSONException invalid){throw new IllegalStateException(invalid);}return next;
    }
    private static final class ReadbackFailure extends java.io.IOException {
        final String code;
        ReadbackFailure(String code){super(code);this.code=code;}
    }
    final class Readback {
        final JSONObject result,facts;final long observedAt,deadline,revision;
        private final Entry entry;private final java.util.function.BooleanSupplier owner;
        Readback(JSONObject result,Entry entry,long deadline,java.util.function.BooleanSupplier owner){
            this.result=result;this.entry=entry;this.deadline=deadline;this.owner=owner;
            observedAt=android.os.SystemClock.elapsedRealtime();revision=topologyRevision;
            facts=result.optString("state").equals("applied")?topology():null;
        }
        boolean identityLost(){return entry!=null&&(!entry.valid||entry.insertionSource.get()!=entry.insertion);}
        boolean current(){return !closed&&owner.getAsBoolean()&&revision==topologyRevision&&!identityLost()&&android.os.SystemClock.elapsedRealtime()<deadline;}
        JSONObject response(){
            if(!result.optString("state").equals("applied")||current())return result;
            JSONObject unknown=Json.obj("scope",result.optString("scope"),"operation_id",result.optString("operation_id"),
                "process_generation",result.optString("process_generation"),"reader_name",result.optString("reader_name"),
                "card_id",result.optString("card_id"),"sim_session_generation",result.optString("sim_session_generation"),
                "state","unknown","error_code",identityLost()?"reader_readback_identity_stale":"reader_readback_interrupted");
            return unknown;
        }
        // Withdraw only the disproved original identity, never a replacement or
        // sibling reader. This is a negative fact, not a new observation time.
        JSONObject withdraw(JSONObject previous){
            if(!identityLost())return previous;
            try{
                JSONObject next=new JSONObject(previous.toString());JSONArray kept=new JSONArray(),readers=Json.array(previous,"readers");
                for(int i=0;i<readers.length();i++){JSONObject reader=readers.getJSONObject(i);
                    if(!reader.optString("reader_name").equals(entry.name)||!reader.optString("session_generation").equals(entry.generation)||!reader.optString("card_id").equals(entry.id))kept.put(reader);
                }
                next.put("readers",kept);return next;
            }catch(JSONException invalid){return previous;}
        }
    }
    synchronized Readback readback(JSONObject q,String process,long deadline,java.util.function.BooleanSupplier current){
        operationBusy=true;
        try{
            Entry original=entries.get(q.optString("reader_name"));
            JSONObject result=readbackResult(q,process,deadline,current);
            return new Readback(result,original,deadline,current);
        }finally{operationBusy=false;}
    }
    private JSONObject readbackResult(JSONObject q,String process,long deadline,java.util.function.BooleanSupplier current){
        JSONObject result=Json.obj("scope",q.optString("scope"),"operation_id",q.optString("operation_id"),
            "process_generation",q.optString("process_generation"),"reader_name",q.optString("reader_name"),
            "card_id",q.optString("card_id"),"sim_session_generation",q.optString("sim_session_generation"),
            "state","failed","error_code","invalid_reader_readback_request");
        try{
            Set<String> fields=new HashSet<>(Arrays.asList("scope","operation_id","process_generation","reader_name","card_id","sim_session_generation"));
            for(Iterator<String> keys=q.keys();keys.hasNext();){String key=keys.next();if(!fields.remove(key)||!(q.opt(key) instanceof String))return result;}
            fields.remove("scope"); // Omitted scope is the old full-read request, not SIM-only.
            if(!fields.isEmpty()||!q.getString("operation_id").matches("[A-Za-z0-9_.:-]{1,128}")||
                !q.getString("process_generation").matches("[A-Za-z0-9_.:-]{1,128}")||
                !q.getString("sim_session_generation").matches("[A-Za-z0-9_.:-]{1,128}")||
                !q.getString("card_id").matches("[0-9]{1,64}"))return result;
            if(!q.optString("scope").equals("sim_identity"))return result.put("error_code","reader_readback_scope_unsupported");
            if(!q.getString("process_generation").equals(process))return result.put("error_code","reader_readback_process_changed");
            Entry entry=entries.get(q.getString("reader_name"));
            if(closed||entry==null||!entry.valid||!entry.id.equals(q.getString("card_id"))||!entry.generation.equals(q.getString("sim_session_generation")))
                return result.put("error_code","reader_readback_identity_stale");
            // Guard every fixed APDU and the final publication, not only the socket reply.
            // An in-flight native transfer may finish after cancellation; its facts cannot commit.
            final ReadbackFailure[] transport={null};
            RunnableCheck check=()->{
                if(transport[0]!=null)throw transport[0];
                if(!current.getAsBoolean()||Thread.currentThread().isInterrupted()||android.os.SystemClock.elapsedRealtime()>=deadline)
                    throw new ReadbackFailure("reader_readback_interrupted");
                if(entry.insertionSource.get()!=entry.insertion)invalidate(entry);
                if(closed||!entry.valid||entries.get(entry.name)!=entry||!entry.generation.equals(q.optString("sim_session_generation")))
                    throw new ReadbackFailure("reader_readback_identity_stale");
            };
            SimProtocol.Card guarded=new SimProtocol.Card(){
                public byte[] transmit(byte[] command)throws Exception{
                    check.run();byte[] response;
                    try{response=entry.card.transmit(command);}catch(Exception failure){transport[0]=new ReadbackFailure("reader_readback_transport_failed");throw transport[0];}
                    check.run();return response;
                }
                public void select(String application)throws Exception{
                    check.run();
                    if(entry.card instanceof OmapiCard)entry.card.select(application);
                    else SimProtocol.selectApplication(this,application);
                    check.run();
                }
                public void close(){}
            };
            check.run();
            if(!SimProtocol.iccid(guarded).equals(entry.id)){invalidate(entry);throw new ReadbackFailure("reader_readback_identity_changed");}
            JSONObject observed=SimProtocol.identity(guarded);
            if(!observed.getString("card_id").equals(entry.id)||!SimProtocol.iccid(guarded).equals(entry.id))
                {invalidate(entry);throw new ReadbackFailure("reader_readback_identity_changed");}
            check.run();
            JSONObject sim=observed.getJSONObject("sim");
            entry.sim=sim;topologyRevision++;
            result.put("reader",readerFactJson(entry, sim));
            result.put("state","applied");result.remove("error_code");return result;
        }catch(ReadbackFailure failure){return Json.obj("scope",q.optString("scope"),"operation_id",q.optString("operation_id"),
            "process_generation",q.optString("process_generation"),"reader_name",q.optString("reader_name"),
            "card_id",q.optString("card_id"),"sim_session_generation",q.optString("sim_session_generation"),"state","unknown","error_code",failure.code);
        }catch(Exception failure){try{result.put("state","unknown").put("error_code","reader_readback_failed");}catch(JSONException ignored){}return result;}
    }
    private interface RunnableCheck {void run()throws ReadbackFailure;}
    synchronized JSONObject authenticate(JSONObject q){
        operationBusy=true;
        try{
            String op=q.optString("operation_id"),gen=q.optString("session_generation");JSONObject fail=Json.obj("operation_id",op,"session_generation",gen,"failure",Json.obj("kind","not_ready","code","reader_unavailable","retryable",false));
            if(closed)return fail;
            String fp=Json.sha(q.toString().getBytes(StandardCharsets.UTF_8));Receipt old=receipts.get(op);if(old!=null)return old.fingerprint.equals(fp)?old.response:Json.obj("operation_id",op,"session_generation",gen,"failure",Json.obj("kind","conflict","code","operation_identity_conflict","retryable",false));
            try{
                if(!op.matches("[A-Za-z0-9_.:-]{1,160}")||(!q.optString("device_kind").isEmpty()&&!q.optString("device_kind").equals("reader")))return fail;
                byte[] rand=Base64.decode(q.getString("rand"),Base64.NO_WRAP),autn=Base64.decode(q.getString("autn"),Base64.NO_WRAP);
                String app=q.getString("application");if(rand.length!=16||autn.length!=16||!(app.equals("usim")||app.equals("isim")))return fail;
                Entry match=null;for(Entry e:entries.values())if(e.valid&&e.generation.equals(gen)&&e.id.equals(q.optString("card_id"))){if(match!=null)return fail;match=e;}
                if(match==null)return fail;Entry e=match;
                if(e.card instanceof UsbCard&&((UsbCard)e.card).insertion.get()!=e.insertion)return fail;
                if(e.card instanceof TransportCardWrapper){
                    TransportCardWrapper w=(TransportCardWrapper)e.card;
                    if(w.transport.isClosed()||w.transport.getInsertionGeneration()!=e.insertion)return fail;
                }
                // Fresh identity under the serialized owner, before authentication.
                if(!SimProtocol.iccid(e.card).equals(e.id)){remove(e.name);return fail;}
                receipts.put(op,new Receipt(fp,fail));
                byte[] r=SimProtocol.aka(e.card,app,rand,autn);
                if(e.card instanceof UsbCard&&((UsbCard)e.card).insertion.get()!=e.insertion)return fail;
                if(e.card instanceof TransportCardWrapper&&((TransportCardWrapper)e.card).transport.getInsertionGeneration()!=e.insertion)return fail;
                JSONObject response=Json.obj("operation_id",op,"session_generation",gen,"body",Base64.encodeToString(Arrays.copyOf(r,r.length-2),Base64.NO_WRAP),"sw1",r[r.length-2]&255,"sw2",r[r.length-1]&255);
                receipts.put(op,new Receipt(fp,response));while(receipts.size()>128)receipts.remove(receipts.keySet().iterator().next());return response;
            }catch(Exception failure){receipts.put(op,new Receipt(fp,fail));while(receipts.size()>128)receipts.remove(receipts.keySet().iterator().next());return fail;}
        }finally{operationBusy=false;}
    }
    public synchronized void close(){closed=true;for(Entry e:entries.values())e.card.close();entries.clear();receipts.clear();if(se!=null)se.shutdown();}
}
