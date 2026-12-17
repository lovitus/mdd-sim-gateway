package core

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providerapply"
)

func TestAuthorizeReaderDetachRejectsBusyLineAndDrainsIdleLine(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := catalog.Put(deviceTestLine("line-uk", "8944000000000000001", "")); err != nil {
		t.Fatal(err)
	}

	busy := true
	maint := &restartProviderMaintenance{
		codes:   []string{"drained"},
		catalog: catalog,
	}
	maintenance, err := NewSystemMaintenanceHandler(maint)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(
		testReplay(t, now),
		func() time.Time { return now },
		WithLineCatalog(catalog, linecatalog.NewHandler(catalog)),
		WithSystemMaintenance(maintenance),
		WithAgentRestartBusyCheck(func(lineID string) (bool, error) {
			if lineID == "line-uk" {
				return busy, nil
			}
			return false, nil
		}),
	)

	status := agentlink.ConnectionStatus{
		AgentID: "win-agent-test",
		Topology: &agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady,
			Readers: []agentlink.ReaderFact{{
				ReaderName:        "Alcorlink USB Smart Card Reader 0",
				CardPresent:       true,
				CardID:            "8944000000000000001",
				SessionGeneration: "phys-1-o1",
			}},
		},
	}
	req := agentlink.ReaderDetachRequest{
		OperationID:       "op-detach-1",
		ReaderName:        "Alcorlink USB Smart Card Reader 0",
		CardID:            "8944000000000000001",
		SessionGeneration: "phys-1-o1",
	}

	// Busy line must be rejected fail-closed with core_reader_busy.
	if _, _, err := srv.authorizeReaderDetach(context.Background(), status, req); err == nil {
		t.Fatal("expected busy line to reject reader detach")
	} else if re, ok := err.(*agentlink.RemoteError); !ok || re.Code != "core_reader_busy" {
		t.Fatalf("busy error = %v, want RemoteError(core_reader_busy)", err)
	}

	// Idle line drains provider, issues cryptographic release token, and returns releaseAfter hook.
	busy = false
	token, releaseAfter, err := srv.authorizeReaderDetach(context.Background(), status, req)
	if err != nil {
		t.Fatalf("authorizeReaderDetach(idle): %v", err)
	}
	if token == "" || releaseAfter == nil {
		t.Fatalf("expected non-empty token and releaseAfter hook, got token=%q releaseAfter=%v", token, releaseAfter != nil)
	}
	if !maint.active["line-uk"] {
		t.Fatal("expected affected VoWiFi line to be drained before issuing release token")
	}
	if err := releaseAfter(context.Background()); err != nil {
		t.Fatalf("releaseAfter: %v", err)
	}
	if maint.releaseCalls != 1 || maint.active["line-uk"] {
		t.Fatalf("expected drain lease released cleanly, calls=%d active=%v", maint.releaseCalls, maint.active)
	}
}

type mixedProviderMaintenanceRuntime struct {
	lastReleaseReq providerapply.DrainRequest
	releaseCalls   int
	releaseErr     error
}

func (m *mixedProviderMaintenanceRuntime) Request(_ context.Context, req providerapply.DrainRequest, enter bool) (providerapply.DrainResult, error) {
	if enter {
		return providerapply.DrainResult{
			Ready: true,
			Lines: []providerapply.DrainLineResult{
				{LineID: "line-a", Code: "drained", ProcessGeneration: "proc-a"},
				{LineID: "line-b", Code: "provider_absent"},
			},
		}, nil
	}
	m.releaseCalls++
	m.lastReleaseReq = req
	if m.releaseErr != nil {
		return providerapply.DrainResult{Ready: false}, m.releaseErr
	}
	if len(req.LineIDs) != len(req.ExpectedGenerations) {
		return providerapply.DrainResult{Ready: false}, errors.New("mismatched line_ids and expected_generations")
	}
	return providerapply.DrainResult{Ready: true}, nil
}

