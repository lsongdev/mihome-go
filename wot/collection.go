package wot

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/lsongdev/wot-go/td"
)

// listThings enumerates only explicitly authorized, currently eligible Things.
// Skipped entries are reported separately so consumers cannot mistake a partial
// collection for proof that previously registered devices were removed.
func (s *Exporter) listThings(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refreshInventoryLocked(r); err != nil {
		http.Error(w, "WoT inventory unavailable", http.StatusServiceUnavailable)
		return
	}
	descriptions := make([]*td.Description, 0, len(s.auto))
	skipped := 0
	for _, device := range s.auto {
		if err := s.ensureAuto(r, device); err != nil {
			if !errors.Is(err, errUnsupported) {
				skipped++
			}
			continue
		}
		d, err := device.exposer.Description()
		if err != nil || d.Set("links", []map[string]string{{"rel": "self", "href": device.address}}) != nil {
			skipped++
			continue
		}
		descriptions = append(descriptions, d)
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
