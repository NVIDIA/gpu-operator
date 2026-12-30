#!/bin/bash

if [[ "${SKIP_UPDATE}" == "true" ]]; then
    echo "Skipping update: SKIP_UPDATE=${SKIP_UPDATE}"
    exit 0
fi

SCRIPT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )" && pwd )"
source ${SCRIPT_DIR}/.definitions.sh

source ${SCRIPT_DIR}/checks.sh

NVIDIA_DRIVER_NAME="${NVIDIA_DRIVER_NAME:-e2e-driver}"
DEFAULT_NVIDIA_DRIVER_NAME="${DEFAULT_NVIDIA_DRIVER_NAME:-e2e-default-driver}"
DUPLICATE_DEFAULT_NVIDIA_DRIVER_NAME="${DUPLICATE_DEFAULT_NVIDIA_DRIVER_NAME:-e2e-duplicate-default-driver}"
SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME="${SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME:-e2e-selector-conflict-driver}"
SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME="${SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME:-e2e-selector-conflict-overlap-driver}"
SELECTOR_CONFLICT_LABEL="${SELECTOR_CONFLICT_LABEL:-e2e.nvidia.com/nvidiadriver-selector-conflict}"

get_default_nvidiadriver_name() {
    kubectl get nvidiadriver -o json --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" |
        jq -r '.items[] | select(.spec.default == true) | .metadata.name' | head -n 1
}

get_default_nvidiadriver_count() {
    kubectl get nvidiadriver -o json --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" |
        jq '[.items[] | select(.spec.default == true)] | length'
}

create_nvidiadriver_from() {
    local source_name=$1
    local target_name=$2
    local default_driver=${3:-false}

    kubectl get nvidiadriver/"${source_name}" -o json | jq --arg name "${target_name}" --argjson default_driver "${default_driver}" '
        {
            apiVersion: .apiVersion,
            kind: .kind,
            metadata: {
                name: $name
            },
            spec: (.spec + {default: $default_driver})
        }
    ' | kubectl apply -f -
}

create_selector_conflict_nvidiadriver() {
    local driver_name=$1

    kubectl get nvidiadriver/"${DEFAULT_NVIDIA_DRIVER_NAME}" -o json |
        jq --arg name "${driver_name}" --arg selector_key "${SELECTOR_CONFLICT_LABEL}" '
            {
                apiVersion: .apiVersion,
                kind: .kind,
                metadata: {name: $name},
                spec: (.spec + {default: false, nodeSelector: {($selector_key): "enabled"}})
            }
        ' | kubectl apply -f -
}

unset_default_driver() {
    local driver_name=$1

    kubectl patch nvidiadriver/"${driver_name}" --type='merge' -p='{"spec":{"default":false}}'
}

set_default_driver() {
    local driver_name=$1

    kubectl patch nvidiadriver/"${driver_name}" --type='merge' -p='{"spec":{"default":true}}'
}

wait_for_default_nvidiadriver() {
    local expected_name=$1
    local deadline=$((SECONDS + 120))

    echo "Waiting for NVIDIADriver/${expected_name} to be the only default"
    while :; do
        default_count=$(get_default_nvidiadriver_count)
        default_name=$(get_default_nvidiadriver_name)
        if [[ "${default_count}" -eq 1 && "${default_name}" == "${expected_name}" ]]; then
            echo "NVIDIADriver/${expected_name} is the only default"
            break
        fi

        if (( SECONDS > deadline )); then
            echo "timeout reached waiting for NVIDIADriver/${expected_name} to be the only default"
            kubectl get nvidiadriver --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" || true
            exit 1
        fi

        sleep 5
    done
}

