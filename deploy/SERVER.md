# The BricksMela production server

This file is the map of the server: what is on it, who can reach it, which
command does what, and where every file lives. Read it before changing
anything on the server. `OPERATIONS.md` is the runbook for the day-to-day work
(deploys, backups, monitoring, incidents).

The server's address, the hosting panel's addresses and every password are
kept in the owner's password manager, never in this repository.

## 1. The server

| | |
|---|---|
| Role | Stage A: everything on one VPS (`docker-compose.yml`) |
| Size | 8 vCPU, 32 GB RAM, 200 GB NVMe disk, one public IPv4 address |
| Location | India (Mumbai) |
| System | Ubuntu 26.04 LTS |
| Set up | 22 and 23 December 2026 |

One server has no spare: if it fails, the service is down until it is back or
the backup is restored on a new one (`OPERATIONS.md`, section 3).

## 2. Who can log in

| Who | How | Used for |
|---|---|---|
| `bricksmela` | SSH key only | All work. Root rights through `sudo`, which asks for this user's password |
| `root` from the internet | Refused | |
| `root` from the hosting panel's web terminal | Root password, from one address of the hosting company | Emergency only |
| `root` from the hosting panel's management address | The panel's own key | The panel's SSH-key page |

- Passwords are refused over SSH everywhere except the panel's web terminal.
- `bricksmela` is not in the `docker` group: that group is root without a
  password. The `bm` command asks for `sudo` by itself when a task needs Docker.
- One command runs as root without the password: `bm verify`, the read-only
  security report.
- The hosting panel reaches the server over SSH. If the hosting company
  changes its addresses, the panel's terminal stops working until the two
  addresses are updated: run `provision.sh lock-root` again with the new
  `PANEL_PASSWORD_ADDR` and `PANEL_KEY_ADDR`. Key login as `bricksmela` is
  not affected.
- Keep a second key for `bricksmela` off the main computer. Without one, the
  panel's terminal is the only other way in.

## 3. The one command: `bm`

Everything on the server is done with `bm <task>`. `bm help` lists the tasks
in the order they are used. Each task is a script in `deploy/ops`, with its
own explanation at the top; `deploy/bm` only names them.

| Task | What it does | Script |
|---|---|---|
| `bm status` | The version in service, every container, API readiness, disk, memory | `status.sh` |
| `bm doctor` | Pre-flight check: what is ready, what is missing and how to fix it | `doctor.sh` |
| `bm update` | Fetches the latest code from GitHub; changes nothing in service | `bm` |
| `bm build <version>` | Builds the images of a version from the checked-out code | `build-images.sh` |
| `bm deploy <version>` | Puts a version into service without downtime; puts the old one back if the new one does not start | `deploy.sh` |
| `bm rollback` | Goes back to the version before | `deploy.sh` |
| `bm logs`, `ps`, `restart`, `stop`, `up` | One service at a time | `bm` |
| `bm secrets` | Creates the secrets the server makes for itself | `init-secrets.sh` |
| `bm secrets export`, `restore <file>` | One encrypted file of the secrets, certificates and settings, to keep off the server; unpacks it on a new server | `secrets-backup.sh` |
| `bm secret <name>` | Stores a provider key or certificate without showing it | `set-secret.sh` |
| `bm env` | The settings that are not secret (`bricksmela.env`) | `env.sh` |
| `bm alerts telegram`, `test` | Sends the server's alerts to a Telegram chat; sends a test message | `alerts.sh` |
| `bm migrate` | Applies the database migrations | `bm` |
| `bm db roles` | Logins for the two restricted database roles | `db-roles.sh` |
| `bm backup …` | Backup settings, repository, backups and their schedule | `backup.sh` |
| `bm firewall …` | Lets only Cloudflare reach port 443 | `firewall-cloudflare.sh` |
| `bm admin create`, `bm pincodes` | A Super Admin account; the PIN code directory | `bm` |
| `bm verify` | Security report: SSH rules, firewall, fail2ban, updates, open ports | `bm-verify.sh` |

Three things every task follows:

- **It checks before it changes.** `bm deploy` and `bm up` run the pre-flight
  check first and touch nothing when something is missing.
- **It never shows a secret.** Secrets are typed with the screen silent,
  generated on the server, and passed to programs on standard input.
- **One at a time.** A deploy, a migration and a restart cannot run together;
  the second one is refused.

Two scripts are not `bm` tasks: `ops/provision.sh` (first setup of the
operating system, section 4) and `ops/restore-drill.sh` (replaces the
database with the backup; only ever on a drill server).

## 4. How the operating system was set up

`ops/provision.sh` holds the whole first setup, one phase per row. On this
server the phases were run by hand as the same commands, and the files the
script writes were compared with the server's files: they are identical.

