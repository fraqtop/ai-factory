#!/usr/bin/env bash
#
# deploy.sh — перевыкат llm-gateway: сборка бинарника, установка конфига/env/юнита,
# перезапуск и проверка healthz.
#
# Источник истины конфига — deploy/llm-gateway/config.local.json (gitignored,
# реальные порты и значения). Одноразовая миграция из живого /etc-конфига:
#   sudo cp /etc/llm-gateway/config.json deploy/llm-gateway/config.local.json
#   sudo chown "$USER" deploy/llm-gateway/config.local.json && chmod 600 deploy/llm-gateway/config.local.json
#
# Env-ключи копируются из gitignored deploy/llm-gateway/.env (реальные значения);
# если .env нет — живой /etc/llm-gateway/env не меняется. Одноразовая миграция:
#   sudo cp /etc/llm-gateway/env deploy/llm-gateway/.env
#   sudo chown "$USER" deploy/llm-gateway/.env && chmod 600 deploy/llm-gateway/.env
#
# Запуск (от обычного пользователя с sudo, НЕ от root):
#   ./deploy.sh          # или: ailgw-deploy
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
GW_DIR="$ROOT/deploy/llm-gateway"
SRC_CONFIG="$GW_DIR/config.local.json"
LIVE_CONFIG=/etc/llm-gateway/config.json
LIVE_ENV=/etc/llm-gateway/env
UNIT_SRC="$GW_DIR/llm-gateway.service"
UNIT_DST=/etc/systemd/system/llm-gateway.service
BIN="$ROOT/bin/llm-gateway"
BASE=http://127.0.0.1:8318

die() { echo "deploy.sh: $*" >&2; exit 1; }

[ "$(id -u)" -ne 0 ] || die "Запускайте от обычного пользователя с sudo, не от root."
command -v sudo jq curl go >/dev/null 2>&1 || die "Требуется: sudo, jq, curl, go."
sudo -v || die "sudo недоступен."

# 1. Сборка бинарника из исходников.
echo "==> build bin/llm-gateway"
(cd "$ROOT/orchestrator" && go build -o "$BIN" ./cmd/llm-gateway)

# 2. Источник конфига.
[ -f "$SRC_CONFIG" ] || die "Нет $SRC_CONFIG — выполните миграцию (см. заголовок скрипта)."
jq -e . "$SRC_CONFIG" >/dev/null || die "$SRC_CONFIG не валиден JSON."
if grep -q '<ACCOUNT_ID>' "$SRC_CONFIG"; then
	echo "  WARNING: в $SRC_CONFIG остался плейсхолдер <ACCOUNT_ID> (base_url cloudflare accounts/.../ai/v1) — подставьте реальный account ID, иначе цель не будет работать."
fi
if grep -q 'REPLACE_ME' "$SRC_CONFIG"; then
	echo "  WARNING: в $SRC_CONFIG остались плейсхолдеры REPLACE_ME (host llama-swap/omlx) — подставьте реальные адреса, иначе цели не будут работать."
fi

# 3. Дифф, бэкап и установка конфига.
if [ -f "$LIVE_CONFIG" ]; then
	echo "==> diff live -> local (первые 30 строк)"
	diff -u <(sudo cat "$LIVE_CONFIG") "$SRC_CONFIG" | head -30 || true
	sudo cp -a "$LIVE_CONFIG" "$LIVE_CONFIG.bak"
fi
echo "==> install config"
sudo install -m 600 -o root -g root "$SRC_CONFIG" "$LIVE_CONFIG"

# 4. Env: копируем ключи из gitignored .env. Нет .env — живой env не трогаем.
SRC_ENV="$GW_DIR/.env"
echo "==> env"
if [ ! -f "$SRC_ENV" ]; then
	echo "  $SRC_ENV не найден — живой env без изменений."
else
	[ -f "$LIVE_ENV" ] || sudo install -m 600 -o root -g root /dev/null "$LIVE_ENV"
	while IFS= read -r line; do
		case "$line" in
			\#* | '' ) continue ;;
			*=* ) ;;
			* ) continue ;;
		esac
		key="${line%%=*}"
		val="${line#*=}"
		if sudo grep -q "^${key}=" "$LIVE_ENV"; then
			cur=$(sudo sed -n "s/^${key}=//p" "$LIVE_ENV" | head -1)
			if [ "$cur" = "$val" ]; then
				echo "  ${key}: present"
			else
				tmp=$(mktemp)
				sudo grep -v "^${key}=" "$LIVE_ENV" > "$tmp" || true
				printf '%s\n' "${key}=${val}" >> "$tmp"
				sudo install -m 600 -o root -g root "$tmp" "$LIVE_ENV"
				rm -f "$tmp"
				echo "  ${key}: updated from .env"
			fi
		else
			printf '%s\n' "${key}=${val}" | sudo tee -a "$LIVE_ENV" >/dev/null
			echo "  ${key}: added from .env"
		fi
		[ "$val" = "change-me" ] && echo "  WARNING: ${key}=change-me — подставьте реальный ключ в $SRC_ENV" || true
	done < "$SRC_ENV"
fi

# 5. Юнит и перезапуск. В трекаемом юните путь к бинарнику — плейсхолдер
# __REPO_ROOT__; рендерим его в $ROOT перед установкой.
UNIT_RENDERED="$(mktemp)"
sed "s|__REPO_ROOT__|$ROOT|" "$UNIT_SRC" > "$UNIT_RENDERED"
if ! cmp -s "$UNIT_RENDERED" "$UNIT_DST" 2>/dev/null; then
	echo "==> install unit"
	sudo install -m 644 "$UNIT_RENDERED" "$UNIT_DST"
fi
rm -f "$UNIT_RENDERED"
sudo systemctl daemon-reload
echo "==> restart llm-gateway"
sudo systemctl enable llm-gateway >/dev/null 2>&1 || true
sudo systemctl restart llm-gateway

# 6. Проверка после рестарта: healthz (юнит Type=simple — сам рестарт не
# гарантирует, что шлюз поднялся). При неудаче — откат на бэкап конфига.
restore() {
	echo "==> restore backup config"
	sudo cp -a "$LIVE_CONFIG.bak" "$LIVE_CONFIG" && sudo systemctl restart llm-gateway || true
}
ok=0
for _ in $(seq 1 20); do
	if curl -fsS -m 3 "$BASE/healthz" >/dev/null 2>&1; then ok=1; break; fi
	sleep 0.5
done
[ "$ok" = 1 ] || { restore; die "healthz не ответил — бэкап восстановлен."; }
echo "==> done"