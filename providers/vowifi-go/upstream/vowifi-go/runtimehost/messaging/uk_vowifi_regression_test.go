package messaging

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"

	"github.com/boa-z/vowifi-go/runtimehost/eventhost"
)

type ukSMSRegressionDispatcher struct {
	events []eventhost.SMSReceived
}

func (d *ukSMSRegressionDispatcher) Dispatch(_ context.Context, event eventhost.Event) {
	if received, ok := event.(eventhost.SMSReceived); ok {
		d.events = append(d.events, received)
	}
}

func TestUKVoWiFiRegressionAlphanumericSemiOctetsAndBinarySMS(t *testing.T) {
	tests := []struct {
		name       string
		tpduHex    string
		wantSender string
		wantText   string
	}{
		{
			// "giffgaff" = 8 GSM-7 septets = 56 bits -> 14 semi-octets (0x0E), 7 octets.
			name:       "giffgaff_8_chars_14_semioctets",
			tpduHex:    "000ED0E7B4D97C0E9BCD00006270502143650005E8329BFD06",
			wantSender: "giffgaff",
			wantText:   "hello",
		},
		{
			// "O2-UK" = 5 GSM-7 septets = 35 bits -> 9 semi-octets (0x09), 5 octets (5 zero fill bits).
			name:       "o2_uk_5_chars_9_semioctets_no_trailing_at",
			tpduHex:    "0009D04F59ABBA0400006270502143650005E8329BFD06",
			wantSender: "O2-UK",
			wantText:   "hello",
		},
		{
			// 8-bit Class-2 SIM data SMS (PID=0x7F, DCS=0xF6) with non-UTF8 payload 0xDEADBEEF.
			name:       "8bit_non_utf8_binary_payload",
			tpduHex:    "0005810180F67FF66270502143650004DEADBEEF",
			wantSender: "10086",
			wantText:   "0xdeadbeef",
		},
	}

	for _, tc := range tests {
		tpdu, err := hex.DecodeString(tc.tpduHex)
		if err != nil {
			t.Fatalf("%s: decode fixture hex: %v", tc.name, err)
		}
		deliver, err := ParseSMSDeliverTPDU(tpdu)
		if err != nil || deliver.Sender != tc.wantSender || deliver.Text != tc.wantText {
			t.Fatalf("3GPP TS 23.040 alphanumeric or 8-bit SMS-DELIVER failed (%s): deliver=%+v err=%v, want sender=%q text=%q",
				tc.name, deliver, err, tc.wantSender, tc.wantText)
		}

		dispatch := &ukSMSRegressionDispatcher{}
		svc := NewService("dev-uk-1", "234100000000001", nil, dispatch)
		rpData := append([]byte{0x01, 0x42, 0x00, 0x00, byte(len(tpdu))}, tpdu...)
		result, err := svc.HandleIMSMessage(context.Background(), IMSMessageRequest{
			FromURI:     "sip:ipsmgw@uk.ims.example",
			ToURI:       "sip:234100000000001@uk.ims.example",
			CallID:      "uk-sms-" + tc.name,
			ContentType: IMS3GPPSMSContentType,
			Body:        rpData,
		})
		if err != nil || result.StatusCode != 200 || !bytes.Equal(result.ReplyBody, BuildSMSRPAck(0x42)) ||
			result.Incoming == nil || result.Incoming.Sender != tc.wantSender || result.Incoming.Content != tc.wantText ||
			len(dispatch.events) != 1 || dispatch.events[0].Sender != tc.wantSender || dispatch.events[0].Content != tc.wantText {
			t.Fatalf("3GPP TS 23.040 alphanumeric or 8-bit SMS-DELIVER failed (%s): result=%+v events=%+v err=%v",
				tc.name, result, dispatch.events, err)
		}
	}
}
