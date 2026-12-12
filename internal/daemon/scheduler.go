package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/pauluszhou/bubbles/internal/agent"
	"github.com/pauluszhou/bubbles/internal/config"
	"github.com/pauluszhou/bubbles/internal/ipc"
	"github.com/pauluszhou/bubbles/internal/model"
	"github.com/pauluszhou/bubbles/internal/store"
	"github.com/pauluszhou/bubbles/investment"
)

// FeishuStopper is an interface for stopping the Feishu channel during shutdown.
type FeishuStopper interface {
	Stop(ctx context.Context) error
}

// TaskCompletion contains all information about a completed task execution.
type TaskCompletion struct {
	TaskID    string
	TaskName  string
	ExecID    string
	Status    string // "success" or "failed"
	Output    string
	Duration  time.Duration
	StartedAt time.Time
	EndedAt   time.Time
}

// FeishuNotifier is an interface for sending notifications to Feishu.
type FeishuNotifier interface {
	NotifyTaskCompletion(ctx context.Context, completion TaskCompletion) error
	NotifyText(ctx context.Context, chatID, text string) error
}

// TaskSummary holds formatted data for a single task, used by card UIs.
type TaskSummary struct {
	ID        string
	Name      string
	Prompt    string // task description / prompt
	Schedule  string // "" = one-time task
	RunAt     string // formatted, "-" if zero
	NextRunAt string // formatted, "-" if zero
	Status    string
}

// Scheduler manages cron jobs and one-time tasks.
type Scheduler struct {
	cron           *cron.Cron
	store          *store.Store
	executor       *Executor
	ipc            *ipc.Server
	cfg            *config.Config
	started        time.Time
	entryMap       map[string]cron.EntryID // taskID -> cron entry ID
	entryMapMu     sync.RWMutex            // protects entryMap
	quit           chan struct{}           // signals goroutines to stop
	feishuStopper  FeishuStopper
	feishuNotifier FeishuNotifier
	investment     *investment.Service // optional investment analysis module
}

// cronParser 同时接受标准 5 段 cron（分 时 日 月 周）和带秒的 6 段 cron
// （秒 分 时 日 月 周），如 "0 9 * * *" 与 "0 */1 9-15 * * 1-5"。
var cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour |
	cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// newTaskID 生成按时间排序且带随机后缀的任务 ID，
// 格式 task_YYYYMMDDHHmmss_xxxxxxxx，避免同一秒批量创建任务时主键冲突。
func newTaskID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("task_%s_%02x%02x%02x%02x", time.Now().Format("20060102150405"), b[0], b[1], b[2], b[3])
}

func NewScheduler(s *store.Store, cfg *config.Config) *Scheduler {
	return &Scheduler{
		cron:     cron.New(cron.WithParser(cronParser)), // 5 段或 6 段（带秒）cron
		store:    s,
		executor: NewExecutor(s, cfg),
		cfg:      cfg,
		entryMap: make(map[string]cron.EntryID),
		quit:     make(chan struct{}),
	}
}

// SetFeishuStopper sets the Feishu channel stopper for graceful shutdown.
func (s *Scheduler) SetFeishuStopper(stopper FeishuStopper) {
	s.feishuStopper = stopper
	slog.Info("scheduler: feishu stopper registered")
}

// SetFeishuNotifier sets the notifier for task completion events.
func (s *Scheduler) SetFeishuNotifier(notifier FeishuNotifier) {
	s.feishuNotifier = notifier
	s.executor.SetFeishuNotifier(notifier)
	slog.Info("scheduler: feishu notifier registered")
}

// SetInvestment wires the investment analysis system (holdings domain) into the
// daemon. It is optional: without it the holding.* IPC methods return a clear
// error instead of panicking.
func (s *Scheduler) SetInvestment(inv *investment.Service) {
	s.investment = inv
	slog.Info("scheduler: investment module registered")
}

