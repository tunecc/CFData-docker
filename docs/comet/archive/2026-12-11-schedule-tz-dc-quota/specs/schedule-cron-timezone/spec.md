# 调度 Cron 时区

## Purpose

规定自动调度的 Cron 表达式按固定东八区（Asia/Shanghai，UTC+08:00）解释与计算下次触发，不受进程或容器本地时区影响；并在自动化设置界面展示生效时区，使用户填写的时间与实际执行时间一致。

## Requirements

### Requirement: Cron 固定按东八区解释

调度器 SHALL 使用 `Asia/Shanghai` 时区解析 5 段 Cron 表达式并计算下一次触发时间，MUST NOT 依赖进程的 `time.Local`。当运行环境缺少时区数据、`Asia/Shanghai` 无法加载时，系统 MUST 回退到固定 UTC+08:00 时区并记录日志，MUST NOT 回退到 UTC 或静默改变触发时刻。

Cron 表达式字段、`cron-expression` 配置键与 5 段语法 MUST 保持不变。间隔（分钟）模式 MUST NOT 受本能力影响。Cron 非法时继续按现有行为回退到检测间隔，并保留警告。

### Requirement: 时区前缀校验

调度配置校验 MUST 拒绝以 `TZ=` 或 `CRON_TZ=` 开头的 Cron 表达式，并返回可读错误，说明调度时区固定为东八区。页面与服务端 MUST 给出同一语义的校验结果，MUST NOT 允许表达式覆盖固定时区。

### Requirement: 生效时区与触发时间展示

调度状态 SHALL 返回生效时区标识。自动化设置界面 MUST 显示「东八区 (UTC+08:00)」，并按时区展示下次触发时间与上次触发时间，不随浏览器本地时区改变。Cron 已启用但无法安排下次触发时，界面 MUST 显示明确的未安排状态。

服务端日志中的调度摘要 MUST 使用同一时区标签与同一时区的时间。

### Requirement: 容器默认时区

Docker 镜像 MUST 默认设置 `TZ=Asia/Shanghai`，并继续安装时区数据。应用内的调度时区 MUST 以固定 `Asia/Shanghai` 为准，环境变量只影响进程日志等其他本地时间展示，MUST NOT 作为调度依据。

## 验收映射

本规格的验收项定义在 `brief.md` 的「验收示例」中（A1–A3），分别对应东八区解析与展示、时区前缀校验、容器默认时区。
