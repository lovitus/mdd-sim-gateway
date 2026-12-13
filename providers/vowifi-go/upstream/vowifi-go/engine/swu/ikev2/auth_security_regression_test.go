package ikev2

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/boa-z/vowifi-go/engine/swu/eapaka"
)

func TestRunIKEAuthFullRejectsUnauthenticatedChildSAWithoutAuthOrAKA(t *testing.T) {
	init := fakeInitResult(t)
	init.RequestBytes = []byte("exact-ike-sa-init-request")
	init.ResponseBytes = []byte("exact-ike-sa-init-response")
	identity := "234100000000001@nai.epc.mnc010.mcc234.3gppnetwork.org"
	initiatorID := Identity{Type: IDRFC822Addr, Data: []byte(identity)}
	childPayloads, err := finalAuthChildPayloads([]byte{0xde, 0xad, 0xbe, 0xef})
	if err != nil {
		t.Fatal(err)
	}
	eapSuccess, err := (eapaka.Packet{Code: eapaka.CodeSuccess, Identifier: 1}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		payloads []Payload
	}{
		{
			name:     "direct child sa without auth or eap",
			payloads: childPayloads,
		},
		{
			name:     "eap success and child sa without aka or responder auth",
			payloads: append([]Payload{EAPPayload(eapSuccess)}, childPayloads...),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := InitTransportFunc(func(_ context.Context, request []byte) ([]byte, error) {
				msg, _, unprotErr := UnprotectMessage(request, init.Keys, true)
				if unprotErr != nil {
					return nil, unprotErr
				}
				_, rawResp, protErr := ProtectMessage(authHeader(init, msg.Header.MessageID, false), init.Keys, false, tc.payloads, nil)
				return rawResp, protErr
			})

			res, runErr := RunIKE_AUTH_Full(context.Background(), FullAuthConfig{
				Transport:                  transport,
				Init:                       init,
				SIM:                        akaProviderStub{result: simAKAResult()},
				InitiatorID:                initiatorID,
				EAPIdentity:                identity,
				AllowDeferredResponderAUTH: true,
			})
			if runErr == nil || res.ChildSA != nil {
				t.Fatalf("unauthenticated responder bypassed IKE_AUTH without AUTH or AKA: err=%v childSA=%+v responderAUTHVerified=%t aka=%d",
					runErr, res.ChildSA, res.ResponderAUTHVerified, len(res.AKAChallenges))
			}
		})
	}
}

func TestRunIKEAuthFullRejectsCorruptAuthInChallengeChildSAResponse(t *testing.T) {
	init := fakeInitResult(t)
	init.RequestBytes = []byte("exact-ike-sa-init-request")
	init.ResponseBytes = []byte("exact-ike-sa-init-response")
	identity := "0234100000000001@nai.epc.mnc010.mcc234.3gppnetwork.org"
	initiatorID := Identity{Type: IDRFC822Addr, Data: []byte(identity)}
	responderID := Identity{Type: IDFQDN, Data: []byte("ims")}
	aka := simAKAResult()
	challenge := signedAKAChallenge(t, identity, aka)
	rawChallenge, err := challenge.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	for _, includeIDr := range []bool{true, false} {
		name := "without_idr"
		if includeIDr {
			name = "with_idr"
		}
		t.Run(name, func(t *testing.T) {
			step := 0
			transport := InitTransportFunc(func(_ context.Context, request []byte) ([]byte, error) {
				msg, inner, err := UnprotectMessage(request, init.Keys, true)
				if err != nil {
					return nil, err
				}
				var payloads []Payload
				switch step {
				case 0:
					payloads = []Payload{EAPPayload(rawChallenge)}
				case 1:
					pkt := parseTestEAP(t, inner[0].Body)
					childPayloads, err := authSuccessChildPayloads(t, pkt.Identifier, []byte{0x11, 0x22, 0x33, 0x44})
					if err != nil {
						return nil, err
					}
					authP, err := AuthenticationPayload(Authentication{
						Method: AuthMethodSharedKeyMIC,
						Data:   bytes.Repeat([]byte{0xde}, 20),
					})
					if err != nil {
						return nil, err
					}
					if includeIDr {
						idrP, err := IdentityPayload(PayloadIDr, responderID)
						if err != nil {
							return nil, err
						}
						payloads = append([]Payload{idrP, authP}, childPayloads...)
					} else {
						payloads = append([]Payload{authP}, childPayloads...)
					}
				default:
					return nil, errors.New("unexpected exchange")
				}
				step++
				_, rawResp, protErr := ProtectMessage(authHeader(init, msg.Header.MessageID, false), init.Keys, false, payloads, nil)
				return rawResp, protErr
			})

			res, runErr := RunIKE_AUTH_Full(context.Background(), FullAuthConfig{
				Transport:                  transport,
				Init:                       init,
				SIM:                        akaProviderStub{result: aka},
				InitiatorID:                initiatorID,
				EAPIdentity:                identity,
				AllowDeferredResponderAUTH: true,
			})
			if !errors.Is(runErr, ErrInvalidAuthResponse) || res.ChildSA != nil {
				t.Fatalf("corrupt AUTH in EAP-Success+CHILD_SA challenge response was accepted: err=%v childSA=%+v", runErr, res.ChildSA)
			}
		})
	}
}