// Run starts the scheduler and IPC server, blocks until shutdown.
func (s *Scheduler) Run() error {
	dataDir := DefaultDataDir()
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		slog.Error("scheduler: failed to create data dir", "dir", dataDir, "error", err)
		return fmt.Errorf("create data dir: %w", err)
	}
	slog.Info("scheduler: data directory ready", "dir", dataDir)

	// 写 PID 文件
	pid := os.Getpid()
	if err := os.WriteFile(PIDPath(), []byte(fmt.Sprintf("%d", pid)), 0644); err != nil {
		slog.Warn("scheduler: failed to write pid file", "path", PIDPath(), "error", err)
	} else {
		slog.Info("scheduler: pid file written", "path", PIDPath(), "pid", pid)
	}
	defer os.Remove(PIDPath())

	// 启动 IPC server
	s.ipc = ipc.NewServer(SocketPath())
	s.registerHandlers()
	slog.Info("scheduler: ipc handlers registered")

	if err := s.ipc.Listen(); err != nil {
		slog.Error("scheduler: failed to start ipc server", "error", err)
		return fmt.Errorf("start IPC server: %w", err)
	}
	defer s.ipc.Close()
	defer os.Remove(SocketPath())
	slog.Info("scheduler: ipc server started", "socket", SocketPath())

	// 加载已有任务
	tasks, err := s.store.ListActiveTasks()
	if err != nil {
		slog.Error("scheduler: failed to load active tasks", "error", err)
		return fmt.Errorf("load tasks: %w", err)
	}
	for i := range tasks {
		s.scheduleTask(&tasks[i])
	}
	slog.Info("scheduler: active tasks loaded", "count", len(tasks))

	// 启动 cron
	s.cron.Start()
	s.started = time.Now()
	slog.Info("scheduler: cron scheduler started", "tasks_loaded", len(tasks))

	// 设置一次性任务检查器
	go s.checkOneTimeTasks()
	slog.Info("scheduler: one-time task checker started")

	// 等待退出信号
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	sig := waitForShutdownSignal(sigCh)
	slog.Info("scheduler: received shutdown signal", "signal", sig)

	// 优雅关闭
	slog.Info("scheduler: stopping one-time task checker...")
	close(s.quit)
	slog.Info("scheduler: one-time task checker signaled to stop")

	slog.Info("scheduler: stopping cron scheduler...")
	stopCtx := s.cron.Stop()
	<-stopCtx.Done()
	slog.Info("scheduler: cron scheduler stopped")

	// 停止飞书 Channel
	if s.feishuStopper != nil {
		slog.Info("scheduler: stopping feishu channel...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.feishuStopper.Stop(shutdownCtx); err != nil {
			slog.Error("scheduler: failed to stop feishu channel", "error", err)
		} else {
			slog.Info("scheduler: feishu channel stopped")
		}
	}

	slog.Info("scheduler: shutdown complete")
	return nil
}

// waitForShutdownSignal 阻塞直到收到真正的退出信号（SIGTERM / SIGINT）。
//
// SIGHUP 只代表控制终端断开（SSH 网络闪断、终端窗口关闭等）。守护进程不应随之
// 退出：之前 SIGHUP 走 Go 默认动作直接终止进程，日志里连一条记录都没有，事后
// 无法判断死因，所以这里只记日志并继续运行。
func waitForShutdownSignal(sigCh <-chan os.Signal) os.Signal {
	for {
		sig := <-sigCh
		if sig == syscall.SIGHUP {
			slog.Info("scheduler: ignoring SIGHUP (terminal hangup), daemon keeps running")
			continue
		}
		return sig
	}
}

