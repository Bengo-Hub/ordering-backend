package googlebusiness

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent/googlebusinessconnection"
)

// New Google reviews reach us as Pub/Sub pushes instead of a poll (owner, webhooks over
// polling). The flow, all switched off until GOOGLE_GBP_PUBSUB_TOPIC is set:
//
//  1. When a business picks its location, ordering asks Google to post that account's new
//     and updated reviews to the platform's Pub/Sub topic.
//  2. A push subscription on that topic calls POST /api/v1/integrations/google/pubsub with a
//     Google-signed OIDC token, which PushVerifier checks.
//  3. HandleNotification finds every connection on that location, reads the review with the
//     tenant's token and hands it to the notifier, which writes an
//     ordering.google_review.received event for MarketFlow and the other apps.

// ReviewNotifier publishes one received review for a tenant.
type ReviewNotifier func(ctx context.Context, tenantID, connectionID uuid.UUID, data map[string]any) error

// WithPubSub sets the topic Google posts review notifications to. Empty keeps it off.
func (s *Service) WithPubSub(topic string) *Service {
	s.pubsubTopic = strings.TrimSpace(topic)
	return s
}

// SetReviewNotifier wires the event publisher, which starts after the service.
func (s *Service) SetReviewNotifier(n ReviewNotifier) { s.notifier = n }

// PubSubEnabled reports whether review notifications are switched on.
func (s *Service) PubSubEnabled() bool { return s.pubsubTopic != "" }

// subscribeNewReviews points the connection's account at the topic. A failure is logged, not
// returned: the location is saved either way, and the next location pick tries again.
func (s *Service) subscribeNewReviews(ctx context.Context, tenantID uuid.UUID, outletID *uuid.UUID) {
	if !s.PubSubEnabled() {
		return
	}
	conn, tok, err := s.validToken(ctx, tenantID, outletID)
	if err != nil {
		s.logger.Warn("google review notifications: no token", zap.Error(err))
		return
	}
	account := accountOf(conn.LocationID)
	if account == "" {
		account = conn.AccountID
	}
	if account == "" {
		return
	}
	if err := NewClient(tok.AccessToken).UpdateNotificationSetting(ctx, account, s.pubsubTopic); err != nil {
		s.logger.Warn("google review notifications: subscribe failed",
			zap.String("tenant_id", tenantID.String()), zap.Error(err))
	}
}

// accountOf returns "accounts/{id}" from "accounts/{id}/locations/{id}".
func accountOf(location string) string {
	parts := strings.Split(strings.Trim(location, "/"), "/")
	if len(parts) >= 2 && parts[0] == "accounts" && parts[1] != "" {
		return parts[0] + "/" + parts[1]
	}
	return ""
}

// Notification is the JSON Google puts in the Pub/Sub message data.
type Notification struct {
	Type     string `json:"type"`     // NEW_REVIEW, UPDATED_REVIEW, ...
	Location string `json:"location"` // accounts/{a}/locations/{l}
	Review   string `json:"review"`   // accounts/{a}/locations/{l}/reviews/{r}
}

// ErrNotifyFailed means a review could not be handed on and Pub/Sub should deliver it again.
var ErrNotifyFailed = errors.New("review notification not delivered")

