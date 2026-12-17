#!/usr/bin/env bash
# Creates the comm-sdk SQS step-scaling policies and the two CloudWatch alarms
# that invoke them. Idempotent: put-scaling-policy and put-metric-alarm replace
# an existing policy or alarm with the same name.
#
# Bands (sum of ApproximateNumberOfMessagesVisible):
#   below 10k -> 1 task
#   10k to just under 30k -> 2 tasks
#   30k to just under 50k -> 3 tasks
#   50k and above -> 4 tasks
#
# Included: WeCredit WA/SMS/CSV WA, Trustfin WA, ZapCash WA/RCS/IVR/PUSH,
# api-engine WeCredit+Trustfin SMS. Excluded: error, DLQs, priority/non-priority,
# UAT, staging, legacy comm-zapcash-prod.
#
# Run from workspace root or the communication-sdk checkout:
#   AWS_PROFILE=wecredit bash Communication-Repos/docs/ops/apply-comm-sdk-sqs-backlog-scaling.sh
#   AWS_PROFILE=wecredit bash docs/ops/apply-comm-sdk-sqs-backlog-scaling.sh
# Handoff: COMM_SDK_SQS_BACKLOG_SCALING_HANDOFF.md
set -euo pipefail

if [[ "${AWS_PROFILE:-}" != "wecredit" ]]; then
  echo "Refusing to run without AWS_PROFILE=wecredit" >&2
  exit 1
fi

DIR="$(cd "$(dirname "$0")" && pwd)"
REGION="${AWS_REGION:-ap-south-1}"
RESOURCE="service/comm-sdk/wc-prod-comm-sdk-service"
SPEC="${DIR}/COMM_SDK_SQS_BACKLOG_SCALING_POLICY.json"

put_policy() {
  local name="$1"
  local file="$2"
  aws application-autoscaling put-scaling-policy \
    --region "$REGION" \
    --service-namespace ecs \
    --resource-id "$RESOURCE" \
    --scalable-dimension ecs:service:DesiredCount \
    --policy-name "$name" \
    --policy-type StepScaling \
    --step-scaling-policy-configuration "file://${file}" \
    --query PolicyARN \
    --output text
}

echo "Creating scale-out policy"
OUT_ARN="$(put_policy comm-sdk-sqs-backlog-out "${DIR}/COMM_SDK_SQS_BACKLOG_SCALE_OUT_POLICY.json")"
echo "Creating scale-in policy"
IN_ARN="$(put_policy comm-sdk-sqs-backlog-in "${DIR}/COMM_SDK_SQS_BACKLOG_SCALE_IN_POLICY.json")"
echo "scale-out ${OUT_ARN}"
echo "scale-in  ${IN_ARN}"

python3 - "$SPEC" "$OUT_ARN" "$IN_ARN" <<'PY'
import json, sys
from pathlib import Path
spec = json.loads(Path(sys.argv[1]).read_text())
metrics = spec["metrics"]
metric_stats = [m for m in metrics if "MetricStat" in m]
expressions = [m for m in metrics if "Expression" in m]
if len(metric_stats) != 10 or len(expressions) != 1:
    raise SystemExit(
        f"expected 10 queue metrics + 1 expression, got {len(metric_stats)} metrics and {len(expressions)} expressions"
    )
if expressions[0].get("ReturnData") is not True:
    raise SystemExit("sum expression must set ReturnData true")
out_arn, in_arn = sys.argv[2], sys.argv[3]
alarms = {
    "/tmp/comm-sdk-sqs-backlog-scale-out-alarm.json": {
        "AlarmName": "comm-sdk-sqs-backlog-scale-out",
        "AlarmDescription": "Sum of visible comm-sdk messages is at least 10000. Steps set 2, 3, or 4 tasks.",
        "ComparisonOperator": "GreaterThanOrEqualToThreshold",
        "EvaluationPeriods": 1,
        "DatapointsToAlarm": 1,
        "Threshold": 10000,
        "TreatMissingData": "notBreaching",
        "AlarmActions": [out_arn],
        "Metrics": metrics,
    },
    "/tmp/comm-sdk-sqs-backlog-scale-in-alarm.json": {
        "AlarmName": "comm-sdk-sqs-backlog-scale-in",
        "AlarmDescription": "Sum of visible comm-sdk messages is under 50000. Steps set 3, 2, or 1 task.",
        "ComparisonOperator": "LessThanThreshold",
        "EvaluationPeriods": 3,
        "DatapointsToAlarm": 3,
        "Threshold": 50000,
        "TreatMissingData": "notBreaching",
        "AlarmActions": [in_arn],
        "Metrics": metrics,
    },
}
for path, body in alarms.items():
    Path(path).write_text(json.dumps(body))
    print(path)
PY

echo "Creating scale-out alarm"
aws cloudwatch put-metric-alarm \
  --region "$REGION" \
  --cli-input-json file:///tmp/comm-sdk-sqs-backlog-scale-out-alarm.json
echo "Creating scale-in alarm"
aws cloudwatch put-metric-alarm \
  --region "$REGION" \
  --cli-input-json file:///tmp/comm-sdk-sqs-backlog-scale-in-alarm.json
echo "Done. Min capacity stays 1 and max stays 4."