// scheduleTask adds a task to the cron scheduler.
func (s *Scheduler) scheduleTask(t *model.Task) {
	if t.Schedule == "" {
		// 一次性任务，由 checkOneTimeTasks 处理
		return
	}

	schedule := t.Schedule

	entryID, err := s.cron.AddFunc(schedule, func() {
		slog.Info("scheduler: cron job triggered",
			"task_id", t.ID,
			"task_name", t.Name,
			"schedule", schedule,
		)
		if err := s.executor.Run(t.ID); err != nil {
			slog.Error("scheduler: cron job execution dispatch failed",
				"task_id", t.ID,
				"task_name", t.Name,
				"error", err,
			)
		} else {
			slog.Info("scheduler: cron job execution dispatched",
				"task_id", t.ID,
				"task_name", t.Name,
			)
		}
	})

	if err != nil {
		slog.Error("scheduler: failed to add cron entry",
			"task_id", t.ID,
			"schedule", schedule,
			"error", err,
		)
		return
	}

	s.entryMapMu.Lock()
	s.entryMap[t.ID] = entryID
	s.entryMapMu.Unlock()

	// 计算下次执行时间
	sched, err := cronParser.Parse(schedule)
	if err != nil {
		slog.Error("scheduler: failed to parse schedule for next run",
			"task_id", t.ID,
			"schedule", schedule,
			"error", err,
		)
		return
	}
	nextRun := sched.Next(time.Now())
	s.store.UpdateTaskNextRun(t.ID, nextRun)

	slog.Info("scheduler: task scheduled",
		"task_id", t.ID,
		"name", t.Name,
		"schedule", schedule,
		"next_run", nextRun,
		"cron_entry_id", entryID,
	)
}

// checkOneTimeTasks periodically checks for one-time tasks that need to run.
func (s *Scheduler) checkOneTimeTasks() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.quit:
			slog.Info("scheduler: one-time task checker stopped")
			return
		case <-ticker.C:
			tasks, err := s.store.ListActiveTasks()
			if err != nil {
				slog.Error("scheduler: one-time checker failed to list tasks", "error", err)
				continue
			}

			now := time.Now()
			for i := range tasks {
				t := &tasks[i]
				if t.Schedule != "" {
					continue // 跳过 cron 任务
				}
				if t.RunAt.IsZero() {
					continue
				}
				if now.After(t.RunAt) || now.Equal(t.RunAt) {
					slog.Info("scheduler: one-time task triggered",
						"task_id", t.ID,
						"task_name", t.Name,
						"scheduled_at", t.RunAt,
						"delay", now.Sub(t.RunAt).Round(time.Second),
					)
					// Mark as done BEFORE dispatching to prevent re-triggering on next tick.
					// The executor goroutine will still run to completion regardless.
					if err := s.store.UpdateTaskStatus(t.ID, "done"); err != nil {
						slog.Error("scheduler: failed to mark one-time task as done",
							"task_id", t.ID,
							"error", err,
						)
						// Continue anyway — the task will be cleaned up on next cycle
					} else {
						slog.Info("scheduler: one-time task marked as done (prevent re-trigger)",
							"task_id", t.ID,
						)
					}
					if err := s.executor.Run(t.ID); err != nil {
						slog.Error("scheduler: one-time task execution dispatch failed",
							"task_id", t.ID,
							"task_name", t.Name,
							"error", err,
						)
					} else {
						slog.Info("scheduler: one-time task execution dispatched",
							"task_id", t.ID,
							"task_name", t.Name,
						)
					}
				}
			}
		}
	}
}

// removeTask removes a task from the scheduler.
func (s *Scheduler) removeTask(taskID string) {
	s.entryMapMu.Lock()
	defer s.entryMapMu.Unlock()

	if entryID, ok := s.entryMap[taskID]; ok {
		s.cron.Remove(entryID)
		delete(s.entryMap, taskID)
		slog.Info("scheduler: task removed from cron",
			"task_id", taskID,
			"cron_entry_id", entryID,
		)
	} else {
		slog.Debug("scheduler: task was not in cron (one-time task or already removed)",
			"task_id", taskID,
		)
	}
}

