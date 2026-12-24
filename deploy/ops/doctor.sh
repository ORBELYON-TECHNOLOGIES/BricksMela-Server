#!/usr/bin/env bash
# Pre-flight check: says what is ready and what is missing. It changes nothing.
#
#   bm doctor                 everything, as a report
#   bm doctor data            what PostgreSQL and Redis need to start
#   bm doctor app [version]   what a deploy needs (bm deploy runs this first)
#   bm doctor monitoring      what the monitoring services need
#   ... --quiet               shows only what is missing
#   ... --before-release      leaves out what "bm release" makes itself: the
#                             images and the logins of the database roles
#
# A service named in BM_PROVIDERS_LATER (whatsapp, payments) is shown as
# "later" and is not counted as missing: the release goes ahead without it.
#
# It ends with an error when something of the stage asked for is missing.
# The API is the final judge of its own settings and refuses to start with
# the missing one named (internal/platform/config/config.go, productionChecks);
# this check gives the same answer earlier, before anything is touched.
. "$(dirname "$0")/lib.sh"
require_docker "$@"

quiet=false
before_release=false
words=()
for word in "$@"; do
  case "$word" in
    --quiet)          quiet=true ;;
    --before-release) before_release=true ;;
    *)                words+=("$word") ;;
  esac
done
stage="${words[0]:-all}"
version="${words[1]:-}"
case "$stage" in all|data|app|monitoring) ;; *) die "usage: bm doctor [data|app|monitoring] [version] [--quiet] [--before-release]" ;; esac
if $quiet; then step() { :; }; fi

missing=0
good() { $quiet || printf '    %sok%s       %s\n' "$c_green" "$c_off" "$1"; }
bad()  { printf '    %smissing%s  %s\n          fix: %s\n' "$c_red" "$c_off" "$1" "$2"; missing=$((missing + 1)); }
note() { $quiet || printf '    %snote%s     %s\n' "$c_yellow" "$c_off" "$1"; }

# The services the owner set aside to connect later (BM_PROVIDERS_LATER).
later="$(sed -n 's/^BM_PROVIDERS_LATER=//p' "$ENV_FILE" 2>/dev/null | tail -n 1)"
later=",${later//[[:space:]]/},"
waiting=()
set_aside() { [[ "$later" == *",$1,"* ]]; }
# Shows a service that waits: its name, what does not work until then, and
# the commands that connect it.
wait_for() {
  waiting+=("$1")
  $quiet || printf '    %slater%s    %s\n          until then: %s\n          connect: %s\n' "$c_yellow" "$c_off" "$1" "$2" "$3"
}
# The setting's value, empty when it is not set.
setting() { sed -n "s/^$1=//p" "$ENV_FILE" 2>/dev/null | tail -n 1; }
# What BM_PROVIDERS_LATER holds once the named service is taken out.
later_without() {
  local rest="${later//,$1,/,}"
  rest="${rest#,}"
  printf '%s' "${rest%,}"
}

# A file that must exist and hold something.
need_file() {
  if [[ -s "$1" ]]; then good "$2"; else bad "$2" "$3"; fi
}

# A setting in bricksmela.env that must not be empty.
need_setting() {
  local value
  value="$(sed -n "s/^$1=//p" "$ENV_FILE" 2>/dev/null | tail -n 1)"
  if [[ -n "$value" ]]; then good "setting $1"; else bad "setting $1" "bm env set $1 <value>"; fi
}

need_image() {
  $before_release && return 0
  if docker image inspect "$1" >/dev/null 2>&1; then good "image $1"; else bad "image $1" "$2"; fi
}

