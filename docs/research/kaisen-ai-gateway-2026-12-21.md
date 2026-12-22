# Kaisen AI gateway: should built apps call Claude at runtime?

Research only, 2026-12-21. Nothing here is built. Items marked (unverified) came from search snippets or vendor pages and need a second source before we rely on them.

## Recommendation in one paragraph

Build a small platform proxy (option b) in the PicoPaaS API, off by default per project, that injects the project's own Anthropic key, issues one revocable token per app, and enforces a daily spend cap, a model allowlist and size/rate caps. Ship it with an `fd.ai` helper in the foundation library so the builder has one blessed way to add chat or text generation. Don't self-host LiteLLM (option c) and don't depend on Anthropic workspaces (option d) for the MVP. Option a (the user's own key as an app secret) stays available as the escape hatch and the answer for anything the gateway doesn't cover. Effort: M for the MVP, with a clean S-sized first slice (text only, non-streaming) if Chas wants to dip a toe in.

## 1. What competitors do

### Hercules

Hercules ships an "AI Gateway" built into every app. The app gets one `HERCULES_API_KEY` in its environment and needs no provider keys. It reaches OpenAI, Anthropic, Google and Cloudflare Workers AI models, and passes model strings straight through. The docs say it covers chat, text, image generation, speech and transcription.

- Key custody: the platform holds all provider keys. The app only sees the gateway key, and the docs describe one key, not one per app.
- Metering: provider rate plus a 7.5% platform fee, drawn from the owner's prepaid "Cloud credits". Only usage records are stored (model, token counts, cost, status), not message bodies, and zero data retention isn't enabled with providers.
- Budgets: the account balance is the cap. An empty balance returns `403 insufficient_credits`. The docs describe no per-app spend caps.
- Limits: about 60 requests per minute per organization, shared by all apps. Request bodies cap at 8 MB (50 MB for audio and image-edit uploads).
- Caveat: all of this is from Hercules' own docs (hercules.app/docs/apps/ai-gateway), not independently checked.

### Other builders

- Lovable, Bolt and Replit: the search turned up only pricing comparisons (credits for building, not for AI inside the built app). I couldn't confirm how each handles runtime AI in a deployed app, so I'm not comparing them here (unverified). Lovable's backend is Supabase, and Bolt v2 builds on Supabase as well (vendor comparison pages).
- Takeaway: Hercules is the clearest example of "gateway as a built-in app feature". The others lean on the user pasting a provider key into the app, which is our option a.

### Gateway products

- Vercel AI Gateway: hard budgets scoped to team, project, API key or individual member, with daily, weekly or monthly refresh and alerts. Token prices match provider list rates. Budgets exclude BYOK spend, so they only help when Vercel holds the money. Vercel's own docs say to set provider-side limits for BYOK traffic.
- Cloudflare AI Gateway: gateway-wide request rate limits (fixed or sliding window, 429 on exceed) and separate dollar spend limits. How these apply to BYOK traffic wasn't in what I read (unverified).
- LiteLLM proxy: virtual keys with per-key `max_budget`, `budget_duration`, `tpm_limit`, `rpm_limit`, `max_parallel_requests`, a `models` allowlist, `allowed_routes` and `allowed_ips`. It requires PostgreSQL for key management. The docs give no memory guidance, and I couldn't confirm a footprint number (unverified).
- OpenRouter: per-key credit limits exist as far as I know, but my search didn't return its docs, so treat that as unverified.

The pattern across all of them: one platform-held credential, many scoped revocable tokens, a budget per token, and usage records without content.

## 2. Options for PicoPaaS

### (a) Bring your own key as an app secret

This works today with zero platform work: the user sets `ANTHROPIC_API_KEY` as an app secret and the generated code calls `api.anthropic.com`. What's missing:

- Egress. Previews allow internet 443, so it works, but any future tightening of preview egress would break it.
- The builder can't wire it up safely. The secret scan blocks keys in code (K89), and Kaisen's per-project key is deliberately not given to the preview pod. The user has to paste a second key and the builder has to ask for it.
- No caps. A leaked or abused key spends the user's money without limit, with only Anthropic-side spend limits to save them.
- No usage view, no kill switch, no model or size limits.
- The key sits in tenant code's environment, so a compromised app or injected prompt exfiltrates the whole key, not a capped token.

### (b) Platform proxy in the API

A route such as `POST /ai/v1/messages` on the API that accepts a per-app gateway token and forwards to Anthropic using the project's key. Pieces:

