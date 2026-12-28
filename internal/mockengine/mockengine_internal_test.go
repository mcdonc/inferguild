package mockengine

import "testing"

func TestBuildLogprobsPinsOneTokenMinimum(t *testing.T) {
	got := buildLogprobs(0, 3)
	if got == nil || len(got.Content) != 1 {
		t.Fatalf("buildLogprobs(0) = %+v, want one token", got)
	}
}
