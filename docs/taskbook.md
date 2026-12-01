# 任务书与系统级定时任务

任务书是带 frontmatter 的 Markdown 文件，描述「什么时候跑」和「跑什么」。
mizar 本身不驻留进程：注册时把任务写入操作系统调度器
（Linux 用户 crontab / Windows 计划任务 schtasks），到点由系统拉起
`mizar -taskbook <文件>` 执行，执行过程与结果落盘后可用内置任务列表查看。

## 目录

```
~/.mizar/taskbooks/<name>.md     # 任务书（可用 -taskbook-dir 覆盖）
~/.mizar/taskruns/<name>/*.json  # 每次运行的记录（状态/耗时/输出/工具过程）
~/.mizar/taskruns/<name>/scheduler.log  # 调度器拉起进程的 stderr/stdout
```

## 任务书格式

```markdown
---
name: daily-report          # 可选，默认取文件名；只允许字母数字与 . _ -
schedule: daily 09:00       # 必填，见下方写法
workdir: ~/work/repo        # 可选，执行前切换目录
model: deepseek-v4-flash    # 可选，覆盖默认模型
enabled: true               # 可选，false 时不参与注册
---
检查昨天的 CI 结果，汇总失败用例，并把报告写到 reports/daily.md。
```

固定正文部分是交给 Agent 的完整任务内容（等同于 `-task`）。

## schedule 写法

| 写法 | 含义 |
|---|---|
| `every 5m` / `every 2h` | 每 5 分钟 / 每 2 小时（分钟间隔需 <60） |
| `daily 09:00` | 每天 09:00 |
| `weekly mon,wed 09:00` | 每周一、三 09:00 |
| `monthly 1 09:00` | 每月 1 日 09:00 |
| `@hourly` `@daily` `@weekly` `@monthly` | 常用简写 |
| `0 9 * * 1-5` | 标准 5 段 cron（仅 Linux 原样支持） |

Windows 计划任务无法表达任意 cron；`every/daily/weekly/monthly` 与常见 cron
（`*/N * * * *`、`M H * * *`、`M H * * D`、`M H D * *`）会自动映射，
其他表达式会在注册时报错。

## 命令

```bash
mizar -tasks                          # 任务书 + 注册状态 + 最近运行
mizar -taskbook-show daily-report     # 某任务的运行记录、输出与工具过程
mizar -taskbook-add daily-report      # 注册到 crontab / schtasks
mizar -taskbook-remove daily-report   # 注销（任务书文件保留）
mizar -taskbook daily-report          # 立即执行一次（与调度器一致，会写记录）
```

会话内也可以：

- 斜杠命令 `/tasks` / `/tasks <name>`
- 内置工具 `task_list`（`{"task":"daily-report"}` 查看单个任务）

## 平台行为

- **Linux**：写入当前用户 crontab，用标记块隔离，不破坏其他条目：
  ```
  # >>> mizar-task:daily-report >>>
  0 9 * * * '/path/mizar' -taskbook '/home/u/.mizar/taskbooks/daily-report.md' >> '.../scheduler.log' 2>&1
  # <<< mizar-task:daily-report <<<
  ```
- **Windows**：任务名固定为 `Mizar\<name>`，通过 `schtasks /Create ... /F` 覆盖更新。
- 注册使用当前运行中的 mizar 可执行文件绝对路径；**换了二进制位置要重新注册**。
- cron 环境变量很少，任务书里不要依赖未在 shell 里加载的环境变量；需要时在正文中写明。
