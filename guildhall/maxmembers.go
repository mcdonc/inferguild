package main

// The member cap (#280): the guild's size knob — "closed guild,
// open at N" made a mechanical fact the hall enforces. The flag is
// declared beside the invite flags (addInviteFlags), the rulebook
// owns the pure gate and its words (internal/invite's MayAdmit),
// and this file is the seam: the ledger's counts feed the gate,
// and the gates answer the draft, the badge, and the two mint
// doors.

import (
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// admitGate answers whether a mint for invitee may land at the
// guild's size cap (#280): a redemption grows the guild when the
// invitee is a new name or one the founder disabled — the grant
// re-admits the disabled and adds the new — and the gate refuses a
// growth at the cap with the rulebook's sentence, so a code minted
// before the cap was hit cannot push the guild past it. A
// redemption for a member who already counts grows nothing and
// passes; a cap of 0 is no cap at all. The refusal is
// invite.GuildFull; anything else is a store fault, and the
// caller answers it its own way.
func admitGate(
	led *ledger.Store, maxMembers int, invitee string,
) error {
	if maxMembers <= 0 {
		return nil
	}
	grows, err := led.AdmitGrowth(invitee)
	if err != nil {
		return err
	}
	if !grows {
		return nil
	}
	members, err := led.MemberCount()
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

// draftGate runs the rulebook's word on one draft, the size cap
// first (#280): the cap binds everyone — the founder included,
// because it is a capacity rule, not a trust rule — and then the
// member's own tenure and standing. A refusal writes its own
// response; ok false means stop.
func (s *inviteSurface) draftGate(
	w http.ResponseWriter,
	frame invite.Guild,
	member string,
) bool {
	members, err := s.led.MemberCount()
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
	facts, err := s.factsOf(member)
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
