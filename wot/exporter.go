package wot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lsongdev/mihome-go/api"
	"github.com/lsongdev/mihome-go/mihome"
	wot "github.com/lsongdev/wot-go"
)

type Config struct {
	Enabled   bool `yaml:"enabled"`
	TLSConfig `yaml:",inline"`
	GatewayID string   `yaml:"gateway_id"`
	Plugs     []Plug   `yaml:"plugs"`
	Devices   []Device `yaml:"devices"`
}

type Plug struct {
	DID  string `yaml:"did"`
	SIID int    `yaml:"siid"`
	PIID int    `yaml:"piid"`
}

type Device struct {
	DID        string              `yaml:"did"`
	Type       string              `yaml:"type"`
	Properties map[string]Property `yaml:"properties"`
}

type Property struct {
	SIID int `yaml:"siid"`
	PIID int `yaml:"piid"`
}

func (p Property) iid() mihome.Iid { return mihome.Iid{Siid: p.SIID, Piid: p.PIID} }

func (c Config) entries() []Device {
	var devices []Device
	for _, p := range c.Plugs {
		devices = append(devices, Device{DID: p.DID, Type: "outlet", Properties: map[string]Property{"on": {SIID: p.SIID, PIID: p.PIID}}})
	}
	return append(devices, c.Devices...)
}

var didSegment = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func (c Config) Validate(token string) error {
	if !c.Enabled {
		return nil
	}
	if err := c.TLSConfig.Validate(token); err != nil {
		return err
	}
	if strings.TrimSpace(c.GatewayID) == "" || len(c.Plugs)+len(c.Devices) == 0 {
		return errors.New("WoT requires wot.gateway_id and at least one explicit device")
	}
	seen := make(map[string]bool)
	for _, d := range c.entries() {
		if !didSegment.MatchString(d.DID) || d.DID == "." || d.DID == ".." || seen[d.DID] {
			return errors.New("WoT requires unique valid device IDs")
		}
		seen[d.DID] = true
		if d.Type == "" && len(d.Properties) == 0 {
			continue // derive the entire device from its current MIoT specification
		}
		switch d.Type {
		case "light", "switch", "outlet", "sensor":
		default:
			return fmt.Errorf("invalid WoT device type %q", d.Type)
		}
		if len(d.Properties) == 0 || (d.Type != "sensor" && d.Properties["on"].SIID == 0) {
			return errors.New("WoT devices require explicit properties and controls require on")
		}
		iids := make(map[Property]bool)
		for name, p := range d.Properties {
			profile, ok := profileFor(name)
			if !ok || p.SIID <= 0 || p.PIID <= 0 || iids[p] || (d.Type == "sensor" && profile.Writable) || (name == "brightness" && d.Type != "light") {
				return fmt.Errorf("invalid or duplicate WoT property %q for %s", name, d.Type)
			}
			iids[p] = true
		}
	}
	return nil
}

type Exporter struct {
	source     MetadataSource
	properties PropertyService
	set        *wot.ThingSet
	token      string
	devices    map[string]miotDevice
	keys       map[string]string
	auto       map[string]*autoDevice
}

type miotDevice struct {
	Device
	exposer *wot.Exposer
}

// MetadataSource reads device eligibility and native events from the API layer.
type MetadataSource interface {
	LookupDevice(*http.Request, string) (api.Device, bool, error)
	ReadDeviceSpecification(context.Context, string) (json.RawMessage, error)
	SubscribeLiveEvents() (<-chan api.Event, func())
}

// PropertyService is the existing native MIoT read/write contract.
type PropertyService interface {
	MiotGetProps(string, []mihome.Iid) ([]any, error)
	MiotSetProp(string, mihome.Iid, any) (any, error)
}

