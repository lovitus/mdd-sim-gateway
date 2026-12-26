package accesscontrol

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/numberpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func TestStorePrincipalsGrantsRevocationAndRedactedBackup(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "access-control.db"), 2*time.Second)
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer store.Close()

	owner, err := store.EnsureBootstrapOwner("admin-owner")
	if err != nil {
		t.Fatalf("EnsureBootstrapOwner() = %v", err)
	}
	if owner.ID != BootstrapOwnerPrincipalID || owner.Role != RoleOwner || owner.AccountID != DefaultAccountID {
		t.Fatalf("unexpected owner: %+v", owner)
	}

	var mu sync.Mutex
	var events []RevocationEvent
	store.OnRevocation(func(ev RevocationEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	alice, err := store.CreatePrincipal(CreatePrincipalRequest{
		Username:    "alice",
		DisplayName: "Alice Family",
		Password:    "alice-secret-password",
	})
	if err != nil {
		t.Fatalf("CreatePrincipal(alice) = %v", err)
	}
	if alice.Role != RoleMember || alice.GrantRevision != 1 {
		t.Fatalf("alice = %+v", alice)
	}

	// Authenticate member & verify password change scopes strictly to alice.
	pc, ok, err := store.AuthenticateMember("alice", "alice-secret-password")
	if err != nil || !ok || pc.PrincipalID != alice.ID || pc.Role != RoleMember {
		t.Fatalf("AuthenticateMember(alice) = (%+v, %v, %v)", pc, ok, err)
	}
	if err := store.ChangeMemberPassword(alice.ID, "alice-secret-password", "alice-new-password"); err != nil {
		t.Fatalf("ChangeMemberPassword() = %v", err)
	}
	if _, ok, _ := store.AuthenticateMember("alice", "alice-secret-password"); ok {
		t.Fatal("old password still accepted")
	}
	if _, ok, _ := store.AuthenticateMember("alice", "alice-new-password"); !ok {
		t.Fatal("new password rejected")
	}

	// Grant send_sms WITHOUT read_received_sms, default relay_only, US-only policy.
	grant, rev, err := store.UpsertLineGrant(UpsertLineGrantRequest{
		PrincipalID: alice.ID,
		LineID:      "line-1",
		Capabilities: LineCapabilities{
			ViewAvailability: true,
			DialOutbound:     true,
			SendSMS:          true,
			ReadReceivedSMS:  false, // OTP protection!
		},
		DestinationPolicy: numberpolicy.Policy{AllowedCountries: []string{"US"}},
	})
	if err != nil || rev != 2 {
		t.Fatalf("UpsertLineGrant() = (%+v, %d, %v)", grant, rev, err)
	}
	if grant.Capabilities.MediaPrivacyPolicy != telephony.MediaPrivacyRelayOnly {
		t.Fatalf("default member MediaPrivacyPolicy = %q, want relay_only", grant.Capabilities.MediaPrivacyPolicy)
	}
	if grant.Capabilities.ViewHistory != HistoryScopeOwnOnly {
		t.Fatalf("default ViewHistory = %q, want own_only", grant.Capabilities.ViewHistory)
	}
	if grant.Capabilities.ReadReceivedSMS {
		t.Fatal("ReadReceivedSMS unexpectedly enabled")
	}

	// AuthorizeLineCapability enforces exact independent capabilities.
	if _, err := store.AuthorizeLineCapability(pc, "line-1", CapSendSMS); err != nil {
		t.Fatalf("expected send_sms allowed: %v", err)
	}
	if _, err := store.AuthorizeLineCapability(pc, "line-1", CapReadReceivedSMS); err == nil {
		t.Fatal("expected read_received_sms denied when ReadReceivedSMS=false")
	}
	if _, err := store.AuthorizeLineCapability(pc, "line-2", CapViewAvailability); err == nil {
		t.Fatal("expected ungranted line-2 denied")
	}
	// Member cannot silently downgrade relay_only -> direct_allowed!
	if _, err := EffectiveMediaPrivacyPolicy(grant, telephony.MediaPrivacyDirectAllowed); err == nil {
		t.Fatal("relay_only grant allowed direct_allowed downgrade")
	}
	if pol, err := EffectiveMediaPrivacyPolicy(grant, ""); err != nil || pol != telephony.MediaPrivacyRelayOnly {
		t.Fatalf("EffectiveMediaPrivacyPolicy default = (%q, %v)", pol, err)
	}

	// BackupRedacted MUST NEVER contain password salts, password hashes, or plaintext!
	rawBackup, err := store.BackupRedacted()
	if err != nil {
		t.Fatalf("BackupRedacted() = %v", err)
	}
	backupStr := string(rawBackup)
	for _, forbidden := range []string{"password_hash", "password_salt", "alice-secret-password", "alice-new-password"} {
		if strings.Contains(backupStr, forbidden) {
			t.Fatalf("BackupRedacted leaked forbidden field %q!", forbidden)
		}
	}

	// DeleteLineGrant bumps revision and fires synchronous revocation!
	revAfterDel, err := store.DeleteLineGrant(alice.ID, "line-1")
	if err != nil || revAfterDel != 3 {
		t.Fatalf("DeleteLineGrant() = (%d, %v)", revAfterDel, err)
	}
	mu.Lock()
	lastEv := events[len(events)-1]
	mu.Unlock()
	if lastEv.PrincipalID != alice.ID || lastEv.LineID != "line-1" || !lastEv.HangupActiveCalls || !lastEv.RevokeMedia {
		t.Fatalf("unexpected revocation event: %+v", lastEv)
	}

	// Disable principal -> LookupPrincipal returns found=false immediately!
	disabled := true
	if _, err := store.UpdatePrincipal(alice.ID, UpdatePrincipalRequest{Disabled: &disabled}); err != nil {
		t.Fatalf("UpdatePrincipal(disabled) = %v", err)
	}
	if _, found, err := store.LookupPrincipal(alice.ID); err != nil || found {
		t.Fatalf("disabled principal still returned found=%v err=%v", found, err)
	}
}

func TestAdminAuthIntegrationMemberLoginPasswordAndAgentCredsGate(t *testing.T) {
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	credBytes, err := adminauth.MarshalBootstrapCredential("owneradmin", []byte("owner-pass-123456"), "agent-token-012345678901234567890123456789", rand.Reader)
	if err != nil {
		t.Fatalf("MarshalBootstrapCredential() = %v", err)
	}
	if err := os.WriteFile(authPath, credBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(auth.json) = %v", err)
	}
	ac, err := Open(filepath.Join(dir, "access-control.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	if _, err := ac.EnsureBootstrapOwner("owneradmin"); err != nil {
		t.Fatal(err)
	}
	member, err := ac.CreatePrincipal(CreatePrincipalRequest{Username: "family1", Password: "member-pass-123456"})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := adminauth.NewManager(authPath, false, time.Now, adminauth.WithPrincipalDirectory(ac))
	if err != nil {
		t.Fatal(err)
	}
	ac.OnRevocation(func(ev RevocationEvent) {
		if ev.PrincipalDisabled {
			mgr.RevokePrincipalSessions(ev.PrincipalID)
		}
	})
	handler, err := adminauth.NewHandler(mgr)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// 1. Owner login returns durable owner context.
	ownerLogin, err := mgr.Login("owneradmin", "owner-pass-123456", "127.0.0.1")
	if err != nil || ownerLogin.Session.Role != adminauth.RoleOwner || ownerLogin.Session.PrincipalID != BootstrapOwnerPrincipalID {
		t.Fatalf("owner login = (%+v, %v)", ownerLogin, err)
	}

	// 2. Member login returns durable member context & calling username in /api/auth/status!
	memberResp, err := http.Post(srv.URL+"/api/auth/login", "application/json", strings.NewReader(`{"username":"family1","password":"member-pass-123456"}`))
	if err != nil || memberResp.StatusCode != http.StatusOK {
		t.Fatalf("member login failed: resp=%v err=%v", memberResp, err)
	}
	var loginBody map[string]any
	_ = json.NewDecoder(memberResp.Body).Decode(&loginBody)
	memberCookie := memberResp.Cookies()[0]
	_ = memberResp.Body.Close()
	if loginBody["username"] != "family1" || loginBody["role"] != "member" || loginBody["principal_id"] != member.ID {
		t.Fatalf("unexpected member login body: %+v", loginBody)
	}

	statusReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/auth/status", nil)
	statusReq.AddCookie(memberCookie)
	statusResp, err := http.DefaultClient.Do(statusReq)
	if err != nil {
		t.Fatal(err)
	}
	var statusBody map[string]any
	_ = json.NewDecoder(statusResp.Body).Decode(&statusBody)
	_ = statusResp.Body.Close()
	if statusBody["username"] != "family1" || statusBody["role"] != "member" || statusBody["principal_id"] != member.ID {
		t.Fatalf("/api/auth/status returned wrong principal: %+v", statusBody)
	}

	// 3. Member MUST get 403 owner_required on /api/auth/agent-credentials!
	credReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/auth/agent-credentials", nil)
	credReq.AddCookie(memberCookie)
	credResp, err := http.DefaultClient.Do(credReq)
	if err != nil {
		t.Fatal(err)
	}
	var credBody map[string]any
	_ = json.NewDecoder(credResp.Body).Decode(&credBody)
	_ = credResp.Body.Close()
	if credResp.StatusCode != http.StatusForbidden || credBody["code"] != "owner_required" {
		t.Fatalf("member agent-credentials = (%d, %+v), want 403 owner_required", credResp.StatusCode, credBody)
	}

	// 4. Member password change revokes ONLY member's session and leaves owner's session intact!
	csrf := loginBody["csrf"].(string)
	pwReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/auth/password", strings.NewReader(`{"current_password":"member-pass-123456","new_password":"member-pass-updated"}`))
	pwReq.Header.Set("Content-Type", "application/json")
	pwReq.Header.Set("X-MDD-CSRF-Token", csrf)
	pwReq.AddCookie(memberCookie)
	pwResp, err := http.DefaultClient.Do(pwReq)
	if err != nil || pwResp.StatusCode != http.StatusOK {
		t.Fatalf("member password change failed: resp=%v err=%v", pwResp, err)
	}
	_ = pwResp.Body.Close()
	if _, ok := mgr.Session(memberCookie.Value); ok {
		t.Fatal("member old session survived password change")
	}
	if _, ok := mgr.Session(ownerLogin.Token); !ok {
		t.Fatal("member password change wrongly revoked owner session!")
	}
}
