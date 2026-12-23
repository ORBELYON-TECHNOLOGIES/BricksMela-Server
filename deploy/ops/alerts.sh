#!/usr/bin/env bash
# Where the server's alerts are sent.
#
#   bm alerts telegram   sends them to a Telegram chat (asks for the bot's
#                        token, finds the chat, sends a test message)
#   bm alerts test       sends a test message to the chat that is set
#   bm alerts heartbeat  asks for the address of an outside heartbeat check
#                        and sends it a ping every few minutes from then on
#   bm alerts            shows where alerts go, never the token
#
# The heartbeat is for the one failure the server cannot report itself: when
# the server, or its monitoring, has stopped, no alert leaves it. A heartbeat
# check at an outside service expects a ping at a fixed pace and tells you
# when the pings stop. Create one there (period 5 minutes, grace 10 minutes)
# and give its address to "bm alerts heartbeat". The pings are the Heartbeat
# alert of observability/alerts.yml, which fires all the time on purpose, so
# they stop when any part of the alert path stops.
#
# Before "bm alerts telegram", in Telegram:
#   1. Talk to @BotFather, send /newbot, and follow it: it gives a token.
#   2. Open the new bot's chat and send it any message (or add the bot to a
#      group and write something there). The bot can only write to a chat
#      that has written to it first.
#
# The result is deploy/secrets/alertmanager.yml, which Alertmanager reads
# (docker-compose.observability.yml). The alerts themselves are in
# observability/alerts.yml. For email instead, fill in
# observability/alertmanager.example.yml and store it with
# "bm secret alertmanager.yml".
. "$(dirname "$0")/lib.sh"
refuse_root

target="$SECRETS_DIR/alertmanager.yml"
token='' chat='' heartbeat=''

# call <method> [curl options]: one request to the Telegram Bot API. The
# address holds the token, so it goes to curl on standard input and never
# appears on a command line. Prints Telegram's answer.
call() {
  local method="$1"
  shift
  curl --silent --show-error --max-time 20 --config - "$@" <<< "url = \"https://api.telegram.org/bot${token}/${method}\""
}

# Telegram answers {"ok":true,...} or {"ok":false,"description":"..."}.
succeeded() { [[ "$1" == '{"ok":true'* ]]; }
reason()    { sed -n 's/.*"description":"\([^"]*\)".*/\1/p' <<< "$1"; }

send() {
  local answer
  answer="$(call sendMessage --data-urlencode "chat_id=$chat" --data-urlencode "text=$1")" ||
    die "Telegram could not be reached from this server"
  succeeded "$answer" || die "Telegram refused the message: $(reason "$answer")"
}

# Reads the token and the chat from the file that is in use.
load() {
  [[ -s "$target" ]] || die "alerts have no destination yet: bm alerts telegram"
  token="$(sed -n 's/^ *- bot_token: "\(.*\)"$/\1/p' "$target")"
  chat="$(sed -n 's/^ *chat_id: \(-\{0,1\}[0-9]\{1,\}\)$/\1/p' "$target")"
  heartbeat="$(sed -n 's/^ *- url: "\(.*\)"$/\1/p' "$target")"
  [[ -n "$token" && -n "$chat" ]] || die "secrets/alertmanager.yml does not send to Telegram (email is set by hand in that file)"
}

# Whether this command wrote the file in use (and may write it again).
written_here() { grep -q '^# Written by "bm alerts' "$target"; }
# Whether the file keeps the Heartbeat alert away from the chat.
routes_heartbeat() { grep -q 'alertname="Heartbeat"' "$target"; }

# Writes the file from token, chat and heartbeat. Alertmanager reads it as
# its own unprivileged user. The heartbeat receiver is there with or without
# an address: without one the Heartbeat alert goes nowhere, and never to the
# chat.
write_config() {
  local tmp
  umask 022
  tmp="$(mktemp "$SECRETS_DIR/.alertmanager.yml.XXXXXX")"
  cat > "$tmp" <<YAML
# Written by "bm alerts". Where alerts are sent; the alerts themselves are in
# observability/alerts.yml.
route:
  receiver: owner
  group_by: [alertname]
  group_wait: 30s        # collects alerts that fire together into one message
  group_interval: 5m
  repeat_interval: 4h    # reminds while an alert is still firing
  routes:
    # The Heartbeat alert fires all the time, on purpose. It is sent to the
    # outside heartbeat check every few minutes ("bm alerts heartbeat"), and
    # never to the chat.
    - receiver: heartbeat
      matchers: ['alertname="Heartbeat"']
      group_wait: 0s
      group_interval: 1m
      repeat_interval: 4m

receivers:
  - name: owner
    telegram_configs:
      - bot_token: "${token}"
        chat_id: ${chat}
        send_resolved: true
  - name: heartbeat
YAML
  if [[ -n "$heartbeat" ]]; then
    cat >> "$tmp" <<YAML
    webhook_configs:
      - url: "${heartbeat}"
        send_resolved: false
YAML
  fi
  chmod 444 "$tmp"
  mv -f "$tmp" "$target"
}

show() {
  if [[ ! -s "$target" ]]; then
    echo "    Alerts have no destination yet:  bm alerts telegram"
    return 0
  fi
  if grep -q 'telegram_configs' "$target"; then
    echo "    Alerts go to Telegram, chat $(sed -n 's/^ *chat_id: //p' "$target")"
  else
    echo "    Alerts go where secrets/alertmanager.yml says (not Telegram)"
  fi
  if grep -q 'webhook_configs' "$target"; then
    echo "    The heartbeat goes to an outside check every few minutes"
  else
    echo "    No outside heartbeat: if this server stops, nothing tells you.  bm alerts heartbeat"
  fi
  echo "    Send a test message:  bm alerts test"
}

