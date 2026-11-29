package metrics

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Config struct {
	ProjectName          string
	Version              string
	Commit               string
	BuildDate            string
	DataDir              string
	Tokens               map[string]string
	AllowUnauthenticated bool
	IncludeSystem        bool
	IncludeRuntime       bool
	LokiMaxEntries       int
	LokiMaxAge           time.Duration
	DurationBuckets      []float64
	SizeBuckets          []float64
}

type Registry struct {
	name     string
	config   Config
	registry *prometheus.Registry
	started  time.Time
	metrics  metricSet
	logs     *logBuffer
	stop     chan struct{}
	stopOnce sync.Once
}

type metricSet struct {
	appInfo, appUptime, appStart prometheus.Collector
	httpRequests                 *prometheus.CounterVec
	httpDuration                 *prometheus.HistogramVec
	httpRequestSize              *prometheus.HistogramVec
	httpResponseSize             *prometheus.HistogramVec
	httpActive                   prometheus.Gauge
	dbQueries                    *prometheus.CounterVec
	dbDuration                   *prometheus.HistogramVec
	dbConnectionsOpen            prometheus.Gauge
	dbConnectionsInUse           prometheus.Gauge
	dbErrors                     *prometheus.CounterVec
	dbBusy                       prometheus.Counter
	dbWriteWait                  prometheus.Histogram
	authAttempts                 *prometheus.CounterVec
	ownerTokens                  *prometheus.GaugeVec
	cacheHits, cacheMisses       *prometheus.CounterVec
	cacheEvictions               *prometheus.CounterVec
	cacheSize, cacheBytes        *prometheus.GaugeVec
	schedulerTotal               *prometheus.CounterVec
	schedulerDuration            *prometheus.HistogramVec
	schedulerRunning             *prometheus.GaugeVec
	schedulerLastRun             *prometheus.GaugeVec
	rateRequests, rateBlocked    *prometheus.CounterVec
	itemsTotal, itemsActive      prometheus.Gauge
	systemCPU, systemMemPercent  prometheus.Gauge
	systemMemUsed, systemMemAll  prometheus.Gauge
	systemDiskPercent            *prometheus.GaugeVec
	systemDiskUsed               *prometheus.GaugeVec
	systemDiskAll                *prometheus.GaugeVec
	goGoroutines, goAlloc        prometheus.Gauge
	goSys                        prometheus.Gauge
	goGCRuns, goGCPause          prometheus.Counter
	torEnabled, torRunning       prometheus.Gauge
	torCircuit                   prometheus.Gauge
	torRequests                  prometheus.Counter
}

type LogEntry struct {
	Timestamp time.Time
	Level     string
	Component string
	Message   string
}

type lokiPayload struct {
	Streams []lokiStream `json:"streams"`
}

type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

type logBuffer struct {
	mu      sync.Mutex
	entries []LogEntry
	limit   int
}

func DefaultConfig(projectName string) Config {
	return Config{
		ProjectName:     projectName,
		IncludeRuntime:  true,
		LokiMaxEntries:  1000,
		LokiMaxAge:      time.Hour,
		DurationBuckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		SizeBuckets:     []float64{100, 1000, 10000, 100000, 1000000, 10000000},
	}
}

func GenerateToken() (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	token := make([]byte, 32)
	for index := 0; index < len(token); {
		var random [64]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", fmt.Errorf("generate metrics token: %w", err)
		}
		for _, value := range random {
			if value >= 248 {
				continue
			}
			token[index] = alphabet[int(value)%len(alphabet)]
			index++
			if index == len(token) {
				break
			}
		}
	}
	return "mtr_" + string(token), nil
}

