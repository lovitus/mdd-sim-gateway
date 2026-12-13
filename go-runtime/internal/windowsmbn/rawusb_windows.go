//go:build windows && (amd64 || arm64)

package windowsmbn

import (
	"context"
	"errors"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentat"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentrawusb"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawusb"
)

func (prober *Prober) rawManagerLocked() *agentrawusb.SourceManager {
	if prober.rawSources == nil {
		prober.rawSources = agentrawusb.NewSourceManager(prober.sourceAgentID, prober.rawRecovery, prober)
	}
	return prober.rawSources
}

func (prober *Prober) VerifyAdaptedIdle(ctx context.Context, target agentrawusb.SourceTarget) error {
	facts, err := prober.rawProbe(ctx)
	if err != nil {
		return err
	}
	var selected *agentmodem.Fact
	for index := range facts {
		fact := &facts[index]
		if fact.AttachmentID != target.AttachmentID || fact.EquipmentID != target.EquipmentID ||
			fact.SIM.ICCID != target.CardID {
			continue
		}
		if selected != nil {
			return agentmodem.ErrOperationTargetReplaced
		}
		selected = fact
	}
	if selected == nil || selected.Condition != agentmodem.DeviceReady || selected.SIM.State != agentmodem.SIMReady ||
		selected.AT.State != agentmodem.ATControlReady {
		return agentmodem.ErrOperationTargetReplaced
	}
	if selected.Network.Guard.State != agentmodem.DataGuardProtected || selected.Network.Data != agentmodem.DataDisconnected {
		return errors.New("modem data path is not idle and persistently quarantined")
	}
	call, err := prober.rawCallStatus(ctx, target.EquipmentID)
	if err != nil {
		return err
	}
	if !call.Authoritative || call.State != "idle" {
		return errors.New("modem call state is not authoritatively idle")
	}
	status, err := prober.freshSIMPINStatus(ctx, target.EquipmentID)
	if err != nil {
		return err
	}
	if status.CardID != target.CardID || status.State != agentat.SIMPINNotRequired {
		return agentmodem.ErrOperationTargetReplaced
	}
	return nil
}

func (prober *Prober) ReleaseAT(equipmentID string) (string, error) {
	return prober.rawReleaseAT(equipmentID)
}

// AcquireRawUSB hands one exact, idle and persistently quarantined modem from
// the adapted Windows owner to sing-usbip. The caller already holds the paid
// operation coordinator; this method adds a fresh OS/card/data/call proof and
// releases the child AT handle before the whole USB parent is captured.
func (prober *Prober) AcquireRawUSB(ctx context.Context, target agentrawusb.SourceTarget) (agentrawusb.SourceClaim, error) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	if prober.guard == nil {
		return agentrawusb.SourceClaim{}, errors.New("persistent cellular data guard is unavailable")
	}
	if prober.data[target.EquipmentID] != nil {
		return agentrawusb.SourceClaim{}, errors.New("cellular data borrowing is active")
	}
	if prober.rawRecovery == nil || target.SourceAgentID != prober.sourceAgentID {
		return agentrawusb.SourceClaim{}, errors.New("raw USB handoff recovery is unavailable")
	}
	return prober.rawManagerLocked().Acquire(ctx, target)
}

// ReleaseRawUSB removes only the matching source claim. Closing sing-usbip's
// exporter has already returned the physical parent to Windows; the next
// regular probe re-discovers and re-proves its adapted AT owner.
func (prober *Prober) ReleaseRawUSB(target agentrawusb.SourceTarget, releaseCapture bool) error {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	return prober.rawManagerLocked().Release(target, releaseCapture)
}

func (prober *Prober) RecordRawUSBDevice(target agentrawusb.SourceTarget, device rawusb.Device) error {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	return prober.rawManagerLocked().RecordDevice(target, device)
}

func (prober *Prober) PreserveRawUSB(target agentrawusb.SourceTarget, exporter agentrawusb.Exporter) error {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	return prober.rawManagerLocked().Preserve(target, exporter)
}

func (prober *Prober) TakeRawUSB(target agentrawusb.SourceTarget) (agentrawusb.Exporter, bool, error) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	return prober.rawManagerLocked().Take(target)
}

func (prober *Prober) RecoveryRawUSB() []agentlink.RawUSBRecoveryFact {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	return prober.rawManagerLocked().RecoveryFacts()
}
