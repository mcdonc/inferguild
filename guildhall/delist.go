package main

// The member delist (#473): a member pulls their own catalog entry
// back out of the Book of Rates. The member token gates the route,
// the provenance table answers "their own model", the entry leaves
// the founder's file the way an approval put it there, and the
// member's connected nodes get a model.drop directive so a restart
// does not re-propose it. Split out of proposals.go for the
// file-length cap (#9): the delist is one reader's code.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// delistBody is the delist call's JSON (#473): the model id to
// pull from the Book of Rates. The member's name is the token's,
// never the body's — a delist is the member's own act, and the
// body carrying a name would make it a forgery surface.
type delistBody struct {
	Model string `json:"model"`
}

// delistResult is the delist call's reply: what left the book, at
// what version, how many of the member's machines were reached with
// the drop directive, and what happens next on the nodes.
type delistResult struct {
	Delisted       bool   `json:"delisted"`
	Member         string `json:"member"`
	Model          string `json:"model"`
	CatalogVersion int    `json:"catalog_version"`
	Notified       int    `json:"notified"`
	Machines       int    `json:"machines"`
	Note           string `json:"note"`
}

// delistOutcome is what delistFromCatalog's file and record steps
// produced. The handler turns it into the directive, the founder
// mail, and the reply. answered is true when delistFromCatalog
// already wrote the HTTP refusal and the handler should stop. A
// non-nil recordErr means the entry left the file but the member's
// event did not land; the directive still goes out.
type delistOutcome struct {
	result    delistResult
	recordErr error
	answered  bool
}

// dropNotifyTimeout bounds the directive fan-out (#473). The
// directive is best effort, and a bounded timeout keeps a hung node
// from stalling the delist reply.
const dropNotifyTimeout = 10 * time.Second

// delistHandler pulls one entry out of the Book of Rates at the
// member's own hand (#473). The member token gates the route; the
// provenance table (#473's migration v20) answers "their own
// model"; the entry leaves the file the same way an approval put
// it there — load, validate, atomic write — under the same lock,
// so a delist and an approve never interleave on the founder's
// file. The catalog watch re-signs and republishes within its
// poll interval: the model's nodes drop it from the advertisement
// without a restart (#43's gate — no catalog entry, no verified
// slot), and in-flight work finishes.
//
// Once the file write lands, the model.drop directive goes to the
// member's connected nodes. It rides outside the file lock and on a
// context that outlives the request, so a member who hangs up after
// the write still has their nodes told. A failed member-event record
// does not unsend the directive: the reply is the honest 500, and
// the log names the gap.
func (q *proposalQueue) delistHandler(
	w http.ResponseWriter, req *http.Request, member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var body delistBody
	if !decodeBody(w, req, &body,
		"the delist call is one JSON object: model",
	) {
		return
	}
	body.Model = strings.TrimSpace(body.Model)
	if body.Model == "" {
		http.Error(w, "delist needs the model id", http.StatusBadRequest)
		return
	}
	out := q.delistFromCatalog(w, req, member, body.Model)
	if out.answered {
		return
	}
	// The entry left the book. The directive rides outside the file
	// lock — a node mid-handshake must not hold the approves and
	// delists behind it — and on a context that outlives the request,
	// so a member who hangs up after the write still has their nodes
	// told. The nodes it reaches drop the model from their engine
	// config, so a restart does not re-propose it (#473).
	if q.dropNotifier != nil {
		notifyCtx, cancel := context.WithTimeout(
			context.WithoutCancel(req.Context()), dropNotifyTimeout,
		)
		reached, total, nerr := q.dropNotifier(
			notifyCtx, member, body.Model,
		)
		cancel()
		if nerr != nil {
			q.log.Warn("the delist directive could not be sent",
				"member", member, "model", body.Model, "err", nerr)
			out.result.Note += " The directive could not be sent — " +
				"the member's nodes could not be listed; the " +
				"connected nodes keep the model."
		} else {
			out.result.Notified, out.result.Machines = reached, total
		}
	}
	// The founder hears the file change under their name (#473):
	// advisory and best-effort, like every notice here — the delist
	// stands, and a failed send is one log line.
	q.fm.delisted(member, body.Model, out.result.CatalogVersion)
	if out.recordErr != nil {
		// The entry left the book and the directive went out, but
		// the member's record did not land. The log names the gap;
		// the reply is the honest 500.
		q.log.Error(
			"the delist landed but its record did not — the Book of "+
				"Rates is the truth, the member's event list is short one",
			"member", member, "model", body.Model, "err", out.recordErr,
		)
		http.Error(w,
			"the entry left the Book of Rates and its nodes were "+
				"told, but the member's record did not land ("+
				out.recordErr.Error()+"); a retry will report the id "+
				"as gone",
			http.StatusInternalServerError)
		return
	}
	q.log.Info("model delisted by its member",
		"member", member, "model", body.Model,
		"catalog_version", out.result.CatalogVersion,
		"notified", out.result.Notified, "machines", out.result.Machines)
	writeJSON(w, http.StatusOK, out.result)
}

