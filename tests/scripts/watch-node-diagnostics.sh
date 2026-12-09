#!/bin/bash
# Records GPU node state while the Ginkgo e2e suite runs, to diagnose a driver-validation
# init container that keeps failing after the driver pod restarts. Runs as root on the node
# and stops when the file "${OUTPUT_DIR}/.stop" appears.
set -u

if [[ $# -ne 3 ]]; then
    echo "Usage: $0 OUTPUT_DIR NAMESPACE KUBECONFIG" >&2
    exit 1
fi
OUTPUT_DIR="${1}"
NAMESPACE="${2}"
export KUBECONFIG="${3}"

umask 022
mkdir -p "${OUTPUT_DIR}/pod-logs" "${OUTPUT_DIR}/stuck-driver-validation"
TIMELINE="${OUTPUT_DIR}/timeline.log"
STARTED_AT=$(date -u '+%Y-%m-%d %H:%M:%S')
# The validator runs nvidia-smi silently, so a dump is taken once a driver-validation
# container has been retrying for this long, and again every REDUMP_SECONDS while it stays stuck.
STUCK_AFTER_SECONDS=120
REDUMP_SECONDS=300

timestamp() { date -u '+%H:%M:%S.%3N'; }
log() { echo "$(timestamp) $*" >> "${TIMELINE}"; }

nvidia_module_count() { lsmod | grep -c '^nvidia' || true; }
driver_ready_file_state() { [[ -e /run/nvidia/validations/.driver-ctr-ready ]] && echo present || echo absent; }
# The major:minor of the mount tells one driver container's overlay from the next one.
driver_root_mount_device() {
    awk '$5 == "/run/nvidia/driver" { device = $3 } END { print (device == "" ? "unmounted" : device) }' /proc/self/mountinfo
}

dump_driver_validation_container() {
    local container_id="${1}" pod_name="${2}" container_pid="${3}" age_seconds="${4}"
    local dump_file
    dump_file="${OUTPUT_DIR}/stuck-driver-validation/$(date -u +%H%M%S)_${pod_name}_${container_id:0:12}.txt"
    {
        echo "driver-validation container ${container_id} in pod ${pod_name}, pid ${container_pid}, running for ${age_seconds}s"
        echo
        echo "== host: /run/nvidia/driver mount and nvidia-smi"
        grep ' /run/nvidia/driver ' /proc/self/mountinfo || echo "not mounted on the host"
        stat -c '%n dev=%d inode=%i modified=%y' /run/nvidia/driver /run/nvidia/driver/usr/bin/nvidia-smi 2>&1
        echo
        echo "== container: /run/nvidia/driver mount, as the container sees it"
        grep ' /run/nvidia/driver' "/proc/${container_pid}/mountinfo" || echo "no /run/nvidia/driver mount in the container"
        stat -c '%n dev=%d inode=%i modified=%y' "/proc/${container_pid}/root/run/nvidia/driver" \
            "/proc/${container_pid}/root/run/nvidia/driver/usr/bin/nvidia-smi" 2>&1
        ls -la "/proc/${container_pid}/root/run/nvidia/driver/" 2>&1
        echo
        echo "== container: validations directory"
        ls -la "/proc/${container_pid}/root/run/nvidia/validations/" 2>&1
        echo
        echo "== container: NVIDIA device nodes under /dev and under the driver root"
        ls -la "/proc/${container_pid}/root/dev/"nvidia* "/proc/${container_pid}/root/run/nvidia/driver/dev/"nvidia* 2>&1
        echo
        echo "== container: nvidia-smi the way the validator runs it, with output shown"
        # shellcheck disable=SC2016 # the script is expanded by the container's shell
        timeout 60 crictl exec "${container_id}" sh -c '
            library=$(ls /run/nvidia/driver/usr/lib64/libnvidia-ml.so.1 /run/nvidia/driver/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1 2>/dev/null | head -1)
            echo "libnvidia-ml: ${library:-not found}"
            LD_PRELOAD="${library}" /run/nvidia/driver/usr/bin/nvidia-smi
            echo "nvidia-smi exit code $?"' 2>&1
        echo
        echo "== host: nvidia-smi through the current driver root"
        timeout 60 chroot /run/nvidia/driver nvidia-smi 2>&1
        echo "host nvidia-smi exit code $?"
        echo
        echo "== host: kernel modules, device nodes, driver version"
        lsmod | grep '^nvidia'
        ls -la /dev/nvidia* 2>&1
        cat /proc/driver/nvidia/version 2>&1
        echo
        echo "== pod description"
        kubectl describe pod -n "${NAMESPACE}" "${pod_name}" 2>&1
    } > "${dump_file}" 2>&1
    log "saved diagnostics for driver-validation in ${pod_name} (running ${age_seconds}s) to $(basename "${dump_file}")"
}

check_driver_validation_containers() {
    local container_id pod_name container_pid started_at age_seconds now
    now=$(date +%s)
    for container_id in $(crictl ps --state running --name '^driver-validation$' -q 2>/dev/null); do
        pod_name=$(crictl inspect -o go-template --template '{{index .status.labels "io.kubernetes.pod.name"}}' "${container_id}" 2>/dev/null)
        container_pid=$(crictl inspect -o go-template --template '{{.info.pid}}' "${container_id}" 2>/dev/null)
        started_at=$(crictl inspect -o go-template --template '{{.status.startedAt}}' "${container_id}" 2>/dev/null)
        [[ -n "${container_pid}" && -n "${started_at}" ]] || continue
        age_seconds=$(( now - $(date -d "${started_at}" +%s) ))
        (( age_seconds >= STUCK_AFTER_SECONDS )) || continue
        local last_dump_variable="last_dump_${container_id:0:12}"
        if (( now - ${!last_dump_variable:-0} >= REDUMP_SECONDS )); then
            printf -v "${last_dump_variable}" '%s' "${now}"
            dump_driver_validation_container "${container_id}" "${pod_name}" "${container_pid}" "${age_seconds}"
        fi
    done
}

# kubelet deletes a restarted container's earlier log, so copy them while the pods exist.
copy_pod_logs() {
    local pod_log_dir
    for pod_log_dir in /var/log/pods/"${NAMESPACE}"_*; do
        [[ -d "${pod_log_dir}" ]] && cp -a "${pod_log_dir}" "${OUTPUT_DIR}/pod-logs/" 2>/dev/null
    done
}

record_pod_changes() {
    local pods
    pods=$(kubectl get pods -n "${NAMESPACE}" --no-headers \
        -o custom-columns='NAME:.metadata.name,READY:.status.containerStatuses[*].ready,PHASE:.status.phase,INIT:.status.initContainerStatuses[*].state' 2>/dev/null \
        | sed -E 's/map\[running:map\[startedAt:[^]]*\]\]/running/g; s/map\[terminated:map\[[^]]*\]\]/terminated/g; s/map\[waiting:map\[[^]]*\]\]/waiting/g')
    if [[ "${pods}" != "${previous_pods:-}" ]]; then
        printf '%s pods in %s:\n    %s\n' "$(timestamp)" "${NAMESPACE}" "${pods//$'\n'/$'\n'    }" >> "${TIMELINE}"
        previous_pods="${pods}"
    fi
}

finish() {
    log "stopping"
    copy_pod_logs
    kill "${dmesg_pid}" 2>/dev/null
    journalctl --no-pager -u kubelet --since "${STARTED_AT}" > "${OUTPUT_DIR}/kubelet.log" 2>&1
    journalctl --no-pager -u containerd --since "${STARTED_AT}" > "${OUTPUT_DIR}/containerd.log" 2>&1
    chmod -R a+rX "${OUTPUT_DIR}"
}

dmesg --follow --time-format iso > "${OUTPUT_DIR}/dmesg.log" 2>&1 &
dmesg_pid=$!
trap finish EXIT

log "started; recording NVIDIA modules, the driver ready file and the /run/nvidia/driver mount"
previous_node_state=""
iteration=0
until [[ -e "${OUTPUT_DIR}/.stop" ]]; do
    node_state="nvidia_modules=$(nvidia_module_count) driver_ready_file=$(driver_ready_file_state) driver_root_mount=$(driver_root_mount_device)"
    if [[ "${node_state}" != "${previous_node_state}" ]]; then
        log "${node_state}"
        previous_node_state="${node_state}"
    fi
    if (( iteration % 20 == 0 )); then
        record_pod_changes
        check_driver_validation_containers
        copy_pod_logs
    fi
    iteration=$(( iteration + 1 ))
    sleep 0.5
done
