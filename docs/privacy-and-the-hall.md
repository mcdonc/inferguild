# Privacy and the hall

This page says who sees what. It does not promise more than the
software does.

## The one hole

The serving node sees your prompt and the full answer in plain
text. No cryptography fixes this on home hardware today. The club
is private, not anonymous.

## Who sees what

| Party            | Sees                                            |
| ---------------- | ----------------------------------------------- |
| Serving node     | your prompt and the answer, in plain text       |
| The hall         | your prompt and the answer while it relays      |
| Other members    | your name on the board and roster, and who vouched for you; not your prompts, address, or balance |
| Your ISP         | nothing (TLS)                                   |
| You              | the identity and tier of the node that served you |

The hall is run by a trusted member. The hall that sees metadata
only is a later phase.

## The daemon does not log

The daemon has no code path that writes prompt content anywhere.
A test runs a full job with unique markers in the prompt and the
completion. The markers must reach the client. They must appear in
no log line, on no stderr, and in no file under the daemon's state
directory. A file created and deleted between the test's two
snapshots escapes it. The no-log claim is a claim the code backs,
not a proof.

The daemon refuses core dumps for itself.

Your engine is your own process. Its logging flags are yours to
set.

## What the daemon cannot control

Swap can copy memory to disk. Hibernation writes all of memory to
disk. These are system settings. A member who wants them closed
encrypts swap and disables hibernation.

## Canaries

From time to time the club sends a unique fake secret through a
node. If the marker ever surfaces, the leak is found.

## You see who served you

Nodes see your prompts. You always see who served you. `guild tab`
shows the node on each entry.

## The house rule

The models you serve are not yours to listen to. What passes
through your node is another member's business.

## Moderation

A node's local classifier reads the prompt. It runs in the same
trust domain that already sees everything. It outputs one yes or
no. It is never logged.

## Next

- DESIGN.md in the repository holds the full privacy model and the
  lawfulness chapter.
