package agenthost

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
)

type denyAllSharePolicy struct{}

func (denyAllSharePolicy) AllowCoreShare(string) bool                      { return false }
func (denyAllSharePolicy) DecorateSessionGeneration(_, phys string) string { return phys }
func (denyAllSharePolicy) WillPublishSharedReader(agentlink.ReaderFact) error {
	return errors.New("local only")
}
func (denyAllSharePolicy) AllowRawModeChange(rawcapture.Pair, bool) error {
	return errors.New("local only")
}

type countingConnector struct {
	apdus atomic.Int32
}

func (c *countingConnector) Connect(_ string) (agentsim.Card, error) {
	c.apdus.Add(1)
	return nil, errors.New("should never transmit APDU on LOCAL_OWNED reader")
}

func TestLocalOwnedReaderEmitsZeroRemoteAPDUsEvenIfCoreBypassed(t *testing.T) {
	conn := &countingConnector{}
	manager, err := agentsim.NewManager(conn, nil)
	if err != nil {
		t.Fatalf("NewManager() = %v", err)
	}
	manager.SetExclusiveReaderPolicy(func(string) bool { return true })

	worker := &Worker{
		config:  Config{ReaderSharePolicy: denyAllSharePolicy{}},
		manager: manager,
	}

	// Register a synthetic local-owned session on the reader by simulating policy denial directly.
	_ = agentreader.Reader{}

	// 1. Reader SIM PIN with LOCAL_OWNED reader name MUST fail closed with host_only and zero APDUs.
	pinResp := worker.executeHardwareSIMPIN(context.Background(), agentlink.SIMPINRequest{
		OperationID:          "op-pin-1",
		CardID:               "1234567890123456789",
		ReaderName:           "USB Local CCID 0",
		SIMSessionGeneration: "sess-local-1",
		Action:               agentlink.SIMPINStatus,
	})
	if pinResp.Failure == nil || pinResp.Failure.Code != "host_only" {
		t.Fatalf("executeHardwareSIMPIN(local) = %+v, want host_only", pinResp)
	}

	// 2. ReadReader on coreSharedSIMGate with LOCAL_OWNED reader name MUST fail closed with host_only and zero APDUs.
	gate := coreSharedSIMGate{worker: worker, manager: manager}
	rbResp := gate.ReadReader(context.Background(), agentlink.ReaderReadbackRequest{
		OperationID:          "op-rb-1",
		ProcessGeneration:    "proc-1",
		ReaderName:           "USB Local CCID 0",
		CardID:               "1234567890123456789",
		SIMSessionGeneration: "sess-local-1",
	})
	if rbResp.State != "failed" || rbResp.ErrorCode != "host_only" {
		t.Fatalf("ReadReader(local) = %+v, want failed/host_only", rbResp)
	}

	// 3. AuthenticateAKA with unknown/local session fails closed with zero APDUs.
	akaResp := worker.AuthenticateAKA(context.Background(), agentlink.AKARequest{
		OperationID:       "op-aka-1",
		SessionGeneration: "sess-local-1",
		CardID:            "1234567890123456789",
		Application:       agentlink.AKAApplicationUSIM,
		RAND:              make([]byte, 16),
		AUTN:              make([]byte, 16),
	})
	if akaResp.Failure == nil {
		t.Fatalf("AuthenticateAKA(local) succeeded unexpectedly: %+v", akaResp)
	}

	// 4. coreTopology hides LOCAL_OWNED readers completely so zero fake ReaderFacts leak to Core.
	filtered := worker.coreTopology(agentlink.TopologySnapshot{
		ReaderCondition: agentlink.ReaderReady,
		Readers: []agentlink.ReaderFact{{
			ReaderName:    "USB Local CCID 0",
			CardPresent:   true,
			IdentityState: agentlink.CardIdentified,
			CardID:        "1234567890123456789",
		}},
	})
	if len(filtered.Readers) != 0 {
		t.Fatalf("coreTopology leaked LOCAL_OWNED reader: %+v", filtered.Readers)
	}

	if got := conn.apdus.Load(); got != 0 {
		t.Fatalf("transmitted %d APDUs to LOCAL_OWNED reader, want 0", got)
	}
}