func New(config Config) (*Registry, error) {
	name := metricName(config.ProjectName)
	if name == "" {
		return nil, errors.New("metrics project name is required")
	}
	if config.LokiMaxEntries <= 0 {
		config.LokiMaxEntries = 1000
	}
	if config.LokiMaxAge <= 0 {
		config.LokiMaxAge = time.Hour
	}
	if len(config.DurationBuckets) == 0 {
		config.DurationBuckets = DefaultConfig(name).DurationBuckets
	}
	if len(config.SizeBuckets) == 0 {
		config.SizeBuckets = DefaultConfig(name).SizeBuckets
	}
	config.DurationBuckets = validBuckets(config.DurationBuckets, DefaultConfig(name).DurationBuckets)
	config.SizeBuckets = validBuckets(config.SizeBuckets, DefaultConfig(name).SizeBuckets)
	reg := prometheus.NewRegistry()
	factory := promauto.With(reg)
	m := metricSet{}
	m.appInfo = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_app_info", Help: "Application build information."}, []string{"version", "commit", "build_date", "go_version"})
	m.appUptime = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_app_uptime_seconds", Help: "Application uptime in seconds."})
	m.appStart = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_app_start_timestamp", Help: "Unix timestamp when the application started."})
	m.httpRequests = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_http_requests_total", Help: "Total HTTP requests."}, []string{"method", "path", "status"})
	m.httpDuration = factory.NewHistogramVec(prometheus.HistogramOpts{Name: name + "_http_request_duration_seconds", Help: "HTTP request duration in seconds.", Buckets: config.DurationBuckets}, []string{"method", "path"})
	m.httpRequestSize = factory.NewHistogramVec(prometheus.HistogramOpts{Name: name + "_http_request_size_bytes", Help: "HTTP request body size in bytes.", Buckets: config.SizeBuckets}, []string{"method", "path"})
	m.httpResponseSize = factory.NewHistogramVec(prometheus.HistogramOpts{Name: name + "_http_response_size_bytes", Help: "HTTP response body size in bytes.", Buckets: config.SizeBuckets}, []string{"method", "path"})
	m.httpActive = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_http_active_requests", Help: "Number of active HTTP requests."})
	m.dbQueries = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_db_queries_total", Help: "Total database queries."}, []string{"operation", "table"})
	m.dbDuration = factory.NewHistogramVec(prometheus.HistogramOpts{Name: name + "_db_query_duration_seconds", Help: "Database query duration in seconds.", Buckets: []float64{0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1}}, []string{"operation", "table"})
	m.dbConnectionsOpen = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_db_connections_open", Help: "Number of open database connections."})
	m.dbConnectionsInUse = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_db_connections_in_use", Help: "Number of database connections in use."})
	m.dbErrors = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_db_errors_total", Help: "Total database errors."}, []string{"operation", "error_type"})
	m.dbBusy = factory.NewCounter(prometheus.CounterOpts{Name: name + "_db_busy_total", Help: "SQLite writes retried after busy or locked errors."})
	m.dbWriteWait = factory.NewHistogram(prometheus.HistogramOpts{Name: name + "_db_write_wait_seconds", Help: "Time waiting for the SQLite write handle and file lock.", Buckets: config.DurationBuckets})
	m.authAttempts = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_auth_attempts_total", Help: "Total authentication attempts."}, []string{"method", "status"})
	m.ownerTokens = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_owner_tokens_active", Help: "Active owner tokens by kind."}, []string{"kind"})
	m.cacheHits = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_cache_hits_total", Help: "Total cache hits."}, []string{"cache"})
	m.cacheMisses = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_cache_misses_total", Help: "Total cache misses."}, []string{"cache"})
	m.cacheEvictions = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_cache_evictions_total", Help: "Total cache evictions."}, []string{"cache"})
	m.cacheSize = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_cache_size", Help: "Current number of cached items."}, []string{"cache"})
	m.cacheBytes = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_cache_bytes", Help: "Current cache size in bytes."}, []string{"cache"})
	m.schedulerTotal = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_scheduler_tasks_total", Help: "Total scheduled task executions."}, []string{"task", "status"})
	m.schedulerDuration = factory.NewHistogramVec(prometheus.HistogramOpts{Name: name + "_scheduler_task_duration_seconds", Help: "Scheduled task duration in seconds.", Buckets: []float64{0.1, 0.5, 1, 5, 10, 30, 60, 300, 600}}, []string{"task"})
	m.schedulerRunning = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_scheduler_tasks_running", Help: "Currently running task instances."}, []string{"task"})
	m.schedulerLastRun = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_scheduler_last_run_timestamp", Help: "Unix timestamp of last task execution."}, []string{"task"})
	m.rateRequests = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_ratelimit_requests_total", Help: "Total rate-limited request decisions."}, []string{"limit", "status"})
	m.rateBlocked = factory.NewCounterVec(prometheus.CounterOpts{Name: name + "_ratelimit_blocked_total", Help: "Requests blocked by rate limiting."}, []string{"limit"})
	m.itemsTotal = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_items_total", Help: "Total quote records in the embedded catalog."})
	m.itemsActive = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_items_active", Help: "Quote records served in the last 24 hours."})
	m.systemCPU = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_system_cpu_usage_percent", Help: "Current system CPU usage percentage."})
	m.systemMemPercent = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_system_memory_usage_percent", Help: "Current system memory usage percentage."})
	m.systemMemUsed = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_system_memory_used_bytes", Help: "Current system memory used in bytes."})
	m.systemMemAll = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_system_memory_total_bytes", Help: "Total system memory in bytes."})
	m.systemDiskPercent = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_system_disk_usage_percent", Help: "Disk usage percentage for the data directory."}, []string{"path"})
	m.systemDiskUsed = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_system_disk_used_bytes", Help: "Disk space used by the data directory."}, []string{"path"})
	m.systemDiskAll = factory.NewGaugeVec(prometheus.GaugeOpts{Name: name + "_system_disk_total_bytes", Help: "Total disk space for the data directory."}, []string{"path"})
	m.goGoroutines = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_go_goroutines", Help: "Current number of goroutines."})
	m.goAlloc = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_go_mem_alloc_bytes", Help: "Bytes allocated and in use by Go."})
	m.goSys = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_go_mem_sys_bytes", Help: "Bytes obtained from the system by Go."})
	m.goGCRuns = factory.NewCounter(prometheus.CounterOpts{Name: name + "_go_gc_runs_total", Help: "Total garbage collection runs."})
	m.goGCPause = factory.NewCounter(prometheus.CounterOpts{Name: name + "_go_gc_pause_total_seconds", Help: "Total time spent in GC pauses."})
	m.torEnabled = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_tor_enabled", Help: "Whether the Tor hidden service is enabled."})
	m.torRunning = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_tor_running", Help: "Whether the Tor process is running."})
	m.torCircuit = factory.NewGauge(prometheus.GaugeOpts{Name: name + "_tor_circuit_established", Help: "Whether a Tor circuit is established."})
	m.torRequests = factory.NewCounter(prometheus.CounterOpts{Name: name + "_tor_requests_total", Help: "Requests served via the Tor hidden service."})

	started := time.Now().UTC()
	m.appInfo.(*prometheus.GaugeVec).WithLabelValues(config.Version, config.Commit, config.BuildDate, runtime.Version()).Set(1)
	m.appStart.(prometheus.Gauge).Set(float64(started.Unix()))
	m.appUptime.(prometheus.Gauge).Set(0)
	m.ownerTokens.WithLabelValues("primary").Set(0)
	m.ownerTokens.WithLabelValues("linked").Set(0)
	registry := &Registry{name: name, config: config, registry: reg, started: started, metrics: m, logs: &logBuffer{limit: config.LokiMaxEntries}, stop: make(chan struct{})}
	go registry.collectRuntime()
	if config.IncludeSystem {
		go registry.collectSystem()
	}
	return registry, nil
}

