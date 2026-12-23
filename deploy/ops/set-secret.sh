#!/usr/bin/env bash
# Stores one secret the owner brings (a provider key, a certificate) without
# showing it on screen or leaving it in the shell history.
#
#   bm secret cashfree_secret_key     paste the value, press Enter
#   bm secret origin.key              paste the lines, press Enter, then Ctrl-D
#   bm secret origin.key < file       or give the file
#   bm secret                         lists the names
#
# The services read a secret when they start: run "bm deploy <version>" (or
# "bm restart <service>") afterwards.
. "$(dirname "$0")/lib.sh"
refuse_root

# One line each, stored in deploy/secrets.
one_line=(r2_access_key r2_secret_key cashfree_secret_key zeptomail_token whatsapp_token turnstile_secret
  razorpay_key_secret razorpay_webhook_secret msg91_authkey setu_client_secret)
# Several lines each, stored in deploy/secrets.
many_lines=(google_service_account.json alertmanager.yml)
# TLS files for Nginx, stored in deploy/certs.
certificates=(origin.pem origin.key cloudflare-origin-pull-ca.pem)

name="${1:-}"
# is_one_of <name> <list...>
is_one_of() {
  local wanted="$1" item
  shift
  for item in "$@"; do [[ "$item" == "$wanted" ]] && return 0; done
  return 1
}

kind=''
if is_one_of "$name" "${one_line[@]}"; then kind=line
elif is_one_of "$name" "${many_lines[@]}"; then kind=file
elif is_one_of "$name" "${certificates[@]}"; then kind=certificate
fi
if [[ -z "$kind" ]]; then
  echo "usage: bm secret <name>"
  echo "  provider keys:  ${one_line[*]}"
  echo "  files:          ${many_lines[*]}"
  echo "  certificates:   ${certificates[*]}"
  [[ -z "$name" ]] && exit 0
  exit 2
fi

if [[ "$kind" == certificate ]]; then folder="$CERTS_DIR"; else folder="$SECRETS_DIR"; fi
[[ -d "$folder" ]] || die "deploy/${folder##*/} does not exist yet: bm secrets"

if [[ ! -t 0 ]]; then
  value="$(cat)"
elif [[ "$kind" == line ]]; then
  read -r -s -p "Paste the value of $name and press Enter (nothing is shown): " value
  echo
else
  echo "Paste the content of $name, press Enter, then Ctrl-D (nothing is shown):"
  trap 'stty echo' EXIT
  stty -echo
  value="$(cat)"
  stty echo
  trap - EXIT
fi
value="${value//$'\r'/}"
[[ -n "$value" ]] || die "no value given: $name was not changed"

# Written beside the target and moved into place, so nothing ever reads half
# a secret. Secrets are readable by all inside a folder only the admin user
# can enter, because each container reads them as its own user; the private
# key of the certificate is read by Nginx as root and stays closed.
umask 077
tmp="$(mktemp "$folder/.$name.XXXXXX")"
if [[ "$kind" == line ]]; then printf '%s' "$value" > "$tmp"; else printf '%s\n' "$value" > "$tmp"; fi
if [[ "$name" == origin.key ]]; then chmod 600 "$tmp"; else chmod 444 "$tmp"; fi
mv -f "$tmp" "$folder/$name"
ok "$name stored ($(stat -c %s "$folder/$name") bytes)"
