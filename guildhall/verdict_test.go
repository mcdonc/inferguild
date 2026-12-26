package main

// The verdict mail's tests (#126): an approved proposal mails the
// member exactly once with the blessed id, the tier, the price,
// and the serve instruction; a denied proposal mails exactly once
// with the reason verbatim and the three doors — both proven
// against the scratch relay, the same listener the doorbell's lane
// runs on. The degradation shapes are pinned beside them: a member
// with no address on file skips with one log line and the verdict
// standing, and a dead relay costs one warning with the verdict
// untouched.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
)

// newVerdictSurface is the proposal surface with the verdict mail
// wired to sender (the scratch relay in the lane tests, a fake in
// the posture tests).
func newVerdictSurface(t *testing.T, sender mail.Sender) *surface {
	t.Helper()
	s := newSurface(t)
	s.q.vm = &verdictMail{
		sender: sender, from: "hall@g.example", guild: "testguild",
		led: s.led, log: discardLogger(),
	}
	return s
}

// recordAddress puts the member's invite address on file, the way
// the draft flow (#127) records it.
func recordAddress(t *testing.T, s *surface, member, addr string) {
	t.Helper()
	if err := s.led.EnsureMember(member); err != nil {
		t.Fatalf("ensure %s: %v", member, err)
	}
	if err := s.led.RecordAddress(member, addr); err != nil {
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

// TestVerdictApprovedLane is the acceptance proof's accepted half:
// one approve drives exactly one mail to the member's address on
// file, carrying the blessed id, the tier and price the founder
// set, and the nothing-to-do instruction.
func TestVerdictApprovedLane(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf, "daemon", "cy@example.com")
	surf.propose("daemon", "qwen3-14b-q4", "gguf", 'c', 32768, 1000)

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
		"Subject: testguild: blessed — qwen3-14b-q4",
		"To: cy@example.com",
		"member     daemon",
		"model      qwen3-14b-q4",
		"tier       t2",
		"price      2 in / 4 out groats per K-token",
		"nothing for you to do",
		"starts serving on its own",
		"Book of Rates",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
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
	recordAddress(t, surf, "daemon", "cy@example.com")
	// 'b' / 200 MiB is the fixture's cataloged glm-4.7-flash set.
	surf.propose("daemon", "glm-4.7-flash", "gguf", 'b', 131072, 200)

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
		"Subject: testguild: blessed — glm-4.7-flash",
		"tier       t2",
		"price      3 in / 6 out groats per K-token",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
	assertOneMail(t, s)
}

// TestVerdictDeniedLane is the acceptance proof's denied half: one
// deny drives exactly one mail carrying the reason verbatim and
// the three doors, and the queue row is gone behind it.
func TestVerdictDeniedLane(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf, "daemon", "cy@example.com")
	surf.propose("daemon", "mistral-7b-q4", "gguf", 'd', 32768, 1000)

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
		"Subject: testguild: not blessed — mistral-7b-q4",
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
	if _, pending := surf.led.PendingProposal(
		"daemon", "mistral-7b-q4",
	); pending != nil {
		t.Fatal("the denied draft is still in the queue")
	}
}

// TestVerdictConcurrentApproves pins the exactly-once invariant
// under contention: two approves racing one queued row serialize
// on decideMu, exactly one decides (the other reads 404), and the
// member gets exactly one mail. A second deciding surface without
// the lock would double-mail — this test is the tripwire.
func TestVerdictConcurrentApproves(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf, "daemon", "cy@example.com")
	surf.propose("daemon", "qwen3-14b-q4", "gguf", 'c', 32768, 1000)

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
	if !strings.Contains(msg.data, "Subject: testguild: blessed — qwen3-14b-q4") {
		t.Errorf("the racing winner's mail is the wrong one:\n%s", msg.data)
	}
	assertOneMail(t, s)
}

