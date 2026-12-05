package wot

import (
	"testing"

	"github.com/lsongdev/wot-go/td"
)

func TestDeriveNativeSpec(t *testing.T) {
	const urn = "urn:miot-spec-v2:device:light:0000A001:fixture:1"
	raw := []byte(`{"type":"` + urn + `","services":[{"iid":2,"properties":[
		{"iid":1,"type":"urn:miot-spec-v2:property:on:00000006","format":"bool","access":["read","write","notify"]},
		{"iid":2,"format":"uint8","access":["read","write"],"unit":"percentage","value-range":[1,100,1]},
		{"iid":3,"format":"uint8","access":["read"],"value-list":[{"value":0},{"value":2}]},
		{"iid":4,"format":"string","access":["write"]},
		{"iid":5,"format":"unknown","access":["read"]}],
		"events":[{"iid":1,"type":"urn:miot-spec-v2:event:pressed:00005001","description":"Pressed"}]}]}`)
	props, events, err := deriveSpec(raw, urn)
	if err != nil || len(props) != 4 || len(events) != 1 {
		t.Fatalf("conversion: %v %v %v", props, events, err)
	}
	if props[0].Name != "s2-p1" || !props[0].Notify || !props[0].Write || props[1].Notify || props[3].Read {
		t.Fatal("incorrect native access mapping")
	}
	schema := td.DataSchema{Object: props[1].Schema}
	if schema.ValidateValue(0) == nil || schema.ValidateValue(10) != nil {
		t.Fatal("native range not retained")
	}
	if (td.DataSchema{Object: props[2].Schema}).ValidateValue(1) == nil {
		t.Fatal("native enum not retained")
	}
	if _, _, err := deriveSpec(raw, "different"); err == nil {
		t.Fatal("mismatched spec accepted")
	}
}
