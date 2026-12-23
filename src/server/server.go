package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apimgr/quotes/src/blocklists"
	"github.com/apimgr/quotes/src/catalog"
	commonformat "github.com/apimgr/quotes/src/common/format"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/common/theme"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/contact"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/geoip"
	graphqltheme "github.com/apimgr/quotes/src/graphql"
	"github.com/apimgr/quotes/src/logging"
	"github.com/apimgr/quotes/src/mode"
	notifications "github.com/apimgr/quotes/src/notification"
	"github.com/apimgr/quotes/src/overlay"
	owners "github.com/apimgr/quotes/src/owner"
	"github.com/apimgr/quotes/src/paths"
	"github.com/apimgr/quotes/src/scheduler"
	"github.com/apimgr/quotes/src/securitypgp"
	"github.com/apimgr/quotes/src/server/metrics"
	swaggertheme "github.com/apimgr/quotes/src/swagger"
	"github.com/apimgr/quotes/src/vulndb"
	"github.com/graphql-go/graphql"
	"golang.org/x/net/publicsuffix"
)

const apiVersion = "v1"
const maxRequestBytes = 1 << 20
const defaultPageSize = 250
const maximumPageSize = 1000

type buildStampKey struct{}

//go:embed static/*
var staticAssets embed.FS

func embeddedStaticFiles() fs.FS {
	files, err := fs.Sub(staticAssets, "static")
	if err != nil {
		panic(err)
	}
	return files
}

type response struct {
	OK         bool        `json:"ok"`
	Data       interface{} `json:"data,omitempty"`
	Pagination *pagination `json:"pagination,omitempty"`
}

type pagination struct {
	Page  int `json:"page"`
	Limit int `json:"limit"`
	Total int `json:"total"`
	Pages int `json:"pages"`
}

type errorResponse struct {
	OK      bool                   `json:"ok"`
	Error   string                 `json:"error"`
	Message string                 `json:"message"`
	Details map[string]interface{} `json:"details,omitempty"`
}

type rateCounter struct {
	start         time.Time
	count         int64
	previousCount int64
	window        time.Duration
}

type rateLimiter struct {
	mu             sync.Mutex
	fallbackMu     sync.Mutex
	requests       map[string]rateCounter
	database       *database.Store
	cache          database.Cache
	cacheFallback  bool
	fallbackStop   chan struct{}
	fallbackDone   chan struct{}
	fallbackErr    error
	owners         *owners.Service
	operatorToken  string
	limits         config.RateLimitConfig
	dynamic        bool
	logger         *logging.Logger
	metrics        *metrics.Registry
	blocklists     *blocklists.Manager
	notifier       *notifications.Notifier
	identitySecret []byte
}

type rateLimiterLifecycleHandler struct {
	http.Handler
	limiter *rateLimiter
}

func (h *rateLimiterLifecycleHandler) Close() error {
	return h.limiter.Close()
}

func newRateLimiter(limits config.RateLimitConfig) *rateLimiter {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		panic("cryptographic randomness is unavailable for rate-limit identities")
	}
	return &rateLimiter{requests: make(map[string]rateCounter), limits: limits, identitySecret: secret}
}

func (l *rateLimiter) allow(key string, limit int, window, retention time.Duration, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if window < time.Second || limit < 1 {
		return false, 0
	}
	if minimumRetention := 2 * window; retention < minimumRetention {
		retention = minimumRetention
	}
	entry := l.requests[key]
	if entry.start.IsZero() {
		if len(l.requests) >= 10000 {
			for otherKey, counter := range l.requests {
				if now.Sub(counter.start) >= retention {
					delete(l.requests, otherKey)
				}
			}
			if len(l.requests) >= 10000 {
				return false, window
			}
		}
		entry.start, entry.window = now, window
	} else {
		elapsed := now.Sub(entry.start)
		if elapsed < 0 {
			elapsed = 0
		}
		if elapsed >= window {
			windowsPassed := elapsed / window
			if windowsPassed == 1 {
				entry.previousCount = entry.count
			} else {
				entry.previousCount = 0
			}
			entry.count = 0
			entry.start = entry.start.Add(windowsPassed * window)
		}
		entry.window = window
	}
	elapsed := now.Sub(entry.start)
	if elapsed < 0 {
		elapsed = 0
	}
	entry.count++
	weighted := float64(entry.previousCount)*(1-float64(elapsed)/float64(window)) + float64(entry.count)
	allowed := weighted <= float64(limit)
	var retryAfter time.Duration
	if !allowed {
		remaining := window - elapsed
		waitSeconds := float64(remaining) / float64(time.Second)
		if entry.count <= int64(limit) && entry.previousCount > 0 {
			weightedWait := float64(entry.previousCount+entry.count-int64(limit)) * float64(window) / float64(entry.previousCount)
			if weightedWait < waitSeconds {
				waitSeconds = weightedWait
			}
		}
		if waitSeconds < 1 {
			waitSeconds = 1
		}
		retryAfter = time.Duration(math.Ceil(waitSeconds)) * time.Second
	}
	l.requests[key] = entry
	if len(l.requests) > 10000 {
		for otherKey, counter := range l.requests {
			if now.Sub(counter.start) >= retention {
				delete(l.requests, otherKey)
			}
		}
	}
	return allowed, retryAfter
}

func (l *rateLimiter) allowRequest(ctx context.Context, key string, bucket config.RateLimitBucketConfig, retention time.Duration, now time.Time) (bool, time.Duration, error) {
	window := time.Duration(bucket.Window) * time.Second
	if shared, ok := l.cache.(database.WeightedRateLimitCache); ok {
		if l.usingMemoryFallback() {
			allowed, retryAfter := l.allow(key, bucket.Requests, window, retention, now)
			return allowed, retryAfter, nil
		}
		allowed, retryAfter, err := shared.AllowRateLimit(ctx, key, bucket.Requests, window, retention, now)
		if err == nil {
			if l.database != nil {
				if _, _, persistErr := l.database.AllowRateLimit(ctx, key, bucket.Requests, window, retention, now); persistErr != nil {
					log.Printf("WARN could not persist the shared rate-limit snapshot")
				}
			}
			return allowed, retryAfter, nil
		}
		if l.database == nil {
			return false, 0, err
		}
		if fallbackErr := l.activateMemoryFallback(ctx, err); fallbackErr != nil {
			return false, 0, fallbackErr
		}
		allowed, retryAfter = l.allow(key, bucket.Requests, window, retention, now)
		return allowed, retryAfter, nil
	}
	if l.database != nil {
		allowed, retryAfter, err := l.database.AllowRateLimit(ctx, key, bucket.Requests, window, retention, now)
		return allowed, retryAfter, err
	}
	allowed, retryAfter := l.allow(key, bucket.Requests, window, retention, now)
	return allowed, retryAfter, nil
}

func (l *rateLimiter) rateLimitExceeded(ctx context.Context, key string, limit int, window time.Duration, now time.Time) (bool, error) {
	if shared, ok := l.cache.(database.WeightedRateLimitCache); ok {
		if l.usingMemoryFallback() {
			return l.memoryRateLimitExceeded(key, limit, window, now), nil
		}
		if exceeded, err := shared.RateLimitExceeded(ctx, key, limit, window, now); err == nil {
			return exceeded, nil
		} else if l.database != nil {
			if fallbackErr := l.activateMemoryFallback(ctx, err); fallbackErr != nil {
				return false, fallbackErr
			}
			return l.memoryRateLimitExceeded(key, limit, window, now), nil
		} else {
			return false, err
		}
	}
	if l.database != nil {
		return l.database.RateLimitExceeded(ctx, key, limit, window, now)
	}
	return false, nil
}

func (l *rateLimiter) usingMemoryFallback() bool {
	l.fallbackMu.Lock()
	defer l.fallbackMu.Unlock()
	return l.cacheFallback
}

func (l *rateLimiter) activateMemoryFallback(ctx context.Context, cacheErr error) error {
	l.fallbackMu.Lock()
	defer l.fallbackMu.Unlock()
	if l.cacheFallback {
		return nil
	}
	if l.database == nil {
		return fmt.Errorf("external cache is unavailable and no database is configured: %w", cacheErr)
	}
	counters, err := l.database.LoadRateLimitCounters(ctx)
	if err != nil {
		return fmt.Errorf("external cache is unavailable and persisted rate-limit counters could not be loaded: %w", err)
	}
	now := time.Now().UTC()
	retention := rateLimitRetentionWindow(l.currentLimits())
	l.mu.Lock()
	for _, counter := range counters {
		if counter.WindowStart.IsZero() || now.Sub(counter.WindowStart) > retention {
			continue
		}
		l.requests[counter.Key] = rateCounter{start: counter.WindowStart, count: counter.Count, previousCount: counter.Previous}
	}
	l.mu.Unlock()
	l.cacheFallback = true
	l.fallbackStop = make(chan struct{})
	l.fallbackDone = make(chan struct{})
	log.Printf("WARN external cache unavailable; rate limits using in-process counters with persisted database snapshots")
	stop := l.fallbackStop
	go l.flushMemoryFallback(stop)
	return nil
}

func (l *rateLimiter) memoryRateLimitExceeded(key string, limit int, window time.Duration, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, exists := l.requests[key]
	if !exists || entry.start.IsZero() || limit < 1 || window < time.Second {
		return false
	}
	elapsed := now.Sub(entry.start)
	if elapsed < 0 {
		elapsed = 0
	}
	count, previous := entry.count, entry.previousCount
	if elapsed >= window {
		if elapsed/window > 1 {
			return false
		}
		previous, count = count, 0
		elapsed -= window
	}
	weighted := float64(previous)*(1-float64(elapsed)/float64(window)) + float64(count)
	return weighted >= float64(limit)
}

func (l *rateLimiter) flushMemoryFallback(stop <-chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	defer close(l.fallbackDone)
	for {
		select {
		case <-stop:
			l.fallbackErr = l.flushRateLimitSnapshot(context.Background())
			return
		case <-ticker.C:
			if err := l.flushRateLimitSnapshot(context.Background()); err != nil {
				log.Printf("ERROR flush in-process rate-limit counters: %v", err)
			}
		}
	}
}

func (l *rateLimiter) flushRateLimitSnapshot(ctx context.Context) error {
	if l.database == nil {
		return errors.New("database is unavailable for rate-limit counter flush")
	}
	l.mu.Lock()
	counters := make([]database.RateLimitCounter, 0, len(l.requests))
	for key, counter := range l.requests {
		if counter.start.IsZero() {
			continue
		}
		counters = append(counters, database.RateLimitCounter{Key: key, Count: counter.count, Previous: counter.previousCount, WindowStart: counter.start})
	}
	l.mu.Unlock()
	return l.database.FlushRateLimitCounters(ctx, counters, time.Now().UTC())
}

func (l *rateLimiter) Close() error {
	l.fallbackMu.Lock()
	stop, done := l.fallbackStop, l.fallbackDone
	if stop != nil {
		close(stop)
		l.fallbackStop = nil
	}
	l.fallbackMu.Unlock()
	if done != nil {
		<-done
		return l.fallbackErr
	}
	return nil
}

func rateLimitRetentionWindow(limits config.RateLimitConfig) time.Duration {
	maximum := 60
	for _, window := range []int{
		limits.Read.Window,
		limits.Write.Window,
		limits.Health.Window,
		limits.Strict.Window,
		limits.AuthFailures.Window,
	} {
		if window > maximum {
			maximum = window
		}
	}
	retention := 2 * time.Duration(maximum) * time.Second
	if retention < time.Hour {
		retention = time.Hour
	}
	return retention
}

func (l *rateLimiter) currentLimits() config.RateLimitConfig {
	if l.dynamic {
		return normalizeRateLimitConfig(config.Get().Server.RateLimit)
	}
	return l.limits
}

func normalizeRateLimitConfig(limits config.RateLimitConfig) config.RateLimitConfig {
	defaults := config.RateLimitConfig{
		Read:         config.RateLimitBucketConfig{Requests: 120, Window: 60},
		Write:        config.RateLimitBucketConfig{Requests: 10, Window: 60},
		Health:       config.RateLimitBucketConfig{Requests: 120, Window: 60},
		Strict:       config.RateLimitBucketConfig{Requests: 10, Window: 900},
		AuthFailures: config.RateLimitBucketConfig{Requests: 5, Window: 900},
		GlobalBurst:  240,
	}
	if limits.Read.Requests <= 0 || limits.Read.Window <= 0 {
		limits.Read = defaults.Read
	}
	if limits.Write.Requests <= 0 || limits.Write.Window <= 0 {
		limits.Write = defaults.Write
	}
	if limits.Health.Requests <= 0 || limits.Health.Window <= 0 {
		limits.Health = defaults.Health
	}
	if limits.Strict.Requests <= 0 || limits.Strict.Window <= 0 {
		limits.Strict = defaults.Strict
	}
	if limits.AuthFailures.Requests <= 0 || limits.AuthFailures.Window <= 0 {
		limits.AuthFailures = defaults.AuthFailures
	}
	if limits.GlobalBurst <= 0 {
		limits.GlobalBurst = defaults.GlobalBurst
	}
	return limits
}

// NewHandler builds the public web, REST, OpenAPI, and GraphQL surfaces.
func NewHandler(store *catalog.Catalog, version string, limits config.RateLimitConfig) http.Handler {
	return newHandler(store, version, version, limits, "", nil, nil, "", config.TrustedProxiesConfig{ClientIPHeader: "auto"}, nil, geoip.Policy{})
}

func NewHandlerWithToken(store *catalog.Catalog, version string, limits config.RateLimitConfig, operatorToken string) http.Handler {
	return newHandler(store, version, version, limits, operatorToken, nil, nil, "", config.TrustedProxiesConfig{ClientIPHeader: "auto"}, nil, geoip.Policy{})
}

func NewHandlerWithBuildStamp(store *catalog.Catalog, version, buildStamp string, limits config.RateLimitConfig, operatorToken string) http.Handler {
	return NewHandlerWithDependencies(store, version, buildStamp, limits, operatorToken, nil, nil, "", config.TrustedProxiesConfig{ClientIPHeader: "auto"}, nil, geoip.Policy{})
}

// NewHandlerWithDependencies builds the application handler with persistent owner data.
type HandlerDependencies struct {
	Metrics         *metrics.Registry
	Logger          *logging.Logger
	Blocklists      *blocklists.Manager
	VulnerabilityDB *vulndb.Manager
	Notifications   *notifications.Notifier
	Scheduler       *scheduler.Scheduler
	Cache           database.Cache
	I2P             *overlay.I2PManager
	Tor             *overlay.TorManager
	EncryptionKey   []byte
	BuildCommit     string
	BuildDate       string
}

func NewHandlerWithDependencies(store *catalog.Catalog, version, buildStamp string, limits config.RateLimitConfig, operatorToken string, databaseStore *database.Store, ownerService *owners.Service, baseURL string, trustedProxies config.TrustedProxiesConfig, geoManager *geoip.Manager, geoPolicy geoip.Policy, extras ...HandlerDependencies) http.Handler {
	if strings.TrimSpace(buildStamp) == "" {
		buildStamp = version
	}
	return newHandler(store, version, buildStamp, limits, operatorToken, databaseStore, ownerService, baseURL, trustedProxies, geoManager, geoPolicy, extras...)
}

func newHandler(store *catalog.Catalog, version, buildStamp string, limits config.RateLimitConfig, operatorToken string, databaseStore *database.Store, ownerService *owners.Service, baseURL string, trustedProxies config.TrustedProxiesConfig, geoManager *geoip.Manager, geoPolicy geoip.Policy, extras ...HandlerDependencies) http.Handler {
	handler, _ := newHandlerWithRegistry(store, version, buildStamp, limits, operatorToken, databaseStore, ownerService, baseURL, trustedProxies, geoManager, geoPolicy, extras...)
	return handler
}

