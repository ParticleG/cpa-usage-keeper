# 高级配置

[返回 README](../README.zh.md) · [English](./configuration.md)

常用参数见 README 的[配置](../README.zh.md#配置)，完整变量模板见 [`.env.example`](../.env.example)。

## Web 访问与反代

### 监听与子路径

`--host` 优先于 `APP_HOST`；均未设置时监听所有可用接口。Docker/Compose 应保持 `APP_HOST` 为空，仅限宿主机访问时使用端口映射 `127.0.0.1:8080:8080`。

`APP_BASE_PATH` 必须为空或以 `/` 开头，尾部 `/` 会被移除。反向代理必须保留该前缀，参见 [Nginx 示例](../README.zh.md#nginx-反向代理)。

### CPA 地址

- `CPA_BASE_URL`：Keeper 服务端使用，可为内网地址或 Docker 服务名。
- `CPA_PUBLIC_URL`：浏览器使用，控制“返回 CPA”和跨域嵌入。CPA 与 Keeper 同源且位于 `/management.html` 时可留空；域名、端口或路径不同时应设置。
- 跨域嵌入要求 `CPA_PUBLIC_URL` 为带主机名的完整 HTTP/HTTPS URL；相对路径只影响跳转。

### 代理信任

仅本机 loopback 和 `TRUSTED_PROXY_CIDRS` 指定的代理可以提供可信的 `X-Forwarded-For`。本机 Nginx 无需额外设置；容器、远程代理或 CDN 场景应配置实际代理网段。不要照搬示例网段或信任所有来源，全网 CIDR 会被拒绝。

## Compose 可选环境文件

CPA + Keeper 联合部署模板也可从 `./keeper/.env` 读取配置；文件不存在时不影响启动。`environment` 优先于 `env_file`：改用文件中的值时，须删除 Compose `environment` 中对应项，包括空值占位。

## 内置 HTTPS

通常由反向代理提供 HTTPS；Keeper 直接提供 HTTPS 时使用以下配置。

原生部署的证书相对路径按 Keeper 读取的环境文件目录解析；Compose 须挂载证书和私钥，并填写容器内路径，`env_file` 不会挂载文件。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `TLS_ENABLED` | `false` | 设为 `true` 启用内置 HTTPS |
| `TLS_CERT_FILE` | 空 | 启用时必填，证书文件路径 |
| `TLS_KEY_FILE` | 空 | 启用时必填，私钥文件路径 |

## Credentials 限额刷新

常规定时刷新在 Credentials 巡检弹窗中设置；以下参数仅用于调节并发或排障，均可选。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `QUOTA_REFRESH_WORKER_LIMIT` | `10` | 手动及定时刷新共用的最大并发数，上限 `100` |
| `QUOTA_UPSTREAM_RESPONSES_ENABLED` | `false` | 缓存各凭证最近的原始限额响应，供浏览器 Network 面板排障；可能包含账号数据 |
| `QUOTA_PLUGIN_PROVIDERS` | 空（禁用） | 逗号分隔的通用 `provider:plugin-id` 绑定，例如 `omp-gateway:omp-gateway-usage,other:other-id` |

每次重启后，Keeper 只有在凭据同步成功、CPA 明确返回 `supports_quota: true` 且 `quota_plugin_id` 与配置匹配时，才允许刷新该凭据的通用插件额度。旧版 Keeper 保存的插件 ID 不能单独作为授权依据。

通用插件只展示标准限额窗口，不暴露订阅、汇总及原始上游响应。名称和 ID 必须是安全的路径片段，渠道不能重复，也不能覆盖内置渠道及其别名、`opencode-zen-free` 或已有 OMC 插件 ID。配置无效时服务不会启动。

## Redis 队列高级配置

以下变量均可选。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `REDIS_QUEUE_ADDR` | 从 `CPA_BASE_URL` 推导 | 显式设置时优先使用该地址；留空时沿用 `CPA_BASE_URL` 的主机和显式端口，未指定端口时使用 `8317`。独立地址填写 `host:port` |
| `REDIS_QUEUE_TLS` | `false` | `true` 强制启用 TLS；未指定队列地址时，TLS 默认跟随 `CPA_BASE_URL` 的协议。`false` 不会覆盖自动推导的 TLS 设置 |
| `REDIS_QUEUE_BATCH_SIZE` | `10000` | 每次最多拉取的记录数 |
| `REDIS_QUEUE_IDLE_INTERVAL` | `1s` | 队列为空时的检查间隔 |

## 会话与消息保留

登录会话有效期由 `AUTH_SESSION_TTL` 控制。OIDC 的退出及撤销规则见 [OIDC 会话说明](./oidc.zh.md#会话与退出)。Redis inbox 消息成功后保留到当天结束，失败后保留 7 天。

## 存储与日志细节

常用变量见 README 的[存储、日志与备份](../README.zh.md#存储日志与备份)。

- **归档：**每天按配置时区在 04:30 归档超过 90 个本地自然日的原始请求。归档表用于 schema migration 重建及订阅分账的精确历史查询；普通仪表盘 API 不查询归档明细。
- **删除：**归档默认永久保留。`USAGE_RAW_RETENTION_DAYS>=90` 时，按请求日期清理超期归档，不改变最近 90 天数据的保留窗口；历史汇总和备份使用各自的保留策略。
- **影响：**删除的原始记录不能用于历史重算，SQLite 文件也不一定立即缩小。

文件日志使用 `cpa-usage-keeper-YYYY-MM-DD.log`；error、fatal、panic 还写入 `cpa-usage-keeper-error-YYYY-MM-DD.log`，错误日志固定保留历史 30 个本地自然日及当天。

## 数据库备份与恢复

定时全量备份写入 `WORK_DIR/backups/YYYY-MM-DD/database_<时间戳>.db.gz`。Keeper 先检查 SQLite 快照完整性，再压缩、完整解压回读并比对快照的 SHA-256 摘要。验证通过并发布新备份后，才按 `BACKUP_RETENTION_DAYS` 清理旧的 `.db` 和 `.db.gz` 定时备份。

备份盘须有足够空间同时存放快照和压缩包（按快照大小再加 1% 和 4 KiB 估算压缩包），另预留 1 GiB 给业务写入。复制前和压缩前都会检查空间。空间不足或备份失败时保留已有备份。

迁移备份仍为可直接打开的 `.db`。新生成的 `database_migration_*.db` 和库中已记录的 v1 迁移备份不参与轮换。旧版未记录的迁移副本与定时备份同名，如需保留，请在下次定时备份前复制到 `backups/` 以外的位置。必需的迁移备份空间不足会中止迁移。

恢复前停止 Keeper，保留原数据目录（含 WAL 和 SHM 文件）。将 `backup` 改为选定的备份路径，在可写且能容纳解压后数据库的目录执行：

```sh
(
  set -eu
  umask 077
  backup='./data/backups/2026-04-16/database_20260416T040000.000000000.db.gz'
  dir=$(mktemp -d ./keeper-restore.XXXXXXXX)
  case "$backup" in
    *.db.gz) gzip -dc -- "$backup" > "$dir/app.db" ;;
    *.db) cp -- "$backup" "$dir/app.db" ;;
    *) exit 1 ;;
  esac
  test -s "$dir/app.db"
  test "$(sqlite3 -readonly "$dir/app.db" 'PRAGMA quick_check;')" = ok
  printf 'OK: %s\n' "$dir"
)
```

看到 `OK` 后，确保 Keeper 可读写输出的新目录，将其设为 `WORK_DIR`（Docker 挂载到 `/data`）再启动。恢复结果不含备份时点后的用量。升级失败时请遵循[回退指南](./upgrading.zh.md)。
