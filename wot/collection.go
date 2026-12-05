package wot

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"

	wot "github.com/lsongdev/wot-go"
	"github.com/lsongdev/wot-go/td"
)

// listThings enumerates only explicitly authorized, currently eligible Things.
// Skipped entries are reported separately so consumers cannot mistake a partial
// collection for proof that previously registered devices were removed.
func (s *Exporter) listThings(w http.ResponseWriter, r *http.Request) {
	descriptions := make([]*td.Description, 0, len(s.keys)+len(s.auto))
	skipped := 0
	add := func(e *wot.Exposer, address string) {
		d, err := e.Description()
		if err != nil {
			skipped++
			return
		}
		if err := d.Set("links", []map[string]string{{"rel": "self", "href": address}}); err != nil {
			skipped++
			return
		}
		descriptions = append(descriptions, d)
	}
	for _, device := range s.auto {
		if err := s.ensureAuto(r, device); err != nil {
			skipped++
			continue
		}
		device.mu.Lock()
		if device.exposer != nil {
			add(device.exposer, device.address)
		} else {
			skipped++
		}
		device.mu.Unlock()
	}
	for key, did := range s.keys {
		p := s.devices[did]
		if _, err := s.supportedWoT(r, p.Device); err != nil {
			skipped++
			continue
		}
		// Read the actual description to find its public URL from the form.
		d, err := p.exposer.Description()
		if err != nil {
			skipped++
			continue
		}
		var properties map[string]td.Object
		if err := d.Get("properties", &properties); err != nil {
			skipped++
			continue
		}
		for _, property := range properties {
			forms, err := property.Forms()
			if err == nil && len(forms) > 0 {
				u, err := forms[0].ResolveHref("")
				if err == nil {
					u.Path = thingsPath + "/" + key
					u.RawPath, u.RawQuery, u.Fragment = "", "", ""
					add(p.exposer, u.String())
					break
				}
			}
		}
	}
	sort.Slice(descriptions, func(i, j int) bool {
		var a, b string
		_ = descriptions[i].Get("id", &a)
		_ = descriptions[j].Get("id", &b)
		return a < b
	})
	raw, err := json.Marshal(descriptions)
	if err != nil || len(raw) > 16<<20 || len(descriptions) > 1024 {
		http.Error(w, "WoT collection exceeds limits", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/ld+json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-WoT-Skipped", fmt.Sprint(skipped))
	_, _ = w.Write(raw)
}