func (r *Registry) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
}

func metricsLanguage(r *http.Request) string {
	return config.ResolveLanguage(r.URL.Query().Get("lang"), "", r.Header.Get("Accept-Language"))
}

func (r *Registry) Handler(service string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if service != "prometheus" && service != "grafana" && service != "loki" {
			http.Error(w, i18n.Translate(metricsLanguage(req), "errors.api.not_found"), http.StatusNotFound)
			return
		}
		if !r.authorized(req, service) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, i18n.Translate(metricsLanguage(req), "errors.api.unauthorized"), http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		switch service {
		case "prometheus":
			promhttp.HandlerFor(r.registry, promhttp.HandlerOpts{EnableOpenMetrics: false}).ServeHTTP(w, req)
		case "grafana":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(r.dashboard())
		case "loki":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(r.lokiPayload(time.Now().UTC()))
		}
	})
}

func (r *Registry) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		method := safeMethod(req.Method)
		path := normalizePath(req.URL.Path)
		r.metrics.httpActive.Inc()
		defer r.metrics.httpActive.Dec()
		body := &countingReadCloser{ReadCloser: req.Body}
		if req.Body != nil {
			req.Body = body
		}
		wrapped := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(wrapped, req)
		if req.Pattern != "" {
			path = normalizePattern(req.Pattern)
		}
		if path == "" {
			path = "/"
		}
		labels := []string{method, path}
		r.metrics.httpRequests.WithLabelValues(method, path, safeStatus(wrapped.status)).Inc()
		r.metrics.httpDuration.WithLabelValues(labels...).Observe(time.Since(start).Seconds())
		size := body.count
		if req.ContentLength >= 0 {
			size = req.ContentLength
		}
		r.metrics.httpRequestSize.WithLabelValues(labels...).Observe(float64(size))
		r.metrics.httpResponseSize.WithLabelValues(labels...).Observe(float64(wrapped.size))
	})
}

