package hub

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"sort"
	"time"

	"github.com/coder/websocket"
)

// DefaultLinkCodeTTL is how long a link code stays approvable before
// the next poll re-mints it: long enough for a human to act on a
// URL, short enough that an abandoned terminal's code is not
// approveable a day later. DefaultLinkBaseURL is the URL prefix
// link.pending carries when the config names none — the dev
// guildhall's own address.
const (
	DefaultLinkCodeTTL = 10 * time.Minute
	DefaultLinkBaseURL = "http://127.0.0.1:8080"
)

// Link approval errors, mapped by the HTTP surface to statuses.
var (
	// ErrUnknownLink covers unknown and spent codes alike: a code
	// grants exactly once, so a used code is indistinguishable from
	// one that never existed — the answer to a re-approve is "that
	// code is gone", not "already done".
	ErrUnknownLink = errors.New("unknown or spent link code")
	// ErrLinkExpired is the TTL's answer: the code was real, the
	// member was slow.
	ErrLinkExpired = errors.New("link code expired")
)

// linkState is one pending §2 device-flow link: the human-facing
// code, the connection that opened it (the connection is the linking
// session — PROTOCOL.md §2), the member an approval binds, and the
// lifecycle flags. It lives in Hub.links under h.mu.
type linkState struct {
	session  *session
	code     string
	member   string
	approved bool
	expires  time.Time
}

// startLink mints a fresh code for s. It runs once per session (the
// handshake path calls it exactly once; a second link.request after
// the handshake is ignored by handle), so there is no old link to
// replace — dropLink owns a session's exit cleanup.
func (h *Hub) startLink(s *session) (code, url string) {
	code = newLinkCode()
	h.mu.Lock()
	st := &linkState{
		session: s,
		code:    code,
		expires: h.cfg.Now().Add(h.cfg.LinkCodeTTL),
	}
	s.link = st
	h.links[code] = st
	h.mu.Unlock()
	return code, h.linkURL(code)
}

// linkURL builds the link.pending URL: the configured base plus the
// code. Phase 0 the URL names the operator surface (the approve
// route / CLI); the member-facing page arrives with sign-in.
func (h *Hub) linkURL(code string) string {
	base := h.cfg.LinkBaseURL
	for len(base) > 0 && base[len(base)-1] == '/' {
		base = base[:len(base)-1]
	}
	return base + "/link/" + code
}

// ApproveLink records a member's approval of a link code — the §2
// step a signed-in member does in a browser, done in phase 0 by the
// operator through LinkApproveHandler (the guildhall CLI's
// "link approve" posts to it). Approving an already-approved code is
// idempotent and rebinds the member; approving an expired or spent
// code is an error.
func (h *Hub) ApproveLink(code, member string) error {
	if member == "" {
		return fmt.Errorf("hub: link approval needs a member name")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.links[code]
	if !ok {
		return ErrUnknownLink
	}
	if !h.cfg.Now().Before(st.expires) {
		return ErrLinkExpired
	}
	st.member = member
	st.approved = true
	return nil
}

// LinkCheck reports a link code's standing without approving or
// re-minting it: nil while the code is live, ErrUnknownLink for one
// that never existed or was already spent, ErrLinkExpired for one
// past its TTL. The confirm page's GET (issue #115) renders the
// honest refusal from this answer; the approval itself stays
// ApproveLink's to record.
func (h *Hub) LinkCheck(code string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.links[code]
	if !ok {
		return ErrUnknownLink
	}
	if !h.cfg.Now().Before(st.expires) {
		return ErrLinkExpired
	}
	return nil
}

// pollLink answers one link.poll from s. Not yet approved: the
// pending shape again (the same code — the member still has the same
// URL). Approved: grant — mint the node identity, persist it, reply
// link.granted, and close the connection; the node reconnects and
// authenticates with hello (§2's "from then on"). Expired: re-mint
// and answer pending — the old URL is dead, the new one is live, and
// the daemon re-displays it.
func (h *Hub) pollLink(s *session) {
	h.mu.Lock()
	st := s.link
	if st == nil {
		h.mu.Unlock()
		// A poll with no open link is a protocol oddity from a
		// session the hub already finished; ignore it.
		return
	}
	now := h.cfg.Now()
	switch {
	case !now.Before(st.expires) && !st.approved:
		old := st.code
		code := newLinkCode()
		st.code = code
		st.expires = now.Add(h.cfg.LinkCodeTTL)
		delete(h.links, old)
		h.links[code] = st
		h.mu.Unlock()
		h.log.Info("link code expired; re-minted",
			"remote", s.remote, "code", code)
		s.sendLinkPending(code, h.linkURL(code))
	case st.approved:
		member := st.member
		delete(h.links, st.code)
		// Nil the session's link under the same lock: a racing poll
		// from this session must not find an approved-but-spent
		// linkState and mint a second identity for it. The library's
		// close semantics make this unreachable today (data frames
		// during the close handshake are discarded); this is cheap
		// hardening against a future refactor (review nit).
		s.link = nil
		h.mu.Unlock()
		s.grantLink(member)
	default:
		h.mu.Unlock()
		s.sendLinkPending(st.code, h.linkURL(st.code))
	}
}

// dropLink removes s's pending link — the connection is the linking
// session, so its death ends the link: an approval recorded after
// that is answering a code nobody will poll again. A granted link is
// already gone from the map.
func (h *Hub) dropLink(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.link != nil {
		if cur, ok := h.links[s.link.code]; ok && cur == s.link {
			delete(h.links, s.link.code)
		}
		s.link = nil
	}
}

// denyClose ends a denied linking session (#157): a normal closure
// whose reason says why — the machine's dial loop retries and the
// §2 flow starts over with a fresh code.
func (s *session) denyClose() {
	cerr := s.conn.Close(websocket.StatusNormalClosure, "link denied")
	if cerr != nil {
		s.hub.log.Debug(
			"close after link deny failed",
			"remote",
			s.remote,
			"err",
			cerr,
		)
	}
}

// newNodeCredentials mints link.granted's payload: a node id and its
// bearer token, both random (crypto/rand — unguessable beats
// sequential, and nothing here needs to read them back in order).
func newNodeCredentials() (nodeID, token string, err error) {
	id, err := randomHex(8, "n_")
	if err != nil {
		return "", "", err
	}
	tok, err := randomHex(20, "ntok_")
	if err != nil {
		return "", "", err
	}
	return id, tok, nil
}

// randomHex draws n random bytes as hex with a prefix.
func randomHex(n int, prefix string) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("hub: identity mint: %w", err)
	}
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, len(prefix)+2*n)
	out = append(out, prefix...)
	for _, v := range b {
		out = append(out, hexdigits[v>>4], hexdigits[v&0xf])
	}
	return string(out), nil
}

