package verify

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// The stamp cache's substitution pins (issue #43) and fetchHTTPS's
// own coverage. These need the internals: the stamps, the default
// fetcher, and the flag a substituted file must trip.

// TestStampRefusesSubstitutedBytes pins the forgery half of the
// cache review: bytes swapped, padded to the stamped size, mtime
// restored — the classic substitution — still miss, because ctime
// moved and cannot be set back. (The substitution waits out one
// coarse timestamp tick — some filesystems aggregate same-tick
// writes to one ctime; a substitution inside the original's tick is
// the residual hole a stat cache carries, documented on fileStamp.)
func TestStampRefusesSubstitutedBytes(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "shard.gguf")
	content := []byte("honest weights")
	if err := os.WriteFile(file, content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(
		file,
		time.Unix(1_000_000, 0),
		time.Unix(1_000_000, 0),
	); err != nil {
		t.Fatal(err)
	}
	st, err := statStamp(file, "aabb")
	if err != nil {
		t.Fatal(err)
	}

	// Let the filesystem's timestamp tick advance — a real
	// substitution happens well past the download's tick.
	time.Sleep(1500 * time.Millisecond)

	// Substitute: different bytes, padded to the same size, the
	// original mtime restored. ctime is beyond the forger's reach.
	forged := append([]byte("forged"), make([]byte, len(content)-6)...)
	forged[0] = 'X' // not the honest first byte, same length
	if len(forged) != len(content) {
		t.Fatalf("forged length %d, want %d", len(forged), len(content))
	}
	if err := os.WriteFile(file, forged, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(
		file,
		time.Unix(1_000_000, 0),
		time.Unix(1_000_000, 0),
	); err != nil {
		t.Fatal(err)
	}

	after, err := statStamp(file, "aabb")
	if err != nil {
		t.Fatal(err)
	}
	if after == st {
		t.Fatal(
			"a substituted file carried the honest file's stamp — the cache would " +
				"vouch for bytes it never hashed",
		)
	}
}

// TestHashUnchangedRefusesMidHashMutation pins the race half of the
// cache review: bytes that land between the hash and the stamp are
// refused, never stamped — the stamp describes bytes the hash
// actually saw, or nothing.
func TestHashUnchangedRefusesMidHashMutation(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "shard.gguf")
	if err := os.WriteFile(file, []byte("honest"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Store{
		hash: func(path string) (string, error) {
			// The mutation lands while the "hash" runs — after the pre-stat.
			if err := os.WriteFile(path, []byte("substituted"), 0o644); err != nil {
				return "", err
			}
			return "deadbeef", nil
		},
		log: slog.New(slog.DiscardHandler),
	}
	if _, _, err := s.hashUnchanged(
		"shard",
		file,
		protocol.ModelFile{SHA256: "aabb"},
	); err == nil {
		t.Fatal("bytes mutated during the hash were stamped")
	}
}