func (r *Registry) RecordDB(operation, table string, elapsed time.Duration, err error) {
	operation = oneOf(strings.ToLower(operation), "select", "insert", "update", "delete")
	table = safeLabel(table, 64)
	r.metrics.dbQueries.WithLabelValues(operation, table).Inc()
	r.metrics.dbDuration.WithLabelValues(operation, table).Observe(elapsed.Seconds())
	if err != nil {
		r.metrics.dbErrors.WithLabelValues(operation, classifyDBError(err)).Inc()
	}
}

func (r *Registry) SetDBConnections(open, inUse int) {
	r.metrics.dbConnectionsOpen.Set(float64(nonnegative(open)))
	r.metrics.dbConnectionsInUse.Set(float64(nonnegative(inUse)))
}

func (r *Registry) RecordDBBusy() { r.metrics.dbBusy.Inc() }
func (r *Registry) ObserveDBWriteWait(wait time.Duration) {
	r.metrics.dbWriteWait.Observe(wait.Seconds())
}

func (r *Registry) RecordAuth(method, status string) {
	r.metrics.authAttempts.WithLabelValues(oneOf(method, "owner_token", "api_token", "operator_token", "cookie", "other"), oneOf(status, "success", "failed")).Inc()
}

func (r *Registry) SetOwnerTokens(primary, linked int) {
	r.metrics.ownerTokens.WithLabelValues("primary").Set(float64(nonnegative(primary)))
	r.metrics.ownerTokens.WithLabelValues("linked").Set(float64(nonnegative(linked)))
}

func (r *Registry) RecordCache(name, outcome string) {
	name = safeLabel(name, 32)
	switch outcome {
	case "hit":
		r.metrics.cacheHits.WithLabelValues(name).Inc()
	case "miss":
		r.metrics.cacheMisses.WithLabelValues(name).Inc()
	case "eviction":
		r.metrics.cacheEvictions.WithLabelValues(name).Inc()
	}
}

func (r *Registry) SetCache(name string, size, bytes int64) {
	name = safeLabel(name, 32)
	r.metrics.cacheSize.WithLabelValues(name).Set(float64(nonnegative64(size)))
	r.metrics.cacheBytes.WithLabelValues(name).Set(float64(nonnegative64(bytes)))
}

func (r *Registry) RecordScheduler(name, status string, duration time.Duration, running bool, lastRun time.Time) {
	name = safeLabel(name, 64)
	status = oneOf(status, "success", "error")
	r.metrics.schedulerTotal.WithLabelValues(name, status).Inc()
	r.metrics.schedulerDuration.WithLabelValues(name).Observe(duration.Seconds())
	if running {
		r.metrics.schedulerRunning.WithLabelValues(name).Set(1)
	} else {
		r.metrics.schedulerRunning.WithLabelValues(name).Set(0)
	}
	if !lastRun.IsZero() {
		r.metrics.schedulerLastRun.WithLabelValues(name).Set(float64(lastRun.Unix()))
	}
}

func (r *Registry) RecordRateLimit(name, status string) {
	name = oneOf(name, "global", "per_ip", "per_user", "per_endpoint")
	status = oneOf(status, "allowed", "limited")
	r.metrics.rateRequests.WithLabelValues(name, status).Inc()
	if status == "limited" {
		r.metrics.rateBlocked.WithLabelValues(name).Inc()
	}
}

func (r *Registry) SetBusinessCounts(total, active int64) {
	r.metrics.itemsTotal.Set(float64(nonnegative64(total)))
	r.metrics.itemsActive.Set(float64(nonnegative64(active)))
}

