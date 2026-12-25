//go:build linux

package linuxmodem

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentdata"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linuxdataguard"
	"golang.org/x/sys/unix"
)

type dataClaim struct {
	dhcp                                                      *dhcpClaim
	commandSnapshot                                           modemSnapshot
	commandEpoch                                              string
	target                                                    agentdata.Target
	profiles                                                  []agentpolicy.ProfileView
	uid                                                       string
	bearer                                                    dataBearer
	route                                                     linuxdataguard.DataRoute
	dns                                                       []netip.Addr
	profile                                                   string
	observedData                                              agentmodem.DataState
	cleanup                                                   bool
	failures                                                  uint32
	retryAt                                                   time.Time
	permitClosed, routeCleaned, bearerDisconnected, inhibited bool
}

func (prober *Prober) PrepareData(ctx context.Context, target agentdata.Target, profile agentdata.Profile) (string, error) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	if prober.guard == nil || prober.data == nil {
		return "", errors.New("persistent Linux cellular data guard is unavailable")
	}
	if current := prober.data[target.EquipmentID]; current != nil {
		inventory, err := prober.manager.Inventory(ctx)
		if err != nil {
			return "", err
		}
		prober.observeDataClaims(inventory)
		if current.target == target && !current.cleanup && current.dhcp.valid() && current.observedData == agentmodem.DataConnected {
			return current.profile, nil
		}
		return "", errors.New("another cellular data session owns this modem")
	}
	facts, err := prober.probeLocked(ctx, true)
	if err != nil {
		return "", err
	}
	var selected *agentmodem.Fact
	for index := range facts {
		fact := &facts[index]
		if fact.AttachmentID == target.AttachmentID && fact.EquipmentID == target.EquipmentID && fact.SIM.ICCID == target.CardID &&
			(target.SIMSessionGeneration == "" || fact.SIM.SessionGeneration == target.SIMSessionGeneration) {
			if selected != nil {
				return "", agentmodem.ErrOperationTargetReplaced
			}
			selected = fact
		}
	}
	if selected == nil || selected.Condition != agentmodem.DeviceReady || selected.SIM.State != agentmodem.SIMReady ||
		selected.AT.State != agentmodem.ATControlReady || !selected.Capabilities.CellularData ||
		selected.Network.Guard.State != agentmodem.DataGuardProtected || selected.Network.Data != agentmodem.DataDisconnected {
		return "", agentmodem.ErrOperationUnavailable
	}
	if selected.Network.Registration == agentmodem.RegistrationRoaming && !profile.AllowRoaming {
		return "", errors.New("data roaming is disabled by modem policy")
	}
	var owned *ownedDevice
	for _, candidate := range prober.devices {
		if candidate.usb.AttachmentID == target.AttachmentID && candidate.snapshot.EquipmentID == target.EquipmentID {
			if owned != nil {
				return "", agentmodem.ErrOperationTargetReplaced
			}
			owned = candidate
		}
	}
	if owned == nil {
		return "", agentmodem.ErrOperationTargetReplaced
	}
	status, err := prober.at.SIMPINStatusFresh(ctx, target.EquipmentID)
	if err != nil || status.CardID != target.CardID {
		return "", agentmodem.ErrOperationTargetReplaced
	}
	if selected.AT.CallSignalling {
		call, err := prober.at.CallStatus(ctx, target.EquipmentID)
		if err != nil || !call.Authoritative || call.State != "idle" {
			return "", errors.New("modem call state is not authoritatively idle")
		}
	}
	// Read candidates while we still own AT; an active bearer must not be
	// interrupted merely to render its profile selector.
	profilePayload, _ := prober.at.Exchange(ctx, target.EquipmentID, "AT+CGDCONT?", 3*time.Second)
	profiles := agentpolicy.ParsePDPContexts(profilePayload)
	profiles = append(profiles, agentpolicy.ProviderAPNCandidates(selected.SIM.IMSI)...)
	permit, err := prober.guard.OpenDataPermit(ctx, target.EquipmentID+"\x00"+target.CardID)
	if err != nil {
		return "", err
	}
	claim := &dataClaim{target: target, profiles: profiles, uid: owned.snapshot.UID, route: linuxdataguard.DataRoute{Permit: permit}}
	prober.data[target.EquipmentID] = claim
	rollback := func(cause error) (string, error) {
		claim.cleanup = true
		cleanupErr := prober.cleanupDataClaim(claim)
		return "", errors.Join(cause, cleanupErr)
	}
	prober.at.Reconcile(ctx, prober.targetsExcept(map[string]struct{}{target.EquipmentID: {}}))
	if err := prober.manager.Inhibit(ctx, claim.uid, false); err != nil {
		return rollback(err)
	}
	snapshot, err := prober.awaitDataModem(ctx, claim.uid, target)
	if err != nil {
		return rollback(err)
	}
	claim.commandSnapshot = snapshot
	if source, ok := prober.manager.(interface {
		SIMEpoch(dbus.ObjectPath, dbus.ObjectPath) (string, bool)
	}); ok {
		var available bool
		claim.commandEpoch, available = source.SIMEpoch(snapshot.ObjectPath, snapshot.SIMPath)
		if !available {
			return rollback(errors.New("ModemManager data SIM event fence unavailable"))
		}
	}
	claim.bearer, err = prober.manager.Connect(ctx, snapshot.ObjectPath, profile)
	if err != nil {
		return rollback(err)
	}
	claim.observedData = agentmodem.DataConnected
	if claim.bearer.Method == 3 {
		if err := prober.guard.CloseDataPermit(ctx, claim.route.Permit); err != nil {
			return rollback(err)
		}
		claim.permitClosed = true
		permit, err = prober.guard.OpenDataPermit(ctx, target.EquipmentID+"\x00"+target.CardID+"\x00"+rand.Text())
		if err != nil {
			return rollback(err)
		}
		claim.route.Permit, claim.permitClosed = permit, false
		if err := prober.prepareDHCP(ctx, claim, owned); err != nil {
			return rollback(err)
		}
	} else {
		address, err := netip.ParsePrefix(claim.bearer.Address + "/" + strconv.FormatUint(uint64(claim.bearer.Prefix), 10))
		if err != nil || !address.Addr().Is4() {
			return rollback(errors.New("ModemManager returned an invalid static IPv4 address"))
		}
		var gateway netip.Addr
		if strings.TrimSpace(claim.bearer.Gateway) != "" {
			gateway, err = netip.ParseAddr(claim.bearer.Gateway)
			if err != nil || !gateway.Is4() {
				return rollback(errors.New("ModemManager returned an invalid IPv4 gateway"))
			}
		}
		claim.route, err = prober.guard.ConfigureDataRoute(ctx, permit, claim.bearer.Interface, address, gateway)
		if err != nil {
			return rollback(err)
		}
	}
	for _, value := range claim.bearer.DNS {
		if address, parseErr := netip.ParseAddr(value); parseErr == nil && address.Is4() {
			claim.dns = append(claim.dns, address)
		}
	}
	claim.profile = strings.TrimSpace(profile.Name)
	if claim.profile == "" {
		claim.profile = strings.TrimSpace(profile.APN)
	}
	if claim.profile == "" {
		claim.profile = "automatic"
	}
	prober.data[target.EquipmentID] = claim
	return claim.profile, nil
}