func newHandlerWithRegistry(store *catalog.Catalog, version, buildStamp string, limits config.RateLimitConfig, operatorToken string, databaseStore *database.Store, ownerService *owners.Service, baseURL string, trustedProxies config.TrustedProxiesConfig, geoManager *geoip.Manager, geoPolicy geoip.Policy, extras ...HandlerDependencies) (http.Handler, *RouteRegistry) {
	mux := newRouteRegistry()
	var metricsRegistry *metrics.Registry
	var logger *logging.Logger
	var notifier *notifications.Notifier
	var buildCommit, buildDate string
	var schedulerRunner *scheduler.Scheduler
	var i2pManager *overlay.I2PManager
	var torManager *overlay.TorManager
	originRegistry := newOriginRegistry()
	if len(extras) > 0 {
		metricsRegistry, notifier, schedulerRunner, buildCommit, buildDate, i2pManager, torManager = extras[0].Metrics, extras[0].Notifications, extras[0].Scheduler, extras[0].BuildCommit, extras[0].BuildDate, extras[0].I2P, extras[0].Tor
		logger = extras[0].Logger
	}
	limits = normalizeRateLimitConfig(limits)
	var contactService *contact.Service
	var pgpManager *securitypgp.Manager
	contactOptions := ContactHTTPOptions{Enabled: false, AppVersion: version, CommitHash: buildStamp}
	if databaseStore != nil && len(extras) > 0 {
		if installationSecret, secretErr := databaseStore.Secret(context.Background(), "installation_secret"); secretErr == nil {
			pgpManager, _ = securitypgp.New(filepath.Join(paths.GetDirectories().Config, "security"), installationSecret)
			clear(installationSecret)
		}
		key := extras[0].EncryptionKey
		if len(key) == 32 {
			options := contact.DefaultOptions()
			options.Enabled = false
			options.EncryptionKey = key
			options.AppName = strings.TrimSpace(config.Get().Server.Branding.Title)
			options.SecurityKeyLockPath = filepath.Join(paths.GetDirectories().Config, "security", "report-rotation.lock")
			if options.AppName == "" {
				options.AppName = "Quotes"
			}
			options.FQDN = strings.TrimSpace(config.Get().Server.FQDN)
			options.DefaultLanguage = config.Get().Server.I18N.DefaultLanguage
			options.Translate = i18n.Translate
			contactOptions.MaxLinks = options.MaxLinks
			contactOptions.RejectMarkup = options.RejectMarkup
			contactOptions.RouteExists = func(path string) bool {
				request := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: path}}
				_, pattern := mux.Handler(request)
				if pattern == "" {
					return false
				}
				if strings.HasPrefix(pattern, "GET /quotes/{id}") {
					id, err := strconv.Atoi(strings.TrimPrefix(path, "/quotes/"))
					if err != nil {
						return false
					}
					if _, err := store.Get("", id); err != nil {
						return false
					}
				}
				return true
			}
			roles := config.Get().Server.Contact
			options.SecurityRecipient = strings.TrimSpace(roles.Security.Email)
			if options.SecurityRecipient == "" {
				fqdn := strings.TrimSpace(config.Get().Server.FQDN)
				if fqdn == "" {
					fqdn = strings.TrimSpace(config.Get().Server.Notifications.Email.From.Email)
					if at := strings.LastIndex(fqdn, "@"); at >= 0 {
						fqdn = fqdn[at+1:]
					}
				}
				if fqdn != "" {
					options.SecurityRecipient = "security@" + fqdn
				}
			}
			options.AbuseRecipient = strings.TrimSpace(roles.Abuse.Email)
			options.GeneralRecipient = firstRecipient(roles.General.Email, roles.Admin.Email)
			options.DPORecipient = firstRecipient(roles.DPO.Email, roles.General.Email, roles.Admin.Email)
			options.From = strings.TrimSpace(config.Get().Server.Notifications.Email.From.Email)
			hasMailer := false
			if pgpManager != nil {
				if _, _, err := pgpManager.PublicKey(); err == nil {
					options.ProjectPGP = projectReportEncryptor{manager: pgpManager}
					options.ResearcherPGP = researcherReportEncryptor{}
				}
			}
			if notifier != nil && notifier.Status().Enabled {
				_, sender, fqdn := notifier.Sender()
				options.From = sender
				if options.FQDN == "" {
					options.FQDN = fqdn
				}
				options.Mailer = notificationMailer{notifier: notifier}
				if options.SecurityRecipient == "" && fqdn != "" {
					options.SecurityRecipient = "security@" + fqdn
				}
				hasMailer = true
				if options.AbuseRecipient != "" {
					contactOptions.Types = append(contactOptions.Types, "abuse")
				}
				if options.GeneralRecipient != "" {
					contactOptions.Types = append(contactOptions.Types, "dmca")
				}
				if options.DPORecipient != "" {
					contactOptions.Types = append(contactOptions.Types, "privacy")
				}
				contactOptions.AbuseEmail, contactOptions.AbuseEmailSet = roles.Abuse.Email, roles.Abuse.Email != ""
			}
			options.Enabled = options.SecurityRecipient != "" || (hasMailer && (options.AbuseRecipient != "" || options.GeneralRecipient != "" || options.DPORecipient != ""))
			var serviceErr error
			contactService, serviceErr = contact.New(context.Background(), databaseStore, options)
			if serviceErr != nil {
				log.Printf("contact reporting is unavailable: %v", serviceErr)
				contactOptions.Enabled = false
			}
		}
		contactOptions.Enabled = contactService != nil && contactService.Enabled()
	}
	limiter := newRateLimiter(limits)
	limiter.database = databaseStore
	if len(extras) > 0 {
		limiter.cache = extras[0].Cache
		limiter.blocklists = extras[0].Blocklists
		limiter.notifier = extras[0].Notifications
	}
	if databaseStore != nil {
		installationSecret, secretErr := databaseStore.Secret(context.Background(), "installation_secret")
		if secretErr == nil && len(installationSecret) > 0 {
			limiter.identitySecret = append(limiter.identitySecret[:0], installationSecret...)
			clear(installationSecret)
			if err := migrateLegacyRateLimitKeys(context.Background(), databaseStore, limiter); err != nil {
				log.Printf("WARN could not migrate legacy rate-limit identifiers: %v", err)
				if clearErr := clearLegacyRateLimitKeys(context.Background(), databaseStore); clearErr != nil {
					log.Printf("ERROR could not clear legacy rate-limit identifiers: %v", clearErr)
				}
			}
		} else if secretErr != nil {
			log.Printf("WARN installation_secret unavailable; using process-local rate-limit identity key: %v", secretErr)
		}
	}
	limiter.owners = ownerService
	limiter.operatorToken = operatorToken
	limiter.dynamic = databaseStore != nil && limits == normalizeRateLimitConfig(config.Get().Server.RateLimit)
	limiter.logger = logger
	limiter.metrics = metricsRegistry
	registerTorControlRoutes(mux, torManager)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		home(w, r, store)
	})
	mux.HandleFunc("GET /server", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/server/about", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /random", randomQuotePage(store))
	mux.HandleFunc("GET /quotes/{id}", quotePage(store))
	mux.HandleFunc("GET /server/about", aboutPage(version, buildDate))
	metricsHandler := metricsServiceHandler(metricsRegistry)
	metricsMounted := metricsRegistry != nil && config.Get().Server.Metrics.Enabled
	for _, path := range []string{"/server/metrics", "/api/" + apiVersion + "/server/metrics", "/api/metrics"} {
		base := routeWithHandler(http.MethodGet, path, metricsHandler)
		base.Mounted = metricsMounted
		mux.Add(base)
		service := routeWithHandler(http.MethodGet, path+"/{service}", metricsHandler)
		service.Mounted = metricsMounted
		mux.Add(service)
	}
	for _, path := range []string{"/metrics", "/metrics/{service}"} {
		rootRoute := routeWithHandler(http.MethodGet, path, metricsHandler)
		rootRoute.Mounted = metricsMounted && config.Get().Server.Metrics.Root.Enabled
		mux.Add(rootRoute)
	}
	mux.HandleFunc("GET /server/help", func(w http.ResponseWriter, r *http.Request) { helpHubPage(w, r, torManager, i2pManager) })
	mux.HandleFunc("GET /server/help/mcp", helpMCPPage)
	mux.HandleFunc("POST /server/consent", func(w http.ResponseWriter, r *http.Request) { consentHandler(w, r, ownerService) })
	mux.HandleFunc("POST /server/announcements/dismiss", announcementDismissHandler)
	mux.HandleFunc("POST /server/ccpa", ccpaHandler)
	mux.HandleFunc("GET /server/dpo", dpoPage)
	mux.HandleFunc("GET /server/security", securityOverviewPage(contactService, len(contactOptions.Types) > 0, pgpManager))
	if contactService != nil && contactService.Enabled() {
		contactHandler := ContactHandler(contactService, contactOptions)
		contactAPIHandler := ContactAPIHandler(contactService, contactOptions)
		mux.Handle("GET /server/contact", contactHandler)
		mux.Handle("POST /server/contact", contactHandler)
		mux.Handle("GET /server/security/report/{tracking_id}", SecurityStatusHandler(contactService, contactOptions))
		mux.Handle("GET /api/"+apiVersion+"/server/contact", contactAPIHandler)
		mux.Handle("POST /api/"+apiVersion+"/server/contact", contactAPIHandler)
	} else {
		for _, item := range []struct{ method, path string }{
			{http.MethodGet, "/server/contact"},
			{http.MethodPost, "/server/contact"},
			{http.MethodGet, "/server/security/report/{tracking_id}"},
			{http.MethodGet, "/api/" + apiVersion + "/server/contact"},
			{http.MethodPost, "/api/" + apiVersion + "/server/contact"},
		} {
			mux.Add(routeWithHandler(item.method, item.path, http.NotFoundHandler()))
		}
	}
	mux.HandleFunc("GET /server/preferences", preferencesPage)
	mux.HandleFunc("GET /server/tracking.js", trackingScriptHandler)
	mux.HandleFunc("POST /server/preferences", func(w http.ResponseWriter, r *http.Request) { savePreferences(w, r, ownerService) })
	registerTokenRoutes(mux, ownerService)
	mux.HandleFunc("GET /server/preferences/sync", preferenceSyncPage)
	mux.HandleFunc("POST /server/preferences/sync", preferenceSyncSubmit)
	mux.HandleFunc("GET /server/preferences/sync/import", preferenceSyncImport)
	mux.HandleFunc("GET /server/privacy", func(w http.ResponseWriter, r *http.Request) {
		privacyPage(w, r, contactService != nil && contactService.Enabled())
	})
	mux.HandleFunc("GET /server/terms", termsPage)
	mux.HandleFunc("GET /api/"+apiVersion+"/server/help", func(w http.ResponseWriter, r *http.Request) {
		lang := languageFor(r)
		pages := make([]map[string]string, 0, len(helpPages))
		for _, page := range helpPages {
			title := i18n.Translate(lang, page.TitleKey)
			pages = append(pages, map[string]string{"title": title, "path": page.Path})
		}
		content := localizedHelpContent(lang, config.Get().Server.Pages.Help.Content)
		writeSuccess(w, map[string]interface{}{"title": publicPageTitle(lang, "/server/help"), "content": content, "format": "markdown", "pages": pages, "runtime": helpRuntimeData(torManager, i2pManager)})
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/about", func(w http.ResponseWriter, r *http.Request) {
		lang := languageFor(r)
		content, format, ok := operatorPageSource(r, "about")
		if !ok {
			content, format = builtInAboutMarkdown(lang), "markdown"
		}
		writeSuccess(w, map[string]any{
			"title": publicPageTitle(lang, "/server/about"), "content": content, "format": format,
			"additional_content": operatorHTML(r, "about"),
			"original_content":   i18n.Translate(lang, "about.original_text"),
			"version":            version,
			"build_date":         buildDate,
			"attribution":        []map[string]string{{"name": "IP Geolocation by DB-IP", "url": "https://db-ip.com/"}},
		})
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/terms", func(w http.ResponseWriter, r *http.Request) {
		content, format, ok := operatorPageSource(r, "terms")
		if !ok {
			content, format = builtInTermsMarkdown(languageFor(r)), "markdown"
		}
		writeSuccess(w, map[string]string{"title": publicPageTitle(languageFor(r), "/server/terms"), "content": content, "format": format})
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/privacy", func(w http.ResponseWriter, r *http.Request) {
		privacyAPIHandler(w, r, contactService != nil && contactService.Enabled())
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/preferences", func(w http.ResponseWriter, r *http.Request) {
		writeSuccess(w, preferenceSnapshot(r))
	})
	mux.HandleFunc("POST /api/"+apiVersion+"/server/preferences", apiPreferenceApply)
	mux.HandleFunc("GET /api/"+apiVersion+"/server/preferences/sync", func(w http.ResponseWriter, r *http.Request) {
		writeSuccess(w, preferenceSyncData(r))
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/preferences/sync/import", preferenceSyncImport)
	mux.HandleFunc("GET /api/"+apiVersion+"/server/help/mcp", func(w http.ResponseWriter, r *http.Request) {
		writeSuccess(w, mcpHelpData(r))
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/dpo", func(w http.ResponseWriter, r *http.Request) {
		name, email := dpoContact()
		writeSuccess(w, map[string]interface{}{"name": name, "email": email, "privacy_url": requestOrigin(r) + "/server/privacy"})
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/security", func(w http.ResponseWriter, r *http.Request) {
		writeSuccess(w, securityOverviewData(r, contactService, pgpManager))
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/security/policy", func(w http.ResponseWriter, r *http.Request) {
		writeSuccess(w, map[string]string{"policy": securityPolicyMarkdown(languageFor(r))})
	})
	mux.HandleFunc("GET /api/"+apiVersion+"/server/security/thanks", func(w http.ResponseWriter, r *http.Request) {
		entries := []contact.ThanksEntry{}
		if contactService != nil {
			var err error
			entries, err = contactService.ListThanks(r.Context())
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to load acknowledgments", nil)
				return
			}
		}
		writeSuccess(w, map[string]interface{}{"entries": entries})
	})
	mux.HandleFunc("GET /robots.txt", robotsHandler)
	mux.HandleFunc("GET /sitemap.xml", sitemapHandler(store))
	mux.HandleFunc("GET /feed.xml", feedHandler(store, buildDate, false))
	mux.HandleFunc("GET /rss.xml", feedHandler(store, buildDate, true))
	mux.HandleFunc("GET /.well-known/llms.txt", llmsHandler(store, apiVersion, mux))
	mux.HandleFunc("GET /llms.txt", llmsHandler(store, apiVersion, mux))
	var vulnerabilityDB *vulndb.Manager
	if len(extras) > 0 {
		vulnerabilityDB = extras[0].VulnerabilityDB
	}
	healthRegistry := buildApplicationHealthRegistry(store, geoManager, config.Get().Server.GeoIP.Enabled, extrasBlocklists(extras), config.Get().Server.Security.Blocklists, vulnerabilityDB)
	activeHealthRegistry.Store(healthRegistry)
	healthRegistry.Snapshot(time.Now())
	health := func(w http.ResponseWriter, r *http.Request) {
		status := healthStatus(store, version, buildCommit, buildDate, databaseStore, schedulerRunner, i2pManager, torManager, healthRegistry, languageFor(r))
		accept := r.Header.Get("Accept")
		switch {
		case strings.Contains(accept, "text/html"):
			status.Theme = themeFor(r)
			status.CSRF = ensureCSRFCookie(w, r)
			status.Lang, status.Dir = languageFor(r), i18n.Direction(languageFor(r))
			status.LanguageName = languageName(status.Lang)
			data := pageData(r, map[string]interface{}{
				"title": status.Project.Name + " - Health Status", "exactTitle": true,
				"Lang": status.Lang, "Dir": status.Dir, "Theme": status.Theme,
				"CSRF": status.CSRF, "Status": status.Status, "Version": status.Version,
				"Project": status.Project, "Build": status.Build, "BuildDateHuman": formatBuildDate(r, status.Build.Date, status.Lang),
				"DegradedReasons": status.DegradedReasons,
				"GoVersion":       status.GoVersion, "Uptime": commonformat.Duration(time.Since(processStarted), status.Lang), "Mode": status.Mode,
				"Timestamp": status.Timestamp.Format(time.RFC3339), "Features": status.Features, "Checks": status.Checks, "Stats": status.Stats,
				"Maintenance":    status.Maintenance,
				"Collections":    status.Collections,
				"TimestampHuman": formatHealthTimestamp(r, status.Timestamp, status.Lang), "CheckRows": healthCheckRows(status.Checks, status.Lang),
				"LanguageName": status.LanguageName,
			})
			writeHTMLStatus(w, r, healthTemplate, data, healthHTTPStatus(status))
		case strings.Contains(accept, "text/plain"):
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(healthHTTPStatus(status))
			writeFrontendHealthText(w, r, status, languageFor(r))
		default:
			writeJSON(w, healthHTTPStatus(status), status)
		}
	}
	mux.HandleFunc("GET /server/healthz", health)
	rootHealthRoute := routeWithHandler(http.MethodGet, "/healthz", http.HandlerFunc(health))
	rootHealthRoute.Mounted = config.Get().Server.Healthz.Root.Enabled
	mux.Add(rootHealthRoute)
	healthJSON := func(w http.ResponseWriter, r *http.Request) {
		status := healthStatus(store, version, buildCommit, buildDate, databaseStore, schedulerRunner, i2pManager, torManager, healthRegistry, languageFor(r))
		if strings.Contains(r.Header.Get("Accept"), "text/plain") && !strings.Contains(r.Header.Get("Accept"), "application/json") {
			w.WriteHeader(healthHTTPStatus(status))
			writeHealthText(w, status)
			return
		}
		writeJSON(w, healthHTTPStatus(status), status)
	}
	mux.HandleFunc("GET /api/healthz", healthJSON)
	mux.HandleFunc("GET /api/"+apiVersion+"/server/healthz", healthJSON)
	cspReportRoute := routeWithHandler(http.MethodPost, "/api/"+apiVersion+"/server/reports/{name}", http.HandlerFunc(cspReportHandler(limiter)))
	mux.Add(cspReportRoute)
	mux.HandleFunc("GET /api/"+apiVersion+"/server/healthz.txt", func(w http.ResponseWriter, r *http.Request) {
		status := healthStatus(store, version, buildCommit, buildDate, databaseStore, schedulerRunner, i2pManager, torManager, healthRegistry, languageFor(r))
		w.WriteHeader(healthHTTPStatus(status))
		writeHealthText(w, status)
	})
	apiRoot := func(w http.ResponseWriter, r *http.Request) {
		writeSuccess(w, map[string]interface{}{"name": i18n.Translate(languageFor(r), "project.api_name"), "version": version, "categories": store.Categories()})
	}
	mux.HandleFunc("GET /api/autodiscover", autodiscoverHandler(version, originRegistry, torManager, i2pManager))
	mux.HandleFunc("GET /cli/binaries/{filename}", cliBinaryDownloadHandler(ownerService, operatorToken))
	mux.HandleFunc("GET /api/"+apiVersion+"/server/auth/check", authCheckHandler(ownerService, operatorToken))
	mux.HandleFunc("GET /api/"+apiVersion, apiRoot)
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/homepage", http.HandlerFunc(homepageAPIHandler)))
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/categories", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeSuccess(w, store.Categories())
	})))
	listQuotes := func(forcedCategory string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			category := forcedCategory
			if category == "" {
				category = r.URL.Query().Get("category")
			}
			author := strings.TrimSpace(r.URL.Query().Get("author"))
			page, limit, ok := parsePagination(w, r)
			if !ok {
				return
			}
			quotes, total, err := store.List(category, author, page, limit)
			if err != nil {
				writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid quote request", map[string]interface{}{"field": "category"})
				return
			}
			pages := (total + limit - 1) / limit
			writeList(w, quotes, pagination{Page: page, Limit: limit, Total: total, Pages: pages})
		}
	}
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/quotes", negotiateText(listQuotes(""))))
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/categories/{category}/quotes", negotiateText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := store.Categories()[r.PathValue("category")]; !ok {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "Category not found", nil)
			return
		}
		listQuotes(r.PathValue("category")).ServeHTTP(w, r)
	}))))
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/quotes/random", negotiateText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		quote, err := store.Random(r.URL.Query().Get("category"))
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid quote request", map[string]interface{}{"field": "category"})
			return
		}
		writeSuccess(w, quote)
	}))))
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/quotes/{id}", negotiateText(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id < 1 {
			writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Quote ID must be a positive integer", map[string]interface{}{"field": "id"})
			return
		}
		quote, err := store.Get("", id)
		if err != nil {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "Quote not found", nil)
			return
		}
		writeSuccess(w, quote)
	}))))
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/quotes.txt", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listQuotes("").ServeHTTP(w, r)
	})))
	mux.Add(routeWithHandler(http.MethodGet, "/api/"+apiVersion+"/quotes/random.txt", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		quote, err := store.Random(r.URL.Query().Get("category"))
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid quote request", map[string]interface{}{"field": "category"})
			return
		}
		writeSuccess(w, quote)
	})))
	mux.HandleFunc("GET /api/"+apiVersion+"/server/swagger", servedOpenAPISpec(mux))
	mux.HandleFunc("GET /api/swagger", servedOpenAPISpec(mux))
	graphqlHandler := newGraphQLHandler(store)
	mux.HandleFunc("GET /api/"+apiVersion+"/server/graphql", graphqlHandler)
	mux.HandleFunc("GET /server/docs/swagger", swaggerUI)
	mux.HandleFunc("POST /api/"+apiVersion+"/server/graphql", graphqlHandler)
	mux.HandleFunc("GET /api/graphql", graphqlHandler)
	mux.HandleFunc("POST /api/graphql", graphqlHandler)
	mux.HandleFunc("GET /server/docs/graphql", graphQLUI)
	var dispatchHandler http.Handler
	mcpHandler := newMCPHandler(func() http.Handler { return dispatchHandler }, ownerService, operatorToken)
	mux.HandleFunc("POST /api/"+apiVersion+"/server/mcp", mcpHandler)
	mux.HandleFunc("POST /api/mcp", mcpHandler)
	mux.HandleFunc("POST /mcp", mcpHandler)
	mux.Handle("GET /manifest.json", manifest(buildStamp))
	mux.Handle("GET /manifest.webmanifest", manifest(buildStamp))
	mux.Handle("GET /sw.js", serviceWorker(buildStamp))
	for _, locale := range i18n.Languages() {
		mux.HandleFunc("GET /locales/"+locale.Code+".json", localeFile)
	}
	mux.Handle("GET /static/{asset...}", staticAsset(buildStamp))
	mux.HandleFunc("GET /static/css/runtime.css", func(w http.ResponseWriter, r *http.Request) {
		writeGeneratedCSS(w, r, runtimeCSS())
	})
	mux.HandleFunc("GET /static/css/swagger-theme.css", func(w http.ResponseWriter, r *http.Request) {
		writeGeneratedCSS(w, r, swaggertheme.CSS())
	})
	mux.HandleFunc("GET /static/css/graphql-theme.css", func(w http.ResponseWriter, r *http.Request) {
		writeGeneratedCSS(w, r, graphqltheme.CSS())
	})
	mux.HandleFunc("GET /.well-known/security.txt", securityTxtPage(contactService, pgpManager))
	mux.HandleFunc("GET /.well-known/pgp-key.asc", pgpPublicKeyHandler(pgpManager))
	debugRouteDependencies := debugDependencies{database: databaseStore, scheduler: schedulerRunner}
	if len(extras) > 0 {
		debugRouteDependencies.cache = extras[0].Cache
	}
	registerDebugRoutes(mux, operatorToken, debugRouteDependencies)
	mux.HandleFunc("GET /server/security/policy", securityPolicyPage)
	mux.HandleFunc("GET /server/security/thanks", securityThanksPage(contactService))
	mux.HandleFunc("GET /{path...}", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/sitemap-") && strings.HasSuffix(r.URL.Path, ".xml") {
			r.SetPathValue("part", strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sitemap-"), ".xml"))
			sitemapHandler(store)(w, r)
			return
		}
		notFoundPage(w, r)
	})

	handler := contentNegotiation(mux, mux)
	if metricsRegistry != nil {
		handler = metricsRegistry.Middleware(handler)
	}
	handler = methodGuard(handler)
	handler = cors(handler, mux, originRegistry)
	handler = geoIPFilter(handler, geoManager, geoPolicy)
	handler = limitRequests(handler, limiter)
	handler = requestLimit(handler)
	handler = normalizeURL(handler)
	handler = languagePreference(handler)
	handler = ownerCookieRefresh(handler, ownerService)
	handler = withBuildStamp(handler, buildStamp)
	handler = injectSSRAssets(handler, buildStamp)
	handler = rememberDiscoveryOrigins(handler, originRegistry)
	if logger != nil {
		handler = allowlistedRequests(accessLogMiddleware(handler, logger, geoManager))
		handler = resolveClientIP(handler, trustedProxies)
	} else {
		handler = allowlistedRequests(handler)
		handler = resolveClientIP(handler, trustedProxies)
	}
	handler = noJSBrowser(handler)
	handler = withTorHostname(handler, torManager)
	handler = withOperatorRuntimeInfo(handler, version, buildDate, torManager, i2pManager)
	handler = torControlGate(handler)
	handler = schemaMaintenanceMiddleware(handler, databaseStore)
	dispatchHandler = mux
	initializeHealthCounters(databaseStore)
	var csrfSigningSecret []byte
	if databaseStore != nil {
		var err error
		csrfSigningSecret, err = databaseStore.Secret(context.Background(), "csrf_token_secret")
		if err != nil {
			log.Printf("CSRF token signing secret unavailable: %v", err)
		}
	}
	wrapped := RecoverMiddleware(withCSRFCookieSecret(healthRequestMiddleware(handler, databaseStore), csrfSigningSecret, databaseStore))
	return &rateLimiterLifecycleHandler{Handler: wrapped, limiter: limiter}, mux
}

func extrasBlocklists(extras []HandlerDependencies) *blocklists.Manager {
	if len(extras) == 0 {
		return nil
	}
	return extras[0].Blocklists
}

func metricsServiceHandler(registry *metrics.Registry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if registry == nil {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.unavailable"), http.StatusNotFound)
			return
		}
		service := r.PathValue("service")
		if service == "" {
			service = "prometheus"
		}
		switch service {
		case "prometheus", "grafana", "loki":
			registry.Handler(service).ServeHTTP(w, r)
		default:
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.not_found"), http.StatusNotFound)
		}
	})
}

func withOperatorRuntimeInfo(next http.Handler, version, buildDate string, torManager *overlay.TorManager, i2pManager *overlay.I2PManager) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := operatorRuntimeVariables{ProjectVersion: version, BuildDatetime: buildDate}
		if torManager != nil {
			values.OnionAddress = torManager.OnionAddress()
		}
		if i2pManager != nil {
			values.I2PAddress = i2pManager.EepsiteAddress()
		}
		next.ServeHTTP(w, withOperatorRuntimeVariables(r, values))
	})
}

func firstRecipient(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func withBuildStamp(next http.Handler, version string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isHTMLPath := r.URL.Path == "/" || r.URL.Path == "/random" || strings.HasPrefix(r.URL.Path, "/quotes/") || (strings.HasPrefix(r.URL.Path, "/server/") && strings.Contains(r.Header.Get("Accept"), "text/html"))
		if isHTMLPath && r.Method == http.MethodGet {
			const cookieName = "quotes_build"
			if cookie, err := r.Cookie(cookieName); err == nil && cookie.Value != version {
				w.Header().Set("Clear-Site-Data", `"cache", "storage"`)
			}
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: version, Path: "/", MaxAge: 31536000, Expires: time.Now().Add(365 * 24 * time.Hour), Secure: requestScheme(r) == "https", SameSite: http.SameSiteLaxMode})
		}
		if r.URL.Path != "/sw.js" && r.URL.Path != "/manifest.json" && r.URL.Path != "/manifest.webmanifest" && !strings.HasPrefix(r.URL.Path, "/static/") {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("ETag", `"quotes-html-`+version+`"`)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), buildStampKey{}, version)))
	})
}

func currentBuildStamp(r *http.Request) string {
	stamp, _ := r.Context().Value(buildStampKey{}).(string)
	if stamp == "" {
		return "dev-unknown"
	}
	return stamp
}

func staticAsset(version string) http.Handler {
	files := embeddedStaticFiles()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("asset")
		if !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}
		content, err := fs.ReadFile(files, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		hash := sha256.Sum256(content)
		etag := `"` + hex.EncodeToString(hash[:]) + `"`
		w.Header().Set("ETag", etag)
		if r.URL.Query().Get("v") == version {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if contentType := mime.TypeByExtension(filepath.Ext(name)); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = w.Write(content)
	})
}

func writeGeneratedCSS(w http.ResponseWriter, r *http.Request, css string) {
	content := []byte(css)
	hash := sha256.Sum256(content)
	etag := `"` + hex.EncodeToString(hash[:]) + `"`
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(content)
}

func runtimeCSS() string {
	notifications := config.Get().Server.Notifications.WebUI
	duration := max(0, notifications.Duration)
	warningDuration := max(0, notifications.WarningDuration)
	position := strings.ToLower(strings.TrimSpace(notifications.Position))
	if position != "top-right" && position != "top-left" && position != "bottom-right" && position != "bottom-left" {
		position = "top-right"
	}
	blockStart, blockEnd := "calc(var(--space-4) + env(safe-area-inset-top))", "auto"
	if strings.HasPrefix(position, "bottom-") {
		blockStart, blockEnd = "auto", "calc(var(--space-4) + env(safe-area-inset-bottom))"
	}
	inlineStart, inlineEnd := "auto", "calc(var(--space-4) + env(safe-area-inset-right))"
	if strings.HasSuffix(position, "-left") {
		inlineStart, inlineEnd = "calc(var(--space-4) + env(safe-area-inset-left))", "auto"
	}
	return fmt.Sprintf("@layer tokens {\n%s\n:root { --toast-duration: %ds; --toast-duration-warning: %ds; --toast-block-start: %s; --toast-block-end: %s; --toast-inline-start: %s; --toast-inline-end: %s; }\n}\n", theme.CSSVariables(), duration, warningDuration, blockStart, blockEnd, inlineStart, inlineEnd)
}

func languagePreference(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !strings.HasPrefix(r.URL.Path, "/api/") && preferencesConsentAllowed(r) {
			if requested := i18n.Normalize(r.URL.Query().Get("lang")); requested != "" && config.LanguageEnabled(requested) {
				http.SetCookie(w, &http.Cookie{Name: "lang", Value: requested, Path: "/", MaxAge: 31536000, Expires: time.Now().Add(365 * 24 * time.Hour), Secure: requestScheme(r) == "https", HttpOnly: false, SameSite: http.SameSiteLaxMode})
			}
		}
		next.ServeHTTP(w, r)
	})
}

func privacyOptOut(r *http.Request) bool {
	return gpcOptOut(r) || dntOptOut(r)
}

func gpcOptOut(r *http.Request) bool {
	return config.Get().Web.Headers.HonorSecGPC && strings.TrimSpace(r.Header.Get("Sec-GPC")) == "1"
}

func dntOptOut(r *http.Request) bool {
	return config.Get().Web.Headers.HonorDNT && strings.TrimSpace(r.Header.Get("DNT")) == "1"
}

func localeFile(w http.ResponseWriter, r *http.Request) {
	lang := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/locales/"), ".json")
	content, ok := i18n.LocaleJSON(lang)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(content)
}

