# llm-gateway

An OpenAI-compatible gateway in Go that sits between your apps and LLM providers. Apps call one endpoint with one key. The gateway:
- picks the provider;
- fails over when a provider is down;
- stops calling a provider that keeps failing;
- enforces per-key limits;
- caches deterministic answers;
- records what every request cost.

It uses only the Go standard library, so there are no dependencies to audit. That includes the AWS Bedrock adapter: SigV4 signing, STS web identity and the event-stream decoder are written by hand rather than pulled in from the AWS SDK. It also includes the Azure OpenAI adapter, whose Microsoft Entra ID auth (client credentials, workload identity and managed identity) is written without the Azure SDK.

```
app ──► POST /v1/chat/completions  (any OpenAI SDK; model = a route alias like "smart")
           │ auth: hashed per-app keys → allowed routes, max_tokens cap
           │ rate limits: requests/min and tokens/min per key (reserve, then settle on real usage)
           │ cache: temperature-0 requests, scoped per key, concurrent duplicates collapsed
           ▼
        route "smart": anthropic/claude-sonnet-5-5 → openai/gpt-5      (priority or round-robin)
           │ skip targets that can't serve the request (e.g. tools on a text-only adapter)
           │ skip targets whose circuit breaker is open
           │ timeout / 5xx / 429 → next target;  400 → straight back to the app
           ▼
        provider adapters: OpenAI-compatible (OpenAI, Groq, vLLM, Ollama…) · Anthropic (translated, incl. streaming)
                           · AWS Bedrock Converse (translated, incl. tools and streaming; SigV4, keyless via IRSA/OIDC)
                           · Azure OpenAI (passthrough, incl. streaming; api-key, or keyless Entra ID via managed
                             identity, workload identity or a client secret)
```

## Behaviour worth knowing

