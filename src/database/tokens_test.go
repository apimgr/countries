package database

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/testutil"
)

func TestOwnerTokenLifecycleAndMetadataIsolation(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	ctx := context.Background()
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

	primary, rawPrimary, err := CreateOwnerToken(ctx, db, key)
	if err != nil {
		t.Fatalf("CreateOwnerToken(): %v", err)
	}
	if primary.Kind != "primary" || primary.Scope != "global" || primary.OwnerID == "" || primary.Last4 != rawPrimary[len(rawPrimary)-4:] {
		t.Fatalf("created primary metadata = %+v", primary)
	}
	if !ValidTokenID(primary.ID) {
		t.Fatalf("created primary public id = %q, want UUIDv7", primary.ID)
	}
	identity, err := LookupOwnerToken(ctx, db, rawPrimary, now)
	if err != nil || identity.OwnerID != primary.OwnerID || identity.Kind != "primary" || !identity.Active || identity.ExpiresAt != nil {
		t.Fatalf("LookupOwnerToken() = (%+v, %v)", identity, err)
	}
	if _, err := LookupOwnerToken(ctx, db, "own_invalid", now); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("invalid token error = %v, want ErrTokenNotFound", err)
	}

	listed, err := ListOwnerTokens(ctx, db, primary.OwnerID)
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListOwnerTokens() = (%+v, %v), want one metadata record", listed, err)
	}
	if listed[0].Last4 != primary.Last4 || listed[0].Prefix != rawPrimary[:12] {
		t.Fatalf("listed token metadata = %+v", listed[0])
	}
	if listed[0].ID != primary.ID {
		t.Fatalf("listed token id = %q, want opaque public id %q", listed[0].ID, primary.ID)
	}
	metadataJSON, err := json.Marshal(listed)
	if err != nil || strings.Contains(string(metadataJSON), rawPrimary) {
		t.Fatalf("listed metadata exposed raw token value: %s (%v)", metadataJSON, err)
	}
	var publicRecords []map[string]any
	if err := json.Unmarshal(metadataJSON, &publicRecords); err != nil {
		t.Fatalf("decode public token metadata: %v", err)
	}
	if got, ok := publicRecords[0]["id"].(string); !ok || got != primary.ID {
		t.Fatalf("serialized token id = %#v, want public string %q", publicRecords[0]["id"], primary.ID)
	}
	revealed, _, err := RevealOwnerToken(ctx, db, primary.OwnerID, primary.ID, key)
	if err != nil || revealed != rawPrimary {
		t.Fatalf("RevealOwnerToken() = (%q, %v)", revealed, err)
	}

	expires := now.Add(24 * time.Hour)
	linked, rawLinked, err := CreateLinkedOwnerToken(ctx, db, primary.OwnerID, "build agent", "read-write", &expires, 2, key, now)
	if err != nil {
		t.Fatalf("CreateLinkedOwnerToken(): %v", err)
	}
	if linked.Kind != "linked" || linked.Scope != "read-write" || linked.Name != "build agent" || linked.ExpiresAt == nil || !linked.ExpiresAt.Equal(expires) {
		t.Fatalf("created linked metadata = %+v", linked)
	}
	if _, _, err := CreateLinkedOwnerToken(ctx, db, primary.OwnerID, "BUILD AGENT", "read-write", nil, 2, key, now); !errors.Is(err, ErrTokenName) {
		t.Fatalf("duplicate name error = %v, want ErrTokenName", err)
	}
	second, _, err := CreateLinkedOwnerToken(ctx, db, primary.OwnerID, "another", "read-write", nil, 2, key, now)
	if err != nil {
		t.Fatalf("CreateLinkedOwnerToken(second): %v", err)
	}
	if err := UpdateLinkedOwnerToken(ctx, db, primary.OwnerID, linked.ID, "ANOTHER", nil, now); !errors.Is(err, ErrTokenName) {
		t.Fatalf("duplicate rename error = %v, want ErrTokenName", err)
	}
	if _, _, err := CreateLinkedOwnerToken(ctx, db, primary.OwnerID, "second", "read-write", nil, 1, key, now); !errors.Is(err, ErrTokenLimit) {
		t.Fatalf("token limit error = %v, want ErrTokenLimit", err)
	}

	rotated, newPrimary, err := RotateOwnerToken(ctx, db, primary.OwnerID, primary.ID, key, now.Add(time.Minute))
	if err != nil || rotated.ID != primary.ID || rotated.Kind != "primary" || newPrimary == rawPrimary {
		t.Fatalf("RotateOwnerToken() = (%+v, %q, %v)", rotated, newPrimary, err)
	}
	if _, err := LookupOwnerToken(ctx, db, rawPrimary, now.Add(2*time.Minute)); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("old primary remains valid: %v", err)
	}
	if _, err := LookupOwnerToken(ctx, db, rawLinked, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("rotating primary invalidated linked token: %v", err)
	}
	linkedIdentity, err := LookupOwnerToken(ctx, db, rawLinked, now.Add(2*time.Minute))
	if err != nil || !linkedIdentity.Active || linkedIdentity.Kind != "linked" || linkedIdentity.ExpiresAt == nil || !linkedIdentity.ExpiresAt.Equal(expires) {
		t.Fatalf("linked token identity = (%+v, %v), want active linked token with expiry", linkedIdentity, err)
	}

	if err := UpdateLinkedOwnerToken(ctx, db, primary.OwnerID, linked.ID, "release bot", nil, now); err != nil {
		t.Fatalf("UpdateLinkedOwnerToken(): %v", err)
	}
	if err := RevokeLinkedOwnerToken(ctx, db, primary.OwnerID, linked.ID, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("RevokeLinkedOwnerToken(): %v", err)
	}
	if _, err := LookupOwnerToken(ctx, db, rawLinked, now.Add(3*time.Minute)); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("revoked linked token remains valid: %v", err)
	}
	listed, err = ListOwnerTokens(ctx, db, primary.OwnerID)
	var updatedLinked, secondLinked bool
	for _, item := range listed {
		if item.ID == linked.ID {
			updatedLinked = item.Name == "release bot" && item.RevokedAt != nil
		}
		if item.ID == second.ID && item.Name == "another" {
			secondLinked = true
		}
	}
	if err != nil || len(listed) != 3 || listed[0].Kind != "primary" || !updatedLinked || !secondLinked {
		t.Fatalf("linked token metadata after update/revoke = (%+v, %v)", listed, err)
	}
}

