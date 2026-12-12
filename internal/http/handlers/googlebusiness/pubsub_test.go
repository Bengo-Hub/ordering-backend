package googlebusiness

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
)

func pushRouter(h *Handler) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/v1", func(v1 chi.Router) { h.RegisterPublicCallback(v1) })
	return r
}

// The push endpoint is closed until review notifications are set up, and refuses a push
// without a Google token once they are.
func TestPubSubPushGate(t *testing.T) {
	svc := googlebusiness.NewService(nil, googlebusiness.OAuthConfig{}, "", zap.NewNop(), nil)
	post := func(h http.Handler, auth string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/integrations/google/pubsub", strings.NewReader(`{}`))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(pushRouter(NewHandler(zap.NewNop(), svc)), "Bearer x"); code != http.StatusNotFound {
		t.Fatalf("closed endpoint answered %d", code)
	}
	svc.WithPubSub("projects/p/topics/t")
	h := NewHandler(zap.NewNop(), svc).WithPushVerifier(
		googlebusiness.NewPushVerifier("https://api.example.com/api/v1/integrations/google/pubsub", "sa@p.iam.gserviceaccount.com"))
	if code := post(pushRouter(h), ""); code != http.StatusUnauthorized {
		t.Fatalf("no token answered %d", code)
	}
}