func (r *Registry) SetTor(enabled, running, circuit bool) {
	r.metrics.torEnabled.Set(boolFloat(enabled))
	r.metrics.torRunning.Set(boolFloat(running))
	r.metrics.torCircuit.Set(boolFloat(circuit))
}

func (r *Registry) RecordTorRequest() { r.metrics.torRequests.Inc() }

func (r *Registry) AddLog(entry LogEntry) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	} else {
		entry.Timestamp = entry.Timestamp.UTC()
	}
	entry.Level = oneOf(strings.ToLower(entry.Level), "debug", "info", "warn", "error")
	entry.Component = safeLabel(entry.Component, 64)
	entry.Message = redact(entry.Message)
	r.logs.add(entry)
}

func (r *Registry) authorized(req *http.Request, service string) bool {
	if r.config.AllowUnauthenticated {
		return true
	}
	token := r.config.Tokens[service]
	if token == "" {
		return false
	}
	header := req.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		return false
	}
	provided := strings.TrimPrefix(header, "Bearer ")
	return len(provided) == len(token) && subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}

func (r *Registry) collectRuntime() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var previous runtime.MemStats
	runtime.ReadMemStats(&previous)
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			if r.config.IncludeRuntime {
				var current runtime.MemStats
				runtime.ReadMemStats(&current)
				r.metrics.goGoroutines.Set(float64(runtime.NumGoroutine()))
				r.metrics.goAlloc.Set(float64(current.Alloc))
				r.metrics.goSys.Set(float64(current.Sys))
				delta := current.NumGC - previous.NumGC
				if delta > 0 {
					r.metrics.goGCRuns.Add(float64(delta))
				}
				pause := current.PauseTotalNs - previous.PauseTotalNs
				if pause > 0 {
					r.metrics.goGCPause.Add(float64(pause) / float64(time.Second))
				}
				previous = current
			}
			r.metrics.appUptime.(prometheus.Gauge).Set(time.Since(r.started).Seconds())
		}
	}
}

func (r *Registry) collectSystem() {
	collector := newSystemCollector(r.config.DataDir, r.metrics)
	collector.collect()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			collector.collect()
		}
	}
}

func (r *Registry) dashboard() map[string]interface{} {
	return map[string]interface{}{
		"title":         r.name + " Metrics",
		"uid":           r.name + "-metrics",
		"schemaVersion": 42,
		"version":       1,
		"refresh":       "30s",
		"templating":    map[string]interface{}{"list": []interface{}{map[string]interface{}{"name": "datasource", "type": "datasource", "query": "prometheus", "current": map[string]interface{}{"selected": true, "text": "Prometheus", "value": "Prometheus"}}}},
		"panels": []interface{}{
			panel(1, "HTTP request rate", "timeseries", "sum(rate("+r.name+"_http_requests_total[5m]))"),
			panel(2, "HTTP error rate", "timeseries", `sum(rate(`+r.name+`_http_requests_total{status=~"5.."}[5m]))`),
			panel(3, "HTTP latency p95", "timeseries", "histogram_quantile(0.95, sum by (le) (rate("+r.name+"_http_request_duration_seconds_bucket[5m])))"),
			panel(4, "Database connections", "timeseries", r.name+"_db_connections_open", r.name+"_db_connections_in_use"),
			panel(5, "Cache hit rate", "timeseries", "sum(rate("+r.name+"_cache_hits_total[5m])) / clamp_min(sum(rate("+r.name+"_cache_hits_total[5m])) + sum(rate("+r.name+"_cache_misses_total[5m])), 1)"),
			panel(6, "Scheduler failures", "timeseries", "sum by (task) (rate("+r.name+`_scheduler_tasks_total{status="error"}[5m]))`),
			panel(7, "System memory usage", "gauge", r.name+"_system_memory_usage_percent"),
			panel(8, "Quote records", "stat", r.name+"_items_total"),
		},
	}
}

func panel(id int, title, panelType string, expressions ...string) map[string]interface{} {
	targets := make([]map[string]interface{}, 0, len(expressions))
	for i, expression := range expressions {
		targets = append(targets, map[string]interface{}{"refId": fmt.Sprintf("%c", 'A'+i), "expr": expression, "datasource": map[string]string{"type": "prometheus", "uid": "${datasource}"}})
	}
	return map[string]interface{}{"id": id, "title": title, "type": panelType, "datasource": map[string]string{"type": "prometheus", "uid": "${datasource}"}, "targets": targets, "gridPos": map[string]int{"h": 8, "w": 12, "x": ((id - 1) % 2) * 12, "y": ((id - 1) / 2) * 8}}
}

