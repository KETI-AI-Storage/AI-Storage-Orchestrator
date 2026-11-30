#!/bin/bash

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$SCRIPT_DIR/migration_measurement_lib.sh"

# Configuration Constants
readonly SCRIPT_NAME="AI Migration Performance Validator"
readonly VERSION="1.0.0"
readonly TEST_ID="AI-MIGRATION-$(date +%Y%m%d%H%M%S)"
readonly TEST_NAMESPACE="ai-test-$(date +%s)"
readonly AI_POD_NAME="tensorflow-ai-workload"

# Defaults match the original test; only data-processor can be overridden at run time.
DP_ITERS="${DP_ITERS:-1000000}"
DP_DURATION_SEC="${DP_DURATION_SEC:-90}"
readonly TRAINER_ITERS=4500000
readonly TRAINER_SLEEP_SEC=0.06
readonly DP_SLEEP_SEC=0.22
readonly MONITOR_INTERVAL_SEC=15
readonly CPU_SAMPLE_COUNT=10
readonly CPU_SAMPLE_SLEEP_SEC=1
readonly -a EXPECTED_CONTAINERS=(tensorflow-trainer data-processor model-monitor)
readonly RESULT_ROOT="${RESULT_ROOT:-$SCRIPT_DIR/results}"
readonly RUN_ARTIFACT_DIR="$RESULT_ROOT/$TEST_ID"
# Save the whole console output to full-run.log in the result folder while running (tee)
source "$SCRIPT_DIR/../lib/full-run-log.sh"; frl_start "$RUN_ARTIFACT_DIR" "$@"
readonly NODE_CPU_LOG="$RUN_ARTIFACT_DIR/node-cpu.log"
readonly RUN_EVENT_LOG="$RUN_ARTIFACT_DIR/events.log"
declare -g RUN_DETAIL_LOG="${RUN_DETAIL_LOG:-$RUN_ARTIFACT_DIR/detailed.log}"

# Global variables for measurements
declare -g K8S_MIGRATION_TIME=0
declare -g AI_ORCHESTRATOR_TIME=0
declare -g K8S_CPU_BEFORE=0
declare -g K8S_CPU_AFTER=0
declare -g AI_CPU_BEFORE=0
declare -g AI_CPU_AFTER=0
declare -g K8S_MEMORY_BEFORE=0
declare -g K8S_MEMORY_AFTER=0
declare -g AI_MEMORY_BEFORE=0
declare -g AI_MEMORY_AFTER=0
declare -g K8S_CPU_AFTER_TRAINER="N/A"
declare -g K8S_CPU_AFTER_PROCESSOR="N/A"
declare -g K8S_CPU_AFTER_PROCESSOR_ACTIVE="N/A"
declare -g K8S_CPU_AFTER_PROCESSOR_ACTIVE_SAMPLES=0
declare -g K8S_CPU_AFTER_MONITOR="N/A"
declare -g K8S_CPU_AFTER_COMPONENT_SUM="N/A"
declare -g K8S_CPU_AFTER_METHOD_DIFF="N/A"
declare -g AI_CPU_AFTER_TRAINER="N/A"
declare -g AI_CPU_AFTER_PROCESSOR="N/A"
declare -g AI_CPU_AFTER_PROCESSOR_ACTIVE="N/A"
declare -g AI_CPU_AFTER_PROCESSOR_ACTIVE_SAMPLES=0
declare -g AI_CPU_AFTER_MONITOR="N/A"
declare -g AI_CPU_AFTER_COMPONENT_SUM="N/A"
declare -g AI_CPU_AFTER_METHOD_DIFF="N/A"
declare -g NODE_SAMPLER_PID=""
declare -g PORT_FORWARD_PID=""
declare -g RUN_STARTED_NS=""

# Node migration information  
declare -g SOURCE_NODE=""
declare -g TARGET_NODE=""
declare -g K8S_FINAL_NODE=""
declare -g AI_FINAL_NODE=""

# Nodes chosen by the user (--source-node/--target-node)
declare -g OPT_SOURCE_NODE="${MIG_SOURCE_NODE:-}"
declare -g OPT_TARGET_NODE="${MIG_TARGET_NODE:-}"
pick_default_nodes() {
    if [[ -z "$OPT_SOURCE_NODE" && -z "$OPT_TARGET_NODE" ]]; then
        if kubectl get node gpu-node1 gpu-node2 >/dev/null 2>&1; then
            OPT_SOURCE_NODE=gpu-node1; OPT_TARGET_NODE=gpu-node2
        elif kubectl get node ai-storage-worker-01 ai-storage-master >/dev/null 2>&1; then
            OPT_SOURCE_NODE=ai-storage-worker-01; OPT_TARGET_NODE=ai-storage-master
        fi
    fi
    echo "- Migration nodes: ${OPT_SOURCE_NODE:-auto} -> ${OPT_TARGET_NODE:-auto}"
}

# AI Storage Orchestrator location (override with environment variables)
ORCH_NS="${ORCH_NS:-kube-system}"
ORCH_SVC="${ORCH_SVC:-ai-storage-orchestrator}"
ORCH_PORT="${ORCH_PORT:-8080}"

#==============================================================================
# Utility Functions
#==============================================================================

log_info() {
    echo "- $1"
}

log_success() {
    echo "[OK] $1"
}

log_error() {
    echo "[ERROR] $1"
}

detail_log() {
    [[ -n "${RUN_DETAIL_LOG:-}" ]] || return 0
    printf '%s\n' "$*" >>"$RUN_DETAIL_LOG"
}

integer_millicores() {
    awk -v value="$1" 'BEGIN { printf "%d", value }'
}

print_header() {
    echo "================================================================="
    echo "     AI Container Migration Performance Comparison Tool"
    echo "================================================================="
    echo "Test ID: $TEST_ID"
    echo "Date: $(date '+%Y-%m-%d %H:%M:%S')"
    echo ""
    echo "================================================================="
    echo

    detail_log "WORKLOAD SETTINGS:"
    detail_log "- tensorflow-trainer: iterations=$TRAINER_ITERS duration=unlimited sleep=${TRAINER_SLEEP_SEC}s cpu=900m/3000m"
    detail_log "- data-processor: iterations=$DP_ITERS duration=${DP_DURATION_SEC}s sleep=${DP_SLEEP_SEC}s cpu=500m/2000m"
    detail_log "- model-monitor: iterations=N/A duration=unlimited interval=${MONITOR_INTERVAL_SEC}s cpu=200m/1000m"
}

