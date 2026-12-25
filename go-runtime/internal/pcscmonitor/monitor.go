// Package pcscmonitor adapts PC/SC reader changes to agentreader.Monitor.
// Reader names identify only a live attachment. Durable card identity is read
// by the session layer from EID/ICCID/profile data after a card is connected.
package pcscmonitor

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ebfe/scard"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
)

const (
	ReaderDiagnosticPCSCDriverMissing = "pcsc_driver_missing"
	pnpNotificationReader             = `\\?PnP?\Notification`
)

type pcscContext interface {
	ListReaders() ([]string, error)
	GetStatusChange([]scard.ReaderState, time.Duration) error
	Cancel() error
	Release() error
}

type Factory struct{}

func establishPCSC() (pcscContext, error) {
	pcsc, err := scard.EstablishContext()
	if err != nil || pcsc == nil {
		return nil, err
	}
	return pcsc, nil
}

func (Factory) Open(ctx context.Context) (agentreader.Monitor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pcsc, err := establishPCSC()
	if err != nil {
		if !allowIdleNoReaders(err) {
			return nil, fmt.Errorf("establish PC/SC context: %w", err)
		}
		pcsc = nil
	}
	monitorID, err := randomID()
	if err != nil {
		if pcsc != nil {
			_ = pcsc.Release()
		}
		return nil, err
	}
	return newMonitorWithHooks(pcsc, monitorID, establishPCSC, allowIdleNoReaders), nil
}

type cardState struct {
	present      bool
	atrDigest    [sha256.Size]byte
	eventCounter uint16
	generation   string
}

type Monitor struct {
	pcscMu         sync.Mutex
	pcsc           pcscContext
	closed         bool
	pnpUnsupported bool
	diagnostic     string
	open           func() (pcscContext, error)
	allowIdle      func(error) bool
	hasUSBCCID     func() bool
	id             string

	states         map[string]scard.StateFlag
	cards          map[string]cardState
	usbMeta        map[string]readerUSBMeta
	probeUSB       func(pcscContext, string) readerUSBMeta
	nextGeneration uint64
	closeOnce      sync.Once
	closeErr       error
}

func newMonitor(pcsc pcscContext, id string) *Monitor {
	return newMonitorWithHooks(pcsc, id, nil, nil)
}

func newMonitorWithHooks(pcsc pcscContext, id string, open func() (pcscContext, error), allowIdle func(error) bool) *Monitor {
	return &Monitor{
		pcsc: pcsc, open: open, allowIdle: allowIdle, hasUSBCCID: defaultHasUSBCCID, id: id,
		states:   make(map[string]scard.StateFlag),
		cards:    make(map[string]cardState),
		usbMeta:  make(map[string]readerUSBMeta),
		probeUSB: defaultProbeReaderUSB,
	}
}

func (monitor *Monitor) Diagnostic() string {
	monitor.pcscMu.Lock()
	defer monitor.pcscMu.Unlock()
	return monitor.diagnostic
}

func (monitor *Monitor) setDiagnostic(value string) {
	monitor.pcscMu.Lock()
	monitor.diagnostic = value
	monitor.pcscMu.Unlock()
}

func (monitor *Monitor) updateEmptyReaderDiagnostic() {
	if monitor.hasUSBCCID != nil && monitor.hasUSBCCID() {
		monitor.setDiagnostic(ReaderDiagnosticPCSCDriverMissing)
		return
	}
	monitor.setDiagnostic("")
}

func (monitor *Monitor) isPnPUnsupported() bool {
	monitor.pcscMu.Lock()
	defer monitor.pcscMu.Unlock()
	return monitor.pnpUnsupported
}

func (monitor *Monitor) markPnPUnsupported() {
	monitor.pcscMu.Lock()
	monitor.pnpUnsupported = true
	monitor.pcscMu.Unlock()
}

func (monitor *Monitor) currentPCSC() pcscContext {
	monitor.pcscMu.Lock()
	defer monitor.pcscMu.Unlock()
	return monitor.pcsc
}

func (monitor *Monitor) dropIdlePCSC(target pcscContext) {
	monitor.pcscMu.Lock()
	same := monitor.pcsc == target
	if same {
		monitor.pcsc = nil
	}
	monitor.pcscMu.Unlock()
	if same && target != nil {
		_ = target.Release()
	}
}

func (monitor *Monitor) Scan(ctx context.Context) ([]agentreader.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		readers, err := monitor.scanOnce()
		if err == nil {
			return readers, nil
		}
		if !errors.Is(err, scard.ErrUnknownReader) && !errors.Is(err, scard.ErrReaderUnavailable) {
			return nil, err
		}
	}
	return nil, errors.New("PC/SC readers changed during two consecutive snapshots")
}

