package agentlink

import (
	"errors"
	"strings"
	"testing"
)

func TestTopologyDiagnosticIdentifiesInvalidReaderFieldWithoutValues(t *testing.T) {
	for _, tc := range []struct {
		field  string
		change func(*ReaderFact)
	}{
		{"card_id", func(r *ReaderFact) { r.CardID = "secret-invalid-card" }},
		{"atr_sha256", func(r *ReaderFact) { r.ATRSHA256 = "secret-atr" }},
		{"session_generation", func(r *ReaderFact) { r.SessionGeneration = "private space" }},
		{"identity_detail", func(r *ReaderFact) { r.IdentityDetail = strings.Repeat("private", 200) }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			topology := TopologySnapshot{ReaderCondition: ReaderReady, Readers: []ReaderFact{{ReaderName: "private-reader", IdentityState: CardAbsent}}}
			tc.change(&topology.Readers[0])
			err := topology.Validate()
			if err == nil || TopologyValidationField(err) != "readers[0]."+tc.field {
				t.Fatalf("field=%s error=%v", TopologyValidationField(err), err)
			}
			if err.Error() != "Agent topology contains an invalid card fact" {
				t.Fatalf("rule changed or raw values exposed: %v", err)
			}
		})
	}
	if TopologyValidationField(errors.New("private value")) != "topology" {
		t.Fatal("untyped error leaked into field diagnostic")
	}
}

func TestTopologyReaderDiagnosticValidationAndNormalization(t *testing.T) {
	valid := TopologySnapshot{
		ReaderCondition:  ReaderReady,
		ReaderDiagnostic: ReaderDiagnosticPCSCDriverMissing,
		Readers:          []ReaderFact{},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid pcsc_driver_missing topology rejected: %v", err)
	}
	cloned := NormalizeTopology(valid)
	if cloned.ReaderDiagnostic != ReaderDiagnosticPCSCDriverMissing {
		t.Fatalf("NormalizeTopology dropped ReaderDiagnostic: %+v", cloned)
	}

	unknown := valid
	unknown.ReaderDiagnostic = "unknown_diag"
	if err := unknown.Validate(); err == nil || TopologyValidationField(err) != "reader_diagnostic" {
		t.Fatalf("unknown diagnostic accepted or wrong field: err=%v field=%s", err, TopologyValidationField(err))
	}

	withReader := valid
	withReader.Readers = []ReaderFact{{ReaderName: "reader-a", IdentityState: CardAbsent}}
	if err := withReader.Validate(); err == nil || TopologyValidationField(err) != "reader_diagnostic" {
		t.Fatalf("diagnostic with non-empty readers accepted: err=%v field=%s", err, TopologyValidationField(err))
	}
}
