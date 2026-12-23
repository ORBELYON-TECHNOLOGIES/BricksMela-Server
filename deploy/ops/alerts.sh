#!/usr/bin/env bash
# Where the server's alerts are sent.
#
#   bm alerts telegram   sends them to a Telegram chat (asks for the bot's
#                        token, finds the chat, sends a test message)
#   bm alerts test       sends a test message to the chat that is set
#   bm alerts            shows where alerts go, never the token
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
token='' chat=''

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
  [[ -n "$token" && -n "$chat" ]] || die "secrets/alertmanager.yml does not send to Telegram (email is set by hand in that file)"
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
  echo "    Send a test message:  bm alerts test"
}

telegram() {
  local answer chats again tmp
  [[ -d "$SECRETS_DIR" ]] || die "deploy/secrets does not exist yet: bm secrets"
  if [[ -s "$target" ]]; then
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

  # Alertmanager reads the file as its own unprivileged user.
  umask 022
  tmp="$(mktemp "$SECRETS_DIR/.alertmanager.yml.XXXXXX")"
  cat > "$tmp" <<YAML
# Written by "bm alerts telegram". Where alerts are sent; the alerts
# themselves are in observability/alerts.yml.
route:
  receiver: owner
  group_by: [alertname]
  group_wait: 30s        # collects alerts that fire together into one message
  group_interval: 5m
  repeat_interval: 4h    # reminds while an alert is still firing

receivers:
  - name: owner
    telegram_configs:
      - bot_token: "${token}"
        chat_id: ${chat}
        send_resolved: true
YAML
  chmod 444 "$tmp"
  mv -f "$tmp" "$target"
  ok "secrets/alertmanager.yml written"
  echo "    Monitoring not started yet:   bm up monitoring"
  echo "    Monitoring already running:   bm restart alertmanager"
}

case "${1:-}" in
  "")       show ;;
  telegram) telegram ;;
  test)
    load
    send "BricksMela server $(hostname): test message. Alerts reach this chat."
    ok "test message sent to chat $chat: check Telegram"
    ;;
  *) die "usage: bm alerts   |   bm alerts telegram   |   bm alerts test" ;;
esac
