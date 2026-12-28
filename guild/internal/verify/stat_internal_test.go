package verify

import "testing"

func TestStatStampFaults(t *testing.T) {
	if _, err := statStamp("/nonexistent/file", "want"); err == nil {
		t.Fatal("missing file stamped")
	}
}
