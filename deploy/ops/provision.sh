#!/usr/bin/env bash
# First setup of a BricksMela server (Ubuntu LTS). Run as root, one phase at
# a time, in this order. deploy/SERVER.md explains the result.
#
#   provision.sh access      SSH keys only, firewall, fail2ban
#   provision.sh admin       the admin user, its key and the status report
#   provision.sh lock-root   no root login over SSH (only after the admin
#                            user has logged in with its key)
#   provision.sh tune        updates, swap, kernel settings, log size; reboot after
#   provision.sh docker      Docker Engine from Docker's signed repository
#
#   provision.sh show <file> prints a file a phase would write, changing nothing:
#                            sshd-open, sshd-locked, fail2ban, sysctl, journald,
#                            docker-daemon, sudoers
#
# Settings, as environment variables:
#   ADMIN_USER           the admin user (default: bricksmela)
#   ADMIN_KEY            its public SSH key (required by "admin")
#   PANEL_PASSWORD_ADDR  address the hosting panel's web terminal logs in
#                        from, as root with the root password (optional)
#   PANEL_KEY_ADDR       address the hosting panel manages the server from,
#                        as root with its own key (optional)
#   SWAP_SIZE            size of the swap file (default: 4G)
#
# Some hosting panels reach the server over SSH as root. Without the two
# PANEL_ addresses those panel features stop working; with them, root can log
# in from those addresses only. The addresses are not kept in this repository.
set -euo pipefail

ADMIN_USER="${ADMIN_USER:-bricksmela}"
ADMIN_KEY="${ADMIN_KEY:-}"
PANEL_PASSWORD_ADDR="${PANEL_PASSWORD_ADDR:-}"
PANEL_KEY_ADDR="${PANEL_KEY_ADDR:-}"
SWAP_SIZE="${SWAP_SIZE:-4G}"

# sshd keeps the first value it reads for each setting, and cloud images ship
# files such as 50-cloud-init.conf that allow passwords. This file sorts
# before them, so its values win.
SSHD_CONF=/etc/ssh/sshd_config.d/00-bricksmela.conf
OPS_DIR="$(cd "$(dirname "$0")" && pwd)"

# The files this script writes

# sshd settings. "open": root may still log in with a key, so nobody is
# locked out before the admin user works. "locked": root is refused, except
# from the hosting panel's addresses.
render_sshd() {
  local stage="$1"
  echo 'PasswordAuthentication no'
  echo 'KbdInteractiveAuthentication no'
  if [[ "$stage" == open ]]; then
    echo 'PermitRootLogin prohibit-password'
  else
    echo 'PermitRootLogin no'
  fi
  echo 'PubkeyAuthentication yes'
  echo 'PermitEmptyPasswords no'
  echo 'MaxAuthTries 3'
  echo 'LoginGraceTime 30'
  echo 'X11Forwarding no'
  if [[ "$stage" == locked ]]; then
    local allow="$ADMIN_USER"
    [[ -n "$PANEL_PASSWORD_ADDR" ]] && allow+=" root@$PANEL_PASSWORD_ADDR"
    [[ -n "$PANEL_KEY_ADDR" ]] && allow+=" root@$PANEL_KEY_ADDR"
    echo 'AllowAgentForwarding no'
    echo "AllowUsers $allow"
  fi
  if [[ -n "$PANEL_PASSWORD_ADDR" ]]; then
    echo "Match Address $PANEL_PASSWORD_ADDR"
    echo '    PasswordAuthentication yes'
    echo '    PermitRootLogin yes'
  fi
  if [[ "$stage" == locked && -n "$PANEL_KEY_ADDR" ]]; then
    echo "Match Address $PANEL_KEY_ADDR"
    echo '    PermitRootLogin prohibit-password'
  fi
}

# fail2ban: four failed logins in ten minutes ban the address in the firewall
# for an hour, longer each time it comes back. The panel is never banned.
render_fail2ban() {
  local ignore='127.0.0.1/8'
  [[ -n "$PANEL_PASSWORD_ADDR" ]] && ignore+=" $PANEL_PASSWORD_ADDR"
  [[ -n "$PANEL_KEY_ADDR" ]] && ignore+=" $PANEL_KEY_ADDR"
  printf '%s\n' '[sshd]' 'enabled = true' 'backend = systemd' 'banaction = ufw' \
    'maxretry = 4' 'findtime = 10m' 'bantime = 1h' 'bantime.increment = true' "ignoreip = $ignore"
}

