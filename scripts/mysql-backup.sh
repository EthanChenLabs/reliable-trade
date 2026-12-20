#!/usr/bin/env bash
# MySQL 逻辑全量备份（一致性快照 + Binlog 位点记录 + SHA-256 校验清单）。
#
# 支持 Docker 容器与 K3s StatefulSet 两种目标：
#   MODE=docker MYSQL_CONTAINER=reliable-trade-mysql-1 bash scripts/mysql-backup.sh [输出目录]
#   MODE=k8s NAMESPACE=reliable-trade bash scripts/mysql-backup.sh [输出目录]
#
# 常用环境变量：
#   MODE=docker|k8s                运行目标（默认 docker）
#   MYSQL_CONTAINER                Docker 模式下的 MySQL 容器名（默认 reliable-trade-mysql-1）
#   NAMESPACE / MYSQL_POD          K8s 模式下的命名空间与 Pod 名（默认 reliable-trade / mysql-0）
#   MYSQL_DATABASE                 数据库名（默认 reliable_trade）
#   ARCHIVE_BINLOGS=0|1            是否同时导出当前 Binlog 文件用于离线归档（默认 0）
set -euo pipefail

MODE="${MODE:-docker}"
MYSQL_CONTAINER="${MYSQL_CONTAINER:-reliable-trade-mysql-1}"
NAMESPACE="${NAMESPACE:-reliable-trade}"
MYSQL_POD="${MYSQL_POD:-mysql-0}"
MYSQL_DATABASE="${MYSQL_DATABASE:-reliable_trade}"
ARCHIVE_BINLOGS="${ARCHIVE_BINLOGS:-0}"

stamp="$(date -u +%Y%m%dT%H%M%SZ)"
out_dir="${1:-./backups/mysql-${stamp}}"
mkdir -p "$out_dir"

exec_mysql() {
  local cmd="$1"
  case "$MODE" in
    docker)
      docker exec "$MYSQL_CONTAINER" sh -ec "$cmd"
      ;;
    k8s)
      kubectl -n "$NAMESPACE" exec "$MYSQL_POD" -c mysql -- sh -ec "$cmd"
      ;;
    *)
      echo "unsupported MODE: $MODE (expected docker or k8s)" >&2
      exit 1
      ;;
  esac
}

echo "[backup] target=${MODE} db=${MYSQL_DATABASE} out=${out_dir}"
start_ts="$(date -u +%s)"

# 1. 使用 --single-transaction + --source-data=2 获取 InnoDB 一致性快照并写入 Binlog 位点注释。
dump_file="${out_dir}/full.sql.gz"
exec_mysql "MYSQL_PWD=\"\$MYSQL_ROOT_PASSWORD\" mysqldump \
  --single-transaction --quick --source-data=2 --flush-logs \
  --routines --triggers --events --hex-blob --set-gtid-purged=OFF \
  -uroot --databases \"${MYSQL_DATABASE}\"" | gzip -c > "$dump_file"

# 2. 解析备份头部记录的精确 Binlog 文件与位点（兼容 MySQL 8.4 CHANGE REPLICATION SOURCE TO / 旧 MASTER）。
coord_line="$(gzip -dc "$dump_file" | head -n 60 | grep -E "CHANGE (REPLICATION SOURCE|MASTER) TO" | head -n 1 || true)"
if [[ -z "$coord_line" ]]; then
  echo "error: failed to find binlog coordinates in dump header (is log_bin enabled?)" >&2
  exit 1
fi
binlog_file="$(sed -nE "s/.*(SOURCE_LOG_FILE|MASTER_LOG_FILE)='([^']+)'.*/\2/p" <<< "$coord_line")"
binlog_pos="$(sed -nE "s/.*(SOURCE_LOG_POS|MASTER_LOG_POS)=([0-9]+).*/\2/p" <<< "$coord_line")"
if [[ -z "$binlog_file" || -z "$binlog_pos" ]]; then
  echo "error: could not parse binlog coordinates from: $coord_line" >&2
  exit 1
fi

# 3. 可选归档当前所有 Binlog 文件，用于独立节点/离线 PITR。
if [[ "$ARCHIVE_BINLOGS" == "1" ]]; then
  mkdir -p "${out_dir}/binlogs"
  while IFS= read -r lf; do
    lf="$(printf '%s' "$lf" | tr -d '\r')"
    [[ -z "$lf" ]] && continue
    case "$MODE" in
      docker)
        docker cp "${MYSQL_CONTAINER}:/var/lib/mysql/${lf}" "${out_dir}/binlogs/${lf}"
        ;;
      k8s)
        kubectl -n "$NAMESPACE" cp "${MYSQL_POD}:/var/lib/mysql/${lf}" "${out_dir}/binlogs/${lf}" -c mysql
        ;;
    esac
  done < <(exec_mysql "MYSQL_PWD=\"\$MYSQL_ROOT_PASSWORD\" mysql -N -B -uroot -e 'SHOW BINARY LOGS'" | awk '{print $1}')
fi

end_ts="$(date -u +%s)"
elapsed="$((end_ts - start_ts))"
dump_bytes="$(wc -c < "$dump_file" | tr -d ' ')"

cat > "${out_dir}/manifest.env" <<EOF
BACKUP_TIMESTAMP_UTC=${stamp}
MODE=${MODE}
MYSQL_DATABASE=${MYSQL_DATABASE}
BINLOG_FILE=${binlog_file}
BINLOG_POS=${binlog_pos}
DUMP_FILE=full.sql.gz
DUMP_BYTES=${dump_bytes}
DURATION_SECONDS=${elapsed}
EOF

# 4. 生成 SHA-256 校验清单（恢复前必须核验）。
(
  cd "$out_dir"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum full.sql.gz manifest.env > SHA256SUMS
    if [[ -d binlogs ]] && compgen -G "binlogs/*" >/dev/null; then
      sha256sum binlogs/* >> SHA256SUMS
    fi
  else
    shasum -a 256 full.sql.gz manifest.env > SHA256SUMS
    if [[ -d binlogs ]] && compgen -G "binlogs/*" >/dev/null; then
      shasum -a 256 binlogs/* >> SHA256SUMS
    fi
  fi
)

echo "[backup] done in ${elapsed}s | size=${dump_bytes}B | binlog=${binlog_file}:${binlog_pos}"
echo "[backup] manifest: ${out_dir}/manifest.env"
