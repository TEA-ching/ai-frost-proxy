# ai-frost: a self-hosted companion for the ai-proxy vault

This fork of [Bifrost](https://github.com/maximhq/bifrost) turns the gateway into a
self-hosted companion of the **ai-proxy** Cloudflare Worker. It runs next to your
workloads (for example in a Kubernetes cluster that already hosts Ollama behind a
Cloudflare tunnel), configures itself from the ai-proxy vault, and rotates API keys with
a memory that the upstream open-source gateway lacks.

```
        ai-proxy Worker (Cloudflare)
        GET /ai.json.enc  (Bearer token = decryption password)
                 │
                 ▼
 ┌─ pod ──────────────────────────────────────────────────────────┐
 │  vault-sync ── downloads, decrypts in memory, reconciles ──┐   │
 │                                                            ▼   │
 │  gateway (Bifrost + frost) ◄── management API (admin login)    │
 │        ▲                                                       │
 └────────┼───────────────────────────────────────────────────────┘
          │ OpenAI-compatible API  (virtual key per client)
   Tolgee, scripts, ...        Ollama (in-cluster)   cloudflared tunnel
```

## What is added to Bifrost

Everything lives in `transports/frost/` and `companion/`; the gateway's startup path is
touched in two places only (three optional fields on `BifrostHTTPServer`, and one
`frost.Install(server)` call in `main.go`). With `FROST_KEY_HEALTH=false` the gateway
behaves exactly like upstream.

### 1. Key health memory (`transports/frost/keyhealth`)

Upstream Bifrost classifies every failed attempt and rotates keys **within one request**,
but forgets it afterwards: a revoked key, an account out of credit or a rate-limited key
is rediscovered by every new request, each paying a wasted upstream call. (Upstream's
cross-request "held keys" are part of its proprietary Enterprise edition; this package
implements the same idea on the open-source extension points `KeyPoolFilter`, `KeySelector`
and an `LLMPlugin`.)

| Failure class | Scope of the hold | Default duration |
| --- | --- | --- |
| `credential` (revoked key) | whole key | 1 h, doubling up to 24 h |
| `quota` (no credit) | whole key | 1 h, doubling up to 24 h |
| `rate_limit` (429) | key **and model** | the provider's `Retry-After` (capped at 10 min), else 5 s doubling up to 5 min |
| `model_access`, `model_gone`, `region_blocked` | key and model | 1 h, doubling up to 24 h |
| transient, timeout, caller fault, unknown | none | the key is not at fault |

* A hold **escalates only when a probe after it expires fails again**, so concurrent
  in-flight failures do not multiply the penalty; a success resets everything.
* When **every** key is held, the soonest-to-recover key is let through as a probe instead
  of failing the request with a 503.
* Per-model holds are skipped after a cross-provider fallback (the attempt trail does not
  say which model each attempt used): no hold is better than a wrong one.

Measured on the real gateway against a fake provider with a revoked key, a rate-limited key
and a healthy one (20 requests): stock Bifrost wastes **15–29** upstream calls, the
companion **2**. See `transports/frost/e2e`.

### 2. Prompt-cache affinity (`keyhealth.Selector`)

Providers cache prompt prefixes **per API key**. Stock Bifrost draws a weighted random key,
which scatters identical prefixes over the whole pool. The selector instead ranks keys with
**weighted rendezvous hashing** of an *affinity key*: a hash of the model, the system
prompt and the tool names (the first user message only when there is no system prompt).

* The same prompt prefix keeps choosing the same key; removing a key (held, disabled,
  deleted) only moves the prefixes that were bound to it.
* Key weights are honoured (a weight-3 key wins three times as often).
* `FROST_AFFINITY_FANOUT=N` spreads a hot prefix over the N best-ranked keys.
* Measured: 16 requests with one system prompt used **1** key (stock: 4 of 4), while 40
  requests with different prompts still spread over all 4.

### 3. `vault-sync` (`companion/vault-sync`)

A small, dependency-free Go program that keeps the gateway configured from the vault:

1. downloads `GET {VAULT_URL}/ai.json.enc` with `Authorization: Bearer $VAULT_TOKEN`; the
   token is also the OpenSSL `aes-256-cbc -pbkdf2 -iter 100000 -md sha256` password
   (same format as the ai-proxy `scripts/shell_vault.sh`); the decrypted vault is **never
   written to disk or logged**;
2. converts it: providers Bifrost implements natively keep their name, the others
   (`nvidia`, `sambanova`, `morph`, ...) become custom OpenAI-compatible providers;
   endpoints lose their `/v1`, `/v1beta` or `/v2` suffix (Bifrost appends it);
3. creates the keys with **stable IDs derived from the secret** (`fv-…`), a secret-free name
   (`provider:owner:last6`), a weight by tier (free 1, paid 2, premium/unlimited 3), and
   **disabled** when the key is `expired` or its `quotaResetAt` is still in the future;
4. reconciles through the management API: it creates, corrects and deletes, but **only
   objects it created** (hand-made providers such as an in-cluster Ollama, and hand-made
   keys, are never touched) and **refuses an empty vault** rather than pruning everything.

| Variable | Default | Meaning |
| --- | --- | --- |
| `VAULT_URL` | `https://ai-proxy.inet.pp.ua` | ai-proxy Worker |
| `VAULT_TOKEN` / `VAULT_TOKEN_FILE` | required | Bearer token and decryption password |
| `BIFROST_URL` | `http://127.0.0.1:8080` | gateway |
| `BIFROST_ADMIN_USER` | `admin` | gateway admin login |
| `BIFROST_ADMIN_PASSWORD` / `_FILE` | required | gateway admin password |
| `SYNC_INTERVAL` | `5m` | `0` syncs once and exits |
| `MAX_RETRIES` | `3` | per-provider `max_retries`; **a rate limit only rotates to another key within it**, so keep it ≥ 1 |
| `ALLOW_PRIVATE_PROVIDERS` | empty | providers allowed to use a private-network endpoint (SSRF protection otherwise) |

Flags: `-dry-run` (log what would change), `-force-providers` (update every provider;
needed to apply a changed User-Agent, which Bifrost redacts and so cannot compare),
`-restrict-models` (limit each key to the vault's model list).

### FROST_* settings of the gateway

| Variable | Default | Meaning |
| --- | --- | --- |
| `FROST_KEY_HEALTH` | `true` | master switch for the whole companion |
| `FROST_AFFINITY` | `true` | prompt-cache affinity |
| `FROST_AFFINITY_FANOUT` | `1` | number of keys a hot prefix spreads over |
| `FROST_HOLD_RATE_LIMIT_BASE` / `_MAX` | `5s` / `5m` | Go durations; same pattern for `CREDENTIAL`, `QUOTA`, `MODEL` |
| `FROST_MAX_RETRY_AFTER` | `10m` | cap on a provider's `Retry-After` hint |

## Deploying on Kubernetes

Images (multi-arch, built by `.github/workflows/frost-docker.yml`):
`sctg/ai-frost-proxy` and `sctg/ai-frost-vault-sync`.

```bash
kubectl create namespace ai-frost
cp companion/deploy/k8s/secret.example.yaml secret.yaml   # fill in, do not commit
kubectl -n ai-frost apply -f secret.yaml
kubectl -n ai-frost apply -k companion/deploy/k8s
```

* `configmap.yaml` holds the static configuration: admin auth, SQLite stores, and an
  `ollama` provider pointing at `http://ollama.ollama.svc.cluster.local:11434` (edit the
  URL to your service). Providers and keys of the vault are added by `vault-sync`.
* Inference requires a **virtual key** (`enforce_auth_on_inference`). Create one in the UI
  (port 8080) or by API, with `key_ids: ["*"]` so it can use every synced key, and give
  it to your clients as a Bearer token:

  ```bash
  curl -X POST http://ai-frost:8080/api/governance/virtual-keys \
    -H "Authorization: Bearer <admin session token>" -H "Content-Type: application/json" \
    -d '{"name":"tolgee","provider_configs":[{"provider":"nvidia","weight":1,"allowed_models":["*"],"key_ids":["*"]}]}'
  ```
* Expose the Service through your existing cloudflared tunnel with an ingress rule
  `service: http://ai-frost.ai-frost.svc.cluster.local:8080`.
* Clients address models as `provider/model`, e.g. `nvidia/nvidia/nemotron-3.5-super-vl-120b-a12b`
  or `cohere/command-a-plus-05-2026`.

## Building and testing

The repository is ahead of its published Go modules, so build with a local workspace (as
`transports/Dockerfile.local` does):

```bash
go work init ./core ./framework ./transports && for d in plugins/*/; do [ -f "$d/go.mod" ] && go work use "$d"; done
mkdir -p transports/bifrost-http/ui && echo '<!-- placeholder -->' > transports/bifrost-http/ui/index.html   # the real UI is built by the Dockerfile
cd transports && go test ./frost/... \
  && CGO_ENABLED=1 go build -tags sqlite_static -o /tmp/frost-gateway ./bifrost-http \
  && FROST_GATEWAY_BIN=/tmp/frost-gateway go test ./frost/e2e/ -v
cd ../companion/vault-sync && GOWORK=off go test ./... \
  && FROST_GATEWAY_BIN=/tmp/frost-gateway GOWORK=off go test ./e2e/ -v
```

The end-to-end tests are skipped unless `FROST_GATEWAY_BIN` points to a built gateway.

## Staying in sync with upstream

`upstream` is `maximhq/bifrost`. The fork's diff against it is small by design: the two
touch points in `transports/bifrost-http/` plus the new directories `transports/frost/`,
`companion/` and three workflow files. Rebase or merge `upstream/main`, then re-run the
end-to-end tests: they will show immediately if an upstream change affected key rotation.

## Known limits

* Key-health state is **in memory, per process**: a restart forgets the holds (they are
  relearned from the first failures). Vault-driven facts (expired keys, quota resets) are
  re-applied by `vault-sync` and survive.
* A changed provider `User-Agent` is applied by `-force-providers` (Bifrost redacts
  header values, so drift cannot be detected).
* The Enterprise features of Bifrost (adaptive routing, circuit breaker) are not part of
  the open-source code and are not provided here.
