# Install OpenRDS on an Ubuntu VPS

This guide takes you from an empty Ubuntu server to a running database your app can use, with backups, alerts and a team. It takes about 20 minutes, and you don't need to know Docker.

**Contents:** [What you need](#what-you-need) · [1. Prepare the server](#1-prepare-the-server) · [2. Install OpenRDS](#2-install-openrds) · [3. Open the console](#3-open-the-console) · [4. Create your account](#4-create-your-administrator-account) · [5. Create a database](#5-create-your-first-database) · [6. Connect your app](#6-connect-your-application) · [7. Protect your backups](#7-protect-your-backups) · [8. Get alerts](#8-get-alerts) · [9. Invite your team](#9-invite-your-team) · [10. Internet access](#10-optional-allow-connections-from-the-internet) · [11. More servers](#11-optional-add-more-servers) · [12. More storage](#12-optional-add-more-storage) · [13. Your own domain](#13-optional-use-your-own-domain) · [Update](#update-openrds) · [Move to a new server](#move-to-a-new-server) · [Uninstall](#uninstall) · [Security checklist](#security-checklist) · [Troubleshooting](#troubleshooting)

## What you need

- **A VPS running Ubuntu 26.04 LTS**, the latest long-term support release, from any provider, on x86-64 or ARM64. OpenRDS is built for it, and every change is tested on it. Choose Ubuntu 26.04 LTS when you create the server; other 64-bit Linux that runs Docker Engine 28 or newer may work, but isn't tested.
- **SSH access** as a user that can use `sudo`, or as `root`.
- **A terminal on your computer** with `ssh`: Terminal on macOS and Linux, or PowerShell or Windows Terminal on Windows.

How big a server? Each database gets the memory you give it, so add them up:

| What you run | Memory | CPU | Disk |
| --- | --- | --- | --- |
| A first try: one or two small databases | 2 GB | 1–2 vCPU | 20 GB |
| A few production databases | 4–8 GB | 2–4 vCPU | 40 GB or more, SSD |
| Each MySQL database | add 1 GB | | |

Backups are full copies, kept on the same disk until they expire, so leave room for them: a 2 GB database backed up daily for 7 days needs up to 14 GB more. [Backup storage](#7-protect-your-backups) keeps copies off the server too.

Need more room later? You don't need a bigger plan: attach an extra disk from your provider and add it in the console ([step 12](#12-optional-add-more-storage)).

You don't need to install Docker yourself: the installer offers to do it, from Docker's official packages for Ubuntu 26.04.

## 1. Prepare the server

These steps take five minutes and make the server safer. On a server you already run, skip what you've done. In the commands, replace `203.0.113.10` with your server's IP address, from your provider's control panel.

**Sign in.** Open a terminal on your computer and connect with the user your provider gave you. OVHcloud and AWS give you `ubuntu`; Hetzner, DigitalOcean, Vultr and Linode give you `root`:

```sh
ssh ubuntu@203.0.113.10
```

**Check the Ubuntu version:**

```sh
lsb_release -ds
```

It should say **Ubuntu 26.04 LTS**. If it shows an older release, reinstall the server with Ubuntu 26.04 LTS from your provider's control panel. That erases the server, so do it before you put anything on it.

**Signed in as `root`?** Create your own user that can use `sudo`, copy your SSH key to it, and sign in again as that user. With `ubuntu`, skip this.

```sh
adduser deploy
usermod -aG sudo deploy
rsync --archive --chown=deploy:deploy ~/.ssh /home/deploy
exit
ssh deploy@203.0.113.10
```

**Update the system:**

```sh
sudo apt update && sudo apt upgrade -y
```

Ubuntu then installs security updates by itself every day (`unattended-upgrades` is on by default). If `apt` said a restart is needed, run `sudo reboot` and sign in again.

**Turn on the firewall, allowing SSH.** Ubuntu comes with `ufw`:

```sh
sudo ufw allow OpenSSH
sudo ufw enable
```

That's all `ufw` needs. The console's web ports, 443 for HTTPS and 80 for Let's Encrypt and redirects, are published by Docker, which goes ahead of `ufw`, so they need no rule there. The databases listen only on the server itself. A firewall in your provider's control panel, such as a cloud firewall or security group, can stay off; if you turn it on, allow TCP ports 22 (SSH), 443 and 80. If you later open a database to the internet, OpenRDS enforces its own allowlist on that port, because `ufw` can't (see [step 10](#10-optional-allow-connections-from-the-internet)).

**Check the memory:**

```sh
free -h
```

If the `total` in the **Mem** row is under 3 GB, add swap so a busy moment doesn't run out of memory:

```sh
sudo fallocate -l 2G /swapfile && sudo chmod 600 /swapfile
sudo mkswap /swapfile && sudo swapon /swapfile
echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab
```

**Signing in with a password?** Use an SSH key instead. On your computer, make one if you don't have it yet (`ssh-keygen -t ed25519`), then copy it to the server once:

```sh
ssh-copy-id ubuntu@203.0.113.10
```

## 2. Install OpenRDS

On the server, run:

```sh
curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh | sh
```

Prefer to read a script before running it? Download it, read it, then run it:

```sh
curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh -o install.sh
less install.sh
sh install.sh
```

The installer:

1. Downloads OpenRDS into `~/openrds` with git, which Ubuntu includes (it offers to install git if it's missing).
2. Offers to install Docker with Docker's official script if it's missing. Answer **Y**.
3. Continues with `sudo` if your user can't use Docker yet. Enter your password if asked.
4. Asks whether to open the console from your browser, at `https://` and your server's address. Press **Enter** for yes.
5. Builds and starts OpenRDS. The first build takes a few minutes.

```text
==> Console address
Open the console from your browser at https://203.0.113.10? [Y/n]
```

When it finishes, it prints the address and a **setup code**:

```text
OpenRDS is running.

  Open https://203.0.113.10 in your browser.
  Your browser warns once about the certificate, because the console made
  its own. Choose Advanced, then continue to the site.
  For a certificate browsers trust, add a domain under Settings → Domain and HTTPS.
  Can't reach it? Allow TCP ports 443 and 80 in your provider's firewall.

Open it now and create your administrator account with this setup code:

  R4WN-8TQE-3KZB
```

OpenRDS starts again by itself after the server restarts, and so do your databases.

- **Prefer to keep the console private?** Answer **n**. It then listens only on the server itself, and you open it through an SSH tunnel ([see below](#keep-the-console-private)).
- **Installing from a script?** Set `OPENRDS_PUBLIC=1` to open the console without the question, or `OPENRDS_PUBLIC=0` to keep it private: `curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh | OPENRDS_PUBLIC=1 sh`. With no terminal to ask, the console stays private.
- **The server knows only a private address**, as behind some providers' NAT: the installer asks for its public IP address. `OPENRDS_PUBLIC_IP=198.51.100.7` gives it without asking.

## 3. Open the console

Open **https://203.0.113.10**, with your server's address, in your browser.

The first time, the browser warns that the connection isn't private. The console made its own certificate, from your installation's own authority, which browsers don't know yet. Choose **Advanced** (**Show Details** in Safari), then continue to the site. The connection is encrypted all the same. For an address without the warning, such as `https://db.example.com`, give the console a domain later ([step 13](#13-optional-use-your-own-domain)).

**Can't reach it?** If your provider has a firewall in its control panel, allow TCP ports 443 and 80 there. If another program used port 443 on the server, the installer chose 8443 instead and printed `https://203.0.113.10:8443`.

### Keep the console private

Answered **n**, or prefer it private? The console then listens only on the server itself, so nobody on the internet can reach it. You open it through an **SSH tunnel**, which forwards a port on your computer to the server.

On **your computer**, open a **new** terminal window and run the command the installer printed, with the user and address you sign in with:

```sh
ssh -N -L 8080:127.0.0.1:8080 ubuntu@203.0.113.10
```

It shows nothing and keeps running. That's normal; leave the window open while you use OpenRDS. Then open **http://127.0.0.1:8080** in your browser.

**Tip:** save the tunnel in `~/.ssh/config` on your computer, then `ssh -N openrds` opens it:

```text
Host openrds
  HostName 203.0.113.10
  User ubuntu
  LocalForward 8080 127.0.0.1:8080
```

Change your mind later? On the server, `cd ~/openrds && OPENRDS_PUBLIC=1 sh install.sh` opens the console from the browser, and `OPENRDS_PUBLIC=0 sh install.sh` makes it private again. Databases, backups and accounts stay as they are.

## 4. Create your administrator account

The first time, OpenRDS asks for the **setup code** the installer printed, then a username and a strong password for the administrator account.

![Create your administrator account with the setup code](images/setup.png)

Until that account exists, the setup code is the only way in, so a stranger who finds the address first can't claim your console. It stops working once the account exists, so do this right after installing. Lost the code? Print it again on the server:

```sh
cd ~/openrds && sudo docker compose exec openrds openrds setup-code
```

A private console doesn't ask for a code: only people with SSH access to the server reach it.

## 5. Create your first database

On a new server, the dashboard asks which engine you want: **PostgreSQL**, **MySQL** or **Valkey** (a Redis-compatible cache).

![Pick an engine for your first database](images/first-database.png)

Pick one. The first of four steps asks for:

- **Engine version:** the stable version is selected. Pick the latest for the newest features.
- **Template:** **Production** (backups kept 7 days, deletion protection) or **Dev and test** (smaller, backups kept 1 day).
- **Identifier:** a name such as `orders-db`.

The next steps, **Size** and **Access and backups**, are already filled in, so **Next** is enough. You can change any of them later. The last step shows everything to check, with **Edit** beside each part. Click **Create database**. It's ready in about a minute; the first one takes longer while Docker downloads the engine.

![The last step of creating a database: a review of every choice, each part with Edit](images/create.png)

## 6. Connect your application

Open the database and choose **Connect**: it shows the connection string. Click **Copy**: it copies the full string, password included. Paste it into your app's settings, usually as `DATABASE_URL`.

![The connection string for your app](images/connect.png)

- **An app on the same server:** use the string as it is.
- **An app or tool on your computer:** open a tunnel to the database's port first, then use the same string. For example, for port 25432:

  ```sh
  ssh -N -L 25432:127.0.0.1:25432 ubuntu@203.0.113.10
  ```

- **An app on another server:** use a private network ([step 11](#11-optional-add-more-servers)) or open the database to that server's address ([step 10](#10-optional-allow-connections-from-the-internet)).
- **Code examples and options** has snippets for Node.js, Python, Go, Prisma, Django, Laravel, Java and command-line tools.
- **Database users:** to give each app its own login with only the access it needs, create users on the **Users** tab.

## 7. Protect your backups

**Automated backups** run on a schedule, from once a day to every hour, and are kept for the days you choose. The Production template turns them on. Under **Backups → Schedules**, check each database's schedule and use **Turn on** or **Change**.

![Automated backups: one row per database](images/backups.png)

Backups are stored on the server, so they're lost if the server is. Keep a copy elsewhere: open **Settings** at the bottom of the sidebar, then **Backup storage**.

1. At your storage provider (Amazon S3, Cloudflare R2, Backblaze B2, Wasabi or MinIO), create a **private bucket**, and an **access key** that can read, write, list and delete in it.
2. In OpenRDS, pick the provider. The endpoint and region are filled in for you; adjust them to your bucket.
3. Enter the bucket and the keys, then click **Test connection** and **Save and start copying**.
4. Under **Encryption**, click **Turn on encryption**. OpenRDS shows a **recovery key** once: download it or copy it into your password manager, then tick that you saved it. Copies are encrypted on the server before they're uploaded, and only that key opens them somewhere else.

![S3-compatible backup storage with encryption on](images/storage.png)

From then on, every backup is copied to the bucket. If you ever lose the server, see [Move to a new server](#move-to-a-new-server).

**Is each backup good?** Every week, in the database's maintenance window, OpenRDS restores its newest backup into a temporary database, checks it and deletes it. A tested backup shows **Verified**; one that doesn't restore shows on the dashboard and sends an alert. **Test restore** on the database's **Backups** tab runs one now.

**Want to restore to any second?** Turn on **Point-in-time recovery** on a PostgreSQL or MySQL database's **Settings** tab.

## 8. Get alerts

Under **Settings → Notifications**, add a channel: Slack, Discord, Telegram, a webhook or email. OpenRDS sends a test message first, then tells you when a database becomes unhealthy, crashes or runs out of memory, an operation such as a backup fails, disk space runs low, or a sign-in is locked after repeated failures.

## 9. Invite your team

Under **Settings → Users**, click **Invite user**, choose a role and send the link the console shows. The link works once, for 72 hours.

- **Admin:** everything, including accounts.
- **Operator:** manage databases, backups and access.
- **Viewer:** look only.

![Settings → Users: roles, invitations and status](images/users.png)

Teammates open the link in their browser. With a [private console](#keep-the-console-private), they open it through their own SSH tunnel instead, so give each of them their own SSH user on the server. To let only your team's addresses open the console at all, list them under **Settings → Security → Allowed addresses**.

To keep someone to some databases, open their name and change **Database access**: for example, an operator who reaches only databases tagged `env=staging`. Scripts get their own **API tokens** under **Settings → Account**, each with a role and an expiry, instead of sharing the API key.

Turn on two-factor sign-in for your own account under **Settings → Account**: a code from an authenticator app on your phone after the password. Save the recovery codes it shows somewhere other than your phone.

![Settings → Account: setting up two-factor sign-in with a QR code](images/two-factor.png)

Then, under **Settings → Security**, you can require it for administrators or for everyone, choose how long a sign-in lasts, and whether idle people are signed out. **Settings → Audit log** shows who signed in and what they changed, from which address.

## 10. (Optional) Allow connections from the internet

By default, databases can't be reached from outside the server. If an app runs elsewhere, for example on a hosting platform, you can open one database to specific addresses:

1. First turn on **Require TLS** on the database's **Settings** tab, so traffic is encrypted.
2. On the **Connect** tab, under **Connectivity & security**, click **Edit network**, turn on **Public access**, choose a port, and add the IP addresses allowed to connect. **Add my address** adds the one you're browsing from.
3. If your provider has its own firewall, for example a cloud firewall or security group, allow that port there too. You don't need a `ufw` rule.

![Network access with an allowlist](images/network.png)

Only the addresses you list can connect; everything else is refused, and **Recent connection attempts** shows who tried. Docker bypasses host firewalls like `ufw`, which is why OpenRDS enforces the list itself. Apps connect to the console's address, or to its domain once you [add one](#13-optional-use-your-own-domain), on the port you chose: the **Connect** tab shows the whole string.

## 11. (Optional) Add more servers

OpenRDS can run databases on other servers too, all managed from this console over SSH. On the **Servers** page, click **Add a server** and follow the three steps:

1. **Prepare.** On the new server, install Docker Engine 28 or newer (`curl -fsSL https://get.docker.com | sudo sh`), then run the command the dialog shows. It creates an `openrds` user that accepts the console's SSH key.
2. **Connect.** Enter a name and the SSH address, such as `openrds@10.0.0.5`.
3. **Verify.** Compare the fingerprint with the one `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` prints on the server, and tick **They match**.

![Servers, each with its databases and capacity](images/servers.png)

The new server only needs SSH open to the console's server. OpenRDS finds the servers' private and public addresses itself.

- **Choose where a database runs** when you create it.
- **Move a database** with **Move** next to its server. Writes pause for a few seconds, and everything else comes along: name, users, settings and backups.
- **Reach databases from your other servers** over a private network (your provider's VPC, WireGuard or Tailscale): turn on **Private access** under **Connect → Edit network**. Allow the database's port between the servers in your provider's firewall.
- **Keep a copy on another server** with a read replica, and promote it if a server is lost.

## 12. (Optional) Add more storage

Running out of room? You don't need a bigger plan. Most providers sell extra disks you attach to the server: an OVHcloud additional disk, a Hetzner Volume, a DigitalOcean Volume or an Amazon EBS volume.

1. **Attach it** to the server at your provider. Skip any option to format or mount it, and the format and mount steps in the provider's guide: OpenRDS does that.
2. In the console, open **Servers**, then **Disks** on the server's card, and choose **Check again**. The new disk shows under **Found on this server**.
3. Choose **Format and add**, and give it a name.

![A server's disks: the system disk, two added disks with their databases, and a new disk ready to add](images/disks.png)

Then pick that disk as the **Storage location** when you create a database, or move a database there under **Settings → Storage location → Move**. Need more later? Resize the disk at your provider: OpenRDS grows it while your databases keep running. [More about disks](guide.md#disks-and-storage).

## 13. (Optional) Use your own domain

With a domain, the console opens at an address such as `https://db.example.com`, with a certificate from Let's Encrypt that browsers trust, so the warning goes away. OpenRDS gets the certificate for free and renews it by itself.

1. At your domain provider, add an **A record** for the name you want, such as `db`, that points at your server's IP address. With Cloudflare, turn its proxy off for this record (**DNS only**).
2. Wait a few minutes. Then, in the console, open **Settings → Domain and HTTPS**, enter the domain and choose **Add domain**.

![Settings → Domain and HTTPS: the console's address, its domain with a certificate from Let's Encrypt, and the built-in certificate](images/domain.png)

The certificate usually arrives within a minute, and the page shows until when it's valid. From then on, alerts link to the domain, and connection strings for the internet use it. Database certificates name it from each database's next restart, for apps that check the server's name. The IP address keeps working, with the built-in certificate.

If Let's Encrypt can't check the domain, the page says why and tries again later. Usually the A record doesn't point at the server yet, or a firewall blocks port 80. Fix it and choose **Try now**. [More about domains](guide.md#domain-and-https).

## Update OpenRDS

When a new version is out, a dot appears beside **Settings** in the sidebar, and the dashboard suggests it. Open **Settings → Updates** to see what changed, then choose **Update now**. OpenRDS downloads the new version, builds it and restarts the console: a few minutes in all, and the page reconnects by itself. Your databases keep running the whole time, and if the new version doesn't start, OpenRDS goes back to the old one by itself. [More about updates](guide.md#updates).

You can also update on the server: run the install command again.

```sh
curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh | sh
```

It downloads the newest release into `~/openrds`, rebuilds the console and keeps your databases, backups, accounts and the console's address, without asking again. To update a copy you cloned yourself, run `git pull` and then `sh install.sh` in it. Installed OpenRDS before updates came to the console? Run the install command once more, and **Settings → Updates** works from then on.

OpenRDS installs releases, such as `v0.2.0`. To take every change merged into `main` instead, as soon as it's there, choose **Every change** under **Settings → Updates**, or install with `OPENRDS_CHANNEL=main`: `curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh | OPENRDS_CHANNEL=main sh`. [More about channels](guide.md#updates). Installed OpenRDS before releases? Your next update moves it to the first release after your version, and it follows releases from then on.

Installed OpenRDS before the console could open from the browser? Run the install command with `OPENRDS_PUBLIC=1` once to open it: `curl -fsSL https://raw.githubusercontent.com/kerjakuyco/openrds/main/install.sh | OPENRDS_PUBLIC=1 sh`.

## Move to a new server

- **Databases, with seconds of downtime:** on the new server, install Docker, add it under **Servers**, and **Move** each database to it. The console stays where it is.
- **After losing a server:** install OpenRDS on a new one, connect the same bucket under **Settings → Backup storage**, open **Backups in storage**, **Import** a backup and restore it. With encryption on, paste the recovery key when it asks. With point-in-time recovery, restore it to a time: the logs come from the bucket too.

## Uninstall

Delete your databases in the console first: each one runs on its own, so removing the console leaves them running. Then, in `~/openrds` (with `sudo` if your user isn't in the `docker` group):

```sh
docker compose down -v
```

**This deletes the console's data for good**, including the backups stored on the server, the audit log and the keys for other servers. Copies in your bucket stay. Export the audit log first if you need to keep it.

## Security checklist

- Sign in with an SSH key, then turn off password sign-in. SSH uses the first value it reads, and cloud images often turn passwords on in a file under `/etc/ssh/sshd_config.d/`, so put yours first: `echo 'PasswordAuthentication no' | sudo tee /etc/ssh/sshd_config.d/00-no-passwords.conf`, then `sudo systemctl restart ssh`. `sudo sshd -T | grep -i ^passwordauthentication` should say `no`. Keep your session open until a new one signs in with your key.
- Allow only SSH in `ufw`. In your provider's firewall, allow SSH, plus 443 and 80 while the console opens from the browser.
- Create the administrator account right after installing. Until then, the setup code guards the console.
- Give the console a [domain](#13-optional-use-your-own-domain), so browsers trust its certificate and nobody gets used to clicking through a warning.
- If your team works from known addresses, let only those open the console, under **Settings → Security → Allowed addresses**. Or keep the console [private](#keep-the-console-private), behind SSH.
- Keep Ubuntu's automatic security updates on (`unattended-upgrades`, on by default), and restart when `apt` asks.
- Install new versions of OpenRDS from **Settings → Updates** when a dot shows beside **Settings**.
- Give each person their own OpenRDS account, with the smallest role that works, and limit their **Database access** to the databases they work on. With a private console, give each their own SSH user too.
- Give each script its own API token with the smallest role and the shortest life that works, rather than the shared API key. If the API key leaks, **Rotate key** under **Settings → Security**.
- Turn on two-factor sign-in for your account, and require it for administrators under **Settings → Security**.
- Under **Settings → Security**, sign people out when idle, and keep the audit log as long as your policy asks.
- Look through the **Audit log** now and then. **Check integrity** confirms no entry was changed or removed.
- Require TLS before opening a database to the internet, and allow only the addresses that need it.
- Connect backup storage, turn on its encryption, and keep the recovery key away from the server. Keep restore drills on, and check the dashboard for backups that didn't restore.
- Anyone in the server's `docker` group can control every database: treat it like root.

## Troubleshooting

**The browser can't open the console.** Use the address the installer printed, with `https://`. If your provider has a firewall in its control panel, allow TCP ports 443 and 80 there. Check that OpenRDS runs with `cd ~/openrds && sudo docker compose ps`. With a private console, make sure the tunnel from [step 3](#keep-the-console-private) is still running, and that you used the same port in the tunnel and the address.

**The browser says the connection isn't private.** At the server's IP address, that's expected: the console made its own certificate. Choose **Advanced**, then continue to the site, or [add a domain](#13-optional-use-your-own-domain). If it says so at your domain, the domain's certificate hasn't arrived yet: **Settings → Domain and HTTPS** says why.

**Let's Encrypt didn't give a certificate.** **Settings → Domain and HTTPS** shows its reason. Check that the domain's A record points at the server's IP address (with Cloudflare, turn its proxy off for the record), and that your provider's firewall allows port 80, which Let's Encrypt checks. Then choose **Try now**. If another program on the server uses port 80, such as a web server, stop it and run the installer again.

**The setup page asks for a code I don't have.** The installer printed it. Print it again on the server:

```sh
cd ~/openrds && sudo docker compose exec openrds openrds setup-code
```

**Port 8080 is already used on my computer.** With a private console, tunnel through another local port and open that instead:

```sh
ssh -N -L 9090:127.0.0.1:8080 ubuntu@203.0.113.10
```

Then open http://127.0.0.1:9090.

**"permission denied" when I run `docker` myself.** Your user isn't in the `docker` group, which is fine: OpenRDS doesn't need it. Use `sudo docker …`, or add yourself with `sudo usermod -aG docker $USER` and sign in again.

**I'm signed out too often.** An admin can change **Sign out after** and **Sign out when idle** under **Settings → Security**. Sensitive actions, such as revealing a password, ask for your password again after 15 minutes either way.

**I forgot the administrator password.** On the server, run this and open the link it prints (through your tunnel, with a private console):

```sh
cd ~/openrds && sudo docker compose exec openrds openrds reset-password YOUR_USERNAME
```

**I lost the phone with my authenticator app.** On the sign-in page, choose **Use a recovery code** and enter one of the codes you saved. Without them, another administrator can reset two-factor sign-in under **Settings → Users**. If you are the only administrator, run this on the server, then sign in with your password and set it up again:

```sh
cd ~/openrds && sudo docker compose exec openrds openrds reset-two-factor YOUR_USERNAME
```

**OpenRDS says my two-factor code isn't right.** Codes change every 30 seconds: enter the newest one. If it still fails, turn on automatic date and time on your phone: a phone clock more than 30 seconds off can give codes OpenRDS doesn't accept.

**I want the console on another port, or more frequent monitoring.** On the server, copy `.env.example` to `.env` in `~/openrds`, set `OPENRDS_PORT` or `OPENRDS_METRICS_INTERVAL`, and run `sh install.sh` there.

**A database won't start, or keeps restarting.** Check its **Logs** tab and **Events**. "Out of memory" means it needs a higher memory limit: change it under **Settings → Instance size**. A port in use by another program needs another port.

**Disk space is running low.** Backups stop before they fill the disk, so your databases keep running. Delete old snapshots or shorten retention. For more room, [add a disk](#12-optional-add-more-storage) and move databases to it, or resize a volume you added: OpenRDS grows it while databases run. Connect backup storage to keep copies elsewhere.

**A disk says "Not attached" or "Not mounted".** Its databases don't start until it's back. If the volume was detached, attach it again at your provider, under any device name. OpenRDS mounts it within 5 minutes, or at once with **Mount now** on the Disks page, and starts its databases.

**The disk limit says "not enforceable here".** Disk limits need rootful Docker on Linux. Leave the field empty for a regular volume.

**An update didn't finish.** **Settings → Updates** says why; **Details** shows what git and Docker printed. If the new version didn't start, OpenRDS is already back on the old one. "Changed by hand" means files in `~/openrds` were edited: see them with `git -C ~/openrds status`, undo them with `git -C ~/openrds checkout -- .`, and try again. Without access to GitHub from the server, the check fails; update later, or from a copy you bring over yourself.

**Something else went wrong.** Check the console's **Events** page, the database's **Logs** tab, or the console's own log:

```sh
cd ~/openrds && sudo docker compose logs --tail 100 openrds
```

If you're stuck, [open an issue](https://github.com/kerjakuyco/openrds/issues) with your OpenRDS version (under **Settings → Updates**, or `docker compose -f ~/openrds/compose.yaml exec openrds openrds version`), your Ubuntu and Docker versions (`lsb_release -d; docker version --format '{{.Server.Version}}'`), and what you saw.

For every feature in detail, read the [user guide](guide.md).
