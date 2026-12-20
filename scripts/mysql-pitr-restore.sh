#!/usr/bin/env bash
# MySQL 隔离环境时间点恢复（PITR）：校验备份完整性 → 恢复全量快照 → 按时间点或位点重放 Binlog。
#
# 安全约定：只向独立的隔离目标容器恢复，严禁直接覆盖线上主库。
#
# 用法：
#   bash scripts/mysql-pitr-restore.sh \
#     --backup-dir ./backups/mysql-20261220T080000Z \
#     --target-container rt-pitr-target \
#     --binlog-dir ./backups/binlogs \
#     --stop-datetime "2026-12-20 08:05:00"
#
# 也支持精确到字节位点：--stop-file mysql-bin.000003 --stop-position 48210
set -euo pipefail

BACKUP_DIR=""
TARGET_CONTAINER=""
BINLOG_DIR=""
STOP_DATETIME=""
STOP_FILE=""
STOP_POSITION=""
MYSQL_DATABASE=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --backup-dir) BACKUP_DIR="$2"; shift 2 ;;
    --target-container) TARGET_CONTAINER="$2"; shift 2 ;;
    --binlog-dir) BINLOG_DIR="$2"; shift 2 ;;
    --stop-datetime) STOP_DATETIME="$2"; shift 2 ;;
    --stop-file) STOP_FILE="$2"; shift 2 ;;
    --stop-position) STOP_POSITION="$2"; shift 2 ;;
    --database) MYSQL_DATABASE="$2"; shift 2 ;;
    -h|--help)
      sed -n '2,15p' "$0"
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 1
      ;;
  esac
done

if [[ -z "$BACKUP_DIR" || -z "$TARGET_CONTAINER" ]]; then
  echo "error: --backup-dir and --target-container are required" >&2
  exit 1
fi
if [[ ! -f "${BACKUP_DIR}/manifest.env" || ! -f "${BACKUP_DIR}/SHA256SUMS" ]]; then
  echo "error: backup directory missing manifest.env or SHA256SUMS: ${BACKUP_DIR}" >&2
  exit 1
fi
if [[ -n "$STOP_POSITION" && -z "$STOP_FILE" ]]; then
  echo "error: --stop-position requires --stop-file" >&2
  exit 1
fi

total_start="$(date -u +%s)"

# 1. 校验备份文件 SHA-256。
echo "[pitr] verifying SHA256SUMS in ${BACKUP_DIR}..."
(
  cd "$BACKUP_DIR"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum --check --strict SHA256SUMS
  else
    shasum -a 256 -c SHA256SUMS
  fi
)

CLI_DATABASE="$MYSQL_DATABASE"
# shellcheck disable=SC1091
source "${BACKUP_DIR}/manifest.env"
MYSQL_DATABASE="${CLI_DATABASE:-${MYSQL_DATABASE:-reliable_trade}}"
if [[ -z "$BINLOG_DIR" && -d "${BACKUP_DIR}/binlogs" ]]; then
  BINLOG_DIR="${BACKUP_DIR}/binlogs"
fi

# 2. 恢复全量逻辑备份（关闭当前会话 sql_log_bin 避免目标库生成冗余 binlog）。
full_start="$(date -u +%s)"
echo "[pitr] restoring full backup ${BACKUP_DIR}/${DUMP_FILE} into container ${TARGET_CONTAINER}..."
{
  echo "SET SESSION sql_log_bin = 0;"
  gzip -dc "${BACKUP_DIR}/${DUMP_FILE}"
} | docker exec -i "$TARGET_CONTAINER" sh -ec 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot'
full_end="$(date -u +%s)"
echo "[pitr] full restore done in $((full_end - full_start))s (base binlog=${BINLOG_FILE}:${BINLOG_POS})"

