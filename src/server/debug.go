package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"expvar"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/mode"
	"github.com/apimgr/quotes/src/scheduler"
)

type debugDependencies struct {
	cache     database.Cache
	database  *database.Store
	scheduler *scheduler.Scheduler
}

func registerDebugRoutes(mux *RouteRegistry, operatorToken string, dependencies ...debugDependencies) {
	enabled := mode.IsDebugEnabled()
	var dependency debugDependencies
	if len(dependencies) > 0 {
		dependency = dependencies[0]
	}

	debugMux := newRouteRegistry()
	debugMux.HandleFunc("GET /pprof", debugPprofIndex)
	debugMux.HandleFunc("GET /pprof/heap", pprof.Handler("heap").ServeHTTP)
	debugMux.HandleFunc("GET /pprof/goroutine", pprof.Handler("goroutine").ServeHTTP)
	debugMux.HandleFunc("GET /pprof/allocs", pprof.Handler("allocs").ServeHTTP)
	debugMux.HandleFunc("GET /pprof/block", pprof.Handler("block").ServeHTTP)
	debugMux.HandleFunc("GET /pprof/mutex", pprof.Handler("mutex").ServeHTTP)
	debugMux.HandleFunc("GET /pprof/threadcreate", pprof.Handler("threadcreate").ServeHTTP)
	debugMux.HandleFunc("GET /pprof/profile", pprof.Profile)
	debugMux.HandleFunc("GET /pprof/symbol", pprof.Symbol)
	debugMux.HandleFunc("POST /pprof/symbol", pprof.Symbol)
	debugMux.HandleFunc("GET /pprof/trace", pprof.Trace)
	debugMux.HandleFunc("GET /pprof/cmdline", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintln(w, filepath.Base(os.Args[0]))
	})
	debugMux.HandleFunc("GET /vars", debugVars)
	debugMux.HandleFunc("GET /config", debugConfig)
	debugMux.HandleFunc("GET /routes", func(w http.ResponseWriter, _ *http.Request) { debugRoutes(w, mux) })
	debugMux.HandleFunc("GET /cache", func(w http.ResponseWriter, r *http.Request) { debugCache(w, r, dependency.cache) })
	debugMux.HandleFunc("GET /db", func(w http.ResponseWriter, r *http.Request) { debugDatabase(w, r, dependency.database) })
	debugMux.HandleFunc("GET /scheduler", func(w http.ResponseWriter, _ *http.Request) { debugScheduler(w, dependency.scheduler) })
	debugMux.HandleFunc("GET /memory", debugMemory)
	debugMux.HandleFunc("GET /goroutines", debugGoroutines)
	debugMux.HandleFunc("GET /components", componentGalleryPage)
	debugMux.HandleFunc("GET /error500", func(w http.ResponseWriter, r *http.Request) {
		renderLocalizedErrorPage(w, r, http.StatusInternalServerError, "errors.api.title.server_error", "errors.debug.diagnostic_error")
	})
	debugHandler := debugOperatorAuth(operatorToken, http.StripPrefix("/debug", debugMux))
	for _, route := range debugMux.Routes() {
		descriptor := routeDefinition(route.Method, "/debug"+route.Path)
		descriptor.Handler = debugHandler.ServeHTTP
		descriptor.MountCondition = "debug.enabled"
		descriptor.Mounted = enabled
		descriptor.Auth, descriptor.Internal, descriptor.DebugOnly, descriptor.Listed = "operator", true, true, false
		mux.Add(descriptor)
	}
	indexHandler := debugOperatorAuth(operatorToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		debugPprofIndex(w, r)
	}))
	index := routeDefinition(http.MethodGet, "/debug")
	index.Handler, index.MountCondition, index.Mounted = indexHandler.ServeHTTP, "debug.enabled", enabled
	index.Auth, index.Internal, index.DebugOnly, index.Listed = "operator", true, true, false
	mux.Add(index)
}

func debugConfig(w http.ResponseWriter, r *http.Request) {
	body, err := json.Marshal(config.Get())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to read configuration", nil)
		return
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to read configuration", nil)
		return
	}
	writeJSON(w, http.StatusOK, redactDebugConfig(value))
}

func redactDebugConfig(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			name := strings.ToLower(strings.ReplaceAll(key, "_", ""))
			if strings.Contains(name, "password") || strings.Contains(name, "secret") || strings.Contains(name, "credential") || strings.Contains(name, "token") || strings.HasSuffix(name, "key") || strings.HasSuffix(name, "url") {
				typed[key] = "[redacted]"
			} else {
				typed[key] = redactDebugConfig(item)
			}
		}
		return typed
	case []any:
		for index, item := range typed {
			typed[index] = redactDebugConfig(item)
		}
		return typed
	default:
		return value
	}
}

