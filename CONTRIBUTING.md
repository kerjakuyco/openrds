# Contributing to OpenRDS

Thanks for helping make OpenRDS better! Bug reports, documentation fixes, clearer wording in the console and new features are all welcome, whatever your experience level.

Everyone taking part is expected to follow our [Code of Conduct](CODE_OF_CONDUCT.md).

## Ways to contribute

- **Report a bug.** [Open a bug report](https://github.com/kerjakuyco/openrds/issues/new?template=bug_report.yml) with the steps to reproduce it, your OpenRDS version, OS and Docker version.
- **Suggest a feature.** [Open a feature request](https://github.com/kerjakuyco/openrds/issues/new?template=feature_request.yml) that describes the problem you want solved.
- **Improve the docs.** Fix anything unclear in the [README](README.md) or the guides in [docs/](docs/).
- **Send a pull request.** Small fixes can go straight to a pull request. For a larger change, open an issue first so we can agree on the approach before you spend time on it.

Security problems are the exception: please don't report them in public. Follow [SECURITY.md](SECURITY.md) instead.

## Development setup

You need:

- **Go 1.26** or newer
- **Docker** with the **Compose plugin**: Docker Engine 28+ on Linux, or Docker Desktop
- **Python 3** and **Node.js** to run the end-to-end checks (optional for small changes)

Fork the repository, clone your fork, and run the console straight from source:

```sh
git clone https://github.com/<your-username>/openrds.git
cd openrds
go run .
```

The console opens at http://127.0.0.1:8080. Local state defaults to `.openrds/` and the listener to `127.0.0.1:8080`; override them with `OPENRDS_DATA_DIR` and `OPENRDS_LISTEN`. Database operations use the Docker CLI, daemon and Compose plugin. Metric history needs a unix Docker socket (`/var/run/docker.sock`, or `DOCKER_HOST=unix://…`), which also runs engine commands through the Engine API; elsewhere the Monitoring tab shows live readings instead, and engine commands go through `docker exec`.

To run the packaged version as users do, run `sh install.sh` from your clone. It builds the image, passing the commit and its version's name (from `git describe`) as the `OPENRDS_REVISION` and `OPENRDS_VERSION` build arguments so the console knows its version, and starts it with Docker Compose. Run from a clone, it builds what's checked out; piped from the web, it downloads the newest release (or the newest change on `main` with `OPENRDS_CHANNEL=main`). Updates from the console work from such a clone too, as long as it follows a branch and has no uncommitted changes. Choose **Every change** under **Settings → Updates** for a clone without release tags. To try one without touching your clone, install a second copy with `COMPOSE_PROJECT_NAME=openrds-try OPENRDS_PORT=18090 sh install.sh` from another clone whose `origin` you can push to.

The console is plain HTML, CSS and JavaScript modules embedded in the binary, so there is no frontend build step: restart `go run .` to see your changes.

## Project layout

| Path | What it does |
| --- | --- |
| `main.go`, `cli.go` | Startup, configuration and the `openrds` maintenance commands (`api-key`, `rotate-api-key`, `reset-password`, `reset-two-factor`, `setup-code`, `version`, `gateway`, `update-run`) |
| `api.go`, `auth.go` | HTTP routes, roles, sign-in and asking for the password again before sensitive actions |
| `public.go`, `site.go`, `acme.go`, `web/site.mjs` | The console on the internet: its HTTPS and port 80 listeners, the built-in certificate, the setup code, the domain on Settings → Domain and HTTPS, and a standard-library ACME client (RFC 8555) that gets and renews the domain's certificate from Let's Encrypt |
| `sessions.go` | Server-side sessions: their limits, idle sign-out, devices and signing out |
| `policy.go`, `web/policies.mjs` | Security settings: password rules, the two-factor requirement, session limits, the console allowlist and trusted proxies |
| `twofactor.go`, `totp.go`, `qr.go`, `web/twofactor.mjs` | Two-factor sign-in: the second step of a sign-in, setup and recovery codes, authenticator codes (RFC 6238) and the QR code encoder |
| `audit.go`, `web/audit.mjs` | The audit log: monthly files in a hash chain, the newest entries in memory, search, export and the integrity check |
| `update.go`, `web/updates.mjs` | Updates from the console: releases or every change on the branch, checked with git, and the short-lived updater container that pulls, rebuilds, restarts and rolls back |
| `.github/workflows/release.yaml`, `scripts/release-notes.sh` | Releases: checks the head of `main`, tags it and publishes a GitHub release with notes |
| `serve.go` | Responses on the wire: compressed, revalidated console files and compressed JSON |
| `library.go` | The backup library and event history in memory, and pages of them with filters and sorting |
| `users.go`, `users_api.go` | Accounts, invitations and password hashing |
| `web/users.mjs`, `web/user.mjs` | Settings → Users, and one person's page: account, two-factor sign-in, sessions, tokens and recent audit entries |
| `tokens.go`, `web/tokens.mjs` | Personal API tokens and the shared API key: hashed secrets, roles capped by the owner, expiry warnings, last use, revocation and rotation |
| `scope.go`, `web/scope.mjs` | Scoped access: an operator or viewer limited to databases by tag, server or name, and the checks and list filters that hide the rest |
| `store.go`, `instances.go` | Database records, create, modify, start, stop and delete |
| `docker.go`, `engines/` | Engine definitions and the Compose templates each database runs from |
| `versions.go` | The engine version catalog: which versions you can choose, and which one is the default |
| `params.go` | Engine parameters and their validation |
| `access.go`, `tls.go`, `network.go` | Database users and passwords, TLS certificates, public access and the firewall gateway |
| `pooler.go`, `engines/pooler.yaml` | Connection pooling with PgBouncer for PostgreSQL |
| `upgrade.go`, `engines/upgrade.yaml` | Engine version upgrades that keep the endpoint |
| `pitr.go`, `engines/pitr.yaml` | Point-in-time recovery for PostgreSQL: WAL archiving and collection, base backups, restore to a time |
| `binlog.go` | Point-in-time recovery for MySQL: binary log collection, base backups with their position, replay to a time |
| `replicas.go`, `web/replicas.mjs` | Read replicas for every engine: creation, the source's network, replication status and lag alerts, promotion |
| `servers.go`, `engines/private-gateway.yaml`, `web/servers.mjs` | Servers: Docker over SSH with pinned host keys, helper images, reachability alerts, metrics over SSH, private access |
| `move.go` | Moving a database to another server: a replica there, a short write pause, promotion, and taking over the name |
| `scripts/test-server/` | A second server for the end-to-end checks: Docker-in-Docker with SSH |
| `backups.go`, `schedule.go`, `offsite.go`, `diskspace_*.go` | Snapshots, automated backups, copies to S3-compatible storage, and the free-space reserve backups keep |
| `crypt.go`, `web/storage.mjs` | Encryption of the copies in backup storage: sealed chunks, recovery keys and the keyring |
| `drills.go`, `engines/drill.yaml`, `web/drills.mjs` | Restore drills: a backup restored into a temporary database, checked and removed, weekly in the maintenance window |
| `patches.go`, `web/patches.mjs` | Engine patches: builds pinned by digest, the daily check, maintenance windows, and applying a patch with a rollback |
| `alarms.go`, `web/alarms.mjs` | Metric alarms: the recommended set, rules scoped to databases or tags, and what fires |
| `quota.go`, `disk-helper.sh` | Data volume limits, and the privileged helper that reads, formats, mounts and grows disks |
| `disks.go`, `relocate.go`, `autoscale.go`, `engines/volume-bind.yaml`, `web/disks.mjs` | Disks added from a provider's volumes: finding devices, adding and mounting them, keeping a database's data on one, moves between disks, growing a disk, storage autoscaling and the disk space alarm |
| `metrics.go`, `insights.go`, `activity.go` | Monitoring history, the Docker Engine API client that runs engine commands, engine readings and Performance insights, and the event log |
| `notify.go` | Notifications: health and disk checks, the event categories, and messages to Slack, Discord, Telegram, webhooks and email |
| `web/` | The console: HTML, CSS and JavaScript modules |
| `web/nav.mjs`, `web/settings-hub.mjs` | The sidebar, and the Settings page with its menu of sections under `#/settings/…` |
| `web/settings-kit.mjs` | What every settings section shares: a heading with one line, rows with the name and a hint beside the control, and the bar that saves a page's changes together |
| `web/start.mjs` | Getting started: the checklist that ticks itself off, with the next step on top, and the sidebar card |
| `web/databases.mjs`, `web/bulk.mjs` | The database list with its preview, and bulk actions on the ticked rows: start, stop, reboot, snapshot and tags, three at a time |
| `web/icons.svg` | The icon sprite, with the engine logos (their sources are in [NOTICE](NOTICE)) |
| `web/fonts/` | Source Sans 3 and IBM Plex Mono (Latin subsets), self-hosted, with their SIL Open Font License texts |
| `scripts/` | End-to-end checks against a real Docker installation |
| `docs/` | Install guide, user guide and API reference |

## Run the checks

Before you open a pull request, run:

```sh
go vet ./...
go test -race ./...
for f in web/*.mjs scripts/*.cjs; do node --check "$f"; done
```

For changes to listings, refreshes or anything else on every page load, compare the refresh benchmark before and after. It builds a library of 10,000 backups, so don't run it while the end-to-end checks below are running:

```sh
go test -run '^$' -bench Refresh -benchmem
```

For changes that touch Docker, engines or the console, also run the end-to-end checks against an installed copy, as CI does:

```sh
sh install.sh
python3 scripts/smoke.py
npm install --prefix /tmp/openrds-ui playwright-core
NODE_PATH=/tmp/openrds-ui/node_modules node scripts/ui-smoke.cjs
```

`scripts/smoke.py` exercises PostgreSQL, MySQL and Valkey against real Docker: accounts and roles, sessions, asking for the password again and the audit log; two-factor sign-in; personal API tokens, their refusals and revocation, and rotating the API key; an operator limited to one tag who can't see or change other databases and their backups; the version the console was built from and a check for new ones; database users, password changes, required TLS and the firewall gateway; parameters, a deferred change applied by reboot, metric history, backups, a restore drill, deletion protection and a final snapshot restored into a new database; engine builds, maintenance windows and a real engine patch; alarms that fire and resolve; a snapshot of each engine's oldest version restored into its latest; MySQL point-in-time recovery; backup storage against a signature-checking S3 gateway, including an import and restore after losing the local copy, encryption with an import by recovery key after losing the server's keys, and a restore drill of a base backup; and a second server reached over SSH (a privileged Docker-in-Docker container), with a database there on its private address, a snapshot restored onto this server, a read replica on a second test server, a move between them, and a server going away and coming back.

`scripts/ui-smoke.cjs` drives Chrome on desktop and mobile: first-run setup, creating a database from the dashboard through the four create steps, every tab, settings changed in place, the maintenance window, a snapshot and a restore drill, modify and reboot, backup storage with encryption and its recovery key, alarms, the restore form, events and themes, the settings menu and old addresses that lead into it, security settings, the audit log and the Updates page, bulk tags and snapshots from the list, a viewer who accepts an invitation in a second browser and sees only the settings meant for them, that viewer's page and their access limited to a tag, a personal API token made, used and revoked, two-factor sign-in, and on a phone the database cards with Select, the tabs that stay on screen and the create steps' bottom bar. On a fresh installation it creates the first administrator account; with accounts already there, it signs in through an invitation made with the API key. CI runs it after `scripts/smoke.py` on the same installation.

Disk features act on block devices, so their tests read fixtures of `lsblk` and friends (`disks_test.go`). To try them for real without going near a real disk, use loop devices on a test machine or the Docker Desktop VM: with `OPENRDS_DISK_TEST_LOOPS=/var/lib/openrds-test`, loop devices backed by files in that folder count as disks, `OPENRDS_DISK_TEST_FSTAB` gives the helper another fstab, and `OPENRDS_DISK_TEST_ROOT` mounts disks somewhere other than `/mnt/openrds` (Docker Desktop shares `/var/lib` with containers, not `/mnt`). Formatting asks the helper to check the device again first, and erasing needs the device's name typed.

The console's HTTPS has no outside dependency in tests: `acme_test.go` runs a strict fake ACME server, and `site_test.go` a fake DNS. To try the whole flow against a test CA such as [Pebble](https://github.com/letsencrypt/pebble), set `OPENRDS_PUBLIC_URL`, `OPENRDS_HTTPS_LISTEN` and `OPENRDS_HTTP_LISTEN`, point `OPENRDS_ACME_DIRECTORY` at its directory URL, and give `OPENRDS_ACME_CA` the PEM file of the CA that signs its HTTPS. The installer's public step only runs on Linux; on another system it leaves the console private.

## Guidelines

- **Dependencies.** Keep the server on the Go standard library, and the console as plain HTML, CSS and JavaScript modules.
- **Content Security Policy.** The console runs under a strict policy: no inline scripts or styles and no `innerHTML`. Build elements with the `h()` helper in `web/lib.mjs`.
- **Fonts.** The console serves its own fonts, since the policy allows nothing from other origins. Use only fonts under a free licence such as the SIL Open Font License, and keep the licence text next to the files in `web/fonts/`.
- **Logos.** Engine logos are one-colour symbols in `web/icons.svg`, shown with `engineLogo()` from `web/lib.mjs`. A new engine's logo needs a drawing you may redistribute: record where it comes from, and its licence, in [NOTICE](NOTICE).
- **Secrets.** Never return secrets in inventory responses, never log them, and keep passwords off command lines (send them on stdin).
- **Tests.** Add or update tests with your change. Go tests live next to the code (`*_test.go`); end-to-end behavior belongs in `scripts/`.
- **Wording.** Write user-facing text in short, plain sentences. Put longer explanations in a help toggle or the docs, not on the page.
- **Docs.** Update the [user guide](docs/guide.md) or [API reference](docs/api.md) when behavior changes.

### Adding an engine version

Add it to the catalog in `versions.go`, newest first, and move the `latest` or `stable` status if needed. Check that the image tag exists, then run `python3 scripts/smoke.py`: it restores a snapshot from each engine's oldest listed version into its latest. Update the version tables in the [README](README.md#supported-engines) and the [user guide](docs/guide.md#engine-versions).

## Commit messages

We use [Conventional Commits](https://www.conventionalcommits.org/) with a [gitmoji](https://gitmoji.dev/) prefix:

```text
✨ feat(ui): choose an engine version when creating a database
🐛 fix: start capped databases Docker could not start after a restart
📝 docs: step-by-step install guide
🔧 chore: add issue templates
```

Use `✨ feat` for features, `🐛 fix` for bug fixes, `⚡️ perf` for speedups, `📝 docs` for documentation, `♻️ refactor` for code changes that keep behavior, `✅ test` for tests and `🔧 chore` for everything else. Keep the subject short and in the imperative mood. Release notes are made from the subjects of `feat`, `fix` and `perf` commits, so write them for the people who run OpenRDS.

## Releases

Installs follow releases by default, so a merged change reaches them with the next release. Versions follow [Semantic Versioning](https://semver.org/) with a `v`: `v0.2.0`. While the version starts with `0.`, a new feature raises the middle number and fixes alone raise the last one.

To release, a maintainer runs the **Release** workflow from the Actions tab on `main`, with the new version. It runs the same checks as every push on the head of `main`, then tags that commit, an annotated tag holding the notes, and publishes a GitHub release with notes from `scripts/release-notes.sh`: the `feat`, `fix` and `perf` commits since the previous release. Preview them with `sh scripts/release-notes.sh v0.2.0`. Installs on the stable channel offer the release at their next check. Tags are never moved or deleted once pushed: installs may already run them. Fix a bad release with a new one.

## Pull requests

1. Create a branch from `main` in your fork.
2. Make your change, with tests and docs.
3. Run the checks above.
4. Open a pull request and fill in the template. Include screenshots for console changes, in light and dark themes if colors changed.
5. CI must pass. A maintainer will review your pull request, and may ask for changes.

## License

OpenRDS is licensed under the [Apache License 2.0](LICENSE). By contributing, you agree that your contributions are licensed under the same license, as described in section 5 of the license.
