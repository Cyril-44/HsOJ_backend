#!/usr/bin/env bash
# 共享备份环境：数据库与 MinIO 连接参数解析。
# 优先级：环境变量 > config.yaml（gitignored，含密钥）> 内置默认。
# 供 backup_problems.sh / backup_full.sh source，不直接执行。

# 定位 config.yaml：从调用脚本所在目录逐级向上找（脚本可能在 db/ 下，
# 也可能随备份目录被复制到 backups/problems-*/ 里，深度不同）。
find_config() {
  local dir
  dir="$(cd "$(dirname "${BASH_SOURCE[1]}")" && pwd)"
  for _ in 1 2 3 4 5; do
    if [ -f "$dir/config.yaml" ]; then
      printf '%s' "$dir/config.yaml"
      return 0
    fi
    [ "$dir" = "/" ] && break
    dir="$(dirname "$dir")"
  done
  return 1
}
CONFIG_FILE="${CONFIG_FILE:-$(find_config || true)}"
# 仓库根 = config.yaml 所在目录；找不到 config 时退回脚本上两级。
if [ -n "$CONFIG_FILE" ]; then
  REPO_ROOT="$(cd "$(dirname "$CONFIG_FILE")" && pwd)"
else
  REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
fi

db_url_from_config() {
  [ -f "$CONFIG_FILE" ] || return 1
  python3 - "$CONFIG_FILE" <<'PY'
import re, sys, urllib.parse
text = open(sys.argv[1], encoding="utf-8").read()
m = re.search(r'^\s*database_url:\s*"?([^"\n]+)"?\s*$', text, re.M)
if not m:
    sys.exit(1)
print(m.group(1).strip())
PY
}

# 导出 PGHOST/PGPORT/PGUSER/PGPASSWORD/PGDATABASE（供 psql/pg_dump 免交互使用）
export_db_env() {
  local url="${DATABASE_URL:-$(db_url_from_config || true)}"
  if [ -z "$url" ]; then
    url="postgres://postgres@127.0.0.1:5432/hsoj"
    echo "[backup] DATABASE_URL 未设置且 config.yaml 无 database_url，使用默认 $url" >&2
  fi
  local assignments
  assignments="$(HSOJ_BACKUP_URL="$url" python3 - <<'PY'
import os, urllib.parse, shlex
u = urllib.parse.urlparse(os.environ["HSOJ_BACKUP_URL"])
def q(k):
    v = urllib.parse.parse_qs(u.query).get(k, [""])[0]
    return v
print('export PGHOST='+shlex.quote(u.hostname or '127.0.0.1'))
print(f'export PGPORT={u.port or 5432}')
print('export PGUSER='+shlex.quote(urllib.parse.unquote(u.username or 'postgres')))
pw = urllib.parse.unquote(u.password or q("password"))
if pw:
    print('export PGPASSWORD='+shlex.quote(pw))
name = (u.path or "/hsoj").lstrip("/") or "hsoj"
print('export PGDATABASE='+shlex.quote(name))
PY
)"
  eval "$assignments"
}

# 读取 config.yaml 的 minio: 小节 → MINIO_ENDPOINT/MINIO_ACCESS_KEY/MINIO_SECRET_KEY/MINIO_BUCKET/MINIO_USE_SSL
export_minio_env() {
  [ -f "$CONFIG_FILE" ] || return 1
  eval "$(python3 - "$CONFIG_FILE" <<'PY'
import re, sys, os, shlex
text = open(sys.argv[1], encoding="utf-8").read()
m = re.search(r'^minio:\s*\n((?:[ \t]+.*\n?)*)', text, re.M)
if not m:
    sys.exit(0)
block = m.group(1)
kv = dict(re.findall(r'^[ \t]+(\w+):\s*"?([^"\n]*)"?\s*$', block, re.M))
mapping = {"endpoint": "MINIO_ENDPOINT", "access_key": "MINIO_ACCESS_KEY",
           "secret_key": "MINIO_SECRET_KEY", "bucket": "MINIO_BUCKET", "use_ssl": "MINIO_USE_SSL"}
for src, dst in mapping.items():
    if dst not in os.environ and src in kv and kv[src].strip():
        print("export "+dst+"="+shlex.quote(kv[src].strip()))
PY
)"
}

