package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/database"
)

const checkInterval = time.Second

var shutdownWait = 30 * time.Second

// Task describes one registered recurring job and its persisted execution state.
type Task struct {
	Name               string
	Schedule           string
	Interval           time.Duration
	Func               func() error
	LastRun            time.Time
	NextRun            time.Time
	LastStatus         string
	LastError          string
	RunCount           int64
	FailCount          int64
	Enabled            bool
	RetryOnFail        bool
	RetryDelay         time.Duration
	Timeout            time.Duration
	location           *time.Location
	legacy             bool
	runStarted         time.Time
	recoverInterrupted bool
	runID              uint64
	lockHolder         string
	historyID          int64
}

// Scheduler persists task state and execution history in server.db.
type Scheduler struct {
	tasks         map[string]*Task
	store         *database.Store
	location      *time.Location
	catchUpWindow time.Duration
	stop          chan struct{}
	done          chan struct{}
	running       bool
	stopping      bool
	mu            sync.RWMutex
	wg            sync.WaitGroup
	observer      func(string, string, time.Duration, bool, time.Time)
}

func (s *Scheduler) SetObserver(observer func(string, string, time.Duration, bool, time.Time)) {
	s.mu.Lock()
	s.observer = observer
	s.mu.Unlock()
}

func (s *Scheduler) Health() string {
	if s == nil {
		return "error"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.running {
		return "error"
	}
	for _, task := range s.tasks {
		if task.Enabled && task.LastStatus == "failed" {
			return "error"
		}
	}
	return "ok"
}

// New creates a scheduler without persistence for compatibility with package callers.
// Server applications should use NewWithStore.
func New() *Scheduler { return newScheduler(nil, time.UTC, 0) }

// NewWithStore loads persisted task state and configures the scheduler timezone and catch-up window.
func NewWithStore(store *database.Store, timezone string, catchUpWindow time.Duration) (*Scheduler, error) {
	if store == nil {
		return nil, errors.New("scheduler database is required")
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, fmt.Errorf("load scheduler timezone %q: %w", timezone, err)
	}
	if catchUpWindow < 0 {
		return nil, errors.New("scheduler catch-up window cannot be negative")
	}
	return newScheduler(store, location, catchUpWindow), nil
}

func newScheduler(store *database.Store, location *time.Location, catchUp time.Duration) *Scheduler {
	return &Scheduler{tasks: make(map[string]*Task), store: store, location: location, catchUpWindow: catchUp, stop: make(chan struct{}), done: make(chan struct{})}
}

// RegisterTask adds or updates a named task. Existing state is retained when its schedule is unchanged.
func (s *Scheduler) RegisterTask(name, schedule string, enabled bool, retryOnFail bool, retryDelay time.Duration, fn func() error) error {
	return s.RegisterTaskWithTimeout(name, schedule, enabled, retryOnFail, retryDelay, time.Hour, fn)
}

// RegisterTaskWithTimeout registers a task and sets the timeout used for its distributed lock lease.
func (s *Scheduler) RegisterTaskWithTimeout(name, schedule string, enabled bool, retryOnFail bool, retryDelay, timeout time.Duration, fn func() error) error {
	name = strings.TrimSpace(name)
	schedule = strings.TrimSpace(schedule)
	if name == "" || schedule == "" || fn == nil || timeout <= 0 {
		return errors.New("task name, schedule, positive timeout and function are required")
	}
	location := s.location
	if name == "log_rotation" {
		location = time.UTC
	}
	if _, err := nextScheduled(schedule, time.Now().In(location), location); err != nil {
		return fmt.Errorf("task %s schedule: %w", name, err)
	}
	task := &Task{Name: name, Schedule: schedule, Enabled: enabled, RetryOnFail: retryOnFail, RetryDelay: retryDelay, Timeout: timeout, Func: fn, location: location}
	canPersist := s.store != nil
	if s.store != nil {
		if _, pending := s.store.SchemaMaintenance(); pending {
			canPersist = false
		}
	}
	if s.store != nil {
		ctx := context.Background()
		read, err := s.store.Read(ctx)
		if err != nil {
			if _, pending := s.store.SchemaMaintenance(); pending {
				canPersist = false
			} else {
				return fmt.Errorf("read persisted scheduler task: %w", err)
			}
		}
		if canPersist {
			var last, next sql.NullInt64
			var lockedAt sql.NullInt64
			var lockedBy sql.NullString
			var status, lastError sql.NullString
			var oldSchedule string
			var oldEnabled int
			err = read.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT last_run,next_run,last_status,last_error,run_count,fail_count,schedule,enabled,locked_by,locked_at FROM scheduler_tasks WHERE id=?`), name).Scan(&last, &next, &status, &lastError, &task.RunCount, &task.FailCount, &oldSchedule, &oldEnabled, &lockedBy, &lockedAt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("load scheduler task %s: %w", name, err)
			}
			if err == nil {
				task.Enabled = oldEnabled != 0
				if oldSchedule != schedule {
					task.NextRun = time.Time{}
				}
				if last.Valid {
					task.LastRun = time.Unix(last.Int64, 0).In(task.location)
				}
				if next.Valid {
					task.NextRun = time.Unix(next.Int64, 0).In(task.location)
				}
				if status.Valid {
					task.LastStatus = status.String
				}
				if lastError.Valid {
					task.LastError = lastError.String
				}
				staleLock := !lockedBy.Valid || !lockedAt.Valid || time.Since(time.Unix(lockedAt.Int64, 0)) >= schedulerLease(task.Timeout)
				if status.Valid && status.String == "running" && staleLock {
					task.LastStatus = "interrupted"
					task.LastError = ""
					task.NextRun = time.Now().In(task.location)
					task.recoverInterrupted = true
				}
			}
		}
	}
	if task.NextRun.IsZero() {
		task.NextRun, _ = nextScheduled(schedule, time.Now().In(task.location), task.location)
	}
	if canPersist {
		if err := s.persistRegistration(task); err != nil {
			return err
		}
		task.recoverInterrupted = false
	}
	s.mu.Lock()
	s.tasks[name] = task
	s.mu.Unlock()
	return nil
}

// SyncStore loads persisted scheduler state after startup database recovery.
func (s *Scheduler) SyncStore() error {
	if s == nil || s.store == nil {
		return errors.New("scheduler database is unavailable")
	}
	s.mu.RLock()
	if s.running {
		s.mu.RUnlock()
		return errors.New("scheduler state cannot be synchronized while running")
	}
	tasks := make([]Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		tasks = append(tasks, *task)
	}
	s.mu.RUnlock()
	for _, task := range tasks {
		if err := s.RegisterTaskWithTimeout(task.Name, task.Schedule, task.Enabled, task.RetryOnFail, task.RetryDelay, task.Timeout, task.Func); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scheduler) persistRegistration(task *Task) error {
	err := s.store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(s.store.MapObjectNames(`INSERT INTO scheduler_tasks(id,name,enabled,schedule,last_run,next_run,last_status,last_error,run_count,fail_count) VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,enabled=excluded.enabled,schedule=excluded.schedule,last_run=excluded.last_run,next_run=excluded.next_run,last_status=excluded.last_status,last_error=excluded.last_error,run_count=excluded.run_count,fail_count=excluded.fail_count`), task.Name, task.Name, boolInt(task.Enabled), task.Schedule, nullableUnix(task.LastRun), nullableUnix(task.NextRun), nullString(task.LastStatus), nullString(task.LastError), task.RunCount, task.FailCount)
		if err != nil {
			return fmt.Errorf("persist scheduler task %s: %w", task.Name, err)
		}
		if task.recoverInterrupted {
			now := time.Now().Unix()
			if _, err := tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_history SET finished_at=?,status='interrupted',error=NULL,duration_ms=MAX(0,?-started_at)*1000 WHERE task_id=? AND status='running'`), now, now, task.Name); err != nil {
				return fmt.Errorf("recover interrupted scheduler history for %s: %w", task.Name, err)
			}
		}
		return nil
	})
	return err
}

