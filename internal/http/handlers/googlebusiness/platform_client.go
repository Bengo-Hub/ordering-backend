package googlebusiness

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	handlers "github.com/bengobox/ordering-backend/internal/http/handlers"
	identityhandler "github.com/bengobox/ordering-backend/internal/http/handlers/identity"
	"github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
)

// RegisterPlatform mounts the platform's Google client under the tenant router, for platform
// owners only. The secret is write-only.
func (h *Handler) RegisterPlatform(r chi.Router, auth *identityhandler.Authenticator) {
	r.Route("/admin/google-client", func(g chi.Router) {
		g.Use(auth.RequirePlatformOwner)
		g.Get("/", h.GetPlatformClient)
		g.Put("/", h.PutPlatformClient)
	})
}

// GetPlatformClient reports the Google client in use, without its secret.
// GET /api/v1/{tenant}/admin/google-client
func (h *Handler) GetPlatformClient(w http.ResponseWriter, _ *http.Request) {
	handlers.RespondJSON(w, http.StatusOK, h.svc.PlatformClient())
}

// PutPlatformClient saves the Google client. An empty client_secret keeps the saved one.
// PUT /api/v1/{tenant}/admin/google-client {client_id, client_secret, redirect_url}
func (h *Handler) PutPlatformClient(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RedirectURL  string `json:"redirect_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	err := h.svc.SavePlatformClient(r.Context(), in.ClientID, in.ClientSecret, in.RedirectURL)
	switch {
	case err == nil:
		h.logger.Info("platform google client saved")
		handlers.RespondJSON(w, http.StatusOK, h.svc.PlatformClient())
	case errors.Is(err, googlebusiness.ErrInvalidInput):
		handlers.RespondError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, googlebusiness.ErrNoEncryptionKey):
		handlers.RespondError(w, http.StatusConflict, err.Error())
	default:
		h.logger.Error("platform google client not saved", zap.Error(err))
		handlers.RespondError(w, http.StatusInternalServerError, "failed to save the Google client")
	}
}
