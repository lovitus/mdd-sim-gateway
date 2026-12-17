package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/damonto/euicc-go/bertlv"
	"github.com/damonto/euicc-go/bertlv/primitive"
	sgp22 "github.com/damonto/euicc-go/v2"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentrawusb"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawusb"
)

type fakeSharedReaderDetacher struct {
	connected   bool
	procGen     string
	detachCalls int
	lastReq     agentlink.ReaderDetachRequest
	resp        agentlink.ReaderDetachResponse
	err         error
	healthCalls int
}

func (f *fakeSharedReaderDetacher) CoreConnected() bool {
	return f.connected
}

func (f *fakeSharedReaderDetacher) ProcessGeneration() string {
	if f.procGen != "" {
		return f.procGen
	}
	return "proc-1"
}

func (f *fakeSharedReaderDetacher) DetachSharedReader(_ context.Context, req agentlink.ReaderDetachRequest) (agentlink.ReaderDetachResponse, error) {
	f.detachCalls++
	f.lastReq = req
	if f.err != nil {
		return agentlink.ReaderDetachResponse{}, f.err
	}
	resp := f.resp
	if resp.OperationID == "" {
		resp.OperationID = req.OperationID
	}
	if resp.Failure != nil {
		return resp, resp.Failure
	}
	return resp, nil
}

func (f *fakeSharedReaderDetacher) TriggerHealthReport() {
	f.healthCalls++
}

func TestReaderModeTransitionsGenerationAndAuthoritativeCoreDetach(t *testing.T) {
	stateDir := t.TempDir()
	coord := newLocalReaderCoordinator(stateDir, true, "win-agent-1", nil)
	readerName := "Alcorlink USB Smart Card Reader 0"

	// Conservative upgrade migration (B16): on a Core-configured agent, a reader
	// starts Shared with RemoteOwnershipState=shared_active.
	if !coord.AllowCoreShare(readerName) {
		t.Fatal("default reader must be allowed for Core sharing")
	}
	if gen := coord.DecorateSessionGeneration(readerName, "phys-1"); gen != "phys-1-o1" {
		t.Fatalf("initial DecorateSessionGeneration = %q, want phys-1-o1", gen)
	}

	// Without an authoritative Core detacher attached, Shared->Local must fail closed!
	_, status, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeLocal,
	})
	if status != http.StatusConflict || code != "remote_ownership_unconfirmed" {
		t.Fatalf("Shared->Local without Core detacher = (%d, %q), want (409, remote_ownership_unconfirmed)", status, code)
	}

	// With a detacher returning busy/denied, Shared->Local must fail closed and keep Shared mode.
	detacher := &fakeSharedReaderDetacher{
		connected: true,
		resp: agentlink.ReaderDetachResponse{
			Accepted: false,
			Failure:  &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_busy"},
		},
	}
	coord.detacher = detacher
	_, status, code = coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeLocal,
	})
	if status != http.StatusConflict || code != "core_reader_busy" {
		t.Fatalf("denied Core detach = (%d, %q), want (409, core_reader_busy)", status, code)
	}
	if !coord.AllowCoreShare(readerName) {
		t.Fatal("denied Core detach must leave reader in Shared mode")
	}

	// With authoritative Core approval + release token, Shared->Local succeeds,
	// increments generation to 2, blocks Core sharing, and triggers topology update.
	detacher.resp = agentlink.ReaderDetachResponse{
		Accepted:     true,
		ReleaseToken: "detach-tok-1",
	}
	resp, status, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeLocal,
	})
	if status != http.StatusOK || code != "" || !resp.OK {
		t.Fatalf("approved Shared->Local failed: status=%d code=%q resp=%+v", status, code, resp)
	}
	if resp.SharingMode != readerModeLocal || resp.OwnershipGeneration != 2 {
		t.Fatalf("unexpected local mode response: %+v", resp)
	}
	if coord.AllowCoreShare(readerName) {
		t.Fatal("reader in local mode must not be shared to Core")
	}
	if gen := coord.DecorateSessionGeneration(readerName, "phys-1"); gen != "phys-1-o2" {
		t.Fatalf("DecorateSessionGeneration after local switch = %q, want phys-1-o2", gen)
	}

	// EnrichLocalReaders must reflect local_owned + ownership generation.
	enriched := coord.EnrichLocalReaders([]localReaderStatus{{ReaderName: readerName, CardPresent: true}})
	if len(enriched) != 1 || enriched[0].SharingMode != readerModeLocal || enriched[0].SharingState != "local_owned" || enriched[0].OwnershipGeneration != 2 {
		t.Fatalf("unexpected enriched local reader: %+v", enriched)
	}

	// Reloading coordinator from disk must preserve local mode and generation.
	reloaded := newLocalReaderCoordinator(stateDir, true, "win-agent-1", nil)
	if reloaded.AllowCoreShare(readerName) {
		t.Fatal("reloaded coordinator must preserve persisted local mode")
	}
	if gen := reloaded.DecorateSessionGeneration(readerName, "phys-1"); gen != "phys-1-o2" {
		t.Fatalf("reloaded generation = %q, want phys-1-o2", gen)
	}

	// Switching Local->Shared increments generation to 3 and restores Core sharing.
	resp2, status2, code2 := reloaded.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeShared,
	})
	if status2 != http.StatusOK || code2 != "" || resp2.OwnershipGeneration != 3 {
		t.Fatalf("Local->Shared failed: status=%d code=%q resp=%+v", status2, code2, resp2)
	}
	if !reloaded.AllowCoreShare(readerName) {
		t.Fatal("reader returned to Shared mode must be shareable to Core")
	}

	// Pre-publication WillPublishSharedReader persists shared_active cleanly.
	if err := reloaded.WillPublishSharedReader(agentlink.ReaderFact{
		ReaderName:        readerName,
		CardID:            "8944300000000000001",
		SessionGeneration: "phys-1-o3",
	}); err != nil {
		t.Fatalf("WillPublishSharedReader: %v", err)
	}
	rec, err := reloaded.modes.Record(readerName)
	if err != nil || rec.RemoteOwnershipState != remoteOwnershipSharedActive || rec.LastSharedCardID != "8944300000000000001" {
		t.Fatalf("WillPublishSharedReader did not persist shared_active fence: rec=%+v err=%v", rec, err)
	}
}

func TestModePersistFailureQuarantinesWithoutMutatingInMemoryMode(t *testing.T) {
	stateDir := t.TempDir()
	coord := newLocalReaderCoordinator(stateDir, false, "win-agent-1", nil)
	readerName := "Reader Persist Fail"

	// Force reader-modes.json path to a non-empty directory so atomic rename fails.
	badDir := filepath.Join(stateDir, "reader-modes.json")
	if err := os.MkdirAll(filepath.Join(badDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	coord.modes.path = badDir

	_, status, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeLocal,
	})
	if status != http.StatusInternalServerError || code != "reader_mode_persist_failed" {
		t.Fatalf("persist failure = (%d, %q), want (500, reader_mode_persist_failed)", status, code)
	}
	// Quarantined reader must NOT be shared to Core, Record() must fail closed,
	// AND in-memory state must NOT have been mutated to local.
	if coord.AllowCoreShare(readerName) {
		t.Fatal("quarantined reader after persist failure must not be shared to Core")
	}
	if _, recErr := coord.modes.Record(readerName); recErr == nil {
		t.Fatal("quarantined reader Record() must fail closed")
	}
	coord.modes.mu.Lock()
	rawMode := coord.modes.data.Readers[readerName].Mode
	coord.modes.mu.Unlock()
	if rawMode == readerModeLocal {
		t.Fatalf("failed commit mutated in-memory mode to local: %q", rawMode)
	}
}

func TestLocalCallLeaseRestartBecomesUncertainAndBlocksHandoff(t *testing.T) {
	stateDir := t.TempDir()
	coord := newLocalReaderCoordinator(stateDir, false, "win-agent-1", nil)
	readerName := "Alcorlink USB Smart Card Reader 0"

	// Put reader into local mode first.
	if _, status, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeLocal,
	}); status != http.StatusOK {
		t.Fatalf("Shared->Local failed: %d %s", status, code)
	}

	// Acquire active local call lease.
	lease, err := coord.leases.Acquire(localCallLease{
		ReaderName:     readerName,
		ICCID:          "8944300000000000001",
		OperationID:    "call-op-1",
		CallerSID:      "S-1-5-21-1001",
		GrantRevision:  "rev-1",
		ServiceSession: "sess-1",
	})
	if err != nil || lease.State != "active" {
		t.Fatalf("Acquire lease failed: lease=%+v err=%v", lease, err)
	}

	// Active lease blocks Local->Shared handoff.
	if _, status, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeShared,
	}); status != http.StatusConflict || code != "local_call_lease_active_or_uncertain" {
		t.Fatalf("active lease did not block Local->Shared: (%d, %q)", status, code)
	}

	// Different caller SID or service session MUST NOT release/alter another owner's active lease.
	otherCaller := localManagementCaller{UserSID: "S-1-5-21-9999", HardwareControl: true, GrantRevision: "rev-1", ServiceSession: "sess-1"}
	if err := coord.leases.ReleaseOwned(readerName, "call-op-1", false, otherCaller, "sess-1"); !errors.Is(err, errLocalCallLeaseOwnerMismatch) {
		t.Fatalf("foreign caller ReleaseOwned = %v, want errLocalCallLeaseOwnerMismatch", err)
	}
	if _, err := coord.leases.MarkUncertainOwned(readerName, "call-op-1", otherCaller, "sess-1"); !errors.Is(err, errLocalCallLeaseOwnerMismatch) {
		t.Fatalf("foreign caller MarkUncertainOwned = %v, want errLocalCallLeaseOwnerMismatch", err)
	}

	// Read-only state-has-unresolved-local inspection MUST flag active lease WITHOUT mutating disk to uncertain!
	beforeRaw, err := os.ReadFile(filepath.Join(stateDir, "local-call-leases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if reasons := inspectUnresolvedLocalStateDir(stateDir); len(reasons) == 0 {
		t.Fatal("inspectUnresolvedLocalStateDir missed active local call lease")
	}
	afterRaw, err := os.ReadFile(filepath.Join(stateDir, "local-call-leases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeRaw, afterRaw) {
		t.Fatalf("read-only preflight mutated local-call-leases.json on disk!\nbefore: %s\nafter:  %s", beforeRaw, afterRaw)
	}

	// Simulate service restart: active lease must transition to uncertain (B15).
	restarted := newLocalReaderCoordinator(stateDir, false, "win-agent-1", nil)
	got, ok, err := restarted.leases.Get(readerName)
	if err != nil || !ok || got.State != "uncertain" {
		t.Fatalf("restarted lease = (%+v, ok=%t, err=%v), want uncertain", got, ok, err)
	}

	// Plain release without reconcileUncertain must be rejected; handoff still blocked.
	if err := restarted.leases.Release(readerName, "call-op-1", false); err != errLocalCallLeaseConflict {
		t.Fatalf("plain release of uncertain lease returned %v, want errLocalCallLeaseConflict", err)
	}
	if _, status, code := restarted.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeShared,
	}); status != http.StatusConflict || code != "local_call_lease_active_or_uncertain" {
		t.Fatalf("uncertain lease did not block Local->Shared: (%d, %q)", status, code)
	}

	// Explicit reconcile_clear clears uncertain lease and unblocks Local->Shared.
	if err := restarted.leases.Release(readerName, "call-op-1", true); err != nil {
		t.Fatalf("reconcile release failed: %v", err)
	}
	if _, status, code := restarted.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: readerName,
		Mode:       readerModeShared,
	}); status != http.StatusOK {
		t.Fatalf("Local->Shared after reconcile_clear failed: %d %s", status, code)
	}
}

