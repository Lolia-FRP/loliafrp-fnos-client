package repository

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/LoliaFRP/loliafrp-fnos/backend/internal/secrets"
)

func TestCredentialsRejectsLegacyRowsAndClears(t *testing.T) {
	ctx := context.Background()
	vault, err := secrets.Open(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, filepath.Join(t.TempDir(), "database.sqlite"), vault)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// 模拟迁移前旧格式行：refresh_token 列用旧 AAD "session" 加密，token_type/scope 为明文。
	access, err := vault.Seal("access-1", aad("1000", "access"))
	if err != nil {
		t.Fatal(err)
	}
	session, err := vault.Seal("session-1", aad("1000", "session"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.db.ExecContext(ctx, `INSERT INTO accounts(owner_uid,username,access_token,refresh_token,token_type,scope,expires_at,state,updated_at) VALUES('1000','legacy',?,?,?,?,0,'authenticated',0)`, access, session, "Bearer", "")
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := store.Credentials(ctx, "1000")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy row must surface as not found, got %#v, %v", credentials, err)
	}
	var count int
	if err = store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE owner_uid='1000'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("legacy row must be cleared, %d rows remain", count)
	}
}

func TestCredentialsRoundTrip(t *testing.T) {
	ctx := context.Background()
	vault, err := secrets.Open(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, filepath.Join(t.TempDir(), "database.sqlite"), vault)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	want := Credentials{AccessToken: "access-1", RefreshToken: "refresh-1", TokenType: "Bearer", Scope: "profile tunnel:read", ExpiresAt: 1234567890}
	if err = store.SaveCredentials(ctx, "1000", "", want); err != nil {
		t.Fatal(err)
	}
	got, err := store.Credentials(ctx, "1000")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("round trip mismatch: %#v != %#v", got, want)
	}
}

func TestBootAutoStartRoundTripAndClear(t *testing.T) {
	ctx := context.Background()
	vault, err := secrets.Open(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, filepath.Join(t.TempDir(), "database.sqlite"), vault)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	enabled, err := store.BootAutoStart(ctx, "1000")
	if err != nil || enabled {
		t.Fatalf("default must be off, got %v %v", enabled, err)
	}
	if err = store.SetBootAutoStart(ctx, "1000", true); err != nil {
		t.Fatal(err)
	}
	enabled, err = store.BootAutoStart(ctx, "1000")
	if err != nil || !enabled {
		t.Fatalf("expected on, got %v %v", enabled, err)
	}
	uids, err := store.BootAutoStartUIDs(ctx)
	if err != nil || len(uids) != 1 || uids[0] != "1000" {
		t.Fatalf("expected [1000], got %#v %v", uids, err)
	}
	if err = store.SaveCredentials(ctx, "1000", "", Credentials{AccessToken: "a", RefreshToken: "r", TokenType: "Bearer", Scope: "profile", ExpiresAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err = store.DeleteAccount(ctx, "1000"); err != nil {
		t.Fatal(err)
	}
	enabled, err = store.BootAutoStart(ctx, "1000")
	if err != nil || enabled {
		t.Fatalf("preference must be cleared, got %v %v", enabled, err)
	}
}

func TestLegacyBindingMigration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "database.sqlite")
	vault, err := secrets.Open(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE accounts (owner_uid TEXT PRIMARY KEY, username TEXT NOT NULL, access_token TEXT NOT NULL, refresh_token TEXT NOT NULL, token_type TEXT NOT NULL, scope TEXT NOT NULL, expires_at INTEGER NOT NULL, state TEXT NOT NULL, updated_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	var sealed [4]string
	for i, field := range []string{"access", "refresh", "token_type", "scope"} {
		sealed[i], err = vault.Seal("legacy-"+field, aad("1000", field))
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO accounts VALUES ('1000','same-name',?,?,?,?,1,'authenticated',0)`, sealed[0], sealed[1], sealed[2], sealed[3]); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, path, vault)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := store.AccountID(ctx, "1000"); err != nil || id != 0 {
		t.Fatalf("legacy ID = %d, %v; must be unknown", id, err)
	}
	if c, err := store.Credentials(ctx, "1000"); err != nil || c.AccessToken != "legacy-access" {
		t.Fatalf("migration invalidated existing credentials: %v", err)
	}
	if err := store.ReplaceAccount(ctx, "1000", 42, "same-name", Credentials{AccessToken: "new"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(ctx, "1000", "", Credentials{AccessToken: "refreshed"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, path, vault)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if id, err := store.AccountID(ctx, "1000"); err != nil || id != 42 {
		t.Fatalf("bound ID after refresh and reopen = %d, %v; want 42", id, err)
	}
}

func TestFailedAccountReplacementRollsBack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vault, err := secrets.Open(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, filepath.Join(dir, "database.sqlite"), vault)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	old := Credentials{AccessToken: "first"}
	if err := store.ReplaceAccount(ctx, "1000", 1, "name", old); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAutoStart(ctx, "1000", "tunnel", true); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBootAutoStart(ctx, "1000", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_binding BEFORE INSERT ON accounts BEGIN SELECT RAISE(ABORT, 'binding failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceAccount(ctx, "1000", 2, "other", Credentials{AccessToken: "second"}); err == nil {
		t.Fatal("expected binding failure")
	}
	if id, err := store.AccountID(ctx, "1000"); err != nil || id != 1 {
		t.Fatalf("original binding lost: id=%d, err=%v", id, err)
	}
	if c, err := store.Credentials(ctx, "1000"); err != nil || c != old {
		t.Fatalf("original credentials lost: %v", err)
	}
	if prefs, err := store.Preferences(ctx, "1000"); err != nil || !prefs["tunnel"] {
		t.Fatalf("original tunnel preference lost: %v, %v", prefs, err)
	}
	if boot, err := store.BootAutoStart(ctx, "1000"); err != nil || !boot {
		t.Fatalf("original boot preference lost: %v, %v", boot, err)
	}
}
