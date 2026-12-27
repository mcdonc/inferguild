package mail

// Temporary refusals and the retry budget (#323): the SMTP error
// space distinguishes the temporary from the permanent. The 4xx
// family is "try again later", and greylisting is its canonical
// form: the first attempt from a new sender/IP/recipient combo
// earns a soft reject, and a legitimate MTA that retries minutes
// later is accepted. The 5xx family is permanent: an address
// rejection or a policy reject does not change on a second
// attempt.
//
// SendWithRetry walks that line. It retries a temporary refusal
// inside a bounded budget and gives up on a permanent refusal or
// an exhausted budget. Every retry restarts the whole conversation
// — dial, EHLO, STARTTLS, MAIL, RCPT, DATA — because the relay
// closed the session with its refusal, and a fresh attempt is
// judged fresh: greylist records expire.
//
// Transport failures (a dial refused, a stall, a half-written
// body) pass through unretried: they are not the relay's verdict
// on the mail, and the retry contract is the SMTP error space. A
// mail that cannot be delivered stays the caller's error to log
// loudly.

import (
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"time"
)

// The default retry budget (#323). The budget owns every wait
// between attempts: the loop stops at the budget, plus at most
// the one conversation already in flight when it runs out. The
// first wait is half a minute: short enough that a brief blip
// clears before the next knock. The doubling walks the waits out
// to the cap, so the tail of the budget covers greylist windows
// that run minutes — the five-minute window outlives a 30s/60s
// budget and not this one.
const (
	// DefaultRetryBudget is the whole retry window, from the first
	// attempt to the last wait.
	DefaultRetryBudget = 15 * time.Minute
	// DefaultRetryBackoff is the first wait after a temporary
	// refusal; each following wait doubles.
	DefaultRetryBackoff = 30 * time.Second
	// DefaultRetryMaxBackoff caps the doubling.
	DefaultRetryMaxBackoff = 4 * time.Minute
)

// RetryCfg bounds one mail's retry loop. The zero value takes
// every default; a test that wants the loop to run fast shrinks
// all three.
type RetryCfg struct {
	// Budget is the whole retry window, from the first attempt to
	// the last wait. Zero takes DefaultRetryBudget.
	Budget time.Duration
	// Backoff is the first wait after a temporary refusal; each
	// following wait doubles. Zero takes DefaultRetryBackoff.
	Backoff time.Duration
	// MaxBackoff caps the doubling. Zero takes
	// DefaultRetryMaxBackoff.
	MaxBackoff time.Duration
}

func (c RetryCfg) withDefaults() RetryCfg {
	if c.Budget <= 0 {
		c.Budget = DefaultRetryBudget
	}
	if c.Backoff <= 0 {
		c.Backoff = DefaultRetryBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = DefaultRetryMaxBackoff
	}
	return c
}

// SendWithRetry delivers one mail through s, retrying the
// temporary refusals inside cfg's budget and giving up on a
// permanent refusal or an exhausted budget. It blocks for the
// whole loop, so a caller that must answer at once runs it on its
// own goroutine — the draft and cosign handlers do exactly that
// (#323), and the minted code stays retrievable throughout.
//
// The ctx bounds the waits between attempts: a cancelled or
// deadline-passed ctx interrupts the backoff instead of parking the
// loop until the budget runs out. Each send attempt itself stays
// bounded by the sender's own conversation deadline, not by this
// ctx.
func SendWithRetry(
	ctx context.Context,
	s Sender, to, subject, body string, cfg RetryCfg,
) error {
	cfg = cfg.withDefaults()
	deadline := time.Now().Add(cfg.Budget)
	backoff := cfg.Backoff
	for attempt := 1; ; attempt++ {
		err := s.Send(to, subject, body)
		if err == nil {
			return nil
		}
		// The quit-phase marker is terminal whatever reply code it
		// carries: the mail is already in the relay's queue, and a
		// retry would deliver it twice. A 4xx at the closing dot
		// stays retryable: the relay that answers it did not queue
		// the mail (RFC 5321), so the retry delivers it once.
		if errors.Is(err, errQuitDelivered) || !temporary(err) {
			return err
		}
		wait := backoff
		if wait > cfg.MaxBackoff {
			wait = cfg.MaxBackoff
		}
		if backoff < cfg.MaxBackoff {
			backoff *= 2
			// The doubling cannot wrap into a negative wait that
			// would hammer the relay: a config near the int64
			// ceiling clamps to the cap instead.
			if backoff <= 0 || backoff > cfg.MaxBackoff {
				backoff = cfg.MaxBackoff
			}
		}
		if !time.Now().Add(wait).Before(deadline) {
			return fmt.Errorf(
				"mail: retry budget %s ran out after %d attempts: %w",
				cfg.Budget, attempt, err,
			)
		}
		// The wait rides a timer the ctx can cut short: a shutdown
		// that cancels the ctx interrupts the backoff instead of
		// parking the goroutine until the budget runs out.
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf(
				"mail: retry interrupted after %d attempts: %w",
				attempt, ctx.Err(),
			)
		case <-timer.C:
		}
	}
}

func temporary(err error) bool {
	var te *textproto.Error
	if errors.As(err, &te) {
		return te.Code >= 400 && te.Code < 500
	}
	return false
}
