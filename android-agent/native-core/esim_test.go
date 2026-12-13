package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/damonto/euicc-go/bertlv"
	"github.com/damonto/euicc-go/bertlv/primitive"
	sgp22 "github.com/damonto/euicc-go/v2"
)

type mockEsimAPDUTransport struct {
	acceptedAIDHex string
	freeNVM        int32
	firmware       [3]byte
	ciKeyID        []byte
	defaultSMDP    string
	rootSMDS       string
	profiles       []*sgp22.ProfileInfo
	seenAIDs       []string
	seenListReqs   [][]byte
	renamedICCID   string
	renamedNick    string
	cancelSent     bool
	openLogicalCh  byte
}

func (m *mockEsimAPDUTransport) Transmit(cmd []byte) ([]byte, error) {
	if len(cmd) < 4 {
		return []byte{0x67, 0x00}, nil
	}
	cla, ins, p1, p2 := cmd[0], cmd[1], cmd[2], cmd[3]
	if cla == 0x80 && ins == 0xAA {
		return []byte{0x90, 0x00}, nil
	}
	if ins == 0x70 && p1 == 0x00 {
		m.openLogicalCh = 1
		return []byte{0x01, 0x90, 0x00}, nil
	}
	if ins == 0x70 && p1 == 0x80 {
		m.openLogicalCh = 0
		return []byte{0x90, 0x00}, nil
	}
	if ins == 0xA4 && p1 == 0x04 {
		lc := int(cmd[4])
		aidHex := strings.ToUpper(hex.EncodeToString(cmd[5 : 5+lc]))
		m.seenAIDs = append(m.seenAIDs, aidHex)
		if m.acceptedAIDHex == "" || aidHex == strings.ToUpper(m.acceptedAIDHex) {
			return []byte{0x90, 0x00}, nil
		}
		return []byte{0x6A, 0x82}, nil
	}
	// Unwrap SGP.22 STORE DATA (CLA=81/01 INS=E2)
	if ins == 0xE2 {
		lc := int(cmd[4])
		payload := cmd[5 : 5+lc]
		// For multi-segment, only respond with TLV on last segment (P1 & 0x80 != 0)
		if p1&0x80 == 0 {
			return []byte{0x90, 0x00}, nil
		}
		_ = p2
		var req bertlv.TLV
		if err := req.UnmarshalBinary(payload); err != nil {
			return []byte{0x6A, 0x80}, nil
		}
		tagHex := strings.ToUpper(hex.EncodeToString(req.Tag))
		switch tagHex {
		case "BF3E": // GetEuiccData (EID)
			eid, _ := hex.DecodeString("89049032001001234500012345678901")
			resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(62),
				bertlv.NewValue(bertlv.Application.Primitive(26), eid))
			b, _ := resp.MarshalBinary()
			return append(b, 0x90, 0x00), nil
		case "BF2D": // GetProfilesInfo
			m.seenListReqs = append(m.seenListReqs, append([]byte(nil), payload...))
			var children []*bertlv.TLV
			for _, p := range m.profiles {
				stateVal, _ := primitive.MarshalInt(p.ProfileState).MarshalBinary()
				pTLV := bertlv.NewChildren(bertlv.Private.Constructed(3),
					bertlv.NewValue(sgp22.TagICCID, p.ICCID),
					bertlv.NewValue(sgp22.TagProfileState, stateVal),
					bertlv.NewValue(sgp22.TagNickname, []byte(p.ProfileNickname)),
					bertlv.NewValue(sgp22.TagServiceProviderName, []byte(p.ServiceProviderName)),
					bertlv.NewValue(sgp22.TagProfileName, []byte(p.ProfileName)),
					bertlv.NewValue(sgp22.TagProfileClass, []byte{byte(p.ProfileClass)}),
				)
				children = append(children, pTLV)
			}
			resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(45),
				bertlv.NewChildren(bertlv.ContextSpecific.Constructed(0), children...))
			b, _ := resp.MarshalBinary()
			return append(b, 0x90, 0x00), nil
		case "BF3C": // EuiccConfiguredAddresses
			resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(60),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), []byte(m.defaultSMDP)),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(1), []byte(m.rootSMDS)))
			b, _ := resp.MarshalBinary()
			return append(b, 0x90, 0x00), nil
		case "BF22": // EUICCInfo2
			freeBytes, _ := primitive.MarshalInt(m.freeNVM).MarshalBinary()
			// extResource is tag 0x84 (ContextSpecific.Primitive(4)) wrapping a sequence whose child tag 0x82 holds freeNonVolatileMemory
			extSeq := bertlv.NewChildren(bertlv.Universal.Constructed(16),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(2), freeBytes))
			extSeqBytes, _ := extSeq.MarshalBinary()
			// inner bytes without outer 0x30/len or actually applyEUICCInfoTLV replaces data[0]=0x30 on resource.MarshalBinary()
			// Wait: in vohive applyEUICCInfoTLV: data, _ := resource.MarshalBinary(); data[0] = 0x30; resource.UnmarshalBinary(data)
			// So resource's Value must be valid SEQUENCE children (tag 0x82)!
			innerChild := bertlv.NewValue(bertlv.ContextSpecific.Primitive(2), freeBytes)
			innerVal, _ := innerChild.MarshalBinary()
			_ = extSeqBytes
			ciID := m.ciKeyID
			if len(ciID) == 0 {
				ciID = []byte{0x81, 0x37, 0x0F}
			}
			resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(34),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(3), m.firmware[:]),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(4), innerVal),
				bertlv.NewChildren(bertlv.ContextSpecific.Constructed(10),
					bertlv.NewValue(bertlv.Universal.Primitive(4), ciID)))
			b, _ := resp.MarshalBinary()
			return append(b, 0x90, 0x00), nil
		case "BF29": // SetNickname
			if iccidTLV := req.First(bertlv.Application.Primitive(26)); iccidTLV != nil {
				m.renamedICCID = sgp22.ICCID(iccidTLV.Value).String()
			}
			if nickTLV := req.First(bertlv.ContextSpecific.Primitive(16)); nickTLV != nil {
				m.renamedNick = string(nickTLV.Value)
			}
			resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(41),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), []byte{0x00}))
			b, _ := resp.MarshalBinary()
			return append(b, 0x90, 0x00), nil
		case "BF41": // CancelSession
			m.cancelSent = true
			resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(65),
				bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), []byte{0x00}))
			b, _ := resp.MarshalBinary()
			return append(b, 0x90, 0x00), nil
		}
	}
	return []byte{0x6D, 0x00}, nil
}