func normalizeURL(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/") && !strings.Contains(r.URL.Path[strings.LastIndex(r.URL.Path, "/"):], ".") {
			canonical := *r.URL
			canonical.Path = strings.TrimSuffix(canonical.Path, "/")
			http.Redirect(w, r, canonical.String(), http.StatusMovedPermanently)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func requestLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.Path)+len(r.URL.RawQuery) > 4096 {
			writeRequestError(w, r, http.StatusRequestURITooLong, "REQUEST_URI_TOO_LONG", "Request path and query exceed the 4 KiB limit", nil)
			return
		}
		if r.ContentLength > maxRequestBytes {
			writeRequestError(w, r, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", "Request body exceeds the 1 MiB limit", nil)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		next.ServeHTTP(w, r)
	})
}

func limitRequests(next http.Handler, limiter *rateLimiter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if allowed, _ := r.Context().Value(securityAllowlistContextKey{}).(bool); allowed {
			next.ServeHTTP(w, r)
			return
		}
		limits := limiter.currentLimits()
		retention := rateLimitRetentionWindow(limits)
		identity, ownerIdentity, validBearer := limiter.keyForRequest(r)
		if err := limiter.checkIPSecurity(r.Context(), r, limits, retention); err != nil {
			if errors.Is(err, errIPAllowlisted) {
				next.ServeHTTP(w, r)
				return
			}
			if errors.Is(err, errBlocklistDenied) && config.Get().Server.Security.Blocklists.Action == "drop" {
				dropBlockedConnection(w)
				return
			}
			if errors.Is(err, errSecurityDenied) {
				writeError(w, r, http.StatusForbidden, "IP_BLOCKED", "Request is blocked by server security policy", nil)
			} else if errors.Is(err, errTokenAbuseLimited) {
				w.Header().Set("Retry-After", "60")
				writeRequestError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "This credential exceeded the abuse protection threshold", nil)
			} else {
				writeRequestError(w, r, http.StatusServiceUnavailable, "SECURITY_CHECK_UNAVAILABLE", "Request protection is temporarily unavailable", nil)
			}
			return
		}
		if limiter.database != nil || limiter.cache != nil {
			lockedOut, lockoutErr := limiter.rateLimitExceeded(r.Context(), limiter.rateLimitKey("ip:"+clientIP(r), "auth_failures"), limits.AuthFailures.Requests, time.Duration(limits.AuthFailures.Window)*time.Second, time.Now())
			if lockoutErr != nil {
				writeRequestError(w, r, http.StatusServiceUnavailable, "RATE_LIMIT_UNAVAILABLE", "Request protection is temporarily unavailable", nil)
				return
			}
			if lockedOut {
				w.Header().Set("Retry-After", strconv.Itoa(limits.AuthFailures.Window))
				limiter.recordRateLimit(r, "auth_failures", limits.AuthFailures.Requests)
				writeRequestError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "Too many requests", nil)
				return
			}
		}
		buckets := []struct {
			name   string
			key    string
			config config.RateLimitBucketConfig
		}{
			{name: "global_burst", key: identity, config: config.RateLimitBucketConfig{Requests: limits.GlobalBurst, Window: 60}},
			{name: requestRateClass(r), key: identity, config: limiter.requestBucket(r, limits)},
		}
		if isStrictRateLimitRequest(r) {
			strictKey := identity
			if ownerIdentity != "" {
				strictKey = ownerIdentity
			}
			buckets = append(buckets, struct {
				name   string
				key    string
				config config.RateLimitBucketConfig
			}{name: "strict", key: strictKey, config: limits.Strict})
		}
		if isAuthFailureRateLimitRequest(r) && !validBearer {
			buckets = append(buckets, struct {
				name   string
				key    string
				config config.RateLimitBucketConfig
			}{name: "auth_failures", key: "ip:" + clientIP(r), config: limits.AuthFailures})
		}
		for _, bucket := range buckets {
			allowed, retryAfter, err := limiter.allowRequest(r.Context(), limiter.rateLimitKey(bucket.key, bucket.name), bucket.config, retention, time.Now())
			if err != nil {
				writeRequestError(w, r, http.StatusServiceUnavailable, "RATE_LIMIT_UNAVAILABLE", "Request protection is temporarily unavailable", nil)
				return
			}
			if !allowed {
				seconds := int(retryAfter.Seconds()) + 1
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
				limiter.recordRateLimit(r, bucket.name, bucket.config.Requests)
				writeRequestError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "Too many requests", nil)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

var errSecurityDenied = errors.New("request denied by IP security policy")
var errIPAllowlisted = errors.New("request source is allowlisted")
var errBlocklistDenied = errors.New("request denied by blocklist")
var errTokenAbuseLimited = errors.New("token request flood limit exceeded")

type securityAllowlistContextKey struct{}

func allowlistedRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if address, err := netip.ParseAddr(clientIP(r)); err == nil {
			for _, entry := range config.Get().Server.Security.Allowlist {
				if prefix, parseErr := netip.ParsePrefix(entry.CIDR); parseErr == nil && prefix.Contains(address.Unmap()) {
					ctx := context.WithValue(r.Context(), securityAllowlistContextKey{}, true)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (l *rateLimiter) checkIPSecurity(ctx context.Context, r *http.Request, limits config.RateLimitConfig, retention time.Duration) error {
	if err := l.checkTokenAbuse(ctx, r, limits, config.Get().Server.Security.AbuseDetection); err != nil {
		return err
	}
	address, err := netip.ParseAddr(clientIP(r))
	if err != nil || !address.IsValid() {
		return nil
	}
	address = address.Unmap()
	security := config.Get().Server.Security
	for _, entry := range security.Allowlist {
		if prefix, parseErr := netip.ParsePrefix(entry.CIDR); parseErr == nil && prefix.Contains(address) {
			return errIPAllowlisted
		}
	}
	for _, entry := range security.BlockedIPs {
		if prefix, parseErr := netip.ParsePrefix(entry.CIDR); parseErr == nil && prefix.Contains(address) {
			return errSecurityDenied
		}
	}
	if l.database != nil {
		blocked, err := l.database.IsIPBlocked(ctx, address, time.Now().UTC())
		if err != nil {
			return err
		}
		if blocked {
			return errSecurityDenied
		}
	}
	if security.Blocklists.Enabled && l.blocklists != nil {
		origin := r.Header.Get("Origin")
		if origin == "" {
			origin = r.Header.Get("Referer")
		}
		emails, urls := submittedBlocklistTargets(r)
		targets := blocklists.Targets{ClientIP: address, Origin: origin, Referer: r.Header.Get("Referer"), Emails: emails, URLs: urls}
		if source, matched := l.blocklists.MatchTargets(targets); matched {
			if security.Blocklists.LogBlocked && l.logger != nil {
				_ = l.logger.Log(logging.KindSecurity, logging.Event{Level: "warn", Message: "security.blocklist_denied", Fields: map[string]any{"event": "security.blocklist_denied", "source": source, "ip": address.String()}})
			}
			return errBlocklistDenied
		}
	}
	if !security.AbuseDetection.AutoBlockIP || l.database == nil {
		return nil
	}
	flood := security.AbuseDetection.RequestFlood
	window, err := time.ParseDuration(flood.Window)
	if err != nil || window <= 0 {
		window = time.Minute
	}
	multiplier := flood.Multiplier
	if multiplier < 1 || multiplier > 1000 {
		multiplier = 10
	}
	class := requestRateClass(r)
	classLimit := l.requestBucket(r, limits)
	classThreshold := classLimit.Requests * multiplier
	globalThreshold := limits.GlobalBurst * multiplier
	windowSeconds := int(window.Seconds())
	if windowSeconds < 1 {
		windowSeconds = 1
	}
	now := time.Now().UTC()
	allowed, _, err := l.allowRequest(ctx, l.rateLimitKey("ip:"+address.String(), "abuse_flood:"+class), config.RateLimitBucketConfig{Requests: classThreshold, Window: windowSeconds}, retention, now)
	if err != nil {
		return err
	}
	globalAllowed, _, err := l.allowRequest(ctx, l.rateLimitKey("ip:"+address.String(), "abuse_flood:global"), config.RateLimitBucketConfig{Requests: globalThreshold, Window: windowSeconds}, retention, now)
	if err != nil {
		return err
	}
	if allowed && globalAllowed {
		return nil
	}
	duration, err := time.ParseDuration(flood.BlockDuration)
	if err != nil || duration <= 0 {
		duration = time.Hour
	}
	if err := l.database.PutTemporaryIPBlock(ctx, address, "request_flood", duration, time.Now().UTC()); err != nil {
		return err
	}
	if l.logger != nil {
		_ = l.logger.Audit(logging.AuditRecord{Event: "abuse.request_flood", Category: "security", Severity: "warn", Actor: logging.Actor{Type: "ip", IP: address.String()}, Details: map[string]any{"endpoint": r.URL.Path, "class": class, "limit": classLimit.Requests, "multiplier": multiplier, "block_duration": duration.String()}, Result: "failure"})
	}
	if security.AbuseDetection.AutoAlert && l.notifier != nil && l.notifier.Status().Enabled {
		recipient := strings.TrimSpace(config.Get().Server.Contact.Admin.Email)
		if recipient != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = l.notifier.SendTemplate(ctx, "security_alert", recipient, map[string]string{"event": "abuse.request_flood", "ip": address.String(), "details": "Endpoint class " + class + " exceeded the request flood threshold; block duration " + duration.String()})
		}
	}
	return errSecurityDenied
}

func (l *rateLimiter) checkTokenAbuse(ctx context.Context, r *http.Request, limits config.RateLimitConfig, abuse config.AbuseDetectionConfig) error {
	identity, _, validBearer := l.keyForRequest(r)
	if !validBearer {
		return nil
	}
	class := requestRateClass(r)
	classLimit := l.requestBucket(r, limits)
	multiplier := abuse.RequestFlood.Multiplier
	if multiplier < 1 || multiplier > 1000 {
		multiplier = 10
	}
	threshold := classLimit.Requests * multiplier
	allowed, _, err := l.allowRequest(ctx, l.rateLimitKey("token:"+identity, "token_abuse:"+class), config.RateLimitBucketConfig{Requests: threshold, Window: 60}, time.Minute, time.Now().UTC())
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}
	if l.logger != nil {
		_ = l.logger.Audit(logging.AuditRecord{Event: "abuse.token_flood", Category: "security", Severity: "warn", Actor: logging.Actor{Type: "token"}, Details: map[string]any{"class": class, "threshold": threshold}, Result: "failure"})
	}
	if abuse.AutoAlert && l.notifier != nil && l.notifier.Status().Enabled {
		recipient := strings.TrimSpace(config.Get().Server.Contact.Admin.Email)
		if recipient != "" {
			notifyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = l.notifier.SendTemplate(notifyCtx, "security_alert", recipient, map[string]string{"event": "abuse.token_flood", "ip": "", "details": "A valid API credential exceeded the token-scoped request threshold for endpoint class " + class})
		}
	}
	return errTokenAbuseLimited
}

func submittedBlocklistTargets(r *http.Request) ([]string, []string) {
	if r == nil || r.Body == nil || r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch {
		return nil, nil
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "application/json" && contentType != "application/x-www-form-urlencoded" {
		return nil, nil
	}
	payload, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
	if err != nil {
		return nil, nil
	}
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(payload), r.Body))
	if len(payload) > maxRequestBytes {
		return nil, nil
	}
	emails, urls := []string{}, []string{}
	add := func(key, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		switch strings.ToLower(key) {
		case "email":
			emails = append(emails, value)
		case "url", "reportedurl", "reported_url", "website", "endpoint":
			urls = append(urls, value)
		}
	}
	if contentType == "application/x-www-form-urlencoded" {
		values, parseErr := url.ParseQuery(string(payload))
		if parseErr == nil {
			for key, entries := range values {
				for _, value := range entries {
					add(key, value)
				}
			}
		}
		return emails, urls
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return nil, nil
	}
	for key, raw := range fields {
		var value string
		if json.Unmarshal(raw, &value) == nil {
			add(key, value)
		}
	}
	return emails, urls
}

func dropBlockedConnection(w http.ResponseWriter) {
	if hijacker, ok := w.(http.Hijacker); ok {
		connection, _, err := hijacker.Hijack()
		if err == nil {
			_ = connection.Close()
			return
		}
	}
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusForbidden)
}

func (l *rateLimiter) recordRateLimit(r *http.Request, bucket string, limit int) {
	if l.metrics != nil {
		l.metrics.RecordRateLimit(bucket, "blocked")
	}
	if l.logger != nil {
		_ = l.logger.Log(logging.KindSecurity, logging.Event{Level: "warn", Message: "security.rate_limit_exceeded", Fields: map[string]any{
			"event": "security.rate_limit_exceeded", "ip": clientIP(r), "endpoint": r.URL.Path, "limit": limit,
		}})
	}
}

func (l *rateLimiter) rateLimitKey(identity, endpointClass string) string {
	secret := l.currentIdentitySecret()
	defer clear(secret)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(identity))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(endpointClass))
	return "hmac:" + hex.EncodeToString(mac.Sum(nil))
}

func (l *rateLimiter) currentIdentitySecret() []byte {
	if l != nil && l.database != nil {
		if secret, err := l.database.Secret(context.Background(), "installation_secret"); err == nil && len(secret) == 32 {
			return secret
		}
	}
	if l == nil {
		return nil
	}
	return append([]byte(nil), l.identitySecret...)
}

func migrateLegacyRateLimitKeys(ctx context.Context, store *database.Store, limiter *rateLimiter) error {
	return store.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, store.MapObjectNames(`SELECT key, count, prev_count, window_start, updated_at FROM rate_limits WHERE key NOT LIKE 'hmac:%'`))
		if err != nil {
			return err
		}
		type legacyCounter struct {
			key                             string
			count, previous, start, updated int64
		}
		legacy := make([]legacyCounter, 0)
		for rows.Next() {
			var counter legacyCounter
			if err := rows.Scan(&counter.key, &counter.count, &counter.previous, &counter.start, &counter.updated); err != nil {
				_ = rows.Close()
				return err
			}
			legacy = append(legacy, counter)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, counter := range legacy {
			separator := strings.LastIndexByte(counter.key, ':')
			if separator <= 0 || separator == len(counter.key)-1 {
				continue
			}
			class := counter.key[separator+1:]
			switch class {
			case "global_burst", "read", "write", "health", "strict", "auth_failures":
			default:
				continue
			}
			migratedKey := limiter.rateLimitKey(counter.key[:separator], class)
			if _, err := tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO rate_limits (key, count, prev_count, window_start, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET count = MAX(count, excluded.count), prev_count = MAX(prev_count, excluded.prev_count), window_start = MAX(window_start, excluded.window_start), updated_at = MAX(updated_at, excluded.updated_at)`), migratedKey, counter.count, counter.previous, counter.start, counter.updated); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, store.MapObjectNames(`DELETE FROM rate_limits WHERE key = ?`), counter.key); err != nil {
				return err
			}
		}
		return nil
	})
}

func clearLegacyRateLimitKeys(ctx context.Context, store *database.Store) error {
	return store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, store.MapObjectNames(`DELETE FROM rate_limits WHERE key NOT LIKE 'hmac:%'`))
		return err
	})
}

func (l *rateLimiter) keyForRequest(r *http.Request) (string, string, bool) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) > len("Bearer ") && strings.EqualFold(header[:len("Bearer ")], "Bearer ") {
		token := strings.TrimSpace(header[len("Bearer "):])
		if l.owners != nil {
			if credential, err := l.owners.Validate(r.Context(), token); err == nil {
				return "key:" + credential.ID, "owner:" + credential.OwnerID, true
			}
		}
		if l.operatorToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(l.operatorToken)) == 1 {
			return "operator:configured", "", true
		}
		if identity, ok := metricsRateLimitIdentity(token, r.URL.Path); ok {
			return identity, "", true
		}
		return "ip:" + clientIP(r), "", false
	}
	return "ip:" + clientIP(r), "", false
}

func (l *rateLimiter) requestBucket(r *http.Request, limits config.RateLimitConfig) config.RateLimitBucketConfig {
	switch requestRateClass(r) {
	case "health":
		return limits.Health
	case "read":
		return limits.Read
	default:
		return limits.Write
	}
}

func requestRateClass(r *http.Request) string {
	path := strings.ToLower(r.URL.Path)
	if strings.Contains(path, "healthz") || strings.Contains(path, "/readyz") || strings.Contains(path, "/livez") {
		return "health"
	}
	if strings.HasSuffix(path, "/graphql") || strings.HasSuffix(path, "/mcp") {
		return "read"
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return "read"
	}
	return "write"
}

func isStrictRateLimitRequest(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return false
	}
	path := strings.ToLower(r.URL.Path)
	return strings.Contains(path, "/preferences/token") || strings.Contains(path, "/preferences/tokens")
}

func isAuthFailureRateLimitRequest(r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		return false
	}
	path := strings.ToLower(r.URL.Path)
	if strings.Contains(path, "/metrics") && config.Get().Server.Metrics.Auth.AllowUnauthenticated {
		return false
	}
	return strings.Contains(path, "/preferences/token") || strings.Contains(path, "/preferences/tokens") || strings.HasSuffix(path, "/mcp") || strings.Contains(path, "/server/metrics")
}

func metricsRateLimitIdentity(token, path string) (string, bool) {
	path = strings.ToLower(path)
	index := strings.LastIndex(path, "/metrics")
	if index < 0 {
		return "", false
	}
	service := strings.Trim(strings.TrimPrefix(path[index+len("/metrics"):], "/"), "/")
	if service == "" {
		service = "prometheus"
	} else if segment, _, found := strings.Cut(service, "/"); found {
		service = segment
	}
	if service != "prometheus" && service != "grafana" && service != "loki" {
		return "", false
	}
	expected := config.Get().Server.Metrics.Auth.Tokens[service]
	if expected == "" || len(expected) != len(token) || subtle.ConstantTimeCompare([]byte(expected), []byte(token)) != 1 {
		return "", false
	}
	return "metrics:" + service, true
}

func geoIPFilter(next http.Handler, manager *geoip.Manager, policy geoip.Policy) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if allowed, _ := r.Context().Value(securityAllowlistContextKey{}).(bool); allowed {
			next.ServeHTTP(w, r)
			return
		}
		if manager != nil && policy.Enabled {
			address, err := netip.ParseAddr(clientIP(r))
			if err == nil {
				decision := manager.Evaluate(address, policy, false)
				if decision.Blocked {
					log.Printf("WARN GeoIP country policy denied request from country %s", decision.CountryCode)
					if strings.HasPrefix(r.URL.Path, "/api/") {
						writeError(w, r, http.StatusForbidden, "GEOIP_BLOCKED", "Request is not available from your location", nil)
					} else {
						renderLocalizedErrorPage(w, r, http.StatusForbidden, "errors.api.title.geoip_blocked", "errors.api.geoip_blocked")
					}
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func clientIP(r *http.Request) string {
	if value, ok := r.Context().Value(clientIPContextKey{}).(string); ok && value != "" {
		return value
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		if address, parseErr := normalizeIP(host); parseErr == nil {
			return address.String()
		}
	}
	if address, parseErr := normalizeIP(r.RemoteAddr); parseErr == nil {
		return address.String()
	}
	return ""
}

type clientIPContextKey struct{}
type trustedProxyContextKey struct{}

func resolveClientIP(next http.Handler, proxyConfig config.TrustedProxiesConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := normalizeIP(r.RemoteAddr)
		resolved := ""
		trusted := err == nil && isTrustedProxy(peer, proxyConfig.Additional)
		if err == nil {
			if trusted {
				resolved = forwardedClientIP(r, peer, proxyConfig)
			} else {
				resolved = peer.String()
			}
		}
		ctx := context.WithValue(r.Context(), clientIPContextKey{}, resolved)
		ctx = context.WithValue(ctx, trustedProxyContextKey{}, trusted)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type accessLogResponseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *accessLogResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *accessLogResponseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	written, err := w.ResponseWriter.Write(data)
	w.bytes += int64(written)
	return written, err
}

func (w *accessLogResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func accessLogMiddleware(next http.Handler, logger *logging.Logger, geoManager *geoip.Manager) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), requestLoggerContextKey{}, logger))
		var requestID [16]byte
		requestIDText := ""
		if _, err := rand.Read(requestID[:]); err == nil {
			requestIDText = hex.EncodeToString(requestID[:])
			r.Header.Set("X-Request-ID", requestIDText)
			w.Header().Set("X-Request-ID", requestIDText)
		}
		started := time.Now()
		response := &accessLogResponseWriter{ResponseWriter: w}
		next.ServeHTTP(response, r)
		if response.status == 0 {
			response.status = http.StatusOK
		}
		remoteIP := clientIP(r)
		if strings.HasSuffix(strings.ToLower(r.Host), ".onion") {
			if address, err := netip.ParseAddr(remoteIP); err == nil && address.IsLoopback() {
				remoteIP = "tor"
			}
		}
		event := logging.AccessEvent{
			Time: started.UTC(), RemoteIP: remoteIP, Method: r.Method, Path: r.URL.Path,
			Status: response.status, Bytes: response.bytes, Latency: time.Since(started),
			UserAgent: r.UserAgent(), Referer: r.Referer(), RequestID: requestIDText,
			FQDN: r.Host, Protocol: r.Proto,
		}
		if r.TLS != nil {
			event.TLSVersion = fmt.Sprintf("0x%04x", r.TLS.Version)
		}
		if geoManager != nil {
			if address, err := netip.ParseAddr(remoteIP); err == nil {
				if record, err := geoManager.Lookup(address); err == nil {
					event.Country = record.CountryCode
					if record.AutonomousSystemNumber > 0 {
						event.ASN = strconv.FormatUint(uint64(record.AutonomousSystemNumber), 10)
					}
				}
			}
		}
		if logger.ShouldLogAccess(event) {
			if _, err := logger.Access(event); err != nil {
				log.Printf("ERROR write access log: %v", err)
			}
		}
	})
}

func forwardedClientIP(r *http.Request, peer netip.Addr, config config.TrustedProxiesConfig) string {
	selectHeader := strings.ToLower(strings.TrimSpace(config.ClientIPHeader))
	if selectHeader == "" || selectHeader == "auto" {
		for _, name := range []string{"X-Forwarded-For", "Forwarded", "CF-Connecting-IP", "True-Client-IP", "X-Real-IP", "X-Client-IP"} {
			if values := r.Header.Values(name); len(values) != 0 {
				if result, ok := resolveProxyHeader(values, name, peer, config.Additional); ok {
					return result
				}
			}
		}
		return peer.String()
	}
	canonical := http.CanonicalHeaderKey(selectHeader)
	if values := r.Header.Values(canonical); len(values) != 0 {
		if result, ok := resolveProxyHeader(values, canonical, peer, config.Additional); ok {
			return result
		}
	}
	return peer.String()
}

func resolveProxyHeader(values []string, header string, peer netip.Addr, trusted []string) (string, bool) {
	if strings.EqualFold(header, "X-Forwarded-For") || strings.EqualFold(header, "Forwarded") {
		hops := make([]string, 0, 32)
		for _, value := range values {
			for _, item := range strings.Split(value, ",") {
				if strings.EqualFold(header, "Forwarded") {
					var forwarded string
					for _, parameter := range strings.Split(item, ";") {
						key, value, found := strings.Cut(strings.TrimSpace(parameter), "=")
						if found && strings.EqualFold(key, "for") {
							forwarded = strings.Trim(strings.TrimSpace(value), `"`)
							break
						}
					}
					item = forwarded
				}
				hops = append(hops, strings.TrimSpace(item))
			}
		}
		if len(hops) > 32 {
			hops = hops[len(hops)-32:]
		}
		nearest := peer
		for index := len(hops) - 1; index >= 0; index-- {
			address, err := normalizeIP(hops[index])
			if err != nil {
				break
			}
			nearest = address
			if !isTrustedProxy(address, trusted) {
				return address.String(), true
			}
		}
		return nearest.String(), len(hops) > 0
	}
	for _, value := range values {
		address, err := normalizeIP(value)
		if err == nil {
			return address.String(), true
		}
	}
	return "", false
}

