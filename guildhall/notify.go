// The founder's doorbell (#121): one email per queued catalog
// proposal, so a waiting draft is heard and not just stored. The
// queue stays authoritative — the mail is advisory, best-effort,
// and its failure is a log line, never an error path: a missed
// doorbell costs a delayed blessing, not a lost one. The transport
// is the hall's mail (internal/mail, #117's invites ride it too);
// the three flags below are shared hall config, not this feature's
// alone (#122's absence doorbell, #126's verdict mail, and
// #517's cosign doorbell ride it; #127's invite delivery is
// live).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/protocol"
	"github.com/spf13/pflag"
)

// defaultRelay is the loopback relay founder mail sends through
// when --smtp-addr names none: the hall's host runs a local MTA in
// the deployed shape, so the hop is loopback to the guild's own
// mailer (deploy/README carries the story).
const defaultRelay = "127.0.0.1:25"

// notifyCfg is the founder-notice flags (#121). An empty inbox is
// the off shape: the feature sends nothing and logs nothing at
// boot beyond the usual line.
type notifyCfg struct {
	email string // the founder's inbox; empty = the doorbell is off
	from  string // the From: header; empty = the inbox itself
}

func (c *notifyCfg) validate() error {
	if c.from != "" && c.email == "" {
		return errors.New(
			"--notify-from is set but --notify-email is empty — founder " +
				"mail names no recipient; set --notify-email or drop " +
				"--notify-from",
		)
	}
	return nil
}

func (c *notifyCfg) senderOf(smtpAddr string) mail.Sender {
	if c.email == "" {
		return nil
	}
	from := c.from
	if from == "" {
		from = c.email
	}
	return &mail.SMTP{Addr: relayOf(smtpAddr), From: from}
}

func relayOf(smtpAddr string) string {
	if smtpAddr == "" {
		return defaultRelay
	}
	return smtpAddr
}

func addNotifyFlags(fs *pflag.FlagSet) *notifyCfg {
	c := &notifyCfg{}
	fs.StringVar(
		&c.email, "notify-email", "",
		"the founder's inbox (#121): every queued catalog proposal "+
			"emails it one notice, and the member verdict mail (#126) "+
			"rides the same switch (empty: hall mail is off — the "+
			"queue, the CLI, and the ledger stay the source of truth)",
	)
	fs.StringVar(
		&c.from, "notify-from", "",
		"the address the founder mail is sent from (default: the "+
			"--notify-email address itself)",
	)
	return c
}

// founderMail is the doorbell's wired shape: the transport, the
// recipient, the guild's name for the subject, and the log. Built
// once at boot; nil (no inbox configured) sends nothing.
type founderMail struct {
	sender mail.Sender
	to     string
	guild  string
	log    *slog.Logger
	// senders tracks the notice's send goroutines, so the
	// shutdown cancels and joins them instead of abandoning them
	// mid-retry (#453).
	senders *mailSenders
}

func founderMailOf(
	c notifyCfg,
	smtpAddr, guild string,
	log *slog.Logger,
	senders *mailSenders,
) *founderMail {
	s := c.senderOf(smtpAddr)
	if s == nil {
		return nil
	}
	return &founderMail{
		sender: s, to: c.email, guild: guild, log: log,
		senders: senders,
	}
}

func (m *founderMail) proposed(
	member, node string,
	p *protocol.ModelPropose,
) {
	if m == nil {
		return
	}
	subject, body := blessingMail(m.guild, member, node, p)
	// The send rides its own goroutine and outlives the request;
	// the senders' context bounds it, so the shutdown's cancel
	// wakes the backoff instead of the process exiting under it
	// (#453).
	m.senders.start("founder notice", func(ctx context.Context) {
		if err := mail.SendWithRetry(
			ctx, m.sender, m.to, subject, body, mail.RetryCfg{},
		); err != nil {
			m.log.Warn(
				"founder notice failed — the proposal stays queued, "+
					"intact, and approvable; the queue is the source of "+
					"truth",
				"to", m.to, "member", member, "model", p.Model,
				"err", err,
			)
			return
		}
		m.log.Info(
			"founder notice mailed",
			"to", m.to, "member", member, "model", p.Model,
		)
	})
}

