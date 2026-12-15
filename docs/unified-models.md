# Unified model routing

`routing.unified-models` is opt-in. It presents a canonical catalog while keeping
existing provider-specific request IDs registered. It applies to streaming,
non-streaming and token-count requests. Manual credential pins retain their
existing semantics.

```yaml
routing:
  unified-models:
    enabled: true
    bare-names: false
    expose-legacy: false
    models:
      - id: deepseek-v4.1-flash
        routes:
          - provider: opencode-go
            source: opencode-go/deepseek-v4.1-flash
            model: deepseek-v4.1-flash
            plan: included
          - provider: command-code
            source: commandcode/deepseek/deepseek-v4.1-flash
            model: deepseek/deepseek-v4.1-flash
            plan: metered
```

`source` must already be registered for that credential. `model` is its verified
upstream wire ID. Do not map different versions, high-speed variants or preview
models to one canonical ID. Provider model catalogs demonstrate advertised
identity; a live generation request is still necessary to prove access.

Set `plan: free` for a route the provider serves at no charge regardless of
account allowance. Use `included` for subscription allowance and `metered` for
usage-based billing.

The default public ID is `cliproxy/deepseek-v4.1-flash`. `bare-names: true`
changes discovery to `deepseek-v4.1-flash`. This changes canonical IDs, so update
clients using them. Existing provider-specific IDs remain usable. Enable
`expose-legacy` to also list those IDs. The management provider page exposes all
three switches. Its dedicated PATCH endpoint edits only existing boolean lines,
creates a private timestamped backup, and preserves the rest of the document.

## Selection

1. Require an enabled credential, an executor, the registered source model and no
   active model/credential cooldown.
2. Exclude routes with fresh provider reports of exhausted windows or credit
   balances. Free routes are exempt from this check and still show reported
   quota in the management API. Upstream failures still trigger cooldowns.
3. Prefer free and included plans. An included plan loses this preference when
   a known binding window has less than 5% remaining.
   Missing quota does not force a subscription request onto a metered relay.
4. Within that plan preference, a higher route `priority` takes precedence.
   Use it to prefer a native subscription over another included relay. With
   equal priorities, prefer fresh known capacity over unknown capacity.
   Unknown is not unlimited.
   Codex credentials are ranked from their usage observations (response headers,
   plus background wham/usage probes when the quota-aware strategy is active), so
   equal-priority Codex accounts are balanced by remaining headroom, not credential ID order.
   Claude credentials are ranked the same way from their `anthropic-ratelimit-unified-*`
   response headers (five-hour and seven-day windows). Claude has no usage probe, so an
   observation counts for 30 minutes and a window whose reset has passed is unknown.
   These windows only rank Claude credentials; exclusion stays with the Claude cooldowns,
   which know when a rejection covers one model family or overage only.
5. Compare binding-window headroom adjusted for observed allowance depletion and
   time until reset. Scores are grouped into 5% bands to reduce trivial switches.
6. Use stable credential ordering for ties. Retry a different eligible route for
   capacity, rate-limit, server and transport failures before streaming begins.
   An invalid request is terminal. HTTP 402 and structured HTTP 400 errors with
   `insufficient_quota` or `billing_hard_limit_reached` permit credit fallback.
   Message text alone does not.

Native account reports refresh in the background every five minutes. Selection
never performs network calls. Reports expire after ten minutes or an earlier
expiry declared by their source. A passed reset makes that bucket unknown until
refreshed. Reports are account-wide,
not per-model token grants. Model token burn is a bounded ten-minute observation;
it is shown separately because tokens cannot be converted to provider allowance
without a documented conversion. Allowance depletion compares consecutive
reports of the same window and reset, including usage outside this proxy.

When `routing.policy.enabled` is true, the policy's `auth-order` for a route's provider
(the model's `model-overrides` entry, else `defaults`) orders credentials of that provider
inside the same plan tier and priority, ahead of capacity ranking. Unlisted credentials
follow the listed ones with `include-remaining-auth: true` and are left out without it.
Plan tiers across providers and providers without an `auth-order` rank as before.

`GET /v8/management/routing/unified-models` explains each route, its eligibility,
plan, quota freshness, binding remaining fraction, depletion and observed model
token rate. `GET /v8/management/routing/traces` proves the actual attempts.
These management endpoints require authentication. They never return API keys.

This feature does not change the routing policy of legacy model IDs. In
particular, existing Claude OAuth-first ordering remains in effect.
# Private allowance snapshots

Routes can set `subscription-only: true` with `auth-kind: oauth`. Such a route
requires the provider's `is_subs_active` boolean to be true. Missing or inactive
subscription status excludes the credential even while its model registration
is cached. This prevents a subscription route from silently using ordinary
API billing. Meta Muse publishes this status when its OAuth device credential
is exchanged for the Muse Code inference key.

`routing.allowances` can configure `collector-key`, `service-url` and
`service-key`. Use distinct random tokens of at least 32 characters. The
collector key grants only the two read-only capacity endpoints,
`GET /capacity/v1/collect` and `GET /capacity/v1/models`; it grants no management
or inference access. Its reports contain opaque credential indexes, provider
provenance, account or model scope and observation expiry. Shared protocol
credentials are grouped into one allowance account.

The independent model-capacity service reads that collector and exposes an
authenticated `/v1/allowances` snapshot. CLIProxy reads it in the background,
preserving the original observation time. If the service is unreachable or
expired, native quota refresh remains available. No network calls occur during
request selection. Missing provider adapters remain unknown.

Claude credentials appear in the snapshot from the rate-limit headers their last
response carried, with no upstream call. Each entry ages from the time of that
response and expires after 15 minutes, so an idle Claude credential reports no
allowance. A per-model weekly window (`7d_*`, Fable's is `7d_oi`) is scoped to the
credential's registered models of that family.

`GET /capacity/v1/models` uses the same collector key and the same five-minute
snapshot cache and returns, for every model any enabled credential can serve, a
`pool`, `units`, the binding window and fraction, `reset_at`, `observed_at` and
`signal` (`ok`, `none` or `stale`). Units are Claude Pro accounts: the sum over
enabled accounts of the account's scarcest window times its plan weight
(`routing.allowances.plan-weights`; see `config.example.yaml` for the defaults
and which are guesses). The spent share of a window counts as recovered in
proportion to how close its reset is: nothing when the reset is an hour or more
away, everything at the reset. effective = remaining + (1 - remaining) x
max(0, 1 - reset_in / 1h). A window the upstream rejected (a 429) is empty with no
recovery credit until its reset has passed, and it stays empty even after a healthy
response for another model; only a newer response that carries that window
replaces it. A model with no usable
signal reports `none` and zero units, which is not the same as an empty pool.

Keep these private keys in runtime configuration only. They are excluded from
the general JSON configuration response. The public provider-plan-catalog is a
separate static program with no account connector or private runtime secrets.