// AddTask registers a legacy duration-based task.
func (s *Scheduler) AddTask(name string, interval time.Duration, fn func() error) {
	if interval <= 0 {
		return
	}
	task := &Task{Name: name, Schedule: "@every " + interval.String(), Interval: interval, Timeout: time.Hour, Func: fn, NextRun: time.Now().Add(interval), Enabled: true, location: s.location, legacy: true}
	s.mu.Lock()
	s.tasks[name] = task
	s.mu.Unlock()
}

// RemoveTask removes a registered task and its persisted state.
func (s *Scheduler) RemoveTask(name string) {
	s.mu.Lock()
	delete(s.tasks, name)
	s.mu.Unlock()
	if s.store != nil {
		_ = s.store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(s.store.MapObjectNames(`DELETE FROM scheduler_tasks WHERE id=?`), name)
			return err
		})
	}
}

// EnableTask enables a registered task.
func (s *Scheduler) EnableTask(name string) { s.setEnabled(name, true) }

// DisableTask disables a registered task.
func (s *Scheduler) DisableTask(name string) { s.setEnabled(name, false) }

func (s *Scheduler) setEnabled(name string, enabled bool) {
	s.mu.Lock()
	task, ok := s.tasks[name]
	if ok {
		task.Enabled = enabled
	}
	s.mu.Unlock()
	if ok && s.store != nil {
		_ = s.store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_tasks SET enabled=? WHERE id=?`), boolInt(enabled), name)
			return err
		})
	}
}

// Start begins polling and queues eligible missed tasks in their original time order.
func (s *Scheduler) Start() {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	s.running, s.stopping, s.stop, s.done = true, false, make(chan struct{}), make(chan struct{})
	missed := make([]*Task, 0)
	now := time.Now().In(s.location)
	for _, task := range s.tasks {
		if task.Enabled && task.LastStatus == "interrupted" {
			task.NextRun = now
			missed = append(missed, task)
			continue
		}
		if task.Enabled && !task.NextRun.IsZero() && !task.NextRun.After(now) {
			if s.catchUpWindow > 0 && now.Sub(task.NextRun) <= s.catchUpWindow {
				missed = append(missed, task)
			} else if next, err := nextScheduled(task.Schedule, now.In(task.location), task.location); err == nil {
				task.NextRun = next
			}
		}
	}
	sort.Slice(missed, func(i, j int) bool { return missed[i].NextRun.Before(missed[j].NextRun) })
	stop, done := s.stop, s.done
	s.mu.Unlock()
	log.Printf("scheduler started; registered tasks: %s", strings.Join(s.taskNames(), ", "))
	go func() {
		defer close(done)
		for _, task := range missed {
			_ = s.launch(task, true, false)
		}
		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-ticker.C:
				s.processCommands(now)
				s.runDueTasks(now)
			}
		}
	}()
}

func (s *Scheduler) processCommands(now time.Time) {
	if s.store == nil {
		return
	}
	read, err := s.store.Read(context.Background())
	if err != nil {
		log.Printf("scheduler command poll failed: %v", err)
		return
	}
	rows, err := read.QueryContext(context.Background(), s.store.MapObjectNames(`SELECT id,task_id,action FROM scheduler_commands WHERE processed_at IS NULL ORDER BY id LIMIT 32`))
	if err != nil {
		log.Printf("scheduler command query failed: %v", err)
		return
	}
	type command struct {
		id           int64
		task, action string
	}
	commands := make([]command, 0)
	for rows.Next() {
		var item command
		if err := rows.Scan(&item.id, &item.task, &item.action); err != nil {
			_ = rows.Close()
			log.Printf("scheduler command read failed: %v", err)
			return
		}
		commands = append(commands, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		log.Printf("scheduler command read failed: %v", err)
		return
	}
	_ = rows.Close()
	for _, item := range commands {
		var commandErr error
		s.mu.RLock()
		task, exists := s.tasks[item.task]
		s.mu.RUnlock()
		if !exists {
			commandErr = fmt.Errorf("scheduler task %q is not registered", item.task)
		} else {
			switch item.action {
			case "run":
				commandErr = s.launch(task, false, true)
			case "enable":
				s.EnableTask(item.task)
			case "disable":
				s.DisableTask(item.task)
			default:
				commandErr = fmt.Errorf("invalid scheduler action")
			}
		}
		message := ""
		if commandErr != nil {
			message = commandErr.Error()
		}
		if err := s.store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(), s.store.MapObjectNames(`UPDATE scheduler_commands SET processed_at=?,error=? WHERE id=? AND processed_at IS NULL`), now.Unix(), nullString(message), item.id)
			return err
		}); err != nil {
			log.Printf("scheduler command acknowledgement failed: %v", err)
		}
	}
}

// Stop prevents new work and waits for in-flight tasks for at most 30 seconds.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	stop, done := s.stop, s.done
	s.running = false
	s.stopping = true
	close(stop)
	s.mu.Unlock()
	deadline := time.NewTimer(shutdownWait)
	defer deadline.Stop()
	select {
	case <-done:
	case <-deadline.C:
		log.Printf("scheduler shutdown timed out; running tasks will be retried on next start")
		s.interruptRunningTasks()
		return
	}
	wait := make(chan struct{})
	go func() { s.wg.Wait(); close(wait) }()
	select {
	case <-wait:
	case <-deadline.C:
		log.Printf("scheduler shutdown timed out; running tasks will be retried on next start")
		s.interruptRunningTasks()
	}
}

func (s *Scheduler) interruptRunningTasks() {
	now := time.Now().In(s.location)
	type interruptedTask struct {
		task      *Task
		started   time.Time
		lastRun   time.Time
		nextRun   time.Time
		runCount  int64
		failCount int64
	}
	var interrupted []interruptedTask
	s.mu.Lock()
	for _, task := range s.tasks {
		if task.LastStatus != "running" {
			continue
		}
		started := task.runStarted
		task.LastStatus = "interrupted"
		task.LastError = ""
		task.runStarted = time.Time{}
		interrupted = append(interrupted, interruptedTask{task: task, started: started, lastRun: task.LastRun, nextRun: task.NextRun, runCount: task.RunCount, failCount: task.FailCount})
	}
	s.mu.Unlock()

	for _, item := range interrupted {
		duration := now.Sub(item.started)
		if duration < 0 {
			duration = 0
		}
		s.notify(item.task.Name, "interrupted", duration, false, item.lastRun)
		log.Printf("scheduler task %s interrupted during shutdown", item.task.Name)
	}
	if len(interrupted) == 0 || s.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		for _, item := range interrupted {
			duration := now.Sub(item.started)
			if duration < 0 {
				duration = 0
			}
			if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`UPDATE scheduler_history SET finished_at=?,status='interrupted',error=NULL,duration_ms=? WHERE id=? AND status='running'`), now.Unix(), duration.Milliseconds(), item.task.historyID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`UPDATE scheduler_tasks SET last_status='interrupted',last_error=NULL,next_run=?,run_count=?,fail_count=?,locked_by=NULL,locked_at=NULL WHERE id=? AND locked_by=?`), item.nextRun.Unix(), item.runCount, item.failCount, item.task.Name, item.task.lockHolder); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		log.Printf("scheduler interruption state could not be saved: %v", err)
	}
}

func (s *Scheduler) runDueTasks(now time.Time) {
	s.mu.Lock()
	due := make([]*Task, 0)
	for _, task := range s.tasks {
		if task.Enabled && ((task.LastStatus == "running" && task.runStarted.IsZero()) || (!task.NextRun.IsZero() && !now.Before(task.NextRun))) {
			due = append(due, task)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].NextRun.Before(due[j].NextRun) })
	s.mu.Unlock()
	for _, task := range due {
		_ = s.launch(task, false, false)
	}
}

func (s *Scheduler) launch(task *Task, catchUp, force bool) error {
	s.mu.Lock()
	if s.stopping || !s.running {
		s.mu.Unlock()
		return errors.New("scheduler is not running")
	}
	if !task.Enabled {
		s.mu.Unlock()
		return fmt.Errorf("scheduler task %q is disabled", task.Name)
	}
	if task.LastStatus == "running" && !task.runStarted.IsZero() {
		s.mu.Unlock()
		return fmt.Errorf("scheduler task %q is already running", task.Name)
	}
	scheduled := task.NextRun
	if !force && !catchUp && scheduled.After(time.Now().In(task.location)) {
		s.mu.Unlock()
		return nil
	}
	started := time.Now().In(task.location)
	if next, err := nextScheduled(task.Schedule, time.Now().In(task.location), task.location); err == nil {
		task.NextRun = next
	}
	nextRun := task.NextRun
	if s.store != nil {
		host, hostErr := os.Hostname()
		if hostErr != nil {
			log.Printf("scheduler host identity unavailable: %v", hostErr)
			host = "unknown"
		}
		acquired, err := s.updateRunStart(task, scheduled, nextRun, "node:"+host+":"+strconv.Itoa(os.Getpid()))
		if err != nil || !acquired {
			s.mu.Unlock()
			if err != nil {
				return fmt.Errorf("acquire scheduler task %s lock: %w", task.Name, err)
			}
			return fmt.Errorf("scheduler task %q is locked by another run", task.Name)
		}
	}
	task.LastStatus = "running"
	task.LastError = ""
	task.runStarted = started
	task.runID++
	runID := task.runID
	lastRun := task.LastRun
	s.wg.Add(1)
	s.mu.Unlock()
	s.notify(task.Name, "running", 0, true, lastRun)
	go func() {
		defer s.wg.Done()
		err := invoke(task.Func)
		finished := time.Now().In(task.location)
		status := "success"
		message := ""
		if err != nil {
			status, message = "failed", err.Error()
		}
		s.mu.Lock()
		if task.LastStatus != "running" || task.runID != runID {
			s.mu.Unlock()
			return
		}
		task.LastRun, task.LastStatus, task.LastError = finished.In(task.location), status, message
		task.runStarted = time.Time{}
		if err != nil {
			task.FailCount++
		} else {
			task.RunCount++
		}
		if err != nil && task.RetryOnFail && task.RetryDelay > 0 {
			task.NextRun = finished.Add(task.RetryDelay)
		}
		s.mu.Unlock()
		s.notify(task.Name, status, finished.Sub(started), false, finished.In(task.location))
		if s.store != nil {
			if persistErr := s.updateRunFinish(task, started, finished, message); persistErr != nil {
				log.Printf("scheduler state update failed for %s: %v", task.Name, persistErr)
			}
		}
		if err != nil {
			log.Printf("scheduler task %s failed: %v", task.Name, err)
		} else {
			log.Printf("scheduler task %s completed", task.Name)
		}
	}()
	return nil
}

func (s *Scheduler) notify(name, status string, duration time.Duration, running bool, last time.Time) {
	s.mu.RLock()
	observer := s.observer
	s.mu.RUnlock()
	if observer != nil {
		observer(name, status, duration, running, last)
	}
}

func invoke(fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("task panic: %v\n%s", recovered, debug.Stack())
		}
	}()
	return fn()
}

func (s *Scheduler) updateRunStart(task *Task, scheduled, next time.Time, holder string) (bool, error) {
	started := time.Now().UTC()
	lease := schedulerLease(task.Timeout)
	acquired := false
	var historyID int64
	err := s.store.Write(context.Background(), func(tx *sql.Tx) error {
		result, err := tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_tasks SET locked_by=?,locked_at=? WHERE id=? AND (locked_by IS NULL OR locked_at < ?)`), holder, started.Unix(), task.Name, started.Add(-lease).Unix())
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return nil
		}
		acquired = true
		if _, err := tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_history SET finished_at=?,status='interrupted',error=NULL WHERE task_id=? AND status='running'`), started.Unix(), task.Name); err != nil {
			return err
		}
		if _, err := tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_tasks SET last_status='interrupted',last_error=NULL WHERE id=? AND last_status='running'`), task.Name); err != nil {
			return err
		}
		inserted, err := tx.Exec(s.store.MapObjectNames(`INSERT INTO scheduler_history(task_id,started_at,status) VALUES(?,?,?)`), task.Name, started.Unix(), "running")
		if err != nil {
			return err
		}
		historyID, err = inserted.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_tasks SET last_status='running',last_error=NULL,next_run=? WHERE id=?`), next.Unix(), task.Name)
		return err
	})
	if err == nil && acquired {
		task.lockHolder = holder
		task.historyID = historyID
	}
	return acquired, err
}

func schedulerLease(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		timeout = time.Hour
	}
	lease := 2 * timeout
	if lease < 10*time.Minute {
		return 10 * time.Minute
	}
	return lease
}

func (s *Scheduler) updateRunFinish(task *Task, started, finished time.Time, message string) error {
	s.mu.RLock()
	status, nextRun, runCount, failCount := task.LastStatus, task.NextRun, task.RunCount, task.FailCount
	s.mu.RUnlock()
	err := s.store.Write(context.Background(), func(tx *sql.Tx) error {
		result, err := tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_tasks SET last_run=?,last_status=?,last_error=?,next_run=?,run_count=?,fail_count=?,locked_by=NULL,locked_at=NULL WHERE id=? AND locked_by=?`), finished.Unix(), status, nullString(message), nextRun.Unix(), runCount, failCount, task.Name, task.lockHolder)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		_, err = tx.Exec(s.store.MapObjectNames(`UPDATE scheduler_history SET finished_at=?,status=?,error=?,duration_ms=? WHERE id=? AND status='running'`), finished.Unix(), status, nullString(message), finished.Sub(started).Milliseconds(), task.historyID)
		return err
	})
	if err == nil {
		task.lockHolder = ""
		task.historyID = 0
	}
	return err
}

