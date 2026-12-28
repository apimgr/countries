package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// UpdateCheckState is the last successful server release check.
type UpdateCheckState struct {
	Channel        string
	CurrentVersion string
	LatestVersion  string
	Available      bool
	CheckedAt      int64
}

// SaveUpdateCheckState atomically replaces the singleton successful check row.
func SaveUpdateCheckState(ctx context.Context, db *sql.DB, state UpdateCheckState) error {
	state.Channel = strings.TrimSpace(state.Channel)
	state.CurrentVersion = strings.TrimSpace(state.CurrentVersion)
	state.LatestVersion = strings.TrimSpace(state.LatestVersion)
	if state.Channel == "" || state.CurrentVersion == "" || state.LatestVersion == "" || state.CheckedAt <= 0 {
		return errors.New("update check state is incomplete")
	}
	return Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM update_check_state WHERE id = ?`, "server"); err != nil {
			return fmt.Errorf("replace prior update check state: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO update_check_state (id, channel, current_version, latest_version, available, checked_at) VALUES (?, ?, ?, ?, ?, ?)`,
			"server", state.Channel, state.CurrentVersion, state.LatestVersion, state.Available, state.CheckedAt); err != nil {
			return fmt.Errorf("save update check state: %w", err)
		}
		return nil
	})
}

// LoadUpdateCheckState returns the singleton row from the last successful check.
func LoadUpdateCheckState(ctx context.Context, db *sql.DB) (*UpdateCheckState, error) {
	var state UpdateCheckState
	if err := db.QueryRowContext(ctx, `SELECT channel, current_version, latest_version, available, checked_at FROM update_check_state WHERE id = ?`, "server").Scan(
		&state.Channel, &state.CurrentVersion, &state.LatestVersion, &state.Available, &state.CheckedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load update check state: %w", err)
	}
	return &state, nil
}
