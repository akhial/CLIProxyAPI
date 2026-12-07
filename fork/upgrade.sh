#!/usr/bin/env bash
# Atomic production upgrade: swap the backend image (and optionally the
# management UI), health-check, and roll back automatically on any failure.
#
# Usage: fork/upgrade.sh --image <tag> [--ui <management.html>] [--set <path>=<value>]... [--check]
#   --set     set a config.yaml value by dotted path (e.g. oauth.providers.antigravity.refresh-mode=lazy);
#             repeatable, not for secrets. Staged, verified and rolled back with the image.
#   --check   preflight + staging only; changes nothing.
# Overridable for rehearsals: PROD, CONTAINER, BASE, PUBLIC. See fork/PLAYBOOK.md.
set -Eeuo pipefail

PROD=${PROD:-/srv/work/cliproxyapi}
CONTAINER=${CONTAINER:-cli-proxy-api}
BASE=${BASE:-http://127.0.0.1:8317}
PUBLIC=${PUBLIC:-https://baghdad.komodo-spectrum.ts.net:8317}
NEW_IMAGE=''
UI_FILE=''
SETS=()
CHECK_ONLY=0
FORK_DIR=$(dirname "$(realpath "$0")")
while (($#)); do
  case $1 in
    --image) NEW_IMAGE=$2; shift 2 ;;
    --ui) UI_FILE=$(realpath "$2"); shift 2 ;;
    --set) SETS+=("$2"); shift 2 ;;
    --check) CHECK_ONLY=1; shift ;;
    *) echo "unknown argument: $1" >&2; exit 64 ;;
  esac
done
[[ -n $NEW_IMAGE ]] || { echo "usage: upgrade.sh --image <tag> [--ui <file>] [--set <path>=<value>]... [--check]" >&2; exit 64; }

