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

## Placement by prompt work

`cache_route.place_by_prompt_work` makes an `enforced` pool compute where
the prompt tokens that its replicas have still to compute would place each
request: a large uncached prompt where the least prompt work waits, a light
request where it does not wait behind one. With `observe` the router counts
the placement and moves no request: each goes to the replica it has without
the setting. With `enforce` each request goes to the replica it is placed
on. The setting is off by default, and any other value is off and logged as
unrecognized. A router released before the setting ignores it, and one
released before `enforce` takes that value for an unrecognized one.

```yaml
cache_route:
  mode: enforced
  place_by_prompt_work: observe
```

Tier and pool selection do not change. Among the replicas of the tier and
pool selected for a request, the request is placed on the replica it has
without the setting unless another scores lower by more than 8,192 tokens.
`max_inflight_delta` bounds the placement: a replica that holds more
requests of this router than the cap above the least loaded one takes no
request from another. A replica's score is the sum of:

- its pending prompt tokens: the engine's
  `vllm:remaining_uncached_prefill_tokens` series at the last poll, plus the
  router's estimate for each request it forwarded to the replica, until the
  replica answers the request's first token, the request ends, or a poll
  that the router asks for 2 seconds after it forwarded the request. The 2
  seconds are for the replica to receive, parse and tokenize a prompt before
  its engine reports it; a request may be counted twice for that long;
- what the request has to compute there, of a prompt estimated at four bytes
  of text a token and at most 1,048,576 tokens:
  - on the replica that served the request it continues, what the prompt
    grew by;
  - for a later turn that continues no request this router remembers, on the
    first replica of its routing key, what follows the model's last answer
    in the prompt: its earlier turns are taken to be cached there. A later
    turn is a chat with an assistant message, or a Responses input with an
    assistant message, a function call or a reasoning item;
  - on any other replica that its routing key is spread over, the prompt
    without the key's shared prefix: a moving mean of the cached prompt
    tokens in the usage of the responses that those replicas gave to first
    turns of the key, and nothing before the first of them;
  - the whole prompt on every other replica;
- for a request with at least 100,000 tokens to compute on every replica,
  50,000 tokens for each request that the replica runs or queues.

The router polls the replicas of such a pool whether or not it has an
overload policy. A replica has no figure when its engine does not export a
running and a queued series, or the router asked for its last sample more
than 3 seconds ago. While that is true of a replica that a request could go
to, the request is placed as without the setting: one replica whose metrics
page answers slowly turns the setting off for its tier and pool.

`router_prompt_work_placements_total{model,size,outcome}` counts the requests
of such a pool: `kept` for those placed on the replica they have without the
setting, `moved` for those placed on another and sent there, `would_move`
for those placed on another under `observe`, `stale` and `unreported` for
those that were not scored. Under `observe` each request is scored against
the load that the replicas have with no request moved, so the counts do not
tell how the load would settle if requests followed their placement. What
the router counts and remembers of a request is of the replica that served
it. A request that goes to a replica as its recovery probe, or as the last
resort while every breaker is open, is not placed and not counted.
`router_backend_pending_prompt_tokens{model,enclave}` is each replica's
figure and `router_backend_prompt_work_reported{model,enclave}` whether it
has one.

The router keeps a hash of the latest prompt of up to 65,536 conversations,
to tell what a request continues, and the shared prefix of up to 65,536
routing keys. Each router instance knows its own requests only, learns its
shared prefixes alone and starts with none after a restart.

Known limits. The 2 seconds are an estimate that is still to be measured,
and one prompt may count for more tokens than a model's context holds. A
later turn of a conversation that moved off its key's first replica, and
whose record the router lost, is taken to be on that first replica once.
Requests of the tool loop and file conversions are neither placed nor
counted this way, and a `/v1/completions` prompt given as token ids is
estimated at the least.
