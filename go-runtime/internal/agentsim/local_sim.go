package agentsim

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

// ErrReaderSessionBusy indicates a card operation is already executing on the
// target reader session and handoff must wait or fail closed.
var ErrReaderSessionBusy = errors.New("reader card operation is active")

// LocalSIMIdentity contains typed offline USIM/ISIM identity and service table
// facts read via one short WinSCard transaction inside agentsim.Manager.
type LocalSIMIdentity struct {
	ReaderName        string   `json:"reader_name,omitempty"`
	SessionGeneration string   `json:"session_generation,omitempty"`
	ICCID             string   `json:"iccid,omitempty"`
	IMSI              string   `json:"imsi,omitempty"`
	MCC               string   `json:"mcc,omitempty"`
	MNC               string   `json:"mnc,omitempty"`
	MSISDN            string   `json:"msisdn,omitempty"`
	SMSC              string   `json:"smsc,omitempty"`
	SPN               string   `json:"ef_spn,omitempty"`
	GID1              string   `json:"ef_gid1,omitempty"`
	GID2              string   `json:"ef_gid2,omitempty"`
	IMPI              string   `json:"impi,omitempty"`
	IMPU              []string `json:"impu,omitempty"`
	IMSDomain         string   `json:"ims_domain,omitempty"`
	USTEPDGSelection  bool     `json:"ust_epdg_selection"`
	USTIMSConfig      bool     `json:"ust_ims_config"`
	ISTPCSCF          bool     `json:"ist_pcscf"`
	ISTSMSSupported   bool     `json:"ist_sms_supported"`
	ISTIMSConfig      bool     `json:"ist_ims_config"`
	PINRequired       bool     `json:"pin_required,omitempty"`
	ErrorCode         string   `json:"error_code,omitempty"`
}

// FindSessionByReader returns the active session snapshot for readerName if any.
func (manager *Manager) FindSessionByReader(readerName string) (SessionView, bool) {
	if manager == nil || strings.TrimSpace(readerName) == "" {
		return SessionView{}, false
	}
	for _, view := range manager.Sessions() {
		if view.ReaderName == readerName {
			return view, true
		}
	}
	return SessionView{}, false
}

// EIDsForReader returns all currently known secure-element EIDs attached to readerName.
func (manager *Manager) EIDsForReader(readerName string) []string {
	if manager == nil || strings.TrimSpace(readerName) == "" {
		return nil
	}
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	var eids []string
	seen := map[string]struct{}{}
	for _, current := range manager.sessions {
		if current.readerName != readerName || !current.active.Load() {
			continue
		}
		for _, slot := range current.secureElements {
			if slot.fact != nil && slot.fact.EID != "" {
				if _, ok := seen[slot.fact.EID]; !ok {
					seen[slot.fact.EID] = struct{}{}
					eids = append(eids, slot.fact.EID)
				}
			}
		}
	}
	return eids
}

// CheckReaderIdle verifies that readerName has no in-flight card operation,
// no pending profile refresh, and no active or persisted uncertain eUICC download.
func (manager *Manager) CheckReaderIdle(readerName string) error {
	if manager == nil {
		return nil
	}
	manager.mu.RLock()
	if manager.refreshExpected[readerName] != "" {
		manager.mu.RUnlock()
		return errors.New("card refresh is pending")
	}
	for closing := range manager.closing {
		if closing.readerName == readerName {
			manager.mu.RUnlock()
			return ErrReaderSessionBusy
		}
	}
	var matches []*session
	var eids []string
	for _, current := range manager.sessions {
		if current.readerName == readerName {
			matches = append(matches, current)
			for _, slot := range current.secureElements {
				if slot.fact != nil && slot.fact.EID != "" {
					eids = append(eids, slot.fact.EID)
				}
			}
		}
	}
	manager.mu.RUnlock()

	for _, eid := range eids {
		unresolved, err := manager.HasUnresolvedDownload(eid)
		if err != nil {
			return errors.New("eUICC download state unavailable")
		}
		if unresolved {
			return errors.New("eUICC download is active or uncertain")
		}
	}
	for _, current := range matches {
		if !current.operation.TryLock() {
			return ErrReaderSessionBusy
		}
		current.operation.Unlock()
	}
	return nil
}

