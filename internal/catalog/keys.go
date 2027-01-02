package catalog

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
)

// LoadPrivateKey reads the guild's catalog signing key: an ed25519
// private key in PKCS#8 PEM (DESIGN: one guild key, one trust
// root). The key is a bearer-grade secret, so the file follows the
// tokens file's discipline: owner-only. A looser mode is refused
// here, at startup, where the operator sees it — a key the whole
// machine can read is a trust root anyone can borrow. Stat follows
// symlinks, so a link to a 0600 key passes the check, and a
// stat→read gap exists — the phase-0 posture is a local,
// single-operator file; a stricter key source (an agent, a KMS) is
// a later concern.
func LoadPrivateKey(path string) (ed25519.PrivateKey, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf(
			"catalog: key %s is mode %04o — a bearer-grade secret is owner-only "+
				"(chmod 600)",
			path,
			st.Mode().Perm(),
		)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	return parsePrivateKey(path, b)
}

func parsePrivateKey(path string, b []byte) (ed25519.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf(
			"catalog: key %s is not a PEM PRIVATE KEY (openssl genpkey -algorithm "+
				"ed25519, or guildhall catalog keygen)",
			path,
		)
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	ed, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf(
			"catalog: key %s holds a %T key, want ed25519",
			path,
			k,
		)
	}
	return ed, nil
}

// LoadPublicKey reads the guild key's public half: an ed25519
// public key in PKIX PEM — the half GenerateKey prints and the
// founder pins where members verify. This is the daemon's half of
// the trust root (the verify-before-load issue): a node that pins
// this file refuses every catalog the matching private key did not
// sign. Mode is not checked — a public key is not a secret; it may
// sit world-readable where the token files may not.
func LoadPublicKey(path string) (ed25519.PublicKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	ed, err := ParsePublicKey(b)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	return ed, nil
}

// ParsePublicKey checks a key body in memory: PEM, PKIX, ed25519.
// It is LoadPublicKey's parse without the file — `guild attach`
// checks the hall's release-route reply before it pins, and the
// daemon checks the pinned file with the same code, so a body
// passes one exactly when it passes the other.
func ParsePublicKey(b []byte) (ed25519.PublicKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PUBLIC KEY" {
		return nil, errors.New(
			"not a PEM PUBLIC KEY (the half 'guildhall catalog keygen' prints)",
		)
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ed, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("holds a %T key, want ed25519", k)
	}
	return ed, nil
}

// PublicKeyPEM derives a signing key's public half and returns it as
// the same PKIX PEM GenerateKey prints. The hall serves it at the
// trust-root route, so the half members pin is always the half that
// signs the catalog — a staged file cannot drift from the key. The
// PKIX marshal cannot fail for an ed25519 key, so its error is dropped
// rather than propagated.
func PublicKeyPEM(priv ed25519.PrivateKey) []byte {
	der, _ := x509.MarshalPKIXPublicKey(priv.Public())
	return pem.EncodeToMemory(
		&pem.Block{Type: "PUBLIC KEY", Bytes: der},
	)
}

// GenerateKey mints a fresh guild signing key: the private half at
// path (PKCS#8 PEM, created exclusively at 0600), the public half
// returned as PEM — the founder pins the public key where members
// verify catalogs, and the daemon's verify-before-load issue reads
// it next. The create is O_EXCL, so the existing-file refusal is
// the filesystem's, not a stat-and-hope race: two simultaneous
// mints cannot both win, and a key that appears between check and
// write cannot be clobbered. A truncated key from a crash mid-write
// fails LoadPrivateKey's parse at the next boot — loud, and the
// operator regenerates. Rotation is a deliberate move (take the old
// key aside first).
func GenerateKey(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf(
				"catalog: key %s already exists — the guild key is the trust root; "+
					"rotate deliberately, not by accident",
				path,
			)
		}
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		f.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("catalog: keygen: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		f.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("catalog: keygen: %w", err)
	}
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if _, err := f.Write(privPEM); err != nil {
		f.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("catalog: keygen: %w", err)
	}
	return pem.EncodeToMemory(
		&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER},
	), nil
}
