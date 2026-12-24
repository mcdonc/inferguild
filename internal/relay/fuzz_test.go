package relay

// Fuzz targets for the relay's client-body parse (issue #291). The
// /v1/chat/completions handler reads the request body behind
// MaxBytesReader and unmarshals it into a ChatRequest; parseChatRequest
// is the parse seam — the model check, the messages check, and the
// preserving decode. The body is untrusted client input, so the
// invariant is the handler's contract: a body is accepted with a
// model and messages, or refused with a 400 — never a panic.

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// FuzzParseChatRequest feeds arbitrary client bodies to the body
// parse. The accept path hands back a request the router can
// dispatch; the refuse path has already written the 400.
func FuzzParseChatRequest(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"model":"mock-8b-q4"}`))
	f.Add([]byte(`{"model":"","messages":[{"role":"user","content":"hi"}]}`))
	f.Add([]byte(`{"model":"mock-8b-q4","messages":[]}`))
	f.Add([]byte(`{"model":"mock-8b-q4","messages":null}`))
	f.Add([]byte(`{"model":"mock-8b-q4","messages":[null]}`))
	f.Add([]byte(`{"model":"mock-8b-q4","messages":[{}]}`))
	f.Add([]byte(`{"model":"mock-8b-q4",` +
		`"messages":[{"role":"user","content":"hello guild"}],` +
		`"temperature":0.7,"max_completion_tokens":64,"stream":true,` +
		`"custom":{"nested":[1,2,3]}}`))
	f.Add([]byte(`[1,2]`))
	f.Add([]byte(`"body"`))
	f.Add([]byte(`{"model":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		w := httptest.NewRecorder()
		creq, model, ok := parseChatRequest(w, b)
		if ok {
			// The accept path: a model to route and messages to
			// serve — the two facts the router and the engine
			// mapping both rely on.
			if model == "" {
				t.Fatalf("parseChatRequest(%q) accepted with no model", b)
			}
			if len(creq.Messages) == 0 {
				t.Fatalf("parseChatRequest(%q) accepted with no messages", b)
			}
			return
		}
		// The refuse path: the client already heard the 400.
		if w.Code != http.StatusBadRequest {
			t.Fatalf("parseChatRequest(%q) refused with status %d, want 400",
				b, w.Code)
		}
	})
}
