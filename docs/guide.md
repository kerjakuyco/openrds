# User guide

How to create, secure, change, back up and monitor databases with OpenRDS. New to servers? Start with the [install guide](install.md).

**Contents:** [Create and connect](#create-and-connect) · [Engine versions](#engine-versions) · [Access and security](#access-and-security) · [Servers](#servers) · [Disks and storage](#disks-and-storage) · [Connection pooling](#connection-pooling) · [Read replicas](#read-replicas) · [Modify, reboot and protect](#modify-reboot-and-protect) · [Backups and snapshots](#backups-and-snapshots) · [Accounts and roles](#accounts-and-roles) · [Domain and HTTPS](#domain-and-https) · [Updates](#updates) · [Notifications](#notifications) · [Monitor and operate](#monitor-and-operate) · [Where state lives](#where-state-lives)

## Create and connect

1. Choose **Databases → Create database** and go through four steps. **Engine:** PostgreSQL, MySQL or Valkey and an engine version (the stable one is selected; the latest is one click away), a template, and a name. **Production** keeps daily backups for 7 days, turns on deletion protection and starts at 2 vCPU · 4 GiB; **Dev and test** keeps backups for 1 day at 0.5 vCPU · 512 MiB. **Size:** the CPU and memory limits, the data volume limit and, with more than one server, where it runs. **Access and backups:** the host port, Require TLS, the backup window and the maintenance window. **Review:** every choice with **Edit** to go back to its step, then deletion protection, engine parameters and tags if you want them, and **Create database**. **Next**, or Enter, checks a step before moving on. On a wide screen, a summary beside the steps shows how the CPU and memory limits add up against the host before you create anything.
2. Open the database. Its **Overview** shows the last hour of CPU, memory, connections and throughput, where to connect, replicas, pooling, backups and recent events. The **Connect** tab (or the **Connect** button at the top) shows the connection string to copy, with the password hidden until you show or copy it, and a second one for the internet while public access is on. **Code examples and options** has ready snippets for Node.js, Python, Go, Prisma, Django, Laravel, Java and command-line clients, and lets you connect as another database user. Viewers see a placeholder instead of the password. From your computer, open an SSH tunnel to the port first: `ssh -N -L PORT:127.0.0.1:PORT you@your-server`.
3. PostgreSQL and MySQL create the database `app` and user `openrds`. Valkey uses Redis database `0` and the `default` user; any Redis client can connect.

Each instance gets a separate Compose project, network, volume, and random password. Stop/Start and Reboot preserve the volume, and the database keeps its [engine version](#engine-versions). Delete removes that instance’s volume; snapshots and automated backups have their own lifecycle.

The initial PostgreSQL role administers its isolated cluster; the MySQL user has privileges on `app`. Give applications narrower users from the **Users** tab (see below). Valkey stores an RDB snapshot and writes it again on a clean shutdown. If you set a memory limit, Valkey’s `maxmemory` is 75% of that limit and, unless you choose another `maxmemory-policy`, it refuses writes instead of evicting keys.

## Engine versions

| Engine | Versions | Selected by default |
| --- | --- | --- |
| PostgreSQL | 19 (latest), 18 (stable), 17, 16, 15 | 18 |
| MySQL | 9.7 LTS (latest), 8.4 LTS (stable) | 8.4 |
| Valkey | 9.2 (latest), 9.1 (stable), 9.0, 8.1, 8.0, 7.2 | 9.1 |

A database keeps its engine version, so nothing upgrades by surprise. To move to a newer version, choose **Settings → Engine version → Upgrade**, like RDS's *Modify engine version*. The database keeps its name, port, Docker network name, passwords, users, pooler, public access and settings, so applications need no change:

1. OpenRDS downloads the new version first, so that adds no downtime.
2. It keeps clients out (PostgreSQL accepts only local connections, MySQL goes into offline mode, Valkey pauses writes) and takes a snapshot, noted *Before the upgrade to …*, which is kept.
3. It stops the database and starts the new version on a fresh data volume, with no host port and another network name, restores the snapshot and recreates the database users.
4. It starts the new version on the database's own port and network name, with its gateway and pooler, and removes the previous version's volume.

Clients are disconnected for about as long as a snapshot and a restore of the database take: about 10 seconds for a small one. Writes that arrive meanwhile are refused, never lost after being accepted. If any step fails, the previous version starts again on its untouched volume with all its data, and the snapshot stays. Versions only go up. A database with a disk limit gets a new disk of the same size for the new version. To try a version without touching a database, restore a snapshot into a new one: the restore form offers the snapshot's version or newer, never an older one, because newer versions read backups from older ones but not the other way round. Databases created before versions could be chosen keep the version they started with (PostgreSQL 17, MySQL 8.4, Valkey 9.1). `GET /api/engines` lists the versions.

## Maintenance and engine patches

Engine images get patch releases, such as PostgreSQL 18.6 to 18.7, and rebuilds of the same release that fix the image's operating system and libraries. OpenRDS applies them like RDS applies automatic minor version upgrades: in a weekly maintenance window you choose, after a snapshot.

Each database runs one exact build of its engine image, pinned by digest the first time it starts: `postgres:18-alpine@sha256:…`. A restart, a reboot or a newer download of the tag doesn't change it, so a database runs the same code until a patch applies. The database's **Settings** tab shows the build under **Engine build**, with its release and the day it was built.

Once a day each server downloads the engine tags its databases use (`OPENRDS_PATCH_CHECK_INTERVAL`: at least `1h`, or `0` to check only when asked; the first check runs 2 minutes after the console starts). When a tag brings a newer build, the databases on an older one have a patch:

- **Automatic patching on**, the default for new databases: the patch applies in the database's maintenance window, `sun:04:00-sun:04:30` (UTC) unless you choose another, from 30 minutes to 24 hours long. A **Maintenance** notification says when it applied.
- **Off**: OpenRDS says a patch is ready, once per build, on the database page, on the dashboard and to the channels that receive **Maintenance**, and you choose **Apply patch** when it suits you.

Change both under **Settings → Maintenance** on the database, or in **Modify**. Databases created before builds were pinned keep the build they run and start with automatic patching off.

Applying a patch, by hand or in the window:

1. OpenRDS downloads the new build first, so that adds no downtime.
2. It takes a snapshot, noted *Before the patch to …*, kept for 7 days, or as long as automated backups if that's longer. A read replica gets its data from its source, so it needs none.
3. It restarts the database on the new build with the settings it runs now; changes waiting for a restart keep waiting. Clients reconnect after the restart, usually within a minute.
4. It removes the previous build from the server, unless another database runs it or a tag someone pulled still names it.

Read replicas are patched first, just before their source, because replication needs them at least as new. If the new build doesn't start, the database starts again on its previous build with all its data, and **Events** says why.

**Settings → Updates** lists each server's engine images, their newest build and the databases still on an older one; **Check for patches** checks at once. Results are kept in `patches.json` in the control volume.

The same window runs the weekly [restore drill](#restore-drills), which tests that the newest backup opens.

A check downloads tags with `docker pull`, which moves them for everything on the server. Other containers that run the same tag, say `postgres:18-alpine` from another Compose project, get the newer build the next time they're recreated. Pin those to an exact version, or set `OPENRDS_PATCH_CHECK_INTERVAL=0` on a server you share with other projects and check from **Settings → Updates** when it suits you. Docker's containerd image store forgets a build's name once its tag moves on, so after each check OpenRDS names the builds its databases run by their digest again; they start again without the registry.

## Access and security

Every database starts private: its port is published on the VPS loopback interface only, so it is reachable from the VPS, from its Docker containers and through SSH tunnels, and nothing listens publicly.

- **Database users.** The **Users** tab lists the owner (`openrds`, or `default` for Valkey) and extra users. Create one per application with **Read and write** (change rows or keys, no schema or administrative commands) or **Read only** access. PostgreSQL users get the built-in `pg_read_all_data` and `pg_write_all_data` roles; MySQL users get `SELECT, SHOW VIEW` (plus `INSERT, UPDATE, DELETE`) on `app`; Valkey users get ACL rules that also block dangerous commands such as `FLUSHALL`, `KEYS` and `CONFIG`. Deleting a user ends its open sessions. Snapshots carry data, not users.
- **Change passwords.** Change the owner's or a user's password at any time, generated (recommended) or your own (16–128 letters, digits and `. _ ~ -`). The old password stops working at once. Passwords travel to the engine on stdin, never on a command line; PostgreSQL receives only a SCRAM-SHA-256 verifier, and Valkey only SHA-256 digests. Every password reveal and change is recorded in **Events**.
- **Encryption in transit.** Each installation has its own certificate authority, which signs a certificate for every database, valid for `localhost`, `127.0.0.1`, the container name, the public address, and its server's private and public addresses; on the console's own server also the console's address and [domain](#domain-and-https), once the database restarts after they change. Download the CA certificate from the Connectivity tab and use `sslmode=verify-full` (PostgreSQL), `ssl-mode=VERIFY_IDENTITY` (MySQL) or `rediss://` (Valkey). TLS is always available for PostgreSQL and MySQL; **Require TLS** under Modify refuses plain-text connections. Valkey serves either TLS or plain text on a port, so requiring TLS switches it to TLS only.
- **Public access and firewall.** Under **Network access**, turn on public access to open a second port on every interface, choose the sources allowed to connect (addresses or ranges such as `203.0.113.7` or `203.0.113.0/24`; **Add my address** adds the one you browse from), and set the public address clients use, if not its server's: on the console's own server, that's the console's address, or its domain once it has one. A small gateway container, built from the OpenRDS image, forwards only allowed sources; Docker publishes ports ahead of host firewalls such as `ufw`, so these rules are what protects the port. **Recent connection attempts** lists who tried, with one-click **Allow** for a blocked address. Rule changes apply at once. Turn on Require TLS before opening a database to the internet; the dashboard warns when a public database allows everyone or does not require TLS.

Databases created by earlier versions get TLS, password changes and database users after one reboot.

## Servers

OpenRDS runs databases on more than one machine. The console stays on its own server and manages every other server's Docker over SSH, so each database keeps everything it has on the console's server: backups and point-in-time recovery, upgrades, users, pooling, monitoring and alerts. If the console is down, databases keep running everywhere; only management and backups pause.

- **Add a server** from **Servers → Add a server**, or **Jump to → Add a server** (administrators), in three steps. **Prepare:** run the command shown on the new server once; it creates an `openrds` user in the `docker` group that accepts the console's own SSH key. The server needs Docker Engine 28 or newer and SSH open to the console. **Connect:** give it a name and its SSH address (`openrds@10.0.0.5`, or `user@host:port`). **Verify:** compare the key fingerprints with what `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` prints on the server and tick **They match**. OpenRDS connects only to that key. Being in the `docker` group is effectively root on that server, so keep the console's data volume private.
- **Addresses are found for you.** Leave the private and public addresses empty and OpenRDS fills them in: the SSH host when it is a private address, otherwise a private address on the server's own network interfaces, and a public SSH host as the public address. Adding the first server also finds the console's own server's private address. Change them any time with **Edit**, which can **Find automatically** again.
- OpenRDS checks the server's Docker and copies its helper images there: the gateway for public and private access, the connection pooler and the disk helper. They need the console's CPU architecture; on another one, those features are unavailable on that server. Database images are pulled by the server itself.
- **Choose the server** when you create or restore a database; the form starts with the reachable server that has the most memory not yet given to databases, and shows that server's capacity. A database stays on its server until you move it.
- **Move a database** with **Move** next to its server, or **Actions → Move to another server**. Pick the server from cards that show how the copy connects, see the new address, and confirm; the database page then shows each step (Copy, Catch up, Switch, Clean up). A read replica on the target server copies it while it runs and follows it. At the switch, writes pause (PostgreSQL makes new transactions read-only and ends client sessions so they reconnect read-only, MySQL turns on `super_read_only`, Valkey pauses writes) until the copy has every change, usually a second; the copy is promoted and takes the database's name, users and passwords, settings, backups, tags and protection, and its port when that port is free on the target. In a test with writes every 100 ms, the longest gap was under 6 seconds. Apps then connect to the new server's address. The old copy is removed once the moved database runs; if anything fails before that, the database keeps running where it was and takes writes again. The copy needs a route like any replica on another server (private network, or the source's public access). A database with read replicas moves after you promote or delete them, and its point-in-time recovery window starts again with a new base backup. Ports only need to be free on their own server, so the same port can be used on two servers. Read replicas can run on any server (see [Read replicas](#read-replicas)).
- **Private access** reaches a database from your other servers over a private network (a cloud VPC, WireGuard or Tailscale). Give the server its private IPv4 address on the **Servers** page, then turn on **Private access** under **Connect → Edit network**. A gateway on that address and the database's port forwards only the sources you allow; by default the private ranges `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` and `100.64.0.0/10`. The connection guide adds a **From the private network** string, and the database's certificate names the server's private and public addresses, so `verify-full` works over the private network too. Servers without a private address use public access instead.
- The **Servers** page has a card per server: online or offline, its CPUs, the memory given to its databases, its addresses, its disks and their free space (see [Disks and storage](#disks-and-storage)), whether it supports storage limits, and its databases. The **Databases** list shows each database's server and filters by it, and each database shows its server with a **Move** shortcut. A server's **public address** is the default public endpoint for its databases. Left empty on the console's own server, it follows the console: its [domain](#domain-and-https) when it has one, otherwise the address the installer opened it at.
- **Losing a server.** If OpenRDS can't reach a server, its databases show **Server unreachable**, other servers keep working, and Events and notifications report it, and again when it is back. Capped databases a server's restart left stopped start again once their disk is attached.
- A server with databases can't be removed: delete them, or move them with a snapshot, first. Removing a server forgets its host key; remove the console's key from its `authorized_keys` too.

## Disks and storage

A server usually comes with one disk. Providers sell more storage as extra disks, or **volumes**, you attach to it: OVHcloud additional disks, Hetzner Volumes, DigitalOcean Volumes, Amazon EBS, Linode Block Storage and others. OpenRDS puts them to work from the console, with no commands on the server: add a volume once, keep databases on it, move databases between disks, and grow it when it fills up.

![A server's disks: the system disk, two added disks with their databases, and a new volume ready to add](images/disks.png)

### Add a disk

1. **Attach a volume** to the server at your provider. Skip any option to format or mount it: OpenRDS does that. If the provider did it anyway, **Add as is** works too.
2. **Open the server's Disks page:** **Servers**, then **Disks** on the server's card. New volumes show under **Found on this server**. Not there yet? Choose **Check again**.
3. **Add it.** OpenRDS suggests a name, such as the provider's volume name; any name that helps you tell disks apart works. The buttons depend on what's on the volume:

| Button | When | What happens |
| --- | --- | --- |
| **Format and add** | The volume is empty | Formats it with ext4 and mounts it at `/mnt/openrds/<id>`. Nothing is lost: it's empty. |
| **Add, keep files** | It has an ext4 or XFS filesystem | Mounts it there and keeps its files. |
| **Add as is** | You or your provider mounted it already | Uses it where it is. Mounting stays yours, so keep it in `/etc/fstab` to have it back after a restart. |
| **Erase and add** | You don't need what's on it | Deletes everything on it, then formats it. You type the device name, such as `/dev/sdb`, to confirm. |

OpenRDS never offers the disk the server runs from, Docker's own disk, swap, or a disk that LVM, RAID or encryption uses; the list says why it can't use one. Only admins add and change disks.

A disk OpenRDS formats is mounted by its filesystem's ID, so it keeps working when the server names its devices differently after a restart. OpenRDS adds a line for it to `/etc/fstab`, marked `# openrds disk <id>`, and keeps the file as it was in `/etc/fstab.openrds-previous`. With systemd, Docker waits for the disk at boot; without systemd, OpenRDS mounts its disks when it starts, then starts their databases.

### Put a database on a disk

Once a server has more than one disk, **Create database** asks for a **Storage location**. It starts with the disk that has the most free space. Restores, read replicas, point-in-time copies and moves to another server ask too.

A database keeps all its data on its disk: its data volume is a folder under `openrds/` on the disk, or, with a [data volume limit](#limit-an-instances-disk-usage), a disk image there. **Storage** on the database page names the disk, and the Disks page lists each disk's databases.

### Move a database to another disk

On the database's **Settings** tab, choose **Move** beside **Storage location**, pick the disk, then when:

- **Now:** OpenRDS stops the database, copies its data and starts it on the new disk. It's offline while it copies, and the dialog says how much there is to copy.
- **In the maintenance window:** the same, in the database's next [maintenance window](#maintenance-and-engine-patches). Until then, **Cancel move** calls it off.

The database keeps its endpoint, users, settings and backups, and a stopped database stays stopped. The old copy is deleted only after the move works. If anything fails, the database stays on its old disk with all its data, and starts again if it was running.

![Moving a database to another disk, now or in the maintenance window](images/disk-move.png)

### Grow a disk

Resize the volume at your provider. OpenRDS notices and grows the disk within 5 minutes, or at once with **Grow now** on the Disks page. Databases keep running. This works for ext4 and XFS filling a whole volume, as OpenRDS formats it. On a volume with partitions, grow the partition and its filesystem yourself, for example with `growpart` and `resize2fs`.

### When a disk goes missing

If a disk is detached, or doesn't mount, the Disks page and the dashboard say so, and its databases don't start. OpenRDS also locks the empty folder where the disk belongs, so nothing fills the system disk by mistake. Attach the volume again, under any device name: OpenRDS mounts it within 5 minutes, or at once with **Mount now**, and starts the databases that couldn't start without it.

### Stop using a disk

**Stop using** in a disk's menu unmounts it and removes its `/etc/fstab` line. The files on it stay. Move its databases to another disk first. Then detach the volume at your provider.

## Connection pooling

PostgreSQL gives every connection its own process, so an app with many workers, processes or serverless functions runs into `max_connections` and spends memory and time on connecting. **Connection pooling**, like RDS Proxy, puts PgBouncer in front of the database: many clients share a few server connections. Turn it on under **Connectivity & security → Connection pooling**; the database keeps running.

- **Transaction mode** (the default) lends a server connection for one transaction at a time, so a pool of 20 can serve hundreds of clients. Prepared statements work. Session state does not carry over between transactions: `SET` (use `SET LOCAL`), `LISTEN`, session advisory locks and temporary tables need **session mode** or a direct connection.
- **Session mode** keeps a server connection per client until it disconnects. Everything works; it saves only the cost of connecting.
- **Pool size** is the number of server connections per user and database (20 by default). The pooler opens at most `max_connections` less 10, so direct connections, backups and OpenRDS always fit. **Client connections** is how many clients it accepts at once (1,000 by default, up to 50,000).

The pooler listens on its own loopback port (6432, or the next free port) and as `openrds-<name>-pooler:6432` on the database's Docker network, and the connection guide adds a **Through the connection pooler** string. It accepts the owner and every database user with their passwords; a new user or password works through it at once, without disconnecting anyone. It uses TLS when the client asks, or always when the database requires TLS, and the database's certificate names the pooler, so `sslmode=verify-full` works. Changing pooling settings restarts only the pooler, so clients connected through it reconnect. Public access still reaches the database directly. In a test with `max_connections` 20, 60 `pgbench` clients failed directly with *too many clients already* and ran without errors through the pooler.

## Read replicas

A **read replica** is a read-only copy of a database that follows its changes, usually within a second. Send reports, dashboards and other reads to replicas to take load off the source. Create one from **Overview → Read replicas** or **Actions → Create read replica**; a database can have up to 5.

- A replica is a database of its own: its own port and Docker network name (`openrds-<replica>`), size, connection pooler, public access, backups and tags. It starts with its source's storage, parameters and TLS setting. It runs its source's engine version.
- **On another server.** With more than one server, choose where the replica runs. A replica on another server keeps a copy of the data if the source's server is lost; promote it to take over. It connects over the **private network** when both servers have a private address: the source's server listens on its private address and the source's port, and lets in only the replica's server. Otherwise it connects **over the internet** through the source's public access, which then also lets in the replica server's public address; turn on public access and Require TLS for the source first. Replication always checks the source's certificate, so a source started before its server had that address needs one reboot. While a replica uses a route, the source's port, public access and the servers' addresses it relies on can't change; promote or delete the replica first. Promoting or deleting it closes the source to its server again.
- It has the **same users and passwords** as its source. Create users and change passwords on the source; they reach its replicas at once.
- **PostgreSQL** copies the source with `pg_basebackup` and streams its WAL through a replication slot. The slot keeps WAL on the source while a replica is away, up to a quarter of the source's disk limit (16 GB without one); a replica that falls further behind stops and must be created again. A replica needs `max_connections` and `max_worker_processes` at least as high as its source's, so raise them on replicas first. **MySQL** loads a consistent dump of the source and applies its binary log from that point; the replica is read-only even for administrators. **Valkey** copies the data with its own replication, over TLS when the source requires it. Replication connections always use TLS for PostgreSQL and MySQL.
- The source keeps running while a replica is created. Other changes to the source wait until its data is copied.
- A replica's **Overview**, its source's **Read replicas** panel and the **Databases** list show each replica's state and lag, and **Monitoring** charts a PostgreSQL or MySQL replica's lag. Notifications report a replica that stops replicating, cannot reach its running source for 10 minutes, or falls 10 minutes behind, and when it recovers.
- **Promote** makes a replica a standalone database that accepts writes, keeping its endpoint, data, users and settings. The source is not changed. To replicate again, create a new replica.
- A database with replicas cannot be deleted or upgraded: promote or delete its replicas first. Point-in-time recovery stays on the source; a MySQL source closes its binary log every minute while it is on, and replicas follow without a pause.

## Modify, reboot and protect

For one change at a time, use the database's **Settings** tab. Its settings come in four groups: **Engine** (version and build), **Capacity** (instance size, host port and storage), **Backups and maintenance** (automated backups, the maintenance window, restore drills and point-in-time recovery) and **Protection** (Require TLS and deletion protection), with engine parameters and tags below. Each has its own **Change** button or switch, and changes that need a restart ask whether to apply now or at the next restart.

**Modify** changes the CPU and memory limits, host port, backup retention and window, maintenance window and automatic patching, engine parameters, deletion protection, Require TLS and tags. It ends with a summary of modifications showing each attribute’s current and new value:

- Retention, backup and maintenance windows, automatic patching, deletion protection and tags apply at once, without a restart.
- CPU, memory, engine parameters and Require TLS need a new container. For a running database, choose **Apply during the next restart** (Reboot, or Stop and Start) or **Apply immediately**, which restarts it now. A pending change shows on the database page until it applies; a stopped database applies changes when it starts.
- A port change always applies immediately and restarts a running database, as in RDS.

If an immediate change cannot start, for example because the new port is used by another program on the VPS, OpenRDS restores the previous settings, restarts the database with them, and reports why.

A starting database gets up to 15 minutes to become healthy, enough to replay its write-ahead log after the host lost power. A database that exits while starting, for example over a setting it refuses, fails within seconds instead. Stopping or rebooting gives the database up to 2 minutes to finish writes and flush its caches, and Docker waits as long when the host shuts down, so a busy database is not killed mid-write. PostgreSQL gets a `/dev/shm` as large as its memory limit (1 GiB without one), which parallel queries on large tables need: Docker's 64 MB default makes them fail with `could not resize shared memory segment`. Databases created before these settings existed get them at their next start or reboot.

Turn on **deletion protection** to make delete fail until it is turned off. When you delete a database you can take a **final snapshot** first; it needs a running database, and if it fails nothing is deleted.

### Several databases at once

In **Databases**, tick the databases to act on (Shift-click ticks a range, the box in the header ticks the page) and use the bar that appears above the list: **Start**, **Stop**, **Reboot**, **Snapshot**, or **Tags** to add a tag to all of them or remove one. A button shows how many databases it applies to when that isn't all of them. OpenRDS lists the databases before it starts and names the ones it skips and why, such as a database that is already running or busy with another operation. It works on three at a time, each as its own operation, so the events and the audit log show every database. The progress dialog can be closed while the work goes on. Databases that failed stay ticked, to try again. Ticks stay while you filter and page; Escape clears them. Delete stays one database at a time. On a phone, tap **Select** first: tick boxes appear, a tap on a database ticks it instead of opening it, and **Done** clears the ticks. The bar sits at the bottom of the screen there.

![Bulk actions: three databases ticked, with start, stop, reboot, snapshot and tags for all of them above the list](images/bulk.png)

### Engine parameters

Each engine offers a checked list of settings, such as `shared_buffers`, `work_mem`, `max_connections` and `shared_preload_libraries` (`pg_stat_statements` by default, for the Performance tab) for PostgreSQL; `innodb_buffer_pool_size`, `slow_query_log` and `sql_mode` for MySQL; `maxmemory-policy`, `save` and `notify-keyspace-events` for Valkey. `GET /api/engines` and the parameter editor list every setting with its type, range, default and description. Values are validated before they reach the database command line, and a cache size (`shared_buffers`, `innodb_buffer_pool_size`) must be smaller than the memory limit.

For heavy workloads, PostgreSQL also offers autovacuum settings, `wal_compression`, `checkpoint_completion_target`, `synchronous_commit`, parallel worker limits, `hash_mem_multiplier`, `track_io_timing` and `idle_session_timeout`; MySQL offers `innodb_io_capacity_max`, `innodb_log_buffer_size`, `innodb_parallel_read_threads`, the per-query `sort_buffer_size` and `join_buffer_size`, and `max_execution_time`; Valkey offers `activedefrag` and `maxmemory-eviction-tenacity`.

**Memory settings follow the memory limit**, as RDS sizes them to the instance class, so a larger instance uses its memory without tuning:

| Engine | Setting | With a memory limit |
| --- | --- | --- |
| PostgreSQL | `shared_buffers` | 25% of the limit |
| PostgreSQL | `effective_cache_size` | 75% of the limit |
| PostgreSQL | `maintenance_work_mem` | 1/16 of the limit, from 64MB to 2GB |
| MySQL | `innodb_buffer_pool_size` and `innodb_buffer_pool_instances` | 75% of the limit less 256 MiB for the server, in one instance per GiB up to 8, rounded down to whole 128 MiB chunks per instance so MySQL never rounds it up |
| Valkey | `maxmemory` | 75% of the limit |

A value you set yourself always wins; if you set `innodb_buffer_pool_size`, MySQL chooses its own instance count. Without a memory limit the engine defaults stay, because OpenRDS cannot know how much of the host a database may use. **Settings** shows the sized values, and they change with the memory limit at the next restart.

Parameters are passed on the command line from a generated Compose override, so they apply when the container starts. **Settings** lists each one as applied or pending a restart. Valkey’s append-only persistence is not offered: when AOF is switched on through a restart, Valkey starts from an empty append-only file instead of its RDB snapshot. Restores keep the snapshot’s parameters unless you change them.

### Limit an instance’s disk usage

Set **Data volume limit (GiB)** when creating or restoring an instance. For example, `20` (API: `"diskGiB": 20`) gives that database a fixed-size ext4 filesystem. Docker has no portable volume-size setting, so OpenRDS stores a sparse disk image in the `openrds_disk_images` volume (or in `openrds/images` on the [disk you chose](#disks-and-storage)), attaches it with a loop device, and mounts it through the normal local volume driver. Writes past the filesystem fail. Usable space is slightly less than the requested size because ext4 keeps its own metadata. The image is a ceiling, not reserved free space. Docker logs, image layers and OpenRDS backups are outside the cap. **Settings → Storage → Measure usage** estimates allocated data-file space on demand.

This needs rootful Docker on Linux, because attaching the image uses a short-lived privileged helper (`openrds-disk-helper`). The database container itself stays unprivileged. Each capped database uses one loop device until it is deleted. After a server or Docker restart, OpenRDS reattaches those devices when it starts. Docker may try a capped database before that and give up when its disk is missing; OpenRDS then starts it and records **Start database after Docker restart** in Events. Databases you stopped yourself stay stopped. Rootless Docker and daemons that cannot create loop devices show **Limits not enforceable here** and reject a capped request before creating an instance. Leave the field blank (API: `diskGiB: 0`) for a regular volume.

Choose **Settings → Storage → Resize** to change the limit. A bigger limit applies at once, while the database runs: OpenRDS grows the disk image and its ext4 filesystem. It needs that much more free space on the database's disk. To make the limit smaller, stop the database first; shrinking is refused when the data does not fit, and the previous size is kept. A limit cannot be added to or removed from an existing volume in place: restore a backup into a new instance for that change. Restores inherit the source cap unless you override it; backups from before this feature default to uncapped.

**Storage autoscaling** raises the limit for you, like RDS storage autoscaling. Turn it on when you create a database, or under **Settings → Storage autoscaling**, and choose a maximum. When the volume is 90% full, OpenRDS raises the limit while the database runs: by a tenth, or enough to leave a fifth free if that's more, and never past the maximum. It checks every 5 minutes. **Events** records each change. When it can't grow the limit, say because the disk is full, it tells the **Disk space** notification channels and tries again an hour later.

## Backups and snapshots

- **Automated backups** run during each database’s backup window (UTC, at least 30 minutes long) and are kept for its retention period of 1–35 days. They run once a day by default; choose a **frequency** of every 1, 2, 3, 4, 6 or 12 hours to lose less data if something goes wrong. More frequent backups repeat from the window’s start, each run open for the window’s length (at most the interval), so every 6 hours from 03:00 means 03:00, 09:00, 15:00 and 21:00 UTC. Each backup is a full logical copy, so the form shows how many a schedule keeps: every hour for 7 days keeps about 168. The disk reserve still stops a backup that would fill the disk. The scheduler checks every minute. A database that is stopped, busy or unhealthy for a whole window misses that run, and the dashboard recommends checking any database whose latest backup is more than its interval plus two hours old. Automated backups expire after their retention period, even when their database has been deleted. A new retention period applies to the database’s existing automated backups; turning automated backups off keeps the existing ones until they expire. The console suggests a free half-hour window for each new database so databases on one host do not all back up at once; an API request without `backupWindow` uses 03:00–03:30.
- **Snapshots** are manual: **Actions → Take snapshot** on a running database, or a final snapshot at deletion. They stay until you delete them. **Keep** turns an automated backup into a snapshot that never expires.

Backups cover one database: PostgreSQL uses a custom-format `pg_dump` of `app`; MySQL uses `mysqldump` of `app` with routines, events and triggers; Valkey writes an RDB snapshot. These are logical backups, not whole-server snapshots: additional databases, cluster roles and replication state are outside their scope; point-in-time recovery (below) adds the logs between them. MySQL’s consistent snapshot applies to transactional tables; avoid schema changes during a dump. **Restore** always creates a **new** database with fresh credentials and leaves the source and backup intact; the form starts from the source’s size, data volume limit and parameters. Valkey is stopped while the snapshot replaces its data files, then started so it loads that snapshot. If an import fails, the target is marked **Restore incomplete**.

MySQL dumps are plain SQL, so OpenRDS stores them gzip-compressed, usually several times smaller; PostgreSQL's custom format and Valkey's RDB files are compressed by the engine already. Backups taken before compression existed stay as they are and restore as before.

A snapshot, restore or import of a large database can take hours. It keeps running when you close the browser or the SSH tunnel drops, for up to 24 hours, and **Events** shows how it ended.

Backups are stored **on the same VPS**, usually on the disk the databases use, and a full disk stops every database on it. So a backup does not start unless the disk keeps a reserve free after it (5% of the disk, from 2 GiB to 10 GiB), judged by the size of the database's previous backup, and a backup that runs the free space down to the reserve stops and is removed. The dashboard warns when free space gets close. Connect **backup storage** (below), or download a copy to independent storage, to recover from losing the host. Downloaded `.dump`, `.sql.gz` (older MySQL backups: `.sql`) and `.rdb` files can also be restored with standard `pg_restore`, `gunzip` with `mysql`, and Valkey or Redis tools.

### Point-in-time recovery

Like RDS, a PostgreSQL or MySQL database can be restored to **any second** of its retention period, not only to its backups. Turn on **Settings → Point-in-time recovery**. It needs automated backups; PostgreSQL applies it with a restart, MySQL at once. Read replicas don't have it: turn it on for their source.

**PostgreSQL**

- PostgreSQL archives every finished WAL segment, and at least once a minute when anything changed, to an archive volume of its own. OpenRDS collects the segments every minute into the backup library, gzip-compressed, and copies them to backup storage when it is connected. So a restore can miss at most about the last two minutes.
- Automated backups become **physical base backups** (`pg_basebackup`), the starting points for replaying WAL. The first one is taken right after the restart. They also restore faster than logical dumps for large databases, into the same PostgreSQL version. Snapshots you take stay logical dumps, which restore into the same or a newer version.
- **Backups** shows the recovery window, from the end of the oldest base backup to the newest archived WAL, and **Restore to point in time** picks a second in it (in UTC). A **new** database is created from the newest base backup before that second, replays WAL up to it, and opens. The source keeps running. The new database gets the source's size, storage, parameters and TLS setting and its own owner password; database users from the source are turned off, so create them again.
- WAL older than the oldest base backup is removed, here and in backup storage, as backups expire. Turning point-in-time recovery off stops archiving; what was archived stays until the retention period ends. An engine upgrade starts a new window with a base backup of the new version, and keeps the old one for its retention period.
- After losing the server, connect the same backup storage on a new one, **Import** a base backup, and restore it with a target time (API: `targetTime`): the WAL comes from storage.

**MySQL**

- MySQL writes every change to its binary log anyway. Once a minute, when the open binary log holds changes, OpenRDS closes it (`FLUSH BINARY LOGS`) and copies the closed logs into the backup library, gzip-compressed, and to backup storage when it is connected. So a restore can miss at most about the last two minutes. The database keeps its own copies for `binlog_expire_logs_seconds`, which must be at least a day (or 0) while point-in-time recovery is on.
- Automated backups stay `mysqldump` dumps that record the binary log position they were taken at; **Backups** lists them as base backups. Recording the position takes a moment of global read lock, which waits for running queries, so a base backup doesn't start while a query has run for over 5 seconds, gives up after 5 more, and is tried again later. Snapshots you take are plain dumps.
- **Restore to point in time** creates a **new** database, loads the newest base backup before that second, then replays the binary logs from its position with MySQL's own replication applier, stopping before the first transaction committed after that second. Changes to database users and grants are skipped: the new database has its own owner password and none of the source's users, so create them again. Events wait while the logs replay, then run as on the source. A base backup restores into the same or a newer MySQL version.
- Binary logs older than the oldest base backup are removed from the library and backup storage as backups expire. If MySQL removed a log before OpenRDS copied it, for example while OpenRDS was down for longer than `binlog_expire_logs_seconds`, Events records it, and times between the backups around the gap can't be restored. An engine upgrade starts a new window with a base backup of the new data.
- After losing the server, connect the same backup storage on a new one, **Import** a base backup, and restore it with a target time (API: `targetTime`): the binary logs come from storage.

If collection fails five times in a row, Events records it, and notifications send it.

### Restore drills

A backup counts once it has been restored. Once a week, in each database's [maintenance window](#maintenance-and-engine-patches), OpenRDS restores the database's newest backup into a temporary database, asks the engine what it holds, and deletes it again.

- The temporary database runs on the database's server as a Compose project of its own (`<project>-drill`), with its own volume and network, no host port, at most 1 CPU and the source's memory limit. It has no pooler, gateways or archiving, and isn't listed among your databases or watched by health checks and alarms. The source keeps running and nothing about it changes.
- PostgreSQL and MySQL report how many tables the restored database has and how large it is; Valkey reports its keys. The backup then shows as **Verified** in the **Restore test** column of the backup tables, and the database's **Settings** and **Backups** tabs show the latest drill.
- A drill that fails is a failed operation: the database page and the dashboard say which backup didn't restore and why, and the channels that receive **Failed operations** hear about it. The temporary database is removed either way; if the console stopped during a drill, it removes what was left when it starts again.
- One drill runs at a time on each server. On the console's own server a drill needs free space for about twice the backup, or four times for compressed and physical backups. A database tested in the past six days, by hand or in its window, is skipped that week.
- **Test restore** on the database's **Backups** tab, or **Test now** under **Settings → Restore drills**, tests the newest backup at once. **Test restore** in a backup's menu tests that backup, also one of a database that was deleted.
- Drills are on for every database, including databases created before drills existed. Turn them off under **Settings → Maintenance** on the database, or in **Modify**.

Logical dumps restore into the source's engine version when it is newer, as a restore may; physical base backups restore into their own version. The latest drill of each database is kept in `drills.json` in the control volume, and each backup keeps its own.

### Backup storage (S3-compatible)

Under **Settings → Backup storage**, an admin connects any S3-compatible object storage: Amazon S3, Cloudflare R2, Backblaze B2, Wasabi, MinIO or another service. Choose the provider to fill in its usual endpoint, region and URL style, then enter the bucket, an optional folder and an access key that can read, write, list and delete in the bucket. **Test connection** writes, reads and deletes a small object; settings are only saved when that works. Create the bucket first and keep it private, and turn on [encryption](#encryption) so the copies are unreadable without your recovery key.

- Every backup, automated or snapshot, is copied to `<folder>/<backup id>/data` and `meta.json` right after it is taken; existing backups are copied when you connect. Large backups upload in parts. Failed copies are retried every 10 minutes, and the dashboard warns about them.
- Copies follow the library: deleting a backup, or its expiry, deletes its copy.
- **Backups in storage** lists every copy in the folder, including copies from other servers. After losing a server, install OpenRDS on a new one, connect the same bucket and folder, and **Import** a copy: it becomes a snapshot you can restore.
- **Disconnect** stops copying and forgets the access key; copies already in the bucket stay.

Requests are signed with AWS Signature Version 4 and carry the SHA-256 of their payload. The secret key is kept in the control volume and never returned by the API.

#### Encryption

Turn on **Encryption** under **Settings → Backup storage** and OpenRDS encrypts each copy on the server before it uploads it: backups, PostgreSQL WAL and MySQL binary logs. Anyone who can read the bucket, the storage provider included, sees only noise. Backups on the server itself stay as they are.

- OpenRDS creates a random 256-bit key and shows its **recovery key** once, such as `ORK1-ABCDE-…`, to copy or download. Keep it away from the server and the bucket, for example in a password manager: without it, nobody can open the copies after losing the server, not even you. The dialog stays open until you tick that you saved it.
- Every copy in the bucket is then uploaded again, encrypted, in the background; the copy counts show the progress. **Replace key** does the same with a new key, and **Turn off** with no encryption. The server keeps every key it has used, so copies made with an older key still import here.
- A copy is split into 64 KiB chunks, each sealed with AES-256-GCM under a key derived for that copy, so a changed, reordered or cut copy is refused rather than restored. The copy's `meta.json` names the key by its ID, such as `3f9a 21c0`, but holds no key.
- **Backups in storage** shows each copy's key, and whether this server has it. To restore on a new server, connect the same bucket and folder, **Import** a copy and paste its recovery key: spaces, dashes and lower case are fine, and a typo is caught by the key's checksum. The server keeps the key, so other copies with it import without asking, and a server that encrypted nothing yet encrypts its own copies with it from then on.

The keys are in `backup-keys.json` in the control volume, kept when storage is disconnected. Treat it as secret, like the rest of the volume.

## Accounts and roles

Everyone signs in with their own username and password. Each account has a role:

| Role | Can |
| --- | --- |
| **Admin** | Everything, including inviting people and changing roles. |
| **Operator** | Create, modify, start, stop and delete databases; take, restore, download and delete backups; manage database users, passwords and network access; reveal database passwords. |
| **Viewer** | Read-only: databases, monitoring, logs, backups and events. No passwords, no backup downloads, no changes. |

**The first account.** A new installation asks for the administrator account first. When the console is open to the internet, it also asks for the **setup code** the installer printed, so a stranger who finds the address first can't claim it. The code has twelve letters and digits, 60 random bits, and wrong codes count toward the same address lock as wrong passwords. It's kept in `setup-code` in the control volume until the first account exists; print it again on the server with `docker compose exec openrds openrds setup-code`. Scripts that create the first account with the API key don't need it, and a private console doesn't ask for it.

The server enforces the role on every API request; the console hides what a role cannot do. An admin invites someone from **Settings → Users**. OpenRDS returns a one-time link that expires after 72 hours, and the person chooses their own password with it, so the admin never handles it. **Reset password** signs the account out everywhere and issues a new link. Disabling an account signs it out at once. You cannot change your own role, disable or delete yourself, or leave OpenRDS without an active administrator.

Passwords have at least 10 characters, or the length set under **Settings → Security**, and are stored as PBKDF2-SHA256 hashes with 600,000 iterations. Passwords that are easy to guess are refused: common words and patterns such as `Password123!` or `Welcome2026`, repeated or sequential characters, and the person's own username or name. The rules apply when someone chooses a password; existing passwords keep working.

Five failed sign-ins in a row lock that username for 30 seconds, doubling up to 15 minutes. Twenty failures from one address within 15 minutes lock that address out for 15 minutes, whichever usernames it tries. Both are recorded in the audit log, and a lock is sent to the **Security** notification channels.

**Sessions** are kept on the server; the browser holds only a random secret in an HTTP-only cookie. A session lasts 12 hours, and can also end after a while without use (see [Security settings](#security-settings)). The console's own refreshes, such as the list every 15 seconds or live charts and logs, don't count as use. **Settings → Account → Sessions** lists where you're signed in, with the browser, address and last activity, and signs out any one of them; **Sign out other sessions** ends all but this one, and so does changing your password. An admin can sign someone out everywhere from **Settings → Users**.

**Confirm it's you.** Revealing or resetting a database password, adding, changing or deleting a database user, downloading or deleting a backup, deleting a database, exporting the audit log, setting up or turning off two-factor sign-in, new recovery codes, making an API token or a new secret for one, and every change only an admin can make ask for your password again when you last entered it more than 15 minutes ago. Each of them starts the 15 minutes again, so a series of changes asks once. Scripts that send the API key or a token are not asked.

Events record who did what: an account name (also for its [API tokens](#api-tokens)), `command line` for the reset command below, `API key` for scripts, or OpenRDS itself for scheduled work. The [audit log](#audit-log) records more: sign-ins, refusals, and where each request came from.

**Forgot your password?** Another administrator can send you a reset link from **Settings → Users**. If you are the only administrator, run this on the server, in the OpenRDS folder, and open the link it prints:

```sh
docker compose exec openrds openrds reset-password YOUR_USERNAME
```

Accounts decide who can do what once connected; the network decides who can connect. The installer can open the console to the internet, at `https://` and the server's address (see [Domain and HTTPS](#domain-and-https)). Otherwise it listens only on the VPS, and each person reaches it through their own SSH tunnel, or through a TLS reverse proxy you put in front of it. Either way, [**Allowed addresses**](#security-settings) decides who may open it.

### Two-factor sign-in

With two-factor sign-in, OpenRDS asks for a code from an authenticator app on your phone after your password, so a stolen password alone can't open the console. Any app for time-based codes works, such as Google Authenticator, Microsoft Authenticator, 1Password or Bitwarden.

**Set it up** from **Settings → Account → Two-factor sign-in**: scan the QR code with the app, then enter the 6-digit code it shows. On the phone itself, **Can't scan it?** opens the key in the app or shows it for typing. The app lists the account as OpenRDS with your username and the server's name. OpenRDS then shows ten **recovery codes**, this once: copy or download them and keep them somewhere other than your phone, such as a password manager. Turning it on signs out your other sessions, which were signed in with the password alone.

**Sign in** with your password, then the newest code from the app. Each code works once. The one before and the one after are accepted too, for a phone clock a little off. Wrong codes count toward the same lock as wrong passwords, and after five of them, or five minutes, OpenRDS asks for the password again. A password reset link asks for the code too.

**Lost your phone?** Choose **Use a recovery code** instead. Each recovery code works once, and signing in with one is sent to the **Security** notification channels. The account page shows how many are left and warns at three; **New recovery codes** replaces them all, used or not. Without the phone or the codes, another administrator resets two-factor sign-in from **Settings → Users**, and you sign in with your password and set it up again. If you are the only administrator, run this on the server, in the OpenRDS folder:

```sh
docker compose exec openrds openrds reset-two-factor YOUR_USERNAME
```

**New phone?** Turn two-factor sign-in off and set it up again on the new phone. If it's required for your role, an administrator resets it instead.

**Require it** under [Settings → Security](#security-settings), for administrators or for everyone. Anyone it applies to who hasn't set it up does so before anything else: right after the password, or at their next click when already signed in. You need it on your own account before you can require it for your role. Scripts that send the API key are never asked for a code.

The audit log records each step: setup, sign-ins with the kind of code, wrong codes, new recovery codes, turning it off and resets. Turning it off and resets also go to the **Security** channels.

### A person's page

Each name under **Settings → Users** opens that person's page: their role and status, two-factor sign-in, the databases they reach, where they're signed in, their API tokens, and their latest audit entries, either **By** them or **About the account**. From there an admin changes the role, resends an invite, resets the password or two-factor sign-in, signs them out, revokes a token, or disables and deletes the account. **Open audit log** shows all of their entries.

![A person's page: account, two-factor sign-in, database access, sessions, API tokens and recent activity](images/user.png)

### Access to some databases

An operator or viewer can be limited to some databases: **Database access → Change** on their page. Choose databases by **tag**, such as `env=staging`, by **server**, or by **name**: an exact name, or the start of one followed by `*`, such as `staging-*`. A database is in reach when any rule matches it, and the dialog shows how many databases the rules reach now.

Everything else is hidden from them: other databases, their backups and their events, and the API answers as if those didn't exist. Of the events about people, they see only their own account's. A backup follows its database; once the database is deleted, the backup keeps the tags and server it was taken with. Backups taken before OpenRDS recorded those are reached only by a name rule.

They still create databases, inside their access: the form adds the first tag of their scope and offers only their servers. A restore, a copy to a point in time, a read replica or a move must end inside too, and a tag change that would take a database outside is refused. Their [API tokens](#api-tokens) have the same limit. Admins always reach every database, and making someone an admin lifts the limit.

![Limiting an operator to databases tagged env=staging or named staging-*](images/scope.png)

### API tokens

Scripts can use a **personal API token** instead of the shared API key. Everyone makes their own under **Settings → Account → API tokens**: a name, a role up to their own, and how long it lasts: 7, 30, 90 (the default) or 365 days. Every token expires. The token is shown once and OpenRDS keeps only its hash. Send it like the API key, as `Authorization: Bearer ordt_…`.

A token acts as its owner. The audit log records its requests under the owner's name, with the token's name, and its role never exceeds the owner's, even after the owner's role changes. A token can't change its own account: no passwords, sessions, two-factor sign-in or other tokens. The list shows when each token was last used and from where. A week before a token that was used in the last month expires, OpenRDS warns its owner on the dashboard and through the **Security** channels; **New secret** gives it a new secret and a new expiry. **Revoke** stops a token at once. Admins see and revoke anyone's tokens on their page. Disabling an account stops its tokens, a password reset pauses them until the new password is set, and deleting the account deletes them. A new token with the Admin role is sent to the **Security** channels.

![API tokens on the account page: last used, expiry and the actions for each](images/tokens.png)

### The API key

The shared API key has the Admin role. Older scripts use it, and so does the command line on the server. **Settings → Security → API key** shows its last four characters, when and from where it was last used, and how many personal tokens are in use. **Rotate key** replaces it, for example after it leaked: the old key stops at once, browsers that signed in with it are signed out, and the new key is shown once. On the server, the same:

```sh
docker compose exec openrds openrds rotate-api-key
```

## Security settings

Admins change these under **Settings → Security**, in four groups: Sign-in, Sessions, Console access and Audit log. Changing anything brings up a bar at the foot of the page: **Save changes** saves them all at once, and **Discard** puts back what was saved. Each save is recorded in the audit log and sent to the **Security** notification channels.

| Setting | Default | What it does |
| --- | --- | --- |
| **Minimum password length** | 10 characters | 10 to 64 characters, for new passwords. |
| **Block easy passwords** | On | Refuses common words and patterns, repeated or sequential characters, and the person's own name. |
| **Require two-factor sign-in** | No one: each person decides | Administrators, or everyone. Anyone it applies to without it sets it up before going on; see [Two-factor sign-in](#two-factor-sign-in). |
| **Sign out after** | 12 hours | 1 hour to 1 week from sign-in. Shortening it ends older sessions at once. |
| **Sign out when idle** | Never | 5 minutes to 24 hours without use, and no longer than the session. |
| **Allowed addresses** | Anyone who reaches the console | Addresses or ranges, such as `203.0.113.7` or `203.0.113.0/24`, that may open the console. The server itself is always let in, so the command line keeps working, and `/healthz` always answers. OpenRDS refuses a list that leaves out the address you are saving from. |
| **Trusted proxies** | None | The addresses of reverse proxies in front of the console. OpenRDS then takes a visitor's address from `X-Forwarded-For` (the last address that isn't a trusted proxy) and HTTPS from `X-Forwarded-Proto`; anyone else's headers are ignored. |
| **Keep entries for** | 1 year | How long the audit log keeps entries: 90 days to 5 years in the console, 30 days to 10 years through the API. |

When the installer opened the console to the internet at an IPv4 address, OpenRDS sees each visitor's own address, so the allowlist works as it is. Through an SSH tunnel, everyone arrives from the server's own Docker address, such as `172.17.0.1`, and so do visitors of a console opened at an IPv6 address, so the allowlist can't tell people apart there. Use it with a reverse proxy, a VPN or a private network. Someone at an address that isn't allowed sees an error page; the refusal is recorded and sent to the **Security** channels, once a minute and once an hour per address.

When the console is reached over HTTPS, through a trusted proxy or directly, its session cookie is marked Secure and it sends `Strict-Transport-Security`. Every page also turns off camera, microphone, location and payment features, keeps other windows from reaching it, and allows no scripts or styles from elsewhere.

## Audit log

**Settings → Audit log** records who did what, from where, for admins:

- sign-ins and sign-outs, including failures with the username that was tried, wrong two-factor codes, locks, and invitations accepted;
- every change through the console, the API or the command line;
- password reveals, backup downloads and audit log exports;
- requests refused for lack of a role, and visits from addresses outside the allowlist.

Each entry has the time, the person and how they connected (console, API key, one of their API tokens by name, or command line), their role, the address and browser, the action and what it acted on, the outcome (**Succeeded**, **Failed** or **Denied**), the HTTP status and any error message. Filter by person, outcome, period or text, in pages of 50; the page follows new entries. Repeated refusals, such as a script with a wrong API key, are recorded once a minute each.

The newest 20,000 entries show in the console. **Export** downloads every kept entry that matches the filters, oldest first: **CSV** for spreadsheets, or **JSON Lines** exactly as stored. Cells that would start a spreadsheet formula are prefixed with `'`.

The log lives in `audit/` in the control volume, one file a month, readable only by OpenRDS. Months older than the retention period are deleted, and the oldest months also go once the log passes 512 MiB. Each entry carries the SHA-256 hash of the one before it, so **Check integrity** finds an entry that was edited, removed or slipped in, and a log that was cut short. Someone with root on the server could still rewrite the whole chain: to keep a copy out of their reach, export the log regularly or ship the JSON Lines to a log store you trust.

## Domain and HTTPS

On a new server, the installer asks whether to open the console from your browser, at `https://` and the server's IP address, and that's the default. The console then serves HTTPS itself, on port 443 (8443 when another program has 443), and answers plain HTTP on port 80 with a redirect to HTTPS. It keeps listening on `127.0.0.1:8080` on the server too, so SSH tunnels and the command line keep working. The installer writes this to `compose.override.yaml` in the install folder, which updates leave alone; `OPENRDS_PUBLIC=0 sh install.sh` takes it away, and `OPENRDS_PUBLIC=1 sh install.sh` opens a private console. At an IPv4 address, these ports take IPv4 only, so the console sees each visitor's own address.

**Settings → Domain and HTTPS**, for admins, shows where people open the console and its certificates.

![Settings → Domain and HTTPS: the console's address, its domain with a certificate from Let's Encrypt, and the built-in certificate](images/domain.png)

- **The built-in certificate.** At the IP address, the console uses a certificate from the installation's own authority, the one that signs database certificates. Browsers warn about it once, because they don't know that authority; to stop the warning on your computer, download the **CA certificate** and trust it. The certificate lasts 397 days, the most browsers accept, and is replaced a month before it expires, while the console runs.
- **A domain.** Point a domain's A record at the server, then **Add domain**. OpenRDS checks that the domain points at this server, then gets a certificate from [Let's Encrypt](https://letsencrypt.org/) for it, usually within a minute, and the console opens at `https://` and the domain without a warning. Adding a domain means you accept Let's Encrypt's [Subscriber Agreement](https://letsencrypt.org/repository/). The IP address keeps working, with the built-in certificate, which names the domain too, so the domain also opens, with a warning, until its own certificate arrives.
- **Renewals** start a month before the certificate expires. When an attempt fails, the page shows Let's Encrypt's reason and when OpenRDS tries again: after an hour, then twice as long each time, up to a day. **Try now** tries at once. A failed renewal is sent to the **Security** notification channels, while the current certificate still works.
- **Change** moves the console to another domain, and **Remove** takes it back to the IP address. Both are recorded in the audit log and sent to the **Security** channels.

Let's Encrypt checks the domain over port 80, so a domain needs that port: the page says so when another program on the server uses it. With Cloudflare, turn its proxy off for the record (**DNS only**), or the domain points at Cloudflare instead of the server.

Once the console has a domain, links in alerts and from the command line use it, and databases on the console's own server use it as their public address, unless their server has another one set under **Servers**, so connection strings for the internet name the domain. A read replica that copies over that address keeps the domain from changing until you promote or delete it.

The console's own server needs only SSH, 443 and 80 open in a provider's firewall. Behind a reverse proxy of your own instead, set `OPENRDS_PUBLIC_URL` to the address people open, without `OPENRDS_HTTPS_LISTEN`: the proxy then serves HTTPS, the page says so, and links use that address.

## Updates

OpenRDS comes in numbered releases, such as `v0.2.0`. **Settings → Updates** shows the version the console runs, when it last looked for new ones, and what changed since, newest first, with each release marked and a link to its release notes. It looks every 6 hours by itself (`OPENRDS_UPDATE_CHECK_INTERVAL`: at least `10m`, or `0` for never), and **Check now** looks at once. While a new version waits, admins see a dot beside **Settings** in the sidebar, the number of changes beside **Updates** in the settings menu, and a recommendation on the dashboard.

Under **Update channel** on the same page, choose which versions the install takes:

- **Releases**, the default. A release is a tag such as `v0.2.0` on `main`, made once the checks pass on it. Between releases nothing is offered.
- **Every change.** Each change merged into `main`, as soon as it's there: the newest features, with less testing. Its versions read like `v0.2.0 + 3`, the third change after `v0.2.0`.

Switching only changes what's offered; nothing installs until **Update now**. Updates only move forward: back on **Releases** from a change after the newest release, OpenRDS waits for the next release instead of going back. The channel is kept in the install folder's git config (`openrds.channel`), so running the install command again follows it too, and `OPENRDS_CHANNEL=main` or `stable` chooses it from the command line.

![Settings → Updates on the Releases channel: v0.2.0 is out with four changes, its release notes and the Update now button](images/updates.png)

**Update now** installs the newest version. Admins confirm it, and enter their password again if they last did more than 15 minutes ago. Then:

1. **Download.** OpenRDS moves the install folder on the server, `~/openrds`, forward to the new version with git.
2. **Build.** It builds the new images. That takes a few minutes and some CPU; the console keeps working meanwhile, but changes to databases wait until the update ends.
3. **Restart.** It restarts the console with Docker Compose and waits until the new version is healthy. The page reconnects by itself and loads the new version, and you stay signed in.

Databases are containers of their own, so they keep running and serving your apps throughout. If the new version doesn't build or doesn't start, OpenRDS puts the old folder and images back and starts the old version again, and the page shows why, with **Details** from git and Docker. The audit log records who started each update and how it ended.

Updating from the console needs the standard install from the [install guide](install.md), a folder without hand-made changes (`git status` shows none), and a server that can reach GitHub. Otherwise the page says what's missing; running the install command again updates OpenRDS too. Running operations, such as a snapshot, a restore or a move, must finish first, and automated backups due during the update run right after it.

Under the hood: a container can't restart itself, so the console starts a short-lived container, `openrds-update`, from its own image, with the Docker socket, the control volume and the install folder. It runs git as the folder's owner and Docker Compose, writes its progress to `update/run.json` in the control volume, and removes itself when it's done. The previous console image stays as `openrds-openrds:rollback` until the next update. `docker compose exec openrds openrds version` prints the version and the commit the console was built from, such as `v0.2.0 (1a2b3c4)`.

## Alarms

Alarms watch your databases' metrics, like CloudWatch alarms on RDS. An alarm fires when a metric's average over a span stays above its threshold, for example CPU above 90% for 10 minutes, and resolves by itself when the average falls back. Every install starts with a recommended set that watches every database, new ones too:

| Alarm | Fires when |
| --- | --- |
| **CPU above 90%** | for 10 minutes, as a share of the CPU limit, or of the server's CPUs without one |
| **Memory above 90%** | for 10 minutes, of the memory limit, or of the server's memory without one |
| **Connections above 80% of the maximum** | for 5 minutes: `max_connections`, or `maxclients` for Valkey |
| **Replica lag above 60 s** | for 5 minutes, on read replicas |
| **Data volume above 85% full** | for 5 minutes, on databases with a disk size |
| **Disk above 85% full** | for 5 minutes, on each server's disks: the system disk and the [disks you added](#disks-and-storage) |
| **Statement running over 30 min** | for a minute, on PostgreSQL and MySQL. It starts off, because analytics queries can run that long on purpose |

Under **Settings → Alarms** everyone sees the alarms and what fires now. Admins add alarms, change a threshold, the span its average covers (1 minute to a day) and its severity (warning or critical), turn alarms off and delete them; **Restore recommended** brings back recommended alarms that were deleted. An alarm watches every database, the databases with all of some tags (such as `env=prod`), or the databases you pick. A **Disk space** alarm watches every disk of every server instead, and links to the server's Disks page when it fires. Installs from before disk alarms existed get the recommended one once.

A firing alarm shows on the dashboard under **Needs attention**, at the top of its database's page and in the database list. Firing and resolving are recorded in **Events** and sent to the notification channels that receive **Alarms**, once each: a metric that stays high doesn't send it again, and neither does a console restart or update. A database busy with an operation, such as a reboot, keeps its alarms as they are; a stopped one drops them without a message.

Alarms use the readings the console takes for its charts, every 30 seconds by default (`OPENRDS_METRICS_INTERVAL`); data volume and disk use are read every 5 minutes from their filesystems, which costs nothing like a scan of their files. An alarm waits until readings cover its span, and fires or resolves only when two readings in a row agree, so a short spike or the gap while a database restarts doesn't fire it. Alarms are kept in `alarms.json` in the control volume, and the ones firing in `alarm-state.json`.

## Notifications

Admins choose where OpenRDS sends problems under **Settings → Notifications**, like RDS event subscriptions. A channel is a Slack incoming webhook, a Discord webhook, a Telegram bot in a chat, any webhook that accepts JSON, or email through your SMTP server. Each channel receives the kinds of events you pick:

| Events | When |
| --- | --- |
| **Database health** | A database turns unhealthy, crashes and is restarted by Docker (with a separate message when it ran out of memory), keeps crashing while starting, or stops on its own; and when it is healthy again. |
| **Alarms** | A metric alarm fires or resolves ([more](#alarms)). Channels set up before alarms existed receive them when they receive database health. |
| **Failed operations** | Any operation in Events that failed, such as an automated backup, a [restore drill](#restore-drills), a restore or a copy to backup storage. The same failure is sent again only after 6 hours, so a copy retried every 10 minutes sends one message. |
| **Disk space** | Free space for backups falls below twice the reserve, falls below the reserve so backups pause, and recovers; or [storage autoscaling](#limit-an-instances-disk-usage) can't raise a limit. |
| **Maintenance** | An engine patch is ready for a database that you patch yourself, once per build, or one applied in a maintenance window ([more](#maintenance-and-engine-patches)). Channels set up before engine patches existed receive it when they receive database health. |
| **Security** | Sign-ins are locked after repeated failures, someone signs in with a recovery code, two-factor sign-in is turned off or reset, someone becomes an admin, security settings change, or an address outside the allowlist opens the console. The same lock or address is sent again only after an hour. Channels added before this kind existed don't include it: edit them to tick **Security**. |

OpenRDS checks every database once a minute. Changes an operation makes, such as a reboot or a stop you asked for, are not alerts, and the first check after the console starts only takes note. Health changes also appear in **Events**, where OpenRDS is shown as their author.

Adding a channel sends a test message first and saves the channel only when it arrives, so a mistyped URL is caught at once; **Send test** repeats it. Each channel shows when its last message went out, or why it failed. A message names the server, the time and a console link for the database, at the console's address or [domain](#domain-and-https); for a private console, it opens through your SSH tunnel. Webhook receivers get JSON with `source`, `server`, `category`, `severity` (`critical`, `warning`, `resolved` or `info`), `database`, `title`, `detail`, `at` and the whole message as `text`.

For email, set up the server first: host, port, STARTTLS or TLS, an optional user and password (for Gmail, an app password) and the sender address. OpenRDS connects and signs in before saving, and never sends a password over an unencrypted connection except to a relay on the server itself. Webhook URLs, bot tokens and the SMTP password are kept in `notifications.json` in the control volume and are never shown again.

## Monitor and operate

| Console area | What you can do |
| --- | --- |
| **Getting started** | Follow a checklist that ticks itself off: create a database, connect your app, turn on automated backups, keep a copy off the server, and invite your team. Your next step stands at the top with its button, and **Good to know** sums up the main ideas in a line each. A small card at the foot of the sidebar shows your progress until you finish, or until you choose **Hide from sidebar**. |
| **Dashboard** | On a new server, pick an engine to create your first database. Afterwards, see your databases with live CPU and memory, recommendations (unhealthy databases, firing alarms, engine patches to apply, backups off or missing, backups that failed a restore drill, low disk space for backups, a disk that's missing or nearly full, unencrypted backup copies, no notification channel, pending restarts, unprotected production databases, open or unencrypted public databases, a new version of OpenRDS), resources with CPU and memory allocation, and recent activity. |
| **Databases** | Filter by name, port, tag, engine, status or server; sort by any column; select a database to preview it, and use **Modify** or **Actions** (start, stop, reboot, take snapshot, move, delete). Long lists show 50 at a time, with a source's replicas on its page. Each database page follows the RDS console: a summary, then tabs for its overview, how to connect, database users, monitoring, performance, backups, settings, and logs and events. |
| **Backups** | Every recovery point, with tabs for **All**, **Snapshots** and **Automated**: restore, download, test a restore, keep or delete them, and see which ones a [restore drill](#restore-drills) verified. Pages of 50, sorted by any column and filtered by database. **Schedules** shows one row per database with its schedule, how many backups it keeps, its last and next backup, and a **Turn on** or **Change** button that edits the schedule in place. |
| **Events** | Review the last 1,000 operations with who ran them and failure details, in pages of 50, filtered by database or user, outcome or text. The sidebar counts new failures since your last visit. |
| **Settings** | One page with a menu of its sections. **Backup storage** copies backups off the VPS ([more](#backup-storage-s3-compatible)), and **Alarms** watches your databases' metrics ([more](#alarms)). For admins, **Notifications** sends problems to your team ([more](#notifications)); **Users** invites people, changes a role straight from the list, resends invites, resets passwords, signs someone out everywhere, and disables or deletes accounts; **Security** sets password and session rules and who may reach the console ([more](#security-settings)); **Audit log** reads, filters, exports and checks who did what ([more](#audit-log)); and **Updates** shows the version that runs, installs a new one in one click ([more](#updates)), and lists engine patches ([more](#maintenance-and-engine-patches)). In **Account**, everyone renames themselves, changes their password, and sees and ends their sessions. |

The **Monitoring** tab charts CPU utilization (as a share of the CPU limit, or of the host when unlimited), memory in use against the limit, and network and disk throughput over the last 1, 3, 6, 12 or 24 hours. Every 30 seconds (`OPENRDS_METRICS_INTERVAL`, 5s–5m) the control plane reads each running database’s container statistics from the Docker Engine API, four databases at a time on each server and every server at once. The Docker CLI rounds statistics to three significant digits, which would make long-running throughput coarse. Readings are kept for 24 hours in memory and saved to `metrics.json` every five minutes and at shutdown, so an update keeps the charts. Each chart has a table view and a keyboard-readable crosshair.

Below those, charts come from the engine itself, read every interval by running its own client inside the container: **Connections** (client connections, and for PostgreSQL and MySQL those running a statement), **throughput** (transactions per second for PostgreSQL, statements for MySQL, commands for Valkey), the **cache hit ratio** (PostgreSQL's buffer cache, MySQL's InnoDB buffer pool, Valkey's keyspace hits) and, for PostgreSQL and MySQL, the **longest running statement**. A falling hit ratio usually means the working set no longer fits in memory: raise the memory limit, and the memory settings follow it. A database with a disk size also charts its **data volume used**, read every 5 minutes. Readings the engine does not answer, for example while it starts, show as gaps.

### Performance

The **Performance** tab shows what the database is doing, like RDS Performance Insights. It needs the Operator role, because statement text can contain data.

- **Running now** lists statements in progress, longest first, with their user and what they wait for (a lock, I/O, a sleep). **Cancel** stops one statement and rolls back its transaction; the session stays connected, and Events records who cancelled it.
- **Top statements** ranks normalized statements (values replaced by placeholders) by total time, with calls, mean time and rows, since the statistics were last reset. PostgreSQL reads them from `pg_stat_statements`, which OpenRDS loads by default and creates in the `app` database the first time you open the tab; databases created earlier load it at their next restart. MySQL reads `performance_schema`. **Reset statistics** starts them afresh, for example after adding an index.
- **Valkey** has no statements to rank, so the tab shows its **slow log**: commands slower than `slowlog-log-slower-than` (10 ms by default), newest first, with the client address.

OpenRDS's own queries, and the container's health check, are left out of all of these.

### Large installations

The console stays quick with hundreds of databases and thousands of backups. It keeps the backup library and the event history in memory, reading a backup's details again only when it changes, and cuts pages of backups and events on the server, so a refresh every 15 seconds carries counts and the latest events rather than every row. It reads its own server's containers and capacity straight from the Docker Engine API, and runs its engine readings and Performance queries there too, rather than starting a `docker` process for each database every interval. The audit log keeps its newest 20,000 entries in memory, so its pages and filters answer in milliseconds. Pages and scripts are compressed, and the browser keeps them until a new version ships; replies larger than about 1.4 KB are compressed too, which helps over a slow SSH tunnel.

### Navigation

The sidebar holds the pages you use every day: Dashboard, Databases, Backups, Servers and Events. **Needs attention** appears below them only while a database needs you, and folds away. **Settings** sits at the bottom of the menu and opens one page for everything that configures the console, with its own menu: Backup storage, Alarms and Notifications, then Users, Security and Audit log, then Updates, and your Account. People who aren't admins see Backup storage, Alarms and Account. For admins, a dot beside **Settings** means a new version of OpenRDS is out. **Jump to** at the top of the sidebar, or **Ctrl K** (**⌘K** on a Mac) anywhere, finds any page, setting, database or server by a few letters, and offers Create database and Add a server. Until you finish or hide it, a small Getting started card at the foot shows your progress. Collapse the sidebar to icons on a desktop; on a phone it opens as a drawer, and the settings menu becomes a row you scroll sideways. Databases show their engine's logo everywhere they're listed. The account menu at the foot holds account settings, the light, dark or system theme, and sign-out.

Further down a database's page, its tabs stay at the top of the screen. On a phone:

- The database list shows a card for each database: its name, engine, tags, status, endpoint and load. The engine and server filters share one menu beside the search.
- A database opens with a short header: its name, status, size and endpoint, then **Connect** (or **Start**), **Modify** and a menu of actions. As you scroll, a bar with its name, status and **Connect** sits above the tabs.
- **Monitoring** starts with a row of chart names; tap one to jump to its chart.
- Creating a database keeps **Back** and **Next** in a bar at the bottom of the screen.

![OpenRDS on a phone: the database list as cards, a database with its health for the last hour, and the review step of creating one](images/phone.png)

## Where state lives

- `openrds_control` is the Docker volume mounted at `/var/lib/openrds`. It holds the API key (`admin-token`), accounts (`users.json`, with password hashes, two-factor keys and hashes of recovery codes), sessions (`sessions.json`, with only a hash of each browser's secret), personal API tokens (`tokens.json`, with only a hash of each token), security settings (`security.json`), the audit log (`audit/`), the last update's progress (`update/run.json`), instance metadata and database passwords, backup storage settings (`offsite.json`) and the keys that encrypt its copies (`backup-keys.json`), notification settings (`notifications.json`), alarms (`alarms.json`, and the ones firing in `alarm-state.json`), engine patch checks (`patches.json`), restore drill results (`drills.json`), the TLS certificate authority and database certificates (`tls/`), the console's domain (`site.json`), its built-in HTTPS certificate (`tls/console.*`), its Let's Encrypt certificate and account (`tls/site.*`, `tls/acme-account.*`), the setup code until the first account exists (`setup-code`), generated Compose overrides, activity history, metric history, and completed backups.
- Each database has its own named data volume. Its internal Compose project name is in `instances/<name>.json` in the control volume. Treat this metadata as secret.
- The control plane uses the host Docker socket to operate these projects and read their statistics, and Docker over SSH for other servers; anyone with shell access to the server, the API key or an administrator account is a trusted operator.
- Other servers are in `servers/`, and the console's SSH key, pinned host keys and SSH settings in `ssh/`. The key opens Docker on every server, so treat the control volume as secret.
- Disks you added are in `disks/`. A database on one keeps its data in `openrds/` at the disk's mount point: data volumes in `openrds/volumes/` and data volume limits in `openrds/images/`. OpenRDS's lines in `/etc/fstab` start with `# openrds disk`, and the file as it was before the last change is `/etc/fstab.openrds-previous`.
- The install folder's `compose.override.yaml`, written by the installer, opens the console to the internet (see [Domain and HTTPS](#domain-and-https)). Git ignores it, and updates keep it.
- To update: choose **Update now** under **Settings → Updates**, run the install command again, or check out the version you want (`git checkout v0.2.0` on a branch, or `git pull`) and run `sh install.sh`. Rebuilding the dashboard preserves existing database containers, volumes, and credentials. Existing databases keep automated backups off until you set a retention period. `docker compose down` in the checkout stops the dashboard; **`down -v` also deletes the control volume**.
- To rotate the API key, choose **Rotate key** under **Settings → Security**, or run `docker compose exec openrds openrds rotate-api-key`. Browsers that signed in with the old key sign in again; people who signed in with a password stay signed in. To sign everyone out, run `docker compose stop openrds`, `docker compose run --rm --no-deps --entrypoint rm openrds /var/lib/openrds/sessions.json`, then `docker compose up -d`.
