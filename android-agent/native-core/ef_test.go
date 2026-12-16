package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/boa-z/vowifi-go/runtimehost/simauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/mobilevowifi"
)

type mockSIMCard struct {
	currentApp string
	currentEF  uint16
	files      map[string][]byte
	pinLocked  bool
}

func (m *mockSIMCard) Transmit(cmd []byte) ([]byte, error) {
	if len(cmd) < 4 {
		return []byte{0x67, 0x00}, nil
	}
	ins := cmd[1]
	p1, p2 := cmd[2], cmd[3]
	switch ins {
	case 0xA4:
		if p1 == 0x04 {
			aid := strings.ToUpper(hex.EncodeToString(cmd[5:]))
			switch {
			case strings.HasPrefix(aid, "A0000000871002"):
				m.currentApp = "usim"
				return []byte{0x90, 0x00}, nil
			case strings.HasPrefix(aid, "A0000000871004"):
				if _, ok := m.files["isim:6F07"]; ok {
					m.currentApp = "isim"
					return []byte{0x90, 0x00}, nil
				}
				return []byte{0x6A, 0x82}, nil
			default:
				return []byte{0x6A, 0x82}, nil
			}
		}
		if p1 == 0x00 && len(cmd) >= 7 {
			fid := uint16(cmd[5])<<8 | uint16(cmd[6])
			if fid == 0x3F00 || fid == 0x2F00 || fid == 0x2FE2 {
				m.currentEF = fid
				if fid == 0x2FE2 {
					if _, ok := m.files["mf:2FE2"]; !ok {
						return []byte{0x6A, 0x82}, nil
					}
				}
				if fid == 0x2F00 {
					if _, ok := m.files["mf:2F00"]; !ok {
						return []byte{0x6A, 0x82}, nil
					}
				}
				return []byte{0x90, 0x00}, nil
			}
			if fid == 0x7F10 {
				if _, ok := m.files["telecom:6F42"]; !ok {
					return []byte{0x6A, 0x82}, nil
				}
				m.currentApp = "telecom"
				m.currentEF = fid
				return []byte{0x90, 0x00}, nil
			}
			key := m.currentApp + ":" + hexUpper16(fid)
			val, ok := m.files[key]
			if !ok {
				return []byte{0x6A, 0x82}, nil
			}
			m.currentEF = fid
			if fid == 0x6F40 || fid == 0x6F42 || (m.currentApp == "isim" && fid == 0x6F04) {
				// Linear fixed FCP with record length.
				recLen := byte(len(val))
				fcp := []byte{0x62, 0x07, 0x82, 0x05, 0x42, 0x21, 0x00, recLen, 0x01}
				return append(fcp, 0x90, 0x00), nil
			}
			// Transparent FCP with size tag 0x80.
			fcp := []byte{0x62, 0x04, 0x80, 0x02, byte(len(val) >> 8), byte(len(val))}
			return append(fcp, 0x90, 0x00), nil
		}
	case 0xB0:
		if m.pinLocked && m.currentEF == 0x6F07 && m.currentApp == "usim" {
			return []byte{0x69, 0x82}, nil
		}
		prefix := m.currentApp
		if m.currentEF == 0x2FE2 {
			prefix = "mf"
		}
		data, ok := m.files[prefix+":"+hexUpper16(m.currentEF)]
		if !ok {
			return []byte{0x6A, 0x82}, nil
		}
		le := int(cmd[4])
		if le == 0 || le > len(data) {
			le = len(data)
		}
		return append(append([]byte(nil), data[:le]...), 0x90, 0x00), nil
	case 0xB2:
		if m.currentEF == 0x2F00 {
			if p1 == 1 {
				if rec, ok := m.files["mf:2F00"]; ok {
					return append(append([]byte(nil), rec...), 0x90, 0x00), nil
				}
			}
			return []byte{0x6A, 0x83}, nil
		}
		if p1 != 1 {
			return []byte{0x6A, 0x83}, nil
		}
		data, ok := m.files[m.currentApp+":"+hexUpper16(m.currentEF)]
		if !ok {
			return []byte{0x6A, 0x83}, nil
		}
		return append(append([]byte(nil), data...), 0x90, 0x00), nil
	}
	_ = p2
	return []byte{0x6D, 0x00}, nil
}