func TestCompositeUSBParentMutualExclusionAndFailClosedLineage(t *testing.T) {
	parentKeyModem := `USB\VID_2C7C&PID_0125&MI_03\SERIAL99`
	parentKeyReader := `USB\VID_2C7C&PID_0125&MI_00\SERIAL99`
	if normalizeCompositeUSBParentKey(parentKeyModem) != normalizeCompositeUSBParentKey(parentKeyReader) {
		t.Fatalf("composite interfaces did not normalize to same parent: %q vs %q",
			normalizeCompositeUSBParentKey(parentKeyModem), normalizeCompositeUSBParentKey(parentKeyReader))
	}

	res := newUSBParentReservation(nil)
	res.resolveReaderFn = func(readerName string) (string, bool, error) {
		if readerName == "Quectel Reader 0" {
			return parentKeyReader, true, nil
		}
		return "", false, errors.New("lineage unavailable")
	}
	res.resolveDeviceFn = func(instanceID string) (string, error) {
		if instanceID == parentKeyModem {
			return parentKeyModem, nil
		}
		return "", errors.New("lineage unavailable")
	}

	if err := res.ReserveRaw("860000000000001", parentKeyModem); err != nil {
		t.Fatalf("ReserveRaw: %v", err)
	}
	if err := res.ReserveLocal("Quectel Reader 0", "Quectel Reader 0"); err != errCompositeUSBParentConflict {
		t.Fatalf("ReserveLocal on raw-owned composite USB parent = %v, want errCompositeUSBParentConflict", err)
	}
	res.ReleaseRaw("860000000000001")

	if err := res.ReserveLocal("Quectel Reader 0", "Quectel Reader 0"); err != nil {
		t.Fatalf("ReserveLocal after raw release: %v", err)
	}
	if err := res.ReserveRaw("860000000000001", parentKeyModem); err != errCompositeUSBParentConflict {
		t.Fatalf("ReserveRaw on local-owned composite USB parent = %v, want errCompositeUSBParentConflict", err)
	}

	// When requireLineage is enabled with an active raw owner, unresolvable USB lineage must FAIL CLOSED.
	res.SetRequireLineage(true)
	if err := res.ReserveRaw("860000000000002", `USB\VID_1234&PID_5678\OTHER`); err != nil {
		t.Fatalf("ReserveRaw(unrelated): %v", err)
	}
	if err := res.ReserveLocal("Unknown Reader X", "Unknown Reader X"); err != errUSBLineageUnavailable {
		t.Fatalf("unresolvable lineage with requireLineage=true = %v, want errUSBLineageUnavailable", err)
	}
	res.ReleaseRaw("860000000000002")

	// ReconcileRawSnapshot registers active captures cleanly.
	res.SetRequireLineage(false)
	res.ReleaseLocal("Quectel Reader 0")
	err := res.ReconcileRawSnapshot(rawcapture.Snapshot{
		Captures: []rawcapture.Record{{
			Pair:         rawcapture.Pair{EquipmentID: "860000000000001", CardID: "89440001"},
			AttachmentID: parentKeyModem,
		}},
	}, nil)
	if err != nil {
		t.Fatalf("ReconcileRawSnapshot: %v", err)
	}
	if err := res.ReserveLocal("Quectel Reader 0", "Quectel Reader 0"); err != errCompositeUSBParentConflict {
		t.Fatalf("ReconcileRawSnapshot did not fence local mode: %v", err)
	}
}

func TestCorruptReaderModesQuarantinesFailClosed(t *testing.T) {
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "reader-modes.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	coord := newLocalReaderCoordinator(stateDir, true, "win-agent-1", nil)
	if coord.AllowCoreShare("Reader 0") {
		t.Fatal("corrupt reader-modes.json must fail closed and refuse Core sharing")
	}
	if _, status, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader 0",
		Mode:       readerModeLocal,
	}); status != http.StatusServiceUnavailable || code != "reader_mode_state_corrupt" {
		t.Fatalf("corrupt state switch = (%d, %q), want (503, reader_mode_state_corrupt)", status, code)
	}
}

func TestLocalBootstrapAndReaderModeHardwareControlAuthorization(t *testing.T) {
	stateDir := t.TempDir()
	coord := newLocalReaderCoordinator(stateDir, false, "win-agent-auth", nil)
	var settings config
	settings.Agent.ID = "win-agent-auth"
	settings.Agent.ServerURL = "wss://secret-core.invalid/v1/agent/ws"
	settings.Agent.ServerToken = "super-secret-agent-token"

	h := &localManagementHandler{
		settings:       settings,
		session:        "sess-1",
		slots:          make(chan struct{}, 2),
		enableLocalOps: true,
		ops: localManagementOps{
			coordinator: coord,
		},
	}

	// HardwareControl-only caller succeeds on /v1/local/bootstrap and does NOT learn AgentID or Core URL.
	req := httptest.NewRequest(http.MethodGet, "/v1/local/bootstrap", nil)
	req = req.WithContext(withLocalManagementCaller(req.Context(), localManagementCaller{
		UserSID:         "S-1-5-21-2001",
		HardwareControl: true,
		GrantRevision:   "rev-1",
		ServiceSession:  "sess-1",
	}))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("HardwareControl /v1/local/bootstrap status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var boot localBootstrapResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &boot); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	if !boot.PipeCapabilities.HardwareControl || boot.PipeCapabilities.ConnectionAuthority || boot.AgentID != "" {
		t.Fatalf("unexpected HardwareControl-only bootstrap response: %+v", boot)
	}
	if bytes.Contains(rr.Body.Bytes(), []byte("secret-core")) || bytes.Contains(rr.Body.Bytes(), []byte("super-secret")) {
		t.Fatalf("bootstrap response leaked secret config fields: %s", rr.Body.String())
	}

	// Connection-only caller (without HardwareControl) must be rejected on /v1/local/readers/mode.
	modeBody := bytes.NewBufferString(`{"reader_name":"Reader 0","mode":"local"}`)
	modeReq := httptest.NewRequest(http.MethodPost, "/v1/local/readers/mode", modeBody)
	modeReq = modeReq.WithContext(withLocalManagementCaller(modeReq.Context(), localManagementCaller{
		UserSID:             "S-1-5-21-2002",
		ConnectionAuthority: true,
		HardwareControl:     false,
		GrantRevision:       "rev-1",
		ServiceSession:      "sess-1",
	}))
	modeRR := httptest.NewRecorder()
	h.ServeHTTP(modeRR, modeReq)
	if modeRR.Code != http.StatusForbidden {
		t.Fatalf("non-HardwareControl /v1/local/readers/mode status = %d, want 403", modeRR.Code)
	}

	// HardwareControl caller succeeds on /v1/local/readers/mode.
	modeBody2 := bytes.NewBufferString(`{"reader_name":"Reader 0","mode":"local"}`)
	modeReq2 := httptest.NewRequest(http.MethodPost, "/v1/local/readers/mode", modeBody2)
	modeReq2 = modeReq2.WithContext(withLocalManagementCaller(modeReq2.Context(), localManagementCaller{
		UserSID:         "S-1-5-21-2001",
		HardwareControl: true,
		GrantRevision:   "rev-1",
		ServiceSession:  "sess-1",
	}))
	modeRR2 := httptest.NewRecorder()
	h.ServeHTTP(modeRR2, modeReq2)
	if modeRR2.Code != http.StatusOK {
		t.Fatalf("HardwareControl /v1/local/readers/mode status = %d, body=%s", modeRR2.Code, modeRR2.Body.String())
	}

	// Direct EUICCProfileDelete on /v1/local/esim/profile MUST be rejected with 400 (BLOCKER 2).
	bypassBody := bytes.NewBufferString(`{"operation_id":"op-1","reader_name":"Reader 0","session_generation":"g1","ownership_generation":2,"eid":"89000000000000000000000000000001","iccid":"8944000000000000001","action":"delete"}`)
	bypassReq := httptest.NewRequest(http.MethodPost, "/v1/local/esim/profile", bypassBody)
	bypassReq = bypassReq.WithContext(withLocalManagementCaller(bypassReq.Context(), localManagementCaller{
		UserSID:         "S-1-5-21-2001",
		HardwareControl: true,
		GrantRevision:   "rev-1",
		ServiceSession:  "sess-1",
	}))
	bypassRR := httptest.NewRecorder()
	h.ServeHTTP(bypassRR, bypassReq)
	if bypassRR.Code != http.StatusBadRequest || !bytes.Contains(bypassRR.Body.Bytes(), []byte("profile_delete_requires_retention_workflow")) {
		t.Fatalf("direct delete bypass = (%d, %s), want 400 profile_delete_requires_retention_workflow", bypassRR.Code, bypassRR.Body.String())
	}
}

func TestInspectUnresolvedLocalStateDirDetectsEUICCDownloadsAndDeletions(t *testing.T) {
	dir := t.TempDir()
	if reasons := inspectUnresolvedLocalStateDir(dir); len(reasons) != 0 {
		t.Fatalf("empty dir reported unresolved reasons: %v", reasons)
	}

	// Pending local eSIM deletion must be flagged.
	delStore := openLocalESIMDeleteStore(filepath.Join(dir, "local-esim-deletions.json"))
	if _, _, err := delStore.BeginDeletion(localESIMDeletionRecord{
		OperationID: "del-1",
		EID:         "89049032005008882600000000000001",
		ICCID:       "8944000000000000001",
	}); err != nil {
		t.Fatal(err)
	}
	if reasons := inspectUnresolvedLocalStateDir(dir); len(reasons) == 0 {
		t.Fatal("pending local eSIM deletion was not flagged as unresolved")
	}
	_ = os.Remove(filepath.Join(dir, "local-esim-deletions.json"))

	// Unresolved euicc-downloads.db must be flagged.
	dlStore, err := agentsim.OpenDownloadStore(filepath.Join(dir, "euicc-downloads.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, _, err := dlStore.Begin(agentsim.DownloadRecord{
		SchemaVersion: 1,
		OperationID:   "dl-1",
		EID:           "89049032005008882600000000000001",
		Job: agentlink.EUICCDownloadJob{
			State:     agentlink.EUICCDownloadRunning,
			Stage:     agentlink.EUICCDownloadStageInstall,
			StartedAt: now,
			UpdatedAt: now,
		},
	}); err != nil {
		_ = dlStore.Close()
		t.Fatal(err)
	}
	_ = dlStore.Close()
	if reasons := inspectUnresolvedLocalStateDir(dir); len(reasons) == 0 {
		t.Fatal("unresolved euicc-downloads.db was not flagged")
	}
}

func TestUSBParentReservationSiblingReadersKeepProtection(t *testing.T) {
	res := newUSBParentReservation(nil)
	parent := `USB\VID_1234&PID_5678\SER99`
	res.resolveReaderFn = func(readerName string) (string, bool, error) {
		return parent, true, nil
	}
	if err := res.ReserveLocal("Reader A", ""); err != nil {
		t.Fatalf("ReserveLocal(A): %v", err)
	}
	if err := res.ReserveLocal("Reader B", ""); err != nil {
		t.Fatalf("ReserveLocal(B): %v", err)
	}
	// Releasing sibling B MUST NOT drop composite parent protection held by A (H11).
	res.ReleaseLocal("Reader B")
	if err := res.ReserveRaw("eq-1", parent); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("ReserveRaw after sibling B release = %v, want errCompositeUSBParentConflict", err)
	}
	// Only after A also releases may Raw capture reserve the parent.
	res.ReleaseLocal("Reader A")
	if err := res.ReserveRaw("eq-1", parent); err != nil {
		t.Fatalf("ReserveRaw after both A and B released: %v", err)
	}
}

func TestCallLeaseConfirmEndedClearsUncertainAndMaintenanceMutualExclusion(t *testing.T) {
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	caller := localManagementCaller{
		UserSID:         "S-1-5-21-777",
		HardwareControl: true,
		GrantRevision:   "rev-1",
		ServiceSession:  "sess-1",
	}

	// H2: confirm_ended clears an uncertain lease for the exact owning caller & OperationID,
	// whereas ordinary release rejects uncertain leases.
	if _, err := coord.leases.Acquire(localCallLease{
		ReaderName:          "Reader 0",
		ICCID:               "8944000000000000001",
		OwnershipGeneration: "2",
		OperationID:         "call-op-1",
		CallerSID:           caller.UserSID,
		GrantRevision:       caller.GrantRevision,
		ServiceSession:      caller.ServiceSession,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.leases.MarkUncertainOwned("Reader 0", "call-op-1", caller, caller.ServiceSession); err != nil {
		t.Fatal(err)
	}
	if err := coord.leases.ReleaseOwned("Reader 0", "call-op-1", false, caller, caller.ServiceSession); !errors.Is(err, errLocalCallLeaseConflict) {
		t.Fatalf("ordinary release on uncertain lease = %v, want errLocalCallLeaseConflict", err)
	}
	if err := coord.leases.ConfirmTerminatedOwned("Reader 0", "wrong-op", caller, caller.ServiceSession); !errors.Is(err, errLocalCallLeaseConflict) {
		t.Fatalf("confirm_ended with wrong op = %v, want errLocalCallLeaseConflict", err)
	}
	if err := coord.leases.ConfirmTerminatedOwned("Reader 0", "call-op-1", caller, caller.ServiceSession); err != nil {
		t.Fatalf("confirm_ended on uncertain lease failed: %v", err)
	}
	if _, exists, err := coord.leases.Get("Reader 0"); err != nil || exists {
		t.Fatalf("lease still exists after confirm_ended: exists=%t err=%v", exists, err)
	}
}

func TestInspectUnresolvedLocalStateDirDoesNotMutateEmptyOrCorruptBoltDB(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "euicc-downloads.db")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// H14: Even with allowLockedEUICCDB=true, an empty/corrupt DB MUST be reported
	// as unresolved and MUST remain 0 bytes on disk (never initialized by inspection).
	reasons := inspectUnresolvedLocalStateDirOptions(dir, true)
	if len(reasons) == 0 {
		t.Fatal("expected empty/corrupt euicc-downloads.db to report unresolved even with allowLockedEUICCDB=true")
	}
	fi, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Fatalf("read-only inspection mutated empty euicc-downloads.db to %d bytes", fi.Size())
	}
}

