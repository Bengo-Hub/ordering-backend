package googlebusiness

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
)

// maxPushBody bounds a Pub/Sub push body; a review notification is a few hundred bytes.
const maxPushBody = 64 << 10

// WithPushVerifier opens the Pub/Sub push endpoint. A nil verifier keeps it closed (404).
func (h *Handler) WithPushVerifier(v *googlebusiness.PushVerifier) *Handler {
	h.push = v
	return h
}

// pushEnvelope is the body Pub/Sub posts to a push endpoint.
type pushEnvelope struct {
	Message struct {
		Data      string `json:"data"`
		MessageID string `json:"messageId"`
	} `json:"message"`
	Subscription string `json:"subscription"`
}

// PubSubPush receives Google's new-review notifications from the Pub/Sub push subscription.
// A 2xx tells Pub/Sub the message is done; a 5xx makes it deliver the message again. A body
// that can never succeed is acknowledged so it does not retry forever.
// @Summary Google review notification (Pub/Sub push)
// @Tags Integrations
// @Accept json
// @Success 204
// @Failure 401 {object} map[string]string
// @Router /api/v1/integrations/google/pubsub [post]
func (h *Handler) PubSubPush(w http.ResponseWriter, r *http.Request) {
	if h.push == nil || h.svc == nil || !h.svc.PubSubEnabled() {
		http.NotFound(w, r)
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if err := h.push.Verify(r.Context(), bearer); err != nil {
		h.logger.Warn("google pubsub push refused", zap.Error(err))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var env pushEnvelope
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPushBody)).Decode(&env); err != nil {
		h.logger.Warn("google pubsub push: bad body", zap.Error(err))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	n, err := googlebusiness.DecodePushData(env.Message.Data)
	if err != nil {
		h.logger.Warn("google pubsub push: bad data", zap.String("message_id", env.Message.MessageID), zap.Error(err))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := h.svc.HandleNotification(r.Context(), n); err != nil {
		if !errors.Is(err, googlebusiness.ErrNotifyFailed) {
			h.logger.Error("google pubsub push failed", zap.String("message_id", env.Message.MessageID), zap.Error(err))
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
