package database

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/apimgr/countries/src/testutil"
)

func TestUpdateCheckStateUpsertsOnlySuccessfulResult(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "server.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer func() {
		if err := Close(db); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	ctx := context.Background()
	first := UpdateCheckState{Channel: "stable", CurrentVersion: "1.2.0", LatestVersion: "1.3.0", Available: true, CheckedAt: 100}
	if err := SaveUpdateCheckState(ctx, db, first); err != nil {
		t.Fatalf("SaveUpdateCheckState(first) error = %v", err)
	}
	second := UpdateCheckState{Channel: "beta", CurrentVersion: "1.2.0", LatestVersion: "1.2.0", Available: false, CheckedAt: 200}
	if err := SaveUpdateCheckState(ctx, db, second); err != nil {
		t.Fatalf("SaveUpdateCheckState(second) error = %v", err)
	}
	got, err := LoadUpdateCheckState(ctx, db)
	if err != nil || got == nil || *got != second {
		t.Fatalf("LoadUpdateCheckState() = (%+v, %v), want %+v", got, err, second)
	}
	if err := SaveUpdateCheckState(ctx, db, UpdateCheckState{}); err == nil {
		t.Fatal("SaveUpdateCheckState() accepted an incomplete result")
	}
	got, err = LoadUpdateCheckState(ctx, db)
	if err != nil || got == nil || *got != second {
		t.Fatalf("failed save replaced the prior result: (%+v, %v)", got, err)
	}
}
