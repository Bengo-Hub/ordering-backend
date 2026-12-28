package orderinghandler

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/http/handlers"
	identityhandler "github.com/bengobox/ordering-backend/internal/http/handlers/identity"
	"github.com/bengobox/ordering-backend/internal/modules/identity"
	"github.com/bengobox/ordering-backend/internal/modules/yearrecap"
	"github.com/bengobox/ordering-backend/internal/platform/subscriptions"
)

// SetRecap turns on the Year in Review routes.
func (h *OrderHandler) SetRecap(svc *yearrecap.Service) {
	h.recap = svc
}

// registerRecap mounts the Year in Review routes. The owner's and managers' recap needs
// analytics view and the year_recap feature (on every plan; gating-exempt callers pass). The
// customer recap is for MarketFlow only, behind the shared service key.
func (h *OrderHandler) registerRecap(r chi.Router, auth *identityhandler.Authenticator) {
	r.Route("/admin/recap", func(rr chi.Router) {
		rr.Use(auth.RequireAuth)
		rr.Use(auth.RequirePermissions(identity.PermissionAnalyticsView))
		rr.Use(subscriptions.RequireFeature("year_recap"))
		rr.Get("/", h.GetBusinessRecap)
		rr.Get("/launcher", h.GetRecapLauncher)
		rr.Post("/refresh", h.RefreshRecap)
	})
	r.Route("/s2s/recap", func(s2s chi.Router) {
		s2s.Use(requireServiceKey(h.serviceKey))
		s2s.Get("/customer", h.GetCustomerRecap)
		s2s.Get("/business", h.GetBusinessRecapS2S)
	})
}

// GetBusinessRecapS2S returns the business's online year for MarketFlow's combined business
// page: the same recap (and Redis entry) as /admin/recap. 204 when the year is not open.
// MarketFlow checks the reader's permission on its side.
// @Summary Business Year in Review (S2S)
// @Tags S2S
// @Produce json
// @Param X-API-Key header string true "Internal service key"
// @Param year query int true "Recap year"
// @Success 200 {object} object "The shared recap shape (httpware/recap.Recap)"
// @Success 204 "The year is not open"
// @Router /s2s/recap/business [get]
func (h *OrderHandler) GetBusinessRecapS2S(w http.ResponseWriter, r *http.Request) {
	tenantID, err := getTenantID(r)
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid tenant")
		return
	}
	year, err := strconv.Atoi(r.URL.Query().Get("year"))
	if err != nil || year < 2000 || year > 9999 {
		handlers.RespondError(w, http.StatusBadRequest, "a valid year is required")
		return
	}
	out, err := h.recap.Business(r.Context(), tenantID, year)
	if err != nil {
		h.log.Error("business recap for MarketFlow failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		handlers.RespondError(w, http.StatusInternalServerError, "the business recap could not be computed")
		return
	}
	if out == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	handlers.RespondJSON(w, http.StatusOK, out)
}

// recapYear reads ?year=, defaulting to the year the launcher promotes, else the current year.
func (h *OrderHandler) recapYear(r *http.Request, tenantID uuid.UUID, raw string) (int, bool) {
	if raw == "" {
		st := h.recap.Settings(r.Context(), tenantID)
		if y, ok := st.LauncherYear(time.Now()); ok {
			return y, true
		}
		return st.CurrentYear(time.Now()), true
	}
	y, err := strconv.Atoi(raw)
	return y, err == nil && y >= 2000 && y <= 9999
}

// GetBusinessRecap returns the business's online year.
// @Summary Year in Review (admin)
// @Description The business's online year in the shared recap shape, or null when that year is not open yet.
// @Tags Admin Orders
// @Produce json
// @Param year query int false "Recap year (defaults to the year in season)"
// @Param scope query string false "business (the only scope here)"
// @Success 200 {object} object "The shared recap shape (httpware/recap.Recap)"
// @Router /admin/recap [get]
func (h *OrderHandler) GetBusinessRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, err := getTenantID(r)
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid tenant")
		return
	}
	if scope := r.URL.Query().Get("scope"); scope != "" && scope != "business" {
		handlers.RespondError(w, http.StatusBadRequest, "ordering has a business recap only")
		return
	}
	year, ok := h.recapYear(r, tenantID, r.URL.Query().Get("year"))
	if !ok {
		handlers.RespondError(w, http.StatusBadRequest, "invalid year")
		return
	}
	out, err := h.recap.Business(r.Context(), tenantID, year)
	if err != nil {
		h.log.Error("year recap failed", zap.String("tenant_id", tenantID.String()), zap.Int("year", year), zap.Error(err))
		handlers.RespondError(w, http.StatusInternalServerError, "the year recap could not be computed")
		return
	}
	handlers.RespondJSON(w, http.StatusOK, out)
}