type failingDisconnectCard struct {
	closeErr   error
	iccidBytes []byte
	efSelected bool
}

func (c *failingDisconnectCard) BeginTransaction() error { return nil }
func (c *failingDisconnectCard) EndTransaction() error   { return nil }
func (c *failingDisconnectCard) Transmit(cmd []byte) ([]byte, error) {
	if len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x3F && cmd[6] == 0x00 {
		c.efSelected = false
		return []byte{0x90, 0x00}, nil
	}
	if len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x2F && cmd[6] == 0xE2 && len(c.iccidBytes) > 0 {
		c.efSelected = true
		return []byte{0x90, 0x00}, nil
	}
	if len(cmd) >= 5 && cmd[1] == 0xB0 && c.efSelected && len(c.iccidBytes) > 0 {
		out := append([]byte(nil), c.iccidBytes...)
		out = append(out, 0x90, 0x00)
		return out, nil
	}
	return []byte{0x6A, 0x82}, nil
}
func (c *failingDisconnectCard) Close() error { return c.closeErr }

type failingDisconnectConnector struct {
	card agentsim.Card
}

func (c failingDisconnectConnector) Connect(string) (agentsim.Card, error) { return c.card, nil }
func (c failingDisconnectConnector) ConnectExclusive(string) (agentsim.Card, error) {
	return c.card, nil
}

func TestSetReaderModeQuarantinesAndRetainsUSBOnFailedPhysicalDisconnect(t *testing.T) {
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	parent := `USB\VID_1234&PID_9999\S1`
	coord.usbParents.resolveReaderFn = func(string) (string, bool, error) { return parent, true, nil }

	// Switch to local cleanly first (no active session yet).
	resp, status, errCode := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader FailClose",
		Mode:       readerModeLocal,
	})
	if errCode != "" || status != http.StatusOK || !resp.OK {
		t.Fatalf("initial local switch = (%+v, %d, %q)", resp, status, errCode)
	}

	// Start a live session whose physical card.Close() fails.
	mgr, err := agentsim.NewManager(failingDisconnectConnector{card: &failingDisconnectCard{closeErr: errors.New("SCardDisconnect timeout")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(string) bool { return true })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- mgr.Run(ctx, agentreader.Reader{
			Name:              "Reader FailClose",
			CardPresent:       true,
			SessionGeneration: "phys-fc-o2",
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := mgr.FindSessionByReader("Reader FailClose"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// B4: Local -> Shared MUST fail closed with 503 reader_disconnect_unconfirmed,
	// durably quarantine AllowCoreShare, AND retain the USB parent reservation!
	_, status, errCode = coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader FailClose",
		Mode:       readerModeShared,
	})
	if status != http.StatusServiceUnavailable || errCode != "reader_disconnect_unconfirmed" {
		t.Fatalf("failed disconnect switch = (%d, %q), want 503 reader_disconnect_unconfirmed", status, errCode)
	}
	if coord.AllowCoreShare("Reader FailClose") {
		t.Fatal("quarantined reader unexpectedly allowed Core sharing")
	}
	if err := coord.usbParents.ReserveRaw("eq-conflict", parent); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("expected USB parent reservation retained after disconnect failure, got %v", err)
	}
	cancel()
	<-done

	// B4 restart check: reopening coordinator from disk MUST preserve quarantine,
	// block AllowCoreShare, AND reconstruct the composite USB parent reservation!
	reopened := newLocalReaderCoordinator(dir, false, "", nil)
	reopened.usbParents.resolveReaderFn = func(string) (string, bool, error) { return parent, true, nil }
	reopened.seedStartupLocalUSBReservationsLocked()
	if reopened.AllowCoreShare("Reader FailClose") {
		t.Fatal("B4 regression: restarted coordinator allowed Core sharing on durably quarantined reader")
	}
	if err := reopened.usbParents.ReserveRaw("eq-conflict-2", parent); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("B4 regression: restarted coordinator dropped USB parent fence: %v", err)
	}
	// Once no stuck session remains, explicit SetReaderMode(shared) recovers cleanly and clears quarantine.
	recResp, recStatus, recErr := reopened.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader FailClose",
		Mode:       readerModeShared,
	})
	if recErr != "" || recStatus != http.StatusOK || !recResp.OK {
		t.Fatalf("B4 recovery switch = (%+v, %d, %q)", recResp, recStatus, recErr)
	}
	if !reopened.AllowCoreShare("Reader FailClose") {
		t.Fatal("B4 recovery did not restore AllowCoreShare")
	}

	// B4 Shared->Local after Core release token + failed disconnect:
	// restarting coordinator MUST NOT advertise reader back to Core!
	dir2 := t.TempDir()
	coord2 := newLocalReaderCoordinator(dir2, true, "agent-b4", nil)
	coord2.usbParents.resolveReaderFn = func(string) (string, bool, error) { return parent, true, nil }
	det := &fakeSharedReaderDetacher{
		connected: true,
		resp:      agentlink.ReaderDetachResponse{Accepted: true, ReleaseToken: "tok-b4-released"},
	}
	coord2.detacher = det
	mgr2, err := agentsim.NewManager(failingDisconnectConnector{card: &failingDisconnectCard{closeErr: errors.New("SCardDisconnect hung")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	coord2.standalone = mgr2
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() {
		done2 <- mgr2.Run(ctx2, agentreader.Reader{
			Name:              "Reader S2L",
			CardPresent:       true,
			SessionGeneration: "phys-s2l-o1",
		})
	}()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := mgr2.FindSessionByReader("Reader S2L"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, st2, code2 := coord2.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader S2L",
		Mode:       readerModeLocal,
	})
	if st2 != http.StatusServiceUnavailable || code2 != "reader_disconnect_unconfirmed" {
		t.Fatalf("S2L failed disconnect = (%d, %q), want 503 reader_disconnect_unconfirmed", st2, code2)
	}
	cancel2()
	<-done2
	reopened2 := newLocalReaderCoordinator(dir2, true, "agent-b4", nil)
	if reopened2.AllowCoreShare("Reader S2L") {
		t.Fatal("B4 regression: restarted coordinator re-advertised reader to Core after release token + failed disconnect!")
	}

	// B4 + H12: Ambiguous RPC failure (e.g. socket drop/timeout after Core may have
	// accepted detach) MUST durably persist PendingTargetMode + PendingDetachOpID
	// BEFORE the RPC, keep AllowCoreShare=false across restart, reuse the EXACT
	// PendingDetachOpID on same-ProcessGeneration retry, and reconcile cleanly on
	// new-ProcessGeneration restart when Core reports core_reader_not_found!
	dir3 := t.TempDir()
	coord3 := newLocalReaderCoordinator(dir3, true, "agent-b4-rpc", nil)
	det3 := &fakeSharedReaderDetacher{
		connected: true,
		procGen:   "proc-same-1",
		err:       errors.New("websocket connection dropped mid-detach"),
	}
	coord3.detacher = det3
	_, st3, code3 := coord3.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader PreRPC",
		Mode:       readerModeLocal,
	})
	if st3 != http.StatusConflict || code3 != "remote_ownership_unconfirmed" {
		t.Fatalf("ambiguous RPC detach = (%d, %q), want 409 remote_ownership_unconfirmed", st3, code3)
	}
	firstOpID := det3.lastReq.OperationID
	if firstOpID == "" {
		t.Fatal("expected non-empty detach OperationID")
	}
	if coord3.AllowCoreShare("Reader PreRPC") {
		t.Fatal("B4 regression: ambiguous detach RPC lowered AllowCoreShare fence")
	}
	// B4: Requesting the OPPOSITE target mode (shared) while a Shared->Local detach
	// is unresolved MUST fail closed, preserve PendingDetachOpID, and keep Core
	// publication blocked!
	_, stOpp, codeOpp := coord3.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader PreRPC",
		Mode:       readerModeShared,
	})
	if stOpp != http.StatusConflict || codeOpp != "core_detach_reconciliation_required" {
		t.Fatalf("B4 regression: opposite-target shared request during pending detach = (%d, %q), want 409 core_detach_reconciliation_required", stOpp, codeOpp)
	}
	if coord3.AllowCoreShare("Reader PreRPC") {
		t.Fatal("B4 regression: opposite-target shared request re-enabled AllowCoreShare!")
	}
	if rawAfterOpp, rawErr := coord3.modes.rawRecord("Reader PreRPC"); rawErr != nil || rawAfterOpp.PendingDetachOpID != firstOpID {
		t.Fatalf("B4 regression: opposite-target shared request cleared PendingDetachOpID: rec=%+v err=%v", rawAfterOpp, rawErr)
	}
	// Reopen coordinator from disk (simulating restart/reconnect) -> MUST still be fenced!
	reopened3 := newLocalReaderCoordinator(dir3, true, "agent-b4-rpc", nil)
	if reopened3.AllowCoreShare("Reader PreRPC") {
		t.Fatal("B4 regression: restarted coordinator lost pre-RPC detach fence!")
	}
	// Same ProcessGeneration retry (WS reconnect) MUST preserve exact OperationID!
	det3Retry := &fakeSharedReaderDetacher{
		connected: true,
		procGen:   "proc-same-1",
		err:       &agentlink.RemoteError{Kind: "failed", Code: "core_detach_release_failed"},
	}
	reopened3.detacher = det3Retry
	_, stRetry, codeRetry := reopened3.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader PreRPC",
		Mode:       readerModeLocal,
	})
	if stRetry != http.StatusConflict || codeRetry != "core_detach_release_failed" {
		t.Fatalf("same-proc retry = (%d, %q), want 409 core_detach_release_failed", stRetry, codeRetry)
	}
	if det3Retry.lastReq.OperationID != firstOpID {
		t.Fatalf("H12/B4 regression: retry changed OperationID from %q to %q", firstOpID, det3Retry.lastReq.OperationID)
	}
	// H12: New ProcessGeneration restart MUST NOT clear the handoff fence on
	// core_reader_not_found — it MUST reuse the original PendingDetachOpID with
	// ReconcilePriorDetach=true and require Core to return Accepted=true + ReleaseToken!
	reopened3Restart := newLocalReaderCoordinator(dir3, true, "agent-b4-rpc", nil)
	detRestartFail := &fakeSharedReaderDetacher{
		connected: true,
		procGen:   "proc-new-2",
		err:       &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_not_found"},
	}
	reopened3Restart.detacher = detRestartFail
	_, stNotFound, codeNotFound := reopened3Restart.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader PreRPC",
		Mode:       readerModeLocal,
	})
	if stNotFound != http.StatusConflict || codeNotFound != "core_reader_not_found" {
		t.Fatalf("H12 regression: core_reader_not_found after restart = (%d, %q), want 409 core_reader_not_found", stNotFound, codeNotFound)
	}
	if reopened3Restart.AllowCoreShare("Reader PreRPC") {
		t.Fatal("H12 regression: core_reader_not_found cleared sharing fence!")
	}
	if detRestartFail.lastReq.OperationID != firstOpID || !detRestartFail.lastReq.ReconcilePriorDetach {
		t.Fatalf("H12 regression: restarted reconcile req = %+v, want OperationID=%q ReconcilePriorDetach=true", detRestartFail.lastReq, firstOpID)
	}
	if _, recErr := reopened3Restart.modes.Record("Reader PreRPC"); recErr == nil {
		t.Fatal("H12 regression: core_reader_not_found cleared reader quarantine!")
	}
	reopened3Restart.modes.mu.Lock()
	persistedOpID := reopened3Restart.modes.data.Readers["Reader PreRPC"].PendingDetachOpID
	reopened3Restart.modes.mu.Unlock()
	if persistedOpID != firstOpID {
		t.Fatalf("H12 regression: core_reader_not_found dropped PendingDetachOpID: got %q want %q", persistedOpID, firstOpID)
	}
	// Once Core confirms release with Accepted=true + ReleaseToken, transition to local succeeds!
	detRestartOK := &fakeSharedReaderDetacher{
		connected: true,
		procGen:   "proc-new-2",
		resp:      agentlink.ReaderDetachResponse{Accepted: true, ReleaseToken: "tok-reconciled"},
	}
	reopened3Restart.detacher = detRestartOK
	rec3Resp, st3Rec, code3Rec := reopened3Restart.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader PreRPC",
		Mode:       readerModeLocal,
	})
	if st3Rec != http.StatusOK || code3Rec != "" || rec3Resp.SharingMode != readerModeLocal {
		t.Fatalf("H12 restarted confirmed reconciliation = (%+v, %d, %q), want 200 local", rec3Resp, st3Rec, code3Rec)
	}
	if detRestartOK.lastReq.OperationID != firstOpID || !detRestartOK.lastReq.ReconcilePriorDetach {
		t.Fatalf("H12 regression: confirmed reconcile req = %+v, want OperationID=%q ReconcilePriorDetach=true", detRestartOK.lastReq, firstOpID)
	}
}

