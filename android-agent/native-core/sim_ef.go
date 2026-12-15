package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/boa-z/vowifi-go/runtimehost/simauth"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/mobilevowifi"
)

// SIMIdentity holds offline SIM/USIM/ISIM identity and service table facts read via APDU.
type SIMIdentity struct {
	ICCID            string   `json:"iccid,omitempty"`
	IMSI             string   `json:"imsi,omitempty"`
	MCC              string   `json:"mcc,omitempty"`
	MNC              string   `json:"mnc,omitempty"`
	MSISDN           string   `json:"msisdn,omitempty"`
	SMSC             string   `json:"smsc,omitempty"`
	SPN              string   `json:"ef_spn,omitempty"`
	GID1             string   `json:"ef_gid1,omitempty"`
	GID2             string   `json:"ef_gid2,omitempty"`
	IMPI             string   `json:"impi,omitempty"`
	IMPU             []string `json:"impu,omitempty"`
	IMSDomain        string   `json:"ims_domain,omitempty"`
	USTEPDGSelection bool     `json:"ust_epdg_selection"`
	USTIMSConfig     bool     `json:"ust_ims_config"`
	ISTPCSCF         bool     `json:"ist_pcscf"`
	ISTSMSSupported  bool     `json:"ist_sms_supported"`
	ISTIMSConfig     bool     `json:"ist_ims_config"`
	EPDGFQDN         string   `json:"epdg_fqdn,omitempty"`
	PANI             string   `json:"pani,omitempty"`
	AccessType       string   `json:"access_type,omitempty"`
	CarrierProfile   string   `json:"carrier_profile,omitempty"`
	PINRequired      bool     `json:"pin_required,omitempty"`
	ErrorCode        string   `json:"error_code,omitempty"`
}

