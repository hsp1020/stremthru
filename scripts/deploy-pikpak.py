#!/usr/bin/env python3
"""Replace one existing standalone StremThru container, preserving its configuration.

Run on the Docker host. Default is read-only. --apply pulls the fork image,
backs up the stopped container's data, retains the old container, and recreates
the named container with its original configuration and a PikPak direct redirect.
"""
import argparse
import datetime
import http.client
import json
import os
from pathlib import Path
import posixpath
import socket
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request

IMAGE = "ghcr.io/hsp1020/stremthru:latest"
NAME = "stremthru"
PROXY_KEY = "STREMTHRU_STORE_CONTENT_PROXY"


def docker(*args, capture=False):
    return subprocess.run(["docker", *args], check=True, text=True, capture_output=capture).stdout


def inspect(name):
    return json.loads(docker("container", "inspect", name, capture=True))[0]


def env_map(env):
    return dict(item.split("=", 1) for item in env if "=" in item)


def direct_proxy_env(env):
    result = list(env or [])
    old = env_map(result).get(PROXY_KEY, "*:true")
    values = [value.strip() for value in old.replace(";", ",").split(",") if value.strip()]
    values = [value for value in values if value.split(":", 1)[0].strip().lower() != "pikpak"]
    values.append("pikpak:false")
    result = [item for item in result if not item.startswith(PROXY_KEY + "=")]
    return result + [PROXY_KEY + "=" + ",".join(values)]


def replacement_config(old, image):
    # Docker's inspect Config contains the exact effective Entrypoint/Cmd, env,
    # labels, user, hostname, healthcheck, and declared volumes.
    config = dict(old["Config"])
    config["Image"] = image
    config["Env"] = direct_proxy_env(config.get("Env", []))
    host = dict(old["HostConfig"])
    if host.get("AutoRemove"):
        raise RuntimeError("AutoRemove containers cannot be safely kept for rollback")
    mounts = list(host.get("Mounts") or [])
    binds = list(host.get("Binds") or [])
    explicit = {m.get("Target") for m in mounts}
    explicit.update(b.split(":")[1] for b in binds if ":" in b)
    # A Dockerfile VOLUME may have created an anonymous volume. Reattach it
    # explicitly so a new empty volume never replaces the existing database.
    for mount in old.get("Mounts", []):
        target = mount["Destination"]
        if target in explicit:
            continue
        if mount["Type"] == "volume":
            source = mount.get("Name")
            if not source:
                raise RuntimeError("Cannot identify existing Docker volume")
            mounts.append({"Type":"volume","Source":source,"Target":target,"ReadOnly":not mount["RW"]})
        elif mount["Type"] == "bind":
            mounts.append({"Type":"bind","Source":mount["Source"],"Target":target,"ReadOnly":not mount["RW"]})
        elif mount["Type"] == "tmpfs":
            continue
        else:
            raise RuntimeError("Unsupported existing mount type: " + mount["Type"])
    host["Mounts"] = mounts
    config["HostConfig"] = host
    endpoints = {}
    for name, network in old.get("NetworkSettings", {}).get("Networks", {}).items():
        endpoint = {}
        for key in ("IPAMConfig", "Aliases", "Links", "DriverOpts"):
            if network.get(key):
                endpoint[key] = network[key]
        if endpoint.get("IPAMConfig"):
            raise RuntimeError("Static IPAM requires a separate migration plan; no changes made")
        if "Aliases" in endpoint:
            endpoint["Aliases"] = [
                alias for alias in endpoint["Aliases"] if alias not in (old["Id"], old["Id"][:12])
            ]
        endpoints[name] = endpoint
    if endpoints:
        config["NetworkingConfig"] = {"EndpointsConfig": endpoints}
    return config


