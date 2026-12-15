# ParentBot

A WhatsApp voice assistant that helps parents book cabs, in their own language.

A parent sends a voice note, *"mere liye cab book karo"*, and the bot
understands it, asks short follow-up questions, confirms the details, and
completes the booking or sends a one-tap booking link. The child sets up saved
places, spending limits and monitors activity from a web dashboard.

Built in Go. Built to learn Go properly by building something real.

---

## Status

The project follows the roadmap in `docs/roadmap-source.txt` (~20 weeks,
part-time).

| Phase | Scope | Status |
| --- | --- | --- |
| 0 | Learn Go: Tour of Go, Go by Example, mini HTTP server | done, folded into Phase 1 |
| 1 | Foundations: layout, config, logging, CI, docker-compose | **done** |
| 2 | WhatsApp webhook: signature verification, idempotency, queueing | **done** |
| 3 | Voice pipeline: ASR providers, word error rate benchmark | **done, benchmark needs your recordings** |
| 4 | Data layer: schema, goose migrations, sqlc | **done** |
| 5 | Conversation engine: state machine, Claude tool use | **done** |
| 6 | Safety layer: caps, approval rules, rate limits, kill switch | **done** |
| 7a | WhatsApp family flow: verified senders, voice notes, child approval, booking | **done** |
| 7b | Child dashboard: Next.js + Go API | not started |
| 8 | Booking: deep links, then Beckn/ONDC sandbox | not started |
| 9 | Reliability: retries, circuit breakers, reconciliation | not started |
| 10 | Observability and security | not started |
| 11 | Deploy and real-world family test | not started |

---

## Architecture

```
   Parent (WhatsApp)
        │  voice note / text
        ▼
   Meta Cloud API
        │  webhook POST, signed with X-Hub-Signature-256
        ▼
  ┌─────────────────────────────────────────┐
  │  cmd/api                               │
  │   1. read RAW body                      │
  │   2. verify HMAC-SHA256 signature      │
  │   3. insert wamid + outbox (one tx)    │  ← idempotency
  │   4. return 200 immediately            │
  └─────────────────────────────────────────┘
        │  relay publishes the outbox row
        ▼
  ┌─────────────────────────────────────────┐
  │  cmd/worker                            │
  │   download audio → ASR → transcript    │
  │   conversation state machine           │
  │   LLM extracts intent (never decides)  │
  │   safety layer (caps, rules)           │
  │   booking provider → order + audit log │
  └─────────────────────────────────────────┘
        │
        ▼
  Postgres (users, conversations, orders, audit_log, limits)
```

**The golden rule: the LLM only extracts intent and phrases replies. Your code
decides every action, especially anything involving money.** See
[ADR-004](docs/decisions.md).

### Why the webhook ordering matters

Meta retries any delivery that does not get a fast 2xx, so the order of
operations is a correctness requirement, not a style choice:

| Situation | Response | Why |
| --- | --- | --- |
| Valid message | 200 | Accepted and queued |
| Valid duplicate | 200 | An error would make Meta retry forever |
| Bad signature | 403 | 500 would retry something that can never succeed |
| Dedup store down | 500 | 200 would lose the parent's message permanently |
| Queue down | 500 | Meta retries, and dedup then stops it being enqueued twice |

Deduplication happens **before** enqueue. Reversed, a retry could queue a
second job even though the message ID was already recorded. See
[ADR-011](docs/decisions.md) and [ADR-012](docs/decisions.md).

---

## Repository layout

```
parentbot/
├── cmd/
│   ├── api/          # webhook and dashboard API
│   └── worker/       # background jobs
├── internal/
│   ├── config/       # env loading and validation
│   ├── httpapi/      # router, middleware, webhook handlers
│   ├── jobs/         # API to worker contract
│   ├── logger/       # structured logging and redaction
│   └── whatsapp/     # Meta client, signature check, payload types
├── migrations/       # goose SQL migrations (Phase 4)
├── docs/
│   ├── decisions.md  # architecture decision log
│   └── roadmap-source.txt
├── dashboard/        # Next.js app (Phase 7)
└── docker-compose.yml
```

