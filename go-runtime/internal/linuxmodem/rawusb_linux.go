//go:build linux

package linuxmodem

import (
	"context"
	"errors"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentat"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentrawusb"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linuxdataguard"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawusb"
)

func (prober *Prober) rawManagerLocked() *agentrawusb.SourceManager {
	if prober.rawSources == nil {
		prober.rawSources = agentrawusb.NewSourceManager(prober.sourceAgentID, prober.rawRecovery, prober)
	}
	return prober.rawSources
}

func (prober *Prober) VerifyAdaptedIdle(ctx context.Context, target agentrawusb.SourceTarget) error {
	facts, err := prober.probeLocked(ctx, true)
	if err != nil {
		return err
	}
	var selected *agentmodem.Fact
	for index := range facts {
		fact := &facts[index]
		if fact.AttachmentID != target.AttachmentID || fact.EquipmentID != target.EquipmentID || fact.SIM.ICCID != target.CardID {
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
	call, err := prober.at.CallStatus(ctx, target.EquipmentID)
	if err != nil {
		return err
	}
	if !call.Authoritative || call.State != "idle" {
		return errors.New("modem call state is not authoritatively idle")
	}
	status, err := prober.at.SIMPINStatusFresh(ctx, target.EquipmentID)
	if err != nil {
		return err
	}
	if status.CardID != target.CardID || status.State != agentat.SIMPINNotRequired {
		return agentmodem.ErrOperationTargetReplaced
	}
	return nil
}

func (prober *Prober) ReleaseAT(equipmentID string) (string, error) {
	return prober.at.ReleaseForRawUSB(equipmentID)
}

// AcquireRawUSB hands one exact, idle and persistently quarantined Linux
// modem from the adapted AT owner to sing-usbip. The ModemManager inhibition
// remains live while the USB parent is exported so no second local owner can
// race the handoff.
func (prober *Prober) AcquireRawUSB(ctx context.Context, target agentrawusb.SourceTarget) (agentrawusb.SourceClaim, error) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	if prober.guard == nil || prober.rawRecovery == nil || target.SourceAgentID != prober.sourceAgentID {
		return agentrawusb.SourceClaim{}, errors.New("persistent Linux raw USB ownership is unavailable")
	}
	return prober.rawManagerLocked().Acquire(ctx, target)
}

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

func (prober *Prober) StartImport(ctx context.Context, device rawusb.Device, start, detach func() error) (string, error) {
	if prober.guard == nil {
		return "", errors.New("persistent Linux raw USB import guard is unavailable")
	}
	return prober.guard.StartImport(ctx, linuxdataguard.DeviceIdentity{
		VendorID: device.VendorID, ProductID: device.ProductID, Serial: device.Serial,
	}, start, detach)
}

func (prober *Prober) StopImport(ctx context.Context, physicalID string, detach func() error) error {
	if prober.guard == nil {
		return errors.New("persistent Linux raw USB import guard is unavailable")
	}
	return prober.guard.StopImport(ctx, physicalID, detach)
}

var _ agentrawusb.ImportGuard = (*Prober)(nil)
