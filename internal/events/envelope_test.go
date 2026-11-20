package events

import (
	"encoding/json"
	"testing"
	"time"
)

func TestNewEnvelopeEncodesV2Only(t *testing.T) {
	env, err := New(TypeReservationExpired, ReservationExpiredData{ReservationID: "r1", OrderID: "o1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	want := []string{"id", "type", "version", "occurred_at", "source", "correlation_id", "data"}
	if len(m) != len(want) {
		t.Errorf("got %d keys, want %d: %s", len(m), len(want), b)
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Errorf("missing key %q", k)
		}
	}
	if string(m["version"]) != "2" || string(m["source"]) != `"inventory"` || string(m["correlation_id"]) != "null" {
		t.Errorf("unexpected envelope: %s", b)
	}
	if string(m["data"]) != `{"reservation_id":"r1","order_id":"o1"}` {
		t.Errorf("data = %s", m["data"])
	}
	var ts string
	if err := json.Unmarshal(m["occurred_at"], &ts); err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse("2006-01-02T15:04:05Z", ts); err != nil {
		t.Errorf("occurred_at %q is not second-precision UTC: %v", ts, err)
	}
}

func TestNewEnvelopeCorrelationID(t *testing.T) {
	env, err := New(TypeStockLow, StockLowData{SKU: "A"}, "7a1c3a4e-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if env.CorrelationID == nil || *env.CorrelationID != "7a1c3a4e-0000-4000-8000-000000000001" {
		t.Errorf("correlation id not set: %+v", env.CorrelationID)
	}
}

func TestDecodeV2(t *testing.T) {
	body := `{"id":"3d1f1c0e-6f0a-4a7e-9a59-0f4d7b0f1a11","type":"shipment.created","version":2,
		"occurred_at":"2026-11-20T10:00:00Z","source":"shipping","correlation_id":null,
		"data":{"shipment_id":"s1","order_id":"o1","reservation_id":"r1","warehouse_code":"AMS1","carrier":"velo"}}`
	env, err := Decode([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if env.Type != TypeShipmentCreated || env.Version != 2 || env.Source != "shipping" || env.CorrelationID != nil {
		t.Errorf("unexpected: %+v", env)
	}
	if !env.OccurredAt.Equal(time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("occurred_at = %v", env.OccurredAt)
	}
	var d ShipmentCreatedData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.ReservationID != "r1" || d.WarehouseCode != "AMS1" {
		t.Errorf("data = %+v", d)
	}
}

func TestDecodeMixedV1V2PrefersV2(t *testing.T) {
	body := `{"id":"3d1f1c0e-6f0a-4a7e-9a59-0f4d7b0f1a12","type":"product.created","version":2,
		"occurred_at":"2026-11-20T10:00:00Z","source":"core-api","correlation_id":"c0ffee00-0000-4000-8000-000000000000",
		"data":{"sku":"NEW"},
		"event":"product.created","timestamp":1795168800.5,"payload":{"sku":"OLD"},"something_else":true}`
	env, err := Decode([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var d ProductData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.SKU != "NEW" {
		t.Errorf("expected v2 data to win, got %q", d.SKU)
	}
	if env.CorrelationID == nil {
		t.Error("correlation id lost")
	}
}

func TestDecodeV1Only(t *testing.T) {
	body := `{"id":"3d1f1c0e-6f0a-4a7e-9a59-0f4d7b0f1a13","event":"order.cancelled","timestamp":1795168800.25,
		"payload":{"order_id":"o9","reservation_id":null,"reason":"customer request"}}`
	env, err := Decode([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if env.Type != TypeOrderCancelled || env.Version != 1 {
		t.Errorf("unexpected: %+v", env)
	}
	if env.OccurredAt.Unix() != 1795168800 {
		t.Errorf("occurred_at = %v", env.OccurredAt)
	}
	var d OrderCancelledData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.OrderID != "o9" || d.ReservationID != nil {
		t.Errorf("data = %+v", d)
	}
}

func TestDecodeFractionalSeconds(t *testing.T) {
	env, err := Decode([]byte(`{"id":"3d1f1c0e-6f0a-4a7e-9a59-0f4d7b0f1a16","type":"x","occurred_at":"2026-12-01T10:00:00.123Z","data":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !env.OccurredAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 123000000, time.UTC)) {
		t.Errorf("occurred_at = %v", env.OccurredAt)
	}
}

func TestDecodeRejects(t *testing.T) {
	for name, body := range map[string]string{
		"not json":  `{`,
		"no id":     `{"type":"x","data":{}}`,
		"bad id":    `{"id":"42","type":"x","data":{}}`,
		"no type":   `{"id":"3d1f1c0e-6f0a-4a7e-9a59-0f4d7b0f1a14","data":{}}`,
		"json list": `[1,2]`,
	} {
		if _, err := Decode([]byte(body)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDecodeMissingDataBecomesEmptyObject(t *testing.T) {
	env, err := Decode([]byte(`{"id":"3d1f1c0e-6f0a-4a7e-9a59-0f4d7b0f1a15","type":"x","data":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(env.Data) != `{}` {
		t.Errorf("data = %s", env.Data)
	}
}

func TestRoundTrip(t *testing.T) {
	in, err := New(TypeReservationCommitted, ReservationCommittedData{
		ReservationID: "r", OrderID: "o", ShipmentID: "s", WarehouseCode: "LEJ1",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(in)
	out, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if out.ID != in.ID || out.Type != in.Type || !out.OccurredAt.Equal(in.OccurredAt) || string(out.Data) != string(in.Data) {
		t.Errorf("round trip mismatch:\n in=%+v\nout=%+v", in, out)
	}
}