Everything lives under `internal/`, which Go enforces as private to this
module. See [ADR-009](docs/decisions.md).

---

## Prerequisites

- **Go 1.24+**, check with `go version`
- **Docker Desktop**, for local Postgres and Redis
- **Git**
- **ffmpeg** on `PATH` for voice-note conversion. Without it, voice jobs fail; the
  end-to-end test also runs ffmpeg for real.
- **ngrok** (or another HTTPS tunnel) and a Meta app with the WhatsApp product,
  for the end-to-end WhatsApp demo.
- Later: **Node 20+** for the dashboard.

On Windows, `go test -race` also needs a C compiler, because the race detector
uses cgo. Install MinGW and make sure `gcc` is on your `PATH`. CI runs on
Ubuntu, where `gcc` is already present.

## Getting started

```bash
# 1. Install dependencies
make setup

# 2. Create your local env file
cp .env.example .env

# 3. Start Postgres and Redis
make up

# 4. Verify
make test
make run-api
```

Then check the service:

```bash
curl http://localhost:8080/healthz
# {"status":"ok"}
```

### Seed the demo family

The worker only handles numbers that already exist in `users`. Create the
parent, child, two saved places and the active family link from E.164 numbers:

```bash
export SEED_PARENT_PHONE="+919800000001"
export SEED_CHILD_PHONE="+919800000002"
export SEED_PICKUP_ADDRESS="12 Home Street"
export SEED_DROP_ADDRESS="Temple Road"
go run ./cmd/seed
```

`SEED_LANGUAGE`, `SEED_PICKUP_LABEL` and `SEED_DROP_LABEL` are optional. The
command is idempotent and uses one transaction, so running it again changes the
same rows. An unseeded number gets one polite reply per 24 hours and never
reaches the conversation engine.

### End-to-end WhatsApp demo

This is the full Phase 7a path: voice note, transcript, unsaved destination,
child approval, parent confirmation, one order.

#### First live test checklist

- [ ] Copy `.env.example` to `.env` and set at least
  `WHATSAPP_ACCESS_TOKEN`, `WHATSAPP_PHONE_NUMBER_ID`, `WHATSAPP_APP_SECRET`,
  `WHATSAPP_VERIFY_TOKEN`, `ASR_PROVIDER=sarvam`, `SARVAM_API_KEY`,
  `SEED_PARENT_PHONE`, `SEED_CHILD_PHONE`, `SEED_PICKUP_ADDRESS` and
  `SEED_DROP_ADDRESS`. `WHATSAPP_APPROVAL_TEMPLATE_NAME` defaults to
  `sahayak_approval_request`, `WHATSAPP_NOTICE_TEMPLATE_NAME` defaults to
  `sahayak_notice`, and `WHATSAPP_TEMPLATE_LANGUAGE` defaults to `hi`; set them
  explicitly if your Meta templates use other names or a language other than
  `hi`.
- [ ] Start Postgres and Redis with `make up`, apply migrations with
  `make migrate-up`, and create the demo family with `go run ./cmd/seed`.
- [ ] Start the API with `make run-api` and the worker with `make run-worker` in
  separate terminals. Confirm `curl http://localhost:8080/healthz` returns
  `{"status":"ok"}`.
- [ ] Start `ngrok http 8080`. In the Meta App Dashboard, open
  **WhatsApp > Configuration > Webhook > Edit**, set the callback URL to
  `https://<ngrok-host>/webhook`, use the exact `WHATSAPP_VERIFY_TOKEN` value,
  save, then subscribe to the **`messages`** field.
