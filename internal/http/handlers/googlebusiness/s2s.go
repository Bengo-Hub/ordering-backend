package googlebusiness

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent"
	"github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
)

// The Business Profile for other services (MarketFlow, 8 December 2026), behind the shared
// service key. Ordering keeps the Google tokens: other services ask ordering, never Google.
//
//	GET /api/v1/s2s/{tenant}/google/status
//	GET /api/v1/s2s/{tenant}/google/reviews?since=RFC3339&page_token=
//	PUT /api/v1/s2s/{tenant}/google/reviews/{reviewId}/reply  {"comment"}
//
// Errors are {"code","error"}: 400 invalid_request, 404 tenant_not_found, 409 not_connected,
// no_location or reconnect (with "status"), 503 not_configured, 503 gbp_not_approved (Google has
// not granted Business Profile API access to the project yet; do not retry), 502 google_error
// (after ordering's own bounded retries).

// S2SStatus is the status answer.
type S2SStatus struct {
	Configured   bool   `json:"configured"`
	Connected    bool   `json:"connected"`
	Status       string `json:"status"` // disconnected, needs_location, connected, reconnect
	PlaceID      string `json:"place_id"`
	LocationID   string `json:"location_id"` // accounts/{a}/locations/{l}
	LocationName string `json:"location_name"`
	ReviewURL    string `json:"review_url"`
}

// S2SReview is one review.
type S2SReview struct {
	ID         string     `json:"id"`
	Stars      int        `json:"stars"` // 1 to 5, 0 when Google gave none
	Text       string     `json:"text"`
	AuthorName string     `json:"author_name"`
	CreateTime string     `json:"create_time"` // RFC 3339, as Google gives it
	UpdateTime string     `json:"update_time"`
	Reply      *S2SReply  `json:"reply"`
}

// S2SReply is the business's reply on a review.
type S2SReply struct {
	Comment    string `json:"comment"`
	UpdateTime string `json:"update_time"`
}

// S2SReviewPage is one page, newest change first.
type S2SReviewPage struct {
	Reviews       []S2SReview `json:"reviews"`
	NextPageToken string      `json:"next_page_token"` // "" when done, or when since was reached
	Total         int         `json:"total"`
	AverageRating float64     `json:"average_rating"`
}

// RegisterS2S mounts the service-key routes on r, which the caller has already put behind the key.
func (h *Handler) RegisterS2S(r chi.Router) {
	r.Get("/status", h.s2sStatus)
	r.Get("/reviews", h.s2sReviews)
	r.Put("/reviews/{reviewId}/reply", h.s2sReply)
	h.registerPresenceS2S(r)
}

func s2sJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func s2sErr(w http.ResponseWriter, status int, code, msg string, extra map[string]any) {
	body := map[string]any{"code": code, "error": msg}
	for k, v := range extra {
		body[k] = v
	}
	s2sJSON(w, status, body)
}

func (h *Handler) s2sTenant(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := h.svc.TenantRef(r.Context(), chi.URLParam(r, "tenant"))
	if ent.IsNotFound(err) {
		s2sErr(w, http.StatusNotFound, "tenant_not_found", "tenant not found", nil)
		return uuid.Nil, false
	}
	if err != nil {
		h.logger.Error("s2s google: tenant", zap.Error(err))
		s2sErr(w, http.StatusInternalServerError, "server_error", "could not read the tenant", nil)
		return uuid.Nil, false
	}
	return id, true
}

// s2sServiceErr maps a service error to the contract above.
func (h *Handler) s2sServiceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, googlebusiness.ErrNotConfigured):
		s2sErr(w, http.StatusServiceUnavailable, "not_configured", "Google integration not configured", nil)
	case googlebusiness.IsNotApproved(err):
		s2sErr(w, http.StatusServiceUnavailable, "gbp_not_approved", "Google has not approved Business Profile access for this project yet", nil)
	case errors.Is(err, googlebusiness.ErrNotConnected):
		s2sErr(w, http.StatusConflict, "not_connected", "the business has not connected its Google Business Profile", map[string]any{"status": "disconnected"})
	case errors.Is(err, googlebusiness.ErrNoLocation):
		s2sErr(w, http.StatusConflict, "no_location", "the business has not chosen its location", map[string]any{"status": "needs_location"})
	case errors.Is(err, googlebusiness.ErrReconnect):
		s2sErr(w, http.StatusConflict, "reconnect", "Google access expired; the business must connect again", map[string]any{"status": "reconnect"})
	case errors.Is(err, googlebusiness.ErrForeignReview):
		s2sErr(w, http.StatusBadRequest, "invalid_request", "that review is not on the chosen location", nil)
	default:
		h.logger.Error("s2s google", zap.Error(err))
		s2sErr(w, http.StatusBadGateway, "google_error", "Google did not answer", nil)
	}
}

func (h *Handler) s2sStatus(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	st, err := h.svc.GetStatus(r.Context(), tid, nil)
	if err != nil {
		h.s2sServiceErr(w, err)
		return
	}
	s2sJSON(w, http.StatusOK, S2SStatus{Configured: st.Configured, Connected: st.Connected, Status: st.Status,
		PlaceID: st.PlaceID, LocationID: st.LocationID, LocationName: st.LocationName, ReviewURL: st.ReviewLink.ReviewURL})
}

var starWords = map[string]int{"ONE": 1, "TWO": 2, "THREE": 3, "FOUR": 4, "FIVE": 5}

func (h *Handler) s2sReviews(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	var since time.Time
	if v := strings.TrimSpace(r.URL.Query().Get("since")); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s2sErr(w, http.StatusBadRequest, "invalid_request", "since must be an RFC 3339 time", nil)
			return
		}
		since = t
	}
	page, err := h.svc.GetReviews(r.Context(), tid, nil, r.URL.Query().Get("page_token"))
	if err != nil {
		h.s2sServiceErr(w, err)
		return
	}
	out := S2SReviewPage{Reviews: []S2SReview{}, NextPageToken: page.NextPageToken, Total: page.TotalReviewCount, AverageRating: page.AverageRating}
	for _, rv := range page.Reviews {
		// Google lists by update time, newest first: past since, the rest is older too.
		if !since.IsZero() {
			if t, perr := time.Parse(time.RFC3339, rv.UpdateTime); perr == nil && t.Before(since) {
				out.NextPageToken = ""
				break
			}
		}
		item := S2SReview{ID: rv.ReviewID, Stars: starWords[rv.StarRating], Text: rv.Comment, AuthorName: rv.Reviewer.DisplayName,
			CreateTime: rv.CreateTime, UpdateTime: rv.UpdateTime}
		if rv.ReviewReply != nil {
			item.Reply = &S2SReply{Comment: rv.ReviewReply.Comment, UpdateTime: rv.ReviewReply.UpdateTime}
		}
		out.Reviews = append(out.Reviews, item)
	}
	s2sJSON(w, http.StatusOK, out)
}

func (h *Handler) s2sReply(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	var req replyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Comment) == "" {
		s2sErr(w, http.StatusBadRequest, "invalid_request", "comment is required", nil)
		return
	}
	if len(req.Comment) > maxReplyLength {
		s2sErr(w, http.StatusBadRequest, "invalid_request", "reply is too long (4096 characters at most)", nil)
		return
	}
	if err := h.svc.Reply(r.Context(), tid, nil, chi.URLParam(r, "reviewId"), req.Comment); err != nil {
		h.s2sServiceErr(w, err)
		return
	}
	s2sJSON(w, http.StatusOK, map[string]string{"status": "replied"})
}