func TestListEsimProfilesPopulatesEUICCInfo2SkipsIconsAndProbesVendorAID(t *testing.T) {
	iccid, _ := sgp22.NewICCID("8944110000000002420")
	// Vendor AID: eSTK.me SE1 (A06573746B6D65FFFF4953442D522031)
	estkSE1 := "A06573746B6D65FFFF4953442D522031"
	tr := &mockEsimAPDUTransport{
		acceptedAIDHex: estkSE1,
		freeNVM:        262144,
		firmware:       [3]byte{36, 18, 2},
		ciKeyID:        []byte{0x81, 0x37, 0x0F, 0xAA},
		defaultSMDP:    "smdp.carrier.test",
		rootSMDS:       "lpa.ds.gsma.com",
		profiles: []*sgp22.ProfileInfo{
			{
				ICCID:               iccid,
				ProfileState:        sgp22.ProfileDisabled,
				ProfileNickname:     "Travel",
				ServiceProviderName: "Carrier",
				ProfileName:         "Data",
			},
		},
	}

	inv, err := ListEsimProfiles(tr)
	if err != nil {
		t.Fatalf("ListEsimProfiles failed on vendor AID %s: %v (seen AIDs: %v)", estkSE1, err, tr.seenAIDs)
	}
	if inv.FreeNVMBytes != 262144 {
		t.Fatalf("expected FreeNVMBytes=262144 from EUICCInfo2, got %d", inv.FreeNVMBytes)
	}
	if len(tr.seenListReqs) == 0 {
		t.Fatal("expected BF2D ProfileInfoListRequest APDU")
	}
	// Verify TagProfileIconType (0x93) and TagProfileIcon (0x94) are NOT requested in TagList (0x5C)
	var listReq bertlv.TLV
	if err := listReq.UnmarshalBinary(tr.seenListReqs[0]); err != nil {
		t.Fatal(err)
	}
	tagList := listReq.First(bertlv.Application.Primitive(28))
	if tagList == nil {
		t.Fatal("missing TagList 5C in BF2D request")
	}
	if bytes.Contains(tagList.Value, []byte{0x93}) || bytes.Contains(tagList.Value, []byte{0x94}) {
		t.Fatalf("ProfileInfoListRequest unexpectedly requested icon tags 93/94: %X", tagList.Value)
	}
	if inv.Firmware != "36.18.2" {
		t.Fatalf("Firmware = %q, want 36.18.2", inv.Firmware)
	}
	if len(inv.Certificates) != 1 || !strings.Contains(inv.Certificates[0], "Root CI1") {
		t.Fatalf("Certificates = %v, want Root CI1", inv.Certificates)
	}
	if len(inv.CIPKIDs) != 1 || inv.CIPKIDs[0] != "81370FAA" {
		t.Fatalf("CIPKIDs = %v", inv.CIPKIDs)
	}
	if inv.RootSMDS != "lpa.ds.gsma.com" || inv.DefaultSMDP != "smdp.carrier.test" {
		t.Fatalf("SMDP/SMDS mismatch: %+v", inv)
	}
	if inv.AIDHex != estkSE1 {
		t.Fatalf("AIDHex = %q, want %q", inv.AIDHex, estkSE1)
	}
}