- [ ] Create and get approval for both utility templates in
  `WHATSAPP_TEMPLATE_LANGUAGE`: `sahayak_approval_request` (destination, code,
  code) and `sahayak_notice` (notice text). The exact bodies are in
  [WhatsApp templates](#whatsapp-templates).
- [ ] Run the path: parent sends a voice note, child receives the code, child
  replies `APPROVE <code>`, parent replies `haan`, parent receives one booking
  reply. The child must have messaged the business at least once for a
  free-form approval request, or Meta must deliver the approved
  `sahayak_approval_request` template instead. The parent must also message
  first to open the 24-hour service window for free-form replies.

**1. Configure the app and the seed.** Copy `.env.example` to `.env` and fill in
the WhatsApp and ASR values. The webhook is mounted only when
`WHATSAPP_VERIFY_TOKEN`, `WHATSAPP_APP_SECRET` and a database are configured, so
set them before starting the API.

```bash
# Meta: WhatsApp > API Setup
WHATSAPP_ACCESS_TOKEN=...
WHATSAPP_PHONE_NUMBER_ID=...
# Meta: App Settings > Basic (used to verify X-Hub-Signature-256)
WHATSAPP_APP_SECRET=...
# Any value you choose; Meta echoes it during the GET handshake
WHATSAPP_VERIFY_TOKEN=...

# One ASR provider. Sarvam is the default.
ASR_PROVIDER=sarvam
SARVAM_API_KEY=...

# The demo family. Use E.164 numbers that can receive WhatsApp messages.
SEED_PARENT_PHONE=+919800000001
SEED_CHILD_PHONE=+919800000002
SEED_PICKUP_ADDRESS=12 Home Street
SEED_DROP_ADDRESS=Temple Road
```

**2. Start infrastructure, migrate and seed.**

```bash
make up
make migrate-up
go run ./cmd/seed
```

**3. Run both processes** in separate terminals:

```bash
make run-api
make run-worker
```

**4. Expose the API and register the webhook.** Start ngrok and copy the HTTPS
address:

```bash
ngrok http 8080
```

In the Meta App Dashboard, open **WhatsApp > Configuration > Webhook > Edit**:

- Callback URL: `https://<ngrok-host>/webhook`
- Verify token: the exact `WHATSAPP_VERIFY_TOKEN` value
- Click **Verify and save**, then subscribe to the **`messages`** field

The API answers Meta's GET handshake with `hub.challenge` only when
`hub.mode=subscribe` and the token matches. Meta signs every POST with
`X-Hub-Signature-256`; a bad signature gets `403`, a database failure gets
`500` so Meta retries, and a duplicate message ID gets `200` without a second
job.

**5. Drive the demo.**

1. From the seeded parent number, send a voice note such as
   *"ghar se IGI Airport Terminal 3"*. The transcript is processed in memory
   and the audio is wiped.
2. The seeded child receives a message with the destination and a code:
   `Reply APPROVE <code> or DENY <code>`.
3. From the child number, reply `APPROVE <code>`.
4. The parent receives the pickup/drop confirmation question.
5. The parent replies `haan`. The booking runs once and the parent receives the
   booking reply.

The approval code expires after 15 minutes. Only the actively linked child of
that parent can decide it. An invalid, wrong, expired or already-decided code
gets one safe reply and changes nothing.

Free-form messages are only allowed inside Meta's 24-hour customer service
window. Outside it the notifier falls back to the approved
`sahayak_approval_request` or `sahayak_notice` template; create and approve both
as described in [WhatsApp templates](#whatsapp-templates). See
[ADR-048](docs/decisions.md).

**6. Run the same path automatically.** The end-to-end test uses a signed
webhook, real Postgres, real Redis/asynq, the real relay, ffmpeg, the real
Sarvam client and a fake Graph API. It asserts exactly one order and one
message per decision, including duplicate webhook delivery and an asynq
redelivery:

```bash
TEST_DATABASE_URL='postgres://parentbot:parentbot@localhost:5432/parentbot_test?sslmode=disable' \
TEST_REDIS_URL='redis://localhost:6379/15' \
go test -count=1 -tags integration -race -p 1 ./internal/e2e
```

Meta's webhook, Media API, Media Download API, Messages API, customer service
window and template component rules were checked against the current Cloud API
documentation on 2026-12-13. The media download requires the bearer token even
though the returned URL is short-lived, and outbound numbers are sent in E.164
with the leading plus so Meta does not prepend the business country code.

---

## Configuration

All configuration comes from environment variables, validated once at startup
before the server begins listening.

| Variable | Required | Default | Purpose |
| --- | --- | --- | --- |
| `APP_ENV` | no | `development` | `development`, `staging` or `production` |
| `DATABASE_URL` | yes | | Postgres connection string |
| `HTTP_ADDR` | no | `:8080` | Listen address |
| `HTTP_READ_TIMEOUT` | no | `10s` | Request read timeout |
| `HTTP_WRITE_TIMEOUT` | no | `15s` | Response write timeout |
| `HTTP_SHUTDOWN_TIMEOUT` | no | `20s` | Graceful shutdown budget |
| `DB_MAX_CONNS` | no | `10` | Pool maximum |
| `DB_MIN_CONNS` | no | `2` | Pool minimum |
| `REDIS_ADDR` | no | `localhost:6379` | Redis host:port |
| `REDIS_PASSWORD` | no | empty | Redis password |
| `REDIS_DB` | no | `0` | Redis database index |
| `LOG_LEVEL` | no | by env | `debug`, `info`, `warn`, `error` |
| `WHATSAPP_ACCESS_TOKEN` | prod only | | Meta access token |
| `WHATSAPP_VERIFY_TOKEN` | prod only | | Webhook verification token |
| `WHATSAPP_APP_SECRET` | prod only | | Used for signature verification |
| `WHATSAPP_PHONE_NUMBER_ID` | prod only | | Test number ID |
| `WHATSAPP_APPROVAL_TEMPLATE_NAME` | prod only | | Approved approval-request template |
| `WHATSAPP_NOTICE_TEMPLATE_NAME` | prod only | | Approved plain-notice template |
| `WHATSAPP_TEMPLATE_LANGUAGE` | no | `hi` | Template language code |
| `WHATSAPP_GRAPH_VERSION` | no | `v27.0` | Graph API version |
| `WHATSAPP_SEND_TIMEOUT` | no | `10s` | One send attempt, including fallback |
| `ANTHROPIC_API_KEY` | prod only | | Claude access |

In `production` every credential is mandatory, the verify token must be at least
16 characters, and `HTTP_ADDR` must not be the default. The process refuses to
boot otherwise. See [ADR-007](docs/decisions.md).

`.env` is gitignored. Never commit a secret.

### WhatsApp templates

The 24-hour customer service window only permits free-form replies. When Meta
rejects a reply with error 131047, the notifier sends one of two approved
utility templates in `WHATSAPP_TEMPLATE_LANGUAGE`. Create both in WhatsApp
Manager and use the exact names and bodies below.

| Variable | Suggested name | Body | Positional parameters |
| --- | --- | --- | --- |
| `WHATSAPP_APPROVAL_TEMPLATE_NAME` | `sahayak_approval_request` | `Sahayak approval needed: ride to {{1}}. Reply APPROVE {{2}} or DENY {{3}}. This request expires in 15 minutes.` | destination, code, code |
| `WHATSAPP_NOTICE_TEMPLATE_NAME` | `sahayak_notice` | `Sahayak update: {{1}}. Reply to this message if you need help.` | notice text |

The code is passed twice so the template can show both `APPROVE` and `DENY`
forms. Meta must approve both templates before the fallback can deliver.

Template parameters are cleaned before sending: every run of whitespace,
including newlines and tabs, becomes one space, the ends are trimmed, and the
value is truncated to 1024 characters. The approval code is sanitized but never
truncated, because it must match the code in the child's reply. The 1024
character body limit comes from Meta's
[Components](https://developers.facebook.com/documentation/business-messaging/whatsapp/templates/components.md)
page. The whitespace rule comes from the Cloud API rejection text `Param text
cannot have new-line/tab characters or more than 4 consecutive spaces` (error
code 100), which is not stated as prose on the current Components page.

---

## Make targets

| Command | Description |
| --- | --- |
| `make setup` | Download Go dependencies |
| `make test` | Run tests with the race detector and coverage |
| `make cover` | Open the coverage report |
| `make lint` | Run `go vet` |
| `make fmt` | Format all files |
| `make build` | Build both binaries into `bin/` |
| `make run-api` | Run the API server |
| `make run-worker` | Run the worker |
| `make up` / `make down` | Start or stop Postgres and Redis |
| `make psql` | Open a database shell |

---

## Database

Phase 4 adds a Postgres data layer. The schema lives in `migrations/` as goose
SQL files, and queries are in `internal/store/queries/`. sqlc generates
type-safe Go from them.

### Running migrations

```bash
make migrate-up       # apply all pending migrations
make migrate-down     # roll back the last one
make migrate-status   # show what is applied
make migrate-reset    # roll back everything (destructive)
```

Migrations apply in dependency order and each has an Up and a Down. The Down
path is tested, not just the Up.

### Running integration tests

Integration tests hit a real Postgres, not mocks. They are tagged so unit tests
stay fast:

```bash
make test-integration   # requires Postgres running
make test               # unit tests only, no database needed
```

For local development, start Postgres and set `DATABASE_URL` in `.env`. In CI,
a service container provides Postgres.

Linux is the deployment target, so a Windows-only pass is not full parity.
Run the same suite in the CI container shape with:

```bash
make test-linux
```

On Windows the target calls `scripts/test-integration-linux.ps1`; Linux and
macOS call `scripts/test-integration-linux.sh`. Both start the compose
services, create `parentbot_test` when it is missing, apply migrations with
goose, and run `go test -count=1 -tags integration -race -p 1 -timeout 600s
./...` inside `scripts/linux-test.Dockerfile` with ffmpeg installed. The
container reaches the compose services through `host.docker.internal` and only
uses Redis database 15. Point `TEST_DATABASE_URL` at a different `*_test`
database if needed; the scripts refuse any other name.

### Money is in paise

All monetary amounts are stored as integers in paise (1 rupee = 100 paise).
There are no floats anywhere in the schema or in Go. See ADR-020.

### Audit log is append-only

The `audit_log` table has a trigger that rejects UPDATE and DELETE, and the
`sahayak_app` role has only INSERT and SELECT on it. This is enforced at the
database level, not only in Go. See ADR-022.

## Local chat tool

For manual testing of the conversation engine without WhatsApp:

```bash
go run ./cmd/chat
```

This creates a test user with saved places (ghar, mandir) in Postgres, then
lets you type messages and see replies and the current state. It uses
FakeBooker (fake deep links) and either Claude (if `ANTHROPIC_API_KEY` is set)
or FakeExtractor.

The database name must not contain "prod". The tool cleans up its test user
on exit.

## Voice notes

A voice note is downloaded by media ID, converted in memory with ffmpeg and
sent to the provider selected by `ASR_PROVIDER` (`sarvam`, `openai` or
`google`). Audio is never written to disk and never stored in Postgres; the
buffers are wiped after the call. Set `SARVAM_API_KEY`, `OPENAI_API_KEY` or
`GOOGLE_STT_API_KEY` to match the provider, and `ASR_LANGUAGE=hi-IN` for
Hinglish. `ASR_KEYTERMS` biases recognition toward saved place names.

Limits are enforced before the provider call: 25 MiB download cap and two
minutes of audio. A blank, noisy or low-confidence transcript is never guessed
at. The parent is asked to repeat twice, and on the third unusable note the
active child is notified and no booking is created. The per-step budgets are
20s download, 15s ffmpeg and 30s ASR, inside the worker's 90s job deadline.

---

## Safety layer

Phase 6 adds a safety layer that blocks or escalates bookings before they
happen. The LLM cannot influence these rules (ADR-004).

### Rules (evaluated in order, first non-Allow wins)

1. **Kill switch** — Deny if `limits.kill_switch` is true
2. **Allowed hours** — NeedsApproval if outside `[start, end)` in IST (crosses midnight supported)
3. **Per-ride cap** — Deny if fare > `per_ride_cap_paise` (skipped if fare unknown)
4. **Daily cap** — Deny if today's spend + fare > `daily_cap_paise` (IST day)
5. **Daily booking count** — NeedsApproval if more than 6 bookings today
6. **Unsaved destination** — NeedsApproval if drop is not a saved place
7. **Rapid repeats** — NeedsApproval if more than 2 attempts in 10 minutes

### Defaults (when no limits row exists)

| Setting | Default |
|---|---|
| Per-ride cap | Rs. 500 (50000 paise) |
| Daily cap | Rs. 1500 (150000 paise) |
| Allowed hours | 06:00 - 22:00 IST |
| Max daily bookings | 6 |

### Approval flow

When a rule returns NeedsApproval, an approval row is created (with a
15-minute expiry) and the conversation moves to `awaiting_approval`. The
child receives a WhatsApp message with the destination, the short code and the
exact reply format `APPROVE <code>` or `DENY <code>`. Parsing is deterministic
and never uses the LLM.

The child's user ID always comes from the verified sender phone, never from
the message text, so only an actively linked child of that parent can decide
the code. An invalid, unknown, expired, already-decided or wrong-family code
gets one safe reply and does not approve or book anything.

On approval, the parent receives a confirmation message ("Pickup ... Drop ...
Kya yeh sahi hai?") via the Notifier. On deny or expiry, the parent
receives a short message and the conversation returns to idle. The decision
and an `approval_turns` marker commit in one transaction, so a retry after a
crash between the decision and the child's acknowledgement replays the stored
outcome instead of deciding twice.

In `awaiting_approval`, any message other than "cancel" gets a "still
waiting for your family" reply and changes nothing. Only "cancel" voids
the pending approval and returns to idle.

Approval unlocks the confirmation step but never replaces the parent's
"haan". Safety is re-checked at booking time; Deny wins over stale
approval.

### Correction semantics

In `awaiting_approval` or `awaiting_confirmation`, a message naming a place
is a correction, not a new request. It voids the pending/approved approval
(status `void`), updates the pickup or drop, re-runs the safety check, and
tells the parent what changed. Old approval codes can no longer be approved.

### Manual testing in cmd/chat

```
/limits                          # show current limits
/killswitch on|off               # toggle kill switch
/approve <code>                  # approve a pending approval (as child)
/deny <code>                     # deny a pending approval (as child)
```

## Testing strategy

- **Unit**: table-driven tests for the state machine, safety rules and parsers
- **Integration**: `testcontainers-go` with real Postgres and Redis
- **Contract**: `httptest` fake servers for WhatsApp, ASR, Claude and booking
- **Conversation**: a library of scripted dialogues, including adversarial ones
- **ASR benchmark**: word error rate tracked as a number in the repo

Coverage should be high on safety, conversation and order code. Do not chase
100% everywhere.

---

---

## Design principles

These are rules for this codebase, not suggestions:

1. Pass `context.Context` as the first argument to anything doing I/O.
2. Wrap errors with `fmt.Errorf("...: %w", err)` so the cause survives.
3. Define interfaces where they are used, not where they are implemented.
4. Keep packages small. Avoid global state.
5. Write the test first for state machine and safety logic.
6. Update `docs/decisions.md` whenever a choice changes.
7. When unsure, ask again or escalate to the child. **Never guess an address.**

---

## Scope

**In v1:** WhatsApp voice and text in one language, cab booking in one city via
deep links, saved places, spend caps, confirmation before every booking, child
dashboard.

**Out of scope:** movies (BookMyShow has no open path), handling money, public
launch, multiple cities.

Uber, Ola, Rapido, Zomato and BookMyShow do not offer public booking APIs. That
is why the plan is deep links first and the open ONDC/Beckn network second.
Scraping or automating their apps is brittle and against their terms, so we do
not do it.

---

## Privacy

Parents are elderly users sharing location and voice data. The rules:

- Delete audio immediately after transcription. Keep only the text.
- Redact phone numbers and addresses in logs. Enforced in the logger itself.
- Never guess an address; ask.
- Support a delete-my-data command (DPDP-style).
- Delete the limiter and delivered-turn rows that can contain phone numbers or
  reply text after 24 hours. See [ADR-056](docs/decisions.md).
- Be open with family about exactly what is stored.
