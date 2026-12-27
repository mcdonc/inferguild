// Package credstore is the ledger-backed credential store
// (#232): member tokens, API keys, and node tokens live in the
// ledger's tables, and the hall reads and writes credentials only
// through here. The operator's 0600 files demote to deploy-time
// artifacts: a boot may seed the tables from them through the
// Import helpers, but once seeded the live store is the database,
// and every act that touches a credential and a member row at once
// runs as one transaction.
//
// The member token and the API key ride their files' own storage
// form — SHA-256 hex, hashes only, never the secret. The node
// token joins them (#244): the table holds the token's SHA-256
// fingerprint, and the hub's compare hashes the presented token
// against it. A read of the ledger yields no usable node
// credential; the phase-0 tokens file's plaintext is fingerprinted
// at import time, and boot migrates any row an older binary left
// plaintext.
package credstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/ledger/queries"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/session"
)

// tsLayout is the ledger's fixed-width UTC stamp (ledger's
// formatTS shape), so issued rows order lexicographically like
// time.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

func now() string { return time.Now().UTC().Format(tsLayout) }

// stamp is a session row's expiry in the ledger's fixed-width UTC
// shape, so the TEXT column compares and orders like time.
func stamp(t time.Time) string { return t.UTC().Format(tsLayout) }

// parseStamp reads one back. A row that stopped parsing is
// expired — fail closed, the way a token file that stopped
// parsing authenticates nobody.
func parseStamp(s string) (time.Time, error) {
	return time.Parse(tsLayout, s)
}

func refusesSystem(
	ctx context.Context, q *queries.Queries, member string,
) (bool, error) {
	r, err := q.GetMember(ctx, member)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return r.System != 0, nil
}

// MemberTokens is the ledger-backed member-token store: the
// membertoken.Store surface over the ledger's member_tokens table.
type MemberTokens struct{ led *ledger.Store }

// NewMemberTokens builds the store over an open ledger.
func NewMemberTokens(led *ledger.Store) *MemberTokens {
	return &MemberTokens{led: led}
}

// Issue mints a member token and records its hash: the plaintext
// is returned once, nothing in the store can reproduce it. The
// club's account holds no token (#264): it authenticates nowhere.
func (s *MemberTokens) Issue(
	ctx context.Context, member string,
) (string, error) {
	tok, h, err := membertoken.Mint(member)
	if err != nil {
		return "", err
	}
	err = s.led.WithTx(ctx, func(q *queries.Queries) error {
		refuse, err := refusesSystem(ctx, q, member)
		if err != nil {
			return err
		}
		if refuse {
			return errors.New("credstore: the club's account holds no member " +
				"token — it authenticates nowhere")
		}
		return q.InsertMemberToken(ctx,
			queries.InsertMemberTokenParams{
				TokenHash: h, Member: member, Issued: now(),
			})
	})
	if err != nil {
		return "", fmt.Errorf("credstore: issue member token: %w", err)
	}
	return tok, nil
}

// Lookup names the member a presented token mints to. A store
// error authenticates nobody — the file store's fail-closed rule.
func (s *MemberTokens) Lookup(
	ctx context.Context, presented string,
) (string, bool) {
	if presented == "" {
		return "", false
	}
	member, err := queries.New(s.led.DB()).MemberTokenByHash(
		ctx, membertoken.Fingerprint(presented))
	if err != nil || member == "" {
		// A memberless row is not a member: the file store's
		// fail-closed rule, kept here for a row a hand edit or a
		// bad seed could write.
		return "", false
	}
	return member, true
}

// Revoke removes a presented token; an unknown token is an error,
// the operator's typo should not succeed silently.
func (s *MemberTokens) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("credstore: revoke needs a key, not empty")
	}
	n, err := queries.New(s.led.DB()).DeleteMemberToken(
		ctx, membertoken.Fingerprint(presented))
	if err != nil {
		return fmt.Errorf("credstore: revoke member token: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("credstore: no such key to revoke")
	}
	return nil
}

