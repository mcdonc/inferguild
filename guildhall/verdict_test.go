package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/internal/testutil"
)

func newVerdictSurface(t *testing.T, sender mail.Sender) *surface {
	t.Helper()
	s := newSurface(t)
	s.q.vm = &verdictMail{
		sender: sender, from: "hall@g.example", guild: "testguild",
		led: s.led, log: discardLogger(), senders: newMailSenders(discardLogger()),
	}
	return s
}

func recordAddress(t *testing.T, s *surface) {
	ctx := context.Background()
	t.Helper()
	if err := s.led.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("ensure daemon: %v", err)
	}
	if err := s.led.RecordAddress(ctx, "daemon", "cy@example.com"); err != nil {
		t.Fatalf("record address: %v", err)
	}
}

// assertOneMail fails the test when a second mail arrived behind
// the one the lane waited for. The sleep only bounds how long the
// test listens for a duplicate that would have to come from a code
// bug landing within it.
func assertOneMail(t *testing.T, s *scratchRelay) {
	t.Helper()
	time.Sleep(250 * time.Millisecond)
	select {
	case extra := <-s.mails:
		t.Errorf("one verdict mailed twice:\n%s", extra.data)
	default:
	}
}

func TestVerdictApprovedLane(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf)
	surf.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768, 14000000000, 24576)

	status, body := surf.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
		"tier": "t2", "price_in": 2, "price_out": 4,
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	msg := s.wait(t)
	if msg.from != "<hall@g.example>" || msg.to != "<cy@example.com>" {
		t.Fatalf("envelope = %q → %q", msg.from, msg.to)
	}
	for _, want := range []string{
		"Subject: testguild: blessed - qwen3-14b-q4",
		"To: cy@example.com",
		"member     daemon",
		"model      qwen3-14b-q4",
		"tier       t2",
		"price      2 in / 4 out groats per K-token",
		"nothing for you to do",
		"checks its config's declared",
		"facts against the signed entry",
		"starts serving on its own",
		"Book of Rates",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
	// The retired hash lane's vocabulary stays out of the mail: the
	// node checks words, never bytes (#536).
	for _, gone := range []string{"re-hash", "digest"} {
		if strings.Contains(msg.data, gone) {
			t.Errorf("mail still carries %q:\n%s", gone, msg.data)
		}
	}
	assertOneMail(t, s)
}

// TestVerdictAlreadyBlessedMail pins the crash-recovery shape: the
// catalog already carries the draft's exact bytes, so the approve
// takes the merge's already-blessed path — and it is still a fresh
// decision for the queue row, so the member gets the one mail, at
// the standing entry's own tier and price, not the derived
// defaults this call would have suggested.
func TestVerdictAlreadyBlessedMail(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf)

	surf.propose("daemon", "glm-4.7-flash", "q3_k_xl", 131072, 0, 0)

	status, body := surf.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	var result approveResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if !result.AlreadyBlessed || result.Tier != "t2" ||
		result.Price.InPer1k != 3 || result.Price.OutPer1k != 6 {
		t.Fatalf("the reply lost the standing entry's policy: %+v", result)
	}
	msg := s.wait(t)
	for _, want := range []string{
		"Subject: testguild: blessed - glm-4.7-flash",
		"tier       t2",
		"price      3 in / 6 out groats per K-token",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
	assertOneMail(t, s)
}

func TestVerdictDeniedLane(t *testing.T) {
	ctx := context.Background()
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf)
	surf.propose("daemon", "mistral-7b-q4", "q4_k_m", 32768, 7000000000, 16384)

	const reason = "that id names a model the guild does not stand behind"
	status, body := surf.post("/catalog/proposals/deny", map[string]any{
		"member": "daemon", "model": "mistral-7b-q4", "reason": reason,
	})
	if status != http.StatusOK {
		t.Fatalf("deny: %d: %s", status, body)
	}
	msg := s.wait(t)
	if msg.to != "<cy@example.com>" {
		t.Fatalf("envelope to = %q", msg.to)
	}
	for _, want := range []string{
		"Subject: testguild: not blessed - mistral-7b-q4",
		"model      mistral-7b-q4",
		reason,
		"1. Serve a model the catalog already carries",
		"2. Fix what the reason names and re-propose",
		"3. Let the denial stand",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
	assertOneMail(t, s)
	if _, pending := surf.led.PendingProposal(ctx,
		"daemon", "mistral-7b-q4",
	); pending != nil {
		t.Fatal("the denied draft is still in the queue")
	}
}