// HandleNotification hands a review notification to the notifier for every tenant connected
// to that location. Other notification types, unknown locations and an unwired notifier are
// acknowledged and dropped. It returns ErrNotifyFailed when a publish failed, so the push is
// answered with an error and Pub/Sub retries.
func (s *Service) HandleNotification(ctx context.Context, n Notification) error {
	if n.Type != "NEW_REVIEW" && n.Type != "UPDATED_REVIEW" {
		return nil
	}
	location := strings.Trim(n.Location, "/")
	if location == "" || !strings.HasPrefix(strings.Trim(n.Review, "/"), location+"/reviews/") {
		return nil
	}
	if s.notifier == nil || s.client == nil {
		return nil
	}
	conns, err := s.client.GoogleBusinessConnection.Query().
		Where(googlebusinessconnection.LocationID(location),
			googlebusinessconnection.StatusEQ(statusConnected)).
		All(ctx)
	if err != nil {
		return fmt.Errorf("find connections: %w", err)
	}
	failed := false
	for _, conn := range conns {
		data := map[string]any{
			"notification_type": n.Type,
			"review_name":       strings.Trim(n.Review, "/"),
			"location":          location,
			"location_name":     conn.LocationName,
			"place_id":          conn.PlaceID,
		}
		// The review text is a bonus: a token or API hiccup still sends the event.
		if _, tok, err := s.validToken(ctx, conn.TenantID, conn.OutletID); err == nil {
			if r, err := NewClient(tok.AccessToken).GetReview(ctx, n.Review); err == nil {
				data["review_id"] = r.ReviewID
				data["star_rating"] = r.StarRating
				data["comment"] = r.Comment
				data["reviewer_name"] = r.Reviewer.DisplayName
				data["create_time"] = r.CreateTime
				data["update_time"] = r.UpdateTime
				data["has_reply"] = r.ReviewReply != nil
			}
		}
		if err := s.notifier(ctx, conn.TenantID, conn.ID, data); err != nil {
			s.logger.Warn("google review notification: publish failed",
				zap.String("tenant_id", conn.TenantID.String()), zap.Error(err))
			failed = true
		}
	}
	if failed {
		return ErrNotifyFailed
	}
	return nil
}

// DecodePushData turns the base64 message data of a Pub/Sub push into a Notification.
func DecodePushData(data string) (Notification, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return Notification{}, fmt.Errorf("decode data: %w", err)
	}
	var n Notification
	if err := json.Unmarshal(raw, &n); err != nil {
		return Notification{}, fmt.Errorf("parse data: %w", err)
	}
	return n, nil
}

// googleCertsURL publishes the keys Google signs push tokens with.
const googleCertsURL = "https://www.googleapis.com/oauth2/v3/certs"

// PushVerifier checks the OIDC token Pub/Sub puts on each push: signed by Google, meant for
// our endpoint (audience) and issued for the push subscription's service account.
type PushVerifier struct {
	audience string
	email    string
	certsURL string
	http     *http.Client

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

// NewPushVerifier returns nil when audience or service account is empty, which keeps the
// push endpoint closed.
func NewPushVerifier(audience, serviceAccount string) *PushVerifier {
	audience, serviceAccount = strings.TrimSpace(audience), strings.TrimSpace(serviceAccount)
	if audience == "" || serviceAccount == "" {
		return nil
	}
	return &PushVerifier{audience: audience, email: serviceAccount, certsURL: googleCertsURL,
		http: &http.Client{Timeout: 5 * time.Second}}
}

// pushClaims are the claims Pub/Sub puts in its OIDC token.
type pushClaims struct {
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	jwt.RegisteredClaims
}

// Verify checks a bearer token and returns an error when it is not a valid push token.
func (v *PushVerifier) Verify(ctx context.Context, bearer string) error {
	var claims pushClaims
	_, err := jwt.ParseWithClaims(bearer, &claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return v.key(ctx, kid)
	},
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithAudience(v.audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second),
	)
	if err != nil {
		return err
	}
	if claims.Issuer != "accounts.google.com" && claims.Issuer != "https://accounts.google.com" {
		return errors.New("token not issued by google")
	}
	if !claims.EmailVerified || !strings.EqualFold(claims.Email, v.email) {
		return errors.New("token not issued for the push service account")
	}
	return nil
}

// key returns Google's signing key for kid, refetching the key set when kid is unknown
// (keys rotate) but at most once a minute.
func (v *PushVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok && time.Since(v.fetched) < 6*time.Hour {
		return k, nil
	}
	if time.Since(v.fetched) < time.Minute && v.keys != nil {
		if k, ok := v.keys[kid]; ok {
			return k, nil
		}
		return nil, errors.New("unknown signing key")
	}
	keys, err := v.fetchKeys(ctx)
	if err != nil {
		return nil, err
	}
	v.keys, v.fetched = keys, time.Now()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("unknown signing key")
}

func (v *PushVerifier) fetchKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.certsURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch google keys: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch google keys: status %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, fmt.Errorf("parse google keys: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	return keys, nil
}
