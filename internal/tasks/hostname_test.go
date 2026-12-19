package tasks

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"go.uber.org/zap"
)

// Inventory names the machine it was collected on, on every platform: the
// field is filled by the one constructor the collectors share, so a platform
// that built its own Inventory literal would fail here.
func TestInventoryCarriesHostname(t *testing.T) {
	want, err := os.Hostname()
	if err != nil || want == "" {
		t.Skipf("this machine has no hostname to compare with: %v", err)
	}

	e := NewExecutor(zap.NewNop(), 5*time.Second, context.Background())
	inv, _ := e.CollectInventory("v1.2.3") // the stub platforms error, but still return one
	if inv == nil {
		t.Fatal("CollectInventory returned no inventory")
	}
	if inv.Hostname != want {
		t.Errorf("inventory hostname = %q, want %q", inv.Hostname, want)
	}

	data, err := json.Marshal(inv)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if wire["hostname"] != want {
		t.Errorf(`payload "hostname" = %v, want %q`, wire["hostname"], want)
	}
}

// A hostname the OS would not give is left out of the payload, not sent as "".
func TestInventoryOmitsAnUnknownHostname(t *testing.T) {
	data, err := json.Marshal(Inventory{Code: "srv-01"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if v, ok := wire["hostname"]; ok {
		t.Errorf(`payload has "hostname" = %v, want it absent`, v)
	}
}