// registerHandlers registers all IPC method handlers.
func (s *Scheduler) registerHandlers() {
	s.ipc.Handle(ipc.MethodTaskCreate, s.handleTaskCreate)
	s.ipc.Handle(ipc.MethodTaskList, s.handleTaskList)
	s.ipc.Handle(ipc.MethodTaskGet, s.handleTaskGet)
	s.ipc.Handle(ipc.MethodTaskDelete, s.handleTaskDelete)
	s.ipc.Handle(ipc.MethodTaskPause, s.handleTaskPause)
	s.ipc.Handle(ipc.MethodTaskResume, s.handleTaskResume)
	s.ipc.Handle(ipc.MethodTaskRun, s.handleTaskRun)
	s.ipc.Handle(ipc.MethodTaskLogs, s.handleTaskLogs)
	s.ipc.Handle(ipc.MethodDaemonStatus, s.handleDaemonStatus)
	s.ipc.Handle(ipc.MethodSessionStats, s.handleSessionStats)
	s.ipc.Handle(ipc.MethodSessionExport, s.handleSessionExport)
	s.ipc.Handle(ipc.MethodFeishuNotify, s.handleFeishuNotify)
	s.ipc.Handle(ipc.MethodHoldingList, s.handleHoldingList)
	s.ipc.Handle(ipc.MethodHoldingGet, s.handleHoldingGet)
	s.ipc.Handle(ipc.MethodHoldingUpsert, s.handleHoldingUpsert)
	s.ipc.Handle(ipc.MethodHoldingDelete, s.handleHoldingDelete)
}

func (s *Scheduler) handleTaskCreate(raw json.RawMessage) (interface{}, error) {
	var p ipc.CreateTaskParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: task.create invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	slog.Info("ipc: task.create received",
		"name", p.Name,
		"schedule", p.Schedule,
		"run_at", p.RunAt,
		"prompt_len", len(p.Prompt),
	)

	if p.Schedule != "" {
		if _, err := cronParser.Parse(p.Schedule); err != nil {
			slog.Error("ipc: task.create invalid schedule", "schedule", p.Schedule, "error", err)
			return nil, fmt.Errorf("invalid schedule %q (use 5-field '分 时 日 月 周' or 6-field '秒 分 时 日 月 周'): %w", p.Schedule, err)
		}
	}

	task := &model.Task{
		Name:      p.Name,
		Prompt:    p.Prompt,
		Schedule:  p.Schedule,
		Status:    "active",
		CreatedAt: time.Now(),
	}

	// ID 带随机后缀，同一秒批量创建也不冲突；万一冲突则换后缀重试
	var createErr error
	for i := 0; i < 5; i++ {
		task.ID = newTaskID()
		if createErr = s.store.CreateTask(task); createErr == nil {
			break
		}
		if !strings.Contains(createErr.Error(), "UNIQUE constraint failed") {
			break
		}
		slog.Warn("ipc: task.create id collision, retrying", "task_id", task.ID)
	}

	if p.RunAt != "" {
		// 支持两种格式：YYYY-MM-DDTHH:MM:SS（本地时间）和 RFC3339（带时区）
		runAt, err := time.ParseInLocation("2006-01-02T15:04:05", p.RunAt, time.Local)
		if err != nil {
			// 尝试 RFC3339 格式
			runAt, err = time.Parse(time.RFC3339, p.RunAt)
			if err != nil {
				slog.Error("ipc: task.create invalid run_at", "run_at", p.RunAt, "error", err)
				return nil, fmt.Errorf("invalid run_at format, use YYYY-MM-DDTHH:MM:SS (e.g. '2026-06-13T14:59:00'): %w", err)
			}
		}
		task.RunAt = runAt
		task.NextRunAt = runAt
	}

	if createErr != nil {
		slog.Error("ipc: task.create db error", "task_id", task.ID, "error", createErr)
		return nil, fmt.Errorf("create task: %w", createErr)
	}
	slog.Info("ipc: task.create persisted", "task_id", task.ID, "name", task.Name)

	if task.Schedule != "" {
		s.scheduleTask(task)
		if updated, err := s.store.GetTask(task.ID); err == nil && updated != nil {
			task.NextRunAt = updated.NextRunAt
		}
	}

	nextRun := ""
	if !task.NextRunAt.IsZero() {
		nextRun = task.NextRunAt.Format(time.RFC3339)
	}

	slog.Info("ipc: task.create completed",
		"task_id", task.ID,
		"name", task.Name,
		"status", task.Status,
		"next_run", nextRun,
	)

	return ipc.TaskResult{
		ID:        task.ID,
		Name:      task.Name,
		Status:    task.Status,
		Schedule:  task.Schedule,
		NextRunAt: nextRun,
	}, nil
}

