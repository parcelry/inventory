package reservation

import (
	"reflect"
	"testing"
)

func TestMerge(t *testing.T) {
	got := Merge([]Line{{"B", 1}, {"A", 2}, {"B", 3}})
	want := []Line{{"A", 2}, {"B", 4}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestAllocate(t *testing.T) {
	whs := []string{"LEJ1", "AMS1"}
	stock := map[string]map[string]int{
		"AMS1": {"A": 5, "B": 0},
		"LEJ1": {"A": 10, "B": 4},
	}

	tests := []struct {
		name      string
		lines     []Line
		preferred string
		wantCode  string
		wantShort []Shortfall
	}{
		{"first by code order", []Line{{"A", 5}}, "", "AMS1", nil},
		{"falls through to second", []Line{{"A", 6}}, "", "LEJ1", nil},
		{"preferred wins when it can cover", []Line{{"A", 1}}, "LEJ1", "LEJ1", nil},
		{"preferred cannot cover", []Line{{"A", 1}, {"B", 1}}, "AMS1", "LEJ1", nil},
		{"unknown preferred ignored", []Line{{"A", 1}}, "XXX9", "AMS1", nil},
		{"no split across warehouses", []Line{{"A", 12}}, "", "", []Shortfall{{"A", 12, 5}}},
		{"closest warehouse reported", []Line{{"A", 6}, {"B", 9}}, "", "", []Shortfall{{"B", 9, 4}}},
		{"unknown sku", []Line{{"ZZZ", 1}}, "", "", []Shortfall{{"ZZZ", 1, 0}}},
		{"exact quantity", []Line{{"A", 10}, {"B", 4}}, "", "LEJ1", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, short, ok := Allocate(tc.lines, whs, stock, tc.preferred)
			if ok != (tc.wantCode != "") || code != tc.wantCode {
				t.Fatalf("code=%q ok=%v, want %q", code, ok, tc.wantCode)
			}
			if !reflect.DeepEqual(short, tc.wantShort) {
				t.Errorf("shortfalls=%v want %v", short, tc.wantShort)
			}
		})
	}
}

func TestAllocateNoWarehouses(t *testing.T) {
	_, short, ok := Allocate([]Line{{"A", 2}}, nil, nil, "")
	if ok || len(short) != 1 || short[0].Available != 0 {
		t.Errorf("ok=%v short=%v", ok, short)
	}
}

func TestAllocateDoesNotMutateInput(t *testing.T) {
	whs := []string{"LEJ1", "AMS1"}
	Allocate([]Line{{"A", 1}}, whs, map[string]map[string]int{"LEJ1": {"A": 1}}, "LEJ1")
	if whs[0] != "LEJ1" || whs[1] != "AMS1" {
		t.Errorf("input slice reordered: %v", whs)
	}
}