func (prober *Prober) awaitDataModem(ctx context.Context, uid string, target agentdata.Target) (modemSnapshot, error) {
	deadline := time.Now().Add(20 * time.Second)
	for {
		inventory, err := prober.manager.Inventory(ctx)
		if err == nil {
			matches := make([]modemSnapshot, 0, 1)
			for _, snapshot := range inventory {
				if snapshot.UID == uid && snapshot.EquipmentID == target.EquipmentID && snapshot.ICCID == target.CardID &&
					snapshot.SIMState == agentmodem.SIMReady {
					matches = append(matches, snapshot)
				}
			}
			if len(matches) == 1 {
				return matches[0], nil
			}
			if len(matches) > 1 {
				return modemSnapshot{}, errors.New("ModemManager data target is ambiguous")
			}
		}
		if !time.Now().Before(deadline) {
			return modemSnapshot{}, errors.New("exact ModemManager data target did not reappear")
		}
		select {
		case <-ctx.Done():
			return modemSnapshot{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (prober *Prober) DialData(ctx context.Context, target agentdata.Target, network, address string) (net.Conn, error) {
	prober.mu.Lock()
	inventory, err := prober.manager.Inventory(ctx)
	if err != nil {
		prober.mu.Unlock()
		return nil, err
	}
	prober.observeDataClaims(inventory)
	claim := prober.data[target.EquipmentID]
	if claim == nil || claim.target != target {
		prober.mu.Unlock()
		return nil, agentmodem.ErrOperationTargetReplaced
	}
	if claim.cleanup || !claim.dhcp.valid() || claim.observedData != agentmodem.DataConnected {
		prober.mu.Unlock()
		return nil, agentmodem.ErrOperationUnavailable
	}
	copy := *claim
	copy.dns = append([]netip.Addr(nil), claim.dns...)
	prober.mu.Unlock()
	if network != "tcp" && network != "udp" {
		return nil, errors.New("unsupported cellular data socket network")
	}
	control := markedSocketControl(copy.bearer.Interface, copy.route.Permit.Mark)
	if copy.dhcp != nil {
		control = dhcpSocketControl(copy.dhcp.iface.Index, copy.route.Permit.Mark)
	}
	dialer := &net.Dialer{Control: control}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if copy.dhcp != nil {
			if !copy.dhcp.valid() {
				return nil, agentmodem.ErrOperationUnavailable
			}
			if err := copy.dhcp.check(ctx); err != nil {
				copy.dhcp.invalidate(err)
				return nil, err
			}
		}
		connection, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if copy.dhcp != nil {
			if err := copy.dhcp.check(ctx); err != nil {
				connection.Close()
				copy.dhcp.invalidate(err)
				return nil, err
			}
			return copy.dhcp.track(connection)
		}
		return connection, nil
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	targets := []string{address}
	if net.ParseIP(host) == nil {
		if len(copy.dns) == 0 {
			return nil, errors.New("cellular bearer returned no DNS server for a domain destination")
		}
		dnsAddress := net.JoinHostPort(copy.dns[0].String(), "53")
		resolver := &net.Resolver{PreferGo: true, Dial: func(resolveContext context.Context, resolveNetwork, _ string) (net.Conn, error) {
			if resolveNetwork != "udp" && resolveNetwork != "tcp" {
				return nil, errors.New("unsupported cellular DNS network")
			}
			return dial(resolveContext, resolveNetwork, dnsAddress)
		}}
		addresses, resolveErr := resolver.LookupNetIP(ctx, "ip4", host)
		if resolveErr != nil || len(addresses) == 0 {
			return nil, errors.Join(errors.New("cellular DNS returned no IPv4 destination"), resolveErr)
		}
		targets = targets[:0]
		for _, resolved := range addresses {
			targets = append(targets, net.JoinHostPort(resolved.String(), port))
		}
	}
	var failures []error
	for _, destination := range targets {
		connection, dialErr := dial(ctx, network, destination)
		if dialErr == nil {
			return connection, nil
		}
		failures = append(failures, dialErr)
	}
	return nil, errors.Join(failures...)
}

func markedSocketControl(interfaceName string, mark uint32) func(string, string, syscall.RawConn) error {
	return func(_, _ string, raw syscall.RawConn) error {
		var socketErr error
		if err := raw.Control(func(fd uintptr) {
			if err := unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, interfaceName); err != nil {
				socketErr = err
				return
			}
			socketErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(mark))
		}); err != nil {
			return err
		}
		return socketErr
	}
}

func (prober *Prober) StopData(_ context.Context, target agentdata.Target) error {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	return prober.stopDataLocked(target)
}

func (prober *Prober) stopDataLocked(target agentdata.Target) error {
	claim := prober.data[target.EquipmentID]
	if claim == nil {
		return nil
	}
	if target.AttachmentID != "" && claim.target != target {
		return agentmodem.ErrOperationTargetReplaced
	}
	if claim.dhcp != nil {
		claim.dhcp.stop()
	}
	if !claim.cleanup {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err := prober.verifyDataClaimVoiceIdle(ctx, claim, false, false, "modem call state does not permit data ownership recovery")
		cancel()
		if err != nil {
			return err
		}
	}
	claim.cleanup = true
	return prober.cleanupDataClaim(claim)
}

func bearerPresentOnSnapshot(snapshot modemSnapshot, bearer dbus.ObjectPath) bool {
	if bearer == "" {
		return false
	}
	if slices.Contains(snapshot.Bearers, bearer) {
		return true
	}
	_, exists := snapshot.BearerStates[bearer]
	return exists
}

func hasAdditionalBearer(snapshot modemSnapshot, owned dbus.ObjectPath) bool {
	for _, bearer := range snapshot.Bearers {
		if bearer == "" || bearer == owned {
			continue
		}
		if snapshot.BearerStates == nil {
			return true
		}
		if connected, known := snapshot.BearerStates[bearer]; !known || connected {
			return true
		}
	}
	for bearer, connected := range snapshot.BearerStates {
		if bearer != "" && bearer != owned && connected {
			return true
		}
	}
	return false
}

func snapshotHasConnectedBearer(snapshot modemSnapshot) bool {
	if snapshot.Connected {
		return true
	}
	for _, connected := range snapshot.BearerStates {
		if connected {
			return true
		}
	}
	return false
}

func findExactClaimSnapshot(inventory []modemSnapshot, claim *dataClaim) (modemSnapshot, bool) {
	var selected modemSnapshot
	matches := 0
	for _, snapshot := range inventory {
		if claim.uid != "" && snapshot.UID == claim.uid && snapshot.EquipmentID == claim.target.EquipmentID &&
			snapshot.ICCID == claim.target.CardID && snapshot.SIMState == agentmodem.SIMReady && snapshot.ObjectPath != "" {
			selected = snapshot
			matches++
		}
	}
	if matches != 1 {
		return modemSnapshot{}, false
	}
	return selected, true
}

func (prober *Prober) verifyDataClaimVoiceIdle(ctx context.Context, claim *dataClaim, requireObserver, mutate bool, busyMessage string) (modemSnapshot, bool, error) {
	observer, ok := prober.manager.(interface {
		VoiceIdle(context.Context, dbus.ObjectPath) (bool, error)
	})
	if !ok {
		if requireObserver {
			return modemSnapshot{}, false, errors.New("data recovery requires authoritative call state")
		}
		return modemSnapshot{}, false, nil
	}
	inventory, err := prober.manager.Inventory(ctx)
	if err != nil {
		return modemSnapshot{}, false, errors.Join(errors.New(busyMessage), err)
	}
	selected, exact := findExactClaimSnapshot(inventory, claim)
	if !exact {
		return modemSnapshot{}, false, errors.New("data recovery requires an exact current modem")
	}
	replaced := claim.commandSnapshot.ObjectPath != "" && claim.commandSnapshot.ObjectPath != selected.ObjectPath
	if replaced {
		for _, snapshot := range inventory {
			if snapshot.ObjectPath == claim.commandSnapshot.ObjectPath {
				return modemSnapshot{}, false, errors.New("original ModemManager object still present alongside replacement")
			}
		}
	}
	idle, err := observer.VoiceIdle(ctx, selected.ObjectPath)
	if err != nil || !idle {
		return modemSnapshot{}, false, errors.Join(errors.New(busyMessage), err)
	}
	if !mutate {
		return selected, replaced, nil
	}
	if hasAdditionalBearer(selected, claim.bearer.ObjectPath) {
		return modemSnapshot{}, false, errors.New("modem has an additional active or unowned cellular bearer")
	}
	if replaced {
		if !claim.bearerDisconnected && !bearerPresentOnSnapshot(selected, claim.bearer.ObjectPath) {
			if snapshotHasConnectedBearer(selected) {
				return modemSnapshot{}, false, errors.New("replacement modem reports an active bearer")
			}
			claim.bearerDisconnected = true
		}
		claim.commandSnapshot = selected
		if source, ok := prober.manager.(interface {
			SIMEpoch(dbus.ObjectPath, dbus.ObjectPath) (string, bool)
		}); ok {
			if epoch, available := source.SIMEpoch(selected.ObjectPath, selected.SIMPath); available {
				claim.commandEpoch = epoch
			} else {
				claim.commandEpoch = ""
			}
		}
		if current := prober.devices[claim.uid]; current != nil && current.snapshot.EquipmentID == claim.target.EquipmentID {
			current.snapshot = selected
		}
	} else {
		claim.commandSnapshot = selected
	}
	return selected, replaced, nil
}

func (prober *Prober) cleanupDataClaim(claim *dataClaim) error {
	if claim.dhcp != nil {
		claim.dhcp.stop()
	}
	cleanupContext, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var failures []error
	defer func() {
		if prober.data[claim.target.EquipmentID] == claim {
			claim.failures++
			claim.retryAt = time.Now().Add(time.Second << min(claim.failures-1, 6))
		}
	}()
	if !claim.permitClosed {
		if err := prober.guard.CloseDataPermit(cleanupContext, claim.route.Permit); err != nil {
			failures = append(failures, err)
		} else {
			claim.permitClosed = true
		}
	}
	if claim.permitClosed && !claim.routeCleaned {
		if err := prober.guard.CleanupDataRoute(&claim.route); err != nil {
			failures = append(failures, err)
		} else {
			claim.routeCleaned = true
		}
	}
	// Data is already stopped. Static and DHCP claims both require authoritative
	// voice idle and exact SIM/equipment identity before destructive ownership recovery.
	if !claim.bearerDisconnected || !claim.inhibited {
		if _, _, err := prober.verifyDataClaimVoiceIdle(cleanupContext, claim, true, true, "data recovery is waiting for idle call state"); err != nil {
			return errors.Join(append(failures, err)...)
		}
	}
	if !claim.bearerDisconnected {
		if err := prober.manager.Disconnect(cleanupContext, claim.bearer.ObjectPath); err != nil {
			failures = append(failures, err)
		} else {
			claim.bearerDisconnected = true
		}
	}
	if !claim.inhibited {
		inventory, err := prober.manager.Inventory(cleanupContext)
		if err != nil {
			failures = append(failures, err)
		} else if postSnap, exact := findExactClaimSnapshot(inventory, claim); !exact || postSnap.ObjectPath != claim.commandSnapshot.ObjectPath {
			failures = append(failures, errors.New("exact current modem disappeared before inhibit"))
		} else if snapshotHasConnectedBearer(postSnap) || hasAdditionalBearer(postSnap, claim.bearer.ObjectPath) {
			if snapshotHasConnectedBearer(postSnap) {
				claim.bearerDisconnected = false
			}
			failures = append(failures, errors.New("cellular bearer remains active before inhibit"))
		} else if err := prober.manager.Inhibit(cleanupContext, claim.uid, true); err != nil {
			failures = append(failures, err)
		} else {
			claim.inhibited = true
		}
	}
	if len(failures) == 0 && claim.permitClosed && claim.routeCleaned && claim.bearerDisconnected && claim.inhibited {
		at := prober.at.Reconcile(cleanupContext, prober.targetsExcept(nil))[claim.target.AttachmentID]
		if at.State == string(agentmodem.ATControlReady) {
			delete(prober.data, claim.target.EquipmentID)
			return nil
		}
		failures = append(failures, errors.New("exclusive AT owner has not recovered after data cleanup"))
	}
	return errors.Join(failures...)
}

// PendingDataCleanup is observed by the policy reconciler, which takes the
// data/call lifecycle gates before StopData. This also recovers partial Prepare
// rollbacks with no connection-manager entry, without doing cleanup in Probe.
func (prober *Prober) PendingDataCleanup() []agentdata.Target {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	now := time.Now()
	var targets []agentdata.Target
	for _, claim := range prober.data {
		if claim.cleanup && !now.Before(claim.retryAt) {
			targets = append(targets, claim.target)
		}
	}
	return targets
}

func (prober *Prober) dataFact(current *ownedDevice, claim *dataClaim) agentmodem.Fact {
	fact := cloneFact(current.lastFact)
	continuity, continuityErr := prober.simContinuity(current)
	if claim.commandEpoch != "" {
		if source, ok := prober.manager.(interface {
			SIMEpoch(dbus.ObjectPath, dbus.ObjectPath) (string, bool)
		}); ok {
			epoch, available := source.SIMEpoch(claim.commandSnapshot.ObjectPath, claim.commandSnapshot.SIMPath)
			if !available || epoch != claim.commandEpoch {
				continuityErr = errors.New("SIM event changed during the active ModemManager bearer")
			}
		}
	}
	if fact.EquipmentID == "" {
		fact = agentmodem.Fact{AttachmentID: current.usb.AttachmentID, EquipmentID: current.snapshot.EquipmentID,
			ContinuityEpoch: continuity,
			Manufacturer:    current.snapshot.Manufacturer, Model: current.snapshot.Model, Firmware: current.snapshot.Firmware,
			SIM: agentmodem.SIMFact{State: agentmodem.SIMReady, ICCID: claim.target.CardID}}
	}
	fact.Condition = agentmodem.DeviceReady
	if continuityErr != nil {
		fact.ContinuityEpoch = ""
		fact.SIM = agentmodem.SIMFact{State: agentmodem.SIMUnknown}
		fact.Condition = agentmodem.DeviceDegraded
		fact.LastContinuityIssue = "sim_event_source_failed"
		fact.Detail = bounded(continuityErr.Error(), 1024)
	} else if fact.ContinuityEpoch != "" && fact.ContinuityEpoch != continuity {
		fact.ContinuityEpoch = continuity
		fact.SIM = agentmodem.SIMFact{State: agentmodem.SIMUnknown}
		fact.Condition = agentmodem.DeviceDegraded
		fact.LastContinuityIssue = "sim_insertion_changed"
		fact.Detail = "SIM insertion changed while protected cellular data was active"
	}
	fact.Capabilities.CellularData = true
	fact.AT = agentmodem.ATControlFact{State: agentmodem.ATControlUnavailable, Detail: "ModemManager command channel has not been confirmed"}
	if !claim.inhibited && claim.commandSnapshot.ObjectPath != "" {
		if at, ok := prober.atSnapshot[current.usb.AttachmentID]; ok {
			fact.AT.Detail = at.Detail
			if at.State == "ready" {
				fact.AT = agentmodem.ATControlFact{
					State: agentmodem.ATControlReady, Port: at.Port, Detail: at.Detail,
					CallSignalling: at.CallSignalling, SMS: at.SMS,
					SIMAPDU: at.SIMAPDU, SIMAPDUOnDemand: at.SIMAPDUOnDemand,
				}
			}
		}
	}
	fact.Network.Data = claim.observedData
	if fact.Network.Data == "" {
		fact.Network.Data = agentmodem.DataUnknown
	}
	if !claim.dhcp.valid() {
		fact.Condition = agentmodem.DeviceDegraded
		fact.Capabilities.CellularData = false
		fact.Detail = "DHCP lease invalid; data stopped, original owner recovery pending"
		claim.dhcp.mu.Lock()
		if claim.dhcp.err != nil {
			fact.Detail = bounded(fact.Detail+": "+claim.dhcp.err.Error(), 1024)
		}
		claim.dhcp.mu.Unlock()
	}
	fact.Network.Profile = claim.profile
	fact.Network.Guard = agentmodem.DataGuardFact{State: agentmodem.DataGuardProtected}
	fact.Network.Interface, fact.Network.Address, fact.Network.APN = "", "", ""
	fact.Network.CountersAvailable, fact.Network.RXBytes, fact.Network.TXBytes = false, 0, 0
	if !claim.cleanup && fact.Network.Data == agentmodem.DataConnected && claim.bearer.Interface != "" {
		fact.Network.Interface, fact.Network.Address, fact.Network.APN = claim.bearer.Interface, claim.bearer.Address, claim.bearer.APN
		fact.Network.RXBytes, fact.Network.TXBytes, fact.Network.CountersAvailable = readInterfaceCounters(prober.sysRoot, claim.bearer.Interface)
	}
	if claim.cleanup {
		fact.Condition = agentmodem.DeviceDegraded
		fact.Detail = "cellular data cleanup is pending"
		fact.Capabilities.CellularData = false
		fact.Network.Data = agentmodem.DataUnknown
		if claim.bearerDisconnected {
			fact.Network.Data = agentmodem.DataDisconnected
		}
	}
	return fact
}

var _ agentdata.Backend = (*Prober)(nil)

// Counters are interface totals, not a fabricated per-session traffic measure.
func readInterfaceCounters(root, name string) (uint64, uint64, bool) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return 0, 0, false
	}
	read := func(field string) (uint64, error) {
		value, err := os.ReadFile(filepath.Join(root, "class", "net", name, "statistics", field))
		if err != nil {
			return 0, err
		}
		return strconv.ParseUint(strings.TrimSpace(string(value)), 10, 64)
	}
	rx, rxErr := read("rx_bytes")
	tx, txErr := read("tx_bytes")
	if rxErr != nil || txErr != nil {
		return 0, 0, false
	}
	return rx, tx, true
}