get_precise_timestamp() {
    date +%s.%N
}

calculate_duration() {
    local start=$1
    local end=$2
    echo "scale=3; $end - $start" | bc -l
}

read_container_cpu_point() {
    local pod_name=$1
    local namespace=$2
    local container=$3
    local raw

    raw=$(kubectl exec -n "$namespace" "$pod_name" -c "$container" -- sh -c '
        usage_usec=$(awk '\''$1 == "usage_usec" { print $2; exit }'\'' /sys/fs/cgroup/cpu.stat) || exit 1
        timestamp_ns=$(date +%s%N) || exit 1
        test -n "$usage_usec" || exit 1
        printf "%s %s\n" "$timestamp_ns" "$usage_usec"
    ' 2>/dev/null) || return 1

    parse_cpu_point "$raw"
}

container_is_inactive() {
    local pod_name=$1
    local namespace=$2
    local container=$3
    local state

    state=$(kubectl get pod "$pod_name" -n "$namespace" -o json 2>/dev/null | jq -r --arg name "$container" '
        if ([.spec.containers[].name] | index($name)) == null then
            "absent"
        else
            ([.status.containerStatuses[]? | select(.name == $name) |
              if .state.terminated then "terminated" elif .state.running then "running" else "waiting" end][0] // "unknown")
        end
    ') || return 1

    [[ "$state" == "absent" || "$state" == "terminated" ]]
}

measure_pod_cpu() {
    local pod_name=$1
    local namespace=$2
    local result_prefix=$3
    local -a pod_samples=()
    declare -A container_samples=()
    declare -A container_state_samples=()
    declare -A container_excluded=()
    declare -A container_inactive=()
    local pod_excluded=0

    echo "# Pod $pod_name: measuring ${#EXPECTED_CONTAINERS[@]} containers " >&2
    detail_log "# Pod $pod_name: measuring ${#EXPECTED_CONTAINERS[@]} logical containers"

    local sample container point timestamp usage second_point second_timestamp second_usage rate
    for ((sample = 1; sample <= CPU_SAMPLE_COUNT; sample += 1)); do
        declare -A first_timestamp=()
        declare -A first_usage=()
        declare -A sample_state=()

        for container in "${EXPECTED_CONTAINERS[@]}"; do
            if point=$(read_container_cpu_point "$pod_name" "$namespace" "$container"); then
                read -r timestamp usage <<<"$point"
                first_timestamp[$container]=$timestamp
                first_usage[$container]=$usage
                sample_state[$container]="measured"
            elif container_is_inactive "$pod_name" "$namespace" "$container"; then
                sample_state[$container]="inactive"
            else
                sample_state[$container]="failed"
                container_excluded[$container]=$(( ${container_excluded[$container]:-0} + 1 ))
                detail_log "# Sample $sample container=$container status=failed phase=first"
            fi
        done

        sleep "$CPU_SAMPLE_SLEEP_SEC"

        local sample_total="0.000"
        local sample_valid=1
        for container in "${EXPECTED_CONTAINERS[@]}"; do
            case ${sample_state[$container]:-failed} in
                inactive)
                    rate="0.000"
                    container_inactive[$container]=$(( ${container_inactive[$container]:-0} + 1 ))
                    ;;
                measured)
                    if second_point=$(read_container_cpu_point "$pod_name" "$namespace" "$container"); then
                        read -r second_timestamp second_usage <<<"$second_point"
                        if ! rate=$(calculate_millicores \
                            "${first_usage[$container]}" "${first_timestamp[$container]}" \
                            "$second_usage" "$second_timestamp"); then
                            sample_state[$container]="failed"
                        fi
                    else
                        sample_state[$container]="failed"
                    fi

                    if [[ ${sample_state[$container]} == "failed" ]]; then
                        sample_valid=0
                        container_excluded[$container]=$(( ${container_excluded[$container]:-0} + 1 ))
                        detail_log "# Sample $sample container=$container status=failed phase=second"
                        continue
                    fi
                    ;;
                *)
                    sample_valid=0
                    continue
                    ;;
            esac

            container_samples[$container]="${container_samples[$container]:-} $rate"
            container_state_samples[$container]="${container_state_samples[$container]:-} ${sample_state[$container]}:$rate"
            sample_total=$(decimal_add "$sample_total" "$rate")
            detail_log "# Sample $sample container=$container state=${sample_state[$container]} cpu=${rate}m"
        done

        if (( sample_valid == 1 )); then
            pod_samples+=("$sample_total")
            detail_log "# Sample $sample precise-total: ${sample_total}m"
            echo "# Sample $sample: $(integer_millicores "$sample_total")m" >&2
        else
            pod_excluded=$((pod_excluded + 1))
            detail_log "# Sample $sample: excluded from Pod total"
            echo "# Sample $sample: excluded" >&2
        fi
    done

    if (( ${#pod_samples[@]} == 0 )); then
        echo "[ERROR] No valid Pod CPU samples for $pod_name" >&2
        return 1
    fi

    local pod_mean component_sum="0.000" component_mean active_mean difference valid_values state_values
    pod_mean=$(calculate_trimmed_mean "${pod_samples[@]}")

    for container in "${EXPECTED_CONTAINERS[@]}"; do
        read -r -a valid_values <<<"${container_samples[$container]:-}"
        if (( ${#valid_values[@]} > 0 )); then
            component_mean=$(calculate_trimmed_mean "${valid_values[@]}")
        else
            component_mean="N/A"
        fi
        printf -v "${result_prefix}_$(tr '[:lower:]-' '[:upper:]_' <<<"$container")" '%s' "$component_mean"
        read -r -a state_values <<<"${container_state_samples[$container]:-}"
        if active_mean=$(calculate_active_trimmed_mean "${state_values[@]}"); then
            :
        else
            active_mean="N/A"
        fi
        printf -v "${result_prefix}_$(tr '[:lower:]-' '[:upper:]_' <<<"$container")_ACTIVE" '%s' "$active_mean"
        printf -v "${result_prefix}_$(tr '[:lower:]-' '[:upper:]_' <<<"$container")_ACTIVE_SAMPLES" '%s' \
            "$(( ${#state_values[@]} - ${container_inactive[$container]:-0} ))"
        if [[ "$component_mean" != "N/A" ]]; then
            component_sum=$(decimal_add "$component_sum" "$component_mean")
        fi
        detail_log "# Container $container: trimmed=${component_mean}m valid=${#valid_values[@]} inactive=${container_inactive[$container]:-0} excluded=${container_excluded[$container]:-0}"
        detail_log "# Container $container: active-trimmed=${active_mean}m active-samples=$(( ${#state_values[@]} - ${container_inactive[$container]:-0} ))"
    done

    difference=$(decimal_subtract "$pod_mean" "$component_sum")
    printf -v "${result_prefix}_CPU" '%s' "$pod_mean"
    printf -v "${result_prefix}_COMPONENT_SUM" '%s' "$component_sum"
    printf -v "${result_prefix}_METHOD_DIFF" '%s' "$difference"
    printf -v "${result_prefix}_VALID_SAMPLES" '%s' "${#pod_samples[@]}"
    printf -v "${result_prefix}_EXCLUDED_SAMPLES" '%s' "$pod_excluded"

    local -a sorted_pod_samples=()
    mapfile -t sorted_pod_samples < <(printf '%s\n' "${pod_samples[@]}" | sort -n)
    echo "# Trimmed average (middle 6 of 10 samples, removed extremes): $(integer_millicores "$pod_mean")m" >&2
    echo "# Range: $(integer_millicores "${sorted_pod_samples[0]}")m (min) ~ $(integer_millicores "${sorted_pod_samples[${#sorted_pod_samples[@]} - 1]}")m (max)" >&2
    detail_log "# Pod trimmed average: ${pod_mean}m valid=${#pod_samples[@]} excluded=$pod_excluded"
    detail_log "# Component trimmed means sum: ${component_sum}m, pod-method difference: ${difference}m"
}

get_memory_usage_bytes() {
    local pod_name=$1
    local namespace=$2
    
    local containers=$(kubectl get pod "$pod_name" -n "$namespace" -o jsonpath='{.spec.containers[*].name}' 2>/dev/null)
    
    if [[ -z "$containers" ]]; then
        echo "N/A"
        return 1
    fi
    
    local container_count=$(echo $containers | wc -w)
    echo "# Pod $pod_name: measuring $container_count containers" >&2
    
    # Read memory usage from cgroup v2
    local total_memory_bytes=0
    local valid_count=0
    for container in $containers; do
        local mem_bytes
        if ! mem_bytes=$(kubectl exec -n "$namespace" "$pod_name" -c "$container" -- cat /sys/fs/cgroup/memory.current 2>/dev/null); then
            echo "# Container $container: unable to read memory" >&2
            continue
        fi
        
        if [[ "$mem_bytes" =~ ^[0-9]+$ && "$mem_bytes" -gt 0 ]]; then
            total_memory_bytes=$((total_memory_bytes + mem_bytes))
            valid_count=$((valid_count + 1))
            local mem_mb=$((mem_bytes / 1048576))
            echo "# Container $container: ${mem_mb}MB" >&2
        else
            echo "# Container $container: unable to read memory" >&2
        fi
    done

    if (( valid_count == 0 )); then
        echo "N/A"
        return 1
    fi
    
    local total_memory_mb=$((total_memory_bytes / 1048576))
    echo "# Total Memory usage: ${total_memory_mb}MB" >&2
    echo "$total_memory_mb"
}

get_actual_pod_name() {
    local namespace=$1
    kubectl get pods -n "$namespace" --no-headers -o custom-columns=":metadata.name" | head -n1
}

wait_for_pod_ready() {
    local pod_name=$1
    local namespace=$2
    local timeout=${3:-300}
    local output_mode=${4:-screen}
    local wait_output
    
    if [[ "$output_mode" == "screen" ]]; then
        echo "Waiting for Pod $pod_name to be ready (timeout: ${timeout}s)..."
    else
        detail_log "Waiting for Pod $pod_name to be ready (timeout: ${timeout}s)..."
    fi
    
    if wait_output=$(kubectl wait --for=condition=Ready pod/"$pod_name" -n "$namespace" --timeout="${timeout}s" 2>&1); then
        if [[ "$output_mode" == "screen" ]]; then
            printf '%s\n' "$wait_output"
            echo "[OK] Pod $pod_name is ready"
        else
            detail_log "$wait_output"
            detail_log "[OK] Pod $pod_name is ready"
        fi
        return 0
    else
        [[ -z "$wait_output" ]] || detail_log "$wait_output"
        echo "[ERROR] Pod $pod_name failed to become ready"
        echo "Pod status:"
        kubectl get pod "$pod_name" -n "$namespace" -o wide 2>/dev/null || echo "Pod not found"
        kubectl describe pod "$pod_name" -n "$namespace" 2>/dev/null | tail -10 || echo "Cannot describe pod"
        return 1
    fi
}

setup_test_environment() {
    echo "- Setting up test environment..."
    
    kubectl create namespace "$TEST_NAMESPACE" --dry-run=client -o yaml | kubectl apply -f - >/dev/null 2>&1
    
    if ! kubectl get svc "$ORCH_SVC" -n "$ORCH_NS" >/dev/null 2>&1; then
        echo "[ERROR] AI Storage Orchestrator service ${ORCH_NS}/${ORCH_SVC} not found."
        echo "  Set ORCH_NS / ORCH_SVC to its location. (No automatic deployment.)"
        exit 1
    fi
}

validate_workload_settings() {
    if [[ ! "$DP_ITERS" =~ ^[1-9][0-9]*$ ]]; then
        echo "[ERROR] DP_ITERS must be a positive integer" >&2
        return 1
    fi
    if [[ ! "$DP_DURATION_SEC" =~ ^[1-9][0-9]*$ ]]; then
        echo "[ERROR] DP_DURATION_SEC must be a positive integer" >&2
        return 1
    fi
}

render_workload_manifest() {
    cat <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $AI_POD_NAME
  namespace: $TEST_NAMESPACE
  labels:
    app: tensorflow-ai-benchmark
    workload-type: ai-training
spec:
${OPT_SOURCE_NODE:+  nodeName: $OPT_SOURCE_NODE
}  containers:
  - name: tensorflow-trainer
    image: tensorflow/tensorflow:2.13.0
    command: ["python", "-c"]
    args:
    - |
      import time
      import sys
      
      print("AI Training Workload - Stable CPU burn for consistent metrics")
      sys.stdout.flush()
      
      # Stable CPU-consuming loop for consistent ~900m CPU usage
      iteration = 0
      while True:
          result = 0
          for i in range($TRAINER_ITERS):
              result += (i * i) % 1000003
          time.sleep($TRAINER_SLEEP_SEC)
          
          iteration += 1
          if iteration % 50 == 0:
              print(f"Training iteration {iteration} completed")
              sys.stdout.flush()
    resources:
      requests:
        cpu: "900m"
        memory: "2Gi"
      limits:
        cpu: "3000m"
        memory: "6Gi"
    env:
    - name: PYTHONUNBUFFERED
      value: "1"
  
  - name: data-processor
    image: tensorflow/tensorflow:2.13.0
    command: ["python", "-c"]
    args:
    - |
      import os
      import time
      import sys
      
      iterations_per_loop = int(os.environ["DP_ITERS"])
      duration_sec = int(os.environ["DP_DURATION_SEC"])

      print(f"Data Processor - Stable CPU burn for {duration_sec}s then complete")
      sys.stdout.flush()
      
      start_time = time.time()
      iteration = 0
      
      while (time.time() - start_time) < duration_sec:
          result = 0
          for i in range(iterations_per_loop):
              result += (i * i) % 500009
          
          time.sleep($DP_SLEEP_SEC)
          
          iteration += 1
          if iteration % 30 == 0:
              print(f"Processing iteration {iteration}, elapsed={int(time.time()-start_time)}s")
              sys.stdout.flush()
      
      print(f"Data processing completed after {iteration} iterations - Container terminated")
      sys.stdout.flush()
    env:
    - name: DP_ITERS
      value: "$DP_ITERS"
    - name: DP_DURATION_SEC
      value: "$DP_DURATION_SEC"
    resources:
      requests:
        cpu: "500m"
        memory: "1Gi"
      limits:
        cpu: "2000m"
        memory: "3Gi"
  
  - name: model-monitor
    image: tensorflow/tensorflow:2.13.0
    command: ["python", "-c"]
    args:
    - |
      import time
      
      print("Model Monitor Started")
      
      while True:
          try:
              print("Monitoring model performance...")
              time.sleep($MONITOR_INTERVAL_SEC)
          except KeyboardInterrupt:
              print("Monitor stopped")
              break
    resources:
      requests:
        cpu: "200m"
        memory: "512Mi"
      limits:
        cpu: "1000m"
        memory: "2Gi"
  
  restartPolicy: Never
EOF
}

deploy_ai_workload() {
    local output_mode=${1:-detail}

    if [[ "$output_mode" == "screen" ]]; then
        echo "- Deploying TensorFlow AI workload..."
    else
        detail_log "- Deploying TensorFlow AI workload on $OPT_SOURCE_NODE..."
    fi
    detail_log "Deployment source node: $OPT_SOURCE_NODE"

    kubectl delete pods --all -n "$TEST_NAMESPACE" --ignore-not-found=true --wait=true >/dev/null 2>&1
    render_workload_manifest | kubectl apply -f - >/dev/null 2>&1
    
    wait_for_pod_ready "$AI_POD_NAME" "$TEST_NAMESPACE" 300 "$output_mode"
}

wait_for_data_processor_completion() {
    local pod_name=$1
    local namespace=$2
    local timeout=$((DP_DURATION_SEC + 180))
    local started
    started=$(date +%s)

    detail_log "Waiting for data-processor completion (timeout: ${timeout}s)..."
    while (( $(date +%s) - started < timeout )); do
        local state exit_code
        state=$(kubectl get pod "$pod_name" -n "$namespace" -o json 2>/dev/null | jq -r '
            [.status.containerStatuses[]? | select(.name == "data-processor") |
             if .state.terminated then "terminated" elif .state.running then "running" else "waiting" end][0] // "unknown"
        ') || state="unknown"
        exit_code=$(kubectl get pod "$pod_name" -n "$namespace" -o json 2>/dev/null | jq -r '
            [.status.containerStatuses[]? | select(.name == "data-processor") | .state.terminated.exitCode][0] // ""
        ') || exit_code=""

        if [[ "$state" == "terminated" && "$exit_code" == "0" ]]; then
            local elapsed=$(( $(date +%s) - started ))
            detail_log "[OK] data-processor completed after ${elapsed}s"
            return 0
        fi
        if [[ "$state" == "terminated" ]]; then
            echo "[ERROR] data-processor terminated with exit code ${exit_code:-unknown}" >&2
            return 1
        fi
        sleep 2
    done

    echo "[ERROR] data-processor did not complete within ${timeout}s" >&2
    return 1
}

prepare_fresh_source_workload() {
    local output_mode=${1:-detail}

    deploy_ai_workload "$output_mode"
    wait_for_data_processor_completion "$AI_POD_NAME" "$TEST_NAMESPACE"
    local node
    node=$(kubectl get pod "$AI_POD_NAME" -n "$TEST_NAMESPACE" -o jsonpath='{.spec.nodeName}')
    if [[ "$node" != "$OPT_SOURCE_NODE" ]]; then
        echo "[ERROR] Workload started on $node instead of $OPT_SOURCE_NODE" >&2
        return 1
    fi
}

#==============================================================================
# Migration Tests
#==============================================================================

resolve_migration_target() {
    local current_node=$1
    if [[ "$current_node" != "$SOURCE_NODE" ]]; then
        echo "[ERROR] Workload is on $current_node instead of the configured source $SOURCE_NODE" >&2
        return 1
    fi
    if [[ -z "$TARGET_NODE" || "$TARGET_NODE" == "$SOURCE_NODE" ]]; then
        echo "[ERROR] A distinct target node is required" >&2
        return 1
    fi
    printf '%s\n' "$TARGET_NODE"
}

test_k8s_native_migration() {
    echo
    echo ""
    echo "TEST 1: Kubernetes Native Migration"
    
    # Get original node information
    local original_node=$(kubectl get pod "$AI_POD_NAME" -n "$TEST_NAMESPACE" -o jsonpath='{.spec.nodeName}')
    SOURCE_NODE="$original_node"
    
    # Get target node (same as AI Orchestrator will use)
    local k8s_target_node="$OPT_TARGET_NODE"
    if [[ -z "$k8s_target_node" ]]; then
        k8s_target_node=$(kubectl get nodes --no-headers | awk -v current="$original_node" '$1 != current && $2 == "Ready" {print $1; exit}')
    fi
    TARGET_NODE="$k8s_target_node"
    
    echo "Original Pod location: $SOURCE_NODE"
    echo "K8s Native Target: $SOURCE_NODE -> $TARGET_NODE"
    
    # Measure pre-migration resources (Paper's cgroup method)
    measure_pod_cpu "$AI_POD_NAME" "$TEST_NAMESPACE" K8S_BEFORE
    K8S_CPU_BEFORE=$K8S_BEFORE_CPU
    K8S_MEMORY_BEFORE=$(get_memory_usage_bytes "$AI_POD_NAME" "$TEST_NAMESPACE")
    
    echo "Pre-migration: CPU $(integer_millicores "$K8S_CPU_BEFORE")m, Memory ${K8S_MEMORY_BEFORE}MB"
    
    # Save pod definition for recreation
    kubectl get pod "$AI_POD_NAME" -n "$TEST_NAMESPACE" -o yaml > "/tmp/original-pod.yaml"
    
    # Start timing and migrate
    local start_time=$(get_precise_timestamp)
    
    echo "Deleting pod..."
    record_step "native-delete-issued"
    kubectl delete pod "$AI_POD_NAME" -n "$TEST_NAMESPACE" --grace-period=5 >/dev/null 2>&1
    record_step "native-delete-returned"
    
    while kubectl get pod "$AI_POD_NAME" -n "$TEST_NAMESPACE" >/dev/null 2>&1; do
        sleep 1
    done
    record_step "native-pod-gone"
    
    echo "Recreating pod on target node: $TARGET_NODE"
    # Clean up metadata
    sed -i '/resourceVersion:/d; /uid:/d; /creationTimestamp:/d; /selfLink:/d; /nodeName:/d' "/tmp/original-pod.yaml"
    
    # Add nodeName to target node for K8s Native migration
    # Insert after "spec:" line
    sed -i "/^spec:/a\\  nodeName: $TARGET_NODE" "/tmp/original-pod.yaml"
    
    kubectl apply -f "/tmp/original-pod.yaml" >/dev/null 2>&1
    record_step "native-recreate-applied"
    
    wait_for_pod_ready "$AI_POD_NAME" "$TEST_NAMESPACE" 300
    
    local end_time=$(get_precise_timestamp)
    record_step "native-ready-observed"
    K8S_MIGRATION_TIME=$(calculate_duration "$start_time" "$end_time")
    record_pod_step_times "$AI_POD_NAME" "$TEST_NAMESPACE" native
    
    sleep 45  # Stabilize metrics (data-processor still running)
    
    measure_pod_cpu "$AI_POD_NAME" "$TEST_NAMESPACE" K8S_AFTER
    K8S_CPU_AFTER=$K8S_AFTER_CPU
    K8S_CPU_AFTER_TRAINER=$K8S_AFTER_TENSORFLOW_TRAINER
    K8S_CPU_AFTER_PROCESSOR=$K8S_AFTER_DATA_PROCESSOR
    K8S_CPU_AFTER_PROCESSOR_ACTIVE=$K8S_AFTER_DATA_PROCESSOR_ACTIVE
    K8S_CPU_AFTER_PROCESSOR_ACTIVE_SAMPLES=$K8S_AFTER_DATA_PROCESSOR_ACTIVE_SAMPLES
    K8S_CPU_AFTER_MONITOR=$K8S_AFTER_MODEL_MONITOR
    K8S_CPU_AFTER_COMPONENT_SUM=$K8S_AFTER_COMPONENT_SUM
    K8S_CPU_AFTER_METHOD_DIFF=$K8S_AFTER_METHOD_DIFF
    K8S_MEMORY_AFTER=$(get_memory_usage_bytes "$AI_POD_NAME" "$TEST_NAMESPACE")
    
    # Get final node location after K8s migration
    K8S_FINAL_NODE=$(kubectl get pod "$AI_POD_NAME" -n "$TEST_NAMESPACE" -o jsonpath='{.spec.nodeName}')
    
    echo "[OK] K8s Migration: ${K8S_MIGRATION_TIME}s"
    echo "Post-migration: CPU $(integer_millicores "$K8S_CPU_AFTER")m, Memory ${K8S_MEMORY_AFTER}MB"
    echo "Final Pod location: $K8S_FINAL_NODE"
}

test_ai_orchestrator_migration() {
    echo
    echo ""
    echo "TEST 2: AI Orchestrator Migration (Optimized)"
    
    # The KETI test does not reuse the Native result; it starts again from the same source.
    local actual_pod_name=$AI_POD_NAME
    if [[ -z "$actual_pod_name" ]]; then
        echo "[ERROR] No pod found in namespace $TEST_NAMESPACE"
        return 1
    fi
    
    echo "Using pod: $actual_pod_name"
    
    measure_pod_cpu "$actual_pod_name" "$TEST_NAMESPACE" AI_BEFORE
    AI_CPU_BEFORE=$AI_BEFORE_CPU
    AI_MEMORY_BEFORE=$(get_memory_usage_bytes "$actual_pod_name" "$TEST_NAMESPACE")
    
    echo "Pre-migration: CPU $(integer_millicores "$AI_CPU_BEFORE")m, Memory ${AI_MEMORY_BEFORE}MB"
    
    local current_node=$(kubectl get pod "$actual_pod_name" -n "$TEST_NAMESPACE" -o jsonpath='{.spec.nodeName}')
    
    local target_node
    target_node=$(resolve_migration_target "$current_node")
    echo "AI Orchestrator Migration: $current_node -> $target_node (same direction as K8s Native)"
    
    if [[ -z "$target_node" ]]; then
        echo "[ERROR] No target node available"
        return 1
    fi
    
    kubectl port-forward -n "$ORCH_NS" "svc/$ORCH_SVC" 8080:"$ORCH_PORT" >/dev/null 2>&1 &
    local pf_pid=$!
    PORT_FORWARD_PID=$pf_pid
    sleep 5
    
    local start_time=$(get_precise_timestamp)
    
    echo "Starting AI migration..."
    record_step "ai-request-sent"
    local migration_response=$(curl -s -X POST http://localhost:8080/api/v1/migrations \
        -H "Content-Type: application/json" \
        -d "{
            \"pod_name\": \"$actual_pod_name\",
            \"pod_namespace\": \"$TEST_NAMESPACE\",
            \"source_node\": \"$current_node\",
            \"target_node\": \"$target_node\",
            \"preserve_pv\": true,
            \"timeout\": 300
        }")
    
    local migration_id=$(echo "$migration_response" | jq -r '.migration_id // empty')
    
    if [[ -z "$migration_id" ]]; then
        echo "[ERROR] Migration failed to start"
        kill $pf_pid 2>/dev/null
        return 1
    fi
    
    # Monitor progress with 330 second timeout (longer than API timeout)
    local monitor_timeout=330
    local elapsed=0
    
    while [[ $elapsed -lt $monitor_timeout ]]; do
        local status_response=$(curl -s "http://localhost:8080/api/v1/migrations/$migration_id" 2>/dev/null)
        local status=$(echo "$status_response" | jq -r '.status // empty' 2>/dev/null)
        
        echo "# [${elapsed}s] Migration status: $status" >&2
        
        case $status in
            "completed") 
                echo "[OK] Migration completed!"
                break 
                ;;
            "failed"|"cancelled")
                echo "[ERROR] Migration $status"
                echo "Response: $status_response" >&2
                kill $pf_pid 2>/dev/null
                return 1
                ;;
            "running"|"pending")
                echo -n "."  # Progress indicator
                sleep 3
                elapsed=$((elapsed + 3))
                ;;
            *) 
                echo "# Unknown status or API unreachable" >&2
                sleep 3
                elapsed=$((elapsed + 3))
                ;;
        esac
    done
    
    if [[ $elapsed -ge $monitor_timeout ]]; then
        echo "[ERROR] Migration timeout after ${monitor_timeout}s"
        kill $pf_pid 2>/dev/null
        return 1
    fi
    
    local end_time=$(get_precise_timestamp)
    record_step "ai-completed-observed"
    AI_ORCHESTRATOR_TIME=$(calculate_duration "$start_time" "$end_time")
    
    kill $pf_pid 2>/dev/null
    PORT_FORWARD_PID=""
    sleep 45  
    
    # Get new pod name after migration
    local migrated_pod_name
    migrated_pod_name=$(kubectl get pods -n "$TEST_NAMESPACE" -o json | jq -r '
        [.items[] |
         select(.metadata.annotations["ai-storage.keti/stage"] == "output") |
         select(.status.phase == "Running") |
         .metadata.name][0] // ""
    ')
    if [[ -z "$migrated_pod_name" ]]; then
        migrated_pod_name=$(get_actual_pod_name "$TEST_NAMESPACE")
    fi
    echo "Measuring post-migration metrics for pod: $migrated_pod_name"
    record_pod_step_times "$migrated_pod_name" "$TEST_NAMESPACE" ai
    
    measure_pod_cpu "$migrated_pod_name" "$TEST_NAMESPACE" AI_AFTER
    AI_CPU_AFTER=$AI_AFTER_CPU
    AI_CPU_AFTER_TRAINER=$AI_AFTER_TENSORFLOW_TRAINER
    AI_CPU_AFTER_PROCESSOR=$AI_AFTER_DATA_PROCESSOR
    AI_CPU_AFTER_PROCESSOR_ACTIVE=$AI_AFTER_DATA_PROCESSOR_ACTIVE
    AI_CPU_AFTER_PROCESSOR_ACTIVE_SAMPLES=$AI_AFTER_DATA_PROCESSOR_ACTIVE_SAMPLES
    AI_CPU_AFTER_MONITOR=$AI_AFTER_MODEL_MONITOR
    AI_CPU_AFTER_COMPONENT_SUM=$AI_AFTER_COMPONENT_SUM
    AI_CPU_AFTER_METHOD_DIFF=$AI_AFTER_METHOD_DIFF
    AI_MEMORY_AFTER=$(get_memory_usage_bytes "$migrated_pod_name" "$TEST_NAMESPACE")
    
    # Get final node location after AI Orchestrator migration
    AI_FINAL_NODE=$(kubectl get pod "$migrated_pod_name" -n "$TEST_NAMESPACE" -o jsonpath='{.spec.nodeName}')
    
    echo "[OK] AI Migration: ${AI_ORCHESTRATOR_TIME}s"
    echo "Post-migration: CPU $(integer_millicores "$AI_CPU_AFTER")m, Memory ${AI_MEMORY_AFTER}MB"
    echo "Final Pod location: $AI_FINAL_NODE"
}

#==============================================================================
# Results Analysis and Certification
#==============================================================================

calculate_performance_metrics() {
    
    local k8s_cpu_reduction=0
    local k8s_memory_reduction=0
    local ai_cpu_improvement=0
    local ai_memory_improvement=0
    
    if awk -v value="$K8S_CPU_AFTER" 'BEGIN { exit !(value > 0) }'; then
        ai_cpu_improvement=$(awk -v native="$K8S_CPU_AFTER" -v keti="$AI_CPU_AFTER" \
            'BEGIN { printf "%.2f", 100 * (native - keti) / native }')
    fi
    
    if [[ "$K8S_MEMORY_AFTER" =~ ^[0-9]+$ && "$AI_MEMORY_AFTER" =~ ^[0-9]+$ && $K8S_MEMORY_AFTER -gt 0 ]]; then
        ai_memory_improvement=$(echo "scale=2; (($K8S_MEMORY_AFTER - $AI_MEMORY_AFTER) / $K8S_MEMORY_AFTER) * 100" | bc -l)
    fi
    
    local time_improvement=0
    if (( $(echo "$K8S_MIGRATION_TIME > 0" | bc -l) )); then
        time_improvement=$(echo "scale=2; (($K8S_MIGRATION_TIME - $AI_ORCHESTRATOR_TIME) / $K8S_MIGRATION_TIME) * 100" | bc -l)
    fi

    export CALCULATED_K8S_CPU_REDUCTION=$k8s_cpu_reduction
    export CALCULATED_AI_CPU_REDUCTION=$ai_cpu_improvement
    export CALCULATED_K8S_MEMORY_REDUCTION=$k8s_memory_reduction
    export CALCULATED_AI_MEMORY_REDUCTION=$ai_memory_improvement
    export CALCULATED_TIME_IMPROVEMENT=$time_improvement
}


display_summary() {
    calculate_performance_metrics
    local k8s_processor_per_10000="N/A"
    local ai_processor_per_10000="N/A"
    local k8s_cpu_display
    local ai_cpu_display

    if [[ "$K8S_CPU_AFTER_PROCESSOR_ACTIVE" != "N/A" ]]; then
        k8s_processor_per_10000=$(normalize_millicores_per_10000 \
            "$K8S_CPU_AFTER_PROCESSOR_ACTIVE" "$DP_ITERS")
    fi
    if [[ "$AI_CPU_AFTER_PROCESSOR_ACTIVE" != "N/A" ]]; then
        ai_processor_per_10000=$(normalize_millicores_per_10000 \
            "$AI_CPU_AFTER_PROCESSOR_ACTIVE" "$DP_ITERS")
    fi
    k8s_cpu_display=$(integer_millicores "${K8S_CPU_AFTER:-0}")
    ai_cpu_display=$(integer_millicores "${AI_CPU_AFTER:-0}")
    
    echo
    echo "================================================================="
    echo "                  PERFORMANCE COMPARISON SUMMARY"  
    echo "================================================================="
    
    # Node Migration Summary
    echo "NODE MIGRATION:"
    echo "- Original Location: $SOURCE_NODE"
    echo "- K8s Native Result: $K8S_FINAL_NODE"  
    echo "- AI Orchestrator Result: $AI_FINAL_NODE"

    echo
    
    printf "%-25s | %12s | %15s | %12s\n" "METRIC" "K8S NATIVE" "AI ORCHESTRATOR" "IMPROVEMENT"
    echo "-------------------------+--------------+-----------------+-------------"
    printf "%-25s | %9sm | %12sm | %9.1f%%\n" "CPU Usage" "$k8s_cpu_display" "$ai_cpu_display" "${CALCULATED_AI_CPU_REDUCTION:-0}"

    {
        echo "PRECISE CPU VALUES:"
        printf "K8S Native=%sm AI Orchestrator=%sm Reduction=%s%%\n" \
            "${K8S_CPU_AFTER:-0}" "${AI_CPU_AFTER:-0}" "${CALCULATED_AI_CPU_REDUCTION:-0}"
        echo "CONTAINER CPU (analysis):"
        printf "%-25s | %12s | %15s\n" "CONTAINER" "K8S NATIVE" "AI ORCHESTRATOR"
        echo "-------------------------+--------------+-----------------"
        printf "%-25s | %9sm | %12sm\n" "tensorflow-trainer" "$K8S_CPU_AFTER_TRAINER" "$AI_CPU_AFTER_TRAINER"
        printf "%-25s | %9sm | %12sm\n" "data-processor" "$K8S_CPU_AFTER_PROCESSOR" "$AI_CPU_AFTER_PROCESSOR"
        printf "%-25s | %9sm | %12sm\n" "data-processor active" "$K8S_CPU_AFTER_PROCESSOR_ACTIVE" "$AI_CPU_AFTER_PROCESSOR_ACTIVE"
        printf "%-25s | %9s  | %12s \n" "DP active samples" "$K8S_CPU_AFTER_PROCESSOR_ACTIVE_SAMPLES" "$AI_CPU_AFTER_PROCESSOR_ACTIVE_SAMPLES"
        printf "%-25s | %9sm | %12sm\n" "DP mCPU per 10k iters" "$k8s_processor_per_10000" "$ai_processor_per_10000"
        printf "%-25s | %9sm | %12sm\n" "model-monitor" "$K8S_CPU_AFTER_MONITOR" "$AI_CPU_AFTER_MONITOR"
        printf "%-25s | %9sm | %12sm\n" "Component means sum" "$K8S_CPU_AFTER_COMPONENT_SUM" "$AI_CPU_AFTER_COMPONENT_SUM"
        printf "%-25s | %9sm | %12sm\n" "Pod method difference" "$K8S_CPU_AFTER_METHOD_DIFF" "$AI_CPU_AFTER_METHOD_DIFF"
        printf "%-25s | %6s/%-2s | %9s/%-2s\n" "Pod samples valid/excluded" \
            "${K8S_AFTER_VALID_SAMPLES:-0}" "${K8S_AFTER_EXCLUDED_SAMPLES:-0}" \
            "${AI_AFTER_VALID_SAMPLES:-0}" "${AI_AFTER_EXCLUDED_SAMPLES:-0}"
    } >>"$RUN_DETAIL_LOG"
    
    echo
    echo ""
    echo "RESULT: AI Orchestrator achieved ${CALCULATED_AI_CPU_REDUCTION}% CPU reduction"
    echo
}

record_node_event() {
    local event=$1
    mkdir -p "$RUN_ARTIFACT_DIR"
    printf '%s\t%s\n' "$(date --iso-8601=ns)" "$event" >>"$RUN_EVENT_LOG"
}

# Record per-step migration timestamps (logging only, not used for measurement). Inside the timed section only date is called;
# pod condition and event queries run after the section ends, in record_pod_step_times.
record_step() {
    record_node_event "step:$1"
}
record_pod_step_times() {
    local pod=$1 ns=$2 prefix=$3 json
    json=$(kubectl get pod "$pod" -n "$ns" -o json 2>/dev/null) || { record_node_event "step:${prefix}-pod-unavailable pod=$pod"; return 0; }
    jq -r --arg p "$prefix" '
      ("step:" + $p + "-created " + .metadata.creationTimestamp),
      (.status.conditions[]? | select(.type=="PodScheduled" or .type=="Initialized" or .type=="ContainersReady" or .type=="Ready") |
        "step:" + $p + "-cond-" + .type + " " + (.lastTransitionTime // "-")),
      (.status.containerStatuses[]? | "step:" + $p + "-container-started " + .name + " " + (.state.running.startedAt // "-"))' <<<"$json" 2>/dev/null |
      while IFS= read -r line; do record_node_event "$line"; done || true
    kubectl get events -n "$ns" --field-selector "involvedObject.name=$pod" -o json 2>/dev/null |
      jq -r --arg p "$prefix" '.items[] | select(.reason=="Scheduled" or .reason=="Pulling" or .reason=="Pulled" or .reason=="Created" or .reason=="Started" or .reason=="Killing") |
        "step:" + $p + "-event-" + .reason + " " + ((.eventTime // .firstTimestamp // .lastTimestamp) // "-") + " " + ((.message // "") | gsub("\n"; " ") | .[0:120])' 2>/dev/null |
      while IFS= read -r line; do record_node_event "$line"; done || true
    return 0
}

start_node_cpu_sampler() {
    mkdir -p "$RUN_ARTIFACT_DIR"
    printf 'timestamp\tnode\tcpu_cores\tcpu_percent\tmemory_bytes\tmemory_percent\n' >"$NODE_CPU_LOG"
    (
        while true; do
            timestamp=$(date --iso-8601=ns)
            for node in "$OPT_SOURCE_NODE" "$OPT_TARGET_NODE"; do
                if metrics=$(kubectl top node "$node" --no-headers 2>/dev/null); then
                    awk -v timestamp="$timestamp" '{ printf "%s\t%s\t%s\t%s\t%s\t%s\n", timestamp, $1, $2, $3, $4, $5 }' <<<"$metrics"
                else
                    printf '%s\t%s\tmeasurement-error\n' "$timestamp" "$node"
                fi
            done
            sleep 5
        done
    ) >>"$NODE_CPU_LOG" &
    NODE_SAMPLER_PID=$!
}

stop_node_cpu_sampler() {
    if [[ -n "${NODE_SAMPLER_PID:-}" ]] && kill -0 "$NODE_SAMPLER_PID" 2>/dev/null; then
        kill "$NODE_SAMPLER_PID" 2>/dev/null || true
        wait "$NODE_SAMPLER_PID" 2>/dev/null || true
    fi
    NODE_SAMPLER_PID=""
}



cleanup_test_environment() {
    echo "- Cleaning up..."
    if [[ -n "${PORT_FORWARD_PID:-}" ]] && kill -0 "$PORT_FORWARD_PID" 2>/dev/null; then
        kill "$PORT_FORWARD_PID" 2>/dev/null || true
    fi
    PORT_FORWARD_PID=""
    kubectl delete namespace "$TEST_NAMESPACE" --ignore-not-found=true >/dev/null 2>&1
    rm -f "/tmp/original-pod.yaml" 2>/dev/null || true
}



main() {
    local source_node=""
    local target_node=""
    
    # Parse command line arguments
    while [[ $# -gt 0 ]]; do
        case $1 in
            --source-node)
                source_node="$2"; OPT_SOURCE_NODE="$2"
                shift 2
                ;;
            --target-node)
                target_node="$2"; OPT_TARGET_NODE="$2"
                shift 2
                ;;
            -h|--help)
                echo "Usage: $0 [--source-node <node>] [--target-node <node>]"
                echo "AI Container Migration Performance Comparison Tool"
                echo ""
                echo "Options:"
                echo "  --source-node    Initial node for AI workload"
                echo "  --target-node    Target node for migration test"
                echo "  -h, --help       Show this help message"
                exit 0
                ;;
            *)
                log_error "Unknown option: $1"
                exit 1
                ;;
        esac
    done
    
    # Check prerequisites
    for cmd in kubectl bc jq; do
        if ! command -v $cmd &> /dev/null; then
            echo "[ERROR] $cmd is required but not installed"
            exit 1
        fi
    done
    
    if ! kubectl cluster-info &> /dev/null; then
        echo "[ERROR] Cannot connect to Kubernetes cluster"
        exit 1
    fi

    local cluster_server
    cluster_server=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
    # By default only the original test cluster is allowed. Other clusters (e.g. a dev cluster) must be set with MIG_ALLOWED_SERVER.
    if [[ "$cluster_server" != "${MIG_ALLOWED_SERVER:-https://10.0.4.80:6443}" ]]; then
        echo "[ERROR] Refusing to run against unexpected cluster: $cluster_server" >&2
        exit 1
    fi

    validate_workload_settings
    mkdir -p "$RUN_ARTIFACT_DIR"
    : >"$RUN_DETAIL_LOG"
    pick_default_nodes
    # On the original test cluster the node pair is fixed. Only when MIG_ALLOWED_SERVER names another cluster
    # are MIG_SOURCE_NODE/MIG_TARGET_NODE used as the node pair (both required).
    if [[ -n "${MIG_ALLOWED_SERVER:-}" ]]; then
        if [[ -z "$OPT_SOURCE_NODE" || -z "$OPT_TARGET_NODE" || "$OPT_SOURCE_NODE" == "$OPT_TARGET_NODE" ]]; then
            echo "[ERROR] MIG_ALLOWED_SERVER requires distinct MIG_SOURCE_NODE and MIG_TARGET_NODE" >&2
            exit 1
        fi
    elif [[ "$OPT_SOURCE_NODE" != "ai-storage-worker-01" || "$OPT_TARGET_NODE" != "ai-storage-master" ]]; then
        echo "[ERROR] This evaluation is restricted to ai-storage-worker-01 -> ai-storage-master" >&2
        exit 1
    fi
    SOURCE_NODE=$OPT_SOURCE_NODE
    TARGET_NODE=$OPT_TARGET_NODE
    RUN_STARTED_NS=$(date +%s%N)
    print_header
    
    # Execute test sequence
    setup_test_environment
    trap 'stop_node_cpu_sampler; cleanup_test_environment; frl_end' EXIT
    start_node_cpu_sampler

    record_node_event "native-source-preparation-start"
    prepare_fresh_source_workload screen
    record_node_event "native-migration-start"
    test_k8s_native_migration
    record_node_event "native-migration-finished"

    record_node_event "orchestrator-source-preparation-start"
    prepare_fresh_source_workload detail
    record_node_event "orchestrator-migration-start"
    test_ai_orchestrator_migration
    record_node_event "orchestrator-migration-finished"
    
    stop_node_cpu_sampler
    display_summary

    local run_ended_ns run_duration
    run_ended_ns=$(date +%s%N)
    run_duration=$(awk -v start="$RUN_STARTED_NS" -v end="$run_ended_ns" \
        'BEGIN { printf "%.3f", (end - start) / 1000000000 }')
    detail_log "Run duration: ${run_duration}s"
    detail_log "Node CPU log: $NODE_CPU_LOG"
    detail_log "Event log: $RUN_EVENT_LOG"

    cleanup_test_environment
    trap frl_end EXIT
    
    echo "[OK] AI Migration Performance Comparison Completed"
    echo "Log saved to: $RUN_ARTIFACT_DIR"
}

if [[ "${MIGRATION_COMPARE_LIB_ONLY:-0}" != "1" ]]; then
    main "$@"
fi