// RunNow executes a task immediately and returns its completed result.
func (s *Scheduler) RunNow(name string) error {
	s.mu.RLock()
	task, ok := s.tasks[name]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("scheduler task %q not found", name)
	}
	s.mu.Lock()
	stopping := s.stopping
	if stopping || !task.Enabled || (task.LastStatus == "running" && !task.runStarted.IsZero()) {
		s.mu.Unlock()
		if stopping {
			return errors.New("scheduler is stopping")
		}
		if !task.Enabled {
			return fmt.Errorf("scheduler task %q is disabled", name)
		}
		return fmt.Errorf("scheduler task %q is already running", name)
	}
	started, scheduled := time.Now().In(task.location), task.NextRun
	if next, parseErr := nextScheduled(task.Schedule, started, task.location); parseErr == nil {
		task.NextRun = next
	}
	nextRun := task.NextRun
	if s.store != nil {
		acquired, err := s.updateRunStart(task, scheduled, nextRun, "cli:"+strconv.Itoa(os.Getpid()))
		if err != nil || !acquired {
			s.mu.Unlock()
			if err != nil {
				return fmt.Errorf("acquire scheduler task %s lock: %w", name, err)
			}
			return fmt.Errorf("scheduler task %q is locked by another run", name)
		}
	}
	task.LastStatus = "running"
	task.runStarted = started
	task.runID++
	runID := task.runID
	lastRun := task.LastRun
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	s.notify(task.Name, "running", 0, true, lastRun)
	err := invoke(task.Func)
	finished := time.Now().In(task.location)
	status := "success"
	if err != nil {
		status = "failed"
	}
	s.mu.Lock()
	if task.LastStatus != "running" || task.runID != runID {
		s.mu.Unlock()
		return errors.New("scheduler task was interrupted during shutdown")
	}
	task.LastRun, task.LastStatus, task.LastError = finished, status, errorString(err)
	task.runStarted = time.Time{}
	if err != nil {
		task.FailCount++
	} else {
		task.RunCount++
	}
	s.mu.Unlock()
	s.notify(task.Name, status, finished.Sub(started), false, finished)
	if s.store != nil {
		if persistErr := s.updateRunFinish(task, started, finished, errorString(err)); persistErr != nil {
			return persistErr
		}
	}
	return err
}

