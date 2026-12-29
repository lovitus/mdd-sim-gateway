package notifications

import (
	"testing"
	"time"
)

func TestMemberScopedChannelBlocksSystemEventsAndEnforcesLiveSMSGrant(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()

	// Configure a webhook owned by a member principal AND a Bark channel owned by global owner.
	cfg, err := store.Config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Webhook.Enabled = true
	cfg.Webhook.OwnerPrincipalID = "prn-member-1"
	cfg.Webhook.URL = "https://203.0.113.10/member-hook"
	cfg.Webhook.Events = Subscriptions{
		IncomingSMS:        true,
		IncomingCall:       true,
		HostAlert:          true,
		ActivationReminder: true,
		LineUnrecoverable:  true,
	}
	cfg.Bark.Enabled = true
	cfg.Bark.OwnerPrincipalID = "" // Global owner channel
	cfg.Bark.URL = "https://api.day.app/owner-key"
	cfg.Bark.Events = Subscriptions{
		IncomingSMS:        true,
		IncomingCall:       true,
		HostAlert:          true,
		ActivationReminder: true,
		LineUnrecoverable:  true,
	}
	if _, _, err := store.PutConfigExpected(cfg.Revision, cfg, now); err != nil {
		t.Fatal(err)
	}

	readSMSAllowed := false
	ringAllowed := true
	store.SetEventAuthorizer(func(ownerPrincipalID, eventType, lineID string) bool {
		if ownerPrincipalID != "prn-member-1" {
			return false
		}
		switch eventType {
		case EventIncomingSMS:
			return readSMSAllowed && lineID == "line-b"
		case EventIncomingCall:
			return ringAllowed && lineID == "line-b"
		default:
			return false
		}
	})

	// 1. Host alert must NEVER target the member channel (owner channel only).
	hostEvt, hostDeliv, _, err := store.Intake(Event{
		SourceID: "host-1", Type: EventHostAlert,
		Title: "Disk full", Text: "95%", Peer: "disk", OccurredAt: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(hostEvt.Targets) != 1 || hostEvt.Targets[0] != ChannelBark || len(hostDeliv) != 1 {
		t.Fatalf("host alert leaked to member channel: targets=%v", hostEvt.Targets)
	}

	// 2. Incoming OTP SMS on line-b when read_received_sms=false must NOT target member channel!
	otpEvt, _, _, err := store.Intake(Event{
		SourceID: "sms-otp-1", Type: EventIncomingSMS, LineID: "line-b", CardID: "8901260000000000001",
		Transport: "vowifi", Title: "OTP", Text: "Your code is 123456", Peer: "+14155550100", OccurredAt: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(otpEvt.Targets) != 1 || otpEvt.Targets[0] != ChannelBark {
		t.Fatalf("OTP SMS leaked to member channel without read_received_sms: targets=%v", otpEvt.Targets)
	}

	// 3. Grant read_received_sms=true -> intake targets both member webhook and owner bark;
	// then revoke read_received_sms BEFORE Claim -> pending member webhook delivery cancels fail-closed!
	readSMSAllowed = true
	smsEvt, smsDeliv, _, err := store.Intake(Event{
		SourceID: "sms-auth-2", Type: EventIncomingSMS, LineID: "line-b", CardID: "8901260000000000001",
		Transport: "vowifi", Title: "SMS", Text: "Allowed SMS", Peer: "+14155550100", OccurredAt: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(smsEvt.Targets) != 2 || len(smsDeliv) != 2 {
		t.Fatalf("expected both webhook & bark targets when authorized, got %v", smsEvt.Targets)
	}
	var memberDeliveryID string
	for _, d := range smsDeliv {
		if d.Channel == ChannelWebhook {
			memberDeliveryID = d.DeliveryID
		}
	}
	// Revoke before Claim:
	readSMSAllowed = false
	_, _, _, claimed, err := store.Claim(memberDeliveryID, now.Add(time.Second))
	if err != nil {
		t.Fatalf("Claim after revoke err=%v", err)
	}
	if claimed {
		t.Fatal("expected pending member webhook delivery to be canceled after grant revocation, not claimed")
	}
	history, err := store.Deliveries(10)
	if err != nil {
		t.Fatal(err)
	}
	foundCanceled := false
	for _, d := range history {
		if d.DeliveryID == memberDeliveryID && d.State == DeliveryCanceled && d.Code == "notification_access_revoked" {
			foundCanceled = true
		}
	}
	if !foundCanceled {
		t.Fatalf("expected member delivery canceled with notification_access_revoked, got %+v", history)
	}
}
