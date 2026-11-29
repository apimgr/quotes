package database

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// CacheConfig contains the optional shared-cache connection settings.
type CacheConfig struct {
	Type          string
	URL           string
	Host          string
	Port          int
	Username      string
	Password      string
	DB            int
	TLS           bool
	TLSSkipVerify bool
	TLSCA         string
	TLSCert       string
	TLSKey        string
	ConfigDir     string
	PoolSize      int
	MinIdle       int
	Timeout       time.Duration
	Prefix        string
	TTL           time.Duration
}

// Cache provides expiring values and atomic fixed-window counters.
type Cache interface {
	Ping(context.Context) error
	Get(context.Context, string) (string, error)
	Set(context.Context, string, string, time.Duration) error
	Delete(context.Context, string) error
	IncrementWindow(context.Context, string, time.Duration) (int64, error)
	Close() error
}

// WeightedRateLimitCache is implemented by shared caches that persist window counters.
type WeightedRateLimitCache interface {
	AllowRateLimit(context.Context, string, int, time.Duration, time.Duration, time.Time) (bool, time.Duration, error)
	RateLimitExceeded(context.Context, string, int, time.Duration, time.Time) (bool, error)
}

// OpenCache creates the configured cache. none and memory never store shared
// rate-limit counters; callers must keep those in the database instead.
func OpenCache(ctx context.Context, cfg CacheConfig) (Cache, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
	case "", "memory":
		cache := &memoryCache{items: make(map[string]cacheEntry), prefix: cfg.Prefix}
		return cache, nil
	case "none":
		return nil, nil
	case "redis", "valkey":
		options, err := redisOptions(cfg)
		if err != nil {
			return nil, err
		}
		client := redis.NewClient(options)
		cache := &redisCache{client: client, prefix: cfg.Prefix, ttl: cfg.TTL}
		if err := cache.Ping(ctx); err != nil {
			_ = client.Close()
			return nil, fmt.Errorf("connect %s cache: %w", strings.ToLower(cfg.Type), err)
		}
		return cache, nil
	default:
		return nil, fmt.Errorf("unsupported cache type %q", cfg.Type)
	}
}

func redisOptions(cfg CacheConfig) (*redis.Options, error) {
	var options *redis.Options
	urlTLS := false
	if strings.TrimSpace(cfg.URL) != "" {
		parsedURL, err := url.Parse(cfg.URL)
		if err != nil {
			return nil, errors.New("parse cache URL")
		}
		scheme := strings.ToLower(parsedURL.Scheme)
		urlTLS = scheme == "rediss" || scheme == "valkeys"
		switch scheme {
		case "valkey":
			parsedURL.Scheme = "redis"
		case "valkeys":
			parsedURL.Scheme = "rediss"
		}
		value := parsedURL.String()
		parsed, err := redis.ParseURL(value)
		if err != nil {
			return nil, errors.New("cache URL is invalid")
		}
		options = parsed
	} else {
		if strings.TrimSpace(cfg.Host) == "" {
			return nil, errors.New("cache host is required when URL is empty")
		}
		port := cfg.Port
		if port == 0 {
			port = 6379
		}
		options = &redis.Options{Addr: cfg.Host + ":" + strconv.Itoa(port), Username: cfg.Username, Password: cfg.Password, DB: cfg.DB}
	}
	if cfg.PoolSize > 0 {
		options.PoolSize = cfg.PoolSize
	}
	if cfg.MinIdle > 0 {
		options.MinIdleConns = cfg.MinIdle
	}
	if cfg.Timeout > 0 {
		options.DialTimeout = cfg.Timeout
		options.ReadTimeout = cfg.Timeout
		options.WriteTimeout = cfg.Timeout
	}
	if cfg.TLS || urlTLS {
		if options.TLSConfig == nil {
			options.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.TLSSkipVerify} //nolint:gosec // Explicit operator setting.
		} else {
			options.TLSConfig = options.TLSConfig.Clone()
			options.TLSConfig.InsecureSkipVerify = cfg.TLSSkipVerify //nolint:gosec // Explicit operator setting.
		}
		if cfg.TLSCA != "" {
			caPath, err := sslPath(cfg.ConfigDir, cfg.TLSCA)
			if err != nil {
				return nil, err
			}
			certificate, err := os.ReadFile(caPath)
			if err != nil {
				return nil, fmt.Errorf("read cache TLS CA file: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(certificate) {
				return nil, errors.New("cache TLS CA file contains no certificates")
			}
			options.TLSConfig.RootCAs = pool
		}
		if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
			return nil, errors.New("cache TLS client certificate and key must both be set")
		}
		if cfg.TLSCert != "" {
			certPath, err := sslPath(cfg.ConfigDir, cfg.TLSCert)
			if err != nil {
				return nil, err
			}
			keyPath, err := sslPath(cfg.ConfigDir, cfg.TLSKey)
			if err != nil {
				return nil, err
			}
			certificate, err := tls.LoadX509KeyPair(certPath, keyPath)
			if err != nil {
				return nil, fmt.Errorf("load cache TLS client certificate: %w", err)
			}
			options.TLSConfig.Certificates = []tls.Certificate{certificate}
		}
	}
	return options, nil
}

