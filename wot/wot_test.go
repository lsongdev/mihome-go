package wot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lsongdev/mihome-go/mihome"
	wot "github.com/lsongdev/wot-go"
	"github.com/lsongdev/wot-go/td"
)

const plugURN = "urn:miot-spec-v2:device:outlet:0000A002:fixture:1"

type woTFixture struct {
	eventsFake
	mu        sync.Mutex
	state     bool
	reads     int
	writes    int
	requested chan bool
}

func (f *woTFixture) HomeDevices(home mihome.Home) ([]mihome.DeviceInfo, error) {
	if home.Shared {
		return []mihome.DeviceInfo{{Did: "shared", SpecType: plugURN}}, nil
	}
	return []mihome.DeviceInfo{{Did: "plug", SpecType: plugURN}, {Did: "unlisted", SpecType: plugURN}}, nil
}

func (f *woTFixture) FetchSpec(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(`{"type":"` + plugURN + `","services":[{"iid":2,"type":"urn:miot-spec-v2:service:outlet:00007805","properties":[{"iid":1,"type":"urn:miot-spec-v2:property:on:00000006","format":"bool","access":["read","write","notify"]}]}]}`), nil
}

func (f *woTFixture) MiotGetProps(did string, iids []mihome.Iid) ([]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return []any{mihome.H{"did": did, "siid": float64(iids[0].Siid), "piid": float64(iids[0].Piid), "code": float64(0), "value": f.state}}, nil
}

func (f *woTFixture) MiotSetProp(did string, iid mihome.Iid, value any) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.requested <- value.(bool)
	return []any{mihome.H{"did": did, "siid": float64(iid.Siid), "piid": float64(iid.Piid), "code": float64(0)}}, nil
}

func (f *woTFixture) report(stream *fakeStream, value bool) {
	f.mu.Lock()
	f.state = value
	f.mu.Unlock()
	stream.events <- mihome.Event{Type: mihome.EventProperty, DeviceID: "plug", Siid: 2, Piid: 1, Value: value}
}

func TestMIoTWoTConsumer(t *testing.T) {
	const token = "fixture-mi"
	fixture := &woTFixture{eventsFake: eventsFake{ready: true}, requested: make(chan bool, 8)}
	stream := newFakeStream()
	s := startAPIFixture(t, fixture, stream)
	server := httptest.NewUnstartedServer(nil)
	exporter, err := New(Config{TLSConfig: TLSConfig{Origin: "https://" + server.Listener.Addr().String()}, GatewayID: "fixture",
		Devices: []Device{{DID: "plug"}, {DID: "shared"}}}, token, s, fixture)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = exporter
	server.StartTLS()
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	done := make(chan error, 1)
	go func() { done <- exporter.Run(ctx) }()
	defer func() { cancel(); <-done }()
	s.awaitSubscription(t, ctx)
	auth := func(_ context.Context, r *http.Request) error {
		r.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
	client := wot.Client{HTTPClient: server.Client(), AuthorizeDescription: auth,
		Authorize: func(ctx context.Context, r *http.Request, _ string, _ td.Object) error { return auth(ctx, r) }}
	address := server.URL + "/things/" + exporter.key("plug")
	thing, err := client.Consume(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	unauth := wot.Client{HTTPClient: server.Client()}
	if _, err := unauth.Consume(ctx, address); err == nil {
		t.Fatal("unauthenticated TD")
	}
	for _, did := range []string{"unlisted", "shared"} {
		if _, err := client.Consume(ctx, server.URL+"/things/"+exporter.key(did)); err == nil {
			t.Fatalf("exposed %s", did)
		}
	}
	if value, err := thing.ReadProperty(ctx, "s2-p1"); err != nil || value != false {
		t.Fatalf("initial on = %v, %v", value, err)
	}
	sub, err := thing.ObserveProperty(ctx, "s2-p1")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := thing.WriteProperty(ctx, "s2-p1", true); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case value := <-fixture.requested:
		if !value {
			t.Fatal("wrong MIoT command")
		}
	case <-ctx.Done():
		t.Fatal("no MIoT command")
	}
	// The write returns as soon as the device accepts the command; it no longer
	// blocks on a read-back, which used to race the Mi Home cloud's asynchronous
	// state propagation and turn accepted writes into false failures. The real
	// state is confirmed through the observed notification below.
	fixture.report(stream, true)
	if value, err := sub.Next(); err != nil || value != true {
		t.Fatalf("confirmed observation = %v, %v", value, err)
	}
	if value, err := thing.ReadProperty(ctx, "s2-p1"); err != nil || value != true {
		t.Fatalf("verified on = %v, %v", value, err)
	}
	stream.events <- mihome.Event{Type: mihome.EventProperty, DeviceID: "plug", Siid: 2, Piid: 9, Value: true}
	stream.events <- mihome.Event{Type: mihome.EventProperty, DeviceID: "unlisted", Siid: 2, Piid: 1, Value: true}
	fixture.report(stream, false)
	if value, err := sub.Next(); err != nil || value != false {
		t.Fatalf("unsolicited observation = %v, %v", value, err)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.writes != 1 {
		t.Fatalf("wrote %d times", fixture.writes)
	}
}