func (s *Scheduler) handleTaskList(json.RawMessage) (interface{}, error) {
	slog.Info("ipc: task.list received")

	tasks, err := s.store.ListTasks()
	if err != nil {
		slog.Error("ipc: task.list db error", "error", err)
		return nil, err
	}

	var results []ipc.TaskResult
	for _, t := range tasks {
		nextRun := ""
		if !t.NextRunAt.IsZero() {
			nextRun = t.NextRunAt.Format(time.RFC3339)
		}
		lastRun := ""
		if !t.LastRunAt.IsZero() {
			lastRun = t.LastRunAt.Format(time.RFC3339)
		}
		results = append(results, ipc.TaskResult{
			ID:        t.ID,
			Name:      t.Name,
			Status:    t.Status,
			Schedule:  t.Schedule,
			NextRunAt: nextRun,
			LastRunAt: lastRun,
		})
	}
	if results == nil {
		results = []ipc.TaskResult{}
	}

	slog.Info("ipc: task.list completed", "count", len(results))
	return results, nil
}

func (s *Scheduler) handleTaskGet(raw json.RawMessage) (interface{}, error) {
	var p ipc.TaskIDParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: task.get invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	slog.Info("ipc: task.get received", "task_id", p.ID)

	t, err := s.store.GetTask(p.ID)
	if err != nil {
		slog.Error("ipc: task.get db error", "task_id", p.ID, "error", err)
		return nil, err
	}
	if t == nil {
		slog.Warn("ipc: task.get not found", "task_id", p.ID)
		return nil, fmt.Errorf("task not found: %s", p.ID)
	}

	slog.Info("ipc: task.get completed", "task_id", t.ID, "name", t.Name, "status", t.Status)
	return ipc.TaskResult{
		ID:        t.ID,
		Name:      t.Name,
		Status:    t.Status,
		Schedule:  t.Schedule,
		NextRunAt: t.NextRunAt.Format(time.RFC3339),
		LastRunAt: t.LastRunAt.Format(time.RFC3339),
	}, nil
}

func (s *Scheduler) handleTaskDelete(raw json.RawMessage) (interface{}, error) {
	var p ipc.TaskIDParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: task.delete invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	slog.Info("ipc: task.delete received", "task_id", p.ID)

	if err := s.DeleteTask(p.ID); err != nil {
		slog.Error("ipc: task.delete failed", "task_id", p.ID, "error", err)
		return nil, err
	}

	slog.Info("ipc: task.delete completed", "task_id", p.ID)
	return map[string]string{"status": "deleted"}, nil
}

func (s *Scheduler) handleTaskPause(raw json.RawMessage) (interface{}, error) {
	var p ipc.TaskIDParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: task.pause invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	slog.Info("ipc: task.pause received", "task_id", p.ID)

	if err := s.PauseTask(p.ID); err != nil {
		slog.Error("ipc: task.pause failed", "task_id", p.ID, "error", err)
		return nil, err
	}

	slog.Info("ipc: task.pause completed", "task_id", p.ID)
	return map[string]string{"status": "paused"}, nil
}

