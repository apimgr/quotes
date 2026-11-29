package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/database"
)

func TestSchedulerLifecycle(t *testing.T) {
	s := New()
	calls := 0
	s.AddTask("task", time.Hour, func() error { calls++; return nil })
	if got := s.GetTasks(); len(got) != 1 || !got[0].Enabled {
		t.Fatalf("tasks = %#v", got)
	}
	if err := s.RunNow("missing"); err == nil {
		t.Fatal("missing task was accepted")
	}
	if err := s.RunNow("task"); err != nil || calls != 1 {
		t.Fatalf("RunNow: calls=%d err=%v", calls, err)
	}
	s.DisableTask("task")
	if s.GetTasks()[0].Enabled {
		t.Fatal("DisableTask left task enabled")
	}
	s.EnableTask("task")
	if !s.GetTasks()[0].Enabled {
		t.Fatal("EnableTask left task disabled")
	}
	s.RemoveTask("task")
	if got := s.GetTasks(); len(got) != 0 {
		t.Fatalf("RemoveTask left tasks: %#v", got)
	}
	s.Start()
	s.Start()
	s.Stop()
	s.Stop()
}

func TestPersistentTaskLockIsAtomicAndReleasedWithFinish(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "scheduler-lock.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	first, err := NewWithStore(store, "UTC", 0)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewWithStore(store, "UTC", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.RegisterTask("locked", "@every 1h", true, false, 0, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	task := first.tasks["locked"]
	acquired, err := first.updateRunStart(task, time.Time{}, time.Now().Add(time.Hour), "node:one")
	if err != nil || !acquired {
		t.Fatalf("first lock acquisition = %v, %v", acquired, err)
	}
	acquired, err = second.updateRunStart(task, time.Time{}, time.Now().Add(time.Hour), "cli:two")
	if err != nil || acquired {
		t.Fatalf("concurrent lock acquisition = %v, %v; want not acquired", acquired, err)
	}
	task.Timeout = time.Minute
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE scheduler_tasks SET locked_at=? WHERE id='locked'`, time.Now().Add(-20*time.Minute).Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	acquired, err = second.updateRunStart(task, time.Time{}, time.Now().Add(time.Hour), "cli:two")
	if err != nil || !acquired {
		t.Fatalf("stale lock takeover = %v, %v", acquired, err)
	}
	task.LastStatus = "success"
	if err := second.updateRunFinish(task, time.Now().Add(-time.Second), time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var holder sql.NullString
	var lockedAt sql.NullInt64
	if err := read.QueryRow(`SELECT locked_by,locked_at FROM scheduler_tasks WHERE id='locked'`).Scan(&holder, &lockedAt); err != nil {
		t.Fatal(err)
	}
	if holder.Valid || lockedAt.Valid {
		t.Fatalf("finished task retained lock: holder=%v locked_at=%v", holder, lockedAt)
	}
	var interrupted int
	if err := read.QueryRow(`SELECT COUNT(*) FROM scheduler_history WHERE task_id='locked' AND status='interrupted'`).Scan(&interrupted); err != nil {
		t.Fatal(err)
	}
	if interrupted != 1 {
		t.Fatalf("stale run history status count = %d, want 1 interrupted row", interrupted)
	}
}

func TestSchedulerStopMarksRunningTaskInterrupted(t *testing.T) {
	previousWait := shutdownWait
	shutdownWait = 25 * time.Millisecond
	t.Cleanup(func() { shutdownWait = previousWait })
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	s, err := NewWithStore(store, "UTC", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	if err := s.RegisterTask("blocked", "@every 1h", true, false, 0, func() error {
		close(started)
		<-release
		close(finished)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.Start()
	s.mu.RLock()
	task := s.tasks["blocked"]
	s.mu.RUnlock()
	_ = s.launch(task, true, false)
	<-started
	s.Stop()
	if got := s.GetTasks()[0].LastStatus; got != "interrupted" {
		t.Fatalf("task status after shutdown timeout = %q, want interrupted", got)
	}
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var taskStatus, historyStatus string
	if err := read.QueryRow(`SELECT last_status FROM scheduler_tasks WHERE id='blocked'`).Scan(&taskStatus); err != nil {
		t.Fatal(err)
	}
	if err := read.QueryRow(`SELECT status FROM scheduler_history WHERE task_id='blocked' ORDER BY id DESC LIMIT 1`).Scan(&historyStatus); err != nil {
		t.Fatal(err)
	}
	if taskStatus != "interrupted" || historyStatus != "interrupted" {
		t.Fatalf("persisted shutdown states = task %q, history %q", taskStatus, historyStatus)
	}
	close(release)
	<-finished
	s.wg.Wait()
	if got := s.GetTasks()[0].LastStatus; got != "interrupted" {
		t.Fatalf("late task completion changed interrupted status to %q", got)
	}
}

func TestRegisterTaskRecoversInterruptedRunForImmediateRetry(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	now := time.Now().Unix()
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO scheduler_tasks(id,name,enabled,schedule,next_run,last_status) VALUES('abandoned','abandoned',1,'@every 1h',?,'running')`, now+3600); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO scheduler_history(task_id,started_at,status) VALUES('abandoned',?,'running')`, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s, err := NewWithStore(store, "UTC", 0)
	if err != nil {
		t.Fatal(err)
	}
	runs := make(chan struct{}, 1)
	if err := s.RegisterTask("abandoned", "@every 1h", true, false, 0, func() error {
		runs <- struct{}{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task := s.GetTasks()[0]
	if task.LastStatus != "interrupted" || task.NextRun.After(time.Now().Add(time.Second)) {
		t.Fatalf("recovered task state = status %q, next run %s", task.LastStatus, task.NextRun)
	}
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var historyStatus string
	if err := read.QueryRow(`SELECT status FROM scheduler_history WHERE task_id='abandoned' ORDER BY id DESC LIMIT 1`).Scan(&historyStatus); err != nil {
		t.Fatal(err)
	}
	if historyStatus != "interrupted" {
		t.Fatalf("recovered history status = %q, want interrupted", historyStatus)
	}
	s.Start()
	select {
	case <-runs:
	case <-time.After(2 * time.Second):
		t.Fatal("interrupted task was not retried at scheduler startup")
	}
	s.Stop()
}

func TestCronAndTimezoneSchedules(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2026, time.January, 2, 2, 59, 30, 0, location)
	got, err := nextScheduled("0 3 * * *", after, location)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, time.January, 2, 3, 0, 0, 0, location)
	if !got.Equal(want) {
		t.Fatalf("next schedule = %s, want %s", got, want)
	}
	if _, err := nextScheduled("bad cron", after, location); err == nil {
		t.Fatal("invalid cron schedule accepted")
	}
	if _, err := nextScheduled("@every 0s", after, location); err == nil {
		t.Fatal("zero interval accepted")
	}
}

func TestPersistentTaskStateAndRunHistory(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	s, err := NewWithStore(store, "UTC", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := s.RegisterTask("persisted", "@every 1h", true, false, 0, func() error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.RunNow("persisted"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var status string
	var runCount, historyCount int
	if err := read.QueryRow(`SELECT last_status,run_count FROM scheduler_tasks WHERE id='persisted'`).Scan(&status, &runCount); err != nil {
		t.Fatal(err)
	}
	if err := read.QueryRow(`SELECT COUNT(*) FROM scheduler_history WHERE task_id='persisted' AND status='success'`).Scan(&historyCount); err != nil {
		t.Fatal(err)
	}
	if status != "success" || runCount != 1 || historyCount != 1 {
		t.Fatalf("persisted state = status %q, count %d, history %d", status, runCount, historyCount)
	}
	restored, err := NewWithStore(store, "UTC", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.RegisterTask("persisted", "@every 1h", true, false, 0, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if tasks := restored.GetTasks(); len(tasks) != 1 || tasks[0].RunCount != 1 || tasks[0].LastStatus != "success" {
		t.Fatalf("restored tasks = %#v", tasks)
	}
}

func TestProcessingSchedulerCommandsKeepsDatabaseOpen(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})

	scheduler, err := NewWithStore(store, "UTC", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := scheduler.RegisterTask("persistent", "@every 1h", true, false, 0, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO scheduler_commands(task_id,action,created_at) VALUES(?,?,?)`, "persistent", "disable", time.Now().Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	scheduler.processCommands(time.Now())
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := read.PingContext(context.Background()); err != nil {
		t.Fatalf("scheduler command processing closed the shared read pool: %v", err)
	}
	var processed sql.NullInt64
	if err := read.QueryRow(`SELECT processed_at FROM scheduler_commands WHERE task_id='persistent'`).Scan(&processed); err != nil {
		t.Fatal(err)
	}
	if !processed.Valid {
		t.Fatal("scheduler command was not acknowledged")
	}
}