func New(config Config, token string, source MetadataSource, properties PropertyService) (*Exporter, error) {
	base := config.Origin + thingsPath
	set, err := wot.NewThingSet(base)
	if err != nil {
		return nil, err
	}
	exporter := &Exporter{source: source, properties: properties, set: set, token: token, devices: make(map[string]miotDevice), keys: make(map[string]string), auto: make(map[string]*autoDevice)}
	gatewayID := sha256.Sum256([]byte(config.GatewayID))
	for i, d := range config.entries() {
		key := d.DID
		title := "MIoT " + d.Type
		if i >= len(config.Plugs) {
			digest := sha256.Sum256(fmt.Appendf(nil, "%x:%s", gatewayID, d.DID))
			key = fmt.Sprintf("%x", digest)
		} else {
			title = "MIoT Plug " + d.DID
		}
		id := fmt.Sprintf("urn:mihome-go:%x:%s", gatewayID, key)
		if d.Type == "" && len(d.Properties) == 0 {
			exporter.auto[key] = &autoDevice{did: d.DID, id: id, address: base + "/" + key}
			continue
		}
		e, err := newThing(base+"/"+key, id, title, d.Type)
		if err != nil {
			return nil, err
		}
		var names []string
		for name := range d.Properties {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			iid := d.Properties[name].iid()
			profile, _ := profileFor(name)
			var write wot.WriteHandler
			if profile.Writable {
				write = func(ctx context.Context, value any) error { return exporter.writeWoT(ctx, d.DID, iid, name, value) }
			}
			if err := addCapability(e, name, func(ctx context.Context) (any, error) { return exporter.readWoT(ctx, d.DID, iid, name) }, write); err != nil {
				return nil, err
			}
		}
		if err := set.Register(e, exporter.authorize); err != nil {
			return nil, err
		}
		exporter.devices[d.DID] = miotDevice{Device: d, exposer: e}
		exporter.keys[key] = d.DID
	}

	return exporter, nil
}

func (wot *Exporter) authorize(r *http.Request) error {
	return authorizeBearer(wot.token, r)
}

func (wot *Exporter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := wot.authorize(r); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == thingsPath && r.Method == http.MethodGet {
		wot.listThings(w, r)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, thingsPath+"/")
	key, _, _ := strings.Cut(rest, "/")
	if ok && r.URL.RawPath == "" {
		if device := wot.auto[key]; device != nil {
			if err := wot.ensureAuto(r, device); err != nil {
				http.NotFound(w, r)
				return
			}
			wot.set.ServeHTTP(w, r)
			return
		}
	}
	did := wot.keys[key]
	p, known := wot.devices[did]
	if !ok || !known || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	native, err := wot.supportedWoT(r, p.Device)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	wot.set.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), woTNativeKey{}, native)))
}

func (wot *Exporter) Run(ctx context.Context) error {
	for {
		events, closeSub := wot.source.SubscribeLiveEvents()
		err := wot.watch(ctx, events)
		closeSub()
		if err != nil {
			return err
		}
	}
}

func (wot *Exporter) watch(ctx context.Context, events <-chan api.Event) error {
	disconnected := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e, ok := <-events:
			if !ok {
				return nil
			}
			if e.Type == api.EventStreamDisconnected || (disconnected && e.Type == api.EventStreamConnected) {
				disconnected = e.Type == api.EventStreamDisconnected
				for _, device := range wot.auto {
					wot.withdrawAuto(device)
				}
				// Reconnecting clients re-read the property after any gap.
				for _, p := range wot.devices {
					if err := wot.set.Replace(p.exposer, wot.authorize); err != nil {
						return err
					}
				}
				continue
			}
			wot.publishAuto(e)
			p, known := wot.devices[e.DeviceID]
			if !known || e.Type != api.EventPropertyChanged {
				continue
			}
			for name, iid := range p.Properties {
				if e.Data["siid"] != iid.SIID || e.Data["piid"] != iid.PIID {
					continue
				}
				if value, ok := miotValue(name, e.Data["value"]); ok {
					if err := p.exposer.PublishProperty(name, value); err != nil {
						return err
					}
				}
			}

		}
	}
}

type woTNativeKey struct{}

type miotSpecProperty struct {
	IID     int              `json:"iid"`
	Type    string           `json:"type"`
	Format  string           `json:"format"`
	Access  []string         `json:"access"`
	Unit    string           `json:"unit"`
	Range   []float64        `json:"value-range"`
	Choices []miotSpecChoice `json:"value-list"`
}

type miotSpecChoice struct {
	Value       float64 `json:"value"`
	Description string  `json:"description"`
}

