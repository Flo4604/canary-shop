#!/usr/bin/env bash
set -euo pipefail

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
export TEST_STATE="$scratch"
export UNKEY_ROOT_KEY=test-root UNKEY_BASE_URL=https://api.unkey-canary.com
mkdir "$scratch/bin"
cat > "$scratch/bin/curl" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
output=''
while (( $# )); do
  case "$1" in
    --output) output="$2"; shift 2 ;;
    *) url="$1"; shift ;;
  esac
done
if [[ "$url" == https://shop.example/healthz ]]; then
  echo '{"code":"ALIVE"}'
  exit 0
fi
body="$(cat)"
operation="${url##*/}"
jq -nc --arg op "$operation" --argjson body "$body" '{op:$op,body:$body}' >> "$TEST_STATE/calls"
response='{"data":{}}'
status=200
case "$operation" in
  apps.getApp)
    app="$(jq -r .app <<< "$body")"
    response="$(jq -nc --arg id "$app-current" '{data:{currentDeploymentId:$id}}')" ;;
  deployments.stopDeployment)
    if [[ "$TEST_CASE" == stop-failure ]]; then status=500; else touch "$TEST_STATE/stopped"; fi ;;
  deployments.getDeployment)
    id="$(jq -r .deploymentId <<< "$body")"
    state=ready
    if [[ "$id" == worker-current && -f "$TEST_STATE/stopped" ]]; then state=stopped; fi
    if [[ "$id" == shop-new && "$TEST_CASE" == shop-failure ]]; then state=failed; fi
    response="$(jq -nc --arg state "$state" '{data:{status:$state,domains:["shop.example"]}}')" ;;
  deployments.createDeployment)
    [[ -f "$TEST_STATE/stopped" ]] || { echo 'Deployment started before worker stopped' >&2; exit 1; }
    app="$(jq -r .app <<< "$body")"
    response="$(jq -nc --arg id "$app-new" '{data:{deploymentId:$id}}')" ;;
  environments.updateSettings|environments.setEnvironmentVariables) ;;
  *) echo "Unexpected operation: $operation" >&2; exit 1 ;;
esac
printf '%s' "$response" > "$output"
printf '%s' "$status"
MOCK
chmod +x "$scratch/bin/curl"
export PATH="$scratch/bin:$PATH"

for TEST_CASE in success stop-failure shop-failure; do
  export TEST_CASE
  rm -f "$scratch/stopped"
  : > "$scratch/calls"
  status=0
  bash ./deploy.sh --resume-traffic <<< y > "$scratch/output" 2>&1 || status=$?
  if [[ "$TEST_CASE" == success ]]; then
    [[ "$status" == 0 ]] || { cat "$scratch/output"; exit 1; }
    jq -se '[.[] | select(.op == "deployments.createDeployment") | .body.app] == ["shop","worker"]' "$scratch/calls" >/dev/null
    jq -se 'any(.[]; .op == "environments.updateSettings" and .body.app == "shop" and .body.command == ["/usr/local/bin/canary-shop","serve"])' "$scratch/calls" >/dev/null
    jq -se 'any(.[]; .op == "environments.updateSettings" and .body.app == "worker" and .body.command == ["/usr/local/bin/canary-shop","worker","--interval","3s"])' "$scratch/calls" >/dev/null
    jq -se 'any(.[]; .op == "environments.setEnvironmentVariables" and .body.prune == false and .body.variables == [{key:"SHOP_URL",value:"https://shop.example"}])' "$scratch/calls" >/dev/null
  else
    [[ "$status" != 0 ]]
    jq -se 'all(.[]; .op != "deployments.createDeployment" or .body.app != "worker")' "$scratch/calls" >/dev/null
    if [[ "$TEST_CASE" == stop-failure ]]; then
      jq -se 'all(.[]; .op != "deployments.createDeployment" and .op != "environments.updateSettings")' "$scratch/calls" >/dev/null
    fi
  fi
  echo "PASS: $TEST_CASE"
done