# 3. 收集从 BINLOG_FILE 开始（含）到截断文件的有序 Binlog 列表并重放。
binlog_start="$(date -u +%s)"
if [[ -n "$BINLOG_DIR" ]]; then
  if [[ ! -d "$BINLOG_DIR" ]]; then
    echo "error: binlog dir not found: ${BINLOG_DIR}" >&2
    exit 1
  fi
  all_logs=()
  while IFS= read -r lf; do
    [[ -n "$lf" ]] && all_logs+=("$lf")
  done < <(for p in "${BINLOG_DIR}"/mysql-bin.[0-9]*; do [[ -f "$p" ]] && basename "$p"; done | sort)
  selected=()
  started=0
  for lf in "${all_logs[@]}"; do
    if [[ "$lf" == "$BINLOG_FILE" ]]; then
      started=1
    fi
    if [[ "$started" -eq 1 ]]; then
      selected+=("$lf")
    fi
    if [[ -n "$STOP_FILE" && "$lf" == "$STOP_FILE" ]]; then
      break
    fi
  done

  if [[ "${#selected[@]}" -eq 0 ]]; then
    echo "error: base binlog file ${BINLOG_FILE} not found in ${BINLOG_DIR}" >&2
    exit 1
  fi

  args=(--no-defaults --database="${MYSQL_DATABASE}" --start-position="${BINLOG_POS}")
  if [[ -n "$STOP_DATETIME" ]]; then
    args+=(--stop-datetime="${STOP_DATETIME}")
  fi
  if [[ -n "$STOP_POSITION" ]]; then
    args+=(--stop-position="${STOP_POSITION}")
  fi

  echo "[pitr] replaying ${#selected[@]} binlog file(s): ${selected[*]} (stop_datetime='${STOP_DATETIME}' stop_pos='${STOP_POSITION}')"
  replay_sql="$(mktemp)"
  trap 'rm -f "$replay_sql"' EXIT
  echo "SET SESSION sql_log_bin = 0;" > "$replay_sql"

  # 官方 mysql:8.4 精简镜像默认不含 mysqlbinlog；依次优先使用 MYSQLBINLOG_IMAGE、宿主机或目标容器内的 mysqlbinlog。
  # 先独立解码落盘并严格校验退出码，避免 POSIX sh 管道静默吞掉 mysqlbinlog 失败。
  if [[ -n "${MYSQLBINLOG_IMAGE:-}" ]]; then
    binlog_abs="$(cd "$BINLOG_DIR" && pwd)"
    img_logs=()
    for lf in "${selected[@]}"; do
      img_logs+=("/binlogs/${lf}")
    done
    docker run --rm -e TZ=UTC -v "${binlog_abs}:/binlogs:ro" --entrypoint mysqlbinlog \
      "$MYSQLBINLOG_IMAGE" "${args[@]}" "${img_logs[@]}" >> "$replay_sql"
  elif command -v mysqlbinlog >/dev/null 2>&1; then
    host_logs=()
    for lf in "${selected[@]}"; do
      host_logs+=("${BINLOG_DIR}/${lf}")
    done
    TZ=UTC mysqlbinlog "${args[@]}" "${host_logs[@]}" >> "$replay_sql"
  elif docker exec "$TARGET_CONTAINER" sh -ec 'command -v mysqlbinlog >/dev/null 2>&1'; then
    docker exec "$TARGET_CONTAINER" sh -ec 'rm -rf /tmp/pitr-binlogs && mkdir -p /tmp/pitr-binlogs'
    container_logs=()
    for lf in "${selected[@]}"; do
      docker cp "${BINLOG_DIR}/${lf}" "${TARGET_CONTAINER}:/tmp/pitr-binlogs/${lf}"
      container_logs+=("/tmp/pitr-binlogs/${lf}")
    done
    docker exec "$TARGET_CONTAINER" sh -ec '
      set -eu
      TZ=UTC mysqlbinlog "$@"
    ' -- "${args[@]}" "${container_logs[@]}" >> "$replay_sql"
    docker exec "$TARGET_CONTAINER" sh -ec 'rm -rf /tmp/pitr-binlogs'
  else
    echo "error: mysqlbinlog not found on host or inside ${TARGET_CONTAINER} (official mysql:8.4 image omits it); install mysql-client or set MYSQLBINLOG_IMAGE=mysql:8.4-debian" >&2
    exit 1
  fi

  docker exec -i "$TARGET_CONTAINER" sh -ec 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot' < "$replay_sql"
  rm -f "$replay_sql"
  trap - EXIT
else
  echo "[pitr] --binlog-dir not provided, skipped binlog replay (full backup only)"
fi
binlog_end="$(date -u +%s)"
total_end="$(date -u +%s)"

echo "[pitr] recovery complete | full=$((full_end - full_start))s | binlog=$((binlog_end - binlog_start))s | total_rto=$((total_end - total_start))s"
echo "[pitr] next: run cmd/reconcile against the recovered database to verify ERROR 0 / WARN 0"