// delisted mails the founder once when a member pulls their own
// entry out of the Book of Rates (#473). The catalog file is the
// founder's and it just changed under their name; the mail is a
// doorbell, not a workflow — a missed mail costs a delayed look,
// never the delist, which already stands.
func (m *founderMail) delisted(member, model string, version int) {
	if m == nil {
		return
	}
	subject, body := delistMail(m.guild, member, model, version)
	m.senders.start("founder notice", func(ctx context.Context) {
		if err := mail.SendWithRetry(
			ctx, m.sender, m.to, subject, body, mail.RetryCfg{},
		); err != nil {
			m.log.Warn(
				"founder notice failed — the delist stands, the Book of "+
					"Rates is the truth",
				"to", m.to, "member", member, "model", model,
				"err", err,
			)
			return
		}
		m.log.Info(
			"founder notice mailed",
			"to", m.to, "member", member, "model", model,
		)
	})
}

func delistMail(
	guild, member, model string, version int,
) (string, string) {
	subject := guild + ": a member delisted " + model
	var b strings.Builder
	fmt.Fprintf(&b,
		"A member pulled their own model out of the Book of Rates.\n\n")
	fmt.Fprintf(&b, "  member     %s\n", member)
	fmt.Fprintf(&b, "  model      %s\n", model)
	fmt.Fprintf(&b, "  version    %d\n", version)
	fmt.Fprintf(&b,
		"\nThe entry left the catalog at the member's hand; the nodes "+
			"serving it drop it from their advertisement within the watch's "+
			"poll interval.\n\nThis mail is a doorbell, not a workflow — the "+
			"catalog file is the truth, and a missed mail never loses the "+
			"delist.\n")
	return subject, b.String()
}

func blessingMail(
	guild, member, node string,
	p *protocol.ModelPropose,
) (string, string) {
	subject := guild + ": catalog blessing pending - " +
		member + " / " + p.Model
	var b strings.Builder
	fmt.Fprintf(&b,
		"A catalog proposal waits for your blessing.\n\n")
	fmt.Fprintf(&b, "  member     %s\n", member)
	fmt.Fprintf(&b, "  node       %s\n", node)
	fmt.Fprintf(&b, "  model      %s\n", p.Model)
	fmt.Fprintf(&b, "  container  %s\n", p.Container)
	fmt.Fprintf(&b, "  quant      %s\n", p.Quant)
	fmt.Fprintf(&b, "  context    %d\n", p.Context)
	fmt.Fprintf(&b, "  engine     %s\n", p.Engine)
	for i := range p.Files {
		f := &p.Files[i]
		if i == 0 {
			fmt.Fprintf(&b, "\n  files      %s\n", f.Name)
		} else {
			fmt.Fprintf(&b, "             %s\n", f.Name)
		}
		fmt.Fprintf(&b, "             sha256 %s\n", f.SHA256)
		fmt.Fprintf(&b, "             bytes  %d\n", f.Bytes)
	}
	if digest, ok := catalog.FilesDigest(p.Files); ok {
		fmt.Fprintf(&b, "\n  set digest %s\n", digest)
	}
	fmt.Fprintf(&b, "\nBless it:\n"+
		"  guild catalog approve %s %s\n"+
		"Refuse it (the reason is required):\n"+
		"  guild catalog deny %s %s --reason \"...\"\n",
		member, p.Model, member, p.Model)
	return subject, b.String()
}

func warnDoorbellWithoutQueue(
	fm *founderMail,
	pq *proposalQueue,
	cosignLive bool,
	log *slog.Logger,
) {
	if fm == nil || pq != nil {
		return
	}
	// The cosign doorbell (#517) rides the invitation surface,
	// not the proposal queue: a hall with the surface mounted
	// still mails its drafts, and the warning must not claim
	// otherwise.
	if cosignLive {
		log.Warn(
			"founder mail is on but no proposal queue is mounted — " +
				"blessing notices and verdict mail need --ledger and " +
				"--catalog; the cosign mail still sends over the " +
				"invitation surface",
		)
		return
	}
	log.Warn(
		"founder mail is on but no proposal queue is mounted — " +
			"blessing notices and verdict mail need --ledger and --catalog; " +
			"nothing will send",
	)
}

// notifyNote is the boot line for the hall-mail flags (#121). The
// claims split by what each rides: the blessing notices and the
// verdict mail ride the proposal queue, the cosign mail (#517)
// rides the invitation surface — a hall with one and not the
// other claims only what stands.
func notifyNote(
	c notifyCfg, smtpAddr string, queue, surface bool,
) string {
	if c.email == "" || (!queue && !surface) {
		return ""
	}
	if queue {
		memberMail := "verdict mail"
		if surface {
			memberMail = "verdict and cosign mail"
		}
		return "founder mail: blessing notices to " + c.email +
			", " + memberMail + " to members via " + relayOf(smtpAddr)
	}
	return "founder mail: cosign mail to members via " +
		relayOf(smtpAddr)
}
