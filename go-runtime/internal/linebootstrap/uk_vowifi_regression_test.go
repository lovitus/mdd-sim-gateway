package linebootstrap

import (
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
)

func TestUKVoWiFiRegressionBootstrapDefaultsUserEqualsPhoneForO2UK(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	store := testCatalog(t)

	o2Reader := readerStatus(now, "agent-uk-1", "proc-1", "reader-0", "8944100000000000001", "sess-1")
	o2Reader.Topology.Readers[0].SIM = &agentlink.ReaderSIMFact{
		IdentityState: "ready", IMSI: "234100000000001", MCC: "234", MNC: "10", SMSC: "+447700900100",
	}
	eeReader := readerStatus(now, "agent-uk-2", "proc-2", "reader-1", "8944300000000000002", "sess-2")
	eeReader.Topology.Readers[0].SIM = &agentlink.ReaderSIMFact{
		IdentityState: "ready", IMSI: "234330000000002", MCC: "234", MNC: "33", SMSC: "+447700900200",
	}
	frReader := readerStatus(now, "agent-fr-1", "proc-3", "reader-2", "8933150000000000003", "sess-3")
	frReader.Topology.Readers[0].SIM = &agentlink.ReaderSIMFact{
		IdentityState: "ready", IMSI: "208150000000003", MCC: "208", MNC: "15", SMSC: "+33695000695",
	}

	svc, err := New(store, &mutableFacts{statuses: []agentlink.ConnectionStatus{o2Reader, eeReader, frReader}}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := svc.Project()
	if err != nil || len(snapshot.Candidates) != 3 {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}

	byCard := make(map[string]Candidate, len(snapshot.Candidates))
	for _, candidate := range snapshot.Candidates {
		byCard[candidate.CardID] = candidate
	}

	o2Claimed, err := svc.Claim(byCard["8944100000000000001"].CandidateID, "UK-O2-Test", snapshot.CatalogRevision)
	if err != nil {
		t.Fatal(err)
	}
	if !o2Claimed.Line.IMS.UserEqualsPhone {
		t.Fatalf("claimed 234-10 draft omitted default user_equals_phone: %+v", o2Claimed.Line.IMS)
	}
	if o2Claimed.Line.Enabled || o2Claimed.Line.IMS.AccessNetworkInfo != "" || o2Claimed.Line.IMS.AccessType != "" {
		t.Fatalf("claimed 234-10 draft materialized runtime fields or enabled line: %+v", o2Claimed.Line)
	}

	eeClaimed, err := svc.Claim(byCard["8944300000000000002"].CandidateID, "UK-EE-Test", o2Claimed.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if eeClaimed.Line.IMS.UserEqualsPhone {
		t.Fatalf("234-33 draft unexpectedly set user_equals_phone: %+v", eeClaimed.Line.IMS)
	}

	frClaimed, err := svc.Claim(byCard["8933150000000000003"].CandidateID, "FR-Free-Test", eeClaimed.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if frClaimed.Line.IMS.UserEqualsPhone {
		t.Fatalf("208-15 draft unexpectedly set user_equals_phone: %+v", frClaimed.Line.IMS)
	}

	incompleteDraft := linecatalog.Line{
		ID: "draft-o2-modem", CardID: "8944100000000000009", HardwareProvisionState: "draft",
		SIM: linecatalog.SIMConfig{IMSI: "234100000000009"},
	}
	observed := ObservedIdentity{IMSI: "234100000000009", MCC: "234", MNC: "10", IMEI: "123456789012345"}
	completed, changed := completeDraftIdentity(incompleteDraft, observed)
	if !changed || !completed.IMS.UserEqualsPhone {
		t.Fatalf("claimed 234-10 draft omitted default user_equals_phone after identity completion: changed=%t ims=%+v", changed, completed.IMS)
	}
	if _, changedAgain := completeDraftIdentity(completed, observed); changedAgain {
		t.Fatal("unchanged 234-10 draft observation triggered repeated save")
	}
}
