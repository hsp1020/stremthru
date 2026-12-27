#!/usr/bin/env bash
# Run once as the existing VPS Docker user, not root.
set -euo pipefail
umask 077
repo=hsp1020/stremthru
workflow=stremthru-deploy.yml
image=ghcr.io/hsp1020/stremthru:latest
host="${1:?Usage: bash setup-vps-autodeploy.sh <SSH host> <HTTPS health URL> [SSH port]}"
health_url="${2:?Specify the existing HTTPS StremThru URL}"
port="${3:-$(awk '{print $4}' <<< "${SSH_CONNECTION:-}")}"
port="${port:-22}"
user="$(id -un)"
[[ "$(id -u)" != 0 ]] || { echo "Run as your normal VPS user (not sudo)."; exit 1; }
[[ "$host" =~ ^[A-Za-z0-9][A-Za-z0-9.-]*$ && "$user" =~ ^[a-z_][a-z0-9_-]*$ && "$port" =~ ^[0-9]{1,5}$ ]]
(( 10#$port >= 1 && 10#$port <= 65535 ))
[[ "$health_url" =~ ^https://[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]{1,5})?/?$ ]] || { echo "Use the existing HTTPS root URL."; exit 1; }
for cmd in gh docker ssh-keygen curl python3 flock sudo; do command -v "$cmd" >/dev/null || { echo "Missing $cmd"; exit 1; }; done
[[ "$(docker inspect -f '{{.Config.Image}}' stremthru)" == "$image" ]] || { echo "Not the expected fork container; no changes."; exit 1; }
[[ "$(docker inspect -f '{{.State.Running}}' stremthru)" == true ]] || { echo "StremThru is not running."; exit 1; }
status="$(curl -sS --max-time 8 -o /dev/null -w '%{http_code}' "$health_url")"
[[ "$status" =~ ^[234][0-9]{2}$ && "$status" != 404 ]] || { echo "The current HTTPS endpoint is not healthy."; exit 1; }
if ! gh auth status --hostname github.com >/dev/null 2>&1; then
    gh auth login --hostname github.com --git-protocol https --web
fi
[[ "$(gh api "repos/$repo" --jq '.permissions.admin')" == true ]] || { echo "GitHub CLI must be authenticated as the repository administrator."; exit 1; }
gh workflow view "$workflow" --repo "$repo" >/dev/null
# Use the stable REST API: older Ubuntu GitHub CLI builds lack "gh variable".
set_auto_deploy() {
    local value="$1" name=STREMTHRU_AUTO_DEPLOY
    local endpoint="repos/$repo/actions/variables"
    if gh api "$endpoint/$name" >/dev/null 2>&1; then
        gh api --method PATCH "$endpoint/$name" -f name="$name" -f value="$value" >/dev/null
    else
        gh api --method POST "$endpoint" -f name="$name" -f value="$value" >/dev/null
    fi
    [[ "$(gh api "$endpoint/$name" --jq '.value')" == "$value" ]]
}
set_auto_deploy false

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
ssh-keygen -q -t ed25519 -N '' -C stremthru-github-actions-deploy -f "$tmp/key"
# Pin the VPS's locally installed host key. Never trust an unauthenticated ssh-keyscan.
hostkey="$(awk '{print $1" "$2}' /etc/ssh/ssh_host_ed25519_key.pub)"
[[ "$hostkey" =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+$ ]]
known_host="$host"
if (( 10#$port != 22 )); then known_host="[$host]:$port"; fi
printf '%s %s\n' "$known_host" "$hostkey" > "$tmp/known_hosts"

cat > "$tmp/forced-command" <<'DEPLOY'
#!/usr/bin/env bash
set -euo pipefail
umask 077
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
command="${SSH_ORIGINAL_COMMAND:-}"
[[ "$command" =~ ^deploy\ ([0-9a-f]{40})$ ]] || { echo "Only a StremThru release deployment is authorized."; exit 1; }
want="${BASH_REMATCH[1]}"
image=ghcr.io/hsp1020/stremthru:latest
url="$(cat /etc/stremthru-ci-health-url)"
mkdir -p "$HOME/.cache/stremthru-ci"
exec 9>"$HOME/.cache/stremthru-ci/deploy.lock"
flock -w 120 9
[[ "$(docker inspect -f '{{.Config.Image}}' stremthru)" == "$image" ]] || { echo "Unexpected container image; no changes."; exit 1; }
[[ "$(docker inspect -f '{{.State.Running}}' stremthru)" == true ]]
baseline="$(curl -sS --max-time 8 -o /dev/null -w '%{http_code}' "$url")"
[[ "$baseline" =~ ^[234][0-9]{2}$ && "$baseline" != 404 ]] || { echo "Existing HTTPS route not healthy; no changes."; exit 1; }
# Pull once, then have Watchtower use that already-pulled local image.
docker pull "$image"
candidate="$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image")"
[[ "$candidate" == "$want" ]] || { echo "Published image revision changed; this deployment did not touch the container."; exit 1; }
candidate_id="$(docker image inspect -f '{{.Id}}' "$image")"
current_id="$(docker inspect -f '{{.Image}}' stremthru)"
if [[ "$current_id" != "$candidate_id" ]]; then
    # Reuse the existing one-shot Watchtower name to avoid another Watchtower
    # instance taking over while the daily aiostreams2 cron is active.
    for _ in {1..30}; do
        if ! docker container inspect watchtower_task >/dev/null 2>&1; then break; fi
        sleep 2
    done
    if docker container inspect watchtower_task >/dev/null 2>&1; then
        echo "Existing Watchtower job is still running; no changes."
        exit 1
    fi
    docker run --rm --name watchtower_task -v /var/run/docker.sock:/var/run/docker.sock \
        -e DOCKER_API_VERSION=1.44 containrrr/watchtower:latest \
        --cleanup --run-once --no-pull --stop-timeout 30s stremthru
else
    echo "Requested image is already running; no restart."
fi
for _ in {1..30}; do
    running="$(docker inspect -f '{{.State.Running}}' stremthru 2>/dev/null || true)"
    current_id="$(docker inspect -f '{{.Image}}' stremthru 2>/dev/null || true)"
    status="$(curl -sS --max-time 5 -o /dev/null -w '%{http_code}' "$url" 2>/dev/null || true)"
    if [[ "$running" == true && "$current_id" == "$candidate_id" && "$status" == "$baseline" ]]; then
        echo "Deployment verified: $want"
        exit 0
    fi
    sleep 2
done
echo "Deployment health or image verification failed. Inspect stremthru before taking further action."
exit 1
DEPLOY
printf '%s\n' "$health_url" > "$tmp/health-url"
sudo install -d -m 0755 /usr/local/libexec
sudo install -o root -g root -m 0755 "$tmp/forced-command" /usr/local/libexec/stremthru-ci-deploy
sudo install -o root -g root -m 0644 "$tmp/health-url" /etc/stremthru-ci-health-url

# Replace only this dedicated deployment key; preserve every existing login key.
mkdir -p "$HOME/.ssh"
chmod 700 "$HOME/.ssh"
keys="$HOME/.ssh/authorized_keys"
[[ ! -L "$keys" ]] || { echo "authorized_keys is a symlink; configure the restricted key manually."; exit 1; }
new_keys="$(mktemp "$HOME/.ssh/authorized_keys.stremthru.XXXXXX")"
if [[ -f "$keys" ]]; then
    awk '$NF != "stremthru-github-actions-deploy"' "$keys" > "$new_keys"
fi
printf 'restrict,command="/usr/local/libexec/stremthru-ci-deploy" %s\n' "$(cat "$tmp/key.pub")" >> "$new_keys"
chmod 600 "$new_keys"
mv "$new_keys" "$keys"
printf '%s' "$host" | gh secret set STREMTHRU_DEPLOY_HOST --repo "$repo"
printf '%s' "$port" | gh secret set STREMTHRU_DEPLOY_PORT --repo "$repo"
printf '%s' "$user" | gh secret set STREMTHRU_DEPLOY_USER --repo "$repo"
gh secret set STREMTHRU_DEPLOY_KEY --repo "$repo" < "$tmp/key"
gh secret set STREMTHRU_DEPLOY_KNOWN_HOST --repo "$repo" < "$tmp/known_hosts"
rm -f "$tmp/key"
echo "Restricted deploy key installed. Testing the published image via GitHub Actions..."
verification="setup-$(date +%s)-$$"
gh workflow run "$workflow" --repo "$repo" --ref main -f verification="$verification"
run_id=""
for _ in {1..20}; do
    run_id="$(gh api "repos/$repo/actions/workflows/$workflow/runs?event=workflow_dispatch&branch=main&per_page=20" --jq ".workflow_runs[] | select(.display_title == \"VPS deployment $verification\") | .id" | head -n1)"
    [[ -z "$run_id" ]] || break
    sleep 3
done
[[ -n "$run_id" ]] || { echo "Could not locate setup verification. Automatic deploy remains disabled; cron unchanged."; exit 1; }
echo "Verification: https://github.com/$repo/actions/runs/$run_id"
conclusion=""
for _ in {1..120}; do
    conclusion="$(gh api "repos/$repo/actions/runs/$run_id" --jq '.conclusion // empty')"
    [[ -z "$conclusion" ]] || break
    sleep 5
done
[[ "$conclusion" == success ]] || { echo "Setup verification failed or timed out; cron unchanged, automatic deploy disabled."; exit 1; }
[[ "$(gh api "repos/$repo/actions/runs/$run_id/jobs" --jq '.jobs[] | select(.name=="deploy") | .conclusion')" == success ]] || { echo "SSH deployment was not verified; automatic deploy remains disabled."; exit 1; }
set_auto_deploy true
# Only after confirmed SSH deployment, remove stremthru from the user's known
# Watchtower cron line, keeping aiostreams2 and everything else unchanged.
python3 - <<'PY'
import pathlib, re, subprocess, sys
old = subprocess.run(["crontab", "-l"], text=True, capture_output=True)
if old.returncode:
    print("Could not read user crontab; no cron changes made.")
    sys.exit(0)
lines = old.stdout.splitlines(keepends=True)
changed = 0
for index, line in enumerate(lines):
    if not line.lstrip().startswith("#") and "containrrr/watchtower:latest" in line and "--run-once" in line:
        new = re.sub(r"(?<!\S)stremthru(?=\s+aiostreams2\s*$)\s+", "", line)
        if new != line:
            lines[index] = new
            changed += 1
            if index and lines[index-1].lstrip().startswith("# stremthru, aiostreams2:"):
                lines[index-1] = lines[index-1].replace("stremthru, aiostreams2:", "aiostreams2:", 1)
if changed == 1:
    backup = pathlib.Path.home() / ".cache/stremthru-ci"
    backup.mkdir(parents=True, exist_ok=True, mode=0o700)
    import time
    p = backup / f"crontab.before-{int(time.time())}"
    p.write_text(old.stdout)
    p.chmod(0o600)
    subprocess.run(["crontab", "-"], input="".join(lines), text=True, check=True)
    print("Daily aiostreams2 cron preserved; stremthru removed from that cron.")
else:
    print("No unique matching stremthru watchtower cron line; cron unchanged.")
PY
echo "Automatic VPS deployment enabled. No recurring checks or new Docker build are required."