func TestVerdictConcurrentApproves(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf)
	surf.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768, 14000000000, 24576)

	type outcome struct {
		status int
	}
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() {
			status, _ := surf.post("/catalog/proposals/approve",
				map[string]any{"member": "daemon", "model": "qwen3-14b-q4"})
			results <- outcome{status: status}
		}()
	}
	ok200 := 0
	for i := 0; i < 2; i++ {
		switch (<-results).status {
		case http.StatusOK:
			ok200++
		case http.StatusNotFound:
		default:
			t.Fatalf("a racing approve answered neither 200 nor 404")
		}
	}
	if ok200 != 1 {
		t.Fatalf("%d approves decided one queued row; want exactly one",
			ok200)
	}
	msg := s.wait(t)
	if !strings.Contains(msg.data, "Subject: testguild: blessed - qwen3-14b-q4") {
		t.Errorf("the racing winner's mail is the wrong one:\n%s", msg.data)
	}
	assertOneMail(t, s)
}

func TestVerdictNamespacedID(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf)
	surf.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768, 14000000000, 24576)

	status, body := surf.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
		"as": "daemon/qwen3-14b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("approve --as: %d: %s", status, body)
	}
	msg := s.wait(t)
	for _, want := range []string{
		"Subject: testguild: blessed - daemon/qwen3-14b-q4",
		"model      daemon/qwen3-14b-q4",
		"your draft was qwen3-14b-q4",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
}

func TestVerdictNoAddressSkips(t *testing.T) {
	ctx := context.Background()
	surf := newVerdictSurface(t, &fakeSender{})
	var sink lockedBuffer
	surf.q.vm.log = bufferLogger(&sink)
	surf.propose("daemon", "mistral-7b-q4", "q4_k_m", 32768, 7000000000, 16384)

	status, body := surf.post("/catalog/proposals/deny", map[string]any{
		"member": "daemon", "model": "mistral-7b-q4",
		"reason": "the quant does not clear the floor",
	})
	if status != http.StatusOK {
		t.Fatalf("deny: %d: %s", status, body)
	}
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "no address on file")
	}) {
		t.Fatalf("no skip line for the addressless member:\n%s",
			sink.String())
	}
	fake := surf.q.vm.sender.(*fakeSender)
	if fake.callCount() != 0 {
		t.Errorf("%d mails for a member with no address on file",
			fake.callCount())
	}

	if _, pending := surf.led.PendingProposal(ctx,
		"daemon", "mistral-7b-q4",
	); pending != nil {
		t.Fatal("the denial did not stand without an address")
	}
	events, err := surf.led.Events(ctx, "daemon")
	if err != nil || len(events) != 1 ||
		events[0].Kind != ledger.EventModelDenied {
		t.Fatalf("the denial is not in the events: %v %+v", err, events)
	}
}

func TestVerdictDeadRelay(t *testing.T) {
	surf := newVerdictSurface(t,

		&mail.SMTP{Addr: "127.0.0.1:1", From: "hall@g.example"})
	var sink lockedBuffer
	surf.q.vm.log = bufferLogger(&sink)
	recordAddress(t, surf)
	surf.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768, 14000000000, 24576)

	status, body := surf.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "verdict mail failed")
	}) {
		t.Fatalf("no warning line for the dead relay:\n%s", sink.String())
	}
	doc, err := catalog.Load(surf.catPath, nil)
	if err != nil || doc.Version != 2 || len(doc.Models) != 3 {
		t.Fatalf("the blessing did not survive the dead relay: "+
			"%v version %d models %d", err, doc.Version, len(doc.Models))
	}
}

func TestVerdictOffRidesTheDoorbell(t *testing.T) {
	if vm := verdictMailOf(
		notifyCfg{}, "", "g", nil, discardLogger(), newMailSenders(discardLogger()),
	); vm != nil {
		t.Fatalf("an empty inbox built a verdict sender: %+v", vm)
	}
	if vm := verdictMailOf(
		notifyCfg{email: "founder@g.example"},
		"relay:2525", "g", nil, discardLogger(), newMailSenders(discardLogger()),
	); vm == nil || vm.from != "founder@g.example" {
		t.Fatalf("the on shape did not resolve its From: %+v", vm)
	}
	if vm := verdictMailOf(
		notifyCfg{email: "founder@g.example", from: "hall@g.example"},
		"relay:2525", "g", nil, discardLogger(), newMailSenders(discardLogger()),
	); vm == nil || vm.from != "hall@g.example" {
		t.Fatalf("the From override was ignored: %+v", vm)
	}
}