- Per-app tokens: random, stored hashed, shown once, injected as an env var (`PICOPAAS_AI_TOKEN`) and a base URL. Revoked when the app is deleted or the switch is flipped.
- Spend caps: per-app per-day and per-project per-day, reusing the existing run/day/build metering in `app/kaisen/llm.py` and the cap-locking rules (K174, `lock_first`).
- Model allowlist: Haiku by default, per-project opt-in for larger models. Platform-side `max_tokens` ceiling.
- Request caps: body size (for example 256 KB), max output tokens, requests per minute per token, and concurrent streams per token and per pod.
- Usage view: per-app calls, tokens, estimated cost, status counts, no content.
- Kill switch: per-project and global, same shape as the uploads kill switch.

Cost to us: no new paid resource. It adds API pod CPU, memory and connections (see section 3).

### (c) LiteLLM-style sidecar or separate proxy

LiteLLM brings budgets, keys and routing for free, but needs PostgreSQL (our platform DB is MySQL, and managed PostgreSQL was destroyed to hold the baseline near $60). A Python proxy plus Postgres would be a new pod and new data store against 384 MB-class caps. It also duplicates the key/budget model we already have in `app/kaisen`. Rejected for now. Revisit only if we want multi-provider routing at scale.

### (d) Anthropic workspaces per project or app

From the current Anthropic docs (platform.claude.com):

- The Admin API manages workspaces, members and API keys. It is for Claude Console and Enterprise organizations only. An individual Console account can't create an Admin API key. Most of our users have personal Console accounts, so this wouldn't work for them. It would work only if PicoPaaS (or a customer org) owned the Anthropic org and billed users on top.
- Workspaces carry their own spend limits (monthly) and rate limits. The docs point to the Console for setting spend limits; the programmatic Spend Limits API is listed as Enterprise-only, and a Rate Limits API exists. Default limit is 1,000 workspaces per org.
- Usage and cost reporting by workspace exists (Usage and Cost Analytics API, beta).
- Whether workspace API keys can be minted through the API with the secret returned wasn't clear from the pages I read (unverified). The docs mention keys can be created in a workspace by developers.

Verdict: strong as a defense-in-depth recommendation ("put Kaisen's key in its own workspace with a monthly limit"), unworkable as the primary mechanism because our users bring their own personal-account keys. Add a doc note, not code.

## 3. Threat model

### Tenant code holds a token that spends the owner's money

A gateway token is far better than a raw key: it's capped, revocable, scoped to one app and useless elsewhere. Residual risks: a leaked token drains the daily cap, and the cap is the owner's real money. Mitigations are low default caps (for example $0.50 per app per day), alerting at 80%, a hard stop at the cap, and tokens never written to files or logs (the secret scan should learn the token prefix, as it did for other provider tokens).

### Prompt injection from end users of the built app

End users of the generated app can inject instructions into whatever prompt the app builds. The gateway can't fix that, but it limits the blast radius: no tools passed through in the MVP (plain messages only), a model allowlist, output token ceiling, and a documented warning in the builder prompt that model output is untrusted and must be escaped (stored XSS) and never executed or used as SQL, URLs or file paths. Foundation `fd.ai` should return text only.

### Abuse as a free LLM relay

If an app is public and calls the gateway per request, anyone can use it as a relay. Per-app daily cap and per-minute rate limit contain the cost, but the owner's budget still burns. Offer a per-end-user limit in `fd.ai` (keyed by foundation session or IP) and have the builder default AI endpoints to require login. Members-only briefs already exist in the eval, so the pattern is there.

### Privacy and retention of end-user content

End-user text goes to Anthropic under the project owner's key and terms. We must not log or store prompts or responses: store counts, model, status, latency only (matches the Hercules approach). Document that content leaves the cluster, and that Anthropic's own retention policy applies to the owner's account. The existing log redaction (`app/log_redact.py`) needs a rule that request and response bodies on the AI route are never logged, including on error paths.

### Streaming through the API pod

Streaming is the real cost. Each open stream holds a connection and a task for seconds to minutes. On a small cluster with a few API replicas, a per-pod stream cap (for example 20) and a total timeout (for example 60 seconds) are required. Non-streaming is simpler and bounded, so the MVP can ship without streaming and add it second. Memory: stream pass-through chunk by chunk, never buffer the full body. Latency adds one hop (app to API to Anthropic), small relative to model time.

### Egress changes

The proxy approach needs preview pods to reach the API service, which they already do via the `*.picopaas.xyz` rule (the LB short-circuit is in KAISEN_OPS). Likely no NetworkPolicy change for the MVP, and the API pod already has internet 443 for outbound calls. Verify with a throwaway app before enabling. A nice side effect: with a gateway, we could later tighten preview egress by removing direct internet 443 for AI-only apps.

