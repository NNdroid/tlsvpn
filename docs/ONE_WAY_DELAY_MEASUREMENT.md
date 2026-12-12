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

Each direction has an independent monotonically increasing uint32 probe
sequence scoped to a nonzero measurement epoch. Before sequence exhaustion,
the sender rotates the epoch and restarts at sequence 1; pending probes from
the previous epoch are discarded, and the receiver resets that direction's
tracker when it observes the new epoch.

The receiver tracks unique sequence numbers and classifies a missing sequence
as lost only after the common 2-second reorder deadline. Large gaps are stored
as bounded sequence ranges with their own arrival deadlines, so a late packet
inside a large gap can be removed from pending loss rather than being counted
lost twice. Packets arriving within the deadline count as reordered; packets
arriving after it are recorded as late/lost and MUST NOT rewrite finalized loss.
Duplicates do not increase received count. A direction with no valid samples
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

## 7. Protocol v7 and rollout

Backward compatibility is intentionally not supported. Both endpoints MUST run
protocol v7; mixed v6/v7 peers do not connect, and there is no downgrade or
legacy-frame fallback.

The v7 measurement frame is the 38-byte paired probe/reply defined in
`docs/protocol_v3.md`:
- probe: epoch, sequence, return-path selector, sender monotonic timestamp;
- reply: echoed epoch/sequence/sender timestamp, peer receive timestamp, and
  peer reply-send timestamp.

Go and Rust MUST use identical field offsets, big-endian encoding, validation,
sequence epoch semantics, sample eligibility, and metric units. The shared
`testdata/one_way_delay_vectors.json` and
`testdata/protocol_golden.json` fixtures are normative cross-language vectors.

Rollout order:
1. Upgrade Go and Rust wire codecs and reject all v6 RTT/clock probe kinds.
2. Route live schedulers through v7 paired probes and local monotonic timestamps.
3. Enable directional sequence/reorder/loss accounting and per-path delay variation.
4. Publish the same API fields in both implementations and render them in WebUI.
5. Run Go↔Rust interoperability and asymmetric-path/loss/reorder tests.
6. Keep routing on existing policy until shadow-mode parity and regression tests pass.

Absolute one-way delay remains unavailable until independently calibrated clocks
provide a defensible synchronization error bound. No RTT/2 or four-timestamp
offset estimate is accepted as a substitute.

## 8. Required validation scenarios

- symmetric and asymmetric paths (including a stable 30 ms / 20 ms path);
- positive and negative clock offsets;
- clock-rate drift and wall-clock step;
- delay step, jitter, reordering, duplication, late delivery, and loss;
- reconnect / path migration with stale-sample eviction;
- single-path and multi-path operation;
- Go sender ↔ Rust receiver and Rust sender ↔ Go receiver;
- no calibration: absolute one-way delay remains unavailable.
