package dial

// Credentials is the daemon's node identity: what hello
// authenticates with, kept in the state dir's node.json
// (PROTOCOL.md §2). A dialer whose credentials report ok=false does
// not fail startup — the identity is pending attach: the mending
// act is `guild attach` (#242), which mints and writes the state
// dir's node.json; the dialer warns and retries until then.
//
// Implementations must be safe for concurrent use: the dialer's
// session goroutine calls Save and Clear, Run's goroutine calls
// Current for logs. The state directory supplies the file-backed
// kind (guild/internal/creds); there is no other credential shape
// (#250).
type Credentials interface {
	// Current returns the stored identity. ok=false means none is
	// stored — the identity is pending attach; warn, do not hello.
	Current() (nodeID, token string, ok bool)
	// Save stores a granted identity.
	Save(nodeID, token string) error
	// Clear discards the stored identity — a token the guildhall
	// rejects must not be retried forever.
	Clear() error
}