// RevokeMember removes every token of a member; zero is a normal
// answer, not an error.
func (s *MemberTokens) RevokeMember(
	ctx context.Context, member string,
) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("credstore: revoke needs a member, not empty")
	}
	n, err := queries.New(s.led.DB()).DeleteMemberTokensByMember(
		ctx, member)
	if err != nil {
		return 0, fmt.Errorf("credstore: sweep member tokens: %w", err)
	}
	return int(n), nil
}

// APIKeys is the ledger-backed API-key store: the apikey.Store
// surface over the ledger's api_keys table.
type APIKeys struct{ led *ledger.Store }

// NewAPIKeys builds the store over an open ledger.
func NewAPIKeys(led *ledger.Store) *APIKeys { return &APIKeys{led: led} }

// Issue mints an API key for a member and label, and records its
// hash: the plaintext is returned once. The club's account holds no
// key (#264): it spends nowhere.
func (s *APIKeys) Issue(
	ctx context.Context, member, label string,
) (string, error) {
	tok, h, err := apikey.Mint(member, label)
	if err != nil {
		return "", err
	}
	err = s.led.WithTx(ctx, func(q *queries.Queries) error {
		refuse, err := refusesSystem(ctx, q, member)
		if err != nil {
			return err
		}
		if refuse {
			return errors.New("credstore: the club's account holds no api " +
				"key — it spends nowhere")
		}
		return q.InsertApiKey(ctx,
			queries.InsertApiKeyParams{
				TokenHash: h, Member: member, Label: label, Issued: now(),
			})
	})
	if err != nil {
		return "", fmt.Errorf("credstore: issue api key: %w", err)
	}
	return tok, nil
}

// Lookup names the member and label a presented key mints to. An
// unknown key answers ok=false with no error; a store fault
// answers err — the two the ownership check keeps apart (#412).
func (s *APIKeys) Lookup(
	ctx context.Context, presented string,
) (member, label string, ok bool, err error) {
	if presented == "" {
		return "", "", false, nil
	}
	row, err := queries.New(s.led.DB()).ApiKeyByHash(
		ctx, apikey.Fingerprint(presented))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", false, nil
		}
		return "", "", false,
			fmt.Errorf("credstore: lookup api key: %w", err)
	}
	if row.Member == "" {
		// A memberless row authenticates nobody — the file
		// store's rule (Lookup fails closed, apikey.go's own).
		return "", "", false, nil
	}
	return row.Member, row.Label, true, nil
}

// Revoke removes a presented key; an unknown key answers
// apikey.ErrNoneToRevoke (the typed sentinel every implementation
// of the store's surface answers, so a raced revoke and a store
// fault stay distinguishable at the route).
func (s *APIKeys) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("credstore: revoke needs a key, not empty")
	}
	n, err := queries.New(s.led.DB()).DeleteApiKey(
		ctx, apikey.Fingerprint(presented))
	if err != nil {
		return fmt.Errorf("credstore: revoke api key: %w", err)
	}
	if n == 0 {
		return apikey.ErrNoneToRevoke
	}
	return nil
}

// RevokeLabeled removes one member's key under one label.
func (s *APIKeys) RevokeLabeled(
	ctx context.Context, member, label string,
) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("credstore: revoke needs a member, not empty")
	}
	if label == "" {
		return 0, fmt.Errorf("credstore: revoke needs a label, not empty")
	}
	n, err := queries.New(s.led.DB()).DeleteApiKeyByLabel(
		ctx,
		queries.DeleteApiKeyByLabelParams{Member: member, Label: label})
	if err != nil {
		return 0, fmt.Errorf("credstore: revoke labeled: %w", err)
	}
	if n == 0 {
		// The pair is unknown, not a store failure — the file
		// store's sentinel, kept so the route's 404 stands.
		return 0, apikey.ErrNoneLabeled
	}
	return int(n), nil
}