check_data() {
  step "Database and Redis"
  if docker compose version >/dev/null 2>&1; then good "Docker and Compose"; else bad "Docker and Compose" "ops/provision.sh docker"; fi
  need_file "$ENV_FILE" "deploy/bricksmela.env" "bm env init"
  local name
  for name in db_password db_owner_url redis_password redis_url redis_acl; do
    need_file "$SECRETS_DIR/$name" "secret $name" "bm secrets"
  done
  need_file "$SECRETS_DIR/pgbackrest.env" "backup settings (secrets/pgbackrest.env)" "bm backup configure"
  need_image "$POSTGRES_IMAGE" "bm build"

  local free_gb
  free_gb="$(df --output=avail -BG "$DEPLOY_DIR" | awk 'NR == 2 { sub("G", ""); print $1 }')"
  if [[ "${free_gb:-0}" -ge 10 ]]; then good "disk: ${free_gb} GB free"; else bad "disk: only ${free_gb:-?} GB free" "free at least 10 GB"; fi
}

check_app() {
  step "API, worker and Nginx"
  local name
  [[ -n "$version" ]] || version="$(release_version)"
  need_image "bricksmela-backend:$version" "bm build"
  need_image "bricksmela-safety:$version" "bm build"

  # Made on the server.
  for name in token_seed field_key index_key support_email_secret; do
    need_file "$SECRETS_DIR/$name" "secret $name" "bm secrets"
  done
  $before_release || need_file "$SECRETS_DIR/db_url" "secret db_url (the application's database role)" "bm db roles"
  # Given by the owner, from each provider's dashboard.
  for name in r2_access_key r2_secret_key zeptomail_token turnstile_secret google_service_account.json; do
    need_file "$SECRETS_DIR/$name" "secret $name" "bm secret $name"
  done
  if set_aside whatsapp; then
    if [[ -s "$SECRETS_DIR/whatsapp_token" && -n "$(setting BM_WHATSAPP_PHONE_NUMBER_ID)" && -n "$(setting BM_WHATSAPP_TEMPLATE)" ]]; then
      bad "WhatsApp is connected and still named in BM_PROVIDERS_LATER" "bm env set BM_PROVIDERS_LATER \"$(later_without whatsapp)\""
    else
      wait_for "WhatsApp" "nobody can verify a number, so nobody can post a listing or send interest" \
        "bm secret whatsapp_token, bm env set BM_WHATSAPP_PHONE_NUMBER_ID and BM_WHATSAPP_TEMPLATE"
    fi
  else
    need_file "$SECRETS_DIR/whatsapp_token" "secret whatsapp_token" "bm secret whatsapp_token"
  fi
  # One gateway takes payments (BM_PAYMENT_GATEWAY); only its keys are required.
  local gateway gateway_secrets gateway_setting gateway_ready=true
  gateway="$(setting BM_PAYMENT_GATEWAY)"
  if [[ "${gateway:-cashfree}" == razorpay ]]; then
    gateway_secrets="razorpay_key_secret razorpay_webhook_secret"
    gateway_setting=BM_RAZORPAY_KEY_ID
  else
    gateway_secrets="cashfree_secret_key"
    gateway_setting=BM_CASHFREE_APP_ID
  fi
  if set_aside payments; then
    for name in $gateway_secrets; do [[ -s "$SECRETS_DIR/$name" ]] || gateway_ready=false; done
    [[ -n "$(setting "$gateway_setting")" ]] || gateway_ready=false
    if $gateway_ready; then
      bad "the payment gateway is connected and still named in BM_PROVIDERS_LATER" "bm env set BM_PROVIDERS_LATER \"$(later_without payments)\""
    else
      wait_for "Online payment (${gateway:-cashfree})" "nobody can pay for a plan online" \
        "bm secret ${gateway_secrets// /, bm secret }, bm env set $gateway_setting"
    fi
  else
    for name in $gateway_secrets; do need_file "$SECRETS_DIR/$name" "secret $name" "bm secret $name"; done
  fi
  # Every secret the Compose file mounts must exist, even for a provider that
  # is switched off or set aside for later, whose file stays empty.
  for name in cashfree_secret_key razorpay_key_secret razorpay_webhook_secret msg91_authkey setu_client_secret; do
    [[ -e "$SECRETS_DIR/$name" ]] || bad "secret file $name (may be empty)" "bm secrets"
  done
  if set_aside whatsapp && [[ ! -e "$SECRETS_DIR/whatsapp_token" ]]; then
    bad "secret file whatsapp_token (may be empty)" "bm secrets"
  fi

  if [[ -f "$ENV_FILE" ]]; then
    for name in BM_PUBLIC_BASE_URL BM_WEBSITE_BASE_URL BM_CDN_BASE_URL BM_APPCHECK_PROJECT_NUMBER BM_FCM_PROJECT_ID \
      BM_MAIL_FROM BM_R2_ACCOUNT_ID BM_R2_PUBLIC_BUCKET BM_R2_PRIVATE_BUCKET BM_R2_UPLOAD_BUCKET \
      BM_PASSWORD_DENYLIST_FILE; do
      need_setting "$name"
    done
    set_aside whatsapp || { need_setting BM_WHATSAPP_PHONE_NUMBER_ID; need_setting BM_WHATSAPP_TEMPLATE; }
    set_aside payments || need_setting "$gateway_setting"
    for name in ${later//,/ }; do
      [[ "$name" == whatsapp || "$name" == payments ]] ||
        bad "BM_PROVIDERS_LATER names \"$name\", which cannot wait (whatsapp or payments)" "bm env set BM_PROVIDERS_LATER <whatsapp,payments>"
    done
  fi

  if [[ -f "$DEPLOY_DIR/password-denylist.txt" ]]; then
    good "deploy/password-denylist.txt"
    [[ -s "$DEPLOY_DIR/password-denylist.txt" ]] || note "the password list is empty: no common password is refused"
  else
    bad "deploy/password-denylist.txt" "copy a list of common passwords there, one per line"
  fi

  need_file "$CERTS_DIR/origin.pem" "certs/origin.pem (Cloudflare origin certificate)" "bm secret origin.pem"
  need_file "$CERTS_DIR/origin.key" "certs/origin.key (its private key)" "bm secret origin.key"
  need_file "$CERTS_DIR/cloudflare-origin-pull-ca.pem" "certs/cloudflare-origin-pull-ca.pem" "bm secret cloudflare-origin-pull-ca.pem"
}

check_monitoring() {
  step "Monitoring"
  need_file "$SECRETS_DIR/grafana_admin_password" "secret grafana_admin_password" "bm secrets"
  $before_release || need_file "$SECRETS_DIR/db_monitor_password" "secret db_monitor_password" "bm db roles"
  need_file "$SECRETS_DIR/redis_exporter.json" "secret redis_exporter.json" "bm secrets"
  need_file "$SECRETS_DIR/alertmanager.yml" "secrets/alertmanager.yml (where alerts are sent)" \
    "bm alerts telegram   (or, for email: bm secret alertmanager.yml)"
}

# Compose reads both files whole, so this is checked once the two files it
# cannot load without are there.
check_compose_files() {
  [[ -f "$ENV_FILE" && -f "$SECRETS_DIR/pgbackrest.env" ]] || return 0
  if BM_VERSION="${version:-0.0.0}" compose config --quiet 2>/dev/null; then
    good "the Compose files are valid"
  else
    bad "the Compose files do not load" "sudo docker compose -f docker-compose.yml -f docker-compose.observability.yml config"
  fi
}

case "$stage" in
  data)       check_data; check_compose_files ;;
  app)        check_data; check_app; check_compose_files ;;
  monitoring) check_monitoring ;;
  all)        check_data; check_app; check_monitoring; check_compose_files ;;
esac

if [[ $missing -gt 0 ]]; then
  printf '\n%s%d missing.%s Nothing was changed.\n' "$c_red" "$missing" "$c_off"
  exit 1
fi
if $quiet; then ok "pre-flight check passed ($stage)"; else printf '\n%sReady.%s\n' "$c_green" "$c_off"; fi
if [[ ${#waiting[@]} -gt 0 ]]; then
  list="$(printf '%s, ' "${waiting[@]}")"
  warn "set aside for later (BM_PROVIDERS_LATER): ${list%, }.  bm doctor app  shows what waits on each"
fi