func debugRoutes(w http.ResponseWriter, registry *RouteRegistry) {
	routes := registry.Routes()
	items := make([]map[string]any, 0, len(routes))
	for _, route := range routes {
		items = append(items, map[string]any{
			"method": route.Method, "path": route.Path, "operation_id": route.OperationID,
			"auth": route.Auth, "internal": route.Internal, "debug_only": route.DebugOnly,
			"mounted": route.Mounted, "mount_condition": route.MountCondition,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(items), "routes": items})
}

func debugCache(w http.ResponseWriter, r *http.Request, cache database.Cache) {
	result := map[string]any{"configured": cache != nil, "type": config.Get().Server.Cache.Type}
	if cache != nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := cache.Ping(ctx); err != nil {
			result["status"] = "error"
		} else {
			result["status"] = "ok"
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func debugDatabase(w http.ResponseWriter, r *http.Request, store *database.Store) {
	if store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "status": "unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	db, err := store.Read(ctx)
	if err != nil || db == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": true, "status": "error"})
		return
	}
	stats := db.Stats()
	status := "ok"
	if db.PingContext(ctx) != nil {
		status = "error"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured": true, "status": status, "open_connections": stats.OpenConnections,
		"in_use": stats.InUse, "idle": stats.Idle, "wait_count": stats.WaitCount,
		"wait_duration_ms": stats.WaitDuration.Milliseconds(), "max_idle_closed": stats.MaxIdleClosed,
		"max_lifetime_closed": stats.MaxLifetimeClosed,
	})
}

func debugScheduler(w http.ResponseWriter, schedulerRunner *scheduler.Scheduler) {
	if schedulerRunner == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "tasks": []any{}})
		return
	}
	tasks := schedulerRunner.GetTasks()
	items := make([]map[string]any, 0, len(tasks))
	for _, task := range tasks {
		items = append(items, map[string]any{
			"name": task.Name, "schedule": task.Schedule, "enabled": task.Enabled,
			"last_run": task.LastRun, "next_run": task.NextRun, "last_status": task.LastStatus,
			"run_count": task.RunCount, "fail_count": task.FailCount,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "health": schedulerRunner.Health(), "tasks": items})
}

func debugPprofIndex(w http.ResponseWriter, r *http.Request) {
	request := r.Clone(r.Context())
	urlCopy := *r.URL
	urlCopy.Path = "/debug/pprof/"
	request.URL = &urlCopy
	pprof.Index(w, request)
}

func debugOperatorAuth(token string, next http.Handler) http.Handler {
	configured := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		provided := ""
		if strings.HasPrefix(authorization, "Bearer ") {
			provided = strings.TrimPrefix(authorization, "Bearer ")
		}
		got := sha256.Sum256([]byte(provided))
		if token == "" || subtle.ConstantTimeCompare(got[:], configured[:]) != 1 {
			writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Operator token required", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func debugVars(w http.ResponseWriter, _ *http.Request) {
	values := make(map[string]any)
	expvar.Do(func(value expvar.KeyValue) {
		if value.Key == "cmdline" {
			values[value.Key] = []string{filepath.Base(os.Args[0])}
			return
		}
		raw := []byte(value.Value.String())
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			values[value.Key] = parsed
		} else {
			values[value.Key] = string(raw)
		}
	})
	values["cmdline"] = []string{filepath.Base(os.Args[0])}
	writeJSON(w, http.StatusOK, values)
}

func debugMemory(w http.ResponseWriter, _ *http.Request) {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	writeJSON(w, http.StatusOK, map[string]any{
		"alloc_bytes": memory.Alloc, "total_alloc_bytes": memory.TotalAlloc,
		"sys_bytes": memory.Sys, "heap_objects": memory.HeapObjects,
		"num_gc": memory.NumGC, "goroutines": runtime.NumGoroutine(),
	})
}

func debugGoroutines(w http.ResponseWriter, _ *http.Request) {
	buffer := make([]byte, 1<<20)
	length := runtime.Stack(buffer, true)
	counts := make(map[string]int)
	for _, block := range strings.Split(string(buffer[:length]), "\n\ngoroutine ") {
		lines := strings.Split(block, "\n")
		for _, line := range lines[1:] {
			name := strings.TrimSpace(line)
			if name == "" || strings.HasPrefix(name, "created by ") {
				continue
			}
			if index := strings.IndexByte(name, '('); index >= 0 {
				name = name[:index]
			}
			if name != "" {
				counts[name]++
				break
			}
		}
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprintf(w, "goroutines: %d\n", runtime.NumGoroutine())
	for _, name := range names {
		_, _ = fmt.Fprintf(w, "%d %s\n", counts[name], name)
	}
}
