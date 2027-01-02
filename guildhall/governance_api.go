package main

// The founder governance routes (#580): the five deliberative acts
// that moved off guildhall's ledger one-shots onto the member API —
// elevate, opt-out, opt-in, draw-cap, and gift. Each route reuses
// the founder gate (founderAuth), the same gate the proposal queue
// and the founder's token acts carry, and calls the same
// *ledger.Store method the CLI called, so the assembly's reason
// lands in member_events verbatim. The five now require the hall to
// be up: there is no break-glass CLI path (#580's decision), and
// the story for an assembly decision made while the hall is down is
// to bring it up first.
//
// The edge stays thin. The body's own faults — a missing reason, a
// missing or negative cap, a non-positive gift — answer 400 before
// the store is touched. An unknown member answers 404 with the
// founder mint's sentence. The two state refusals the pre-checks
// can see — a second elevation, an opt-in of nothing — answer 409.
// What is left rides the store's own words as a 500, the house
// pattern for a ledger refusal the edge cannot tell from a store
// fault: a gift past the giver's floor, the box as a giver.
//
// The gift's floor is the hall's own --floor (the surface's
// floorDefault): the CLI's --floor override is gone, and the
// assembly's number is the one the daemon enforces.

import (
	"net/http"
	"slices"
	"strings"

	"github.com/mcdonc/inferguild/internal/memberapi"
)

// governanceMember reads the path's member and refuses the act when
// the name is blank, unknown, or the facts read faults — the
// founder mint's gate, one call for the member acts. It also hands
// back the founding-cohort mark, which elevate needs.
func (s *memberSurface) governanceMember(
	w http.ResponseWriter, req *http.Request,
) (name string, elevated, ok bool) {
	name = strings.TrimSpace(req.PathValue("name"))
	if name == "" {
		http.Error(w, "the act needs a member", http.StatusBadRequest)
		return "", false, false
	}
	_, elevated, ok, err := s.led.MemberFacts(req.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return "", false, false
	}
	if !ok {
		http.Error(w, "no member "+name+" in the ledger",
			http.StatusNotFound)
		return "", false, false
	}
	return name, elevated, true
}

// governanceReason reads the body's reason and refuses the blank:
// the assembly's decision is the record, and an act without it is
// not an act.
func governanceReason(
	w http.ResponseWriter, req *http.Request, body *memberapi.Governance,
	what string,
) (string, bool) {
	if !decodeBody(w, req, body,
		"the "+what+" call is one JSON object: reason") {
		return "", false
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		http.Error(w, "the "+what+" call carries its reason — the "+
			"assembly's decision is the record",
			http.StatusBadRequest)
		return "", false
	}
	return reason, true
}

// ---------------------------------------------------------------- elevate

func (s *memberSurface) memberElevateHandler(
	w http.ResponseWriter, req *http.Request, founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	name, elevated, ok := s.governanceMember(w, req)
	if !ok {
		return
	}
	reason, ok := governanceReason(w, req, &memberapi.Governance{}, "elevate")
	if !ok {
		return
	}
	if elevated {
		http.Error(w, name+" is already of the founding cohort — "+
			"the mark is permanent", http.StatusConflict)
		return
	}
	if err := s.led.Elevate(req.Context(), name, reason); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder elevated a member",
		"founder", founder, "member", name)
	writeJSON(w, http.StatusOK,
		memberapi.Elevation{Member: name, Elevated: true})
}

// ---------------------------------------------------------- opt-out / opt-in

func (s *memberSurface) memberOptOutHandler(
	w http.ResponseWriter, req *http.Request, founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	name, _, ok := s.governanceMember(w, req)
	if !ok {
		return
	}
	reason, ok := governanceReason(w, req, &memberapi.Governance{}, "opt-out")
	if !ok {
		return
	}
	if err := s.led.SetSweepOptOut(
		req.Context(), name, reason,
	); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder exempted a member from the sweep",
		"founder", founder, "member", name)
	writeJSON(w, http.StatusOK,
		memberapi.Exemption{Member: name, Exempt: true})
}

