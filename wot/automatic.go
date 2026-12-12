package wot

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lsongdev/mihome-go/api"
	"github.com/lsongdev/mihome-go/mihome"
	wot "github.com/lsongdev/wot-go"
	"github.com/lsongdev/wot-go/td"
)

// autoDevice is an explicitly authorized device, not a manually authored TD.
// Exporter.mu serializes refresh, withdrawal and notification routing.
type autoDevice struct {
	did, id, address string
	found            api.Device
	hash             [32]byte
	exposer          *wot.Exposer
	properties       []nativeProperty
	events           []nativeEvent
}

type nativeProperty struct {
	Name                string
	IID                 mihome.Iid
	Schema              td.Object
	Read, Write, Notify bool
}

type nativeEvent struct {
	Name   string
	SIID   int
	EIID   int
	Schema td.Object
}

type nativeSpec struct {
	Type     string `json:"type"`
	Services []struct {
		IID        int `json:"iid"`
		Type       string
		Properties []struct {
			IID         int
			Type        string
			Description string
			Format      string
			Access      []string
			Unit        string
			Range       []float64 `json:"value-range"`
			Choices     []struct {
				Value json.RawMessage
			} `json:"value-list"`
		}
		Events []struct {
			IID         int
			Type        string
			Description string
			Arguments   []int
		}
	} `json:"services"`
}

func deriveSpec(raw []byte, urn string) ([]nativeProperty, []nativeEvent, error) {
	var spec nativeSpec
	if err := json.Unmarshal(raw, &spec); err != nil || spec.Type != urn || !strings.HasPrefix(urn, "urn:miot-spec-v2:device:") {
		return nil, nil, errors.New("MIoT specification does not match device")
	}
	var props []nativeProperty
	var events []nativeEvent
	seen := make(map[string]bool)
	for _, service := range spec.Services {
		if service.IID <= 0 {
			continue
		}
		for _, p := range service.Properties {
			if p.IID <= 0 {
				continue
			}
			read := slices.Contains(p.Access, "read")
			write := slices.Contains(p.Access, "write")
			if !read && !write {
				continue // observation-only affordances are not yet supported
			}
			schema := make(td.Object)
			kind, low, high, ok := nativeFormat(p.Format)
			if !ok {
				continue
			}
			_ = schema.Set("type", kind)
			if kind == "integer" {
				_ = schema.Set("minimum", low)
				_ = schema.Set("maximum", high)
			}
			if p.Unit != "" && (kind == "number" || kind == "integer") {
				_ = schema.Set("unit", p.Unit)
			}
			if p.Description != "" {
				_ = schema.Set("title", p.Description)
			}
			if strings.HasPrefix(p.Type, "urn:miot-spec-v2:property:") {
				_ = schema.Set("@type", p.Type)
			}
			if len(p.Range) != 0 {
				if (kind != "number" && kind != "integer") || len(p.Range) != 3 || p.Range[0] > p.Range[1] || p.Range[2] <= 0 || (kind == "integer" && (p.Range[0] < low || p.Range[1] > high || math.Trunc(p.Range[0]) != p.Range[0] || math.Trunc(p.Range[1]) != p.Range[1] || math.Trunc(p.Range[2]) != p.Range[2])) {
					continue
				}
				_ = schema.Set("minimum", p.Range[0])
				_ = schema.Set("maximum", p.Range[1])
				// JSON Schema multipleOf is relative to zero. Do not invent
				// an equivalent constraint for a nonzero-offset native range.
				if math.Abs(p.Range[0]/p.Range[2]-math.Round(p.Range[0]/p.Range[2])) < 1e-8 {
					_ = schema.Set("multipleOf", p.Range[2])
				} else {
					// Fail closed for writes whose step we cannot describe.
					write = false
				}
				if !read && !write {
					continue
				}
			}
			if len(p.Choices) > 0 {
				values := make([]json.RawMessage, 0, len(p.Choices))
				for _, choice := range p.Choices {
					values = append(values, choice.Value)
				}
				if err := schema.Set("enum", values); err != nil {
					continue
				}
			}
			if err := td.ValidateDataSchema(schema); err != nil {
				continue
			}
			name := fmt.Sprintf("s%d-p%d", service.IID, p.IID)
			if seen[name] {
				return nil, nil, errors.New("duplicate MIoT property IID")
			}
			seen[name] = true
			props = append(props, nativeProperty{Name: name, IID: mihome.Iid{Siid: service.IID, Piid: p.IID}, Schema: schema, Read: read, Write: write, Notify: read && slices.Contains(p.Access, "notify")})
		}
		for _, event := range service.Events {
			if event.IID <= 0 {
				continue
			}
			name := fmt.Sprintf("s%d-e%d", service.IID, event.IID)
			if seen[name] {
				return nil, nil, errors.New("duplicate MIoT event IID")
			}
			seen[name] = true
			schema := make(td.Object)
			_ = schema.Set("title", event.Description)
			_ = schema.Set("@type", event.Type)
			// Preserve the native event arguments; the cloud may deliver
			// different envelope shapes. Do not invent positional semantics.
			_ = schema.Set("data", map[string]any{})
			events = append(events, nativeEvent{Name: name, SIID: service.IID, EIID: event.IID, Schema: schema})
		}
	}
	return props, events, nil
}