func TestExistingOwnerTokenPrefixUsesEightCharacterStoredPrefix(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "prefix.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Close(db) })
	_, raw, err := CreateOwnerToken(context.Background(), db, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	prefix, found, err := ExistingOwnerTokenPrefix(context.Background(), db, raw)
	if err != nil || !found || prefix != raw[:8] {
		t.Fatalf("existing prefix = %q, found=%t, err=%v; want %q", prefix, found, err, raw[:8])
	}
	mutated := raw[:len(raw)-1] + "z"
	if mutated == raw {
		mutated = raw[:len(raw)-1] + "y"
	}
	prefix, found, err = ExistingOwnerTokenPrefix(context.Background(), db, mutated)
	if err != nil || !found || prefix != raw[:8] {
		t.Fatalf("failed comparison prefix = %q, found=%t, err=%v; want existing prefix %q", prefix, found, err, raw[:8])
	}
	unknown := "own_zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	if _, found, err := ExistingOwnerTokenPrefix(context.Background(), db, unknown); err != nil || found {
		t.Fatalf("unknown prefix found=%t, err=%v; want false", found, err)
	}
}

func TestCheckOwnerTokenDoesNotUpdateUsage(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	_, raw, err := CreateOwnerToken(ctx, db, key)
	if err != nil {
		t.Fatalf("CreateOwnerToken(): %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE token_hash = ?`, int64(123), tokenHash(raw)); err != nil {
		t.Fatalf("set last_used_at: %v", err)
	}
	identity, err := CheckOwnerToken(ctx, db, raw, time.Unix(456, 0))
	if err != nil || identity.Kind != "primary" || !identity.Active {
		t.Fatalf("CheckOwnerToken() = (%+v, %v)", identity, err)
	}
	var lastUsed int64
	if err := db.QueryRowContext(ctx, `SELECT last_used_at FROM api_tokens WHERE token_hash = ?`, tokenHash(raw)).Scan(&lastUsed); err != nil || lastUsed != 123 {
		t.Fatalf("last_used_at after check = %d, %v; want unchanged 123", lastUsed, err)
	}
}

func TestConstantTimeTokenHashComparisonRejectsMalformedHash(t *testing.T) {
	wanted := tokenHash("own_0123456789abcdefghijklmnopqrstuv")
	if !constantTimeTokenHashEqual(wanted, wanted) {
		t.Fatal("equal SHA-256 token hashes did not match")
	}
	if constantTimeTokenHashEqual(wanted[:62], wanted) {
		t.Fatal("truncated stored token hash matched")
	}
	if constantTimeTokenHashEqual("not-hex", wanted) {
		t.Fatal("malformed stored token hash matched")
	}
}

func TestValidTokenIDRequiresUUIDv7(t *testing.T) {
	for _, value := range []string{
		"019b3e57-4f80-7000-8000-000000000001",
		"019B3E57-4F80-7000-8000-000000000001",
	} {
		if !ValidTokenID(value) {
			t.Errorf("ValidTokenID(%q) = false, want true", value)
		}
	}
	for _, value := range []string{
		"1",
		"019b3e57-4f80-4000-8000-000000000001",
		"019b3e57-4f80-7000-7000-000000000001",
		"019b3e574f8070008000000000000001",
	} {
		if ValidTokenID(value) {
			t.Errorf("ValidTokenID(%q) = true, want false", value)
		}
	}
}

func TestOwnerTokenExpiryAndSchemaMigration(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	ctx := context.Background()
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	primary, _, err := CreateOwnerToken(ctx, db, key)
	if err != nil {
		t.Fatalf("CreateOwnerToken(): %v", err)
	}
	expiry := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	_, raw, err := CreateLinkedOwnerToken(ctx, db, primary.OwnerID, "short-lived", "read-write", &expiry, 5, key, expiry.Add(-time.Hour))
	if err != nil {
		t.Fatalf("CreateLinkedOwnerToken(): %v", err)
	}
	if _, err := LookupOwnerToken(ctx, db, raw, expiry); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("expired token lookup error = %v, want ErrTokenNotFound", err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE api_tokens DROP COLUMN token_last4`); err != nil {
		t.Fatalf("remove token_last4 to simulate existing database: %v", err)
	}
	if err := ensureTokenLast4(ctx, db); err != nil {
		t.Fatalf("token_last4 migration: %v", err)
	}
	if err := ensureTokenLast4(ctx, db); err != nil {
		t.Fatalf("repeated token_last4 migration: %v", err)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('api_tokens') WHERE name = 'token_last4'`).Scan(&rows); err != nil {
		t.Fatalf("inspect token_last4 migration: %v", err)
	}
	if rows != 1 {
		t.Fatalf("token_last4 column count = %d, want 1", rows)
	}
}

func TestCleanupOwnerTokenStateExpiresChallengesAndPurgesIdleOwners(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	oldOwner, _, err := CreateOwnerToken(ctx, db, key)
	if err != nil {
		t.Fatalf("CreateOwnerToken(old): %v", err)
	}
	newOwner, _, err := CreateOwnerToken(ctx, db, key)
	if err != nil {
		t.Fatalf("CreateOwnerToken(new): %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE owners SET last_seen_at = ? WHERE id = ?`, now.AddDate(0, 0, -31).Unix(), oldOwner.OwnerID); err != nil {
		t.Fatalf("set idle owner timestamp: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO captcha_challenges(id, answer_hash, expires_at) VALUES('expired', 'hash', ?), ('live', 'hash', ?)`, now.Add(-time.Minute), now.Add(time.Minute)); err != nil {
		t.Fatalf("insert challenges: %v", err)
	}
	challengeCount, ownerCount, err := CleanupOwnerTokenState(ctx, db, now, 30)
	if err != nil || challengeCount != 1 || ownerCount != 1 {
		t.Fatalf("CleanupOwnerTokenState() = (%d, %d, %v), want (1, 1, nil)", challengeCount, ownerCount, err)
	}
	var oldTokens, newOwners, liveChallenges int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = ?`, oldOwner.OwnerID).Scan(&oldTokens); err != nil {
		t.Fatalf("count old owner tokens: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM owners WHERE id = ?`, newOwner.OwnerID).Scan(&newOwners); err != nil {
		t.Fatalf("count recent owner: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM captcha_challenges WHERE id = 'live'`).Scan(&liveChallenges); err != nil {
		t.Fatalf("count live challenge: %v", err)
	}
	if oldTokens != 0 || newOwners != 1 || liveChallenges != 1 {
		t.Fatalf("post-cleanup counts: old tokens=%d recent owners=%d live challenges=%d", oldTokens, newOwners, liveChallenges)
	}
	if _, ownerCount, err := CleanupOwnerTokenState(ctx, db, now, 0); err != nil || ownerCount != 0 {
		t.Fatalf("disabled idle purge removed owners: count=%d error=%v", ownerCount, err)
	}
}

func TestTokenViewNonceCanBeClaimedOnceAndExpiresInCleanup(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "token-view-nonce.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	claimed, err := ClaimTokenViewNonce(context.Background(), db, "nonce-once", now.Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("first nonce claim = %v, error = %v", claimed, err)
	}
	claimed, err = ClaimTokenViewNonce(context.Background(), db, "nonce-once", now.Add(time.Minute))
	if err != nil || claimed {
		t.Fatalf("replayed nonce claim = %v, error = %v", claimed, err)
	}
	if _, _, err := CleanupOwnerTokenState(context.Background(), db, now.Add(time.Minute), 0); err != nil {
		t.Fatalf("cleanup expired token view nonce: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM token_view_nonces`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("remaining token view nonces = %d, error = %v", count, err)
	}
}
