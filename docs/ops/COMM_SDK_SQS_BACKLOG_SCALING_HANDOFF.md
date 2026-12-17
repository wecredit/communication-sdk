# Comm-sdk SQS backlog autoscaling (WEC-78)

Scale `wc-prod-comm-sdk-service` on the **sum of visible SQS messages**, not CPU.
CPU stays low under RPS/HTTP/SQL waits while queues grow; queue depth is the
right signal. Keep ECS min **1** / max **4** so nights return to one task.

## Task bands

| Sum of `ApproximateNumberOfMessagesVisible` | Desired tasks |
| --- | --- |
| below 10,000 | 1 |
| 10,000 … &lt; 30,000 | 2 |
| 30,000 … &lt; 50,000 | 3 |
| 50,000 and above | 4 |

One task is assumed to carry about 10k waiting messages before the next task is
added. Step scaling uses `ExactCapacity` (set the count, do not add/subtract).

## Queues in the sum

Included (10 MetricStat slots — CloudWatch metric-math alarm hard cap):

- `comm-wecredit-whatsapp-prod`
- `comm-wecredit-sms-prod`
- `comm-wecredit-csv-whatsapp-prod`
- `comm-trustfin-whatsapp-prod`
- `comm-zapcash-whatsapp-prod`
- `comm-zapcash-rcs-prod`
- `comm-zapcash-ivr-prod`
- `comm-zapcash-push-prod`
- `comm-api-engine-wecredit-sms-prod`
- `comm-api-engine-trustfin-sms-prod`

Excluded (do not put these in the sum):

- `comm-sdk-error-queue`
- `comm-priority-deadletter-queue` / `comm-non-priority-deadletter-queue`
- `comm-priority-queue` / `comm-non-priority-queue`
- `comm-uat-priority-queue` / `comm-uat-priority-deadletter-queue`
- `comm-zapcash-prod` (legacy shared ZapCash queue)
- every `*-staging` queue

## Timing

- SQS publishes visible depth about once per minute.
- Scale-out alarm: sum ≥ 10k for **1** minute → step policy (cooldown **60s**).
- Scale-in alarm: sum &lt; 50k for **3** minutes → step policy (cooldown **180s**).
- Nights with empty send queues return to **1** task; no min=2 hold.

## Cost (Mumbai, list)

- CloudWatch: ~$2.00/month (2 alarms × 10 metrics × $0.10).
- Fargate: ~$0.026 per extra task-hour on the live 0.5 vCPU / 1 GB task.
- Extra tasks only while the sum stays above the band; idle overnight stays at 1.

## Files

| File | Role |
| --- | --- |
| `COMM_SDK_SQS_BACKLOG_SCALING_POLICY.json` | Queue list + metric math for the alarms |
| `COMM_SDK_SQS_BACKLOG_SCALE_OUT_POLICY.json` | Step out: 2 / 3 / 4 tasks |
| `COMM_SDK_SQS_BACKLOG_SCALE_IN_POLICY.json` | Step in: 3 / 2 / 1 tasks |
| `apply-comm-sdk-sqs-backlog-scaling.sh` | Creates both policies + both alarms |

Canonical copies for commit live under
`Communication-Repos/communication-sdk/docs/ops/` (git). The same filenames under
`Communication-Repos/docs/ops/` are the local ops working copies (that tree is
not a git repo).

## Apply (WeCredit account)

From the workspace root:

```bash
AWS_PROFILE=wecredit bash Communication-Repos/docs/ops/apply-comm-sdk-sqs-backlog-scaling.sh
```

Or from the communication-sdk checkout:

```bash
AWS_PROFILE=wecredit bash docs/ops/apply-comm-sdk-sqs-backlog-scaling.sh
```

The script refuses any profile other than `wecredit`. It is idempotent: same
policy and alarm names are replaced. Min/max capacity are left at 1 / 4.
Existing `CPU-Tracking` and memory target policies stay; scale-out takes the
highest desired count any policy asks for, and scale-in only when every policy
agrees the load is low. With a large backlog the SQS policy holds tasks even
when CPU is ~10%.

## Verify

```bash
AWS_PROFILE=wecredit aws application-autoscaling describe-scaling-policies \
  --service-namespace ecs \
  --resource-id service/comm-sdk/wc-prod-comm-sdk-service \
  --region ap-south-1 \
  --query 'ScalingPolicies[?contains(PolicyName, `sqs-backlog`)].{name:PolicyName,type:PolicyType,arn:PolicyARN}' \
  --output table

AWS_PROFILE=wecredit aws cloudwatch describe-alarms \
  --alarm-names comm-sdk-sqs-backlog-scale-out comm-sdk-sqs-backlog-scale-in \
  --region ap-south-1 \
  --query 'MetricAlarms[].{name:AlarmName,state:StateValue,threshold:Threshold}' \
  --output table
```

## Reuse for another ECS + SQS service

1. Copy the four files; rename `comm-sdk` in policy and alarm names.
2. Edit `includedQueues` / `metrics` in `*_SCALING_POLICY.json` (max **10**
   MetricStat entries + one sum expression with `ReturnData: true`).
3. Adjust the bands in the two step-policy JSON files and the alarm thresholds
   in the apply script (out threshold = first step lower bound; in threshold =
   top band floor).
4. Set `RESOURCE=service/<cluster>/<service>` and the `AWS_PROFILE` gate to the
   account that owns that service.
5. Keep min capacity **1** when overnight idle must not pay for spare tasks.

Do not use CPU target tracking alone for I/O-bound SQS consumers
(`GOMAXPROCS=1`, Redis RPS waits, vendor HTTP). Use queue depth or age.
