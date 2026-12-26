// The founder's doorbell (#121): one email per queued catalog
// proposal, so a waiting draft is heard and not just stored. The
// queue stays authoritative — the mail is advisory, best-effort,
// and its failure is a log line, never an error path: a missed
// doorbell costs a delayed blessing, not a lost one. The transport
// is the hall's mail (internal/mail, #117's invites ride it too);
// the three flags below are shared hall config, not this feature's
// alone (#122's absence doorbell and #126's verdict mail ride it;
// #127's invite delivery is live).
package main

import (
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

// validate refuses a From without an inbox — a header bound to no
// recipient is a typo, not a configuration, and the same rule the
// invite flags apply in the other direction.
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

// senderOf builds the doorbell's transport, nil when the inbox is
// unset. The relay is the hall's --smtp-addr when it names one, the
// loopback default when it does not; the From is the override flag
// when set, the inbox itself when not.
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

// relayOf resolves the doorbell's relay: the hall's --smtp-addr
// when it names one, the loopback default when it does not. The
// same resolution serves the sender and the boot block — one
// place, not three.
func relayOf(smtpAddr string) string {
	if smtpAddr == "" {
		return defaultRelay
	}
	return smtpAddr
}

// addNotifyFlags declares #121's flags on the daemon's flag set
// and returns the resolved values. The relay and its sender live
// with the invite flags (--smtp-addr, --smtp-from); the inbox here
// is what turns the doorbell on.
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
}

// founderMailOf builds the doorbell from the notify flags and the
// hall's relay, nil when the inbox is unset — the off shape that
// logs nothing at boot beyond the usual line.
func founderMailOf(
	c notifyCfg,
	smtpAddr, guild string,
	log *slog.Logger,
) *founderMail {
	s := c.senderOf(smtpAddr)
	if s == nil {
		return nil
	}
	return &founderMail{sender: s, to: c.email, guild: guild, log: log}
}

// proposed emails one queued draft. The send rides its own
// goroutine: the intake's goroutine must not wait out a slow
// relay, and one mail per proposal needs no ordering. A temporary
// refusal (the 4xx family, greylisting among them) retries inside a
// bounded budget on a fresh conversation (#323). A failure is one
// warning line — the draft is already queued, durable, and
// approvable without the mail.
func (m *founderMail) proposed(
	member, node string,
	p *protocol.ModelPropose,
) {
	if m == nil {
		return
	}
	subject, body := blessingMail(m.guild, member, node, p)
	go func() {
		if err := mail.SendWithRetry(
			m.sender, m.to, subject, body, mail.RetryCfg{},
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
	}()
}

// blessingMail renders one doorbell: who proposed what, the
// claimed serving facts, the measured set with its digests, and
// the one-line approve. Plain text, one mail per draft — no HTML,
// no digesting, no debounce (proposals are rare).
func blessingMail(
	guild, member, node string,
	p *protocol.ModelPropose,
) (string, string) {
	subject := guild + ": catalog blessing pending — " +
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
		"  guild catalog deny %s %s --reason \"...\"\n\n"+
		"The queue is authoritative: 'guild catalog proposals' "+
		"lists every open draft. This mail is a doorbell, not a "+
		"workflow — a missed mail delays a blessing, it never loses "+
		"one.\n",
		member, p.Model, member, p.Model)
	return subject, b.String()
}

// warnDoorbellWithoutQueue says the one line a configured doorbell
// with no queue behind it needs heard (#121, #126): both mails are
// wired to the proposal intake, and a hall with no ledger or no
// catalog mounts none — the inbox would hear nothing, silently.
func warnDoorbellWithoutQueue(
	fm *founderMail,
	pq *proposalQueue,
	log *slog.Logger,
) {
	if fm == nil || pq != nil {
		return
	}
	log.Warn(
		"founder mail is on but no proposal queue is mounted — " +
			"blessing notices and verdict mail need --ledger and --catalog; " +
			"nothing will send",
	)
}

// notifyNote is the boot block's founder-mail line (#121, #126):
// the inbox and the relay actually in force. Two silences: a
// disabled doorbell claims no line, and neither does a doorbell
// with no queue behind it — "listening" is a fact, not a hope. The
// queueless shape gets its own boot warning (runServer's), naming
// the flags the queue needs.
func notifyNote(c notifyCfg, smtpAddr string, mounted bool) string {
	if c.email == "" || !mounted {
		return ""
	}
	return "founder mail: blessing notices to " + c.email +
		", verdict mail to members via " + relayOf(smtpAddr)
}
