#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <wal_path> <wal_filename>" >&2
  exit 2
fi

SRC_PATH="$1"
WAL_NAME="$2"
WAL_SPOOL_DIR="${HSOJ_WAL_SPOOL_DIR:-/var/backups/hsoj/pg-wal-spool}"

if [[ ! "$WAL_NAME" =~ ^[0-9A-Za-z._-]+$ ]]; then
  echo "invalid WAL filename: $WAL_NAME" >&2
  exit 2
fi

if [[ ! -f "$SRC_PATH" ]]; then
  echo "missing WAL source: $SRC_PATH" >&2
  exit 1
fi

mkdir -p "$WAL_SPOOL_DIR"
DST_PATH="$WAL_SPOOL_DIR/$WAL_NAME"

if [[ -f "$DST_PATH" ]]; then
  SRC_SIZE=$(stat -c '%s' "$SRC_PATH")
  DST_SIZE=$(stat -c '%s' "$DST_PATH")
  if [[ "$SRC_SIZE" == "$DST_SIZE" ]]; then
    exit 0
  fi
  echo "WAL segment exists with mismatched size ($DST_SIZE != $SRC_SIZE): $DST_PATH" >&2
  exit 1
fi

TMP_PATH="${DST_PATH}.tmp.$$"
cp -p "$SRC_PATH" "$TMP_PATH"
chmod 640 "$TMP_PATH"
mv -f "$TMP_PATH" "$DST_PATH"
