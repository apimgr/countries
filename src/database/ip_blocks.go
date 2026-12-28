package database

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"time"
)

// BlockType identifies the lifetime and origin policy of an IP block.
type BlockType string

const (
	BlockTypeTemporary BlockType = "temporary"
	BlockTypePermanent BlockType = "permanent"
)

// IPBlock describes a persisted automatic temporary IP block.
type IPBlock struct {
	IP           string     `json:"ip"`
	CIDR         string     `json:"cidr,omitempty"`
	Type         BlockType  `json:"type"`
	Reason       string     `json:"reason"`
	BlockedAt    time.Time  `json:"blocked_at"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	OffenseCount int        `json:"offense_count"`
	AutoBlocked  bool       `json:"auto_blocked"`
}

func ensureIPBlockColumns(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(ip_blocks)`)
	if err != nil {
		return err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var ordinal, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&ordinal, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			_ = rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for name, statement := range map[string]string{
		"cidr":          `ALTER TABLE ip_blocks ADD COLUMN cidr TEXT NOT NULL DEFAULT ''`,
		"offense_count": `ALTER TABLE ip_blocks ADD COLUMN offense_count INTEGER NOT NULL DEFAULT 1`,
		"auto_blocked":  `ALTER TABLE ip_blocks ADD COLUMN auto_blocked BOOLEAN NOT NULL DEFAULT TRUE`,
	} {
		if !columns[name] {
			if err := addColumn(ctx, db, statement); err != nil {
				return fmt.Errorf("add %s column: %w", name, err)
			}
		}
	}
	return nil
}

// ReleaseAllowlistedIPBlocks removes active automatic blocks covered by trusted prefixes.
func ReleaseAllowlistedIPBlocks(ctx context.Context, db *sql.DB, values []string) ([]string, error) {
	if db == nil || len(values) == 0 {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		if prefix, err := netip.ParsePrefix(value); err == nil {
			prefixes = append(prefixes, prefix)
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT ip FROM ip_blocks WHERE auto_blocked = TRUE`)
	if err != nil {
		return nil, err
	}
	var remove []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			_ = rows.Close()
			return nil, err
		}
		addr, parseErr := netip.ParseAddr(value)
		if parseErr != nil {
			continue
		}
		addr = addr.Unmap()
		for _, prefix := range prefixes {
			if prefix.Contains(addr) {
				remove = append(remove, value)
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	removed := make([]string, 0, len(remove))
	for _, ip := range remove {
		result, err := db.ExecContext(ctx, `DELETE FROM ip_blocks WHERE ip = ? AND auto_blocked = TRUE`, ip)
		if err != nil {
			return removed, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return removed, err
		}
		if count > 0 {
			removed = append(removed, ip)
		}
	}
	return removed, nil
}

// AddIPBlock stores or extends an automatic temporary block for an address.
func AddIPBlock(ctx context.Context, db *sql.DB, block IPBlock) error {
	if db == nil || block.IP == "" || block.Type != BlockTypeTemporary || !block.AutoBlocked || block.ExpiresAt == nil || block.ExpiresAt.IsZero() {
		return fmt.Errorf("database and complete IP block are required")
	}
	return Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO ip_blocks (ip, cidr, type, reason, blocked_at, expires_at, offense_count, auto_blocked)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(ip) DO UPDATE SET type=excluded.type, reason=excluded.reason,
			blocked_at=excluded.blocked_at, expires_at=excluded.expires_at,
			offense_count=ip_blocks.offense_count+1, auto_blocked=excluded.auto_blocked`,
			block.IP, block.CIDR, block.Type, block.Reason, block.BlockedAt.UTC().Unix(), block.ExpiresAt.UTC().Unix(), block.OffenseCount, block.AutoBlocked)
		return err
	})
}

// IsIPBlocked reports an unexpired automatic block for a canonical IP address.
func IsIPBlocked(ctx context.Context, db *sql.DB, ip string, now time.Time) (bool, error) {
	if db == nil {
		return false, nil
	}
	var exists int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM ip_blocks WHERE ip = ? AND expires_at > ? LIMIT 1`, ip, now.UTC().Unix()).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// CleanupExpiredIPBlocks removes temporary blocks after their fixed expiry.
func CleanupExpiredIPBlocks(ctx context.Context, db *sql.DB, now time.Time) (int64, error) {
	if db == nil {
		return 0, fmt.Errorf("database is required")
	}
	result, err := db.ExecContext(ctx, `DELETE FROM ip_blocks WHERE expires_at IS NULL OR expires_at <= ?`, now.UTC().Unix())
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// LoadIPBlocks returns active temporary blocks and discards expired rows.
func LoadIPBlocks(ctx context.Context, db *sql.DB, now time.Time) ([]IPBlock, error) {
	if _, err := CleanupExpiredIPBlocks(ctx, db, now); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT ip, cidr, type, reason, blocked_at, expires_at, offense_count, auto_blocked FROM ip_blocks WHERE expires_at > ?`, now.UTC().Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	blocks := make([]IPBlock, 0)
	for rows.Next() {
		var block IPBlock
		var blockType string
		var blockedAt, expiresAt int64
		if err := rows.Scan(&block.IP, &block.CIDR, &blockType, &block.Reason, &blockedAt, &expiresAt, &block.OffenseCount, &block.AutoBlocked); err != nil {
			return nil, err
		}
		block.Type = BlockType(blockType)
		block.BlockedAt = time.Unix(blockedAt, 0).UTC()
		expires := time.Unix(expiresAt, 0).UTC()
		block.ExpiresAt = &expires
		blocks = append(blocks, block)
	}
	return blocks, rows.Err()
}
