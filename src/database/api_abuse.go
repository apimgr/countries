package database

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const apiAbuseThrottleDuration = 15 * time.Minute
const apiAbuseAlertInterval = time.Hour

// CheckAPIAbuseThrottle reports whether a hashed token currently has an abuse throttle.
func CheckAPIAbuseThrottle(ctx context.Context, db *sql.DB, tokenHash string, now time.Time) (bool, int, error) {
	if db == nil || !validAbuseTokenHash(tokenHash) {
		return false, 0, fmt.Errorf("database and SHA-256 token hash are required")
	}
	var blockedUntil int64
	err := db.QueryRowContext(ctx, `SELECT blocked_until FROM rate_limits WHERE key = ?`, "api_abuse:"+tokenHash).Scan(&blockedUntil)
	if err == sql.ErrNoRows {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read API-abuse throttle: %w", err)
	}
	remaining := blockedUntil - now.UTC().Unix()
	if remaining <= 0 {
		return false, 0, nil
	}
	return true, int(remaining), nil
}

// StartAPIAbuseThrottle starts a 15-minute token-only throttle and rate-limits alerts.
func StartAPIAbuseThrottle(ctx context.Context, db *sql.DB, tokenHash string, now time.Time) (bool, bool, error) {
	if db == nil || !validAbuseTokenHash(tokenHash) {
		return false, false, fmt.Errorf("database and SHA-256 token hash are required")
	}
	nowUnix := now.UTC().Unix()
	blockedUntil := now.Add(apiAbuseThrottleDuration).UTC().Unix()
	key := "api_abuse:" + tokenHash
	blocked, alert := false, false
	err := Write(ctx, db, func(tx *sql.Tx) error {
		var currentBlocked, lastAlert int64
		err := tx.QueryRowContext(ctx, `SELECT blocked_until, alerted_at FROM rate_limits WHERE key = ?`, key).Scan(&currentBlocked, &lastAlert)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && currentBlocked > nowUnix {
			blocked = true
			return nil
		}
		alert = lastAlert == 0 || nowUnix-lastAlert >= int64(apiAbuseAlertInterval.Seconds())
		if err == sql.ErrNoRows {
			_, err = tx.ExecContext(ctx, `INSERT INTO rate_limits (key, count, prev_count, window_start, updated_at, blocked_until, alerted_at) VALUES (?, 1, 0, ?, ?, ?, ?)`, key, nowUnix, nowUnix, blockedUntil, alertTimestamp(alert, nowUnix))
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE rate_limits SET count = 1, prev_count = 0, window_start = ?, updated_at = ?, blocked_until = ?, alerted_at = ? WHERE key = ?`, nowUnix, nowUnix, blockedUntil, alertTimestamp(alert, nowUnix, lastAlert), key)
		}
		if err != nil {
			return err
		}
		blocked = true
		return nil
	})
	if err != nil {
		return false, false, fmt.Errorf("start API-abuse throttle: %w", err)
	}
	return blocked, alert, nil
}

func alertTimestamp(alert bool, now int64, previous ...int64) int64 {
	if alert {
		return now
	}
	if len(previous) > 0 {
		return previous[0]
	}
	return 0
}

func validAbuseTokenHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if !strings.ContainsRune("0123456789abcdef", character) {
			return false
		}
	}
	return true
}