| Situation | What happens | Why |
|---|---|---|
| Provider returns 5xx, 429, times out, or rejects our provider key | Next target in the route | Another provider may well succeed |
| Provider returns 400, 413 or 422 | Error goes straight back to the app | A malformed request fails everywhere; retrying only adds latency and cost |
| Provider fails 3 times in a row | Circuit opens for 30 s (or the provider's `Retry-After`, if longer); one probe request then decides | Stops queueing requests behind a dead provider |
| Probe request abandoned by its client | Probe slot released | Otherwise the breaker would stay half-open forever |
| Stream fails **before** the first chunk | Fails over like any other request | The app hasn't seen anything yet |
| Stream fails **after** the first chunk | Stream ends with an error event; no failover | Splicing a second model's answer onto the first would produce text no model wrote |
| Streaming timeout | Applies to the first chunk only | A long answer may legitimately stream for minutes |
| Client disconnects | Upstream request is cancelled | No paying for tokens nobody reads |
| Request uses tools, images or `n>1` and the target is the Anthropic adapter | That target is skipped | It translates text chat only, and says so rather than guessing |
| Request uses images, `n>1`, `response_format` or `tool_choice: "none"` and the target is Bedrock | That target is skipped | Converse can't express these faithfully (tools themselves are translated) |
| Azure OpenAI's content filter blocks the prompt | 400 with `"code": "content_filter"` straight back to the app | Retrying a prompt that one provider's safety system blocked on other providers until one accepts it is a policy decision, not something a gateway should do silently |

**Keys and policy.**
- Client keys are stored only as SHA-256 hashes (`llm-gateway new-key` prints a key and its hash).
- Client keys are never forwarded upstream; provider keys come from environment variables.
- Each key has the routes it may use, `rpm`, `tpm` and a `max_tokens` cap. The cap is injected when the client omits it, so it can't be bypassed by leaving it out.
- Unknown config fields are rejected at startup: a typo like `"rmp"` would otherwise silently mean "unlimited".

**Token limits** can't be known until the answer arrives. Each request reserves an estimate of prompt size plus `max_tokens`. Afterwards it settles against the provider's reported usage: an overestimate is refunded, and an underestimate becomes debt the key waits out.

**Cache.**
- Only requests with `temperature: 0` are cached, and never when the client sends `Cache-Control: no-store`.
- Entries are scoped per key, so one tenant can never receive, or time, another tenant's response.
- When ten identical requests arrive at once, one upstream call serves all ten.

**Audit log.** One JSON line per request:
- key and route;
- the provider that answered and every attempt with its outcome;
- token counts, cache result and latency.

Prompt and completion text are never logged.

**Metrics** (Prometheus, on a separate internal listener):
- requests by route and status;
- upstream attempts by outcome;
- latency and time to first token;
- tokens by key and provider;
- cache hits;
- rate-limit rejections;
- breaker state.

## Tests

```
go test ./...          # 93 tests (+60 table subtests, incl. 32 AWS SigV4 test vectors), with fake upstreams for every failure mode above
go test -race ./...    # run in CI
```

The tests start real HTTP servers as fake providers. The fakes can:
- go down or rate-limit;
- hang before the first byte;
- drop the connection mid-stream;
- report more tokens than estimated.

I checked that the tests catch regressions by breaking the code on purpose:
- removing per-key cache scoping;
- making the breaker never open;
- leaking the gateway's own usage chunk;
- retrying 400s elsewhere.

Each of those changes makes a test fail.

**Overhead.** On a laptop over loopback, `go test -bench GatewayOverhead` measured about 0.3 ms per request, including the extra HTTP hop. That's negligible next to model latency.

## Run it

```bash
go run ./cmd/llm-gateway new-key                 # put the sha256 in gateway.json, give the key to the app
cp gateway.example.json gateway.json             # edit providers, routes, keys
ANTHROPIC_API_KEY=... OPENAI_API_KEY=... go run ./cmd/llm-gateway -config gateway.json
```

```python
from openai import OpenAI
client = OpenAI(base_url="http://localhost:8080/v1", api_key="sk-gw-...")
client.chat.completions.create(model="smart", messages=[{"role": "user", "content": "Hi"}])
```

Docker: `docker build -t llm-gateway . && docker run -v $PWD:/config -p 8080:8080 llm-gateway`. The image is distroless, runs as non-root, and works with a read-only root filesystem.

## Bedrock

`"kind": "bedrock"` sends requests to the [Bedrock Runtime Converse API](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html). One request shape covers every model family on Bedrock, so the route's `model` is a Bedrock model ID or inference-profile ARN. See `gateway.bedrock.example.json`.

```
POST https://bedrock-runtime.{region}.amazonaws.com/model/{modelId}/converse          (stream: false)
POST https://bedrock-runtime.{region}.amazonaws.com/model/{modelId}/converse-stream   (stream: true)
     model ID escaped as one path segment: anthropic.claude-3-5-sonnet-20240620-v1%3A0
     signed with SigV4, service "bedrock"
```

```bash
# static keys (local dev)                       # keyless: EKS IRSA sets these for the pod
AWS_REGION=us-east-1                             AWS_REGION=us-east-1
AWS_ACCESS_KEY_ID=...                            AWS_ROLE_ARN=arn:aws:iam::123456789012:role/llm-gateway
AWS_SECRET_ACCESS_KEY=...                        AWS_WEB_IDENTITY_TOKEN_FILE=/var/run/secrets/eks.amazonaws.com/serviceaccount/token
AWS_SESSION_TOKEN=...   # optional
```

How it works, in four small packages under `internal/aws/` (standard library only):

- **`sigv4`: signing.** It builds the canonical request: method, path, query, sorted lower-case headers and the body's SHA-256. The path is URI-encoded a second time, so `%3A` becomes `%253A`, as every AWS service except S3 expects. Next comes the string to sign: algorithm, timestamp, scope and the hash of the canonical request. The signing key is the secret run through an HMAC chain over date, region, service and `aws4_request`. Last comes the signature and the `Authorization` header. It sets `X-Amz-Date`, `X-Amz-Content-Sha256`, and `X-Amz-Security-Token` when the credentials are temporary.
- **`credentials`: where keys come from.** The order matches the AWS SDKs:
  - first, static keys from the environment;
  - otherwise web identity: read the token file, POST `AssumeRoleWithWebIdentity` to STS (unsigned; the JWT is the proof), parse the XML.

  The token is sent in the form body, never in a URL. The token file is re-read on every refresh because Kubernetes rotates it. Credentials are cached and refreshed 5 minutes before they expire. One refresh serves all concurrent requests, and if STS is down while the old keys are still valid, the old keys keep working.
- **`eventstream`: decoding ConverseStream.** The stream is AWS's binary framing, not SSE. Each frame is a 12-byte prelude (total length, header length, CRC-32 of those 8 bytes), the headers, the payload and a CRC-32 of the whole message. Both CRCs are checked, and a mismatch ends the stream with an error. The decoder checks the prelude CRC before it trusts the lengths, and it caps a frame at 16 MiB.
- **`bedrocktest`: fakes for the tests.** A fake Bedrock recomputes the SigV4 signature of every request from the request it actually received. It returns canned Converse JSON or event-stream frames, and it can inject errors. A fake STS goes with it.

**Translation (OpenAI ↔ Converse)**

| OpenAI | Converse | Notes |
|---|---|---|
| `system` messages | `system: [{text}]` | |
| `user` / `assistant` text | `messages[].content: [{text}]` | consecutive same-role turns are merged; Converse requires alternation |
| `assistant.tool_calls[]` (arguments as a JSON **string**) | `toolUse {toolUseId, name, input}` (input as a JSON **object**) | arguments that aren't a JSON object → 400, not forwarded |
| `role: tool` + `tool_call_id` | `toolResult` block in a **user** turn | parallel results are merged into one turn |
| `tools[].function` | `toolConfig.tools[].toolSpec` (`inputSchema.json`) | |
| `tool_choice` `auto` / `required` / `{function:{name}}` | `auto` / `any` / `tool:{name}` | |
| `max_tokens`, `temperature` (capped at 1), `top_p`, `stop` | `inferenceConfig` | |
| response `text` + `toolUse` blocks | `message.content` + `tool_calls` | `content: null` for a tool-only answer |
| `stopReason` | `finish_reason` | `end_turn`/`stop_sequence` → `stop`, `max_tokens` → `length`, `tool_use` → `tool_calls`, guardrail/content filter → `content_filter` |
| `usage.inputTokens` / `outputTokens` | `usage.prompt_tokens` / `completion_tokens` | feeds the token budgets and `gateway_tokens_total`; stream usage comes from the final `metadata` event |
| stream events (`messageStart`, `contentBlockStart/Delta`, `messageStop`, `metadata`) | `chat.completion.chunk` (text deltas, `tool_calls[i]` deltas with `index`) | |

**Not translated.** The adapter's `Supports` refuses these, so the router skips Bedrock for the request and doesn't guess:
- images or other non-text parts;
- `n > 1`;
- `response_format` other than text;
- `tool_choice: "none"` (Converse has no equivalent);
- roles other than system, user, assistant and tool.

These are silently dropped, as the Anthropic adapter also does: `seed`, penalties, `logprobs`, `parallel_tool_calls`, `user`.

Bedrock-only features aren't exposed: guardrails, prompt caching (cache token counts aren't mapped), reasoning blocks and `additionalModelRequestFields`.