func ReadSIMIdentity(transport ApduTransport) (SIMIdentity, error) {
	if transport == nil {
		return SIMIdentity{ErrorCode: "reader_unavailable"}, errors.New("APDU transport unavailable")
	}
	var out SIMIdentity

	if iccid, err := readEFICCID(transport); err == nil {
		out.ICCID = iccid
	}

	if err := selectSIMApplication(transport, "usim"); err != nil {
		out.ErrorCode = "reader_sim_application_unavailable"
		return out, err
	}

	imsiRaw, err := readTransparentEF(transport, 0x6F07, 9)
	if err != nil {
		var status *apduStatusError
		if errors.As(err, &status) && status.sw1 == 0x69 && status.sw2 == 0x82 {
			out.PINRequired = true
			out.ErrorCode = "reader_sim_pin_required"
		} else {
			out.ErrorCode = "reader_sim_imsi_unavailable"
		}
		return out, err
	}
	imsi, err := simauth.DecodeUSIMIMSI(imsiRaw)
	if err != nil {
		out.ErrorCode = "reader_sim_imsi_invalid"
		return out, err
	}
	if len(imsi) < 5 {
		out.ErrorCode = "reader_sim_imsi_invalid"
		return out, fmt.Errorf("EF_IMSI too short: %d digits", len(imsi))
	}
	out.IMSI = imsi
	out.MCC = imsi[:3]

	if adRaw, adErr := readTransparentEF(transport, 0x6FAD, 4); adErr == nil {
		if mncLen, ok := simauth.MNCLengthFromAD(adRaw); ok && len(imsi) >= 3+mncLen {
			out.MNC = imsi[3 : 3+mncLen]
		}
	}
	if out.MNC == "" {
		if len(imsi) >= 5 {
			out.MNC = imsi[3:5]
		}
		out.ErrorCode = "reader_sim_mnc_length_fallback"
	}

	if msisdn, err := readEFMSISDN(transport); err == nil {
		out.MSISDN = msisdn
	}
	if smsc, err := readEFSMSP(transport); err == nil {
		out.SMSC = smsc
	}

	if spnRaw, err := readTransparentEFAutoLen(transport, 0x6F46); err == nil {
		out.SPN = decodeEFSPN(spnRaw)
	}
	if gid1Raw, err := readTransparentEFAutoLen(transport, 0x6F3E); err == nil {
		out.GID1 = decodeEFGIDHex(gid1Raw)
	}
	if gid2Raw, err := readTransparentEFAutoLen(transport, 0x6F3F); err == nil {
		out.GID2 = decodeEFGIDHex(gid2Raw)
	}

	if ust, err := readTransparentEFAutoLen(transport, 0x6F38); err == nil {
		out.USTEPDGSelection = serviceBitmapEnabled(ust, 87)
		out.USTIMSConfig = serviceBitmapEnabled(ust, 95)
	}
	if out.SMSC == "" {
		if selectFile(transport, 0x3F00) == nil && selectFile(transport, 0x7F10) == nil {
			if smsc, err := readEFSMSP(transport); err == nil {
				out.SMSC = smsc
			}
		}
	}

	if epdg, err := mobilevowifi.DeriveEPDGFQDN(out.MCC, out.MNC); err == nil {
		out.EPDGFQDN = epdg
	}
	compat := mobilevowifi.ResolveCarrierCompat(mobilevowifi.Config{
		CardID: out.ICCID,
		ICCID:  out.ICCID,
		IMSI:   out.IMSI,
		MCC:    out.MCC,
		MNC:    out.MNC,
		HPLMN:  out.MCC + out.MNC,
		EFSPN:  out.SPN,
		EFGID1: out.GID1,
		EFGID2: out.GID2,
	})
	out.PANI = compat.AccessNetworkInfo
	out.AccessType = compat.AccessType
	out.CarrierProfile = compat.ProfileName
	if out.PANI == "" && out.AccessType == "" {
		out.PANI, out.AccessType = mobilevowifi.ApplyCarrierSIPDefaults(out.MCC, out.MNC, out.IMSI, out.ICCID)
	}

	// Best-effort ISIM inspection for EF_IST, EF_IMPI, EF_DOMAIN, EF_IMPU.
	if err := selectSIMApplication(transport, "isim"); err == nil {
		if ist, istErr := readTransparentEFAutoLen(transport, 0x6F07); istErr == nil {
			out.ISTPCSCF = serviceBitmapEnabled(ist, 1)
			out.ISTSMSSupported = serviceBitmapEnabled(ist, 6)
			out.ISTIMSConfig = serviceBitmapEnabled(ist, 7)
		}
		if raw, e := readTransparentEFAutoLen(transport, 0x6F02); e == nil {
			out.IMPI = simauth.DecodeISIMIdentityString(raw)
		}
		if raw, e := readTransparentEFAutoLen(transport, 0x6F03); e == nil {
			out.IMSDomain = simauth.DecodeISIMIdentityString(raw)
		}
		if records, e := readLinearFixedEFAll(transport, 0x6F04, 8); e == nil {
			for _, rec := range records {
				if uri := simauth.DecodeISIMIdentityString(rec); uri != "" {
					out.IMPU = append(out.IMPU, uri)
				}
			}
		}
	}

	return out, nil
}