TS=$(date -u +%Y%m%dT%H%M%SZ)
BACKUP=$PROD/backups/pre-upgrade-$TS
LOG=$(mktemp)
log() { printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$LOG"; }
die() {
  log "ABORT: $*"
  exit 1
}

cd "$PROD"
STAGED=(compose.yaml.upgrade-new static/management.html.upgrade-new config/config.yaml.upgrade-new)
trap 'rm -f "${STAGED[@]}"' EXIT

# ---------------------------------------------------------------- preflight
log "preflight"
for f in compose.yaml config/config.yaml static/management.html credentials.txt; do
  [[ -f $f ]] || die "missing $PROD/$f"
done
IMAGE_RE='^([[:space:]]+)image:[[:space:]]*(.+)$'
[[ $(grep -Ec "$IMAGE_RE" compose.yaml) == 1 ]] || die "compose.yaml must have exactly one image line"
CURRENT_IMAGE=$(sed -nE "s/$IMAGE_RE/\\2/p" compose.yaml)
[[ $CURRENT_IMAGE != "$NEW_IMAGE" ]] || die "$NEW_IMAGE is already configured"
NEW_IMAGE_ID=$(docker image inspect -f '{{.Id}}' "$NEW_IMAGE") || die "image $NEW_IMAGE not found"
if [[ -n $UI_FILE ]]; then
  [[ -s $UI_FILE ]] || die "UI file $UI_FILE missing or empty"
  UI_SHA=$(sha256sum "$UI_FILE" | cut -d' ' -f1)
  # Only a build-release.sh UI may ship: it reports <ui-tag>-akhial.<ui sha>, and that
  # sha is the release name's last part. A hand-built file carries anything else.
  UI_COMMIT=${NEW_IMAGE##*.}
  [[ $UI_COMMIT =~ ^[0-9a-f]{7}$ ]] || die "$NEW_IMAGE does not end in a UI commit; use a build-release.sh release"
  grep -Eq "v[0-9]+\.[0-9]+\.[0-9]+-akhial\.$UI_COMMIT[^0-9a-zA-Z+._-]" "$UI_FILE" ||
    die "UI file does not report version <tag>-akhial.$UI_COMMIT; deploy the management.html from build-release.sh"
fi

MGMT_KEY=$(sed -n 's/^Management key: //p' credentials.txt)
[[ -n $MGMT_KEY ]] || die "could not read the management key from credentials.txt"
api_ok() { curl -fsS -o /dev/null --max-time 10 -H "Authorization: Bearer $API_KEY" "$BASE/v1/models"; }
mgmt() { curl -fsS --max-time 10 -H "Authorization: Bearer $MGMT_KEY" "$BASE/v8/management/$1"; }
# Client key for the health checks: $API_KEY, else credentials.txt's "API key:" line, else
# the first of access.api-keys (clients have personal keys since the shared one was revoked).
API_KEY=${API_KEY:-$(sed -n 's/^API key: //p' credentials.txt)}
if [[ -z $API_KEY ]]; then
  API_KEY=$(mgmt config | python3 -c 'import json,sys
keys = (json.load(sys.stdin).get("access") or {}).get("api-keys") or [""]
print(keys[0] if isinstance(keys[0], str) else "")') || die "could not read a client API key from the management API"
fi
[[ -n $API_KEY ]] || die "no client API key: set API_KEY or add an \"API key:\" line to credentials.txt"
api_ok || die "current deployment is not healthy; refusing to upgrade on top of it"
STRATEGY=$(mgmt config | python3 -c 'import json,sys; print(json.load(sys.stdin).get("routing",{}).get("strategy",""))') ||
  die "could not read the routing strategy"
log "current: $CURRENT_IMAGE (strategy ${STRATEGY:-default}); target: $NEW_IMAGE"

# ---------------------------------------------------------------- stage
cp -p compose.yaml compose.yaml.upgrade-new
sed -E -i "s#$IMAGE_RE#\\1image: $NEW_IMAGE#" compose.yaml.upgrade-new
[[ $(diff compose.yaml compose.yaml.upgrade-new | grep -c '^[<>]') == 2 ]] || die "compose diff is not a single image change"
docker compose -f compose.yaml.upgrade-new config -q || die "staged compose.yaml is invalid"
if [[ -n $UI_FILE ]]; then
  install -m 0644 "$UI_FILE" static/management.html.upgrade-new
  [[ $(sha256sum static/management.html.upgrade-new | cut -d' ' -f1) == "$UI_SHA" ]] || die "staged UI corrupt"
fi
if ((${#SETS[@]})); then
  cp -p config/config.yaml config/config.yaml.upgrade-new
  python3 -I "$FORK_DIR/config-set.py" config/config.yaml config/config.yaml.upgrade-new "${SETS[@]}" ||
    die "could not stage the config change"
  log "config change staged: ${SETS[*]}"
fi
log "staged files validated"
if [[ $CHECK_ONLY == 1 ]]; then
  log "check only: no changes made"
  exit 0
fi

mkdir -m 700 -p "$BACKUP"
cp -p compose.yaml config/config.yaml static/management.html "$BACKUP/"
log "backup in $BACKUP"

# ---------------------------------------------------------------- swap + verify
healthy() {
  local i page logs
  for i in $(seq 1 30); do
    [[ $(docker inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null) == true ]] && api_ok && break
    sleep 2
  done
  api_ok || { log "API not answering"; return 1; }
  [[ $(docker inspect -f '{{.Image}}' "$CONTAINER") == "$NEW_IMAGE_ID" ]] || { log "wrong image running"; return 1; }
  page=$(curl -fsS --max-time 10 "$BASE/management.html" | sha256sum | cut -d' ' -f1) || { log "UI not served"; return 1; }
  if [[ -n $UI_FILE && $page != "$UI_SHA" ]]; then
    log "served UI differs from $UI_FILE"
    return 1
  fi
  mgmt quota/history 2>/dev/null | python3 -c 'import json,sys; assert json.load(sys.stdin)["enabled"] is True' 2>/dev/null ||
    { log "quota history endpoint not working"; return 1; }
  mgmt config 2>/dev/null | python3 -c "import json,sys; assert json.load(sys.stdin).get('routing',{}).get('strategy','') == '$STRATEGY'" 2>/dev/null ||
    { log "routing strategy changed"; return 1; }
  local set
  for set in "${SETS[@]}"; do
    # The value is a YAML scalar; an empty one ("" or null) may be omitted from the config.
    mgmt config 2>/dev/null | python3 -c 'import json,sys,yaml
path, _, want = sys.argv[1].partition("=")
node = json.load(sys.stdin)
for key in path.strip().split("."):
    node = node.get(key) if isinstance(node, dict) else None
want = want.strip()
parsed = yaml.safe_load(want) if want else None
if parsed in ("", None):
    assert node in ("", None)
else:
    assert node == parsed or str(node).lower() == want.lower()' "$set" 2>/dev/null ||
      { log "config value not in effect: ${set%%=*}"; return 1; }
  done
  logs=$(docker logs "$CONTAINER" 2>&1)
  [[ $logs == *'quota history: recording'* ]] || { log "collector did not start"; return 1; }
}

rollback() {
  log "ROLLING BACK to $CURRENT_IMAGE"
  set +e
  trap - ERR
  docker compose stop
  cp -p "$BACKUP/compose.yaml" compose.yaml
  cp -p "$BACKUP/config.yaml" config/config.yaml
  cp -p "$BACKUP/management.html" static/management.html
  docker compose up -d --pull never
  local i
  for i in $(seq 1 30); do
    api_ok && break
    sleep 2
  done
  if api_ok; then log "rolled back; previous deployment is healthy"; else log "ROLLBACK STARTED BUT API NOT ANSWERING"; fi
  cp "$LOG" "$BACKUP/upgrade.log"
  exit 1
}

log "stopping $CONTAINER"
docker compose stop || die "could not stop the container (nothing changed)"
trap rollback ERR
mv -f compose.yaml.upgrade-new compose.yaml
[[ -z $UI_FILE ]] || mv -f static/management.html.upgrade-new static/management.html
((${#SETS[@]} == 0)) || mv -f config/config.yaml.upgrade-new config/config.yaml
log "starting $NEW_IMAGE"
docker compose up -d --pull never
healthy || rollback
trap - ERR

if curl -fsS -o /dev/null --max-time 15 -H "Authorization: Bearer $API_KEY" "$PUBLIC/v1/models"; then
  log "tailnet HTTPS OK"
else
  log "WARNING: tailnet HTTPS check failed (local checks passed)"
fi
log "upgraded to $NEW_IMAGE; backup in $BACKUP"
cp "$LOG" "$BACKUP/upgrade.log"
