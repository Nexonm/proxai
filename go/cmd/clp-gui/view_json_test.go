package main

import (
	"encoding/json"
	"testing"
)

func TestRouteRowFailedUsesFrontendJSONName(t *testing.T) {
	data, err := json.Marshal(RouteRow{Failed: true})
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err = json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if row["failed"] != true {
		t.Fatalf("missing failed field in %s", data)
	}
	if _, ok := row["Failed"]; ok {
		t.Fatal("unexpected Go field name")
	}
}
