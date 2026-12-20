#!/usr/bin/env bash
# One-time hardening of the Stage A VPS (Ubuntu LTS), run as root once
# (SEC-03): a deploy user with SSH keys only, root login off, a non-default
# SSH port, fail2ban, automatic security updates, a firewall that only opens
# SSH and 443 (Cloudflare reaches Nginx on 443), and Docker from Docker's
# signed repository.
#   sudo DEPLOY_KEY="ssh-ed25519 AAAA... owner" SSH_PORT=2222 ./provision.sh
set -euo pipefail
: "${DEPLOY_KEY:?set DEPLOY_KEY to the public SSH key of the deploy user}"
SSH_PORT="${SSH_PORT:-2222}"

apt-get update
apt-get install -y --no-install-recommends ufw fail2ban unattended-upgrades ca-certificates curl gnupg

# Deploy user: key-only login, docker group, no password.
id deploy >/dev/null 2>&1 || adduser --disabled-password --gecos "" deploy
install -d -m 700 -o deploy -g deploy /home/deploy/.ssh
printf '%s\n' "$DEPLOY_KEY" > /home/deploy/.ssh/authorized_keys
chown deploy:deploy /home/deploy/.ssh/authorized_keys
chmod 600 /home/deploy/.ssh/authorized_keys

# SSH: keys only, no root, non-default port.
cat > /etc/ssh/sshd_config.d/10-bricksmela.conf <<CONF
Port ${SSH_PORT}
PermitRootLogin no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
AllowUsers deploy
MaxAuthTries 3
LoginGraceTime 30
X11Forwarding no
CONF
sshd -t

# fail2ban for SSH.
cat > /etc/fail2ban/jail.d/sshd.local <<CONF
[sshd]
enabled = true
port = ${SSH_PORT}
maxretry = 5
findtime = 10m
bantime = 1h
CONF
systemctl enable --now fail2ban

# Automatic security updates (SEC-18: critical fixes within 48 hours).
cat > /etc/apt/apt.conf.d/20auto-upgrades <<CONF
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
CONF
systemctl enable --now unattended-upgrades

# Firewall: SSH and HTTPS only. PostgreSQL and Redis stay on the Docker
# private network (SEC-04); Grafana and Jaeger bind to 127.0.0.1.
ufw default deny incoming
ufw default allow outgoing
ufw allow "${SSH_PORT}/tcp"
ufw allow 443/tcp
ufw --force enable

# Docker Engine from Docker's signed repository.
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
. /etc/os-release
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${VERSION_CODENAME} stable" \
  > /etc/apt/sources.list.d/docker.list
apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin
usermod -aG docker deploy

# 4 GB swap as an emergency buffer (section 32.2).
if ! swapon --show | grep -q /swapfile; then
  fallocate -l 4G /swapfile && chmod 600 /swapfile && mkswap /swapfile && swapon /swapfile
  echo '/swapfile none swap sw 0 0' >> /etc/fstab
fi

systemctl restart ssh
echo "Done. Log in as deploy on port ${SSH_PORT} before closing this session."
