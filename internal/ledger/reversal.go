package ledger

// The manual reversal (#339): the founder's undo for a flagged job
// reviewed and judged illegitimate. #336 stopped the plausibility
// check from voiding credit — a too-fast job pays the operator and
// raises a member event instead. The reversal is what comes after:
// the founder reads the review queue, decides the job was not
// honestly served, and unwinds it by hand.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// reversalJobSuffix marks a reversal's job column. The journal keeps
// one entry per job, and a reversal is a second entry beside the
// spend it unwinds, so it carries the original's id with this
// suffix. The link is explicit, and the per-job index refuses a
// second reversal of the same job: the once-gate is the database's,
// not a convention.
const reversalJobSuffix = ":rev"

// Reverse appends the compensating entry that unwinds a flagged
// job's credit. The original entry debited the requester and
// credited the operator; the reversal mirrors it — debit the
// operator, credit the requester — so both balances return to where
// they stood before the job and the total is unchanged. It is a
// refund, not a burn: no groats leave circulation, and the operator
// is not driven below zero by a loss they never kept.
//
// Two kinds of original are refused. A voided entry's credit leg
// counted nowhere (#36's pre-#336 burn), so a mirror would move the
// burn onto the operator: there is nothing to refund. A non-spend
// entry is not metered work — the gift, draw, sweep, and reversal
// entries are not what the review queue lists, and the verb is not
// for unwinding them.
//
// job names the original entry. The reversal carries job with a
// ":rev" suffix, so reversing the same job twice is refused by the
// journal's per-job index. A reversal also leaves the operator a
// member event — the close of the conversation the plausibility
// flag (#336) opened.
func (s *Store) Reverse(ctx context.Context, job string) (int64, error) {
	if job == "" {
		return 0, fmt.Errorf(
			"ledger: a reversal needs a job, not an empty string",
		)
	}
	var id int64
	err := s.WithTx(ctx, func(q *queries.Queries) error {
		orig, err := q.GetEntryByJob(ctx, job)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf(
				"ledger: reversal: job %q has no journal entry to reverse",
				job,
			)
		}
		if err != nil {
			return fmt.Errorf(
				"ledger: reversal: reading job %s: %w", job, err,
			)
		}
		if orig.Voided != 0 {
			return fmt.Errorf(
				"ledger: reversal: job %s is voided; its credit leg never "+
					"paid the operator, there is nothing to refund",
				job,
			)
		}
		if orig.Kind != "spend" {
			return fmt.Errorf(
				"ledger: reversal: job %s is a %q entry, not a spend; "+
					"only metered spend is reversible",
				job, orig.Kind,
			)
		}
		revJob := job + reversalJobSuffix
		if _, err := q.GetEntryByJob(ctx, revJob); err == nil {
			return fmt.Errorf(
				"ledger: reversal: job %s is already reversed", job,
			)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf(
				"ledger: reversal: checking job %s: %w", job, err,
			)
		}
		now := formatTS(time.Now())
		id, err = q.AppendEntry(ctx, queries.AppendEntryParams{
			Ts:     now,
			Debit:  orig.Credit,
			Credit: orig.Debit,
			Groats: orig.Groats,
			Kind:   "reversal",
			Job:    revJob,
			Node:   orig.Node,
			Model:  orig.Model,
		})
		if err != nil {
			// Two processes over one ledger can pass the once-gate
			// together, and the per-job index then refuses the second
			// insert. The transaction rolls back — the money never
			// moved — so the loser reports the same refusal the
			// sequential path gives, not the raw constraint.
			if isUniqueViolation(err) {
				return fmt.Errorf(
					"ledger: reversal: job %s is already reversed", job,
				)
			}
			return fmt.Errorf("ledger: reversal: appending: %w", err)
		}
		_, err = q.InsertMemberEvent(ctx, queries.InsertMemberEventParams{
			Ts:     now,
			Member: orig.Credit,
			Kind:   EventReversal,
			Detail: fmt.Sprintf(
				"the founder reversed job %s: %d groats went back to %s",
				job, orig.Groats, orig.Debit,
			),
		})
		return err
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// isUniqueViolation reports whether err is the driver's unique-
// constraint refusal. The check is the error's identity, not its
// sentence: the driver exports *sqlite.Error with the result code,
// and SQLITE_CONSTRAINT_UNIQUE is the code every unique-index and
// unique-constraint violation carries. Matching the message text
// instead would break on a driver wording change. The code does
// not name the index: journal's only unique index is journal_job,
// so a 2067 in the reversal path can only be the once-gate.
func isUniqueViolation(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) &&
		sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}