// linkCodeShape is the minted code's shape: four uppercase letters
// (no I or O — they read as 1 and 0), a dash, four digits. It is
// the confirm page's input gate too: a URL code outside the shape
// was never minted, so the page refuses it instead of rendering a
// form around whatever bytes arrived in the path.
var linkCodeShape = regexp.MustCompile(`^[A-Z]{4}-[0-9]{4}$`)

// ValidLinkCode says whether code carries the minted shape. It is
// a syntax gate only: a shape-valid code can still be unknown or
// expired, which LinkCheck answers.
func ValidLinkCode(code string) bool {
	return linkCodeShape.MatchString(code)
}

// newLinkCode mints a code in the doc's shape: four uppercase letters,
// a dash, four digits ("ABCD-1234") — a human reads it out or types
// it; no alphabet soup. No I or O in the alphabet: they read as 1
// and 0.
func newLinkCode() string {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	draw := func(alphabet string) byte {
		v, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			// crypto/rand failing is a broken platform; a panic here
			// is more honest than a guessable code.
			panic(fmt.Sprintf("hub: link code mint: %v", err))
		}
		return alphabet[v.Int64()]
	}
	code := make([]byte, 0, 9)
	for i := 0; i < 4; i++ {
		code = append(code, draw(letters))
	}
	code = append(code, '-')
	for i := 0; i < 4; i++ {
		code = append(code, draw("0123456789"))
	}
	return string(code)
}

// LinkApproveHandler serves the §2 approval surface: POST
// /link/{code}/approve with a member form value. This is the
// phase-0 operator shape (the "guildhall link approve" CLI posts
// here); the member's browser page arrives with sign-in and replaces
// the CLI, not the route. Statuses: 200 approved, 400 bad input,
// 404 unknown or spent code, 410 expired.
func (h *Hub) LinkApproveHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(
				w,
				"POST to approve a link code",
				http.StatusMethodNotAllowed,
			)
			return
		}
		code := r.PathValue("code")
		if code == "" {
			http.Error(w, "missing link code", http.StatusBadRequest)
			return
		}
		member := r.PostFormValue("member")
		if member == "" {
			http.Error(w, "missing member form value", http.StatusBadRequest)
			return
		}
		if err := h.ApproveLink(code, member); err != nil {
			switch {
			case errors.Is(err, ErrUnknownLink):
				http.Error(w, ErrUnknownLink.Error(), http.StatusNotFound)
			case errors.Is(err, ErrLinkExpired):
				http.Error(w, ErrLinkExpired.Error(), http.StatusGone)
			default:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "approved: %s may now poll\n", member)
	}
}

// LinkPendingView is one open link request as the member surface
// shows it (#157): the code, the URL link.pending carried, and the
// human-readable expiry — the facts an approval or a denial names.
type LinkPendingView struct {
	Code    string `json:"code"`
	URL     string `json:"url"`
	Expires string `json:"expires"`
}

// PendingLinks lists the open link requests, codes ascending. A
// request carries no member until an approval binds one — the code
// is the whole capability — so the list is the guild's open door:
// any member key may pull any machine into their own account.
func (h *Hub) PendingLinks() []LinkPendingView {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.cfg.Now()
	codes := make([]string, 0, len(h.links))
	for code := range h.links {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	out := make([]LinkPendingView, 0, len(codes))
	for _, code := range codes {
		st := h.links[code]
		if !now.Before(st.expires) {
			continue // expired: the next poll re-mints it elsewhere
		}
		out = append(out, LinkPendingView{
			Code:    code,
			URL:     h.linkURL(code),
			Expires: st.expires.UTC().Format(time.RFC3339),
		})
	}
	return out
}

// DenyLink refuses one open link request (#157): the code stops
// being approvable and the linking session closes, so the machine's
// dial loop starts over — a fresh code lands in the list if the
// machine keeps asking, and a deny is a "not into my account", not
// a guild-wide ban. Denying an expired code is the TTL's error;
// an unknown or spent code is ErrUnknownLink.
func (h *Hub) DenyLink(code string) error {
	h.mu.Lock()
	st, ok := h.links[code]
	if !ok {
		h.mu.Unlock()
		return ErrUnknownLink
	}
	if !h.cfg.Now().Before(st.expires) {
		h.mu.Unlock()
		return ErrLinkExpired
	}
	delete(h.links, code)
	if st.session.link == st {
		st.session.link = nil
	}
	sess := st.session
	h.mu.Unlock()
	sess.denyClose()
	return nil
}