func TestUnresolvedESIMDeletionBlocksHandoffAndCallLeaseUntilArchived(t *testing.T) {
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)

	resp, status, errCode := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Del",
		Mode:       readerModeLocal,
	})
	if errCode != "" || status != http.StatusOK || !resp.OK {
		t.Fatalf("initial SetReaderMode(local) = (%+v, %d, %q)", resp, status, errCode)
	}

	eid := "89049032005008882600000000000099"
	iccid := "8944000000000000099"
	iccidBCD := []byte{0x98, 0x44, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x90, 0xF9}
	opID := "del-h8-op-1"
	if _, created, err := coord.esimDeletions.BeginDeletion(localESIMDeletionRecord{
		OperationID:         opID,
		ReaderName:          "Reader Del",
		SessionGeneration:   "gen-del-1",
		OwnershipGeneration: resp.OwnershipGeneration,
		EID:                 eid,
		ICCID:               iccid,
	}); err != nil || !created {
		t.Fatalf("BeginDeletion = (created=%t, err=%v)", created, err)
	}

	if unresolved, err := coord.esimDeletions.HasUnresolvedForReaderOrEIDs("Reader Del", []string{eid}); err != nil || !unresolved {
		t.Fatalf("H8/H9 regression: pending deletion was not reported unresolved: unresolved=%t err=%v", unresolved, err)
	}
	// H8: Starting a second deletion on the SAME EID while opID is unresolved MUST be rejected!
	if _, _, dupEIDErr := coord.esimDeletions.BeginDeletion(localESIMDeletionRecord{
		OperationID:         "del-h8-op-2",
		ReaderName:          "Reader Del",
		SessionGeneration:   "gen-del-1",
		OwnershipGeneration: resp.OwnershipGeneration,
		EID:                 eid,
		ICCID:               "8944000000000000088",
	}); !errors.Is(dupEIDErr, errLocalESIMDeletionUnresolved) {
		t.Fatalf("H8 regression: second same-EID deletion while unresolved = %v, want errLocalESIMDeletionUnresolved", dupEIDErr)
	}

	// Start a live exclusive agentsim session with real ICCID so AcquireLocalCallLease passes
	// strict B5 hardware tuple authorization and reaches the unresolved-deletion guard.
	mgr, err := agentsim.NewManager(failingDisconnectConnector{card: &failingDisconnectCard{iccidBytes: iccidBCD}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(string) bool { return true })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()
	simCtx, simCancel := context.WithCancel(context.Background())
	simDone := make(chan error, 1)
	go func() {
		simDone <- mgr.Run(simCtx, agentreader.Reader{
			Name:              "Reader Del",
			CardPresent:       true,
			SessionGeneration: "gen-del-1",
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := mgr.FindSessionByReader("Reader Del"); ok && s.Exclusive && s.CardID == iccid {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Both Local->Shared handoff and new local call lease MUST fail closed while unresolved.
	_, status, errCode = coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Del",
		Mode:       readerModeShared,
	})
	if status != http.StatusConflict || errCode != "esim_deletion_unresolved" {
		t.Fatalf("SetReaderMode(shared) during unresolved deletion = (%d, %q), want 409 esim_deletion_unresolved", status, errCode)
	}

	caller := localManagementCaller{
		UserSID:         "S-1-5-21-888",
		HardwareControl: true,
		GrantRevision:   "rev-1",
		ServiceSession:  "sess-del",
	}
	// B5: Omitting SessionGeneration or OwnershipGeneration MUST be rejected.
	if _, stMissing, codeMissing := coord.AcquireLocalCallLease(caller, true, "sess-del", localAuthzRequirements{
		ReaderName:          "Reader Del",
		OwnershipGeneration: resp.OwnershipGeneration,
		CardID:              iccid,
	}, "call-no-sgen", iccid); stMissing != http.StatusBadRequest || codeMissing != "session_generation_required" {
		t.Fatalf("B5 regression: missing SessionGeneration = (%d, %q), want 400 session_generation_required", stMissing, codeMissing)
	}
	if _, stMissing, codeMissing := coord.AcquireLocalCallLease(caller, true, "sess-del", localAuthzRequirements{
		ReaderName:        "Reader Del",
		SessionGeneration: "gen-del-1",
		CardID:            iccid,
	}, "call-no-ogen", iccid); stMissing != http.StatusBadRequest || codeMissing != "ownership_generation_required" {
		t.Fatalf("B5 regression: missing OwnershipGeneration = (%d, %q), want 400 ownership_generation_required", stMissing, codeMissing)
	}

	_, status, errCode = coord.AcquireLocalCallLease(caller, true, "sess-del", localAuthzRequirements{
		ReaderName:          "Reader Del",
		SessionGeneration:   "gen-del-1",
		OwnershipGeneration: resp.OwnershipGeneration,
		RequireOwnershipGen: true,
		CardID:              iccid,
	}, "call-during-del", iccid)
	if status != http.StatusConflict || errCode != "esim_deletion_unresolved" {
		t.Fatalf("AcquireLocalCallLease during unresolved deletion = (%d, %q), want 409 esim_deletion_unresolved", status, errCode)
	}

	// B5: Concurrent duplicate-opKey BeginLocalMaintenance MUST be rejected with 409
	// and MUST NOT release the first caller's maintenance fence!
	_, releaseFirst, st1, code1 := coord.BeginLocalMaintenance(caller, true, "sess-del", localAuthzRequirements{
		ReaderName:          "Reader Del",
		SessionGeneration:   "gen-del-1",
		RequireSessionGen:   true,
		OwnershipGeneration: resp.OwnershipGeneration,
		RequireOwnershipGen: true,
	}, "delete:"+opID, false)
	if st1 != http.StatusOK || code1 != "" {
		t.Fatalf("first BeginLocalMaintenance = (%d, %q)", st1, code1)
	}
	_, _, stDup, codeDup := coord.BeginLocalMaintenance(caller, true, "sess-del", localAuthzRequirements{
		ReaderName:          "Reader Del",
		SessionGeneration:   "gen-del-1",
		RequireSessionGen:   true,
		OwnershipGeneration: resp.OwnershipGeneration,
		RequireOwnershipGen: true,
	}, "delete:"+opID, false)
	if stDup != http.StatusConflict || codeDup != "reader_maintenance_active" {
		t.Fatalf("B5 regression: duplicate opKey BeginLocalMaintenance = (%d, %q), want 409 reader_maintenance_active", stDup, codeDup)
	}
	releaseFirst()

	// Archiving the delete notification + recording recovery resolves the deletion guard.
	if _, err := coord.esimDeletions.SaveArchive(eid, agentlink.EUICCNotificationEntry{
		SequenceNumber: 12,
		Event:          "delete",
		Address:        "smdp.example.invalid",
		ICCID:          iccid,
	}, []byte("signed-delete-notification"), "UK", "TestCarrier"); err != nil {
		t.Fatalf("SaveArchive: %v", err)
	}
	if _, err := coord.esimDeletions.UpdateDeletion(eid, opID, "deleted_observed", "profile_absent_on_recovery", []int64{12}); err != nil {
		t.Fatalf("UpdateDeletion: %v", err)
	}
	if unresolved, err := coord.esimDeletions.HasUnresolvedForReaderOrEIDs("Reader Del", []string{eid}); err != nil || unresolved {
		t.Fatalf("H8/H9 regression: archived recovery deletion still reported unresolved: unresolved=%t err=%v", unresolved, err)
	}

	// H9: Durable replay intent before dispatch, blocking fresh-ID bypass on
	// unresolved intent, immutable per-attempt receipts, cached ack, and forced retry.
	arch, ok, err := coord.esimDeletions.GetArchive(eid, 12)
	if err != nil || !ok {
		t.Fatalf("GetArchive: ok=%t err=%v", ok, err)
	}
	rec1, created1, err := coord.esimDeletions.BeginReplay(eid, 12, "replay-h9-1", arch.SHA256, "smdp.example.invalid", false)
	if err != nil || !created1 || rec1.State != "dispatched_uncertain" {
		t.Fatalf("BeginReplay(1) = (%+v, created=%t, err=%v)", rec1, created1, err)
	}
	// Generating a brand-new OperationID for the same unresolved notification MUST be blocked!
	if _, _, newIDErr := coord.esimDeletions.BeginReplay(eid, 12, "replay-h9-fresh-bypass", arch.SHA256, "smdp.example.invalid", false); !errors.Is(newIDErr, errLocalESIMReplayUncertain) {
		t.Fatalf("H9 regression: fresh OperationID bypassed unresolved replay intent: err=%v, want errLocalESIMReplayUncertain", newIDErr)
	}
	recDup, createdDup, err := coord.esimDeletions.BeginReplay(eid, 12, "replay-h9-1", arch.SHA256, "smdp.example.invalid", false)
	if err != nil || createdDup || recDup.State != "dispatched_uncertain" {
		t.Fatalf("BeginReplay(dup) = (%+v, created=%t, err=%v)", recDup, createdDup, err)
	}
	// First attempt ends unknown; verify explicit force retry creates distinct attempt #2 while keeping attempt #1 immutable!
	arch1, err := coord.esimDeletions.CompleteReplay(eid, 12, "replay-h9-1", "unknown", "timeout", false)
	if err != nil || len(arch1.ReplayReceipts) != 1 {
		t.Fatalf("CompleteReplay(attempt1) = (%d receipts, err=%v)", len(arch1.ReplayReceipts), err)
	}
	ts1 := arch1.ReplayReceipts[0].ReplayedAt
	// Repeat CompleteReplay for same attempt #1 MUST preserve original timestamp & outcome immutably!
	time.Sleep(5 * time.Millisecond)
	arch1Dup, err := coord.esimDeletions.CompleteReplay(eid, 12, "replay-h9-1", "acknowledged", "late-overwrite", true)
	if err != nil || len(arch1Dup.ReplayReceipts) != 1 || !arch1Dup.ReplayReceipts[0].ReplayedAt.Equal(ts1) || arch1Dup.ReplayReceipts[0].Outcome != "unknown" {
		t.Fatalf("H9 regression: duplicate CompleteReplay mutated immutable receipt: %+v err=%v", arch1Dup.ReplayReceipts, err)
	}
	recForce, createdForce, err := coord.esimDeletions.BeginReplay(eid, 12, "replay-h9-1", arch.SHA256, "smdp.example.invalid", true)
	if err != nil || !createdForce || recForce.Attempt != 2 {
		t.Fatalf("BeginReplay(forceRetry) = (%+v, created=%t, err=%v)", recForce, createdForce, err)
	}
	archAfter, err := coord.esimDeletions.CompleteReplay(eid, 12, "replay-h9-1", "acknowledged", "", true)
	if err != nil || len(archAfter.ReplayReceipts) != 2 || archAfter.ReplayReceipts[0].Outcome != "unknown" || archAfter.ReplayReceipts[1].Outcome != "acknowledged" {
		t.Fatalf("H9 regression: forced retry receipts = %+v (want immutable attempt1 + attempt2), err=%v", archAfter.ReplayReceipts, err)
	}
	recAck, createdAck, err := coord.esimDeletions.BeginReplay(eid, 12, "replay-h9-1", arch.SHA256, "smdp.example.invalid", false)
	if err != nil || createdAck || !recAck.Acknowledged {
		t.Fatalf("H9 regression: BeginReplay after ack = (%+v, created=%t, err=%v)", recAck, createdAck, err)
	}

	resp, status, errCode = coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Del",
		Mode:       readerModeShared,
	})
	if errCode != "" || status != http.StatusOK || !resp.OK {
		t.Fatalf("SetReaderMode(shared) after recovery archive = (%+v, %d, %q)", resp, status, errCode)
	}
	simCancel()
	<-simDone
}

