package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/redactedlog"
)

func TestManagedConnectionTransaction(t *testing.T) {
	for _, scenario := range []string{"save", "bad-pin", "bad-token", "new-target-retained-token", "new-target-new-token", "stale", "session", "revoke-before-commit", "cancel-before-commit", "lost-response", "pin-writer", "unknown-field", "oversize"} {
		t.Run(scenario, func(t *testing.T) {
			settings := testConfig(t)
			authPath := filepath.Join(t.TempDir(), "auth.json")
			if err := os.WriteFile(authPath, []byte(`{"version":1,"username":"setup-user","salt":"00112233445566778899aabbccddeeff","password_hash":"ecf058348a9bfd4febce50a1ae9205da2720790fccdae3644bf0ed98c9740302","agent_token":"0123456789abcdef0123456789abcdef"}`), 0600); err != nil {
				t.Fatal(err)
			}
			auth, err := adminauth.NewManager(authPath, true, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			settings.Agent.ServerToken, err = auth.CreateAgentToken(settings.Agent.ID, strings.Repeat("a", 32), nil)
			if err != nil {
				t.Fatal(err)
			}
			authHandler, err := adminauth.NewHandler(auth)
			if err != nil {
				t.Fatal(err)
			}
			var checks atomic.Int32
			var revoked atomic.Bool
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			path := filepath.Join(t.TempDir(), "config.json")
			settings.configPath = path
			settings.Agent.PINs = map[string]string{"89010000000000000001": "24681357"}
			settings.Agent.PINRevisions = map[string]string{"89010000000000000001": strings.Repeat("c", 32)}
			pinStore, _ := newAgentPINCredentials(path, nil)
			peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/auth/agent-credentials/check" {
					checks.Add(1)
					switch scenario {
					case "revoke-before-commit":
						revoked.Store(true)
					case "cancel-before-commit":
						cancel()
					case "pin-writer":
						if _, err := pinStore.Save(t.Context(), "89010000000000000001", "1234", strings.Repeat("c", 32)); err == nil {
							t.Error("PIN writer entered another owner's transaction")
						}
					}
				}
				authHandler.ServeHTTP(w, r)
			}))
			defer peer.Close()
			fingerprint := sha256.Sum256(peer.Certificate().Raw)
			settings.Agent.ServerURL = strings.Replace(peer.URL, "https:", "wss:", 1) + "/v1/agent/ws"
			settings.Agent.TLSMode, settings.Agent.TLSFingerprint = "pin", hex.EncodeToString(fingerprint[:])
			if err := saveConfig(path, settings); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			handler := &localManagementHandler{settings: settings, session: strings.Repeat("b", 32), slots: make(chan struct{}, 4), authorize: func() error {
				if revoked.Load() {
					return errors.New("revoked")
				}
				return nil
			}}
			get := func() (localManagementState, []byte) {
				r := httptest.NewRecorder()
				handler.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/v1/connection", nil))
				if r.Code != http.StatusOK {
					t.Fatalf("read state: %d", r.Code)
				}
				var state localManagementState
				if err := json.Unmarshal(r.Body.Bytes(), &state); err != nil {
					t.Fatal(err)
				}
				return state, r.Body.Bytes()
			}
			initial, payload := get()
			for _, secret := range []string{settings.Agent.ServerToken, settings.Control.Token, "24681357", "89010000000000000001", "pins", "control"} {
				if secret != "" && bytes.Contains(payload, []byte(secret)) {
					t.Fatal("management response included a secret field")
				}
			}
			if !initial.Loaded || initial.Running.AgentID != settings.Agent.ID {
				t.Fatal("initial running state mismatch")
			}
			change := localManagementEdit{Version: 1, Session: initial.Session, Revision: initial.Revision, Change: connectionChange{Server: settings.Agent.ServerURL, TLSMode: "pin"}}
			wantSuccess := scenario == "save" || scenario == "lost-response" || scenario == "pin-writer" || scenario == "new-target-new-token"
			var otherRequests atomic.Int32
			switch scenario {
			case "save", "lost-response", "pin-writer":
				change.Change.Token, err = auth.IssueAgentToken(settings.Agent.ID)
				if err != nil {
					t.Fatal(err)
				}
			case "bad-pin":
				change.Change.Fingerprint = strings.Repeat("0", 64)
				change.Change.Token = settings.Agent.ServerToken
			case "bad-token":
				change.Change.Token = strings.Repeat("wrong", 10)
			case "stale":
				change.Revision = strings.Repeat("0", 64)
			case "session":
				change.Session = strings.Repeat("0", 32)
			case "new-target-retained-token", "new-target-new-token":
				other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { otherRequests.Add(1); authHandler.ServeHTTP(w, r) }))
				defer other.Close()
				pin := sha256.Sum256(other.Certificate().Raw)
				change.Change.Server, change.Change.Fingerprint = other.URL, hex.EncodeToString(pin[:])
				if scenario == "new-target-new-token" {
					change.Change.Token = settings.Agent.ServerToken
				}
			}
			body, _ := json.Marshal(change)
			if scenario == "unknown-field" {
				body = append(body[:len(body)-1], []byte(`,"path":"other-config"}`)...)
			}
			if scenario == "oversize" {
				body = []byte(strings.Repeat(" ", 8193) + string(body))
			}
			request := httptest.NewRequest(http.MethodPut, "/v1/connection", bytes.NewReader(body)).WithContext(ctx)
			response := httptest.NewRecorder()
			if scenario == "lost-response" {
				handler.ServeHTTP(&discardManagementResponse{header: http.Header{}}, request)
			} else {
				handler.ServeHTTP(response, request)
			}
			after, _ := os.ReadFile(path)
			if !wantSuccess {
				if scenario == "new-target-retained-token" && otherRequests.Load() != 0 {
					t.Fatal("RETAINED_TOKEN_TARGET: contacted a changed recipient without a new credential")
				}
				if response.Code == http.StatusOK || !bytes.Equal(before, after) {
					t.Fatalf("rejected change modified config: %d", response.Code)
				}
				return
			}
			if scenario != "lost-response" && response.Code != http.StatusOK {
				t.Fatalf("save: %d %s", response.Code, response.Body.String())
			}
			stored, err := readConfigForEdit(path, false)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Agent.ID != settings.Agent.ID || stored.Control != settings.Control || !reflect.DeepEqual(stored.Agent.PINs, settings.Agent.PINs) || stored.Agent.ModemEnabled != settings.Agent.ModemEnabled {
				t.Fatal("non-connection fields changed")
			}
			fresh, _ := get()
			if fresh.Loaded || fresh.Revision == initial.Revision || fresh.Running != initial.Running {
				t.Fatal("saved settings were labeled loaded or the original process changed")
			}
			if scenario == "pin-writer" {
				if _, err := pinStore.Save(t.Context(), "89010000000000000001", "1234", strings.Repeat("c", 32)); err != nil {
					t.Fatal(err)
				}
				latest, err := readConfigForEdit(path, false)
				if err != nil || latest.Agent.ServerURL != stored.Agent.ServerURL || latest.Agent.PINs["89010000000000000001"] != "1234" {
					t.Fatal("PIN transaction overwrote connection fields")
				}
			}
			if scenario != "new-target-new-token" && checks.Load() != 1 {
				t.Fatalf("unexpected verification count %d", checks.Load())
			}
		})
	}
}