// RevokeMember removes every key of a member.
func (s *APIKeys) RevokeMember(
	ctx context.Context, member string,
) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("credstore: revoke needs a member, not empty")
	}
	n, err := queries.New(s.led.DB()).DeleteApiKeysByMember(
		ctx, member)
	if err != nil {
		return 0, fmt.Errorf("credstore: sweep api keys: %w", err)
	}
	return int(n), nil
}

// Sessions is the ledger-backed session store (#437): the
// session.Store surface over the ledger's sessions table. The
// board's login mints through it; the row holds the session ID's
// SHA-256 hash, never the ID. The mint and the single-session
// revoke land their member-event rows in the same transaction as
// the row they touch — the tier's row discipline.
type Sessions struct{ led *ledger.Store }

// NewSessions builds the store over an open ledger.
func NewSessions(led *ledger.Store) *Sessions {
	return &Sessions{led: led}
}

// Mint mints a session for member and records its hash. The ID is
// returned once — nothing in the store can reproduce it. The
// mint's member-event row rides the insert's transaction.
func (s *Sessions) Mint(
	ctx context.Context, member string,
) (string, error) {
	id, h, err := session.Mint(member)
	if err != nil {
		return "", err
	}
	err = s.led.WithTx(ctx, func(q *queries.Queries) error {
		if err := q.InsertSession(ctx, queries.InsertSessionParams{
			IDHash: h, Member: member, Issued: now(),
			Expires: stamp(time.Now().UTC().Add(session.TTL)),
		}); err != nil {
			return err
		}
		_, err := q.InsertMemberEvent(ctx, queries.InsertMemberEventParams{
			Ts: now(), Member: member,
			Kind: ledger.EventSessionMint, Detail: h,
		})
		return err
	})
	if err != nil {
		return "", fmt.Errorf("credstore: mint session: %w", err)
	}
	return id, nil
}

// Lookup names the member a presented session ID reads for. A
// store error authenticates nobody — the member-token store's
// fail-closed rule. A hit slides the expiry forward (the rolling
// window), and an expired row dies here, the lazy sweep.
func (s *Sessions) Lookup(
	ctx context.Context, presented string,
) (string, bool) {
	if presented == "" {
		return "", false
	}
	q := queries.New(s.led.DB())
	h := session.Fingerprint(presented)
	row, err := q.SessionByHash(ctx, h)
	if err != nil || row.Member == "" {
		return "", false
	}
	expires, err := parseStamp(row.Expires)
	if err != nil || !expires.After(time.Now().UTC()) {
		_, _ = q.DeleteSession(ctx, h)
		return "", false
	}
	_ = q.TouchSession(ctx, queries.TouchSessionParams{
		Expires: stamp(time.Now().UTC().Add(session.TTL)), IDHash: h,
	})
	return row.Member, true
}

// errNoSession is Revoke's answer for an ID the store never held
// or already dropped: the member-token store's rule — a revoke
// that names nothing is an error, not a silent success. It is
// session.ErrUnknown wrapped, so a logout can tell "already gone"
// from a broken store across the interface.
var errNoSession = session.ErrUnknown

// Revoke removes one presented session; an unknown session is an
// error. The revoke's member-event row rides the delete's
// transaction, so the sessions row and its record end together.
func (s *Sessions) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("credstore: revoke needs an ID, not empty")
	}
	h := session.Fingerprint(presented)
	err := s.led.WithTx(ctx, func(q *queries.Queries) error {
		row, err := q.SessionByHash(ctx, h)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errNoSession
			}
			return err
		}
		n, err := q.DeleteSession(ctx, h)
		if err != nil || n == 0 {
			return errNoSession
		}
		_, err = q.InsertMemberEvent(ctx, queries.InsertMemberEventParams{
			Ts: now(), Member: row.Member,
			Kind: ledger.EventSessionRevoke, Detail: h,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("credstore: revoke session: %w", err)
	}
	return nil
}

