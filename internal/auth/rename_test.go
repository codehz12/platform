package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRenamePersistsAndPreservesDeviceState(t *testing.T) {
	key := newTestKey(t)
	ctx := context.Background()
	env := newTestEnv(t)
	id, _ := env.pair("tablet", key)
	token := env.issueToken(id, env.challenge(id), key)

	requireNoError(t, env.m.Rename(ctx, id, "客厅平板"))
	list, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(list) != 1 || list[0].Name != "客厅平板" || list[0].Role != RoleOperator {
		t.Fatalf("after Rename = %+v", list)
	}
	saved := env.store.savedDevices()
	if len(saved) != 1 || saved[0].Name != "客厅平板" || saved[0].Role != RoleOperator {
		t.Fatalf("saved after Rename = %+v", saved)
	}

	// Idempotent same name: no extra write.
	saves := env.store.saveCount()
	requireNoError(t, env.m.Rename(ctx, id, "客厅平板"))
	if env.store.saveCount() != saves {
		t.Fatalf("idempotent Rename wrote store")
	}

	// Existing token continues to authenticate after the rename.
	dev, err := env.m.Authenticate(ctx, id, token)
	requireNoError(t, err)
	if dev.Name != "客厅平板" || dev.Role != RoleOperator {
		t.Fatalf("Authenticate after Rename = %+v", dev)
	}

	// Empty name clears the display name and is persisted.
	requireNoError(t, env.m.Rename(ctx, id, ""))
	saved = env.store.savedDevices()
	if len(saved) != 1 || saved[0].Name != "" || saved[0].Role != RoleOperator {
		t.Fatalf("saved after clearing name = %+v", saved)
	}
	reloaded := NewManager(env.store, env.clock.Now)
	requireNoError(t, reloaded.Init(ctx))
	reloadedList, err := reloaded.ListDevices(false)
	requireNoError(t, err)
	if len(reloadedList) != 1 || reloadedList[0].Name != "" {
		t.Fatalf("reloaded devices = %+v, want cleared name", reloadedList)
	}

	// A multibyte name at exactly MaxDeviceNameRunes runes is accepted.
	longName := strings.Repeat("好", MaxDeviceNameRunes)
	requireNoError(t, env.m.Rename(ctx, id, longName))
	list, err = env.m.ListDevices(false)
	requireNoError(t, err)
	if len(list) != 1 || list[0].Name != longName {
		t.Fatalf("max-length name not persisted: %+v", list)
	}
}

func TestRenameAllowsRevokedAndPreservesRoleTimestamps(t *testing.T) {
	key := newTestKey(t)
	ctx := context.Background()
	original := Device{
		DeviceID:    "dev-revoked",
		Name:        "old name",
		PublicKey:   key.publicJWK,
		CreatedAtMs: 1000,
		LastSeenMs:  2000,
		RevokedAtMs: 3000,
		Role:        RoleAdmin,
	}
	env := newTestEnv(t, original)
	requireNoError(t, env.m.Init(ctx))

	requireNoError(t, env.m.Rename(ctx, "dev-revoked", "retired tablet"))
	list, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(list) != 1 {
		t.Fatalf("devices = %+v", list)
	}
	got := list[0]
	if got.Name != "retired tablet" || got.Role != RoleAdmin || got.CreatedAtMs != 1000 ||
		got.LastSeenMs != 2000 || got.RevokedAtMs != 3000 {
		t.Fatalf("Rename changed preserved fields: %+v", got)
	}
	saved := env.store.savedDevices()
	if len(saved) != 1 || saved[0].Name != "retired tablet" || saved[0].Role != RoleAdmin ||
		saved[0].LastSeenMs != 2000 || saved[0].RevokedAtMs != 3000 {
		t.Fatalf("saved device changed preserved fields: %+v", saved)
	}
}

func TestRenameRejectsInvalidUnknownAndSaveFailure(t *testing.T) {
	key := newTestKey(t)
	ctx := context.Background()
	env := newTestEnv(t)
	id, _ := env.pair("tablet", key)
	saves := env.store.saveCount()

	for _, bad := range []string{
		strings.Repeat("x", MaxDeviceNameRunes+1),
		string([]byte{0xff}),
	} {
		err := env.m.Rename(ctx, id, bad)
		requireErrorCode(t, err, "auth.invalid_request")
	}
	if env.store.saveCount() != saves {
		t.Fatal("invalid name wrote store")
	}
	if err := env.m.Rename(ctx, "dev-missing", "new"); protocolCode(err) != "auth.failed" {
		t.Fatalf("unknown device Rename = %v, want auth.failed", err)
	}
	if err := env.m.Rename(ctx, "", "new"); protocolCode(err) != "auth.failed" {
		t.Fatalf("empty deviceId Rename = %v, want auth.failed", err)
	}

	// Save failure leaves memory and disk at the old name; retry succeeds.
	env.store.setSaveErr(errors.New("disk down"))
	if err := env.m.Rename(ctx, id, "new name"); protocolCode(err) != "unavailable" {
		t.Fatalf("Rename save failure = %v, want unavailable", err)
	}
	list, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(list) != 1 || list[0].Name != "tablet" {
		t.Fatalf("memory changed on save failure: %+v", list)
	}
	if saved := env.store.savedDevices(); len(saved) != 1 || saved[0].Name != "tablet" {
		t.Fatalf("store changed on save failure: %+v", saved)
	}
	env.store.setSaveErr(nil)
	requireNoError(t, env.m.Rename(ctx, id, "new name"))
	if saved := env.store.savedDevices(); len(saved) != 1 || saved[0].Name != "new name" {
		t.Fatalf("retry Rename did not persist: %+v", saved)
	}

	// Canceled/expired contexts are rejected without mutation.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := env.m.Rename(canceled, id, "never"); protocolCode(err) != "unavailable" {
		t.Fatalf("canceled Rename = %v, want unavailable", err)
	}
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	if err := env.m.Rename(expired, id, "never"); protocolCode(err) != "unavailable" {
		t.Fatalf("expired Rename = %v, want unavailable", err)
	}
	list, err = env.m.ListDevices(false)
	requireNoError(t, err)
	if len(list) != 1 || list[0].Name != "new name" {
		t.Fatalf("canceled Rename mutated name: %+v", list)
	}
}
