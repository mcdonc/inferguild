package dial

// Credentials is the daemon's node identity: what hello
// authenticates with, and where a link.granted identity is kept
// (PROTOCOL.md §2). A dialer whose credentials report ok=false does
// not fail startup — it links: link.request, poll, save, then hello
// on the next connection.
//
// Implementations must be safe for concurrent use: the dialer's
// session goroutine calls Save and Clear, Run's goroutine calls
// Current for logs. Static wraps the manual --node/--tokens pair; the
// state directory supplies the file-backed kind
// (daemon/internal/creds).
type Credentials interface {
	// Current returns the stored identity. ok=false means none is
	// stored — link, do not hello.
	Current() (nodeID, token string, ok bool)
	// Save stores a granted identity.
	Save(nodeID, token string) error
	// Clear discards the stored identity — a token the guildhall
	// rejects must not be retried forever. Clear is called only for
	// dialer-owned credentials (Config.Credentials); the static pair
	// never reaches it, and its no-op keeps the interface whole.
	Clear() error
}

// Static is the manual credential pair: Config.NodeID and
// Config.Token, the phase-0 shortcut (PROTOCOL.md §2) where the
// operator mints and pastes. It cannot link and cannot be cleared —
// the operator owns the fix when hello auth-fails.
type Static struct {
	NodeID string
	Token  string
}

// Current implements Credentials.
func (s Static) Current() (string, string, bool) {
	if s.NodeID == "" || s.Token == "" {
		return "", "", false
	}
	return s.NodeID, s.Token, true
}

// Save implements Credentials; the manual pair has nowhere to save
// a granted identity and never links, so this is unreachable.
func (s Static) Save(nodeID, token string) error {
	return nil
}

// Clear implements Credentials as a no-op.
func (s Static) Clear() error {
	return nil
}