// RevokeMember removes every session of a member and returns the
// count; zero is a normal answer, not an error. No events: the
// disable sweep is itself the record, the member-token store's
// own rule.
func (s *Sessions) RevokeMember(
	ctx context.Context, member string,
) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("credstore: revoke needs a member, not empty")
	}
	n, err := queries.New(s.led.DB()).DeleteSessionsByMember(ctx, member)
	if err != nil {
		return 0, fmt.Errorf("credstore: revoke member sessions: %w", err)
	}
	return int(n), nil
}

// NodeTokens is the ledger-backed node store: the identity.Store
// surface over the ledger's node_tokens table.
type NodeTokens struct{ led *ledger.Store }

// NewNodeTokens builds the store over an open ledger.
func NewNodeTokens(led *ledger.Store) *NodeTokens {
	return &NodeTokens{led: led}
}

// Lookup returns a node's stored value and member; an unknown or
// empty token authenticates nobody. The stored value is the
// token's fingerprint (#244) — callers compare it with
// identity.Matches, never read it back as a secret. An unknown
// node answers ok=false with no error; a store fault answers err —
// the two the ownership check keeps apart (#412).
func (s *NodeTokens) Lookup(
	ctx context.Context, nodeID string,
) (token, member string, ok bool, err error) {
	if nodeID == "" {
		return "", "", false, nil
	}
	row, err := queries.New(s.led.DB()).NodeTokenByNode(
		ctx, nodeID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", false, nil
		}
		return "", "", false,
			fmt.Errorf("credstore: lookup node token: %w", err)
	}
	if row.Token == "" {
		return "", "", false, nil
	}
	return row.Token, row.Member, true, nil
}

// Mint records a node's credential as its fingerprint (#244): the
// plaintext is never stored. A re-mint replaces the token and keeps
// the member binding.
func (s *NodeTokens) Mint(ctx context.Context, nodeID, token string) error {
	if nodeID == "" || token == "" {
		return fmt.Errorf(
			"credstore: mint needs a node id and a token, not empty")
	}
	return s.led.WithTx(ctx, func(q *queries.Queries) error {
		return q.UpsertNodeToken(ctx,
			queries.UpsertNodeTokenParams{
				NodeID: nodeID, Token: identity.Fingerprint(token),
				Issued: now(),
			})
	})
}

