"""Exercise the installed control plane and both real database engines."""

import base64
import datetime
import hashlib
import hmac
import http.cookiejar
import json
import os
import secrets
import socket
import ssl
import struct
import subprocess
import time
import urllib.error
import urllib.request


def cli(*args, env=None):
    return subprocess.check_output(args, env=env, text=True).strip()


address = cli("docker", "compose", "port", "openrds", "8080")
token = cli("docker", "compose", "exec", "-T", "openrds", "openrds", "api-key")


def api(path, method="GET", body=None):
    req = urllib.request.Request(
        f"http://{address}/api/{path}", method=method,
        data=None if body is None else json.dumps(body).encode(),
        headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=1800) as response:
            payload = response.read()
            if path.endswith("/download"):
                return payload
            return json.loads(payload) if payload else None
    except urllib.error.HTTPError as err:
        raise RuntimeError(f"{method} {path}: {err.read().decode()}") from err


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def sql(engine, name, query):
    c = api(f"instances/{name}/connection")
    # Use a sibling container on the database's network: this works with
    # native Linux Docker and Desktop, without installing host clients.
    if engine == "postgres":
        variable = "PGPASSWORD"
        cmd = ["postgres:17-alpine", "psql", "-XAt", "-v", "ON_ERROR_STOP=1",
               "-h", c["networkHost"], "-U", c["user"], "-d", c["database"], "-c", query]
    elif engine == "mysql":
        variable = "MYSQL_PWD"
        cmd = ["mysql:8.4", "mysql", "--batch", "--skip-column-names",
               "-h", c["networkHost"], "-u", c["user"], "-D", c["database"], "-e", query]
    else:
        variable = "REDISCLI_AUTH"
        cmd = ["valkey/valkey:9.1-alpine", "valkey-cli", "-h", c["networkHost"], "--no-auth-warning", *query]
    return cli("docker", "run", "--rm", "--network", c["network"], "--env", variable, *cmd,
               env={**os.environ, variable: c["password"]})


PARAMETERS = {"postgres": ("max_connections", "150"), "mysql": ("max_connections", "300"), "valkey": ("maxmemory-policy", "allkeys-lru")}


def setting(engine, name, key):
    if engine == "postgres":
        return sql(engine, name, f"SHOW {key}")
    if engine == "mysql":
        return sql(engine, name, f"SELECT @@{key}")
    return sql(engine, name, ["CONFIG", "GET", key]).splitlines()[-1]


def distant_window():
    """A backup window 12 hours away, so the scheduler never competes with the test."""
    start = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(hours=12)
    return f"{start:%H:%M}-{start + datetime.timedelta(minutes=30):%H:%M}"


def refused(path, method, status):
    try:
        api(path, method)
    except RuntimeError as err:
        assert isinstance(err.__cause__, urllib.error.HTTPError) and err.__cause__.code == status, err
    else:
        raise AssertionError(f"{method} {path} was not refused")


def container_of(network):
    return cli("docker", "ps", "--filter", f"network={network}",
               "--filter", "label=io.openrds.database=true", "--format", "{{.ID}}")


def write_value(engine, name):
    if engine == "valkey":
        assert sql(engine, name, ["SET", "smoke", "42"]) == "OK"
    else:
        sql(engine, name, "CREATE TABLE smoke (id INTEGER PRIMARY KEY); INSERT INTO smoke VALUES (42)")


def read_value(engine, name):
    if engine == "valkey":
        return sql(engine, name, ["GET", "smoke"])
    return sql(engine, name, "SELECT id FROM smoke")


def exercise(engine, quotas):
    name = "smoke-" + secrets.token_hex(5)
    target = name + "-restore"
    backup = None
    try:
        port = free_port()
        memory = {"postgres": 256, "mysql": 1024, "valkey": 128}[engine]
        if not quotas:
            try:
                api("instances", "POST", {"name": name, "engine": engine, "port": port, "diskGiB": 1})
            except RuntimeError as err:
                assert isinstance(err.__cause__, urllib.error.HTTPError) and err.__cause__.code == 422
            else:
                raise AssertionError("unsupported quota accepted")
        key, value = PARAMETERS[engine]
        api("instances", "POST", {"name": name, "engine": engine, "port": port, "cpus": 1, "memoryMiB": memory,
                                  "diskGiB": int(quotas), "backupRetentionDays": 1, "backupWindow": distant_window(), "deletionProtection": True,
                                  "parameters": {key: value}, "tags": {"suite": "smoke"}})
        network = api(f"instances/{name}/connection")["network"]
        container = container_of(network)
        limits = cli("docker", "inspect", "--format", "{{.HostConfig.NanoCpus}} {{.HostConfig.Memory}}", container)
        assert limits == f"1000000000 {memory * 1024 * 1024}"
        internal_port = {"postgres": "5432/tcp", "mysql": "3306/tcp", "valkey": "6379/tcp"}[engine]
        assert cli("docker", "port", container, internal_port) == f"127.0.0.1:{port}"
        with socket.create_connection(("127.0.0.1", port), timeout=5):
            pass
        write_value(engine, name)
        assert setting(engine, name, key) == value
        assert api(f"instances/{name}/metrics")["CPUPerc"]
        assert api(f"instances/{name}/logs")["text"]
        assert api(f"instances/{name}/storage")["usedBytes"] > 0
        # A deferred change waits for a reboot; the reboot applies it and keeps the data.
        change = api(f"instances/{name}/modify", "POST", {"memoryMiB": memory * 2})
        assert change == {"restarted": False, "pendingRestart": True}, change
        assert cli("docker", "inspect", "--format", "{{.HostConfig.Memory}}", container) == str(memory * 1024 * 1024)
        api(f"instances/{name}/reboot", "POST")
        db = next(d for d in api("instances") if d["name"] == name)
        assert db["status"] == "running" and "applied" not in db and db["nextBackupAt"], db
        container = container_of(network)
        assert cli("docker", "inspect", "--format", "{{.HostConfig.Memory}}", container) == str(memory * 2 * 1024 * 1024)
        assert read_value(engine, name) == "42" and setting(engine, name, key) == value
        for _ in range(30):
            history = api(f"instances/{name}/history?range=1h")
            if history["points"]:
                break
            time.sleep(3)
        assert history["available"] and history["points"][-1]["memory"] > 0, history
        backup = api(f"instances/{name}/backups", "POST")
        assert backup.get("diskGiB", 0) == int(quotas)
        assert backup["bytes"] == len(api(f"backups/{backup['id']}/download")) > 0
        # A restore drill opens the backup in a database of its own, asks it
        # what it holds, and removes it again.
        drill = api(f"instances/{name}/drill", "POST")
        assert drill["ok"] and drill["backupId"] == backup["id"] and drill["detail"].startswith("Opened with "), drill
        assert drill.get("keys" if engine == "valkey" else "tables") == 1, drill
        assert not cli("docker", "ps", "-aq", "--filter", "label=io.openrds.drill=true"), "the drill database is gone"
        assert next(b for b in api("backups") if b["id"] == backup["id"])["drill"]["ok"]
        db = next(d for d in api("instances") if d["name"] == name)
        assert db["restoreDrills"] and db["lastDrill"]["ok"] and db["lastDrill"]["backupId"] == backup["id"], db
        api(f"instances/{name}/stop", "POST")
        assert next(d for d in api("instances") if d["name"] == name)["status"] == "stopped"
        if quotas:
            mounts = json.loads(cli("docker", "inspect", "--format", "{{json .Mounts}}", container))
            volume = next(m["Name"] for m in mounts if m["Type"] == "volume")
            opts = json.loads(cli("docker", "volume", "inspect", volume))[0]
            assert opts["Driver"] == "local" and opts["Options"]["type"] == "ext4"
            assert opts["Options"]["device"].startswith("/dev/openrds/openrds-db-")
            # The capped filesystem must reject an allocation that still fits on
            # an ordinary volume, so host exhaustion cannot pass this check.
            cli("docker", "run", "--rm", "--network", "none", "--mount",
                f"type=volume,src={volume},dst=/data,volume-nocopy", "--mount",
                "type=volume,dst=/reference,volume-nocopy", "--entrypoint", "sh",
                "docker:29-cli", "-ec", '''
free=$(( $(stat -f -c %a /reference) * $(stat -f -c %S /reference) ))
[ "$free" -gt 1073745920 ] || { echo "Need >1 GiB free outside the capped volume" >&2; exit 1; }
f=$(mktemp /data/.openrds-quota-test.XXXXXX)
trap 'rm -f "$f"' EXIT
fallocate -l 4096 "$f"
if message=$(LC_ALL=C fallocate -l 1073745920 "$f" 2>&1); then
    echo "Allocation above 1 GiB unexpectedly succeeded" >&2; exit 1
fi
case "$message" in *"Disk quota exceeded"*|*"No space left on device"*) ;; *) echo "$message" >&2; exit 1 ;; esac
''')
            def filesystem_kb():
                out = cli("docker", "run", "--rm", "--network", "none", "--mount",
                          f"type=volume,src={volume},dst=/data,volume-nocopy", "--entrypoint", "df",
                          "docker:29-cli", "-Pk", "/data")
                return int(out.splitlines()[-1].split()[1])
            before = filesystem_kb()
            api(f"instances/{name}/disk", "POST", {"diskGiB": 2})
            assert next(d for d in api("instances") if d["name"] == name)["diskGiB"] == 2
            assert filesystem_kb() > before + 500_000
            api(f"instances/{name}/disk", "POST", {"diskGiB": 1})
            assert next(d for d in api("instances") if d["name"] == name)["diskGiB"] == 1
            assert filesystem_kb() < before + 200_000
        api(f"instances/{name}/start", "POST")
        assert read_value(engine, name) == "42"
        refused(f"instances/{name}", "DELETE", 409)  # deletion protection
        api(f"instances/{name}/modify", "POST", {"deletionProtection": False})
        api(f"instances/{name}?finalSnapshot=true", "DELETE")
        final = next(b for b in api("backups") if b["name"] == name and b.get("final"))
        assert final["kind"] == "manual" and final["parameters"] == {key: value}
        api(f"backups/{final['id']}/restore", "POST", {"name": target, "port": port})
        assert next(d for d in api("instances") if d["name"] == target)["diskGiB"] == int(quotas)
        assert read_value(engine, target) == "42"
        assert setting(engine, target, key) == value  # parameters travel with the snapshot
        mode = "1 GiB limit enforced and resized" if quotas else "unsupported caps refused; uncapped volume"
        print(f"{engine}: provision, parameters, deferred modify, reboot, history, backup, restore drill, protection, "
              f"final snapshot and restore passed ({mode})", flush=True)
    finally:
        # Clean up only resources created by this run.
        for db in api("instances"):
            if db["name"] in (target, name):
                if db["deletionProtection"]:
                    api(f"instances/{db['name']}/modify", "POST", {"deletionProtection": False})
                api(f"instances/{db['name']}", "DELETE")
        for b in api("backups"):
            if b["name"] == name:
                api(f"backups/{b['id']}", "DELETE")