// GetTasks returns a consistent snapshot of all registered tasks.
func (s *Scheduler) GetTasks() []Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tasks := make([]Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		tasks = append(tasks, *task)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name < tasks[j].Name })
	return tasks
}

func (s *Scheduler) taskNames() []string {
	tasks := s.GetTasks()
	names := make([]string, len(tasks))
	for i := range tasks {
		names[i] = tasks[i].Name
	}
	return names
}

// ParseInterval parses named intervals and Go duration strings.
func ParseInterval(value string) time.Duration {
	switch value {
	case "minutely":
		return time.Minute
	case "hourly":
		return time.Hour
	case "daily":
		return 24 * time.Hour
	case "weekly":
		return 7 * 24 * time.Hour
	case "monthly":
		return 30 * 24 * time.Hour
	}
	if duration, err := time.ParseDuration(value); err == nil && duration > 0 {
		return duration
	}
	return 24 * time.Hour
}

func nextScheduled(expression string, after time.Time, location *time.Location) (time.Time, error) {
	if location == nil {
		location = time.UTC
	}
	expression = strings.TrimSpace(expression)
	switch expression {
	case "@hourly":
		expression = "0 * * * *"
	case "@daily":
		expression = "0 0 * * *"
	case "@weekly":
		expression = "0 0 * * 0"
	case "@monthly":
		expression = "0 0 1 * *"
	}
	if strings.HasPrefix(expression, "@every ") {
		interval, err := time.ParseDuration(strings.TrimSpace(strings.TrimPrefix(expression, "@every ")))
		if err != nil || interval <= 0 {
			return time.Time{}, errors.New("@every requires a positive duration")
		}
		return after.Add(interval).In(location), nil
	}
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return time.Time{}, errors.New("cron schedule must contain five fields")
	}
	sets := make([]map[int]bool, 5)
	limits := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}}
	for i, field := range fields {
		set, err := parseField(field, limits[i][0], limits[i][1])
		if err != nil {
			return time.Time{}, fmt.Errorf("field %d: %w", i+1, err)
		}
		sets[i] = set
	}
	probe := after.In(location).Truncate(time.Minute).Add(time.Minute)
	deadline := probe.AddDate(5, 0, 0)
	for probe.Before(deadline) {
		if sets[0][probe.Minute()] && sets[1][probe.Hour()] && sets[2][probe.Day()] && sets[3][int(probe.Month())] && sets[4][int(probe.Weekday())] {
			return probe, nil
		}
		probe = probe.Add(time.Minute)
	}
	return time.Time{}, errors.New("cron schedule has no occurrence within five years")
}

