package ledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRestoredJournalStaysAppendOnly(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	id, err := s.Append(ctx,
		Entry{
			Debit:  "alice",
			Credit: "alice",
			Groats: 5,
			Kind:   "spend",
			Job:    "j1",
			Node:   "n_1",
			Model:  "m1",
		},
	)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	dir := t.TempDir()
	snap, err := s.Snapshot(ctx, dir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "ledger.db")
	if err := Restore(ctx, snap, dest); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	r, err := Open(ctx, dest)
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	for _, q := range []string{
		"UPDATE journal SET groats = 0",
		"DELETE FROM journal",
		"INSERT OR REPLACE INTO journal (entry, ts, debit, credit, " +
			"groats, kind) VALUES (" +
			strconv.FormatInt(id, 10) + ", 't2', 'alice', 'alice', 999, 'hacked')",
	} {
		if _, err := r.db.Exec(q); err == nil ||
			!strings.Contains(err.Error(), "append-only") {
			t.Fatalf(
				"restored store: %q = %v; want the append-only trigger's refusal",
				q,
				err,
			)
		}
	}

	entries, err := r.Entries(ctx)
	if err != nil || len(entries) != 1 || entries[0].Groats != 5 {
		t.Fatalf(
			"restored entries after refused rewrites = %+v, %v; want the one "+
				"original entry",
			entries,
			err,
		)
	}
}

func TestSnapshotRefusesACollidingName(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	dir := t.TempDir()

	fixed := now().UTC()
	old := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = old })
	taken := filepath.Join(dir, snapshotName(fixed))
	if err := os.WriteFile(taken, []byte("an older snapshot"), 0o600); err != nil {
		t.Fatalf("seed the colliding file: %v", err)
	}
	_, err := s.Snapshot(ctx, dir)
	if err == nil || !strings.Contains(err.Error(), "name is taken") {
		t.Fatalf(
			"Snapshot over a taken name = %v; want the collision refusal",
			err,
		)
	}
	got, err := os.ReadFile(taken)
	if err != nil || string(got) != "an older snapshot" {
		t.Fatalf("the colliding file was disturbed: %q, %v", got, err)
	}
}

func TestPruneSnapshotsSkipsForeignFiles(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	dir := t.TempDir()
	var snaps []string
	for i := 0; i < 3; i++ {
		snap, err := s.Snapshot(ctx, dir)
		if err != nil {
			t.Fatalf("Snapshot #%d: %v", i+1, err)
		}
		snaps = append(snaps, snap)
	}

	early := filepath.Join(dir, "ledger-a-notes.db")

	late := filepath.Join(dir, "ledger-zzz.db")
	for _, f := range []string{early, late} {
		if err := os.WriteFile(f, []byte("operator's own file"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", f, err)
		}
	}
	if err := PruneSnapshots(dir, 2); err != nil {
		t.Fatalf("PruneSnapshots(keep=2): %v", err)
	}
	if _, err := os.Stat(snaps[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the oldest real snapshot survived a keep=2 prune: %v", err)
	}
	for _, kept := range append(snaps[1:], early, late) {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("prune deleted %s: %v", kept, err)
		}
	}

	dir2 := t.TempDir()
	only := filepath.Join(dir2, snapshotName(now()))
	if err := os.WriteFile(only, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(dir2, "ledger-zzz.db"),
		[]byte("x"),
		0o600,
	); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := PruneSnapshots(dir2, 1); err != nil {
		t.Fatalf("PruneSnapshots(keep=1): %v", err)
	}
	if _, err := os.Stat(only); err != nil {
		t.Fatalf("the only real snapshot was pruned: %v", err)
	}
}
