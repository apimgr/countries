package database

import (
	"context"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/countries/src/testutil"
)

func TestIPBlockPersistenceAndExpiry(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "ip-blocks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	expiresAt := now.Add(time.Hour)
	block := IPBlock{IP: "192.0.2.3", Type: BlockTypeTemporary, Reason: "request_flood", BlockedAt: now, ExpiresAt: &expiresAt, OffenseCount: 1, AutoBlocked: true}
	if err := AddIPBlock(context.Background(), db, block); err != nil {
		t.Fatal(err)
	}
	active, err := IsIPBlocked(context.Background(), db, block.IP, now.Add(time.Minute))
	if err != nil || !active {
		t.Fatalf("active block = %v, error = %v", active, err)
	}
	blocks, err := LoadIPBlocks(context.Background(), db, now.Add(time.Minute))
	if err != nil || len(blocks) != 1 || blocks[0].Reason != block.Reason {
		t.Fatalf("loaded blocks = %#v, error = %v", blocks, err)
	}
	if removed, err := CleanupExpiredIPBlocks(context.Background(), db, now.Add(time.Hour)); err != nil || removed != 1 {
		t.Fatalf("expired rows removed = %d, error = %v", removed, err)
	}
	active, err = IsIPBlocked(context.Background(), db, block.IP, now.Add(time.Hour))
	if err != nil || active {
		t.Fatalf("expired block = %v, error = %v", active, err)
	}
}

func TestReleaseAllowlistedIPBlocks(t *testing.T) {
	db, err := Open(filepath.Join(testutil.TempDir(t), "allowlist-blocks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := time.Now().UTC()
	for _, ip := range []string{"192.0.2.4", "198.51.100.4"} {
		expiresAt := now.Add(time.Hour)
		if err := AddIPBlock(context.Background(), db, IPBlock{IP: ip, Type: BlockTypeTemporary, Reason: "request_flood", BlockedAt: now, ExpiresAt: &expiresAt, AutoBlocked: true}); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := ReleaseAllowlistedIPBlocks(context.Background(), db, []string{netip.MustParsePrefix("192.0.2.0/24").String()})
	if err != nil || len(removed) != 1 || removed[0] != "192.0.2.4" {
		t.Fatalf("released blocks = %v, error = %v", removed, err)
	}
	blocked, err := IsIPBlocked(context.Background(), db, "192.0.2.4", now)
	if err != nil || blocked {
		t.Fatalf("allowlisted block remains active = %v, error = %v", blocked, err)
	}
}
