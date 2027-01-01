package database

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

var (
	ErrTokenNotFound = errors.New("token not found")
	ErrTokenLimit    = errors.New("active linked token limit reached")
	ErrTokenName     = errors.New("linked token name already exists")
)

type TokenRecord struct {
	ID        string     `json:"id"`
	OwnerID   string     `json:"owner_id,omitempty"`
	Kind      string     `json:"kind"`
	Name      string     `json:"name,omitempty"`
	Scope     string     `json:"scope"`
	Prefix    string     `json:"prefix"`
	Last4     string     `json:"last4,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	RotatedAt *time.Time `json:"rotated_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	LastUsed  *time.Time `json:"last_used_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

type TokenIdentity struct {
	OwnerID   string
	Kind      string
	Scope     string
	TokenID   string
	Prefix    string
	Active    bool
	ExpiresAt *time.Time
}

// CreateOwnerToken creates an anonymous owner and its primary token atomically.
func CreateOwnerToken(ctx context.Context, db *sql.DB, encryptionKey string) (TokenRecord, string, error) {
	raw, err := newOwnerToken()
	if err != nil {
		return TokenRecord{}, "", err
	}
	ownerID, err := randomID()
	if err != nil {
		return TokenRecord{}, "", err
	}
	sealed, err := encryptOwnerToken(encryptionKey, raw)
	if err != nil {
		return TokenRecord{}, "", err
	}
	hash := tokenHash(raw)
	publicID, err := newUUIDv7(time.Now())
	if err != nil {
		return TokenRecord{}, "", err
	}
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO owners (id) VALUES (?)`, ownerID); err != nil {
			return err
		}
		return insertTokenRow(ctx, tx, publicID, ownerID, "primary", "", "global", hash, raw[:12], raw[len(raw)-4:], sealed, nil)
	}); err != nil {
		return TokenRecord{}, "", err
	}
	return TokenRecord{ID: publicID, OwnerID: ownerID, Kind: "primary", Scope: "global", Prefix: raw[:12], Last4: raw[len(raw)-4:], CreatedAt: time.Now().UTC()}, raw, nil
}

// LookupOwnerToken validates an owner or linked bearer and refreshes its usage timestamps.
func LookupOwnerToken(ctx context.Context, db *sql.DB, raw string, now time.Time) (TokenIdentity, error) {
	if !validOwnerTokenFormat(raw) {
		return TokenIdentity{}, ErrTokenNotFound
	}
	var identity TokenIdentity
	err := Write(ctx, db, func(tx *sql.Tx) error {
		var expires, revoked sql.NullInt64
		query := `SELECT token_hash, id, owner_id, kind, scope, token_prefix, expires_at, revoked_at FROM api_tokens WHERE token_prefix = ?`
		rows, err := tx.QueryContext(ctx, query, raw[:12])
		if err != nil {
			return err
		}
		wantedHash := tokenHash(raw)
		found := false
		for rows.Next() {
			var storedHash string
			var candidate TokenIdentity
			var candidateExpires, candidateRevoked sql.NullInt64
			if err := rows.Scan(&storedHash, &candidate.TokenID, &candidate.OwnerID, &candidate.Kind, &candidate.Scope, &candidate.Prefix, &candidateExpires, &candidateRevoked); err != nil {
				_ = rows.Close()
				return err
			}
			if constantTimeTokenHashEqual(storedHash, wantedHash) && !found {
				identity, expires, revoked, found = candidate, candidateExpires, candidateRevoked, true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if !found {
			return ErrTokenNotFound
		}
		if revoked.Valid || expires.Valid && expires.Int64 <= now.Unix() {
			return ErrTokenNotFound
		}
		if expires.Valid {
			expiresAt := time.Unix(expires.Int64, 0).UTC()
			identity.ExpiresAt = &expiresAt
		}
		identity.Active = true
		query = `UPDATE api_tokens SET last_used_at = ? WHERE id = ? AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > ?) AND (last_used_at IS NULL OR last_used_at <= ?)`
		if _, err := tx.ExecContext(ctx, query, now.Unix(), identity.TokenID, now.Unix(), now.Unix()-60); err != nil {
			return err
		}
		var active int
		query = `SELECT 1 FROM api_tokens WHERE id = ? AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`
		if err := tx.QueryRowContext(ctx, query, identity.TokenID, now.Unix()).Scan(&active); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrTokenNotFound
			}
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE owners SET last_seen_at = ? WHERE id = ? AND last_seen_at <= ?`, now.Unix(), identity.OwnerID, now.Unix()-60)
		return err
	})
	if err != nil {
		return TokenIdentity{}, err
	}
	return identity, nil
}