### Logging without content

Per call row: app id, project id, model, input/output tokens, estimated cost, status, latency, timestamp. No prompts, no responses, no headers. Add a test asserting the log and DB rows contain none of a canary string sent in a request body.

## 4. Cost and ops impact, foundation and builder fit

- Cluster budget: no new pods, no new paid resources, so baseline stays about $60. API pod load rises only when apps use AI. The spend is the owner's Anthropic spend, not ours.
- DB: one small usage table (daily rollup per app, plus token hash). Alembic migration. Must respect K174 locking for the cap check (first statement `lock_first`, or a locked read).
- Foundation: add `foundation/ai.py` with `fd.ai.complete(prompt, system=None, max_tokens=...)` (and later `fd.ai.stream`), reading `PICOPAAS_AI_URL` and `PICOPAAS_AI_TOKEN` from the environment, returning text, raising a typed error on 429 (cap) or 403 (disabled). Per the K214 rule the runtime refuses apps whose `foundation/` files differ from the platform's, so the helper has to ship through the normal foundation sync, and that implies a runtime re-pin per KAISEN_OPS.
- Builder prompts: add a short "AI features" section, enabled only when the project has the gateway on: use `fd.ai`, never call providers directly, never embed keys, treat output as untrusted, require login on AI endpoints, show a friendly "daily AI budget reached" state. When it's off, the builder should tell the user the feature is unavailable and offer option a (ask the user to supply an API key secret, as Chas suggested for API-key-dependent features).
- Eval: add one brief (a notes app with "summarize this note"), run on Haiku per the eval spend policy, only after the harness change lands.

## 5. Recommendation and MVP

### MVP scope

1. Per-project setting `ai_gateway` (default off), plus a global kill switch in settings, like uploads.
2. Table for app tokens (hashed) and daily usage; token created at deploy when the setting is on, injected as env, revoked on delete or disable.
3. `POST /ai/v1/messages` in the API: Anthropic Messages shape, non-streaming first, text content only, no tools, model allowlist (Haiku default), `max_tokens` clamp, body size cap, per-token rate limit.
4. Per-app daily cap (default $0.50, project can raise to a platform maximum) and a project daily cap shared with the builder's own metering so one budget stays understandable.
5. Usage view in the app's settings page (calls, tokens, estimated cost, today vs cap) and admin view of totals; audit entry on enable/disable.
6. `fd.ai.complete` in the foundation library, builder prompt section, docs (USER_GUIDE, ADMIN_GUIDE, API), tests including the canary-not-logged test and cap race test.

Out of scope for MVP: streaming, images, speech, tool use, non-Anthropic providers, per-end-user limits beyond a simple per-IP rate limit, billing markup.

### Effort

M overall (roughly: model and migration S, proxy and caps M, foundation helper and prompts S, UI and docs S, security tests and a pentest pass M). A text-only slice without UI is S. Streaming adds another S to M, mostly the connection-cap logic and tests.

### Key risks

- Real money: a bug in cap enforcement spends the owner's balance. Needs the race and rollover tests, and a conservative default.
- Public apps become free relays within the owner's cap.
- Streaming load on a small API tier.
- Foundation change forces a runtime re-pin.
- Provider terms: the owner's key is used to serve end users, so Anthropic usage policy applies to the built app. Worth one line in the docs.

### Open questions for Chas

1. Is the gateway project-level opt-in (default off) acceptable, or should it be on whenever the project has a key?
2. Default caps: $0.50 per app per day and what platform maximum?
3. Streaming in v1, or text-only first?
4. Should the gateway use the project's Kaisen key, or ask for a separate "runtime" key so builder spend and app spend are separated (this also makes Anthropic workspace limits usable)? My lean: separate optional key, falling back to the project key.
5. Any appetite to be a gateway operator ourselves (holding the money, taking a fee like Hercules' 7.5%)? I recommend no: it changes the product from a PaaS into a reseller, and it adds billing, tax and abuse liability.
6. Images and speech: leave to option a for now?

## Sources

- Hercules AI Gateway docs: https://hercules.app/docs/apps/ai-gateway
- Vercel AI Gateway budgets: https://vercel.com/docs/ai-gateway/observability-and-spend/budgets
- Cloudflare AI Gateway rate limiting: https://developers.cloudflare.com/ai-gateway/features/rate-limiting
- LiteLLM virtual keys: https://docs.litellm.ai/docs/proxy/virtual_keys
- Anthropic Admin API: https://platform.claude.com/docs/en/manage-claude/admin-api
- Anthropic workspaces: https://platform.claude.com/docs/en/manage-claude/workspaces