**Errors → router semantics**

| Bedrock | Gateway status | Router |
|---|---|---|
| `ValidationException` | 400 | straight back to the client; breaker untouched |
| `ThrottlingException`, `ModelNotReadyException`, `ServiceQuotaExceededException` | 429 | next target; counts toward the breaker |
| `AccessDeniedException`, `UnrecognizedClientException`, `InvalidSignatureException`, `ExpiredTokenException` | 403 | next target (our IAM/config problem, not the request's) |
| `ResourceNotFoundException` | 404 | next target (e.g. model not offered in this region) |
| `InternalServerException`, `ServiceUnavailableException`, `ModelErrorException`, `ModelTimeoutException`, other 5xx | 500 / 503 / 502 / 504 | next target; counts toward the breaker |
| stream exception event (`throttlingException`...) or bad CRC | same mapping, or 502 | before the first chunk: failover. After it: the stream ends with an error event |
| STS / credential failure | transport error | next target |

Upstream error messages are scrubbed of our secret key and session token before they reach logs or clients. This is not hypothetical: AWS's `InvalidSignatureException` message quotes the canonical request, and that includes the session token. A test checks it.

**IAM: how the pieces fit**

| Piece | What it is | Where it lives |
|---|---|---|
| OIDC identity provider | Lets IAM trust tokens from your EKS cluster or `token.actions.githubusercontent.com` | IAM, once per cluster/org |
| Role + trust policy | Who may assume it: `sts:AssumeRoleWithWebIdentity`, conditioned on the token's `aud` (`sts.amazonaws.com`) and `sub` (`system:serviceaccount:<ns>:<sa>` or `repo:<org>/<repo>:ref:refs/heads/main`) | IAM |
| Permissions policy | What the role may do: only invoke the listed models (below) | attached to the role |
| Service account annotation / workflow step | `eks.amazonaws.com/role-arn` on the pod's service account (EKS then injects `AWS_ROLE_ARN` and the token file). In GitHub Actions, write the job's OIDC token to a file and set the two variables, or let `aws-actions/configure-aws-credentials` export temporary keys | your cluster / workflow |
| Bedrock model access | The account must be granted access to each model | Bedrock console, per region |

Least-privilege permissions policy (`Converse` is authorised as `InvokeModel`, `ConverseStream` as `InvokeModelWithResponseStream`):

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Sid": "InvokeOnlyApprovedModels",
    "Effect": "Allow",
    "Action": ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"],
    "Resource": [
      "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-3-5-sonnet-20240620-v1:0",
      "arn:aws:bedrock:eu-west-1::foundation-model/anthropic.claude-3-5-sonnet-20240620-v1:0"
    ]
  }]
}
```

Foundation-model ARNs have no account ID. If a route uses a cross-region inference profile, the policy must list the profile ARN (`arn:aws:bedrock:<region>:<account>:inference-profile/...`) **and** the foundation-model ARN in every region the profile can route to.

**Tests.** I measured these with `go test -count=1 ./...` on Go 1.27.3 / Windows 11. All pass.
- `sigv4`: 7 tests.
  - AWS's own SigV4 test suite: 32 cases, vendored unmodified from `awslabs/aws-c-auth` (`testdata/SOURCE.txt` says which and why). Each case checks the canonical request, the string to sign and the signature.
  - The AWS docs' signing-key example.
  - Tampering: changing the signature, the body, a signed header, the path, the token or the timestamp each makes verification fail.
- `eventstream`: 4 tests, including AWS's event-stream vectors from `aws-sdk-go-v2` (5 must decode, 4 corrupted must fail their CRC), plus hand-built frames, bit flips and truncation.
- `credentials`: 7 tests.
  - env keys, and a missing variable failing loudly;
  - web identity against a fake STS, including a rotated token file;
  - STS error codes, with the token kept out of errors;
  - early refresh with a fake clock, 20 concurrent callers making 1 fetch, and fallback only while the old keys are still valid.
- `provider` (Bedrock): 8 tests.
  - text and tool translation both ways, streaming text and tool-call deltas;
  - 10 error types mapped;
  - stream exceptions and a corrupted frame;
  - a wrong secret rejected by the fake, with no credentials left in the error.
- `gateway` (end to end): 9 tests.
  - throttling fails over to another provider;
  - 5xx opens the breaker;
  - `ValidationException` is not retried;
  - a stream throttled before its first chunk fails over, and a failure after it doesn't;
  - keyless web identity → STS → signed streaming, with credentials cached across requests and tokens counted in metrics;
  - no secrets in logs;
  - config validation, including that `gateway.bedrock.example.json` stays valid.

I checked that these tests can fail by breaking the code on purpose. Each of these changes makes at least one test fail:
- removing the error scrubbing;
- single-encoding the canonical path;
- treating throttling as a 400;
- skipping the message CRC;
- refreshing credentials only at expiry;
- making the fake accept any signature;
- not merging same-role turns;
- dropping the `%#v` redaction.