// Bind records which member a node belongs to; an unknown node is
// an error, symmetric with Revoke. The club's account binds no node
// (#264): it serves nowhere.
func (s *NodeTokens) Bind(ctx context.Context, nodeID, member string) error {
	if nodeID == "" {
		return fmt.Errorf("credstore: bind needs a node id, not empty")
	}
	refuse, err := refusesSystem(ctx, queries.New(s.led.DB()), member)
	if err != nil {
		return fmt.Errorf("credstore: bind node: %w", err)
	}
	if refuse {
		return errors.New("credstore: the club's account binds no node " +
			"— it serves nowhere")
	}
	n, err := queries.New(s.led.DB()).BindNodeToken(
		ctx,
		queries.BindNodeTokenParams{Member: member, NodeID: nodeID})
	if err != nil {
		return fmt.Errorf("credstore: bind node: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("credstore: no node %q to bind", nodeID)
	}
	return nil
}

// MaxNodeTokensPerMember caps one member's live node identities:
// five machines is a fleet, and every mint is a live credential
// until removed — an unbounded generator of rows is an
// unbounded generator of secrets. The way back down is a member-side
// revoke (#245: `guild nodes revoke`, POST /nodes/{id}/revoke) or
// the founder's member disable; attach adopts standing identities
// instead of re-minting, and a --mint re-mint carries the identity
// it replaces, so ordinary runs never burn the cap.
const MaxNodeTokensPerMember = 5

// ErrNodeQuota is MintBound's answer at the cap.
var ErrNodeQuota = fmt.Errorf(
	"credstore: node quota reached — five identities are live; " +
		"disable or revoke one first")

// MintBound records a minted node identity bound to a member in
// one transaction (#242): the member API's POST /nodes. The caller
// mints (hub.NewNodeCredentials); this method makes the count
// check, the insert, and the binding one write, so a mint can
// never land unbound or over quota. The row holds the token's
// fingerprint, never its plaintext (#244).
//
// replaces names the identity the mint supersedes (#245): when it
// is the caller's own live row, the same transaction revokes it
// first, so a re-attach leaves one live row, not two, and a mint
// at the cap still fits the revoked slot's place. A replaces that
// names nothing, or names another member's node, deletes nothing —
// the owner-scoped delete is the whole check.
func (s *NodeTokens) MintBound(
	ctx context.Context, nodeID, token, member, replaces string,
) error {
	if nodeID == "" || token == "" || member == "" {
		return fmt.Errorf(
			"credstore: mint-bound needs a node id, a token, and a member")
	}
	err := s.led.WithTx(ctx, func(q *queries.Queries) error {
		refuse, err := refusesSystem(ctx, q, member)
		if err != nil {
			return err
		}
		if refuse {
			return errors.New("credstore: the club's account binds no node " +
				"— it serves nowhere")
		}
		if replaces != "" {
			if _, err := q.DeleteNodeTokenOwnedBy(
				ctx,
				queries.DeleteNodeTokenOwnedByParams{
					NodeID: replaces, Member: member,
				}); err != nil {
				return err
			}
		}
		n, err := q.CountNodeTokensByMember(
			ctx, member)
		if err != nil {
			return err
		}
		if n >= MaxNodeTokensPerMember {
			return ErrNodeQuota
		}
		if err := q.UpsertNodeToken(ctx,
			queries.UpsertNodeTokenParams{
				NodeID: nodeID, Token: identity.Fingerprint(token),
				Issued: now(),
			}); err != nil {
			return err
		}
		_, err = q.BindNodeToken(ctx,
			queries.BindNodeTokenParams{Member: member, NodeID: nodeID})
		return err
	})
	if err != nil {
		return fmt.Errorf("credstore: mint node for %s: %w", member, err)
	}
	return nil
}

// NodeInfo is one of a member's live node identities as the
// member-side read carries it (#245): the node id, the row's
// issued stamp, and the last time the hall observed the node —
// empty when the registry has not seen it. No credential material.
type NodeInfo struct {
	NodeID   string
	Issued   string
	LastSeen string
}

// ListForMember returns the member's live node identities (#245):
// node id and issued stamp, in issued order, each carrying the
// last-seen the absence registry holds when it knows one. The read
// is the member's own account view — the listing `guild nodes`
// draws — and carries no token, fingerprint, or plaintext.
func (s *NodeTokens) ListForMember(
	ctx context.Context, member string,
) ([]NodeInfo, error) {
	if member == "" {
		return nil, fmt.Errorf("credstore: list needs a member, not empty")
	}
	q := queries.New(s.led.DB())
	rows, err := q.NodeTokensByMember(ctx, member)
	if err != nil {
		return nil, fmt.Errorf("credstore: list member nodes: %w", err)
	}
	seen, err := q.LastSeenForNodes(ctx, member)
	if err != nil {
		return nil, fmt.Errorf("credstore: list member nodes: %w", err)
	}
	byNode := make(map[string]string, len(seen))
	for _, r := range seen {
		// MAX() over a TEXT column comes back untyped; the
		// column's shape is the ledger's fixed-width UTC stamp.
		if stamp, ok := r.LastSeen.(string); ok {
			byNode[r.Node] = stamp
		}
	}
	out := make([]NodeInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, NodeInfo{
			NodeID: r.NodeID, Issued: r.Issued, LastSeen: byNode[r.NodeID],
		})
	}
	return out, nil
}

