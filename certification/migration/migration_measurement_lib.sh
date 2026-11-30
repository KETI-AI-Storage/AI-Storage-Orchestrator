#!/usr/bin/env bash

# Helper functions that compute CPU samples for the migration comparison test.

parse_cpu_point() {
    local raw=$1
    local timestamp_ns usage_usec extra

    read -r timestamp_ns usage_usec extra <<<"$raw"
    if [[ -n "${extra:-}" || ! "$timestamp_ns" =~ ^[0-9]+$ || ! "$usage_usec" =~ ^[0-9]+$ ]]; then
        return 1
    fi
    if [[ ${#timestamp_ns} -lt 16 ]]; then
        return 1
    fi

    printf '%s %s\n' "$timestamp_ns" "$usage_usec"
}

calculate_millicores() {
    local usage_start=$1
    local timestamp_start_ns=$2
    local usage_end=$3
    local timestamp_end_ns=$4

    if (( usage_end < usage_start || timestamp_end_ns <= timestamp_start_ns )); then
        return 1
    fi

    awk -v u1="$usage_start" -v u2="$usage_end" \
        -v t1="$timestamp_start_ns" -v t2="$timestamp_end_ns" \
        'BEGIN { printf "%.3f\n", ((u2 - u1) * 1000000) / (t2 - t1) }'
}

calculate_trimmed_mean() {
    if (( $# == 0 )); then
        return 1
    fi

    local -a sorted=()
    mapfile -t sorted < <(printf '%s\n' "$@" | sort -n)
    local count=${#sorted[@]}
    local trim_count=$((count / 5))
    local start=$trim_count
    local end=$((count - trim_count))

    if (( end <= start )); then
        return 1
    fi

    printf '%s\n' "${sorted[@]:start:end-start}" | \
        awk '{ total += $1; count += 1 } END { if (count == 0) exit 1; printf "%.3f\n", total / count }'
}

calculate_active_trimmed_mean() {
    local -a active_samples=()
    local sample state value

    for sample in "$@"; do
        state=${sample%%:*}
        value=${sample#*:}
        case "$state" in
            measured)
                if [[ ! "$value" =~ ^[0-9]+([.][0-9]+)?$ ]]; then
                    return 1
                fi
                active_samples+=("$value")
                ;;
            inactive)
                ;;
            *)
                return 1
                ;;
        esac
    done

    if (( ${#active_samples[@]} == 0 )); then
        return 1
    fi

    calculate_trimmed_mean "${active_samples[@]}"
}

normalize_millicores_per_10000() {
    local millicores=$1
    local iterations=$2

    if [[ ! "$millicores" =~ ^[0-9]+([.][0-9]+)?$ || ! "$iterations" =~ ^[1-9][0-9]*$ ]]; then
        return 1
    fi

    awk -v millicores="$millicores" -v iterations="$iterations" \
        'BEGIN { printf "%.3f\n", millicores * 10000 / iterations }'
}

decimal_add() {
    printf '%s\n' "$@" | awk '{ total += $1 } END { printf "%.3f\n", total }'
}

decimal_subtract() {
    local left=$1
    local right=$2
    awk -v left="$left" -v right="$right" 'BEGIN { printf "%.3f\n", left - right }'
}