func TestUSBSiblingRawOwnersAndRawSnapshotQuarantineReconciliation(t *testing.T) {
	// H11a: Two raw equipment IDs on the same composite parent keep parent protection
	// when only one is released.
	res := newUSBParentReservation(nil)
	parent := `USB\VID_2C7C&PID_0125\MODEM1`
	res.resolveReaderFn = func(string) (string, bool, error) { return parent, true, nil }
	if err := res.ReserveRaw("eq-a", parent); err != nil {
		t.Fatal(err)
	}
	if err := res.ReserveRaw("eq-b", parent); err != nil {
		t.Fatal(err)
	}
	res.ReleaseRaw("eq-b")
	if err := res.ReserveLocal("Reader Sibling", ""); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("H11 regression: releasing sibling raw eq-b dropped parent fence held by eq-a: %v", err)
	}
	res.ReleaseRaw("eq-a")
	if err := res.ReserveLocal("Reader Sibling", ""); err != nil {
		t.Fatalf("ReserveLocal after both raw owners released: %v", err)
	}
	res.ReleaseLocal("Reader Sibling")

	// H11c: Stale raw snapshot reconciliation MUST NOT remove a newer ReserveRaw
	// admitted after the snapshot generation was captured!
	staleGen := res.CurrentGeneration()
	emptySnap := rawcapture.Snapshot{}
	if err := res.ReserveRaw("eq-concurrent-new", parent); err != nil {
		t.Fatalf("ReserveRaw concurrent: %v", err)
	}
	if err := res.ReconcileRawSnapshotAt(emptySnap, nil, staleGen); err != nil {
		t.Fatalf("ReconcileRawSnapshotAt: %v", err)
	}
	if err := res.ReserveLocal("Reader Sibling", ""); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("H11 regression: stale snapshot removed newer raw reservation eq-concurrent-new: %v", err)
	}
	res.ReleaseRaw("eq-concurrent-new")

	// H11e: ReserveRaw BEFORE watermark while ArmCapture has not yet persisted a
	// durable record -> ReconcileRawSnapshotAt(emptySnap, nil, watermark) MUST NOT
	// prune the uncommitted pending reservation! Even after CommitRaw, a stale
	// snapshot with the old watermark STILL cannot prune it!
	if err := res.ReserveRaw("eq-before-watermark", parent); err != nil {
		t.Fatalf("ReserveRaw before watermark: %v", err)
	}
	watermark := res.CurrentGeneration()
	if err := res.ReconcileRawSnapshotAt(emptySnap, nil, watermark); err != nil {
		t.Fatalf("ReconcileRawSnapshotAt(before commit): %v", err)
	}
	if err := res.ReserveLocal("Reader Sibling", ""); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("H11 regression: snapshot reconciliation pruned uncommitted raw reservation made before watermark: %v", err)
	}
	res.CommitRaw("eq-before-watermark")
	if err := res.ReconcileRawSnapshotAt(emptySnap, nil, watermark); err != nil {
		t.Fatalf("ReconcileRawSnapshotAt(after commit with stale watermark): %v", err)
	}
	if err := res.ReserveLocal("Reader Sibling", ""); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("H11 regression: stale pre-commit watermark pruned committed raw reservation: %v", err)
	}
	res.ReleaseRaw("eq-before-watermark")
	if err := res.ReserveLocal("Reader Sibling", ""); err != nil {
		t.Fatalf("ReserveLocal after confirmed ReleaseRaw failed: %v", err)
	}
	res.ReleaseLocal("Reader Sibling")

	// H11f: Stale snapshot CONTAINING equipment on old parentA MUST NOT overwrite
	// a newer reservation for the same equipment replugged onto parentB!
	const parentA = `USB\VID_2C7C&PID_0125\PARENT_A`
	const parentB = `USB\VID_2C7C&PID_0125\PARENT_B`
	moveRes := newUSBParentReservation(nil)
	moveRes.resolveReaderFn = func(reader string) (string, bool, error) {
		if reader == "Reader On B" {
			return parentB, true, nil
		}
		return parentA, true, nil
	}
	if err := moveRes.ReserveRaw("eq-move", parentA); err != nil {
		t.Fatal(err)
	}
	moveRes.CommitRaw("eq-move")
	moveWatermark := moveRes.CurrentGeneration()
	snapOld := rawcapture.Snapshot{
		Captures: []rawcapture.Record{{
			Pair:       rawcapture.Pair{EquipmentID: "eq-move", CardID: "8944100000000000077"},
			PhysicalID: parentA,
		}},
	}
	// Equipment replugs onto parentB and starts a new capture reservation after moveWatermark!
	if err := moveRes.ReserveRaw("eq-move", parentB); err != nil {
		t.Fatal(err)
	}
	if err := moveRes.ReconcileRawSnapshotAt(snapOld, map[string]string{"eq-move": parentA}, moveWatermark); err != nil {
		t.Fatalf("ReconcileRawSnapshotAt(stale parentA): %v", err)
	}
	if err := moveRes.ReserveLocal("Reader On B", ""); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("H11 regression: stale snapshot moved eq-move back to parentA and dropped parentB fence: %v", err)
	}
	moveRes.CommitRaw("eq-move")
	if err := moveRes.ReconcileRawSnapshotAt(snapOld, map[string]string{"eq-move": parentA}, moveWatermark); err != nil {
		t.Fatalf("ReconcileRawSnapshotAt(after commit on parentB): %v", err)
	}
	if err := moveRes.ReserveLocal("Reader On B", ""); !errors.Is(err, errCompositeUSBParentConflict) {
		t.Fatalf("H11 regression: stale snapshot overwrote committed parentB fence: %v", err)
	}
	moveRes.ReleaseRaw("eq-move")

	// H11d: Coordinator-level interleaving — startup snapshot captures snapGen,
	// raw capture reserves the parent before snapshot returns empty, and local
	// SetReaderMode admission on the same parent MUST still fail closed!
	interDir := t.TempDir()
	interCoord := newLocalReaderCoordinator(interDir, false, "", nil)
	interCoord.usbParents.resolveReaderFn = func(string) (string, bool, error) { return parent, true, nil }
	snapEntered := make(chan struct{})
	snapRelease := make(chan struct{})
	snapDone := make(chan struct{})
	go func() {
		defer close(snapDone)
		interCoord.reconcileStartupRawSnapshot(func() (rawcapture.Snapshot, error) {
			close(snapEntered)
			<-snapRelease
			return rawcapture.Snapshot{}, nil
		})
	}()
	<-snapEntered
	if err := interCoord.usbParents.ReserveRaw("eq-live-interleaved", parent); err != nil {
		t.Fatalf("ReserveRaw interleaved: %v", err)
	}
	close(snapRelease)
	<-snapDone
	if _, st, code := interCoord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Interleaved",
		Mode:       readerModeLocal,
	}); st != http.StatusConflict || code != "composite_usb_parent_raw_mode_active" {
		t.Fatalf("H11 regression: interleaved stale snapshot allowed local admission: (%d, %q), want 409 composite_usb_parent_raw_mode_active", st, code)
	}
	interCoord.usbParents.ReleaseRaw("eq-live-interleaved")

	// H11b: Failed startup raw snapshot reconciliation quarantines local reader and
	// refuses clearing quarantine until raw snapshot succeeds!
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	coord.usbParents.resolveReaderFn = func(string) (string, bool, error) { return parent, true, nil }
	if _, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader RawQ",
		Mode:       readerModeLocal,
	}); st != http.StatusOK || code != "" {
		t.Fatalf("seed local mode = (%d, %q)", st, code)
	}
	rawFail := true
	coord.rawSnapshotFn = func() (rawcapture.Snapshot, error) {
		if rawFail {
			return rawcapture.Snapshot{}, errors.New("raw store I/O error")
		}
		return rawcapture.Snapshot{}, nil
	}
	coord.reconcileStartupRawSnapshot(coord.rawSnapshotFn)
	if err := coord.ReconcileReaderLineage("Reader RawQ"); err == nil {
		t.Fatal("H11 regression: ReconcileReaderLineage cleared quarantine while raw snapshot still failed")
	}
	if _, recErr := coord.modes.Record("Reader RawQ"); recErr == nil {
		t.Fatal("H11 regression: reader quarantine was cleared before raw snapshot succeeded")
	}
	rawFail = false
	if err := coord.ReconcileReaderLineage("Reader RawQ"); err != nil {
		t.Fatalf("ReconcileReaderLineage after raw snapshot recovered: %v", err)
	}
	if _, recErr := coord.modes.Record("Reader RawQ"); recErr != nil {
		t.Fatalf("reader remained quarantined after both raw snapshot and local lineage succeeded: %v", recErr)
	}
}

func TestInspectUnresolvedLocalStateDirRespectsRealBoltLockAndImmutability(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "euicc-downloads.db")
	store, err := agentsim.OpenDownloadStore(dbPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// While writer holds the live bbolt lock on euicc-downloads.db:
	// 1. Pre-stop inspection (allowLockedEUICCDB=true) defers only on genuine lock timeout.
	// 2. Post-stop inspection (allowLockedEUICCDB=false) fails closed as unresolved.
	// 3. The file bytes on disk remain untouched.
	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	postStopReasons := inspectUnresolvedLocalStateDirOptions(dir, false)
	if len(postStopReasons) == 0 {
		t.Fatal("H14 regression: post-stop inspection ignored locked euicc-downloads.db")
	}
	preStopReasons := inspectUnresolvedLocalStateDirOptions(dir, true)
	if len(preStopReasons) != 0 {
		t.Fatalf("H14 regression: pre-stop inspection did not defer live bbolt lock timeout: %v", preStopReasons)
	}
	afterBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("H14 regression: read-only inspection modified locked euicc-downloads.db bytes")
	}
	_ = store.Close()
}

type testScriptedEUICCNotif struct {
	Seq     int64
	Event   int // 3 == delete
	ICCID   string
	Address string
}

type testScriptedEUICCCard struct {
	mu              sync.Mutex
	eidHex          string
	cardID          string
	profiles        []string // disabled profile ICCIDs
	notifs          []testScriptedEUICCNotif
	deleteAPDUCount atomic.Int32
}

func (c *testScriptedEUICCCard) BeginTransaction() error { return nil }
func (c *testScriptedEUICCCard) EndTransaction() error   { return nil }
func (c *testScriptedEUICCCard) Close() error            { return nil }

func encodeTestBCDICCID(iccid string) []byte {
	s := strings.TrimSpace(iccid)
	if len(s)%2 != 0 {
		s += "F"
	}
	out := make([]byte, len(s)/2)
	for i := range out {
		lo := byte(0x0F)
		if s[i*2] >= '0' && s[i*2] <= '9' {
			lo = s[i*2] - '0'
		}
		hi := byte(0x0F)
		if s[i*2+1] >= '0' && s[i*2+1] <= '9' {
			hi = s[i*2+1] - '0'
		}
		out[i] = lo | (hi << 4)
	}
	return out
}

func buildTestNotificationMetadataTLV(n testScriptedEUICCNotif) *bertlv.TLV {
	seqBytes, _ := primitive.MarshalInt(sgp22.SequenceNumber(n.Seq)).MarshalBinary()
	bits := make([]bool, n.Event+1)
	bits[n.Event] = true
	evBytes, _ := primitive.MarshalBitString(bits).MarshalBinary()
	if len(bits)%8 == 0 {
		evBytes = evBytes[:len(evBytes)-1]
		evBytes[0] = 0
	}
	children := []*bertlv.TLV{
		bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), seqBytes),
		bertlv.NewValue(bertlv.ContextSpecific.Primitive(1), evBytes),
		bertlv.NewValue(bertlv.Universal.Primitive(12), []byte(n.Address)),
	}
	if n.ICCID != "" {
		enc, _ := sgp22.NewICCID(n.ICCID)
		children = append(children, bertlv.NewValue(bertlv.Application.Primitive(26), enc))
	}
	return bertlv.NewChildren(bertlv.ContextSpecific.Constructed(47), children...)
}

