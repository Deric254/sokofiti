package api

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/dericbi/sokofiti/backend/internal/materialize"
)

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// reasonMessages turn internal reason codes into text a seller can act on. Scores, thresholds and
// detector output are deliberately not exposed: they would help someone game the checks.
var reasonMessages = map[string]string{
	"screen_recapture":          "This looks like a photo of a screen. Please photograph the actual item.",
	"possible_screen_recapture": "We want a person to double-check this photo. You can also retake it of the actual item.",
	"category_mismatch":         "We could not confirm the item matches its category. A reviewer will check it, or you can retake the photo.",
	"no_object_detected":        "We could not clearly see an item. Try a closer, well-lit photo.",
	"object_inconclusive":       "We could not clearly identify the item. A reviewer will check it, or you can retake the photo.",
	"low_confidence":            "We could not tell what this item is. Try a clearer photo.",
	"enrichment_unparseable":    "We could not describe this item automatically. A reviewer will check it.",
	"llm_unavailable":           "We could not process this photo right now. Please try again.",
	"llm_refused":               "We could not process this photo. Please try a different photo.",
	"model_runner_unavailable":  "We could not process this photo right now. Please try again.",
}

func captureMessage(status string, reasons []string) string {
	switch status {
	case "verified":
		return "Your photo is verified."
	case "accepted", "pending_enrichment":
		return "We are checking your photo."
	case "enrichment_failed":
		return "We could not process this photo right now. Please take it again."
	}
	if len(reasons) > 0 {
		if m, ok := reasonMessages[reasons[0]]; ok {
			return m
		}
	}
	return "A reviewer will check this photo."
}

// GET /v1/captures/{id} — status, suggested listing details, and what to do next.
func (s *Server) getCapture(w http.ResponseWriter, r *http.Request, p principal) {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		badRequest(w, "invalid capture id")
		return
	}
	c, err := s.Store.CaptureByID(r.Context(), id, p.UserID) // scoped to the owner: others get 404
	if errors.Is(err, materialize.ErrNotFound) {
		notFound(w, "capture not found")
		return
	}
	if err != nil {
		s.Log.Error("read capture", "err", err)
		internalErr(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"capture": c, "message": captureMessage(c.Status, c.Reasons)})
}
