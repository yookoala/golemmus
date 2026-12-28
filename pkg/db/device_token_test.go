package db

import (
	"testing"
	"time"
)

func TestPairedDeviceLifecycle(t *testing.T) {
	database, err := InitDB(":memory:")
	if err != nil {
		t.Fatalf("InitDB: %v", err)
	}

	rawToken := "gdt_secret_token_value_12345"
	hash := HashDeviceToken(rawToken)
	dev := &PairedDevice{
		Name:        "Chrome on Android",
		UserID:      "alice",
		DisplayName: "Alice",
		TokenHash:   hash,
	}
	if err := database.CreatePairedDevice(dev); err != nil {
		t.Fatalf("CreatePairedDevice: %v", err)
	}
	if dev.ID == "" {
		t.Fatalf("expected generated device ID")
	}

	// Lookup by hash succeeds.
	found, err := database.LookupActivePairedDeviceByHash(hash)
	if err != nil {
		t.Fatalf("LookupActivePairedDeviceByHash: %v", err)
	}
	if found == nil || found.ID != dev.ID || found.UserID != "alice" || found.Name != "Chrome on Android" {
		t.Fatalf("unexpected lookup result: %+v", found)
	}

	// Raw token never matches directly.
	notFound, err := database.LookupActivePairedDeviceByHash(rawToken)
	if err != nil {
		t.Fatalf("LookupActivePairedDeviceByHash(raw): %v", err)
	}
	if notFound != nil {
		t.Fatalf("expected nil for raw token lookup, got %+v", notFound)
	}

	// Touch updates LastUsedAt.
	later := dev.LastUsedAt.Add(10 * time.Minute).UTC()
	if err := database.TouchPairedDeviceLastUsed(dev.ID, later); err != nil {
		t.Fatalf("TouchPairedDeviceLastUsed: %v", err)
	}
	found, err = database.LookupActivePairedDeviceByHash(hash)
	if err != nil {
		t.Fatalf("Lookup after touch: %v", err)
	}
	if found.LastUsedAt.Before(later.Add(-time.Second)) {
		t.Fatalf("expected LastUsedAt >= %v, got %v", later, found.LastUsedAt)
	}

	// List active devices returns 1.
	active, err := database.ListPairedDevices(false)
	if err != nil {
		t.Fatalf("ListPairedDevices(false): %v", err)
	}
	if len(active) != 1 || active[0].ID != dev.ID {
		t.Fatalf("expected 1 active device, got %+v", active)
	}

	// Revoke returns true on first call, false on second call.
	revoked, err := database.RevokePairedDevice(dev.ID)
	if err != nil {
		t.Fatalf("RevokePairedDevice: %v", err)
	}
	if !revoked {
		t.Fatalf("expected first revoke to return true")
	}
	revokedAgain, err := database.RevokePairedDevice(dev.ID)
	if err != nil {
		t.Fatalf("RevokePairedDevice(again): %v", err)
	}
	if revokedAgain {
		t.Fatalf("expected second revoke to return false")
	}

	// Lookup after revoke returns nil.
	afterRevoke, err := database.LookupActivePairedDeviceByHash(hash)
	if err != nil {
		t.Fatalf("Lookup after revoke: %v", err)
	}
	if afterRevoke != nil {
		t.Fatalf("expected nil after revoke, got %+v", afterRevoke)
	}

	// List without revoked returns 0; with revoked returns 1 with RevokedAt set.
	active, err = database.ListPairedDevices(false)
	if err != nil {
		t.Fatalf("ListPairedDevices(false) after revoke: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected 0 active devices, got %d", len(active))
	}
	all, err := database.ListPairedDevices(true)
	if err != nil {
		t.Fatalf("ListPairedDevices(true): %v", err)
	}
	if len(all) != 1 || all[0].RevokedAt == nil {
		t.Fatalf("expected 1 revoked device, got %+v", all)
	}
}
