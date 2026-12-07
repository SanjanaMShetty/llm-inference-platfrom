#!/usr/bin/env bash
# Estimate evidence-run cost from current regional list prices and measured usage.
set -Eeuo pipefail
usage() {
  echo "Usage: $0 START_EPOCH [TOTAL_OUTPUT_TOKENS]"
  echo "Required hourly prices: SYSTEM_NODE_HOURLY_USD, GPU_NODE_HOURLY_USD, CONTROL_PLANE_HOURLY_USD, NAT_GATEWAY_HOURLY_USD"
  echo "Storage/network inputs: EBS_STORAGE_GB, EBS_GB_MONTHLY_USD, NAT_DATA_GB, NAT_DATA_USD_PER_GB"
}
if [[ $# -lt 1 || $# -gt 2 || ! "$1" =~ ^[0-9]+$ ]]; then
  usage >&2
  exit 2
fi
if [[ $# -eq 2 && ! "$2" =~ ^[0-9]+$ ]]; then
  usage >&2
  exit 2
fi
: "${SYSTEM_NODE_HOURLY_USD:?Set the current regional system-node list price}"
: "${GPU_NODE_HOURLY_USD:?Set the current regional GPU-node list price}"
: "${CONTROL_PLANE_HOURLY_USD:?Set the current EKS control-plane hourly price}"
: "${NAT_GATEWAY_HOURLY_USD:?Set the current regional NAT gateway hourly price}"
: "${EBS_STORAGE_GB:?Set total attached EBS volume GiB}"
: "${EBS_GB_MONTHLY_USD:?Set the current EBS price per GiB-month}"
: "${NAT_DATA_GB:?Set measured or estimated NAT-processed GB}"
: "${NAT_DATA_USD_PER_GB:?Set the current NAT processing price per GB}"
EBS_STORAGE_GB="${EBS_STORAGE_GB:-0}"
EBS_GB_MONTHLY_USD="${EBS_GB_MONTHLY_USD:-0}"
NAT_DATA_GB="${NAT_DATA_GB:-0}"
NAT_DATA_USD_PER_GB="${NAT_DATA_USD_PER_GB:-0}"
SYSTEM_NODE_COUNT="${SYSTEM_NODE_COUNT:-1}"
GPU_NODE_COUNT="${GPU_NODE_COUNT:-1}"
EXTRA_HOURLY_USD="${EXTRA_HOURLY_USD:-0}"
EXTRA_ONE_TIME_USD="${EXTRA_ONE_TIME_USD:-0}"
LOAD_BALANCER_COUNT="${LOAD_BALANCER_COUNT:-0}"
LOAD_BALANCER_HOURLY_USD="${LOAD_BALANCER_HOURLY_USD:-0}"
decimal='^[0-9]+([.][0-9]+)?$'
for price in "$SYSTEM_NODE_HOURLY_USD" "$GPU_NODE_HOURLY_USD" \
  "$CONTROL_PLANE_HOURLY_USD" "$NAT_GATEWAY_HOURLY_USD" \
  "$EBS_GB_MONTHLY_USD" "$NAT_DATA_GB" "$NAT_DATA_USD_PER_GB" \
  "$EXTRA_HOURLY_USD" "$EXTRA_ONE_TIME_USD" "$LOAD_BALANCER_HOURLY_USD"; do
  if [[ ! "$price" =~ $decimal ]]; then
    echo "Prices, storage, and data amounts must be non-negative decimal numbers." >&2
    exit 2
  fi
done
if [[ ! "$SYSTEM_NODE_COUNT" =~ ^[1-9][0-9]*$ || ! "$GPU_NODE_COUNT" =~ ^[1-9][0-9]*$ ||
      ! "$LOAD_BALANCER_COUNT" =~ ^[0-9]+$ || ! "$EBS_STORAGE_GB" =~ ^[0-9]+$ ]]; then
  echo "Node counts must be positive integers; load balancer count and EBS_STORAGE_GB must be non-negative integers." >&2
  exit 2
fi
now="$(date +%s)"
elapsed="$((now - $1))"
if (( elapsed < 0 )); then
  echo "START_EPOCH is in the future" >&2
  exit 2
fi
hours="$(awk -v seconds="$elapsed" 'BEGIN { printf "%.6f", seconds / 3600 }')"
compute_hourly="$(awk -v system_rate="$SYSTEM_NODE_HOURLY_USD" -v system_count="$SYSTEM_NODE_COUNT" \
  -v gpu_rate="$GPU_NODE_HOURLY_USD" -v gpu_count="$GPU_NODE_COUNT" \
  -v control="$CONTROL_PLANE_HOURLY_USD" -v nat="$NAT_GATEWAY_HOURLY_USD" \
  -v lb_rate="$LOAD_BALANCER_HOURLY_USD" -v lb_count="$LOAD_BALANCER_COUNT" \
  -v extra="$EXTRA_HOURLY_USD" \
  'BEGIN { printf "%.6f", system_rate*system_count + gpu_rate*gpu_count + control + nat + lb_rate*lb_count + extra }')"
compute_total="$(awk -v rate="$compute_hourly" -v hours="$hours" 'BEGIN { printf "%.6f", rate*hours }')"
storage_total="$(awk -v gb="$EBS_STORAGE_GB" -v monthly_rate="$EBS_GB_MONTHLY_USD" -v hours="$hours" \
  'BEGIN { printf "%.6f", gb*monthly_rate*hours/730 }')"
nat_data_total="$(awk -v gb="$NAT_DATA_GB" -v rate="$NAT_DATA_USD_PER_GB" \
  'BEGIN { printf "%.6f", gb*rate }')"
total="$(awk -v compute="$compute_total" -v storage="$storage_total" -v nat_data="$nat_data_total" -v other="$EXTRA_ONE_TIME_USD" \
  'BEGIN { printf "%.2f", compute+storage+nat_data+other }')"
printf 'Elapsed: %s seconds (%s hours)\n' "$elapsed" "$hours"
printf 'Compute/network hourly estimate: $%s/hour\n' "$compute_hourly"
printf 'Compute, NAT hourly, and load balancer total: $%s\n' "$compute_total"
printf 'EBS storage estimate: $%s (%s GiB at $%s/GiB-month)\n' "$storage_total" "$EBS_STORAGE_GB" "$EBS_GB_MONTHLY_USD"
printf 'NAT data-processing estimate: $%s (%s GB at $%s/GB)\n' "$nat_data_total" "$NAT_DATA_GB" "$NAT_DATA_USD_PER_GB"
printf 'Other one-time costs: $%s\n' "$EXTRA_ONE_TIME_USD"
printf 'Estimated total at supplied list prices: $%s\n' "$total"
if [[ $# -eq 2 && "$2" -gt 0 ]]; then
  per_million="$(awk -v cost="$total" -v tokens="$2" 'BEGIN { printf "%.4f", cost*1000000/tokens }')"
  printf 'Estimated cost per million output tokens: $%s\n' "$per_million"
else
  echo "Cost per million output tokens: unavailable; pass the exact aggregate output-token count as the second argument."
fi
echo "Estimate only: use current regional prices and measured storage/traffic, then compare with AWS billing."
