# HsOJ 多源 Alist 备份与全栈灾备恢复指南

所有脚本位于 `/home/cyril/HsOJ/api/scripts/backup/`，敏感配置集中存放在 `/etc/hsoj/backup.env`（`chmod 600`，**绝不入 Git**）。脚本直接调用 Alist 原生 HTTP REST API，不经过任何 S3/OSS 接口。

---

## 一、多存储商容灾接入配置（`/etc/hsoj/backup.env`）

在 `/etc/hsoj/backup.env` 中使用 `ALIST_BASE_PATHS` 配置多个逗号分隔的 Alist 挂载目录，例如：

```ini
ALIST_BASE_PATHS=/BaiduNetDisk/Hardsoft/Backup/hsoj-backup,/GoogleDrive/hsoj-backup
```

- **同步机制**：
  - PostgreSQL（每小时 `hsoj-pg-backup.timer`）与 MinIO（每天 `03:30 UTC` `hsoj-minio-backup.timer`）会将每次全量/增量独立同步到所有目标目录。
  - 若某个网盘临时故障，健康目标照常写入；故障恢复后，PG 会通过 `/var/backups/hsoj/pg-wal-pending` 自动补传遗漏的 WAL 包，MinIO 会依据 SQLite `pack_uploads` 表自动补传缺失的历史分卷（且同时保存最近 7 份带时间戳的历史清单 `manifests/manifest_<run_id>.db.zst`）。
  - MinIO 每个目标独立确认索引发布。首次运行新版脚本时会重新发布一次清单。若发布中断，即使对象没有变化，下次也会重试未确认的目标，已上传的分卷无需重传。
- **恢复容灾**：恢复脚本按顺序自动尝试所有配置目录，主目录不可用或损坏时自动切换至备用目录，也支持通过 `--alist-path /GoogleDrive/hsoj-backup` 显式指定源目录。

常用运维命令：

```bash
# 干跑核查 PostgreSQL / MinIO 同步状态
sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-pg-backup.py --dry-run
sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-minio-backup.py --dry-run

# 立即手动触发并观察日志
sudo systemctl start --no-block hsoj-pg-backup.service
sudo systemctl start --no-block hsoj-minio-backup.service
journalctl -u hsoj-pg-backup.service -u hsoj-minio-backup.service -f
```

---

## 二、原机快速回滚（Rollback）

适用于误删数据、错迁表结构或某次写入损坏后的快速时间点恢复。

1. **查看所有容灾源上的可用恢复点**：
   ```bash
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-pg-restore.py --list
   ```