func normalizeIP(value string) (netip.Addr, error) {
	value = strings.TrimSpace(value)
	if addressPort, err := netip.ParseAddrPort(value); err == nil {
		return addressPort.Addr().Unmap().WithZone(""), nil
	}
	value = strings.Trim(value, "[]")
	if address, err := netip.ParseAddr(value); err == nil {
		return address.Unmap().WithZone(""), nil
	}
	return netip.Addr{}, fmt.Errorf("invalid IP address")
}

func isTrustedProxy(address netip.Addr, configured []string) bool {
	for _, entry := range configured {
		entry = strings.TrimSpace(entry)
		if prefix, err := netip.ParsePrefix(entry); err == nil && prefix.Masked().Contains(address) {
			return true
		}
		if single, err := normalizeIP(entry); err == nil && single == address {
			return true
		}
	}
	return false
}

func cors(next http.Handler, mux routeHandler, origins *originRegistry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		headers := config.Get().Web.Headers
		if headers.CrossDomainPolicies == "" {
			headers.CrossDomainPolicies = "none"
		}
		w.Header().Set("X-Permitted-Cross-Domain-Policies", safeHeaderValue(headers.CrossDomainPolicies, "none", "none", "master-only", "by-content-type", "by-ftp-filename", "all"))
		if headers.OriginAgentCluster {
			w.Header().Set("Origin-Agent-Cluster", "?1")
		}
		w.Header().Set("Cross-Origin-Opener-Policy", safeHeaderValue(headers.COOP, "unsafe-none", "unsafe-none", "same-origin", "same-origin-allow-popups"))
		w.Header().Set("Cross-Origin-Embedder-Policy", safeHeaderValue(headers.COEP, "unsafe-none", "unsafe-none", "require-corp", "credentialless"))
		w.Header().Set("Cross-Origin-Resource-Policy", safeHeaderValue(headers.CORP, "cross-origin", "same-origin", "same-site", "cross-origin"))
		if headers.DNSPrefetchControl == "on" || headers.DNSPrefetchControl == "off" {
			w.Header().Set("X-DNS-Prefetch-Control", headers.DNSPrefetchControl)
		}
		setReportingHeaders(w, r, config.Get())
		csp := config.Get().Web.CSP
		if csp.Enabled && (strings.Contains(csp.ScriptSrcOverride, "{request_nonce}") || strings.Contains(csp.StyleSrcOverride, "{request_nonce}")) {
			nonce, err := newCSPNonce()
			if err != nil {
				log.Printf("CSP nonce generation failed: %v", err)
			} else {
				r = r.WithContext(context.WithValue(r.Context(), cspNonceContextKey{}, nonce))
			}
		}
		if csp.Enabled {
			policy := cspPolicy(r, csp)
			policyHeader := "Content-Security-Policy"
			if strings.EqualFold(strings.TrimSpace(csp.Mode), "report-only") || (strings.TrimSpace(csp.Mode) == "" && mode.IsDevelopment()) {
				policyHeader = "Content-Security-Policy-Report-Only"
			}
			w.Header().Set(policyHeader, policy)
		}
		w.Header().Set("Permissions-Policy", projectPermissionsPolicy())
		if requestScheme(r) == "https" && config.Get().Web.HSTS.Enabled && config.Get().Web.HSTS.MaxAgeSeconds > 0 {
			hsts := "max-age=" + strconv.FormatInt(config.Get().Web.HSTS.MaxAgeSeconds, 10)
			if config.Get().Web.HSTS.IncludeSubdomains {
				hsts += "; includeSubDomains"
			}
			if config.Get().Web.HSTS.Preload && config.Get().Web.HSTS.IncludeSubdomains && config.Get().Web.HSTS.MaxAgeSeconds >= 31536000 {
				hsts += "; preload"
			}
			w.Header().Set("Strict-Transport-Security", hsts)
		}
		if handled, status := applyCORS(w, r, mux, origins); handled {
			serverTimingWriterFor(w, headers.ServerTimingInDebugOnly).WriteHeader(status)
			return
		}
		if gpcOptOut(r) {
			auditRequest(r, logging.AuditRecord{Event: "compliance.gpc_honored", Category: "compliance", Severity: "info", Actor: logging.Actor{Type: "anonymous"}, Details: map[string]any{"signal": "sec-gpc", "endpoint": r.URL.Path}, Result: "opt_out_honored"})
		} else if dntOptOut(r) {
			auditRequest(r, logging.AuditRecord{Event: "compliance.dnt_honored", Category: "compliance", Severity: "info", Actor: logging.Actor{Type: "anonymous"}, Details: map[string]any{"signal": "dnt", "endpoint": r.URL.Path}, Result: "opt_out_honored"})
		}
		if headers.SecFetchValidation && isFrontendStateChange(r) && strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") && !hasBearerAuthorization(r) && !csrfExemptPath(r.URL.Path) {
			renderLocalizedErrorPage(serverTimingWriterFor(w, headers.ServerTimingInDebugOnly), r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
			return
		}
		if headers.SecFetchValidation && strings.EqualFold(r.Header.Get("Sec-Fetch-Dest"), "iframe") && strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") && !frameAncestorAllowed(r) {
			renderLocalizedErrorPage(serverTimingWriterFor(w, headers.ServerTimingInDebugOnly), r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
			return
		}
		if headers.SecFetchValidation && strings.EqualFold(r.Header.Get("Sec-Fetch-User"), "?0") && strings.HasPrefix(r.URL.Path, "/server/preferences/tokens") && isFrontendStateChange(r) {
			renderLocalizedErrorPage(serverTimingWriterFor(w, headers.ServerTimingInDebugOnly), r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
			return
		}
		responseWriter := serverTimingWriterFor(w, headers.ServerTimingInDebugOnly)
		if !validateFrontendCSRF(responseWriter, r) {
			return
		}
		next.ServeHTTP(responseWriter, r)
	})
}

type serverTimingResponseWriter struct {
	http.ResponseWriter
	started     time.Time
	wroteHeader bool
}

func serverTimingWriterFor(w http.ResponseWriter, enabled bool) http.ResponseWriter {
	if !enabled || !mode.IsDebugEnabled() {
		return w
	}
	return &serverTimingResponseWriter{ResponseWriter: w, started: time.Now()}
}

func (w *serverTimingResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.Header().Set("Server-Timing", fmt.Sprintf("total;dur=%.1f", float64(time.Since(w.started).Microseconds())/1000))
	w.ResponseWriter.WriteHeader(status)
}

func (w *serverTimingResponseWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *serverTimingResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *serverTimingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func projectPermissionsPolicy() string {
	return "accelerometer=(), autoplay=(self), camera=(), display-capture=(), encrypted-media=(self), fullscreen=(self), geolocation=(), gyroscope=(), hid=(), idle-detection=(), magnetometer=(), microphone=(), midi=(), payment=(self), picture-in-picture=(self), publickey-credentials-get=(self), screen-wake-lock=(), serial=(), storage-access=(self), usb=(), xr-spatial-tracking=()"
}

func safeHeaderValue(value, fallback string, allowed ...string) string {
	for _, candidate := range allowed {
		if strings.EqualFold(value, candidate) {
			return candidate
		}
	}
	return fallback
}

func isFrontendStateChange(r *http.Request) bool {
	if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		return false
	}
	path := r.URL.Path
	return !strings.HasPrefix(path, "/api/") && path != "/mcp" && !strings.HasPrefix(path, "/mcp/") && !strings.HasPrefix(path, "/compat/")
}

func frameAncestorAllowed(r *http.Request) bool {
	referrer, err := url.Parse(r.Referer())
	if err != nil || referrer.Scheme == "" || referrer.Host == "" || referrer.User != nil {
		return false
	}
	ancestor := strings.ToLower(referrer.Scheme + "://" + referrer.Host)
	requestOriginValue := strings.ToLower(requestOrigin(r))
	cfg := config.Get().Web.CSP
	value := "'self' " + strings.Join(learnedCSPOrigins(r), " ")
	if cfg.FrameAncestorsOverride != "" {
		value = cfg.FrameAncestorsOverride
	} else if cfg.FrameAncestorsExtra != "" {
		value += " " + cfg.FrameAncestorsExtra
	}
	for _, source := range strings.Fields(safeCSPSourceList(value)) {
		if source == "*" || source == "'self'" && ancestor == requestOriginValue || source == "https:" && referrer.Scheme == "https" {
			return true
		}
		parsed, err := url.Parse(source)
		if err == nil && parsed.Host != "" && strings.EqualFold(parsed.Scheme+"://"+parsed.Host, ancestor) {
			return true
		}
	}
	return false
}

func csrfExemptPath(path string) bool {
	if path == "/server/preferences/token/create" {
		return true
	}
	for _, exempt := range config.Get().Server.CSRF.ExemptPaths {
		if matched, _ := pathpkg.Match(exempt, path); matched {
			return true
		}
	}
	return false
}

func setClearSiteData(w http.ResponseWriter, r *http.Request, event string) {
	if event == "token_revocation" {
		rotateCSRFCookie(w, r)
	}
	settings := config.Get().Web.Headers.ClearSiteData
	enabled := event == "token_revocation" && settings.OnTokenRevocation || event == "consent_withdrawal" && settings.OnConsentWithdrawal
	if !enabled {
		return
	}
	directives := []string{`"cache"`, `"storage"`}
	if settings.ExecutionContexts {
		directives = append(directives, `"executionContexts"`)
	}
	w.Header().Set("Clear-Site-Data", strings.Join(directives, ", "))
}

func hasBearerAuthorization(r *http.Request) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Authorization"))), "bearer ")
}

func validateFrontendCSRF(w http.ResponseWriter, r *http.Request) bool {
	if !config.Get().Server.CSRF.Enabled || !isFrontendStateChange(r) || hasBearerAuthorization(r) || strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || csrfExemptPath(r.URL.Path) {
		return true
	}
	cookie, err := r.Cookie(csrfCookieName)
	reason := "missing_cookie"
	provided := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if provided == "" && (strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/x-www-form-urlencoded") || strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data")) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if r.ParseForm() == nil {
			provided = strings.TrimSpace(r.FormValue("csrf_token"))
		}
	}
	valid := err == nil && cookie.Value != "" && provided != "" && validCSRFToken(r, cookie.Value, provided)
	if valid {
		return true
	}
	if err == nil && cookie.Value != "" {
		reason = "missing_or_mismatched_token"
	}
	if logger := requestLogger(r); logger != nil {
		_ = logger.Log(logging.KindSecurity, logging.Event{Level: "warn", Message: "security.csrf_failure", Fields: map[string]any{"event": "security.csrf_failure", "ip": clientIP(r), "endpoint": r.URL.Path, "reason": reason}})
	}
	writeError(w, r, http.StatusForbidden, "CSRF_FAILED", "CSRF token validation failed", nil)
	return false
}

func parsePagination(w http.ResponseWriter, r *http.Request) (int, int, bool) {
	page, limit := 1, defaultPageSize
	if value := r.URL.Query().Get("page"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "page must be a positive integer", map[string]interface{}{"field": "page"})
			} else {
				renderLocalizedErrorPage(w, r, http.StatusBadRequest, "errors.page.invalid_page_title", "errors.page.invalid_page")
			}
			return 0, 0, false
		}
		page = parsed
	}
	if value := r.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > maximumPageSize {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "limit must be between 1 and 1000", map[string]interface{}{"field": "limit"})
			} else {
				renderLocalizedErrorPage(w, r, http.StatusBadRequest, "errors.page.invalid_page_size_title", "errors.page.invalid_page_size")
			}
			return 0, 0, false
		}
		limit = parsed
	}
	return page, limit, true
}

func writeSuccess(w http.ResponseWriter, value interface{}) {
	writeJSON(w, http.StatusOK, response{OK: true, Data: value})
}

func writeList(w http.ResponseWriter, value interface{}, page pagination) {
	writeJSON(w, http.StatusOK, struct {
		OK         bool        `json:"ok"`
		Data       interface{} `json:"data"`
		Pagination pagination  `json:"pagination"`
	}{OK: true, Data: value, Pagination: page})
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string, details map[string]interface{}) {
	lang := languageFor(r)
	key := "errors.api." + strings.ToLower(code)
	localized := i18n.Translate(lang, key)
	if localized == key {
		localized = i18n.Translate(lang, "errors.api.internal_error")
	}
	writeJSON(w, status, errorResponse{OK: false, Error: code, Message: localized, Details: details})
}

func writeLocalizedError(w http.ResponseWriter, r *http.Request, status int, code, key string, details map[string]interface{}) {
	writeJSON(w, status, errorResponse{OK: false, Error: code, Message: i18n.Translate(languageFor(r), key), Details: details})
}

func writeRequestError(w http.ResponseWriter, r *http.Request, status int, code, message string, details map[string]interface{}) {
	apiRoute := strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api"
	if !apiRoute && strings.Contains(r.Header.Get("Accept"), "text/html") {
		lang := languageFor(r)
		title := i18n.Translate(lang, "errors.api.title."+strings.ToLower(code))
		if strings.HasPrefix(title, "errors.api.title.") {
			title = i18n.Translate(lang, "errors.api.title.internal_error")
		}
		localized := i18n.Translate(lang, "errors.api."+strings.ToLower(code))
		if strings.HasPrefix(localized, "errors.api.") {
			localized = i18n.Translate(lang, "errors.api.internal_error")
		}
		renderErrorPage(w, r, status, title, localized)
		return
	}
	writeError(w, r, status, code, message, details)
}

func writeJSON(w http.ResponseWriter, status int, value interface{}) {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		fallback, _ := json.Marshal(errorResponse{OK: false, Error: "SERVER_ERROR", Message: i18n.Translate("en", "errors.api.internal_error")})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(append(fallback, '\n'))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

func dpoPage(w http.ResponseWriter, r *http.Request) {
	lang := languageFor(r)
	name, email := dpoContact()
	content := `<section class="section-card" aria-labelledby="dpo-contact"><h2 id="dpo-contact">` + template.HTMLEscapeString(i18n.Translate(lang, "page.title.dpo")) + `</h2>`
	if email != "" {
		if name != "" {
			content += `<p>` + template.HTMLEscapeString(name) + `</p>`
		}
		content += `<p><a href="mailto:` + template.HTMLEscapeString(email) + `">` + template.HTMLEscapeString(email) + `</a></p>`
	} else {
		content += `<p>` + template.HTMLEscapeString(i18n.Translate(lang, "privacy.no_dpo")) + ` <a href="/server/security">` + template.HTMLEscapeString(i18n.Translate(lang, "privacy.security_reporting")) + `</a>.</p>`
	}
	content += `<p><a href="/server/privacy">` + template.HTMLEscapeString(i18n.Translate(lang, "privacy.privacy_policy_link")) + `</a></p></section>`
	renderPageCards(w, r, i18n.Translate(lang, "page.title.dpo"), template.HTML(content), themeFor(r), ensureCSRFCookie(w, r), r.URL.RequestURI())
}

func dpoContact() (string, string) {
	roles := config.Get().Server.Contact
	name, email := strings.TrimSpace(roles.DPO.Name), strings.TrimSpace(roles.DPO.Email)
	if email == "" {
		email = strings.TrimSpace(roles.General.Email)
		if name == "" {
			name = strings.TrimSpace(roles.General.Name)
		}
	}
	return name, email
}

func securityOverviewPage(service *contact.Service, showGeneralReports bool, managers ...*securitypgp.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := languageFor(r)
		expires := securityTxtExpiry()
		reportURL := securityReportURL()
		content := `<section class="section-card" aria-labelledby="security-report"><h2 id="security-report">` + translatedHTML(lang, "security_page.report_title") + `</h2><p>` + translatedHTML(lang, "security_page.report_intro") + `</p><p><a href="` + template.HTMLEscapeString(reportURL) + `">` + translatedHTML(lang, "security_page.report_link") + `</a></p>`
		if service != nil && service.Enabled() {
			content += `<p>` + translatedHTML(lang, "security_page.researcher_form_intro") + ` <a href="/server/contact?security_id=` + url.QueryEscape(service.SecurityID(time.Now())) + `">` + translatedHTML(lang, "security_page.report_form") + `</a>.</p>`
		}
		if showGeneralReports {
			content += `</section><section class="section-card" aria-labelledby="security-other"><h2 id="security-other">` + translatedHTML(lang, "security_page.other_reports_title") + `</h2><p>` + translatedHTML(lang, "security_page.other_reports_intro") + ` <a href="/server/contact">` + translatedHTML(lang, "security_page.contact_form") + `</a>.</p>`
		}
		content += `</section><section class="section-card" aria-labelledby="security-details"><h2 id="security-details">` + translatedHTML(lang, "security_page.disclosure_details_title") + `</h2>`
		if email := strings.TrimSpace(config.Get().Server.Contact.Security.Email); email != "" {
			content += `<p>` + translatedHTML(lang, "security_page.email_label") + ` <a href="mailto:` + template.HTMLEscapeString(email) + `">` + template.HTMLEscapeString(email) + `</a></p>`
		}
		if keyURL, _, ok := publicPGPKey(r, firstPGPManager(managers)); ok {
			content += `<p>` + translatedHTML(lang, "security_page.encryption_label") + ` <a href="` + template.HTMLEscapeString(keyURL) + `">` + translatedHTML(lang, "security_page.download_key") + `</a>.</p>`
		}
		content += `<p>` + translatedHTML(lang, "security_page.expires_label") + ` <time datetime="` + expires + `">` + expires + `</time></p>`
		content += `<p>` + translatedHTML(lang, "security_page.machine_details") + ` <a href="/.well-known/security.txt">security.txt</a>.</p>`
		content += `</section><section class="section-card" aria-labelledby="security-policy"><h2 id="security-policy">` + translatedHTML(lang, "page.title.security_policy") + `</h2><p>` + translatedHTML(lang, "security_page.follow_policy") + ` <a href="/server/security/policy">` + translatedHTML(lang, "security_page.coordinated_policy") + `</a>. ` + translatedHTML(lang, "security_page.researcher_thanks_intro") + ` <a href="/server/security/thanks">` + translatedHTML(lang, "security_page.acknowledgments") + `</a>.</p></section>`
		renderPageCards(w, r, i18n.Translate(lang, "page.title.security"), template.HTML(content), themeFor(r), ensureCSRFCookie(w, r), r.URL.RequestURI())
	}
}

func securityOverviewData(r *http.Request, service *contact.Service, managers ...*securitypgp.Manager) map[string]interface{} {
	origin := requestOrigin(r)
	contacts := []map[string]string{{"type": "repository", "value": securityReportURL()}}
	if service != nil && service.Enabled() {
		contacts = append(contacts, map[string]string{"type": "contact_form", "value": origin + "/server/contact?security_id=" + url.QueryEscape(service.SecurityID(time.Now()))})
	}
	if email := strings.TrimSpace(config.Get().Server.Contact.Security.Email); email != "" {
		contacts = append(contacts, map[string]string{"type": "email", "value": "mailto:" + email})
	}
	data := map[string]interface{}{
		"contacts":   contacts,
		"expires":    securityTxtExpiry(),
		"pgp":        map[string]interface{}{"available": false, "url": nil, "fingerprint": nil},
		"policy_url": origin + "/server/security/policy",
		"thanks_url": origin + "/server/security/thanks",
	}
	if keyURL, metadata, ok := publicPGPKey(r, firstPGPManager(managers)); ok {
		data["pgp"] = map[string]interface{}{"available": true, "url": keyURL, "fingerprint": metadata.Fingerprint}
	}
	if service != nil && service.Enabled() {
		data["report_url"] = origin + "/server/contact"
	}
	return data
}

func securityPolicyPage(w http.ResponseWriter, r *http.Request) {
	lang := languageFor(r)
	content := renderSafePageMarkdown(securityPolicyMarkdown(lang), "security.policy")
	renderPage(w, r, i18n.Translate(lang, "page.title.security_policy"), content, nil, 1, 1, themeFor(r), ensureCSRFCookie(w, r), r.URL.RequestURI())
}

func securityPolicyMarkdown(lang string) string {
	if policy := strings.TrimSpace(config.Get().Web.Security.Policy); policy != "" {
		return policy
	}
	return i18n.TranslateFormat(lang, "security_page.policy_default", map[string]string{"report_url": securityReportURL()})
}

func securityReportURL() string {
	value := strings.TrimSpace(config.Get().Web.Security.ReportURL)
	parsed, err := url.Parse(value)
	if err == nil && strings.EqualFold(parsed.Scheme, "https") && parsed.Host != "" && parsed.User == nil && parsed.Fragment == "" {
		return value
	}
	return "https://github.com/apimgr/quotes/security/advisories/new"
}

func securityTxtExpiry() string {
	if configured := strings.TrimSpace(config.Get().Web.Security.Expires); configured != "" {
		if expiry, err := time.Parse(time.RFC3339, configured); err == nil {
			return expiry.UTC().Format("2006-01-02T15:04:05Z")
		}
		if expiry, err := time.Parse("2006-01-02", configured); err == nil {
			return expiry.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	return time.Now().UTC().AddDate(1, 0, 0).Format("2006-01-02T15:04:05Z")
}

func securityThanksPage(service *contact.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		entries := []contact.ThanksEntry{}
		if service != nil {
			var err error
			entries, err = service.ListThanks(r.Context())
			if err != nil {
				log.Printf("load security acknowledgments: %v", err)
				renderLocalizedErrorPage(w, r, http.StatusInternalServerError, "errors.api.title.server_error", "errors.acknowledgments.unavailable")
				return
			}
		}
		var body strings.Builder
		lang := languageFor(r)
		body.WriteString(`<section class="section-card" aria-labelledby="security-acknowledgments"><h2 id="security-acknowledgments">` + template.HTMLEscapeString(i18n.Translate(lang, "page.title.security_thanks")) + `</h2>`)
		if len(entries) == 0 {
			body.WriteString(`<p>` + template.HTMLEscapeString(i18n.Translate(lang, "page.lead.security_thanks_empty")) + `</p>`)
		} else {
			body.WriteString(`<ul>`)
			for _, entry := range entries {
				severity := i18n.Translate(lang, "contact.severity_"+strings.ToLower(entry.Severity))
				body.WriteString(`<li>` + template.HTMLEscapeString(entry.Credit) + ` — ` + template.HTMLEscapeString(entry.Date) + ` — ` + template.HTMLEscapeString(severity) + `</li>`)
			}
			body.WriteString(`</ul>`)
		}
		body.WriteString(`</section>`)
		renderPageCards(w, r, i18n.Translate(lang, "page.title.security_thanks"), template.HTML(body.String()), themeFor(r), ensureCSRFCookie(w, r), r.URL.RequestURI())
	}
}

func aboutPage(version, buildDate string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := languageFor(r)
		aboutBody := strings.TrimPrefix(builtInAboutMarkdown(lang), "# "+i18n.Translate(lang, "about.title")+"\n\n")
		aboutBody = strings.ReplaceAll(aboutBody, "## ", "### ")
		content := template.HTML(`<section class="section-card" aria-labelledby="about-quotes"><h2 id="about-quotes">` + translatedHTML(lang, "about.title") + `</h2>` + string(renderSafePageMarkdown(aboutBody, "about.default")) + `</section>`)
		if configured := operatorHTML(r, "about"); configured != "" {
			content = template.HTML(string(content) + `<section class="section-card" aria-labelledby="about-additional"><h2 id="about-additional">` + translatedHTML(lang, "about.additional") + `</h2>` + string(configured) + `</section>`)
		}
		content = template.HTML(string(content) + `<section class="section-card" aria-labelledby="about-original"><h2 id="about-original">` + translatedHTML(lang, "about.original_title") + `</h2><p>` + translatedHTML(lang, "about.original_text") + `</p></section><section class="section-card" aria-labelledby="about-version"><h2 id="about-version">` + translatedHTML(lang, "about.version") + `</h2><p>` + template.HTMLEscapeString(version) + `</p><p>` + translatedHTML(lang, "about.build_date") + ` ` + template.HTMLEscapeString(buildDate) + `</p></section><section class="section-card" aria-labelledby="about-attribution"><h2 id="about-attribution">` + translatedHTML(lang, "about.attribution_title") + `</h2><p><a href="https://db-ip.com/">IP Geolocation by DB-IP</a></p></section>`)
		renderPageCards(w, r, i18n.Translate(lang, "about.title"), content, themeFor(r), ensureCSRFCookie(w, r), r.URL.RequestURI())
	}
}

