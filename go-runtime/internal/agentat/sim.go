package agentat

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	usimAID = "A0000000871002"
	isimAID = "A0000000871004"
)

var (
	cchoResponse            = regexp.MustCompile(`(?im)^\s*\+CCHO:\s*(\d+)\s*$`)
	cchoPartialPattern      = regexp.MustCompile(`(?i)\+CCHO:\s*(\d+)`)
	cglaResponse            = regexp.MustCompile(`(?im)^\s*\+CGLA:\s*(\d+)\s*,\s*(?:"([0-9a-fA-F]*)"|([0-9a-fA-F]+))\s*$`)
	csimResponse            = regexp.MustCompile(`(?im)^\s*\+CSIM:\s*(\d+)\s*,\s*(?:"([0-9a-fA-F]*)"|([0-9a-fA-F]+))\s*$`)
	errEmptySIMAPDUResponse = errors.New("modem returned an empty SIM APDU response")
)

type SIMAKAResult struct {
	Body []byte
	SW1  byte
	SW2  byte
}

// AuthenticateAKA owns the AT port for the complete logical-channel
// transaction. Only SELECT-by-AID, one fixed 3GPP AUTHENTICATE APDU and bounded
// status recovery are possible; callers cannot supply raw AT or APDU.
func (owner *Owner) AuthenticateAKA(ctx context.Context, application string, rand16, autn16 []byte) (result SIMAKAResult, err error) {
	if len(rand16) != 16 || len(autn16) != 16 {
		return SIMAKAResult{}, errors.New("modem SIM AKA is unavailable")
	}
	app := strings.ToLower(strings.TrimSpace(application))
	if app != "usim" && app != "isim" {
		return SIMAKAResult{}, errors.New("unsupported modem SIM AKA application")
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !owner.capabilities.SIMAPDU || owner.port == nil {
		return SIMAKAResult{}, errors.New("modem SIM AKA is unavailable")
	}
	channel, err := owner.openSIMLogicalChannelLocked(ctx, app)
	if err != nil {
		return SIMAKAResult{}, fmt.Errorf("open SIM logical channel: %w", err)
	}
	defer func() {
		if closeErr := owner.closeSIMLogicalChannelLocked(channel); closeErr != nil {
			result = SIMAKAResult{}
			err = errors.Join(err, closeErr)
		}
	}()

	auth := make([]byte, 0, 40)
	auth = append(auth, 0x00, 0x88, 0x00, 0x81, 0x22, 0x10)
	auth = append(auth, rand16...)
	auth = append(auth, 0x10)
	auth = append(auth, autn16...)
	result, err = owner.transmitAPDULocked(ctx, channel, auth)
	if shouldRetryAKAWithLe0(result, err, owner.poisoned, ctx.Err()) {
		authWithLe := append(append([]byte(nil), auth...), 0x00)
		result, err = owner.transmitAPDULocked(ctx, channel, authWithLe)
	}
	return result, err
}

func shouldRetryAKAWithLe0(result SIMAKAResult, err error, poisoned bool, ctxErr error) bool {
	if poisoned || ctxErr != nil {
		return false
	}
	if errors.Is(err, errEmptySIMAPDUResponse) {
		return true
	}
	if err != nil {
		return false
	}
	if result.SW1 == 0x67 && result.SW2 == 0x00 {
		return true
	}
	return result.SW1 == 0x90 && result.SW2 == 0x00 && len(result.Body) == 0
}

func (owner *Owner) openSIMLogicalChannelLocked(ctx context.Context, application string) (int, error) {
	prefix := usimAID
	switch strings.ToLower(strings.TrimSpace(application)) {
	case "usim":
	case "isim":
		prefix = isimAID
	default:
		return 0, errors.New("unsupported modem SIM application")
	}

	tryOpen := func(aid string) (int, bool, error) {
		open, err := owner.exchangeLocked(ctx, `AT+CCHO="`+aid+`"`, 3*time.Second)
		if err != nil {
			return 0, false, err
		}
		match := cchoResponse.FindSubmatch(open)
		if len(match) != 2 {
			owner.cleanupMalformedCCHOLocked(open)
			return 0, true, errors.New("modem omitted logical channel identity")
		}
		channel, parseErr := strconv.Atoi(string(match[1]))
		if parseErr != nil || channel < 1 || channel > 19 {
			owner.cleanupMalformedCCHOLocked(open)
			return 0, true, errors.New("modem returned an invalid logical channel")
		}
		return channel, false, nil
	}

	if owner.cachedCardID != "" && owner.efDirCardID == owner.cachedCardID && len(owner.efDirAIDs) > 0 {
		for _, aid := range matchingFullAIDs(owner.efDirAIDs, prefix) {
			channel, fatal, err := tryOpen(aid)
			if err == nil {
				return channel, nil
			}
			if fatal || owner.poisoned || ctx.Err() != nil {
				return 0, err
			}
		}
		// Cached full AID(s) failed cleanly; invalidate and fall through to re-probe.
		owner.efDirCardID = ""
		owner.efDirAIDs = nil
	}

	channel, fatal, err := tryOpen(prefix)
	if err == nil {
		return channel, nil
	}
	if fatal || owner.poisoned || ctx.Err() != nil {
		return 0, err
	}

	aids, dirErr := owner.readEFDIRLocked(ctx)
	if dirErr != nil || len(aids) == 0 {
		return 0, err
	}
	for _, aid := range matchingFullAIDs(aids, prefix) {
		channel, fatal, openErr := tryOpen(aid)
		if openErr == nil {
			return channel, nil
		}
		if fatal || owner.poisoned || ctx.Err() != nil {
			return 0, openErr
		}
		err = openErr
	}
	return 0, err
}

func (owner *Owner) cleanupMalformedCCHOLocked(open []byte) {
	if !owner.poisoned {
		if partial := cchoPartialPattern.FindSubmatch(open); len(partial) == 2 {
			if ch, err := strconv.Atoi(string(partial[1])); err == nil && ch >= 1 && ch <= 19 {
				closeContext, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				_, _ = owner.exchangeLocked(closeContext, fmt.Sprintf("AT+CCHC=%d", ch), 500*time.Millisecond)
				cancel()
			}
		}
	}
	owner.poisoned = true
}

func (owner *Owner) closeSIMLogicalChannelLocked(channel int) error {
	if owner.poisoned {
		return errors.New("close SIM logical channel: AT control port is poisoned")
	}
	closeContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, closeErr := owner.exchangeLocked(closeContext, fmt.Sprintf("AT+CCHC=%d", channel), 2*time.Second)
	cancel()
	if closeErr != nil {
		owner.poisoned = true
		return fmt.Errorf("close SIM logical channel: %w", closeErr)
	}
	return nil
}

func matchingFullAIDs(aids []string, prefix string) []string {
	var matches []string
	seen := make(map[string]struct{}, len(aids))
	for _, aid := range aids {
		if strings.HasPrefix(aid, prefix) && aid != prefix {
			if _, ok := seen[aid]; !ok {
				seen[aid] = struct{}{}
				matches = append(matches, aid)
			}
		}
	}
	return matches
}

func (owner *Owner) readEFDIRLocked(ctx context.Context) ([]string, error) {
	mf, err := owner.transmitCSIMLocked(ctx, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x3F, 0x00, 0x00})
	if err != nil || mf.SW1 != 0x90 || mf.SW2 != 0x00 {
		if err == nil {
			err = errors.New("select MF failed")
		}
		return nil, err
	}
	dir, err := owner.transmitCSIMLocked(ctx, []byte{0x00, 0xA4, 0x00, 0x04, 0x02, 0x2F, 0x00, 0x00})
	if err != nil || dir.SW1 != 0x90 || dir.SW2 != 0x00 {
		if err == nil {
			err = errors.New("select EF_DIR failed")
		}
		return nil, err
	}
	var aids []string
	seen := make(map[string]struct{})
	for record := 1; record <= 32; record++ {
		rec, err := owner.transmitCSIMLocked(ctx, []byte{0x00, 0xB2, byte(record), 0x04, 0x00})
		if err != nil || rec.SW1 != 0x90 || rec.SW2 != 0x00 {
			break
		}
		for _, rawAID := range findEFDIRTLVValues(rec.Body, 0x4F) {
			if len(rawAID) > 0 && len(rawAID) <= 16 {
				aidHex := strings.ToUpper(hex.EncodeToString(rawAID))
				if _, ok := seen[aidHex]; !ok {
					seen[aidHex] = struct{}{}
					aids = append(aids, aidHex)
				}
			}
		}
	}
	if owner.cachedCardID != "" && len(aids) > 0 {
		owner.efDirCardID = owner.cachedCardID
		owner.efDirAIDs = append([]string(nil), aids...)
	}
	return aids, nil
}