def server_version(engine, name):
    """The major version the running server reports, in the catalog's form."""
    if engine == "postgres":
        return str(int(sql(engine, name, "SHOW server_version_num")) // 10000)
    if engine == "mysql":
        return ".".join(sql(engine, name, "SELECT VERSION()").split(".")[:2])
    info = dict(line.strip().split(":", 1) for line in sql(engine, name, ["INFO", "server"]).splitlines() if ":" in line)
    return ".".join(info.get("valkey_version", info.get("redis_version", "")).split(".")[:2])


def exercise_versions(quotas):
    """The oldest listed version upgrades to the latest by restore, and never back."""
    catalog = {e["key"]: e for e in api("engines")}
    for engine in ("postgres", "mysql", "valkey"):
        versions = [v["version"] for v in catalog[engine]["versions"]]
        latest, oldest = versions[0], versions[-1]
        assert catalog[engine]["defaultVersion"] in versions, catalog[engine]
        name = "ver-" + secrets.token_hex(4)
        target, older = name + "-up", name + "-down"
        try:
            port = free_port()
            try:
                api("instances", "POST", {"name": name, "engine": engine, "version": "1.0", "port": port})
            except RuntimeError as err:
                assert isinstance(err.__cause__, urllib.error.HTTPError) and err.__cause__.code == 400, err
            else:
                raise AssertionError("unlisted version accepted")
            assert all(d["name"] != name for d in api("instances"))
            api("instances", "POST", {"name": name, "engine": engine, "version": oldest, "port": port})
            db = next(d for d in api("instances") if d["name"] == name)
            assert db["version"] == oldest and db["engineLabel"].endswith(" " + oldest), db
            assert server_version(engine, name) == oldest
            write_value(engine, name)
            snap = api(f"instances/{name}/backups", "POST")
            assert snap["version"] == oldest, snap
            # A capped volume, when supported, also covers PostgreSQL 18+'s data path.
            api(f"backups/{snap['id']}/restore", "POST", {"name": target, "port": free_port(), "version": latest, "diskGiB": int(quotas)})
            assert next(d for d in api("instances") if d["name"] == target)["version"] == latest
            assert server_version(engine, target) == latest and read_value(engine, target) == "42"
            newer = api(f"instances/{target}/backups", "POST")
            assert newer["version"] == latest, newer
            if latest != oldest:
                try:
                    api(f"backups/{newer['id']}/restore", "POST", {"name": older, "port": free_port(), "version": oldest})
                except RuntimeError as err:
                    assert isinstance(err.__cause__, urllib.error.HTTPError) and err.__cause__.code == 400, err
                else:
                    raise AssertionError("restore into an older version accepted")
            # In place: the same database moves to the latest version and keeps its port, credentials and data.
            before = api(f"instances/{name}/connection")
            api(f"instances/{name}/upgrade", "POST", {"version": latest})
            after = api(f"instances/{name}/connection")
            assert (after["port"], after["password"], after["network"]) == (before["port"], before["password"], before["network"]), after
            assert server_version(engine, name) == latest and read_value(engine, name) == "42"
            assert any(b["name"] == name and b["version"] == oldest and "Before the upgrade" in b.get("note", "") for b in api("backups"))
            try:
                api(f"instances/{name}/upgrade", "POST", {"version": oldest})
            except RuntimeError as err:
                assert isinstance(err.__cause__, urllib.error.HTTPError) and err.__cause__.code == 400, err
            else:
                raise AssertionError("an upgrade to an older version was accepted")
            print(f"{engine}: {oldest} snapshot restored into {latest}, upgraded in place keeping the endpoint; unlisted and older versions refused", flush=True)
        finally:
            for db in api("instances"):
                if db["name"] in (name, target, older):
                    api(f"instances/{db['name']}", "DELETE")
            for b in api("backups"):
                if b["name"] in (name, target):
                    api(f"backups/{b['id']}", "DELETE")


_ca = None


def ca_pem():
    global _ca
    if _ca is None:
        req = urllib.request.Request(f"http://{address}/api/tls/ca.pem", headers={"Authorization": f"Bearer {token}"})
        with urllib.request.urlopen(req, timeout=60) as response:
            _ca = response.read().decode()
    return _ca


def client(engine, c, query, tls=None):
    """Run a real client next to the database. tls: None (engine default), "off" or "verify"."""
    host = c["networkHost"]
    if engine == "postgres":
        image, variable = "postgres:17-alpine", "PGPASSWORD"
        mode = {None: "sslmode=prefer", "off": "sslmode=disable", "verify": "sslmode=verify-full sslrootcert=/tmp/ca.pem"}[tls]
        run = f'psql -XAt -v ON_ERROR_STOP=1 "host={host} port={c.get("networkPort", 5432)} user={c["user"]} dbname={c["database"]} {mode}" -c "$Q"'
    elif engine == "mysql":
        image, variable = "mysql:8.4", "MYSQL_PWD"
        mode = {None: "", "off": "--ssl-mode=DISABLED", "verify": "--ssl-mode=VERIFY_IDENTITY --ssl-ca=/tmp/ca.pem"}[tls]
        run = f'mysql --batch --skip-column-names {mode} -h {host} -u {c["user"]} -D {c["database"]} -e "$Q"'
    else:
        image, variable = "valkey/valkey:9.1-alpine", "REDISCLI_AUTH"
        mode = "--tls --cacert /tmp/ca.pem" if tls == "verify" else ""
        run = f'valkey-cli -h {host} --user {c["user"]} --no-auth-warning {mode} $Q'
        query = " ".join(query)
    script = 'printf "%s" "$CA" > /tmp/ca.pem; ' + run
    env = {**os.environ, variable: c["password"], "CA": ca_pem(), "Q": query}
    done = subprocess.run(["docker", "run", "--rm", "--network", c["network"], "--env", variable, "--env", "CA", "--env", "Q",
                           "--entrypoint", "sh", image, "-c", script], env=env, capture_output=True, text=True)
    out = (done.stdout + done.stderr).strip()
    ok = done.returncode == 0 and not any(code in out for code in ("NOPERM", "NOAUTH", "WRONGPASS", "READONLY", "ERR "))
    return ok, out


def must(engine, c, query, tls=None):
    ok, out = client(engine, c, query, tls)
    assert ok, f"{engine} {c['user']}: {query!r} failed: {out}"
    return out.splitlines()[-1] if out else ""


def refuses(engine, c, query, tls=None):
    ok, out = client(engine, c, query, tls)
    assert not ok, f"{engine} {c['user']}: {query!r} should have been refused: {out}"


def reachable(engine, port):
    """Whether the public port answers like the database, through the gateway."""
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=5) as s:
            if engine == "postgres":
                s.sendall(b"\x00\x00\x00\x08\x04\xd2\x16\x2f")  # SSLRequest
                return s.recv(1) == b"S"
            if engine == "valkey":  # TLS only by now
                ctx = ssl.create_default_context()
                ctx.check_hostname, ctx.verify_mode = False, ssl.CERT_NONE
                with ctx.wrap_socket(s) as t:
                    t.sendall(b"PING\r\n")
                    return t.recv(64).startswith(b"-NOAUTH")
            return len(s.recv(64)) > 0  # the MySQL greeting
    except (OSError, ssl.SSLError):
        return False


