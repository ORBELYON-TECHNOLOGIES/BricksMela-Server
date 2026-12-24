#!/usr/bin/env bash
# Creates the secrets the server makes for itself, once, and reports what is
# still missing.
#
#   bm secrets
#
# It never prints a secret and never replaces one that exists, so it is safe
# to run again. Secrets from providers are stored with "bm secret <name>".
#
# Keep a copy of deploy/secrets off the server, encrypted. field_key and
# index_key encrypt personal data in the database: without them that data
# cannot be read again.
. "$(dirname "$0")/lib.sh"
refuse_root

# Only the admin user enters these folders. The files inside are readable by
# everyone, because each container reads its secrets as its own user.
mkdir -p "$SECRETS_DIR" "$CERTS_DIR"
chmod 700 "$SECRETS_DIR" "$CERTS_DIR"
cd "$SECRETS_DIR"
umask 022

# make <file> <command...>: writes the command's output, unless the file
# already holds something.
make() {
  local file="$1"
  shift
  [[ -s "$file" ]] && return 0
  "$@" | tr -d '\r\n' > "$file"
  chmod 444 "$file"
}

make db_password            openssl rand -hex 24
make redis_password         openssl rand -hex 24
make token_seed             openssl rand -hex 32      # 32 bytes, hex
make field_key              openssl rand -base64 32   # 32 bytes, base64
make index_key              openssl rand -base64 32   # 32 bytes, base64
make support_email_secret   openssl rand -hex 32
make grafana_admin_password openssl rand -hex 16

# The owner's database URL (migrations only) and the Redis URL carry the
# passwords above.
make db_owner_url printf 'postgres://bricksmela:%s@postgres:5432/bricksmela' "$(cat db_password)"
make redis_url    printf 'redis://:%s@redis:6379/0' "$(cat redis_password)"
# Redis reads the password of its default user from this file, as a SHA-256
# hash, so the password is never on Redis's command line (docker-compose.yml).
make redis_acl printf 'user default on #%s ~* &* +@all' \
  "$(printf '%s' "$(cat redis_password)" | sha256sum | cut -d' ' -f1)"
# The Redis metrics exporter reads its password from a JSON file keyed by the
# address it scrapes (docker-compose.observability.yml).
make redis_exporter.json printf '{"redis://redis:6379":"%s"}' "$(cat redis_password)"

# The Compose file mounts every provider's secret, so each needs a file: it
# stays empty until the owner stores the real value.
for name in whatsapp_token cashfree_secret_key razorpay_key_secret razorpay_webhook_secret msg91_authkey setu_client_secret; do
  [[ -e "$name" ]] || { : > "$name"; chmod 444 "$name"; }
done

step "Secrets on this server (name, size in bytes)"
for name in *; do printf '    %-28s %s\n' "$name" "$(stat -c %s "$name")"; done
echo
echo "    Still to come, each with its own command:"
echo "      bm backup configure    backup settings (needs the R2 keys)"
echo "      bm db roles            db_url and db_monitor_password"
echo "      bm secret <name>       provider keys and certificates (bm secret lists them)"
echo "    The full list of what is missing:  bm doctor"