func TestAuthorizeReaderDetachRejectsUnmatchedSessionAndReleasesOnlyDrainedSubset(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := catalog.Put(deviceTestLine("line-a", "8944000000000000001", "")); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Put(deviceTestLine("line-b", "8944000000000000002", "")); err != nil {
		t.Fatal(err)
	}

	mixedMaint := &mixedProviderMaintenanceRuntime{}
	maintenance, err := NewSystemMaintenanceHandler(mixedMaint)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(
		testReplay(t, now),
		func() time.Time { return now },
		WithLineCatalog(catalog, linecatalog.NewHandler(catalog)),
		WithSystemMaintenance(maintenance),
		WithAgentRestartBusyCheck(func(string) (bool, error) { return false, nil }),
	)

	status := agentlink.ConnectionStatus{
		AgentID: "win-agent-test",
		Topology: &agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady,
			Readers: []agentlink.ReaderFact{{
				ReaderName:        "Reader 0",
				CardPresent:       true,
				CardID:            "8944000000000000001",
				SessionGeneration: "phys-2-o1",
				EUICC: &agentlink.EUICCFact{
					EID: "89049032000000000000000000000001",
					Profiles: []agentlink.EUICCProfileFact{
						{ICCID: "8944000000000000001", State: agentlink.EUICCProfileEnabled},
						{ICCID: "8944000000000000002", State: agentlink.EUICCProfileDisabled},
					},
				},
			}},
		},
	}

	// H12: Unmatched session generation MUST be rejected even when CardID/EID is supplied.
	staleReq := agentlink.ReaderDetachRequest{
		OperationID:       "op-detach-stale",
		ReaderName:        "Reader 0",
		CardID:            "8944000000000000001",
		EID:               "89049032000000000000000000000001",
		SessionGeneration: "phys-old-o1",
	}
	if _, _, err := srv.authorizeReaderDetach(context.Background(), status, staleReq); err == nil {
		t.Fatal("expected unmatched SessionGeneration to be rejected")
	} else if re, ok := err.(*agentlink.RemoteError); !ok || re.Code != "core_reader_not_found" {
		t.Fatalf("unmatched generation err = %v, want core_reader_not_found", err)
	}

	// H12: Mixed drained + provider_absent lines must release ONLY the drained subset.
	validReq := staleReq
	validReq.OperationID = "op-detach-mixed"
	validReq.SessionGeneration = "phys-2-o1"
	token, releaseAfter, err := srv.authorizeReaderDetach(context.Background(), status, validReq)
	if err != nil || token == "" || releaseAfter == nil {
		t.Fatalf("authorizeReaderDetach(mixed) = (%q, %v, %v)", token, releaseAfter != nil, err)
	}
	if err := releaseAfter(context.Background()); err != nil {
		t.Fatalf("releaseAfter(mixed): %v", err)
	}
	if !reflect.DeepEqual(mixedMaint.lastReleaseReq.LineIDs, []string{"line-a"}) {
		t.Fatalf("release LineIDs = %v, want [line-a]", mixedMaint.lastReleaseReq.LineIDs)
	}
	if !reflect.DeepEqual(mixedMaint.lastReleaseReq.ExpectedGenerations, map[string]string{"line-a": "proc-a"}) {
		t.Fatalf("release ExpectedGenerations = %v, want {line-a: proc-a}", mixedMaint.lastReleaseReq.ExpectedGenerations)
	}
}

// leaseTrackingMaintenanceRuntime models per-line provider drain leases with
// the real provider semantics: EndDrain on a line holding no lease is an
// idempotent "resumed", a line with no provider process reports
// "provider_absent", and a provider restarted under a new generation reports
// "provider_generation_changed" when the request carries the old generation.
type leaseTrackingMaintenanceRuntime struct {
	leases          map[string]string // lineID -> lease held
	absent          map[string]bool
	generations     map[string]string
	dropNextReply   bool
	dropBeginReply  bool
	notDispatched   bool
	beginCalls      int
	releaseRequests []providerapply.DrainRequest
}

