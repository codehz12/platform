package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRoleValuesAndOptionalInterface(t *testing.T) {
	if RoleOperator != "operator" || RoleAdmin != "admin" {
		t.Fatalf("roles = %q, %q", RoleOperator, RoleAdmin)
	}
	for _, ok := range []string{"operator", "admin"} {
		if !ValidRole(ok) {
			t.Errorf("ValidRole(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "Admin", "owner", " operator", "admin ", "superadmin"} {
		if ValidRole(bad) {
			t.Errorf("ValidRole(%q) = true", bad)
		}
	}
	if _, ok := any(NewManager(nil, nil)).(RoleAuth); !ok {
		t.Fatal("Manager does not implement RoleAuth")
	}
	if _, ok := any(NewManager(nil, nil)).(Auth); !ok {
		t.Fatal("Manager no longer implements Auth")
	}
}

func TestPairingCodeRoleAndDevicePersistence(t *testing.T) {
	key := newTestKey(t)
	ctx := context.Background()

	t.Run("default_operator", func(t *testing.T) {
		env := newTestEnv(t)
		code, _, err := env.m.NewPairingCode(0)
		requireNoError(t, err)
		id, err := env.m.Pair(ctx, code, "operator tablet", key.publicJWK)
		requireNoError(t, err)
		list, err := env.m.ListDevices(true)
		requireNoError(t, err)
		if len(list) != 1 || list[0].DeviceID != id || list[0].Role != RoleOperator {
			t.Fatalf("devices = %+v, want operator", list)
		}
		saved := env.store.savedDevices()
		if len(saved) != 1 || saved[0].Role != RoleOperator {
			t.Fatalf("saved devices = %+v, want explicit operator role", saved)
		}
		nonce := env.challenge(id)
		token := env.issueToken(id, nonce, key)
		dev, err := env.m.Authenticate(ctx, id, token)
		requireNoError(t, err)
		if dev.Role != RoleOperator {
			t.Fatalf("Authenticate role = %q, want operator", dev.Role)
		}
	})

	t.Run("admin_code_with_role", func(t *testing.T) {
		env := newTestEnv(t)
		code, _, err := env.m.NewPairingCodeWithRole(0, "admin")
		requireNoError(t, err)
		id, err := env.m.Pair(ctx, code, "admin tablet", key.publicJWK)
		requireNoError(t, err)
		// Single use still holds for role-carrying codes.
		if _, err := env.m.Pair(ctx, code, "again", key.publicJWK); protocolCode(err) != "auth.failed" {
			t.Fatalf("second Pair with consumed code = %v, want auth.failed", err)
		}
		dev, err := env.m.Authenticate(ctx, id, env.issueToken(id, env.challenge(id), key))
		requireNoError(t, err)
		if dev.Role != RoleAdmin {
			t.Fatalf("Authenticate role = %q, want admin", dev.Role)
		}
		saved := env.store.savedDevices()
		if len(saved) != 1 || saved[0].Role != RoleAdmin {
			t.Fatalf("saved devices = %+v, want admin", saved)
		}

		// A fresh manager over the same store loads the admin role.
		reloaded := NewManager(env.store, env.clock.Now)
		requireNoError(t, reloaded.Init(ctx))
		list, err := reloaded.ListDevices(false)
		requireNoError(t, err)
		if len(list) != 1 || list[0].Role != RoleAdmin {
			t.Fatalf("reloaded devices = %+v, want admin", list)
		}
	})

	t.Run("invalid_role_does_not_replace_code", func(t *testing.T) {
		env := newTestEnv(t)
		oldCode, _, err := env.m.NewPairingCode(0)
		requireNoError(t, err)
		for _, bad := range []string{"", "owner", "Admin", "admin "} {
			_, _, err := env.m.NewPairingCodeWithRole(0, bad)
			requireErrorCode(t, err, "auth.invalid_request")
		}
		id, err := env.m.Pair(ctx, oldCode, "still valid", key.publicJWK)
		requireNoError(t, err)
		dev, err := env.m.Authenticate(ctx, id, env.issueToken(id, env.challenge(id), key))
		requireNoError(t, err)
		if dev.Role != RoleOperator {
			t.Fatalf("role after invalid code generation = %q, want operator", dev.Role)
		}
	})

	t.Run("admin_code_ttl_default", func(t *testing.T) {
		env := newTestEnv(t)
		_, exp, err := env.m.NewPairingCodeWithRole(0, "admin")
		requireNoError(t, err)
		want := env.clock.Now().Add(DefaultPairingCodeTTL).UnixMilli()
		if exp != want {
			t.Fatalf("expiresAtMs = %d, want %d", exp, want)
		}
	})
}

func TestRoleLoadLegacyAndUnknown(t *testing.T) {
	key := newTestKey(t)
	ctx := context.Background()

	t.Run("missing_role_is_operator", func(t *testing.T) {
		legacy := Device{DeviceID: "dev-legacy", Name: "old", PublicKey: key.publicJWK, CreatedAtMs: 1000}
		if legacy.Role != "" {
			t.Fatal("fixture should have absent role")
		}
		env := newTestEnv(t, legacy)
		requireNoError(t, env.m.Init(ctx))
		list, err := env.m.ListDevices(true)
		requireNoError(t, err)
		if len(list) != 1 || list[0].Role != RoleOperator {
			t.Fatalf("legacy device = %+v, want normalized operator", list)
		}
		if env.store.saveCount() != 0 {
			t.Fatalf("load normalized role but triggered %d saves, want no write on load", env.store.saveCount())
		}

		// A subsequent persisted change writes the normalized role.
		requireNoError(t, env.m.SetRole(ctx, "dev-legacy", "admin"))
		saved := env.store.savedDevices()
		if len(saved) != 1 || saved[0].Role != RoleAdmin {
			t.Fatalf("saved after SetRole = %+v", saved)
		}
	})

	t.Run("unknown_role_rejected_on_load", func(t *testing.T) {
		bad := Device{DeviceID: "dev-bad", PublicKey: key.publicJWK, CreatedAtMs: 1000, Role: Role("owner")}
		env := newTestEnv(t, bad)
		err := env.m.Init(ctx)
		if err == nil || !strings.Contains(err.Error(), "unsupported role") {
			t.Fatalf("Init() = %v, want unsupported role error", err)
		}
		if list, err := env.m.ListDevices(true); err == nil || protocolCode(err) != "unavailable" {
			t.Fatalf("ListDevices after load failure = (%+v, %v), want unavailable", list, err)
		}
		if env.store.saveCount() != 0 {
			t.Fatal("unknown role load modified store")
		}
		// No silent coercion on a later load either.
		if _, err := env.m.ListDevices(false); err == nil {
			t.Fatal("subsequent load succeeded with unknown role")
		}
	})
}

func TestSetRolePersistsAndIsImmediate(t *testing.T) {
	key := newTestKey(t)
	ctx := context.Background()
	env := newTestEnv(t)
	id, _ := env.pair("tablet", key)
	nonce := env.challenge(id)
	token := env.issueToken(id, nonce, key)
	reqCtx := context.Background()

	// Existing token keeps working; RoleAuth changes only the device record's role.
	requireNoError(t, env.m.SetRole(reqCtx, id, "admin"))
	list, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(list) != 1 || list[0].Role != RoleAdmin {
		t.Fatalf("after SetRole admin = %+v", list)
	}
	dev, err := env.m.Authenticate(ctx, id, token)
	requireNoError(t, err)
	if dev.Role != RoleAdmin {
		t.Fatalf("Authenticate after SetRole = %q, want admin", dev.Role)
	}
	saved := env.store.savedDevices()
	if len(saved) != 1 || saved[0].Role != RoleAdmin || saved[0].RevokedAtMs != 0 || saved[0].LastSeenMs != 0 {
		t.Fatalf("saved device changed extra fields: %+v", saved)
	}
	saves := env.store.saveCount()

	// Idempotent same role: no extra write.
	requireNoError(t, env.m.SetRole(reqCtx, id, "admin"))
	if env.store.saveCount() != saves {
		t.Fatalf("idempotent SetRole wrote store")
	}

	// Downgrade persists and is visible immediately.
	requireNoError(t, env.m.SetRole(reqCtx, id, "operator"))
	dev, err = env.m.Authenticate(ctx, id, token)
	requireNoError(t, err)
	if dev.Role != RoleOperator {
		t.Fatalf("Authenticate after downgrade = %q, want operator", dev.Role)
	}
	if got := env.store.savedDevices(); len(got) != 1 || got[0].Role != RoleOperator {
		t.Fatalf("saved after downgrade = %+v", got)
	}

	// Reload from the store sees the persisted operator role.
	reloaded := NewManager(env.store, env.clock.Now)
	requireNoError(t, reloaded.Init(ctx))
	reloadedList, err := reloaded.ListDevices(false)
	requireNoError(t, err)
	if len(reloadedList) != 1 || reloadedList[0].Role != RoleOperator {
		t.Fatalf("reloaded devices = %+v", reloadedList)
	}
}

func TestSetRoleRejectsInvalidUnknownRevokedAndSaveFailure(t *testing.T) {
	key := newTestKey(t)
	ctx := context.Background()
	env := newTestEnv(t)
	id, _ := env.pair("tablet", key)
	saves := env.store.saveCount()

	for _, bad := range []string{"", "owner", "Admin", "operator "} {
		err := env.m.SetRole(ctx, id, bad)
		requireErrorCode(t, err, "auth.invalid_request")
	}
	if env.store.saveCount() != saves {
		t.Fatal("invalid role wrote store")
	}
	if err := env.m.SetRole(ctx, "dev-missing", "admin"); protocolCode(err) != "auth.failed" {
		t.Fatalf("SetRole unknown = %v, want auth.failed", err)
	}

	requireNoError(t, env.m.Revoke(ctx, id))
	if err := env.m.SetRole(ctx, id, "admin"); protocolCode(err) != "auth.revoked" {
		t.Fatalf("SetRole revoked = %v, want auth.revoked", err)
	}
	if err := env.m.SetRole(ctx, id, "operator"); protocolCode(err) != "auth.revoked" {
		t.Fatalf("SetRole revoked same role = %v, want auth.revoked", err)
	}
	all, err := env.m.ListDevices(true)
	requireNoError(t, err)
	if len(all) != 1 || all[0].Role != RoleOperator || all[0].RevokedAtMs == 0 {
		t.Fatalf("revoked device mutated: %+v", all)
	}

	// Save failure leaves memory and disk at the previous role.
	env2 := newTestEnv(t)
	id2, _ := env2.pair("tablet2", key)
	env2.store.setSaveErr(errors.New("disk down"))
	if err := env2.m.SetRole(ctx, id2, "admin"); protocolCode(err) != "unavailable" {
		t.Fatalf("SetRole save failure = %v, want unavailable", err)
	}
	list, err := env2.m.ListDevices(false)
	requireNoError(t, err)
	if len(list) != 1 || list[0].Role != RoleOperator {
		t.Fatalf("memory changed on save failure: %+v", list)
	}
	if saved := env2.store.savedDevices(); len(saved) != 1 || saved[0].Role != RoleOperator {
		t.Fatalf("store changed on save failure: %+v", saved)
	}
	env2.store.setSaveErr(nil)
	requireNoError(t, env2.m.SetRole(ctx, id2, "admin"))
	if saved := env2.store.savedDevices(); len(saved) != 1 || saved[0].Role != RoleAdmin {
		t.Fatalf("retry SetRole did not persist admin: %+v", saved)
	}
}

func TestSetRoleContextCanceled(t *testing.T) {
	key := newTestKey(t)
	env := newTestEnv(t)
	id, _ := env.pair("tablet", key)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := env.m.SetRole(ctx, id, "admin"); protocolCode(err) != "unavailable" {
		t.Fatalf("canceled SetRole = %v, want unavailable", err)
	}
	devices, err := env.m.ListDevices(false)
	requireNoError(t, err)
	if len(devices) != 1 || devices[0].Role != RoleOperator {
		t.Fatalf("canceled SetRole mutated role: %+v", devices)
	}
	// The optional method must not block on a past deadline either.
	expired, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel2()
	if err := env.m.SetRole(expired, id, "admin"); protocolCode(err) != "unavailable" {
		t.Fatalf("expired SetRole = %v, want unavailable", err)
	}
}