// ExistingOwnerTokenPrefix returns the stored prefix for a well-formed token when it exists.
func ExistingOwnerTokenPrefix(ctx context.Context, db *sql.DB, raw string) (string, bool, error) {
	if db == nil || !validOwnerTokenFormat(raw) {
		return "", false, nil
	}
	prefix := raw[:8]
	rows, err := db.QueryContext(ctx, `SELECT token_prefix FROM api_tokens WHERE token_prefix LIKE ?`, prefix+"%")
	if err != nil {
		return "", false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			return "", false, err
		}
		if strings.HasPrefix(stored, prefix) {
			return prefix, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return "", false, nil
}

// CheckOwnerToken validates an owner bearer without changing token or owner activity timestamps.
func CheckOwnerToken(ctx context.Context, db *sql.DB, raw string, now time.Time) (TokenIdentity, error) {
	if db == nil || !validOwnerTokenFormat(raw) {
		return TokenIdentity{}, ErrTokenNotFound
	}
	var identity TokenIdentity
	var expires, revoked sql.NullInt64
	rows, err := db.QueryContext(ctx, `SELECT token_hash, owner_id, kind, scope, expires_at, revoked_at FROM api_tokens WHERE token_prefix = ?`, raw[:12])
	if err != nil {
		return TokenIdentity{}, err
	}
	wantedHash := tokenHash(raw)
	found := false
	for rows.Next() {
		var storedHash string
		var candidate TokenIdentity
		var candidateExpires, candidateRevoked sql.NullInt64
		if err := rows.Scan(&storedHash, &candidate.OwnerID, &candidate.Kind, &candidate.Scope, &candidateExpires, &candidateRevoked); err != nil {
			_ = rows.Close()
			return TokenIdentity{}, err
		}
		if constantTimeTokenHashEqual(storedHash, wantedHash) && !found {
			identity, expires, revoked, found = candidate, candidateExpires, candidateRevoked, true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return TokenIdentity{}, err
	}
	if err := rows.Close(); err != nil {
		return TokenIdentity{}, err
	}
	if !found || revoked.Valid || expires.Valid && expires.Int64 <= now.Unix() {
		return TokenIdentity{}, ErrTokenNotFound
	}
	if expires.Valid {
		expiresAt := time.Unix(expires.Int64, 0).UTC()
		identity.ExpiresAt = &expiresAt
	}
	identity.Active = true
	return identity, nil
}

func constantTimeTokenHashEqual(stored, wanted string) bool {
	storedBytes, storedErr := hex.DecodeString(stored)
	wantedBytes, wantedErr := hex.DecodeString(wanted)
	if storedErr != nil || wantedErr != nil || len(storedBytes) != sha256.Size || len(wantedBytes) != sha256.Size {
		var padded [sha256.Size]byte
		if storedErr == nil {
			copy(padded[:], storedBytes)
		}
		return subtle.ConstantTimeCompare(padded[:], wantedBytes) == 1 && storedErr == nil && wantedErr == nil && len(storedBytes) == sha256.Size && len(wantedBytes) == sha256.Size
	}
	return subtle.ConstantTimeCompare(storedBytes, wantedBytes) == 1
}

// CleanupOwnerTokenState removes expired contact challenges and idle token owners.
func CleanupOwnerTokenState(ctx context.Context, db *sql.DB, now time.Time, idlePurgeDays int) (int64, int64, error) {
	var challengeCount, ownerCount int64
	err := Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM token_view_nonces WHERE expires_at <= ?`, now.UTC().Unix()); err != nil {
			return err
		}
		challenges, err := tx.ExecContext(ctx, `DELETE FROM captcha_challenges WHERE expires_at <= ?`, now.UTC())
		if err != nil {
			return err
		}
		challengeCount, err = challenges.RowsAffected()
		if err != nil {
			return err
		}
		if idlePurgeDays > 0 {
			cutoff := now.AddDate(0, 0, -idlePurgeDays).Unix()
			owners, deleteErr := tx.ExecContext(ctx, `DELETE FROM owners WHERE last_seen_at < ?`, cutoff)
			if deleteErr != nil {
				return deleteErr
			}
			ownerCount, err = owners.RowsAffected()
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return challengeCount, ownerCount, nil
}

// ClaimTokenViewNonce atomically marks a signed one-use token view cookie nonce consumed.
func ClaimTokenViewNonce(ctx context.Context, db *sql.DB, nonce string, expiresAt time.Time) (bool, error) {
	if db == nil || strings.TrimSpace(nonce) == "" || expiresAt.IsZero() {
		return false, fmt.Errorf("database, nonce, and expiry are required")
	}
	result, err := db.ExecContext(ctx, `INSERT INTO token_view_nonces(nonce, expires_at) VALUES(?, ?) ON CONFLICT(nonce) DO NOTHING`, nonce, expiresAt.UTC().Unix())
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	return inserted == 1, err
}

// ListOwnerTokens returns metadata only; encrypted token values are never selected.
func ListOwnerTokens(ctx context.Context, db *sql.DB, ownerID string) (items []TokenRecord, resultErr error) {
	rows, err := db.QueryContext(ctx, `SELECT id, owner_id, kind, COALESCE(name,''), scope, token_prefix, token_last4, created_at, rotated_at, expires_at, last_used_at, revoked_at FROM api_tokens WHERE owner_id = ? ORDER BY CASE kind WHEN 'primary' THEN 0 ELSE 1 END, created_at, id`, ownerID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()
	items = make([]TokenRecord, 0)
	for rows.Next() {
		item, err := scanTokenRecord(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// CountActiveOwnerTokens returns active primary and linked token counts without selecting token material.
func CountActiveOwnerTokens(ctx context.Context, db *sql.DB, now time.Time) (primary, linked int, err error) {
	err = db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN kind = 'primary' THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN kind = 'linked' THEN 1 ELSE 0 END),0) FROM api_tokens WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`, now.UTC().Unix()).Scan(&primary, &linked)
	return primary, linked, err
}

// RevealOwnerToken decrypts a token only for an explicit reveal action.
func RevealOwnerToken(ctx context.Context, db *sql.DB, ownerID, tokenID, encryptionKey string) (string, TokenRecord, error) {
	var encrypted string
	var item TokenRecord
	if !ValidTokenID(tokenID) {
		return "", item, ErrTokenNotFound
	}
	row := db.QueryRowContext(ctx, `SELECT id, owner_id, kind, COALESCE(name,''), scope, token_prefix, token_last4, created_at, rotated_at, expires_at, last_used_at, revoked_at, token_enc FROM api_tokens WHERE owner_id = ? AND id = ?`, ownerID, tokenID)
	var created int64
	var rotated, expires, lastUsed, revoked sql.NullInt64
	if err := row.Scan(&item.ID, &item.OwnerID, &item.Kind, &item.Name, &item.Scope, &item.Prefix, &item.Last4, &created, &rotated, &expires, &lastUsed, &revoked, &encrypted); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", item, ErrTokenNotFound
		}
		return "", item, err
	}
	item.CreatedAt = time.Unix(created, 0).UTC()
	item.RotatedAt = unixPointer(rotated)
	item.ExpiresAt = unixPointer(expires)
	item.LastUsed = unixPointer(lastUsed)
	item.RevokedAt = unixPointer(revoked)
	raw, err := decryptOwnerToken(encryptionKey, encrypted)
	return raw, item, err
}