func builtInAboutMarkdown(lang string) string {
	return "# " + i18n.Translate(lang, "about.title") + "\n\n" +
		i18n.Translate(lang, "about.intro") + "\n\n## " + i18n.Translate(lang, "about.features") + "\n\n- " +
		i18n.Translate(lang, "about.feature_collections") + "\n- " + i18n.Translate(lang, "about.feature_lookup") + "\n- " + i18n.Translate(lang, "about.feature_interfaces") +
		"\n\n## " + i18n.Translate(lang, "about.links") + "\n\n- [" + i18n.Translate(lang, "about.source_repository") + "](https://github.com/apimgr/quotes)\n- [" +
		i18n.Translate(lang, "about.documentation") + "](https://apimgr-quotes.readthedocs.io/)\n"
}

func builtInTermsMarkdown(lang string) string {
	return "# " + i18n.Translate(lang, "terms.title") + "\n\n## " + i18n.Translate(lang, "terms.acceptance_heading") + "\n\n" +
		i18n.Translate(lang, "terms.acceptance") + "\n\n## " + i18n.Translate(lang, "terms.use_heading") + "\n\n" +
		i18n.Translate(lang, "terms.use_intro") + " [" + i18n.Translate(lang, "terms.security_policy_link") + "](/server/security/policy)\n\n## " +
		i18n.Translate(lang, "terms.content_heading") + "\n\n" + i18n.Translate(lang, "terms.content") + "\n\n## " +
		i18n.Translate(lang, "terms.liability_heading") + "\n\n" + i18n.Translate(lang, "terms.liability") + "\n\n## " +
		i18n.Translate(lang, "terms.changes_heading") + "\n\n" + i18n.Translate(lang, "terms.changes") + "\n"
}

func privacyAPIHandler(w http.ResponseWriter, r *http.Request, contactEnabled bool) {
	serverConfig := config.Get().Server
	privacy := serverConfig.Privacy
	lang := languageFor(r)
	defaultPrivacy := config.DefaultConfig().Server.Privacy
	essentialDescription := localizedConfigValue(privacy.Cookies.Essential.Description, defaultPrivacy.Cookies.Essential.Description, lang, "privacy.cookie_essential_description")
	preferencesDescription := localizedConfigValue(privacy.Cookies.Preferences.Description, defaultPrivacy.Cookies.Preferences.Description, lang, "privacy.cookie_preferences_description")
	analyticsDescription := localizedConfigValue(privacy.Cookies.Analytics.Description, defaultPrivacy.Cookies.Analytics.Description, lang, "privacy.cookie_analytics_description")
	if privacy.Data.Sold {
		analyticsDescription += " " + localizedConfigValue(privacy.Cookies.Analytics.DescriptionSuffixSold, defaultPrivacy.Cookies.Analytics.DescriptionSuffixSold, lang, "privacy.analytics_sold_suffix")
	} else {
		analyticsDescription += " " + localizedConfigValue(privacy.Cookies.Analytics.DescriptionSuffixNotSold, defaultPrivacy.Cookies.Analytics.DescriptionSuffixNotSold, lang, "privacy.analytics_not_sold_suffix")
	}
	sharing := make([]map[string]string, 0, len(privacy.Data.Sharing))
	for _, item := range privacy.Data.Sharing {
		sharing = append(sharing, map[string]string{"condition": item.Condition, "when": item.When, "data": item.Data})
	}
	services := make([]map[string]string, 0, len(privacy.ThirdParty.Services))
	for _, item := range privacy.ThirdParty.Services {
		services = append(services, map[string]string{"name": item.Name, "purpose": item.Purpose, "data_sent": item.DataSent, "policy_url": item.PolicyURL})
	}
	if tracking := trackingService(serverConfig.Tracking); tracking != nil {
		services = append(services, tracking)
	}
	period, found := localizedOperatorBody(privacy.Retention.Period, lang)
	if !found || strings.TrimSpace(period) == "" {
		period = privacy.Retention.Period.Text
	}
	if privacy.Retention.Period.Text == defaultPrivacy.Retention.Period.Text && len(privacy.Retention.Period.Languages) == 0 {
		period = i18n.Translate(lang, "privacy.retention_default")
	}
	trackingType := strings.ToLower(strings.TrimSpace(serverConfig.Tracking.Type))
	trackingNames := map[string]string{"google": "Google Analytics", "matomo": "Matomo", "piwik": "Piwik", "owa": "Open Web Analytics", "fathom": "Fathom Analytics", "plausible": "Plausible", "umami": "Umami", "simple": "Simple Analytics", "cloudflare": "Cloudflare Web Analytics"}
	trackingName := trackingNames[trackingType]
	if trackingName == "" || trackingService(serverConfig.Tracking) == nil {
		trackingType = ""
	}
	dataSummary := i18n.Translate(lang, "privacy.unsold_summary")
	if privacy.Data.Sold {
		dataSummary = i18n.Translate(lang, "privacy.sold_summary")
	}
	reportingKey := "privacy.reporting_disabled"
	if contactEnabled {
		reportingKey = "privacy.reporting_enabled"
	}
	tlsKey := "privacy.tls_plain"
	if requestScheme(r) == "https" {
		tlsKey = "privacy.tls_secure"
	}
	name, email := dpoContact()
	writeSuccess(w, map[string]interface{}{
		"title":   publicPageTitle(lang, "/server/privacy"),
		"summary": map[string]interface{}{"text": dataSummary, "data_stored_on_server": privacy.Data.StoredOnServer, "data_sold": privacy.Data.Sold, "user_control": true, "stored_text": i18n.Translate(lang, map[bool]string{true: "privacy.yes", false: "privacy.no"}[privacy.Data.StoredOnServer])},
		"cookies": map[string]interface{}{
			"essential":   map[string]interface{}{"enabled": privacy.Cookies.Essential.Enabled, "description": essentialDescription},
			"preferences": map[string]interface{}{"enabled": privacy.Cookies.Preferences.Enabled, "description": preferencesDescription},
			"analytics":   map[string]interface{}{"enabled": privacy.Cookies.Analytics.Enabled, "description": analyticsDescription},
		},
		"data":        map[string]interface{}{"sold": privacy.Data.Sold, "stored_on_server": privacy.Data.StoredOnServer, "sharing": sharing},
		"tracking":    map[string]interface{}{"enabled": trackingType != "", "type": trackingType, "type_name": trackingName},
		"retention":   map[string]interface{}{"period": period, "export_available": privacy.Retention.ExportAvailable, "deletion_available": privacy.Retention.DeletionAvailable},
		"third_party": map[string]interface{}{"services": services},
		"ccpa":        map[string]interface{}{"applicable": privacy.Data.Sold, "opt_out_url": "/server/privacy#ccpa-opt-out", "user_opted_out": ccpaOptedOut(r) || gpcOptOut(r), "cookie_opted_out": ccpaOptedOut(r), "gpc_signal": gpcOptOut(r), "checked": ccpaOptedOut(r) || gpcOptOut(r)},
		"content":     map[string]interface{}{"consent_message": consentMessage(privacy, lang), "data_usage": privacyDataUsage(privacy, lang), "reporting": i18n.Translate(lang, reportingKey), "tls_disclosure": i18n.Translate(lang, tlsKey), "collections_embedded": i18n.Translate(lang, "privacy.collections_embedded"), "no_public_accounts": i18n.Translate(lang, "privacy.no_public_accounts"), "additional_content": operatorHTML(r, "privacy")},
		"contact": map[string]interface{}{"dpo_name": name, "dpo_email": email, "fallback_message": func() string {
			if email != "" {
				return ""
			}
			return i18n.Translate(lang, "privacy.no_dpo")
		}(), "security_reporting_url": requestOrigin(r) + "/server/security"},
	})
}

func helpRuntimeData(tor *overlay.TorManager, i2p *overlay.I2PManager) map[string]any {
	torStatus := overlay.TorStatus{}
	if tor != nil {
		torStatus = tor.Status()
	}
	i2pStatus := overlay.I2PStatus{}
	if i2p != nil {
		i2pStatus = i2p.Status()
	}
	return map[string]any{
		"tor": torStatus,
		"i2p": map[string]any{"enabled": i2pStatus.Enabled, "running": i2pStatus.Running, "state": i2pStatus.State, "provider": i2pStatus.Provider, "hostname": i2pStatus.Hostname, "backend": i2pStatus.Backend},
	}
}

func consentMessage(privacy config.PrivacyConfig, lang string) string {
	message := localizedConfigValue(privacy.Consent.Message, "Essential cookies keep Quotes working. With your consent, preference cookies remember this browser's display choices. Your data is stored on this server and is never sold.", lang, "consent.message")
	if privacy.Data.Sold {
		message = localizedConfigValue(privacy.Consent.MessageIfSold, "Essential cookies keep Quotes working. With your consent, preference cookies remember this browser's display choices. Data may be shared or sold as described in the Privacy Policy.", lang, "consent.message_if_sold")
	}
	return message
}

func translatedHTML(lang, key string) string {
	return template.HTMLEscapeString(i18n.Translate(lang, key))
}

func privacyDataUsage(privacy config.PrivacyConfig, lang string) string {
	lines := []string{
		"**" + i18n.Translate(lang, "privacy.usage_intro") + "**",
		"",
		"- **" + i18n.Translate(lang, "privacy.provide_service") + "**",
		"- **" + i18n.Translate(lang, "privacy.improve_experience") + "**",
		"- **" + i18n.Translate(lang, "privacy.ensure_security") + "**",
		"- **" + i18n.Translate(lang, "privacy.communicate") + "**",
	}
	if privacy.Data.Sold {
		lines = append(lines,
			"- **"+i18n.Translate(lang, "privacy.shared_usage")+"**",
			"",
			"**"+i18n.Translate(lang, "privacy.your_rights_label")+"**",
			"",
			"- "+i18n.Translate(lang, "privacy.opt_out_right"),
			"- "+i18n.Translate(lang, "privacy.delete_right"),
			"- "+i18n.Translate(lang, "privacy.rights_details"),
		)
	} else {
		lines = append(lines,
			"",
			"**"+i18n.Translate(lang, "privacy.data_never")+"**",
			"",
			"- "+i18n.Translate(lang, "privacy.not_sold"),
			"- "+i18n.Translate(lang, "privacy.not_ads"),
			"- "+i18n.Translate(lang, "privacy.not_shared"),
		)
	}
	return strings.Join(lines, "\n")
}

func trackingDisclosure(provider string) string {
	return trackingDisclosureFor(provider, "en")
}

func trackingDisclosureFor(provider, lang string) string {
	names := map[string]string{"google": "Google Analytics", "matomo": "Matomo", "piwik": "Piwik", "owa": "Open Web Analytics", "fathom": "Fathom Analytics", "plausible": "Plausible", "umami": "Umami", "simple": "Simple Analytics", "cloudflare": "Cloudflare Web Analytics"}
	if name := names[strings.ToLower(strings.TrimSpace(provider))]; name != "" {
		return template.HTMLEscapeString(i18n.Format(lang, "privacy.tracking_configured", map[string]string{"provider": name}))
	}
	return translatedHTML(lang, "privacy.tracking_none")
}

func safeExternalURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	return strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "http")
}

func privacyPage(w http.ResponseWriter, r *http.Request, contactEnabled bool) {
	lang := languageFor(r)
	privacy := config.Get().Server.Privacy
	reportingKey := "privacy.reporting_disabled"
	if contactEnabled {
		reportingKey = "privacy.reporting_enabled"
	}
	reporting := i18n.Translate(lang, reportingKey)
	summaryKey := "privacy.unsold_summary"
	if privacy.Data.Sold {
		summaryKey = "privacy.sold_summary"
	}
	retention, _ := localizedOperatorBody(privacy.Retention.Period, lang)
	defaultPrivacy := config.DefaultConfig().Server.Privacy
	if privacy.Retention.Period.Text == defaultPrivacy.Retention.Period.Text && len(privacy.Retention.Period.Languages) == 0 {
		retention = i18n.Translate(lang, "privacy.retention_default")
	}
	if strings.TrimSpace(retention) == "" {
		retention = i18n.Translate(lang, "privacy.retention_fallback")
	}
	ccpaSection := ""
	if privacy.Data.Sold {
		checked := ""
		if ccpaOptedOut(r) || gpcOptOut(r) {
			checked = "checked"
		}
		csrf := ensureCSRFCookie(w, r)
		ccpaSection = `<section class="section-card" id="ccpa-opt-out" aria-labelledby="ccpa-opt-out"><h2 id="ccpa-opt-out">` + translatedHTML(lang, "privacy.ccpa_title") + `</h2><form method="post" action="/server/ccpa"><input type="hidden" name="csrf_token" value="` + template.HTMLEscapeString(csrf) + `"><input type="hidden" name="redirect" value="/server/privacy#ccpa-opt-out"><div class="form-group"><input type="checkbox" id="privacy-ccpa-opt-out" name="ccpa_opt_out" ` + checked + `><label for="privacy-ccpa-opt-out">` + template.HTMLEscapeString(i18n.Translate(lang, "prefs.do_not_sell")) + `</label></div><button class="btn btn-primary" type="submit">` + template.HTMLEscapeString(i18n.Translate(lang, "common.save")) + `</button></form></section>`
	}
	sharing := translatedHTML(lang, "privacy.no_sharing")
	if len(privacy.Data.Sharing) > 0 {
		var items strings.Builder
		items.WriteString(`<ul>`)
		for _, item := range privacy.Data.Sharing {
			items.WriteString(`<li><strong>` + template.HTMLEscapeString(item.Condition) + `</strong>: ` + template.HTMLEscapeString(item.When) + ` — ` + template.HTMLEscapeString(item.Data) + `</li>`)
		}
		items.WriteString(`</ul>`)
		sharing = items.String()
	}
	personalDataStored := i18n.Translate(lang, "privacy.no")
	if privacy.Data.StoredOnServer {
		personalDataStored = i18n.Translate(lang, "privacy.yes")
	}
	tlsKey := "privacy.tls_plain"
	if requestScheme(r) == "https" {
		tlsKey = "privacy.tls_secure"
	}
	tlsDisclosure := i18n.Translate(lang, tlsKey)
	thirdParty := `<p>` + translatedHTML(lang, "privacy.no_third_party") + `</p>`
	thirdPartyServices := append([]config.PrivacyThirdPartyServiceConfig(nil), privacy.ThirdParty.Services...)
	if tracking := trackingService(config.Get().Server.Tracking); tracking != nil {
		thirdPartyServices = append(thirdPartyServices, config.PrivacyThirdPartyServiceConfig{Name: tracking["name"], Purpose: tracking["purpose"], DataSent: tracking["data_sent"], PolicyURL: tracking["policy_url"]})
	}
	if len(thirdPartyServices) > 0 {
		var items strings.Builder
		items.WriteString(`<ul>`)
		for _, service := range thirdPartyServices {
			items.WriteString(`<li><strong>` + template.HTMLEscapeString(service.Name) + `</strong>: ` + template.HTMLEscapeString(service.Purpose) + `. ` + translatedHTML(lang, "privacy.data_sent") + ` ` + template.HTMLEscapeString(service.DataSent))
			if safeExternalURL(service.PolicyURL) {
				items.WriteString(` (<a href="` + template.HTMLEscapeString(service.PolicyURL) + `" rel="noopener noreferrer">` + translatedHTML(lang, "privacy.privacy_policy_link") + `</a>)`)
			}
			items.WriteString(`</li>`)
		}
		items.WriteString(`</ul>`)
		thirdParty = items.String()
	}
	essentialDescription := localizedConfigValue(privacy.Cookies.Essential.Description, defaultPrivacy.Cookies.Essential.Description, lang, "privacy.cookie_essential_description")
	preferencesDescription := localizedConfigValue(privacy.Cookies.Preferences.Description, defaultPrivacy.Cookies.Preferences.Description, lang, "privacy.cookie_preferences_description")
	analyticsDescription := localizedConfigValue(privacy.Cookies.Analytics.Description, defaultPrivacy.Cookies.Analytics.Description, lang, "privacy.cookie_analytics_description")
	if privacy.Data.Sold {
		analyticsDescription += " " + localizedConfigValue(privacy.Cookies.Analytics.DescriptionSuffixSold, defaultPrivacy.Cookies.Analytics.DescriptionSuffixSold, lang, "privacy.analytics_sold_suffix")
	} else {
		analyticsDescription += " " + localizedConfigValue(privacy.Cookies.Analytics.DescriptionSuffixNotSold, defaultPrivacy.Cookies.Analytics.DescriptionSuffixNotSold, lang, "privacy.analytics_not_sold_suffix")
	}
	contactSection := `<p>` + translatedHTML(lang, "privacy.no_dpo") + ` <a href="/server/security">` + translatedHTML(lang, "privacy.security_reporting") + `</a>.</p>`
	if name, email := dpoContact(); email != "" {
		contactSection = `<p>`
		if name != "" {
			contactSection += template.HTMLEscapeString(name) + ` — `
		}
		contactSection += `<a href="mailto:` + template.HTMLEscapeString(email) + `">` + template.HTMLEscapeString(email) + `</a></p>`
	}
	content := template.HTML(`<section class="section-card" id="summary" aria-labelledby="summary"><h2 id="summary">` + translatedHTML(lang, "privacy.summary_title") + `</h2><p>` + translatedHTML(lang, summaryKey) + `</p><p>` + translatedHTML(lang, "privacy.stored_label") + ` ` + template.HTMLEscapeString(personalDataStored) + `.</p><p>` + translatedHTML(lang, "privacy.collections_embedded") + ` ` + translatedHTML(lang, "privacy.no_public_accounts") + `</p></section>` +
		`<section class="section-card" id="cookies" aria-labelledby="cookies"><h2 id="cookies">` + translatedHTML(lang, "privacy.cookie_policy") + `</h2><p>` + translatedHTML(lang, "privacy.cookies_intro") + `</p><ul><li><strong>` + translatedHTML(lang, "privacy.essential") + `:</strong> ` + template.HTMLEscapeString(essentialDescription) + `</li><li><strong>` + translatedHTML(lang, "privacy.preferences") + `:</strong> ` + template.HTMLEscapeString(preferencesDescription) + `</li><li><strong>` + translatedHTML(lang, "privacy.analytics") + `:</strong> ` + template.HTMLEscapeString(analyticsDescription) + `</li></ul><p>` + trackingDisclosureFor(config.Get().Server.Tracking.Type, lang) + `</p><p><a href="/server/preferences#consent">` + translatedHTML(lang, "privacy.manage_cookies") + `</a></p></section>` +
		`<section class="section-card" id="data-collection" aria-labelledby="data-collection"><h2 id="data-collection">` + translatedHTML(lang, "privacy.data_collection_title") + `</h2><p><strong>` + translatedHTML(lang, "privacy.collection_intro") + `</strong></p><p><strong>` + translatedHTML(lang, "privacy.usage_information") + `</strong></p><ul><li>` + translatedHTML(lang, "privacy.pages_features") + `</li><li>` + translatedHTML(lang, "privacy.browser_device") + `</li><li>` + translatedHTML(lang, "privacy.approx_location") + `</li></ul><p><strong>` + translatedHTML(lang, "privacy.technical_information") + `</strong></p><ul><li>` + translatedHTML(lang, "privacy.ip_security") + `</li><li>` + translatedHTML(lang, "privacy.token_ids") + `</li></ul><p><strong>` + translatedHTML(lang, "privacy.not_collect") + `</strong></p><ul><li>` + translatedHTML(lang, "privacy.payment_data") + `</li><li>` + translatedHTML(lang, "privacy.precise_location") + `</li><li>` + translatedHTML(lang, "privacy.other_sites") + `</li></ul></section>` +
		`<section class="section-card" id="data-usage" aria-labelledby="data-usage"><h2 id="data-usage">` + translatedHTML(lang, "privacy.data_usage_title") + `</h2>` + string(renderSafePageMarkdown(privacyDataUsage(privacy, lang), "privacy.data_usage")) + `</section>` +
		`<section class="section-card" id="data-security" aria-labelledby="data-security"><h2 id="data-security">` + translatedHTML(lang, "privacy.data_security_title") + `</h2><p><strong>` + translatedHTML(lang, "privacy.security_intro") + `</strong></p><ul><li>` + translatedHTML(lang, "privacy.all_server_storage") + `</li><li>` + translatedHTML(lang, "privacy.sha_tokens") + `</li><li>` + template.HTMLEscapeString(tlsDisclosure) + `</li><li>` + translatedHTML(lang, "privacy.audits") + `</li><li>` + translatedHTML(lang, "privacy.access_controls") + `</li></ul><p>` + template.HTMLEscapeString(reporting) + `</p></section>` +
		`<section class="section-card" id="data-storage" aria-labelledby="data-storage"><h2 id="data-storage">` + translatedHTML(lang, "privacy.data_storage_title") + `</h2><p>` + translatedHTML(lang, "privacy.data_storage_text") + `</p><p>` + translatedHTML(lang, "privacy.stored_label") + ` ` + translatedHTML(lang, map[bool]string{true: "privacy.yes", false: "privacy.no"}[privacy.Data.StoredOnServer]) + `.</p>` + sharing + `</section>` +
		`<section class="section-card" id="data-retention" aria-labelledby="data-retention"><h2 id="data-retention">` + translatedHTML(lang, "privacy.data_retention_title") + `</h2><p>` + template.HTMLEscapeString(retention) + `</p></section>` + ccpaSection +
		`<section class="section-card" id="third-parties" aria-labelledby="third-parties"><h2 id="third-parties">` + translatedHTML(lang, "privacy.third_party_title") + `</h2>` + thirdParty + `</section>` +
		`<section class="section-card" id="your-rights" aria-labelledby="your-rights"><h2 id="your-rights">` + translatedHTML(lang, "privacy.rights_title") + `</h2><p>` + translatedHTML(lang, "privacy.rights_intro") + ` ` + translatedHTML(lang, map[bool]string{true: "privacy.export_available", false: "privacy.export_unavailable"}[privacy.Retention.ExportAvailable]) + ` ` + translatedHTML(lang, map[bool]string{true: "privacy.deletion_available", false: "privacy.deletion_unavailable"}[privacy.Retention.DeletionAvailable]) + ` <a href="/server/preferences#consent">` + translatedHTML(lang, "privacy.manage_preferences") + `</a>.</p></section>` +
		string(operatorHTML(r, "privacy")) +
		`<section class="section-card" id="contact" aria-labelledby="contact"><h2 id="contact">` + translatedHTML(lang, "privacy.contact_title") + `</h2>` + contactSection + `</section>`)
	renderPageCards(w, r, i18n.Translate(lang, "privacy.title"), content, themeFor(r), ensureCSRFCookie(w, r), r.URL.RequestURI())
}

