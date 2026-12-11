# One-way delay measurement contract (Go/Rust)

Status: normative design for the coordinated Go and Rust implementations.

This document is intentionally identical in `NNdroid/tlsvpn` and
`NNdroid/tlsvpn-rs`. Any change to wire semantics, units, sample eligibility,
or aggregation must update both implementations and the shared test vectors.

## 1. Measurement classes

The implementation MUST keep these quantities distinct:

| Quantity | Definition | Clock requirement | Permitted use |
|---|---|---|---|
| RTT | elapsed time measured entirely by one endpoint | one local monotonic clock | latency, health, fallback |
| Forward/reverse loss | sequence gaps in the receiving direction after a declared reorder/late window | none | directional health |
| Forward/reverse delay variation | change in receive spacing minus change in send spacing for the same direction | stable rate on both clocks; offset cancels | directional trend / congestion |
| Relative directional delay | cross-path probe differences with a shared endpoint/path term | no inter-host clock sync, but only relative | compare paths / rank |
| Absolute one-way delay | receiver timestamp minus sender timestamp | independently calibrated clocks with a stated error bound | display only when calibrated |

RTT/2 MUST NOT be presented as measured one-way delay. A relative directional
measurement MUST NOT be labelled as absolute one-way delay.

## 2. Four-timestamp limitation

For A->B probe timestamps:

- t1: A sends
- t2: B receives
- t3: B sends the reply
- t4: A receives

With B's clock equal to A's clock plus theta, and forward/reverse network
delays F and R:

- t2 - t1 = F + theta
- t4 - t3 = R - theta

Therefore:

`((t2 - t1) - (t4 - t3)) / 2 = theta + (F - R)/2`

The expression is not an identifiable clock-offset estimate unless path
symmetry (F=R), or an independent bound on path asymmetry, is established.
A low MAD only describes sample dispersion; it does not bound this systematic
bias. Consequently the current four-timestamp estimator MUST be treated as an
offset-plus-asymmetry observation, not as a trustworthy clock calibration.
It MUST NOT be used to claim absolute one-way delay or to remove directional
asymmetry from the path model.

Absolute one-way delay is unavailable unless an independent clock source
(NTP/PTP/GNSS or equivalent) supplies a defensible synchronization error bound.
The UI/API must expose calibration state and uncertainty, not just a point
estimate. If no such calibration exists, report unavailable rather than a
fabricated number.

## 3. Directional delay variation

For two samples in the same direction, let s1/s2 be sender timestamps and
r1/r2 receiver timestamps. Compute:

`variation = (r2 - r1) - (s2 - s1)`

A constant clock offset cancels. The value is a change in one-way delay, not
absolute delay. Implementations MUST:
- use the same timestamp units and signed arithmetic;
- reject non-monotonic or invalid timestamp pairs;
- account for clock-rate error / drift over the sample interval;
- avoid comparing samples across reconnects, clock steps, or measurement epochs;
- publish the observation window and sample count.

## 4. Directional loss

Each direction has an independent monotonically increasing probe sequence.
The receiver tracks unique sequence numbers and classifies a missing sequence
as lost only after a common reorder/late-arrival deadline. Duplicates do not
increase received count. Late packets are recorded separately and MUST NOT
silently rewrite already-published windows. A direction with no valid samples
is unknown, not 0% loss.

Go and Rust MUST use identical window boundaries, reorder deadline, duplicate
handling, and denominator. Loss is computed as:

`lost / (unique_received + lost)`

## 5. RTT and local clock discipline

RTT samples MUST be measured on one endpoint using a monotonic clock domain.
Wall-clock corrections must not create negative or discontinuous RTT samples.
A sender timestamp echoed by the peer is valid for local RTT only when it is
compared with a receive timestamp from the same originating endpoint and clock
domain. Cross-host timestamps must never be subtracted without calibration.

## 6. Aggregation and publication

Both implementations MUST use the same:
- probe cadence and jitter distribution;
- sample validity and late/reorder deadlines;
- window duration and minimum sample count;
- percentile definition (nearest-rank: sorted[ceil(p*n)-1], 1-based);
- loss denominator and duplicate policy;
- units (wire timestamps in ns; API values explicitly named with `_ns` or `_us`);
- state transitions on reconnect, path migration, and clock-calibration loss.

Every published directional metric carries direction, window start/end,
sample count, validity/calibration state, and uncertainty where applicable.
Unknown values are represented as unknown, never as zero.

## 7. Compatibility and rollout

The existing RTT and clock-probe frame layouts remain unchanged in this phase.
New directional sequence fields or calibration metadata require explicit
protocol capability negotiation and cross-version tests before activation.
Go and Rust must consume the same golden vectors in
`testdata/one_way_delay_vectors.json`.

Rollout order:
1. Land this contract and shared vectors in both repositories.
2. Add matching pure-function tests and cross-language wire/vector tests.
3. Correct local RTT clock handling and implement directional variation/loss.
4. Add independently calibrated clock support; keep absolute one-way delay
   unavailable until its error bound is verified.
5. Shadow-publish new metrics, compare Go/Rust results, then switch routing
   only after parity and regression tests pass.

## 8. Required validation scenarios

- symmetric and asymmetric paths (including a stable 30 ms / 20 ms path);
- positive and negative clock offsets;
- clock-rate drift and wall-clock step;
- delay step, jitter, reordering, duplication, late delivery, and loss;
- reconnect / path migration with stale-sample eviction;
- single-path and multi-path operation;
- Go sender ↔ Rust receiver and Rust sender ↔ Go receiver;
- no calibration: absolute one-way delay remains unavailable.
