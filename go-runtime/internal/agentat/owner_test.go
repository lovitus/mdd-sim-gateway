package agentat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"
)

type fakePort struct {
	mu         sync.Mutex
	responses  map[string][]byte
	command    string
	commands   []string
	delivered  bool
	closed     int
	beforeRead func(string)
}

func (port *fakePort) Read(buffer []byte) (int, error) {
	port.mu.Lock()
	defer port.mu.Unlock()
	if port.beforeRead != nil {
		port.beforeRead(port.command)
	}
	if port.closed != 0 {
		return 0, io.ErrClosedPipe
	}
	if port.delivered {
		return 0, nil
	}
	value := port.responses[port.command]
	if value == nil {
		return 0, nil
	}
	port.delivered = true
	return copy(buffer, value), nil
}

func (port *fakePort) Write(value []byte) (int, error) {
	port.mu.Lock()
	defer port.mu.Unlock()
	if port.closed != 0 {
		return 0, io.ErrClosedPipe
	}
	port.command = string(value[:len(value)-1])
	port.commands = append(port.commands, port.command)
	port.delivered = false
	return len(value), nil
}

func (port *fakePort) Close() error {
	port.mu.Lock()
	defer port.mu.Unlock()
	port.closed++
	return nil
}

func (port *fakePort) Drain() error { return nil }

func (port *fakePort) ResetInputBuffer() error {
	port.mu.Lock()
	port.delivered = false
	port.mu.Unlock()
	return nil
}

func modemPort(equipmentID string) *fakePort {
	return &fakePort{responses: map[string][]byte{
		"AT":         []byte("AT\r\r\nOK\r\n"),
		"AT+CGSN":    []byte("AT+CGSN\r\r\n" + equipmentID + "\r\nOK\r\n"),
		"AT+CLCC":    []byte("\r\nOK\r\n"),
		"AT+CMGF=?":  []byte("\r\n+CMGF: (0,1)\r\nOK\r\n"),
		"AT+QPCMV=?": []byte("\r\n+QPCMV: (0,1),(0-2)\r\nOK\r\n"),
	}}
}

func modemSIMPort(equipmentID string) *fakePort {
	port := modemPort(equipmentID)
	port.responses["AT+CCHO=?"] = []byte("\r\nOK\r\n")
	port.responses["AT+CGLA=?"] = []byte("\r\nOK\r\n")
	port.responses["AT+CCHC=?"] = []byte("\r\nOK\r\n")
	port.responses[`AT+CCHO="A0000000871002"`] = []byte("\r\n+CCHO: 2\r\nOK\r\n")
	port.responses[`AT+CGLA=2,78,"008800812210000000000000000000000000000000001000000000000000000000000000000000"`] = []byte("\r\n+CGLA: 16,\"DB04010203049000\"\r\nOK\r\n")
	port.responses["AT+CCHC=2"] = []byte("\r\nOK\r\n")
	return port
}

type fakeBusyError struct{}

func (fakeBusyError) Error() string { return "busy" }
func (fakeBusyError) Busy() bool    { return true }

