#!/bin/bash
# Scores the chart's workloads as entigo-infralib's static check does, so a pull request learns
# before the version bump in infralib fails. The image and the skipped checks follow
# entigo-infralib-test's scripts/static.sh. Run from the chart directory.
set -euo pipefail

image=zegl/kube-score:v1.20.0
ignore=(container-image-pull-policy container-security-context-readonlyrootfilesystem
    container-security-context-user-group-id deployment-has-poddisruptionbudget
    statefulset-has-servicename pod-probes-identical)
args=()
for check in "${ignore[@]}"; do
    args+=(--ignore-test "$check")
done

fail=0
score() {
    local name=$1
    shift
    if helm template t . "$@" | docker run --rm -i "$image" score "${args[@]}" -; then
        echo "ok: $name"
    else
        echo "FAIL: $name"
        fail=1
    fi
}

score "defaults"
# Every package on, so templates a deployment enables are scored too.
score "every package" --kube-version 1.36.0 \
    --set postgresql.install=true --set postgresqlcluster.install=true \
    --set 'postgresqlcluster.backends[0]=PostgreSQLOCIConfig.oci.database.entigo.com' \
    --set mariadb.install=true --set valkey.install=true --set repository.install=true \
    --set s3bucket.install=true --set kafka.install=true --set rabbitmq.install=true \
    --set zone.install=true --set webaccess.install=true --set webapp.install=true \
    --set cronjob.install=true
exit $fail
