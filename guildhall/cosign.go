package main

// The cosign doorbell (#517): one mail per draft that enters the
// pending-cosign queue, to every member eligible to cosign it.
// The blessing queue rings the founder's doorbell (#121) and the
// verdict mail answers it (#126); the cosign queue was the one
// queue with no doorbell — a draft sat until a member happened to
// run guild invite pending. The mail is advisory, best-effort,
// and one per draft at draft time: the queue stays the record,
// and a missed mail costs a delayed signature, not a lost draft.
// guild invite pending stays the fallback. The transport is the
// hall's founder-mail config (#121's flags) — the relay the
// verdict mail rides — and nil (no inbox configured) mails
// nothing. Eligibility is the rulebook's own MayCosign, recomputed
// at draft time and not tracked afterwards: cohort members (tenure
// waived, fairness floor still applying), members past the cosign
// share, and the founder, who passes unconditionally — the same
// rule for everyone, no special case. The sponsor is out:
// DistinctCosigner would refuse them anyway.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
)

// cosignMail is the cosign notice's wired shape: the transport,
// the guild's name for the subject, and the log. Built once at
// boot beside the doorbell; nil (no inbox configured) mails
// nothing.
type cosignMail struct {
	sender mail.Sender
	guild  string
	log    *slog.Logger
	// senders tracks the notice's send goroutines, so the
	// shutdown cancels and joins them instead of abandoning them
	// mid-retry (#453).
	senders *mailSenders
}

func cosignMailOf(
	c notifyCfg,
	smtpAddr, guild string,
	log *slog.Logger,
	senders *mailSenders,
) *cosignMail {
	s := c.senderOf(smtpAddr)
	if s == nil {
		return nil
	}
	return &cosignMail{
		sender: s, guild: guild, log: log, senders: senders,
	}
}

// notifyCosigners mails a fresh draft's eligible cosigners. It
// rides the draft's own reply: mail off or a failed send never
// fails the draft — the row is the record, and guild invite
// pending stays the way the queue speaks when the mail does not.
func (s *inviteSurface) notifyCosigners(
	inv *ledger.Invitation, frame invite.Guild,
) {
	if s.cosign == nil {
		s.log.Warn(
			"invitation drafted but cosign mail is off — the draft "+
				"waits in the queue, and guild invite pending is the "+
				"only doorbell",
			"invite", inv.ID, "sponsor", inv.Sponsor,
		)
		return
	}
	// The send rides its own goroutine and outlives the draft's
	// reply; the senders' context bounds it, so the shutdown's
	// cancel wakes the backoff instead of the process exiting
	// under it (#453).
	s.cosign.senders.start("cosign notice", func(ctx context.Context) {
		s.mailCosigners(ctx, inv, frame)
	})
}

// mailCosigners walks the guild's enabled members in creation
// order and mails the ones the draft-time frame admits: the
// sponsor out (DistinctCosigner), the tenure-short and the
// floor-past out (MayCosign), and the addressless out (nowhere
// to send). Every skip is a log line, and the walk goes on.
func (s *inviteSurface) mailCosigners(
	ctx context.Context, inv *ledger.Invitation, frame invite.Guild,
) {
	names, err := s.led.GuildMembers(ctx)
	if err != nil {
		s.cosign.log.Warn(
			"cosign notice skipped — the member list could not be "+
				"read; the draft stays queued, and guild invite "+
				"pending is the fallback",
			"invite", inv.ID, "err", err,
		)
		return
	}
	for _, name := range names {
		if name == inv.Sponsor {
			// The sponsor is out: DistinctCosigner would refuse
			// their signature, so the notice would mail a refusal.
			continue
		}
		facts, err := s.factsOf(ctx, name)
		if err != nil {
			s.cosign.log.Warn(
				"cosign notice skipped a member — the facts could "+
					"not be read",
				"invite", inv.ID, "member", name, "err", err,
			)
			continue
		}
		if invite.MayCosign(frame, facts) != nil {
			continue
		}
		to, ok, err := s.led.AddressOf(ctx, name)
		if err != nil {
			s.cosign.log.Warn(
				"cosign notice skipped a member — the address "+
					"lookup failed",
				"invite", inv.ID, "member", name, "err", err,
			)
			continue
		}
		if !ok {
			s.cosign.log.Info(
				"cosign notice skipped: no address on file",
				"invite", inv.ID, "member", name,
			)
			continue
		}
		s.sendCosignNotice(ctx, inv, to)
	}
}

// sendCosignNotice mails one eligible cosigner. The failure is a
// warn line and the walk goes on: the draft stays queued either
// way, and the next member still hears.
func (s *inviteSurface) sendCosignNotice(
	ctx context.Context, inv *ledger.Invitation, to string,
) {
	subject, body := cosignNoticeMail(s.cosign.guild, inv)
	if err := mail.SendWithRetry(
		ctx, s.cosign.sender, to, subject, body, mail.RetryCfg{},
	); err != nil {
		s.cosign.log.Warn(
			"cosign notice failed — the draft stays queued, intact; "+
				"the queue is the source of truth",
			"invite", inv.ID, "to", to, "err", err,
		)
		return
	}
	s.cosign.log.Info(
		"cosign notice mailed", "invite", inv.ID, "to", to,
	)
}

// cosignNoticeMail renders the cosign doorbell: the invitation's
// wire facts and the cosign path. The reason is the line the
// invitee and the founder both read; the cosigner reads it too,
// so it belongs on the envelope.
func cosignNoticeMail(
	guild string, inv *ledger.Invitation,
) (string, string) {
	subject := guild + ": invitation cosign pending - " +
		inv.Sponsor + " / " + inv.Invitee
	var b strings.Builder
	fmt.Fprintf(&b,
		"An invitation draft waits for a second signature.\n\n")
	fmt.Fprintf(&b, "  id         %d\n", inv.ID)
	fmt.Fprintf(&b, "  sponsor    %s\n", inv.Sponsor)
	fmt.Fprintf(&b, "  invitee    %s\n", inv.Invitee)
	fmt.Fprintf(&b, "  mailbox    %s\n", inv.Email)
	fmt.Fprintf(&b, "  reason     %s\n", inv.Reason)
	fmt.Fprintf(&b, "\nRead it:\n"+
		"  guild invite show %d\n"+
		"Sign it:\n"+
		"  guild invite cosign %d\n", inv.ID, inv.ID)
	fmt.Fprintf(&b,
		"\nThis mail is a doorbell, not a workflow — the draft "+
			"stands in the queue whether or not this mail arrives, "+
			"and guild invite pending lists the drafts awaiting a "+
			"signature.\n")
	return subject, b.String()
}