test_arbitrary_name_default_nvidiadriver() {
    local current_default
    current_default=$(get_default_nvidiadriver_name)
    if [[ -z "${current_default}" ]]; then
        echo "default NVIDIADriver not found"
        kubectl get nvidiadriver --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" || true
        exit 1
    fi

    if [[ "${current_default}" == "${DEFAULT_NVIDIA_DRIVER_NAME}" ]]; then
        wait_for_default_nvidiadriver "${DEFAULT_NVIDIA_DRIVER_NAME}"
        return
    fi

    echo "Moving default field from NVIDIADriver/${current_default} to NVIDIADriver/${DEFAULT_NVIDIA_DRIVER_NAME}"
    unset_default_driver "${current_default}"
    if ! create_nvidiadriver_from "${current_default}" "${DEFAULT_NVIDIA_DRIVER_NAME}" true; then
        echo "failed to create NVIDIADriver/${DEFAULT_NVIDIA_DRIVER_NAME}; restoring NVIDIADriver/${current_default} default field before failing"
        set_default_driver "${current_default}"
        exit 1
    fi
    kubectl delete nvidiadriver/"${current_default}"
    wait_for_default_nvidiadriver "${DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_owner "${DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_daemonsets "${DEFAULT_NVIDIA_DRIVER_NAME}"
}

create_nvidiadriver() {
    local default_name
    default_name=$(get_default_nvidiadriver_name)
    if [[ -z "${default_name}" ]]; then
        echo "default NVIDIADriver not found"
        kubectl get nvidiadriver --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" || true
        exit 1
    fi

    echo "Creating user-defined NVIDIADriver/${NVIDIA_DRIVER_NAME} from NVIDIADriver/${default_name}"
    create_nvidiadriver_from "${default_name}" "${NVIDIA_DRIVER_NAME}" false
}

wait_for_nvidiadriver_owner() {
    local driver_name=$1
    local deadline=$((SECONDS + 60 * 15))
    local gpu_node_count=""
    local node_count=""
    local owned_count

    echo "Waiting for the GPU node(s) to be owned by NVIDIADriver/${driver_name}"

    while :; do
        if [[ "${gpu_node_count:-0}" -le 0 ]]; then
            if node_count=$(kubectl_count get node -l nvidia.com/gpu.present=true --no-headers); then
                if (( node_count > 0 )); then
                    gpu_node_count="${node_count}"
                fi
            else
                api_unreachable "counting the GPU nodes"
            fi
        fi

        if owned_count=$(kubectl_count get nodes -l "nvidia.com/gpu.present=true,nvidia.com/gpu-operator.driver.owner=${driver_name}" --no-headers); then
            if [[ "${gpu_node_count:-0}" -gt 0 ]] && [[ "${owned_count}" -eq "${gpu_node_count}" ]]; then
                echo "All GPU nodes are owned by NVIDIADriver/${driver_name}"
                break
            fi
        else
            api_unreachable "counting the nodes owned by NVIDIADriver/${driver_name}"
        fi

        if (( SECONDS > deadline )); then
            echo "timeout reached waiting for NVIDIADriver/${driver_name} ownership"
            kubectl get nodes -l nvidia.com/gpu.present=true -o json --request-timeout="${KUBECTL_LOG_TIMEOUT}" |
                jq -r '.items[] | [.metadata.name, (.metadata.labels["nvidia.com/gpu-operator.driver.owner"] // "-")] | @tsv' || true
            exit 1
        fi

        echo "NVIDIADriver/${driver_name} owns ${owned_count:-unknown}/${gpu_node_count:-unknown} GPU node(s)"
        sleep 5
    done
}

get_nvidiadriver_daemonsets() {
    local driver_name=$1
    kubectl get daemonset -l "app.kubernetes.io/component=nvidia-driver" -n "$TEST_NAMESPACE" -o json --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" |
        jq --arg driver_name "${driver_name}" '.items | map(select(.spec.template.spec.nodeSelector["nvidia.com/gpu-operator.driver.owner"] == $driver_name))'
}

wait_for_nvidiadriver_daemonsets() {
    local driver_name=$1
    local deadline=$((SECONDS + 60 * 15))

    echo "Waiting for daemonsets owned by NVIDIADriver/${driver_name}"
    while :; do
        daemonset_count=$(get_nvidiadriver_daemonsets "${driver_name}" | jq length)
        if [[ "${daemonset_count}" -gt 0 ]]; then
            echo "Found ${daemonset_count} daemonset(s) owned by NVIDIADriver/${driver_name}"
            break
        fi

        if (( SECONDS > deadline )); then
            echo "timeout reached waiting for daemonsets owned by NVIDIADriver/${driver_name}"
            kubectl get daemonset -l "app.kubernetes.io/component=nvidia-driver" -n "$TEST_NAMESPACE" -o yaml --request-timeout="${KUBECTL_LOG_TIMEOUT}" || true
            exit 1
        fi

        sleep 5
    done
}

test_driver_image_updates() {
    kubectl patch nvidiadriver/"${NVIDIA_DRIVER_NAME}" --type='json' -p='[{"op": "replace", "path": "/spec/version", "value": '"$TARGET_DRIVER_VERSION"'}]'
    if [ "$?" -ne 0 ]; then
        echo "cannot update driver image with version $TARGET_DRIVER_VERSION for driver-daemonset"
        exit 1
    fi

    local deadline=$((SECONDS + 120))
    while :; do
        if get_nvidiadriver_daemonsets "${NVIDIA_DRIVER_NAME}" | jq -e --arg version "${TARGET_DRIVER_VERSION}" 'length > 0 and all(.[]; .spec.template.spec.containers[0].image | contains($version))' >/dev/null; then
            break
        fi

        if (( SECONDS > deadline )); then
            echo "Image update failed for driver daemonset to version $TARGET_DRIVER_VERSION"
            get_nvidiadriver_daemonsets "${NVIDIA_DRIVER_NAME}" || true
            exit 1
        fi

        sleep 5
    done
    echo "driver daemonset image updated successfully to version $TARGET_DRIVER_VERSION"

    kubectl delete pod -l "app.kubernetes.io/component=nvidia-driver" -n "$TEST_NAMESPACE"

    wait_for_driver_upgrade_done
    
    echo "ensuring that the new driver pods with version $TARGET_DRIVER_VERSION come up successfully"

    check_nvidia_driver_pods_ready

    return 0
}

test_custom_labels_override() {
  if ! kubectl patch nvidiadriver/"${NVIDIA_DRIVER_NAME}" --type='json' -p='[{"op": "add", "path": "/spec/labels", "value": {"cloudprovider": "aws", "platform": "kubernetes"}}]';
  then
    echo "cannot update the labels of the NVIDIADriver resource"
    exit 1
  fi

  echo "Waiting for DaemonSet pod template to be updated with new labels..."
  local deadline=$((SECONDS + 120))
  while :; do
    if get_nvidiadriver_daemonsets "${NVIDIA_DRIVER_NAME}" | jq -e 'length > 0 and all(.[]; .spec.template.metadata.labels.cloudprovider == "aws" and .spec.template.metadata.labels.platform == "kubernetes")' >/dev/null; then
      break
    fi

    if (( SECONDS > deadline )); then
      echo "timeout reached waiting for DaemonSet pod template labels"
      get_nvidiadriver_daemonsets "${NVIDIA_DRIVER_NAME}" || true
      exit 1
    fi

    sleep 5
  done

  # Delete driver pod to force recreation with updated labels. Existing pods are not automatically restarted due to the DaemonSet's 'OnDelete` updateStrategy.
  echo "Deleting driver pod to trigger recreation with updated labels..."
  kubectl delete pod -l "app.kubernetes.io/component=nvidia-driver" -n "$TEST_NAMESPACE"

  wait_for_driver_upgrade_done

  check_nvidia_driver_pods_ready

  echo "checking nvidia-driver-daemonset labels"
  if ! labeled_pod_count=$(kubectl_count get pods -n "$TEST_NAMESPACE" -l "app.kubernetes.io/component=nvidia-driver,cloudprovider=aws,platform=kubernetes" --no-headers); then
    echo "cannot count the labelled NVIDIADriver/${NVIDIA_DRIVER_NAME} pods"
    exit 1
  fi
  if ! gpu_node_count=$(kubectl_count get node -l nvidia.com/gpu.present=true --no-headers); then
    echo "cannot count the GPU nodes"
    exit 1
  fi
  if [[ "${gpu_node_count}" -eq 0 ]]; then
    echo "no GPU nodes found while verifying NVIDIADriver/${NVIDIA_DRIVER_NAME} labels"
    exit 1
  fi
  if [[ "${labeled_pod_count}" -ne "${gpu_node_count}" ]]; then
    echo "Custom labels are missing from one or more NVIDIADriver/${NVIDIA_DRIVER_NAME} pods"
    kubectl get pods -n "$TEST_NAMESPACE" -l "app.kubernetes.io/component=nvidia-driver" --show-labels --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" || true
    exit 1
  fi
}

assert_nvidiadriver_owner_count() {
    local driver_name=$1
    local gpu_node_count
    local owned_count

    if ! gpu_node_count=$(kubectl_count get node -l nvidia.com/gpu.present=true --no-headers); then
        echo "cannot count the GPU nodes"
        exit 1
    fi
    if ! owned_count=$(kubectl_count get nodes -l "nvidia.com/gpu.present=true,nvidia.com/gpu-operator.driver.owner=${driver_name}" --no-headers); then
        echo "cannot count the nodes owned by NVIDIADriver/${driver_name}"
        exit 1
    fi
    if [[ "${gpu_node_count}" -eq 0 ]]; then
        echo "no GPU nodes found while checking NVIDIADriver/${driver_name} ownership"
        exit 1
    fi
    if [[ "${owned_count}" -ne "${gpu_node_count}" ]]; then
        echo "Expected ${gpu_node_count} GPU node(s) to remain owned by NVIDIADriver/${driver_name}, found ${owned_count}"
        kubectl get nodes -l nvidia.com/gpu.present=true -o json --request-timeout="${KUBECTL_LOG_TIMEOUT}" |
            jq -r '.items[] | [.metadata.name, (.metadata.labels["nvidia.com/gpu-operator.driver.owner"] // "-")] | @tsv' || true
        exit 1
    fi
}

wait_for_nvidiadriver_condition_message() {
    local driver_name=$1
    local message=$2
    local deadline=$((SECONDS + 120))

    echo "Waiting for NVIDIADriver/${driver_name} status message to contain: ${message}"
    while :; do
        if kubectl get nvidiadriver/"${driver_name}" -o json --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" | jq -e --arg message "${message}" '
            (.status.state // "") == "notReady" and
            ([.status.conditions[]?.message // ""] | any(contains($message)))
        ' >/dev/null; then
            break
        fi

        if (( SECONDS > deadline )); then
            echo "timeout reached waiting for NVIDIADriver/${driver_name} status message"
            kubectl get nvidiadriver/"${driver_name}" -o yaml --request-timeout="${KUBECTL_LOG_TIMEOUT}" || true
            exit 1
        fi

        sleep 5
    done
}

wait_for_nvidiadriver_ready() {
    local driver_name=$1
    local deadline=$((SECONDS + 120))

    echo "Waiting for NVIDIADriver/${driver_name} to report Ready"
    while :; do
        if kubectl get nvidiadriver/"${driver_name}" -o json --request-timeout="${KUBECTL_REQUEST_TIMEOUT}" | jq -e '
            (.status.state // "") == "ready" and
            ([.status.conditions[]? | select(.type == "Ready" and .status == "True")] | length > 0) and
            ([.status.conditions[]? | select(.type == "Error" and .status == "True")] | length == 0)
        ' >/dev/null; then
            break
        fi

        if (( SECONDS > deadline )); then
            echo "timeout reached waiting for NVIDIADriver/${driver_name} to report Ready"
            kubectl get nvidiadriver/"${driver_name}" -o yaml --request-timeout="${KUBECTL_LOG_TIMEOUT}" || true
            exit 1
        fi

        sleep 5
    done
}

test_removed_default_field_conflict_preserves_owners() {
    echo "Testing that clearing the default field makes the CR a normal conflicting NVIDIADriver"
    unset_default_driver "${DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_condition_message "${NVIDIA_DRIVER_NAME}" "multiple NVIDIADrivers match the same node"
    wait_for_nvidiadriver_condition_message "${DEFAULT_NVIDIA_DRIVER_NAME}" "multiple NVIDIADrivers match the same node"
    assert_nvidiadriver_owner_count "${NVIDIA_DRIVER_NAME}"
    set_default_driver "${DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_default_nvidiadriver "${DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_owner "${NVIDIA_DRIVER_NAME}"
}

test_multiple_default_drivers_are_not_ready() {
    echo "Testing that multiple default NVIDIADrivers report a reconciliation failure"
    create_nvidiadriver_from "${DEFAULT_NVIDIA_DRIVER_NAME}" "${DUPLICATE_DEFAULT_NVIDIA_DRIVER_NAME}" true
    wait_for_nvidiadriver_condition_message "${DEFAULT_NVIDIA_DRIVER_NAME}" "multiple default NVIDIADrivers found"
    wait_for_nvidiadriver_condition_message "${DUPLICATE_DEFAULT_NVIDIA_DRIVER_NAME}" "multiple default NVIDIADrivers found"
    assert_nvidiadriver_owner_count "${NVIDIA_DRIVER_NAME}"

    kubectl delete nvidiadriver/"${DUPLICATE_DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_default_nvidiadriver "${DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_ready "${DEFAULT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_owner "${NVIDIA_DRIVER_NAME}"
}

test_selector_label_conflict_status_on_single_gpu_node() {
    local gpu_nodes node gpu_node_count

    mapfile -t gpu_nodes < <(kubectl get nodes -l nvidia.com/gpu.present=true -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
    gpu_node_count=${#gpu_nodes[@]}
    if [[ "${gpu_node_count}" -ne 1 ]]; then
        echo "Skipping selector-label conflict status test: expected exactly one GPU node, found ${gpu_node_count}"
        kubectl get nodes -l nvidia.com/gpu.present=true -o wide
        return 0
    fi
    node="${gpu_nodes[0]}"

    echo "Testing selector-label conflict status on GPU node ${node}"
    kubectl label node "${node}" "${SELECTOR_CONFLICT_LABEL}-" >/dev/null 2>&1 || true
    kubectl delete nvidiadriver/"${SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME}" --ignore-not-found >/dev/null 2>&1 || true
    kubectl delete nvidiadriver/"${SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME}" --ignore-not-found >/dev/null 2>&1 || true

    wait_for_nvidiadriver_owner "${DEFAULT_NVIDIA_DRIVER_NAME}"
    create_selector_conflict_nvidiadriver "${SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME}"
    create_selector_conflict_nvidiadriver "${SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_ready "${SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_ready "${SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME}"
    kubectl label node "${node}" "${SELECTOR_CONFLICT_LABEL}=enabled" --overwrite
    wait_for_nvidiadriver_condition_message "${SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME}" "multiple NVIDIADrivers match the same node"
    wait_for_nvidiadriver_condition_message "${SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME}" "multiple NVIDIADrivers match the same node"
    assert_nvidiadriver_owner_count "${DEFAULT_NVIDIA_DRIVER_NAME}"
    kubectl label node "${node}" "${SELECTOR_CONFLICT_LABEL}-"
    wait_for_nvidiadriver_ready "${SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME}"
    wait_for_nvidiadriver_ready "${SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME}"
    kubectl delete nvidiadriver/"${SELECTOR_CONFLICT_NVIDIA_DRIVER_NAME}"
    kubectl delete nvidiadriver/"${SELECTOR_CONFLICT_OVERLAP_NVIDIA_DRIVER_NAME}"
}

test_arbitrary_name_default_nvidiadriver
test_selector_label_conflict_status_on_single_gpu_node
create_nvidiadriver
wait_for_nvidiadriver_owner "${NVIDIA_DRIVER_NAME}"
wait_for_nvidiadriver_daemonsets "${NVIDIA_DRIVER_NAME}"
check_nvidia_driver_pods_ready
test_driver_image_updates
test_custom_labels_override
test_removed_default_field_conflict_preserves_owners
test_multiple_default_drivers_are_not_ready