def pgbench(c, args):
    """Run pgbench next to the database, as c's user."""
    done = subprocess.run(["docker", "run", "--rm", "--network", c["network"], "--env", "PGPASSWORD", "--entrypoint", "pgbench",
                           "postgres:17-alpine", "-h", c["networkHost"], "-p", str(c.get("networkPort", 5432)), "-U", c["user"], *args, c["database"]],
                          env={**os.environ, "PGPASSWORD": c["password"]}, capture_output=True, text=True)
    return done.returncode, done.stdout + done.stderr


def exercise_pooler():
    """PgBouncer in front of PostgreSQL: more clients than max_connections, users, passwords and TLS."""
    name = f"smoke-pool-{secrets.token_hex(3)}"
    api("instances", "POST", {"name": name, "engine": "postgres", "port": free_port(), "parameters": {"max_connections": "20"}})
    try:
        result = api(f"instances/{name}/modify", "POST", {"pooler": {"enabled": True, "port": free_port()}})
        assert result == {"restarted": False, "pendingRestart": False}, result
        d = next(i for i in api("instances") if i["name"] == name)
        assert d["pooler"]["mode"] == "transaction" and d["poolerStatus"] == "running", d

        def pooled(c):
            return {**c, "networkHost": f"openrds-{name}-pooler", "networkPort": 6432}
        owner = api(f"instances/{name}/connection")
        assert must("postgres", pooled(owner), "SELECT 1") == "1"
        code, out = pgbench(owner, ["-i", "-q"])
        assert code == 0, out
        code, out = pgbench(owner, ["-c", "50", "-j", "4", "-T", "5", "-S"])
        assert code != 0 and "too many clients" in out, "50 direct clients should exceed max_connections 20"
        code, out = pgbench(pooled(owner), ["-c", "50", "-j", "4", "-T", "5", "-S", "-M", "prepared"])
        assert code == 0 and "number of failed transactions: 0" in out, out

        api(f"instances/{name}/users", "POST", {"name": "app", "access": "read-write"})
        assert must("postgres", pooled(api(f"instances/{name}/connection?user=app")), "SELECT current_user") == "app"
        api(f"instances/{name}/password", "POST", {"password": ""})
        fresh = api(f"instances/{name}/connection")
        must("postgres", pooled(fresh), "SELECT 1")
        refuses("postgres", pooled(owner), "SELECT 1")
        # Two changes within a second still reach the pooler.
        api(f"instances/{name}/password", "POST", {"password": ""})
        api(f"instances/{name}/password", "POST", {"password": ""})
        fresh = api(f"instances/{name}/connection")
        must("postgres", pooled(fresh), "SELECT 1")

        assert api(f"instances/{name}/modify", "POST", {"requireTLS": True, "applyImmediately": True})["restarted"]
        must("postgres", pooled(fresh), "SELECT 1", tls="verify")
        refuses("postgres", pooled(fresh), "SELECT 1", tls="off")

        assert api(f"instances/{name}/modify", "POST", {"pooler": {"enabled": False}}) == {"restarted": False, "pendingRestart": False}
        assert "pooler" not in next(i for i in api("instances") if i["name"] == name)
        refuses("postgres", pooled(fresh), "SELECT 1")
        print("postgres: connection pooling with more clients than max_connections, users, passwords and TLS passed", flush=True)
    finally:
        api(f"instances/{name}", "DELETE")


def exercise_replicas(engine):
    """A read replica: copied, follows its source, refuses writes, keeps its source, then is promoted."""
    source = f"smoke-src-{secrets.token_hex(3)}"
    replica = f"{source}-replica"
    api("instances", "POST", {"name": source, "engine": engine, "port": free_port(), "memoryMiB": {"postgres": 256, "mysql": 1024, "valkey": 128}[engine]})
    try:
        write_value(engine, source)
        api(f"instances/{source}/replicas", "POST", {"name": replica, "port": free_port()})
        try:
            state = api(f"instances/{replica}/replication")
            assert state["state"] == "replicating", state
            assert read_value(engine, replica) == "42"
            src, rep = api(f"instances/{source}/connection"), api(f"instances/{replica}/connection")
            assert rep["password"] == src["password"] and rep["networkHost"] == f"openrds-{replica}"
            valkey = engine == "valkey"
            refuses(engine, rep, ["SET", "x", "1"] if valkey else "INSERT INTO smoke VALUES (7)")
            must(engine, src, ["SET", "later", "7"] if valkey else "INSERT INTO smoke VALUES (7)")
            wait_for(f"{engine} replica to receive a new write",
                     lambda: must(engine, rep, ["GET", "later"] if valkey else "SELECT COUNT(*) FROM smoke") == ("7" if valkey else "2"), 60)
            refused(f"instances/{source}", "DELETE", 409)
            api(f"instances/{replica}/promote", "POST")
            must(engine, rep, ["SET", "x", "1"] if valkey else "INSERT INTO smoke VALUES (8)")
            assert "replicaOf" not in next(i for i in api("instances") if i["name"] == replica)
        finally:
            api(f"instances/{replica}", "DELETE")
    finally:
        api(f"instances/{source}", "DELETE")
    print(f"{engine}: read replica copied, followed its source, refused writes and was promoted", flush=True)


def exercise_security(engine):
    name = "sec-" + secrets.token_hex(5)
    try:
        api("instances", "POST", {"name": name, "engine": engine, "port": free_port(), "memoryMiB": {"postgres": 256, "mysql": 1024, "valkey": 128}[engine]})
        db = next(d for d in api("instances") if d["name"] == name)
        assert db["tlsReady"] and db["users"] == [] and not db["publicAccess"]
        owner = api(f"instances/{name}/connection")
        read = ["GET", "smoke"] if engine == "valkey" else "SELECT id FROM smoke WHERE id = 42"
        write = ["SET", "written", "1"] if engine == "valkey" else "INSERT INTO smoke VALUES (7)"
        write_again = ["SET", "written", "2"] if engine == "valkey" else "INSERT INTO smoke VALUES (8)"
        write_value(engine, name)

        # Extra users: read-only can read but not write; read-write can write.
        api(f"instances/{name}/users", "POST", {"name": "reader", "access": "read-only"})
        api(f"instances/{name}/users", "POST", {"name": "writer", "access": "read-write"})
        reader = api(f"instances/{name}/connection?user=reader")
        writer = api(f"instances/{name}/connection?user=writer")
        assert must(engine, reader, read) == "42"
        refuses(engine, reader, write)
        must(engine, writer, write)
        assert [u["name"] for u in next(d for d in api("instances") if d["name"] == name)["users"]] == ["reader", "writer"]

        # Changing the owner password retires the old one at once.
        new = api(f"instances/{name}/password", "POST", {})["password"]
        assert new != owner["password"]
        refuses(engine, owner, read)
        owner = api(f"instances/{name}/connection")
        assert owner["password"] == new and must(engine, owner, read) == "42"

        # Requiring TLS: plain text is refused, verified TLS works, and users
        # (for Valkey, kept in its users file) survive the restart.
        api(f"instances/{name}/modify", "POST", {"requireTLS": True, "applyImmediately": True})
        owner, writer, reader = (api(f"instances/{name}/connection{q}") for q in ("", "?user=writer", "?user=reader"))
        if engine != "valkey":
            refuses(engine, owner, read, tls="off")
        else:
            refuses(engine, owner, read)  # plain text on a TLS-only port
        assert must(engine, owner, read, tls="verify") == "42"
        must(engine, writer, write_again, tls="verify")
        refuses(engine, reader, write, tls="verify")
        backup = api(f"instances/{name}/backups", "POST")
        assert backup["bytes"] > 0
        api(f"backups/{backup['id']}", "DELETE")

        # Deleting a user revokes it.
        api(f"instances/{name}/users/reader", "DELETE")
        refuses(engine, reader, read, tls="verify")

        # Public access: the gateway forwards only allowed sources.
        public = free_port()
        api(f"instances/{name}/modify", "POST", {"publicAccess": True, "publicPort": public,
                                                 "firewall": [{"cidr": "203.0.113.0/24", "description": "documentation range"}]})
        assert not reachable(engine, public)
        api(f"instances/{name}/modify", "POST", {"firewall": [{"cidr": "0.0.0.0/0"}]})
        deadline = time.time() + 20
        while not reachable(engine, public):
            assert time.time() < deadline, "the allowed source never got through"
            time.sleep(1)
        attempts = api(f"instances/{name}/connections")
        assert attempts and attempts[0]["allowed"], attempts
        api(f"instances/{name}/modify", "POST", {"publicAccess": False})
        assert not reachable(engine, public)
        events = [e["action"] for e in api("activity") if e["name"] == name]
        assert {"Create database user", "Change owner password", "Reveal credentials", "Change network access"} <= set(events), events
        print(f"{engine}: users, password change, required TLS, revocation and firewall passed", flush=True)
    finally:
        for db in api("instances"):
            if db["name"] == name:
                api(f"instances/{name}", "DELETE")


def wait_for(what, ok, seconds=90):
    deadline = time.time() + seconds
    while True:
        result = ok()
        if result:
            return result
        assert time.time() < deadline, f"timed out waiting for {what}"
        time.sleep(2)