func (r *Registry) lokiPayload(now time.Time) lokiPayload {
	entries := r.logs.recent(now.Add(-r.config.LokiMaxAge), r.config.LokiMaxEntries)
	values := make([][2]string, 0, len(entries))
	for _, entry := range entries {
		line, _ := json.Marshal(map[string]string{"level": entry.Level, "component": entry.Component, "message": entry.Message})
		values = append(values, [2]string{fmt.Sprint(entry.Timestamp.UnixNano()), string(line)})
	}
	if values == nil {
		values = make([][2]string, 0)
	}
	return lokiPayload{Streams: []lokiStream{{Stream: map[string]string{"app": r.name}, Values: values}}}
}

func (b *logBuffer) add(entry LogEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = append(b.entries, entry)
	if excess := len(b.entries) - b.limit; excess > 0 {
		copy(b.entries, b.entries[excess:])
		b.entries = b.entries[:b.limit]
	}
}

func (b *logBuffer) recent(since time.Time, limit int) []LogEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	entries := make([]LogEntry, 0, limit)
	for i := len(b.entries) - 1; i >= 0 && len(entries) < limit; i-- {
		if !b.entries[i].Timestamp.Before(since) {
			entries = append(entries, b.entries[i])
		}
	}
	for left, right := 0, len(entries)-1; left < right; left, right = left+1, right-1 {
		entries[left], entries[right] = entries[right], entries[left]
	}
	return entries
}

func metricName(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var result strings.Builder
	for i, ch := range value {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9' && i > 0) || ch == '_' {
			result.WriteRune(ch)
		} else if result.Len() > 0 && result.String()[result.Len()-1] != '_' {
			result.WriteByte('_')
		}
	}
	return strings.Trim(result.String(), "_")
}

func validBuckets(values, fallback []float64) []float64 {
	previous := 0.0
	for _, value := range values {
		if value <= previous {
			return fallback
		}
		previous = value
	}
	if len(values) == 0 {
		return fallback
	}
	return append([]float64(nil), values...)
}

func safeMethod(method string) string {
	method = strings.ToUpper(method)
	for _, allowed := range []string{"GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS", "HEAD"} {
		if method == allowed {
			return method
		}
	}
	return "OTHER"
}

func safeLabel(value string, max int) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) > max {
		value = value[:max]
	}
	for _, ch := range value {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' && ch != '-' {
			return "other"
		}
	}
	if value == "" {
		return "other"
	}
	return value
}

func oneOf(value string, choices ...string) string {
	for _, choice := range choices {
		if value == choice {
			return value
		}
	}
	return "other"
}

func classifyDBError(err error) string {
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "timeout"):
		return "timeout"
	case strings.Contains(message, "constraint"):
		return "constraint"
	case strings.Contains(message, "unique") || strings.Contains(message, "duplicate"):
		return "duplicate"
	case strings.Contains(message, "connection") || strings.Contains(message, "database is closed"):
		return "connection"
	default:
		return "other"
	}
}

var credentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(authorization\s*:\s*)[^\r\n]+`),
	regexp.MustCompile(`(?i)(bearer\s+)[^\s,;]+`),
	regexp.MustCompile(`(?i)((?:password|token|secret|api[_-]?key)\s*[=:]\s*)[^\s,;&]+`),
	regexp.MustCompile(`\bown_[A-Za-z0-9_-]{8,}\b`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
}

func redact(message string) string {
	for i, pattern := range credentialPatterns {
		if i == 3 || i == 4 {
			message = pattern.ReplaceAllString(message, "[redacted]")
			continue
		}
		message = pattern.ReplaceAllString(message, `${1}[redacted]`)
	}
	return message
}

func nonnegative(value int) int {
	if value < 0 {
		return 0
	}
	return value
}
func nonnegative64(value int64) int64 {
	if value < 0 {
		return 0
	}
	return value
}
func boolFloat(value bool) float64 {
	if value {
		return 1
	}
	return 0
}
