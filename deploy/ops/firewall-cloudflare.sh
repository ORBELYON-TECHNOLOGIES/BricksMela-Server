#!/usr/bin/env bash
# Lets only Cloudflare's network reach port 443 (SEC-02). Everyone else gets
# no answer at all, so the server cannot be reached around Cloudflare.
#
#   bm firewall apply     fetches Cloudflare's address list, writes the rules,
#                         keeps them across restarts and refreshes them weekly
#   bm firewall ensure    does the same, unless the rules are already in force
#   bm firewall status    the rules in force and the age of the list
#   bm firewall show      prints the rules it would write, changing nothing
#   bm firewall remove    takes the rules and the timers away again
#
# Why ufw alone is not enough: Docker publishes a container's port with its
# own packet rules, and those are consulted before ufw's. "ufw deny 443" does
# not close a port Docker has published. Docker keeps one chain for the
# administrator, DOCKER-USER, which it never empties; the rule goes there.
# Port 443 therefore needs no ufw rule, and SSH stays under ufw as before.
#
# The rules, in words: a new connection from the internet to port 443 is
# sent to the chain BM-EDGE, which lets Cloudflare's ranges through and drops
# the rest. Connections the containers open themselves are not touched.
#
# This is the second lock. The first is in nginx.conf: Nginx only talks to a
# client that shows Cloudflare's certificate (Authenticated Origin Pulls).
# The server has no IPv6 address, so only IPv4 is handled.
. "$(dirname "$0")/lib.sh"

LIST="$STATE_DIR/cloudflare-ips-v4.txt"
LIST_URL="https://www.cloudflare.com/ips-v4"
UNIT_DIR=/etc/systemd/system
PORT=443

# The interface the internet arrives on.
public_interface() {
  ip -o -4 route show to default | awk '{ for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }'
}

# Downloads the list and keeps it only when every line is an IPv4 range and
# the number of ranges is plausible: a broken download must never become an
# empty rule set that shuts Cloudflare out.
fetch_list() {
  local tmp count
  mkdir -p "$STATE_DIR"
  tmp="$(mktemp "$STATE_DIR/.cloudflare-ips.XXXXXX")"
  if ! curl -fsS --max-time 20 "$LIST_URL" -o "$tmp"; then
    rm -f "$tmp"
    return 1
  fi
  # Unix line ends, no empty lines, and a line end after the last range.
  sed -i -e 's/\r$//' -e '/^$/d' -e '$a\' "$tmp"
  count="$(grep -Ec '^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$' "$tmp" || true)"
  if [[ "$count" -lt 5 || "$count" -gt 200 || "$count" -ne "$(grep -c '' "$tmp")" ]]; then
    rm -f "$tmp"
    return 1
  fi
  chmod 644 "$tmp"
  mv -f "$tmp" "$LIST"
}

# The chain BM-EDGE in the form iptables-restore reads. Loaded in one step,
# so there is never a moment with half a list.
render_chain() {
  local range
  echo '*filter'
  echo ':BM-EDGE - [0:0]'
  while read -r range; do
    echo "-A BM-EDGE -s $range -j RETURN"
  done < "$LIST"
  echo '-A BM-EDGE -j DROP'
  echo 'COMMIT'
}

# The rule in DOCKER-USER that sends new connections to port 443 to BM-EDGE.
# Docker has already rewritten the destination when a packet gets here, so
# the port is taken from the connection as it first arrived.
jump_rule() {
  echo "-i $1 -p tcp -m conntrack --ctorigdstport $PORT --ctdir ORIGINAL -j BM-EDGE"
}

write_rules() {
  local interface rule
  [[ -s "$LIST" ]] || die "there is no saved Cloudflare address list: bm firewall apply"
  interface="$(public_interface)"
  [[ -n "$interface" ]] || die "no default network route found: the rules were not changed"
  render_chain | iptables-restore --noflush
  # Docker creates this chain when it starts; at boot this runs first.
  iptables -N DOCKER-USER 2>/dev/null || true
  read -r -a rule <<< "$(jump_rule "$interface")"
  iptables -C DOCKER-USER "${rule[@]}" 2>/dev/null || iptables -I DOCKER-USER 1 "${rule[@]}"
}

