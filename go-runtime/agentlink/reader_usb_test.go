package agentlink

import "testing"

func TestIsPlausibleHardwareUSBSerial(t *testing.T) {
	cases := []struct {
		serial string
		want   bool
	}{
		{"", false},
		{"   ", false},
		{"123", false},
		{"00000000", false},
		{"FFFFFFFF", false},
		{"12345678", false},
		{"0123456789", false},
		{"20170818", false},
		{"none", false},
		{"unknown", false},
		{"5&1A2B3C4D&0&3", false},
		{"0000:00:00.0", false},
		{"ACR38U998877", true},
		{"YK-98432104", true},
		{"A04F2C91E3B2", true},
	}
	for _, tc := range cases {
		if got := IsPlausibleHardwareUSBSerial(tc.serial); got != tc.want {
			t.Errorf("IsPlausibleHardwareUSBSerial(%q) = %v, want %v", tc.serial, got, tc.want)
		}
	}
}

func TestTopologySnapshotAllowsReaderUSBMetadataOnAbsentAndPresentCards(t *testing.T) {
	snap := TopologySnapshot{
		ReaderCondition: ReaderReady,
		Readers: []ReaderFact{
			{
				ReaderName:        "Alcorlink USB Smart Card Reader 0",
				USBPortPath:       "usb:1-2.4",
				USBVendorProduct:  "2ce3:9563",
				USBSerial:         "ACR38U998877",
				USBSerialVerified: true,
				CardPresent:       false,
				IdentityState:     CardAbsent,
			},
		},
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("expected valid absent reader with USB metadata, got: %v", err)
	}
	bad := snap
	bad.Readers = []ReaderFact{{
		ReaderName:    "Reader 0",
		USBPortPath:   "usb:\n1-2",
		IdentityState: CardAbsent,
	}}
	if err := bad.Validate(); err == nil {
		t.Fatalf("expected control char in usb_port_path to be rejected")
	}
}