# 备份输出根目录（gitignored）
BACKUP_ROOT="${BACKUP_ROOT:-$REPO_ROOT/db/backups}"
STAMP="$(date +%Y%m%d-%H%M%S)"

# 用 information_schema 拿列清单，保证 COPY 与列漂移解耦。
table_columns() { # schema.table
  psql -qtAX -c "SELECT string_agg(column_name, ',' ORDER BY ordinal_position) FROM information_schema.columns WHERE table_schema='$1' AND table_name='$2'"
}

# 导出一张（可带 WHERE 的）表为 TSV + 列清单文件。
dump_query() { # out_prefix schema table "where-clause (不含 WHERE，空=全表)"
  local prefix="$1" schema="$2" table="$3" where="$4"
  local cols
  cols="$(table_columns "$schema" "$table")"
  if [ -z "$cols" ]; then
    echo "[backup] 跳过不存在的表 $schema.$table" >&2
    return 1
  fi
  echo "$cols" > "$prefix.columns"
  local query="SELECT $cols FROM $schema.$table"
  [ -n "$where" ] && query="$query WHERE $where"
  psql -qtAX -c "\copy ($query) TO '$prefix.tsv'"
  gzip -f "$prefix.tsv"
  echo "[backup]   $schema.$table -> $(basename "$prefix").tsv.gz ($(gzip -l "$prefix.tsv.gz" | awk 'NR==2{print $2}') bytes)"
  return 0
}

write_sums() { # 备份目录
  ( cd "$1" && find . -maxdepth 2 -type f ! -name SHA256SUMS -print0 | xargs -0 sha256sum > SHA256SUMS )
}

# 可选 MinIO 对象镜像：依赖 mc；未安装时输出对象清单与手工镜像命令。
# 参数：目录 minio路径前缀列表...
mirror_minio() { # dir prefix...
  local dir="$1"; shift
  export_minio_env || true
  if [ -z "${MINIO_ENDPOINT:-}" ]; then
    echo "[backup] 未配置 MinIO，跳过对象镜像" >&2
    return 0
  fi
  if ! command -v mc >/dev/null 2>&1; then
    cat > "$dir/MINIO-RESTORE.txt" <<EOF
本备份只含数据库注册表；文件字节保存在 MinIO（$MINIO_ENDPOINT 的桶 ${MINIO_BUCKET:-hsoj-files}）。
本机未安装 mc，未自动镜像对象。恢复前请用任意 S3 工具同步完整的 UUID 对象桶：
EOF
    {
      echo "  aws s3 sync --endpoint-url http://$MINIO_ENDPOINT s3://${MINIO_BUCKET:-hsoj-files}/ <本地目录>/minio/"
      echo "  # 或安装 mc 后：mc alias set bak http://$MINIO_ENDPOINT \$MINIO_ACCESS_KEY \$MINIO_SECRET_KEY"
      echo "对象键为 UUID，无 category 前缀。"
    } >> "$dir/MINIO-RESTORE.txt"
    return 0
  fi
  local scheme="http"
  [ "${MINIO_USE_SSL:-false}" = "true" ] && scheme="https"
  # shellcheck disable=SC1090
  mc alias set hsojbackup "$scheme://$MINIO_ENDPOINT" "${MINIO_ACCESS_KEY:-}" "${MINIO_SECRET_KEY:-}" >/dev/null \
    || { echo "[backup] mc alias 设置失败" >&2; return 1; }
  mkdir -p "$dir/minio"
  for p in "$@"; do
    mc mirror --overwrite "hsojbackup/${MINIO_BUCKET:-hsoj-files}/$p" "$dir/minio/$p/" \
      || { echo "[backup] 对象镜像失败" >&2; return 1; }
  done
}
