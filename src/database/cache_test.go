package database

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMemoryCacheValuesAndWindowCounter(t *testing.T) {
	ctx := context.Background()
	cache, err := OpenCache(ctx, CacheConfig{Type: "memory", Prefix: "quotes:"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cache.Close(); err != nil {
			t.Errorf("close cache: %v", err)
		}
	})
	if err := cache.Set(ctx, "test", "value", time.Minute); err != nil {
		t.Fatal(err)
	}
	if value, err := cache.Get(ctx, "test"); err != nil || value != "value" {
		t.Fatalf("Get = (%q, %v)", value, err)
	}
	if _, err := cache.IncrementWindow(ctx, "counter", time.Minute); err == nil {
		t.Fatal("in-process cache accepted a rate-limit counter")
	}
	if err := cache.Delete(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Get(ctx, "test"); err == nil {
		t.Fatal("deleted value remained available")
	}
}

func TestRedisOptionsParseValkeyURLAndConfig(t *testing.T) {
	options, err := redisOptions(CacheConfig{
		Type: "valkey", URL: "valkeys://user:secret@cache.example.test:6380/4",
		PoolSize: 17, MinIdle: 3, Timeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.Addr != "cache.example.test:6380" || options.Username != "user" || options.Password != "secret" || options.DB != 4 {
		t.Fatalf("unexpected parsed redis options: %+v", options)
	}
	if options.TLSConfig == nil || options.PoolSize != 17 || options.MinIdleConns != 3 || options.ReadTimeout != 3*time.Second {
		t.Fatalf("TLS and pool settings were not applied: %+v", options)
	}
}

func TestCacheURLValidationDoesNotExposeCredentials(t *testing.T) {
	if err := ValidateCacheURL("valkey://user:secret@cache.example.test:6379/0"); err != nil {
		t.Fatal(err)
	}
	err := ValidateCacheURL("file:///tmp/cache")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("invalid URL error = %v", err)
	}
}

func TestCacheTLSFileMustRemainInsideSSLDirectory(t *testing.T) {
	root := t.TempDir()
	sslDir := filepath.Join(root, "ssl")
	if err := os.Mkdir(sslDir, 0700); err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(sslDir, "ca.pem")
	if err := os.WriteFile(certPath, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := sslPath(root, "ca.pem"); err != nil {
		t.Fatal(err)
	}
	if _, err := sslPath(root, "../outside.pem"); err == nil {
		t.Fatal("path traversal accepted")
	}
}