func (monitor *Monitor) scanOnce() ([]agentreader.Reader, error) {
	pcsc := monitor.currentPCSC()
	if pcsc == nil {
		if monitor.open == nil {
			return nil, errors.New("PC/SC context unavailable")
		}
		opened, err := monitor.open()
		if err != nil {
			if monitor.allowIdle != nil && monitor.allowIdle(err) {
				monitor.states = make(map[string]scard.StateFlag)
				monitor.cards = make(map[string]cardState)
				monitor.usbMeta = make(map[string]readerUSBMeta)
				monitor.setDiagnostic("")
				return []agentreader.Reader{}, nil
			}
			monitor.setDiagnostic("")
			return nil, fmt.Errorf("establish PC/SC context: %w", err)
		}
		monitor.pcscMu.Lock()
		if monitor.closed {
			monitor.pcscMu.Unlock()
			_ = opened.Release()
			return nil, errors.New("PC/SC monitor closed")
		}
		monitor.pcsc = opened
		pcsc = opened
		monitor.pcscMu.Unlock()
	}
	names, err := pcsc.ListReaders()
	if errors.Is(err, scard.ErrNoReadersAvailable) {
		monitor.states = make(map[string]scard.StateFlag)
		monitor.cards = make(map[string]cardState)
		monitor.usbMeta = make(map[string]readerUSBMeta)
		monitor.updateEmptyReaderDiagnostic()
		return []agentreader.Reader{}, nil
	}
	if err != nil {
		if monitor.allowIdle != nil && monitor.allowIdle(err) {
			monitor.dropIdlePCSC(pcsc)
			monitor.states = make(map[string]scard.StateFlag)
			monitor.cards = make(map[string]cardState)
			monitor.usbMeta = make(map[string]readerUSBMeta)
			monitor.setDiagnostic("")
			return []agentreader.Reader{}, nil
		}
		monitor.setDiagnostic("")
		return nil, fmt.Errorf("list PC/SC readers: %w", err)
	}
	names = filterVirtualPCDReaders(names)
	if len(names) == 0 {
		monitor.states = make(map[string]scard.StateFlag)
		monitor.cards = make(map[string]cardState)
		monitor.usbMeta = make(map[string]readerUSBMeta)
		monitor.updateEmptyReaderDiagnostic()
		return []agentreader.Reader{}, nil
	}
	if err := validateNames(names); err != nil {
		return nil, err
	}
	states := make([]scard.ReaderState, len(names))
	for index, name := range names {
		states[index] = scard.ReaderState{Reader: name, CurrentState: scard.StateUnaware}
	}
	if len(states) > 0 {
		if err := pcsc.GetStatusChange(states, 0); err != nil {
			return nil, fmt.Errorf("snapshot PC/SC readers: %w", err)
		}
	}
	monitor.setDiagnostic("")
	return monitor.update(states), nil
}

func (monitor *Monitor) Wait(ctx context.Context, _ []agentreader.Reader, maximum time.Duration) error {
	if maximum <= 0 {
		return errors.New("PC/SC wait maximum must be positive")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(monitor.states) == 0 {
		pcsc := monitor.currentPCSC()
		if pcsc == nil || monitor.isPnPUnsupported() {
			return waitTimer(ctx, maximum)
		}
		states := []scard.ReaderState{{Reader: pnpNotificationReader, CurrentState: scard.StateUnaware}}
		cancelDone := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			defer close(cancelDone)
			_ = pcsc.Cancel()
		})
		started := time.Now()
		err := pcsc.GetStatusChange(states, maximum)
		if !stopCancel() {
			<-cancelDone
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, scard.ErrTimeout) {
			return nil
		}
		if err == nil {
			if states[0].EventState&(scard.StateUnknown|scard.StateUnavailable|scard.StateIgnore) != 0 {
				monitor.markPnPUnsupported()
				if remaining := maximum - time.Since(started); remaining > 0 {
					return waitTimer(ctx, remaining)
				}
			}
			return nil
		}
		if isPnPFallbackError(err) {
			if !errors.Is(err, scard.ErrNoService) && !errors.Is(err, scard.ErrServiceStopped) {
				monitor.markPnPUnsupported()
			}
			if monitor.allowIdle != nil && monitor.allowIdle(err) {
				monitor.dropIdlePCSC(pcsc)
			}
			remaining := maximum - time.Since(started)
			if remaining <= 0 {
				return nil
			}
			return waitTimer(ctx, remaining)
		}
		return fmt.Errorf("wait for PC/SC reader change: %w", err)
	}
	pcsc := monitor.currentPCSC()
	if pcsc == nil {
		return errors.New("PC/SC context unavailable")
	}
	names := make([]string, 0, len(monitor.states))
	for name := range monitor.states {
		names = append(names, name)
	}
	sort.Strings(names)
	states := make([]scard.ReaderState, len(names))
	for index, name := range names {
		states[index] = scard.ReaderState{Reader: name, CurrentState: monitor.states[name]}
	}

	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = pcsc.Cancel()
	})
	err := pcsc.GetStatusChange(states, maximum)
	if !stopCancel() {
		<-cancelDone
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, scard.ErrTimeout) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wait for PC/SC change: %w", err)
	}
	for _, state := range states {
		monitor.states[state.Reader] = state.EventState
	}
	return nil
}

