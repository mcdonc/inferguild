package protocol

import (
	"encoding/json"
	"math"
	"testing"
)

// The JSON codec's error paths, one per refusal. The bodies here are
// shaped by the callers: a chat request body that is not an object,
// a field value that cannot encode, and mergeUnknown's contract on
// the marshaled half it re-opens.

func TestChatRequestUnmarshalRejectsNonObject(t *testing.T) {
	for _, body := range []string{"[1]", "5", `"text"`} {
		var r ChatRequest
		if err := json.Unmarshal([]byte(body), &r); err == nil {
			t.Fatalf("body %s decoded, want a refusal", body)
		}
	}
}

func TestChatMessageUnmarshalRejectsNonObject(t *testing.T) {
	for _, body := range []string{"[1]", "5", `"text"`} {
		var m ChatMessage
		if err := json.Unmarshal([]byte(body), &m); err == nil {
			t.Fatalf("body %s decoded, want a refusal", body)
		}
	}
}

func TestChatRequestMarshalRejectsUnencodable(t *testing.T) {
	r := ChatRequest{Temperature: ptr(math.NaN())}
	if _, err := r.MarshalJSON(); err == nil {
		t.Fatal("NaN temperature encoded, want a refusal")
	}
}

func TestChatMessageMarshalRejectsUnencodable(t *testing.T) {
	m := ChatMessage{Role: "user", Content: json.RawMessage("{")}
	if _, err := m.MarshalJSON(); err == nil {
		t.Fatal("invalid raw content encoded, want a refusal")
	}
}

func TestMergeUnknownRejectsNonObject(t *testing.T) {
	unknown := map[string]json.RawMessage{"x": []byte("1")}
	if _, err := mergeUnknown([]byte("[]"), unknown); err == nil {
		t.Fatal("non-object half merged, want a refusal")
	}
}

// listFrame is a message whose custom encoder emits a non-object
// frame. Marshal re-opens that frame as an envelope, so a list (or
// any non-object) is refused at the re-open.
type listFrame struct {
	Envelope
}

func (listFrame) MarshalJSON() ([]byte, error) { return []byte("[]"), nil }

func TestMarshalRejectsNonObjectFrame(t *testing.T) {
	if _, err := Marshal(listFrame{Envelope: env(TypeHello, "m_1")}); err == nil {
		t.Fatal("list frame accepted, want a refusal")
	}
}

func TestMarshalRejectsUnparseableFrame(t *testing.T) {
	u := &Unknown{
		Envelope: env("peer", "m_1"),
		Frame:    []byte("{not json"),
	}
	if _, err := Marshal(u); err == nil {
		t.Fatal("unparseable frame forwarded, want a refusal")
	}
}

func TestMarshalRejectsUnencodableMessage(t *testing.T) {
	cap := &Capacity{
		Envelope: env(TypeCapacity, "m_1"),
		State:    NodeStateActive,
		Bench:    map[string]float64{"m_tok_s": math.NaN()},
	}
	if _, err := Marshal(cap); err == nil {
		t.Fatal("NaN bench encoded, want a refusal")
	}
}

func TestEntryRatesOverride(t *testing.T) {
	want := Price{InPer1k: 1, OutPer1k: 2}
	rates := &EntryRates{Challenge: &want}
	got, ok := rates.Override(AssuranceChallengeVerified)
	if !ok || got != want {
		t.Fatalf(
			"Override(challenge-verified) = %v, %v; want %v, true",
			got, ok, want,
		)
	}
	// The challenge rung's override is the only one (#536): the
	// retired hash-verified word answers no override, whatever the
	// entry carries.
	got, ok = rates.Override(AssuranceLegacyHashVerified)
	if ok || got != (Price{}) {
		t.Fatal("the retired hash rung must never carry an override")
	}
	var nilRates *EntryRates
	got, ok = nilRates.Override(AssuranceChallengeVerified)
	if ok || got != (Price{}) {
		t.Fatal("nil rates must answer the zero price and false")
	}
}