def exercise_alarms(quotas):
    """Metric alarms on a real database: the recommended set is on, a long
    statement and memory use fire alarms of their own, which then resolve."""
    rules = api("alarms")["rules"]
    assert [r["id"] for r in rules[:6]] == ["cpu", "memory", "connections", "replica-lag", "disk", "long-query"], rules
    name = "alarm-" + secrets.token_hex(4)
    spec = {"name": name, "engine": "postgres", "port": free_port(), "memoryMiB": 256}
    if quotas:
        spec["diskGiB"] = 1
    api("instances", "POST", spec)
    added = []
    try:
        for rule in ({"metric": "memory", "threshold": 1, "minutes": 1, "severity": "critical", "databases": [name]},
                     {"metric": "longQuery", "threshold": 5, "minutes": 1, "databases": [name]}):
            added.append(api("alarms", "POST", rule)["id"])
        c = api(f"instances/{name}/connection")
        sleeper = subprocess.Popen(["docker", "run", "--rm", "--network", c["network"], "--env", "PGPASSWORD", "postgres:17-alpine",
                                    "psql", "-XAt", "-h", c["networkHost"], "-U", c["user"], "-d", c["database"], "-c", "SELECT pg_sleep(40)"],
                                   env={**os.environ, "PGPASSWORD": c["password"]}, stdout=subprocess.DEVNULL)

        def firing():
            db = next(d for d in api("instances") if d["name"] == name)
            return {a["metric"]: a for a in db.get("alarms", [])}
        now = wait_for("memory and long statement alarms to fire", lambda: len(firing()) == 2 and firing(), 180)
        assert now["memory"]["severity"] == "critical" and now["memory"]["value"] > 1, now
        assert now["longQuery"]["title"] == "Statement running over 5 s", now
        sleeper.wait(timeout=120)
        wait_for("the long statement alarm to resolve", lambda: set(firing()) == {"memory"}, 180)
        events = [e["action"] for e in api(f"activity?name={name}&limit=50")["items"]]
        for action in ("Alarm: Memory above 1%", "Alarm: Statement running over 5 s", "Alarm resolved: No statement running over 5 s"):
            assert action in events, events
        if quotas:
            live = next(d for d in api("instances") if d["name"] == name)["live"]
            assert 0 < live["diskUsed"] < live["diskSize"] <= 1 << 30, live
        for rule in added:
            api(f"alarms/{rule}", "DELETE")
        added = []
        assert not firing(), "a deleted alarm stops firing"
    finally:
        for rule in added:
            api(f"alarms/{rule}", "DELETE")
        api(f"instances/{name}", "DELETE")
    print("alarms: recommended set on; memory and long statement alarms fired and resolved on a real database", flush=True)


def status_of(path, method="GET", body=None):
    try:
        api(path, method, body)
    except RuntimeError as err:
        assert isinstance(err.__cause__, urllib.error.HTTPError), err
        return err.__cause__.code
    return 200


def exercise_disks(quotas):
    """Disks, without adding any: the server's system disk is listed and a
    device that isn't there is refused; a capped database grows its limit
    while it runs, has storage autoscaling, and refuses moves that can't be."""
    view = api("servers/local/disks?fresh=1")
    assert not view.get("problem"), view
    system = view["system"]
    assert system["sizeBytes"] > 0 and 0 < system["freeBytes"] <= system["sizeBytes"], system
    assert view["disks"] == [] and isinstance(view["found"], list), view
    assert status_of("servers/local/disks", "POST", {"device": "/dev/openrds-none", "name": "smoke", "mode": "format"}) == 404
    assert status_of("servers/local/disks", "POST", {"device": "/dev/openrds-none", "name": "", "mode": "format"}) == 400
    assert status_of("servers/nope/disks") == 404
    assert status_of("disks/dnone/grow", "POST") == 404
    assert any(r["id"] == "disk-space" and r["metric"] == "diskSpace" for r in api("alarms")["rules"])
    name = "disks-" + secrets.token_hex(4)
    assert status_of("instances", "POST", {"name": name, "engine": "valkey", "port": free_port(), "disk": "dnone"}) == 400
    spec = {"name": name, "engine": "valkey", "port": free_port(), "memoryMiB": 128}
    if quotas:
        spec.update(diskGiB=1, autoscaleMaxGiB=3)
    api("instances", "POST", spec)
    try:
        def database():
            return next(d for d in api("instances") if d["name"] == name)
        d = database()
        assert not d.get("disk") and not d.get("diskName") and not d.get("pendingDisk"), d
        assert name in api("servers/local/disks")["system"]["databases"]
        assert status_of(f"instances/{name}/relocate", "POST", {"disk": "dnone"}) == 400
        assert status_of(f"instances/{name}/relocate", "POST", {"disk": ""}) == 400  # it is there already
        assert status_of(f"instances/{name}/relocate", "POST", {"disk": "", "when": "later"}) == 400
        assert status_of(f"instances/{name}/relocate", "DELETE") == 404  # no move is waiting
        if quotas:
            assert d["autoscaleMaxGiB"] == 3, d
            api(f"instances/{name}/disk", "POST", {"diskGiB": 2})  # a larger limit, while it runs
            d = database()
            assert d["diskGiB"] == 2 and d["status"] == "running", d
            assert status_of(f"instances/{name}/disk", "POST", {"diskGiB": 1}) == 409  # smaller needs it stopped
            assert status_of(f"instances/{name}/modify", "POST", {"autoscaleMaxGiB": 1}) == 400  # below the limit
            api(f"instances/{name}/modify", "POST", {"autoscaleMaxGiB": 0})
            assert not database().get("autoscaleMaxGiB")
        else:
            assert status_of(f"instances/{name}/modify", "POST", {"autoscaleMaxGiB": 5}) == 400  # needs a limit
    finally:
        api(f"instances/{name}", "DELETE")
    print("disks: system disk listed, unknown devices and disks refused, a limit grown while running, storage autoscaling set and turned off" if quotas
          else "disks: system disk listed, unknown devices and disks refused", flush=True)


def image_id(ref):
    found = subprocess.run(["docker", "image", "inspect", "--format", "{{.Id}}", ref], capture_output=True, text=True)
    return found.stdout.strip() if found.returncode == 0 else ""


def release(version):
    return tuple(int(n) for n in version.split("."))


def exercise_patches():
    """Engine builds, maintenance windows and a real engine patch. The server
    holds an older Valkey 9.0 release under its 9.0 tag, as if it downloaded
    the tag a while ago; a check finds the newer release, which then applies.
    A check downloads the tag of every database on the server, so it runs
    only while this one is the only database: never pull a tag that someone
    else's containers use."""
    name, tag, older = "patch-" + secrets.token_hex(4), "valkey/valkey:9.0-alpine", "valkey/valkey:9.0.7-alpine"
    had_tag, had_older = image_id(tag), image_id(older)
    if not had_older:
        cli("docker", "pull", "--quiet", older)
    cli("docker", "tag", older, tag)
    checked = False
    try:
        api("instances", "POST", {"name": name, "engine": "valkey", "version": "9.0", "port": free_port(), "memoryMiB": 128})
        db = next(d for d in api("instances") if d["name"] == name)
        assert db["autoPatch"] is True and db["maintenanceWindow"] == "sun:04:00-sun:04:30", db
        assert db["build"]["version"] == "9.0.7" and db["build"]["digest"].startswith("sha256:"), db.get("build")
        assert datetime.datetime.fromisoformat(db["nextMaintenanceAt"].replace("Z", "+00:00")).weekday() == 6, db["nextMaintenanceAt"]
        try:
            api(f"instances/{name}/modify", "POST", {"maintenanceWindow": "mon:01:00-mon:01:10"})
            raise AssertionError("a ten-minute window is refused")
        except RuntimeError as err:
            assert "30 minutes to 24 hours" in str(err), err
        api(f"instances/{name}/modify", "POST", {"maintenanceWindow": "Tue:23:30-Wed:00:30", "autoPatch": False})
        db = next(d for d in api("instances") if d["name"] == name)
        due = datetime.datetime.fromisoformat(db["nextMaintenanceAt"].replace("Z", "+00:00"))
        assert db["maintenanceWindow"] == "tue:23:30-wed:00:30" and not db["autoPatch"] and (due.weekday(), due.hour, due.minute) == (1, 23, 30), db
        assert not db.get("applied"), "a maintenance window needs no restart"
        images = [i for s in api("patches")["servers"] for i in s["images"]]
        assert any(i["image"] == tag and name in [x["name"] for x in i["databases"]] for i in images), images

        others = sorted(d["name"] for d in api("instances") if d["name"] != name)
        if others:
            assert not os.environ.get("CI"), f"a check would download the tags of {others}"
            print("patches: builds and windows passed; check skipped while other databases exist:", others, flush=True)
            return
        api("patches/check", "POST")
        wait_for("the patch check", lambda: not api("patches")["checking"], 600)
        checked = True
        server = api("patches")["servers"][0]
        assert not server.get("error"), server
        db = next(d for d in api("instances") if d["name"] == name)
        patch = db.get("patch")
        assert patch and patch["kind"] == "version" and release(patch["available"]["version"]) > release("9.0.7") and not patch.get("scheduledAt"), db
        api(f"instances/{name}/patch", "POST")
        db = next(d for d in api("instances") if d["name"] == name)
        assert db["build"] == patch["available"] and not db.get("patch") and db["status"] == "running", db
        events = [e["action"] for e in api(f"activity?name={name}&limit=20")["items"]]
        assert "Apply engine patch" in events, events
        notes = [b.get("note", "") for b in api("backups") if b["name"] == name]
        assert any(n.startswith("Before the patch to Valkey ") for n in notes), notes
        assert image_id(older), "the older build keeps the tag someone pulled"
        print("patches: builds, windows, a check and Valkey", patch["available"]["version"], "applied after a snapshot", flush=True)
    finally:
        for db in api("instances"):
            if db["name"] == name:
                api(f"instances/{name}", "DELETE")
        if not checked:  # put the tag back as it was
            if had_tag:
                cli("docker", "tag", had_tag, tag)
            else:
                subprocess.run(["docker", "image", "rm", tag], capture_output=True)
        if not had_older:
            subprocess.run(["docker", "image", "rm", older], capture_output=True)


