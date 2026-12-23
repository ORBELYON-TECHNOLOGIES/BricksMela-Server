#!/usr/bin/env bash
# The off-server copy of everything that exists only on this server:
# deploy/secrets, deploy/certs and deploy/bricksmela.env, as one encrypted
# file.
#
#   bm secrets export            writes ~/bricksmela-secrets-<date>.enc
#   bm secrets restore <file>    unpacks such a file on a new server
#
# Why it matters: secrets/pgbackrest.env holds the two passphrases that
# decrypt the database backups, and field_key and index_key encrypt personal
# data inside the database. If this server's disk is lost and no copy exists,
# the backups in R2 cannot be read.
#
# The file is encrypted with a passphrase you type (AES-256, key derived with
# PBKDF2). Keep the passphrase in a password manager and the file somewhere
# other than this server. Export again whenever a secret changes.
#
# To open a copy without this script:
#   openssl enc -d -aes-256-cbc -pbkdf2 -iter 600000 -md sha256 -in <file> | tar -xzf -
. "$(dirname "$0")/lib.sh"
refuse_root

cipher=(-aes-256-cbc -pbkdf2 -iter 600000 -md sha256)
min_length=12

# The passphrase is read from the keyboard and handed to openssl in that one
# process's environment: it is never on a command line or in a file.
ask() {
  local reply
  read -r -s -p "$1" reply
  [[ -t 0 ]] && echo >&2
  printf '%s' "$reply"
}
encrypt() { BM_COPY_PASSPHRASE="$passphrase" openssl enc "${cipher[@]}" -salt -pass env:BM_COPY_PASSPHRASE -out "$1"; }
decrypt() { BM_COPY_PASSPHRASE="$passphrase" openssl enc -d "${cipher[@]}" -pass env:BM_COPY_PASSPHRASE -in "$1" 2>/dev/null; }

# Whatever is half-made when the script stops is removed.
tmp='' stage=''
cleanup() {
  [[ -z "$tmp" ]] || rm -f "$tmp"
  [[ -z "$stage" ]] || rm -rf "$stage"
}
trap cleanup EXIT

# Lists the files (not folders) of an encrypted copy, one per line.
files_in() { decrypt "$1" | tar -tzf - 2>/dev/null | grep -v '/$' | sort; }

export_copy() {
  local items=() item out expected found
  for item in secrets certs bricksmela.env; do
    [[ -e "$DEPLOY_DIR/$item" ]] && items+=("$item")
  done
  [[ -d "$SECRETS_DIR" && -n "$(ls -A "$SECRETS_DIR")" ]] || die "there are no secrets yet: bm secrets"

  echo "Choose a passphrase of at least $min_length characters. Without it the copy cannot be opened."
  passphrase="$(ask "Passphrase (nothing is shown): ")"
  [[ ${#passphrase} -ge $min_length ]] || die "the passphrase needs at least $min_length characters: nothing was written"
  [[ "$(ask "The same passphrase again: ")" == "$passphrase" ]] || die "the two entries differ: nothing was written"

  out="$HOME/bricksmela-secrets-$(date -u +%Y%m%d-%H%M%S).enc"
  umask 077
  tmp="$(mktemp "$out.XXXXXX")"
  tar -C "$DEPLOY_DIR" -czf - "${items[@]}" | encrypt "$tmp"

  # Proof that the copy opens with this passphrase and holds every file.
  expected="$(cd "$DEPLOY_DIR" && find "${items[@]}" -type f | sort)"
  found="$(files_in "$tmp")" || die "the copy could not be read back: nothing was kept"
  [[ "$found" == "$expected" ]] || die "the copy does not hold the same files as the server: nothing was kept"

  mv "$tmp" "$out"
  tmp=''
  ok "$(wc -l <<< "$found") files written to $out"
  echo "    size      $(stat -c %s "$out") bytes"
  echo "    sha256    $(sha256sum "$out" | cut -d' ' -f1)"
  echo "    Read back with your passphrase: it opens and holds every file."
  echo
  echo "    1. Copy it to your own computer, from there:   scp <server>:${out##*/} ."
  echo "    2. Keep it and the passphrase in two different places."
  echo "    3. Remove it here:   rm \"$out\""
}

restore_copy() {
  local file="${1:-}" item listing
  [[ -n "$file" && -f "$file" ]] || die "usage: bm secrets restore <file>"
  # A server that already has secrets is not a new server: replacing its keys
  # would make its database unreadable.
  if [[ -d "$SECRETS_DIR" && -n "$(ls -A "$SECRETS_DIR")" ]] || [[ -d "$CERTS_DIR" && -n "$(ls -A "$CERTS_DIR")" ]] \
    || [[ -e "$ENV_FILE" ]]; then
    die "this server already has secrets, certificates or a settings file: restore is for a new server, and nothing was changed"
  fi

  passphrase="$(ask "Passphrase of the copy (nothing is shown): ")"
  listing="$(decrypt "$file" | tar -tzf - 2>/dev/null)" || die "the copy could not be opened: wrong passphrase or damaged file"
  [[ -n "$listing" ]] || die "the copy could not be opened: wrong passphrase or damaged file"
  # Only the three things an export holds may come out of it.
  if grep -vqE '^(secrets/|certs/|secrets/[^/]+|certs/[^/]+|bricksmela\.env)$' <<< "$listing"; then
    die "the copy holds files that an export never contains: nothing was changed"
  fi

  umask 077
  stage="$(mktemp -d "$DEPLOY_DIR/.restore.XXXXXX")"
  # -p keeps the permissions each file had on the old server. The containers
  # read most secrets as their own unprivileged users, so those files are
  # readable by all inside a folder only the admin user can enter; without
  # -p the umask would close them and no service could start.
  decrypt "$file" | tar -xzpf - -C "$stage" --no-same-owner
  rmdir "$SECRETS_DIR" "$CERTS_DIR" 2>/dev/null || true
  for item in secrets certs bricksmela.env; do
    [[ -e "$stage/$item" ]] && mv "$stage/$item" "$DEPLOY_DIR/$item"
  done
  mkdir -p "$SECRETS_DIR" "$CERTS_DIR"
  chmod 700 "$SECRETS_DIR" "$CERTS_DIR"
  ok "$(grep -vc '/$' <<< "$listing") files restored into deploy/"
  echo "    See what the server has now:  bm doctor"
}

case "${1:-}" in
  export)  export_copy ;;
  restore) shift; restore_copy "$@" ;;
  *) die "usage: bm secrets export   |   bm secrets restore <file>" ;;
esac