// RotateOwnerToken replaces one token in place, preserving its owner and linked-token relationships.
func RotateOwnerToken(ctx context.Context, db *sql.DB, ownerID, tokenID, encryptionKey string, now time.Time) (TokenRecord, string, error) {
	return mutateToken(ctx, db, ownerID, tokenID, encryptionKey, now, func(tx *sql.Tx, item TokenRecord, raw string, sealed string) (TokenRecord, string, error) {
		result, err := tx.ExecContext(ctx, `UPDATE api_tokens SET token_hash = ?, token_prefix = ?, token_last4 = ?, token_enc = ?, rotated_at = ? WHERE owner_id = ? AND id = ? AND revoked_at IS NULL`, tokenHash(raw), raw[:12], raw[len(raw)-4:], sealed, now.Unix(), ownerID, tokenID)
		if err != nil {
			return TokenRecord{}, "", err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return TokenRecord{}, "", ErrTokenNotFound
		}
		item.Prefix, item.Last4 = raw[:12], raw[len(raw)-4:]
		item.RotatedAt = &now
		return item, raw, nil
	})
}

// CreateLinkedOwnerToken issues a named token, with a bounded active-token count.
func CreateLinkedOwnerToken(ctx context.Context, db *sql.DB, ownerID, name, scope string, expiresAt *time.Time, maxActive int, encryptionKey string, now time.Time) (TokenRecord, string, error) {
	name = strings.TrimSpace(name)
	if len([]rune(name)) < 1 || len([]rune(name)) > 64 {
		return TokenRecord{}, "", fmt.Errorf("linked token name must be 1–64 characters")
	}
	if scope == "" {
		scope = "read-write"
	}
	if scope != "read" && scope != "read-write" {
		return TokenRecord{}, "", fmt.Errorf("linked token scope must be read or read-write")
	}
	if maxActive < 1 {
		maxActive = 25
	}
	raw, err := newOwnerToken()
	if err != nil {
		return TokenRecord{}, "", err
	}
	sealed, err := encryptOwnerToken(encryptionKey, raw)
	if err != nil {
		return TokenRecord{}, "", err
	}
	publicID, err := newUUIDv7(now)
	if err != nil {
		return TokenRecord{}, "", err
	}
	err = Write(ctx, db, func(tx *sql.Tx) error {
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = ? AND kind = 'linked' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`, ownerID, now.Unix()).Scan(&active); err != nil {
			return err
		}
		if active >= maxActive {
			return ErrTokenLimit
		}
		var duplicate int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens WHERE owner_id = ? AND kind = 'linked' AND lower(name) = lower(?)`, ownerID, name).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate > 0 {
			return ErrTokenName
		}
		return insertTokenRow(ctx, tx, publicID, ownerID, "linked", name, scope, tokenHash(raw), raw[:12], raw[len(raw)-4:], sealed, expiresAt)
	})
	if err != nil {
		return TokenRecord{}, "", err
	}
	item := TokenRecord{ID: publicID, OwnerID: ownerID, Kind: "linked", Name: name, Scope: scope, Prefix: raw[:12], Last4: raw[len(raw)-4:], CreatedAt: now.UTC(), ExpiresAt: expiresAt}
	return item, raw, nil
}

