# FireStarter

A self-hosted, Coolify-style PaaS that deploys git repositories as **Firecracker microVMs**:

- **Unikernels** built with [KraftKit](https://github.com/unikraft/kraftkit) (`kraft build --plat fc`). This covers both Kraftfiles that build Unikraft from source and runtime-based ones (`runtime: base:latest`, `node`, `python`…), including Dockerfile rootfs.
- **Linux microVMs** built from a Dockerfile (`docker build` → ext4 rootfs → booted with a Linux kernel you provide), or straight from a **container image** such as `nginx:1.27`.

One static Go binary serves the dashboard, the REST API, the webhook receivers and an optional domain reverse proxy, and doubles as the command line client.

## Features

| Area | What you get |
|---|---|
| Git | Public repos, per-app **SSH deploy keys** (ed25519, generated), **GitHub Apps** (one-click manifest flow or existing app; short-lived installation tokens), **Forgejo/Gitea** sources with an access token, repository browser |
| Webhooks | Per-app endpoint `/webhooks/app/<id>` (GitHub or Forgejo/Gitea, HMAC-SHA256 verified, JSON or form-encoded). Source-level endpoint `/webhooks/source/<id>` for the GitHub App webhook or an org-wide Forgejo hook, which deploys every app tracking the pushed repo and branch |
| Deployments | Queue with global concurrency limit, live build logs, cancel, build timeout. Rollout replaces the VM only after a successful build; **automatic rollback** if the new VM fails to boot; optional **zero-downtime** rollout. One-click boot of earlier deployments (artifacts kept for N deployments) |
| Runtime | vCPUs, memory, SMT, memory balloon with free page reporting (microVMs), **encrypted environment variables** (form or .env paste), app args, extra kernel args, full cmdline override with placeholders, restart policy (always / on-failure / never) with crash-loop backoff, HTTP health checks, live serial console. VMs keep running across FireStarter restarts and are reattached |
| Networking | Linux bridge + tap per VM, static IP per app, NAT (optionally only out of one interface), guest DNS, host **port forwards** (nftables DNAT, also from localhost), per-VM egress block, per-VM bandwidth limit (Firecracker rate limiter), VM-to-VM isolation, **private networks** between chosen apps, Docker FORWARD-DROP workaround, generated ruleset viewable in the UI |
| Access | **Shell into microVMs** from the dashboard (xterm.js) or `firestarter shell`, through a small guest agent over vsock; the **CLI** for deploys, logs, env and app control |
| Notifications | **Telegram** and a signed **webhook** for deploys, crashes, failing health checks and low disk space, system-wide or per app |
| Scale to zero | Per app: idle VMs are suspended to a Firecracker snapshot (or shut down) after N minutes without traffic and resumed by the next HTTP request or TCP connection, which waits for the guest instead of failing; falls back to a cold boot when a snapshot can't be used |
| Proxy | Two modes: the **built-in** host-name reverse proxy with optional Let's Encrypt, or **Traefik**, which reads routes, TLS settings and per-app middlewares from FireStarter through its HTTP provider |
| Monitoring | Host CPU / memory / disk / load / network and per-VM CPU, RSS and guest network, sampled every 5 s with 1 h of history; charts with hover readouts and table views |
| Storage | Persistent ext4 volumes per app (sparse or preallocated, grow-only, read-only option, size limits and a host quota), retention of deployment artifacts and history, console log rotation, Docker/kraft cache caps, scheduled cleanup, a free-space floor for builds, and a per-app disk usage breakdown |

## Requirements

- Linux with `/dev/kvm`, run as **root** (it creates bridges, taps and nftables rules)
- `firecracker`, `kraft`, `git`, `ip` (iproute2), `nft`
- Docker: kraft uses it for Dockerfile rootfs (via an ephemeral BuildKit container), and Linux microVMs need it too
- For Linux microVMs: `mkfs.ext4` (e2fsprogs ≥ 1.43) and an uncompressed `vmlinux` with virtio-mmio and `CONFIG_IP_PNP`. Firecracker's CI kernels work. Set its path in **Settings → Build**. The image must contain `/bin/sh`.

## Install

On a fresh Linux host with systemd (x86_64 or aarch64), from a checkout of this repository:

```sh
sudo ./deploy/install.sh --domain firestarter.example.com   # recommended: dashboard over HTTPS
sudo ./deploy/install.sh                                    # or: plain HTTP on :8080
```

With `--domain`, point the domain's DNS at the host first. The built-in proxy then serves the dashboard there with a Let's Encrypt certificate, and port 8080 listens on 127.0.0.1 only.

The script:
- **Host packages:** installs git, iproute2, nftables, e2fsprogs and util-linux with apt, dnf, pacman or zypper, plus **Docker** (`--no-docker` to skip; Dockerfile microVMs and kraft rootfs builds need it).
- **Kernel modules and sysctls:** loads `kvm` and `tun`, enables IP forwarding and `route_localnet`, and persists them in `/etc/modules-load.d` and `/etc/sysctl.d`.
- **Firecracker and jailer:** downloads the latest release into `/usr/local/bin`, checksum-verified.
- **KraftKit (`kraft`):** downloads the latest release into `/usr/local/bin`, checksum-verified.
- **MicroVM kernel:** downloads Firecracker's CI kernel (newest 6.1) to `/var/lib/firestarter/kernels/vmlinux`. FireStarter uses it when Settings → MicroVM kernel is empty.
- **FireStarter itself:** builds it (fetching Go if it isn't installed) or installs `--binary`, then installs `firestarter.service` with `Restart=always`, enabled at boot. It starts the service and checks that it answers.
- **Isolation:** creates the unprivileged `firestarter-build` user for unikernel builds (home `/var/lib/firestarter-build`, owned by root) and, with Docker, a `firestarter-buildkitd` container that those builds use for Dockerfile root filesystems.
- **Warnings:** tells you when `/dev/kvm`, the jailer or cgroup v2 is missing, when the data directory is on a `nodev` filesystem, when the dashboard would be plain HTTP on all interfaces, or when ufw or firewalld would block VM traffic.

It installs `firestarter-agent` (the guest side of the shell) next to `firestarter`. Running it again upgrades everything in place without touching app data. A Firecracker upgrade makes suspended apps cold-boot once. Options: `--domain`, `--listen`, `--data`, `--repo <url>`, `--update`, `--firecracker-version`, `--kraft-version`, `--kernel <path>`, `--binary`, `--no-start`. `--uninstall` removes the service, the binary and running VMs, but keeps the data. `sudo make install` builds and runs the script.

The installer ends by printing the dashboard URL and a one-time **setup code**. Open the dashboard and enter the code, the admin password and the **public URL** (webhooks and the GitHub App callback use it). The code keeps a stranger who finds the port first from claiming the install. If you lost it, run `sudo firestarter -data /var/lib/firestarter setup-code`; it's also in the log (`journalctl -u firestarter`).

Flags / env: `-listen` (`FIRESTARTER_LISTEN`, default `:8080`), `-data` (`FIRESTARTER_DATA`, default `/var/lib/firestarter`), `-domain` (`FIRESTARTER_DOMAIN`: sets the dashboard domain on first start, enables the built-in proxy with Let's Encrypt; later changes go through Settings).

## Security

- **Dashboard over HTTPS.** Settings → Reverse proxy → **Dashboard domain** serves the dashboard on its own domain: in built-in mode with a Let's Encrypt certificate, in Traefik mode as a `firestarter-dashboard` router (to **Dashboard URL as Traefik sees it**). Once that works, keep port 8080 off the internet (`-listen 127.0.0.1:8080`, or a firewall). Behind HTTPS the session cookie is `Secure` and responses carry HSTS.
- **Trusted proxies.** `X-Forwarded-For` and `X-Forwarded-Proto` are believed only from Settings → Security → Trusted reverse proxies (default: loopback). If Traefik reaches the dashboard from a Docker network, add that network.
- **Login.** Password attempts run one at a time per client address. After 5 failures the address is locked out for 30 s, doubling with each further failure up to an hour (HTTP 429 with `Retry-After`). The setup code and the current-password check go through the same limiter. Changing the password signs out every other session.
- **Headers.** A Content-Security-Policy (own scripts only, no framing), `X-Frame-Options: DENY`, `nosniff` and `Referrer-Policy: same-origin`.
- **VMs and the host.** VMs reach the internet, each other (subject to private networks) and port forwards as before. On the host itself they reach only the built-in proxy's ports, FireStarter's DHCP server, DNS when the gateway is a nameserver, and **Host ports VMs may reach** (Settings → Network). The dashboard, SSH and anything else listening on the host are dropped. Packets to 127.0.0.0/8 that come from outside are dropped too (`route_localnet`, CVE-2020-8558).
- **Jailer.** Every Firecracker process runs in Firecracker's jailer, in a chroot holding only that VM's kernel, disks and sockets (hard links, so the data directory and the jail must share a filesystem). Each VM gets its own unprivileged uid/gid (from 900000) and, with cgroup v2, limits of its vCPUs + 1 CPUs, its memory + 128 MiB and its vCPUs + 32 processes. The tap device is handed to that uid. A guest that escapes Firecracker is that user in an empty chroot, not root. Turning it on or off makes sleeping apps cold-boot once.
- **Unikernel builds.** `kraft build` runs the repository's Makefiles on the host, so it runs as **`firestarter-build`** with a clean environment, never as root. The checkout is staged in a root-owned area and handed over complete, and the kernel and initrd are copied back without following links. Kraftfiles whose `rootfs` is a Dockerfile use BuildKit through `unix:///run/firestarter-buildkit/buildkitd.sock` (install.sh runs it), because the build user has no Docker access, which would be root. Dockerfile-based microVMs build in Docker containers as before.
- **Image root filesystems** are written through `os.Root`, so a symlink in an image (e.g. `/firestarter-init` → `/etc/passwd`) can't redirect FireStarter's writes to the host. Repository symlinks can't pull host files into a build, and the guest agent accepts connections from the host only.

What you still need to look after yourself:
- **Backups** of `/var/lib/firestarter`, especially `secret.key` (env values can't be decrypted without it) and `volumes/`. Stop the service or use `sqlite3 firestarter.db ".backup …"` for a consistent copy of the database.
- **The host firewall** for ports other than 80/443.
- **Users and access.** There is a single admin account and one full-access API token.

## Updating

`install.sh` records how it was run, and which checkout it ran from, in `/etc/firestarter/install.conf`. To update:

```sh
cd /path/to/checkout && git pull   # optional: `firestarter update` pulls too
sudo firestarter update            # shows the new commits, asks, then installs
sudo firestarter update --check    # only shows what's new
```

Or use **Settings → Updates**: it shows the running version and the commits waiting on the checkout's upstream branch. **Update now** runs the same update in a transient systemd unit, so the service restart doesn't cut it off, and shows its log. The page reloads into the new version when it's done.

An update:
1. fetches the checkout's upstream and fast-forwards it (refusing if the checkout has diverged);
2. runs `deploy/install.sh --update`, which rebuilds FireStarter and the guest agent with the version stamped in, reinstalls the service and the isolation setup, and restarts FireStarter.

Running VMs keep running and are taken over again. Firecracker, kraft and the microVM kernel stay as they are; run `install.sh` without `--update` to upgrade those (a Firecracker upgrade makes sleeping apps cold-boot once).

Things to know:
- **Checkout without a remote:** an update rebuilds it as it is.
- **Uncommitted changes** are built too.
- **Ownership:** if the checkout belongs to a normal user, that user decides what root installs; the dashboard says so. Git hooks in the checkout never run during an update.
- **Installing from a URL instead:** `install.sh --repo <url>` clones the repository into `/usr/local/src/firestarter` and installs and updates from there. For a private repository, root's git credentials must be able to fetch it.
- **Re-running `install.sh`** reuses the recorded `--data`, `--listen` and `--domain` unless you pass new ones.

`firestarter version` prints the running version.

## How a deployment works

1. Clone `branch` (or the pushed commit) with the app's credentials: deploy key, App installation token or Forgejo token. Image apps skip this and `docker pull` the image instead.
2. Build:
   - **Unikernel**: `kraft build --plat fc --arch <arch>` in the base directory. FireStarter keeps its own KraftKit cache under `<data>/kraft`. For runtime-based Kraftfiles it first runs `kraft pkg pull <runtime>` to get the kernel, then builds with `--no-update`. This avoids kraft's "multiple runtimes available" error when the registry lists several images for a tag. The `cmd:` of the Kraftfile becomes the default app arguments.
   - **MicroVM**: `docker build` (or the pulled image), `docker export`, then `mkfs.ext4 -d` with `/firestarter-init` and `/.firestarter/agent` injected. That init mounts `/proc` etc., configures `eth0`, writes `resolv.conf`, applies image env, then the app's variables and secrets from the env drive, starts the agent and execs ENTRYPOINT/CMD.
3. Stop the old VM, create the tap and boot the new one with `firecracker --config-file`. If it fails, the previous deployment is booted again. With zero-downtime deploys, see below.

Kernel command line (see it on the app's Overview tab):

- unikernel: `netdev.ip=<ip>/<bits>:<gw>:<dns> [vfs.fstab=[initrd]] [env.vars=[…]] <extra> -- <args>`

Unikraft kernels read `netdev.ip` only when built with `CONFIG_LIBUKNETDEV_EINFO_LIBPARAM`; others (such as kraft's `base` runtime) ask for an address by DHCP instead. FireStarter therefore runs a small DHCP server on the VM bridge that answers each VM with the address FireStarter assigned it (identified by its MAC) and stays silent for any other MAC. It needs nothing configured.
- microVM: `console=ttyS0 … init=/firestarter-init ip=<ip>::<gw>:<mask>:<name>:eth0:off FIRESTARTER_*=… FIRESTARTER_ENV=vdX -- <args>`. Variables and secrets are on a read-only drive (`vdX`) instead of the command line, which any process in the guest can read in `/proc/cmdline`. Deployments built before the env drive existed still pass `KEY="value"` parameters, until redeployed.

## Environment variables

Every environment variable is stored encrypted (AES-256-GCM, key in `<data>/secret.key`, created on first start; back it up with the database, as without it the values can't be decrypted). Configuration → Runtime shows them with their values and has two modes, remembered per browser: **Normal**, one row per variable (pasting `KEY=value` lines into a name field fills several rows), and **Developer**, a text box for a whole `.env` file (quotes, `export` and `#` comments are understood). **Copy .env** copies them all. App lists and other API responses carry only the names; the values come from `GET /api/apps/<id>/env`, which `firestarter env <app> > .env` uses too. MicroVMs get the variables on the env drive; unikernels have no such drive, so they get them on the kernel command line, which is readable inside the guest. Changes apply at the next restart. Apps saved before this have their plain variables encrypted on the next save.

## Zero-downtime deploys

Off by default; enable per app under Configuration → Runtime. Each such app owns a second address. A deploy boots the new VM on the standby address next to the running one, waits until its guest port accepts connections (and the health check path answers, if set), then switches domains and port forwards over, waits 5 s for open requests and stops the old VM. If the new VM never becomes ready (at most 60 s, or the wake timeout if larger), it is stopped and the old one keeps serving. Needs a proxy port or TCP port forward to know when the app is ready, enough memory for two VMs at once, and no volumes (an ext4 volume can't be mounted by two VMs). Otherwise a deploy falls back to the normal stop-then-boot rollout and says so in the log.

## Private networks

Give apps the same name under Configuration → Networking → Private network and they form a closed group: they reach each other, other VMs can't reach them, and they can't reach VMs outside it. The host, the gateway, the internet, the reverse proxy and port forwards work as before. It is enforced by nftables on the bridge (`table bridge firestarter`) and takes effect on save, without a restart.

## Shell

The Shell tab of a microVM opens a terminal in the guest; `firestarter shell <app>` does the same from a terminal and `firestarter exec <app> -- <cmd>` runs one command. A static agent (`firestarter-agent`, ~3 MB) is copied into the rootfs at build time and started by the init; it listens on vsock port 52 and FireStarter connects through Firecracker's vsock socket, so it needs no network access or open port. The shell runs as root with the app's environment, in its working directory. It needs a guest kernel with `CONFIG_VIRTIO_VSOCKETS` (Firecracker's CI kernels have it) and a deployment built with the agent: redeploy older apps once. Unikernels have no shell.

## Notifications

The **Notifications** page (left menu) sends events to **Telegram** (bot token and chat id from @BotFather) and/or a **webhook**: a JSON `POST` with `event`, `title`, `message`, `app`, `deployment` and `time`, signed with `X-FireStarter-Signature: sha256=<HMAC-SHA256 of the body>` when a secret is set. Events: deploy succeeded, deploy failed, VM crashed / crash-looping, health check failing (after two failures in a row) and recovered, host disk low. Delivery is retried three times; each channel has a test button and shows its last result.

An application can have its own configuration instead, on its **Notifications** tab: turn off *Use the system configuration* and its events go only to its own Telegram chat or webhook (for example the team that owns it), filtered by its own event choices. Host events (low disk) always use the system configuration.

## Command line

The `firestarter` binary is also the client. Create an API token in Settings → General, then:

```sh
firestarter login --url https://firestarter.example.com   # asks for the token; saved to ~/.config/firestarter/cli.json (0600)
firestarter apps
firestarter deploy web               # follows the build log; exits non-zero if the deployment fails
firestarter logs web -f              # build log of the latest deployment
firestarter console web -f           # serial console
firestarter env set web DATABASE_URL=postgres://… MODE=production
firestarter env web > .env            # copy them out
firestarter restart web
firestarter shell web
firestarter exec web -- df -h
firestarter rollback web <deployment-id>
```

Apps are named by name or id. `FIRESTARTER_URL` and `FIRESTARTER_TOKEN` override the saved login (handy in CI). `firestarter help` lists every command.

## Disk management

All of it is configured on the **Storage** page.

- **Deployment artifacts:** the live deployment plus the newest *N* successful older ones (default 3) keep their kernel/initrd/rootfs for rollback. Older ones and every failed or cancelled build lose their artifacts. Their build logs stay until the record ages out.
- **History:** only the newest *M* deployment records per app (default 30) are kept, together with their build logs.
- **Console logs:** rotated by copy-and-truncate once past the limit (default 20 MiB), checked every minute and at boot. One previous file is kept, so at most twice the limit per app.
- **Caches:** FireStarter's kraft package cache is cleared when it exceeds its cap; it lives in `<data>/kraft` via its own `--config-dir`, separate from your user's kraft cache. Docker's build cache is pruned to its cap with `docker builder prune`. Leftover `firestarter/*` images and stale build workspaces are removed.
- **Cleanup schedule:** runs every 60 minutes by default, on demand from the UI, and before a build when free space is below the floor (default 2 GiB). If a cleanup doesn't free enough, the build fails with a clear message instead of filling the disk. Cache pruning is skipped while builds are running.
- **Usage:** measured every 5 minutes, broken down per category and per app (artifacts, build logs, console logs, volumes used vs provisioned).

### Persistent volumes

Each app can have up to *k* volumes (default 8, max 24): ext4 image files in `<data>/volumes/<app>/`, attached as extra virtio-blk drives. They live outside deployments, so data survives redeploys and rollbacks.

- **MicroVMs:** `/firestarter-init` mounts them at boot (`/dev/vdb`, `/dev/vdc`, … in order; `/dev/vda` is the root disk). A fresh volume is chowned to the image's `USER`.
- **Unikernels:** the drives are attached (`/dev/vda`, …), but the stock kraft runtimes can't mount ext4. You need a kernel with virtio-blk and an ext4 driver (e.g. lib-lwext4) and your own `vfs.fstab` in the command-line override.
- **Sizes and limits:** 16 MiB up to the largest-volume setting (default 100 GiB). An optional host quota caps the *sum of provisioned sizes*.
- **Sparse by default:** host space is used only as the guest writes, and isn't returned when files are deleted inside the guest, because Firecracker has no discard. Sparse volumes can overcommit the disk, and FireStarter warns when one is larger than the free space. **Preallocate** reserves the full size up front and is refused if that would cut into the free-space floor.
- **Grow-only:** resizing grows the file and runs `e2fsck` + `resize2fs`. It happens immediately if the app is stopped, otherwise on the next boot. Shrinking is refused.
- **Deleting:** a volume can only be deleted while the app is stopped. Deleting the app deletes its volumes; volume folders of unknown apps are reported by the cleanup but never removed automatically.
- **Not included:** snapshots, backups, or moving a volume between apps.


**Filling a volume with existing files** (a game server folder, a database dump directory, …): stop the app, then on the host

```sh
sudo firestarter import-volume <app> <volume> /path/to/folder     # or a .zip
```

This builds the volume's ext4 image straight from the folder with `mkfs.ext4 -d`, without mounting anything, and replaces the volume's contents. A zip with a single top folder (what Windows' "Send to → Compressed folder" makes) has that folder's contents placed at the volume's root. Owners and permissions are kept from the files. It refuses while the app runs, and when the files don't fit (make the volume bigger first).

### Stopping apps

A stop is a clean shutdown: the app gets **SIGTERM** (like `docker stop`), FireStarter waits for it to exit, the guest flushes its disks and the VM ends. If the app is still running after the app's **Stop timeout** (Configuration → Runtime, default 30 s, at most 900 s), the VM is killed. Raise it for apps that need longer to save, such as game servers. This applies to microVMs deployed with this version; redeploy older ones to get it. Before, a stop was an immediate power-off.
## Scale to zero

Turn it on per app under **Configuration → Runtime**. Settings:
- **When idle:** *Suspend* (default) or *Shut down*.
- **Sleep after:** minutes without traffic (default 10).
- **Wake timeout:** how long a request waits for the guest (default 30 s).

**Traffic** means requests through the reverse proxy (domains) and connections to the app's TCP port forwards. A request in flight or an open connection (keep-alive, WebSocket, database session) keeps the app awake. The idle timer starts when the last one ends.

**Suspend (snapshots).** Going to sleep pauses the VM, writes a full Firecracker snapshot (device state plus guest memory) to `<data>/apps/<id>/snapshot/`, and ends the process. Waking starts Firecracker, loads the snapshot, and the guest carries on where it was paused, with its memory, open files and warm caches. This works the same for microVMs and unikernels.
- **Disk:** Firecracker writes all of the VM's memory, so the snapshot briefly takes as much space as the VM has memory. FireStarter then punches holes into the all-zero pages (memory the guest never touched), and the file keeps only what was actually used. The Storage page lists the size after that. Suspending is skipped (FireStarter shuts down instead) if the full-size snapshot wouldn't fit above the free-space floor. On filesystems without hole punching the snapshot keeps its full size.
- **Freed memory (microVMs):** memory the guest used and freed still holds data, so it's saved too. **Return freed memory to the host** (Runtime → Advanced) adds a virtio-balloon with free page reporting. The guest kernel reports pages it frees, Firecracker releases them on the host, and they read back as zeros. That makes both the running VM's host memory and its snapshot follow what the guest uses now rather than its peak. In a test with a 1 GiB VM that filled and deleted 600 MB, host memory dropped from 661 to 152 MiB and the snapshot from 646 to 51 MiB. Page cache isn't free memory and still counts. The guest kernel needs `CONFIG_VIRTIO_BALLOON` and `CONFIG_PAGE_REPORTING`; without them the option does nothing. Turning it on or off makes the next wake a cold boot.
- **Validity:** a snapshot only fits the exact VM it came from. FireStarter compares a hash of what the VM booted with: deployment artifacts, vCPUs, memory, kernel command line and env, drives and their sizes, network device, and the Firecracker version. On any difference it cold-boots instead and drops the snapshot. It also cold-boots if loading fails, or if the guest doesn't answer on its port within 5 s of the restore. The overview says why.
- **Used once:** the guest writes to its disks after it resumes, so a snapshot is resumed at most once. **Stop**, **Start**, **Restart**, deploys and crash restarts all cold-boot and discard it.
- **Guest clock:** the guest's wall clock is behind by the time spent asleep until it resyncs. Run NTP/chrony in microVMs that care; unikernels usually can't resync. TCP connections the guest had open to the outside are dead after a long sleep.

**Shut down** stops the VM like **Stop** and frees the snapshot disk; the next request cold-boots it.

**Waking.** The first request starts the resume or boot. Requests arriving meanwhile share it, and each one waits until the guest port accepts before being forwarded, so clients see a slow first response, not an error. The overview shows how long the last wake took and whether it was a resume or a cold boot. If waking fails or times out, HTTP clients get `503` with `Retry-After: 5` and TCP connections are closed.

**While asleep,** CPU and memory go back to the host. The restart policy and health checks leave the app alone, and a FireStarter restart doesn't wake it.

**TCP port forwards** of a scale-to-zero app aren't DNATed by nftables. FireStarter listens on the host port itself and relays the connection, so the guest sees the bridge gateway as the client address. HTTP via the proxy still carries `X-Forwarded-For`. UDP forwards (still DNATed), traffic from other VMs straight to the guest IP, and the guest's own outbound traffic don't wake an app. An app with no domain and no TCP forward can't use scale to zero.

**Manual control:** **Sleep now** and **Wake** buttons, or `POST /api/apps/<id>/sleep` and `/wake`.

## Domains and the reverse proxy

Each app can have domains plus a "guest port for domains". Settings → **Reverse proxy** chooses who serves them:

### Built-in (default)

FireStarter listens on `:80` (and `:443` with Let's Encrypt on) and routes by host name to `<guest ip>:<port>`. There's nothing else to install.

### Traefik

[Traefik](https://traefik.io/traefik/) owns ports 80/443 and FireStarter only supplies the routes. Use this mode for Traefik's middlewares (auth, rate limits, headers), DNS-challenge or wildcard certificates, its dashboard, metrics and access logs.

1. Switch the proxy to **Traefik** and save. FireStarter generates a provider token and stops listening on 80/443.
2. Copy the static configuration shown under the form (also in `deploy/traefik/traefik.yml`) into Traefik's `traefik.yml`, and start Traefik on this host. In Docker, use `network_mode: host` so it can reach the guest network.
3. The settings page shows **Traefik connected** once Traefik has fetched the routes. Changes to apps reach Traefik within its poll interval; there's no reload.

How routes are built:
- **Routers and services:** one router per app (`fs-<name>-<id>`) with `Host(...)` rules for its domains. It uses the HTTPS entry point with the configured certificate resolver, plus an HTTP router that redirects to HTTPS, or serves plain HTTP when HTTPS is off.
- **Where traffic goes:** always-on apps go straight to `http://<guest ip>:<port>`. Scale-to-zero apps go to FireStarter's **wake endpoint** (default `127.0.0.1:8099`), which wakes the VM and forwards the request, keeping Traefik's `X-Forwarded-*` headers. If Traefik can't reach that address (e.g. a Docker bridge network), set **Wake URL**.
- **Middlewares:** set per app under Configuration → Networking, e.g. `auth@file`. Define them in Traefik's own configuration; Traefik drops an app's routes while one of its middlewares is missing.
- **The endpoint** is `GET /api/traefik/config`. It requires the token, as `Authorization: Bearer <token>` or `?token=`. Outside Traefik mode it returns a configuration without routes, so a Traefik left running drops FireStarter's apps.

## Password reset

`sudo firestarter -data /var/lib/firestarter reset-password` sets a new random dashboard password, prints it and signs out every session. Apps, sources and settings stay. It works while the server is running.

## Data layout

```
/var/lib/firestarter/
  firestarter.db                  SQLite (settings, sources, apps, deployments)
  secret.key                      encryption key for app secrets (0600; back it up)
  apps/<id>/run/                  firecracker.json, API and vsock sockets, console.log, env.drive (0600)
  apps/<id>/run-b/                the same, while a zero-downtime deploy uses the second slot
  apps/<id>/snapshot/             suspended VM: <gen>.state, <gen>.mem, snapshot.json
  apps/<id>/deployments/<dep>/    kernel, initrd / rootfs.ext4, build.log
  volumes/<id>/<vol>.ext4         persistent volumes
  kraft/                          isolated KraftKit state (config/, runtime/ package cache, manifests/, sources/)
  jail/firecracker/<vm>/root/     a running VM's chroot (hard links to its files; removed when it stops)
  setup-code                      one-time setup code until the admin password is set (0600)
  keys/                           deploy keys (0600), known_hosts
  certs/                          ACME certificates
```

## API

Everything the UI does goes through `/api/*`. For automation, set an API token in Settings and send `Authorization: Bearer <token>`, e.g. `curl -X POST -H "Authorization: Bearer $T" https://host/api/apps/<id>/deploy`, or use the CLI above. The shell is a WebSocket at `/api/apps/<id>/shell`.

## Not yet implemented

Diff snapshots / user-space page faults for faster suspend of large VMs, volume backups, multiple hosts, IPv6, preview deployments per PR, multiple users / roles, two-factor login.
