package linecatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func TestHostedLineUpsertIsolationAndValidation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer store.Close()

	// Seed a pending IMEI binding for the synthetic hosted ICCID BEFORE the hosted
	// line is upserted to prove UpsertHostedLineFromReport NEVER consumes pending IMEIs.
	hostedICCID := "1234567890123456789"
	poolSnap, err := store.IMEIPoolSnapshot()
	if err != nil {
		t.Fatalf("IMEIPoolSnapshot() = %v", err)
	}
	_, poolRev, _, err := store.PutIMEIPoolEntryExpected(IMEIPoolEntry{
		ID:   "imei-1",
		Name: "Pool 1",
		IMEI: "000000000000001",
	}, poolSnap.Revision)
	if err != nil {
		t.Fatalf("PutIMEIPoolEntryExpected() = %v", err)
	}
	catSnap, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	_, poolRev, _, _, err = store.BindIMEICardExpected("imei-1", hostedICCID, poolRev, catSnap.Revision)
	if err != nil {
		t.Fatalf("BindIMEICardExpected() = %v", err)
	}

	// Seed one core_managed line alongside the hosted line.
	managed := Line{
		ID:      "managed-1",
		Name:    "Managed Line",
		Enabled: true,
		CardID:  "2234567890123456789",
		SIM:     SIMConfig{IMSI: "001010000000001", MCC: "001", MNC: "01"},
	}
	if _, err := store.Put(managed); err != nil {
		t.Fatalf("Put(managed) = %v", err)
	}

	// Upsert agent_hosted line without IMSI/MCC/MNC.
	hostedLine, changed, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       hostedICCID,
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
		DisplayName:  "Desk SIM",
		MSISDN:       "+10005550101",
	})
	if err != nil || !changed {
		t.Fatalf("first UpsertHostedLineFromReport = (%+v, %v, %v)", hostedLine, changed, err)
	}
	if hostedLine.ID != "hosted-"+hostedICCID || !hostedLine.IsAgentHosted() || !hostedLine.IsHostOnly() {
		t.Fatalf("unexpected hosted line identity/flags: %+v", hostedLine)
	}
	if hostedLine.SIM.IMEI != "" {
		t.Fatalf("hosted line erroneously consumed pending IMEI: %q", hostedLine.SIM.IMEI)
	}

	// Heartbeat with identical fields MUST NOT bump catalog Revision or rewrite.
	snapAfterInsert, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	again, changedAgain, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       hostedICCID,
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
		DisplayName:  "Overwritten Name Should Be Ignored",
		MSISDN:       "+10005550101",
	})
	if err != nil || changedAgain {
		t.Fatalf("heartbeat UpsertHostedLineFromReport = (%+v, %v, %v), want changed=false", again, changedAgain, err)
	}
	if again.Name != "Desk SIM" {
		t.Fatalf("display name not preserved: got %q, want %q", again.Name, "Desk SIM")
	}
	snapAfterHeartbeat, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() after heartbeat = %v", err)
	}
	if snapAfterHeartbeat.Revision != snapAfterInsert.Revision {
		t.Fatalf("heartbeat bumped Revision from %d to %d", snapAfterInsert.Revision, snapAfterHeartbeat.Revision)
	}

	// Full Snapshot contains both lines; ManagedSnapshot & SnapshotHandler contain ONLY managed-1.
	if len(snapAfterHeartbeat.Lines) != 2 {
		t.Fatalf("Snapshot() lines = %d, want 2", len(snapAfterHeartbeat.Lines))
	}
	managedSnap, err := store.ManagedSnapshot()
	if err != nil {
		t.Fatalf("ManagedSnapshot() = %v", err)
	}
	if len(managedSnap.Lines) != 1 || managedSnap.Lines[0].ID != "managed-1" {
		t.Fatalf("ManagedSnapshot() = %+v, want only managed-1", managedSnap.Lines)
	}

	token := strings.Repeat("t", 32)
	ipcHandler, err := NewSnapshotHandler(store, token)
	if err != nil {
		t.Fatalf("NewSnapshotHandler() = %v", err)
	}
	ts := httptest.NewServer(ipcHandler)
	defer ts.Close()
	fetched, err := FetchSnapshot(context.Background(), ts.URL+SnapshotIPCPath, token, ts.Client())
	if err != nil {
		t.Fatalf("FetchSnapshot() = %v", err)
	}
	if len(fetched.Lines) != 1 || fetched.Lines[0].ID != "managed-1" {
		t.Fatalf("SnapshotHandler leaked hosted line: %+v", fetched.Lines)
	}

	// Reject implicit takeover of a soft-deleted core_managed line.
	managedDisabled := managed
	managedDisabled.Enabled = false
	_, rev, err := store.PutExpected(managedDisabled, snapAfterHeartbeat.Revision)
	if err != nil {
		t.Fatalf("disable managed line = %v", err)
	}
	if _, _, err := store.SetDeletedExpected(managed.ID, true, rev); err != nil {
		t.Fatalf("soft-delete managed line = %v", err)
	}
	if _, _, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       managed.CardID,
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
	}); !errors.Is(err, ErrManagedOwnershipConflict) {
		t.Fatalf("takeover of soft-deleted managed line err = %v, want ErrManagedOwnershipConflict", err)
	}

	// Reject mixed managed + hosted metadata on validation.
	mixed := hostedLine
	mixed.SIM.IMSI = "001010000000002"
	if err := mixed.normalizeAndValidate(); err == nil {
		t.Fatal("mixed hosted+IMSI line passed normalizeAndValidate()")
	}
	mixedCore := managed
	mixedCore.Management = string(telephony.ManagementHostOnly)
	if err := mixedCore.normalizeAndValidate(); err == nil {
		t.Fatal("core_managed line with host_only management passed normalizeAndValidate()")
	}
	if _, _, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       "local:USB CCID 0",
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
	}); err == nil {
		t.Fatal("transient local:<readerName> card ID was accepted as hosted line")
	}

	// Remote HTTP mutations and IMEI pool binding against host_only line MUST return 403 host_only.
	latestSnap, _ := store.Snapshot()
	handler := NewHandler(store)
	body, _ := json.Marshal(hostedLine)
	req := httptest.NewRequest(http.MethodPut, "/v1/lines/"+hostedLine.ID, bytes.NewReader(body))
	req.SetPathValue("lineID", hostedLine.ID)
	req.Header.Set("If-Match", revisionETag(latestSnap.Revision))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"host_only"`) {
		t.Fatalf("PUT hosted line = %d %s, want 403 host_only", rec.Code, rec.Body.String())
	}

	reqDel := httptest.NewRequest(http.MethodPost, "/v1/lines/"+hostedLine.ID+"/soft-delete", nil)
	reqDel.SetPathValue("lineID", hostedLine.ID)
	reqDel.SetPathValue("operation", "soft-delete")
	reqDel.Header.Set("If-Match", revisionETag(latestSnap.Revision))
	recDel := httptest.NewRecorder()
	handler.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusForbidden || !strings.Contains(recDel.Body.String(), `"host_only"`) {
		t.Fatalf("soft-delete hosted line = %d %s, want 403 host_only", recDel.Code, recDel.Body.String())
	}

	imeiHandler := NewIMEIPoolHandler(store)
	bindPayload, _ := json.Marshal(map[string]any{
		"expected_catalog_revision": latestSnap.Revision,
		"expected_card_id":          hostedICCID,
	})
	reqIMEI := httptest.NewRequest(http.MethodPut, "/v1/imei-pool/imei-1/lines/"+hostedLine.ID, bytes.NewReader(bindPayload))
	reqIMEI.SetPathValue("entryID", "imei-1")
	reqIMEI.SetPathValue("lineID", hostedLine.ID)
	reqIMEI.Header.Set("If-Match", revisionETag(poolRev))
	recIMEI := httptest.NewRecorder()
	imeiHandler.ServeHTTP(recIMEI, reqIMEI)
	if recIMEI.Code != http.StatusForbidden || !strings.Contains(recIMEI.Body.String(), `"host_only"`) {
		t.Fatalf("IMEI bind on hosted line = %d %s, want 403 host_only", recIMEI.Code, recIMEI.Body.String())
	}
}

func TestCoreManagedHostedBidirectionalCoexistence(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer store.Close()

	// (a) Active non-deleted core_managed line + UpsertHostedLineFromReport coexistence.
	cardID := "8944100000000000123"
	managed := Line{
		SchemaVersion: SchemaVersion,
		ID:            "line-35c9827958fda1ddcf42ddcf",
		Name:          "CTExcel UK (EE)",
		Enabled:       true,
		CardID:        cardID,
		SIM: SIMConfig{
			IMSI:   "234300000000123",
			MCC:    "234",
			MNC:    "30",
			IMEI:   "351234567890123",
			MSISDN: "+447700900123",
		},
		Network: NetworkConfig{
			EgressCountry: "gb",
			EPDGAddress:   "epdg.epc.mnc030.mcc234.pub.3gppnetwork.org",
		},
		IMS: IMSConfig{
			IMPI:   "234300000000123@ims.mnc030.mcc234.3gppnetwork.org",
			IMPU:   "sip:234300000000123@ims.mnc030.mcc234.3gppnetwork.org",
			Domain: "ims.mnc030.mcc234.3gppnetwork.org",
		},
	}
	if _, err := store.Put(managed); err != nil {
		t.Fatalf("Put(managed) = %v", err)
	}

	hostedLine, changed, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderAndroidLocalVoWiFi),
		HostAgentID:  "agent-android-102",
		DisplayName:  "Local VoWiFi",
	})
	if err != nil || !changed {
		t.Fatalf("coexisting UpsertHostedLineFromReport = (%+v, %v, %v)", hostedLine, changed, err)
	}
	if hostedLine.ID != "hosted-"+cardID || !hostedLine.IsAgentHosted() || !hostedLine.IsHostOnly() {
		t.Fatalf("unexpected hosted line: %+v", hostedLine)
	}
	if hostedLine.Name != "CTExcel UK (EE)" || hostedLine.SIM.MSISDN != "+447700900123" {
		t.Fatalf("hosted line failed to inherit managed Name/MSISDN: got name=%q msisdn=%q", hostedLine.Name, hostedLine.SIM.MSISDN)
	}

	// cardsBucket[cardID] MUST still point to the core_managed line, and ManagedSnapshot preserves IMEI/egress/IMS.
	owner, found, err := store.FindByCardID(cardID)
	if err != nil || !found || owner.ID != managed.ID || owner.IsAgentHosted() {
		t.Fatalf("FindByCardID(%s) = (%+v, %v, %v), want managed line %s", cardID, owner, found, err, managed.ID)
	}
	managedSnap, err := store.ManagedSnapshot()
	if err != nil || len(managedSnap.Lines) != 1 {
		t.Fatalf("ManagedSnapshot() = (%+v, %v), want 1 managed line", managedSnap, err)
	}
	gotManaged := managedSnap.Lines[0]
	if gotManaged.ID != managed.ID || gotManaged.SIM.IMEI != "351234567890123" ||
		gotManaged.Network.EgressCountry != "gb" || gotManaged.IMS.Domain != managed.IMS.Domain {
		t.Fatalf("ManagedSnapshot mutated managed config: %+v", gotManaged)
	}

	// Unchanged heartbeat must NOT bump Revision or overwrite inherited fields.
	snapBeforeHB, err := store.Snapshot()
	if err != nil || len(snapBeforeHB.Lines) != 2 {
		t.Fatalf("Snapshot() = (%+v, %v), want 2 coexisting lines", snapBeforeHB, err)
	}
	hbLine, hbChanged, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderAndroidLocalVoWiFi),
		HostAgentID:  "agent-android-102",
		DisplayName:  "Local VoWiFi",
	})
	if err != nil || hbChanged || hbLine.Name != "CTExcel UK (EE)" || hbLine.SIM.MSISDN != "+447700900123" {
		t.Fatalf("coexisting heartbeat = (%+v, %v, %v), want unchanged", hbLine, hbChanged, err)
	}
	snapAfterHB, _ := store.Snapshot()
	if snapAfterHB.Revision != snapBeforeHB.Revision {
		t.Fatalf("heartbeat bumped Revision from %d to %d", snapBeforeHB.Revision, snapAfterHB.Revision)
	}

	// Managed line edits via PutExpectedManaged still work intact alongside hosted-<cardID>.
	updatedManaged := gotManaged
	updatedManaged.Enabled = false
	_, rev, err := store.PutExpectedManaged(updatedManaged, snapAfterHB.Revision)
	if err != nil {
		t.Fatalf("PutExpectedManaged(disable) = %v", err)
	}

	// (b) Soft-deleting the core_managed line restores the ErrManagedOwnershipConflict barrier.
	if _, rev, err = store.SetDeletedExpected(managed.ID, true, rev); err != nil {
		t.Fatalf("SetDeletedExpected(true) = %v", err)
	}
	if _, _, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderAndroidLocalVoWiFi),
		HostAgentID:  "agent-android-102",
		DisplayName:  "Local VoWiFi",
	}); !errors.Is(err, ErrManagedOwnershipConflict) {
		t.Fatalf("upsert while core_managed soft-deleted err = %v, want ErrManagedOwnershipConflict", err)
	}

	// Active permanent deletion also keeps ErrManagedOwnershipConflict until finalized.
	now := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	delReceipt, created, err := store.PrepareDeletionExpected(managed.ID, "del-coexist-1", false, rev, now)
	if err != nil || !created {
		t.Fatalf("PrepareDeletionExpected() = (%+v, %v, %v)", delReceipt, created, err)
	}
	if _, _, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderAndroidLocalVoWiFi),
		HostAgentID:  "agent-android-102",
	}); !errors.Is(err, ErrManagedOwnershipConflict) {
		t.Fatalf("upsert during active deletion err = %v, want ErrManagedOwnershipConflict", err)
	}

	// (d1) FinalizeDeletion (permanent deletion) re-points cardsBucket[cardID] to coexisting hosted-<cardID>.
	prior := DeletionPrepared
	for _, next := range []DeletionStage{
		DeletionNotifications, DeletionEvents, DeletionAllowance,
		DeletionMessages, DeletionSMSOperations, DeletionCalls,
	} {
		if delReceipt, err = store.AdvanceDeletion(delReceipt.OperationID, prior, next, now.Add(time.Second)); err != nil {
			t.Fatalf("AdvanceDeletion(%s) = %v", next, err)
		}
		prior = next
	}
	delReceipt, err = store.FinalizeDeletion(delReceipt.OperationID, now.Add(2*time.Second))
	if err != nil || delReceipt.Stage != DeletionSucceeded {
		t.Fatalf("FinalizeDeletion() = (%+v, %v)", delReceipt, err)
	}
	ownerAfterDelete, found, err := store.FindByCardID(cardID)
	if err != nil || !found || ownerAfterDelete.ID != hostedLine.ID || !ownerAfterDelete.IsAgentHosted() {
		t.Fatalf("FindByCardID after FinalizeDeletion = (%+v, %v, %v), want %s", ownerAfterDelete, found, err, hostedLine.ID)
	}
	// Heartbeat works cleanly again once managed deletion is finalized.
	if _, _, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       cardID,
		ProviderKind: string(telephony.ProviderAndroidLocalVoWiFi),
		HostAgentID:  "agent-android-102",
	}); err != nil {
		t.Fatalf("heartbeat after FinalizeDeletion = %v", err)
	}

	// (d2) CreateExpected on a card owned by hosted-<cardID> creates the new core_managed line and updates cardsBucket.
	snapBeforeCreate, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	replacement := Line{
		SchemaVersion: SchemaVersion,
		ID:            "line-replacement-managed",
		Name:          "CTExcel Replacement",
		Enabled:       true,
		CardID:        cardID,
		SIM:           SIMConfig{IMSI: "234300000000123", MCC: "234", MNC: "30"},
	}
	createdManaged, newRev, err := store.CreateExpected(replacement, snapBeforeCreate.Revision)
	if err != nil || createdManaged.ID != replacement.ID {
		t.Fatalf("CreateExpected over hosted line = (%+v, %d, %v)", createdManaged, newRev, err)
	}
	ownerAfterCreate, found, err := store.FindByCardID(cardID)
	if err != nil || !found || ownerAfterCreate.ID != replacement.ID || ownerAfterCreate.IsAgentHosted() {
		t.Fatalf("FindByCardID after CreateExpected = (%+v, %v, %v), want %s", ownerAfterCreate, found, err, replacement.ID)
	}
	// Second core_managed CreateExpected on the same card MUST still fail with ErrCardInUse.
	secondManaged := replacement
	secondManaged.ID = "line-second-managed"
	if _, _, err := store.CreateExpected(secondManaged, newRev); !errors.Is(err, ErrCardInUse) {
		t.Fatalf("second CreateExpected on managed card err = %v, want ErrCardInUse", err)
	}
	// Hosted line remains intact alongside the newly created core_managed line.
	if gotHosted, err := store.Get(hostedLine.ID); err != nil || !gotHosted.IsAgentHosted() {
		t.Fatalf("Get(%s) after CreateExpected = (%+v, %v)", hostedLine.ID, gotHosted, err)
	}

	// CreateExpectedWithOperation also supports creating a core_managed line over an existing hosted-<cardID>.
	cardID2 := "8944100000000000456"
	if _, _, err := store.UpsertHostedLineFromReport(HostedLineUpsert{
		CardID:       cardID2,
		ProviderKind: string(telephony.ProviderWindowsLocalVoWiFi),
		HostAgentID:  "agent-win-1",
		DisplayName:  "Hosted First",
	}); err != nil {
		t.Fatalf("UpsertHostedLineFromReport(cardID2) = %v", err)
	}
	snap2, _ := store.Snapshot()
	claimedLine := Line{
		SchemaVersion: SchemaVersion,
		ID:            "line-claimed-over-hosted",
		Name:          "Claimed Managed",
		Enabled:       false,
		CardID:        cardID2,
		SIM:           SIMConfig{IMSI: "234300000000456", MCC: "234", MNC: "30"},
	}
	opReceipt := OperationReceipt{
		SchemaVersion:           1,
		OperationID:             "op-claim-hosted-1",
		Kind:                    OperationClaim,
		State:                   OperationPrepared,
		AttemptCount:            1,
		RequestDigest:           strings.Repeat("a", 64),
		LineID:                  claimedLine.ID,
		CardID:                  cardID2,
		ExpectedCatalogRevision: snap2.Revision,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if _, _, err := store.CreateExpectedWithOperation(claimedLine, snap2.Revision, opReceipt); err != nil {
		t.Fatalf("CreateExpectedWithOperation over hosted line = %v", err)
	}
	if owner2, found, err := store.FindByCardID(cardID2); err != nil || !found || owner2.ID != claimedLine.ID {
		t.Fatalf("FindByCardID(%s) after CreateExpectedWithOperation = (%+v, %v, %v)", cardID2, owner2, found, err)
	}
}
