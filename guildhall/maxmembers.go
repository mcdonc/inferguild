package main

// The member cap (#280): the guild's size knob — "closed guild,
// open at N" made a mechanical fact the hall enforces. The flag is
// declared beside the invite flags (addInviteFlags), the rulebook
// owns the pure gate and its words (internal/invite's MayAdmit),
// and this file is the seam: the ledger's counts feed the gate,
// and the gates answer the draft, the badge, and the two mint
// doors.

import (
	"context"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
)

func admitGate(
	ctx context.Context,
	led *ledger.Store, maxMembers int, invitee string,
) error {
	if maxMembers <= 0 {
		return nil
	}
	grows, err := led.AdmitGrowth(ctx, invitee)
	if err != nil {
		return err
	}
	if !grows {
		return nil
	}
	members, err := led.MemberCount(ctx)
	if err != nil {
		return err
	}
	// MayAdmit reads only the cap from the frame, and the redeem
	// sites hold no full rulebook frame; the count is the gate's
	// whole subject.
	return invite.MayAdmit(invite.Guild{
		Now:    time.Now(),
		Limits: invite.Limits{MaxMembers: maxMembers},
	}, members)
}

func (s *inviteSurface) draftGate(
	ctx context.Context,
	w http.ResponseWriter,
	frame invite.Guild,
	member string,
) bool {
	members, err := s.led.MemberCount(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	if err := invite.MayAdmit(frame, members); err != nil {
		// 403 with the rulebook's sentence: the refusal is the
		// account badge's reason, word for word.
		http.Error(w, err.Error(), http.StatusForbidden)
		return false
	}
	facts, err := s.factsOf(ctx, member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	if err := invite.MayDraft(frame, facts); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return false
	}
	return true
}