def recovery_key(raw):
    """A recovery key as OpenRDS writes one: the key and a checksum in base32."""
    text = base64.b32encode(raw + hashlib.sha256(raw).digest()[:2]).decode().rstrip("=")
    return "ORK1-" + "-".join(text[i:i + 5] for i in range(0, len(text), 5))


def exercise_storage():
    """Off-server copies in an S3-compatible gateway that checks signatures."""
    suffix = secrets.token_hex(4)
    name, restored, gateway, bucket = f"s3-{suffix}", f"s3-{suffix}-restore", f"smoke-s3-{suffix}", "openrds-smoke"
    sealed_restore = f"s3-{suffix}-sealed"
    pitr, rewound = f"pitr-{suffix}", f"pitr-{suffix}-at"
    mpitr, mrewound = f"mpitr-{suffix}", f"mpitr-{suffix}-at"
    control = cli("docker", "compose", "ps", "-q", "openrds")
    network = cli("docker", "inspect", "-f", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", control).split()[0]
    secret = secrets.token_hex(16)
    cli("docker", "run", "-d", "--name", gateway, "--network", network, "-e", "ROOT_ACCESS_KEY=smoke-access",
        "-e", "ROOT_SECRET_KEY", "versity/versitygw:latest", "posix", "/tmp", env={**os.environ, "ROOT_SECRET_KEY": secret})
    settings = {"provider": "other", "endpoint": f"http://{gateway}:7070", "region": "us-east-1", "bucket": bucket,
                "prefix": "smoke/", "accessKeyId": "smoke-access", "secretAccessKey": secret, "pathStyle": True}
    try:
        wait_for("the gateway", lambda: subprocess.run(["docker", "exec", gateway, "mkdir", "-p", f"/tmp/{bucket}"]).returncode == 0, 30)
        wrong = {**settings, "secretAccessKey": "not-the-secret-0000"}

        def refusal():
            try:
                api("storage/test", "POST", wrong)
            except RuntimeError as err:
                return str(err)
            raise AssertionError("a wrong secret was accepted")
        # The gateway takes a moment to listen after its container starts.
        assert "access denied" in wait_for("the gateway to answer", lambda: (lambda e: "cannot reach" not in e and e)(refusal()), 60)
        wait_for("the connection", lambda: api("storage", "PUT", settings)["enabled"], 30)
        api("instances", "POST", {"name": name, "engine": "postgres", "port": free_port(), "memoryMiB": 256})
        write_value("postgres", name)
        backup = api(f"instances/{name}/backups", "POST")
        wait_for("the copy", lambda: next(b for b in api("backups") if b["id"] == backup["id"]).get("offsite", {}).get("status") == "copied")
        remote = {b["id"]: b for b in api("storage/backups")}
        assert remote[backup["id"]]["local"], remote
        status = api("storage")
        assert status["copied"] >= 1 and "secretAccessKey" not in json.dumps(status)

        # Lose the server's copy: disconnect, delete the backup, reconnect, import and restore.
        api("storage", "DELETE")
        api(f"backups/{backup['id']}", "DELETE")
        api("storage", "PUT", settings)
        remote = {b["id"]: b for b in api("storage/backups")}
        assert not remote[backup["id"]]["local"], remote
        imported = api(f"storage/backups/{backup['id']}/import", "POST")
        assert imported["kind"] == "manual" and imported["bytes"] == backup["bytes"]
        api(f"backups/{backup['id']}/restore", "POST", {"name": restored, "port": free_port()})
        assert read_value("postgres", restored) == "42"

        # Deleting from the library deletes the copy too.
        api(f"backups/{backup['id']}", "DELETE")
        wait_for("the copy to be deleted", lambda: backup["id"] not in {b["id"] for b in api("storage/backups")}, 60)

        # Encryption: copies are sealed before they leave, and a new server
        # opens them only with the recovery key, which it then keeps using.
        enc = api("storage/encryption", "POST", {})
        assert enc["recoveryKey"].startswith("ORK1-") and len(enc["recoveryKey"].split("-")) == 12, enc
        assert api("storage")["encryption"]["keyId"] == enc["keyId"]
        sealed = api(f"instances/{name}/backups", "POST")
        wait_for("the sealed copy", lambda: next(b for b in api("backups") if b["id"] == sealed["id"]).get("offsite", {}).get("keyId") == enc["keyId"])
        head = subprocess.run(["docker", "exec", gateway, "head", "-c", "8", f"/tmp/{bucket}/smoke/{sealed['id']}/data"], capture_output=True, check=True).stdout
        assert head == b"ORDSENC1", head
        remote = {b["id"]: b for b in api("storage/backups")}
        assert remote[sealed["id"]]["keyId"] == enc["keyId"] and remote[sealed["id"]]["keyKnown"], remote[sealed["id"]]
        api("storage", "DELETE")
        api(f"backups/{sealed['id']}", "DELETE")
        cli("docker", "compose", "exec", "-T", "openrds", "rm", "-f", "/var/lib/openrds/backup-keys.json")  # the server is lost
        api("storage", "PUT", settings)
        remote = {b["id"]: b for b in api("storage/backups")}
        assert remote[sealed["id"]]["keyId"] == enc["keyId"] and not remote[sealed["id"]].get("keyKnown"), remote[sealed["id"]]

        def import_error(body):
            try:
                api(f"storage/backups/{sealed['id']}/import", "POST", body)
            except RuntimeError as err:
                return str(err)
            raise AssertionError(f"imported with {body}")
        assert '"recovery-key"' in import_error({}), "the key is asked for"
        assert "is for key" in import_error({"recoveryKey": recovery_key(secrets.token_bytes(32))})
        typo = enc["recoveryKey"][:6] + ("B" if enc["recoveryKey"][6] == "A" else "A") + enc["recoveryKey"][7:]
        assert "typo" in import_error({"recoveryKey": typo})
        typed = enc["recoveryKey"].lower().replace("-", " ")
        imported = api(f"storage/backups/{sealed['id']}/import", "POST", {"recoveryKey": typed})
        assert imported["bytes"] == sealed["bytes"] and "keyId" not in imported, imported
        status = api("storage")
        assert status["encryption"]["keyId"] == enc["keyId"] and status["encryption"].get("pasted"), status
        api(f"backups/{sealed['id']}/restore", "POST", {"name": sealed_restore, "port": free_port()})
        assert read_value("postgres", sealed_restore) == "42"

        # Point-in-time recovery after losing the server: the base backup and the WAL come back from storage.
        api("instances", "POST", {"name": pitr, "engine": "postgres", "port": free_port(), "memoryMiB": 256, "backupRetentionDays": 1, "pitr": True})
        base = wait_for("the first base backup", lambda: next((b for b in api("backups") if b["name"] == pitr and b.get("format") == "physical"), None), 180)
        drill = api(f"backups/{base['id']}/drill", "POST")
        assert drill["ok"] and drill["backupId"] == base["id"] and drill["detail"].startswith("Opened with "), drill
        write_value("postgres", pitr)
        time.sleep(2)
        target = datetime.datetime.now(datetime.timezone.utc)
        time.sleep(2)
        sql("postgres", pitr, "UPDATE smoke SET id = 43")
        sql("postgres", pitr, "SELECT pg_switch_wal()")
        key = base["dataKey"]
        local = lambda: set(cli("docker", "compose", "exec", "-T", "openrds", "sh", "-c", f"ls /var/lib/openrds/pitr/{key} | grep gz$ || true").split())
        remote = lambda: set(cli("docker", "exec", gateway, "sh", "-c", f"ls /tmp/{bucket}/smoke/wal/{key} 2>/dev/null || true").split())
        wait_for("WAL past the target", lambda: next(i for i in api("instances") if i["name"] == pitr)["recovery"].get("latest", "") > target.isoformat(), 180)
        wait_for("the WAL copies", lambda: local() <= remote(), 180)
        wait_for("the base backup copy", lambda: next(b for b in api("backups") if b["id"] == base["id"]).get("offsite", {}).get("status") == "copied")
        api("storage", "DELETE")
        api(f"backups/{base['id']}", "DELETE")
        cli("docker", "compose", "exec", "-T", "openrds", "rm", "-rf", f"/var/lib/openrds/pitr/{key}")
        api("storage", "PUT", settings)
        api(f"storage/backups/{base['id']}/import", "POST")
        api(f"backups/{base['id']}/restore", "POST", {"name": rewound, "port": free_port(), "targetTime": target.isoformat()})
        assert read_value("postgres", rewound) == "42", "the value as it was at the target, before the update"

        # The same for MySQL: the dump with its binary log position and the binary logs come back from storage.
        api("instances", "POST", {"name": mpitr, "engine": "mysql", "port": free_port(), "memoryMiB": 1024, "backupRetentionDays": 1, "pitr": True})
        base = wait_for("the first MySQL base backup", lambda: next((b for b in api("backups") if b["name"] == mpitr and b.get("binlogFile")), None), 180)
        write_value("mysql", mpitr)
        time.sleep(2)
        target = datetime.datetime.now(datetime.timezone.utc)
        time.sleep(2)
        sql("mysql", mpitr, "UPDATE smoke SET id = 43")
        key = base["dataKey"]
        wait_for("binary logs past the target", lambda: next(i for i in api("instances") if i["name"] == mpitr)["recovery"].get("latest", "") > target.isoformat(), 180)
        wait_for("the binary log copies", lambda: local() <= remote(), 180)
        wait_for("the MySQL base backup copy", lambda: next(b for b in api("backups") if b["id"] == base["id"]).get("offsite", {}).get("status") == "copied")
        api("storage", "DELETE")
        api(f"backups/{base['id']}", "DELETE")
        cli("docker", "compose", "exec", "-T", "openrds", "rm", "-rf", f"/var/lib/openrds/pitr/{key}")
        api("storage", "PUT", settings)
        api(f"storage/backups/{base['id']}/import", "POST")
        api(f"backups/{base['id']}/restore", "POST", {"name": mrewound, "port": free_port(), "targetTime": target.isoformat()})
        assert read_value("mysql", mrewound) == "42", "the MySQL value as it was at the target, before the update"
        print("storage: signed copies, import after loss, restore, mirrored deletes, encryption with a recovery key on a new server, "
              "a restore drill of a base backup and point-in-time recovery from encrypted storage for PostgreSQL and MySQL passed", flush=True)
    finally:
        try:
            api("storage", "DELETE")
        except RuntimeError:
            pass
        subprocess.run(["docker", "compose", "exec", "-T", "openrds", "rm", "-f", "/var/lib/openrds/backup-keys.json"], capture_output=True)
        for db in api("instances"):
            if db["name"] in (name, restored, sealed_restore, pitr, rewound, mpitr, mrewound):
                api(f"instances/{db['name']}", "DELETE")
        for b in api("backups"):
            if b["name"] in (name, restored, sealed_restore, pitr, rewound, mpitr, mrewound):
                api(f"backups/{b['id']}", "DELETE")
        subprocess.run(["docker", "rm", "-f", gateway], capture_output=True)


def exercise_mysql_pitr():
    """MySQL point-in-time recovery: binary logs replayed to the second, without the source's users."""
    name = "mpitr-" + secrets.token_hex(4)
    restored = f"{name}-at"
    try:
        api("instances", "POST", {"name": name, "engine": "mysql", "port": free_port(), "memoryMiB": 1024, "backupRetentionDays": 1, "backupWindow": distant_window()})
        result = api(f"instances/{name}/modify", "POST", {"pitr": True})
        assert not result["restarted"] and not result["pendingRestart"], "MySQL needs no restart for it"
        wait_for("the first base backup", lambda: next((b for b in api("backups") if b["name"] == name and b.get("binlogFile")), None), 180)
        write_value("mysql", name)
        sql("mysql", name, "CREATE EVENT smoke_tick ON SCHEDULE EVERY 1 HOUR DO SET @smoke = 1")
        api(f"instances/{name}/users", "POST", {"name": "smokereader", "access": "read-only"})
        time.sleep(2)
        target = datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0)
        time.sleep(2)
        sql("mysql", name, "UPDATE smoke SET id = 43")
        wait_for("binary logs past the target", lambda: next(i for i in api("instances") if i["name"] == name)["recovery"].get("latest", "") > target.isoformat(), 180)
        api(f"instances/{name}/restore-to-time", "POST", {"name": restored, "port": free_port(), "targetTime": target.isoformat()})
        assert read_value("mysql", restored) == "42", "the value as it was at the target, before the update"
        assert sql("mysql", restored, "SELECT STATUS FROM information_schema.EVENTS WHERE EVENT_NAME = 'smoke_tick'") == "ENABLED"
        db = container_of(api(f"instances/{restored}/connection")["network"])
        users = cli("docker", "exec", db, "sh", "-c", 'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql -uroot -N -B -e "SELECT user FROM mysql.user"').split()
        assert "smokereader" not in users and "openrds" in users, users
        print("mysql: point-in-time recovery to the second, events on, without the source's users passed", flush=True)
    finally:
        for db in api("instances"):
            if db["name"] in (name, restored):
                api(f"instances/{db['name']}", "DELETE")
        for b in api("backups"):
            if b["name"] in (name, restored):
                api(f"backups/{b['id']}", "DELETE")


