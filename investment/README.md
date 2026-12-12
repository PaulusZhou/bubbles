# investment — 投资分析系统

决策驱动的个人投研系统。本目录是它唯一的家：**Go 持仓/组合模块 + pi 技能包 + 投资文档**都在这里，和 bubbles 的任务调度、飞书通道等业务代码解耦，可独立演进（后续可整体拆成独立仓库）。

> 边界：系统只做研究与辅助决策，不接券商、不自动交易，最终拍板权在人。

## 职责

| 层 | 内容 |
|---|---|
| 持仓主数据 | `holdings` 表：ticker、名称、市场、数量、成本、状态机（watchlist/validating/pending_decision/holding/falsified/sold）、假设、止损、目标、复核日、决策 ID |
| 决策流程 | 两个主流程 `/持仓决策`（假设兑现追踪）、`/新股决策`（候选→尽调→对抗→拍板），外加复盘与纪律裁判 |
| 研究能力 | 13 个 skill：决策骨架、个股尽调、产业深度、行业/信号监测、复盘、未上市公司分析 |
| 数据通道 | `futuapi`（FutuOpenD）、`mx-data`/`mx-search`，以及 Tavily / ima 等备用工具 |
| 投资文档 | 总体方案、决策台账 `decision-log.md`、投资政策 `policy.yaml`、决策书/假设卡等产出 |

**不负责**：cron 调度、飞书消息通道、agent 运行时、SQLite 连接管理 —— 这些由宿主 bubbles 提供。

## 目录

```
investment/
├── README.md              # 本文件：系统职责/入口/运行/依赖
├── holding.go             # Go package investment：Holding 领域模型
├── service.go             # Go package investment：New 入口 + holdings 表与 CRUD
├── service_test.go        # holdings CRUD 测试
├── policy.yaml            # 投资政策（risk_check.py 机器校验）
├── decision-log.md        # 决策台账
├── install.sh             # 装配 skills/prompts/agents 到 pi 工作区（幂等）
├── create-tasks.sh        # 注册 5 条 bubbles 定时流水线
├── agents/                # pi 角色 agents（scout/analyst/bear/risk/reviewer）
├── prompts/               # /持仓决策 /新股决策 流程模板
├── skills/                # 13 个 pi skill（流程定义 + python 脚本）
└── docs/
    ├── skill-pack.md      # 技能包详解（skill/agent 清单、触发方式、防失误机制）
    └── 总体方案.md         # 个人投资系统总体方案
```

## 对外入口

### Go：唯一入口 `investment.New`

```go
import "github.com/pauluszhou/bubbles/investment"

inv, err := investment.New(db) // db 是宿主已打开的 *sql.DB；自动迁移 holdings 表
```

`investment.Service` 暴露 `ListHoldings` / `GetHolding` / `UpsertHolding` / `DeleteHolding`，以及 `investment.Holding` 类型。
依赖方向是单向的：**bubbles → investment**；`investment` 不 import `internal/...`，因此可整体搬走。

宿主中的适配层（不含业务逻辑）：

| 入口 | 位置 |
|---|---|
| 进程装配 | `cmd/bubblesd/main.go`：`investment.New(s.DB())` + `scheduler.SetInvestment(inv)` |
| IPC | `holding.list/get/upsert/delete`（`internal/daemon/holding.go`，DTO 在 `internal/ipc`） |
| CLI | `bubbles holding list/get/set/rm`（`internal/cli/holding.go`） |
| 飞书 | `/holding` 命令（`internal/feishu/holding.go`） |
| pi 工具 | `bubbles_holding`（`extensions/bubbles-pi/`，走同一组 IPC） |

### 技能包：`install.sh` / `create-tasks.sh`

```bash
cd investment
./install.sh                 # 幂等：同步 skills/agents/prompts 到工作区 .pi/，补 policy/decision-log
./create-tasks.sh --dry-run  # 预览 5 条定时流水线
./create-tasks.sh            # 注册到运行中的 bubblesd
```

## 运行方式

```bash
# 构建（仓库根）
make build          # bin/bubbles + bin/bubblesd

# 只构建/测试投资模块
go build ./investment/
go test ./investment/

# 全量校验（仓库根，CI/PR 用）
make build
make test           # go test ./...
go vet ./...
gofmt -l .          # 应无输出

# 跑起来
bubblesd            # 或 make run / make install
bubbles holding list
```

## 依赖

- Go：标准库 + `github.com/mattn/go-sqlite3`（CGO，需 C 编译器）
- 数据库：与 bubbles 共用 `~/.bubbles/bubbles.db`（WAL）；`holdings` 表由本包迁移
- 运行时：`bubblesd`（定时流水线/飞书/决策落库）、`pi` ≥ 1.3.0（skills/agents/prompts 的执行引擎）
- 脚本：`python3`（skill 脚本）、`pyyaml`（install.sh 读 config）
- 可选密钥（缺失自动降级）：FutuOpenD `127.0.0.1:11111`、`MX_APIKEY`、`~/.web_search_keys.json`
- 知识库根：`INVEST_ROOT`（默认本目录；产出目录按需自动创建）

## 与独立仓库的距离

当前 Go 代码是同一 module 内的独立 package，边界已收敛为「一个 `New` + 四个 CRUD 方法 + 五个适配层」，不依赖 `internal/`。
若后续拆仓库，需要处理：共享 SQLite 句柄（改成独立 DB 或 RPC/IPC）、把 `internal/ipc` 的 holding DTO 一并搬走、`extensions/bubbles-pi` 的 `bubbles_holding` 工具跨仓库分发、以及 CI/发布流水线。详见 PR 描述中的成本估算。
