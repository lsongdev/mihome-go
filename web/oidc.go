package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// AuthConfig selects an external management-panel authentication adapter.
// It is independent of API tokens and downstream device/account authentication.
type AuthConfig struct {
	Adapter         string   `yaml:"adapter"`
	PublicURL       string   `yaml:"public_url"`
	Issuer          string   `yaml:"issuer"`
	ClientID        string   `yaml:"client_id"`
	ClientSecretEnv string   `yaml:"client_secret_env"`
	AllowedSubjects []string `yaml:"allowed_subjects"`
}

func (c *AuthConfig) Validate() error {
	if c == nil {
		return nil
	}
	if c.Adapter != "oidc" {
		return errors.New("api.auth.adapter must be oidc")
	}
	publicURL, ok := httpsURL(c.PublicURL)
	if !ok || (publicURL.Path != "" && publicURL.Path != "/") || publicURL.RawPath != "" || publicURL.ForceQuery || publicURL.RawQuery != "" {
		return errors.New("api.auth.public_url must be an HTTPS origin")
	}
	issuer, ok := httpsURL(c.Issuer)
	if !ok || issuer.ForceQuery || issuer.RawQuery != "" {
		return errors.New("api.auth.issuer must be an HTTPS issuer URL")
	}
	if strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.ClientSecretEnv) == "" {
		return errors.New("api.auth.client_id and api.auth.client_secret_env are required")
	}
	if len(c.AllowedSubjects) == 0 || slices.ContainsFunc(c.AllowedSubjects, func(subject string) bool {
		return strings.TrimSpace(subject) == ""
	}) {
		return errors.New("api.auth.allowed_subjects must contain authorized OIDC subjects")
	}
	return nil
}

// NewAuth configures the adapter before the panel starts serving. A discovery
// failure is returned to the caller and must not enable token login.
func NewAuth(ctx context.Context, config *AuthConfig) (*Auth, error) {
	return newAuth(ctx, config, &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	})
}

func newAuth(ctx context.Context, config *AuthConfig, client *http.Client) (*Auth, error) {
	if err := config.Validate(); err != nil || config == nil {
		return nil, err
	}
	secret := os.Getenv(config.ClientSecretEnv)
	if secret == "" {
		return nil, errors.New("the environment variable named by api.auth.client_secret_env is empty")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ctx = oidc.ClientContext(ctx, client)
	provider, err := oidc.NewProvider(ctx, config.Issuer)
	if err != nil {
		return nil, errors.New("api.auth: OIDC discovery failed")
	}
	var metadata struct {
		JWKS string `json:"jwks_uri"`
	}
	endpoint := provider.Endpoint()
	authURL, ok := httpsURL(endpoint.AuthURL)
	if !ok {
		return nil, errors.New("api.auth: invalid HTTPS OIDC authorization endpoint")
	}
	if _, ok := httpsURL(endpoint.TokenURL); !ok {
		return nil, errors.New("api.auth: invalid HTTPS OIDC token endpoint")
	}
	if err := provider.Claims(&metadata); err != nil {
		return nil, errors.New("api.auth: invalid OIDC metadata")
	}
	if _, ok := httpsURL(metadata.JWKS); !ok {
		return nil, errors.New("api.auth: invalid HTTPS OIDC JWKS endpoint")
	}
	publicURL, _ := httpsURL(config.PublicURL)
	origin := publicURL.Scheme + "://" + publicURL.Host
	return &Auth{
		origin:         origin,
		host:           publicURL.Host,
		providerOrigin: authURL.Scheme + "://" + authURL.Host,
		adapter: &oidcAdapter{
			client: client,
			config: oauth2.Config{
				ClientID: config.ClientID, ClientSecret: secret, Endpoint: endpoint,
				RedirectURL: origin + callbackPath, Scopes: []string{oidc.ScopeOpenID},
			},
			verifier: provider.VerifierContext(ctx, &oidc.Config{ClientID: config.ClientID}),
			subjects: slices.Clone(config.AllowedSubjects),
		},
	}, nil
}

func httpsURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	return u, err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && !strings.Contains(raw, "#")
}

type oidcAdapter struct {
	client   *http.Client
	config   oauth2.Config
	verifier *oidc.IDTokenVerifier
	subjects []string
}

func (a *oidcAdapter) authorizationURL(flow loginFlow) string {
	return a.config.AuthCodeURL(flow.state, oidc.Nonce(flow.nonce), oauth2.S256ChallengeOption(flow.verifier))
}

func (a *oidcAdapter) authenticate(ctx context.Context, flow loginFlow, code string) (time.Time, error) {
	ctx = oidc.ClientContext(ctx, a.client)
	oauthToken, err := a.config.Exchange(ctx, code, oauth2.VerifierOption(flow.verifier))
	if err != nil {
		return time.Time{}, err
	}
	raw, _ := oauthToken.Extra("id_token").(string)
	id, err := a.verifier.Verify(ctx, raw)
	if err != nil {
		return time.Time{}, err
	}
	var claims struct {
		AuthorizedParty string `json:"azp"`
	}
	if err := id.Claims(&claims); err != nil {
		return time.Time{}, err
	}
	if (claims.AuthorizedParty != "" || len(id.Audience) > 1) && claims.AuthorizedParty != a.config.ClientID {
		return time.Time{}, errors.New("invalid OIDC authorized party")
	}
	if id.Nonce != flow.nonce || id.Subject == "" || !slices.Contains(a.subjects, id.Subject) {
		return time.Time{}, errors.New("invalid OIDC login identity")
	}
	return id.Expiry, nil
}