// TestVerdictNamespacedID pins the --as case in the mail: the
// blessed mail carries the entry id the approval used, and names
// the draft's id beside it.
func TestVerdictNamespacedID(t *testing.T) {
	s := serveScratch(t)
	surf := newVerdictSurface(t,
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"})
	recordAddress(t, surf, "daemon", "cy@example.com")
	surf.propose("daemon", "qwen3-14b-q4", "gguf", 'c', 32768, 1000)

	status, body := surf.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
		"as": "daemon/qwen3-14b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("approve --as: %d: %s", status, body)
	}
	msg := s.wait(t)
	for _, want := range []string{
		"Subject: testguild: blessed — daemon/qwen3-14b-q4",
		"model      daemon/qwen3-14b-q4",
		"your draft was qwen3-14b-q4",
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
}

// TestVerdictNoAddressSkips pins the founder's shape: a member
// with no address on file gets no mail, the hall logs one line,
// and the verdict stands regardless.
func TestVerdictNoAddressSkips(t *testing.T) {
	surf := newVerdictSurface(t, &fakeSender{})
	var sink lockedBuffer
	surf.q.vm.log = bufferLogger(&sink)
	surf.propose("daemon", "mistral-7b-q4", "gguf", 'd', 32768, 1000)

	status, body := surf.post("/catalog/proposals/deny", map[string]any{
		"member": "daemon", "model": "mistral-7b-q4",
		"reason": "the quant does not clear the floor",
	})
	if status != http.StatusOK {
		t.Fatalf("deny: %d: %s", status, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(sink.String(), "no address on file") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no skip line for the addressless member:\n%s",
				sink.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	fake := surf.q.vm.sender.(*fakeSender)
	if fake.callCount() != 0 {
		t.Errorf("%d mails for a member with no address on file",
			fake.callCount())
	}
	// The verdict stands: the row is decided, the reason recorded.
	if _, pending := surf.led.PendingProposal(
		"daemon", "mistral-7b-q4",
	); pending != nil {
		t.Fatal("the denial did not stand without an address")
	}
	events, err := surf.led.Events("daemon")
	if err != nil || len(events) != 1 ||
		events[0].Kind != ledger.EventModelDenied {
		t.Fatalf("the denial is not in the events: %v %+v", err, events)
	}
}

// TestVerdictDeadRelay pins the failure posture on the approved
// half: a dead relay costs one warning line, and the blessing is
// unaffected — the catalog gains the entry at a new version, the
// watch's side of the loop unbroken.
func TestVerdictDeadRelay(t *testing.T) {
	surf := newVerdictSurface(t,
		// Port 1 on the loopback: nothing listens there.
		&mail.SMTP{Addr: "127.0.0.1:1", From: "hall@g.example"})
	var sink lockedBuffer
	surf.q.vm.log = bufferLogger(&sink)
	recordAddress(t, surf, "daemon", "cy@example.com")
	surf.propose("daemon", "qwen3-14b-q4", "gguf", 'c', 32768, 1000)

	status, body := surf.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(sink.String(), "verdict mail failed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no warning line for the dead relay:\n%s",
				sink.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	doc, err := catalog.Load(surf.catPath)
	if err != nil || doc.Version != 2 || len(doc.Models) != 3 {
		t.Fatalf("the blessing did not survive the dead relay: "+
			"%v version %d models %d", err, doc.Version, len(doc.Models))
	}
}

// TestVerdictOffRidesTheDoorbell pins the off shape: no inbox
// configured builds no verdict sender, exactly like the doorbell.
func TestVerdictOffRidesTheDoorbell(t *testing.T) {
	if vm := verdictMailOf(
		notifyCfg{}, "", "g", nil, discardLogger(),
	); vm != nil {
		t.Fatalf("an empty inbox built a verdict sender: %+v", vm)
	}
	if vm := verdictMailOf(
		notifyCfg{email: "founder@g.example"},
		"relay:2525", "g", nil, discardLogger(),
	); vm == nil || vm.from != "founder@g.example" {
		t.Fatalf("the on shape did not resolve its From: %+v", vm)
	}
	if vm := verdictMailOf(
		notifyCfg{email: "founder@g.example", from: "hall@g.example"},
		"relay:2525", "g", nil, discardLogger(),
	); vm == nil || vm.from != "hall@g.example" {
		t.Fatalf("the From override was ignored: %+v", vm)
	}
}
