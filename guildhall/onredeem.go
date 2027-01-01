// The on-redeem hook (#573): a configurable external command the
// hall execs after a successful invite redemption. The hook lets a
// deployment wire up side effects — inviting the new member to
// Zulip, seeding a welcome mail — without the hall carrying any
// service-specific knowledge or its secrets. The deployment owns
// the command and its keys; the hall owns the trigger and the
// outcome log.
//
// The grant commits first (GrantRedeemed's one transaction), then
// the hook runs. The run is best-effort: it rides the senders'
// goroutine (#453), so the reply never waits on it, and a failure
// never fails the redeem — the membership is already committed,
// and the log carries the outcome either way. Retries, if a
// deployment wants them, live in the command itself, not here: the
// hall runs the hook once per redeem.
//
// The command is exec'd directly, no shell. The identity travels
// as separate argv entries — --member NAME --email EMAIL --code
// CODE — so a name or address carrying shell metacharacters stays
// one argument and can never inject.

package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"

	// os/exec is imported aliased: the package's test files
	// declare a helper named exec, and a plain import of the
	// same name collides with it at test build time.
	osexec "os/exec"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// onRedeemHook is the resolved --on-redeem-cmd (#573): the command
// path, the log the outcome lands in, and the senders that root the
// run's goroutine so the shutdown joins it like the mail sends.
type onRedeemHook struct {
	cmd     string
	log     *slog.Logger
	senders *mailSenders
}

// onRedeemHookOf resolves the flag into a hook. An empty or blank
// value mounts nothing: the hall redeems with no external command,
// exactly as it did before the knob existed. Every method below is
// nil-safe, so a redeem path holds one call and never a check.
func onRedeemHookOf(
	cmd string, log *slog.Logger, senders *mailSenders,
) *onRedeemHook {
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	return &onRedeemHook{cmd: cmd, log: log, senders: senders}
}

// validateOnRedeemCmd proves the hook command at boot, the way the
// backup dir is proven before the ledger opens: a typo'd or
// non-executable path fails the boot loudly and names the flag,
// instead of surfacing at the first redeem months later. An empty
// value proves nothing — no hook is mounted.
func validateOnRedeemCmd(cmd string) error {
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	if _, err := osexec.LookPath(cmd); err != nil {
		return fmt.Errorf(
			"--on-redeem-cmd %q is not an executable command: %w",
			cmd, err,
		)
	}
	return nil
}

// redeem runs the hook for a granted invitation. The call site is
// past the grant's commit: the member row, the token, and the grant
// row are already durable, so nothing below can roll them back or
// change the reply. The run rides the senders' goroutine — the
// shutdown cancels it and joins it with a cap, as it does the mail
// sends — and the outcome logs one line either way.
func (h *onRedeemHook) redeem(inv *ledger.Invitation) {
	if h == nil {
		return
	}
	h.senders.start("on-redeem hook", func(ctx context.Context) {
		h.run(ctx, inv)
	})
}

// run execs the command with the member's identity as separate argv
// entries and logs the outcome. The stderr capture exists so the
// failure line can say what the command complained about; the
// command's stdout is left to flow where the daemon's stdout flows.
func (h *onRedeemHook) run(ctx context.Context, inv *ledger.Invitation) {
	cmd := osexec.CommandContext(ctx, h.cmd,
		"--member", inv.Invitee,
		"--email", inv.Email,
		"--code", inv.Code,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		h.log.Error(
			"on-redeem hook failed — the membership stands; the redeem "+
				"is committed and the hook is not retried",
			"cmd", h.cmd, "member", inv.Invitee, "invite", inv.ID,
			"err", err, "stderr", strings.TrimSpace(stderr.String()),
		)
		return
	}
	h.log.Info(
		"on-redeem hook ran",
		"cmd", h.cmd, "member", inv.Invitee, "invite", inv.ID,
	)
}
