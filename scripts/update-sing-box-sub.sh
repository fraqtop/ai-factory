#!/usr/bin/env bash
# Обновление VLESS-подписки для sing-box.
#
# Читает URL подписки из /etc/sing-box/subscription.url (права 0600, в git не
# коммитить; путь можно переопределить аргументом или SUBSCRIPTION_URL_FILE),
# берёт из ответа первый узел vless:// (опциональный фильтр по фрагменту #...),
# собирает outbound "proxy" и подставляет его в шаблон
# deploy/sing-box/config.example.json через jq. Чужой конфиг целиком никогда
# не используется — чтобы не подтянуть tun-инбаунд или системные маршруты.
# Перед заменой живого конфига сохраняется бэкап config.json.bak; после
# перезапуска sing-box выполняется смоук-проверка туннеля, и при её провале
# конфиг автоматически откатывается к бэкапу.
#
# Использование: update-sing-box-sub.sh [url-file] [--dry-run] [--filter NAME]
# Переменные: SUBSCRIPTION_URL_FILE, CONFIG_TEMPLATE, OUTPUT_FILE, SING_BOX_BIN,
# DRY_RUN=1 (сухой прогон для тестов: пишет в явно заданный OUTPUT_FILE,
# не трогает систему; без OUTPUT_FILE отказывает, чтобы не перезаписать живой конфиг),
# RESTART_SERVICE=1 (принудительно перезапустить sing-box даже при кастомном OUTPUT_FILE).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

SUBSCRIPTION_URL_FILE="${SUBSCRIPTION_URL_FILE:-/etc/sing-box/subscription.url}"
CONFIG_TEMPLATE="${CONFIG_TEMPLATE:-$REPO_ROOT/deploy/sing-box/config.example.json}"
OUTPUT_FILE="${OUTPUT_FILE:-}"
SING_BOX_BIN="${SING_BOX_BIN:-sing-box}"
DRY_RUN="${DRY_RUN:-0}"
NODE_FILTER=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --filter) NODE_FILTER="${2:?--filter requires an argument}"; shift ;;
    -h|--help) echo "usage: $0 [url-file] [--dry-run] [--filter NAME]" >&2; exit 0 ;;
    *) SUBSCRIPTION_URL_FILE="$1" ;;
  esac
  shift
done

command -v jq >/dev/null 2>&1 || { echo "jq is required (apt install jq)" >&2; exit 1; }
[[ -r "$SUBSCRIPTION_URL_FILE" ]] || { echo "cannot read $SUBSCRIPTION_URL_FILE" >&2; exit 1; }

url="$(tr -d '[:space:]' < "$SUBSCRIPTION_URL_FILE")"
[[ -n "$url" ]] || { echo "empty subscription URL in $SUBSCRIPTION_URL_FILE" >&2; exit 1; }

raw="$(curl -fsSL --max-time 30 "$url")"

