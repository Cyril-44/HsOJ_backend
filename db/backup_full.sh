#!/usr/bin/env bash
# 全量备份：整个 PostgreSQL 实例业务库（全部 16 个 schema、97 张表）+
# 角色定义 + MinIO 全桶对象（可选）。
#
# 覆盖范围：题目、提交/评测、用户/会话、域与权限、社区内容、比赛、
# 云盘注册表、审计、i18n、快照层（state.entities / store.service_state）。
# 文件字节在 MinIO 桶内 —— 装了 mc 才自动镜像，否则生成手工同步说明。
#
# 用法：
#   ./db/backup_full.sh
#   SKIP_MINIO=1 ./db/backup_full.sh
#   BACKUP_ROOT=/mnt/usb ./db/backup_full.sh
#
# 恢复：
#   createdb hsoj2 && pg_restore -d hsoj2 --no-owner --no-privileges \
#     db/backups/full-<时间戳>/full-<时间戳>.dump
#   psql -d hsoj2 -f db/backups/full-<时间戳>/roles.sql   # 需超级用户，可选
#   MinIO 对象按 MINIO-RESTORE.txt 同步回桶
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=backup_common.sh
. "$SCRIPT_DIR/backup_common.sh"

export_db_env
OUT="$BACKUP_ROOT/full-$STAMP"
mkdir -p "$OUT"
echo "[backup] 全量备份 -> $OUT"

echo "[backup] pg_dump（custom 格式，含结构+数据，lz 压缩）："
pg_dump -Fc -Z6 -f "$OUT/full-$STAMP.dump"
echo "[backup]   $(du -h "$OUT/full-$STAMP.dump" | awk '{print $1}')  $OUT/full-$STAMP.dump"

# 角色与表空间定义（跨库资源不在 pg_dump 里）；失败不致命。
if pg_dumpall --roles-only > "$OUT/roles.sql" 2>/dev/null; then
  echo "[backup]   roles.sql（角色定义）"
else
  echo "[backup]   角色导出跳过（当前用户无权限读 pg_authid，通常无影响）" >&2
  rm -f "$OUT/roles.sql"
fi

# 行数清单：恢复后快速核对。
psql -qtAX -c "SELECT schemaname||'.'||relname||' '||n_live_tup FROM pg_stat_user_tables ORDER BY 1" \
  > "$OUT/row-counts.txt" || true

if [ "${SKIP_MINIO:-0}" != "1" ]; then
  mirror_minio "$OUT" ""
fi

write_sums "$OUT"
echo "[backup] 全量备份完成：$OUT"
du -sh "$OUT"
