// Package wot supplies the gateway's opt-in TLS transport for WoT.
package wot

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

const thingsPath = "/things"

type TLSConfig struct {
	Listen string `yaml:"listen"`
	Origin string `yaml:"origin"`
	Cert   string `yaml:"tls_cert"`
	Key    string `yaml:"tls_key"`
}

func (c *TLSConfig) ResolvePaths(dir string) {
	for _, p := range []*string{&c.Cert, &c.Key} {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
}

func (c TLSConfig) Validate(token string) error {
	u, err := url.Parse(c.Origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return errors.New("wot.origin must be an HTTPS origin without a path, query, credentials or fragment")
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil || host == "" || port == "" || port == "0" || net.ParseIP(host).IsUnspecified() {
		return errors.New("wot.listen must name a specific host and nonzero port")
	}
	if c.Cert == "" || c.Key == "" || strings.TrimSpace(token) == "" {
		return errors.New("WoT requires a TLS certificate, TLS key and the gateway API token")
	}
	return nil
}

func (c TLSConfig) ListenAndServe(ctx context.Context, handler http.Handler) error {
	// Only this dedicated listener terminates WoT TLS. The native API uses
	// its existing listener and authentication.
	s := &http.Server{
		Addr: c.Listen, Handler: http.NewCrossOriginProtection().Handler(handler),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	if err := s.ListenAndServeTLS(c.Cert, c.Key); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return ctx.Err()
}

func authorizeBearer(token string, r *http.Request) error {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.TLS == nil || token == "" || !ok || subtle.ConstantTimeCompare([]byte(value), []byte(token)) != 1 {
		return errors.New("TLS and the gateway API token are required")
	}
	return nil
}