// RevokeOwned removes one of the member's own nodes (#245): the
// delete is scoped to the owner, so a node bound to another member
// (or unknown) deletes nothing and reports false — the route's
// 404-oracle answer, decided by the write alone. The node's next
// hello auth-fails, the daemon discards the identity, and
// `guild attach` mints a fresh one.
func (s *NodeTokens) RevokeOwned(
	ctx context.Context, nodeID, member string,
) (bool, error) {
	if nodeID == "" || member == "" {
		return false, fmt.Errorf(
			"credstore: owned revoke needs a node id and a member")
	}
	n, err := queries.New(s.led.DB()).DeleteNodeTokenOwnedBy(
		ctx,
		queries.DeleteNodeTokenOwnedByParams{
			NodeID: nodeID, Member: member,
		})
	if err != nil {
		return false, fmt.Errorf("credstore: revoke owned node: %w", err)
	}
	return n > 0, nil
}

// Revoke removes a node's credential; an unknown node is an error.
func (s *NodeTokens) Revoke(ctx context.Context, nodeID string) error {
	n, err := queries.New(s.led.DB()).DeleteNodeToken(
		ctx, nodeID)
	if err != nil {
		return fmt.Errorf("credstore: revoke node: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("credstore: no node %q to revoke", nodeID)
	}
	return nil
}

// RevokeMember removes every node bound to a member.
func (s *NodeTokens) RevokeMember(
	ctx context.Context, member string,
) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("identity: revoke needs a member, not an empty string")
	}
	n, err := queries.New(s.led.DB()).DeleteNodeTokensByMember(
		ctx, member)
	if err != nil {
		return 0, fmt.Errorf("credstore: sweep nodes: %w", err)
	}
	return int(n), nil
}

// List returns every stored node with its binding, sorted by node
// id; tokens never appear.
func (s *NodeTokens) List(ctx context.Context) ([]identity.Binding, error) {
	rows, err := queries.New(s.led.DB()).ListNodeTokens(
		ctx)
	if err != nil {
		return nil, fmt.Errorf("credstore: list nodes: %w", err)
	}
	out := make([]identity.Binding, 0, len(rows))
	for _, r := range rows {
		out = append(out, identity.Binding{
			NodeID: r.NodeID, Member: r.Member,
		})
	}
	return out, nil
}

// CountMemberlessNodes counts the flat-shape node rows: a phase-0
// flat node names no member, so a sweep cannot reach it.
func CountMemberlessNodes(
	ctx context.Context, led *ledger.Store,
) (int, error) {
	n, err := queries.New(led.DB()).CountNodeTokensNoMember(
		ctx)
	if err != nil {
		return 0, fmt.Errorf("credstore: count flat nodes: %w", err)
	}
	return int(n), nil
}

// The file shapes below are the stores' own JSON: the import
// helpers read them once, at boot, and seed the tables.

type memberTokenRow struct {
	Member string `json:"member"`
	Issued string `json:"issued"`
}

type apiKeyRow struct {
	Member string `json:"member"`
	Label  string `json:"label"`
	Issued string `json:"issued"`
}

type nodeTokenRow struct {
	Token  string `json:"token"`
	Member string `json:"member"`
}