func nativeFormat(format string) (string, float64, float64, bool) {
	switch format {
	case "bool":
		return "boolean", 0, 0, true
	case "string":
		return "string", 0, 0, true
	case "float", "double":
		return "number", 0, 0, true
	case "uint8":
		return "integer", 0, 255, true
	case "uint16":
		return "integer", 0, 65535, true
	case "uint32":
		return "integer", 0, 4294967295, true
	case "int8":
		return "integer", -128, 127, true
	case "int16":
		return "integer", -32768, 32767, true
	case "int32":
		return "integer", -2147483648, 2147483647, true
	default:
		return "", 0, 0, false
	}
}

var errUnsupported = errors.New("no supported MIoT affordances")

func (s *Exporter) ensureAuto(r *http.Request, d *autoDevice) error {
	// Recheck ownership and the specification for every new request using
	// the native API cache. A failed eligibility check withdraws the Thing.
	found := d.found
	raw, err := s.source.ReadDeviceSpecification(r.Context(), found.Spec)
	if err != nil {
		s.withdrawAuto(d)
		return err
	}
	hash := sha256.Sum256(append(append([]byte(nil), raw...), []byte("\x00"+found.Name+"\x00"+found.Model)...))
	if d.exposer != nil && hash == d.hash {
		return nil
	}
	props, events, err := deriveSpec(raw, found.Spec)
	if err != nil {
		s.dropAutoLocked(d)
		return err
	}
	if len(props)+len(events) == 0 {
		s.dropAutoLocked(d)
		return errUnsupported
	}
	title := found.Name
	if title == "" {
		title = found.Model
	}
	if title == "" {
		title = "MIoT device"
	}
	desc := td.New(title)
	_ = desc.Set("id", d.id)
	_ = desc.Set("@type", found.Spec)
	_ = desc.Set("security", "token")
	_ = desc.Set("securityDefinitions", map[string]any{"token": map[string]string{"scheme": "bearer", "in": "header"}})
	e, err := wot.NewExposer(d.address, desc)
	if err != nil {
		s.dropAutoLocked(d)
		return err
	}
	for _, p := range props {
		var read wot.ReadHandler
		var write wot.WriteHandler
		if p.Read {
			read = func(ctx context.Context) (any, error) { return s.readNative(ctx, d.did, p.IID) }
		}
		if p.Write {
			write = func(ctx context.Context, value any) error { return s.writeNative(ctx, d.did, p, value) }
		}
		if err := e.AddProperty(p.Name, p.Schema, read, write); err != nil {
			s.dropAutoLocked(d)
			return err
		}
		if p.Notify {
			if err := e.EnableObservation(p.Name); err != nil {
				s.dropAutoLocked(d)
				return err
			}
		}
	}
	for _, ev := range events {
		if err := e.AddEvent(ev.Name, ev.Schema); err != nil {
			s.dropAutoLocked(d)
			return err
		}
	}
	if d.exposer == nil {
		err = s.set.Register(e, s.authorize)
	} else {
		err = s.set.Replace(e, s.authorize)
	}
	if err != nil {
		s.dropAutoLocked(d)
		return err
	}
	d.hash, d.exposer, d.properties, d.events = hash, e, props, events
	return nil
}