func (s *Scheduler) handleTaskResume(raw json.RawMessage) (interface{}, error) {
	var p ipc.TaskIDParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: task.resume invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	slog.Info("ipc: task.resume received", "task_id", p.ID)

	if err := s.ResumeTask(p.ID); err != nil {
		slog.Error("ipc: task.resume failed", "task_id", p.ID, "error", err)
		return nil, err
	}

	slog.Info("ipc: task.resume completed", "task_id", p.ID)
	return map[string]string{"status": "active"}, nil
}

func (s *Scheduler) handleTaskRun(raw json.RawMessage) (interface{}, error) {
	var p ipc.TaskIDParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: task.run invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	slog.Info("ipc: task.run received", "task_id", p.ID)

	if err := s.executor.Run(p.ID); err != nil {
		slog.Error("ipc: task.run dispatch failed", "task_id", p.ID, "error", err)
		return nil, err
	}

	slog.Info("ipc: task.run dispatched", "task_id", p.ID)
	return map[string]string{"status": "running"}, nil
}

func (s *Scheduler) handleTaskLogs(raw json.RawMessage) (interface{}, error) {
	var p ipc.ListLogsParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: task.logs invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}

	slog.Info("ipc: task.logs received", "task_id", p.TaskID, "last", p.Last)

	if p.Last {
		log, err := s.store.GetLastExecutionLog(p.TaskID)
		if err != nil {
			slog.Error("ipc: task.logs db error", "task_id", p.TaskID, "error", err)
			return nil, err
		}
		if log == nil {
			slog.Info("ipc: task.logs no logs found", "task_id", p.TaskID)
			return []ipc.ExecutionLogResult{}, nil
		}
		return []ipc.ExecutionLogResult{
			{
				ID:        log.ID,
				TaskID:    log.TaskID,
				Output:    log.Output,
				Status:    log.Status,
				StartedAt: log.StartedAt.Format(time.RFC3339),
				EndedAt:   log.EndedAt.Format(time.RFC3339),
			},
		}, nil
	}

	logs, err := s.store.ListExecutionLogs(p.TaskID)
	if err != nil {
		slog.Error("ipc: task.logs db error", "task_id", p.TaskID, "error", err)
		return nil, err
	}

	var results []ipc.ExecutionLogResult
	for _, l := range logs {
		results = append(results, ipc.ExecutionLogResult{
			ID:        l.ID,
			TaskID:    l.TaskID,
			Output:    l.Output,
			Status:    l.Status,
			StartedAt: l.StartedAt.Format(time.RFC3339),
			EndedAt:   l.EndedAt.Format(time.RFC3339),
		})
	}
	if results == nil {
		results = []ipc.ExecutionLogResult{}
	}

	slog.Info("ipc: task.logs completed", "task_id", p.TaskID, "count", len(results))
	return results, nil
}