func termsPage(w http.ResponseWriter, r *http.Request) {
	lang := languageFor(r)
	content := string(renderSafePageMarkdown(builtInTermsMarkdown(lang), "terms.default"))
	if configured := operatorHTML(r, "terms"); configured != "" {
		content = string(configured)
	}
	renderPageCards(w, r, i18n.Translate(lang, "terms.title"), template.HTML(content), themeFor(r), ensureCSRFCookie(w, r), r.URL.RequestURI())
}

func randomQuotePage(store *catalog.Catalog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		category := r.URL.Query().Get("category")
		quote, err := store.Random(category)
		if err != nil {
			renderQuoteNotFound(w, r)
			return
		}
		renderQuotePage(w, r, quote, i18n.Translate(languageFor(r), "quote.random_title"), themeFor(r), category)
	}
}

func quotePage(store *catalog.Catalog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id < 1 {
			renderQuoteNotFound(w, r)
			return
		}
		quote, err := store.Get("", id)
		if err != nil {
			renderQuoteNotFound(w, r)
			return
		}
		title := i18n.Format(languageFor(r), "home.quote_number", map[string]string{"id": strconv.Itoa(quote.ID)})
		renderQuotePage(w, r, quote, title, themeFor(r), "")
	}
}

func renderQuoteNotFound(w http.ResponseWriter, r *http.Request) {
	renderLocalizedErrorPage(w, r, http.StatusNotFound, "errors.api.title.not_found", "errors.quote_not_found")
}

func renderQuotePage(w http.ResponseWriter, r *http.Request, quote catalog.Quote, title, theme, randomCategory string) {
	csrf := ensureCSRFCookie(w, r)
	writeHTML(w, r, quoteTemplate, pageData(r, map[string]interface{}{"quote": quote, "title": title, "theme": theme, "randomCategory": randomCategory, "csrf": csrf}))
}

func home(w http.ResponseWriter, r *http.Request, store *catalog.Catalog) {
	category := r.URL.Query().Get("category")
	author := strings.TrimSpace(r.URL.Query().Get("author"))
	page, limit, ok := parsePagination(w, r)
	if !ok {
		return
	}
	quotes, total, err := store.List(category, author, page, limit)
	if err != nil {
		renderLocalizedErrorPage(w, r, http.StatusBadRequest, "errors.page.invalid_filter_title", "errors.page.invalid_filter")
		return
	}
	data := map[string]interface{}{"homepage": homepageData(languageFor(r)), "quotes": quotes, "categories": store.Categories(), "category": category, "author": author, "total": total, "page": page, "limit": limit, "pages": (total + limit - 1) / limit, "theme": themeFor(r), "csrf": ensureCSRFCookie(w, r)}
	writeHTML(w, r, homeTemplate, pageData(r, data))
}

func renderPage(w http.ResponseWriter, r *http.Request, title string, content template.HTML, quotes []catalog.Quote, page, pages int, theme, csrf, returnTo string) {
	renderPageMode(w, r, title, content, quotes, page, pages, theme, csrf, returnTo, false)
}

func renderPageCards(w http.ResponseWriter, r *http.Request, title string, content template.HTML, theme, csrf, returnTo string) {
	renderPageMode(w, r, title, content, nil, 1, 1, theme, csrf, returnTo, true)
}

func renderPageMode(w http.ResponseWriter, r *http.Request, title string, content template.HTML, quotes []catalog.Quote, page, pages int, theme, csrf, returnTo string, contentCards bool) {
	selectedTemplate := contentTemplateForRoute(r.URL.Path)
	pageTitle := publicPageTitle(languageFor(r), r.URL.Path)
	writeHTML(w, r, selectedTemplate, pageData(r, map[string]interface{}{"title": pageTitle, "content": content, "contentCards": contentCards, "quotes": quotes, "page": page, "pages": pages, "theme": theme, "csrf": csrf, "returnTo": returnTo}))
}

func renderLocalizedErrorPage(w http.ResponseWriter, r *http.Request, status int, titleKey, messageKey string) {
	lang := languageFor(r)
	renderErrorPage(w, r, status, i18n.Translate(lang, titleKey), i18n.Translate(lang, messageKey))
}

func renderErrorPage(w http.ResponseWriter, r *http.Request, status int, title, message string) {
	csrf := ensureCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		code := map[int]string{
			http.StatusBadRequest: "BAD_REQUEST", http.StatusUnauthorized: "UNAUTHORIZED",
			http.StatusForbidden: "FORBIDDEN", http.StatusNotFound: "NOT_FOUND",
			http.StatusConflict: "CONFLICT", http.StatusTooManyRequests: "RATE_LIMITED",
			http.StatusRequestEntityTooLarge: "REQUEST_TOO_LARGE", http.StatusRequestURITooLong: "REQUEST_URI_TOO_LONG",
			http.StatusUnsupportedMediaType: "UNSUPPORTED_MEDIA_TYPE", http.StatusServiceUnavailable: "UNAVAILABLE",
		}[status]
		if code == "" {
			code = "SERVER_ERROR"
		}
		writeError(w, r, status, code, message, nil)
		return
	}
	data := pageData(r, map[string]interface{}{
		"title": title, "statusCode": status, "statusText": http.StatusText(status),
		"message": message, "theme": themeFor(r), "csrf": csrf, "returnTo": "/",
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var body bytes.Buffer
	if err := errorPageTemplate.ExecuteTemplate(&body, "error.tmpl", data); err != nil {
		log.Printf("WARN themed error page failed to render: %v", err)
		renderFallbackError(w, r, status)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func pageData(r *http.Request, values map[string]interface{}) map[string]interface{} {
	lang := languageFor(r)
	values["lang"], values["dir"], values["languageName"], values["assetStamp"] = lang, i18n.Direction(lang), languageName(lang), currentBuildStamp(r)
	if values["theme"] == nil {
		if value, ok := values["Theme"].(string); ok && value != "" {
			values["theme"] = value
		} else {
			values["theme"] = themeFor(r)
		}
	}
	if values["csrf"] == nil {
		values["csrf"] = values["CSRF"]
	}
	if values["title"] == nil {
		if value, ok := values["Title"].(string); ok && value != "" {
			values["title"] = value
		} else {
			values["title"] = publicPageTitle(lang, r.URL.Path)
		}
	}
	if values["containerClass"] == nil {
		values["containerClass"] = "container-" + pageContainerWidth(r.URL.Path)
	}
	if values["showThemeToggle"] == nil {
		values["showThemeToggle"] = true
	}
	if values["returnTo"] == nil {
		values["returnTo"] = r.URL.RequestURI()
	}
	if values["pageLead"] == nil {
		values["pageLead"] = pageLeadFor(lang, r.URL.Path)
	}
	values["currentPath"] = r.URL.Path
	return values
}

func languageFor(r *http.Request) string {
	cookie := ""
	if value, err := r.Cookie("lang"); err == nil && preferencesConsentAllowed(r) {
		cookie = value.Value
	}
	return config.ResolveLanguage(r.URL.Query().Get("lang"), cookie, r.Header.Get("Accept-Language"))
}

func submitterEmailLanguage(r *http.Request) string {
	if value, err := r.Cookie("lang"); err == nil && preferencesConsentAllowed(r) && config.LanguageEnabled(value.Value) {
		return i18n.Normalize(value.Value)
	}
	return config.ResolveLanguage("", "", r.Header.Get("Accept-Language"))
}

func themeFor(r *http.Request) string {
	if cookie, err := r.Cookie("theme"); err == nil && preferencesConsentAllowed(r) && (cookie.Value == "light" || cookie.Value == "dark" || cookie.Value == "auto") {
		return cookie.Value
	}
	return "dark"
}

func manifest(version string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lang := languageFor(r)
		manifest := struct {
			ID              string   `json:"id"`
			Name            string   `json:"name"`
			ShortName       string   `json:"short_name"`
			Description     string   `json:"description"`
			Language        string   `json:"lang"`
			StartURL        string   `json:"start_url"`
			Scope           string   `json:"scope"`
			Display         string   `json:"display"`
			BackgroundColor string   `json:"background_color"`
			ThemeColor      string   `json:"theme_color"`
			Categories      []string `json:"categories"`
			Icons           []struct {
				Source  string `json:"src"`
				Sizes   string `json:"sizes"`
				Type    string `json:"type"`
				Purpose string `json:"purpose"`
			} `json:"icons"`
		}{
			ID: "/", Name: "Quotes API", ShortName: "Quotes", Description: i18n.Translate(lang, "manifest.description"), Language: lang,
			StartURL: "/", Scope: "/", Display: "standalone", BackgroundColor: "#101720", ThemeColor: "#d78245", Categories: []string{"books", "entertainment"},
			Icons: []struct {
				Source  string `json:"src"`
				Sizes   string `json:"sizes"`
				Type    string `json:"type"`
				Purpose string `json:"purpose"`
			}{
				{Source: "/static/icon-192.svg?v=" + url.QueryEscape(version), Sizes: "192x192", Type: "image/svg+xml", Purpose: "any"},
				{Source: "/static/icon-512.svg?v=" + url.QueryEscape(version), Sizes: "512x512", Type: "image/svg+xml", Purpose: "any maskable"},
			},
		}
		body, err := json.Marshal(manifest)
		if err != nil {
			renderFallbackError(w, r, http.StatusInternalServerError)
			return
		}
		body = append(body, '\n')
		etag := `"quotes-manifest-` + version + `-` + lang + `"`
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		w.Header().Set("Content-Language", lang)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		w.Header().Add("Vary", "Accept-Language, Cookie")
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(body)
	})
}

func serviceWorker(version string) http.Handler {
	cacheName := "quotes-cache-" + version
	assets := []string{"/static/css/common.css?v=" + url.QueryEscape(version), "/static/css/components.css?v=" + url.QueryEscape(version), "/static/css/public.css?v=" + url.QueryEscape(version), "/static/js/app.js?v=" + url.QueryEscape(version), "/static/docs.css?v=" + url.QueryEscape(version), "/static/js/docs-swagger.js?v=" + url.QueryEscape(version), "/static/js/docs-graphql.js?v=" + url.QueryEscape(version), "/static/vendor/swagger-ui/swagger-ui.css?v=" + url.QueryEscape(version), "/static/vendor/swagger-ui/swagger-ui-bundle.js?v=" + url.QueryEscape(version), "/static/vendor/swagger-ui/swagger-ui-standalone-preset.js?v=" + url.QueryEscape(version), "/static/vendor/graphiql/graphiql.min.css?v=" + url.QueryEscape(version), "/static/vendor/graphiql/react.production.min.js?v=" + url.QueryEscape(version), "/static/vendor/graphiql/react-dom.production.min.js?v=" + url.QueryEscape(version), "/static/vendor/graphiql/graphiql.min.js?v=" + url.QueryEscape(version), "/static/icon-192.svg?v=" + url.QueryEscape(version), "/static/icon-512.svg?v=" + url.QueryEscape(version)}
	encodedAssets, _ := json.Marshal(assets)
	offlineMessages := make(map[string][2]string)
	for _, language := range i18n.Languages() {
		offlineMessages[language.Code] = [2]string{i18n.Translate(language.Code, "pwa.offline_title"), i18n.Translate(language.Code, "pwa.offline_message")}
	}
	encodedOfflineMessages, _ := json.Marshal(offlineMessages)
	body := "const CACHE=" + strconv.Quote(cacheName) + ";\n" +
		"const ASSETS=" + string(encodedAssets) + ";\n" +
		"const OFFLINE=" + string(encodedOfflineMessages) + ";\n" +
		"const NAV_TIMEOUT_MS=8000;\n" +
		"self.addEventListener('install',event=>event.waitUntil(caches.open(CACHE).then(cache=>cache.addAll(ASSETS))));\n" +
		"self.addEventListener('message',event=>{if(event.data==='SKIP_WAITING')self.skipWaiting();});\n" +
		"self.addEventListener('activate',event=>event.waitUntil(caches.keys().then(keys=>Promise.all(keys.filter(key=>key.startsWith('quotes-cache-')&&key!==CACHE).map(key=>caches.delete(key)))).then(()=>self.clients.claim())));\n" +
		"function withTimeout(promise,ms){return new Promise((resolve,reject)=>{const timer=setTimeout(()=>reject(new Error('navigation timeout')),ms);promise.then(value=>{clearTimeout(timer);resolve(value);},error=>{clearTimeout(timer);reject(error);});});}\n" +
		"function escapeHTML(value){return value.replace(/[&<>\"]/g,char=>({'&':'&amp;','<':'&lt;','>':'&gt;','\"':'&quot;'}[char]));}\n" +
		"function offlineResponse(request){const header=request.headers.get('Accept-Language')||'en';const candidates=header.split(',').map(item=>item.trim().split(';')[0].split('-')[0].toLowerCase());const lang=candidates.find(code=>OFFLINE[code])||'en';const title=escapeHTML(OFFLINE[lang][0]);const message=escapeHTML(OFFLINE[lang][1]);const html='<!doctype html><html lang=\"'+lang+'\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width,initial-scale=1\"><title>'+title+'</title></head><body><main><h1>'+title+'</h1><p>'+message+'</p></main></body></html>';return new Response(html,{status:503,statusText:'Service Unavailable',headers:{'Content-Type':'text/html; charset=utf-8','Cache-Control':'no-store'}});}\n" +
		"self.addEventListener('fetch',event=>{const request=event.request;const url=new URL(request.url);if(request.method!=='GET'||url.origin!==self.location.origin||url.pathname.startsWith('/api/'))return;if(request.mode==='navigate'){event.respondWith(withTimeout(fetch(request),NAV_TIMEOUT_MS).then(response=>{if(response.redirected)throw new Error('navigation redirected');if(response.ok)event.waitUntil(caches.open(CACHE).then(cache=>cache.put(request,response.clone())).catch(()=>{}));return response;}).catch(async()=>{try{return (await caches.match(request))||offlineResponse(request);}catch{return offlineResponse(request);}}));return;}if(/^\\/static\\/css\\/(runtime|swagger-theme|graphql-theme)\\.css$/.test(url.pathname)){event.respondWith(fetch(request).then(response=>{if(response.ok&&!response.redirected)event.waitUntil(caches.open(CACHE).then(cache=>cache.put(request,response.clone())).catch(()=>{}));return response;}).catch(async()=>{return (await caches.match(request))||new Response('',{status:504,statusText:'Gateway Timeout'});}));return;}if(url.pathname.startsWith('/static/')){event.respondWith(caches.match(request,{ignoreSearch:true}).then(cached=>cached||fetch(request).then(response=>{if(response.ok&&!response.redirected)event.waitUntil(caches.open(CACHE).then(cache=>cache.put(request,response.clone())).catch(()=>{}));return response;})).catch(()=>new Response('',{status:504,statusText:'Gateway Timeout'})));return;}event.respondWith(fetch(request).catch(()=>new Response('',{status:504,statusText:'Gateway Timeout'})));});\n"
	etag := `"quotes-sw-` + version + `"`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(body))
	})
}

func securityTxtPage(service *contact.Service, managers ...*securitypgp.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintf(w, "Contact: %s\n", securityReportURL())
		if service != nil && service.Enabled() {
			_, _ = fmt.Fprintf(w, "Contact: %s/server/contact?security_id=%s\n", requestOrigin(r), url.QueryEscape(service.SecurityID(time.Now())))
		}
		if address := strings.TrimSpace(config.Get().Server.Contact.Security.Email); address != "" {
			_, _ = fmt.Fprintf(w, "Contact: mailto:%s\n", address)
		}
		if keyURL, _, ok := publicPGPKey(r, firstPGPManager(managers)); ok {
			_, _ = fmt.Fprintf(w, "Encryption: %s\n", keyURL)
		}
		_, _ = fmt.Fprintf(w, "Policy: %s/server/security/policy\n", requestOrigin(r))
		_, _ = fmt.Fprintf(w, "Expires: %s\n", securityTxtExpiry())
		if onion := torHostname(r); onion == "" || !strings.EqualFold(r.Host, onion) {
			_, _ = fmt.Fprintf(w, "Preferred-Languages: %s\n", strings.Join(config.AvailableLanguages(), ", "))
		}
	}
}

func firstPGPManager(managers []*securitypgp.Manager) *securitypgp.Manager {
	if len(managers) == 0 {
		return nil
	}
	return managers[0]
}

func publicPGPKey(r *http.Request, manager *securitypgp.Manager) (string, securitypgp.Metadata, bool) {
	if manager == nil || !config.Get().Web.Security.PublishPGPKey {
		return "", securitypgp.Metadata{}, false
	}
	_, metadata, err := manager.PublicKey()
	if err != nil {
		return "", securitypgp.Metadata{}, false
	}
	return requestOrigin(r) + "/.well-known/pgp-key.asc", metadata, true
}

func pgpPublicKeyHandler(manager *securitypgp.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if manager == nil || !config.Get().Web.Security.PublishPGPKey {
			http.NotFound(w, r)
			return
		}
		key, _, err := manager.PublicKey()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/pgp-keys; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(key)
	}
}

func requestOrigin(r *http.Request) string {
	if onion := torHostname(r); onion != "" && strings.EqualFold(r.Host, onion) {
		return "http://" + onion
	}
	scheme := requestScheme(r)
	trustedProxy, trustedContext := r.Context().Value(trustedProxyContextKey{}).(bool)
	if !trustedContext {
		if peer, err := normalizeIP(r.RemoteAddr); err == nil {
			trustedProxy = isTrustedProxy(peer, config.Get().Server.TrustedProxies.Additional)
		}
	}
	domains := domainList(os.Getenv("DOMAIN"))
	host := ""
	forwardedHost := false
	if trustedProxy {
		for _, name := range []string{"X-Forwarded-Host", "X-Real-Host", "X-Original-Host"} {
			if values := r.Header.Values(name); len(values) != 0 {
				if candidate := strings.TrimSpace(strings.Split(values[0], ",")[0]); candidate != "" {
					if validRequestHost(candidate) && (len(domains) == 0 || matchesDomain(candidate, domains)) {
						host = candidate
						forwardedHost = true
					}
					break
				}
			}
		}
	}
	if host == "" && validRequestHost(r.Host) && isOwnRequestHost(r.Host, domains, requestOriginRegistry(r)) {
		host = r.Host
	}
	if host == "" {
		host = detectedFQDN(domains)
	}
	if host == "" {
		return ""
	}
	parsed, err := url.Parse("http://" + host)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	if trustedProxy && forwardedHost {
		if values := r.Header.Values("X-Forwarded-Port"); len(values) != 0 {
			if port := validURLPort(strings.TrimSpace(strings.Split(values[0], ",")[0])); port != "" {
				parsed.Host = net.JoinHostPort(parsed.Hostname(), port)
			}
		}
	}
	if port := parsed.Port(); port == "" {
		port = strings.TrimSpace(config.Get().Server.Port)
		if port == "" {
			port = "80"
			if scheme == "https" {
				port = "443"
			}
		}
		if port != "80" && port != "443" {
			parsed.Host = net.JoinHostPort(parsed.Hostname(), port)
		}
	}
	if (scheme == "http" && parsed.Port() == "80") || (scheme == "https" && parsed.Port() == "443") {
		parsed.Host = parsed.Hostname()
	}
	return scheme + "://" + parsed.Host
}

func requestOriginRegistry(r *http.Request) *originRegistry {
	registry, _ := r.Context().Value(originRegistryContextKey{}).(*originRegistry)
	return registry
}

func isOwnRequestHost(host string, domains []string, registry *originRegistry) bool {
	parsed, err := url.Parse("http://" + host)
	if err != nil || parsed.Hostname() == "" {
		return false
	}
	name := strings.ToLower(parsed.Hostname())
	if name == "localhost" || net.ParseIP(name) != nil {
		return false
	}
	if len(domains) != 0 {
		return matchesDomain(host, domains)
	}
	for _, origin := range registry.list() {
		if learned, parseErr := url.Parse(origin); parseErr == nil && strings.EqualFold(learned.Hostname(), name) {
			return true
		}
	}
	for _, candidate := range []string{systemHostname(), os.Getenv("HOSTNAME")} {
		if validRequestHost(candidate) && strings.EqualFold(strings.Split(candidate, ":")[0], name) {
			return true
		}
	}
	return false
}

func detectedFQDN(domains []string) string {
	if len(domains) != 0 {
		return domains[0]
	}
	for _, candidate := range []string{systemHostname(), os.Getenv("HOSTNAME")} {
		candidate = strings.TrimSpace(candidate)
		if validRequestHost(candidate) && !strings.EqualFold(candidate, "localhost") {
			return candidate
		}
	}
	ipv6 := publicIPAddress("tcp6")
	if ipv6 == "" {
		ipv6, _ = publicInterfaceIPs()
	}
	if ipv6 != "" {
		return "[" + ipv6 + "]"
	}
	return publicIPAddress("tcp4")
}

func systemHostname() string {
	hostname, err := os.Hostname()
	if err != nil {
		return ""
	}
	return hostname
}

func publicInterfaceIPs() (string, string) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return "", ""
	}
	var ipv6, ipv4 string
	for _, address := range addresses {
		var ip net.IP
		switch value := address.(type) {
		case *net.IPNet:
			ip = value.IP
		case *net.IPAddr:
			ip = value.IP
		default:
			continue
		}
		if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
			continue
		}
		if value := ip.To4(); value != nil {
			if ipv4 == "" {
				ipv4 = value.String()
			}
		} else if ipv6 == "" {
			ipv6 = ip.String()
		}
	}
	return ipv6, ipv4
}

func domainList(value string) []string {
	var domains []string
	for _, item := range strings.Split(value, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item != "" && validRequestHost(item) {
			domains = append(domains, item)
		}
	}
	return domains
}

func matchesDomain(host string, domains []string) bool {
	parsed, err := url.Parse("http://" + host)
	if err != nil {
		return false
	}
	name := strings.ToLower(parsed.Hostname())
	for _, domain := range domains {
		if name == domain || strings.HasSuffix(name, "."+domain) {
			return true
		}
	}
	return false
}

func validRequestHost(host string) bool {
	parsed, err := url.Parse("http://" + host)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	name := parsed.Hostname()
	if net.ParseIP(name) != nil {
		return false
	}
	if len(name) == 0 || len(name) > 253 || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	if mode.IsDevelopment() {
		return name == "localhost" || strings.Contains(name, ".")
	}
	if name == "localhost" {
		return false
	}
	suffix, icann := publicsuffix.PublicSuffix(name)
	return icann && suffix != name
}

func validURLPort(value string) string {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return ""
	}
	return strconv.Itoa(port)
}