func hexUpper16(v uint16) string {
	return strings.ToUpper(hex.EncodeToString([]byte{byte(v >> 8), byte(v)}))
}

func TestReadSIMIdentityExtractsAllEFsAndCarrierDefaults(t *testing.T) {
	imsiBytes, err := simauth.EncodeUSIMIMSI("234100000000001")
	if err != nil {
		t.Fatal(err)
	}
	impiBytes, err := simauth.EncodeISIMIdentityString("234100000000001@ims.mnc010.mcc234.3gppnetwork.org")
	if err != nil {
		t.Fatal(err)
	}
	domainBytes, err := simauth.EncodeISIMIdentityString("ims.mnc010.mcc234.3gppnetwork.org")
	if err != nil {
		t.Fatal(err)
	}
	impuBytes, err := simauth.EncodeISIMIdentityString("sip:234100000000001@ims.mnc010.mcc234.3gppnetwork.org")
	if err != nil {
		t.Fatal(err)
	}
	impuRec, err := simauth.PadISIMIdentityRecord(impuBytes, 64)
	if err != nil {
		t.Fatal(err)
	}

	// EF_MSISDN record: alpha(4 bytes) + 14 bytes (len=7, TON/NPI=0x91 (+), BCD 447700900123 -> 6 bytes)
	msisdnRec := make([]byte, 18)
	copy(msisdnRec[:4], []byte{0xFF, 0xFF, 0xFF, 0xFF})
	msisdnRec[4] = 7    // TON/NPI + 6 BCD bytes
	msisdnRec[5] = 0x91 // International E.164
	copy(msisdnRec[6:12], []byte{0x44, 0x77, 0x00, 0x09, 0x10, 0x32})

	// EF_UST bitmap: enable service 87 (byte 10, bit 6 = 0x40) and service 95 (byte 11, bit 6 = 0x40)
	ust := make([]byte, 12)
	ust[10] = 1 << 6
	ust[11] = 1 << 6

	// EF_IST bitmap: enable service 1 (bit 0), service 6 (bit 5), service 7 (bit 6)
	ist := []byte{0x01 | (1 << 5) | (1 << 6)}

	card := &mockSIMCard{
		files: map[string][]byte{
			"mf:2FE2":   {0x98, 0x44, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x1F},
			"usim:6F07": imsiBytes,
			"usim:6FAD": {0x00, 0x00, 0x00, 0x02}, // 2-digit MNC
			"usim:6F40": msisdnRec,
			"usim:6F38": ust,
			"isim:6F07": ist,
			"isim:6F02": impiBytes,
			"isim:6F03": domainBytes,
			"isim:6F04": impuRec,
		},
	}

	id, err := ReadSIMIdentity(card)
	if err != nil {
		t.Fatalf("ReadSIMIdentity error: %v", err)
	}
	if id.ICCID != "8944100000000000001" {
		t.Fatalf("ICCID = %q", id.ICCID)
	}
	if id.IMSI != "234100000000001" || id.MCC != "234" || id.MNC != "10" {
		t.Fatalf("PLMN mismatch: imsi=%q mcc=%q mnc=%q", id.IMSI, id.MCC, id.MNC)
	}
	if id.MSISDN != "+447700900123" {
		t.Fatalf("MSISDN = %q", id.MSISDN)
	}
	if !id.USTEPDGSelection || !id.USTIMSConfig {
		t.Fatalf("UST flags unexpected: %+v", id)
	}
	if !id.ISTPCSCF || !id.ISTSMSSupported || !id.ISTIMSConfig {
		t.Fatalf("IST flags unexpected: %+v", id)
	}
	if id.EPDGFQDN != "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org" {
		t.Fatalf("EPDGFQDN = %q", id.EPDGFQDN)
	}
	if !strings.Contains(id.PANI, "country=GB") || id.AccessType != "wlan1" {
		t.Fatalf("carrier defaults mismatch: pani=%q access=%q", id.PANI, id.AccessType)
	}
	if id.IMPI != "234100000000001@ims.mnc010.mcc234.3gppnetwork.org" ||
		id.IMSDomain != "ims.mnc010.mcc234.3gppnetwork.org" ||
		len(id.IMPU) != 1 || id.IMPU[0] != "sip:234100000000001@ims.mnc010.mcc234.3gppnetwork.org" {
		t.Fatalf("ISIM identity mismatch: %+v", id)
	}
}