// ImportMemberTokensFile seeds the ledger from a member-tokens
// file (#232). The seed lands once: the importer writes its
// credstore_seeds marker in the same transaction as the rows, so
// a revoked credential cannot come back with the next boot just
// because the operator left the seed configured (a failed import
// rolls the marker back and the next boot retries). A row with no
// member is refused at the door: it would authenticate nobody and
// a Lookup must not answer for it. A row keyed by the empty
// string is refused with it — the keys file's own load rule,
// kept here.
func ImportMemberTokensFile(
	ctx context.Context, led *ledger.Store, path string,
) (int, error) {
	return importOnce(ctx, led, "member_tokens", path,
		func(q *queries.Queries) (int, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return 0, fmt.Errorf("credstore: read %s: %w", path, err)
			}
			var rows map[string]memberTokenRow
			if err := json.Unmarshal(b, &rows); err != nil {
				return 0, fmt.Errorf("credstore: parse %s: %w", path, err)
			}
			n := 0
			for h, row := range rows {
				if h == "" {
					return 0, fmt.Errorf(
						"a row is keyed by the empty hash — no presented " +
							"token hashes to it")
				}
				if row.Member == "" {
					return 0, fmt.Errorf("row %s: empty member", h)
				}
				refuse, err := refusesSystem(ctx, q, row.Member)
				if err != nil {
					return 0, err
				}
				if refuse {
					return 0, fmt.Errorf(
						"row %s names the club's account — it holds no "+
							"member token",
						h,
					)
				}
				issued := row.Issued
				if issued == "" {
					issued = now()
				}
				if err := q.InsertMemberToken(ctx,
					queries.InsertMemberTokenParams{
						TokenHash: h, Member: row.Member, Issued: issued,
					}); err != nil {
					return 0, err
				}
				n++
			}
			return n, nil
		})
}

// importOnce is the seed-once gate every importer rides: the
// marker held means the store was seeded and the file never reads
// again; the marker, the rows, and nothing else ride one
// transaction, so a crash or a refused row seeds nothing and the
// next boot retries the seed.
func importOnce(
	ctx context.Context,
	led *ledger.Store, store, path string,
	seed func(q *queries.Queries) (int, error),
) (int, error) {
	if path == "" {
		return 0, nil
	}
	q := queries.New(led.DB())
	if held, err := q.SeedMarkerHeld(ctx, store); err != nil {
		return 0, fmt.Errorf("credstore: import %s: %w", path, err)
	} else if held > 0 {
		return 0, nil
	}
	n := 0
	err := led.WithTx(ctx, func(tx *queries.Queries) error {
		rows, err := seed(tx)
		if err != nil {
			return err
		}
		n = rows
		return tx.MarkSeeded(ctx,
			queries.MarkSeededParams{Store: store, Seeded: now()})
	})
	if err != nil {
		return 0, fmt.Errorf("credstore: import %s: %w", path, err)
	}
	return n, nil
}

// ImportAPIKeysFile seeds the ledger from an api-keys file, with
// the seed-once and no-memberless-row rules of the member-token
// importer, and the label discipline the file store enforces at
// load: a label the file store's own load would refuse must not
// slip through the seed into metering rows and log lines.
func ImportAPIKeysFile(
	ctx context.Context, led *ledger.Store, path string,
) (int, error) {
	return importOnce(ctx, led, "api_keys", path,
		func(q *queries.Queries) (int, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return 0, fmt.Errorf("credstore: read %s: %w", path, err)
			}
			var rows map[string]apiKeyRow
			if err := json.Unmarshal(b, &rows); err != nil {
				return 0, fmt.Errorf("credstore: parse %s: %w", path, err)
			}
			n := 0
			for h, row := range rows {
				if h == "" {
					return 0, fmt.Errorf(
						"a row is keyed by the empty hash — no presented " +
							"token hashes to it")
				}
				if row.Member == "" {
					return 0, fmt.Errorf("row %s: empty member", h)
				}
				if err := apikey.CheckLabel(row.Label); err != nil {
					return 0, fmt.Errorf("row %s: %w", h, err)
				}
				refuse, err := refusesSystem(ctx, q, row.Member)
				if err != nil {
					return 0, err
				}
				if refuse {
					return 0, fmt.Errorf(
						"row %s names the club's account — it holds no "+
							"api key",
						h,
					)
				}
				issued := row.Issued
				if issued == "" {
					issued = now()
				}
				if err := q.InsertApiKey(ctx,
					queries.InsertApiKeyParams{
						TokenHash: h, Member: row.Member,
						Label: row.Label, Issued: issued,
					}); err != nil {
					return 0, err
				}
				n++
			}
			return n, nil
		})
}

