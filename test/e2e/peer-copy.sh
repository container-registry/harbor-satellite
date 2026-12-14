#!/bin/sh
set -eu

compose() {
    docker compose -f test/e2e/docker/docker-compose.yml \
        -f test/e2e/docker/docker-compose.peer-copy.yml "$@"
}

show_logs_on_failure() {
    status=$?
    if [ "$status" -ne 0 ]; then
        compose ps -a >&2 || true
        compose logs --tail 40 satellite-a satellite-b byo-registry peer-copy-destination >&2 || true
    fi
    exit "$status"
}
trap show_logs_on_failure EXIT

token_from_json() {
    sed -n 's/.*"token":"\([^"]*\)".*/\1/p'
}

gc_post() {
    curl -fsS --max-time 30 -H "Authorization: Bearer $gc_token" \
        -H 'Content-Type: application/json' -d "$2" "$GC_URL/api/$1"
}

create_config() {
    gc_post configs "$(cat <<EOF
{
  "config_name": "$1",
  "registry": "$HARBOR_INTERNAL_URL",
  "config": {
    "app_config": {
      "ground_control_url": "http://gc:8080",
      "use_unsecure": true,
      "state_replication_interval": "@every 00h00m05s",
      "register_satellite_interval": "@every 00h00m05s",
      "bring_own_registry": true,
      "local_registry": {"url": "$2"},
      "peer_distribution": ${3:-null}
    }
  }
}
EOF
)" >/dev/null
}

register() {
    response=$(gc_post satellites "{\"name\":\"$1\",\"groups\":[\"$SATELLITE_GROUP\"],\"config_name\":\"$2\"}")
    token=$(printf '%s\n' "$response" | token_from_json)
    if [ -z "$token" ]; then
        echo "Ground Control returned no token for $1" >&2
        return 1
    fi
    printf '%s\n' "$token"
}

manifest_head() {
    registry=$1
    shift
    # The Satellite runtime image already has curl and can resolve registry DNS.
    compose exec -T satellite-a curl -sS --max-time 3 --head \
        -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' \
        "http://$registry:5000/v2/$IMAGE_REPOSITORY/manifests/latest" "$@"
}

wait_until() {
    for _ in $(seq 1 60); do
        if "$@"; then
            return
        fi
        sleep 2
    done
    return 1
}

wait_for_digest() {
    wait_until read_digest "$1" || {
        echo "Timed out waiting for $IMAGE_REPOSITORY:latest in $1" >&2
        return 1
    }
}

read_digest() {
    headers=$(manifest_head "$1" --fail 2>/dev/null) || return 1
    digest=$(printf '%s\n' "$headers" | tr -d '\r' | awk 'tolower($1) == "docker-content-digest:" {print $2}')
    case "$digest" in
        sha256:*) printf '%s\n' "$digest" ;;
        *) return 1 ;;
    esac
}

assert_missing() {
    status=$(manifest_head peer-copy-destination -o /dev/null -w '%{http_code}')
    if [ "$status" != 404 ]; then
        echo "Expected a manifest 404 from B's registry, got $status" >&2
        return 1
    fi
}

reset_destination() {
    compose stop satellite-b peer-copy-destination
    compose up -d --wait --wait-timeout 30 peer-copy-destination
    assert_missing
}

has_saved_state() {
    compose exec -T satellite-b grep -Fq "$source_digest" state.json 2>/dev/null &&
        compose exec -T satellite-b grep -Fq 'peer-copy-site' config.json 2>/dev/null
}

offline_attempt_failed() {
    compose logs --no-color satellite-b | grep -Fq "no complete peer graph for $IMAGE_REPOSITORY:latest while Harbor is unreachable"
}

echo "Registering two satellites with Ground Control"
response=$(curl -fsS --max-time 30 -H 'Content-Type: application/json' \
    -d "{\"username\":\"$GC_ADMIN_USER\",\"password\":\"$GC_ADMIN_PASSWORD\"}" "$GC_URL/login")
gc_token=$(printf '%s\n' "$response" | token_from_json)
test -n "$gc_token"

artifact=$(curl -fsS --max-time 30 -u "$HARBOR_ADMIN_USER:$HARBOR_ADMIN_PASSWORD" \
    "$HARBOR_API/projects/$HARBOR_PROJECT/repositories/alpine/artifacts/latest")
harbor_digest=$(printf '%s\n' "$artifact" | grep -o '"digest":"sha256:[0-9a-f]*"' | head -1 | cut -d'"' -f4)
test -n "$harbor_digest"
gc_post groups/sync "{
    \"group\": \"$SATELLITE_GROUP\",
    \"registry\": \"$HARBOR_INTERNAL_URL\",
    \"artifacts\": [{\"repository\": \"$IMAGE_REPOSITORY\", \"tag\": [\"latest\"], \"digest\": \"$harbor_digest\"}]
}" >/dev/null

create_config peer-copy-a http://byo-registry:5000
create_config peer-copy-b http://peer-copy-destination:5000 '{
    "enabled": true,
    "reachout_sats": "group",
    "local_groups": ["peer-copy-site"],
    "static_peers": [
        {"id": "satellite-a", "url": "http://byo-registry:5000", "groups": ["peer-copy-site"]}
    ]
}'
PEER_COPY_TOKEN_A=$(register satellite-a peer-copy-a)
PEER_COPY_TOKEN_B=$(register satellite-b peer-copy-b)
export PEER_COPY_TOKEN_A PEER_COPY_TOKEN_B

compose up -d --wait --wait-timeout 30 byo-registry peer-copy-destination
compose up -d satellite-a
source_digest=$(wait_for_digest byo-registry)
test "$source_digest" = "$harbor_digest"
echo "Satellite A replicated $IMAGE_REPOSITORY:latest at $source_digest"

compose up -d satellite-b
online_digest=$(wait_for_digest peer-copy-destination)
test "$source_digest" = "$online_digest"
wait_until has_saved_state || {
    echo "Satellite B did not persist its replication state and peer config" >&2
    exit 1
}

echo "Stopping Harbor and Ground Control and clearing B's registry"
compose stop gc jobservice core registryctl registry
reset_destination
compose up -d --force-recreate satellite-b
offline_digest=$(wait_for_digest peer-copy-destination)
if [ "$offline_digest" != "$source_digest" ]; then
    echo "Offline copy digest mismatch: expected $source_digest, got $offline_digest" >&2
    exit 1
fi
echo "Satellite B copied $offline_digest from A's registry while Harbor was down"

echo "Removing the shared group from B and clearing its registry again"
reset_destination
compose run --rm -T --no-deps --entrypoint sh satellite-b -ec '
    # Satellite writes indented JSON. Keep the peer groups intact.
    sed -i "/\"local_groups\": \[/,/\]/s/\"peer-copy-site\"/\"isolated-site\"/" config.json
    grep -Fq "\"isolated-site\"" config.json
'
compose up -d --force-recreate satellite-b

# Wait for an offline replication attempt to complete before checking the 404.
wait_until offline_attempt_failed || {
    echo "Timed out waiting for B to report that no eligible peer could fill the image" >&2
    exit 1
}
assert_missing
test "$(wait_for_digest byo-registry)" = "$source_digest"
echo "Satellite B did not copy the image without a shared peer group"