func selectSIMApplication(transport ApduTransport, app string) error {
	prefix := "A0000000871002"
	if app == "isim" {
		prefix = "A0000000871004"
	}
	var aids []string
	seen := make(map[string]struct{})

	if selectFile(transport, 0x3F00) == nil && selectFile(transport, 0x2F00) == nil {
		for rec := 1; rec <= 32; rec++ {
			data, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xB2, byte(rec), 0x04, 0x00})
			if err != nil || !isStatusOK(sw1, sw2) {
				break
			}
			for _, aid := range findDirectoryAIDs(data, 0) {
				if strings.HasPrefix(aid, prefix) {
					if _, dup := seen[aid]; !dup {
						seen[aid] = struct{}{}
						aids = append(aids, aid)
					}
				}
			}
		}
	}
	if _, dup := seen[prefix]; !dup {
		aids = append(aids, prefix)
	}
	var lastErr error
	for _, aidHex := range aids {
		aid, err := hex.DecodeString(aidHex)
		if err != nil || len(aid) == 0 {
			continue
		}
		for _, p2 := range []byte{0x04, 0x00} {
			cmd := append([]byte{0x00, 0xA4, 0x04, p2, byte(len(aid))}, aid...)
			_, sw1, sw2, txErr := exchangeAPDU(transport, cmd)
			if txErr != nil {
				lastErr = txErr
				continue
			}
			if isStatusSelectOK(sw1, sw2) {
				return nil
			}
			lastErr = &apduStatusError{op: "select application " + app, sw1: sw1, sw2: sw2}
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("SIM application %s unavailable", app)
}

func findDirectoryAIDs(data []byte, depth int) []string {
	if depth > 8 || len(data) > 4096 {
		return nil
	}
	var out []string
	for off := 0; off < len(data); {
		tag := data[off]
		off++
		if tag == 0x00 || tag == 0xFF {
			continue
		}
		if (tag & 0x1F) == 0x1F {
			return out
		}
		if off >= len(data) {
			return out
		}
		length := int(data[off])
		off++
		if length&0x80 != 0 {
			octets := length & 0x7F
			if octets < 1 || octets > 2 || off+octets > len(data) {
				return out
			}
			length = 0
			for i := 0; i < octets; i++ {
				length = (length << 8) | int(data[off])
				off++
			}
		}
		if length > len(data)-off {
			return out
		}
		val := data[off : off+length]
		off += length
		if tag == 0x4F && len(val) > 0 && len(val) <= 16 {
			out = append(out, strings.ToUpper(hex.EncodeToString(val)))
		}
		if tag&0x20 != 0 {
			out = append(out, findDirectoryAIDs(val, depth+1)...)
		}
	}
	return out
}

func selectFile(transport ApduTransport, fid uint16) error {
	_, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, byte(fid >> 8), byte(fid), 0x00})
	if err != nil {
		return err
	}
	if !isStatusSelectOK(sw1, sw2) {
		return &apduStatusError{op: fmt.Sprintf("select %04X", fid), sw1: sw1, sw2: sw2}
	}
	return nil
}

func readEFICCID(transport ApduTransport) (string, error) {
	if err := selectFile(transport, 0x3F00); err != nil {
		return "", err
	}
	raw, err := readTransparentEF(transport, 0x2FE2, 10)
	if err != nil {
		return "", err
	}
	return decodeBCDDigits(raw)
}

func readTransparentEF(transport ApduTransport, fid uint16, length byte) ([]byte, error) {
	if err := selectFile(transport, fid); err != nil {
		return nil, err
	}
	data, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xB0, 0x00, 0x00, length})
	if err != nil {
		return nil, err
	}
	if !isStatusOK(sw1, sw2) {
		return nil, &apduStatusError{op: fmt.Sprintf("read binary %04X", fid), sw1: sw1, sw2: sw2}
	}
	if length != 0 && len(data) < int(length) {
		return nil, fmt.Errorf("EF %04X short read: %d < %d", fid, len(data), length)
	}
	return data, nil
}

func readTransparentEFAutoLen(transport ApduTransport, fid uint16) ([]byte, error) {
	fcp, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, byte(fid >> 8), byte(fid), 0x00})
	if err != nil {
		return nil, err
	}
	if !isStatusSelectOK(sw1, sw2) {
		return nil, &apduStatusError{op: fmt.Sprintf("select %04X", fid), sw1: sw1, sw2: sw2}
	}
	fileLen := transparentFileSize(fcp)
	if fileLen <= 0 || fileLen > 255 {
		fileLen = 0 // Le=0x00 lets 6Cxx or full-buffer read return up to 256 bytes.
	}
	data, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xB0, 0x00, 0x00, byte(fileLen)})
	if err != nil {
		return nil, err
	}
	if !isStatusOK(sw1, sw2) {
		return nil, &apduStatusError{op: fmt.Sprintf("read binary %04X", fid), sw1: sw1, sw2: sw2}
	}
	return data, nil
}

func readEFMSISDN(transport ApduTransport) (string, error) {
	fcp, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x6F, 0x40, 0x00})
	if err != nil {
		return "", err
	}
	if !isStatusSelectOK(sw1, sw2) {
		return "", &apduStatusError{op: "select EF_MSISDN", sw1: sw1, sw2: sw2}
	}
	recLen := linearFixedRecordLen(fcp)
	if recLen < 14 || recLen > 255 {
		return "", errors.New("invalid EF_MSISDN record length")
	}
	rec, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xB2, 0x01, 0x04, byte(recLen)})
	if err != nil {
		return "", err
	}
	if !isStatusOK(sw1, sw2) || len(rec) < recLen {
		return "", errors.New("EF_MSISDN record unavailable")
	}
	alphaLen := recLen - 14
	return decodeTONNPIBCD(rec[alphaLen : alphaLen+12])
}

