package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type issuerTransport func(*http.Request) (*http.Response, error)

func (f issuerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOIDCDiscoveryAndLogin(t *testing.T) {
	const issuer = "https://issuer.example"
	config := &AuthConfig{
		Adapter: "oidc", PublicURL: publicPanel, Issuer: issuer,
		ClientID: "panel-client", ClientSecretEnv: "PANEL_TEST_SECRET", AllowedSubjects: []string{"operator"},
	}
	t.Setenv(config.ClientSecretEnv, "test-secret")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var challenge, nonce string
	expires := time.Now().Add(5 * time.Minute).Truncate(time.Second)
	reply := func(data any) (*http.Response, error) {
		body, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(string(body))),
		}, nil
	}
	client := &http.Client{Transport: issuerTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != "issuer.example" {
			return nil, errors.New("unexpected endpoint")
		}
		switch req.URL.Path {
		case "/.well-known/openid-configuration":
			return reply(map[string]any{
				"issuer": issuer, "jwks_uri": issuer + "/keys",
				"authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
				"id_token_signing_alg_values_supported": []string{"ES256"},
			})
		case "/keys":
			x, y := key.X.FillBytes(make([]byte, 32)), key.Y.FillBytes(make([]byte, 32))
			return reply(map[string]any{"keys": []any{map[string]any{
				"kid": "test", "kty": "EC", "crv": "P-256", "use": "sig", "alg": "ES256",
				"x": base64.RawURLEncoding.EncodeToString(x), "y": base64.RawURLEncoding.EncodeToString(y),
			}}})
		case "/token":
			if err := req.ParseForm(); err != nil {
				return nil, err
			}
			id, secret, _ := req.BasicAuth()
			if id != config.ClientID || secret != "test-secret" || req.PostForm.Get("redirect_uri") != publicPanel+callbackPath ||
				oauth2.S256ChallengeFromVerifier(req.PostForm.Get("code_verifier")) != challenge {
				return nil, errors.New("invalid token exchange")
			}
			subject, tokenNonce, audience := "operator", nonce, config.ClientID
			switch req.PostForm.Get("code") {
			case "wrong nonce":
				tokenNonce = "different"
			case "unknown subject":
				subject = "guest"
			case "wrong audience":
				audience = "other-client"
			case "exchange failure":
				return nil, errors.New("upstream unavailable")
			}
			token, err := testIDToken(key, map[string]any{
				"iss": issuer, "aud": audience, "sub": subject, "nonce": tokenNonce,
				"iat": time.Now().Unix(), "exp": expires.Unix(),
			})
			if err != nil {
				return nil, err
			}
			return reply(map[string]any{"id_token": token, "access_token": "upstream-only", "token_type": "Bearer"})
		default:
			return nil, errors.New("unknown path")
		}
	})}
	auth, err := newAuth(t.Context(), config, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ClientSecretEnv, "")
	if _, err := newAuth(t.Context(), config, client); err == nil {
		t.Fatal("missing secret did not fail configuration")
	}
	t.Setenv(config.ClientSecretEnv, "test-secret")
	badClient := &http.Client{Transport: issuerTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("upstream unavailable")
	})}
	if broken, err := newAuth(t.Context(), config, badClient); err == nil || broken != nil {
		t.Fatal("failed discovery did not fail startup")
	}
	h := Handler(echo{}, "", auth)
	for _, code := range []string{"wrong nonce", "unknown subject", "wrong audience", "exchange failure", "accepted code"} {
		t.Run(code, func(t *testing.T) {
			begin := panelRequest(h, "POST", publicPanel+loginPath, "", func(r *http.Request) {
				r.Header.Set("Origin", publicPanel)
			})
			location, err := url.Parse(begin.Header().Get("Location"))
			if err != nil || begin.Code != 303 || location.Host != "issuer.example" {
				t.Fatalf("OIDC begin: %d %v", begin.Code, begin.Header())
			}
			query := location.Query()
			challenge, nonce = query.Get("code_challenge"), query.Get("nonce")
			if challenge == "" || nonce == "" || query.Get("code_challenge_method") != "S256" ||
				query.Get("response_type") != "code" || query.Get("scope") != "openid" ||
				query.Get("redirect_uri") != publicPanel+callbackPath || query.Get("client_secret") != "" {
				t.Fatalf("unexpected OIDC authorization parameters: %v", query)
			}
			flow := expectCookie(t, begin, flowCookie, "/", true)
			callback := url.Values{"code": {code}, "state": {query.Get("state")}}
			w := panelRequest(h, "GET", publicPanel+callbackPath+"?"+callback.Encode(), "", func(r *http.Request) { r.AddCookie(flow) })
			if code != "accepted code" {
				expectRedirect(t, w, loginPath+"?error=provider")
				for _, c := range w.Result().Cookies() {
					if c.Name == "__Host-"+sessionCookie {
						t.Fatal("denied login received a panel session")
					}
				}
				return
			}
			expectRedirect(t, w, "/")
			if w.Header().Get("Referrer-Policy") != "no-referrer" || strings.Contains(w.Body.String(), code) {
				t.Fatal("callback exposed the authorization code")
			}
			session := expectCookie(t, w, "__Host-"+sessionCookie, "/", true)
			w = panelRequest(h, "GET", publicPanel+"/api/devices", "", func(r *http.Request) { r.AddCookie(session) })
			if w.Code != 200 || w.Body.String() != "api:/devices" {
				t.Fatalf("OIDC session API request: %d %q", w.Code, w.Body)
			}
		})
	}
}

func testIDToken(key *ecdsa.PrivateKey, claims map[string]any) (string, error) {
	encode := base64.RawURLEncoding.EncodeToString
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	message := encode([]byte(`{"alg":"ES256","kid":"test"}`)) + "." + encode(payload)
	digest := sha256.Sum256([]byte(message))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return message + "." + encode(sig[:]), nil
}

func TestAuthConfigValidation(t *testing.T) {
	base := AuthConfig{
		Adapter: "oidc", PublicURL: publicPanel, Issuer: "https://issuer.example",
		ClientID: "panel-client", ClientSecretEnv: "PANEL_SECRET", AllowedSubjects: []string{"operator"},
	}
	if auth, err := NewAuth(context.Background(), nil); auth != nil || err != nil {
		t.Fatal("omitting api.auth must select the default")
	}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, invalidate := range map[string]func(*AuthConfig){
		"empty":       func(c *AuthConfig) { *c = AuthConfig{} },
		"unknown":     func(c *AuthConfig) { c.Adapter = "basic" },
		"HTTP origin": func(c *AuthConfig) { c.PublicURL = "http://panel.example" },
		"origin path": func(c *AuthConfig) { c.PublicURL = publicPanel + "/prefix" },
		"HTTP issuer": func(c *AuthConfig) { c.Issuer = "http://issuer.example" },
		"URL secret":  func(c *AuthConfig) { c.Issuer = "https://user:secret@issuer.example/" },
		"no client":   func(c *AuthConfig) { c.ClientID = "" },
		"no subjects": func(c *AuthConfig) { c.AllowedSubjects = nil },
	} {
		t.Run(name, func(t *testing.T) {
			c := base
			invalidate(&c)
			if auth, err := NewAuth(t.Context(), &c); auth != nil || err == nil {
				t.Fatalf("invalid config returned auth=%v, err=%v", auth != nil, err)
			}
		})
	}
}