func sslPath(configDir, filename string) (string, error) {
	if configDir == "" || filepath.IsAbs(filename) || filepath.Clean(filename) != filename || filename == "." || filename == ".." || strings.HasPrefix(filename, ".."+string(filepath.Separator)) {
		return "", errors.New("cache TLS file must be a relative path inside config_dir/ssl")
	}
	root, err := filepath.Abs(filepath.Join(configDir, "ssl"))
	if err != nil {
		return "", errors.New("resolve cache TLS directory")
	}
	path := filepath.Join(root, filename)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve cache TLS file: %w", err)
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("cache TLS file resolves outside config_dir/ssl")
	}
	return resolved, nil
}

type redisCache struct {
	client *redis.Client
	prefix string
	ttl    time.Duration
}

func (c *redisCache) key(key string) string          { return c.prefix + key }
func (c *redisCache) Ping(ctx context.Context) error { return c.client.Ping(ctx).Err() }
func (c *redisCache) Get(ctx context.Context, key string) (string, error) {
	return c.client.Get(ctx, c.key(key)).Result()
}
func (c *redisCache) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = c.ttl
	}
	return c.client.Set(ctx, c.key(key), value, ttl).Err()
}
func (c *redisCache) Delete(ctx context.Context, key string) error {
	return c.client.Del(ctx, c.key(key)).Err()
}
func (c *redisCache) IncrementWindow(ctx context.Context, key string, window time.Duration) (int64, error) {
	if window <= 0 {
		return 0, errors.New("counter window must be positive")
	}
	const script = `local n=redis.call('INCR', KEYS[1]); if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]); end; return n`
	return c.client.Eval(ctx, script, []string{c.key(key)}, window.Milliseconds()).Int64()
}

