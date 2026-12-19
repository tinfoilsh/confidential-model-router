# Pool routing and overload

The model's `overload` policy applies to public callers. A reservation's
`overload` block replaces it for that reservation's callers, including on
shared capacity. Omission inherits the model policy; `{}` disables it.
Multiple reservations for one organization or user must agree on the policy.

Reservations accept `org_ids`, `user_ids`, or both. User reservations take
precedence over organization reservations. Entries for the same user or
organization combine into one pool.

```yaml
reservations:
  - user_ids: [user_example]
    enclaves: [dedicated.example.com]
```

Deploy the router and controlplane before adding `user_ids`; older routers
treat user-only reservations as shared capacity.

| Tier | Meaning under the caller's policy |
| --- | --- |
| 0 | Running plus waiting requests below `soft_max_requests_running`; without that limit, no waiting requests |
| 1 | Not tier 0, but the queue guard has not tripped |
| 2 | Queue reached `max_requests_waiting` and has not recovered |

Reserved callers prefer **reserved 0 → shared 0 → reserved 1 → shared 1**.
Cache affinity wins within the selected pool and tier, subject to
`cache_route.max_inflight_delta`. Public callers use shared hosts only.
Without reservations, all hosts form one pool.

`soft_max_requests_running` is a soft preference, never a rejection threshold.
For example, public running/waiting limits of **8/14** and reserved limits
of **4/14** make a shared host with four running requests and no queue tier 0
for public callers and tier 1 for reserved callers. Neither policy rejects it.
Nonpositive limits disable their respective thresholds.

Queue overload clears at `clear_requests_waiting`, defaulting to half the
waiting limit rounded down. If every usable candidate is tier 2, ordinary
requests receive **HTTP 503** with `Retry-After` (default: one minute).
Configured priority requests and internal dispatches serve through overload.

Metrics polling has a nominal one-second interval; slow scrapes reduce it.
Selection reserves local in-flight load atomically so simultaneous arrivals
respect the affinity cap. Running tiers combine the sampled count with this
router's own in-flight dispatches, so a burst that lands inside one poll
interval still sees the reserved host reach its running limit and spill.
The combined signal is per router, so with N replicas the instantaneous
cap is N × the running limit until the sampled count corrects it; sampled
running limits are not global concurrency caps.
Missing/incomplete samples or samples older than 15 seconds are unknown:
known tiers 0 and 1 win first, then unknown load fails open. An at-cap
local in-flight count still ranks busy on unknown samples, so a pool whose
polling has died spills instead of pinning callers to its first pool.
Expired attestations are excluded; circuit-breaker recovery probes and the
all-breakers-open fallback retain their load-guard bypass.

`router_reserved_pool_serves_total{pool="spilled"}` counts spillover.
`router_reserved_enclave{model,enclave}` lists reserved hosts, so engine
metrics, which carry only the host, can be split from public traffic.
Backend overload gauges describe the host's own policy, not every caller's tier.
Policies reload without a restart.

## Keys by conversation

A model has one routing key by default: tools, system prompt and first user
message share a window of 1,024 bytes, hashed with `prompt_cache_key`. A hot
key spreads over the first replicas of its rendezvous order, and each request
takes the least loaded of them.

`cache_route.key_by_conversation: true` derives two keys instead, in `shadow`
and in `enforced` mode alike:

- The set key hashes tools and system prompt, 1,024 bytes each. The set is the
  first replicas of its rendezvous order, sized by the set's request rate
  (`split_threshold_rpm`). It grows at once and shrinks only when the rate has
  asked for fewer replicas for 10 minutes, to the largest size asked for in
  that time, so that a rate near a threshold does not move conversations to
  the extra replica and back. When no request at all came during those 10
  minutes, the set keeps its size for 10 more, for as long as the router
  remembers the key (four retention windows after its last request).
- The conversation key hashes `prompt_cache_key` and the first user message
  (its first 16 KiB and its length), each when present. A changed first
  message invalidates what is cached after the shared prefix anyway, so
  adding it costs no cache, and it separates conversations that share a key.

A request takes the first replica of its set, in the conversation key's
rendezvous order, that `max_inflight_delta` allows, so the turns of a
conversation share a replica while the cap allows it. When the cap allows
none of the set, it takes the next replica of the set key's order that the
cap allows. A model that names no `max_inflight_delta` has a cap of 2 here,
so that one busy conversation cannot hold every request on its replica; a
negative value still disables the cap.

- A request that names no conversation takes the least loaded replica of its
  set, as with one key. Without a `prompt_cache_key`, a `/v1/completions`
  prompt names none, and neither does a `/v1/responses` request with
  `previous_response_id`, which therefore does not follow the replica of the
  request that opened its conversation. With a `prompt_cache_key`, such a
  response request is keyed by the cache key alone, while the request that
  opened its conversation was keyed by the cache key and its first message,
  so the two can land on different replicas. The first 1,024 bytes of a
  completions prompt take the system prompt's place in the set key.
- When tools and system prompt do not fill a window of 1,024 bytes together,
  there is no set: the conversation key is the request's one key and ranks
  over the whole pool.
- `stay_after_move` is ignored: a conversation's replica follows from its key.

Changing the member re-homes every key of the model. The series that describe
keys (`router_cache_route_tracked_keys`, `router_cache_route_key_rpm`, and the
reuse and repeat-interval series) then describe set keys, or conversation
keys where there is no set; the others still count requests, and
`router_cache_route_picks_total` shows where a `shadow` model's requests
would go.