func (m *leaseTrackingMaintenanceRuntime) Request(_ context.Context, req providerapply.DrainRequest, enter bool) (providerapply.DrainResult, error) {
	result := providerapply.DrainResult{SchemaVersion: 1, CatalogRevision: req.CatalogRevision, LeaseID: req.LeaseID}
	if enter && m.notDispatched {
		// Maintenance handler rejected before contacting any provider
		// (e.g. catalog revision changed): complete per-line results.
		m.notDispatched = false
		result.Code = "catalog_revision_changed"
		for _, id := range req.LineIDs {
			result.Lines = append(result.Lines, providerapply.DrainLineResult{LineID: id, Code: "drain_not_dispatched"})
		}
		return result, providerapply.ErrMaintenanceBlocked
	}
	ready := true
	for _, id := range req.LineIDs {
		line := providerapply.DrainLineResult{LineID: id}
		switch {
		case m.absent[id]:
			line.Code = "provider_absent"
		case req.ExpectedGenerations != nil && req.ExpectedGenerations[id] != m.generations[id]:
			line.Code = "provider_generation_changed"
			ready = false
		case enter:
			m.leases[id] = req.LeaseID
			line.Code, line.ProcessGeneration = "drained", m.generations[id]
		case m.leases[id] == "" || m.leases[id] == req.LeaseID:
			delete(m.leases, id)
			line.Code, line.ProcessGeneration = "resumed", m.generations[id]
		default:
			line.Code = "maintenance_lease_mismatch"
			ready = false
		}
		if !enter && line.Code != "resumed" {
			ready = false
		}
		result.Lines = append(result.Lines, line)
	}
	result.Ready = ready
	if enter {
		m.beginCalls++
		if m.dropBeginReply {
			m.dropBeginReply = false
			return providerapply.DrainResult{}, errors.New("provider response lost after drain")
		}
	}
	if !enter {
		m.releaseRequests = append(m.releaseRequests, req)
		if m.dropNextReply {
			m.dropNextReply = false
			return providerapply.DrainResult{}, errors.New("provider response lost after release")
		}
	}
	return result, nil
}

