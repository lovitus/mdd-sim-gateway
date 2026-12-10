package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/boa-z/vowifi-go/runtimehost/simauth"
	"github.com/damonto/euicc-go/apdu"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/mobilevowifi"
)

var (
	euiccInitAPDU              = []byte{0x80, 0xAA, 0x00, 0x00, 0x0A, 0xA9, 0x08, 0x81, 0x00, 0x82, 0x01, 0x01, 0x83, 0x01, 0x07}
	ErrEUICCApplicationMissing = errors.New("eUICC application not found")
)

// ApduTransport sends raw C-APDUs to the active local card and returns R-APDU bytes (including SW1 SW2).
type ApduTransport interface {
	Transmit(command []byte) ([]byte, error)
}

type apduStatusError struct {
	op  string
	sw1 byte
	sw2 byte
}

func (e *apduStatusError) Error() string {
	return fmt.Sprintf("%s: SIM status %02X%02X", e.op, e.sw1, e.sw2)
}

func exchangeAPDU(transport ApduTransport, command []byte) ([]byte, byte, byte, error) {
	if transport == nil {
		return nil, 0, 0, errors.New("APDU transport unavailable")
	}
	resp, err := transport.Transmit(command)
	if err != nil {
		return nil, 0, 0, err
	}
	if len(resp) < 2 {
		return nil, 0, 0, errors.New("short APDU response")
	}
	sw1, sw2 := resp[len(resp)-2], resp[len(resp)-1]
	if sw1 == 0x6C && len(command) >= 4 {
		corrected := append([]byte(nil), command...)
		switch {
		case len(corrected) == 4:
			// Case 1 (4-byte command) -> append Le=sw2 as 5th byte.
			corrected = append(corrected, sw2)
		case len(corrected) == 5:
			corrected[4] = sw2
		default:
			lc := int(corrected[4])
			if len(corrected) == 5+lc {
				corrected = append(corrected, sw2)
			} else if len(corrected) == 6+lc {
				corrected[len(corrected)-1] = sw2
			}
		}
		resp, err = transport.Transmit(corrected)
		if err != nil {
			return nil, 0, 0, err
		}
		if len(resp) < 2 {
			return nil, 0, 0, errors.New("short APDU response after 6C retry")
		}
		sw1, sw2 = resp[len(resp)-2], resp[len(resp)-1]
	}

	getRespCLA := command[0] & 0x03
	if command[0]&0x40 != 0 {
		getRespCLA = command[0] & 0x4F
	}
	var out []byte
	out = append(out, resp[:len(resp)-2]...)
	const maxChains = 64
	chain := 0
	for ; (sw1 == 0x61 || sw1 == 0x9F) && chain < maxChains; chain++ {
		if len(out) > 64*1024 {
			return nil, 0, 0, errors.New("APDU response exceeded 64 KiB")
		}
		next, err := transport.Transmit([]byte{getRespCLA, 0xC0, 0x00, 0x00, sw2})
		if err != nil {
			return nil, 0, 0, err
		}
		if len(next) < 2 {
			return nil, 0, 0, errors.New("short GET RESPONSE APDU")
		}
		out = append(out, next[:len(next)-2]...)
		sw1, sw2 = next[len(next)-2], next[len(next)-1]
	}
	if sw1 == 0x61 || sw1 == 0x9F {
		return nil, sw1, sw2, errors.New("APDU response chaining exceeded 64 chunks")
	}
	return out, sw1, sw2, nil
}

func isStatusOK(sw1, sw2 byte) bool {
	return sw1 == 0x90 && sw2 == 0x00
}

func isStatusSelectOK(sw1, sw2 byte) bool {
	return isStatusOK(sw1, sw2) || sw1 == 0x62 || sw1 == 0x63
}

// euiccCardChannel adapts ApduTransport to euicc-go's apdu.SmartCardChannel.
type euiccCardChannel struct {
	transport ApduTransport
	channel   byte
}

func (c *euiccCardChannel) Connect() error {
	resp, err := c.Transmit(euiccInitAPDU)
	if err != nil {
		return err
	}
	if len(resp) < 2 {
		return errors.New("short eUICC init response")
	}
	sw1, sw2 := resp[len(resp)-2], resp[len(resp)-1]
	if sw1 == 0x90 && sw2 == 0x00 || sw1 == 0x61 {
		return nil
	}
	if sw1 == 0x6A && sw2 == 0x82 {
		return ErrEUICCApplicationMissing
	}
	return fmt.Errorf("initialize eUICC failed: %02X%02X", sw1, sw2)
}

func (c *euiccCardChannel) Disconnect() error { return nil }

