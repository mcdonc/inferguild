package account_test

// The node route's old-shape decode test (#590): GET
// /account/status's reply, pinned the way the member surface's
// replies are pinned (guildhall/memberapi_legacy_test.go). The
// frozen struct is a hand-written copy of the reply's fields,
// never derived from the live type.
//
// Every field carries a non-zero value in the fixture, so a field
// the hall dropped or renamed decodes as the zero and fails the
// value assertions — presence and value pin the same four fields
// here, and no key walk is needed.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// oldStatus is GET /account/status's answer as the shipped CLI
// knows it.
type oldStatus struct {
	Member   string `json:"member"`
	Balance  int64  `json:"balance"`
	Floor    int64  `json:"floor"`
	Earnings int64  `json:"earnings"`
}

func TestLegacyStatusReply(t *testing.T) {
	ctx := context.Background()
	s := startAccountStack(t)
	// The stack's own history leaves alice at -19 with nothing
	// earned. One earn leg makes every field a non-zero number.
	if _, err := s.led.Append(ctx, ledger.Entry{
		Debit: "bob", Credit: "alice", Groats: 25, Kind: "earn",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}

	req, err := http.NewRequest(
		http.MethodGet, s.srv.URL+"/account/status", nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Guild-Node", "n_a")
	req.Header.Set("Authorization", "GuildNode ntok_a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d: %s", resp.StatusCode, body)
	}
	var status oldStatus
	if err := json.Unmarshal(body, &status); err != nil {
		t.Fatalf("the reply does not decode as the old shape: %v (%s)",
			err, body)
	}
	// alice: -19 from the stack's spends, +25 from the earn leg;
	// the floor the stack set; the earn leg as earnings.
	if status.Member != "alice" || status.Balance != 6 ||
		status.Floor != -50 || status.Earnings != 25 {
		t.Fatalf("old status reply: %+v (%s)", status, body)
	}
}