func (c *testScriptedEUICCCard) Transmit(cmd []byte) ([]byte, error) {
	c.mu.Lock()
	eidHex := c.eidHex
	cardID := c.cardID
	profiles := append([]string(nil), c.profiles...)
	notifs := append([]testScriptedEUICCNotif(nil), c.notifs...)
	c.mu.Unlock()

	euiccInit := []byte{0x80, 0xAA, 0x00, 0x00, 0x0A, 0xA9, 0x08, 0x81, 0x00, 0x82, 0x01, 0x01, 0x83, 0x01, 0x07}
	estkProd, _ := hex.DecodeString("A06573746B6D65FFFFFFFFFFFF6D6774")
	estkSE0, _ := hex.DecodeString("A06573746B6D65FFFF4953442D522030")
	estkSE1, _ := hex.DecodeString("A06573746B6D65FFFF4953442D522031")

	switch {
	case len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x3F && cmd[6] == 0x00:
		return []byte{0x90, 0x00}, nil
	case len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x2F && cmd[6] == 0xE2:
		if cardID == "" {
			return []byte{0x6A, 0x82}, nil
		}
		return []byte{0x90, 0x00}, nil
	case len(cmd) == 5 && cmd[1] == 0xB0 && cardID != "":
		return append(encodeTestBCDICCID(cardID), 0x90, 0x00), nil
	case bytes.Equal(cmd, euiccInit):
		return []byte{0x90, 0x00}, nil
	case bytes.Equal(cmd, []byte{0x00, 0x70, 0x00, 0x00, 0x01}):
		return []byte{0x01, 0x90, 0x00}, nil
	case bytes.Equal(cmd, []byte{0x00, 0x70, 0x80, 0x01, 0x00}):
		return []byte{0x90, 0x00}, nil
	case len(cmd) >= 5 && cmd[0] == 0x01 && cmd[1] == 0xA4:
		if bytes.Equal(cmd[5:], estkProd) || bytes.Equal(cmd[5:], estkSE0) || bytes.Equal(cmd[5:], estkSE1) {
			return []byte{0x6A, 0x82}, nil
		}
		return []byte{0x90, 0x00}, nil
	case len(cmd) >= 5 && cmd[1] == 0xE2 && bytes.Contains(cmd, []byte{0xBF, 0x3E}):
		eid, _ := hex.DecodeString(eidHex)
		return append(append([]byte{0xBF, 0x3E, 0x12, 0x5A, 0x10}, eid...), 0x90, 0x00), nil
	case len(cmd) >= 5 && cmd[1] == 0xE2 && bytes.Contains(cmd, []byte{0xBF, 0x2D}):
		var profTLVs []*bertlv.TLV
		for _, iccid := range profiles {
			enc, _ := sgp22.NewICCID(iccid)
			profTLVs = append(profTLVs, bertlv.NewChildren(bertlv.Private.Constructed(3),
				bertlv.NewValue(sgp22.TagICCID, enc),
				bertlv.NewValue(sgp22.TagProfileState, []byte{byte(sgp22.ProfileDisabled)}),
				bertlv.NewValue(sgp22.TagServiceProviderName, []byte("TestTel")),
				bertlv.NewValue(sgp22.TagProfileName, []byte("TestProfile")),
			))
		}
		resp := bertlv.NewChildren(
			bertlv.ContextSpecific.Constructed(45),
			bertlv.NewChildren(bertlv.ContextSpecific.Constructed(0), profTLVs...),
		).Bytes()
		return append(resp, 0x90, 0x00), nil
	case len(cmd) >= 5 && cmd[1] == 0xE2 && bytes.Contains(cmd, []byte{0xBF, 0x29}):
		return []byte{0xBF, 0x29, 0x03, 0x80, 0x01, 0x00, 0x90, 0x00}, nil
	case len(cmd) >= 5 && cmd[1] == 0xE2 && bytes.Contains(cmd, []byte{0xBF, 0x28}):
		var metaTLVs []*bertlv.TLV
		for _, n := range notifs {
			metaTLVs = append(metaTLVs, buildTestNotificationMetadataTLV(n))
		}
		resp := bertlv.NewChildren(
			bertlv.ContextSpecific.Constructed(40),
			bertlv.NewChildren(bertlv.ContextSpecific.Constructed(0), metaTLVs...),
		).Bytes()
		return append(resp, 0x90, 0x00), nil
	case len(cmd) >= 5 && cmd[1] == 0xE2 && bytes.Contains(cmd, []byte{0xBF, 0x2B}):
		// Match requested sequence number bytes directly inside the BF 2B payload.
		var chosen *testScriptedEUICCNotif
		if len(cmd) > 5 {
			for i := range notifs {
				seqBytes, _ := primitive.MarshalInt(sgp22.SequenceNumber(notifs[i].Seq)).MarshalBinary()
				tagVal := bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), seqBytes).Bytes()
				if bytes.Contains(cmd[5:], tagVal) {
					chosen = &notifs[i]
					break
				}
			}
		}
		if chosen == nil && len(notifs) > 0 {
			chosen = &notifs[0]
		}
		if chosen == nil {
			resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(43),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(1), []byte{1})).Bytes()
			return append(resp, 0x90, 0x00), nil
		}
		meta := buildTestNotificationMetadataTLV(*chosen)
		pending := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(55),
			bertlv.NewChildren(bertlv.ContextSpecific.Constructed(39), meta))
		resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(43),
			bertlv.NewChildren(bertlv.ContextSpecific.Constructed(0), pending)).Bytes()
		return append(resp, 0x90, 0x00), nil
	case len(cmd) >= 5 && cmd[1] == 0xE2 && bytes.Contains(cmd, []byte{0xBF, 0x33}):
		c.deleteAPDUCount.Add(1)
		return []byte{0xBF, 0x33, 0x03, 0x80, 0x01, 0x00, 0x90, 0x00}, nil
	default:
		return []byte{0x6A, 0x82}, nil
	}
}

type testScriptedEUICCConnector struct {
	card *testScriptedEUICCCard
}

func (c *testScriptedEUICCConnector) Connect(string) (agentsim.Card, error) { return c.card, nil }
func (c *testScriptedEUICCConnector) ConnectExclusive(string) (agentsim.Card, error) {
	return c.card, nil
}