// delistFromCatalog removes the entry from the founder's catalog
// file and records the delist, all under the decision mutex so a
// delist and an approve never interleave on the file. It answers
// the HTTP refusals itself (the answered outcome); the record's
// fate rides back in the outcome for the handler, which fires the
// directive on the file write and answers the honest 500 when the
// record fails.
func (q *proposalQueue) delistFromCatalog(
	w http.ResponseWriter, req *http.Request, member, model string,
) delistOutcome {
	q.decideMu.Lock()
	defer q.decideMu.Unlock()

	doc, err := catalog.Load(q.path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return delistOutcome{answered: true}
	}
	idx := -1
	for i := range doc.Models {
		if doc.Models[i].ID == model {
			idx = i
			break
		}
	}
	if idx < 0 {
		http.Error(w,
			"the Book of Rates does not hold "+model+
				" — it is delisted already, or never carried it",
			http.StatusNotFound)
		return delistOutcome{answered: true}
	}
	owned, err := q.led.OwnsCatalogEntry(req.Context(), model, member)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return delistOutcome{answered: true}
	}
	if !owned {
		http.Error(w,
			"the Book of Rates holds "+model+
				", but it did not come from your proposal — ask the "+
				"founder to remove it",
			http.StatusForbidden)
		return delistOutcome{answered: true}
	}
	models := append([]protocol.ModelEntry(nil), doc.Models[:idx]...)
	models = append(models, doc.Models[idx+1:]...)
	next := catalog.Document{
		Version: doc.Version + 1,
		Models:  models,
	}
	// A removal cannot break the curation invariants, but the file
	// is never written unvalidated — the merge's own posture.
	if err := catalog.Validate(next); err != nil {
		http.Error(w,
			"the catalog without the entry does not validate: "+err.Error(),
			http.StatusInternalServerError)
		return delistOutcome{answered: true}
	}
	b, err := json.MarshalIndent(next, "", " ")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return delistOutcome{answered: true}
	}
	mode := os.FileMode(0o644)
	if st, serr := os.Stat(q.path); serr == nil {
		mode = st.Mode().Perm()
	}
	if err := atomicfile.WriteMode(q.path, b, mode); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return delistOutcome{answered: true}
	}
	// The act landed. The record follows; a failed record does not
	// unsend the directive — the handler fires it on the file write
	// and answers the honest 500.
	result := delistResult{
		Delisted:       true,
		Member:         member,
		Model:          model,
		CatalogVersion: next.Version,
		Note: "the catalog watch re-signs and republishes within its " +
			"poll interval — the model's nodes drop it from the " +
			"advertisement and from their engine config without a " +
			"restart, so a restart does not re-propose it. A machine " +
			"that was offline is not reached: reconnecting stops it " +
			"advertising the model, but its engine config keeps the " +
			"model until removed by hand. A machine whose delisted " +
			"model is its last keeps it rather than leave its config " +
			"unbootable",
	}
	if err := q.led.RecordModelDelisted(
		req.Context(), member, model, time.Now(),
	); err != nil {
		return delistOutcome{result: result, recordErr: err}
	}
	return delistOutcome{result: result}
}

// mountDelistRoute mounts the member delist (#473) beside the
// founder's queue verbs. The member token gates it — every member
// act's root credential (#157) — and the queue holds the file
// merge and the decision mutex. A nil surface (the dev loop's
// --auth=false) mounts nothing: with no token store there is no
// member to authenticate, and the member API's other routes are
// absent in the same posture.
func mountDelistRoute(
	mux *http.ServeMux, q *proposalQueue, msurf *memberSurface,
) {
	if q == nil || msurf == nil {
		return
	}
	mux.Handle("POST /catalog/delist", msurf.auth(q.delistHandler))
}

// wireModelDropNotifier points the queue's delist directive at the
// hub (#473): a member's delist tells the member's connected nodes
// to drop the model from their engine config, so a restart does not
// re-propose it. The queue runs it after the file write, outside the
// decision mutex; the reply counts the machines it reached. A nil
// queue (no ledger or catalog configured) wires nothing.
func wireModelDropNotifier(q *proposalQueue, h *hub.Hub) {
	if q == nil {
		return
	}
	q.dropNotifier = func(
		ctx context.Context, member, model string,
	) (int, int, error) {
		return h.SendModelDrop(ctx, member, model)
	}
}