func TestReadSIMIdentityThreeDigitMNCAndPinRequired(t *testing.T) {
	imsiBytes, err := simauth.EncodeUSIMIMSI("310260123456789")
	if err != nil {
		t.Fatal(err)
	}
	card := &mockSIMCard{
		files: map[string][]byte{
			"mf:2FE2":   {0x98, 0x10, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x99},
			"usim:6F07": imsiBytes,
			"usim:6FAD": {0x00, 0x00, 0x00, 0x03}, // 3-digit MNC
		},
	}
	id, err := ReadSIMIdentity(card)
	if err != nil {
		t.Fatal(err)
	}
	if id.MCC != "310" || id.MNC != "260" || id.EPDGFQDN != "epdg.epc.mnc260.mcc310.pub.3gppnetwork.org" {
		t.Fatalf("3-digit MNC mismatch: %+v", id)
	}

	card.pinLocked = true
	lockedID, err := ReadSIMIdentity(card)
	if err == nil || !lockedID.PINRequired || lockedID.ErrorCode != "reader_sim_pin_required" {
		t.Fatalf("expected PIN required error, got id=%+v err=%v", lockedID, err)
	}
	_ = bytes.Equal
}

func TestReadSIMIdentityShortIMSIAndSixByteFCP(t *testing.T) {
	// F2: 6-byte FCP 0x82 descriptor (with 2-byte record count) must read length from desc[2..3].
	fcp6 := []byte{0x62, 0x08, 0x82, 0x06, 0x42, 0x21, 0x00, 0x20, 0x00, 0x05}
	if got := linearFixedRecordLen(fcp6); got != 32 {
		t.Fatalf("linearFixedRecordLen(6-byte descriptor) = %d, want 32", got)
	}

	// F2: Short/malformed EF_IMSI (<5 digits) must return reader_sim_imsi_invalid without panicking.
	shortCard := &mockSIMCard{
		files: map[string][]byte{
			"mf:2FE2":   {0x98, 0x44, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x1F},
			"usim:6F07": {0x02, 0x19, 0x23, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, // 3 digits only
		},
	}
	id, err := ReadSIMIdentity(shortCard)
	if err == nil || id.ErrorCode != "reader_sim_imsi_invalid" {
		t.Fatalf("expected reader_sim_imsi_invalid for short IMSI, got id=%+v err=%v", id, err)
	}
}

func TestReadSIMIdentityExtractsSPNGID1GID2AndCarrierCompat(t *testing.T) {
	imsiBytes, err := simauth.EncodeUSIMIMSI("310410000000001")
	if err != nil {
		t.Fatal(err)
	}
	spnRaw := append([]byte{0x01}, []byte("Cricket")...)
	for len(spnRaw) < 17 {
		spnRaw = append(spnRaw, 0xFF)
	}
	card := &mockSIMCard{
		files: map[string][]byte{
			"mf:2FE2":   {0x98, 0x10, 0x41, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x1F},
			"usim:6F07": imsiBytes,
			"usim:6FAD": {0x00, 0x00, 0x00, 0x03},
			"usim:6F46": spnRaw,
			"usim:6F3E": {0x2A, 0xFF, 0xFF, 0xFF},
			"usim:6F3F": {0x53, 0x01, 0xFF, 0xFF},
		},
	}

	id, err := ReadSIMIdentity(card)
	if err != nil {
		t.Fatalf("ReadSIMIdentity error: %v", err)
	}
	raw, _ := json.Marshal(id)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["ef_spn"] != "Cricket" {
		t.Fatalf("ef_spn = %v, want Cricket (json=%s)", m["ef_spn"], string(raw))
	}
	if m["ef_gid1"] != "2A" {
		t.Fatalf("ef_gid1 = %v, want 2A (json=%s)", m["ef_gid1"], string(raw))
	}
	if m["ef_gid2"] != "5301" {
		t.Fatalf("ef_gid2 = %v, want 5301 (json=%s)", m["ef_gid2"], string(raw))
	}
}

func TestResolveVoWiFiCarrierCompatAndRegisterOverridePrecedence(t *testing.T) {
	cfg := VoWiFiRegisterConfig{
		IMSI:            "310410000000001",
		MCC:             "310",
		MNC:             "410",
		EFSPN:           "Cricket",
		EFGID1:          "2A",
		EFGID2:          "5301",
		Codec:           "AMR-WB",
		EPDGAddress:     "epdg.custom.example",
		PDNFamily:       "dual",
		SIPNetwork:      "tcp",
		UserEqualsPhone: true,
	}
	res := ResolveVoWiFiCarrierCompat(cfg)
	if res.ProfileName == "" || res.Score <= 0 {
		t.Fatalf("expected ResolveVoWiFiCarrierCompat to match Cricket/AT&T MVNO, got %+v", res)
	}
	mc := toMobileConfig(cfg, nil)
	if mc.HPLMN != "310410" || mc.EFSPN != "Cricket" || mc.EFGID1 != "2A" || mc.EFGID2 != "5301" {
		t.Fatalf("unexpected toMobileConfig EF mapping: %+v", mc)
	}
	if mc.IMEI != clientproxy.PresetDefaultIMEI {
		t.Fatalf("expected empty cfg.IMEI to default to PresetDefaultIMEI %q, got %q", clientproxy.PresetDefaultIMEI, mc.IMEI)
	}
	applied := mobilevowifi.ApplyCarrierCompat(mc)
	if applied.EPDGAddress != "epdg.custom.example" || applied.Codec != "AMR-WB" || applied.PDNFamily != "dual" || applied.SIPNetwork != "tcp" || !applied.UserEqualsPhone {
		t.Fatalf("explicit overrides must win in ApplyCarrierCompat, got %+v", applied)
	}
}

func startRejectingEPDGUDP(t *testing.T) (*net.UDPConn, *atomic.Int32) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	go func() {
		buf := make([]byte, 4096)
		for {
			n, src, rErr := conn.ReadFromUDP(buf)
			if rErr != nil {
				return
			}
			if n < 28 {
				continue
			}
			hits.Add(1)
			req := buf[:n]
			nonESP := len(req) >= 32 && req[0] == 0 && req[1] == 0 && req[2] == 0 && req[3] == 0
			ikeHdr := req
			if nonESP {
				ikeHdr = req[4:]
			}
			if len(ikeHdr) < 28 {
				continue
			}
			notifyPayload := []byte{
				0x00, 0x00, 0x00, 0x08,
				0x01, 0x00, 0x00, 0x0E, // NO_PROPOSAL_CHOSEN
			}
			resp := make([]byte, 28+len(notifyPayload))
			copy(resp[0:8], ikeHdr[0:8])
			binary.BigEndian.PutUint64(resp[8:16], 0x9988776655443322)
			resp[16] = 41
			resp[17] = 0x20
			resp[18] = 34
			resp[19] = 0x20
			copy(resp[20:24], ikeHdr[20:24])
			binary.BigEndian.PutUint32(resp[24:28], uint32(len(resp)))
			copy(resp[28:], notifyPayload)
			if nonESP {
				resp = append([]byte{0, 0, 0, 0}, resp...)
			}
			_, _ = conn.WriteToUDP(resp, src)
		}
	}()
	return conn, &hits
}