| Phase | What it does | Files it writes on the server |
|---|---|---|
| `access` | SSH keys only; firewall with only port 22 open; fail2ban | `/etc/ssh/sshd_config.d/00-bricksmela.conf`, `/etc/fail2ban/jail.d/sshd.local` |
| `admin` | The `bricksmela` user, its key, the security report | `/home/bricksmela/.ssh/authorized_keys`, `/usr/local/sbin/bm-verify`, `/etc/sudoers.d/91-bricksmela-verify` |
| `lock-root` | Refuses root over SSH | `/etc/ssh/sshd_config.d/00-bricksmela.conf` |
| `tune` | Updates, 4 GB swap, kernel settings, log size limit | `/swapfile`, `/etc/fstab`, `/etc/modules-load.d/bbr.conf`, `/etc/sysctl.d/90-bricksmela.conf`, `/etc/systemd/journald.conf.d/size.conf`, `/etc/apt/apt.conf.d/20auto-upgrades` |
| `docker` | Docker Engine and Compose from Docker's repository | `/etc/apt/sources.list.d/docker.list`, `/etc/docker/daemon.json` |

`provision.sh show <file>` prints what a phase would write without changing
anything. Each setting is explained in a comment beside it in the script.

## 5. Where things live

```
/opt/bricksmela/server/          this repository, branch bricksmela-server
  Dockerfile                     the API, worker and migrate image
  safety/                        the photo safety image
  deploy/
    bm                           the one command
    ops/                         one script per task, and lib.sh they share
    docker-compose.yml           the services, their limits and their secrets
    docker-compose.observability.yml   metrics, logs, traces, alerts
    nginx.conf                   TLS and load balancing in front of the API
    bricksmela.env               settings that are not secret   (server only)
    secrets/                     one file per secret            (server only)
    certs/                       TLS certificates for Nginx     (server only)
    password-denylist.txt        common passwords to refuse     (server only)

/usr/local/bin/bm                starts deploy/bm from any folder ("bm install")
/usr/local/sbin/bm-verify        the security report ("bm install")
/var/lib/bricksmela/             what the server remembers between commands:
  releases.log                   one line per deploy: time, version, commit, result
  cloudflare-ips-v4.txt          Cloudflare's addresses, for the firewall
/etc/systemd/system/bricksmela-* the backup timers and the firewall units
                                 ("bm backup schedule", "bm firewall apply")
```

- The four entries marked "server only" are in `.gitignore`. They exist on
  the server and nowhere in the repository.
- The server reads the repository with a deploy key that can only read this
  one repository (`/home/bricksmela/.ssh/github_deploy`).
- The programs are not files in a folder: they are inside the Docker images
  (`bricksmela-backend:<version>` holds the API, the worker and migrate).
- Data lives in Docker volumes (`pgdata`, `redisdata`), not in this folder.
  Photos and backups live in Cloudflare R2, not on the server.

## 6. Secrets

- `bm secrets` makes the passwords and keys the server needs for itself: the
  database and Redis passwords, the token seed, the two encryption keys, the
  support-email secret and the Grafana password.
- `bm backup configure` writes the backup settings with two passphrases that
  encrypt the backups. `bm db roles` writes the database logins of the API
  and of the metrics exporter.
- Provider secrets come from the provider's own dashboard. The owner stores
  each with `bm secret <name>`; nobody else sees them.
- The `secrets` folder is closed to everyone but `bricksmela`. The files
  inside are readable by all, because each container reads its secrets as its
  own user.
- Keep an encrypted copy of the whole `secrets` folder off the server:
  `bm secrets export` writes it (with the certificates and the settings
  file) to the admin user's home folder, encrypted with a passphrase you
  type. Copy it to your own computer and export again after any change.
  Without `field_key` and `index_key` the personal data in the database
  cannot be read again; without `pgbackrest.env` no backup can be restored.
- In production the API and the worker refuse to start while a required
  provider setting is missing, and name it in the log
  (`internal/platform/config/config.go`, `productionChecks`). `bm doctor`
  gives the same answer before anything is touched. Migrations need the
  database only, so the schema can be prepared before the provider accounts
  exist.

## 7. Changing the server

1. Change the file in the repository, never only on the server.
2. Commit and push; on the server, `bm update`.
3. `bm build <new version>`, then `bm deploy <new version>`.
4. `bm status`, and `bm rollback` if it is not right.

A change made by hand on the server is lost at the next rebuild and unknown to
the next person. If one was necessary, write it into the scripts and this file
the same day.

Git on Windows does not record that a script may be executed. `bm` starts the
scripts with `bash`, so that does not matter; a script started directly needs
`bash deploy/ops/<name>.sh`.
