package foyer

// The page templates' internal seams (issue #142): the
// mount-prefix derivation the layout's stylesheet href and
// linkAction share, tested directly.

import "testing"

// TestPageBase pins the mount-prefix derivation the layout's
// stylesheet href and linkAction share: "" at the host root, the
// prefix this render arrived on under a proxy mount — for every
// route tail the public pages carry.
func TestPageBase(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/", ""},
		{"/link/AB12-CD34", ""},
		{"/invite/inv_ABCDEFGHIJ", ""},
		{"/guildhall/", "/guildhall"},
		{"/guildhall", "/guildhall"},
		{"/guildhall/link/AB12-CD34", "/guildhall"},
		{"/guildhall/invite/inv_ABCDEFGHIJ", "/guildhall"},
	} {
		if got := pageBase(tc.path); got != tc.want {
			t.Errorf("pageBase(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}
