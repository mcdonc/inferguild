package verify

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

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

	// The stamp carries ctime, and a filesystem's ctime granularity
	// can be a full second: the forged write must land in a later
	// second than the honest stat, or the two stamps are
	// indistinguishable.
	time.Sleep(1500 * time.Millisecond)

	forged := append([]byte("forged"), make([]byte, len(content)-6)...)
	forged[0] = 'X'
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