func TestProcessingSchedulerRunCommandPersistsAdmissionFailure(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	s, err := NewWithStore(store, "UTC", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTask("disabled", "@every 1h", true, false, 0, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	s.DisableTask("disabled")
	s.Start()
	t.Cleanup(s.Stop)
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO scheduler_commands(task_id,action,created_at) VALUES(?,?,?)`, "disabled", "run", time.Now().Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.processCommands(time.Now())
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var processed sql.NullInt64
	var message sql.NullString
	if err := read.QueryRow(`SELECT processed_at,error FROM scheduler_commands WHERE task_id='disabled' AND action='run'`).Scan(&processed, &message); err != nil {
		t.Fatal(err)
	}
	if !processed.Valid || !message.Valid || !strings.Contains(message.String, "disabled") {
		t.Fatalf("rejected run command state: processed=%v error=%v", processed, message)
	}
}

func TestProcessingSchedulerRunCommandAcknowledgesAcceptedTask(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	s, err := NewWithStore(store, "UTC", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	if err := s.RegisterTask("persistent", "@every 1h", true, false, 0, func() error {
		close(started)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(s.Stop)
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO scheduler_commands(task_id,action,created_at) VALUES(?,?,?)`, "persistent", "run", time.Now().Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.processCommands(time.Now())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("accepted scheduler run command did not start its task")
	}
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var processed sql.NullInt64
	var message sql.NullString
	if err := read.QueryRow(`SELECT processed_at,error FROM scheduler_commands WHERE task_id='persistent' AND action='run'`).Scan(&processed, &message); err != nil {
		t.Fatal(err)
	}
	if !processed.Valid || message.Valid {
		t.Fatalf("accepted run command state: processed=%v error=%v", processed, message)
	}
	close(release)
	s.Stop()
}

func TestPanickingTaskIsRecordedAsFailure(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	s, err := NewWithStore(store, "UTC", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterTask("panic", "@every 1h", true, false, 0, func() error { panic("broken task") }); err != nil {
		t.Fatal(err)
	}
	err = s.RunNow("panic")
	if err == nil || !strings.Contains(err.Error(), "task panic: broken task") {
		t.Fatalf("panic result = %v", err)
	}
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var status string
	var failures int
	if err := read.QueryRow(`SELECT last_status,fail_count FROM scheduler_tasks WHERE id='panic'`).Scan(&status, &failures); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || failures != 1 {
		t.Fatalf("panic state = %q, failures %d", status, failures)
	}
}

func TestSchedulerDueTaskAndErrors(t *testing.T) {
	s := New()
	s.Start()
	t.Cleanup(s.Stop)
	completed := make(chan struct{}, 1)
	s.AddTask("ok", time.Second, func() error { completed <- struct{}{}; return nil })
	s.AddTask("bad", time.Second, func() error { return errors.New("expected") })
	s.AddTask("disabled", time.Second, func() error { t.Error("disabled task ran"); return nil })
	s.DisableTask("disabled")
	s.mu.Lock()
	for _, task := range s.tasks {
		task.NextRun = time.Now().Add(-time.Second)
	}
	s.mu.Unlock()
	s.runDueTasks(time.Now())
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("due task did not run")
	}
}

func TestParseInterval(t *testing.T) {
	for key, want := range map[string]time.Duration{"minutely": time.Minute, "hourly": time.Hour, "daily": 24 * time.Hour, "weekly": 7 * 24 * time.Hour, "monthly": 30 * 24 * time.Hour, "2h": 2 * time.Hour, "bad": 24 * time.Hour} {
		if got := ParseInterval(key); got != want {
			t.Errorf("ParseInterval(%q) = %s, want %s", key, got, want)
		}
	}
}