func (s *Exporter) supportedWoT(r *http.Request, device Device) (map[string]miotSpecProperty, error) {
	found, shared, err := s.source.LookupDevice(r, device.DID)
	if err != nil {
		return nil, err
	}
	urn := found.Spec
	if shared || (device.Type != "sensor" && !strings.HasPrefix(urn, "urn:miot-spec-v2:device:"+device.Type+":")) || !strings.HasPrefix(urn, "urn:miot-spec-v2:device:") {
		return nil, errors.New("WoT requires an owned MIoT device of the configured type")
	}
	raw, err := s.source.ReadDeviceSpecification(r.Context(), urn)
	if err != nil {
		return nil, err
	}
	var spec struct {
		Type     string `json:"type"`
		Services []struct {
			IID        int                `json:"iid"`
			Type       string             `json:"type"`
			Properties []miotSpecProperty `json:"properties"`
		} `json:"services"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil || spec.Type != urn {
		return nil, errors.New("MIoT specification does not match device")
	}
	native := make(map[string]miotSpecProperty)
	for name, iid := range device.Properties {
		for _, svc := range spec.Services {
			if svc.IID != iid.SIID {
				continue
			}
			for _, p := range svc.Properties {
				if p.IID == iid.PIID && supportsProperty(device.Type, name, svc.Type, p) {
					native[name] = p
				}
			}
		}
		if _, ok := native[name]; !ok {
			return nil, fmt.Errorf("device does not expose the allowlisted %s property", name)
		}
	}
	return native, nil
}

func supportsProperty(kind, name, service string, p miotSpecProperty) bool {
	profile, _ := profileFor(name)
	if !slices.Contains(p.Access, "read") || !slices.Contains(p.Access, "notify") || (profile.Writable && !slices.Contains(p.Access, "write")) {
		return false
	}
	svc := func(name string) bool { return strings.HasPrefix(service, "urn:miot-spec-v2:service:"+name+":") }
	prop := func(name string) bool { return strings.HasPrefix(p.Type, "urn:miot-spec-v2:property:"+name+":") }
	numeric := slices.Contains([]string{"uint8", "uint16", "uint32", "int8", "int16", "int32", "float"}, p.Format)
	switch name {
	case "on":
		return svc(kind) && prop("on") && p.Format == "bool"
	case "brightness":
		return svc("light") && prop("brightness") && numeric && p.Unit == "percentage" &&
			len(p.Range) == 3 && (p.Range[0] == 0 || p.Range[0] == 1) && p.Range[1] == 100 && p.Range[2] == 1 && len(p.Choices) == 0
	case "temperature":
		return svc("environment") && prop("temperature") && numeric && p.Unit == "celsius"
	case "humidity":
		return svc("environment") && prop("relative-humidity") && numeric && p.Unit == "percentage"
	case "contact":
		if !(svc("door-window-sensor") || svc("contact-sensor")) ||
			!(prop("door-state") || prop("contact-state")) || !numeric || len(p.Choices) != 2 {
			return false
		}
		closed := func(v miotSpecChoice) bool {
			return v.Value == 0 && (strings.EqualFold(v.Description, "closed") || strings.EqualFold(v.Description, "close"))
		}
		open := func(v miotSpecChoice) bool { return v.Value == 1 && strings.EqualFold(v.Description, "open") }
		return slices.ContainsFunc(p.Choices, closed) && slices.ContainsFunc(p.Choices, open)

	}
	return false
}

func miotValue(name string, value any) (any, bool) {
	if name == "contact" {
		v, ok := value.(float64)
		return v == 0, ok && (v == 0 || v == 1)
	}
	return capabilityValue(name, value)
}

func miotResult(did string, iid mihome.Iid, result any) (mihome.H, error) {
	list, ok := result.([]any)
	if !ok || len(list) != 1 {
		return nil, errors.New("missing MIoT result for outlet property")
	}
	row, ok := list[0].(mihome.H)
	if !ok || row["code"] != float64(0) || row["did"] != did ||
		row["siid"] != float64(iid.Siid) || row["piid"] != float64(iid.Piid) {
		return nil, errors.New("MIoT property did not return a successful matching result")
	}
	return row, nil
}

func (s *Exporter) readWoT(ctx context.Context, did string, iid mihome.Iid, name string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result, err := s.properties.MiotGetProps(did, []mihome.Iid{iid})
	if err != nil {
		return nil, err
	}
	row, err := miotResult(did, iid, result)
	if err != nil {
		return nil, err
	}
	value, ok := miotValue(name, row["value"])
	if !ok {
		return nil, errors.New("MIoT outlet did not report a boolean")
	}
	return value, nil
}

func (s *Exporter) writeWoT(ctx context.Context, did string, iid mihome.Iid, name string, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	value, ok := capabilityValue(name, value)
	if !ok {
		return errors.New("invalid WoT value")
	}
	if name == "brightness" {
		native, _ := ctx.Value(woTNativeKey{}).(map[string]miotSpecProperty)
		p := native[name]
		target := math.Round(value.(float64))
		if len(p.Range) != 3 || target < p.Range[0] || target > p.Range[1] {
			return errors.New("brightness outside the native range")
		}
		value = target
	}
	result, err := s.properties.MiotSetProp(did, iid, value)
	if err != nil {
		return err
	}
	if _, err := miotResult(did, iid, result); err != nil {
		return err
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		actual, err := s.readWoT(ctx, did, iid, name)
		if err == nil && actual == value {
			return nil
		}
	}
	return errors.New("MIoT device did not verify the requested value")
}