type discardManagementResponse struct{ header http.Header }

func (w *discardManagementResponse) Header() http.Header     { return w.header }
func (*discardManagementResponse) WriteHeader(int)           {}
func (*discardManagementResponse) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPINMutationOwnsFileBeforeReading(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(map[bool]string{false: "save", true: "remove"}[remove], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := saveConfig(path, testConfig(t)); err != nil {
				t.Fatal(err)
			}
			lock, err := lockConfigMutation(path)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			// The current owner is between writes. A competing writer must reject
			// before observing that owner's intermediate contents.
			if err := os.WriteFile(path, []byte("temporary-incomplete-config"), 0600); err != nil {
				t.Fatal(err)
			}
			store, _ := newAgentPINCredentials(path, nil)
			if remove {
				_, err = store.Remove(t.Context(), "89010000000000000001", "pin-old")
			} else {
				_, err = store.Save(t.Context(), "89010000000000000001", "1234", "")
			}
			if err == nil || !strings.Contains(err.Error(), "another configuration setup") {
				t.Fatalf("PIN_READ_BEFORE_LOCK: got %v", err)
			}
		})
	}
}

func TestLocalManagementBuildVersionAndDiagnostics(t *testing.T) {
	settings := testConfig(t)
	settings.configPath = filepath.Join(t.TempDir(), "agent.json")
	if err := saveConfig(settings.configPath, settings); err != nil {
		t.Fatal(err)
	}
	redactedlog.Default().Clear()
	_, _ = redactedlog.Default().Write([]byte("diag test iccid=8944100000000001234 Bearer super_secret_token_9876 pin=2468\n"))

	handler := &localManagementHandler{
		settings:       settings,
		session:        strings.Repeat("e", 32),
		slots:          make(chan struct{}, 4),
		authorize:      func() error { return nil },
		enableLocalOps: true,
	}

	connReq := httptest.NewRequest(http.MethodGet, "/v1/connection", nil)
	connRec := httptest.NewRecorder()
	handler.ServeHTTP(connRec, connReq)
	if connRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/connection status=%d body=%s", connRec.Code, connRec.Body.String())
	}
	var connMap map[string]any
	if err := json.Unmarshal(connRec.Body.Bytes(), &connMap); err != nil {
		t.Fatal(err)
	}
	if ver, _ := connMap["build_version"].(string); strings.TrimSpace(ver) == "" {
		t.Fatalf("GET /v1/connection missing build_version: %s", connRec.Body.String())
	}

	statusReq := httptest.NewRequest(http.MethodGet, "/v1/local/status", nil)
	statusRec := httptest.NewRecorder()
	handler.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/local/status status=%d body=%s", statusRec.Code, statusRec.Body.String())
	}
	var statusMap map[string]any
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusMap); err != nil {
		t.Fatal(err)
	}
	if ver, _ := statusMap["build_version"].(string); strings.TrimSpace(ver) == "" {
		t.Fatalf("GET /v1/local/status missing build_version: %s", statusRec.Body.String())
	}

	// Unauthorized caller (neither ConnectionAuthority nor ElevatedAdmin) must be forbidden.
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/local/diagnostics", nil)
	unauthReq = unauthReq.WithContext(withLocalManagementCaller(unauthReq.Context(), localManagementCaller{UserSID: "S-1-5-21-1-2-3-1001"}))
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized /v1/local/diagnostics status=%d, want 403", unauthRec.Code)
	}

	diagReq := httptest.NewRequest(http.MethodGet, "/v1/local/diagnostics", nil)
	diagReq = diagReq.WithContext(withLocalManagementCaller(diagReq.Context(), localManagementCaller{
		UserSID: "S-1-5-21-1-2-3-1001", ConnectionAuthority: true,
	}))
	diagRec := httptest.NewRecorder()
	handler.ServeHTTP(diagRec, diagReq)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/local/diagnostics status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	body := diagRec.Body.String()
	for _, secret := range []string{"894410000000000", "super_secret_token_", "2468", settings.Agent.ServerToken, settings.Control.Token} {
		if secret != "" && strings.Contains(body, secret) {
			t.Fatalf("/v1/local/diagnostics leaked %q in %s", secret, body)
		}
	}
	if !strings.Contains(body, "****1234") || !strings.Contains(body, "****9876") {
		t.Fatalf("/v1/local/diagnostics missing suffix-masked entries: %s", body)
	}
}

