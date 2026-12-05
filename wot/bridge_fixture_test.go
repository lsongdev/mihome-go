package wot

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"

	"github.com/lsongdev/mihome-go/mihome"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const bridgeLightURN = "urn:miot-spec-v2:device:light:0000A001:fixture-light:1"

var bridgeLightProperties = map[string]Property{
	"on": {SIID: 2, PIID: 1}, "brightness": {SIID: 2, PIID: 2},
	"temperature": {SIID: 3, PIID: 1}, "humidity": {SIID: 3, PIID: 2},
	"contact": {SIID: 4, PIID: 1},
}

type bridgeMiot struct {
	eventsFake
	mu     sync.Mutex
	values map[mihome.Iid]any
	writes chan string
}

func (f *bridgeMiot) HomeDevices(home mihome.Home) ([]mihome.DeviceInfo, error) {
	if home.Shared {
		return nil, nil
	}
	return []mihome.DeviceInfo{{Did: "plug", SpecType: bridgeLightURN}}, nil
}

func (f *bridgeMiot) FetchSpec(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(`{"type":"` + bridgeLightURN + `","services":[
		{"iid":2,"type":"urn:miot-spec-v2:service:light:00007802","properties":[
			{"iid":1,"type":"urn:miot-spec-v2:property:on:00000006","format":"bool","access":["read","write","notify"]},
			{"iid":2,"type":"urn:miot-spec-v2:property:brightness:0000000D","format":"uint8","access":["read","write","notify"],"unit":"percentage","value-range":[1,100,1]}]},
		{"iid":3,"type":"urn:miot-spec-v2:service:environment:0000780A","properties":[
			{"iid":1,"type":"urn:miot-spec-v2:property:temperature:00000020","format":"float","access":["read","notify"],"unit":"celsius"},
			{"iid":2,"type":"urn:miot-spec-v2:property:relative-humidity:0000000C","format":"uint8","access":["read","notify"],"unit":"percentage"}]},
		{"iid":4,"type":"urn:miot-spec-v2:service:door-window-sensor:00007842","properties":[
			{"iid":1,"type":"urn:miot-spec-v2:property:door-state:0000007C","format":"uint8","access":["read","notify"],"value-list":[{"value":0,"description":"Closed"},{"value":1,"description":"Open"}]}]}
	]}`), nil
}

func (f *bridgeMiot) MiotGetProps(did string, iids []mihome.Iid) ([]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	iid := iids[0]
	row := bridgeRow(did, iid)
	row["value"] = f.values[iid]
	return []any{row}, nil
}

func (f *bridgeMiot) MiotSetProp(did string, iid mihome.Iid, value any) (any, error) {
	if did != "plug" || (iid != bridgeLightProperties["on"].iid() && iid != bridgeLightProperties["brightness"].iid()) {
		return nil, fmt.Errorf("unexpected MIoT write to %s %v", did, iid)
	}
	f.writes <- fmt.Sprint(value)
	return []any{bridgeRow(did, iid)}, nil
}

func bridgeRow(did string, iid mihome.Iid) mihome.H {
	return mihome.H{"did": did, "siid": float64(iid.Siid), "piid": float64(iid.Piid), "code": float64(0)}
}

func (f *bridgeMiot) report(stream *fakeStream, name string, value any) {
	iid := bridgeLightProperties[name].iid()
	f.mu.Lock()
	f.values[iid] = value
	f.mu.Unlock()
	stream.events <- mihome.Event{Type: mihome.EventProperty, DeviceID: "plug", Siid: iid.Siid, Piid: iid.Piid, Value: value}
}

func TestBridgeExporterFixture(t *testing.T) {
	token := os.Getenv("WOT_TEST_TOKEN")
	if token == "" {
		t.Skip("started by the cross-gateway bridge test")
	}
	server := httptest.NewUnstartedServer(nil)
	defer func() { server.CloseClientConnections(); server.Close() }()
	origin := "https://" + server.Listener.Addr().String()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fixture := &bridgeMiot{eventsFake: eventsFake{ready: true}, writes: make(chan string, 8), values: map[mihome.Iid]any{
		bridgeLightProperties["on"].iid(): false, bridgeLightProperties["brightness"].iid(): float64(20),
		bridgeLightProperties["humidity"].iid(): float64(45), bridgeLightProperties["contact"].iid(): float64(0),
	}}
	stream := newFakeStream()
	s := startAPIFixture(t, fixture, stream)
	exporter, err := New(Config{TLSConfig: TLSConfig{Origin: origin}, GatewayID: "bridge-fixture",
		Devices: []Device{{DID: "plug", Type: "light", Properties: bridgeLightProperties}}}, token, s, fixture)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = exporter
	server.StartTLS()
	go exporter.Run(ctx)
	s.awaitSubscription(t, ctx)
	for key := range exporter.keys {
		serveBridgeFixture(t, server, "/things/"+key, fixture.writes, func(line string) {
			switch line {
			case "true", "false":
				fixture.report(stream, "on", line == "true")
			default:
				name, raw, _ := strings.Cut(line, " ")
				value, err := strconv.ParseFloat(raw, 64)
				if err != nil {
					t.Fatal(err)
				}
				fixture.report(stream, name, value)
			}
		})
	}

}

func serveBridgeFixture(t *testing.T, server *httptest.Server, path string, writes <-chan string, report func(string)) {
	t.Helper()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(os.Getenv("WOT_TEST_CA"), ca, 0600); err != nil {
		t.Fatal(err)
	}
	fmt.Println("ready", server.URL+path)
	lines := make(chan string)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-t.Context().Done():
				return
			}
		}
	}()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				return
			}
			value, ok := strings.CutPrefix(line, "report ")
			if !ok {
				t.Fatalf("unexpected test command %q", line)
			}
			report(value)

		case value := <-writes:
			fmt.Println("write", value)
		}
	}
}
