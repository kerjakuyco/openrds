<div align="center">

<img src="web/mark.svg" alt="OpenRDS logo" width="72" height="72">

# OpenRDS

**Self-hosted managed databases for your own server.**

Run PostgreSQL, MySQL and Valkey on one Ubuntu VPS with tested backups, encrypted S3 copies,<br>
monitoring, TLS and an RDS-style console. No cloud bill.

[![Checks](https://github.com/kerjakuyco/openrds/actions/workflows/checks.yaml/badge.svg)](https://github.com/kerjakuyco/openrds/actions/workflows/checks.yaml)
[![Latest release](https://img.shields.io/github/v/release/kerjakuyco/openrds?sort=semver)](https://github.com/kerjakuyco/openrds/releases)
[![License: Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Go version](https://img.shields.io/github/go-mod/go-version/kerjakuyco/openrds?logo=go&logoColor=white)](go.mod)
[![GitHub stars](https://img.shields.io/github/stars/kerjakuyco/openrds?style=flat&logo=github)](https://github.com/kerjakuyco/openrds/stargazers)
[![Sponsor](https://img.shields.io/github/sponsors/kerjakuyco?label=Sponsor&logo=githubsponsors)](https://github.com/sponsors/kerjakuyco)

[**Install guide**](docs/install.md) · [User guide](docs/guide.md) · [HTTP API](docs/api.md) · [Contributing](CONTRIBUTING.md) · [Report a bug](https://github.com/kerjakuyco/openrds/issues/new?template=bug_report.yml) · [Request a feature](https://github.com/kerjakuyco/openrds/issues/new?template=feature_request.yml)

</div>

<br>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/dashboard-dark.png">
  <img src="docs/images/dashboard.png" alt="The OpenRDS dashboard: databases with live CPU and memory, what needs attention, resources and recent activity">
</picture>

## Why OpenRDS?

Managed database services are convenient but expensive, and running database containers by hand means writing your own backups, users, TLS and monitoring. OpenRDS gives you the managed experience on a server you own: install it with one command, open the console in your browser, and create a production-ready database in about a minute.

Each database runs in its own container with its own volume, network and generated password. You manage everything from a console modeled on the AWS RDS console, or from an HTTP API.

## Features

- **Databases in a minute.** PostgreSQL, MySQL and Valkey, from stable to latest versions, created in four short steps with size presets, CPU and memory limits you can change later, optional disk caps, engine parameters and tags. Memory settings such as `shared_buffers` and `innodb_buffer_pool_size` follow each database's memory limit.
- **Backups you can rely on.** Automated backups from daily to hourly with a retention period, point-in-time recovery to any second for PostgreSQL and MySQL, manual snapshots, a final snapshot on delete, and restores into a new database. Copies go to any S3-compatible storage (Amazon S3, Cloudflare R2, Backblaze B2, Wasabi, MinIO) and can be imported on a new server after losing the old one.
- **Backups proven to restore.** A weekly restore drill opens each database's newest backup in a temporary database nothing can reach, checks what it holds and deletes it, then marks the backup verified, or alerts you when it doesn't restore. Test any backup the same way in one click.
- **Encrypted off-site copies.** Turn on encryption and every copy, with its WAL and binary logs, is sealed with AES-256-GCM before it leaves the server. A recovery key you keep opens them on a new server; the bucket's owner sees only noise.
- **Connection pooling.** PgBouncer in front of PostgreSQL, like RDS Proxy, so hundreds of clients share a few server connections. Turn it on without restarting the database.
- **Many servers, one console.** Add servers over SSH and choose where each database runs. Move a database to another server in one step with seconds of write downtime, reach databases from your other servers over a private network with an allowlist, see each server's capacity, and get alerted when one becomes unreachable.
- **More storage from your provider.** Attach a volume to the server, such as an OVHcloud additional disk, a Hetzner Volume or Amazon EBS, and add it on the server's Disks page: OpenRDS formats and mounts it. Choose which disk keeps each database, move a database to another disk now or in its maintenance window, grow a volume while databases run, and let storage autoscaling raise a database's limit before it fills up.
- **Read replicas.** Read-only copies of PostgreSQL, MySQL and Valkey databases that follow their source within seconds, each with its own port and size, on the same server or another one. Send reads to them, watch their lag, and promote one to a standalone database, for example when a server is lost.
- **Your console, at your address.** The installer opens the console at `https://` and your server's address, with a setup code so nobody else can claim it first. Add a domain in the console and it gets a certificate from Let's Encrypt and renews it by itself. Prefer it private? One answer keeps it behind SSH.
- **Secure by default.** Databases listen only on the server itself. Add read-only or read-write database users, change passwords, require TLS with a certificate authority per installation, and open a database to the internet only through an IP allowlist. Every password reveal is recorded.
- **A console that answers at a glance.** The database list shows live load, copyable endpoints and replicas under their source, and previews any database beside the list with its last hour of CPU, memory and connections and quick actions. Each database opens on an overview of its health, how to connect, replication, backups and recent events. **Jump to** (Ctrl K, or ⌘K on a Mac) finds any page, database or server in a few keystrokes.
- **Fast at any size.** Lists of databases, backups and events come in pages, so the console stays quick with hundreds of databases and thousands of backups, even over a slow connection.
- **Easy to operate.** Monitoring charts with connections, throughput, cache hit ratio, the longest running statement and data volume use, Performance insights with the top statements and what runs now, logs and events, deletion protection, settings that apply now or at the next restart, and a dashboard that recommends what to fix. Snapshots and restores of large databases finish even if your browser disconnects, and backups never fill the disk your databases need.
- **Made for teams.** Accounts with admin, operator and viewer roles, invitations and password resets, and a page for each person with their sessions, tokens and recent activity. Limit an operator or viewer to some databases by tag, server or name, such as only `env=staging`: the rest, with its backups and events, stays hidden from them. Everyone sees and ends their own sessions, and sensitive actions ask for the password again.
- **Several databases at once.** Tick databases in the list, then start, stop, reboot, snapshot or tag them in one go, with each one's progress and result.
- **At home on a phone.** Databases show as compact cards with a filters menu and **Select** to act on several. A database keeps its name, status and **Connect** in a bar above its tabs as you scroll, and the create steps keep **Back** and **Next** at your thumb.
- **API tokens for every script.** Each person makes their own tokens with a role up to theirs and an expiry, sees when each was last used, and revokes them. Expiring tokens in use are announced a week ahead, and the shared API key can be rotated in one click.
- **Two-factor sign-in.** A code from any authenticator app after the password, with one-time recovery codes for a lost phone. Admins can require it for administrators or for everyone, and reset it for someone who lost both.
- **An audit log you can check.** Every sign-in, change, password reveal and refusal, with who, from which address and browser, and the outcome. Filter it, export it as CSV or JSON Lines, and check that no entry was edited or removed. Admins set password rules, session and idle timeouts, and which addresses may open the console.
- **Alarms on what matters.** Recommended alarms watch every database from the start: CPU, memory, connections, replica lag, data volume and server disks above a threshold for a few minutes, plus long-running statements. Change the thresholds, add your own for a few databases or a tag, and see what fires on the dashboard.
- **Engine patches in a maintenance window.** Each database runs one exact build of its engine image until a patch applies. New builds, such as PostgreSQL 18.7 or a rebuild with operating system fixes, apply in a weekly window you choose, replicas first and after a snapshot, or wait for you to apply them.
- **Alerts where you work.** Slack, Discord, Telegram, webhook or email messages when an alarm fires, a database turns unhealthy, crashes or runs out of memory, an operation fails, disk space runs low, an engine patch is ready, or sign-ins are locked, a recovery code is used and security settings change.
- **Updates from the dashboard.** The console checks for new releases and lists what changed, or follows every change on `main` if you choose. **Update now** rebuilds and restarts the console while your databases keep running, and goes back to the old version by itself if the new one doesn't start.
- **Simple to run.** One Go binary and Docker on an Ubuntu LTS server. No external services, no frontend build step.

## Supported engines

| Engine | Versions | Default | Backup format |
| --- | --- | --- | --- |
| **PostgreSQL** | 19 (latest), 18 (stable), 17, 16, 15 | 18 | `pg_dump` custom format |
| **MySQL** | 9.7 LTS (latest), 8.4 LTS (stable) | 8.4 | `mysqldump` with routines, events and triggers |
| **Valkey** (Redis compatible) | 9.2 (latest), 9.1 (stable), 9.0, 8.1, 8.0, 7.2 | 9.1 | RDB snapshot |

A database keeps its version until you upgrade it: **Upgrade** moves it to a newer version in place, keeping its endpoint, credentials and users, with a snapshot taken first. [More about versions](docs/guide.md#engine-versions). Patch releases and rebuilds within a version apply in its maintenance window. [More about engine patches](docs/guide.md#maintenance-and-engine-patches).

## Screenshots

<table>
  <tr>
    <td width="50%"><img src="docs/images/databases.png" alt="The database list with live load, nested read replicas and a preview of one database beside it"><p align="center"><b>Databases, with a preview</b></p></td>
    <td width="50%"><img src="docs/images/database.png" alt="A database's overview: health for the last hour, connection details, read replicas, backups and recent events"><p align="center"><b>Database overview</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/monitoring.png" alt="Monitoring charts for CPU, memory, network, disk, connections, throughput and cache hit ratio"><p align="center"><b>Monitoring</b></p></td>
    <td width="50%"><img src="docs/images/backups.png" alt="Automated backups with each database's schedule"><p align="center"><b>Automated backups</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/network.png" alt="Connectivity and security with public access through an IP allowlist"><p align="center"><b>Public access and firewall</b></p></td>
    <td width="50%"><img src="docs/images/storage.png" alt="Settings → Backup storage connected to an S3-compatible bucket, with every copy encrypted"><p align="center"><b>Encrypted S3 backup storage</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/servers.png" alt="The Servers page: each server's status, capacity and databases, and a card to add another"><p align="center"><b>Servers</b></p></td>
    <td width="50%"><img src="docs/images/create.png" alt="The last step of creating a database: a review of the engine, size, access and backups, each with Edit, and the host's allocation after it"><p align="center"><b>Create a database</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/audit.png" alt="Settings → Audit log: who signed in or changed what, from which address and browser, and the outcome"><p align="center"><b>Audit log</b></p></td>
    <td width="50%"><img src="docs/images/security.png" alt="Settings → Security: sign-in rules, two-factor sign-in for admins, session and idle limits, and a change waiting in the save bar"><p align="center"><b>Security settings</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/updates.png" alt="Settings → Updates: the version that runs, its release channel, the new release with its changes and notes, and the Update now button"><p align="center"><b>Updates from the dashboard</b></p></td>
    <td width="50%"><img src="docs/images/users.png" alt="Settings → Users: people, their roles, status and two-factor sign-in, and pending invitations"><p align="center"><b>Users and roles</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/two-factor.png" alt="Setting up two-factor sign-in from the account page: a QR code for an authenticator app and the first code"><p align="center"><b>Two-factor setup</b></p></td>
    <td width="50%"><img src="docs/images/sign-in-code.png" alt="Signing in with two-factor sign-in: the code from the authenticator app after the password, or a recovery code"><p align="center"><b>Sign in with a code</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/user.png" alt="One person's page: role, two-factor sign-in, the databases they reach, sessions, API tokens and recent activity"><p align="center"><b>A person's page</b></p></td>
    <td width="50%"><img src="docs/images/scope.png" alt="Limiting an operator to databases tagged env=staging or named staging-*, with how many databases that reaches"><p align="center"><b>Access to some databases</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/disks.png" alt="A server's Disks page: the system disk, added disks with their databases and free space, and a new volume ready to add"><p align="center"><b>Disks from your provider</b></p></td>
    <td width="50%"><img src="docs/images/disk-move.png" alt="Moving a database to another disk, now or in its maintenance window, keeping its endpoint and backups"><p align="center"><b>Move a database to another disk</b></p></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/images/bulk.png" alt="Bulk actions: three databases ticked in the list, with start, stop, reboot, snapshot and tags for all of them above it"><p align="center"><b>Several databases at once</b></p></td>
    <td width="50%"><img src="docs/images/tokens.png" alt="Personal API tokens on the account page: role, last use, expiry and a token expiring soon"><p align="center"><b>Personal API tokens</b></p></td>
  </tr>
  <tr>
    <td colspan="2"><img src="docs/images/phone.png" alt="OpenRDS on a phone: the database list as cards, a database with its health for the last hour, and the review step of creating one"><p align="center"><b>On a phone</b></p></td>
  </tr>
</table>

## Quick start

You need a VPS running **Ubuntu 26.04 LTS** (x86-64 or ARM64, 2 GB of memory or more) and SSH access. The installer sets up Docker for you if it's missing.

1. **Install.** On the server, run:

   ```sh
   curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh | sh
   ```

   Press **Enter** when it asks to open the console from your browser.

2. **Open the console.** Visit the `https://` address the installer prints, such as **https://203.0.113.10**. Your browser warns once about the console's own certificate: choose **Advanced**, then continue. Add a domain later under **Settings → Domain and HTTPS** for a trusted certificate.
3. **Create your account.** Enter the setup code the installer printed, then create the administrator account.
4. **Create a database.** Pick PostgreSQL, MySQL or Valkey. It's ready in about a minute.
5. **Connect.** Choose **Connect** on the database and copy the connection string into your app.

Later, **Settings → Updates** shows when a new version is out and installs it in one click.

**New to servers?** Follow the **[step-by-step Ubuntu VPS guide with screenshots](docs/install.md)**. It covers preparing the server, backups to S3, alerts, your team, internet access, more servers, more storage, your own domain, updates and troubleshooting.

<details>
<summary><b>Installer details and requirements</b></summary>

<br>

The installer downloads the newest release of OpenRDS into `~/openrds` with git (and offers to install git first if it's missing), offers to install Docker with Docker's official script if it is missing, asks whether to open the console from your browser, builds and starts the console, and then prints what to open. It continues with `sudo` when your user cannot use Docker. Set `OPENRDS_YES=1` to accept its questions, `OPENRDS_PUBLIC=1` or `0` to open the console or keep it private without asking, `OPENRDS_PUBLIC_IP` when the server knows only a private address, `OPENRDS_CHANNEL=main` to follow every change on `main` instead of releases, or `OPENRDS_DIR` to choose another folder.

To update, choose **Update now** under **Settings → Updates**, or run the install command again (in a clone of your own, run `git pull` and then `sh install.sh`). Both keep your databases, backups, accounts and the console's address, and the databases keep running.

OpenRDS is built and tested for **Ubuntu 26.04 LTS**, the latest long-term support release, on x86-64 and ARM64. It needs **Docker Engine 28+** (rootful, with the local `/var/run/docker.sock`) and the **Docker Compose plugin**, which the installer sets up; other 64-bit Linux with those may work but isn't tested. Size the server for your engines, data and local backups. To choose another console port, monitoring interval, or how often to look for updates and engine patches, copy `.env.example` to `.env` and set `OPENRDS_PORT`, `OPENRDS_METRICS_INTERVAL`, `OPENRDS_UPDATE_CHECK_INTERVAL` or `OPENRDS_PATCH_CHECK_INTERVAL` before installing.

Open from the browser, the console serves HTTPS on port 443 (8443 when 443 is taken) and redirects plain HTTP on port 80, which also lets Let's Encrypt check a domain; allow both in your provider's firewall. Until the first account exists, only someone with the setup code can create it: print it again with `docker compose exec openrds openrds setup-code`. Kept private, the console listens only on the server itself, and you reach it through an SSH tunnel: `ssh -N -L 8080:127.0.0.1:8080 you@your-server`, then http://127.0.0.1:8080; if you changed the console port, use that port in the tunnel and URL. Databases always listen only on the server itself, until you open one to the internet.

**To try it on your own computer**, install Docker Desktop and run `sh install.sh` from a clone, for example in Git Bash on Windows. It opens at http://127.0.0.1:8080 without a tunnel. Data-volume limits need Linux loop devices, so the console may report them as not enforceable there.

</details>

## How it works

```mermaid
flowchart LR
    you["You<br/>browser or API"] -- "HTTPS, or SSH tunnel" --> cp["OpenRDS<br/>console and API"]
    cp -- "Docker Compose" --> dbs[("PostgreSQL · MySQL · Valkey<br/>one container, volume and<br/>network per database")]
    cp -. "Docker over SSH" .-> more[("Databases on<br/>other servers")]
    apps["Your apps<br/>on the server"] --> dbs
    clients["Allowed internet<br/>clients"] -. "optional" .-> gw["Gateway<br/>IP allowlist"] -.-> dbs
    cp -- "backups" --> vol[("Control volume")]
    cp -. "encrypted copies" .-> s3[("S3-compatible<br/>storage")]
```

- **One control plane.** A single Go binary serves the console and the HTTP API. It makes changes with Docker Compose, and reads status and metrics and runs engine commands through the Docker Engine API: on its own server through the Docker socket, on others as Docker over SSH with pinned host keys. It serves HTTPS itself, with a certificate from the installation's own authority or, for a domain, from Let's Encrypt over ACME. Its state (accounts, sessions, the audit log, database metadata, certificates, backups) lives in one Docker volume, with backup and event lists kept in memory so pages come back in milliseconds.
- **Updates that undo themselves.** The install is a git checkout of a release tag (or of `main`, on that channel). To update, the console starts a short-lived container from its own image that moves the checkout forward, rebuilds the images and restarts the console with Compose; if the new version doesn't become healthy, it puts the old images back. Databases are separate Compose projects, so they keep running.
- **Isolated databases.** Every database is its own Compose project, with its own network, data volume and random password. Ports are published on the server's loopback interface only.
- **Opt-in internet access.** A small gateway container forwards connections from allowed addresses only, and logs every attempt.
- **Backups off the server.** Backups are logical dumps; for point-in-time recovery, PostgreSQL's are physical base backups with archived WAL, and MySQL's record their position in the binary logs OpenRDS copies every minute. They are stored on the server and, when you connect storage, copied to an S3-compatible bucket with signed requests, encrypted on the server first when you turn encryption on. A weekly restore drill restores each database's newest backup into a throwaway database to prove it opens.
- **Replicas anywhere.** A read replica is a database of its own. Next to its source it joins the source's Docker network; on another server it connects over the private network, or the internet through public access, and the source lets in only that server. Replication always uses TLS with the certificate checked.

## Documentation

| Guide | What's inside |
| --- | --- |
| [Install guide](docs/install.md) | Set up an Ubuntu 26.04 VPS step by step, with screenshots: prepare the server, install, open the console, first database, backups, alerts, team, internet access, more servers, more storage, your own domain, updates, uninstall and troubleshooting. |
| [User guide](docs/guide.md) | Databases and versions, access and security, servers, disks and storage autoscaling, connection pooling, read replicas, settings, backups, point-in-time recovery, restore drills and encrypted backup storage, accounts and roles, two-factor sign-in, a person's page, access to some databases, API tokens and the API key, security settings and the audit log, the console's domain and HTTPS, bulk actions, updates, maintenance windows and engine patches, alarms and notifications, monitoring, where state lives. |
| [HTTP API](docs/api.md) | Authentication, every endpoint, the roles they need, and examples. |
| [Contributing](CONTRIBUTING.md) | Development setup, project layout, tests and pull requests. |
| [Security policy](SECURITY.md) | How to report a vulnerability privately. |

## Roadmap

OpenRDS grows toward the managed-database experience, one release at a time. Ideas we want to build next:

- Automatic failover to a replica on another server

Have a different idea? [Request a feature](https://github.com/kerjakuyco/openrds/issues/new?template=feature_request.yml) or upvote an existing one.

## Contributing

Contributions of every size are welcome: bug reports, documentation fixes, clearer wording in the console, and new features. Read the **[contributing guide](CONTRIBUTING.md)** to set up a development copy and run the tests. For a larger change, open an issue first so we can agree on the approach.

Everyone taking part is expected to follow our [Code of Conduct](CODE_OF_CONDUCT.md).

<a href="https://github.com/kerjakuyco/openrds/graphs/contributors">
  <img src="https://contrib.rocks/image?repo=kerjakuyco/openrds" alt="OpenRDS contributors">
</a>

## Support

- **Questions and bugs:** [open an issue](https://github.com/kerjakuyco/openrds/issues). Include your OpenRDS version (under **Settings → Updates**, or `docker compose exec openrds openrds version`), OS and Docker version.
- **Security problems:** please don't open a public issue. Use **Report a vulnerability** on the [Security tab](https://github.com/kerjakuyco/openrds/security), as described in [SECURITY.md](SECURITY.md).

## Sponsor

OpenRDS is free and open source. If it saves you time or money, please consider [sponsoring the project on GitHub](https://github.com/sponsors/kerjakuyco). Sponsorships pay for the time that goes into new features, fixes and support.

## License

OpenRDS is licensed under the [Apache License 2.0](LICENSE). You can use, modify and distribute it, including for commercial purposes, as long as you keep the license and [notice](NOTICE). Contributions are accepted under the same license.

PostgreSQL, MySQL, Valkey and their logos are trademarks of their respective owners. OpenRDS isn't affiliated with or endorsed by them, and shows the logos only to name each engine; see [NOTICE](NOTICE) for where the drawings come from.

Copyright © 2026 Fatur Jr and OpenRDS contributors.
