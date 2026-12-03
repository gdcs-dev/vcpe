#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$repo_root"

unformatted=$(find \
    controlplane/internal/app \
    controlplane/internal/backend/podman \
    controlplane/internal/compose \
    controlplane/internal/hwsim \
    controlplane/internal/manifest \
    controlplane/internal/persist \
    controlplane/internal/plan \
    controlplane/internal/planner \
    controlplane/internal/render \
    controlplane/internal/runtimeinit \
    controlplane/internal/secrets \
    controlplane/internal/state \
    controlplane/internal/types/gateway \
    controlplane/internal/types/genericcontainer \
    -name '*.go' -type f -print0 | xargs -0 gofmt -l)
if [[ -n "$unformatted" ]]; then
    echo "gofmt required:" >&2
    echo "$unformatted" >&2
    exit 1
fi

if ! command -v podman-compose >/dev/null 2>&1; then
    echo 'podman-compose is required to validate generated wireless Compose files' >&2
    exit 1
fi

(
    cd controlplane
    go vet ./internal/hwsim ./internal/backend/podman ./internal/compose ./internal/manifest ./internal/planner ./internal/persist ./internal/render ./internal/runtimeinit/... ./internal/secrets ./internal/state ./internal/types/gateway ./internal/types/genericcontainer ./internal/app
    go test ./internal/compose ./internal/manifest ./internal/plan ./internal/planner ./internal/persist ./internal/render ./internal/runtimeinit/contract ./internal/secrets ./internal/state ./internal/types/gateway ./internal/types/genericcontainer ./internal/app
)

bash -n \
    services/gateway/container/entrypoint.sh \
    services/gateway/container/hostapd-wrapper.sh \
    services/client/bootstrap.sh \
    tests/smoke/controlplane-wireless-fake-manager.sh \
    tests/smoke/controlplane-mesh-roaming-machine.sh \
    tests/smoke/gateway-wireless-entrypoint.sh \
    tests/smoke/gateway-hostapd-wrapper.sh \
    tests/smoke/gateway-vap-container.sh \
    tests/smoke/gateway-wireless-image-content.sh \
    tests/smoke/client-bootstrap.sh \
    tests/smoke/wireless-credential-container-leak.sh \
    tests/smoke/wireless-security-image-capabilities.sh

bash tests/smoke/gateway-wireless-image-content.sh
bash tests/smoke/gateway-hostapd-wrapper.sh
bash tests/smoke/client-bootstrap.sh
bash tests/smoke/controlplane-wireless-fake-manager.sh
bash tests/smoke/wireless-credential-container-leak.sh
bash tests/smoke/wireless-security-image-capabilities.sh
# openspec/ is git-ignored local design notes, so a clean checkout has no
# specs to validate: check them only where they and the CLI are present.
for spec in tri-band-multi-vap-wireless wireless-mesh-backhaul wireless-rf-roaming-scenarios; do
    if [[ -d openspec/specs/$spec ]] && command -v openspec >/dev/null 2>&1; then
        openspec validate "$spec" --strict
    else
        echo "skipping openspec validate $spec: no local openspec/specs/$spec or openspec CLI" >&2
    fi
done
git diff --check

echo 'wireless static checks: ok'