// GetAllTaskSummary returns structured data for all tasks (active, paused, done).
func (s *Scheduler) GetAllTaskSummary() ([]TaskSummary, error) {
	tasks, err := s.store.ListTasks()
	if err != nil {
		return nil, err
	}

	var summaries []TaskSummary
	for _, t := range tasks {
		name := t.Name
		if name == "" {
			name = t.ID
		}
		summary := TaskSummary{
			ID:     t.ID,
			Name:   name,
			Prompt: t.Prompt,
			Status: t.Status,
		}
		if t.Schedule != "" {
			summary.Schedule = t.Schedule
			if !t.NextRunAt.IsZero() {
				summary.NextRunAt = t.NextRunAt.Format("2006-01-02 15:04")
			}
		} else {
			if !t.RunAt.IsZero() {
				summary.RunAt = t.RunAt.Format("2006-01-02 15:04")
			}
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// PauseTask removes a task from the cron scheduler and marks it as paused.
func (s *Scheduler) PauseTask(taskID string) error {
	s.removeTask(taskID)
	if err := s.store.UpdateTaskStatus(taskID, "paused"); err != nil {
		return err
	}
	slog.Info("scheduler: task paused", "task_id", taskID)
	return nil
}

// ResumeTask marks a task as active and re-schedules it if it's a cron task.
func (s *Scheduler) ResumeTask(taskID string) error {
	if err := s.store.UpdateTaskStatus(taskID, "active"); err != nil {
		return err
	}
	task, err := s.store.GetTask(taskID)
	if err != nil {
		return err
	}
	if task != nil && task.Schedule != "" {
		s.scheduleTask(task)
	}
	slog.Info("scheduler: task resumed", "task_id", taskID)
	return nil
}

// DeleteTask removes a task from the scheduler and deletes it from the database.
func (s *Scheduler) DeleteTask(taskID string) error {
	s.removeTask(taskID)
	if err := s.store.DeleteTask(taskID); err != nil {
		return err
	}
	slog.Info("scheduler: task deleted", "task_id", taskID)
	return nil
}

func (s *Scheduler) handleDaemonStatus(json.RawMessage) (interface{}, error) {
	slog.Info("ipc: daemon.status received")

	running, pid := IsRunning()
	tasks, _ := s.store.ListTasks()
	activeTasks, _ := s.store.ListActiveTasks()

	result := ipc.DaemonStatusResult{
		Running:     running,
		TaskCount:   len(tasks),
		ActiveCount: len(activeTasks),
	}
	if running {
		result.PID = pid
		result.Uptime = time.Since(s.started).Round(time.Second).String()
	}

	slog.Info("ipc: daemon.status completed",
		"running", running,
		"pid", pid,
		"tasks", len(tasks),
		"active", len(activeTasks),
		"uptime", result.Uptime,
	)
	return result, nil
}

// handleSessionStats returns token/cost statistics for a pi session.
func (s *Scheduler) handleSessionStats(raw json.RawMessage) (interface{}, error) {
	var p ipc.SessionParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: session.stats invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	slog.Info("ipc: session.stats received", "session_id", p.SessionID)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stats, err := agent.PiSessionStats(ctx, s.cfg.PiPath, s.cfg.WorkDir, s.cfg.PiModel, p.SessionID)
	if err != nil {
		slog.Error("ipc: session.stats failed", "session_id", p.SessionID, "error", err)
		return nil, err
	}
	return ipc.SessionStatsResult{SessionID: p.SessionID, Stats: stats}, nil
}

// handleSessionExport writes an HTML rendering of a pi session.
func (s *Scheduler) handleSessionExport(raw json.RawMessage) (interface{}, error) {
	var p ipc.SessionParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: session.export invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	slog.Info("ipc: session.export received", "session_id", p.SessionID, "path", p.Path)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	path, err := agent.PiSessionExportHTML(ctx, s.cfg.PiPath, s.cfg.WorkDir, s.cfg.PiModel, p.SessionID, p.Path)
	if err != nil {
		slog.Error("ipc: session.export failed", "session_id", p.SessionID, "error", err)
		return nil, err
	}
	return ipc.SessionExportResult{SessionID: p.SessionID, Path: path}, nil
}

// handleFeishuNotify sends a plain text message to a Feishu chat. Used by the
// bubbles pi extension's feishu_notify tool.
func (s *Scheduler) handleFeishuNotify(raw json.RawMessage) (interface{}, error) {
	var p ipc.FeishuNotifyParams
	if err := json.Unmarshal(raw, &p); err != nil {
		slog.Error("ipc: feishu.notify invalid params", "error", err)
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	if p.Text == "" {
		return nil, fmt.Errorf("text is required")
	}
	slog.Info("ipc: feishu.notify received", "chat_id", p.ChatID, "text_len", len(p.Text))

	if s.feishuNotifier == nil {
		return nil, fmt.Errorf("feishu channel is not configured")
	}
	if err := s.feishuNotifier.NotifyText(context.Background(), p.ChatID, p.Text); err != nil {
		slog.Error("ipc: feishu.notify failed", "error", err)
		return nil, err
	}
	return ipc.FeishuNotifyResult{Delivered: true}, nil
}