# Asks for the address of the outside heartbeat check, tries it once, and
# adds it to the file in use. The address is all that is needed to send a
# ping, so it is read without being shown and never put on a command line.
set_heartbeat() {
  local url
  load
  written_here || die "secrets/alertmanager.yml was written by hand: add the heartbeat there (observability/alertmanager.example.yml shows how)"
  read -r -s -p "Paste the heartbeat check's address (https://...) and press Enter (nothing is shown): " url
  [[ -t 0 ]] && echo
  url="${url//$'\r'/}"
  [[ "$url" =~ ^https://[A-Za-z0-9._~:/?#@!\&=%+-]+$ ]] || die "that is not an https address: nothing was changed"
  curl --silent --show-error --fail --max-time 20 --output /dev/null --request POST --config - <<< "url = \"${url}\"" ||
    die "the address did not take a ping from this server: nothing was changed"
  ok "the heartbeat check took a ping"
  heartbeat="$url"
  write_config
  ok "secrets/alertmanager.yml written"
  echo "    Monitoring not started yet:   bm up monitoring"
  echo "    Monitoring already running:   bm restart alertmanager"
}

# Called by "bm up monitoring". A file this command wrote before the
# Heartbeat alert existed has no route for it, and would send that alert to
# the chat every four hours: the file is written again with the same token
# and chat. A file written by hand is left alone, with a warning.
sync() {
  [[ -s "$target" ]] || return 0
  if routes_heartbeat; then return 0; fi
  if written_here; then
    load
    write_config
    ok "secrets/alertmanager.yml: the route for the Heartbeat alert was added"
  else
    warn "secrets/alertmanager.yml has no route for the Heartbeat alert, which fires all the time: it will arrive with the other alerts. observability/alertmanager.example.yml shows the route to add."
  fi
}

telegram() {
  local answer chats again
  [[ -d "$SECRETS_DIR" ]] || die "deploy/secrets does not exist yet: bm secrets"
  if [[ -s "$target" ]]; then
    # A heartbeat address already set is kept.
    if written_here; then heartbeat="$(sed -n 's/^ *- url: "\(.*\)"$/\1/p' "$target")"; fi
    echo "Alerts already have a destination. It will be replaced."
    read -r -p "Type yes to go on: " again
    [[ "$again" == yes ]] || die "not confirmed: nothing was changed"
  fi

  read -r -s -p "Paste the bot's token and press Enter (nothing is shown): " token
  [[ -t 0 ]] && echo
  token="${token//$'\r'/}"
  [[ "$token" =~ ^[0-9]{6,}:[A-Za-z0-9_-]{30,}$ ]] ||
    die "that is not a bot token (it looks like 123456789:AA...): nothing was changed"

  answer="$(call getMe)" || die "Telegram could not be reached from this server"
  succeeded "$answer" || die "Telegram does not know this token: $(reason "$answer")"
  ok "the token belongs to the bot @$(sed -n 's/.*"username":"\([^"]*\)".*/\1/p' <<< "$answer")"

  # The chats that have written to the bot lately; each is {"id":...,...}.
  answer="$(call getUpdates)" || die "Telegram could not be reached from this server"
  chats="$(grep -o '"chat":{[^}]*}' <<< "$answer" | sort -u || true)"
  if [[ -z "$chats" ]]; then
    die "nobody has written to the bot yet: open its chat in Telegram, send any message, and run this again"
  fi
  echo "Chats that have written to the bot:"
  while IFS= read -r line; do
    printf '    %-16s %s\n' "$(sed -n 's/.*"id":\(-\{0,1\}[0-9]*\).*/\1/p' <<< "$line")" \
      "$(sed -n 's/.*"\(title\|first_name\)":"\([^"]*\)".*/\2/p' <<< "$line") ($(sed -n 's/.*"type":"\([^"]*\)".*/\1/p' <<< "$line"))"
  done <<< "$chats"
  if [[ "$(wc -l <<< "$chats")" -eq 1 ]]; then
    chat="$(sed -n 's/.*"id":\(-\{0,1\}[0-9]*\).*/\1/p' <<< "$chats")"
    read -r -p "Send alerts to this chat? Type yes: " again
    [[ "$again" == yes ]] || die "not confirmed: nothing was changed"
  else
    read -r -p "Type the number of the chat that should get the alerts: " chat
    grep -q "\"id\":$chat[,}]" <<< "$chats" || die "that is not one of the chats above: nothing was changed"
  fi

  send "BricksMela server $(hostname): alerts are set up. This is a test message."
  ok "test message sent: check Telegram"

  write_config
  ok "secrets/alertmanager.yml written"
  echo "    Monitoring not started yet:   bm up monitoring"
  echo "    Monitoring already running:   bm restart alertmanager"
}

case "${1:-}" in
  "")        show ;;
  telegram)  telegram ;;
  heartbeat) set_heartbeat ;;
  sync)      sync ;;
  test)
    load
    send "BricksMela server $(hostname): test message. Alerts reach this chat."
    ok "test message sent to chat $chat: check Telegram"
    ;;
  *) die "usage: bm alerts   |   bm alerts telegram   |   bm alerts test   |   bm alerts heartbeat" ;;
esac
