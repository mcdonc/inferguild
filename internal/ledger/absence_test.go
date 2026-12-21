// The absence store's round-trip (#122): seen rows move forward and
// delete cleanly, episodes upsert whole and carry a zero mailed-at
// through the round trip, and the daily cap remembers its day. The
// sweep's decisions live in guildhall's tests; this file pins only
// what the store keeps.
package ledger

import (
	"testing"
	"time"
)

func TestAbsenceSeenRoundTrip(t *testing.T) {
	s, err := Open(t.TempDir() + "/ledger.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t0 := time.Date(2024, 12, 16, 8, 0, 0, 0, time.UTC)
	t1 := t0.Add(24 * time.Hour)
	if err := s.SetAbsenceSeen("n_a", "", t0); err != nil {
		t.Fatalf("set session row: %v", err)
	}
	if err := s.SetAbsenceSeen("n_a", "m-7b", t0); err != nil {
		t.Fatalf("set model row: %v", err)
	}
	// The move forward: the same row rewritten, not duplicated.
	if err := s.SetAbsenceSeen("n_a", "", t1); err != nil {
		t.Fatalf("move session row: %v", err)
	}
	rows, err := s.AbsenceSeen()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 rows after upserts, got %d: %+v", len(rows), rows)
	}
	if rows[0].Node != "n_a" || rows[0].Model != "" ||
		!rows[0].LastSeen.Equal(t1) {
		t.Fatalf("session row: got %+v, want n_a/'' at %v", rows[0], t1)
	}
	if rows[1].Model != "m-7b" || !rows[1].LastSeen.Equal(t0) {
		t.Fatalf("model row: got %+v, want m-7b at %v", rows[1], t0)
	}
	if err := s.DropAbsenceSeen("n_a", "m-7b"); err != nil {
		t.Fatalf("drop model row: %v", err)
	}
	rows, err = s.AbsenceSeen()
	if err != nil {
		t.Fatalf("list after drop: %v", err)
	}
	if len(rows) != 1 || rows[0].Model != "" {
		t.Fatalf("want the session row only, got %+v", rows)
	}
	if err := s.DropAbsenceNode("n_a"); err != nil {
		t.Fatalf("drop node: %v", err)
	}
	if rows, err = s.AbsenceSeen(); err != nil {
		t.Fatalf("list after node drop: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("want no rows after the node drop, got %+v", rows)
	}
}

func TestAbsenceEpisodeRoundTrip(t *testing.T) {
	s, err := Open(t.TempDir() + "/ledger.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	opened := time.Date(2024, 12, 9, 8, 0, 0, 0, time.UTC)
	ep := AbsenceEpisode{
		Subject: "n_a", Kind: AbsenceNode, OpenedAt: opened,
	}
	if err := s.SetAbsenceEpisode(ep); err != nil {
		t.Fatalf("set unmailed episode: %v", err)
	}
	got, ok, err := s.AbsenceEpisode("n_a", AbsenceNode)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if !got.OpenedAt.Equal(opened) || got.Mailed() {
		t.Fatalf("unmailed episode came back wrong: %+v", got)
	}
	// The mail lands: the episode carries it, same row.
	ep.MailedAt = opened.Add(48 * time.Hour)
	if err := s.SetAbsenceEpisode(ep); err != nil {
		t.Fatalf("set mailed episode: %v", err)
	}
	got, _, err = s.AbsenceEpisode("n_a", AbsenceNode)
	if err != nil {
		t.Fatalf("get mailed: %v", err)
	}
	if !got.Mailed() || !got.MailedAt.Equal(ep.MailedAt) {
		t.Fatalf("mailed episode came back wrong: %+v", got)
	}
	// The model kind's detail rides the same shape, and the kinds do
	// not collide: one subject, two rows.
	mep := AbsenceEpisode{
		Subject: "m-7b", Kind: AbsenceModel, Detail: "n_b",
		OpenedAt: opened, MailedAt: opened.Add(time.Hour),
	}
	if err := s.SetAbsenceEpisode(mep); err != nil {
		t.Fatalf("set model episode: %v", err)
	}
	eps, err := s.AbsenceEpisodes()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(eps) != 2 {
		t.Fatalf("want 2 episodes, got %d: %+v", len(eps), eps)
	}
	if err := s.DropAbsenceEpisode("n_a", AbsenceNode); err != nil {
		t.Fatalf("drop node episode: %v", err)
	}
	if _, ok, _ := s.AbsenceEpisode("n_a", AbsenceNode); ok {
		t.Fatal("episode survived its drop")
	}
}

func TestAbsenceOwnerMailDayRoundTrip(t *testing.T) {
	s, err := Open(t.TempDir() + "/ledger.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, ok, err := s.AbsenceOwnerMailDay("chrism"); err != nil || ok {
		t.Fatalf("unset cap: ok=%v err=%v", ok, err)
	}
	if err := s.SetAbsenceOwnerMailDay("chrism", "2024-12-16"); err != nil {
		t.Fatalf("set cap: %v", err)
	}
	day, ok, err := s.AbsenceOwnerMailDay("chrism")
	if err != nil || !ok || day != "2024-12-16" {
		t.Fatalf("cap day: ok=%v day=%q err=%v", ok, day, err)
	}
	// A later mail in a later day moves the cap forward.
	if err := s.SetAbsenceOwnerMailDay("chrism", "2024-12-17"); err != nil {
		t.Fatalf("move cap: %v", err)
	}
	if day, _, _ = s.AbsenceOwnerMailDay("chrism"); day != "2024-12-17" {
		t.Fatalf("cap did not move: %q", day)
	}
}
