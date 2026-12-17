package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sort"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providerapply"
)

// authorizeReaderDetach implements agentlink.ReaderDetachAuthorizer: it runs on
// Core while the reader's session generation is already admission-fenced on the
// Agent WebSocket, verifies every line bound to the reader's card/EID has zero
// active paid calls/SMS/eSIM operations, drains affected VoWiFi providers if a
// maintenance runtime is active, and issues an opaque release token.
func (s *Server) authorizeReaderDetach(ctx context.Context, status agentlink.ConnectionStatus, req agentlink.ReaderDetachRequest) (string, func(context.Context) error, error) {
	if s.agentRestartBusy == nil {
		return "", nil, &agentlink.RemoteError{Kind: "not_ready", Code: "core_detach_safety_unavailable"}
	}
	if status.Topology == nil || status.Topology.ReaderCondition != agentlink.ReaderReady {
		return "", nil, &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_topology_unavailable"}
	}
	var matchedReader *agentlink.ReaderFact
	for i := range status.Topology.Readers {
		r := status.Topology.Readers[i]
		if r.ReaderName == req.ReaderName && r.SessionGeneration == req.SessionGeneration {
			copyR := r
			matchedReader = &copyR
			break
		}
	}
	if matchedReader == nil && !req.ReconcilePriorDetach {
		return "", nil, &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_not_found"}
	}

	journal := s.detachJournal()
	runtime := s.detachMaintenanceRuntime()
	// H12: Durably journaled drain intent for this exact operation is
	// reconciled FIRST, independent of the reconstructed line set (a restarted
	// Agent may no longer expose the profiles whose lines were drained). Only a
	// confirmed exact-lease release retires it; anything else stays retryable.
	if entry, found := journal.get(status.AgentID, req.OperationID); found {
		if err := s.releaseJournaledDetach(ctx, runtime, journal, entry); err != nil {
			return "", nil, err
		}
		if matchedReader == nil {
			return newDetachReleaseToken(nil, ctx)
		}
		// The reader is still shared: continue with a fresh authorization of
		// the same operation now that its earlier lease is confirmed gone.
	}

	// Collect all affected ICCIDs (active card + every profile on the reader's eUICC).
	affectedCards := map[string]bool{}
	if req.CardID != "" {
		affectedCards[req.CardID] = true
	}
	if matchedReader != nil {
		if matchedReader.CardID != "" {
			affectedCards[matchedReader.CardID] = true
		}
		for _, slot := range agentlink.ReaderEUICCs(*matchedReader) {
			for _, prof := range slot.EUICC.Profiles {
				if prof.ICCID != "" {
					affectedCards[prof.ICCID] = true
				}
			}
		}
	}

	lineSet := map[string]bool{}
	if s.catalog != nil {
		cat, err := s.catalog.Snapshot()
		if err != nil {
			return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_catalog_unavailable"}
		}
		for _, line := range cat.Lines {
			if affectedCards[line.CardID] {
				lineSet[line.ID] = true
			}
		}
	}
	snapshot, devErr := s.currentDevices()
	if devErr != nil {
		return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_devices_unavailable"}
	}
	for _, dev := range snapshot.Devices {
		if dev.AgentID != status.AgentID || dev.ObservedOnly {
			continue
		}
		readerMatch := dev.Reader != nil && dev.Reader.ReaderName == req.ReaderName
		for _, ep := range dev.Endpoints {
			if ep.Line == nil {
				continue
			}
			matchedEp := readerMatch || (req.EID != "" && ep.EID == req.EID)
			if !matchedEp {
				for _, cid := range ep.CardIDs {
					if affectedCards[cid] {
						matchedEp = true
						break
					}
				}
			}
			if matchedEp {
				lineSet[ep.Line.ID] = true
			}
		}
	}
	lineIDs := make([]string, 0, len(lineSet))
	for id := range lineSet {
		lineIDs = append(lineIDs, id)
	}
	sort.Strings(lineIDs)

	for _, id := range lineIDs {
		busy, err := s.agentRestartBusy(id)
		if err != nil {
			return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_busy_check_failed"}
		}
		if busy {
			return "", nil, &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_busy"}
		}
	}

	if matchedReader == nil {
		// Restart recovery without journaled intent: Core never drained under
		// this lease (intent is journaled durably before any drain), so lines
		// without a provider hold nothing. Release leniently for compatibility
		// with operations started before the journal existed.
		if len(lineIDs) > 0 && runtime != nil {
			if err := s.releaseReaderDetachDrain(ctx, runtime, "reader-detach-"+req.OperationID, lineIDs, nil, true); err != nil {
				return "", nil, err
			}
		}
		return newDetachReleaseToken(nil, ctx)
	}

	var releaseAfter func(context.Context) error
	if len(lineIDs) > 0 && runtime != nil {
		cat, err := s.catalog.Snapshot()
		if err != nil {
			return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_catalog_unavailable"}
		}
		// Every drain attempt uses a fresh, unique lease. The provider treats
		// this namespace as terminal: once ended (even before acquisition) the
		// lease can never be acquired again, so a delayed BeginDrain cannot
		// resurrect it, and an old attempt can never release a newer one.
		leaseID, err := newReaderDetachLeaseID()
		if err != nil {
			return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_release_token_unavailable"}
		}
		// Durably record drain intent BEFORE any provider can persist the
		// detach lease, so a lost reply or a Core restart can still find and
		// release it. Until this succeeds nothing has been drained.
		intent := readerDetachJournalEntry{
			AgentID: status.AgentID, OperationID: req.OperationID, LeaseID: leaseID,
			CandidateLineIDs: append([]string(nil), lineIDs...), UpdatedAt: s.now().UTC(),
		}
		if err := journal.put(intent); err != nil {
			return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_detach_journal_unavailable"}
		}
		// rollback releases every line that may hold the lease and retires the
		// journal only on confirmation. An unconfirmed rollback MUST surface as
		// the retryable core_detach_release_failed so the Agent keeps this
		// OperationID (and Core can find the journal by it).
		rollback := func(lines []string, gens map[string]string, confirmed *agentlink.RemoteError) error {
			if len(lines) > 0 {
				if err := s.releaseReaderDetachDrain(ctx, runtime, leaseID, lines, gens, false); err != nil {
					return &agentlink.RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
				}
			}
			if err := journal.remove(status.AgentID, req.OperationID); err != nil {
				return &agentlink.RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
			}
			return confirmed
		}
		res, drainErr := runtime.Request(ctx, providerapply.DrainRequest{
			SchemaVersion: 1, CatalogRevision: cat.Revision, LeaseID: leaseID, LineIDs: lineIDs,
		}, true)
		if drainErr != nil || !res.Ready {
			mayHold := unconfirmedDrainLines(res, lineIDs)
			if len(mayHold) > 0 {
				narrowed := intent
				narrowed.CandidateLineIDs, narrowed.UpdatedAt = mayHold, s.now().UTC()
				_ = journal.put(narrowed)
			}
			return "", nil, rollback(mayHold, nil, &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_busy"})
		}
		drained := map[string]string{}
		for _, line := range res.Lines {
			if line.Code == "drained" && line.ProcessGeneration != "" {
				drained[line.LineID] = line.ProcessGeneration
			}
		}
		drainedLineIDs := sortedKeys(drained)
		completed := intent
		completed.DrainComplete, completed.Drained, completed.UpdatedAt = true, drained, s.now().UTC()
		if err := journal.put(completed); err != nil {
			// The candidate intent is still journaled; release what was drained.
			return "", nil, rollback(drainedLineIDs, drained, &agentlink.RemoteError{Kind: "failed", Code: "core_detach_journal_unavailable"})
		}
		// Re-verify business idle after drain is active.
		for _, id := range lineIDs {
			busy, err := s.agentRestartBusy(id)
			if err != nil || busy {
				return "", nil, rollback(drainedLineIDs, drained, &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_busy"})
			}
		}
		if len(drained) == 0 {
			if err := journal.remove(status.AgentID, req.OperationID); err != nil {
				return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_detach_journal_unavailable"}
			}
		} else {
			releaseAfter = func(relCtx context.Context) error {
				if err := s.releaseReaderDetachDrain(relCtx, runtime, leaseID, drainedLineIDs, drained, false); err != nil {
					return err
				}
				if err := journal.remove(status.AgentID, req.OperationID); err != nil {
					return &agentlink.RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
				}
				return nil
			}
		}
	}
	return newDetachReleaseToken(releaseAfter, ctx)
}

func newDetachReleaseToken(releaseAfter func(context.Context) error, ctx context.Context) (string, func(context.Context) error, error) {
	tokenBytes := make([]byte, 24)
	if _, err := rand.Read(tokenBytes); err != nil {
		if releaseAfter != nil {
			if relErr := releaseAfter(ctx); relErr != nil {
				return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
			}
		}
		return "", nil, &agentlink.RemoteError{Kind: "failed", Code: "core_release_token_unavailable"}
	}
	return "detach-" + hex.EncodeToString(tokenBytes), releaseAfter, nil
}

// readerDetachLeasePrefix must match the provider's ReaderDetachLeasePrefix
// (providers/vowifi-go/internal/service), which makes these leases terminal.
const readerDetachLeasePrefix = "reader-detach-v2-"

func newReaderDetachLeaseID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return readerDetachLeasePrefix + hex.EncodeToString(raw), nil
}

func (s *Server) detachMaintenanceRuntime() MaintenanceRuntime {
	if s.catalog == nil {
		return nil
	}
	if maintenance, ok := s.systemMaintenance.(*SystemMaintenanceHandler); ok && maintenance != nil && maintenance.runtime != nil {
		return maintenance.runtime
	}
	return nil
}

// releaseJournaledDetach releases exactly the journaled lines strictly by the
// recorded lease and retires the journal entry only after confirmation.
func (s *Server) releaseJournaledDetach(ctx context.Context, runtime MaintenanceRuntime, journal *ReaderDetachJournal, entry readerDetachJournalEntry) error {
	failed := &agentlink.RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
	lines, gens := entry.CandidateLineIDs, map[string]string(nil)
	if entry.DrainComplete {
		lines, gens = sortedKeys(entry.Drained), entry.Drained
	}
	if len(lines) > 0 {
		if runtime == nil {
			return failed
		}
		if err := s.releaseReaderDetachDrain(ctx, runtime, entry.LeaseID, lines, gens, false); err != nil {
			return failed
		}
	}
	if err := journal.remove(entry.AgentID, entry.OperationID); err != nil {
		return failed
	}
	return nil
}

// unconfirmedDrainLines returns the candidate lines that may hold the drain
// lease after a failed or lost BeginDrain. Without per-line results every
// candidate is unconfirmed; otherwise only definitive "never acquired / rolled
// back" codes are excluded.
func unconfirmedDrainLines(res providerapply.DrainResult, candidates []string) []string {
	if len(res.Lines) == 0 {
		return append([]string(nil), candidates...)
	}
	notHeld := map[string]bool{
		"provider_absent": true, "drain_rolled_back": true, "provider_generation_changed": true,
		"maintenance_busy": true, "active_call": true, "incoming_call_pending": true, "operation_in_progress": true,
		// Proven pre-dispatch rejection by the maintenance handler, and a
		// provider refusing an already-cancelled attempt lease.
		"drain_not_dispatched": true, "maintenance_lease_cancelled": true,
	}
	codes := make(map[string]string, len(res.Lines))
	for _, line := range res.Lines {
		codes[line.LineID] = line.Code
	}
	var out []string
	for _, id := range candidates {
		if code, ok := codes[id]; ok && notHeld[code] {
			continue
		}
		out = append(out, id)
	}
	return out
}

// releaseReaderDetachDrain ends the exact reader-detach drain lease on the
// given lines and succeeds only when every still-catalogued line confirms it
// holds no drain lease ("resumed"; "provider_absent" only when acceptAbsent,
// i.e. Core never drained that line under this lease). A line deleted from
// the catalog is authoritative evidence its provider and lease were retired. It refreshes the catalog revision on every attempt so a
// catalog change between drain and release cannot strand the lease, and it
// retries lines whose provider generation changed without the generation
// fence because the lease ID is unique to this detach operation (H12).
func (s *Server) releaseReaderDetachDrain(ctx context.Context, runtime MaintenanceRuntime, leaseID string, lineIDs []string, generations map[string]string, acceptAbsent bool) error {
	failed := &agentlink.RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
	if runtime == nil || s.catalog == nil {
		return failed
	}
	cat, err := s.catalog.SnapshotIncludingDeleted()
	if err != nil {
		// Release runs after Core committed the detach: always report the
		// retryable release failure so the Agent keeps the original operation.
		return failed
	}
	known := make(map[string]bool, len(cat.Lines))
	softDeleted := make(map[string]bool)
	for _, line := range cat.Lines {
		if line.Deleted {
			softDeleted[line.ID] = true
			continue
		}
		known[line.ID] = true
	}
	var ids []string
	var expected map[string]string
	for _, id := range lineIDs {
		if softDeleted[id] {
			// A soft-deleted line keeps its provider database and lease, and
			// restoring it reloads that lease: keep cleanup pending unless Core
			// never drained this line under the lease.
			if !acceptAbsent {
				return failed
			}
			continue
		}
		if !known[id] {
			// Purged from the catalog: its provider and lease state are retired.
			continue
		}
		ids = append(ids, id)
		if generations != nil {
			if expected == nil {
				expected = make(map[string]string)
			}
			expected[id] = generations[id]
		}
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return nil
	}
	request := providerapply.DrainRequest{
		SchemaVersion:       1,
		CatalogRevision:     cat.Revision,
		LeaseID:             leaseID,
		LineIDs:             ids,
		ExpectedGenerations: expected,
	}
	retry, ok := classifyDetachRelease(runtime, ctx, request, acceptAbsent)
	if !ok {
		return failed
	}
	if len(retry) == 0 {
		return nil
	}
	request.LineIDs = retry
	request.ExpectedGenerations = nil
	if again, ok := classifyDetachRelease(runtime, ctx, request, acceptAbsent); !ok || len(again) > 0 {
		return failed
	}
	return nil
}

func classifyDetachRelease(runtime MaintenanceRuntime, ctx context.Context, request providerapply.DrainRequest, acceptAbsent bool) ([]string, bool) {
	result, err := runtime.Request(ctx, request, false)
	if len(result.Lines) == 0 {
		return nil, err == nil && result.Ready
	}
	codes := make(map[string]string, len(result.Lines))
	for _, line := range result.Lines {
		codes[line.LineID] = line.Code
	}
	var retry []string
	for _, id := range request.LineIDs {
		switch codes[id] {
		case "resumed":
		case "provider_absent":
			// A previously drained line may still hold its persisted lease
			// while its provider is temporarily unregistered: keep pending.
			if !acceptAbsent {
				return nil, false
			}
		case "provider_generation_changed":
			retry = append(retry, id)
		default:
			return nil, false
		}
	}
	return retry, true
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
