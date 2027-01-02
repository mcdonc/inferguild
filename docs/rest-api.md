# The REST API

The hall serves plain HTTPS. Every member act is one route. The
`guild` command is the front door to all of them, so most members
never call these routes by hand.

This page is for the member who writes a script, and for the
operator who wants to see what the CLI sends.

## Rules

- The member token travels in the `Authorization` header alone.
  Never in a parameter.
- Every member route reads the member from the token. No route
  takes a member name.
- No member route renders HTML. The answer is JSON. The one
  exception is the board page (#437): the member token answers
  JSON, and the session cookie answers the HTML page.
- A bad or missing token is the same 401 everywhere.
- A route whose store is missing answers 503 and says which one.

## Public routes

| Route                         | What it does                                    |
| ----------------------------- | ----------------------------------------------- |
| `GET /invite/{code}`          | who vouched for whom, and until when            |
| `POST /invite/{code}/redeem`  | redeem an invite. The member token prints once. |
| `GET /signup/{code}`          | the signup page                                 |
| `POST /signup/{code}`         | join at the page                                |
| `GET /v1/models`              | the served Book of Rates                        |
| `POST /v1/chat/completions`   | the OpenAI-compatible relay                     |
| `GET /catalog`                | the accepted Book of Rates                      |
| `GET /sweeps`                 | the sweep log. The books are open.              |

The two OpenAI routes need an API key, not a member token. The
invite routes need the code itself. The box route is not on this
surface. The depth is the guild's shared number, but it is not for
the street either. It reads on the member routes below, under any
member's token.

A chat request may carry `X-Guild-Assurance-Min`. The value is
`declared` or `challenge-verified`, and any other value is a 400.
The header tightens the dispatch floor for that one request. The
hall's own floor applies when the header is absent, and the
header can never loosen it.

## Member routes

The member token authorizes every route here.

| Route                           | What it does                                         |
| ------------------------------- | ---------------------------------------------------- |
| `GET /account/tab`              | balance, floor, earnings, address, entries, standing |
| `POST /account/address`         | re-point the club's mail for you                     |
| `POST /tokens`                  | mint an API key. The plaintext is in the reply.      |
| `POST /tokens/revoke`           | revoke one of your keys by its plaintext             |
| `POST /nodes`                   | mint a node identity for a machine                   |
| `GET /nodes`                    | the machines holding identities on your account      |
| `POST /nodes/{id}/revoke`       | kill one of your node identities                     |
| `GET /members`                  | the guild's current members — names and who vouched  |
| `GET /box`                      | the common box's depth — the club's account (#582)   |
| `GET /fleet`                    | the nodes online and the models they serve           |
| `POST /catalog/delist`          | pull your own model out of the Book of Rates         |
| `GET /leaderboard`              | the guild's one board                                |
| `POST /login`                   | the board's browser login. Takes the member token.   |
| `POST /logout`                  | end the browser session the cookie carries           |
| `GET /invitations`              | the attestation chain                                |
| `GET /invitations/pending`      | the drafts waiting for a signature                   |
| `GET /invitations/{id}`         | one attestation                                      |
| `POST /invitations`             | draft an invite                                      |
| `POST /invitations/{id}/cosign` | sign one. The mint and the mail follow.              |

## Founder routes

The founder's member token authorizes these. Any other member gets
403.

| Route                                | What it does                                          |
| ------------------------------------ | ----------------------------------------------------- |
| `GET /catalog/proposals`             | every open model draft                        |
| `POST /catalog/proposals/approve`    | bless one                                     |
| `POST /catalog/proposals/deny`       | refuse one with a reason                      |
| `POST /members/{name}/tokens`        | mint an API key for another member            |
| `POST /members/{name}/tokens/revoke` | revoke one by name, with no plaintext         |
| `POST /members/{name}/elevate`       | record a late founding-cohort elevation, the reason verbatim |
| `POST /members/{name}/opt-out`       | exempt a member from the sweep, the reason verbatim   |
| `POST /members/{name}/opt-in`        | end the exemption, the reason verbatim               |
| `POST /members/{name}/draw-cap`      | set the per-cycle draw cap, the reason verbatim       |
| `POST /gift`                         | move groats between members; the hall's floor gates the giver |

The gift's giver must be a member. The box is not a giver: the store
refuses a system account, and the refusal answers 500. Two state
refusals answer 409: a second elevation, and an opt-in of a member
who is not opted out.

## The node route

A machine reads its own numbers with its node token. The scheme is
different:

```
Authorization: GuildNode <node-token>
X-Guild-Node: <node-id>
```

| Route                 | What it does                          |
| --------------------- | ------------------------------------- |
| `GET /account/status` | the bound member's ledger numbers     |

A member token never travels to a node. That is why this route is
separate from the tab.

## The board's browser half

`GET /leaderboard` answers two clients. The CLI sends its member
token and gets the JSON board. A browser gets HTML.

A browser with no session sees the login page. The form posts the
member token to `POST /login`. A good token mints a browser
session, and the reply sets the cookie that carries it. The cookie
is `HttpOnly`, `Secure`, and `SameSite=Strict`, and the window
rolls: each visit renews it, so it lasts thirty days from the last
visit, never from login alone. The member token never enters a
cookie and is never logged. A bad token gets the same 401 as
everywhere else.

The cookie reads the board page and nothing else. No member act
answers it. One member holds at most five live sessions. A sixth
login retires the session read longest ago, so a browser he no
longer has never locks a member out. `POST /logout` ends the
session it names, and the member disable kills a member's
sessions with the other credentials.

The login form must come from the hall's own origin: the host the
request hit, or the origin the link base names — a prefix-keeping
proxy that rewrites Host is the latter shape and works. The cookie
needs a secure origin: the hall's HTTPS address, or a loopback one
in Chrome and Firefox. Safari refuses Secure cookies on loopback,
and a plain-HTTP hall cannot serve the browser login at all — the
CLI needs no cookie and keeps working.

## Status codes

- **201** on a mint. The token or key is in this reply and nowhere
  else.
- **401** for a bad or missing token. The same sentence everywhere.
- **402** when the floor would be crossed. The body states the
  worst case.
- **403** for a founder route under a plain member token.
- **404** for an unknown or spent invite code, a node that is
  not yours, or an unknown member.
- **409** on the two governance refusals a pre-check can see: a
  second elevation, and an opt-in of a member who is not opted
  out.
- **410** for an expired invite code.
- **500** when the hall's own store breaks mid-request, on the
  read or the write leg. The body is a fixed sentence. The
  governance routes are the exception: the body carries the
  store's own words, naming the member or the number. The log
  carries the fault, and a code the hall could not read is not
  called spent.
- **503** when a route's store is missing. The body says which one.

## Next

- [The guild CLI](guild-cli.md)
- [Using the API](using-the-api.md)
- PROTOCOL.md in the repository holds the routes' full semantics.