def exercise_servers():
    """A second server reached as Docker over SSH: a Docker-in-Docker container with sshd."""
    suffix = secrets.token_hex(4)
    test, other, name = f"smoke-server-{suffix}", f"smoke-server-{suffix}-b", f"remote-{suffix}"
    restored, far = f"{name}-here", f"{name}-far"
    control = cli("docker", "compose", "ps", "-q", "openrds")
    network = cli("docker", "inspect", "-f", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", control).split()[0]
    cli("docker", "build", "-q", "-t", "openrds-test-server:smoke", "scripts/test-server")
    for container in (test, other):
        cli("docker", "run", "-d", "--privileged", "--name", container, "--network", network, "openrds-test-server:smoke")
    server_id = other_id = None
    image = "postgres:18-alpine"  # from this host, not a registry
    if subprocess.run(["docker", "image", "inspect", image], capture_output=True).returncode != 0:
        cli("docker", "pull", "-q", image)
    key = api("servers/key")

    def add(container, label):
        wait_for("the test server's Docker", lambda: subprocess.run(["docker", "exec", container, "docker", "version"], capture_output=True).returncode == 0, 90)
        subprocess.run(f"docker save {image} | docker exec -i {container} docker load -q", shell=True, check=True, capture_output=True)
        subprocess.run(["docker", "exec", "-i", container, "sh", "-c", "cat >> /home/openrds/.ssh/authorized_keys && chown openrds /home/openrds/.ssh/authorized_keys && chmod 600 /home/openrds/.ssh/authorized_keys"],
                       input=key["publicKey"] + "\n", text=True, check=True)
        address = f"openrds@{container}"
        scan = api("servers/scan", "POST", {"address": address})
        real = cli("docker", "exec", container, "ssh-keygen", "-lf", "/etc/ssh/ssh_host_ed25519_key.pub").split()[1]
        assert any(real in f for f in scan["fingerprints"]), (real, scan)
        ip = cli("docker", "inspect", "-f", "{{(index .NetworkSettings.Networks \"" + network + "\").IPAddress}}", container)
        sid = api("servers", "POST", {"name": label, "address": address, "hostKeys": scan["hostKeys"], "privateAddress": ip})["id"]
        view = next(s for s in api("servers") if s["id"] == sid)
        assert view["reachable"] and view["info"]["cpus"] > 0, view
        return sid, ip
    try:
        server_id, private = add(test, f"smoke-{suffix}")
        other_id, other_ip = add(other, f"smoke-{suffix}-b")

        port = free_port()
        api("instances", "POST", {"name": name, "engine": "postgres", "port": port, "memoryMiB": 256, "server": server_id, "privateAccess": True})
        db = next(i for i in api("instances") if i["name"] == name)
        c = api(f"instances/{name}/connection")
        assert db["status"] == "running" and db["server"] == server_id and c["privateHost"] == private, (db, c)

        def psql(query):
            return cli("docker", "run", "--rm", "--network", network, "--env", "PGPASSWORD", "postgres:17-alpine", "psql", "-XAt", "-v", "ON_ERROR_STOP=1",
                       "-h", private, "-p", str(port), "-U", c["user"], "-d", c["database"], "-c", query, env={**os.environ, "PGPASSWORD": c["password"]})
        psql("CREATE TABLE smoke (id INTEGER PRIMARY KEY); INSERT INTO smoke VALUES (42)")
        assert psql("SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()") == "t"
        wait_for("metric history over SSH", lambda: api(f"instances/{name}/history?range=1h")["points"], 120)
        backup = api(f"instances/{name}/backups", "POST")
        api(f"backups/{backup['id']}/restore", "POST", {"name": restored, "port": free_port()})
        assert read_value("postgres", restored) == "42", "a snapshot taken there restores here"

        # A read replica on the second server follows over the private network.
        rport = free_port()
        api(f"instances/{name}/replicas", "POST", {"name": far, "port": rport, "server": other_id})
        api(f"instances/{far}/modify", "POST", {"privateAccess": True})
        replica = next(i for i in api("instances") if i["name"] == far)
        assert replica["server"] == other_id and replica["sourceRoute"] == "private" and replica["replication"]["state"] == "replicating", replica
        psql("INSERT INTO smoke VALUES (43)")

        def on_replica():
            try:
                return cli("docker", "run", "--rm", "--network", network, "--env", "PGPASSWORD", "postgres:17-alpine", "psql", "-XAt", "-h", other_ip, "-p", str(rport),
                           "-U", c["user"], "-d", c["database"], "-c", "SELECT count(*) FROM smoke", env={**os.environ, "PGPASSWORD": c["password"]}) == "2"
            except subprocess.CalledProcessError:
                return False
        wait_for("the replica on the second server to follow", on_replica, 60)
        api(f"instances/{far}/promote", "POST")
        assert not next(i for i in api("instances") if i["name"] == far).get("replicaOf")

        # Move the database to the second server: same name and port, data intact, old copy gone.
        api(f"instances/{name}/move", "POST", {"server": other_id})
        moved = next(i for i in api("instances") if i["name"] == name)
        assert moved["server"] == other_id and moved["port"] == port and moved["status"] == "running", moved
        assert cli("docker", "run", "--rm", "--network", network, "--env", "PGPASSWORD", "postgres:17-alpine", "psql", "-XAt", "-h", other_ip, "-p", str(port),
                   "-U", c["user"], "-d", c["database"], "-c", "SELECT count(*) FROM smoke", env={**os.environ, "PGPASSWORD": c["password"]}) == "2"
        assert cli("docker", "exec", test, "sh", "-c", "docker ps -aq | wc -l").strip() == "0", "the old copy and its gateway are removed"

        cli("docker", "pause", other)
        wait_for("the database to show its server is unreachable", lambda: next(i for i in api("instances") if i["name"] == name)["status"] == "unreachable", 180)
        wait_for("the unreachable event", lambda: any(e.get("kind") == "server" and e["action"] == "Server unreachable" for e in api("activity")), 150)
        cli("docker", "unpause", other)
        wait_for("the database to come back", lambda: next(i for i in api("instances") if i["name"] == name)["status"] == "running", 180)
        refused(f"servers/{other_id}", "DELETE", 409)
        print("servers: added over SSH with their host keys, a database there on the private address with TLS, metrics, a snapshot restored here, a read replica on another server over the private network and its promotion, a move to the other server, unreachable and back passed", flush=True)
    finally:
        subprocess.run(["docker", "unpause", test, other], capture_output=True)
        for db in sorted(api("instances"), key=lambda i: not i.get("replicaOf")):
            if db["name"] in (far, name, restored):
                api(f"instances/{db['name']}", "DELETE")
        for b in api("backups"):
            if b["name"] in (far, name, restored):
                api(f"backups/{b['id']}", "DELETE")
        for sid in (server_id, other_id):
            if sid:
                api(f"servers/{sid}", "DELETE")
        subprocess.run(["docker", "rm", "-f", "--volumes", test, other], capture_output=True)


def browser():
    """A cookie-keeping client, like one person's browser session."""
    opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))

    def call(path, method="GET", body=None):
        req = urllib.request.Request(f"http://{address}/api/{path}", method=method,
                                     data=None if body is None else json.dumps(body).encode(),
                                     headers={"Content-Type": "application/json"})
        try:
            with opener.open(req, timeout=60) as response:
                payload = response.read()
                return response.status, json.loads(payload) if payload else None
        except urllib.error.HTTPError as err:
            return err.code, None
    return call


