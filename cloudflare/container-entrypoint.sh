#!/bin/sh
set -eu

# 启动容器内本地 Redis（仅监听回环、无持久化、限制 64MB 内存并启用 LRU 淘汰）。
redis-server \
  --bind 127.0.0.1 \
  --port 6379 \
  --protected-mode yes \
  --daemonize yes \
  --pidfile /tmp/redis.pid \
  --logfile "" \
  --save "" \
  --appendonly no \
  --maxmemory 64mb \
  --maxmemory-policy allkeys-lru \
  --dir /tmp

# 等待本地 Redis 就绪（最多 5 秒）
i=0
while [ "$i" -lt 50 ]; do
  if [ "$(redis-cli -h 127.0.0.1 -p 6379 ping 2>/dev/null || true)" = "PONG" ]; then
    break
  fi
  i=$((i + 1))
  sleep 0.1
done

if [ "$(redis-cli -h 127.0.0.1 -p 6379 ping 2>/dev/null || true)" != "PONG" ]; then
  echo "local redis failed to become ready on 127.0.0.1:6379" >&2
  exit 1
fi

export REDIS_CONN_STRING="redis://127.0.0.1:6379/0"
export REDIS_POOL_SIZE="16"

# NeedToken 单容器实例降频与只读审计收口默认值（允许通过外部环境变量覆写）
export SYNC_FREQUENCY="${SYNC_FREQUENCY:-300}"
export NEEDTOKEN_SYSTEM_TASK_IDLE_SECONDS="${NEEDTOKEN_SYSTEM_TASK_IDLE_SECONDS:-60}"
export NEEDTOKEN_AUDIT_SKIP_SUCCESS_GET="${NEEDTOKEN_AUDIT_SKIP_SUCCESS_GET:-true}"

exec "$@"
