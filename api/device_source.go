package api

import (
	"context"
	"encoding/json"
	"net/http"
)

// LookupDevice returns the API's existing device record and home ownership
// for sibling adapters. The request retains the native lookup/cache policy.
func (s *Server) LookupDevice(r *http.Request, did string) (Device, bool, error) {
	request := r.Clone(r.Context())
	request.SetPathValue("did", did)
	found, err := s.findDevice(request)
	return found.Device, found.Shared, err
}

// ReadDeviceSpecification reads the unlocalized raw specification using the
// native cache. An adapter authorizing controls requires a fresh cache entry.
func (s *Server) ReadDeviceSpecification(ctx context.Context, urn string) (json.RawMessage, error) {
	return cached(s, specCachePrefix+urn, s.options.SpecTTL, false, false, func() (json.RawMessage, error) {
		return s.service.FetchSpec(ctx, urn)
	})
}

// SubscribeLiveEvents observes the native event stream without replaying
// prior device events. The caller owns the returned unsubscribe function.
func (s *Server) SubscribeLiveEvents() (<-chan Event, func()) {
	_, stream, unsubscribe := s.hub.subscribe(^uint64(0))
	return stream, unsubscribe
}

// ListOwnedDevices returns a deduplicated snapshot using the native home
// cache policy. Shared-home membership alone never grants export access.
func (s *Server) ListOwnedDevices(r *http.Request) ([]Device, error) {
	homes, err := s.allHomes(r)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	out := make([]Device, 0)
	for _, home := range homes {
		if home.Shared {
			continue
		}
		for _, d := range home.Devices {
			if !seen[d.Did] {
				seen[d.Did] = true
				out = append(out, d)
			}
		}
	}
	return out, nil
}