func TestVoWiFiRegisterPreservesCachedSIMIdentityAndRotatesCandidateAcrossRetries(t *testing.T) {
	imsiBytes, err := simauth.EncodeUSIMIMSI("234330000000001")
	if err != nil {
		t.Fatal(err)
	}
	impiBytes, err := simauth.EncodeISIMIdentityString("234330000000001@ims.mnc033.mcc234.3gppnetwork.org")
	if err != nil {
		t.Fatal(err)
	}
	domainBytes, err := simauth.EncodeISIMIdentityString("ims.mnc033.mcc234.3gppnetwork.org")
	if err != nil {
		t.Fatal(err)
	}
	impuBytes, err := simauth.EncodeISIMIdentityString("sip:234330000000001@ims.mnc033.mcc234.3gppnetwork.org")
	if err != nil {
		t.Fatal(err)
	}
	impuRec, err := simauth.PadISIMIdentityRecord(impuBytes, 64)
	if err != nil {
		t.Fatal(err)
	}
	card := &mockSIMCard{
		files: map[string][]byte{
			"mf:2FE2":   {0x98, 0x44, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x99, 0x19},
			"usim:6F07": imsiBytes,
			"usim:6FAD": {0x00, 0x00, 0x00, 0x02},
			"isim:6F07": {0x01},
			"isim:6F02": impiBytes,
			"isim:6F03": domainBytes,
			"isim:6F04": impuRec,
		},
	}

	// outerudp binds UDP 4500 when given an FQDN; use two distinct loopback IPs if available,
	// or test PDNFamily rotation + candidateOffset rotation via Runtime.vowifi.NextAttemptSelection()
	// across consecutive VoWiFiRegister retries when Java supplies pre-cached IMSI/MCC/MNC!
	epdgConn, epdgHits := startRejectingEPDGUDP(t)
	defer epdgConn.Close()

	rt := NewRuntime(card, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		return []string{"127.0.0.1"}, nil
	}, nil)
	defer rt.Close()

	// Step 1: Pre-read SIM identity (mimicking AgentService.onLocalReaderAvailable).
	simID, err := rt.ReadSIMIdentity()
	if err != nil {
		t.Fatalf("ReadSIMIdentity: %v", err)
	}
	if simID.IMPI == "" || simID.EPDGFQDN == "" {
		t.Fatalf("expected ISIM IMPI and derived EPDGFQDN, got %+v", simID)
	}

	// Step 2a: Consecutive Java-style retries for 234-33 (carriercompat pins PDNFamily="v6"),
	// so every retry advances GeoDNS candidateOffset directly: (v6, 1) -> (v6, 2) -> (v6, 3).
	for i, wantOff := range []uint64{1, 2, 3} {
		_, regErr := rt.VoWiFiRegister(VoWiFiRegisterConfig{
			ICCID:       simID.ICCID,
			IMSI:        simID.IMSI,
			MCC:         simID.MCC,
			MNC:         simID.MNC,
			EPDGAddress: epdgConn.LocalAddr().String(),
		})
		if regErr == nil {
			t.Fatalf("attempt %d unexpectedly succeeded against rejecting ePDG", i+1)
		}
		rt.mu.Lock()
		activeClient := rt.vowifi
		rt.mu.Unlock()
		if activeClient == nil {
			t.Fatalf("attempt %d left nil vowifi client", i+1)
		}
		gotFam, gotOff := activeClient.NextAttemptSelection()
		if gotFam != "v6" || gotOff != wantOff {
			t.Fatalf("after pinned retry #%d: NextAttemptSelection()=(%q, %d), want (\"v6\", %d)",
				i+1, gotFam, gotOff, wantOff)
		}
	}

	// Step 2b: Explicit VoWiFiUnregister resets carried retry state; subsequent explicit PDNFamily="auto"
	// retries rotate across (v6,0) -> (dual,0) -> (v4,0) -> (v6,1).
	_ = rt.VoWiFiUnregister()
	wantAutoAfter := []struct {
		fam    string
		offset uint64
	}{
		{fam: "dual", offset: 0},
		{fam: "v4", offset: 0},
		{fam: "v6", offset: 1},
	}
	for i, want := range wantAutoAfter {
		_, regErr := rt.VoWiFiRegister(VoWiFiRegisterConfig{
			ICCID:       simID.ICCID,
			IMSI:        simID.IMSI,
			MCC:         simID.MCC,
			MNC:         simID.MNC,
			PDNFamily:   "auto",
			EPDGAddress: epdgConn.LocalAddr().String(),
		})
		if regErr == nil {
			t.Fatalf("auto attempt %d unexpectedly succeeded against rejecting ePDG", i+1)
		}
		rt.mu.Lock()
		activeClient := rt.vowifi
		rt.mu.Unlock()
		gotFam, gotOff := activeClient.NextAttemptSelection()
		if gotFam != want.fam || gotOff != want.offset {
			t.Fatalf("after auto retry #%d: NextAttemptSelection()=(%q, %d), want (%q, %d)",
				i+1, gotFam, gotOff, want.fam, want.offset)
		}
	}
	if epdgHits.Load() < 6 {
		t.Fatalf("expected >=6 IKE attempts against ePDG across 6 retries, got %d", epdgHits.Load())
	}
}

