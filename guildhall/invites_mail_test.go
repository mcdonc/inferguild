package main

// The invite mail's tests (#117, #127): what one mint sends, what
// one dead relay costs, and the founder's self-execution — the
// mint path that exists only at the journey's start. The lane
// proof runs against the scratch relay the founder-mail lane
// (#121) uses — a real SMTP conversation, not a fake — because
// the invite is the load-bearing mail: the inbox is JOINING step
// 1. The posture tests pin the degradation: no relay means
// hand-delivery with the code intact, and a dead relay means one
// loud error line with the code still minted, single-use, and
// retrievable.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/mail"
)

// TestInviteMailLane is the acceptance proof (#127): one mint
// drives exactly one invite mail through a real SMTP conversation,
// and the mail carries the signup URL, the sponsor and cosigner
// names, the reason, and the expiry — proven against the scratch
// relay, the same listener the founder-mail lane runs on.
func TestInviteMailLane(t *testing.T) {
	s := serveScratch(t)
	srv, _, memberTokens := inviteHall(
		t, strict(), "founder",
		&mail.SMTP{Addr: s.ln.Addr().String(), From: "hall@g.example"},
		"founder",
	)
	status, body := inviteDo(t, srv, memberTokens["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated {
		t.Fatalf("mint: %d %s", status, body)
	}
	var att struct {
		Code      string `json:"code"`
		SignupURL string `json:"signup_url"`
		Expires   string `json:"expires"`
	}
	if err := json.Unmarshal([]byte(body), &att); err != nil {
		t.Fatalf("decode mint reply: %v", err)
	}
	msg := s.wait(t)
	if msg.from != "<hall@g.example>" || msg.to != "<cy@example.com>" {
		t.Fatalf("envelope = %q → %q", msg.from, msg.to)
	}
	ts, err := time.Parse(time.RFC3339Nano, att.Expires)
	if err != nil {
		t.Fatalf("the mint reply's expiry %q does not parse: %v",
			att.Expires, err)
	}
	expiry := ts.UTC().Format("2 January 2006")
	for _, want := range []string{
		"Subject: your invitation to Longhall",
		"To: cy@example.com",
		"founder — the guild's founder — invited you directly.",
		"my brother",
		"Open this link to sign up:",
		att.SignupURL,
		"The invitation expires " + expiry,
	} {
		if !strings.Contains(msg.data, want) {
			t.Errorf("mail lacks %q:\n%s", want, msg.data)
		}
	}
	if att.SignupURL != "http://hall.example/signup/"+att.Code {
		t.Errorf("signup url = %q, want the confirm page's link", att.SignupURL)
	}
	// Exactly one mail per mint: the relay accepted nothing else.
	// The sleep only bounds how long the test listens for a
	// duplicate that would have to come from a code bug landing
	// within it.
	time.Sleep(250 * time.Millisecond)
	select {
	case extra := <-s.mails:
		t.Errorf("one mint mailed twice:\n%s", extra.data)
	default:
	}
}

// TestFounderSelfExecutes pins the prerogative: a one-member
// guild's founder drafts and the invitation is minted at once —
// sponsor and cosigner both the founder — while a non-founder's
// draft waits at drafted even on the same hall.
func TestFounderSelfExecutes(t *testing.T) {
	sender := &fakeSender{}
	srv, led, memberTokens := inviteHall(
		t, generous(), "founder", sender, "founder", "ada",
	)
	status, body := inviteDo(t, srv, memberTokens["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated {
		t.Fatalf("founder draft: %d %s", status, body)
	}
	if !strings.Contains(body, `"status":"minted"`) &&
		!strings.Contains(body, `"status": "minted"`) {
		t.Fatalf("founder draft did not self-execute: %s", body)
	}
	sender.waitCalls(t, 1)
	if sender.callCount() != 1 {
		t.Fatalf("%d mails for the founder's mint; want one",
			sender.callCount())
	}
	inv, err := led.Invitations()
	if err != nil || len(inv) != 1 ||
		inv[0].Sponsor != "founder" || inv[0].Cosigner != "founder" {
		t.Fatalf("attestation = %+v, %v; founder on both legs", inv, err)
	}

	// A non-founder on the same hall drafts into the gate.
	status, body = inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"dee","email":"dee@example.com","reason":"a friend"}`)
	if status != http.StatusCreated ||
		strings.Contains(body, `"status":"minted"`) {
		t.Fatalf("non-founder self-execute: %d %s", status, body)
	}
}

// TestMailPosture pins the degradation paths: no relay configured —
// the mint stands, the code is retrievable, no mail is pretended;
// a dead relay — an error path, and the mint still stands with its
// code.
func TestMailPosture(t *testing.T) {
	// Mail off: the founder's mint answers 201 with the code, and
	// nothing was sent because nothing could be.
	srv, _, memberTokens := inviteHall(t, strict(), "founder", nil, "founder")
	status, body := inviteDo(t, srv, memberTokens["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"code"`) {
		t.Fatalf("mail-off mint: %d %s", status, body)
	}

	// Dead relay: the mint keeps the code minted, single-use, and
	// retrievable — the response carries it, and show returns it.
	// The failure is loud: one error line, not a quiet warning —
	// invites are load-bearing mail (#127). The send rides the
	// mint's own goroutine (#323), so the line is waited for, not
	// read at the handler's return.
	var sink lockedBuffer
	dead := &fakeSender{fail: errors.New("relay down")}
	srv2, _, keys2 := inviteHallLog(
		t, strict(), "founder", dead, bufferLogger(&sink), "founder",
	)
	status, body = inviteDo(t, srv2, keys2["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"code"`) {
		t.Fatalf("dead-relay mint: %d %s", status, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(sink.String(), "invite mail failed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no error line for the dead relay:\n%s",
				sink.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	var att struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &att); err != nil {
		t.Fatalf("decode: %v", err)
	}
	sc, body := inviteDo(t, srv2, keys2["founder"], http.MethodGet,
		"/invitations/"+intToStr(att.ID), "")
	if sc != http.StatusOK || !strings.Contains(body, `"code"`) {
		t.Fatalf("retrieval after dead relay: %d %s", sc, body)
	}
	if !strings.Contains(sink.String(), "invite mail failed") {
		t.Errorf("no error line for the dead relay:\n%s", sink.String())
	}
}
