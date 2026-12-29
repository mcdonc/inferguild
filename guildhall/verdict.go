// The verdict mail (#126): the blessing outcome reaches the
// member, not just the founder's doorbell. The founder's approve
// or deny is the verdict; the hall mails the member the outcome at
// the address on file (the read #128 re-pointed, recorded at draft
// — #127). Accepted means the entry is signed and the member's
// node starts serving on its own. Denied means the founder's
// reason travels verbatim, with the three doors that follow. The
// mail is advisory, best-effort, and one per verdict: the queue,
// the ledger, and the signed catalog are the truth, and a missed
// mail costs a confused afternoon, never a lost verdict. The
// transport is the hall's founder-mail config (#121's flags) — no
// new flags; a hall with no inbox configured mails nothing.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/protocol"
)

// verdictMail is the member's verdict sender: the transport and
// From the founder-mail flags resolve, the ledger that holds the
// address on file, and the log. Built once at boot beside the
// doorbell; nil (no inbox configured) mails nothing.
type verdictMail struct {
	sender mail.Sender
	from   string
	guild  string
	led    *ledger.Store
	log    *slog.Logger
	// senders tracks the verdict's send goroutines, so the
	// shutdown cancels and joins them instead of abandoning them
	// mid-retry (#453).
	senders *mailSenders
}

func verdictMailOf(
	c notifyCfg,
	smtpAddr, guild string,
	led *ledger.Store,
	log *slog.Logger,
	senders *mailSenders,
) *verdictMail {
	s := c.senderOf(smtpAddr)
	if s == nil {
		return nil
	}
	from := c.from
	if from == "" {
		from = c.email
	}
	return &verdictMail{
		sender: s, from: from, guild: guild, led: led, log: log,
		senders: senders,
	}
}

func (m *verdictMail) approved(
	member, id, model, tier string,
	price protocol.Price,
) {
	if m == nil {
		return
	}
	subject, body := blessedMail(m.guild, member, id, model, tier, price)
	m.send(member, id, subject, body)
}

func (m *verdictMail) denied(member, model, reason string) {
	if m == nil {
		return
	}
	subject, body := denialMail(m.guild, member, model, reason)
	m.send(member, model, subject, body)
}

func (m *verdictMail) send(member, model, subject, body string) {
	// The send rides its own goroutine and outlives the request;
	// the senders' context bounds it, so the shutdown's cancel
	// wakes the backoff instead of the process exiting under it
	// (#453).
	m.senders.start("verdict mail", func(ctx context.Context) {
		to, ok, err := m.led.AddressOf(ctx, member)
		if err != nil {
			m.log.Warn(
				"verdict mail skipped; the address lookup failed — the "+
					"verdict stands, recorded in the ledger",
				"member", member, "model", model, "err", err,
			)
			return
		}
		if !ok {
			m.log.Info(
				"verdict mail skipped: no address on file — the verdict "+
					"stands, recorded in the ledger",
				"member", member, "model", model,
			)
			return
		}
		if err := mail.SendWithRetry(
			ctx, m.sender, to, subject, body, mail.RetryCfg{},
		); err != nil {
			m.log.Warn(
				"verdict mail failed — the verdict stands, recorded in "+
					"the ledger",
				"to", to, "member", member, "model", model, "err", err,
			)
			return
		}
		m.log.Info(
			"verdict mailed",
			"to", to, "member", member, "model", model,
		)
	})
}

func blessedMail(
	guild, member, id, model, tier string,
	price protocol.Price,
) (string, string) {
	subject := guild + ": blessed - " + id
	var b strings.Builder
	fmt.Fprintf(&b, "Your catalog proposal is blessed.\n\n")
	fmt.Fprintf(&b, "  member     %s\n", member)
	fmt.Fprintf(&b, "  model      %s\n", id)
	if id != model {
		fmt.Fprintf(&b,
			"             (blessed under this id; your draft was %s)\n",
			model)
	}
	fmt.Fprintf(&b, "  tier       %s\n", tier)
	fmt.Fprintf(&b, "  price      %d in / %d out groats per K-token\n",
		price.InPer1k, price.OutPer1k)
	b.WriteString(`
There is nothing for you to do. The approval signed the catalog;
your node receives the update, re-hashes its weights against the
signed entry, and starts serving on its own.

Where to look: guild status shows the model arrive with the next
catalog update, and the front door's Book of Rates carries the
entry.
`)
	return subject, b.String()
}

func denialMail(
	guild, member, model, reason string,
) (string, string) {
	subject := guild + ": not blessed - " + model
	var b strings.Builder
	fmt.Fprintf(&b, "Your catalog proposal was denied.\n\n")
	fmt.Fprintf(&b, "  member     %s\n", member)
	fmt.Fprintf(&b, "  model      %s\n\n", model)
	fmt.Fprintf(&b, "The founder's reason:\n\n  %s\n\n", reason)
	b.WriteString(`Three doors from here:

1. Serve a model the catalog already carries. No blessing is
   needed; your node advertises it on its own.
2. Fix what the reason names and re-propose. Once the corrected
   model is served, your daemon sends the proposal again, and the
   founder sees a fresh draft.
3. Let the denial stand. Your node and your account keep working;
   only this model stays out of the Book of Rates.

This mail is a notice, not a workflow. The ledger holds the
verdict, and guild status shows the honest state: until a model
is blessed, it is not in the offer.
`)
	return subject, b.String()
}