func (s *memberSurface) memberOptInHandler(
	w http.ResponseWriter, req *http.Request, founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	name, _, ok := s.governanceMember(w, req)
	if !ok {
		return
	}
	reason, ok := governanceReason(w, req, &memberapi.Governance{}, "opt-in")
	if !ok {
		return
	}
	// The clear of nothing is a typo, not a decision: the
	// pre-check answers the common case 409. Two concurrent clears
	// race past the check and the loser's refusal rides the wire as
	// a 500 — the store deletes then counts in one transaction, so
	// the outcome stays safe either way.
	exempt, err := s.led.SweepOptOuts(req.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !slices.Contains(exempt, name) {
		http.Error(w, name+" is not opted out — nothing to clear",
			http.StatusConflict)
		return
	}
	if err := s.led.ClearSweepOptOut(req.Context(), name, reason); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder ended a member's sweep exemption",
		"founder", founder, "member", name)
	writeJSON(w, http.StatusOK,
		memberapi.Exemption{Member: name, Exempt: false})
}

// ---------------------------------------------------------------- draw-cap

func (s *memberSurface) memberDrawCapHandler(
	w http.ResponseWriter, req *http.Request, founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	name, _, ok := s.governanceMember(w, req)
	if !ok {
		return
	}
	var body memberapi.DrawCap
	if !decodeBody(w, req, &body,
		"the draw-cap call is one JSON object: cap, reason") {
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		http.Error(w, "the draw-cap call carries its reason — the "+
			"assembly's decision is the record",
			http.StatusBadRequest)
		return
	}
	if body.Cap == nil {
		http.Error(w, "the draw-cap call states the cap — zero opts "+
			"the member out of draws", http.StatusBadRequest)
		return
	}
	cap := *body.Cap
	if cap < 0 {
		http.Error(w, "a cap is not negative", http.StatusBadRequest)
		return
	}
	if err := s.led.SetDrawCap(req.Context(), name, cap, reason); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder set a member's draw cap",
		"founder", founder, "member", name, "cap", cap)
	writeJSON(w, http.StatusOK,
		memberapi.DrawCapResult{Member: name, Cap: cap})
}

// ---------------------------------------------------------------- gift

func (s *memberSurface) giftHandler(
	w http.ResponseWriter, req *http.Request, founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	var body memberapi.Gift
	if !decodeBody(w, req, &body,
		"the gift call is one JSON object: from, to, groats, "+
			"and optionally note") {
		return
	}
	from, to := strings.TrimSpace(body.From), strings.TrimSpace(body.To)
	if from == "" || to == "" {
		http.Error(w, "the gift needs a giver and a receiver",
			http.StatusBadRequest)
		return
	}
	if from == to {
		http.Error(w,
			"a gift from a member to themselves moves nothing",
			http.StatusBadRequest)
		return
	}
	if body.Groats <= 0 {
		http.Error(w, "a gift's groats are positive",
			http.StatusBadRequest)
		return
	}
	// The note is one line: a newline would break the tab's
	// rendering.
	if strings.ContainsAny(body.Note, "\n\r") {
		http.Error(w, "a gift's note is one line, and this one is not",
			http.StatusBadRequest)
		return
	}
	for _, m := range []string{from, to} {
		if _, _, ok, err := s.led.MemberFacts(req.Context(), m); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		} else if !ok {
			http.Error(w, "no member "+m+" in the ledger",
				http.StatusNotFound)
			return
		}
	}
	id, err := s.led.Gift(
		req.Context(), from, to, body.Groats, body.Note, s.floorDefault,
	)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	reply := memberapi.GiftReply{
		Entry: id, From: from, To: to,
		Groats: body.Groats, Note: body.Note,
	}
	if bal, err := s.led.Balance(req.Context(), from); err == nil {
		reply.FromBalance = &bal
	}
	if bal, err := s.led.Balance(req.Context(), to); err == nil {
		reply.ToBalance = &bal
	}
	s.log.Info("founder recorded a gift", "founder", founder,
		"from", from, "to", to, "groats", body.Groats, "entry", id)
	writeJSON(w, http.StatusOK, reply)
}