# Kernel settings: BBR for steadier transfers on mobile networks, a longer
# queue for bursts of new connections, no ICMP redirects or source routing,
# swap only as a last resort, and the overcommit mode Redis needs to save.
render_sysctl() {
  printf '%s\n' \
    'net.core.default_qdisc = fq' \
    'net.ipv4.tcp_congestion_control = bbr' \
    'net.ipv4.tcp_max_syn_backlog = 8192' \
    'net.ipv4.tcp_slow_start_after_idle = 0' \
    'net.ipv4.conf.all.accept_redirects = 0' \
    'net.ipv4.conf.default.accept_redirects = 0' \
    'net.ipv4.conf.all.send_redirects = 0' \
    'net.ipv4.conf.all.accept_source_route = 0' \
    'net.ipv6.conf.all.accept_redirects = 0' \
    'vm.swappiness = 10' \
    'vm.overcommit_memory = 1'
}

# The system log stays under 500 MB and 30 days.
render_journald() {
  printf '%s\n' '[Journal]' 'SystemMaxUse=500M' 'MaxRetentionSec=30day'
}

# Docker: rotated container logs, and containers keep running while the
# Docker daemon itself restarts.
render_docker_daemon() {
  printf '%s\n' '{' '  "log-driver": "json-file",' \
    '  "log-opts": { "max-size": "20m", "max-file": "5" },' '  "live-restore": true' '}'
}

# The admin user needs its password for sudo, except for the read-only
# status report.
render_sudoers() {
  echo "$ADMIN_USER ALL=(root) NOPASSWD: /usr/local/sbin/bm-verify \"\""
}

# Phases

need_root() {
  [[ $EUID -eq 0 ]] || { echo "run this phase as root" >&2; exit 1; }
}

# Writes the sshd settings and reloads sshd; puts the old file back when the
# new one is not valid.
install_sshd() {
  local stage="$1" backup=''
  if [[ -f "$SSHD_CONF" ]]; then
    backup="$(mktemp)"
    cp "$SSHD_CONF" "$backup"
  fi
  render_sshd "$stage" > "$SSHD_CONF"
  if sshd -t; then
    systemctl reload ssh
    [[ -n "$backup" ]] && rm -f "$backup"
    return 0
  fi
  if [[ -n "$backup" ]]; then mv "$backup" "$SSHD_CONF"; else rm -f "$SSHD_CONF"; fi
  echo "the new sshd settings are not valid: nothing was changed" >&2
  return 1
}

phase_access() {
  need_root
  apt-get update
  apt-get install -y ufw fail2ban
  install_sshd open

  # Only SSH is open. Port 443 is opened for Cloudflare alone when Nginx is
  # started (OPERATIONS.md, section 1).
  ufw default deny incoming
  ufw default allow outgoing
  ufw allow 22/tcp
  ufw --force enable

  render_fail2ban > /etc/fail2ban/jail.d/sshd.local
  systemctl enable --now fail2ban
  systemctl restart fail2ban
  echo "Done. Passwords are refused over SSH; root still logs in with its key."
}

