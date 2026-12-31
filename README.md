# service-api-standard

The MetaCensus API over Postgres. It implements [`metacensus/library-api`](https://github.com/metacensus/library-api)'s persistence ports, `store.Store` for the records members sign, `store.Unsigned` for the rest, papers included, `store.Files` for the publication files MetaCensus seals, `store.Protocols` for topics' protocols, `store.Reviews` for their evidence questions and reviews, `store.Runs` for the results of extraction runs over their papers and each run's approved version, `store.RunChats` for the members' conversations with an agent about a run, `store.Analyses` for members' analyses, and, over the files bucket, `store.Bytes` for the bytes of the files members upload, and serves them through that module's shared server, `go/service`. Sessions, login challenges, rate counts and the pacing of PubMed and doi.org live in Valkey, through that module's `go/valkey`, so every replica shares them; beside them, `internal/keyrequests` holds `store.KeyRequests`, the short-lived requests that add a new device's key. Its sibling, `service-api-chain`, serves the same contract over Hyperledger Fabric.

`go/service` owns the handlers, the auth flow and the status codes, including a spec's conversation with its agent, but for `CreateAnalysis`, which starts the stats workers, the wake of the spec's agent after a member's message, which `internal/analysis` serves, and the wake of the run chat agent after a member's message on a run, which `internal/runchat` serves; this repository owns persistence, configuration, migrations, the process that serves the handlers, and the image. Design decisions are in [AGENTS.md](AGENTS.md).

## Endpoints

- **`/metacensus/api/v1/…`** — the contract's authenticated surface; its route manifest is `go/server/routes` in `metacensus/library-api`.
- **`GET /healthz`** — liveness for the container runtime, outside the prefix; it touches neither Postgres nor Valkey.
- **`GET /readyz`** — readiness, outside the prefix: 200 while Postgres answers a ping within 2 seconds, else 503 naming `postgres`.

Every response carries `X-Request-Id`: the caller's, when it is 1 to 128 of `A-Za-z0-9._-`, or one minted. The service logs JSON to stdout through library-api's `go/kit`: one `access` line per request, naming its route by pattern and its `request_id`, and an `error response` line with the cause of each 5xx a route answers. A 5xx that worker admission or the membership gate answers logs its `error response` line to stderr, without a `request_id`; that request's `access` line carries it. A workflow started on Temporal carries the request id to the workers.

## Configuration

| Variable | Default | |
|---|---|---|
| `DATABASE_URL` | — | Required. A Postgres connection string; it carries the password. |
| `MIGRATION_DATABASE_URL` | — | Optional. A Postgres connection string, with its password, for the role that owns the schema. Set, the migrations run over it at boot on a pool that closes before the service serves over `DATABASE_URL`, whose role then needs no DDL rights; unset, they run over `DATABASE_URL`. |
| `VALKEY_SENTINELS` | — | Required. Comma-separated `host:port` of the Sentinels watching the Valkey that holds sessions, login challenges, key requests, rate counts and provider pacing. While Valkey cannot answer, a request behind a session and a login answer 503, and a request needing no session is served. |
| `VALKEY_MASTER_SET` | — | Required. The name the Sentinels know Valkey's primary by. |
| `VALKEY_USER`, `VALKEY_PASSWORD` | — | The user Valkey's primary authenticates, set together or not at all; the password is a secret, read as is. Both unset sends no `AUTH`. |
| `VALKEY_SENTINEL_USER`, `VALKEY_SENTINEL_PASSWORD` | — | The user the Sentinels authenticate; the password is a secret, read as is. An unset user authenticates as the Sentinels' default user. |
| `VALKEY_CA_FILE` | — | The path of the PEM certificates that sign Valkey's and the Sentinels' TLS certificates. Set, every connection to them is TLS; unset, none is. |
| `VALKEY_PREFIX` | `standard:` | Begins every key the service writes, so services sharing a Valkey keep apart. |
| `API_REPLICAS` | `1` | How many replicas serve. PubMed and doi.org are paced across every replica in Valkey; while it cannot answer, each replica paces at its rate divided by this, logging `provider_pacing_fallback` with the count of calls it paced at most once a minute. |
| `ALLOWED_ORIGINS` | — | Required. Comma-separated WebAuthn origins a participant signature may name. A read verifies a stored signature against this list too, so a list only grows: removing an origin makes the records signed from it fail to read. |
| `TRUSTED_PROXY_HOPS` | — | Required, at least 1. How many proxies in front append to `X-Forwarded-For`; Login and SignUp rate-limit on the entry that many from the right, the caller's address. |
| `RATE_LIMIT_DISABLED` | `false` | `true` turns off Login's and SignUp's rate limits and `SendRunChatMessage`'s budget, whose rates are library-api's `service.RateLimits` defaults. |
| `EVERY_USER_MEMBER` | `false` | `true` makes every enrolled user a member of every topic, so every route gated on topic membership (protocols, reviews, runs and analyses, writes included) admits any signed-in user and `ListTopics?memberId=` lists every topic; by default only a topic's author is a member. For staging only: production must never set it. Logged as a warning at start. It comes out when membership is recorded ([metacensus/library-api#132](https://github.com/metacensus/library-api/issues/132)). |
| `ANALYSIS_WORKER` | — | The service account bound to every spec's agent session and every Analysis `CreateAnalysis` starts, `system:serviceaccount:<namespace>:<name>`. Its pod's projected token, checked with a TokenReview, reaches `GetAnalysis`, `GetAnalysisSpec`, `GetRun`, `ListResults`, `GetResult`, `ListAnalysisChatMessages`, `ReplyAnalysisChatMessage` and `UpdateAnalysis`, for the specs whose session has opened, their analyses and the runs their revisions read, and the Analyses it starts. One identity holds both bindings, so once a spec's session has opened, the runner of its Analysis also reaches the spec at any revision, its other analyses and their runs, and a session's worker posts `UpdateAnalysis` on each `Running` Analysis started under that identity. Any other analysis, run or run chat route or record answers it 403 `not_member`, and every other route that takes a session 401. Unset admits no worker, and `CreateAnalysis` answers 503. Set, the service refuses to start without the cluster's CA and its own service-account token mounted, and that account needs `create` on `tokenreviews` (`authentication.k8s.io`). |
| `ANALYSIS_WORKER_AUDIENCE` | — | The audience the worker's projected token is minted for, never the cluster API server's; a token for any other is refused. Set exactly when `ANALYSIS_WORKER` is. |
| `RUN_CHAT_WORKER` | — | The service account bound to every run's conversations, `system:serviceaccount:<namespace>:<name>`, and never `ANALYSIS_WORKER`'s: each reply route refuses the other's agent, and the service refuses to start when the two are equal. Its pod's projected token, checked with a TokenReview, reaches `GetRun`, `ListResults`, `GetResult`, `ListVocabularies`, `ListReviewSets`, `ListJudgments`, `GetApprovedRun`, `ListRunChatMessages` and `ReplyRunChatMessage`, on any run of any topic, which `go/service` checks against the topic, the run and the member whose conversation it is. Any other analysis, run or run chat route answers it 403 `not_member`, and every other route that takes a session 401. A member's message is stored for the agent to read, and each member may send 60 an hour, past which `SendRunChatMessage` answers 429. Unset admits no agent, and sending a message answers 503 `unavailable` and stores nothing. Set, the service needs the cluster's CA and its own service-account token mounted, as for `ANALYSIS_WORKER`. |
| `RUN_CHAT_WORKER_AUDIENCE` | — | The audience the run chat agent's projected token is minted for, never the cluster API server's. Set exactly when `RUN_CHAT_WORKER` is. |
| `TEMPORAL_ADDRESS` | — | The Temporal frontend the stats workers run on, `host:port`, reached in plaintext. Each member's message signal-with-starts the spec's session workflow, `analysis-session/<analysisSpecId>`, of type `ConverseSpecPython` or `ConverseSpecR` by the spec's sandbox, with signal `message`; a failure is logged as `analysis_agent_unwoken` and the message stays stored. `CreateAnalysis` starts an Analysis on the same workers; a sandbox they do not run, or a failed start, answers 503, and a failed start is logged as `analysis_unstarted`. An Analysis still `Running` after 5 minutes whose workflow has ended or never started is posted `Failed` as its runner, logged as `analysis_reaped`. Set with the next two, or none of the three, which starts no session and no Analysis. With `RUN_CHAT_TASK_QUEUE`, each member's message on a run signal-with-starts the run chat agent's workflow `run-chat/<topicId>/<runId>/<userId>`, of type `ConverseRun`, with signal `message`, in the same namespace; a failure is logged as `run_chat_agent_unwoken` and the message stays stored. Every replica sweeps each minute, and wakes the agent again for each conversation whose newest member message has no agent reply and was recorded between 2 and 30 minutes ago; an older message is left for the member to send again. `RUN_CHAT_WORKER` needs it. |
| `TEMPORAL_NAMESPACE` | — | The Temporal namespace of the stats workers; changing it fails each Analysis whose workflow still runs in the old one. |
| `STATS_TASK_QUEUE` | — | The task queue the stats workers' session and analysis workflows run on. |
| `RUN_CHAT_TASK_QUEUE` | — | The task queue the run chat agent's workflows run on. Set exactly when `RUN_CHAT_WORKER` is, with `TEMPORAL_ADDRESS`. |
| `NCBI_API_KEY` | — | Optional. An NCBI key raises PubMed's rate for resolving and searching publications from 3 to 10 requests a second; it is a secret. |
| `REVIEW_SEED` | — | Optional: `dpyd` loads CPIC's DPYD review methodology at start, then looks every 30 seconds for 30 minutes for the topic "DPYD genotype-guided fluoropyrimidine therapy" with papers and Statement props, and writes one evidence question for each statement by a member of the topic that it lacks, as `REVIEW_SEED_AUTHOR` says. A methodology and a question have no write route, so this is their only write path; the topic and its props are written through the API. Idempotent: a held methodology is kept and a held question is not repeated. A methodology change needs a new id in the file; a held one that differs is logged. |
| `REVIEW_SEED_AUTHOR` | — | The id of the user the review seed trusts. The seed picks the earliest topic of the dataset's name signed by one of that user's keys, and writes questions from the Statement props that topic's members propose; a non-member's makes none. By default only a topic's author is its member, so those are that user's own statements; with `EVERY_USER_MEMBER` every enrolled user is a member, so any enrolled user's Statement on that topic becomes a question. Unset, it loads its methodology, seeds no questions and logs a warning. An id naming no user warns once and is retried through the window. It never refuses the start. |
| `INSTITUTION_KEY_FILE` | — | Optional. The path of MetaCensus's P-256 private key, PEM in PKCS#8 or SEC1, mounted from the environment's secret store; it seals each finished run, and its public half is served at `GET /institution/key`. Unset, the service makes a key at start and logs `institution_key_generated`: its seals stop verifying at the next restart, and each replica serves a key of its own, so it suits one replica only. A file that is unreadable, not PEM or not P-256 refuses the start, as does a file with no `INSTITUTION_RP_ID`. To change the key, see [Replacing the institution key](#replacing-the-institution-key). |
| `INSTITUTION_EARLIER_KEYS` | — | Optional. The public half of each key `INSTITUTION_KEY_FILE` has replaced, comma-separated, each as `GET /institution/key` serves its `publicKey` (base64url SPKI DER, unpadded). `GET /institution/key` lists them after the current key, so their seals still verify; new seals use the current key alone. An entry that is not a P-256 public key refuses the start, as does this set with `INSTITUTION_KEY_FILE` unset. An entry equal to the current key, or repeated, is served once. |
| `INSTITUTION_RP_ID` | — | The API's host, which each seal binds as its rpId. Required with `INSTITUTION_KEY_FILE`. With a key made at start it defaults to `localhost`, and the `institution_key_generated` warning logs the value in use. |
| `FILES_BUCKET` | — | The S3 bucket that holds the bytes of the files members upload, each at `publication-file/sha256/<hex>`, written once with `If-None-Match: *`. Credentials come from the AWS SDK's default chain (Pod Identity in a cluster). Set, an hourly sweep deletes each object no publication file names once it and its last put are a day old, logging `file_bytes_swept`, or `file_bytes_unswept` on a failure; unset, the file routes answer 503. |
| `AWS_REGION` | — | The region of `FILES_BUCKET`. Required with it. |
| `PORT` | `3001` | |

The service refuses to start on invalid configuration, an unreachable database or Valkey, or a failed migration. Migrations run at boot.

### Replacing the institution key

1. Add the current key's `publicKey`, from `GET /institution/key`, to `INSTITUTION_EARLIER_KEYS`, and keep the entries already there: a seal verifies only while its key is served.
2. Put the new private key in the file `INSTITUTION_KEY_FILE` names, and restart the service.
3. Check that `GET /institution/key` lists the new key first and each earlier one after it.

The two settings may change in one restart, or the first ahead of the second. This is for a planned replacement: the seals of a listed key are trusted whenever they were made, so it does not answer a compromised key ([metacensus/library-api#158](https://github.com/metacensus/library-api/issues/158)).

## Local development

```bash
docker run -d --name mc-postgres -e POSTGRES_PASSWORD=dev -p 5432:5432 postgres:18-alpine
```

Valkey, and a Sentinel sharing its network so that the primary's address it names, `127.0.0.1:6379`, is one this host reaches:

```bash
docker run -d --name mc-valkey -p 127.0.0.1:6379:6379 -p 127.0.0.1:26379:26379 valkey/valkey:9.0.1-alpine
```

```bash
docker run -d --name mc-sentinel --network container:mc-valkey valkey/valkey:9.0.1-alpine sh -c "printf 'port 26379\nuser default off\nuser sentinel on >dev +@all\nsentinel monitor primary 127.0.0.1 6379 1\n' > /tmp/sentinel.conf && exec valkey-sentinel /tmp/sentinel.conf"
```

```bash
DATABASE_URL=postgres://postgres:dev@localhost:5432/postgres ALLOWED_ORIGINS=http://localhost:5173 TRUSTED_PROXY_HOPS=1 VALKEY_SENTINELS=127.0.0.1:26379 VALKEY_MASTER_SET=primary VALKEY_SENTINEL_USER=sentinel VALKEY_SENTINEL_PASSWORD=dev make run
```

`make help` lists every target; `make check` runs what CI runs.

## Releasing

`make release TYPE=patch|minor|major` tags and pushes; `release.yml` re-runs CI at the tag and publishes `docker.io/metacensus/service-api-standard` for amd64 and arm64. It logs in through the `github-service-api-standard` OIDC connection in the Docker organization, so no secret is stored. It then copies that image by digest, under the release tag, into the private ECR repository below, through the same role `main.yml` uses and the region in the repository variable `AWS_REGION`; while either variable is unset, only that copy fails. It refuses while `go.mod` requires an unreleased `github.com/metacensus/library-api`. Each library-api release opens a `deps/library-api-vX.Y.Z` pull request here that merges itself once CI passes ([metacensus/library-api#97](https://github.com/metacensus/library-api/issues/97)); one that fails CI waits for a person. A release whose commits carry a `Breaking-Change:` trailer may change a stored record's shape, so `pull_request.yml`'s reseed gate fails that bump, with a comment naming the staging reseed, until staging is reseeded and a person adds the `staging-reseeded` label; records are fixed forward, never migrated. Every push to `main`, once CI passes, pushes a linux/arm64 image tagged `sha-<short>` and `main` to the private ECR repository `metacensus/service-api-standard` rather than Docker Hub, for environments that track `main`; `main.yml` signs in through the role in the repository variable `MAIN_IMAGE_ROLE_ARN`, from the infrastructure's `aws/` outputs. It then restarts the `service-api-standard` Deployment in staging and waits for the rollout, through the role in `STAGING_ROLLOUT_ROLE_ARN` from the same root's `staging_rollout` output.

## License

AGPL-3.0-only ([LICENSE](LICENSE)).
