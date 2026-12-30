#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

SING_BOX_VER="${SING_BOX_VER:-1.14.11}"
SING_BOX_BIN="/usr/local/bin/sing-box"
SUBSCRIPTION_URL="${SUBSCRIPTION_URL:-}"

if [[ "$(id -u)" -ne 0 ]]; then
  echo "Run with sudo: sudo $0" >&2
  exit 1
fi

for pkg in curl jq tar; do
  if ! command -v "$pkg" >/dev/null 2>&1; then
    apt-get update -qq && apt-get install -y -qq curl jq tar
    break
  fi
done

install_sing_box() {
  if [[ -x "$SING_BOX_BIN" ]] && "$SING_BOX_BIN" version 2>/dev/null | grep -q "$SING_BOX_VER"; then
    echo "sing-box ${SING_BOX_VER} already installed"
    return
  fi
  local arch url tmp bin
  arch="$(dpkg --print-architecture)"
  url="https://github.com/SagerNet/sing-box/releases/download/v${SING_BOX_VER}/sing-box-${SING_BOX_VER}-linux-${arch}.tar.gz"
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' RETURN
  curl -fL --retry 3 -o "$tmp/sb.tar.gz" "$url"
  tar -xzf "$tmp/sb.tar.gz" -C "$tmp"
  bin="$(find "$tmp" -type f -name sing-box | head -n 1)"
  [[ -n "$bin" ]] || { echo "sing-box binary not found in archive" >&2; exit 1; }
  install -m 0755 "$bin" "$SING_BOX_BIN"
  echo "installed sing-box ${SING_BOX_VER} -> ${SING_BOX_BIN}"
}

install_sing_box

if [[ -n "${SUDO_USER:-}" ]]; then
  # su - запускает login shell со своим окружением, поэтому /usr/local/go/bin
  # нужно добавить внутри команды, а не префиксом к su. Путь экранируем через
  # printf %q: одинарные кавычки ломают команду на путях с ', " или $.
  orch_dir="$(printf '%q' "$REPO_ROOT/orchestrator")"
  su - "$SUDO_USER" -c "export PATH=\"\$PATH:/usr/local/go/bin\"; cd ${orch_dir} && go build -o ../bin/llm-gateway ./cmd/llm-gateway"
else
  (cd "$REPO_ROOT/orchestrator" && go build -o ../bin/llm-gateway ./cmd/llm-gateway)
fi

mkdir -p /etc/sing-box /etc/llm-gateway
chmod 0700 /etc/sing-box /etc/llm-gateway

if [[ ! -s /etc/sing-box/subscription.url ]]; then
  if [[ -z "$SUBSCRIPTION_URL" ]]; then
    read -r -s -p "Enter VLESS subscription URL: " SUBSCRIPTION_URL
    echo
  fi
  [[ -n "$SUBSCRIPTION_URL" ]] || { echo "subscription URL is empty" >&2; exit 1; }
  printf '%s\n' "$SUBSCRIPTION_URL" >/etc/sing-box/subscription.url
fi
chmod 0600 /etc/sing-box/subscription.url

if [[ ! -f /etc/llm-gateway/config.json ]]; then
  cp "$REPO_ROOT/deploy/llm-gateway/config.example.json" /etc/llm-gateway/config.json
  chmod 0600 /etc/llm-gateway/config.json
fi

if [[ ! -f /etc/llm-gateway/env ]]; then
  cp "$REPO_ROOT/deploy/llm-gateway/env.example" /etc/llm-gateway/env
  chmod 0600 /etc/llm-gateway/env
  echo "Fill API keys in /etc/llm-gateway/env and restart llm-gateway"
fi

# sed_escape <text>: экранирует \, & и | для подстановки в sed-выражения
# с "|" как разделителем (сначала обратные слэши).
sed_escape() { printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/[&|]/\\&/g'; }

# Юниты с путями к репозиторию содержат плейсхолдер __REPO_ROOT__ — рендерим
# его в актуальный путь репозитория перед установкой.
render_unit() { local root; root="$(sed_escape "$REPO_ROOT")"; sed "s|__REPO_ROOT__|${root}|" "$1"; }
for unit in "$REPO_ROOT/deploy/sing-box/sing-box.service" \
            "$REPO_ROOT/deploy/sing-box/sing-box-update.service" \
            "$REPO_ROOT/deploy/sing-box/sing-box-update.timer" \
            "$REPO_ROOT/deploy/llm-gateway/llm-gateway.service"; do
  render_unit "$unit" > "/etc/systemd/system/$(basename "$unit")"
done
systemctl daemon-reload

SING_BOX_BIN="$SING_BOX_BIN" "$REPO_ROOT/scripts/update-sing-box-sub.sh"
"$SING_BOX_BIN" check -c /etc/sing-box/config.json

systemctl enable --now sing-box sing-box-update.timer llm-gateway
systemctl restart llm-gateway
curl -fsS "http://127.0.0.1:8318/healthz"