phase_admin() {
  need_root
  : "${ADMIN_KEY:?set ADMIN_KEY to the public SSH key of $ADMIN_USER}"
  id "$ADMIN_USER" >/dev/null 2>&1 || useradd -m -s /bin/bash "$ADMIN_USER"
  # adm and systemd-journal: read the logs without sudo.
  usermod -aG sudo,adm,systemd-journal "$ADMIN_USER"
  install -d -m 700 -o "$ADMIN_USER" -g "$ADMIN_USER" "/home/$ADMIN_USER/.ssh"
  printf '%s\n' "$ADMIN_KEY" > "/home/$ADMIN_USER/.ssh/authorized_keys"
  chown "$ADMIN_USER:$ADMIN_USER" "/home/$ADMIN_USER/.ssh/authorized_keys"
  chmod 600 "/home/$ADMIN_USER/.ssh/authorized_keys"
  chmod 750 "/home/$ADMIN_USER"

  install -m 755 -o root -g root "$OPS_DIR/bm-verify.sh" /usr/local/sbin/bm-verify
  render_sudoers > /etc/sudoers.d/91-bricksmela-verify
  chmod 440 /etc/sudoers.d/91-bricksmela-verify
  visudo -cf /etc/sudoers.d/91-bricksmela-verify

  echo "Done. Now, before \"lock-root\":"
  echo "  1. set the sudo password:  passwd $ADMIN_USER"
  echo "  2. in a second session, log in as $ADMIN_USER with its key and run: sudo whoami"
}

phase_lock_root() {
  need_root
  # grep reads the whole journal (no -q): stopping at the first match would
  # end journalctl with a broken pipe, which "pipefail" counts as a failure
  # and this check would then read as "never logged in".
  if ! journalctl -u ssh --no-pager | grep "Accepted publickey for $ADMIN_USER " > /dev/null; then
    echo "$ADMIN_USER has not logged in with its key yet: root stays open" >&2
    exit 1
  fi
  install_sshd locked
  echo "Done. Root is refused over SSH; log in as $ADMIN_USER and use sudo."
}

phase_tune() {
  need_root
  apt-get update
  DEBIAN_FRONTEND=noninteractive apt-get -y -o Dpkg::Options::=--force-confold full-upgrade
  apt-get -y autoremove --purge

  # Security updates install themselves every day.
  apt-get install -y unattended-upgrades
  printf '%s\n' 'APT::Periodic::Update-Package-Lists "1";' 'APT::Periodic::Unattended-Upgrade "1";' \
    > /etc/apt/apt.conf.d/20auto-upgrades

  # A small swap file is a cushion for a short spike, not extra memory: every
  # container has its own limit (docker-compose.yml).
  if ! swapon --show | grep -q /swapfile; then
    fallocate -l "$SWAP_SIZE" /swapfile
    chmod 600 /swapfile
    mkswap /swapfile
    swapon /swapfile
    echo '/swapfile none swap sw 0 0' >> /etc/fstab
  fi

  echo tcp_bbr > /etc/modules-load.d/bbr.conf
  modprobe tcp_bbr
  render_sysctl > /etc/sysctl.d/90-bricksmela.conf
  sysctl --system > /dev/null

  mkdir -p /etc/systemd/journald.conf.d
  render_journald > /etc/systemd/journald.conf.d/size.conf
  systemctl restart systemd-journald
  echo "Done. Reboot now, then check the result with: sudo bm-verify"
}

phase_docker() {
  need_root
  apt-get install -y ca-certificates curl
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  chmod a+r /etc/apt/keyrings/docker.asc
  . /etc/os-release
  echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${VERSION_CODENAME} stable" \
    > /etc/apt/sources.list.d/docker.list
  apt-get update
  apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
  render_docker_daemon > /etc/docker/daemon.json
  systemctl restart docker
  # The admin user is not put in the docker group: that group is root
  # without a password. Docker commands are run with sudo.
  docker version --format 'server {{.Server.Version}}'
  docker compose version
}

case "${1:-}" in
  access)    phase_access ;;
  admin)     phase_admin ;;
  lock-root) phase_lock_root ;;
  tune)      phase_tune ;;
  docker)    phase_docker ;;
  show)
    case "${2:-}" in
      sshd-open)     render_sshd open ;;
      sshd-locked)   render_sshd locked ;;
      fail2ban)      render_fail2ban ;;
      sysctl)        render_sysctl ;;
      journald)      render_journald ;;
      docker-daemon) render_docker_daemon ;;
      sudoers)       render_sudoers ;;
      *) echo "usage: provision.sh show sshd-open|sshd-locked|fail2ban|sysctl|journald|docker-daemon|sudoers" >&2; exit 2 ;;
    esac ;;
  *) echo "usage: provision.sh access|admin|lock-root|tune|docker|show <file>" >&2; exit 2 ;;
esac
