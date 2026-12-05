// Package wotexport supplies the gateway's opt-in TLS transport for WoT.
package wot

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	wot "github.com/lsongdev/wot-go"
	"github.com/lsongdev/wot-go/td"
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

// capabilitySpec describes a controller-facing property. Only exporters choose
// which native property and units satisfy this contract.
type capabilitySpec struct {
	Unit             string
	Minimum, Maximum float64
	Writable         bool
}

func profileFor(name string) (capabilitySpec, bool) {
	switch name {
	case "on":
		return capabilitySpec{Writable: true}, true
	case "brightness":
		return capabilitySpec{Unit: "percent", Maximum: 100, Writable: true}, true
	case "contact":
		return capabilitySpec{}, true
	case "temperature":
		return capabilitySpec{Unit: "degree Celsius", Minimum: -273.15, Maximum: 1000}, true
	case "humidity":
		return capabilitySpec{Unit: "percent", Maximum: 100}, true
	}
	return capabilitySpec{}, false
}

const typePrefix = "urn:wot-homekit:"

func newThing(address, id, title, kind string) (*wot.Exposer, error) {
	desc := td.New(title)
	_ = desc.Set("id", id)
	_ = desc.Set("@type", typePrefix+kind)
	_ = desc.Set("security", []string{"token"})
	_ = desc.Set("securityDefinitions", map[string]any{"token": map[string]string{"scheme": "bearer", "in": "header"}})
	return wot.NewExposer(address, desc)
}

func addCapability(e *wot.Exposer, name string, read wot.ReadHandler, write wot.WriteHandler) error {
	profile, ok := profileFor(name)
	if !ok || (write != nil) != profile.Writable {
		return errors.New("invalid WoT capability")
	}
	schema := make(td.Object)
	if profile.Unit == "" {
		_ = schema.Set("type", "boolean")
	} else {
		_ = schema.Set("type", "number")
		_ = schema.Set("unit", profile.Unit)
		_ = schema.Set("minimum", profile.Minimum)
		_ = schema.Set("maximum", profile.Maximum)
	}
	if err := e.AddProperty(name, schema, read, write); err != nil {
		return err
	}
	return e.EnableObservation(name)
}

// Value validates and normalizes an observed or requested controller value.
func capabilityValue(name string, value any) (any, bool) {
	p, ok := profileFor(name)
	if !ok {
		return nil, false
	}
	if p.Unit == "" {
		v, ok := value.(bool)
		return v, ok
	}
	var number float64
	switch v := value.(type) {
	case float64:
		number = v
	case json.Number:
		var err error
		number, err = v.Float64()
		if err != nil {
			return nil, false
		}
	default:
		return nil, false
	}
	return number, !math.IsNaN(number) && number >= p.Minimum && number <= p.Maximum
}
