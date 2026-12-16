package googlebusiness

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
)

// The rest of the Business Profile for MarketFlow's presence work (Phase 7, 8 December 2026),
// on the same service-key router and error contract as status and reviews:
//
//	GET    /location                       Location details (Business Information v1 shape)
//	PATCH  /location                       {description?, regular_hours?, primary_phone?, website_uri?, special_hours?, services?}
//	POST   /posts                          {topic_type, summary, media_url, cta, offer, event}
//	GET    /posts?page_token=              {localPosts, nextPageToken}
//	DELETE /posts/{postId}
//	POST   /photos                         {source_url, category, description}
//	GET    /photos?page_token=             {mediaItems, totalMediaItemCount, nextPageToken}
//	GET    /performance?from=&to=&metrics= {metrics: {METRIC: [{date, value}]}}
//	GET    /keywords?from=&to=&page_token= {keywords: [{keyword, value, below_threshold}], next_page_token}
//
// An input error is 400 invalid_request with the reason.

func (h *Handler) registerPresenceS2S(r chi.Router) {
	r.Get("/location", h.s2sLocation)
	r.Patch("/location", h.s2sUpdateLocation)
	r.Post("/posts", h.s2sCreatePost)
	r.Get("/posts", h.s2sListPosts)
	r.Delete("/posts/{postId}", h.s2sDeletePost)
	r.Post("/photos", h.s2sAddPhoto)
	r.Get("/photos", h.s2sListPhotos)
	r.Get("/performance", h.s2sPerformance)
	r.Get("/keywords", h.s2sKeywords)
}

// s2sFail sends an input error as 400 and everything else through the shared contract.
func (h *Handler) s2sFail(w http.ResponseWriter, err error) {
	if errors.Is(err, googlebusiness.ErrInvalidInput) {
		s2sErr(w, http.StatusBadRequest, "invalid_request", strings.TrimPrefix(err.Error(), googlebusiness.ErrInvalidInput.Error()+": "), nil)
		return
	}
	h.s2sServiceErr(w, err)
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v); err != nil {
		s2sErr(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return false
	}
	return true
}

func (h *Handler) s2sLocation(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	loc, err := h.svc.LocationDetails(r.Context(), tid)
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	s2sJSON(w, http.StatusOK, loc)
}

func (h *Handler) s2sUpdateLocation(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	var in googlebusiness.LocationUpdate
	if !decodeBody(w, r, &in) {
		return
	}
	loc, err := h.svc.UpdateLocation(r.Context(), tid, in)
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	s2sJSON(w, http.StatusOK, loc)
}

func (h *Handler) s2sCreatePost(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	var in googlebusiness.PostInput
	if !decodeBody(w, r, &in) {
		return
	}
	post, err := h.svc.CreatePost(r.Context(), tid, in)
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	s2sJSON(w, http.StatusCreated, post)
}

func (h *Handler) s2sListPosts(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	page, err := h.svc.ListPosts(r.Context(), tid, r.URL.Query().Get("page_token"))
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	if page.LocalPosts == nil {
		page.LocalPosts = []googlebusiness.LocalPost{}
	}
	s2sJSON(w, http.StatusOK, page)
}

func (h *Handler) s2sDeletePost(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeletePost(r.Context(), tid, chi.URLParam(r, "postId")); err != nil {
		h.s2sFail(w, err)
		return
	}
	s2sJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (h *Handler) s2sAddPhoto(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	var in struct {
		SourceURL   string `json:"source_url"`
		Category    string `json:"category"`
		Description string `json:"description"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	item, err := h.svc.AddPhoto(r.Context(), tid, in.SourceURL, in.Category, in.Description)
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	s2sJSON(w, http.StatusCreated, item)
}

func (h *Handler) s2sListPhotos(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	page, err := h.svc.ListPhotos(r.Context(), tid, r.URL.Query().Get("page_token"))
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	if page.MediaItems == nil {
		page.MediaItems = []googlebusiness.MediaItem{}
	}
	s2sJSON(w, http.StatusOK, page)
}

// dayRange reads ?from=&to= as YYYY-MM-DD, defaulting to the last 28 days.
func dayRange(r *http.Request) (time.Time, time.Time, error) {
	to := time.Now().UTC().Truncate(24 * time.Hour)
	from := to.AddDate(0, 0, -27)
	var err error
	if v := r.URL.Query().Get("from"); v != "" {
		if from, err = time.Parse("2006-01-02", v); err != nil {
			return from, to, err
		}
	}
	if v := r.URL.Query().Get("to"); v != "" {
		if to, err = time.Parse("2006-01-02", v); err != nil {
			return from, to, err
		}
	}
	return from, to, nil
}

func (h *Handler) s2sPerformance(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	from, to, err := dayRange(r)
	if err != nil {
		s2sErr(w, http.StatusBadRequest, "invalid_request", "from and to are dates like 2026-12-01", nil)
		return
	}
	var metrics []string
	if v := strings.TrimSpace(r.URL.Query().Get("metrics")); v != "" {
		metrics = strings.Split(v, ",")
	}
	m, err := h.svc.Performance(r.Context(), tid, metrics, from, to)
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	s2sJSON(w, http.StatusOK, map[string]any{"from": from.Format("2006-01-02"), "to": to.Format("2006-01-02"), "metrics": m})
}

func (h *Handler) s2sKeywords(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.s2sTenant(w, r)
	if !ok {
		return
	}
	from, to, err := dayRange(r)
	if err != nil {
		s2sErr(w, http.StatusBadRequest, "invalid_request", "from and to are dates like 2026-12-01", nil)
		return
	}
	page, err := h.svc.SearchKeywords(r.Context(), tid, from, to, r.URL.Query().Get("page_token"))
	if err != nil {
		h.s2sFail(w, err)
		return
	}
	s2sJSON(w, http.StatusOK, page)
}