func TestDownloadCompletionKeepsAdmissionFenceThroughMarkAndInvalidation(t *testing.T) {
	// B5: Block DownloadStore.Mark at download completion while a real
	// POST /v1/local/call-leases (acquire) reaches localManagementHandler for the
	// pre-install session tuple -> MUST reject both while blocked AND after Mark
	// completes, until a verified replacement post-install session connects!
	const (
		eid   = "89049032005008882600000000000055"
		iccid = "8944000000000000055"
	)
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	card := &testScriptedEUICCCard{eidHex: eid, cardID: iccid}
	dlStore, err := agentsim.OpenDownloadStore(filepath.Join(dir, "euicc-downloads.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer dlStore.Close()
	mgr, err := agentsim.NewManagerWithDownloadStore(&testScriptedEUICCConnector{card: card}, nil, dlStore)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(name string) bool { return !coord.AllowCoreShare(name) })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()

	modeResp, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader B5",
		Mode:       readerModeLocal,
	})
	if st != http.StatusOK || code != "" {
		t.Fatalf("SetReaderMode(local) = (%d, %q)", st, code)
	}

	preCtx, preCancel := context.WithCancel(context.Background())
	preDone := make(chan error, 1)
	go func() {
		preDone <- mgr.Run(preCtx, agentreader.Reader{
			Name:              "Reader B5",
			CardPresent:       true,
			SessionGeneration: "gen-b5-pre",
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := mgr.FindSessionByReader("Reader B5"); ok && s.Exclusive && s.CardID == iccid && s.EUICC != nil && s.EUICC.EID == eid {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	markEntered := make(chan struct{})
	markRelease := make(chan struct{})
	var markHookOnce sync.Once
	mgr.SetDownloadExecutorForTest(func(_ context.Context, _ agentsim.Card, _ agentlink.EUICCDownloadRequest, _ []byte, _ *agentsim.ProxySOCKS5, onStage func(agentlink.EUICCDownloadStage), onMeta func(*agentlink.EUICCDownloadMetadata)) error {
		onStage(agentlink.EUICCDownloadStageInstall)
		onMeta(&agentlink.EUICCDownloadMetadata{ICCID: "8944000000000000056", ProfileName: "NewB5"})
		return nil
	})
	mgr.SetBeforeDownloadStoreMarkForTest(func(opID string, job agentlink.EUICCDownloadJob) {
		if opID == "dl-b5-1" && job.State == agentlink.EUICCDownloadCompleted {
			markHookOnce.Do(func() {
				close(markEntered)
				<-markRelease
			})
		}
	})

	var settings config
	settings.Agent.ID = "win-agent-b5"
	h := &localManagementHandler{
		settings:       settings,
		session:        "svc-b5",
		slots:          make(chan struct{}, 4),
		enableLocalOps: true,
		authorize:      func() error { return nil },
		ops:            localManagementOps{coordinator: coord},
	}
	caller := localManagementCaller{
		UserSID:         "S-1-5-21-5555",
		HardwareControl: true,
		GrantRevision:   "rev-b5",
		ServiceSession:  "svc-b5",
	}
	postJSON := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req = req.WithContext(withLocalManagementCaller(req.Context(), caller))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	dlRR := postJSON("/v1/local/esim/download", localESIMDownloadRequest{
		OperationID:         "dl-b5-1",
		ReaderName:          "Reader B5",
		SessionGeneration:   "gen-b5-pre",
		OwnershipGeneration: modeResp.OwnershipGeneration,
		EID:                 eid,
		Action:              agentlink.EUICCDownloadStart,
		ActivationCode:      "LPA:1$smdp.example.com$MATCHING-B5",
	})
	if dlRR.Code != http.StatusOK {
		t.Fatalf("start download = (%d, %s)", dlRR.Code, dlRR.Body.String())
	}
	select {
	case <-markEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("beforeDownloadStoreMark hook was not reached")
	}

	// While DownloadStore.Mark is blocked, acquiring a call lease on pre-install session MUST fail (409)!
	leaseBlockedRR := postJSON("/v1/local/call-leases", localCallLeaseRequest{
		Action:              "acquire",
		ReaderName:          "Reader B5",
		OperationID:         "call-b5-blocked",
		ICCID:               iccid,
		SessionGeneration:   "gen-b5-pre",
		OwnershipGeneration: strconv.FormatUint(modeResp.OwnershipGeneration, 10),
	})
	if leaseBlockedRR.Code != http.StatusConflict {
		close(markRelease)
		t.Fatalf("B5 regression: call lease admitted while DownloadStore.Mark blocked: (%d, %s), want 409",
			leaseBlockedRR.Code, leaseBlockedRR.Body.String())
	}

	close(markRelease)
	// Wait for completed status AND pre-install session invalidation!
	waitComp := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitComp) {
		stRR := postJSON("/v1/local/esim/download", localESIMDownloadRequest{
			OperationID:         "dl-b5-1",
			ReaderName:          "Reader B5",
			OwnershipGeneration: modeResp.OwnershipGeneration,
			EID:                 eid,
			Action:              agentlink.EUICCDownloadStatus,
		})
		if stRR.Code == http.StatusOK && strings.Contains(stRR.Body.String(), `"completed"`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Pre-install session MUST STILL fail call-lease admission after completion!
	leaseStaleRR := postJSON("/v1/local/call-leases", localCallLeaseRequest{
		Action:              "acquire",
		ReaderName:          "Reader B5",
		OperationID:         "call-b5-stale",
		ICCID:               iccid,
		SessionGeneration:   "gen-b5-pre",
		OwnershipGeneration: strconv.FormatUint(modeResp.OwnershipGeneration, 10),
	})
	if leaseStaleRR.Code != http.StatusConflict {
		t.Fatalf("B5 regression: call lease admitted on invalidated pre-install session: (%d, %s), want 409",
			leaseStaleRR.Code, leaseStaleRR.Body.String())
	}

	preCancel()
	<-preDone

	// Replacement post-install session reconnects -> call lease admission succeeds!
	postCtx, postCancel := context.WithCancel(context.Background())
	postDone := make(chan error, 1)
	go func() {
		postDone <- mgr.Run(postCtx, agentreader.Reader{
			Name:              "Reader B5",
			CardPresent:       true,
			SessionGeneration: "gen-b5-post",
		})
	}()
	defer func() {
		postCancel()
		<-postDone
	}()
	postWait := time.Now().Add(3 * time.Second)
	for time.Now().Before(postWait) {
		if s, ok := mgr.FindSessionByReader("Reader B5"); ok && s.Exclusive && s.SessionGeneration == "gen-b5-post" && s.CardID == iccid {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	leasePostRR := postJSON("/v1/local/call-leases", localCallLeaseRequest{
		Action:              "acquire",
		ReaderName:          "Reader B5",
		OperationID:         "call-b5-post",
		ICCID:               iccid,
		SessionGeneration:   "gen-b5-post",
		OwnershipGeneration: strconv.FormatUint(modeResp.OwnershipGeneration, 10),
	})
	if leasePostRR.Code != http.StatusOK {
		t.Fatalf("B5 regression: call lease on verified post-install session failed: (%d, %s)",
			leasePostRR.Code, leasePostRR.Body.String())
	}
}

func TestESIMDeleteRecoverOnlyEnforcesUnambiguousAttributionWithZeroDeleteAPDUs(t *testing.T) {
	// H8: Exercise POST /v1/local/esim/delete with RecoverOnly=true across:
	// (1) two ICCID-less candidate delete notifications -> 202 post_delete_notification_ambiguous, 0 DELETE APDUs;
	// (2) single ICCID-less notification when another profile from BeforeProfileICCIDs ALSO disappeared -> 202 ambiguous, 0 DELETE APDUs;
	// (3) exact-ICCID notification -> 200 deleted_observed, unresolved fence cleared, 0 DELETE APDUs.
	const (
		eid    = "89049032005008882600000000000088"
		iccidA = "8944000000000000081"
		iccidB = "8944000000000000082"
		opID   = "del-h8-rec-1"
	)
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	card := &testScriptedEUICCCard{
		eidHex:   eid,
		cardID:   iccidB,
		profiles: []string{iccidB}, // iccidA already absent on card!
		notifs: []testScriptedEUICCNotif{
			{Seq: 21, Event: 3, ICCID: "", Address: "smdp.example.invalid"},
			{Seq: 22, Event: 3, ICCID: "", Address: "smdp.example.invalid"},
		},
	}
	mgr, err := agentsim.NewManager(&testScriptedEUICCConnector{card: card}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(name string) bool { return !coord.AllowCoreShare(name) })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()

	modeResp, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader H8",
		Mode:       readerModeLocal,
	})
	if st != http.StatusOK || code != "" {
		t.Fatalf("SetReaderMode(local) = (%d, %q)", st, code)
	}
	simCtx, simCancel := context.WithCancel(context.Background())
	simDone := make(chan error, 1)
	go func() {
		simDone <- mgr.Run(simCtx, agentreader.Reader{
			Name:              "Reader H8",
			CardPresent:       true,
			SessionGeneration: "gen-h8-1",
		})
	}()
	defer func() {
		simCancel()
		<-simDone
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := mgr.FindSessionByReader("Reader H8"); ok && s.Exclusive && s.EUICC != nil && s.EUICC.EID == eid {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if _, created, err := coord.esimDeletions.BeginDeletion(localESIMDeletionRecord{
		OperationID:         opID,
		ReaderName:          "Reader H8",
		SessionGeneration:   "gen-h8-1",
		OwnershipGeneration: modeResp.OwnershipGeneration,
		EID:                 eid,
		ICCID:               iccidA,
		BeforeProfileICCIDs: []string{iccidA, iccidB},
	}); err != nil || !created {
		t.Fatalf("BeginDeletion seed = (created=%t, err=%v)", created, err)
	}

	var settings config
	settings.Agent.ID = "win-agent-h8"
	h := &localManagementHandler{
		settings:       settings,
		session:        "svc-h8",
		slots:          make(chan struct{}, 4),
		enableLocalOps: true,
		authorize:      func() error { return nil },
		ops:            localManagementOps{coordinator: coord},
	}
	caller := localManagementCaller{
		UserSID:         "S-1-5-21-8888",
		HardwareControl: true,
		GrantRevision:   "rev-h8",
		ServiceSession:  "svc-h8",
	}
	callRecover := func() (int, localESIMDeleteResponse) {
		raw, _ := json.Marshal(localESIMDeleteRequest{
			OperationID:         opID,
			ReaderName:          "Reader H8",
			SessionGeneration:   "gen-h8-1",
			OwnershipGeneration: modeResp.OwnershipGeneration,
			EID:                 eid,
			ICCID:               iccidA,
			RecoverOnly:         true,
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/local/esim/delete", bytes.NewReader(raw))
		req = req.WithContext(withLocalManagementCaller(req.Context(), caller))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		var resp localESIMDeleteResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		return rr.Code, resp
	}

	// Case 1: Two ICCID-less delete notifications -> ambiguous (202), unresolved fence kept, 0 DELETE APDUs.
	code1, resp1 := callRecover()
	if code1 != http.StatusAccepted || resp1.Code != "post_delete_notification_ambiguous" || !resp1.NeedsRecover {
		t.Fatalf("H8 regression (2 candidates): status=%d resp=%+v, want 202 post_delete_notification_ambiguous", code1, resp1)
	}
	if unresolved, err := coord.esimDeletions.HasUnresolvedForReaderOrEIDs("Reader H8", []string{eid}); err != nil || !unresolved {
		t.Fatalf("H8 regression: ambiguous recovery cleared unresolved deletion fence: unresolved=%t err=%v", unresolved, err)
	}
	if len(resp1.Archives) < 2 {
		t.Fatalf("H8 regression: candidate notifications were not archived: %d", len(resp1.Archives))
	}

	// Case 2: Both iccidA AND iccidB disappeared, only 1 ICCID-less notification -> still ambiguous!
	card.mu.Lock()
	card.profiles = nil
	card.notifs = []testScriptedEUICCNotif{
		{Seq: 21, Event: 3, ICCID: "", Address: "smdp.example.invalid"},
	}
	card.mu.Unlock()
	code2, resp2 := callRecover()
	if code2 != http.StatusAccepted || resp2.Code != "post_delete_notification_ambiguous" || !resp2.NeedsRecover {
		t.Fatalf("H8 regression (two missing profiles + 1 ICCID-less notif): status=%d resp=%+v, want 202 post_delete_notification_ambiguous", code2, resp2)
	}

	// Case 3: Exact-ICCID notification appears -> resolves cleanly (200), 0 DELETE APDUs!
	card.mu.Lock()
	card.notifs = []testScriptedEUICCNotif{
		{Seq: 21, Event: 3, ICCID: "", Address: "smdp.example.invalid"},
		{Seq: 23, Event: 3, ICCID: iccidA, Address: "smdp.example.invalid"},
	}
	card.mu.Unlock()
	code3, resp3 := callRecover()
	if code3 != http.StatusOK || !resp3.OK || resp3.Operation.State != "deleted_observed" || len(resp3.Operation.Notifications) != 1 || resp3.Operation.Notifications[0] != 23 {
		t.Fatalf("H8 regression (exact ICCID recovery): status=%d resp=%+v, want 200 deleted_observed seq=[23]", code3, resp3)
	}
	if unresolved, err := coord.esimDeletions.HasUnresolvedForReaderOrEIDs("Reader H8", []string{eid}); err != nil || unresolved {
		t.Fatalf("H8 regression: exact recovery left unresolved deletion fence: unresolved=%t err=%v", unresolved, err)
	}
	if gotDeletes := card.deleteAPDUCount.Load(); gotDeletes != 0 {
		t.Fatalf("H8 regression: RecoverOnly transmitted %d ES10c DELETE APDUs, want 0", gotDeletes)
	}
}

func TestUncertainDownloadClosesOwnerBridgeWhileOtherReaderIdle(t *testing.T) {
	// H7: While a SECOND unrelated reader ("Reader Idle") stays connected so
	// HasActiveLiveWork()==true, an uncertain download outcome on "Reader DL" MUST
	// still close its owner-managed proxy listener promptly once its download worker
	// exits, while keeping the EUICCDownloadUncertain receipt queryable!
	const (
		eid   = "89049032005008882600000000000077"
		iccid = "8944000000000000077"
	)
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	cardDL := &testScriptedEUICCCard{eidHex: eid, cardID: iccid}
	cardIdle := &testScriptedEUICCCard{eidHex: "89049032005008882600000000000078", cardID: "8944000000000000078"}
	dlStore, err := agentsim.OpenDownloadStore(filepath.Join(dir, "euicc-downloads.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer dlStore.Close()
	conn := &multiCardConnector{cards: map[string]agentsim.Card{
		"Reader DL":   cardDL,
		"Reader Idle": cardIdle,
	}}
	mgr, err := agentsim.NewManagerWithDownloadStore(conn, nil, dlStore)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(name string) bool { return !coord.AllowCoreShare(name) })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()

	modeDL, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{ReaderName: "Reader DL", Mode: readerModeLocal})
	if st != http.StatusOK || code != "" {
		t.Fatalf("SetReaderMode(Reader DL) = (%d, %q)", st, code)
	}
	_, st, code = coord.SetReaderMode(context.Background(), readerModeSwitchRequest{ReaderName: "Reader Idle", Mode: readerModeLocal})
	if st != http.StatusOK || code != "" {
		t.Fatalf("SetReaderMode(Reader Idle) = (%d, %q)", st, code)
	}
	simCtx, simCancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = mgr.Run(simCtx, agentreader.Reader{Name: "Reader DL", CardPresent: true, SessionGeneration: "gen-dl-h7"})
	}()
	go func() {
		defer wg.Done()
		_ = mgr.Run(simCtx, agentreader.Reader{Name: "Reader Idle", CardPresent: true, SessionGeneration: "gen-idle-h7"})
	}()
	defer func() {
		simCancel()
		wg.Wait()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s1, ok1 := mgr.FindSessionByReader("Reader DL")
		s2, ok2 := mgr.FindSessionByReader("Reader Idle")
		if ok1 && ok2 && s1.EUICC != nil && s1.EUICC.EID == eid && s2.CardID != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	go func() {
		for {
			c, aErr := proxyLn.Accept()
			if aErr != nil {
				return
			}
			_ = c.Close()
		}
	}()
	proxyAddrCh := make(chan string, 1)
	mgr.SetDownloadExecutorForTest(func(_ context.Context, _ agentsim.Card, _ agentlink.EUICCDownloadRequest, _ []byte, proxy *agentsim.ProxySOCKS5, onStage func(agentlink.EUICCDownloadStage), _ func(*agentlink.EUICCDownloadMetadata)) error {
		onStage(agentlink.EUICCDownloadStageInstall)
		if proxy != nil {
			proxyAddrCh <- proxy.Address
		}
		return errors.New("simulated_card_reset_during_install")
	})

	var settings config
	settings.Agent.ID = "win-agent-h7"
	h := &localManagementHandler{
		settings:       settings,
		session:        "svc-h7",
		slots:          make(chan struct{}, 4),
		enableLocalOps: true,
		authorize:      func() error { return nil },
		ops:            localManagementOps{coordinator: coord},
	}
	coord.ownerProxyStarter = func(_ context.Context, rawProfile json.RawMessage) (*agentsim.ProxySOCKS5, func(), error) {
		if !hasRawProxyProfile(rawProfile) {
			return nil, nil, nil
		}
		bridgeLn, lnErr := net.Listen("tcp", "127.0.0.1:0")
		if lnErr != nil {
			return nil, nil, lnErr
		}
		go func() {
			for {
				c, aErr := bridgeLn.Accept()
				if aErr != nil {
					return
				}
				_ = c.Close()
			}
		}()
		return &agentsim.ProxySOCKS5{Address: bridgeLn.Addr().String()}, func() { _ = bridgeLn.Close() }, nil
	}
	caller := localManagementCaller{UserSID: "S-1-5-21-77", HardwareControl: true, GrantRevision: "r1", ServiceSession: "svc-h7"}
	raw, _ := json.Marshal(localESIMDownloadRequest{
		OperationID:         "dl-h7-uncertain-1",
		ReaderName:          "Reader DL",
		SessionGeneration:   "gen-dl-h7",
		OwnershipGeneration: modeDL.OwnershipGeneration,
		EID:                 eid,
		Action:              agentlink.EUICCDownloadStart,
		ActivationCode:      "LPA:1$smdp.example.com$MATCHING-H7-UNC",
		ProxyProfile:        json.RawMessage(`{"id":"p-h7-unc","name":"SOCKS","type":"socks5","server":"127.0.0.1","port":` + strconv.Itoa(proxyLn.Addr().(*net.TCPAddr).Port) + `}`),
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/local/esim/download", bytes.NewReader(raw))
	req = req.WithContext(withLocalManagementCaller(req.Context(), caller))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("start uncertain download = (%d, %s)", rr.Code, rr.Body.String())
	}

	var bridgeAddr string
	select {
	case bridgeAddr = <-proxyAddrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("download executor did not receive owner proxy bridge address")
	}

	// Wait for the uncertain download worker to exit and its proxy listener to close
	// EVEN THOUGH "Reader Idle" stays connected (HasActiveLiveWork()==true)!
	closeDeadline := time.Now().Add(3 * time.Second)
	closed := false
	for time.Now().Before(closeDeadline) {
		if c, dErr := net.DialTimeout("tcp", bridgeAddr, 80*time.Millisecond); dErr != nil {
			closed = true
			break
		} else {
			_ = c.Close()
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !closed {
		t.Fatalf("H7 regression: owner proxy listener %s stayed open after uncertain worker exited while Reader Idle was connected", bridgeAddr)
	}
	if !mgr.HasActiveLiveWork() {
		t.Fatal("H7 setup: expected Reader Idle to remain live so HasActiveLiveWork()==true")
	}
	// Uncertain receipt MUST remain queryable!
	stResp := mgr.QueryEUICCDownloadStatus("dl-h7-uncertain-1", eid, "")
	if stResp.Job == nil || stResp.Job.State != agentlink.EUICCDownloadUncertain {
		t.Fatalf("H7 regression: uncertain receipt lost after bridge close: %+v", stResp)
	}
}

type multiCardConnector struct {
	cards map[string]agentsim.Card
}

func (m *multiCardConnector) Connect(reader string) (agentsim.Card, error) {
	return m.cards[reader], nil
}

func (m *multiCardConnector) ConnectExclusive(reader string) (agentsim.Card, error) {
	return m.cards[reader], nil
}

func TestReplayFailedOperationDoesNotRedispatchWithoutNewAttempt(t *testing.T) {
	// H9: Retrying the SAME OperationID after a recorded "failed" outcome MUST
	// return the recorded failure WITHOUT re-dispatching to card/network!
	const (
		eid   = "89049032005008882600000000000091"
		iccid = "8944000000000000091"
		opID  = "replay-failed-op-1"
	)
	dir := t.TempDir()
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	card := &testScriptedEUICCCard{
		eidHex: eid,
		cardID: iccid,
		notifs: []testScriptedEUICCNotif{{Seq: 41, Event: 3, ICCID: iccid, Address: "smdp.example.invalid"}},
	}
	mgr, err := agentsim.NewManager(&testScriptedEUICCConnector{card: card}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(name string) bool { return !coord.AllowCoreShare(name) })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()

	modeResp, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{ReaderName: "Reader H9", Mode: readerModeLocal})
	if st != http.StatusOK || code != "" {
		t.Fatalf("SetReaderMode = (%d, %q)", st, code)
	}
	simCtx, simCancel := context.WithCancel(context.Background())
	simDone := make(chan error, 1)
	go func() {
		simDone <- mgr.Run(simCtx, agentreader.Reader{Name: "Reader H9", CardPresent: true, SessionGeneration: "gen-h9-1"})
	}()
	defer func() {
		simCancel()
		<-simDone
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := mgr.FindSessionByReader("Reader H9"); ok && s.EUICC != nil && s.EUICC.EID == eid {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	entry := agentlink.EUICCNotificationEntry{SequenceNumber: 41, Event: "delete", Address: "smdp.example.invalid", ICCID: iccid}
	arch, err := coord.esimDeletions.SaveArchive(eid, entry, []byte("signed-payload-h9"), "UK", "TestTel")
	if err != nil {
		t.Fatal(err)
	}
	// Record opID as already failed on attempt #1.
	if _, created, err := coord.esimDeletions.BeginReplay(eid, 41, opID, arch.SHA256, entry.Address, false); err != nil || !created {
		t.Fatalf("BeginReplay seed = (created=%t, err=%v)", created, err)
	}
	if _, err := coord.esimDeletions.CompleteReplayAttempt(eid, 41, opID, 1, "failed", "smdp_rejected_400", false); err != nil {
		t.Fatal(err)
	}

	var settings config
	settings.Agent.ID = "win-agent-h9"
	h := &localManagementHandler{
		settings:       settings,
		session:        "svc-h9",
		slots:          make(chan struct{}, 4),
		enableLocalOps: true,
		authorize:      func() error { return nil },
		ops:            localManagementOps{coordinator: coord},
	}
	caller := localManagementCaller{UserSID: "S-1-5-21-91", HardwareControl: true, GrantRevision: "r1", ServiceSession: "svc-h9"}

	// Track whether card/network ExecuteEUICCNotification is ever reached on retry of recorded failed opID:
	// if it reached ExecuteEUICCNotification, the card's BF 2B would be hit or a 2nd receipt would appear.
	raw, _ := json.Marshal(localESIMNotificationRequest{
		OperationID:           opID,
		ReaderName:            "Reader H9",
		SessionGeneration:     "gen-h9-1",
		OwnershipGeneration:   modeResp.OwnershipGeneration,
		EID:                   eid,
		Action:                agentlink.EUICCNotificationReplay,
		Expected:              &entry,
		ConfirmReplay:         true,
		ConfirmSequenceNumber: 41,
		ExpectedPayloadSHA256: arch.SHA256,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/local/esim/notifications", bytes.NewReader(raw))
	req = req.WithContext(withLocalManagementCaller(req.Context(), caller))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "smdp_rejected_400") {
		t.Fatalf("H9 regression: retry of recorded failed opID = (%d, %s), want 409 smdp_rejected_400 without re-dispatch", rr.Code, rr.Body.String())
	}
	afterArch, ok, err := coord.esimDeletions.GetArchive(eid, 41)
	if err != nil || !ok || len(afterArch.ReplayReceipts) != 1 || afterArch.ReplayReceipts[0].Outcome != "failed" {
		t.Fatalf("H9 regression: receipts mutated on non-reserved retry: %+v err=%v", afterArch.ReplayReceipts, err)
	}
}

type fakeRawBackendForH11 struct {
	mu        sync.Mutex
	proof     rawcapture.Proof
	proveErr  error
	verifyErr error
	verified  int
}

func (b *fakeRawBackendForH11) ProveRawCapture(context.Context, rawcapture.Pair) (rawcapture.Proof, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.proof, b.proveErr
}

func (b *fakeRawBackendForH11) ReleaseATForRawCapture(context.Context, rawcapture.Proof) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.proof.PhysicalID, nil
}

func (b *fakeRawBackendForH11) VerifyAdapted(context.Context, rawcapture.Pair) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.verifyErr != nil {
		return b.verifyErr
	}
	b.verified++
	return nil
}

type fakeRawExporterForH11 struct {
	dev rawusb.Device
}

func (e *fakeRawExporterForH11) Device() rawusb.Device                          { return e.dev }
func (*fakeRawExporterForH11) ServeMultiplexed(context.Context, net.Conn) error { return nil }
func (*fakeRawExporterForH11) Close() error                                     { return nil }

func TestRawModeFailedProofThenSetAdaptedReleasesPreflightFence(t *testing.T) {
	const parent = `USB\VID_2C7C&PID_0125\H11_CTRL_PARENT`
	dir := t.TempDir()
	pair := rawcapture.Pair{EquipmentID: "867530900000711", CardID: "8944100000000000711"}
	coord := newLocalReaderCoordinator(dir, false, "", nil)
	coord.usbParents.resolveKey = func(s string) string {
		if s == pair.EquipmentID || s == parent {
			return parent
		}
		return normalizeCompositeUSBParentKey(s)
	}
	coord.usbParents.resolveReaderFn = func(string) (string, bool, error) { return parent, true, nil }
	coord.usbParents.resolveDeviceFn = func(string) (string, error) { return parent, nil }

	store, err := rawcapture.Open(filepath.Join(dir, "raw.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	backend := &fakeRawBackendForH11{
		proof: rawcapture.Proof{
			Pair:              pair,
			AttachmentID:      "att-h11-ctrl",
			SessionGeneration: "raw-sess-h11",
			PhysicalID:        parent,
		},
		proveErr: errors.New("simulated_hardware_proof_failed"),
	}
	releaseBlocked := make(chan struct{})
	var releaseGate atomic.Bool
	var clockMu sync.Mutex
	now := time.Now().UTC()
	ctrl, err := rawcapture.New(rawcapture.Config{
		Store:       store,
		Backend:     backend,
		ParentGuard: coord.usbParents,
		Interval:    100 * time.Millisecond,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
		Capture: func(context.Context, string) (agentrawusb.Exporter, error) {
			return &fakeRawExporterForH11{dev: rawusb.Device{BusID: "1-2", VendorID: 0x2c7c, ProductID: 0x0125}}, nil
		},
		Adopt: func(context.Context, rawusb.Device) (agentrawusb.Exporter, error) {
			return &fakeRawExporterForH11{dev: rawusb.Device{BusID: "1-2", VendorID: 0x2c7c, ProductID: 0x0125}}, nil
		},
		Release: func(context.Context, rawusb.Device) error {
			if releaseGate.Load() {
				<-releaseBlocked
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: SetRawMode preflight reserves parent -> SetRaw commits desired intent ->
	// hardware proof fails BEFORE ArmCapture -> sibling reader is fenced while raw
	// is desired -> SetAdapted clears desired intent and releases unarmed fence so
	// sibling reader succeeds switching to local WITHOUT Agent restart!
	if err := coord.AllowRawModeChange(pair, true); err != nil {
		t.Fatalf("AllowRawModeChange(true): %v", err)
	}
	if err := ctrl.SetRaw(pair); err != nil {
		coord.AbortRawModePreflight(pair)
		t.Fatalf("ctrl.SetRaw: %v", err)
	}
	coord.CommitRawModePreflight(pair)

	if recErr := ctrl.ReconcileOnce(context.Background()); recErr == nil {
		t.Fatal("expected ReconcileOnce to fail hardware proof")
	}
	if _, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Sibling H11",
		Mode:       readerModeLocal,
	}); st != http.StatusConflict || code != "composite_usb_parent_raw_mode_active" {
		t.Fatalf("while raw desired, local mode = (%d, %q), want 409 composite_usb_parent_raw_mode_active", st, code)
	}

	if err := ctrl.SetAdapted(pair); err != nil {
		t.Fatalf("ctrl.SetAdapted(unarmed): %v", err)
	}
	if resp, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Sibling H11",
		Mode:       readerModeLocal,
	}); st != http.StatusOK || code != "" || resp.SharingMode != readerModeLocal {
		t.Fatalf("H11 regression: local admission after failed-proof SetAdapted = (%+v, %d, %q), want 200 local", resp, st, code)
	}
	// Return sibling reader to shared for Case 2.
	if _, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Sibling H11",
		Mode:       readerModeShared,
	}); st != http.StatusOK || code != "" {
		t.Fatalf("return sibling reader to shared = (%d, %q)", st, code)
	}

	// Case 2: Armed capture MUST preserve physical-release verification — SetAdapted
	// alone MUST NOT drop the parent fence while capture record exists, until
	// releaseOne + VerifyAdapted succeeds!
	clockMu.Lock()
	now = now.Add(time.Minute)
	clockMu.Unlock()
	backend.mu.Lock()
	backend.proveErr = nil
	backend.verifyErr = errors.New("adapted_not_verified_yet")
	backend.mu.Unlock()
	if err := coord.AllowRawModeChange(pair, true); err != nil {
		t.Fatalf("AllowRawModeChange(armed): %v", err)
	}
	if err := ctrl.SetRaw(pair); err != nil {
		coord.AbortRawModePreflight(pair)
		t.Fatalf("ctrl.SetRaw(armed): %v", err)
	}
	coord.CommitRawModePreflight(pair)
	if err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce(arm capture): %v", err)
	}
	if err := ctrl.SetAdapted(pair); err != nil {
		t.Fatalf("ctrl.SetAdapted(armed): %v", err)
	}
	// Before releaseOne/VerifyAdapted completes, sibling local admission MUST remain blocked!
	if _, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Sibling H11",
		Mode:       readerModeLocal,
	}); st != http.StatusConflict || code != "composite_usb_parent_raw_mode_active" {
		t.Fatalf("H11 regression: armed capture fence dropped immediately on SetAdapted: (%d, %q)", st, code)
	}
	// Reconcile fails VerifyAdapted -> fence MUST STILL stay held!
	if recErr := ctrl.ReconcileOnce(context.Background()); recErr == nil {
		t.Fatal("expected ReconcileOnce to fail VerifyAdapted")
	}
	if _, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Sibling H11",
		Mode:       readerModeLocal,
	}); st != http.StatusConflict || code != "composite_usb_parent_raw_mode_active" {
		t.Fatalf("H11 regression: armed capture fence dropped despite VerifyAdapted failure: (%d, %q)", st, code)
	}
	// Once VerifyAdapted succeeds and releaseOne completes, sibling local admission succeeds!
	backend.mu.Lock()
	backend.verifyErr = nil
	backend.mu.Unlock()
	if err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce(verified release): %v", err)
	}
	if resp, st, code := coord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Sibling H11",
		Mode:       readerModeLocal,
	}); st != http.StatusOK || code != "" || resp.SharingMode != readerModeLocal {
		t.Fatalf("H11 regression: local admission after verified release = (%+v, %d, %q), want 200 local", resp, st, code)
	}
	close(releaseBlocked)
}
