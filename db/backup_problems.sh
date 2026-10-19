#!/usr/bin/env bash
# 题目及完整依赖备份：账号、域/权限、文件登记、审计、翻译。
# 不导出 judge/content 当前表。对象按完整 UUID 桶备份。
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$SCRIPT_DIR/backup_common.sh"
export_db_env
OUT="$BACKUP_ROOT/problems-$STAMP"
mkdir -p "$OUT"
pg_dump -Fc -Z6 --schema=auth --schema=domain --schema=problem \
  --schema=translate --schema=storage --schema=audit -f "$OUT/problems-$STAMP.dump"
psql -qtAX -c 'SELECT object_key FROM storage.files ORDER BY object_key' > "$OUT/object-keys.txt"
if [ "${SKIP_MINIO:-0}" != "1" ]; then
  mirror_minio "$OUT" ""
fi
write_sums "$OUT"
printf '[backup] 完成：%s\n' "$OUT"
