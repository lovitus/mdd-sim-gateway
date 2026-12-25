package euiccprofiles

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

type fakeEUICCLifecycle struct {
	records map[string]EUICCLifecycleEntry
}

func (f *fakeEUICCLifecycle) ObserveLiveEUICCs(at time.Time, statuses []agentlink.ConnectionStatus) {
	if f.records == nil {
		f.records = map[string]EUICCLifecycleEntry{}
	}
	for _, st := range statuses {
		if st.Topology == nil || st.Topology.ReaderCondition != agentlink.ReaderReady {
			continue
		}
		for _, r := range st.Topology.Readers {
			if r.IdentityState != agentlink.CardIdentified {
				continue
			}
			for _, slot := range agentlink.ReaderEUICCs(r) {
				prev := f.records[slot.EUICC.EID]
				if prev.AgentID != "" && prev.AgentID != st.AgentID {
					prev.PreviousAgentID = prev.AgentID
					t := at
					prev.MigratedAt = &t
					prev.MigrationAcked = false
				}
				prev.EID = slot.EUICC.EID
				prev.AgentID = st.AgentID
				prev.ReaderName = r.ReaderName
				prev.USBPortPath = r.USBPortPath
				prev.CardID = r.CardID
				prev.LastSeenAt = at
				prev.ConfirmedRemoved = false
				prev.EUICC = *cloneEUICC(&slot.EUICC)
				f.records[slot.EUICC.EID] = prev
			}
		}
	}
}

func (f *fakeEUICCLifecycle) ListEUICCLifecycles() []EUICCLifecycleEntry {
	out := make([]EUICCLifecycleEntry, 0, len(f.records))
	for _, r := range f.records {
		out = append(out, r)
	}
	return out
}

func TestEUICCInventoryReturnsReadOnlyOfflineChipAndTracksMigration(t *testing.T) {
	lifecycle := &fakeEUICCLifecycle{records: map[string]EUICCLifecycleEntry{}}
	now := time.Unix(1_800_000_000, 0).UTC()
	agents := &fakeAgents{statuses: []agentlink.ConnectionStatus{{
		AgentID: "agent-a", ProcessGeneration: "proc-a", LastSeen: now,
		Topology: &agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady,
			Readers: []agentlink.ReaderFact{{
				ReaderName: "Reader A", USBPortPath: "usb:1-2.1", CardPresent: true,
				SessionGeneration: "s-1", CardID: testICCID, IdentityState: agentlink.CardIdentified,
				EUICC: &agentlink.EUICCFact{
					EID: testEID, ProfilesAvailable: true, ProfileManagement: true,
					ProfileDownload: true, NotificationInventory: true,
					Profiles: []agentlink.EUICCProfileFact{{ICCID: testICCID, State: agentlink.EUICCProfileEnabled}},
				},
			}},
		},
	}}}

	svc, err := New(agents, WithLifecycleSource(lifecycle))
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return now }

	get := func() []InventoryEntry {
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/euiccs", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			EUICCs []InventoryEntry `json:"euiccs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.EUICCs
	}

	// 1. Live on agent-a.
	entries := get()
	if len(entries) != 1 || entries[0].ObservedOnly || entries[0].PresenceState != "active" || entries[0].USBPortPath != "usb:1-2.1" {
		t.Fatalf("live entries=%+v", entries)
	}

	// 2. Unplugged -> 1 read-only offline eUICC snapshot (all mutation flags forced false).
	agents.statuses = nil
	entries = get()
	if len(entries) != 1 || !entries[0].ObservedOnly || entries[0].PresenceState != "offline" ||
		entries[0].EUICC.ProfileManagement || entries[0].EUICC.ProfileDownload || entries[0].EUICC.NotificationInventory {
		t.Fatalf("offline entries must be strictly read-only: %+v", entries)
	}

	// 3. Confirmed removed -> omitted from default /v1/euiccs.
	rec := lifecycle.records[testEID]
	rec.ConfirmedRemoved = true
	rec.Label = "UK Travel Chip"
	lifecycle.records[testEID] = rec
	entries = get()
	if len(entries) != 0 {
		t.Fatalf("confirmed_removed eUICC must be hidden from default inventory: %+v", entries)
	}

	// 4. Re-inserted on agent-b -> auto-restores with label preserved & presence_state=migrated!
	now = now.Add(time.Minute)
	agents.statuses = []agentlink.ConnectionStatus{{
		AgentID: "agent-b", ProcessGeneration: "proc-b", LastSeen: now,
		Topology: topology("Reader B", "s-2", testEID, []agentlink.EUICCProfileFact{{ICCID: testICCID, State: agentlink.EUICCProfileEnabled}}),
	}}
	entries = get()
	if len(entries) != 1 || entries[0].ObservedOnly || entries[0].PresenceState != "migrated" ||
		entries[0].PreviousAgentID != "agent-a" || entries[0].ChipLabel != "UK Travel Chip" {
		t.Fatalf("re-inserted eUICC expected migrated + preserved label: %+v", entries)
	}
}
