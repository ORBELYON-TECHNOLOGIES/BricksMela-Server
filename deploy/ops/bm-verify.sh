#!/bin/sh
# Read-only status report of the server. It changes nothing.
#
# provision.sh installs it as /usr/local/sbin/bm-verify. The admin user may
# run it with sudo without a password, and nothing else:
#   sudo bm-verify
export LC_ALL=C PATH=/usr/sbin:/usr/bin:/sbin:/bin
SSHD_CONF=/etc/ssh/sshd_config.d/00-bricksmela.conf

echo "== ssh"
sshd -T | grep -E '^(port|permitrootlogin|passwordauthentication|kbdinteractiveauthentication|allowusers|maxauthtries) '
# What root is allowed from each address with its own rules (the hosting
# panel) and from anywhere else (192.0.2.1 stands for the internet).
for addr in $(awk '$1 == "Match" && $2 == "Address" { print $3 }' "$SSHD_CONF" 2>/dev/null) 192.0.2.1; do
  echo "root from $addr: $(sshd -T -C user=root,addr="$addr",host="$addr" | grep -E '^(permitrootlogin|passwordauthentication) ' | tr '\n' ' ')"
done

echo "== firewall"
ufw status verbose

echo "== fail2ban"
fail2ban-client status sshd

echo "== sudo"
ls -l /etc/sudoers.d
getent group sudo

echo "== memory"
swapon --show
free -m

echo "== disk"
df -h /

echo "== docker"
if command -v docker >/dev/null; then
  docker version --format '{{.Server.Version}}'
  docker image ls --format '{{.Repository}}:{{.Tag}} {{.Size}}'
  docker ps --all --format '{{.Names}} {{.Status}}'
else
  echo "not installed"
fi

echo "== updates"
apt list --upgradable 2>/dev/null | grep -c upgradable
if [ -f /var/run/reboot-required ]; then echo "reboot required"; else echo "no reboot pending"; fi

echo "== listening"
ss -tlnp
