#!/usr/bin/env bash
# The settings that are not secret: deploy/bricksmela.env (domain names,
# project numbers, bucket names). Secrets never go in this file: they are
# files in deploy/secrets, stored with "bm secret <name>".
#
#   bm env init               creates bricksmela.env from bricksmela.env.example
#   bm env                    shows every setting and marks the empty ones
#   bm env set NAME VALUE     sets one, for example:
#                             bm env set BM_R2_ACCOUNT_ID 0123abcd...
#
# The services read the file when they start: run "bm deploy <version>" after
# a change.
. "$(dirname "$0")/lib.sh"
refuse_root

case "${1:-show}" in
  init)
    if [[ -f "$ENV_FILE" ]]; then
      ok "deploy/bricksmela.env already exists: it was not changed"
    else
      cp "$ENV_FILE.example" "$ENV_FILE"
      chmod 644 "$ENV_FILE"
      ok "deploy/bricksmela.env created from the example"
    fi
    echo "    See what is still empty:  bm env"
    ;;

  show)
    [[ -f "$ENV_FILE" ]] || die "deploy/bricksmela.env is missing: bm env init"
    step "Settings in deploy/bricksmela.env"
    while IFS='=' read -r name value; do
      [[ "$name" =~ ^BM_[A-Z0-9_]+$ ]] || continue
      if [[ -n "$value" ]]; then
        printf '    %-34s %s\n' "$name" "$value"
      else
        printf '    %-34s %s(empty)%s\n' "$name" "$c_yellow" "$c_off"
      fi
    done < "$ENV_FILE"
    echo "    Which of the empty ones a deploy needs:  bm doctor app"
    ;;

  set)
    name="${2:-}"
    [[ $# -eq 3 ]] || die "usage: bm env set NAME VALUE   (put a value with spaces in quotes)"
    value="$3"
    [[ -f "$ENV_FILE" ]] || die "deploy/bricksmela.env is missing: bm env init"
    [[ "$name" =~ ^BM_[A-Z0-9_]+$ ]] || die "\"$name\" is not a setting name: they look like BM_R2_ACCOUNT_ID"
    [[ "$value" != *$'\n'* ]] || die "a setting is one line"
    # A secret is named here only by the path of its file inside the container.
    if [[ "$name" =~ (TOKEN|SECRET|PASSWORD|AUTHKEY|_KEY|_SEED|DATABASE_URL|REDIS_URL|SERVICE_ACCOUNT_JSON)$ ]]; then
      die "$name is a secret: it is stored as a file (bm secret), never in bricksmela.env"
    fi
    if [[ "$name" == *_FILE && "$value" != /run/secrets/* && "$value" != /etc/bricksmela/* ]]; then
      die "$name names a file inside the container: /run/secrets/<name>"
    fi
    # The line is replaced where it stands (also when it is commented out in
    # the example), or added at the end.
    tmp="$(mktemp "$ENV_FILE.XXXXXX")"
    NAME="$name" VALUE="$value" awk '
      BEGIN { name = ENVIRON["NAME"]; line = name "=" ENVIRON["VALUE"] }
      !done && (index($0, name "=") == 1 || index($0, "# " name "=") == 1) { print line; done = 1; next }
      { print }
      END { if (!done) print line }
    ' "$ENV_FILE" > "$tmp"
    chmod 644 "$tmp"
    mv -f "$tmp" "$ENV_FILE"
    ok "$name set"
    ;;

  *) die "usage: bm env [init | set NAME VALUE]" ;;
esac
