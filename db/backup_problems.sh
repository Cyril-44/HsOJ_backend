#!/usr/bin/env bash
# 题目数据库备份：只导出题目/测试数据相关的行 + 题目文件对象（可选）。
#
# 覆盖范围（运行时真实存储题目数据的全部位置）：
#   state.entities            service IN ('problem','translate')
#                             —— 题目/修订/测试数据/草稿/标签字典/翻译任务
#   storage.files             category IN ('testdata','assets')
#                             —— 测试数据与题面资源文件的注册表
#   storage.testdata_download_policies —— 测试数据下载策略
#   auth.users                —— 全量（仅数行；storage.files 外键目标）
#   MinIO 对象                —— testdata/ 与 assets/ 前缀（装了 mc 才镜像，
#                                否则生成对象清单与手工同步命令）
#
# 不包含：提交/评测（judge）、用户云盘、社区内容、域/权限文档、LLM 配置。
#
# 用法：
#   ./db/backup_problems.sh                 # 导出到 db/backups/problems-<时间戳>/
#   SKIP_MINIO=1 ./db/backup_problems.sh    # 跳过对象镜像
#   BACKUP_ROOT=/mnt/usb ./db/backup_problems.sh
#
# 恢复（目标库需先用 db/schema.sql 建好结构）：
#   cd db/backups/problems-<时间戳> && ./restore.sh
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=backup_common.sh
. "$SCRIPT_DIR/backup_common.sh"

export_db_env
OUT="$BACKUP_ROOT/problems-$STAMP"
mkdir -p "$OUT"
echo "[backup] 题目备份 -> $OUT"

echo "[backup] 导出数据（列清单随备份保存，恢复时按列名对齐）："
dump_query "$OUT/entities" state entities "service IN ('problem','translate')"
dump_query "$OUT/files" storage files "category IN ('testdata','assets')"
dump_query "$OUT/policies" storage testdata_download_policies ""
dump_query "$OUT/users" auth users ""

# 对象清单：即使没有 mc，也记录本备份引用的全部对象键，供任意 S3 工具精确同步。
psql -qtAX -c "\copy (SELECT object_key FROM storage.files WHERE category IN ('testdata','assets') ORDER BY object_key) TO '$OUT/object-keys.txt'"

# 让备份目录自包含：恢复脚本复用同一份连接解析逻辑。
cp "$SCRIPT_DIR/backup_common.sh" "$OUT/backup_common.sh"

# 恢复脚本：暂存表 + ON CONFLICT DO NOTHING（可重复执行，不覆盖已有行）。
cat > "$OUT/restore.sh" <<'EOS'
#!/usr/bin/env bash
# 题目备份恢复：psql 读当前环境（PGHOST/PGDATABASE…）或 config.yaml。
# 依赖同目录 *.tsv.gz 与 *.columns；先建库结构：psql -f db/schema.sql
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/backup_common.sh"
export_db_env
echo "[restore] 目标库：$PGDATABASE @ $PGHOST:$PGPORT"
load() { # name schema table conflict-target(空=裸 DO NOTHING) fk-col...(可选,多个)
  local name="$1" schema="$2" table="$3" target="$4"; shift 4
  local cols
  cols="$(cat "$HERE/$name.columns")"
  gunzip -fk "$HERE/$name.tsv.gz"
  # fk-col 宽容：目标库没有这个用户时置 NULL（跨安装恢复只丢上传者归属，
  # 不让恢复失败）。users 表用裸 DO NOTHING：id 或 email 任一唯一键冲突都
  # 表示该账号在目标库已存在（例如重建库后 seed 过 admin）。
  local select_expr="$cols" fkcol
  for fkcol in "$@"; do
    select_expr="${select_expr//$fkcol/CASE WHEN s.$fkcol IS NULL OR EXISTS (SELECT 1 FROM auth.users u WHERE u.id = s.$fkcol) THEN s.$fkcol ELSE NULL END}"
  done
  local conflict="ON CONFLICT DO NOTHING"
  [ -n "$target" ] && conflict="ON CONFLICT ($target) DO NOTHING"
  # catalog 实体以备份为准（DO UPDATE）：恢复的题目引用备份里的题库/标签，
  # 若目标库已有一个最小 catalog，保留它会让题目找不到所属题库。其余实体
  # 一律 DO NOTHING，绝不覆盖目标库已有行。
  local extra=""
  if [ "$name" = "entities" ]; then
    extra="; WITH restored AS (
  UPDATE state.entities e SET data = s.data, updated_at = s.updated_at
    FROM stage_entities s
    WHERE e.service='problem' AND e.entity_type='catalog' AND e.entity_id=s.entity_id
      AND s.entity_type='catalog' RETURNING e.entity_id)
INSERT INTO state.entities (service, entity_type, entity_id, data, updated_at)
  SELECT s.service, s.entity_type, s.entity_id, s.data, s.updated_at FROM stage_entities s
  WHERE s.entity_type='catalog' AND NOT EXISTS (SELECT 1 FROM restored r WHERE r.entity_id=s.entity_id)"
  fi
  psql -v ON_ERROR_STOP=1 <<SQL
BEGIN;
CREATE TEMP TABLE stage_$name (LIKE $schema.$table INCLUDING DEFAULTS);
\copy stage_$name ($cols) FROM '$HERE/$name.tsv'
INSERT INTO $schema.$table ($cols)
  SELECT $select_expr FROM stage_$name AS s
  $conflict$extra;
DROP TABLE stage_$name;
COMMIT;
SQL
  rm -f "$HERE/$name.tsv"
}
# 顺序：users（外键目标）→ 实体 → 文件 → 策略
load users auth users "" ""
load entities state entities "service, entity_type, entity_id"
load files storage files id owner_id created_by
load policies storage testdata_download_policies "file_id, revision_no" changed_by
echo "[restore] 完成。MinIO 对象请按 MINIO-RESTORE.txt / object-keys.txt 同步回桶。"
EOS
chmod +x "$OUT/restore.sh"

if [ "${SKIP_MINIO:-0}" != "1" ]; then
  mirror_minio "$OUT" testdata assets
fi

write_sums "$OUT"
echo "[backup] 题目备份完成：$OUT"
du -sh "$OUT"
