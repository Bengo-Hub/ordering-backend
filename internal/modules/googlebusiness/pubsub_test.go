package googlebusiness

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const testAudience = "https://orderingapi.example.com/api/v1/integrations/google/pubsub"
const testSA = "gbp-push@example-project.iam.gserviceaccount.com"

func testVerifier(t *testing.T) (*PushVerifier, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": "k1", "kty": "RSA", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(srv.Close)
	v := NewPushVerifier(testAudience, testSA)
	v.certsURL = srv.URL
	return v, key
}

func signPush(t *testing.T, key *rsa.PrivateKey, kid string, mutate func(c jwt.MapClaims)) string {
	t.Helper()
	c := jwt.MapClaims{
		"iss": "https://accounts.google.com", "aud": testAudience,
		"email": testSA, "email_verified": true,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	if mutate != nil {
		mutate(c)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Only a Google-signed token for our audience and push service account opens the endpoint.
func TestPushVerifier(t *testing.T) {
	v, key := testVerifier(t)
	ctx := context.Background()
	if err := v.Verify(ctx, signPush(t, key, "k1", nil)); err != nil {
		t.Fatalf("valid token refused: %v", err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	cases := map[string]string{
		"wrong audience": signPush(t, key, "k1", func(c jwt.MapClaims) { c["aud"] = "https://evil.example" }),
		"wrong account":  signPush(t, key, "k1", func(c jwt.MapClaims) { c["email"] = "x@evil.example" }),
		"unverified":     signPush(t, key, "k1", func(c jwt.MapClaims) { c["email_verified"] = false }),
		"wrong issuer":   signPush(t, key, "k1", func(c jwt.MapClaims) { c["iss"] = "https://evil.example" }),
		"expired":        signPush(t, key, "k1", func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }),
		"no expiry":      signPush(t, key, "k1", func(c jwt.MapClaims) { delete(c, "exp") }),
		"foreign key":    signPush(t, other, "k1", nil),
		"unknown kid":    signPush(t, key, "k2", nil),
		"garbage":        "not-a-token",
	}
	for name, tok := range cases {
		if err := v.Verify(ctx, tok); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if NewPushVerifier("", testSA) != nil || NewPushVerifier(testAudience, " ") != nil {
		t.Fatal("a partial setup must keep the endpoint closed")
	}
}

func TestDecodePushData(t *testing.T) {
	raw := `{"type":"NEW_REVIEW","location":"accounts/1/locations/2","review":"accounts/1/locations/2/reviews/3"}`
	n, err := DecodePushData(base64.StdEncoding.EncodeToString([]byte(raw)))
	if err != nil || n.Type != "NEW_REVIEW" || n.Review != "accounts/1/locations/2/reviews/3" {
		t.Fatalf("got %+v, %v", n, err)
	}
	if _, err := DecodePushData("%%%"); err == nil {
		t.Fatal("bad base64 accepted")
	}
}

func TestAccountOf(t *testing.T) {
	if got := accountOf("accounts/123/locations/456"); got != "accounts/123" {
		t.Fatalf("got %q", got)
	}
	if got := accountOf("locations/456"); got != "" {
		t.Fatalf("got %q", got)
	}
}

// A review on a connected location reaches the notifier once per connected tenant, even when
// the review text cannot be read; other types, other locations and disconnected rows do not.
func TestHandleNotification(t *testing.T) {
	client := ssoTestClient(t)
	ctx := context.Background()
	loc := "accounts/1/locations/2"
	mk := func(status, location string) uuid.UUID {
		tid := uuid.New()
		if err := client.Tenant.Create().SetID(tid).SetName("T " + tid.String()[:4]).SetSlug("t-" + tid.String()[:8]).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if err := client.GoogleBusinessConnection.Create().SetTenantID(tid).SetAccountID("accounts/1").
			SetLocationID(location).SetLocationName("Urban Loft").SetPlaceID("ChIJ_test").
			SetEncryptedTokens("not-decodable").SetStatus(status).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		return tid
	}
	connected := mk(statusConnected, loc)
	mk(statusReconnect, loc)
	mk(statusConnected, "accounts/1/locations/9")

	svc := NewService(client, OAuthConfig{}, "", zap.NewNop(), NewKeyProvider(client))
	var got []uuid.UUID
	var data map[string]any
	svc.SetReviewNotifier(func(_ context.Context, tid, _ uuid.UUID, d map[string]any) error {
		got = append(got, tid)
		data = d
		return nil
	})
	review := loc + "/reviews/abc"
	if err := svc.HandleNotification(ctx, Notification{Type: "NEW_REVIEW", Location: loc, Review: review}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != connected {
		t.Fatalf("notified %v, want only %v", got, connected)
	}
	if data["review_name"] != review || data["place_id"] != "ChIJ_test" || data["notification_type"] != "NEW_REVIEW" {
		t.Fatalf("data %v", data)
	}

	got = nil
	_ = svc.HandleNotification(ctx, Notification{Type: "GOOGLE_UPDATE", Location: loc, Review: review})
	_ = svc.HandleNotification(ctx, Notification{Type: "NEW_REVIEW", Location: loc, Review: "accounts/1/locations/9/reviews/x"})
	if len(got) != 0 {
		t.Fatalf("unexpected notifications %v", got)
	}

	svc.SetReviewNotifier(func(context.Context, uuid.UUID, uuid.UUID, map[string]any) error { return errors.New("nats down") })
	if err := svc.HandleNotification(ctx, Notification{Type: "UPDATED_REVIEW", Location: loc, Review: review}); !errors.Is(err, ErrNotifyFailed) {
		t.Fatalf("a failed publish must ask Pub/Sub to retry, got %v", err)
	}
}