def exercise_accounts():
    suffix = secrets.token_hex(3)
    created = []
    try:
        people = {}
        for role in ("operator", "viewer"):
            invite = api("users", "POST", {"username": f"smoke-{role}-{suffix}", "name": f"Smoke {role}", "role": role})
            created.append(invite["user"]["id"])
            assert invite["user"]["status"] == "invited" and "password" not in json.dumps(invite["user"])
            person = browser()
            code, me = person(f"invites/{invite['secret']}", "POST", {"password": f"{role}-{suffix}-password"})
            assert code == 200 and me["role"] == role, (code, me)
            assert person(f"invites/{invite['secret']}", "POST", {"password": "a-second-password"})[0] == 404
            people[role] = person
        viewer, operator = people["viewer"], people["operator"]
        assert viewer("instances")[0] == 200
        assert viewer("instances", "POST", {"name": f"denied-{suffix}", "engine": "valkey", "port": free_port()})[0] == 403
        assert viewer("users")[0] == 403 and operator("users")[0] == 403
        assert operator("session")[1]["role"] == "operator"
        returning = browser()
        assert returning("session", "POST", {"username": f"smoke-viewer-{suffix}", "password": "wrong-password"})[0] == 401
        assert returning("session", "POST", {"username": f"smoke-viewer-{suffix}", "password": f"viewer-{suffix}-password"})[0] == 200
        events = api("activity")
        assert any(e["action"] == "Set account password" and e["actor"] == f"smoke-viewer-{suffix}" for e in events)
        # Sessions are listed, the password can be entered again, and the audit
        # log has both sign-ins with their address and checks out.
        # The viewer is signed in twice: where the invitation was accepted, and here.
        sessions = returning("account/sessions")[1]
        assert len(sessions) == 2 and [s["current"] for s in sessions].count(True) == 1, sessions
        assert all(s["device"] == "Python" and s["ip"] for s in sessions), sessions
        assert operator("session/confirm", "POST", {"password": "wrong-password"})[0] == 403
        assert operator("session/confirm", "POST", {"password": f"operator-{suffix}-password"})[0] == 204
        audit = api(f"audit?q=smoke-viewer-{suffix}&limit=100")["items"]
        assert any(e["action"] == "Sign in" and e["result"] == "failure" and e.get("detail") == "Wrong password" for e in audit), audit
        assert any(e["action"] == "Sign in" and e["result"] == "success" and e.get("ip") for e in audit), audit
        assert api("audit/verify")["ok"]
        rules = api("security")["settings"]
        assert rules["passwordMinLength"] >= 10 and rules["sessionHours"] >= 1, rules
        print("accounts: invitations, sign-in, roles, sessions, confirmation and audit log passed", flush=True)
    finally:
        for user_id in created:
            api(f"users/{user_id}", "DELETE")


def totp(secret, step):
    """The code an authenticator app shows at a 30-second step (RFC 6238)."""
    secret = secret.replace(" ", "")
    key = base64.b32decode(secret + "=" * (-len(secret) % 8))
    mac = hmac.new(key, struct.pack(">Q", step), hashlib.sha1).digest()
    off = mac[-1] & 15
    return "%06d" % ((struct.unpack(">I", mac[off:off + 4])[0] & 0x7FFFFFFF) % 1000000)


