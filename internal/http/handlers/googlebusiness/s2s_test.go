package googlebusiness

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	gb "github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
)

// The error contract MarketFlow decodes: an unapproved project is 503 gbp_not_approved (no
// retry), a missing or expired connection 409 with its status, anything else 502.
func TestS2SErrorContract(t *testing.T) {
	h := &Handler{logger: zap.NewNop()}
	cases := []struct {
		err    error
		status int
		code   string
		state  string
	}{
		{&gb.APIError{StatusCode: 429, Status: "RESOURCE_EXHAUSTED", Message: "Quota exceeded for quota metric 'Requests' and limit 'Requests per minute' of service 'mybusinessaccountmanagement.googleapis.com' (limit: 0)"}, 503, "gbp_not_approved", ""},
		{&gb.APIError{StatusCode: 403, Status: "SERVICE_DISABLED", Message: "My Business API has not been used in project 123"}, 503, "gbp_not_approved", ""},
		{fmt.Errorf("list: %w", gb.ErrNotConnected), 409, "not_connected", "disconnected"},
		{gb.ErrNoLocation, 409, "no_location", "needs_location"},
		{gb.ErrReconnect, 409, "reconnect", "reconnect"},
		{gb.ErrNotConfigured, 503, "not_configured", ""},
		{&gb.APIError{StatusCode: 500, Message: "backend error"}, 502, "google_error", ""},
		{errors.New("boom"), 502, "google_error", ""},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.s2sServiceErr(rec, c.err)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.status || body["code"] != c.code {
			t.Errorf("%v: got %d %v, want %d %s", c.err, rec.Code, body["code"], c.status, c.code)
		}
		if c.state != "" && body["status"] != c.state {
			t.Errorf("%v: status %v, want %s", c.err, body["status"], c.state)
		}
	}
}

func TestIsNotApprovedLeavesOrdinaryLimitsAlone(t *testing.T) {
	busy := &gb.APIError{StatusCode: http.StatusTooManyRequests, Status: "RESOURCE_EXHAUSTED", Message: "Quota exceeded for quota metric 'Requests' and limit 'Requests per minute' (limit: 300)"}
	if gb.IsNotApproved(busy) {
		t.Fatal("an ordinary rate limit is not the approval case")
	}
	if gb.IsNotApproved(&gb.APIError{StatusCode: 403, Status: "PERMISSION_DENIED", Message: "The caller does not have permission"}) {
		t.Fatal("a plain permission refusal is not the approval case")
	}
}