class DockerConnection(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.connect("/var/run/docker.sock")


def create_container(config):
    conn = DockerConnection("localhost", timeout=60)
    try:
        conn.request("POST", "/v1.44/containers/create?name=" + urllib.parse.quote(NAME),
                     body=json.dumps(config), headers={"Content-Type": "application/json"})
        response = conn.getresponse()
        data = json.loads(response.read())
        if response.status != 201 or not data.get("Id"):
            # Server messages may contain private paths or values: do not print them.
            raise RuntimeError(f"Docker create failed (HTTP {response.status})")
        return data["Id"]
    finally:
        conn.close()


def status_code(url):
    try:
        with urllib.request.urlopen(url, timeout=8) as response:
            return response.status
    except urllib.error.HTTPError as response:
        return response.code
    except (OSError, urllib.error.URLError):
        return None


def wait_ready(url, baseline):
    for _ in range(25):
        state = inspect(NAME)["State"]
        if not state.get("Running"):
            return False
        health = state.get("Health", {}).get("Status")
        if health == "unhealthy":
            return False
        if health != "starting" and status_code(url) == baseline:
            return True
        time.sleep(2)
    return False


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--apply", action="store_true", help="Actually replace the existing container")
    p.add_argument("--image", default=IMAGE, help="Published fork image, defaults to latest")
    p.add_argument("--url", required=True, help="Existing HTTPS Traefik URL for readiness check")
    args = p.parse_args()
    url = args.url
    if urllib.parse.urlparse(url).scheme != "https":
        raise RuntimeError("Use the existing HTTPS Traefik URL")
    old = inspect(NAME)
    if old["Name"] != "/" + NAME:
        raise RuntimeError("Unexpected container")
    if not old["State"].get("Running"):
        raise RuntimeError("Existing container must be running before migration")
    if old["Config"].get("Labels", {}).get("com.docker.compose.project"):
        raise RuntimeError("Compose-managed container: use its compose file rather than this script")
    environment = env_map(old["Config"].get("Env", []))
    database = environment.get("STREMTHRU_DATABASE_URI", "")
    if database and not database.startswith("sqlite:"):
        raise RuntimeError("External database detected. Back it up and migrate separately.")
    candidate = replacement_config(old, args.image)
    print("Existing image:", old["Config"]["Image"])
    print("Networks:", ", ".join(old.get("NetworkSettings", {}).get("Networks", {})))
    print("Mounts:", len(old.get("Mounts", [])))
    print("PikPak proxy: disabled; existing other store settings preserved")
    if not args.apply:
        print("Dry run only; no container or cron change. Run again with --apply to deploy.")
        return

    baseline = status_code(url)
    if baseline is None or baseline >= 500 or baseline == 404:
        raise RuntimeError("Existing public domain is not responding normally; no changes made")
    docker("pull", args.image)
    timestamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%d-%H%M%S")
    backup = Path("/var/tmp") / ("stremthru-backup-" + timestamp)
    backup.mkdir(mode=0o700)
    inspect_file = backup / "inspect.json"
    with os.fdopen(os.open(inspect_file, os.O_CREAT | os.O_WRONLY | os.O_EXCL, 0o600), "w") as stream:
        json.dump(old, stream, indent=2)
    old_name = NAME + "-previous-" + timestamp
    data_path = environment.get("STREMTHRU_DATA_DIR") or "./data"
    if not data_path.startswith("/"):
        data_path = posixpath.normpath(posixpath.join(old["Config"].get("WorkingDir") or "/", data_path))
    new_id = None
    renamed = False
    try:
        docker("stop", "--time", "30", NAME)
        # Copy the consistent, stopped data directory. Keep both this backup and
        # the previous container; never delete the original volume.
        docker("cp", NAME + ":" + data_path, str(backup / "data"))
        docker("rename", NAME, old_name)
        renamed = True
        new_id = create_container(candidate)
        docker("start", new_id)
        if not wait_ready(url, baseline):
            raise RuntimeError("New container or Traefik endpoint failed readiness check")
    except BaseException:
        if new_id:
            subprocess.run(["docker", "rm", "-f", new_id], check=False)
        if renamed:
            docker("rename", old_name, NAME)
        docker("start", NAME)
        print("Previous container restarted. Data snapshot:", backup)
        print("If database schema changed, stop it and restore the snapshot before resuming requests.")
        raise
    print("Deployment ready:", url)
    print("Previous container retained:", old_name)
    print("Configuration and database backup:", backup)
    print("Verify playback and direct CDN Range requests on your device before deleting the previous container.")


if __name__ == "__main__":
    main()