func (c *euiccCardChannel) OpenLogicalChannel(aid []byte) (byte, error) {
	resp, err := c.Transmit([]byte{0x00, 0x70, 0x00, 0x00, 0x01})
	if err != nil {
		return 0, err
	}
	if len(resp) < 3 || resp[len(resp)-2] != 0x90 || resp[len(resp)-1] != 0x00 || resp[0] == 0 || resp[0] > 19 {
		return 0, fmt.Errorf("open eUICC logical channel: %X", resp)
	}
	logical := resp[0]
	cla := logical
	if logical >= 4 {
		cla = 0x40 | (logical - 4)
	}
	cmd := append([]byte{cla, 0xA4, 0x04, 0x00, byte(len(aid))}, aid...)
	selected, err := c.Transmit(cmd)
	if err != nil {
		_ = c.closeLogicalChannel(logical)
		return 0, err
	}
	if len(selected) < 2 {
		_ = c.closeLogicalChannel(logical)
		return 0, errors.New("short eUICC SELECT response")
	}
	sw1, sw2 := selected[len(selected)-2], selected[len(selected)-1]
	if !(sw1 == 0x90 && sw2 == 0x00 || sw1 == 0x61) {
		_ = c.closeLogicalChannel(logical)
		if sw1 == 0x6A && sw2 == 0x82 {
			return 0, ErrEUICCApplicationMissing
		}
		return 0, fmt.Errorf("select eUICC AID: %02X%02X", sw1, sw2)
	}
	c.channel = logical
	return logical, nil
}

func (c *euiccCardChannel) Transmit(command []byte) ([]byte, error) {
	if c.transport == nil {
		return nil, errors.New("APDU transport unavailable")
	}
	return c.transport.Transmit(append([]byte(nil), command...))
}

func (c *euiccCardChannel) CloseLogicalChannel(logical byte) error {
	if logical == 0 || logical != c.channel {
		return errors.New("invalid eUICC logical channel")
	}
	err := c.closeLogicalChannel(logical)
	if err == nil {
		c.channel = 0
	}
	return err
}

func (c *euiccCardChannel) closeLogicalChannel(logical byte) error {
	resp, err := c.Transmit([]byte{0x00, 0x70, 0x80, logical, 0x00})
	if err != nil {
		return err
	}
	if len(resp) < 2 || resp[len(resp)-2] != 0x90 || resp[len(resp)-1] != 0x00 {
		return fmt.Errorf("close eUICC logical channel: %X", resp)
	}
	return nil
}

var _ apdu.SmartCardChannel = (*euiccCardChannel)(nil)

// localSIMAKA implements mobilevowifi.SIMAKAAuthenticator over ApduTransport.
type localSIMAKA struct {
	mu        sync.Mutex
	transport ApduTransport
}

func newLocalSIMAKA(transport ApduTransport) *localSIMAKA {
	return &localSIMAKA{transport: transport}
}

func (a *localSIMAKA) AuthenticateAKA(app string, rand16, autn16 []byte) (mobilevowifi.AKAResult, error) {
	if a == nil || a.transport == nil {
		return mobilevowifi.AKAResult{}, errors.New("SIM APDU transport unavailable")
	}
	if len(rand16) != 16 || len(autn16) != 16 {
		return mobilevowifi.AKAResult{}, errors.New("invalid AKA challenge length")
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := selectSIMApplication(a.transport, strings.ToLower(strings.TrimSpace(app))); err != nil {
		return mobilevowifi.AKAResult{}, err
	}

	apduCmd := make([]byte, 39)
	apduCmd[1] = 0x88
	apduCmd[3] = 0x81
	apduCmd[4] = 34
	apduCmd[5] = 16
	copy(apduCmd[6:22], rand16)
	apduCmd[22] = 16
	copy(apduCmd[23:39], autn16)

	data, sw1, sw2, err := exchangeAPDU(a.transport, apduCmd)
	if err != nil {
		return mobilevowifi.AKAResult{}, err
	}
	if !isStatusOK(sw1, sw2) && sw1 == 0x67 {
		// Retry with trailing Le=0x00 for cards expecting case-4 APDU.
		data, sw1, sw2, err = exchangeAPDU(a.transport, append(apduCmd, 0x00))
		if err != nil {
			return mobilevowifi.AKAResult{}, err
		}
	}
	parsed, parseErr := simauth.ParseUSIMAuthResponse(data, sw1, sw2)
	return mobilevowifi.AKAResult{
		RES:  parsed.RES,
		CK:   parsed.CK,
		IK:   parsed.IK,
		AUTS: parsed.AUTS,
	}, parseErr
}