**Honest limits.**
- **Never run against real AWS.** There were no AWS credentials on the machine it was built on. The signer matches AWS's published test vectors, and the decoder matches AWS's event-stream vectors. The Converse and STS shapes follow the API reference. But the fakes are mine, so a mismatch between them and the real service would go unnoticed until the first live call.
- The fake Bedrock checks signatures with this package's own canonicalisation. The AWS test vectors, not the fake, are what show that canonicalisation is correct.
- No path normalisation in the signer (`/./`, `//`). The gateway never builds such paths, so the 6 suite cases that test it are left out.
- Only env keys and web identity are supported. Not supported: `~/.aws` profiles, SSO, ECS/EC2 instance metadata, EKS Pod Identity, and `AWS_STS_REGIONAL_ENDPOINTS`.
- No retries on the same provider. A throttle fails over to the next target, as for every other provider, so a Bedrock-only route returns the 429/502 to the client.
- `-race` was not run locally (no cgo on this machine). CI is set up to run it, but it has not run on this change yet.

## Azure OpenAI

`"kind": "azure"` sends requests to [Azure OpenAI](https://learn.microsoft.com/en-us/azure/ai-foundry/openai/api-version-lifecycle). The bodies are OpenAI's, so requests and responses pass through unchanged, including Azure's `prompt_filter_results` and `content_filter_results` annotations. A route target's `model` is the **deployment name**. See `gateway.azure.example.json`.

```
api_version "v1" (default)    POST https://{resource}.openai.azure.com/openai/v1/chat/completions
                                   deployment name in the body's "model"; no api-version parameter
api_version "2024-10-21"      POST https://{resource}.openai.azure.com/openai/deployments/{deployment}/chat/completions?api-version=2024-10-21
```

**Which route.** Microsoft's API reference lists `v1` as the latest GA data-plane API. It has been available since August 2025 and has no monthly `api-version` to bump. `2024-10-21` is the last dated GA inference version. Sources: [API lifecycle](https://learn.microsoft.com/en-us/azure/ai-foundry/openai/api-version-lifecycle) and [reference](https://learn.microsoft.com/en-us/azure/ai-foundry/openai/reference), both checked 19 Nov 2026. So `v1` is the default. Dated versions, including `-preview` ones, are still accepted for resources or policies pinned to them. On the dated route the deployment name is path-escaped.

**Auth.**

| `"auth"` | How | Environment |
|---|---|---|
| `api_key` (default) | `api-key` header | the variable named by `api_key_env` |
| `entra` + client secret | OAuth2 client credentials: `POST https://login.microsoftonline.com/{tenant}/oauth2/v2.0/token`, scope `https://cognitiveservices.azure.com/.default` | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, `AZURE_CLIENT_SECRET` |
| `entra` + workload identity (AKS, GitHub OIDC) | the same grant, with the federated JWT as `client_assertion` and `client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer`. The file is re-read on every refresh because Kubernetes rotates it | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, `AZURE_FEDERATED_TOKEN_FILE` |
| `entra` + managed identity (Container Apps, App Service) | `GET $IDENTITY_ENDPOINT?resource=https://cognitiveservices.azure.com&api-version=2019-08-01` with `X-IDENTITY-HEADER` | injected by the platform; `AZURE_CLIENT_ID` picks a user-assigned identity |

The sources are tried in that order, which is the order azidentity's `DefaultAzureCredential` uses. A missing or half-set environment fails at startup. `AZURE_AUTHORITY_HOST` overrides the authority for sovereign clouds.

Token handling:
- Tokens are cached and refreshed 5 minutes before they expire. One refresh serves all concurrent requests.
- If Entra is down while the old token is still valid, the old token keeps working.
- The secret and the assertion go in the POST body, never in a URL.
- `entra.Token` prints as `entra.Token{expires ...}` under `%v` and `%#v`, so a careless log line can't leak it.
- Token-endpoint errors keep only the OAuth code and the `AADSTS...` description.

**Errors → router semantics**

| Azure OpenAI | Gateway | Router |
|---|---|---|
| 400 `content_filter` / innererror `ResponsibleAIPolicyViolation` | 400, `"code": "content_filter"`, and a message listing the filtered categories (`ContentFilterError`) | straight back to the client; breaker untouched |
| other 400 | 400 | straight back to the client |
| 429 | 429, with `RetryAfter` from `retry-after-ms` (else `Retry-After`) | next target; the breaker stays open for at least that long |
| 401 / 403 (key, token or missing role assignment), 404 `DeploymentNotFound` | same | next target (our config, not the request) |
| 5xx | same | next target; counts toward the breaker |
| no Entra token | transport error | next target; Azure is not called unauthenticated |
| 200 with `finish_reason: "content_filter"` (output filtered) | passed through | the OpenAI SDKs already understand it |

**Streaming.** Azure's first SSE event carries only `prompt_filter_results`, with no choices. The adapter holds it back and sends it together with the first real chunk. If it went out on its own, it would become the gateway's commit point, and a stream that died before the model wrote anything could no longer fail over.

**Deploy on Azure Container Apps** (`deploy/azure/`, Terraform, azurerm 4.x):
- An Azure OpenAI account with **local (key) auth disabled** and a custom subdomain, plus one model deployment.
- A user-assigned managed identity with two roles: **Cognitive Services OpenAI User** on that one account (inference only), and **Key Vault Secrets User** on the vault.
- Key Vault (RBAC mode, purge protection) holds the gateway config. It also holds an api.openai.com fallback key, but only if you supply one. The Container App references both by `versionless_id`, resolved by the identity, and mounts the config as a file.
- Ingress is external with `allow_insecure_connections = false` (HTTPS only). The metrics port isn't exposed. An IP allow-list is optional.
- Log Analytics for the Container Apps environment, and for the OpenAI account's audit logs and metrics.
- The image must be pinned by digest.

```bash
cd deploy/azure
terraform init && terraform apply -var 'image=ghcr.io/you/llm-gateway@sha256:...' \
  -var 'client_key_sha256={"internal-tools":"<sha256 from llm-gateway new-key>"}'
```

**Tests.** I measured these with `GOFLAGS=-p=1 go test -count=1 ./...` and `terraform test`, on Go 1.27.3, Terraform 1.17.2 and azurerm 4.81.0 under Windows 11. All pass.
- `entra`: 8 tests (+4 subtests).
  - client secret and workload identity against a fake token endpoint: form fields, nothing in the URL, the rotated JWT re-sent;
  - managed identity: `X-IDENTITY-HEADER`, `expires_on` as a string;
  - a wrong secret gives an `AADSTS` error without the secret;
  - refresh 5 minutes early on a fake clock;
  - 20 concurrent callers make 1 token request;
  - fallback only while the old token is valid;
  - half-set environments rejected.
- `provider` (Azure): 9 tests (+7 subtests).
  - URL building for both routes (escaping, api-version);
  - api-key and bearer auth;
  - a token failure fails over without calling Azure;
  - 7 error mappings, including `retry-after-ms` vs `Retry-After`, and content filter → `ContentFilterError{jailbreak, violence}`;
  - the key scrubbed from echoed errors;
  - streaming passthrough, and the annotation event not being the commit point.
- `gateway` (end to end): 7 tests.
  - a 429 with `retry-after-ms: 90000` fails over and holds the breaker open past the 5 s cooldown, then one probe closes it;
  - 5xx fails over;
  - content filter → 400 `content_filter`; the next provider is never called and the breaker stays closed;
  - streaming with token accounting;
  - workload identity → Entra → bearer to a key-disabled fake: the token is cached across requests and refreshed at 56 minutes, an Entra outage fails over, and nothing secret reaches the logs;
  - config validation, including that `gateway.azure.example.json` stays valid.
- `terraform test`: 8 runs with `mock_provider "azurerm"`. `terraform fmt -check` and `validate` also pass.
  - OpenAI local auth disabled;
  - the identity's role and its scope;
  - Key Vault references only (no inline secret values), and `AZURE_CLIENT_ID` set;
  - the generated gateway config uses `auth: entra` and no `api_key_env`;
  - ingress HTTPS-only;
  - Key Vault RBAC and purge protection, and the Log Analytics wiring;
  - the fallback key only via Key Vault;
  - an unpinned image and a malformed key hash rejected.

I checked that these tests can fail by breaking the code on purpose. Each of these changes makes at least one test fail:
- a token cache that ignores expiry (3 `entra` tests and the end-to-end test fail);
- refreshing only at expiry;
- ignoring `retry-after-ms`;
- dropping the content-filter mapping;
- sending the annotation event on its own;
- dropping the token's `%#v` redaction;
- omitting `client_assertion_type`;
- in Terraform: enabling local auth, allowing insecure ingress, or putting an API key in the gateway config (3 runs fail).

**Honest limits.**
- **Never run against real Azure.** There was no Azure subscription on the machine it was built on, so nothing was deployed and `terraform apply` was never run for real. The fakes follow Microsoft's documented wire formats, but they are mine. A mismatch with the real services would go unnoticed until the first live call.
- `terraform test` uses a mocked provider. It shows what the configuration asks for, not that Azure accepts it. Model and SKU availability in a region, role-assignment propagation delay and quota are all untested.
- The Terraform state holds the gateway config and, if used, the fallback key. Use a remote backend with encryption and restricted access.
- Only the chat completions endpoint is proxied, as for every other provider. The Responses API, embeddings and Azure "On Your Data" extensions are not.
- Only the three credential sources above are supported. Not supported: the Azure CLI or other developer credentials, client certificates, and IMDS (VM) managed identity.
- `-race` was not run locally (no cgo on this machine). CI runs it.

## Limits, and what I'd do next

- Rate limits and cache are per instance. With several replicas, move both to Redis (or route each key to one replica). The bucket and LRU interfaces are small for that reason.
- The Anthropic adapter translates text chat only. Tool calls would be the next translation to add (the Bedrock adapter already translates them, so that mapping can be reused).
- No semantic cache. Exact-match caching is predictable, and a similarity threshold means sometimes answering a different question.
- Policy is static config. The natural next step is OPA or a policy webhook for per-request decisions (data classification, PII routing to the local model).
