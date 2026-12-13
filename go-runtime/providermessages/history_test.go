package providermessages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestConversationHistoryKeepsOlderPeersAndStablePages(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Unix(1800100000, 0)
	for i := 0; i < 105; i++ {
		event := validEvent()
		event.EventID = fmt.Sprintf("history-%d", i)
		event.Sender = "older-peer"
		if i > 0 {
			event.Sender = "recent-peer"
		}
		event.ObservedAt = at.Add(time.Duration(i) * time.Second)
		if _, _, err := store.Accept(event, event.ObservedAt); err != nil {
			t.Fatal(err)
		}
	}
	event := validEvent()
	threads, err := store.Conversations(event.LineID, "vowifi")
	if err != nil || len(threads) != 2 || threads[0].Count != 104 || threads[1].Peer != "older-peer" {
		t.Fatalf("threads=%+v err=%v", threads, err)
	}
	first, err := store.MessagePage(event.LineID, "vowifi", "recent-peer", "", 50)
	if err != nil || len(first.Messages) != 50 || first.NextBefore == "" {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	second, err := store.MessagePage(event.LineID, "vowifi", "recent-peer", first.NextBefore, 50)
	if err != nil || len(second.Messages) != 50 {
		t.Fatalf("second=%+v err=%v", second, err)
	}
	newEvent := validEvent()
	newEvent.EventID, newEvent.Sender = "new-arrival", "recent-peer"
	if _, _, err := store.Accept(newEvent, at.Add(200*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteHistory(event.LineID, "vowifi", "", []string{first.Messages[0].EventID}, false); err != nil {
		t.Fatal(err)
	}
	again, err := store.MessagePage(event.LineID, "vowifi", "recent-peer", first.NextBefore, 50)
	if err != nil || len(again.Messages) != len(second.Messages) {
		t.Fatalf("mutated page=%+v %v", again, err)
	}
	for i := range again.Messages {
		if again.Messages[i].EventID != second.Messages[i].EventID {
			t.Fatal("arrival/deletion shifted cursor")
		}
	}
	seen := make(map[string]bool)
	for _, record := range first.Messages {
		seen[record.EventID] = true
	}
	for _, record := range second.Messages {
		if seen[record.EventID] {
			t.Fatal("cursor duplicated record")
		}
	}
	last, err := store.MessagePage(event.LineID, "vowifi", "recent-peer", second.NextBefore, 50)
	if err != nil || len(last.Messages) != 4 || last.NextBefore != "" {
		t.Fatalf("last=%+v err=%v", last, err)
	}
	if _, err := store.MessagePage(event.LineID, "vowifi", "recent-peer", "invalid", 50); err == nil {
		t.Fatal("invalid cursor accepted")
	}
	if _, err := store.Conversations("", "vowifi"); err == nil {
		t.Fatal("unscoped conversation accepted")
	}
}

func TestHistoryHTTPDistinguishesBadQueryAndStoreFailure(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	handler, err := NewPublicHandler(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/v1/messages?page=true&line_id=line-1&transport=vowifi&before=bad",
		"/v1/messages?page=true&line_id=line-1&transport=vowifi&limit=501",
		"/v1/messages?page=true&line_id=line-1&transport=vowifi&peer=a&peer=b",
		"/v1/messages/conversations?line_id=line-1",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", path, response.Code)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/v1/messages?page=true&line_id=line-1&transport=vowifi",
		"/v1/messages/conversations?line_id=line-1&transport=vowifi",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("DB failure became %d: %s", response.Code, response.Body.String())
		}
	}
}

func TestPeerlessDeliveryFollowsExactConversationAndDeletion(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	submitted := validEvent()
	submitted.Kind, submitted.EventID, submitted.MessageID = KindSubmitted, "submitted-history", "message-history"
	submitted.Sender, submitted.Recipient = "", "recipient-a"
	submitted.Part, submitted.CallID = 1, "sip-history"
	if _, _, err := store.Accept(submitted, submitted.ObservedAt); err != nil {
		t.Fatal(err)
	}
	report := submitted
	report.EventID, report.Kind, report.MessageID = "delivery-history", KindDelivery, ""
	report.Sender, report.Recipient, report.Body, report.State = "", "", "", "delivered"
	if _, _, err := store.Accept(report, report.ObservedAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	threads, err := store.Conversations(submitted.LineID, "vowifi")
	if err != nil || len(threads) != 1 || threads[0].Count != 2 {
		t.Fatalf("delivery lost: %+v %v", threads, err)
	}
	page, err := store.MessagePage(submitted.LineID, "vowifi", "recipient-a", "", 100)
	if err != nil || len(page.Messages) != 2 || page.Messages[1].Kind != KindDelivery {
		t.Fatalf("page=%+v %v", page, err)
	}
	deleted, err := store.DeleteHistory(submitted.LineID, "vowifi", "recipient-a", nil, false)
	if err != nil || deleted != 2 {
		t.Fatalf("delete=%d %v", deleted, err)
	}
	if _, stored, err := store.Accept(report, report.ObservedAt.Add(2*time.Second)); err != nil || stored {
		t.Fatalf("deleted report replayed: %v %v", stored, err)
	}
}

func TestOutOfOrderDeliveryResolvesInConversationsPageAndDelete(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := time.Unix(1800200000, 0).UTC()
	// 1. Delivery arrives BEFORE Submitted (peerless on arrival, unresolved messageID).
	delivery := validEvent()
	delivery.EventID, delivery.Kind, delivery.MessageID = "del-ooo-1", KindDelivery, ""
	delivery.Sender, delivery.Recipient, delivery.Body = "", "", ""
	delivery.State, delivery.InReplyTo = "delivered", "sip-ooo-1"
	delivery.ObservedAt = base
	if _, _, err := store.Accept(delivery, base); err != nil {
		t.Fatal(err)
	}

	// Before submission arrives, delivery has no resolved peer yet.
	if threads, err := store.Conversations("line-1", "vowifi"); err != nil || len(threads) != 0 {
		t.Fatalf("unresolved delivery appeared in Conversations: %+v err=%v", threads, err)
	}
	// Empty-peer MessagePage MUST still return the unresolved delivery via bucketIndexLine.
	allPage, err := store.MessagePage("line-1", "vowifi", "", "", 50)
	if err != nil || len(allPage.Messages) != 1 || allPage.Messages[0].EventID != "del-ooo-1" {
		t.Fatalf("empty-peer MessagePage missed unresolved delivery: %+v err=%v", allPage, err)
	}

	// 2. Submitted arrives later with matching CallID and peer "+447700900001".
	submitted := validEvent()
	submitted.EventID, submitted.Kind, submitted.MessageID = "sub-ooo-1", KindSubmitted, "msg-ooo-1"
	submitted.Part, submitted.Sender, submitted.Recipient, submitted.Body = 1, "", "+447700900001", ""
	submitted.CallID = "sip-ooo-1"
	submitted.ObservedAt = base.Add(time.Second)
	if _, _, err := store.Accept(submitted, base.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	// Conversations & peer-filtered MessagePage MUST now include the prior out-of-order delivery.
	threads, err := store.Conversations("line-1", "vowifi")
	if err != nil || len(threads) != 1 || threads[0].Peer != "+447700900001" || threads[0].Count != 2 {
		t.Fatalf("Conversations after late submitted=%+v err=%v", threads, err)
	}
	peerPage, err := store.MessagePage("line-1", "vowifi", "+447700900001", "", 50)
	if err != nil || len(peerPage.Messages) != 2 || peerPage.Messages[0].EventID != "del-ooo-1" || peerPage.Messages[0].MessageID != "msg-ooo-1" {
		t.Fatalf("peer MessagePage after late submitted=%+v err=%v", peerPage, err)
	}

	// 3. Conflicting Submitted with same MessageID and a different peer demotes peerless delivery back to unresolved.
	conflictSub := validEvent()
	conflictSub.EventID, conflictSub.Kind, conflictSub.MessageID = "sub-ooo-conflict", KindSubmitted, "msg-ooo-1"
	conflictSub.Part, conflictSub.Sender, conflictSub.Recipient, conflictSub.Body = 2, "", "+447700900002", ""
	conflictSub.CallID = "sip-ooo-2"
	conflictSub.ObservedAt = base.Add(2 * time.Second)
	if _, _, err := store.Accept(conflictSub, base.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	page1, err := store.MessagePage("line-1", "vowifi", "+447700900001", "", 50)
	if err != nil || len(page1.Messages) != 1 || page1.Messages[0].EventID != "sub-ooo-1" {
		t.Fatalf("conflicting peer still claimed delivery: %+v err=%v", page1, err)
	}

	// 4. Deleting the conflicting Submitted restores unique peer resolution for the delivery.
	deleted, err := store.DeleteHistory("line-1", "vowifi", "", []string{"sub-ooo-conflict"}, false)
	if err != nil || deleted != 1 {
		t.Fatalf("delete conflict submitted=%d err=%v", deleted, err)
	}
	page1Restored, err := store.MessagePage("line-1", "vowifi", "+447700900001", "", 50)
	if err != nil || len(page1Restored.Messages) != 2 {
		t.Fatalf("peer MessagePage after conflict deleted=%+v err=%v", page1Restored, err)
	}

	// 5. Deleting sub-ooo-1 leaves del-ooo-1 without a peer (removed from Conversations, still in empty-peer MessagePage).
	deleted, err = store.DeleteHistory("line-1", "vowifi", "", []string{"sub-ooo-1"}, false)
	if err != nil || deleted != 1 {
		t.Fatalf("delete sub-ooo-1=%d err=%v", deleted, err)
	}
	if threads, err := store.Conversations("line-1", "vowifi"); err != nil || len(threads) != 0 {
		t.Fatalf("Conversations after submitted deleted=%+v err=%v", threads, err)
	}
	allPageAfter, err := store.MessagePage("line-1", "vowifi", "", "", 50)
	if err != nil || len(allPageAfter.Messages) != 1 || allPageAfter.Messages[0].EventID != "del-ooo-1" {
		t.Fatalf("empty-peer MessagePage after submitted deleted=%+v err=%v", allPageAfter, err)
	}
}

func TestMessagePageEmptyPeerIncludesAllPeersAndNullBytePeersNeverCollide(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := time.Unix(1800300000, 0).UTC()
	peers := []string{"peer-a", "peer-b", "a\x00b", "a"}
	for i, peer := range peers {
		event := validEvent()
		event.EventID = fmt.Sprintf("evt-%d", i)
		event.Sender = peer
		event.ObservedAt = base.Add(time.Duration(i) * time.Second)
		if _, _, err := store.Accept(event, event.ObservedAt); err != nil {
			t.Fatal(err)
		}
	}
	// Also add an unresolved delivery report (peer == "").
	del := validEvent()
	del.EventID, del.Kind, del.Sender, del.Recipient, del.Body = "evt-del", KindDelivery, "", "", ""
	del.State, del.InReplyTo = "delivered", "missing-call"
	del.ObservedAt = base.Add(10 * time.Second)
	if _, _, err := store.Accept(del, del.ObservedAt); err != nil {
		t.Fatal(err)
	}

	// Empty peer MUST return ALL 5 records for (line-1, vowifi).
	allPage, err := store.MessagePage("line-1", "vowifi", "", "", 50)
	if err != nil || len(allPage.Messages) != 5 {
		t.Fatalf("empty-peer MessagePage len=%d err=%v", len(allPage.Messages), err)
	}
	// Prefix-overlapping lineID "line-10" must not leak into "line-1".
	otherLine := validEvent()
	otherLine.LineID, otherLine.EventID, otherLine.Sender = "line-10", "evt-other-line", "peer-a"
	if _, _, err := store.Accept(otherLine, base.Add(11*time.Second)); err != nil {
		t.Fatal(err)
	}
	// Null byte in peer must not collide with shorter prefix.
	pageA, err := store.MessagePage("line-1", "vowifi", "a", "", 50)
	if err != nil || len(pageA.Messages) != 1 || pageA.Messages[0].Sender != "a" {
		t.Fatalf("peer='a' page=%+v err=%v", pageA, err)
	}
	pageAB, err := store.MessagePage("line-1", "vowifi", "a\x00b", "", 50)
	if err != nil || len(pageAB.Messages) != 1 || pageAB.Messages[0].Sender != "a\x00b" {
		t.Fatalf("peer='a\\x00b' page=%+v err=%v", pageAB, err)
	}
	threads, err := store.Conversations("line-1", "vowifi")
	if err != nil || len(threads) != 4 {
		t.Fatalf("Conversations len=%d threads=%+v err=%v", len(threads), threads, err)
	}
}