// DrainAndDisconnectReader closes new admission on the active card session for
// readerName, waits up to ctx for any in-flight card operation to finish (or
// returns ErrReaderSessionBusy if blocked past ctx), disconnects the physical
// PC/SC card handle (optionally unpowering), waits until card.Close() finishes,
// and propagates any physical disconnect error.
func (manager *Manager) DrainAndDisconnectReader(ctx context.Context, readerName string, unpower bool) error {
	if manager == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	manager.mu.RLock()
	var targets []*session
	for _, current := range manager.sessions {
		if current.readerName == readerName {
			targets = append(targets, current)
		}
	}
	for closing := range manager.closing {
		if closing.readerName == readerName {
			targets = append(targets, closing)
		}
	}
	manager.mu.RUnlock()
	if len(targets) == 0 {
		return nil
	}
	for _, target := range targets {
		if err := drainAndDisconnectSession(ctx, target, unpower); err != nil {
			return err
		}
	}
	return nil
}

func drainAndDisconnectSession(ctx context.Context, target *session, unpower bool) error {
	if target == nil {
		return nil
	}
	// Mark inactive immediately so no newly arrived operation can start after
	// an in-flight operation releases target.operation.
	target.active.Store(false)
	acquired := false
	for !acquired {
		if target.operation.TryLock() {
			acquired = true
			break
		}
		select {
		case <-target.closed:
			return target.getCloseErr()
		case <-ctx.Done():
			return ErrReaderSessionBusy
		case <-time.After(10 * time.Millisecond):
		}
	}
	closedCh := target.closed
	target.invalidateLocked(unpower)
	target.operation.Unlock()
	if closedCh == nil {
		return target.getCloseErr()
	}
	select {
	case <-closedCh:
		return target.getCloseErr()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReadLocalSIMIdentity executes one short WinSCard transaction on the exact
// live reader session to read offline USIM/ISIM identity and service table EFs.
func (manager *Manager) ReadLocalSIMIdentity(ctx context.Context, readerName, generation string) (LocalSIMIdentity, error) {
	if manager == nil {
		return LocalSIMIdentity{ErrorCode: "reader_unavailable"}, errors.New("SIM manager unavailable")
	}
	manager.mu.RLock()
	var current *session
	if generation != "" {
		cand := manager.sessions[generation]
		if cand != nil && (readerName == "" || cand.readerName == readerName) {
			current = cand
		}
	} else {
		for _, cand := range manager.sessions {
			if cand.readerName == readerName && cand.active.Load() {
				current = cand
				break
			}
		}
	}
	manager.mu.RUnlock()
	if current == nil || !current.active.Load() {
		return LocalSIMIdentity{ErrorCode: "card_session_replaced"}, errors.New("reader session unavailable or replaced")
	}
	current.operation.Lock()
	defer current.operation.Unlock()
	if !current.active.Load() || current.ctx.Err() != nil {
		return LocalSIMIdentity{ErrorCode: "card_session_replaced"}, errors.New("reader session replaced")
	}
	if err := ctx.Err(); err != nil {
		return LocalSIMIdentity{ErrorCode: "operation_canceled"}, err
	}
	if err := current.card.BeginTransaction(); err != nil {
		return LocalSIMIdentity{ErrorCode: "pcsc_transaction_failed"}, err
	}
	out, readErr := readLocalSIMIdentityInTx(ctx, current.card)
	endErr := current.card.EndTransaction()
	if endErr != nil {
		current.invalidateLocked(true)
		return LocalSIMIdentity{ErrorCode: "pcsc_transaction_release_failed"}, endErr
	}
	out.ReaderName = current.readerName
	out.SessionGeneration = current.generation
	if out.ICCID == "" {
		out.ICCID = current.cardID
	}
	return out, readErr
}

func readLocalSIMIdentityInTx(ctx context.Context, card Card) (LocalSIMIdentity, error) {
	var out LocalSIMIdentity
	if iccid, err := readICCID(ctx, card); err == nil {
		out.ICCID = iccid
	}
	if err := selectApplication(ctx, card, agentlink.AKAApplicationUSIM); err != nil {
		out.ErrorCode = "reader_sim_application_unavailable"
		return out, err
	}
	imsiRaw, err := readTransparentEF(ctx, card, 0x6F07, 9)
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
	imsi, err := decodeIMSI(imsiRaw)
	if err != nil {
		out.ErrorCode = "reader_sim_imsi_invalid"
		return out, err
	}
	out.IMSI = imsi
	out.MCC = imsi[:3]
	if adRaw, adErr := readTransparentEF(ctx, card, 0x6FAD, 4); adErr == nil {
		if mncLen, ok := mncLengthFromAD(adRaw); ok && len(imsi) >= 3+mncLen {
			out.MNC = imsi[3 : 3+mncLen]
		}
	}
	if out.MNC == "" && len(imsi) >= 5 {
		out.MNC = imsi[3:5]
		out.ErrorCode = "reader_sim_mnc_length_fallback"
	}
	if msisdn, err := readEFMSISDN(ctx, card); err == nil {
		out.MSISDN = msisdn
	}
	if smsc, err := readSMSP(ctx, card); err == nil {
		out.SMSC = smsc
	}
	if spnRaw, err := readTransparentEFAutoLen(ctx, card, 0x6F46); err == nil {
		out.SPN = decodeEFSPN(spnRaw)
	}
	if gid1Raw, err := readTransparentEFAutoLen(ctx, card, 0x6F3E); err == nil {
		out.GID1 = decodeEFGIDHex(gid1Raw)
	}
	if gid2Raw, err := readTransparentEFAutoLen(ctx, card, 0x6F3F); err == nil {
		out.GID2 = decodeEFGIDHex(gid2Raw)
	}
	if ust, err := readTransparentEFAutoLen(ctx, card, 0x6F38); err == nil {
		out.USTEPDGSelection = serviceBitmapEnabled(ust, 87)
		out.USTIMSConfig = serviceBitmapEnabled(ust, 95)
	}
	if out.SMSC == "" {
		if selectMFFile(ctx, card, 0x3F00) == nil && selectMFFile(ctx, card, 0x7F10) == nil {
			if smsc, err := readSMSP(ctx, card); err == nil {
				out.SMSC = smsc
			}
		}
	}
	// Best-effort ISIM EF discovery.
	if err := selectApplication(ctx, card, agentlink.AKAApplicationISIM); err == nil {
		if ist, istErr := readTransparentEFAutoLen(ctx, card, 0x6F07); istErr == nil {
			out.ISTPCSCF = serviceBitmapEnabled(ist, 1)
			out.ISTSMSSupported = serviceBitmapEnabled(ist, 6)
			out.ISTIMSConfig = serviceBitmapEnabled(ist, 7)
		}
		if raw, e := readTransparentEFAutoLen(ctx, card, 0x6F02); e == nil {
			out.IMPI = decodeISIMIdentityString(raw)
		}
		if raw, e := readTransparentEFAutoLen(ctx, card, 0x6F03); e == nil {
			out.IMSDomain = decodeISIMIdentityString(raw)
		}
		if records, e := readLinearFixedEFAll(ctx, card, 0x6F04, 8); e == nil {
			for _, rec := range records {
				if uri := decodeISIMIdentityString(rec); uri != "" {
					out.IMPU = append(out.IMPU, uri)
				}
			}
		}
	}
	return out, nil
}

func selectMFFile(ctx context.Context, card Card, fileID uint16) error {
	resp, err := exchange(ctx, card, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, byte(fileID >> 8), byte(fileID), 0x00})
	if err != nil {
		return err
	}
	if !resp.success() {
		return &apduStatusError{"select file", resp.sw1, resp.sw2}
	}
	return nil
}

func readTransparentEFAutoLen(ctx context.Context, card Card, fileID uint16) ([]byte, error) {
	selected, err := exchange(ctx, card, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, byte(fileID >> 8), byte(fileID), 0x00})
	if err != nil {
		return nil, err
	}
	if !selected.success() {
		return nil, &apduStatusError{"select transparent EF", selected.sw1, selected.sw2}
	}
	size := transparentFileSizeFromFCP(selected.body)
	if size <= 0 || size > 255 {
		size = 64
	}
	read, err := exchange(ctx, card, []byte{0x00, 0xB0, 0x00, 0x00, byte(size)})
	if err != nil {
		return nil, err
	}
	if !read.success() {
		return nil, &apduStatusError{"read transparent EF", read.sw1, read.sw2}
	}
	return append([]byte(nil), read.body...), nil
}