func (s *Exporter) dropAutoLocked(d *autoDevice) {
	if d.exposer != nil {
		s.set.Unregister(d.id)
		d.exposer = nil
	}
}

func (s *Exporter) withdrawAuto(d *autoDevice) {
	s.dropAutoLocked(d)
}

func (s *Exporter) publishAuto(event api.Event) {
	for _, d := range s.auto {
		if d.did != event.DeviceID {
			continue
		}
		if d.exposer != nil {
			switch event.Type {
			case api.EventPropertyChanged:
				for _, p := range d.properties {
					if p.Notify && event.Data["siid"] == p.IID.Siid && event.Data["piid"] == p.IID.Piid {
						// Invalid upstream reports are not propagated and must
						// not terminate the gateway's event loop.
						_ = d.exposer.PublishProperty(p.Name, event.Data["value"])
					}
				}
			case api.EventDeviceEvent:
				for _, ev := range d.events {
					if event.Data["siid"] == ev.SIID && event.Data["eiid"] == ev.EIID {
						_ = d.exposer.EmitEvent(ev.Name, event.Data["arguments"])
					}
				}
			}
		}
	}
}

func (s *Exporter) readNative(ctx context.Context, did string, iid mihome.Iid) (any, error) {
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
	value, ok := row["value"]
	if !ok {
		return nil, errors.New("missing MIoT property value")
	}
	return value, nil
}

func (s *Exporter) writeNative(ctx context.Context, did string, p nativeProperty, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	result, err := s.properties.MiotSetProp(did, p.IID, value)
	if err != nil {
		log.Printf("WoT write failed phase=cloud_request siid=%d piid=%d error_type=%T", p.IID.Siid, p.IID.Piid, err)
		return err
	}
	if _, err := miotResult(did, p.IID, result); err != nil {
		var rejected *miotPropertyError
		if errors.As(err, &rejected) {
			log.Printf("WoT write failed phase=device_rejected siid=%d piid=%d miot_code=%.0f", p.IID.Siid, p.IID.Piid, rejected.code)
		} else {
			log.Printf("WoT write failed phase=invalid_response siid=%d piid=%d", p.IID.Siid, p.IID.Piid)
		}
		return err
	}
	if !p.Read {
		return nil // write-only properties have no readback operation
	}
	expected, err := json.Marshal(value)
	if err != nil {
		return err
	}
	reads, mismatches := 0, 0
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		actual, err := s.readNative(ctx, did, p.IID)
		reads++
		if err == nil {
			raw, err := json.Marshal(actual)
			if err == nil {
				if string(raw) == string(expected) || sameNumber(raw, expected) {
					return nil
				}
				mismatches++
			}
		}
	}
	log.Printf("WoT write failed phase=readback siid=%d piid=%d reads=%d mismatches=%d", p.IID.Siid, p.IID.Piid, reads, mismatches)
	return errors.New("MIoT device did not verify requested value")
}

func sameNumber(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 || a[0] == '"' || b[0] == '"' || string(a) == "null" || string(b) == "null" {
		return false
	}
	var x, y json.Number
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	u, err1 := x.Float64()
	v, err2 := y.Float64()
	return err1 == nil && err2 == nil && u == v
}