func TestReaderDetachReleaseIsIdempotentAcrossLostReplyMixedProvidersAndRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	for _, line := range []struct{ id, card string }{{"line-a", "8944000000000000011"}, {"line-b", "8944000000000000012"}} {
		if _, err := catalog.Put(deviceTestLine(line.id, line.card, "")); err != nil {
			t.Fatal(err)
		}
	}
	maint := &leaseTrackingMaintenanceRuntime{
		leases:      map[string]string{},
		absent:      map[string]bool{"line-b": true},
		generations: map[string]string{"line-a": "proc-a1"},
	}
	maintenance, err := NewSystemMaintenanceHandler(maint)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(
		testReplay(t, now),
		func() time.Time { return now },
		WithLineCatalog(catalog, linecatalog.NewHandler(catalog)),
		WithSystemMaintenance(maintenance),
		WithAgentRestartBusyCheck(func(string) (bool, error) { return false, nil }),
	)
	status := agentlink.ConnectionStatus{
		AgentID: "win-agent-idem",
		Topology: &agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady,
			Readers: []agentlink.ReaderFact{{
				ReaderName: "Reader Idem", CardPresent: true, CardID: "8944000000000000011", SessionGeneration: "phys-idem-o1",
				EUICC: &agentlink.EUICCFact{
					EID: "89049032000000000000000000000011",
					Profiles: []agentlink.EUICCProfileFact{
						{ICCID: "8944000000000000011", State: agentlink.EUICCProfileEnabled},
						{ICCID: "8944000000000000012", State: agentlink.EUICCProfileDisabled},
					},
				},
			}},
		},
	}
	req := agentlink.ReaderDetachRequest{
		OperationID: "op-idem", ReaderName: "Reader Idem", CardID: "8944000000000000011", SessionGeneration: "phys-idem-o1",
	}
	_, releaseAfter, err := srv.authorizeReaderDetach(context.Background(), status, req)
	if err != nil || releaseAfter == nil {
		t.Fatalf("authorize = (%v, %v)", releaseAfter != nil, err)
	}
	if !strings.HasPrefix(maint.leases["line-a"], readerDetachLeasePrefix) {
		t.Fatalf("expected line-a drained under the detach lease, leases=%v", maint.leases)
	}

	// 1. Provider ends the lease but the reply is lost: the first release
	// reports failure, and the retry MUST confirm the already-resumed state.
	maint.dropNextReply = true
	if err := releaseAfter(context.Background()); err == nil {
		t.Fatal("lost release reply must surface as a retryable failure")
	}
	if _, held := maint.leases["line-a"]; held {
		t.Fatal("setup: provider should have ended the lease before the reply was lost")
	}
	if err := releaseAfter(context.Background()); err != nil {
		t.Fatalf("H12 regression: retry after lost successful release reply stayed stuck: %v", err)
	}

	// 2. Restarted Agent with the reader absent: the no-record fallback must
	// accept a mixed resumed + provider_absent result instead of requiring
	// every line to report resumed.
	restarted := status
	restarted.Topology = &agentlink.TopologySnapshot{ReaderCondition: agentlink.ReaderReady}
	fallback := req
	fallback.ReconcilePriorDetach = true
	if token, _, err := srv.authorizeReaderDetach(context.Background(), restarted, fallback); err != nil || token == "" {
		t.Fatalf("H12 regression: mixed-provider restart fallback = (%q, %v), want confirmed token", token, err)
	}
	if err := srv.releaseReaderDetachDrain(context.Background(), maint, "reader-detach-op-idem", []string{"line-a", "line-b"}, nil, true); err != nil {
		t.Fatalf("H12 regression: never-drained mixed resumed+provider_absent release rejected: %v", err)
	}

	// 3. Provider restarted under a new generation while still holding the
	// persisted detach lease: release must retry by exact lease ID without the
	// stale generation fence and confirm the lease is gone.
	_, releaseGen, err := srv.authorizeReaderDetach(context.Background(), status, agentlink.ReaderDetachRequest{
		OperationID: "op-idem-gen", ReaderName: "Reader Idem", CardID: "8944000000000000011", SessionGeneration: "phys-idem-o1",
	})
	if err != nil || releaseGen == nil {
		t.Fatalf("authorize(gen) = (%v, %v)", releaseGen != nil, err)
	}
	maint.generations["line-a"] = "proc-a2"
	if err := releaseGen(context.Background()); err != nil {
		t.Fatalf("H12 regression: release after provider generation change stayed stuck: %v", err)
	}
	if _, held := maint.leases["line-a"]; held {
		t.Fatalf("detach lease still held after generation-change release: %v", maint.leases)
	}
	last := maint.releaseRequests[len(maint.releaseRequests)-1]
	if last.ExpectedGenerations != nil || !strings.HasPrefix(last.LeaseID, readerDetachLeasePrefix) {
		t.Fatalf("generation-change retry = %+v, want exact lease without generation fence", last)
	}

	// 4. A previously drained line whose provider is temporarily unregistered
	// (restart gap / heartbeat expiry) still holds its persisted lease: release
	// MUST stay pending until the provider returns and confirms release.
	_, releaseAbsent, err := srv.authorizeReaderDetach(context.Background(), status, agentlink.ReaderDetachRequest{
		OperationID: "op-idem-absent", ReaderName: "Reader Idem", CardID: "8944000000000000011", SessionGeneration: "phys-idem-o1",
	})
	if err != nil || releaseAbsent == nil {
		t.Fatalf("authorize(absent) = (%v, %v)", releaseAbsent != nil, err)
	}
	maint.absent["line-a"] = true
	if err := releaseAbsent(context.Background()); err == nil {
		t.Fatal("H12 regression: provider_absent for a drained line was accepted while its lease is still persisted")
	}
	if !strings.HasPrefix(maint.leases["line-a"], readerDetachLeasePrefix) {
		t.Fatalf("setup: drained lease should still be held, leases=%v", maint.leases)
	}
	maint.absent["line-a"] = false
	if err := releaseAbsent(context.Background()); err != nil {
		t.Fatalf("release after provider returned: %v", err)
	}
	if _, held := maint.leases["line-a"]; held {
		t.Fatalf("lease still held after provider returned: %v", maint.leases)
	}
}

