package telephony

import (
	"errors"
	"strings"
	"testing"
)

func TestIdentifierConstructorsAndValidation(t *testing.T) {
	maxValid := strings.Repeat("a", MaxIDLength)
	tooLong := strings.Repeat("a", MaxIDLength+1)

	cases := []struct {
		name  string
		raw   string
		valid bool
	}{
		{name: "simple", raw: "op-123_abc.45:6", valid: true},
		{name: "min_length", raw: "x", valid: true},
		{name: "max_length", raw: maxValid, valid: true},
		{name: "empty", raw: "", valid: false},
		{name: "too_long", raw: tooLong, valid: false},
		{name: "space", raw: "op 123", valid: false},
		{name: "slash", raw: "op/123", valid: false},
		{name: "newline", raw: "op-1\n", valid: false},
		{name: "non_ascii", raw: "op-é", valid: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, reqErr := NewRequestID(tc.raw)
			op, opErr := NewOperationID(tc.raw)
			call, callErr := NewCallID(tc.raw)
			msg, msgErr := NewMessageID(tc.raw)
			ms, msErr := NewMediaSessionID(tc.raw)

			if tc.valid {
				if reqErr != nil || req.String() != tc.raw {
					t.Fatalf("NewRequestID(%q) = (%q, %v)", tc.raw, req, reqErr)
				}
				if opErr != nil || op.String() != tc.raw {
					t.Fatalf("NewOperationID(%q) = (%q, %v)", tc.raw, op, opErr)
				}
				if callErr != nil || call.String() != tc.raw {
					t.Fatalf("NewCallID(%q) = (%q, %v)", tc.raw, call, callErr)
				}
				if msgErr != nil || msg.String() != tc.raw {
					t.Fatalf("NewMessageID(%q) = (%q, %v)", tc.raw, msg, msgErr)
				}
				if msErr != nil || ms.String() != tc.raw {
					t.Fatalf("NewMediaSessionID(%q) = (%q, %v)", tc.raw, ms, msErr)
				}
				return
			}

			if !errors.Is(reqErr, ErrInvalidID) || !errors.Is(reqErr, ErrInvalidRequestID) {
				t.Fatalf("NewRequestID(%q) err = %v, want ErrInvalidRequestID", tc.raw, reqErr)
			}
			if !errors.Is(opErr, ErrInvalidID) || !errors.Is(opErr, ErrInvalidOperationID) {
				t.Fatalf("NewOperationID(%q) err = %v, want ErrInvalidOperationID", tc.raw, opErr)
			}
			if !errors.Is(callErr, ErrInvalidID) || !errors.Is(callErr, ErrInvalidCallID) {
				t.Fatalf("NewCallID(%q) err = %v, want ErrInvalidCallID", tc.raw, callErr)
			}
			if !errors.Is(msgErr, ErrInvalidID) || !errors.Is(msgErr, ErrInvalidMessageID) {
				t.Fatalf("NewMessageID(%q) err = %v, want ErrInvalidMessageID", tc.raw, msgErr)
			}
			if !errors.Is(msErr, ErrInvalidID) || !errors.Is(msErr, ErrInvalidMediaSessionID) {
				t.Fatalf("NewMediaSessionID(%q) err = %v, want ErrInvalidMediaSessionID", tc.raw, msErr)
			}
		})
	}
}

func TestOperationIdentitySeparatesWireRequestAndMediaRotation(t *testing.T) {
	base := OperationIdentity{
		RequestID:      "req-wire-1",
		OperationID:    "op-dial-42",
		CallID:         "call-99",
		MediaSessionID: "ms-webrtc-direct-1",
	}
	if err := base.ValidateCall(); err != nil {
		t.Fatalf("ValidateCall() = %v", err)
	}

	// Transport retry rotates RequestID only; paid OperationID and CallID stay fixed.
	retried, err := base.WithNewRequest("req-wire-2")
	if err != nil {
		t.Fatalf("WithNewRequest() = %v", err)
	}
	if retried.RequestID != "req-wire-2" || retried.OperationID != base.OperationID ||
		retried.CallID != base.CallID || retried.MediaSessionID != base.MediaSessionID {
		t.Fatalf("unexpected retried identity = %+v", retried)
	}

	// ICE restart / TURN / WSS fallback rotates MediaSessionID without mutating OperationID or CallID.
	turnFallback, err := retried.WithRotatedMediaSession("ms-webrtc-turn-2")
	if err != nil {
		t.Fatalf("WithRotatedMediaSession(TURN) = %v", err)
	}
	if turnFallback.MediaSessionID != "ms-webrtc-turn-2" ||
		turnFallback.OperationID != base.OperationID ||
		turnFallback.CallID != base.CallID {
		t.Fatalf("TURN fallback mutated durable identity: %+v", turnFallback)
	}

	wssFallback, err := turnFallback.WithRotatedMediaSession("ms-core-wss-3")
	if err != nil {
		t.Fatalf("WithRotatedMediaSession(WSS) = %v", err)
	}
	if wssFallback.MediaSessionID != "ms-core-wss-3" ||
		wssFallback.OperationID != base.OperationID ||
		wssFallback.CallID != base.CallID {
		t.Fatalf("WSS fallback mutated durable identity: %+v", wssFallback)
	}

	// Rotating to the same MediaSessionID must fail.
	if _, err := wssFallback.WithRotatedMediaSession("ms-core-wss-3"); !errors.Is(err, ErrInvalidMediaSessionID) {
		t.Fatalf("duplicate media session rotation err = %v, want ErrInvalidMediaSessionID", err)
	}

	// Cross-domain contamination between CallID and MessageID must fail.
	mixed := base
	mixed.MessageID = "msg-1"
	if err := mixed.ValidateCall(); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ValidateCall with MessageID err = %v, want ErrInvalidID", err)
	}

	msgOp := OperationIdentity{
		RequestID:   "req-sms-1",
		OperationID: "op-sms-7",
		MessageID:   "msg-77",
	}
	if err := msgOp.ValidateMessage(); err != nil {
		t.Fatalf("ValidateMessage() = %v", err)
	}
	msgWithCall := msgOp
	msgWithCall.CallID = "call-1"
	if err := msgWithCall.ValidateMessage(); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("ValidateMessage with CallID err = %v, want ErrInvalidID", err)
	}
}