func findEFDIRTLVValues(data []byte, wanted byte) [][]byte {
	var values [][]byte
	for offset := 0; offset < len(data); {
		tag := data[offset]
		if tag == 0x00 || tag == 0xFF {
			offset++
			continue
		}
		if offset+2 > len(data) {
			break
		}
		offset++
		length := int(data[offset])
		offset++
		if length&0x80 != 0 {
			count := length & 0x7F
			if count == 0 || count > 2 || offset+count > len(data) {
				break
			}
			length = 0
			for index := 0; index < count; index++ {
				length = length<<8 | int(data[offset+index])
			}
			offset += count
		}
		if length < 0 || offset+length > len(data) {
			break
		}
		value := data[offset : offset+length]
		if tag == wanted {
			values = append(values, append([]byte(nil), value...))
		}
		if tag&0x20 != 0 || tag == 0x61 || tag == 0x62 {
			values = append(values, findEFDIRTLVValues(value, wanted)...)
		}
		offset += length
	}
	return values
}

func (owner *Owner) transmitCSIMLocked(ctx context.Context, command []byte) (SIMAKAResult, error) {
	return owner.transmitWithRecoveryLocked(ctx, command, owner.transmitCSIMOnceLocked)
}

func (owner *Owner) transmitCSIMOnceLocked(ctx context.Context, command []byte) (SIMAKAResult, error) {
	if len(command) < 4 || len(command) > 255 {
		return SIMAKAResult{}, errors.New("invalid typed SIM CSIM APDU operation")
	}
	wire := strings.ToUpper(hex.EncodeToString(command))
	output, err := owner.exchangeLocked(ctx, fmt.Sprintf(`AT+CSIM=%d,"%s"`, len(wire), wire), 3*time.Second)
	if err != nil {
		return SIMAKAResult{}, err
	}
	return parseHexAPDUResponse(csimResponse, output)
}

