package wot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lsongdev/mihome-go/api"
	"github.com/lsongdev/mihome-go/mihome"
	wot "github.com/lsongdev/wot-go"
)

type Config struct {
	Enabled        bool `yaml:"enabled"`
	TLSConfig      `yaml:",inline"`
	GatewayID      string   `yaml:"gateway_id"`
	ExposeAll      bool     `yaml:"expose_all"`
	Devices        []Device `yaml:"devices"`
	ExcludeDevices []string `yaml:"exclude_devices"`
}

type Device struct {
	DID string `yaml:"did"`
}

var didSegment = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func validDID(did string) bool {
	return didSegment.MatchString(did) && did != "." && did != ".."
}

func (c Config) selection() (map[string]bool, map[string]bool, error) {
	if c.ExposeAll && len(c.Devices) != 0 || !c.ExposeAll && len(c.ExcludeDevices) != 0 {
		return nil, nil, errors.New("choose expose_all with optional exclude_devices, or devices")
	}
	if !c.ExposeAll && len(c.Devices) == 0 {
		return nil, nil, errors.New("WoT requires expose_all or an explicit device list")
	}
	allow, deny := make(map[string]bool), make(map[string]bool)
	for _, d := range c.Devices {
		if !validDID(d.DID) || allow[d.DID] {
			return nil, nil, errors.New("invalid or duplicate WoT device ID")
		}
		allow[d.DID] = true
	}
	for _, did := range c.ExcludeDevices {
		if !validDID(did) || deny[did] {
			return nil, nil, errors.New("invalid or duplicate excluded WoT device ID")
		}
		deny[did] = true
	}
	return allow, deny, nil
}

func (c Config) Validate(token string) error {
	if !c.Enabled {
		return nil
	}
	if err := c.TLSConfig.Validate(token); err != nil {
		return err
	}
	if strings.TrimSpace(c.GatewayID) == "" {
		return errors.New("WoT requires wot.gateway_id")
	}
	_, _, err := c.selection()
	return err
}

// Exporter owns the selection policy and mounted inventory. mu serializes
// refresh, mount, withdrawal and notification routing, never device I/O.
type Exporter struct {
	source     MetadataSource
	properties PropertyService
	set        *wot.ThingSet
	token      string
	base       string
	gatewayID  [32]byte
	all        bool
	allow      map[string]bool
	deny       map[string]bool
	mu         sync.Mutex
	auto       map[string]*autoDevice
}

type MetadataSource interface {
	ListOwnedDevices(*http.Request) ([]api.Device, error)
	ReadDeviceSpecification(context.Context, string) (json.RawMessage, error)
	SubscribeLiveEvents() (<-chan api.Event, func())
}

type PropertyService interface {
	MiotGetProps(string, []mihome.Iid) ([]any, error)
	MiotSetProp(string, mihome.Iid, any) (any, error)
}

func New(config Config, token string, source MetadataSource, properties PropertyService) (*Exporter, error) {
	allow, deny, err := config.selection()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(config.GatewayID) == "" || strings.TrimSpace(token) == "" {
		return nil, errors.New("WoT requires a gateway ID and token")
	}
	base := config.Origin + thingsPath
	set, err := wot.NewThingSet(base)
	if err != nil {
		return nil, err
	}
	return &Exporter{source: source, properties: properties, set: set, token: token, base: base,
		gatewayID: sha256.Sum256([]byte(config.GatewayID)), all: config.ExposeAll, allow: allow, deny: deny,
		auto: make(map[string]*autoDevice)}, nil
}

func (s *Exporter) key(did string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%x:%s", s.gatewayID, did)))
}

func (s *Exporter) authorize(r *http.Request) error {
	return authorizeBearer(s.token, r)
}

// refreshInventoryLocked obtains an authoritative owned-device snapshot.
// Failure revokes existing mounts rather than continuing to authorize stale
// devices. Unsupported protocols are not eligible for MIoT conversion.
func (s *Exporter) refreshInventoryLocked(r *http.Request) error {
	list, err := s.source.ListOwnedDevices(r)
	if err != nil {
		s.clearLocked()
		return err
	}
	next := make(map[string]*autoDevice)
	for _, found := range list {
		if !validDID(found.Did) || s.deny[found.Did] || (!s.all && !s.allow[found.Did]) ||
			!strings.HasPrefix(found.Spec, "urn:miot-spec-v2:device:") {
			continue
		}
		key := s.key(found.Did)
		d := s.auto[key]
		if d == nil {
			d = &autoDevice{did: found.Did, id: fmt.Sprintf("urn:mihome-go:%x:%s", s.gatewayID, key), address: s.base + "/" + key}
		}
		d.found = found
		next[key] = d
	}
	for key, d := range s.auto {
		if next[key] == nil {
			s.withdrawAuto(d)
		}
	}
	s.auto = next
	if len(next) > 1024 {
		s.clearLocked()
		return errors.New("WoT inventory exceeds capacity")
	}
	return nil
}

func (s *Exporter) clearLocked() {
	for _, d := range s.auto {
		s.withdrawAuto(d)
	}
	s.auto = make(map[string]*autoDevice)
}

func (s *Exporter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := s.authorize(r); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == thingsPath && r.Method == http.MethodGet {
		s.listThings(w, r)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, thingsPath+"/")
	key, _, _ := strings.Cut(rest, "/")
	if !ok || r.URL.RawPath != "" || len(key) != 64 {
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	err := s.refreshInventoryLocked(r)
	d := s.auto[key]
	if err == nil && d != nil {
		err = s.ensureAuto(r, d)
	}
	s.mu.Unlock()
	if err != nil || d == nil {
		http.NotFound(w, r)
		return
	}
	s.set.ServeHTTP(w, r)
}

func (s *Exporter) Run(ctx context.Context) error {
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.clearLocked()
	}()
	for {
		events, closeSub := s.source.SubscribeLiveEvents()
		err := s.watch(ctx, events)
		closeSub()
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s *Exporter) watch(ctx context.Context, events <-chan api.Event) error {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			r, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.base, nil)
			s.mu.Lock()
			if s.refreshInventoryLocked(r) == nil {
				for _, d := range s.auto {
					if d.exposer != nil {
						_ = s.ensureAuto(r, d)
					}
				}
			}
			s.mu.Unlock()
		case e, ok := <-events:
			s.mu.Lock()
			if !ok || e.Type == api.EventStreamDisconnected {
				s.clearLocked()
			} else {
				s.publishAuto(e)
			}
			s.mu.Unlock()
			if !ok {
				return nil
			}
		}
	}
}

// miotPropertyError preserves a matching upstream result code for local
// diagnostics, without carrying response bodies or cloud credentials.
type miotPropertyError struct{ code float64 }

func (e *miotPropertyError) Error() string { return "MIoT property was rejected" }

func miotResult(did string, iid mihome.Iid, result any) (mihome.H, error) {
	list, ok := result.([]any)
	if !ok || len(list) != 1 {
		return nil, errors.New("missing MIoT result for property")
	}
	row, ok := list[0].(mihome.H)
	if !ok || row["did"] != did ||
		row["siid"] != float64(iid.Siid) || row["piid"] != float64(iid.Piid) {
		return nil, errors.New("MIoT property did not return a successful matching result")
	}
	code, ok := row["code"].(float64)
	if !ok {
		return nil, errors.New("MIoT property did not return a numeric result code")
	}
	if code != 0 {
		return nil, &miotPropertyError{code}
	}
	return row, nil
}
