package wot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lsongdev/mihome-go/api"
	"github.com/lsongdev/mihome-go/mihome"
	"github.com/lsongdev/wot-go/td"
)

type inventoryFixture struct {
	woTFixture
	inventoryMu sync.Mutex
	owned       []mihome.DeviceInfo
}

func (f *inventoryFixture) HomeDevices(home mihome.Home) ([]mihome.DeviceInfo, error) {
	f.inventoryMu.Lock()
	defer f.inventoryMu.Unlock()
	if home.Shared {
		return []mihome.DeviceInfo{{Did: "shared", SpecType: plugURN}}, nil
	}
	return append([]mihome.DeviceInfo(nil), f.owned...), nil
}

func TestExposeAllInventory(t *testing.T) {
	f := &inventoryFixture{owned: []mihome.DeviceInfo{
		{Did: "plug", SpecType: plugURN}, {Did: "excluded", SpecType: plugURN}, {Did: "unsupported"},
	}}
	f.ready = true
	server := httptest.NewUnstartedServer(nil)
	exporter, err := New(Config{TLSConfig: TLSConfig{Origin: "https://" + server.Listener.Addr().String()}, GatewayID: "all",
		ExposeAll: true, ExcludeDevices: []string{"excluded"}}, "token", api.New(f, api.Options{}), f)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = exporter
	server.StartTLS()
	defer server.Close()
	call := func(path string, authorized bool) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if authorized {
			req.Header.Set("Authorization", "Bearer token")
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	list := func(want int) {
		t.Helper()
		res := call("/things", true)
		defer res.Body.Close()
		var items []td.Description
		if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&items) != nil || len(items) != want {
			t.Fatalf("collection: %d, %d want %d", res.StatusCode, len(items), want)
		}
	}
	status := func(did string, authorized bool, want int) {
		t.Helper()
		res := call("/things/"+exporter.key(did), authorized)
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("device %s: %d want %d", did, res.StatusCode, want)
		}
	}
	list(1)
	status("plug", true, 200)
	status("plug", false, 401)
	status("excluded", true, 404)
	status("shared", true, 404)
	status("unsupported", true, 404)
	f.inventoryMu.Lock()
	f.owned = []mihome.DeviceInfo{{Did: "new", SpecType: plugURN}}
	f.inventoryMu.Unlock()
	list(1)
	status("plug", true, 404)
	status("new", true, 200)
}

func TestSelectionPolicy(t *testing.T) {
	for _, c := range []Config{
		{}, {ExposeAll: true, Devices: []Device{{DID: "plug"}}},
		{Devices: []Device{{DID: "plug"}}, ExcludeDevices: []string{"plug"}},
		{ExposeAll: true, ExcludeDevices: []string{"bad/id"}},
		{Devices: []Device{{DID: "plug"}, {DID: "plug"}}},
	} {
		if _, _, err := c.selection(); err == nil {
			t.Errorf("accepted invalid selection: %+v", c)
		}
	}
}
