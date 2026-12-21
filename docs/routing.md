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
respect the affinity cap. The cap compares, for each replica, the running
and waiting requests its engines reported at the latest sample plus the
growth of this router's own in-flight count since that sample was requested,
and never less than this router's own count, so the requests another router
sent to a replica count as well. When a candidate has no fresh sample of its running
requests, the cap compares this router's own in-flight counts for every
candidate. Running tiers combine the sampled count with this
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

A model with a `cache_route` block derives two keys, in `shadow` and in
`enforced` mode alike:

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
- A conversation key that is busier than one conversation is placed the same
  way: when its requests arrive at `split_threshold_rpm` or faster while
  another of them is in flight, a request takes the least loaded replica of
  its set that `max_inflight_delta` allows, with the same fallback
  (`router_cache_route_hot_conversation_picks_total`). A conversation
  that is only fast sends one request after the other, and one that only
  overlaps is slow, so both keep their replica. Each router counts the
  requests it dispatched itself, the tool runtime's included.
- When tools and system prompt do not fill a window of 1,024 bytes together,
  there is no set: the conversation key is the request's one key and ranks
  over the whole pool.
- `stay_after_move` is ignored: a conversation's replica follows from its key.

`cache_route.key_by_conversation: false` keeps one routing key instead: tools,
system prompt and first user message share a window of 1,024 bytes, hashed
with `prompt_cache_key`. A hot key spreads over the first replicas of its
rendezvous order, and each request takes the least loaded of them.

Changing the member re-homes every key of the model. The series that describe
keys (`router_cache_route_tracked_keys`, `router_cache_route_key_rpm`, and the
reuse and repeat-interval series) then describe set keys, or conversation
keys where there is no set; the others still count requests, and
`router_cache_route_picks_total` shows where a `shadow` model's requests
would go.

## Load cap by prompt work

`cache_route.max_pending_prompt_tokens`, for a model that keys by
conversation, adds a second test to the load cap of a request that walks a
conversation key's order: the prompt tokens the replica has still to compute,
the engine's `vllm:remaining_uncached_prefill_tokens` summed over its running
and queued requests at each metrics poll. The replica must be within
`max_inflight_delta` as before and, for a first turn, whose history holds
only the caller's messages, have no more pending tokens than the member's
value. A later turn has no such bound: its replica holds its prompt, and an
engine that prefills long prompts in parts computes the short rest beside
its pending work. When every replica within the in-flight
cap is over the bound, the one of them with the least pending serves. The
bound decides the replica a request takes first; where it goes when a tier
or a retry moves it on follows the in-flight cap alone.

The engine does not count a request it has not queued yet, so the router adds
to the figure the prompts of its own requests to the replica, only for the
gap in which the engine cannot show them: from selection to the first
generated token, the end of the request, or the fourth completed poll of that
replica, whichever comes first. Four polls are 3 to 4 seconds at the nominal
poll interval of one second, which covers the upload of a large body and the
work before the engine queues the request. A request the engine has already
queued is counted twice until then. A prompt counts at most 1,048,576 tokens,
by its text at four bytes a token, tool calls and outputs included, without
images, audio or files. The requests of the tool loop, and a request on the
replica that retries it after another failed, are in the engine's figure
alone.

A replica without a figure from the last 15 seconds is judged by
`max_inflight_delta` alone: an engine that does not export the gauge, a
failed poll, or a model without an overload policy, since the policy is what
starts the poll.

`router_backend_pending_prompt_tokens{model,enclave}` is the figure the router
uses for a replica, the engine's plus its own additions, as of the last
completed poll of an engine that exports the gauge. A failed poll leaves the
last value in place, while the router stops using a figure older than 15
seconds.
`router_cache_route_prompt_bound_moves_total{model}` counts the requests that
the bound sent to another replica than the in-flight cap alone would have
chosen; like the other cache-route counters it counts landed requests, and in
`shadow` mode the pick the model would have made.

## Shares by replica speed

`cache_route.speed_weights` gives each replica a share of the model's keys in
proportion to its prefill speed, so a pool of unequal GPUs sends more keys to
the faster ones. Without it every replica ranks first for the same share of
keys, whatever it runs on.

A replica's speed is what its own engines report: the prompt tokens they have
computed divided by the time their prefills took, both summed since the
engines started (`vllm:request_prefill_kv_computed_tokens` and
`vllm:request_prefill_time_seconds`, read at each metrics poll). The figure
covers the whole life of the engines, so it moves slowly, needs no window,
and reads the same on every router. A replica whose engines have computed
under 1,000,000 prompt tokens, that exports no such sums, or whose model has
no overload policy to start the poll, counts as typical: the geometric mean
of the known speeds, which moves little when one replica changes or leaves,
also in a pool of two kinds of GPU. A weight stays between half and four
times that typical speed. A pool with no known speed, or with equal ones,
ranks exactly as without the member.

The weights enter the rendezvous order of the set key and of the conversation
key alike: a key ranks a replica first with a probability proportional to its
weight. In one order, a weight that changes moves first ranks only to or from
that replica. A conversation in a set of several replicas can also move
between two other replicas, when the change puts a replica into its set or
takes one out. A replica's own speed is its weight whatever the others
report; a replica that counts as typical, or is held at a bound, follows the
typical speed as it moves.
The load cap still compares requests in flight as they are.

| `speed_weights` | Effect |
| --- | --- |
| omitted, `off` | Equal shares |
| `shadow` | Equal shares; the counter below shows what the weights would move |
| `enforced` | Shares by speed |

`router_cache_route_speed_homes_total{model,outcome}` counts landed keyed
requests while the member is `shadow` or `enforced`: `moved` when the weights
rest the key on another replica than the unweighted order, `same` otherwise.
A request whose conversation key is spread over its set counts by the set's
first replica. In `shadow` its `moved` share is the share of requests whose
replica by the weights differs from the one they have; it does not tell
whether that replica already holds their prompt. Enforcing, or going back,
costs a key a cold request when its new replica does not.
`router_backend_prefill_speed{model,enclave}` is the speed the router reads
for a replica, with no series while it counts as typical.

The speed is the engine's own, so it does not see how far a replica is from
the router.