// ImportNodeTokensFile seeds the ledger from a tokens file, with
// the seed-once rule of the other importers. The file's two
// shapes both ride: node_id → token, and the rich {token, member}
// entry — the flat shape carries no member on purpose (the
// phase-0 record a sweep cannot name). A row with an empty node
// id or an empty token is refused — the tokens file's own load
// rule, kept here. The file holds plaintext;
// the import fingerprints each token on the way in (#244), so the
// table never learns the plaintext it read.
func ImportNodeTokensFile(
	ctx context.Context, led *ledger.Store, path string,
) (int, error) {
	return importOnce(ctx, led, "node_tokens", path,
		func(q *queries.Queries) (int, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return 0, fmt.Errorf("credstore: read %s: %w", path, err)
			}
			rows := make(map[string]nodeTokenRow)
			var flat map[string]string
			if json.Unmarshal(b, &flat) == nil {
				for id, tok := range flat {
					rows[id] = nodeTokenRow{Token: tok}
				}
			}
			if len(rows) == 0 {
				if err := json.Unmarshal(b, &rows); err != nil {
					return 0, fmt.Errorf("credstore: parse %s: %w", path, err)
				}
			}
			n := 0
			for id, row := range rows {
				if id == "" {
					return 0, fmt.Errorf(
						"a row is keyed by the empty node id")
				}
				if row.Token == "" {
					return 0, fmt.Errorf("row %s: empty token", id)
				}
				if row.Member != "" {
					refuse, err := refusesSystem(ctx, q, row.Member)
					if err != nil {
						return 0, err
					}
					if refuse {
						return 0, fmt.Errorf(
							"row %s names the club's account — it binds "+
								"no node",
							id,
						)
					}
				}
				if err := q.InsertNodeTokenIfAbsent(ctx,
					queries.InsertNodeTokenIfAbsentParams{
						NodeID: id, Token: identity.Fingerprint(row.Token),
						Member: row.Member, Issued: now(),
					}); err != nil {
					return 0, err
				}
				n++
			}
			return n, nil
		})
}

// MigrateNodeTokenFingerprints hashes every node_tokens row that
// still holds its plaintext (#244): rows an older binary wrote,
// before the table took fingerprints. A row whose value already is
// a fingerprint (identity.IsFingerprint — a plaintext node token
// carries the ntok_ prefix and cannot take the digest's shape) is
// left alone, so the migration is idempotent and a row a hand edit
// seeded as a fingerprint survives it. It returns the node ids it
// migrated, for the boot log to name. The rows, the hashes, and
// nothing else ride one transaction: a failed migration leaves the
// table as it was, and the next boot retries.
//
// One-way by design: rolling back to a pre-#244 binary after the
// migration leaves the plaintext gone, so the old binary's
// plaintext compare fails every migrated node until it re-attaches
// and mints again. The forward path is the safe one — the plaintext
// never survives a boot on the new binary.
func MigrateNodeTokenFingerprints(
	ctx context.Context, led *ledger.Store,
) ([]string, error) {
	ids := []string{}
	err := led.WithTx(ctx, func(q *queries.Queries) error {
		rows, err := q.AllNodeTokens(ctx)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if identity.IsFingerprint(r.Token) {
				continue
			}
			if err := q.UpdateNodeToken(ctx,
				queries.UpdateNodeTokenParams{
					NodeID: r.NodeID,
					Token:  identity.Fingerprint(r.Token),
				}); err != nil {
				return err
			}
			ids = append(ids, r.NodeID)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf(
			"credstore: migrate node token fingerprints: %w", err)
	}
	return ids, nil
}

// Compile-time conformance: the hall wires these against the
// credential packages' own interfaces and identity.Store.
var (
	_ apikey.Store      = (*APIKeys)(nil)
	_ membertoken.Store = (*MemberTokens)(nil)
	_ identity.Store    = (*NodeTokens)(nil)
)