// readEFSMSP reads EF_SMSP (0x6F42) per 3GPP TS 31.102 §4.2.27 and extracts
// the TS-Service Centre Address from the first populated record.
func readEFSMSP(transport ApduTransport) (string, error) {
	fcp, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x6F, 0x42, 0x00})
	if err != nil {
		return "", err
	}
	if !isStatusSelectOK(sw1, sw2) {
		return "", &apduStatusError{op: "select EF_SMSP", sw1: sw1, sw2: sw2}
	}
	recLen := linearFixedRecordLen(fcp)
	if recLen < 28 || recLen > 255 {
		return "", errors.New("invalid EF_SMSP record length")
	}
	alphaLen := recLen - 28
	for recNo := 1; recNo <= 4; recNo++ {
		rec, rSw1, rSw2, txErr := exchangeAPDU(transport, []byte{0x00, 0xB2, byte(recNo), 0x04, byte(recLen)})
		if txErr != nil || !isStatusOK(rSw1, rSw2) || len(rec) < recLen {
			break
		}
		// TS 31.102 §4.2.27: Parameter Indicators bit 2 == 0 means SC Address is present.
		if (rec[alphaLen] & 0x02) != 0 {
			continue
		}
		if smsc, decErr := decodeTONNPIBCD(rec[alphaLen+13 : alphaLen+25]); decErr == nil && smsc != "" {
			return smsc, nil
		}
	}
	return "", errors.New("EF_SMSP service centre unavailable")
}

func readLinearFixedEFAll(transport ApduTransport, fid uint16, maxRecords int) ([][]byte, error) {
	fcp, sw1, sw2, err := exchangeAPDU(transport, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, byte(fid >> 8), byte(fid), 0x00})
	if err != nil {
		return nil, err
	}
	if !isStatusSelectOK(sw1, sw2) {
		return nil, &apduStatusError{op: fmt.Sprintf("select %04X", fid), sw1: sw1, sw2: sw2}
	}
	recLen := linearFixedRecordLen(fcp)
	if recLen <= 0 || recLen > 255 {
		return nil, errors.New("invalid linear fixed record length")
	}
	var records [][]byte
	for rec := 1; rec <= maxRecords; rec++ {
		data, rSw1, rSw2, txErr := exchangeAPDU(transport, []byte{0x00, 0xB2, byte(rec), 0x04, byte(recLen)})
		if txErr != nil || !isStatusOK(rSw1, rSw2) {
			break
		}
		records = append(records, data)
	}
	return records, nil
}

// serviceBitmapEnabled checks 1-based service index N in EF_UST / EF_IST per TS 31.102/31.103.
func serviceBitmapEnabled(bitmap []byte, serviceNumber int) bool {
	if serviceNumber <= 0 {
		return false
	}
	byteIdx := (serviceNumber - 1) / 8
	bitIdx := uint((serviceNumber - 1) % 8)
	if byteIdx >= len(bitmap) {
		return false
	}
	return (bitmap[byteIdx] & (1 << bitIdx)) != 0
}

func transparentFileSize(fcp []byte) int {
	for _, v := range findFCPTag(fcp, 0x80, 0) {
		if len(v) == 2 {
			return int(v[0])<<8 | int(v[1])
		}
		if len(v) == 1 {
			return int(v[0])
		}
	}
	return 0
}

func linearFixedRecordLen(fcp []byte) int {
	for _, desc := range findFCPTag(fcp, 0x82, 0) {
		if len(desc) >= 4 {
			// ETSI TS 102 221 §11.1.1.4.3: bytes 3..4 (0-indexed 2..3) hold the
			// maximum record length for both 5-byte and 6-byte descriptors.
			return int(desc[2])<<8 | int(desc[3])
		}
	}
	return 0
}

