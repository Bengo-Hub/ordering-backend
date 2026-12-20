// Package googlebusiness is what is left of ordering's Google Business Profile routes after the
// move to MarketFlow (owner, 20 December 2026): the one-off export MarketFlow's gbp-import reads.
// Connect, locations, reviews, replies, the Pub/Sub push and the service-key presence routes now
// live in marketflow-api. This package and the module go by 10 January 2027.
package googlebusiness

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
)

// Handler serves the export.
type Handler struct {
	logger *zap.Logger
	svc    *googlebusiness.Service
}

// NewHandler creates the handler.
func NewHandler(logger *zap.Logger, svc *googlebusiness.Service) *Handler {
	return &Handler{logger: logger.Named("googlebusiness.handler"), svc: svc}
}

// RegisterExport mounts GET /export on r, which the caller has already put behind the service key.
func (h *Handler) RegisterExport(r chi.Router) {
	r.Get("/export", h.Export)
}

// Export returns every Business Profile connection with its tokens, the Google client they were
// issued to and the review links businesses pasted, for MarketFlow's one-off import. The service
// key guards it and it is reached only on the internal network; the answer is never cached.
// @Summary Business Profile handover to MarketFlow (service key)
// @Tags GoogleBusiness
// @Produce json
// @Success 200 {object} googlebusiness.Export
// @Router /s2s/google-business/export [get]
func (h *Handler) Export(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Export(r.Context())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		h.logger.Error("google business export failed", zap.Error(err))
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "export_failed", "error": "export not read"})
		return
	}
	h.logger.Info("google business export read", zap.Int("connections", len(out.Connections)),
		zap.Int("review_links", len(out.ReviewLinks)), zap.Int("skipped", len(out.Skipped)))
	_ = json.NewEncoder(w).Encode(out)
}