func transparentFileSizeFromFCP(fcp []byte) int {
	for _, sz := range findTLVValues(fcp, 0x80) {
		if len(sz) == 2 {
			return int(sz[0])<<8 | int(sz[1])
		}
		if len(sz) == 1 {
			return int(sz[0])
		}
	}
	return 0
}

func readEFMSISDN(ctx context.Context, card Card) (string, error) {
	records, err := readLinearFixedEFAll(ctx, card, 0x6F40, 4)
	if err != nil {
		return "", err
	}
	for _, rec := range records {
		if len(rec) < 14 {
			continue
		}
		alphaLen := len(rec) - 14
		if num, decErr := decodeTONBCD(rec[alphaLen : alphaLen+12]); decErr == nil && num != "" {
			return num, nil
		}
	}
	return "", errors.New("EF_MSISDN empty")
}

func readLinearFixedEFAll(ctx context.Context, card Card, fileID uint16, maxRecords int) ([][]byte, error) {
	selected, err := exchange(ctx, card, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, byte(fileID >> 8), byte(fileID), 0x00})
	if err != nil {
		return nil, err
	}
	if !selected.success() {
		return nil, &apduStatusError{"select linear fixed EF", selected.sw1, selected.sw2}
	}
	recLen := linearFixedRecordLength(selected.body)
	if recLen <= 0 || recLen > 255 {
		return nil, errors.New("invalid linear-fixed record length")
	}
	var out [][]byte
	for idx := 1; idx <= maxRecords; idx++ {
		rec, readErr := exchange(ctx, card, []byte{0x00, 0xB2, byte(idx), 0x04, byte(recLen)})
		if readErr != nil || !rec.success() {
			break
		}
		out = append(out, append([]byte(nil), rec.body...))
	}
	if len(out) == 0 {
		return nil, errors.New("no linear-fixed records read")
	}
	return out, nil
}