func TestSetEsimProfileNicknameAndValidation(t *testing.T) {
	tr := &mockEsimAPDUTransport{}
	if err := SetEsimProfileNickname(tr, SetNicknameRequest{ICCID: "8944110000000002420", Nickname: "UK Main"}); err != nil {
		t.Fatalf("SetEsimProfileNickname error: %v", err)
	}
	if tr.renamedICCID != "8944110000000002420" || tr.renamedNick != "UK Main" {
		t.Fatalf("renamed mismatch: iccid=%q nick=%q", tr.renamedICCID, tr.renamedNick)
	}
	tooLong := strings.Repeat("a", 65)
	if err := SetEsimProfileNickname(tr, SetNicknameRequest{ICCID: "8944110000000002420", Nickname: tooLong}); err == nil {
		t.Fatal("expected error for >64 char nickname")
	}
}

func TestClassifyDownloadErrorTable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"bpp_memory", sgp22.LoadBoundProfilePackageError{BPPCommandID: 5, ErrorReason: 10}, DownloadErrorEUICCInsufficientMemory},
		{"bpp_iccid_exists", sgp22.LoadBoundProfilePackageError{BPPCommandID: 5, ErrorReason: 9}, DownloadErrorEUICCIccidAlreadyExists},
		{"bpp_interrupted", sgp22.LoadBoundProfilePackageError{BPPCommandID: 5, ErrorReason: 11}, DownloadErrorEUICCProfileInterrupted},
		{"bpp_mismatch", sgp22.LoadBoundProfilePackageError{BPPCommandID: 5, ErrorReason: 13}, DownloadErrorEUICCProfileDataMismatch},
		{"bpp_ppr", sgp22.LoadBoundProfilePackageError{BPPCommandID: 5, ErrorReason: 15}, DownloadErrorEUICCPPRNotAllowed},
		{"bpp_cmd_other", sgp22.LoadBoundProfilePackageError{BPPCommandID: 1, ErrorReason: 10}, DownloadErrorEUICCProfileInstallFailed},
		{"es9_memory", sgp22.StatusCodeData{SubjectCode: "8.1", ReasonCode: "4.8"}, DownloadErrorEUICCInsufficientMemory},
		{"es9_ci", sgp22.StatusCodeData{SubjectCode: "8.8.4", ReasonCode: "3.7"}, DownloadErrorEUICCCIIncompatible},
		{"es9_refused", sgp22.StatusCodeData{SubjectCode: "8.2.6", ReasonCode: "3.8"}, DownloadErrorActivationCodeRefused},
		{"es9_pool_empty", sgp22.StatusCodeData{SubjectCode: "8.2.5", ReasonCode: "3.7"}, DownloadErrorProfilePoolEmpty},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := ClassifyDownloadError(tc.err)
			if info.Code != tc.want {
				t.Fatalf("got code=%q, want %q (msg=%q)", info.Code, tc.want, info.Message)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadFailureInvokesES10bAndES9CancelSession(t *testing.T) {
	// Mock APDU card that succeeds InitiateAuthentication/AuthenticateServer/PrepareDownload,
	// then fails LoadBoundProfilePackage with insufficient memory, and handles CancelSession (BF41).
	var cancelHTTPSeen bool
	var cancelAPDUSeen bool
	tr := &mockEsimAPDUTransport{}
	// Wrap mockEsimAPDUTransport to also answer BF2E, BF22, BF38, BF21, BPP (86/87/88)
	card := &downloadFailMockTransport{inner: tr, onCancelAPDU: func() { cancelAPDUSeen = true }}

	iccid, _ := sgp22.NewICCID("8944110000000009999")
	metaTLV := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(37),
		bertlv.NewValue(sgp22.TagICCID, iccid),
		bertlv.NewValue(sgp22.TagServiceProviderName, []byte("Carrier")),
		bertlv.NewValue(sgp22.TagProfileName, []byte("Plan")),
	)
	metaBytes, _ := metaTLV.MarshalBinary()
	sigTLV := bertlv.NewValue(bertlv.Application.Primitive(55), []byte{0x01, 0x02})
	sigBytes, _ := sigTLV.MarshalBinary()
	certTLV := bertlv.NewValue(bertlv.Universal.Primitive(4), []byte{0x01})
	certBytes, _ := certTLV.MarshalBinary()
	signed1Bytes, _ := bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), []byte{0x01, 0x02, 0x03}).MarshalBinary()
	ciBytes, _ := bertlv.NewValue(bertlv.Universal.Primitive(4), []byte{0x81, 0x37, 0x0F}).MarshalBinary()
	signed2Bytes, _ := bertlv.NewChildren(bertlv.Universal.Constructed(16),
		bertlv.NewValue(bertlv.Universal.Primitive(1), []byte{0x00})).MarshalBinary()

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			path := r.URL.Path
			var bodyBytes []byte
			switch {
			case strings.HasSuffix(path, "/initiateAuthentication"):
				bodyBytes, _ = json.Marshal(map[string]any{
					"header":              map[string]any{"functionExecutionStatus": map[string]any{"status": "Executed-Success"}},
					"transactionId":       "010203",
					"serverSigned1":       base64.StdEncoding.EncodeToString(signed1Bytes),
					"serverSignature1":    base64.StdEncoding.EncodeToString(sigBytes),
					"euiccCiPKIdToBeUsed": base64.StdEncoding.EncodeToString(ciBytes),
					"serverCertificate":   base64.StdEncoding.EncodeToString(certBytes),
				})
			case strings.HasSuffix(path, "/authenticateClient"):
				bodyBytes, _ = json.Marshal(map[string]any{
					"header":          map[string]any{"functionExecutionStatus": map[string]any{"status": "Executed-Success"}},
					"transactionId":   "010203",
					"profileMetadata": base64.StdEncoding.EncodeToString(metaBytes),
					"smdpSigned2":     base64.StdEncoding.EncodeToString(signed2Bytes),
					"smdpSignature2":  base64.StdEncoding.EncodeToString(sigBytes),
					"smdpCertificate": base64.StdEncoding.EncodeToString(certBytes),
				})
			case strings.HasSuffix(path, "/getBoundProfilePackage"):
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"header":{"functionExecutionStatus":{"status":"Failed","statusCodeData":{"subjectCode":"8.1","reasonCode":"4.8","message":"Insufficient memory"}}}}`)),
				}, nil
			case strings.HasSuffix(path, "/cancelSession"):
				cancelHTTPSeen = true
				bodyBytes = []byte(`{"header":{"functionExecutionStatus":{"status":"Executed-Success"}}}`)
			default:
				return nil, fmt.Errorf("unexpected ES9+ path %s", path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(bodyBytes)),
			}, nil
		}),
	}

	_, err := downloadEsimProfileWithHTTP(context.Background(), card, nil, DownloadProfileRequest{
		ActivationCode: "LPA:1$smdp.example.com$MATCH-123",
	}, nil, httpClient)
	if err == nil {
		t.Fatal("expected download error")
	}
	var dlErr *DownloadProfileError
	if !errors.As(err, &dlErr) || dlErr.Code != DownloadErrorEUICCInsufficientMemory {
		t.Fatalf("expected structured %q error, got %T: %v", DownloadErrorEUICCInsufficientMemory, err, err)
	}
	if !cancelAPDUSeen {
		t.Fatal("expected ES10b CancelSession (BF41) APDU on download failure")
	}
	if !cancelHTTPSeen {
		t.Fatal("expected ES9+ /cancelSession HTTP POST on download failure")
	}
}

type downloadFailMockTransport struct {
	inner        *mockEsimAPDUTransport
	onCancelAPDU func()
}

func (d *downloadFailMockTransport) Transmit(cmd []byte) ([]byte, error) {
	if len(cmd) >= 5 && cmd[1] == 0xE2 && (cmd[2]&0x80) != 0 {
		lc := int(cmd[4])
		payload := cmd[5 : 5+lc]
		var req bertlv.TLV
		if err := req.UnmarshalBinary(payload); err == nil {
			switch strings.ToUpper(hex.EncodeToString(req.Tag)) {
			case "BF2E": // GetEuiccChallenge
				resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(46),
					bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), bytes.Repeat([]byte{0x11}, 16)))
				b, _ := resp.MarshalBinary()
				return append(b, 0x90, 0x00), nil
			case "BF20": // EUICCInfo1
				resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(32),
					bertlv.NewValue(bertlv.ContextSpecific.Primitive(2), []byte{0x02, 0x05, 0x00}))
				b, _ := resp.MarshalBinary()
				return append(b, 0x90, 0x00), nil
			case "BF38": // AuthenticateServer
				resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(56),
					bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), []byte{0x00}))
				b, _ := resp.MarshalBinary()
				return append(b, 0x90, 0x00), nil
			case "BF21": // PrepareDownload
				resp := bertlv.NewChildren(bertlv.ContextSpecific.Constructed(33),
					bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), []byte{0x00}))
				b, _ := resp.MarshalBinary()
				return append(b, 0x90, 0x00), nil
			case "BF41": // CancelSession
				if d.onCancelAPDU != nil {
					d.onCancelAPDU()
				}
			}
		}
	}
	return d.inner.Transmit(cmd)
}