func TestDiscoverPrefersModemPortAndRetainsExclusiveOwner(t *testing.T) {
	const equipmentID = "862547055201716"
	opened := []string{}
	ports := map[string]*fakePort{"COM9": modemPort(equipmentID), "COM16": modemPort(equipmentID)}
	owner, err := Discover(context.Background(), equipmentID, []Candidate{
		{Name: "COM9", Product: "Quectel USB AT Port", USB: true},
		{Name: "COM16", Product: "Quectel USB Modem", USB: true},
		{Name: "COM8", Product: "Quectel NMEA Port", USB: true},
	}, func(candidate Candidate) (Port, error) {
		opened = append(opened, candidate.Name)
		return ports[candidate.Name], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if owner.Name() != "COM16" || len(opened) != 1 || opened[0] != "COM16" {
		t.Fatalf("owner=%s opened=%v", owner.Name(), opened)
	}
	if capabilities := owner.Capabilities(); !capabilities.CallSignalling || !capabilities.SMS || capabilities.SIMAPDU {
		t.Fatalf("capabilities=%+v", capabilities)
	}
	if ports["COM16"].closed != 0 {
		t.Fatal("matching port was not retained")
	}
	if err := owner.Close(); err != nil || ports["COM16"].closed != 1 {
		t.Fatalf("close err=%v count=%d", err, ports["COM16"].closed)
	}
}

func TestDiscoverClosesMismatchAndReportsBusy(t *testing.T) {
	mismatch := modemPort("111111111111111")
	_, err := Discover(context.Background(), "862547055201716", []Candidate{
		{Name: "COM4", Product: "USB Modem", USB: true},
		{Name: "COM5", Product: "USB AT Port", USB: true},
	}, func(candidate Candidate) (Port, error) {
		if candidate.Name == "COM5" {
			return nil, fakeBusyError{}
		}
		return mismatch, nil
	})
	var discovery DiscoveryError
	if !errors.As(err, &discovery) || !discovery.Busy || mismatch.closed != 1 {
		t.Fatalf("err=%v mismatch.closed=%d", err, mismatch.closed)
	}
}

func TestTypedSIMAKARequiresOptInAndClosesItsLogicalChannel(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemSIMPort(equipmentID)
	manager, err := NewManagerWithSIMAPDU(
		func() ([]Candidate, error) { return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil },
		func(Candidate) (Port, error) { return port, nil }, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if !snapshot["mbn-a"].SIMAPDU {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	result, err := manager.AuthenticateAKA(context.Background(), equipmentID, "usim", make([]byte, 16), make([]byte, 16))
	if err != nil || result.SW1 != 0x90 || result.SW2 != 0 || string(result.Body) != "\xdb\x04\x01\x02\x03\x04" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	last := port.commands[len(port.commands)-3:]
	want := []string{
		`AT+CCHO="A0000000871002"`,
		`AT+CGLA=2,78,"008800812210000000000000000000000000000000001000000000000000000000000000000000"`,
		"AT+CCHC=2",
	}
	for index := range want {
		if last[index] != want[index] {
			t.Fatalf("commands=%v", last)
		}
	}
}

func TestSIMAPDUCapabilityRemainsOffWithoutExplicitMode(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemSIMPort(equipmentID)
	manager, _ := NewManager(
		func() ([]Candidate, error) { return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil },
		func(Candidate) (Port, error) { return port, nil },
	)
	snapshot := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if snapshot["mbn-a"].SIMAPDU {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	for _, command := range port.commands {
		if command == "AT+CCHO=?" || command == "AT+CGLA=?" || command == "AT+CCHC=?" {
			t.Fatalf("disabled mode probed %s", command)
		}
	}
}

func TestDeferredSIMAPDUDoesNotProbeUntilExplicitPreparation(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemSIMPort(equipmentID)
	manager, err := NewManagerWithDeferredSIMAPDU(
		func() ([]Candidate, error) { return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil },
		func(Candidate) (Port, error) { return port, nil }, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if snapshot["mbn-a"].SIMAPDU || !snapshot["mbn-a"].SIMAPDUOnDemand {
		t.Fatalf("initial snapshot=%+v", snapshot)
	}
	for _, command := range port.commands {
		if command == "AT+CCHO=?" || command == "AT+CGLA=?" || command == "AT+CCHC=?" {
			t.Fatalf("deferred discovery probed %s", command)
		}
	}
	ready, err := manager.PrepareSIMAPDU(context.Background(), equipmentID)
	if err != nil || !ready {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
	last := port.commands[len(port.commands)-3:]
	want := []string{"AT+CCHO=?", "AT+CGLA=?", "AT+CCHC=?"}
	for index := range want {
		if last[index] != want[index] {
			t.Fatalf("commands=%v", last)
		}
	}
	snapshot = manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if !snapshot["mbn-a"].SIMAPDU || !snapshot["mbn-a"].SIMAPDUOnDemand {
		t.Fatalf("prepared snapshot=%+v", snapshot)
	}
}

func TestTypedSIMAKAClosesChannelAfterTransmitFailure(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemSIMPort(equipmentID)
	const authenticate = `AT+CGLA=2,78,"008800812210000000000000000000000000000000001000000000000000000000000000000000"`
	port.responses[authenticate] = []byte("\r\nERROR\r\n")
	manager, _ := NewManagerWithSIMAPDU(
		func() ([]Candidate, error) { return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil },
		func(Candidate) (Port, error) { return port, nil }, true,
	)
	manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if _, err := manager.AuthenticateAKA(context.Background(), equipmentID, "usim", make([]byte, 16), make([]byte, 16)); err == nil {
		t.Fatal("rejected AUTHENTICATE returned nil error")
	}
	if got := port.commands[len(port.commands)-1]; got != "AT+CCHC=2" {
		t.Fatalf("last command=%q", got)
	}
}

func TestManagerRetainsHealthyOwnerAndClosesRemovedTarget(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemPort(equipmentID)
	opens := 0
	manager, err := NewManager(
		func() ([]Candidate, error) { return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil },
		func(Candidate) (Port, error) { opens++; return port, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	first := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	second := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if first["mbn-a"].State != "ready" || second["mbn-a"].State != "ready" ||
		first["mbn-a"].OwnerGeneration == 0 || first["mbn-a"].OwnerGeneration != second["mbn-a"].OwnerGeneration ||
		opens != 1 || port.closed != 0 {
		t.Fatalf("first=%+v second=%+v opens=%d closed=%d", first, second, opens, port.closed)
	}
	manager.Reconcile(context.Background(), nil)
	if port.closed != 1 {
		t.Fatalf("removed target close count=%d", port.closed)
	}
}

func TestManagerRotatesGenerationWhenATOwnerIsReopened(t *testing.T) {
	const equipmentID = "862547055201716"
	manager, err := NewManager(
		func() ([]Candidate, error) {
			return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil
		},
		func(Candidate) (Port, error) { return modemPort(equipmentID), nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	first := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	manager.Reconcile(context.Background(), nil)
	second := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if first["mbn-a"].OwnerGeneration == 0 || second["mbn-a"].OwnerGeneration == 0 ||
		first["mbn-a"].OwnerGeneration == second["mbn-a"].OwnerGeneration {
		t.Fatalf("owner generations were not rotated: first=%+v second=%+v", first["mbn-a"], second["mbn-a"])
	}
}

func TestManagerReleasesExactATOwnerBeforeWholeUSBHandoff(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemPort(equipmentID)
	manager, err := NewManager(
		func() ([]Candidate, error) {
			return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true, PhysicalID: `USB\VID_2C7C&PID_0125\MODEM-A`}}, nil
		},
		func(Candidate) (Port, error) { return port, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	physical, err := manager.ReleaseForRawUSB(equipmentID)
	if err != nil || physical != `USB\VID_2C7C&PID_0125\MODEM-A` || port.closed != 1 {
		t.Fatalf("physical=%q closed=%d err=%v", physical, port.closed, err)
	}
	if _, err := manager.PhysicalID(equipmentID); err == nil {
		t.Fatal("released AT owner remained addressable")
	}
}

func TestFreshSIMPINStatusBypassesCardIdentityCache(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemPort(equipmentID)
	port.responses["AT+CPIN?"] = []byte("\r\n+CPIN: READY\r\nOK\r\n")
	port.responses["AT+QCCID"] = []byte("\r\n+QCCID: 89010000000000000001\r\nOK\r\n")
	manager, err := NewManager(
		func() ([]Candidate, error) { return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil },
		func(Candidate) (Port, error) { return port, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	first, err := manager.SIMPINStatus(context.Background(), equipmentID)
	if err != nil || first.CardID != "89010000000000000001" {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	port.responses["AT+QCCID"] = []byte("\r\n+QCCID: 89010000000000000002\r\nOK\r\n")
	cached, err := manager.SIMPINStatus(context.Background(), equipmentID)
	if err != nil || cached.CardID != first.CardID {
		t.Fatalf("cached=%+v err=%v", cached, err)
	}
	fresh, err := manager.SIMPINStatusFresh(context.Background(), equipmentID)
	if err != nil || fresh.CardID != "89010000000000000002" {
		t.Fatalf("fresh=%+v err=%v", fresh, err)
	}
}

func TestManagerDegradesEnumerationWithoutDroppingOwnedHandle(t *testing.T) {
	const equipmentID = "862547055201716"
	port := modemPort(equipmentID)
	fail := false
	manager, _ := NewManager(
		func() ([]Candidate, error) {
			if fail {
				return nil, errors.New("SetupAPI unavailable")
			}
			return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil
		},
		func(Candidate) (Port, error) { return port, nil },
	)
	manager.healthEvery = time.Hour
	manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	fail = true
	result := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if result["mbn-a"].State != "degraded" || result["mbn-a"].Detail == "" || port.closed != 0 {
		t.Fatalf("result=%+v closed=%d", result, port.closed)
	}
}

func TestManagerRejectsEveryDuplicateEquipmentAttachment(t *testing.T) {
	manager, _ := NewManager(
		func() ([]Candidate, error) { return nil, nil },
		func(Candidate) (Port, error) { t.Fatal("duplicate identity attempted discovery"); return nil, nil },
	)
	result := manager.Reconcile(context.Background(), []Target{
		{AttachmentID: "mbn-a", EquipmentID: "862547055201716"},
		{AttachmentID: "mbn-b", EquipmentID: "862547055201716"},
		{AttachmentID: "mbn-c", EquipmentID: "862547055201716"},
	})
	for _, attachmentID := range []string{"mbn-a", "mbn-b", "mbn-c"} {
		if result[attachmentID].State != "degraded" || result[attachmentID].Detail == "" {
			t.Fatalf("%s snapshot=%+v", attachmentID, result[attachmentID])
		}
	}
}

func TestExchangeRejectsCommandInjection(t *testing.T) {
	owner := &Owner{port: modemPort("862547055201716")}
	if _, err := owner.Exchange(context.Background(), "AT\rATD123;", time.Second); err == nil {
		t.Fatal("command injection was accepted")
	}
}

func TestDialAndAnswerExposeOnlyFixedValidatedCommands(t *testing.T) {
	port := modemPort("862547055201716")
	port.responses["ATD+15550100123;"] = []byte("\r\nOK\r\n")
	port.responses["ATA"] = []byte("\r\nOK\r\n")
	owner := &Owner{port: port}
	if result, err := owner.Dial(context.Background(), "+15550100123"); err != nil || result.State != "idle" {
		t.Fatalf("dial result=%+v err=%v", result, err)
	}
	if result, err := owner.Answer(context.Background()); err != nil || result.State != "idle" {
		t.Fatalf("answer result=%+v err=%v", result, err)
	}
	if _, err := owner.Dial(context.Background(), "123;ATH"); err == nil {
		t.Fatal("dial accepted command injection")
	}
}

func TestAuthenticateAKAFullEFDIRAIDAndLe00Fallback(t *testing.T) {
	const fullUSIM = "A0000000871002FF86FFFF89FFFFFFFF" // 16 bytes (>12 bytes)
	const efDirRecord1 = "61184F10" + fullUSIM + "50045553494D"
	port := &fakePort{responses: map[string][]byte{
		`AT+CCHO="A0000000871002"`:      []byte("\r\nERROR\r\n"),
		`AT+CSIM=16,"00A40004023F0000"`: []byte("\r\n+CSIM: 4,\"9000\"\r\nOK\r\n"),
		`AT+CSIM=16,"00A40004022F0000"`: []byte("\r\n+CSIM: 4,\"9000\"\r\nOK\r\n"),
		`AT+CSIM=10,"00B2010400"`:       []byte(fmt.Sprintf("\r\n+CSIM: %d,\"%s9000\"\r\nOK\r\n", len(efDirRecord1)+4, efDirRecord1)),
		`AT+CSIM=10,"00B2020400"`:       []byte("\r\n+CSIM: 4,\"6A83\"\r\nOK\r\n"),
		`AT+CCHO="` + fullUSIM + `"`:    []byte("\r\n+CCHO: 3\r\nOK\r\n"),
		// Reject omitted Le with 67 00, succeed when Le=00 is appended.
		`AT+CGLA=3,78,"008800812210000000000000000000000000000000001000000000000000000000000000000000"`:   []byte("\r\n+CGLA: 4,\"6700\"\r\nOK\r\n"),
		`AT+CGLA=3,80,"00880081221000000000000000000000000000000000100000000000000000000000000000000000"`: []byte("\r\n+CGLA: 16,\"DB04010203049000\"\r\nOK\r\n"),
		`AT+CCHC=3`: []byte("\r\nOK\r\n"),
	}}
	owner := &Owner{port: port, capabilities: Capabilities{SIMAPDU: true}}
	result, err := owner.AuthenticateAKA(context.Background(), "usim", make([]byte, 16), make([]byte, 16))
	if err != nil || result.SW1 != 0x90 || result.SW2 != 0x00 || string(result.Body) != "\xdb\x04\x01\x02\x03\x04" {
		t.Fatalf("full EF.DIR + Le=00 fallback failed: result=%+v err=%v commands=%v", result, err, port.commands)
	}
	if port.commands[len(port.commands)-1] != "AT+CCHC=3" {
		t.Fatalf("channel 3 was not closed: %v", port.commands)
	}
}

type failingDrainPort struct {
	*fakePort
	drainErr error
}

func (p *failingDrainPort) Drain() error { return p.drainErr }

func TestOwnerFailsClosedAndReopensAfterDrainOrTimeoutPoisoning(t *testing.T) {
	const equipmentID = "862547055201716"
	base := modemPort(equipmentID)
	port := &failingDrainPort{fakePort: base}
	owner := &Owner{port: port, capabilities: Capabilities{SIMAPDU: true}}
	port.drainErr = errors.New("serial drain timed out")
	if _, err := owner.Exchange(context.Background(), "AT", 50*time.Millisecond); err == nil {
		t.Fatal("expected drain error")
	}
	port.drainErr = nil
	commandsBefore := len(port.commands)
	if _, err := owner.Exchange(context.Background(), "AT", 50*time.Millisecond); err == nil {
		t.Fatal("poisoned owner allowed subsequent Exchange")
	}
	if len(port.commands) != commandsBefore {
		t.Fatalf("poisoned owner wrote command to port: %v", port.commands[commandsBefore:])
	}
	if !owner.Poisoned() {
		t.Fatal("expected owner.Poisoned() == true")
	}
}

func TestManagerReopensPoisonedOwnerWithNewGeneration(t *testing.T) {
	const equipmentID = "862547055201716"
	firstPort := &failingDrainPort{fakePort: modemPort(equipmentID)}
	secondPort := modemPort(equipmentID)
	ports := []Port{firstPort, secondPort}
	opens := 0
	manager, err := NewManager(
		func() ([]Candidate, error) { return []Candidate{{Name: "COM16", Product: "USB Modem", USB: true}}, nil },
		func(Candidate) (Port, error) {
			p := ports[opens]
			opens++
			return p, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	firstSnap := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	firstPort.drainErr = errors.New("drain timeout")
	if _, err := manager.Exchange(context.Background(), equipmentID, "AT", 50*time.Millisecond); err == nil {
		t.Fatal("expected drain error")
	}
	// Subsequent call must fail closed on poisoned owner.
	if _, err := manager.Exchange(context.Background(), equipmentID, "AT", 50*time.Millisecond); err == nil {
		t.Fatal("expected poisoned owner error")
	}
	if firstPort.closed != 1 {
		t.Fatalf("poisoned port was not closed: closed=%d", firstPort.closed)
	}
	// Next Reconcile reopens cleanly with rotated generation.
	secondSnap := manager.Reconcile(context.Background(), []Target{{AttachmentID: "mbn-a", EquipmentID: equipmentID}})
	if opens != 2 || secondSnap["mbn-a"].State != "ready" || secondSnap["mbn-a"].OwnerGeneration <= firstSnap["mbn-a"].OwnerGeneration {
		t.Fatalf("reopen failed: opens=%d first=%+v second=%+v", opens, firstSnap["mbn-a"], secondSnap["mbn-a"])
	}
}

func TestEFDIRCacheKeyedAndFencedByCardID(t *testing.T) {
	const equipmentID = "862547055201716"
	const card1 = "8944100000000000001"
	const card2 = "8944100000000000002"
	const fullUSIM1 = "A0000000871002FF86FFFF8900000001" // 16 bytes
	const fullUSIM2 = "A0000000871002FF86FFFF8900000002" // 16 bytes
	const rec1 = "61184F10" + fullUSIM1 + "50045553494D"
	const rec2 = "61184F10" + fullUSIM2 + "50045553494D"

	port := modemPort(equipmentID)
	port.responses["AT+CPIN?"] = []byte("\r\n+CPIN: READY\r\nOK\r\n")
	port.responses["AT+QCCID"] = []byte("\r\n+QCCID: " + card1 + "\r\nOK\r\n")
	port.responses[`AT+CCHO="A0000000871002"`] = []byte("\r\nERROR\r\n")
	port.responses[`AT+CSIM=16,"00A40004023F0000"`] = []byte("\r\n+CSIM: 4,\"9000\"\r\nOK\r\n")
	port.responses[`AT+CSIM=16,"00A40004022F0000"`] = []byte("\r\n+CSIM: 4,\"9000\"\r\nOK\r\n")
	port.responses[`AT+CSIM=10,"00B2010400"`] = []byte(fmt.Sprintf("\r\n+CSIM: %d,\"%s9000\"\r\nOK\r\n", len(rec1)+4, rec1))
	port.responses[`AT+CSIM=10,"00B2020400"`] = []byte("\r\n+CSIM: 4,\"6A83\"\r\nOK\r\n")
	port.responses[`AT+CCHO="`+fullUSIM1+`"`] = []byte("\r\n+CCHO: 2\r\nOK\r\n")
	port.responses[`AT+CGLA=2,78,"008800812210000000000000000000000000000000001000000000000000000000000000000000"`] = []byte("\r\n+CGLA: 16,\"DB04010203049000\"\r\nOK\r\n")
	port.responses[`AT+CCHC=2`] = []byte("\r\nOK\r\n")

	owner := &Owner{port: port, capabilities: Capabilities{SIMAPDU: true}}
	if status, err := owner.SIMPINStatus(context.Background()); err != nil || status.CardID != card1 {
		t.Fatalf("SIMPINStatus card1 failed: %+v err=%v", status, err)
	}
	if _, err := owner.AuthenticateAKA(context.Background(), "usim", make([]byte, 16), make([]byte, 16)); err != nil {
		t.Fatalf("first AKA failed: %v", err)
	}

	// Second call for same CardID must hit EF.DIR cache and issue ZERO AT+CSIM commands.
	port.commands = nil
	if _, err := owner.AuthenticateAKA(context.Background(), "usim", make([]byte, 16), make([]byte, 16)); err != nil {
		t.Fatalf("second AKA failed: %v", err)
	}
	for _, cmd := range port.commands {
		if len(cmd) >= 7 && cmd[:7] == "AT+CSIM" {
			t.Fatalf("expected EF.DIR cache hit without AT+CSIM, got commands=%v", port.commands)
		}
	}

	// Swap SIM card (new CardID) -> EF.DIR cache must invalidate and re-read for card2.
	port.responses["AT+QCCID"] = []byte("\r\n+QCCID: " + card2 + "\r\nOK\r\n")
	port.responses[`AT+CSIM=10,"00B2010400"`] = []byte(fmt.Sprintf("\r\n+CSIM: %d,\"%s9000\"\r\nOK\r\n", len(rec2)+4, rec2))
	port.responses[`AT+CCHO="`+fullUSIM2+`"`] = []byte("\r\n+CCHO: 3\r\nOK\r\n")
	port.responses[`AT+CGLA=3,78,"008800812210000000000000000000000000000000001000000000000000000000000000000000"`] = []byte("\r\n+CGLA: 16,\"DB04010203049000\"\r\nOK\r\n")
	port.responses[`AT+CCHC=3`] = []byte("\r\nOK\r\n")

	if status, err := owner.SIMPINStatus(context.Background()); err != nil || status.CardID != card2 {
		t.Fatalf("SIMPINStatus card2 failed: %+v err=%v", status, err)
	}
	port.commands = nil
	if _, err := owner.AuthenticateAKA(context.Background(), "usim", make([]byte, 16), make([]byte, 16)); err != nil {
		t.Fatalf("card2 AKA failed: %v", err)
	}
	sawFull2 := false
	for _, cmd := range port.commands {
		if cmd == `AT+CCHO="`+fullUSIM2+`"` {
			sawFull2 = true
		}
	}
	if !sawFull2 {
		t.Fatalf("card swap did not invalidate EF.DIR cache: commands=%v", port.commands)
	}
}

func TestAuthenticateAKALe00FallbackOnEmptyStrictLeResponse(t *testing.T) {
	port := &fakePort{responses: map[string][]byte{
		`AT+CCHO="A0000000871002"`: []byte("\r\n+CCHO: 2\r\nOK\r\n"),
		`AT+CGLA=2,78,"008800812210000000000000000000000000000000001000000000000000000000000000000000"`:   []byte("\r\n+CGLA: 0,\"\"\r\nOK\r\n"),
		`AT+CGLA=2,80,"00880081221000000000000000000000000000000000100000000000000000000000000000000000"`: []byte("\r\n+CGLA: 16,\"DB04010203049000\"\r\nOK\r\n"),
		`AT+CCHC=2`: []byte("\r\nOK\r\n"),
	}}
	owner := &Owner{port: port, capabilities: Capabilities{SIMAPDU: true}}
	result, err := owner.AuthenticateAKA(context.Background(), "usim", make([]byte, 16), make([]byte, 16))
	if err != nil || result.SW1 != 0x90 || len(result.Body) != 6 {
		t.Fatalf("empty strict-Le fallback failed: result=%+v err=%v", result, err)
	}
}

func TestMalformedCCHOCleansUpAndPoisonsOwner(t *testing.T) {
	// Case 1: Malformed +CCHO with plausible channel ID -> best-effort AT+CCHC + Poisoned().
	portPartial := &fakePort{responses: map[string][]byte{
		`AT+CCHO="A0000000871002"`: []byte("\r\n+CCHO: 5,garbage\r\nOK\r\n"),
		`AT+CCHC=5`:                []byte("\r\nOK\r\n"),
	}}
	owner1 := &Owner{port: portPartial, capabilities: Capabilities{SIMAPDU: true}}
	if _, err := owner1.AuthenticateAKA(context.Background(), "usim", make([]byte, 16), make([]byte, 16)); err == nil {
		t.Fatal("expected malformed +CCHO error")
	}
	if !owner1.Poisoned() {
		t.Fatal("malformed +CCHO did not poison owner")
	}
	if len(portPartial.commands) < 2 || portPartial.commands[1] != "AT+CCHC=5" {
		t.Fatalf("expected best-effort AT+CCHC=5 cleanup, got %v", portPartial.commands)
	}

	// Case 2: Malformed +CCHO without channel ID -> Poisoned() and subsequent calls fail closed.
	portMissing := &fakePort{responses: map[string][]byte{
		`AT+CCHO="A0000000871002"`: []byte("\r\nOK\r\n"),
		`AT`:                       []byte("\r\nOK\r\n"),
	}}
	owner2 := &Owner{port: portMissing, capabilities: Capabilities{SIMAPDU: true}}
	if _, err := owner2.ReadMNCLength(context.Background()); err == nil {
		t.Fatal("expected omitted channel ID error")
	}
	if !owner2.Poisoned() {
		t.Fatal("omitted channel ID did not poison owner")
	}
	if _, err := owner2.Exchange(context.Background(), "AT", 50*time.Millisecond); err == nil {
		t.Fatal("poisoned owner allowed subsequent Exchange")
	}
}