func buildTestEFSMSPRecord(alphaLen int, paramIndicators byte, bcdDigits []byte) []byte {
	rec := make([]byte, alphaLen+28)
	for i := range rec {
		rec[i] = 0xFF
	}
	rec[alphaLen] = paramIndicators
	rec[alphaLen+13] = byte(1 + len(bcdDigits)) // length in octets including TON/NPI
	rec[alphaLen+14] = 0x91                     // International E.164
	copy(rec[alphaLen+15:], bcdDigits)
	return rec
}

func TestReadSIMIdentityExtractsEFSMSPWithTelecomFallback(t *testing.T) {
	imsiBytes, err := simauth.EncodeUSIMIMSI("234330000000001")
	if err != nil {
		t.Fatal(err)
	}
	// +447958879879 -> swapped BCD: 44 97 85 78 89 97
	eeSmscRec := buildTestEFSMSPRecord(10, 0xFD, []byte{0x44, 0x97, 0x85, 0x78, 0x89, 0x97})

	usimCard := &mockSIMCard{
		files: map[string][]byte{
			"mf:2FE2":   {0x98, 0x44, 0x11, 0x00, 0x00, 0x00, 0x00, 0x01, 0x23, 0x45},
			"usim:6F07": imsiBytes,
			"usim:6FAD": {0x00, 0x00, 0x00, 0x02},
			"usim:6F42": eeSmscRec,
		},
	}
	simID, err := ReadSIMIdentity(usimCard)
	if err != nil {
		t.Fatalf("ReadSIMIdentity(USIM EF_SMSP) error = %v", err)
	}
	encoded, err := json.Marshal(simID)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if got, _ := decoded["smsc"].(string); got != "+447958879879" {
		t.Fatalf("USIM EF_SMSP smsc = %q (json=%s), want +447958879879", got, string(encoded))
	}

	// Fallback to DF_TELECOM (0x3F00 -> 0x7F10 -> 0x6F42) when ADF_USIM lacks 0x6F42:
	// +447802000332 -> swapped BCD: 44 87 20 00 30 23
	telecomSmscRec := buildTestEFSMSPRecord(4, 0xFD, []byte{0x44, 0x87, 0x20, 0x00, 0x30, 0x23})
	telecomCard := &mockSIMCard{
		files: map[string][]byte{
			"mf:2FE2":      {0x98, 0x44, 0x11, 0x00, 0x00, 0x00, 0x00, 0x01, 0x23, 0x45},
			"usim:6F07":    imsiBytes,
			"usim:6FAD":    {0x00, 0x00, 0x00, 0x02},
			"telecom:6F42": telecomSmscRec,
		},
	}
	simID2, err := ReadSIMIdentity(telecomCard)
	if err != nil {
		t.Fatalf("ReadSIMIdentity(DF_TELECOM EF_SMSP) error = %v", err)
	}
	encoded2, _ := json.Marshal(simID2)
	var decoded2 map[string]any
	_ = json.Unmarshal(encoded2, &decoded2)
	if got, _ := decoded2["smsc"].(string); got != "+447802000332" {
		t.Fatalf("DF_TELECOM EF_SMSP smsc = %q (json=%s), want +447802000332", got, string(encoded2))
	}
}