# Нормализация base64: убрать \r и \n, заменить _ на / и - на +,
# дополнить '=' до длины, кратной 4.
normalize_b64() {
  local s="$1" pad
  s="${s//$'\r'/}"
  s="${s//$'\n'/}"
  s="${s//_//}"
  s="${s//-/+}"
  pad=$(( (4 - ${#s} % 4) % 4 ))
  if (( pad > 0 )); then
    s+="$(printf '=%.0s' $(seq 1 "$pad"))"
  fi
  printf '%s' "$s"
}

urldecode() {
  local s="${1//+/ }"
  # Экранируем % без двух hex-цифр после него (printf '%b' упал бы на таких
  # последовательностях и оборвал скрипт под set -e); %25 декодируется в сам %.
  s="$(sed -E 's/%([^0-9a-fA-F]|$)/%25\1/g; s/%[0-9a-fA-F]([^0-9a-fA-F]|$)/%25\1/g' <<<"$s")"
  printf '%b' "${s//%/\\x}"
}

# Если ответ уже содержит plain-text строки vless:// — используем его напрямую,
# иначе декодируем нормализованный base64.
if [[ "$raw" == *"vless://"* ]]; then
  decoded="$raw"
else
  decoded="$(printf '%s' "$(normalize_b64 "$raw")" | base64 -d)"
fi

# Выбор узла: первый vless:// (или по фильтру-подстроке в URL-декодированном
# фрагменте #...).
selected=""
while IFS= read -r line; do
  [[ "$line" == vless://* ]] || continue
  frag="${line##*#}"
  frag_dec=""
  [[ -n "$frag" ]] && frag_dec="$(urldecode "$frag")"
  if [[ -z "$NODE_FILTER" || "$frag_dec" == *"$NODE_FILTER"* ]]; then
    selected="$line"
    break
  fi
done <<< "$decoded"
[[ -n "$selected" ]] || { echo "no vless:// node found in subscription" >&2; exit 1; }

# Разбор vless://UUID@HOST:PORT?params#fragment
rest="${selected#vless://}"
orig_rest="$rest"
uuid="${rest%%@*}"
rest="${rest#*@}"
hostport="${rest%%\?*}"
query=""
[[ "$rest" == *"?"* ]] && query="${rest#*\?}"
query="${query%%#*}"
if [[ "$hostport" == \[*\]* ]]; then
  # IPv6 в скобках: [::1]:443 — host с скобками, порт после "]:".
  host="${hostport%%\]*}]"
  port="${hostport##*\]:}"
else
  host="${hostport%%:*}"
  port="${hostport##*:}"
fi

# Валидация узла до подстановки в jq: --argjson port падает на нечисловом
# порте, а пустой uuid/host дали бы нерабочий конфиг.
if [[ -z "$uuid" || "$uuid" == "$orig_rest" ]]; then
  echo "invalid vless URL: missing or empty uuid (expected vless://UUID@HOST:PORT)" >&2
  exit 1
fi
if [[ -z "$host" ]]; then
  echo "invalid vless URL: empty host (expected vless://UUID@HOST:PORT)" >&2
  exit 1
fi
if [[ "$hostport" == \[* ]]; then
  [[ "$hostport" == *"]:"* ]] || { echo "invalid vless URL: missing port separator ']:' after IPv6 host" >&2; exit 1; }
else
  [[ "$hostport" == *:* ]] || { echo "invalid vless URL: missing port separator ':' (expected vless://UUID@HOST:PORT)" >&2; exit 1; }
fi
[[ "$port" =~ ^[0-9]+$ ]] || { echo "invalid port '$port' in vless URL (expected digits)" >&2; exit 1; }
(( port >= 1 && port <= 65535 )) || { echo "port $port out of range 1..65535" >&2; exit 1; }

get_param() {
  local q="$1" key="$2" pair
  local IFS='&'
  for pair in $q; do
    [[ "$pair" == "$key="* ]] || continue
    urldecode "${pair#*=}"
    return 0
  done
  return 1
}

flow="$(get_param "$query" flow || true)"
ntype="$(get_param "$query" type || true)"; ntype="${ntype:-tcp}"
security="$(get_param "$query" security || true)"; security="${security:-none}"
sni="$(get_param "$query" sni || true)"
fp="$(get_param "$query" fp || true)"; fp="${fp:-firefox}"
alpn="$(get_param "$query" alpn || true)"
pbk="$(get_param "$query" pbk || true)"
sid="$(get_param "$query" sid || true)"
wspath="$(get_param "$query" path || true)"
wsHost="$(get_param "$query" host || true)"
serviceName="$(get_param "$query" serviceName || true)"

# reality без pbk невалиден: public_key обязан быть непустым — падаем сразу,
# не дожидаясь сборки tls-блока (в том числе при --dry-run).
if [[ "$security" == "reality" && -z "$pbk" ]]; then
  echo "invalid vless URL: missing pbk for security=reality" >&2
  exit 1
fi

# tls: security=tls — enabled/server_name/alpn/utls, без reality;
# security=reality — дополнительно tls.reality; security=none — блок tls не добавляем.
tls_json="null"
if [[ "$security" == "tls" || "$security" == "reality" ]]; then
  tls_obj='{"enabled": true}'
  if [[ -n "$sni" ]]; then
    tls_obj="$(jq --arg sni "$sni" '.server_name = $sni' <<<"$tls_obj")"
  fi
  if [[ -n "$alpn" ]]; then
    alpn_json='[]'
    IFS=',' read -ra alpn_arr <<< "$alpn"
    for a in "${alpn_arr[@]}"; do
      alpn_json="$(jq --arg v "$a" '. + [$v]' <<<"$alpn_json")"
    done
    tls_obj="$(jq --argjson alpn "$alpn_json" '.alpn = $alpn' <<<"$tls_obj")"
  fi
  tls_obj="$(jq --arg fp "$fp" '.utls = {enabled: true, fingerprint: $fp}' <<<"$tls_obj")"
  if [[ "$security" == "reality" ]]; then
    tls_obj="$(jq --arg pbk "$pbk" --arg sid "$sid" \
      '.reality = {enabled: true, public_key: $pbk, short_id: $sid}' <<<"$tls_obj")"
  fi
  tls_json="$tls_obj"
fi

# transport: type=ws/grpc — секция transport; type=tcp — не добавляем.
transport_json="null"
case "$ntype" in
  ws)
    transport_json="$(jq -n --arg path "$wspath" --arg host "$wsHost" \
      '{type: "ws", path: $path} + (if $host != "" then {host: $host} else {} end)')"
    ;;
  grpc)
    transport_json="$(jq -n --arg svc "$serviceName" '{type: "grpc", service_name: $svc}')"
    ;;
esac

outbound="$(jq -n \
  --arg uuid "$uuid" --arg server "$host" --argjson port "$port" \
  --arg flow "$flow" --argjson tls "$tls_json" --argjson transport "$transport_json" \
  '{type: "vless", tag: "proxy", server: $server, server_port: $port, uuid: $uuid}
   + (if $flow != "" then {flow: $flow} else {} end)
   + (if $tls != null then {tls: $tls} else {} end)
   + (if $transport != null then {transport: $transport} else {} end)')"

# Подстановка outbound поверх шаблона: dns, mixed-инбаунд и правила сохраняются.
config="$(jq --argjson outbound "$outbound" \
  '.outbounds |= map(if .tag == "proxy" then $outbound else . end)' "$CONFIG_TEMPLATE")"

if [[ "$DRY_RUN" == "1" ]]; then
  # Сухой прогон обязан писать в явно заданный OUTPUT_FILE, чтобы не
  # перезаписать живой /etc/sing-box/config.json мимо sing-box check.
  [[ -n "$OUTPUT_FILE" ]] || { echo "--dry-run requires OUTPUT_FILE to be set explicitly" >&2; exit 1; }
  printf '%s\n' "$config" > "$OUTPUT_FILE"
  echo "dry-run: wrote $OUTPUT_FILE"
  exit 0
fi
OUTPUT_FILE="${OUTPUT_FILE:-/etc/sing-box/config.json}"

out_dir="$(dirname "$OUTPUT_FILE")"
mkdir -p "$out_dir"
tmp="$(mktemp "$out_dir/.sing-box-config.XXXXXX")"
trap 'rm -f "$tmp"' EXIT
printf '%s\n' "$config" > "$tmp"
chmod 0600 "$tmp"

# sing-box check, если бинарник доступен (SING_BOX_BIN можно очистить).
if [[ -n "$SING_BOX_BIN" ]] && command -v "$SING_BOX_BIN" >/dev/null 2>&1; then
  if ! "$SING_BOX_BIN" check -c "$tmp"; then
    echo "sing-box check failed, config not replaced" >&2
    exit 1
  fi
fi

# Резервная копия живого конфига для авто-отката, если туннель не поднимется —
# строго до замены, иначе в .bak попадёт новый конфиг и откат вернёт его же.
if [[ -f "$OUTPUT_FILE" ]]; then
  cp -a "$OUTPUT_FILE" "$OUTPUT_FILE.bak"
fi
mv -f "$tmp" "$OUTPUT_FILE"
chmod 0600 "$OUTPUT_FILE"
trap - EXIT
# systemctl есть только на живом узле: перезапускаем сервис лишь для дефолтного
# конфига (или при явно заданном RESTART_SERVICE=1), чтобы запись в кастомный
# OUTPUT_FILE при DRY_RUN=0 не падала на systemctl.
if [[ "$OUTPUT_FILE" == "/etc/sing-box/config.json" || "${RESTART_SERVICE:-0}" == "1" ]]; then
  systemctl restart sing-box
  # Смоук-проверка туннеля: любой HTTP-код больше 000 (включая 401) подтверждает
  # рабочий прокси и TLS до провайдера; 000 — туннель не поднялся.
  smoke_ok=0
  for attempt in 1 2 3; do
    code="$(curl -s -o /dev/null --max-time 8 -x http://127.0.0.1:12334 \
      -w '%{http_code}' https://api.groq.com/openai/v1/models || true)"
    if [[ "$code" != "000" ]]; then
      smoke_ok=1
      break
    fi
    if (( attempt < 3 )); then sleep 1; fi
  done
  if (( smoke_ok == 0 )) && [[ -f "$OUTPUT_FILE.bak" ]]; then
    cp -a "$OUTPUT_FILE.bak" "$OUTPUT_FILE"
    systemctl restart sing-box
    echo "smoke check failed (tunnel down), rolled back to $OUTPUT_FILE.bak" >&2
    exit 1
  fi
  echo "updated $OUTPUT_FILE and restarted sing-box"
else
  echo "updated $OUTPUT_FILE (sing-box restart skipped)"
fi