func decodeEFSPN(raw []byte) string {
	if len(raw) < 2 {
		return ""
	}
	nameBytes := raw[1:]
	for len(nameBytes) > 0 && nameBytes[len(nameBytes)-1] == 0xFF {
		nameBytes = nameBytes[:len(nameBytes)-1]
	}
	if len(nameBytes) == 0 {
		return ""
	}
	if nameBytes[0] == 0x80 && len(nameBytes) >= 3 {
		u16 := make([]uint16, 0, (len(nameBytes)-1)/2)
		for i := 1; i+1 < len(nameBytes); i += 2 {
			val := uint16(nameBytes[i])<<8 | uint16(nameBytes[i+1])
			if val == 0xFFFF {
				break
			}
			u16 = append(u16, val)
		}
		return strings.TrimSpace(string(utf16.Decode(u16)))
	}
	var b strings.Builder
	for _, c := range nameBytes {
		if c >= 0x20 && c <= 0x7E {
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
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

func serviceBitmapEnabled(table []byte, serviceNumber int) bool {
	if serviceNumber <= 0 {
		return false
	}
	byteIdx := (serviceNumber - 1) / 8
	bitIdx := uint((serviceNumber - 1) % 8)
	if byteIdx >= len(table) {
		return false
	}
	return (table[byteIdx] & (1 << bitIdx)) != 0
}

func decodeISIMIdentityString(raw []byte) string {
	trimmed := raw
	for len(trimmed) > 0 && trimmed[len(trimmed)-1] == 0xFF {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if len(trimmed) < 2 {
		return ""
	}
	if trimmed[0] == 0x80 {
		length := int(trimmed[1])
		if length > 0 && 2+length <= len(trimmed) {
			return strings.TrimSpace(string(trimmed[2 : 2+length]))
		}
	}
	var b strings.Builder
	for _, c := range trimmed {
		if c >= 0x20 && c <= 0x7E {
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}
