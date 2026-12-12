package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/channel/types"

	"github.com/pauluszhou/bubbles/internal/config"
	"github.com/pauluszhou/bubbles/internal/daemon"
	"github.com/pauluszhou/bubbles/internal/feishu"
	"github.com/pauluszhou/bubbles/internal/store"
	"github.com/pauluszhou/bubbles/investment"
)

func main() {
	// 加载配置
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	slog.Info("bubblesd starting", "data_dir", cfg.DataDir, "work_dir", cfg.WorkDir, "feishu_app_id", cfg.FeishuAppID, "agent", cfg.Agent, "agent_path", cfg.AgentBinary())

	// 确保数据目录存在
	if err := os.MkdirAll(cfg.DataDir, 0755); err != nil {
		slog.Error("failed to create data dir", "dir", cfg.DataDir, "error", err)
		os.Exit(1)
	}

	// 设置日志：写入日志文件，并保留原始 stderr 副本（控制台 / journald）
	logPath := filepath.Join(cfg.DataDir, "bubblesd.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		slog.Error("failed to open log file", "path", logPath, "error", err)
		os.Exit(1)
	}
	defer logFile.Close()

	// fd 2 指向日志文件：panic / runtime fatal error 的栈回溯只写 fd 2，此前
	// 被 `> /dev/null` 丢弃，进程“无声死亡”无从排查。
	console := redirectStderrTo(logFile)

	var logWriter io.Writer = os.Stderr // fd 2 现在指向日志文件
	if console != nil {
		if cfi, cerr := console.Stat(); cerr == nil {
			if lfi, lerr := logFile.Stat(); lerr == nil && !os.SameFile(cfi, lfi) {
				// 原始 stderr 不是日志文件本身（终端 / journald 管道）时才复制，
				// 避免同一行写两遍
				logWriter = io.MultiWriter(os.Stderr, console)
			}
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(logWriter, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	slog.Info("bubblesd log initialized", "log_file", logPath)

	// 打开数据库
	dbStart := time.Now()
	s, err := store.New(cfg.DBPath())
	if err != nil {
		slog.Error("failed to open database", "path", cfg.DBPath(), "error", err)
		os.Exit(1)
	}
	defer s.Close()
	slog.Info("database opened", "path", cfg.DBPath(), "duration", time.Since(dbStart))

	// 创建调度器
	scheduler := daemon.NewScheduler(s, cfg)

	// 装配投资分析系统（持仓/组合域）：共享同一个 SQLite 句柄，
	// 由 investment 包自行迁移 holdings 表。
	inv, err := investment.New(s.DB())
	if err != nil {
		slog.Error("failed to initialise investment module", "error", err)
		os.Exit(1)
	}
	scheduler.SetInvestment(inv)

	// 如果配置了飞书，启动飞书 Channel
	if cfg.FeishuAppID != "" {
		slog.Info("feishu configuration detected, initializing channel", "app_id", cfg.FeishuAppID)
		fch := feishu.New(cfg)
		if fch != nil {
			fch.SetScheduler(scheduler)

			// 注册 /cron 命令：发送交互式任务卡片
			fch.RegisterCommand("/cron", func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				summaries, err := scheduler.GetAllTaskSummary()
				if err != nil {
					slog.Error("feishu: /cron failed", "error", err)
					_, sendErr := ch.Send(ctx, &types.SendInput{
						ChatID:         msg.ChatID,
						Markdown:       fmt.Sprintf("❌ 查询任务失败: %v", err),
						ReplyMessageID: msg.MessageID,
					})
					return sendErr
				}
				cardJSON, err := feishu.BuildTaskCardJSON(summaries)
				if err != nil {
					slog.Error("feishu: /cron card build failed", "error", err)
					_, sendErr := ch.Send(ctx, &types.SendInput{
						ChatID:         msg.ChatID,
						Markdown:       "❌ 生成卡片失败",
						ReplyMessageID: msg.MessageID,
					})
					return sendErr
				}
				_, sendErr := ch.Send(ctx, &types.SendInput{
					ChatID:         msg.ChatID,
					Card:           cardJSON,
					ReplyMessageID: msg.MessageID,
				})
				return sendErr
			})

			// 注册 /new 命令：创建新会话并切换为活跃会话
			fch.RegisterCommand("/new", func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				trimmed := feishu.StripMentionPrefix(msg.Content)
				name := strings.TrimSpace(strings.TrimPrefix(trimmed, "/new"))
				s := fch.NewSession(msg.ChatID, name)
				_, sendErr := ch.Send(ctx, &types.SendInput{
					ChatID:         msg.ChatID,
					Markdown:       fmt.Sprintf("✅ 已创建并切换到会话: **%s**", s.Name()),
					ReplyMessageID: msg.MessageID,
				})
				return sendErr
			})

			// 注册 /sessions 命令：显示所有会话卡片
			fch.RegisterCommand("/sessions", func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				sessions, activeKey := fch.GetSessions(msg.ChatID)
				cardJSON := feishu.BuildSessionsCard(sessions, activeKey)
				_, sendErr := ch.Send(ctx, &types.SendInput{
					ChatID:         msg.ChatID,
					Card:           cardJSON,
					ReplyMessageID: msg.MessageID,
				})
				return sendErr
			})

			// 注册 /stop 命令：停止当前活跃会话的 agent 流，保留会话 ID 以便下次继续
			fch.RegisterCommand("/stop", func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				err := fch.StopActiveSession(msg.ChatID)
				var reply string
				if err != nil {
					reply = fmt.Sprintf("⚠️ %v", err)
				} else {
					reply = "⏹ 已停止当前任务。下次发消息将自动继续会话。"
				}
				_, sendErr := ch.Send(ctx, &types.SendInput{
					ChatID:         msg.ChatID,
					Markdown:       reply,
					ReplyMessageID: msg.MessageID,
				})
				return sendErr
			})

			// 注册 /refork 命令：列出历史提问，选择后从该问题重新生成回答
			fch.RegisterCommand("/refork", func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				return fch.HandleReforkCommand(ctx, ch, msg)
			})

			// 注册 /holding 命令：查看与修改持仓（投资分析模块持仓库）
			holdingHandler := func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				return feishu.HandleHoldingCommand(ctx, ch, msg, inv)
			}
			fch.RegisterCommand("/holding", holdingHandler)

			// 注册 /cron-new 命令：发送创建任务的表单卡片
			fch.RegisterCommand("/cron-new", func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				cardJSON := feishu.BuildNewTaskCardJSON()
				_, sendErr := ch.Send(ctx, &types.SendInput{
					ChatID:         msg.ChatID,
					Card:           cardJSON,
					ReplyMessageID: msg.MessageID,
				})
				return sendErr
			})

			// 注册 /help 命令：显示所有支持的命令及使用说明
			fch.RegisterCommand("/help", func(ctx context.Context, ch types.Channel, msg *types.NormalizedMessage) error {
				helpText := "📖 **Bubbles 命令帮助**\n\n" +
					"以下是所有支持的命令：\n\n" +
					"**会话管理**\n" +
					"• /new [名称] — 创建新会话并切换到该会话。可选指定会话名称，如 /new 代码审查\n" +
					"• /sessions — 查看所有会话列表，可切换或关闭会话\n" +
					"• /stop — 停止当前会话正在进行的任务，保留会话以便继续\n" +
					"• /refork — 列出历史提问，选择一个从那里重新生成回答\n\n" +
					"**任务管理**\n" +
					"• /cron — 查看所有定时任务列表，支持暂停、恢复、删除操作\n" +
					"• /cron-new — 创建新的定时任务，通过表单设置频率和任务描述\n\n" +
					"**持仓管理**\n" +
					"• /holding — 查看持仓列表；/holding 显示/新增/修改/删除 — 管理持仓（详见 /holding 帮助）\n\n" +
					"**其他**\n" +
					"• /help — 显示此帮助信息\n\n" +
					"---\n" +
					"💡 **使用提示**\n" +
					"• 直接发送消息即可与 AI 助手对话\n" +
					"• 最终回复卡片的 🔄 重新回答 按钮可重新生成当前回答\n" +
					"• 群聊中需要 @机器人 才能触发命令\n" +
					"• 会话空闲超过 60 分钟会自动清理"
				_, sendErr := ch.Send(ctx, &types.SendInput{
					ChatID:         msg.ChatID,
					Markdown:       helpText,
					ReplyMessageID: msg.MessageID,
				})
				return sendErr
			})
			feishuStart := time.Now()
			if err := fch.Start(context.Background()); err != nil {
				slog.Error("failed to start feishu channel",
					"app_id", cfg.FeishuAppID,
					"duration", time.Since(feishuStart),
					"error", err,
				)
			} else {
				slog.Info("feishu channel started",
					"app_id", cfg.FeishuAppID,
					"duration", time.Since(feishuStart),
				)
				scheduler.SetFeishuStopper(fch)
				scheduler.SetFeishuNotifier(fch)
			}
		} else {
			slog.Warn("feishu channel creation failed despite app_id being set", "app_id", cfg.FeishuAppID)
		}
	} else {
		slog.Info("feishu channel disabled (feishu_app_id not configured)")
	}

	// 创建调度器并运行（阻塞）
	slog.Info("bubblesd entering main loop")
	if err := scheduler.Run(); err != nil {
		slog.Error("scheduler exited with error", "error", err)
		os.Exit(1)
	}
	slog.Info("bubblesd exited cleanly")
}