func (c *redisCache) AllowRateLimit(ctx context.Context, key string, limit int, window, retention time.Duration, now time.Time) (bool, time.Duration, error) {
	if limit < 1 || window < time.Second {
		return false, 0, errors.New("invalid rate limit parameters")
	}
	windowSeconds := int64(window / time.Second)
	if retention < 2*window {
		retention = 2 * window
	}
	if retention < time.Hour {
		retention = time.Hour
	}
	const script = `
local values = redis.call('HMGET', KEYS[1], 'count', 'prev_count', 'window_start')
local count = tonumber(values[1]) or 0
local previous = tonumber(values[2]) or 0
local start = tonumber(values[3]) or tonumber(ARGV[1])
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local elapsed = now - start
if elapsed < 0 then elapsed = 0 end
if values[1] == false then count = 1; previous = 0; start = now
else
  if elapsed >= window then
    local passed = math.floor(elapsed / window)
    if passed == 1 then previous = count else previous = 0 end
    count = 0
    start = start + passed * window
  end
  count = count + 1
end
elapsed = now - start
if elapsed < 0 then elapsed = 0 end
local weighted = previous * (1 - elapsed / window) + count
local allowed = 0
local retry = 0
if weighted <= tonumber(ARGV[3]) then allowed = 1
else
  local wait = window - elapsed
  if count <= tonumber(ARGV[3]) and previous > 0 then
    local weighted_wait = (previous + count - tonumber(ARGV[3])) * window / previous
    if weighted_wait < wait then wait = weighted_wait end
  end
  if wait < 1 then wait = 1 end
  retry = math.ceil(wait)
end
redis.call('HSET', KEYS[1], 'count', count, 'prev_count', previous, 'window_start', start, 'updated_at', now)
redis.call('EXPIRE', KEYS[1], tonumber(ARGV[4]))
return {allowed, retry}
`
	values, err := c.client.Eval(ctx, script, []string{c.key(key)}, now.UTC().Unix(), windowSeconds, limit, int64(retention/time.Second)).Int64Slice()
	if err != nil {
		return false, 0, err
	}
	if len(values) != 2 {
		return false, 0, errors.New("shared cache returned an invalid rate limit result")
	}
	return values[0] == 1, time.Duration(values[1]) * time.Second, nil
}

func (c *redisCache) RateLimitExceeded(ctx context.Context, key string, limit int, window time.Duration, now time.Time) (bool, error) {
	if limit < 1 || window < time.Second {
		return false, errors.New("invalid rate limit parameters")
	}
	const script = `
local values = redis.call('HMGET', KEYS[1], 'count', 'prev_count', 'window_start')
if values[1] == false then return 0 end
local count = tonumber(values[1])
local previous = tonumber(values[2]) or 0
local start = tonumber(values[3])
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local elapsed = now - start
if elapsed < 0 then elapsed = 0 end
if elapsed >= window then
  local passed = math.floor(elapsed / window)
  if passed > 1 then return 0 end
  previous = count
  count = 0
  elapsed = elapsed - window
end
local weighted = previous * (1 - elapsed / window) + count
if weighted >= tonumber(ARGV[3]) then return 1 end
return 0
`
	result, err := c.client.Eval(ctx, script, []string{c.key(key)}, now.UTC().Unix(), int64(window/time.Second), limit).Int64()
	return result == 1, err
}
func (c *redisCache) Close() error { return c.client.Close() }

type cacheEntry struct {
	value     string
	expiresAt time.Time
}

type memoryCache struct {
	mu     sync.Mutex
	items  map[string]cacheEntry
	prefix string
}

func (c *memoryCache) Ping(ctx context.Context) error { return ctx.Err() }
func (c *memoryCache) Get(ctx context.Context, key string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.items[c.prefix+key]
	if !ok || (!entry.expiresAt.IsZero() && time.Now().After(entry.expiresAt)) {
		delete(c.items, c.prefix+key)
		return "", redis.Nil
	}
	return entry.value, nil
}
func (c *memoryCache) Set(ctx context.Context, key, value string, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry := cacheEntry{value: value}
	if ttl > 0 {
		entry.expiresAt = time.Now().Add(ttl)
	}
	c.mu.Lock()
	c.items[c.prefix+key] = entry
	c.mu.Unlock()
	return nil
}
func (c *memoryCache) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.items, c.prefix+key)
	c.mu.Unlock()
	return nil
}
func (c *memoryCache) IncrementWindow(ctx context.Context, key string, window time.Duration) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("in-process cache does not store rate-limit counters")
}
func (c *memoryCache) Close() error {
	c.mu.Lock()
	c.items = nil
	c.mu.Unlock()
	return nil
}

// ValidateCacheURL validates the scheme without returning its credential data.
func ValidateCacheURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return errors.New("cache URL must contain a host")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "redis", "rediss", "valkey", "valkeys":
		return nil
	default:
		return errors.New("cache URL scheme must be redis, rediss, valkey, or valkeys")
	}
}
