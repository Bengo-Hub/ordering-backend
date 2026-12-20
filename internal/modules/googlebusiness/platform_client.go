package googlebusiness

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent"
	"github.com/bengobox/ordering-backend/internal/ent/serviceconfig"
)

// The platform's Google OAuth client for Business Profiles. A platform owner saves it on the
// platform page; it is kept in platform ServiceConfig rows, the secret encrypted with the
// credential key. The GOOGLE_OAUTH_* environment values are used only while nothing is saved. The
// client must belong to the Google Cloud project that Google approved for the Business Profile API.

// Config keys of the saved client.
const (
	ClientIDConfigKey     = "google_business_client_id"
	ClientSecretConfigKey = "google_business_client_secret"
	RedirectURLConfigKey  = "google_business_redirect_url"

	platformClientTTL = 30 * time.Second // how long another replica may use the old client
)

// ErrNoEncryptionKey refuses to store the secret while only the development key exists.
var ErrNoEncryptionKey = errors.New("set the credential encryption key first, then save the Google client")

// ErrInvalidInput is a request the caller can fix; the message says what.
var ErrInvalidInput = errors.New("invalid input")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, a...))
}

type platformClient struct {
	mu     sync.Mutex
	cfg    OAuthConfig
	saved  bool
	readAt time.Time
}

// PlatformClient is the Google client without its secret.
type PlatformClient struct {
	Configured  bool   `json:"configured"`
	Source      string `json:"source"` // saved, environment or "" when there is none
	ClientID    string `json:"client_id"`
	RedirectURL string `json:"redirect_url"`
	HasSecret   bool   `json:"has_secret"`
	// Project is the Google Cloud project number the client belongs to.
	Project string `json:"project"`
}

// oauthConfig is the client in use. A failed read keeps the last known one.
func (s *Service) oauthConfig() (OAuthConfig, bool) {
	s.platform.mu.Lock()
	defer s.platform.mu.Unlock()
	if s.client == nil {
		return s.oauth, false
	}
	if !s.platform.readAt.IsZero() && time.Since(s.platform.readAt) < platformClientTTL {
		return s.platform.cfg, s.platform.saved
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rows, err := s.client.ServiceConfig.Query().Where(serviceconfig.TenantIDIsNil(),
		serviceconfig.ConfigKeyIn(ClientIDConfigKey, ClientSecretConfigKey, RedirectURLConfigKey)).All(ctx)
	if err != nil {
		s.logger.Warn("google client not read", zap.Error(err))
		if s.platform.readAt.IsZero() {
			return s.oauth, false
		}
		return s.platform.cfg, s.platform.saved
	}
	v := map[string]string{}
	for _, r := range rows {
		v[r.ConfigKey] = strings.TrimSpace(r.ConfigValue)
	}
	cfg, saved := s.oauth, false
	if v[ClientIDConfigKey] != "" && v[ClientSecretConfigKey] != "" {
		secret, derr := s.keys.Decrypt(ctx, v[ClientSecretConfigKey])
		if derr != nil {
			s.logger.Error("saved google client secret cannot be decrypted; save it again", zap.Error(derr))
		} else {
			redirect := v[RedirectURLConfigKey]
			if redirect == "" {
				redirect = s.oauth.RedirectURL
			}
			cfg, saved = NewOAuthConfig(v[ClientIDConfigKey], secret, redirect), true
		}
	}
	s.platform.cfg, s.platform.saved, s.platform.readAt = cfg, saved, time.Now()
	return cfg, saved
}

func (s *Service) oauthClient() OAuthConfig {
	c, _ := s.oauthConfig()
	return c
}

// PlatformClient reports the client in use.
func (s *Service) PlatformClient() PlatformClient {
	c, saved := s.oauthConfig()
	out := PlatformClient{Configured: c.IsConfigured(), ClientID: c.ClientID, RedirectURL: c.RedirectURL, HasSecret: c.ClientSecret != ""}
	if project, _, ok := strings.Cut(c.ClientID, "-"); ok {
		out.Project = project
	}
	switch {
	case saved:
		out.Source = "saved"
	case c.ClientID != "":
		out.Source = "environment"
	}
	return out
}

// SavePlatformClient stores the client. An empty secret keeps the saved one, but only for the same
// client ID.
func (s *Service) SavePlatformClient(ctx context.Context, clientID, secret, redirect string) error {
	clientID, secret, redirect = strings.TrimSpace(clientID), strings.TrimSpace(secret), strings.TrimSpace(redirect)
	if !strings.HasSuffix(clientID, ".apps.googleusercontent.com") {
		return invalid("client_id must end with .apps.googleusercontent.com")
	}
	if u, err := url.Parse(redirect); err != nil || u.Scheme != "https" || u.Host == "" {
		return invalid("redirect_url must be an https address")
	}
	current, saved := s.oauthConfig()
	if secret == "" && (!saved || current.ClientID != clientID) {
		return invalid("client_secret is required")
	}
	values := map[string]string{ClientIDConfigKey: clientID, RedirectURLConfigKey: redirect}
	if secret != "" {
		if src := s.keys.PrimarySource(ctx); src == sourceNone || src == sourceDev {
			return ErrNoEncryptionKey
		}
		enc, err := s.keys.Encrypt(ctx, secret)
		if err != nil {
			return fmt.Errorf("encrypt google client secret: %w", err)
		}
		values[ClientSecretConfigKey] = enc
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	for key, value := range values {
		if err := putPlatformConfig(ctx, tx, key, value, key == ClientSecretConfigKey); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("save %s: %w", key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.platform.mu.Lock()
	s.platform.readAt = time.Time{}
	s.platform.mu.Unlock()
	return nil
}

func putPlatformConfig(ctx context.Context, tx *ent.Tx, key, value string, secret bool) error {
	n, err := tx.ServiceConfig.Update().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).
		SetConfigValue(value).SetIsSecret(secret).Save(ctx)
	if err != nil || n > 0 {
		return err
	}
	return tx.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(value).SetConfigType("string").SetIsSecret(secret).
		SetDescription("Google OAuth client for Business Profiles").Exec(ctx)
}