func TestValidateDecimalICCIDAndNormalizeBCDICCID(t *testing.T) {
	decimalCases := []struct {
		name  string
		raw   string
		valid bool
	}{
		{name: "min_10_digits", raw: "0123456789", valid: true},
		{name: "typical_19_digits", raw: "1234567890123456789", valid: true},
		{name: "typical_20_digits", raw: "12345678901234567890", valid: true},
		{name: "max_22_digits", raw: "0000000000111111111122", valid: true},
		{name: "too_short_9", raw: "123456789", valid: false},
		{name: "too_long_23", raw: "00000000001111111111223", valid: false},
		{name: "empty", raw: "", valid: false},
		{name: "trailing_upper_F_hex", raw: "1234567890123456789F", valid: false},
		{name: "trailing_lower_f_hex", raw: "1234567890123456789f", valid: false},
		{name: "interior_hex_A", raw: "123456789A123456789", valid: false},
		{name: "leading_space", raw: " 1234567890123456789", valid: false},
		{name: "hyphenated", raw: "1234-5678-9012-3456", valid: false},
	}

	for _, tc := range decimalCases {
		t.Run("decimal/"+tc.name, func(t *testing.T) {
			err := ValidateDecimalICCID(tc.raw)
			if tc.valid && err != nil {
				t.Fatalf("ValidateDecimalICCID(%q) = %v, want nil", tc.raw, err)
			}
			if !tc.valid && !errors.Is(err, ErrInvalidICCID) {
				t.Fatalf("ValidateDecimalICCID(%q) = %v, want ErrInvalidICCID", tc.raw, err)
			}
		})
	}

	bcdCases := []struct {
		name      string
		raw       string
		bcdProven bool
		want      string
		wantErr   bool
	}{
		{
			name:      "proven_bcd_single_upper_F_stripped",
			raw:       "1234567890123456789F",
			bcdProven: true,
			want:      "1234567890123456789",
		},
		{
			name:      "proven_bcd_single_lower_f_stripped",
			raw:       "1234567890123456789f",
			bcdProven: true,
			want:      "1234567890123456789",
		},
		{
			name:      "proven_bcd_min_10_plus_F",
			raw:       "0123456789F",
			bcdProven: true,
			want:      "0123456789",
		},
		{
			name:      "proven_bcd_max_22_plus_F",
			raw:       "0000000000111111111122F",
			bcdProven: true,
			want:      "0000000000111111111122",
		},
		{
			name:      "proven_bcd_even_decimal_no_pad",
			raw:       "12345678901234567890",
			bcdProven: true,
			want:      "12345678901234567890",
		},
		{
			name:      "unproven_trailing_F_rejected",
			raw:       "1234567890123456789F",
			bcdProven: false,
			wantErr:   true,
		},
		{
			name:      "unproven_trailing_f_rejected",
			raw:       "1234567890123456789f",
			bcdProven: false,
			wantErr:   true,
		},
		{
			name:      "proven_bcd_double_FF_rejected",
			raw:       "123456789012345678FF",
			bcdProven: true,
			wantErr:   true,
		},
		{
			name:      "proven_bcd_interior_hex_with_trailing_F_rejected",
			raw:       "123456789A123456789F",
			bcdProven: true,
			wantErr:   true,
		},
		{
			name:      "proven_bcd_trailing_non_F_hex_E_rejected",
			raw:       "1234567890123456789E",
			bcdProven: true,
			wantErr:   true,
		},
		{
			name:      "proven_bcd_too_short_after_strip",
			raw:       "123456789F",
			bcdProven: true,
			wantErr:   true,
		},
		{
			name:      "proven_bcd_too_long_after_strip",
			raw:       "00000000001111111111223F",
			bcdProven: true,
			wantErr:   true,
		},
		{
			name:      "empty_rejected",
			raw:       "",
			bcdProven: true,
			wantErr:   true,
		},
	}

	for _, tc := range bcdCases {
		t.Run("bcd/"+tc.name, func(t *testing.T) {
			got, err := NormalizeBCDICCID(tc.raw, tc.bcdProven)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidICCID) {
					t.Fatalf("NormalizeBCDICCID(%q, %v) = (%q, %v), want ErrInvalidICCID", tc.raw, tc.bcdProven, got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeBCDICCID(%q, %v) = (%q, %v), want (%q, nil)", tc.raw, tc.bcdProven, got, err, tc.want)
			}
		})
	}
}