# Writes the unit files. Both services start root's copy of this script, not
# the one in the checkout (lib.sh, "Root's timers").
write_units() {
  cat > "$UNIT_DIR/bricksmela-edge-firewall.service" <<EOF
[Unit]
Description=BricksMela: only Cloudflare reaches port $PORT
Wants=network-online.target
After=network-online.target
Before=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/bash $ROOT_OPS_DIR/firewall-cloudflare.sh restore

[Install]
WantedBy=multi-user.target
EOF
  cat > "$UNIT_DIR/bricksmela-edge-firewall-refresh.service" <<EOF
[Unit]
Description=BricksMela: refresh Cloudflare's address list
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
ExecStart=/bin/bash $ROOT_OPS_DIR/firewall-cloudflare.sh refresh
EOF
  cat > "$UNIT_DIR/bricksmela-edge-firewall-refresh.timer" <<EOF
[Unit]
Description=BricksMela: refresh Cloudflare's address list every week

[Timer]
OnCalendar=weekly
RandomizedDelaySec=1h
Persistent=true

[Install]
WantedBy=timers.target
EOF
  systemctl daemon-reload
}

install_units() {
  install_root_scripts
  write_units
  systemctl enable bricksmela-edge-firewall.service
  systemctl enable --now bricksmela-edge-firewall-refresh.timer
}

in_force() {
  iptables -S DOCKER-USER 2>/dev/null | grep -q -- '-j BM-EDGE'
}

status() {
  step "Rules for port $PORT"
  if in_force; then
    iptables -S DOCKER-USER | grep -- '-j BM-EDGE' | sed 's/^/    /'
    echo "    Cloudflare ranges allowed: $(iptables -S BM-EDGE | grep -c -- '-j RETURN'); everything else is dropped"
    echo "    address list saved on: $(date -r "$LIST" '+%Y-%m-%d %H:%M %Z' 2>/dev/null || echo unknown)"
  else
    warn "no rule is in force: port $PORT answers anyone once Nginx runs (bm firewall apply)"
  fi
}

apply() {
  local driver
  # DOCKER-USER exists only while Docker writes its rules with iptables,
  # which is its default. With its nftables mode these rules would be ignored.
  driver="$(docker info --format '{{.FirewallBackend.Driver}}' 2>/dev/null || true)"
  [[ "$driver" != nftables* ]] || die "Docker is set to its nftables firewall mode, where this script's rules have no effect: nothing was changed"
  step "Fetching Cloudflare's address list"
  fetch_list || die "the list could not be fetched or did not look right: nothing was changed"
  ok "$(wc -l < "$LIST") ranges"
  step "Writing the rules"
  write_rules
  install_units
  status
  echo "    Test from outside: https://<server address> must time out; the site through Cloudflare must work."
}

case "${1:-}" in
  apply)
    require_root "$@"
    apply
    ;;
  ensure)
    # Run by "bm release" before Nginx first starts, so that port 443 never
    # answers anyone but Cloudflare.
    require_root "$@"
    if in_force; then ok "only Cloudflare reaches port $PORT"; else apply; fi
    ;;
  refresh)
    # Run weekly by the timer. A failed download keeps the list in force.
    require_root "$@"
    if fetch_list; then write_rules; ok "list refreshed: $(wc -l < "$LIST") ranges"; else die "refresh failed: the saved list stays in force"; fi
    ;;
  units)
    # Run by "bm install" and by every release: writes the unit files again
    # when they are installed, and nothing otherwise.
    require_root "$@"
    if [[ -f "$UNIT_DIR/bricksmela-edge-firewall.service" ]]; then write_units; fi
    ;;
  restore)
    # Run at every start of the server, before Docker, from the saved list.
    require_root "$@"
    write_rules
    ;;
  status)
    require_root "$@"
    status
    ;;
  show)
    [[ -s "$LIST" ]] || die "there is no saved list yet; \"bm firewall apply\" fetches $LIST_URL"
    render_chain
    echo "iptables -I DOCKER-USER 1 $(jump_rule "$(public_interface)")"
    ;;
  remove)
    require_root "$@"
    systemctl disable --now bricksmela-edge-firewall-refresh.timer bricksmela-edge-firewall.service 2>/dev/null || true
    rm -f "$UNIT_DIR"/bricksmela-edge-firewall{.service,-refresh.service,-refresh.timer}
    systemctl daemon-reload
    while read -r _ _ rest; do
      read -r -a rule <<< "$rest"
      iptables -D DOCKER-USER "${rule[@]}"
    done < <(iptables -S DOCKER-USER 2>/dev/null | grep -- '-j BM-EDGE' || true)
    iptables -F BM-EDGE 2>/dev/null || true
    iptables -X BM-EDGE 2>/dev/null || true
    ok "rules and timers removed: port $PORT answers anyone again"
    ;;
  *) die "usage: bm firewall apply|ensure|status|show|remove" ;;
esac