func parseField(field string, min, max int) (map[int]bool, error) {
	set := make(map[int]bool)
	for _, part := range strings.Split(field, ",") {
		base, stepText, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			parsed, err := strconv.Atoi(stepText)
			if err != nil || parsed <= 0 {
				return nil, errors.New("invalid step")
			}
			step = parsed
		}
		start, end := min, max
		if base != "*" {
			if left, right, ok := strings.Cut(base, "-"); ok {
				var err error
				start, err = strconv.Atoi(left)
				if err != nil {
					return nil, errors.New("invalid range")
				}
				end, err = strconv.Atoi(right)
				if err != nil {
					return nil, errors.New("invalid range")
				}
			} else {
				value, err := strconv.Atoi(base)
				if err != nil {
					return nil, errors.New("invalid value")
				}
				start, end = value, value
			}
		}
		if start < min || end > max || start > end {
			return nil, errors.New("value is outside allowed range")
		}
		for value := start; value <= end; value += step {
			set[value] = true
		}
	}
	if len(set) == 0 {
		return nil, errors.New("empty field")
	}
	return set, nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
func nullableUnix(value time.Time) interface{} {
	if value.IsZero() {
		return nil
	}
	return value.Unix()
}
func nullString(value string) interface{} {
	if value == "" {
		return nil
	}
	return value
}
func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