func requestScheme(r *http.Request) string {
	if onion := torHostname(r); onion != "" && strings.EqualFold(r.Host, onion) {
		return "http"
	}
	trustedProxy, trustedContext := r.Context().Value(trustedProxyContextKey{}).(bool)
	if !trustedContext {
		if peer, err := normalizeIP(r.RemoteAddr); err == nil {
			trustedProxy = isTrustedProxy(peer, config.Get().Server.TrustedProxies.Additional)
		}
	}
	if trustedProxy {
		for _, value := range r.Header.Values("X-Forwarded-Proto") {
			for _, candidate := range strings.Split(value, ",") {
				switch strings.ToLower(strings.TrimSpace(candidate)) {
				case "https":
					return "https"
				case "http":
					return "http"
				}
			}
		}
		for _, value := range r.Header.Values("X-Forwarded-Ssl") {
			if strings.EqualFold(strings.TrimSpace(value), "on") {
				return "https"
			}
		}
		for _, value := range r.Header.Values("X-Url-Scheme") {
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "https":
				return "https"
			case "http":
				return "http"
			}
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

type torHostnameContextKey struct{}

func withTorHostname(next http.Handler, manager *overlay.TorManager) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if manager != nil {
			if hostname := manager.OnionAddress(); hostname != "" {
				r = r.WithContext(context.WithValue(r.Context(), torHostnameContextKey{}, hostname))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func torHostname(r *http.Request) string {
	hostname, _ := r.Context().Value(torHostnameContextKey{}).(string)
	return strings.TrimSpace(hostname)
}

func notFoundPage(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api" {
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "Resource not found", nil)
		return
	}
	renderLocalizedErrorPage(w, r, http.StatusNotFound, "errors.api.title.not_found", "errors.not_found")
}

func openAPISpec(registry *RouteRegistry) http.HandlerFunc {
	return openAPISpecWithMountFilter(registry, false)
}

func servedOpenAPISpec(registry *RouteRegistry) http.HandlerFunc {
	return openAPISpecWithMountFilter(registry, true)
}

func openAPISpecWithMountFilter(registry *RouteRegistry, mountedOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		lang := languageFor(r)
		paths := make(map[string]map[string]interface{})
		for _, route := range registry.Routes() {
			if mountedOnly && !route.Mounted || route.Internal || !route.Listed || route.Method == "" || (!strings.HasPrefix(route.Path, "/api/") && !strings.HasPrefix(route.Path, "/cli/binaries/") && route.Path != "/mcp") {
				continue
			}
			path := route.Path
			versionedPrefix := "/api/" + apiVersion
			versioned := strings.HasPrefix(path, versionedPrefix) && (len(path) == len(versionedPrefix) || path[len(versionedPrefix)] == '/')
			if versioned {
				path = strings.TrimPrefix(path, versionedPrefix)
				if path == "" {
					path = "/"
				}
			}
			method := strings.ToLower(route.Method)
			if paths[path] == nil {
				paths[path] = make(map[string]interface{})
			}
			operation := map[string]interface{}{
				"summary":     i18n.Translate(lang, routeSummaryKey(route.Method, route.Path)),
				"operationId": route.OperationID,
				"responses":   map[string]interface{}{"200": map[string]string{"description": i18n.Translate(lang, "swagger.response.success")}},
			}
			if len(route.Parameters) > 0 {
				parameters := make([]map[string]interface{}, 0, len(route.Parameters))
				for _, parameter := range route.Parameters {
					item := map[string]interface{}{
						"name": parameter.Name, "in": parameter.In,
						"description": routeParameterDescription(lang, parameter), "required": parameter.Required,
						"schema": map[string]string{"type": parameter.Type},
					}
					parameters = append(parameters, item)
				}
				operation["parameters"] = parameters
			}
			if !versioned {
				operation["servers"] = []map[string]string{{"url": "/"}}
			}
			if route.MountCondition != "" {
				operation["x-mounted-when"] = route.MountCondition
			}
			if route.Auth != "none" {
				if strings.HasPrefix(route.Path, "/cli/binaries/") {
					operation["security"] = []map[string][]string{{"bearerAuth": {}}, {}}
				} else {
					operation["security"] = []map[string][]string{{"bearerAuth": {}}}
				}
			}
			if route.Request != nil {
				operation["requestBody"] = map[string]interface{}{"required": true, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": schemaFor(route.Request, lang)}}}
			}
			if route.Response != nil {
				responses := operation["responses"].(map[string]interface{})
				responses["200"] = map[string]interface{}{"description": i18n.Translate(lang, "swagger.response.success"), "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": schemaFor(route.Response, lang)}}}
			}
			if route.Binary != "" {
				operation["responses"] = map[string]interface{}{"200": map[string]interface{}{"description": i18n.Translate(lang, "swagger.response.binary"), "content": map[string]interface{}{route.Binary: map[string]interface{}{"schema": map[string]string{"type": "string", "format": "binary"}}}}}
			}
			paths[path][method] = operation
		}
		for route, operations := range ownerTokenOpenAPIPaths(lang) {
			if paths[route] == nil {
				continue
			}
			for method, operation := range operations {
				if method == "parameters" {
					paths[route][method] = operation
					continue
				}
				if paths[route][method] != nil {
					paths[route][method] = operation
				}
			}
		}
		for _, route := range registry.Routes() {
			path := route.Path
			versionedPrefix := "/api/" + apiVersion
			if strings.HasPrefix(path, versionedPrefix) && (len(path) == len(versionedPrefix) || path[len(versionedPrefix)] == '/') {
				path = strings.TrimPrefix(path, versionedPrefix)
				if path == "" {
					path = "/"
				}
			}
			operation, ok := paths[path][strings.ToLower(route.Method)].(map[string]interface{})
			if !ok {
				continue
			}
			summary, _ := operation["summary"].(string)
			operation["description"] = i18n.TranslateFormat(lang, "swagger.operation.description", map[string]string{"summary": summary})
			operation["x-description"] = i18n.TranslateFormat(lang, "swagger.operation.x_description", map[string]string{"summary": summary})
			if route.Response != nil && route.Binary == "" && !isReportsPath(route.Path) {
				responses, _ := operation["responses"].(map[string]interface{})
				if responses == nil {
					responses = make(map[string]interface{})
					operation["responses"] = responses
				}
				success, _ := responses["200"].(map[string]interface{})
				if success == nil {
					success = map[string]interface{}{"description": i18n.Translate(lang, "swagger.response.success")}
					responses["200"] = success
				}
				success["content"] = map[string]interface{}{"application/json": map[string]interface{}{"schema": schemaFor(route.Response, lang)}}
			}
			if isReportsPath(route.Path) {
				operation["requestBody"] = map[string]interface{}{
					"required": true,
					"content": map[string]interface{}{
						"application/csp-report":   map[string]interface{}{"schema": map[string]string{"type": "object"}},
						"application/reports+json": map[string]interface{}{"schema": map[string]interface{}{"type": "array", "items": map[string]string{"type": "object"}}},
					},
				}
				operation["responses"] = map[string]interface{}{
					"204": map[string]string{"description": i18n.Translate(lang, "swagger.response.success")},
				}
			}
			addOpenAPIErrorResponses(lang, operation, route)
		}
		schemas := ownerTokenOpenAPISchemas()
		for name, value := range schemas {
			schemas[name] = localizeOpenAPISchema(lang, value)
		}
		schemas["ErrorResponse"] = schemaForType(reflect.TypeOf(errorResponse{}), lang)
		spec := map[string]interface{}{
			"openapi":    "3.1.0",
			"info":       map[string]string{"title": i18n.Translate(lang, "swagger.info.title"), "version": apiVersion, "description": i18n.Translate(lang, "swagger.info.description")},
			"servers":    []map[string]string{{"url": "/api/" + apiVersion}},
			"components": map[string]interface{}{"securitySchemes": map[string]interface{}{"bearerAuth": map[string]interface{}{"type": "http", "scheme": "bearer"}}, "schemas": schemas},
			"paths":      paths,
		}
		writeJSON(w, http.StatusOK, spec)
	}
}

func schemaFor(value any, lang string) map[string]interface{} {
	dataSchema := schemaForType(reflect.TypeOf(value), lang)
	properties := map[string]interface{}{
		"ok":   schemaField(lang, "ok", schemaForType(reflect.TypeOf(false), lang)),
		"data": schemaField(lang, "data", dataSchema),
	}
	required := []string{"ok", "data"}
	if reflect.TypeOf(value) != nil && reflect.TypeOf(value).Kind() == reflect.Slice {
		properties["pagination"] = schemaField(lang, "pagination", schemaForType(reflect.TypeOf(pagination{}), lang))
	}
	return map[string]interface{}{"type": "object", "description": i18n.Translate(lang, "swagger.schema.object"), "required": required, "properties": properties}
}

func schemaForType(valueType reflect.Type, lang string) map[string]interface{} {
	if valueType == nil {
		return map[string]interface{}{}
	}
	for valueType.Kind() == reflect.Pointer {
		valueType = valueType.Elem()
	}
	if valueType == reflect.TypeOf(time.Time{}) {
		return schemaDescription(lang, map[string]interface{}{"type": "string", "format": "date-time"})
	}
	switch valueType.Kind() {
	case reflect.Struct:
		properties := make(map[string]interface{})
		required := make([]string, 0, valueType.NumField())
		for index := 0; index < valueType.NumField(); index++ {
			field := valueType.Field(index)
			if field.PkgPath != "" {
				continue
			}
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "-" {
				continue
			}
			if name == "" {
				name = field.Name
			}
			properties[name] = schemaField(lang, name, schemaForType(field.Type, lang))
			if !strings.Contains(field.Tag.Get("json"), "omitempty") {
				required = append(required, name)
			}
		}
		result := map[string]interface{}{"type": "object", "properties": properties}
		if len(required) != 0 {
			result["required"] = required
		}
		return schemaDescription(lang, result)
	case reflect.Slice, reflect.Array:
		return schemaDescription(lang, map[string]interface{}{"type": "array", "items": schemaForType(valueType.Elem(), lang)})
	case reflect.Map:
		return schemaDescription(lang, map[string]interface{}{"type": "object", "additionalProperties": schemaForType(valueType.Elem(), lang)})
	case reflect.String:
		return schemaDescription(lang, map[string]interface{}{"type": "string"})
	case reflect.Bool:
		return schemaDescription(lang, map[string]interface{}{"type": "boolean"})
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return schemaDescription(lang, map[string]interface{}{"type": "integer"})
	case reflect.Float32, reflect.Float64:
		return schemaDescription(lang, map[string]interface{}{"type": "number"})
	default:
		return map[string]interface{}{}
	}
}

func schemaField(lang, name string, value map[string]interface{}) map[string]interface{} {
	value["description"] = i18n.TranslateFormat(lang, "swagger.schema.field", map[string]string{"field": name})
	return value
}

func schemaDescription(lang string, schema map[string]interface{}) map[string]interface{} {
	key := ""
	switch value := schema["type"].(type) {
	case string:
		switch value {
		case "object":
			key = "object"
		case "array":
			key = "array"
		case "string":
			key = "string"
		case "integer":
			key = "integer"
		case "number":
			key = "number"
		case "boolean":
			key = "boolean"
		}
	case []string:
		key = "string"
	}
	if key != "" {
		schema["description"] = i18n.Translate(lang, "swagger.schema."+key)
	}
	return schema
}

func localizeOpenAPISchema(lang string, value interface{}) interface{} {
	switch schema := value.(type) {
	case map[string]interface{}:
		for key, child := range schema {
			if key == "properties" {
				if properties, ok := child.(map[string]interface{}); ok {
					for name, property := range properties {
						localized := localizeOpenAPISchema(lang, property)
						if fieldSchema, ok := localized.(map[string]interface{}); ok {
							properties[name] = schemaField(lang, name, fieldSchema)
						} else {
							properties[name] = localized
						}
					}
					schema[key] = properties
					continue
				}
			}
			schema[key] = localizeOpenAPISchema(lang, child)
		}
		return schemaDescription(lang, schema)
	case map[string]string:
		converted := make(map[string]interface{}, len(schema))
		for key, child := range schema {
			converted[key] = child
		}
		return schemaDescription(lang, converted)
	case []interface{}:
		for index, child := range schema {
			schema[index] = localizeOpenAPISchema(lang, child)
		}
		return schema
	default:
		return value
	}
}

func addOpenAPIErrorResponses(lang string, operation map[string]interface{}, route Route) {
	responses, ok := operation["responses"].(map[string]interface{})
	if !ok {
		responses = make(map[string]interface{})
		operation["responses"] = responses
	}
	items := []struct {
		status string
		code   string
		key    string
	}{
		{"400", "BAD_REQUEST", "bad_request"},
		{"429", "RATE_LIMITED", "rate_limited"},
		{"500", "INTERNAL_ERROR", "internal_error"},
		{"503", "UNAVAILABLE", "unavailable"},
	}
	if route.Auth != "none" {
		items = append(items, struct {
			status string
			code   string
			key    string
		}{"401", "UNAUTHORIZED", "unauthorized"}, struct {
			status string
			code   string
			key    string
		}{"403", "FORBIDDEN", "forbidden"})
	}
	if strings.Contains(route.Path, "{") {
		items = append(items, struct {
			status string
			code   string
			key    string
		}{"404", "NOT_FOUND", "not_found"})
	}
	if route.Request != nil {
		if strings.Contains(route.Path, "/preferences/tokens") {
			items = append(items, struct {
				status string
				code   string
				key    string
			}{"409", "CONFLICT", "conflict"})
		}
		items = append(items, struct {
			status string
			code   string
			key    string
		}{"413", "REQUEST_TOO_LARGE", "request_too_large"}, struct {
			status string
			code   string
			key    string
		}{"415", "UNSUPPORTED_MEDIA_TYPE", "unsupported_media_type"})
	}
	for _, item := range items {
		description := i18n.Translate(lang, "errors.api."+item.key)
		if existing, found := responses[item.status]; found {
			switch response := existing.(type) {
			case map[string]interface{}:
				if current, ok := response["description"].(string); ok && current != "" {
					description = current
				}
			case map[string]string:
				if current := response["description"]; current != "" {
					description = current
				}
			}
		}
		message := i18n.Translate(lang, "errors.api."+item.key)
		responses[item.status] = map[string]interface{}{
			"description": description,
			"content": map[string]interface{}{"application/json": map[string]interface{}{
				"schema": map[string]string{"$ref": "#/components/schemas/ErrorResponse"},
				"examples": map[string]interface{}{"error": map[string]interface{}{
					"summary": i18n.Translate(lang, "swagger.error.example"),
					"value":   map[string]interface{}{"ok": false, "error": item.code, "message": message},
				}},
			}},
		}
	}
}

func swaggerUI(w http.ResponseWriter, r *http.Request) {
	writeHTML(w, r, swaggerTemplate, publicTemplateData(w, r))
}

func graphQLUI(w http.ResponseWriter, r *http.Request) {
	writeHTML(w, r, graphQLTemplate, publicTemplateData(w, r))
}

func newGraphQLHandler(store *catalog.Catalog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		schema, schemaErr := buildGraphQLSchema(store, languageFor(r))
		if schemaErr != nil {
			writeError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "GraphQL service is unavailable", nil)
			return
		}
		var input graphQLRouteRequest
		if r.Method == http.MethodGet {
			input.Query = r.URL.Query().Get("query")
			input.OperationName = r.URL.Query().Get("operationName")
			if raw := r.URL.Query().Get("variables"); raw != "" {
				if err := json.Unmarshal([]byte(raw), &input.Variables); err != nil {
					writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "GraphQL variables must be a JSON object", nil)
					return
				}
			}
		} else {
			mediaType, _, mediaTypeErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if mediaTypeErr != nil || mediaType != "application/json" {
				writeError(w, r, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "GraphQL requests must use application/json", nil)
				return
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
			if err := decoder.Decode(&input); err != nil {
				var maxBytesError *http.MaxBytesError
				if errors.As(err, &maxBytesError) {
					writeError(w, r, http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", "Request body exceeds the 1 MiB limit", nil)
					return
				}
				writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "A valid GraphQL request body is required", nil)
				return
			}
		}
		if strings.TrimSpace(input.Query) == "" {
			if r.Method == http.MethodGet {
				writeLocalizedError(w, r, http.StatusBadRequest, "BAD_REQUEST", "graphql.errors.query_required", nil)
				return
			}
			writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "A GraphQL query is required", nil)
			return
		}
		result := graphql.Do(graphql.Params{Schema: schema, RequestString: input.Query, VariableValues: input.Variables, OperationName: input.OperationName})
		if len(result.Errors) > 0 {
			errors := make([]map[string]string, 0, len(result.Errors))
			message := i18n.Translate(languageFor(r), "graphql.errors.query_failed")
			for range result.Errors {
				errors = append(errors, map[string]string{"message": message})
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"errors": errors, "data": result.Data})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"data": result.Data})
	}
}

func buildGraphQLSchema(store *catalog.Catalog, lang string) (graphql.Schema, error) {
	quoteType := graphql.NewObject(graphql.ObjectConfig{
		Name:        "Quote",
		Description: i18n.Translate(lang, "graphql.type_descriptions.quote"),
		Fields: graphql.Fields{
			"id":       &graphql.Field{Type: graphql.NewNonNull(graphql.Int), Description: i18n.Translate(lang, "graphql.field_descriptions.quote_id")},
			"quote":    &graphql.Field{Type: graphql.NewNonNull(graphql.String), Description: i18n.Translate(lang, "graphql.field_descriptions.quote_text")},
			"author":   &graphql.Field{Type: graphql.NewNonNull(graphql.String), Description: i18n.Translate(lang, "graphql.field_descriptions.quote_author")},
			"category": &graphql.Field{Type: graphql.NewNonNull(graphql.String), Description: i18n.Translate(lang, "graphql.field_descriptions.quote_category")},
		},
	})
	categoryType := graphql.NewObject(graphql.ObjectConfig{
		Name:        "Category",
		Description: i18n.Translate(lang, "graphql.type_descriptions.category"),
		Fields: graphql.Fields{
			"name":  &graphql.Field{Type: graphql.NewNonNull(graphql.String), Description: i18n.Translate(lang, "graphql.field_descriptions.category_name")},
			"count": &graphql.Field{Type: graphql.NewNonNull(graphql.Int), Description: i18n.Translate(lang, "graphql.field_descriptions.category_count")},
		},
	})
	queryType := graphql.NewObject(graphql.ObjectConfig{
		Name:        "Query",
		Description: i18n.Translate(lang, "graphql.type_descriptions.query"),
		Fields: graphql.Fields{
			"quote": &graphql.Field{
				Type:        quoteType,
				Description: i18n.Translate(lang, "graphql.field_descriptions.query_quote"),
				Args:        graphql.FieldConfigArgument{"id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.Int), Description: i18n.Translate(lang, "graphql.argument_descriptions.quote_id")}},
				Resolve: func(p graphql.ResolveParams) (interface{}, error) {
					id, ok := p.Args["id"].(int)
					if !ok {
						return nil, fmt.Errorf("id must be an integer")
					}
					quote, err := store.Get("", id)
					if err != nil {
						return nil, nil
					}
					return quote, nil
				},
			},
			"randomQuote": &graphql.Field{
				Type:        quoteType,
				Description: i18n.Translate(lang, "graphql.field_descriptions.query_random_quote"),
				Args:        graphql.FieldConfigArgument{"category": &graphql.ArgumentConfig{Type: graphql.String, Description: i18n.Translate(lang, "graphql.argument_descriptions.random_quote_category")}},
				Resolve: func(p graphql.ResolveParams) (interface{}, error) {
					category, _ := p.Args["category"].(string)
					return store.Random(category)
				},
			},
			"quotes": &graphql.Field{
				Type:        graphql.NewList(graphql.NewNonNull(quoteType)),
				Description: i18n.Translate(lang, "graphql.field_descriptions.query_quotes"),
				Args: graphql.FieldConfigArgument{
					"category": &graphql.ArgumentConfig{Type: graphql.String, Description: i18n.Translate(lang, "graphql.argument_descriptions.quotes_category")},
					"author":   &graphql.ArgumentConfig{Type: graphql.String, Description: i18n.Translate(lang, "graphql.argument_descriptions.quotes_author")},
					"page":     &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: 1, Description: i18n.Translate(lang, "graphql.argument_descriptions.quotes_page")},
					"limit":    &graphql.ArgumentConfig{Type: graphql.Int, DefaultValue: defaultPageSize, Description: i18n.Translate(lang, "graphql.argument_descriptions.quotes_limit")},
				},
				Resolve: func(p graphql.ResolveParams) (interface{}, error) {
					category, _ := p.Args["category"].(string)
					author, _ := p.Args["author"].(string)
					page, _ := p.Args["page"].(int)
					limit, _ := p.Args["limit"].(int)
					if page < 1 || limit < 1 || limit > maximumPageSize {
						return nil, fmt.Errorf("page must be positive and limit must be between 1 and %d", maximumPageSize)
					}
					quotes, _, err := store.List(category, author, page, limit)
					return quotes, err
				},
			},
			"categories": &graphql.Field{
				Type:        graphql.NewList(graphql.NewNonNull(categoryType)),
				Description: i18n.Translate(lang, "graphql.field_descriptions.query_categories"),
				Resolve: func(p graphql.ResolveParams) (interface{}, error) {
					counts := store.Categories()
					categories := make([]map[string]interface{}, 0, len(catalog.Names()))
					for _, name := range catalog.Names() {
						categories = append(categories, map[string]interface{}{"name": name, "count": counts[name]})
					}
					return categories, nil
				},
			},
		},
	})
	schema, err := graphql.NewSchema(graphql.SchemaConfig{Query: queryType})
	if err != nil {
		return graphql.Schema{}, fmt.Errorf("initialize GraphQL schema: %w", err)
	}
	return schema, nil
}

func negotiateText(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "text/plain") {
			next.ServeHTTP(w, r)
			return
		}
		buffer := newResponseBuffer()
		next.ServeHTTP(buffer, r)
		if buffer.status < 200 || buffer.status >= 300 || !strings.HasPrefix(buffer.header.Get("Content-Type"), "application/json") {
			copyResponse(w, buffer)
			return
		}
		var body struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(buffer.body, &body); err != nil {
			copyResponse(w, buffer)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if len(body.Data) == 0 || string(body.Data) == "null" {
			_, _ = w.Write([]byte("\n"))
			return
		}
		var quotes []catalog.Quote
		if err := json.Unmarshal(body.Data, &quotes); err == nil {
			for _, quote := range quotes {
				writePlainQuote(w, quote)
			}
			return
		}
		var quote catalog.Quote
		if err := json.Unmarshal(body.Data, &quote); err != nil {
			copyResponse(w, buffer)
			return
		}
		writePlainQuote(w, quote)
	})
}

type responseBuffer struct {
	header http.Header
	status int
	body   []byte
}

func newResponseBuffer() *responseBuffer {
	return &responseBuffer{header: make(http.Header)}
}

func (b *responseBuffer) Header() http.Header {
	return b.header
}

func (b *responseBuffer) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *responseBuffer) Write(content []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	b.body = append(b.body, content...)
	return len(content), nil
}

func copyResponse(w http.ResponseWriter, source *responseBuffer) {
	for key, values := range source.header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	status := source.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(source.body)
}

func writePlainQuote(w http.ResponseWriter, quote catalog.Quote) {
	if quote.Author == "" {
		_, _ = fmt.Fprintf(w, "%s\n", quote.Quote)
		return
	}
	_, _ = fmt.Fprintf(w, "%q - %s\n", quote.Quote, quote.Author)
}

func methodGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postRoutes := map[string]struct{}{
			"/api/" + apiVersion + "/server/graphql": {}, "/api/graphql": {},
			"/api/" + apiVersion + "/server/mcp": {}, "/api/mcp": {}, "/mcp": {},
			"/api/" + apiVersion + "/server/preferences":                {},
			"/api/" + apiVersion + "/server/preferences/tokens/primary": {},
			"/server/preferences":                                       {}, "/server/preferences/sync": {}, "/server/consent": {}, "/server/ccpa": {},
			"/server/contact": {}, "/api/" + apiVersion + "/server/contact": {},
			"/server/preferences/token/create": {}, "/server/preferences/token/restore": {},
			"/server/preferences/token/forget": {}, "/server/preferences/token/reveal": {},
			"/server/preferences/token/rotate": {}, "/server/preferences/token/revoke": {},
			"/server/preferences/tokens": {},
		}
		apiTokenPrefix := "/api/" + apiVersion + "/server/preferences/tokens/"
		if strings.HasPrefix(r.URL.Path, apiTokenPrefix) {
			tail := strings.Split(strings.TrimPrefix(r.URL.Path, apiTokenPrefix), "/")
			if len(tail) == 2 && (tail[1] == "reveal" || tail[1] == "rotate") {
				postRoutes[r.URL.Path] = struct{}{}
			}
		}
		webTokenPrefix := "/server/preferences/tokens/"
		if strings.HasPrefix(r.URL.Path, webTokenPrefix) {
			tail := strings.Split(strings.TrimPrefix(r.URL.Path, webTokenPrefix), "/")
			if len(tail) == 2 && (tail[1] == "reveal" || tail[1] == "rotate" || tail[1] == "revoke" || tail[1] == "update") {
				postRoutes[r.URL.Path] = struct{}{}
			}
		}
		allowed := r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
		if r.Method == http.MethodPost {
			_, allowed = postRoutes[r.URL.Path]
		}
		if r.Method == http.MethodDelete {
			allowed = r.URL.Path == "/api/"+apiVersion+"/server/preferences/tokens/primary"
			if strings.HasPrefix(r.URL.Path, apiTokenPrefix) {
				tail := strings.TrimPrefix(r.URL.Path, apiTokenPrefix)
				if tail != "primary" {
					allowed = tail != "" && !strings.Contains(tail, "/")
				}
			}
		}
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, apiTokenPrefix) {
			tail := strings.TrimPrefix(r.URL.Path, apiTokenPrefix)
			allowed = tail != "" && !strings.Contains(tail, "/") && tail != "primary"
		}
		if !allowed {
			w.Header().Set("Allow", "GET, HEAD, POST, PATCH, DELETE, OPTIONS")
			writeRequestError(w, r, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "The requested method is not supported", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type healthResponse struct {
	Project         healthProject      `json:"project"`
	Status          string             `json:"status"`
	DegradedReasons []string           `json:"degraded_reasons,omitempty"`
	PendingRestart  bool               `json:"pending_restart,omitempty"`
	RestartReason   []string           `json:"restart_reason,omitempty"`
	Maintenance     *healthMaintenance `json:"maintenance,omitempty"`
	Version         string             `json:"version"`
	GoVersion       string             `json:"go_version"`
	Build           healthBuild        `json:"build"`
	Uptime          string             `json:"uptime"`
	Mode            string             `json:"mode"`
	Timestamp       time.Time          `json:"timestamp"`
	Features        healthFeatures     `json:"features"`
	Checks          healthChecks       `json:"checks"`
	Stats           healthStats        `json:"stats"`
	Collections     map[string]int     `json:"-"`
	Theme           string             `json:"-"`
	CSRF            string             `json:"-"`
	Lang            string             `json:"-"`
	Dir             string             `json:"-"`
	LanguageName    string             `json:"-"`
}

type healthMaintenance struct {
	Reason      string            `json:"reason"`
	Message     string            `json:"message"`
	Since       time.Time         `json:"since"`
	SelfHealing healthSelfHealing `json:"self_healing"`
}

type healthSelfHealing struct {
	Enabled     bool       `json:"enabled"`
	Exhausted   bool       `json:"exhausted"`
	Attempts    int        `json:"attempts"`
	LastAttempt *time.Time `json:"last_attempt"`
	NextAttempt *time.Time `json:"next_attempt"`
}

type healthProject struct {
	Name        string `json:"name"`
	Tagline     string `json:"tagline"`
	Description string `json:"description"`
}
type healthBuild struct {
	Commit string `json:"commit"`
	Date   string `json:"date"`
}
type healthFeatures struct {
	Tor   healthOverlay `json:"tor"`
	I2P   healthOverlay `json:"i2p"`
	GeoIP bool          `json:"geoip"`
}
type healthOverlay struct {
	Enabled  bool   `json:"enabled"`
	Running  bool   `json:"running"`
	State    string `json:"state"`
	Status   string `json:"status"`
	Hostname string `json:"hostname"`
	Provider string `json:"provider,omitempty"`
}
type healthChecks struct {
	Database  string               `json:"database"`
	Cache     string               `json:"cache"`
	Disk      string               `json:"disk"`
	Scheduler string               `json:"scheduler"`
	Tor       string               `json:"tor,omitempty"`
	I2P       string               `json:"i2p,omitempty"`
	Datasets  []healthDatasetCheck `json:"-"`
}
type healthStats struct {
	RequestsTotal     int64          `json:"requests_total"`
	Requests24h       int64          `json:"requests_24h"`
	ActiveConnections int            `json:"active_connections"`
	TotalQuotes       int64          `json:"total_quotes"`
	Collections       map[string]int `json:"collections"`
}

var processStarted = time.Now()

type requestBucket struct {
	hour  int64
	count int64
}

var requestHealth = struct {
	sync.Mutex
	total       atomic.Int64
	active      atomic.Int64
	buckets     [24]requestBucket
	initialized bool
	lastFlush   time.Time
}{}

func initializeHealthCounters(store *database.Store) {
	requestHealth.Lock()
	defer requestHealth.Unlock()
	if requestHealth.initialized || store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	db, err := store.Read(ctx)
	if err != nil {
		return
	}
	var total int64
	if err := db.QueryRowContext(ctx, store.MapObjectNames(`SELECT requests_total FROM health_stats WHERE id=1`)).Scan(&total); err != nil {
		return
	}
	rows, err := db.QueryContext(ctx, store.MapObjectNames(`SELECT hour,request_count FROM health_request_hours ORDER BY hour DESC LIMIT 24`))
	if err != nil {
		return
	}
	loaded := make([]requestBucket, 0, 24)
	for rows.Next() {
		var bucket requestBucket
		if err := rows.Scan(&bucket.hour, &bucket.count); err != nil {
			_ = rows.Close()
			return
		}
		loaded = append(loaded, bucket)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return
	}
	_ = rows.Close()
	requestHealth.total.Store(total)
	for _, bucket := range loaded {
		requestHealth.buckets[bucket.hour%24] = bucket
	}
	requestHealth.initialized = true
	requestHealth.lastFlush = time.Now()
}

func FlushHealthStats(ctx context.Context, store *database.Store) error {
	return flushHealthStats(ctx, store, true)
}

func flushHealthStats(ctx context.Context, store *database.Store, force bool) error {
	if store == nil {
		return nil
	}
	requestHealth.Lock()
	if !force && !requestHealth.lastFlush.IsZero() && time.Since(requestHealth.lastFlush) < time.Minute {
		requestHealth.Unlock()
		return nil
	}
	total := requestHealth.total.Load()
	buckets := requestHealth.buckets
	err := store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, store.MapObjectNames(`UPDATE health_stats SET requests_total=? WHERE id=1`), total); err != nil {
			return err
		}
		for _, bucket := range buckets {
			if bucket.count == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, store.MapObjectNames(`INSERT INTO health_request_hours(hour,request_count) VALUES(?,?) ON CONFLICT(hour) DO UPDATE SET request_count=excluded.request_count`), bucket.hour, bucket.count); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, store.MapObjectNames(`DELETE FROM health_request_hours WHERE hour < ?`), time.Now().UTC().Unix()/3600-23)
		return err
	})
	if err == nil {
		requestHealth.lastFlush = time.Now()
	}
	requestHealth.Unlock()
	return err
}

func healthRequestMiddleware(next http.Handler, store *database.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestHealth.active.Add(1)
		defer requestHealth.active.Add(-1)
		path := r.URL.Path
		if path != "/server/healthz" && path != "/healthz" && path != "/api/healthz" && path != "/api/v1/server/healthz" && path != "/api/v1/server/healthz.txt" && !strings.HasPrefix(path, "/server/metrics") && !strings.HasPrefix(path, "/metrics") {
			hour := time.Now().UTC().Unix() / 3600
			requestHealth.Lock()
			requestHealth.total.Add(1)
			bucket := &requestHealth.buckets[hour%24]
			if bucket.hour != hour {
				bucket.hour, bucket.count = hour, 0
			}
			bucket.count++
			shouldFlush := time.Since(requestHealth.lastFlush) >= time.Minute
			requestHealth.Unlock()
			if shouldFlush {
				if err := flushHealthStats(context.Background(), store, false); err != nil {
					log.Printf("health stats persistence failed")
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func healthRequestSnapshot() (int64, int64, int) {
	hour := time.Now().UTC().Unix() / 3600
	requestHealth.Lock()
	var recent int64
	for i := range requestHealth.buckets {
		if requestHealth.buckets[i].hour > hour-24 && requestHealth.buckets[i].hour <= hour {
			recent += requestHealth.buckets[i].count
		}
	}
	requestHealth.Unlock()
	active := int(requestHealth.active.Load())
	if active < 1 {
		active = 1
	}
	return requestHealth.total.Load(), recent, active
}

func healthStatus(store *catalog.Catalog, version, buildCommit, buildDate string, databaseStore *database.Store, schedulerRunner *scheduler.Scheduler, i2pManager *overlay.I2PManager, torManager *overlay.TorManager, registry *healthRegistry, lang string) healthResponse {
	var maintenance *healthMaintenance
	if info, pending := databaseStore.SchemaMaintenance(); pending {
		var lastAttempt, nextAttempt *time.Time
		if !info.LastAttempt.IsZero() {
			value := info.LastAttempt
			lastAttempt = &value
		}
		if !info.NextAttempt.IsZero() {
			value := info.NextAttempt
			nextAttempt = &value
		}
		maintenance = &healthMaintenance{Reason: info.Reason, Message: info.Message, Since: info.Since, SelfHealing: healthSelfHealing{Enabled: !info.Exhausted, Exhausted: info.Exhausted, Attempts: info.Attempts, LastAttempt: lastAttempt, NextAttempt: nextAttempt}}
	}
	counts := store.Categories()
	total := 0
	for _, count := range counts {
		total += count
	}
	commit := strings.TrimSpace(buildCommit)
	if commit == "" || commit == "unknown" {
		commit = "unknown"
	}
	buildDate = strings.TrimSpace(buildDate)
	if buildDate == "" || buildDate == "N/A" {
		buildDate = "unknown"
	}
	if parsed, err := time.Parse(time.RFC3339, buildDate); err == nil {
		buildDate = parsed.UTC().Truncate(time.Second).Format(time.RFC3339)
	} else {
		buildDate = "unknown"
	}
	dbStatus := "error"
	if databaseStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		if db, err := databaseStore.Read(ctx); err == nil && db.PingContext(ctx) == nil {
			dbStatus = "ok"
		}
		cancel()
	}
	geoEnabled := config.Get().Server.GeoIP.Enabled
	schedulerStatus := "error"
	if schedulerRunner != nil {
		schedulerStatus = schedulerRunner.Health()
	}
	status := "healthy"
	var degradedReasons []string
	if config.LegacyMigrationFailed() {
		degradedReasons = append(degradedReasons, "config_migration_failed")
		status = "degraded"
	}
	if dbStatus != "ok" {
		status = "unhealthy"
	}
	if status == "healthy" && schedulerStatus != "ok" {
		status = "degraded"
	}
	datasetChecks, datasetsDegraded, datasetsUnhealthy := healthDatasetStatus(registry, time.Now())
	if datasetsUnhealthy {
		status = "unhealthy"
	} else if status == "healthy" && datasetsDegraded {
		status = "degraded"
	}
	requestsTotal, requests24h, activeConnections := healthRequestSnapshot()
	torStatus := healthOverlay{State: "disabled", Status: "disabled"}
	if torManager != nil {
		state := torManager.Status()
		torStatus = healthOverlay{Enabled: state.Enabled, Running: state.Running, State: state.State, Status: state.State, Hostname: state.Hostname}
	}
	i2pStatus := healthOverlay{State: "disabled", Status: "disabled", Provider: "none"}
	if i2pManager != nil {
		state := i2pManager.Status()
		i2pStatus = i2pHealthOverlay(state)
	}
	checks := healthChecks{Database: dbStatus, Cache: "ok", Disk: "ok", Scheduler: schedulerStatus, Datasets: datasetChecks}
	if torStatus.Enabled {
		switch torStatus.Status {
		case "starting", "healthy":
			checks.Tor = "ok"
		case "unavailable":
			checks.Tor = "degraded"
			if status == "healthy" {
				status = "degraded"
			}
		}
	}
	if i2pStatus.Enabled {
		switch i2pStatus.Status {
		case "starting", "healthy":
			checks.I2P = "ok"
		case "unavailable":
			checks.I2P = "degraded"
			if status == "healthy" {
				status = "degraded"
			}
		}
	}
	if maintenance != nil {
		status = "maintenance"
		checks.Database = "error"
	}
	return healthResponse{Project: healthProject{Name: i18n.Translate(lang, "project.name"), Tagline: i18n.Translate(lang, "health.project_tagline"), Description: i18n.Translate(lang, "health.project_description")}, Status: status, DegradedReasons: degradedReasons, Maintenance: maintenance, Version: version, GoVersion: runtime.Version(), Build: healthBuild{Commit: commit, Date: buildDate}, Uptime: compactUptime(time.Since(processStarted)), Mode: mode.GetAppModeString(), Timestamp: time.Now().UTC().Truncate(time.Second), Features: healthFeatures{Tor: torStatus, I2P: i2pStatus, GeoIP: geoEnabled}, Checks: checks, Stats: healthStats{RequestsTotal: requestsTotal, Requests24h: requests24h, ActiveConnections: activeConnections, TotalQuotes: int64(total), Collections: counts}, Collections: counts}
}

func schemaMaintenanceMiddleware(next http.Handler, store *database.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, pending := store.SchemaMaintenance()
		if !pending || (info.Reason == "database_migration" && (r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions)) || (info.Reason == "database_connection" && maintenanceHealthPath(r.URL.Path)) {
			next.ServeHTTP(w, r)
			return
		}
		retry := int(time.Until(info.NextAttempt).Seconds())
		if retry < 1 {
			retry = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		w.Header().Set("X-Maintenance-Mode", "true")
		w.Header().Set("X-Maintenance-Reason", info.Reason)
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{OK: false, Error: "MAINTENANCE", Message: "Server is in maintenance mode due to: Database schema upgrade failed", Details: map[string]interface{}{"reason": info.Reason, "self_healing": true}})
	})
}

func maintenanceHealthPath(path string) bool {
	switch path {
	case "/healthz", "/server/healthz", "/api/healthz", "/api/v1/server/healthz", "/api/v1/server/healthz.txt":
		return true
	default:
		return false
	}
}

func i2pHealthOverlay(state overlay.I2PStatus) healthOverlay {
	status := "disabled"
	switch state.State {
	case "starting", "building":
		status = "starting"
	case "running":
		status = "healthy"
	case "error":
		status = "unavailable"
	}
	enabled := state.Enabled && state.State != "no_provider" && state.State != "disabled"
	return healthOverlay{Enabled: enabled, Running: state.Running, State: state.State, Status: status, Hostname: state.Hostname, Provider: string(state.Provider)}
}

func writeHealthText(w http.ResponseWriter, status healthResponse) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprintf(w, "project.name: %s\nproject.tagline: %s\nproject.description: %s\nstatus: %s\nversion: %s\ngo_version: %s\nbuild.commit: %s\nbuild.date: %s\nuptime: %s\nmode: %s\ntimestamp: %s\nfeatures.tor: %s\nfeatures.i2p: %s\nfeatures.geoip: %t\n", status.Project.Name, status.Project.Tagline, status.Project.Description, status.Status, status.Version, status.GoVersion, status.Build.Commit, status.Build.Date, status.Uptime, status.Mode, status.Timestamp.Format(time.RFC3339), status.Features.Tor.Status, status.Features.I2P.Status, status.Features.GeoIP)
	if len(status.DegradedReasons) > 0 {
		_, _ = fmt.Fprintf(w, "degraded_reasons: %s\n", strings.Join(status.DegradedReasons, ", "))
	}
	if status.Features.Tor.Hostname != "" {
		_, _ = fmt.Fprintf(w, "features.tor.address: http://%s\n", status.Features.Tor.Hostname)
	}
	if status.Features.I2P.Hostname != "" {
		_, _ = fmt.Fprintf(w, "features.i2p.address: http://%s\n", status.Features.I2P.Hostname)
	}
	_, _ = fmt.Fprintf(w, "checks.database: %s\nchecks.cache: %s\nchecks.disk: %s\nchecks.scheduler: %s\n", status.Checks.Database, status.Checks.Cache, status.Checks.Disk, status.Checks.Scheduler)
	if status.Checks.Tor != "" {
		_, _ = fmt.Fprintf(w, "checks.tor: %s\n", status.Checks.Tor)
	}
	if status.Checks.I2P != "" {
		_, _ = fmt.Fprintf(w, "checks.i2p: %s\n", status.Checks.I2P)
	}
	for _, check := range status.Checks.Datasets {
		_, _ = fmt.Fprintf(w, "checks.%s: %s\n", check.Key, check.Status)
	}
	_, _ = fmt.Fprintf(w, "stats.requests_total: %d\nstats.requests_24h: %d\nstats.active_connections: %d\nstats.total_quotes: %d\n", status.Stats.RequestsTotal, status.Stats.Requests24h, status.Stats.ActiveConnections, status.Stats.TotalQuotes)
}

func writeFrontendHealthText(w http.ResponseWriter, r *http.Request, status healthResponse, lang string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprintf(w, "%s - %s\n\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n\n%s\n  %s: %s\n  %s: %s\n  %s: %s\n\n%s\n  %s: %s\n  %s: %s\n  %s: %s\n  %s: %s\n",
		status.Project.Name, status.Project.Tagline,
		i18n.Translate(lang, "health.status_label"), i18n.Translate(lang, "health.status."+status.Status),
		i18n.Translate(lang, "health.version"), status.Version,
		i18n.Translate(lang, "health.build_commit"), status.Build.Commit,
		i18n.Translate(lang, "health.build_date"), formatBuildDate(r, status.Build.Date, lang),
		i18n.Translate(lang, "health.go_version"), status.GoVersion,
		i18n.Translate(lang, "health.uptime"), commonformat.Duration(time.Since(processStarted), lang),
		i18n.Translate(lang, "health.mode"), status.Mode,
		i18n.Translate(lang, "health.checked"), formatHealthTimestamp(r, status.Timestamp, lang),
		i18n.Translate(lang, "health.section.features"),
		i18n.Translate(lang, "health.tor"), localizedHealthStatus(lang, status.Features.Tor.Status),
		i18n.Translate(lang, "health.i2p"), localizedHealthStatus(lang, status.Features.I2P.Status),
		i18n.Translate(lang, "health.geoip"), i18n.Translate(lang, "health."+boolStatus(status.Features.GeoIP)),
		i18n.Translate(lang, "health.section.checks"),
		i18n.Translate(lang, "health.check.database"), i18n.Translate(lang, "health.status."+status.Checks.Database),
		i18n.Translate(lang, "health.check.cache"), i18n.Translate(lang, "health.status."+status.Checks.Cache),
		i18n.Translate(lang, "health.check.disk"), i18n.Translate(lang, "health.status."+status.Checks.Disk),
		i18n.Translate(lang, "health.check.scheduler"), i18n.Translate(lang, "health.status."+status.Checks.Scheduler))
	if len(status.DegradedReasons) > 0 {
		_, _ = fmt.Fprintf(w, "\n%s\n", i18n.Translate(lang, "health.degraded_reasons_title"))
		for _, reason := range status.DegradedReasons {
			_, _ = fmt.Fprintf(w, "  - %s\n", i18n.Translate(lang, "health.degraded_reasons."+reason))
		}
	}
	if status.Features.Tor.Hostname != "" {
		_, _ = fmt.Fprintf(w, "\n%s\n  %s: http://%s\n", i18n.Translate(lang, "health.tor_connected"), i18n.Translate(lang, "health.address"), status.Features.Tor.Hostname)
	}
	if status.Features.I2P.Hostname != "" {
		_, _ = fmt.Fprintf(w, "\n%s\n  %s: http://%s\n", i18n.Format(lang, "health.i2p_running", map[string]string{"provider": status.Features.I2P.Provider}), i18n.Translate(lang, "health.address"), status.Features.I2P.Hostname)
	}
	for _, check := range status.Checks.Datasets {
		_, _ = fmt.Fprintf(w, "  %s: %s\n", healthCheckName(lang, check.Key), i18n.Translate(lang, "health.status."+check.Status))
	}
	if len(status.DegradedReasons) > 0 {
		_, _ = fmt.Fprintf(w, "\n%s\n", i18n.Translate(lang, "health.degraded_reasons_title"))
		for _, reason := range status.DegradedReasons {
			_, _ = fmt.Fprintf(w, "  - %s\n", i18n.Translate(lang, "health.degraded_reasons."+reason))
		}
	}
	_, _ = fmt.Fprintf(w, "\n%s\n  %s: %s\n  %s: %s\n  %s: %s\n", i18n.Translate(lang, "health.section.stats"), i18n.Translate(lang, "health.total_requests"), commonformat.Count(status.Stats.RequestsTotal, lang), i18n.Translate(lang, "health.requests_24h"), commonformat.Count(status.Stats.Requests24h, lang), i18n.Translate(lang, "health.active_connections"), commonformat.Count(int64(status.Stats.ActiveConnections), lang))
}

func localizedHealthStatus(lang, status string) string {
	switch status {
	case "connected", "running":
		status = "healthy"
	case "unavailable":
		status = "error"
	}
	return i18n.Translate(lang, "health.status."+status)
}

func boolStatus(value bool) string {
	if value {
		return "enabled"
	}
	return "disabled"
}

func formatBuildDate(r *http.Request, value, lang string) string {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return i18n.Translate(lang, "health.status.error")
	}
	return formatHealthTimestamp(r, parsed, lang)
}

func healthHTTPStatus(status healthResponse) int {
	if status.Status == "unhealthy" || status.Status == "maintenance" || status.Status == "shutting_down" {
		return http.StatusServiceUnavailable
	}
	return http.StatusOK
}

func healthClass(value string) string {
	switch value {
	case "healthy", "ok":
		return "ok"
	case "degraded", "starting", "restart_required":
		return "warning"
	default:
		return "error"
	}
}

func formatHealthTimestamp(r *http.Request, value time.Time, lang string) string {
	return i18n.FormatTime(r, value, lang)
}

func healthCheckRows(checks healthChecks, lang string) []map[string]string {
	rows := []map[string]string{{"NameKey": "health.check.database", "Status": checks.Database}, {"NameKey": "health.check.cache", "Status": checks.Cache}, {"NameKey": "health.check.disk", "Status": checks.Disk}, {"NameKey": "health.check.scheduler", "Status": checks.Scheduler}}
	if checks.Tor != "" {
		rows = append(rows, map[string]string{"NameKey": "health.check.tor", "Status": checks.Tor})
	}
	if checks.I2P != "" {
		rows = append(rows, map[string]string{"NameKey": "health.check.i2p", "Status": checks.I2P})
	}
	for _, check := range checks.Datasets {
		rows = append(rows, map[string]string{"Name": healthCheckName(lang, check.Key), "NameKey": "", "Status": check.Status})
	}
	return rows
}

func healthCheckName(lang, key string) string {
	translationKey := "health.check." + key
	if translated := i18n.Translate(lang, translationKey); translated != translationKey {
		return translated
	}
	return i18n.Format(lang, "health.check.unknown", map[string]string{"key": key})
}

func compactUptime(value time.Duration) string {
	seconds := int64(value.Seconds())
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	minutes := seconds / 60
	if minutes < 60 {
		return fmt.Sprintf("%dm", minutes)
	}
	hours := minutes / 60
	if hours < 24 {
		if m := minutes % 60; m > 0 {
			return fmt.Sprintf("%dh %dm", hours, m)
		}
		return fmt.Sprintf("%dh", hours)
	}
	days := hours / 24
	if h := hours % 24; h > 0 {
		return fmt.Sprintf("%dd %dh", days, h)
	}
	return fmt.Sprintf("%dd", days)
}