func findFCPTag(data []byte, want byte, depth int) [][]byte {
	if depth > 8 || len(data) > 4096 {
		return nil
	}
	var out [][]byte
	for off := 0; off < len(data); {
		tag := data[off]
		off++
		if tag == 0x00 || tag == 0xFF {
			continue
		}
		if (tag&0x1F) == 0x1F || off >= len(data) {
			return out
		}
		length := int(data[off])
		off++
		if length&0x80 != 0 {
			octets := length & 0x7F
			if octets < 1 || octets > 2 || off+octets > len(data) {
				return out
			}
			length = 0
			for i := 0; i < octets; i++ {
				length = (length << 8) | int(data[off])
				off++
			}
		}
		if length > len(data)-off {
			return out
		}
		val := data[off : off+length]
		off += length
		if tag == want {
			out = append(out, val)
		}
		if tag&0x20 != 0 {
			out = append(out, findFCPTag(val, want, depth+1)...)
		}
	}
	return out
}

func decodeBCDDigits(raw []byte) (string, error) {
	var b strings.Builder
	for _, v := range raw {
		for _, nibble := range []byte{v & 0x0F, v >> 4} {
			if nibble == 0x0F {
				continue
			}
			if nibble > 9 {
				return "", errors.New("invalid BCD digit")
			}
			b.WriteByte('0' + nibble)
		}
	}
	if b.Len() == 0 {
		return "", errors.New("empty BCD value")
	}
	return b.String(), nil
}

func decodeTONNPIBCD(field []byte) (string, error) {
	if len(field) < 3 || field[0] == 0 || field[0] == 0xFF || int(field[0])+1 > len(field) {
		return "", errors.New("MSISDN field empty")
	}
	digits, err := decodeBCDDigits(field[2 : 1+int(field[0])])
	if err != nil {
		return "", err
	}
	if field[1]&0x70 == 0x10 {
		return "+" + digits, nil
	}
	return digits, nil
}

func decodeEFGIDHex(raw []byte) string {
	end := len(raw)
	for end > 0 && raw[end-1] == 0xFF {
		end--
	}
	if end == 0 {
		return ""
	}
	return strings.ToUpper(hex.EncodeToString(raw[:end]))
}

// decodeEFSPN decodes EF_SPN (0x6F46) per 3GPP TS 31.102 §4.2.12 and TS 31.101 Annex A.
func decodeEFSPN(raw []byte) string {
	if len(raw) <= 1 {
		return ""
	}
	data := raw[1:] // byte 0 is display condition
	end := len(data)
	for end > 0 && data[end-1] == 0xFF {
		end--
	}
	if end == 0 {
		return ""
	}
	payload := data[:end]
	switch payload[0] {
	case 0x80:
		if len(payload) < 3 {
			return ""
		}
		u16 := make([]uint16, 0, (len(payload)-1)/2)
		for i := 1; i+1 < len(payload); i += 2 {
			u16 = append(u16, uint16(payload[i])<<8|uint16(payload[i+1]))
		}
		return strings.TrimSpace(string(utf16.Decode(u16)))
	case 0x81:
		if len(payload) < 4 {
			return ""
		}
		n := int(payload[1])
		base := rune(payload[2]) << 7
		var b strings.Builder
		for i := 3; i < len(payload) && b.Len() < n; i++ {
			ch := payload[i]
			if ch&0x80 != 0 {
				b.WriteRune(base + rune(ch&0x7F))
			} else {
				b.WriteByte(ch)
			}
		}
		return strings.TrimSpace(b.String())
	case 0x82:
		if len(payload) < 5 {
			return ""
		}
		n := int(payload[1])
		base := rune(payload[2])<<8 | rune(payload[3])
		var b strings.Builder
		for i := 4; i < len(payload) && b.Len() < n; i++ {
			ch := payload[i]
			if ch&0x80 != 0 {
				b.WriteRune(base + rune(ch&0x7F))
			} else {
				b.WriteByte(ch)
			}
		}
		return strings.TrimSpace(b.String())
	default:
		var b strings.Builder
		for _, ch := range payload {
			if ch == 0xFF || ch == 0x00 {
				continue
			}
			if ch >= 0x20 && ch <= 0x7E {
				b.WriteByte(ch)
			}
		}
		return strings.TrimSpace(b.String())
	}
}