// GetRecapLauncher returns the recap the dashboard banner promotes now, or null outside the season.
// @Summary Year in Review launcher (admin)
// @Tags Admin Orders
// @Produce json
// @Success 200 {object} object "The shared recap shape (httpware/recap.Recap)"
// @Router /admin/recap/launcher [get]
func (h *OrderHandler) GetRecapLauncher(w http.ResponseWriter, r *http.Request) {
	tenantID, err := getTenantID(r)
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid tenant")
		return
	}
	out, err := h.recap.Launcher(r.Context(), tenantID)
	if err != nil {
		h.log.Error("year recap launcher failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		handlers.RespondError(w, http.StatusInternalServerError, "the year recap could not be computed")
		return
	}
	handlers.RespondJSON(w, http.StatusOK, out)
}

// RefreshRecap drops the cached recap so the next read computes it again (202), or answers
// 429 with Retry-After inside the refresh cooldown.
// @Summary Recompute the Year in Review (admin)
// @Tags Admin Orders
// @Accept json
// @Param body body object true "{year}"
// @Success 202 {object} map[string]string
// @Failure 429 {object} handlers.ErrorResponse
// @Router /admin/recap/refresh [post]
func (h *OrderHandler) RefreshRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, err := getTenantID(r)
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid tenant")
		return
	}
	var body struct {
		Year  int    `json:"year"`
		Scope string `json:"scope"`
	}
	if err := handlers.DecodeJSON(r, &body); err != nil || body.Year < 2000 || body.Year > 9999 {
		handlers.RespondError(w, http.StatusBadRequest, "a valid year is required")
		return
	}
	if body.Scope != "" && body.Scope != "business" {
		handlers.RespondError(w, http.StatusBadRequest, "ordering has a business recap only")
		return
	}
	wait, err := h.recap.Refresh(r.Context(), tenantID, body.Year)
	if errors.Is(err, yearrecap.ErrRefreshTooSoon) {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		handlers.RespondError(w, http.StatusTooManyRequests, "the recap was refreshed a moment ago; try again shortly")
		return
	}
	if err != nil {
		handlers.RespondError(w, http.StatusInternalServerError, "the recap could not be refreshed")
		return
	}
	handlers.RespondJSON(w, http.StatusAccepted, map[string]string{"status": "computing"})
}

// GetCustomerRecap returns one CRM contact's online orders for the year, for MarketFlow's
// customer recap. 204 when the year is not open, or the contact has fewer orders than the
// tenant's min_customer_visits. It names nobody but the contact.
// @Summary Customer Year in Review (S2S)
// @Tags S2S
// @Produce json
// @Param X-API-Key header string true "Internal service key"
// @Param crm_contact_id query string true "MarketFlow contact id"
// @Param year query int true "Recap year"
// @Success 200 {object} object "The shared recap shape (httpware/recap.Recap)"
// @Success 204 "No recap for this contact"
// @Router /s2s/recap/customer [get]
func (h *OrderHandler) GetCustomerRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, err := getTenantID(r)
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid tenant")
		return
	}
	contactID, err := uuid.Parse(r.URL.Query().Get("crm_contact_id"))
	if err != nil || contactID == uuid.Nil {
		handlers.RespondError(w, http.StatusBadRequest, "crm_contact_id is required")
		return
	}
	year, err := strconv.Atoi(r.URL.Query().Get("year"))
	if err != nil || year < 2000 || year > 9999 {
		handlers.RespondError(w, http.StatusBadRequest, "a valid year is required")
		return
	}
	out, err := h.recap.Customer(r.Context(), tenantID, contactID, year)
	if err != nil {
		h.log.Error("customer recap failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		handlers.RespondError(w, http.StatusInternalServerError, "the customer recap could not be computed")
		return
	}
	if out == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	handlers.RespondJSON(w, http.StatusOK, out)
}