func TestReaderDetachJournalSurvivesCoreRestartAndKeepsAbsentProviderPending(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := catalog.Put(deviceTestLine("line-a", "8944000000000000021", "")); err != nil {
		t.Fatal(err)
	}
	maint := &leaseTrackingMaintenanceRuntime{
		leases:      map[string]string{},
		absent:      map[string]bool{},
		generations: map[string]string{"line-a": "proc-a1"},
	}
	journalPath := filepath.Join(dir, "reader-detach-journal.json")
	newServer := func() *Server {
		t.Helper()
		journal, err := OpenReaderDetachJournal(journalPath)
		if err != nil {
			t.Fatal(err)
		}
		maintenance, err := NewSystemMaintenanceHandler(maint)
		if err != nil {
			t.Fatal(err)
		}
		return NewServer(
			testReplay(t, now),
			func() time.Time { return now },
			WithLineCatalog(catalog, linecatalog.NewHandler(catalog)),
			WithSystemMaintenance(maintenance),
			WithReaderDetachJournal(journal),
			WithAgentRestartBusyCheck(func(string) (bool, error) { return false, nil }),
		)
	}
	status := agentlink.ConnectionStatus{
		AgentID: "win-agent-journal",
		Topology: &agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady,
			Readers: []agentlink.ReaderFact{{
				ReaderName: "Reader Journal", CardPresent: true, CardID: "8944000000000000021", SessionGeneration: "phys-j-o1",
			}},
		},
	}
	req := agentlink.ReaderDetachRequest{
		OperationID: "op-journal", ReaderName: "Reader Journal", CardID: "8944000000000000021", SessionGeneration: "phys-j-o1",
	}
	if _, releaseAfter, err := newServer().authorizeReaderDetach(context.Background(), status, req); err != nil || releaseAfter == nil {
		t.Fatalf("authorize = (%v, %v)", releaseAfter != nil, err)
	}
	if !strings.HasPrefix(maint.leases["line-a"], readerDetachLeasePrefix) {
		t.Fatalf("expected persisted detach lease, leases=%v", maint.leases)
	}

	// Core restarts before releasing (in-memory releaseAfter lost). The Agent
	// restarted too and retries with the reader absent from its topology.
	restarted := newServer()
	absentTopology := status
	absentTopology.Topology = &agentlink.TopologySnapshot{ReaderCondition: agentlink.ReaderReady}
	retry := req
	retry.ReconcilePriorDetach = true
	maint.absent["line-a"] = true
	if _, _, err := restarted.authorizeReaderDetach(context.Background(), absentTopology, retry); err == nil {
		t.Fatal("H12 regression: journaled drained line with absent provider was confirmed released after Core restart")
	} else if re, ok := err.(*agentlink.RemoteError); !ok || re.Code != "core_detach_release_failed" {
		t.Fatalf("restart recovery err = %v, want core_detach_release_failed", err)
	}
	if _, found := restarted.detachJournal().get("win-agent-journal", "op-journal"); !found {
		t.Fatal("H12 regression: journal entry dropped while release is still pending")
	}
	// Provider returns with the same lease store: recovery releases the exact
	// lease and retires the journal entry.
	maint.absent["line-a"] = false
	if token, _, err := restarted.authorizeReaderDetach(context.Background(), absentTopology, retry); err != nil || token == "" {
		t.Fatalf("restart recovery after provider returned = (%q, %v)", token, err)
	}
	if _, held := maint.leases["line-a"]; held {
		t.Fatalf("lease still held after journaled recovery: %v", maint.leases)
	}
	if _, found := newServer().detachJournal().get("win-agent-journal", "op-journal"); found {
		t.Fatal("journal entry not durably retired after confirmed release")
	}
}

