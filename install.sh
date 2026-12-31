#!/usr/bin/env bash
# relay-gateway 一键安装：交互选绑定 IP/端口，生成配置与密钥，docker compose 拉起，健康检查。
# 安全原则：只做本地安装动作，不下载未知代码；镜像只用官方 golang/alpine/postgres/redis。
set -euo pipefail
cd "$(dirname "$0")"

command -v docker >/dev/null || { echo "未找到 docker，请先安装 Docker 后重试"; exit 1; }
docker compose version >/dev/null 2>&1 || { echo "未找到 docker compose 插件"; exit 1; }

echo "本机可用 IP："
hostname -I 2>/dev/null | tr ' ' '\n' | grep -E '^[0-9]+\.' || true
read -rp "绑定 IP（回车=127.0.0.1 只本机；填本机 IP 对外开放）: " BIND_IP
BIND_IP="${BIND_IP:-127.0.0.1}"
read -rp "开放端口（回车=8080）: " PORT
PORT="${PORT:-8080}"
case "$PORT" in (*[!0-9]*|'') echo "端口必须是数字"; exit 1;; esac

mkdir -p secrets
if [ ! -f secrets/master.key ]; then
  # 生成 Master Key 文件，权限 0400，服务启动自动读取解锁
  head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > secrets/master.key
  chmod 0400 secrets/master.key
  echo "已生成 secrets/master.key（0400，请备份，丢失将无法解密上游密钥）"
fi
if [ ! -f .env ]; then
  PG_PW="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  printf 'RELAY_BIND_IP=%s\nRELAY_PORT=%s\nRELAY_PG_PASSWORD=%s\n' "$BIND_IP" "$PORT" "$PG_PW" > .env
  chmod 0600 .env
  echo "已生成 .env（0600，含数据库密码，勿提交仓库）"
else
  # 更新绑定 IP/端口，保留已有密码
  sed -i "s/^RELAY_BIND_IP=.*/RELAY_BIND_IP=$BIND_IP/; s/^RELAY_PORT=.*/RELAY_PORT=$PORT/" .env
fi
[ -f config.yaml ] || cp config.example.yaml config.yaml

echo "拉起服务（自动重启 unless-stopped）..."
docker compose up -d --build

echo "健康检查 http://$BIND_IP:$PORT/ ..."
for i in $(seq 1 30); do
  if curl -fsS -o /dev/null "http://$BIND_IP:$PORT/" 2>/dev/null; then
    echo "OK：http://$BIND_IP:$PORT/ 已响应"
    exit 0
  fi
  sleep 2
done
echo "30 次未响应，看日志：docker compose logs -f relay"
exit 1