// UpdateLinkedOwnerToken changes a linked token's name and optional expiry.
func UpdateLinkedOwnerToken(ctx context.Context, db *sql.DB, ownerID, tokenID, name string, expiresAt *time.Time, now time.Time) error {
	if !ValidTokenID(tokenID) {
		return ErrTokenNotFound
	}
	name = strings.TrimSpace(name)
	if len([]rune(name)) < 1 || len([]rune(name)) > 64 {
		return fmt.Errorf("linked token name must be 1–64 characters")
	}
	return Write(ctx, db, func(tx *sql.Tx) error {
		var duplicate int
		query := `SELECT COUNT(*) FROM api_tokens WHERE owner_id = ? AND kind = 'linked' AND id <> ? AND lower(name) = lower(?)`
		if err := tx.QueryRowContext(ctx, query, ownerID, tokenID, name).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate > 0 {
			return ErrTokenName
		}
		var expiry any
		if expiresAt != nil {
			expiry = expiresAt.Unix()
		}
		query = `UPDATE api_tokens SET name = ?, expires_at = ? WHERE owner_id = ? AND id = ? AND kind = 'linked' AND revoked_at IS NULL`
		result, err := tx.ExecContext(ctx, query, name, expiry, ownerID, tokenID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return ErrTokenNotFound
		}
		return nil
	})
}

// RevokeLinkedOwnerToken revokes one linked credential without touching its owner.
func RevokeLinkedOwnerToken(ctx context.Context, db *sql.DB, ownerID, tokenID string, now time.Time) error {
	if !ValidTokenID(tokenID) {
		return ErrTokenNotFound
	}
	var result sql.Result
	err := Write(ctx, db, func(tx *sql.Tx) error {
		var err error
		result, err = tx.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ?, revoked_reason = 'owner_revoked' WHERE owner_id = ? AND id = ? AND kind = 'linked' AND revoked_at IS NULL`, now.Unix(), ownerID, tokenID)
		return err
	})
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return ErrTokenNotFound
	}
	return nil
}

func mutateToken(ctx context.Context, db *sql.DB, ownerID, tokenID, encryptionKey string, now time.Time, mutate func(*sql.Tx, TokenRecord, string, string) (TokenRecord, string, error)) (TokenRecord, string, error) {
	if !ValidTokenID(tokenID) {
		return TokenRecord{}, "", ErrTokenNotFound
	}
	raw, err := newOwnerToken()
	if err != nil {
		return TokenRecord{}, "", err
	}
	sealed, err := encryptOwnerToken(encryptionKey, raw)
	if err != nil {
		return TokenRecord{}, "", err
	}
	var resultItem TokenRecord
	var resultRaw string
	err = Write(ctx, db, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT id, owner_id, kind, COALESCE(name,''), scope, token_prefix, token_last4, created_at, rotated_at, expires_at, last_used_at, revoked_at FROM api_tokens WHERE owner_id = ? AND id = ?`, ownerID, tokenID)
		item, err := scanTokenRecord(row)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrTokenNotFound
			}
			return err
		}
		item, raw, err = mutate(tx, item, raw, sealed)
		if err != nil {
			return err
		}
		resultItem, resultRaw = item, raw
		return nil
	})
	if err != nil {
		return TokenRecord{}, "", err
	}
	return resultItem, resultRaw, nil
}