2. **干跑预览 & 执行 PostgreSQL 回滚**：
   ```bash
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-pg-restore.py --mode rollback --target "2026-11-26 12:00:00+00" --dry-run
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-pg-restore.py --mode rollback --target "2026-11-26 12:00:00+00"
   ```
   - 先完整下载并校验全部 `base.tar.zst` 与 WAL 包的 SHA-256，确认无误后才停库；
   - 原 `/var/lib/postgresql/18/main` 会自动改名为 `.pre-restore.<时间戳>` 保留兜底（不直接删除）；
   - `--target latest` 会选取索引中时间最新的恢复端点，并只使用该端点所属基备链中的 WAL。镜像仅在校验和一致时用于同一文件的故障转移。显式 `--generation` 与 `--alist-path` 仍限制候选范围；指定 bundle 或时间戳则恢复到相应点。索引无法证明历史 WAL 是否存在未记录的缺口；对历史时间点的完整性仍需单独验证。
   - 按时间戳恢复时，脚本只选择 `completed_at` 不晚于目标的最近一次基备，显式指定 `--generation` 也要满足此条件。`--list` 中显示 `completed=unknown` 的基备缺少完成时间，不能用于按时间戳恢复，仍可按 `latest` 或 WAL 包选择。切换后请以首份有完成时间的全量备份作为新时间窗口的起点。
   - `--dry-run` 只显示计划并退出，不下载数据、不替换目录，也不执行 PITR；完整恢复会先下载并校验，再启动 PostgreSQL 重放与升主，确认目标数据目录、清理恢复参数并验证数据库后才启动 API。若恢复中断，`pg-wal-pending` 中未上传 WAL 会保留供后续备份补传。
   - 清理通过 PostgreSQL 18 支持的独立 `ALTER SYSTEM RESET` 命令完成；四项重置后统一重载一次配置。详见 [PostgreSQL 18 ALTER SYSTEM](https://www.postgresql.org/docs/18/sql-altersystem.html) 与 [PostgreSQL 18 `psql` 命令行选项](https://www.postgresql.org/docs/18/app-psql.html)。
3. **如需补回 MinIO 缺失文件**：
   ```bash
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-minio-restore.py --target-bucket hsoj-files --dry-run
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-minio-restore.py --target-bucket hsoj-files
   ```

---

## 三、整机损坏后的可靠裸机重建（从 GitHub 到服务上线）

> [!IMPORTANT]
> 请离线妥善保管以下 4 份**不在 Git 仓库中**的机密配置文件（建议加密存入密码管理器/离线盘）：
> 1. `/home/cyril/HsOJ/api/config.yaml`（PG/MinIO/JWT/reCAPTCHA 密钥）
> 2. `/home/cyril/.config/hsoj/api-redis.env`（API 连接 Redis 密码）
> 3. `/etc/hsoj/judge.env` 与 `/etc/default/minio`（评测机 S3/Redis 凭据与 MinIO Root 凭据）
> 4. `/etc/hsoj/backup.env`（Alist 地址、凭据及多源路径）

### 阶段 1：系统环境与从 GitHub 拉取代码
1. 安装运行环境：PostgreSQL 18、Redis、MinIO AIStor、Go 1.26+、Python 3（`requests`、`boto3`、`PyYAML`）、`zstd`、`tar`、`isolate` 及所需语言编译器。
2. 从 GitHub 克隆三大组件：
   ```bash
   mkdir -p ~/HsOJ && cd ~/HsOJ
   git clone https://github.com/Cyril-44/HsOJ_backend.git api
   git clone https://github.com/Cyril-44/HsOJ_judger.git judger
   git clone https://github.com/Cyril-44/HsOJ_web.git web
   ```
   *(前端生产站点通过 GitHub → Cloudflare Pages 自动构建发布，无需在本机运行 Node 构建。)*

### 阶段 2：恢复持久化数据（PostgreSQL 18 + MinIO）
1. 还原 `/etc/hsoj/backup.env`（`chmod 600`）、安装 WAL 归档脚本并开启 PG 归档：
   ```bash
   sudo mkdir -p /var/backups/hsoj/pg-wal-spool /var/backups/hsoj/pg-wal-pending /var/lib/hsoj-backup /usr/local/lib/hsoj-backup
   sudo chown postgres:postgres /var/backups/hsoj/pg-wal-spool && sudo chmod 750 /var/backups/hsoj/pg-wal-spool
   sudo cp /home/cyril/HsOJ/api/scripts/backup/pg-archive-wal.sh /usr/local/lib/hsoj-backup/
   sudo chmod 755 /usr/local/lib/hsoj-backup/pg-archive-wal.sh
   sudo tee /etc/postgresql/18/main/conf.d/99-hsoj-backup.conf >/dev/null <<'EOF'
   wal_level = replica
   archive_mode = on
   archive_command = '/usr/local/lib/hsoj-backup/pg-archive-wal.sh %p %f'
   archive_timeout = 0
   EOF
   ```
2. **重建 PostgreSQL 18（自动恢复 `hsoj` 库及 `hsoj_api` 角色权限，无需重跑 `schema.sql`）**：
   ```bash
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-pg-restore.py --mode rebuild --target latest
   ```
3. **启动 MinIO 并全量恢复 `hsoj-files` 桶（支持断点续传）**：
   ```bash
   # 先还原 /etc/default/minio 与 /home/cyril/HsOJ/api/config.yaml，再启动 minio.service
   sudo systemctl enable --now minio.service
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-minio-restore.py --target-bucket hsoj-files
   ```

### 阶段 3：编译并部署 API、Judge Worker 与定时备份
1. **后端 API (`hsoj-api.service`)**：
   ```bash
   cd ~/HsOJ/api && go build -o bin/api ./cmd/api
   systemctl --user daemon-reload && systemctl --user enable --now hsoj-api.service
   curl -sf http://127.0.0.1:8080/healthz
   ```
2. **评测机 (`hsoj-judge.service`)**：
   - 按 `~/HsOJ/judger/deploy/README.zh-CN.md` 执行主机加固部署脚本（`apply-host.sh`、`install-release.py`、Redis ACL 与 `isolate` 挂载），然后启动：
     ```bash
     sudo systemctl enable --now hsoj-judge-directories.service hsoj-judge.service
     ```
3. **恢复每小时/每日定时备份并建立新基备**：
   ```bash
   sudo cp /home/cyril/HsOJ/api/scripts/backup/systemd/hsoj-*-backup.{service,timer} /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now hsoj-pg-backup.timer hsoj-minio-backup.timer
   sudo python3 /home/cyril/HsOJ/api/scripts/backup/hsoj-pg-backup.py --force-base
   ```
4. **验收检查**：确认 `/healthz` 返回 `ok`、抽检题目/附件/提交记录可读、提交一次 A+B 验证评测机沙箱返回正常。

---

## 四、自动化测试（Mock Alist + 临时 PG18 + 临时 MinIO 桶）

```bash
python3 /home/cyril/HsOJ/api/scripts/backup/test_backup_suite.py
```