func TestLocalStatusExportsCellularReadinessWithoutSecrets(t *testing.T) {
	settings := testConfig(t)
	settings.configPath = filepath.Join(t.TempDir(), "agent.json")
	settings.Agent.PINs = map[string]string{"8944300000000000123": "918273"}
	if err := saveConfig(settings.configPath, settings); err != nil {
		t.Fatal(err)
	}
	sig := uint32(72)

	t.Run("operational readiness and healthy WFP guard", func(t *testing.T) {
		handler := &localManagementHandler{
			settings:       settings,
			session:        strings.Repeat("f", 32),
			slots:          make(chan struct{}, 4),
			authorize:      func() error { return nil },
			enableLocalOps: true,
			ops: localManagementOps{
				dataGuardStatus: func(context.Context) (localDataGuardStatus, error) {
					return localDataGuardStatus{
						WFPEnforced:      true,
						QuarantineActive: true,
						InterfaceLUID:    "0x0001000000000001",
					}, nil
				},
				topology: func(context.Context) (agentlink.TopologySnapshot, error) {
					return agentlink.TopologySnapshot{
						ReaderCondition: agentlink.ReaderReady,
						Readers:         []agentlink.ReaderFact{},
						ModemCondition:  agentlink.ModemReady,
						Modems: []agentlink.ModemFact{
							{
								AttachmentID: "mbn-1",
								EquipmentID:  "359900012345678",
								Condition:    string(agentlink.ModemReady),
								Detail:       "",
								Capabilities: agentlink.ModemCapabilities{
									SMSReceive: true,
									SMSSend:    true,
								},
								AT: agentlink.ModemATControlFact{
									State:          "ready",
									Port:           "COM3",
									CallSignalling: true,
									SMS:            false, // MBN capability only; AT SMS disabled -> SMSReady must be false
								},
								SIM: agentlink.ModemSIMFact{
									State:             "ready",
									SessionGeneration: "sim-gen-1",
									ICCID:             "8944300000000000123",
									PINState:          "not_required",
									PINConfigured:     true,
								},
								Network: agentlink.ModemNetworkFact{
									Registration:  "home",
									OperatorID:    "23430",
									OperatorName:  "EE",
									SignalPercent: &sig,
									SoftwareRadio: "on",
									HardwareRadio: "on",
									Data:          "disconnected",
									APN:           "ims",
									DataGuard:     "protected",
								},
							},
						},
					}, nil
				},
			},
		}

		req := httptest.NewRequest(http.MethodGet, "/v1/local/status", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/local/status status=%d body=%s", rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		for _, secret := range []string{"918273", settings.Agent.ServerToken, settings.Control.Token} {
			if secret != "" && strings.Contains(raw, secret) {
				t.Fatalf("/v1/local/status leaked secret %q", secret)
			}
		}
		var resp localStatusResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode localStatusResponse: %v", err)
		}
		if len(resp.Modems) != 1 {
			t.Fatalf("expected 1 modem, got %d", len(resp.Modems))
		}
		m := resp.Modems[0]
		if m.Condition != "ready" || m.CardID != "8944300000000000123" || m.SIMState != "ready" || m.PINState != "not_required" {
			t.Fatalf("unexpected SIM/condition fields: %+v", m)
		}
		if m.Registration != "home" || m.OperatorID != "23430" || m.OperatorName != "EE" {
			t.Fatalf("unexpected registration fields: %+v", m)
		}
		if m.SignalPercent == nil || *m.SignalPercent != 72 {
			t.Fatalf("expected SignalPercent=72, got %v", m.SignalPercent)
		}
		if m.SoftwareRadio != "on" || m.HardwareRadio != "on" || m.DataState != "disconnected" || m.APN != "ims" {
			t.Fatalf("unexpected radio/data fields: %+v", m)
		}
		if !m.VoiceReady || m.SMSReady || !m.SMSCapable {
			t.Fatalf("expected VoiceReady=true SMSReady=false SMSCapable=true when AT.SMS=false, got %+v", m)
		}
		if !m.DataGuard.WFPEnforced || !m.DataGuard.QuarantineActive || m.DataGuard.LastError != "" {
			t.Fatalf("expected healthy WFP guard, got %+v", m.DataGuard)
		}
	})

	t.Run("failed live guard read cannot be masked by cached protected topology", func(t *testing.T) {
		handler := &localManagementHandler{
			settings:       settings,
			session:        strings.Repeat("f", 32),
			slots:          make(chan struct{}, 4),
			authorize:      func() error { return nil },
			enableLocalOps: true,
			ops: localManagementOps{
				dataGuardStatus: func(context.Context) (localDataGuardStatus, error) {
					return localDataGuardStatus{
						WFPEnforced:      false,
						QuarantineActive: false,
						LastError:        "wfp_probe_failed",
					}, errors.New("wfp_probe_failed")
				},
				topology: func(context.Context) (agentlink.TopologySnapshot, error) {
					return agentlink.TopologySnapshot{
						ReaderCondition: agentlink.ReaderReady,
						Readers:         []agentlink.ReaderFact{},
						ModemCondition:  agentlink.ModemReady,
						Modems: []agentlink.ModemFact{
							{
								AttachmentID: "mbn-1",
								EquipmentID:  "359900012345678",
								Condition:    string(agentlink.ModemReady),
								AT: agentlink.ModemATControlFact{
									State:          "ready",
									Port:           "COM3",
									CallSignalling: true,
									SMS:            true,
								},
								SIM: agentlink.ModemSIMFact{
									State:             "ready",
									SessionGeneration: "sim-gen-1",
									ICCID:             "8944300000000000123",
									PINState:          "not_required",
								},
								Network: agentlink.ModemNetworkFact{
									Registration:  "home",
									OperatorName:  "EE",
									SignalPercent: &sig,
									SoftwareRadio: "on",
									HardwareRadio: "on",
									Data:          "disconnected",
									DataGuard:     "protected", // stale cached topology must not mask live guardErr
								},
							},
						},
					}, nil
				},
			},
		}
		req := httptest.NewRequest(http.MethodGet, "/v1/local/status", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/local/status status=%d", rec.Code)
		}
		var resp localStatusResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Modems) != 1 {
			t.Fatalf("expected 1 modem, got %d", len(resp.Modems))
		}
		m := resp.Modems[0]
		if !m.SMSReady {
			t.Fatalf("expected SMSReady=true when AT.State=ready && AT.SMS=true && SessionGeneration!=empty, got %+v", m)
		}
		if m.DataGuard.WFPEnforced || m.DataGuard.QuarantineActive || m.DataGuard.LastError == "" {
			t.Fatalf("stale topology masked failed live WFP guard: %+v", m.DataGuard)
		}
	})
}
