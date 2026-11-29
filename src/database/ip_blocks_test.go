package database

import (
	"context"
	"net/netip"
	"path/filepath"
	"testing"
	"time"
)

func TestTemporaryIPBlockExtendsPersistsAndExpires(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	address := netip.MustParseAddr("2001:db8::42")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := store.PutTemporaryIPBlock(ctx, address, "request_flood", time.Hour, now); err != nil {
		t.Fatal(err)
	}
	if err := store.PutTemporaryIPBlock(ctx, address, "request_flood", 2*time.Hour, now.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	blocked, err := store.IsIPBlocked(ctx, address, now.Add(time.Hour))
	if err != nil || !blocked {
		t.Fatalf("block active before extended expiry = %v, err=%v", blocked, err)
	}
	blocks, err := store.LoadTemporaryIPBlocks(ctx, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].IP != address.String() || blocks[0].OffenseCount != 2 || blocks[0].ExpiresAt == nil || !blocks[0].ExpiresAt.Equal(now.Add(150*time.Minute)) {
		t.Fatalf("loaded blocks = %#v", blocks)
	}
	if deleted, err := store.ExpireIPBlocks(ctx, now.Add(151*time.Minute)); err != nil || deleted != 1 {
		t.Fatalf("expired blocks = %d, err=%v; want one deleted", deleted, err)
	}
	blocked, err = store.IsIPBlocked(ctx, address, now.Add(151*time.Minute))
	if err != nil || blocked {
		t.Fatalf("block active after expiry = %v, err=%v", blocked, err)
	}
}