type rowScanner interface{ Scan(...any) error }

// PublicTokenIDColumn returns the canonical API token identifier column.
func PublicTokenIDColumn(_ context.Context, _ *sql.DB) (string, error) {
	return "id", nil
}

func insertTokenRow(ctx context.Context, tx *sql.Tx, publicID, ownerID, kind, name, scope, hash, prefix, last4, encrypted string, expiresAt *time.Time) error {
	var expiry any
	if expiresAt != nil {
		expiry = expiresAt.UTC().Unix()
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO api_tokens (id, owner_id, kind, name, scope, token_hash, token_prefix, token_last4, token_enc, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, publicID, ownerID, kind, name, scope, hash, prefix, last4, encrypted, expiry)
	return err
}

// ValidTokenID reports whether value is a canonical UUID version 7 public token ID.
func ValidTokenID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' || value[14] != '7' {
		return false
	}
	if value[19] != '8' && value[19] != '9' && value[19] != 'a' && value[19] != 'b' && value[19] != 'A' && value[19] != 'B' {
		return false
	}
	for index, char := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		if !strings.ContainsRune("0123456789abcdefABCDEF", char) {
			return false
		}
	}
	return true
}

func newUUIDv7(now time.Time) (string, error) {
	var value [16]byte
	if _, err := io.ReadFull(rand.Reader, value[:]); err != nil {
		return "", err
	}
	milliseconds := uint64(now.UTC().UnixMilli())
	value[0] = byte(milliseconds >> 40)
	value[1] = byte(milliseconds >> 32)
	value[2] = byte(milliseconds >> 24)
	value[3] = byte(milliseconds >> 16)
	value[4] = byte(milliseconds >> 8)
	value[5] = byte(milliseconds)
	value[6] = (value[6] & 0x0f) | 0x70
	value[8] = (value[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:], nil
}

func scanTokenRecord(row rowScanner) (TokenRecord, error) {
	var item TokenRecord
	var created int64
	var rotated, expires, lastUsed, revoked sql.NullInt64
	err := row.Scan(&item.ID, &item.OwnerID, &item.Kind, &item.Name, &item.Scope, &item.Prefix, &item.Last4, &created, &rotated, &expires, &lastUsed, &revoked)
	if err != nil {
		return item, err
	}
	item.CreatedAt = time.Unix(created, 0).UTC()
	item.RotatedAt = unixPointer(rotated)
	item.ExpiresAt = unixPointer(expires)
	item.LastUsed = unixPointer(lastUsed)
	item.RevokedAt = unixPointer(revoked)
	return item, nil
}

func unixPointer(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	t := time.Unix(value.Int64, 0).UTC()
	return &t
}

func tokenHash(raw string) string {
	hash := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(hash[:])
}

func newOwnerToken() (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	result := make([]byte, 32)
	buffer := make([]byte, 64)
	for offset := 0; offset < len(result); {
		if _, err := io.ReadFull(rand.Reader, buffer); err != nil {
			return "", err
		}
		for _, value := range buffer {
			if value >= 248 {
				continue
			}
			result[offset] = alphabet[int(value)%len(alphabet)]
			offset++
			if offset == len(result) {
				break
			}
		}
	}
	return "own_" + string(result), nil
}

func validOwnerTokenFormat(raw string) bool {
	if len(raw) != 36 || !strings.HasPrefix(raw, "own_") {
		return false
	}
	for _, value := range raw[4:] {
		if !strings.ContainsRune("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", value) {
			return false
		}
	}
	return true
}

func randomID() (string, error) {
	b := make([]byte, 18)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func encryptOwnerToken(encodedKey, raw string) (string, error) {
	key, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil || len(key) != 32 {
		return "", fmt.Errorf("encryption key must be base64 encoding of 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(raw), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func decryptOwnerToken(encodedKey, encoded string) (string, error) {
	key, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil || len(key) != 32 {
		return "", fmt.Errorf("encryption key must be base64 encoding of 32 bytes")
	}
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(sealed) < aead.NonceSize()+aead.Overhead() {
		return "", fmt.Errorf("encrypted token is truncated")
	}
	nonce, ciphertext := sealed[:aead.NonceSize()], sealed[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