func TestReaderDetachJournalRetainsOperationOnEveryUnconfirmedDrainOutcome(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	const activeICCID, profileICCID = "8944000000000000051", "8944000000000000052"
	// Only the DISABLED profile has a catalog line; the active ICCID has none.
	if _, err := catalog.Put(deviceTestLine("line-p", profileICCID, "")); err != nil {
		t.Fatal(err)
	}
	maint := &leaseTrackingMaintenanceRuntime{
		leases: map[string]string{}, absent: map[string]bool{}, generations: map[string]string{"line-p": "proc-p1"},
	}
	journal, err := OpenReaderDetachJournal(filepath.Join(dir, "reader-detach-journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	var syncCalls, failSyncAt int
	journal.syncDir = func(d string) error {
		syncCalls++
		if failSyncAt != 0 && syncCalls == failSyncAt {
			return errors.New("injected directory sync failure")
		}
		return syncDirectory(d)
	}
	busyAfterDrain, busyBase := false, 0
	maintenance, err := NewSystemMaintenanceHandler(maint)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(
		testReplay(t, now),
		func() time.Time { return now },
		WithLineCatalog(catalog, linecatalog.NewHandler(catalog)),
		WithSystemMaintenance(maintenance),
		WithReaderDetachJournal(journal),
		WithAgentRestartBusyCheck(func(string) (bool, error) { return busyAfterDrain && maint.beginCalls > busyBase, nil }),
	)
	present := agentlink.ConnectionStatus{
		AgentID: "win-agent-unconfirmed",
		Topology: &agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady,
			Readers: []agentlink.ReaderFact{{
				ReaderName: "Reader U", CardPresent: true, CardID: activeICCID, SessionGeneration: "phys-u-o1",
				EUICC: &agentlink.EUICCFact{
					EID: "89049032000000000000000000000051",
					Profiles: []agentlink.EUICCProfileFact{
						{ICCID: activeICCID, State: agentlink.EUICCProfileEnabled},
						{ICCID: profileICCID, State: agentlink.EUICCProfileDisabled},
					},
				},
			}},
		},
	}
	absent := present
	absent.Topology = &agentlink.TopologySnapshot{ReaderCondition: agentlink.ReaderReady}
	request := func(op string, reconcile bool) agentlink.ReaderDetachRequest {
		return agentlink.ReaderDetachRequest{
			OperationID: op, ReaderName: "Reader U", CardID: activeICCID,
			EID: "89049032000000000000000000000051", SessionGeneration: "phys-u-o1", ReconcilePriorDetach: reconcile,
		}
	}
	wantCode := func(err error, code string) {
		t.Helper()
		re, ok := err.(*agentlink.RemoteError)
		if !ok || re.Code != code {
			t.Fatalf("err = %v, want %s", err, code)
		}
	}
	journaled := func(op string) bool {
		_, found := srv.detachJournal().get("win-agent-unconfirmed", op)
		return found
	}

	// 1. Durable intent fails (directory sync): no drain request may be sent.
	failSyncAt, syncCalls = 1, 0
	_, _, err = srv.authorizeReaderDetach(context.Background(), present, request("op-sync", false))
	wantCode(err, "core_detach_journal_unavailable")
	if maint.beginCalls != 0 {
		t.Fatalf("drain dispatched despite unsynced journal intent (beginCalls=%d)", maint.beginCalls)
	}
	failSyncAt = 0

	// 2. Provider persists the lease but the BeginDrain reply is lost, and the
	// provider is unregistered during rollback: the Agent MUST keep the op.
	maint.dropBeginReply = true
	maint.absent["line-p"] = false
	beginBefore := maint.beginCalls
	_, _, err = srv.authorizeReaderDetach(context.Background(), present, request("op-lost", false))
	if maint.beginCalls != beginBefore+1 {
		t.Fatalf("setup: expected exactly one BeginDrain, got %d", maint.beginCalls-beginBefore)
	}
	if n := len(maint.releaseRequests); n == 0 || !strings.HasPrefix(maint.releaseRequests[n-1].LeaseID, readerDetachLeasePrefix) {
		t.Fatal("lost BeginDrain reply must trigger an exact-lease release of the unconfirmed line")
	}
	// With the provider reachable, rollback confirmed release: pre-accept busy.
	wantCode(err, "core_reader_busy")
	if journaled("op-lost") || maint.leases["line-p"] != "" {
		t.Fatalf("confirmed rollback must retire journal and lease (journaled=%t leases=%v)", journaled("op-lost"), maint.leases)
	}
	// Same lost reply, but the provider is unregistered during rollback.
	maint.dropBeginReply = true
	srvAbsentDuringRollback := func(op string) error {
		// Acquire under drop, then mark absent before rollback by using a
		// one-shot wrapper runtime.
		wrapped := &absentAfterBeginRuntime{inner: maint, line: "line-p"}
		srv.systemMaintenance.(*SystemMaintenanceHandler).runtime = wrapped
		defer func() { srv.systemMaintenance.(*SystemMaintenanceHandler).runtime = maint }()
		_, _, err := srv.authorizeReaderDetach(context.Background(), present, request(op, false))
		return err
	}
	wantCode(srvAbsentDuringRollback("op-lost3"), "core_detach_release_failed")
	if !journaled("op-lost3") || !strings.HasPrefix(maint.leases["line-p"], readerDetachLeasePrefix) {
		t.Fatalf("unconfirmed rollback must keep journal and lease (journaled=%t leases=%v)", journaled("op-lost3"), maint.leases)
	}
	// Agent retries the ORIGINAL op with ReconcilePriorDetach after a restart
	// that hides the reader; the reconstructed line set is EMPTY (active ICCID
	// has no line) but the journal still drives the exact-lease release.
	maint.absent["line-p"] = false
	if token, _, err := srv.authorizeReaderDetach(context.Background(), absent, request("op-lost3", true)); err != nil || token == "" {
		t.Fatalf("journaled recovery with empty reconstructed line set = (%q, %v)", token, err)
	}
	if journaled("op-lost3") || maint.leases["line-p"] != "" {
		t.Fatalf("journaled recovery must release lease and retire entry (journaled=%t leases=%v)", journaled("op-lost3"), maint.leases)
	}

	// 3. Busy re-check fails after drain and the provider is unregistered
	// during rollback: retryable failure, journal kept; retry reconciles.
	busyAfterDrain, busyBase = true, maint.beginCalls
	wrapped := &absentAfterBeginRuntime{inner: maint, line: "line-p"}
	srv.systemMaintenance.(*SystemMaintenanceHandler).runtime = wrapped
	_, _, err = srv.authorizeReaderDetach(context.Background(), present, request("op-busy", false))
	srv.systemMaintenance.(*SystemMaintenanceHandler).runtime = maint
	wantCode(err, "core_detach_release_failed")
	if !journaled("op-busy") {
		t.Fatal("busy rollback failure dropped the journal entry")
	}
	busyAfterDrain = false
	maint.absent["line-p"] = false
	if token, releaseAfter, err := srv.authorizeReaderDetach(context.Background(), present, request("op-busy", true)); err != nil || token == "" || releaseAfter == nil {
		t.Fatalf("retry of original op after busy rollback = (%q, %v, %v)", token, releaseAfter != nil, err)
	} else if err := releaseAfter(context.Background()); err != nil {
		t.Fatalf("releaseAfter after reconciled retry: %v", err)
	}
	if journaled("op-busy") || maint.leases["line-p"] != "" {
		t.Fatalf("op-busy not fully released (journaled=%t leases=%v)", journaled("op-busy"), maint.leases)
	}

	// 4. Persisting DrainComplete fails and rollback is unconfirmed.
	syncCalls, failSyncAt = 0, 2
	wrapped = &absentAfterBeginRuntime{inner: maint, line: "line-p"}
	srv.systemMaintenance.(*SystemMaintenanceHandler).runtime = wrapped
	_, _, err = srv.authorizeReaderDetach(context.Background(), present, request("op-persist", false))
	srv.systemMaintenance.(*SystemMaintenanceHandler).runtime = maint
	failSyncAt = 0
	wantCode(err, "core_detach_release_failed")
	if !journaled("op-persist") || !strings.HasPrefix(maint.leases["line-p"], readerDetachLeasePrefix) {
		t.Fatalf("persist+rollback failure must keep op recoverable (journaled=%t leases=%v)", journaled("op-persist"), maint.leases)
	}
	maint.absent["line-p"] = false
	if token, _, err := srv.authorizeReaderDetach(context.Background(), absent, request("op-persist", true)); err != nil || token == "" {
		t.Fatalf("recovery after persist failure = (%q, %v)", token, err)
	}
	if maint.leases["line-p"] != "" {
		t.Fatalf("lease still held after recovery: %v", maint.leases)
	}

	// 5. A soft-deleted line keeps its lease: recovery stays pending until the
	// line is restored and its provider confirms release.
	_, releaseSoft, err := srv.authorizeReaderDetach(context.Background(), present, request("op-soft", false))
	if err != nil || releaseSoft == nil {
		t.Fatalf("authorize(op-soft) = (%v, %v)", releaseSoft != nil, err)
	}
	disabled := deviceTestLine("line-p", profileICCID, "")
	disabled.Enabled = false
	stored, err := catalog.Put(disabled)
	if err != nil {
		t.Fatal(err)
	}
	_, rev, err := catalog.GetWithRevision(stored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, rev, err = catalog.SetDeletedExpected("line-p", true, rev); err != nil {
		t.Fatalf("soft-delete: %v", err)
	}
	if err := releaseSoft(context.Background()); err == nil {
		t.Fatal("H12 regression: soft-deleted line falsely retired its outstanding lease")
	}
	if !journaled("op-soft") || !strings.HasPrefix(maint.leases["line-p"], readerDetachLeasePrefix) {
		t.Fatalf("soft-delete must keep journal and lease (journaled=%t leases=%v)", journaled("op-soft"), maint.leases)
	}
	if _, _, err = catalog.SetDeletedExpected("line-p", false, rev); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if err := releaseSoft(context.Background()); err != nil {
		t.Fatalf("release after restore: %v", err)
	}
	if journaled("op-soft") || maint.leases["line-p"] != "" {
		t.Fatalf("op-soft not released after restore (journaled=%t leases=%v)", journaled("op-soft"), maint.leases)
	}

	// 6. Proven pre-dispatch rejection (catalog revision changed before any
	// provider was contacted) with an undeployed candidate: no cleanup
	// obligation, journal retired, pre-accept core_reader_busy.
	maint.absent["line-p"] = true // provider never deployed
	maint.notDispatched = true
	releasesBefore := len(maint.releaseRequests)
	_, _, err = srv.authorizeReaderDetach(context.Background(), present, request("op-notdispatched", false))
	wantCode(err, "core_reader_busy")
	if journaled("op-notdispatched") || len(maint.releaseRequests) != releasesBefore {
		t.Fatalf("not-dispatched rejection left cleanup obligation (journaled=%t releases=%d)", journaled("op-notdispatched"), len(maint.releaseRequests)-releasesBefore)
	}
	maint.absent["line-p"] = false
}

// absentAfterBeginRuntime acquires the lease on BeginDrain (dropping the
// reply when the inner runtime is configured to), then makes the provider
// unregistered for the following release so rollback cannot be confirmed.
type absentAfterBeginRuntime struct {
	inner *leaseTrackingMaintenanceRuntime
	line  string
}

func (r *absentAfterBeginRuntime) Request(ctx context.Context, req providerapply.DrainRequest, enter bool) (providerapply.DrainResult, error) {
	res, err := r.inner.Request(ctx, req, enter)
	if enter {
		r.inner.absent[r.line] = true
	}
	return res, err
}
