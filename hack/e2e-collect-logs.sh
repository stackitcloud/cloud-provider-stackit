#!/usr/bin/env bash

# Collects CSI driver logs and storage state from the e2e cluster.
# kubetest2 runs this script as --post-test-cmd: after the tests (also when they fail) and before the cluster is torn down.
# kubetest2 prepends KUBETEST2_RUN_DIR to PATH, so the kubectl downloaded by the ginkgo tester is used.

set -o nounset

run_dir="${KUBETEST2_RUN_DIR:?KUBETEST2_RUN_DIR must be set}"
export KUBECONFIG="${KUBECONFIG:-$run_dir/kubeconfig}"
out="${ARTIFACTS:-$run_dir}/csi-logs"
mkdir -p "$out"

echo "> Collecting CSI logs to $out"

kubectl -n kube-system logs deployment/csi-stackit-controllerplugin --all-containers --prefix --timestamps \
  > "$out/csi-stackit-controllerplugin.log" 2>&1

kubectl -n kube-system get pods -l app=csi-stackit-nodeplugin -o name 2>/dev/null | while read -r pod; do
  [[ "$pod" == pod/* ]] || continue
  kubectl -n kube-system logs "$pod" --all-containers --prefix --timestamps > "$out/${pod#pod/}.log" 2>&1
done

kubectl -n kube-system get pods -o wide > "$out/kube-system-pods.txt" 2>&1
kubectl get volumeattachments,pv -o wide > "$out/volumeattachments-pvs.txt" 2>&1
kubectl get volumeattachments,pv -o yaml > "$out/volumeattachments-pvs.yaml" 2>&1
kubectl get events -A --sort-by=.lastTimestamp > "$out/events.txt" 2>&1

# Log collection must never change the result of the e2e run.
exit 0