def exercise_two_factor():
    suffix = secrets.token_hex(3)
    name, password = f"smoke-2fa-{suffix}", f"two-factor-{suffix}-password"
    created = []

    def invited(username, role):
        invite = api("users", "POST", {"username": username, "name": "Smoke two-factor", "role": role})
        created.append(invite["user"]["id"])
        person = browser()
        assert person(f"invites/{invite['secret']}", "POST", {"password": password})[0] == 200
        return person

    rules = api("security")["settings"]
    try:
        person = invited(name, "operator")
        code, setup = person("account/two-factor", "POST")
        assert code == 200 and setup["qr"]["size"] >= 21 and setup["uri"].startswith("otpauth://totp/OpenRDS:"), setup
        secret = setup["secret"]
        first = int(time.time()) // 30
        valid = {totp(secret, first + d) for d in (-1, 0, 1)}
        wrong = next(c for c in ("000000", "111111", "222222") if c not in valid)
        assert person("account/two-factor/confirm", "POST", {"code": wrong})[0] == 400
        code, done = person("account/two-factor/confirm", "POST", {"code": totp(secret, first)})
        assert code == 200 and len(done["recoveryCodes"]) == 10 and done["identity"]["twoFactor"], done

        # The password starts no session; the code does, once.
        returning = browser()
        code, reply = returning("session", "POST", {"username": name, "password": password})
        assert code == 200 and reply["twoFactor"] and len(reply["challenge"]) == 64, reply
        assert returning("session")[0] == 401
        assert returning("session/two-factor", "POST", {"challenge": reply["challenge"], "code": totp(secret, first)})[0] == 401
        later = max(first + 1, int(time.time()) // 30)
        code, me = returning("session/two-factor", "POST", {"challenge": reply["challenge"], "code": totp(secret, later)})
        assert code == 200 and me["username"] == name and returning("session")[1]["twoFactor"], me

        # A recovery code works once.
        other = browser()
        reply = other("session", "POST", {"username": name, "password": password})[1]
        assert other("session/two-factor", "POST", {"challenge": reply["challenge"], "recoveryCode": done["recoveryCodes"][0].upper()})[0] == 200
        reply = other("session", "POST", {"username": name, "password": password})[1]
        assert other("session/two-factor", "POST", {"challenge": reply["challenge"], "recoveryCode": done["recoveryCodes"][0]})[0] == 401

        # Required for everyone: an account without it can only set it up.
        # The API key, which the rest of this test uses, is never asked.
        api("security", "PUT", {**rules, "requireTwoFactor": "everyone"})
        newcomer = invited(f"smoke-2fa-new-{suffix}", "viewer")
        assert newcomer("session")[1]["mustEnroll"] and newcomer("instances")[0] == 403
        assert newcomer("account/two-factor", "POST")[0] == 200
        api("security", "PUT", rules)
        assert newcomer("instances")[0] == 200

        # The command line resets it for someone who lost phone and codes.
        assert next(u for u in api("users") if u["username"] == name)["twoFactor"]
        out = cli("docker", "compose", "exec", "-T", "openrds", "openrds", "reset-two-factor", name)
        assert f"off for {name}" in out, out
        assert not next(u for u in api("users") if u["username"] == name)["twoFactor"]
        assert browser()("session", "POST", {"username": name, "password": password})[1]["username"] == name

        audit = api(f"audit?q={name}&limit=100")["items"]
        actions = {e["action"] for e in audit}
        assert {"Start two-factor setup", "Turn on two-factor sign-in", "Reset user’s two-factor sign-in"} <= actions, actions
        assert any(e["action"] == "Sign in" and e.get("detail") == "With a recovery code, 9 left" for e in audit), audit
        assert any(e["action"] == "Sign in" and e["result"] == "failure" and e.get("detail") == "Wrong recovery code" for e in audit), audit
        print("two-factor sign-in: setup, codes, recovery codes, requirement, reset and audit passed", flush=True)
    finally:
        api("security", "PUT", rules)
        for user_id in created:
            api(f"users/{user_id}", "DELETE")


def bearer(path, key, method="GET", body=None):
    """A script's call with an API key or token: (status, reply)."""
    req = urllib.request.Request(f"http://{address}/api/{path}", method=method,
                                 data=None if body is None else json.dumps(body).encode(),
                                 headers={"Authorization": f"Bearer {key}", "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=60) as response:
            payload = response.read()
            return response.status, json.loads(payload) if payload else None
    except urllib.error.HTTPError as err:
        payload = err.read()
        return err.code, json.loads(payload) if payload else None


def exercise_tokens():
    """Personal API tokens act as their owner with a role up to theirs, and
    the shared API key can be replaced."""
    global token
    suffix = secrets.token_hex(3)
    name = f"smoke-tokens-{suffix}"
    invite = api("users", "POST", {"username": name, "name": "Smoke tokens", "role": "operator"})
    try:
        person = browser()
        assert person(f"invites/{invite['secret']}", "POST", {"password": f"tokens-{suffix}-password"})[0] == 200
        code, made = person("account/tokens", "POST", {"name": "Smoke script", "role": "viewer", "days": 7})
        assert code == 201 and made["secret"].startswith("ordt_") and made["token"]["role"] == "viewer", (code, made)
        secret = made["secret"]
        code, me = bearer("session", secret)
        assert code == 200 and me["username"] == name and me["role"] == "viewer" and me["tokenName"] == "Smoke script", me
        assert bearer("instances", secret)[0] == 200
        assert bearer("instances", secret, "POST", {"name": f"denied-{suffix}", "engine": "valkey", "port": free_port()})[0] == 403
        code, reply = bearer("account/sessions", secret)
        assert code == 403 and reply["code"] == "token", reply
        listed = person("account/tokens")[1]["tokens"]
        assert listed[0]["lastUsedAt"] and listed[0]["state"] == "active", listed
        assert api(f"users/{invite['user']['id']}/tokens")[0]["name"] == "Smoke script"
        assert person(f"account/tokens/{made['token']['id']}", "DELETE")[0] == 204
        assert bearer("instances", secret)[0] == 401
        audit = {e["action"] for e in api(f"audit?q={name}&limit=100")["items"]}
        assert {"Create API token", "Revoke API token"} <= audit, audit

        # Replacing the shared key: the old one stops at once, here and on the command line.
        old = token
        code, info = bearer("api-key", old)
        assert code == 200 and info["ending"] == old[-4:], info
        token = api("api-key/rotate", "POST")["key"]
        assert bearer("instances", old)[0] == 401 and bearer("instances", token)[0] == 200
        assert cli("docker", "compose", "exec", "-T", "openrds", "openrds", "api-key") == token
        out = cli("docker", "compose", "exec", "-T", "openrds", "openrds", "rotate-api-key")
        token = out.split()[-1]
        assert cli("docker", "compose", "exec", "-T", "openrds", "openrds", "api-key") == token
        assert sum(e["action"] == "Rotate API key" for e in api("audit?q=Rotate&limit=50")["items"]) >= 2
        print("API tokens: owner's identity, capped role, refusals, revocation and API key rotation passed", flush=True)
    finally:
        api(f"users/{invite['user']['id']}", "DELETE")


def exercise_scope():
    """An operator limited to one tag sees and changes only those databases;
    the rest answers as if it didn't exist."""
    suffix = secrets.token_hex(3)
    inside, outside = f"scope-in-{suffix}", f"scope-out-{suffix}"
    tag = {"key": "env", "value": f"smoke-{suffix}"}
    databases, people = [], []
    try:
        for name, env in ((inside, tag["value"]), (outside, "elsewhere")):
            api("instances", "POST", {"name": name, "engine": "valkey", "port": free_port(), "memoryMiB": 128, "tags": {"env": env}})
            databases.append(name)
        invite = api("users", "POST", {"username": f"smoke-scope-{suffix}", "name": "Smoke scope", "role": "operator"})
        people.append(invite["user"]["id"])
        person = browser()
        assert person(f"invites/{invite['secret']}", "POST", {"password": f"scope-{suffix}-password"})[0] == 200
        assert api(f"users/{invite['user']['id']}/scope", "PUT", {"tags": [tag]})["scope"] == {"tags": [tag]}

        names = {d["name"] for d in person("instances")[1]}
        assert inside in names and outside not in names, names
        assert person(f"instances/{outside}/stop", "POST")[0] == 404
        assert person(f"instances/{inside}/backups", "POST")[0] == 201
        api(f"instances/{outside}/backups", "POST")
        assert len(person(f"backups?name={inside}&limit=10")[1]["items"]) == 1
        assert person(f"backups?name={outside}&limit=10")[1]["items"] == [] and len(api(f"backups?name={outside}&limit=10")["items"]) == 1
        assert person("instances", "POST", {"name": f"scope-new-{suffix}", "engine": "valkey", "port": free_port(), "tags": {"env": "elsewhere"}})[0] == 403
        assert person(f"instances/{inside}/modify", "POST", {"tags": {"env": "elsewhere"}})[0] == 403
        assert all(e["name"] != outside for e in person("activity?limit=200")[1]["items"])
        api(f"users/{invite['user']['id']}/scope", "PUT", {})
        assert outside in {d["name"] for d in person("instances")[1]}
        print("scoped access: hidden databases, backups and events; changes kept inside the scope passed", flush=True)
    finally:
        for user_id in people:
            api(f"users/{user_id}", "DELETE")
        for name in databases:
            api(f"instances/{name}", "DELETE")
        for name in (inside, outside):
            for b in api(f"backups?name={name}&limit=50")["items"]:
                api(f"backups/{b['id']}", "DELETE")


def exercise_updates():
    # The console knows the commit it was built from, and its version's name,
    # and looks for newer ones; a smoke test never starts an update.
    expected = cli("git", "rev-parse", "HEAD")
    try:  # a checkout without release tags, such as CI's, has no name
        name = subprocess.check_output(["git", "describe", "--tags", "--match", "v[0-9]*", "--exclude", "v*-*", "HEAD"],
                                       text=True, stderr=subprocess.DEVNULL).strip()
    except subprocess.CalledProcessError:
        name = ""
    assert api("update")["version"]["revision"] == expected
    assert cli("docker", "compose", "exec", "-T", "openrds", "openrds", "version") == (f"{name} ({expected[:7]})" if name else expected)
    view = api("update?check=1")
    assert view["checkedAt"] and view["version"]["revision"] == expected and view["channel"] in ("stable", "main"), view
    assert view["version"].get("name", "") == name or view.get("reason"), view
    # Local changes, a checkout without a branch (as in CI) or no network only explain why.
    assert view["available"] == (not view.get("reason") and view["behind"] > 0), view
    print("updates: on", view["version"].get("name") or view["version"]["short"], "|", view["channel"], "| behind", view["behind"], "|",
          view.get("reason") or view.get("checkError") or "ready", flush=True)


if __name__ == "__main__":
    exercise_accounts()
    exercise_two_factor()
    exercise_tokens()
    exercise_scope()
    exercise_updates()
    exercise_patches()
    host = api("host")
    assert host["cpus"] > 0 and host["memoryBytes"] > 0
    quota = host["volumeQuota"]["state"]
    assert quota in ("supported", "unsupported"), host["volumeQuota"]
    if os.environ.get("OPENRDS_REQUIRE_QUOTA") == "1":
        assert quota == "supported", host["volumeQuota"]
    for database_engine in ("postgres", "mysql", "valkey"):
        exercise_security(database_engine)
    exercise_pooler()
    exercise_alarms(quota == "supported")
    exercise_disks(quota == "supported")
    for database_engine in ("postgres", "mysql", "valkey"):
        exercise_replicas(database_engine)
    for database_engine in ("postgres", "mysql", "valkey"):
        exercise(database_engine, quota == "supported")
    exercise_versions(quota == "supported")
    exercise_mysql_pitr()
    exercise_storage()
    exercise_servers()