func (owner *Owner) transmitAPDULocked(ctx context.Context, channel int, command []byte) (SIMAKAResult, error) {
	return owner.transmitWithRecoveryLocked(ctx, command, func(ctx context.Context, cmd []byte) (SIMAKAResult, error) {
		return owner.transmitAPDUOnceLocked(ctx, channel, cmd)
	})
}

func (owner *Owner) transmitWithRecoveryLocked(
	ctx context.Context,
	command []byte,
	once func(context.Context, []byte) (SIMAKAResult, error),
) (SIMAKAResult, error) {
	response, err := once(ctx, command)
	if err != nil {
		return SIMAKAResult{}, err
	}
	if response.SW1 == 0x6C {
		corrected := append([]byte(nil), command...)
		if len(corrected) == 5 || (len(corrected) > 5 && len(corrected) == 6+int(corrected[4])) {
			corrected[len(corrected)-1] = response.SW2
		} else {
			corrected = append(corrected, response.SW2)
		}
		response, err = once(ctx, corrected)
		if err != nil {
			return SIMAKAResult{}, err
		}
	}
	body := append([]byte(nil), response.Body...)
	for count := 0; (response.SW1 == 0x61 || response.SW1 == 0x9F) && count < 4; count++ {
		response, err = once(ctx, []byte{0x00, 0xC0, 0x00, 0x00, response.SW2})
		if err != nil {
			return SIMAKAResult{}, err
		}
		body = append(body, response.Body...)
	}
	response.Body = body
	return response, nil
}

func (owner *Owner) transmitAPDUOnceLocked(ctx context.Context, channel int, command []byte) (SIMAKAResult, error) {
	if channel < 1 || channel > 19 || len(command) < 4 || len(command) > 255 {
		return SIMAKAResult{}, errors.New("invalid typed SIM APDU operation")
	}
	wire := strings.ToUpper(hex.EncodeToString(command))
	output, err := owner.exchangeLocked(ctx, fmt.Sprintf(`AT+CGLA=%d,%d,"%s"`, channel, len(wire), wire), 3*time.Second)
	if err != nil {
		return SIMAKAResult{}, err
	}
	return parseHexAPDUResponse(cglaResponse, output)
}

func parseHexAPDUResponse(pattern *regexp.Regexp, output []byte) (SIMAKAResult, error) {
	match := pattern.FindSubmatch(output)
	if len(match) != 4 {
		return SIMAKAResult{}, errors.New("modem omitted SIM APDU response")
	}
	declared, parseErr := strconv.Atoi(string(match[1]))
	hexValue := string(match[2])
	if hexValue == "" {
		hexValue = string(match[3])
	}
	if parseErr != nil || declared != len(hexValue) || len(hexValue)%2 != 0 {
		return SIMAKAResult{}, errors.New("modem returned an invalid SIM APDU length")
	}
	if len(hexValue) == 0 {
		return SIMAKAResult{}, errEmptySIMAPDUResponse
	}
	if len(hexValue) < 4 {
		return SIMAKAResult{}, errors.New("modem returned an invalid SIM APDU length")
	}
	raw, decodeErr := hex.DecodeString(hexValue)
	if decodeErr != nil {
		return SIMAKAResult{}, errors.New("modem returned invalid SIM APDU hex")
	}
	return SIMAKAResult{Body: append([]byte(nil), raw[:len(raw)-2]...), SW1: raw[len(raw)-2], SW2: raw[len(raw)-1]}, nil
}