func (monitor *Monitor) Close() error {
	monitor.closeOnce.Do(func() {
		monitor.pcscMu.Lock()
		monitor.closed = true
		pcsc := monitor.pcsc
		monitor.pcsc = nil
		monitor.pcscMu.Unlock()
		if pcsc != nil {
			monitor.closeErr = errors.Join(pcsc.Cancel(), pcsc.Release())
		}
	})
	return monitor.closeErr
}

func (monitor *Monitor) update(states []scard.ReaderState) []agentreader.Reader {
	currentNames := make(map[string]struct{}, len(states))
	readers := make([]agentreader.Reader, 0, len(states))
	for _, state := range states {
		currentNames[state.Reader] = struct{}{}
		monitor.states[state.Reader] = state.EventState
		present := state.EventState&scard.StatePresent != 0 &&
			state.EventState&(scard.StateUnknown|scard.StateUnavailable|scard.StateEmpty) == 0
		counter := uint16(uint32(state.EventState) >> 16)
		digest := sha256.Sum256(state.Atr)
		previous := monitor.cards[state.Reader]
		changedWhilePresent := previous.present && present &&
			(previous.atrDigest != digest || (counter != 0 && previous.eventCounter != 0 && counter != previous.eventCounter))
		generation := previous.generation
		if present && (!previous.present || changedWhilePresent) {
			monitor.nextGeneration++
			generation = fmt.Sprintf("%s:%d", monitor.id, monitor.nextGeneration)
		}
		if !present {
			generation = ""
		}
		monitor.cards[state.Reader] = cardState{
			present: present, atrDigest: digest, eventCounter: counter, generation: generation,
		}
		meta, ok := monitor.usbMeta[state.Reader]
		if !ok {
			if monitor.probeUSB != nil {
				meta = monitor.probeUSB(monitor.currentPCSC(), state.Reader)
			}
			monitor.usbMeta[state.Reader] = meta
		}
		readers = append(readers, agentreader.Reader{
			Name: state.Reader, USBPortPath: meta.PortPath,
			USBVendorProduct: meta.VendorProduct, USBSerial: meta.Serial,
			CardPresent: present, SessionGeneration: generation,
			ATR: append([]byte(nil), state.Atr...),
		})
	}
	for name := range monitor.states {
		if _, exists := currentNames[name]; !exists {
			delete(monitor.states, name)
			delete(monitor.cards, name)
			delete(monitor.usbMeta, name)
		}
	}
	return readers
}

func validateNames(names []string) error {
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" {
			return errors.New("PC/SC returned an empty reader name")
		}
		if _, duplicate := seen[name]; duplicate {
			return fmt.Errorf("PC/SC returned duplicate reader attachment %q", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func randomID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("create PC/SC monitor generation: %w", err)
	}
	return hex.EncodeToString(value), nil
}

func waitTimer(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isPnPFallbackError(err error) bool {
	return errors.Is(err, scard.ErrNoService) ||
		errors.Is(err, scard.ErrServiceStopped) ||
		errors.Is(err, scard.ErrUnsupportedFeature) ||
		errors.Is(err, scard.ErrUnknownReader) ||
		errors.Is(err, scard.ErrInvalidParameter) ||
		errors.Is(err, scard.ErrInvalidValue) ||
		errors.Is(err, scard.ErrReaderUnsupported)
}

func filterVirtualPCDReaders(names []string) []string {
	filtered := make([]string, 0, len(names))
	for _, name := range names {
		normalized := strings.ToLower(strings.TrimSpace(name))
		if normalized == "virtual pcd" || strings.HasPrefix(normalized, "virtual pcd ") {
			continue
		}
		filtered = append(filtered, name)
	}
	return filtered
}

func hasPhysicalUSBCCID(sysRoot string) bool {
	if sysRoot == "" {
		return false
	}
	usbRoot := filepath.Join(filepath.Clean(sysRoot), "bus", "usb", "devices")
	entries, err := os.ReadDir(usbRoot)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(usbRoot, entry.Name(), "bInterfaceClass"))
		if err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(string(raw)), "0b") {
			return true
		}
	}
	return false
}
