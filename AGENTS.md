# Working on service-api-standard

Decisions with no single declaration to sit beside. Per-declaration detail is a comment beside the code; the [README](README.md) orients an operator.

A route is added in the contract first, then given a store method here. One exception stands: `go/service` leaves `CreateAnalysis` at 503, with no runner to start, and wakes no agent after a member's message, so `internal/analysis` serves those two routes over `go/service`'s handlers, starting an Analysis on the stats workers and waking the spec's agent. `SendRunChatMessage` is served the same way by `internal/runchat`, mounted through `analysis.Mount`, which wakes the run chat agent and sweeps for the messages it has not answered. A new `store.Store` method is implemented here first, as in service-api-chain, before library-api declares it: write it against the unmerged library-api with `go mod edit -replace github.com/metacensus/library-api=<your library-api checkout>`, locally, prove it with `make api-check`, the build, unit tests and every `storetest` harness, then merge it here; a method `store.Store` does not declare yet is harmless. Pull requests here run `make api-check` against library-api's `main`.

## Storage: whole records, constraint columns

Each record is stored whole as protojson (`go/contract.MarshalOptions`) in a `jsonb` column; only the fields a constraint needs are lifted into real columns. Two reasons:

- **Reads return the record exactly as written** (library-api's `go/store`, "Verification is inherited"), down to the nanosecond. `timestamptz` keeps microseconds; the protojson string keeps all nine digits, and the conformance suite checks it.
- **A field added to the contract needs no migration.** Only a new table, index or constraint does.

Emails are compared byte-exact: folding case here would make this backend disagree with `service-api-chain`.

## Sessions live in Valkey

Postgres holds records; Valkey holds what expires: sessions, login challenges, rate counts and the pacing of PubMed and doi.org, through library-api's `go/valkey`, so no replica holds state another needs. A key revocation ends every session of its account through `go/valkey`'s `RevokeCaller`. A wipe of Valkey signs everyone out and restarts every count, and loses nothing else. Sessions and challenges fail closed: while Valkey cannot answer, a request behind a session answers 503, never a 401, and a request needing no session is served. Pacing falls back to each replica's share of the rate, `cmd/service`'s `pace`.

## Migrations

Forward-only: a released migration is never edited; fix forward with a new one. Hand-rolled rather than goose: churn is low because records are stored whole, and the runner is a few dozen lines. Revisit when a migration must run outside a transaction (`CREATE INDEX CONCURRENTLY`).

## Testing against Postgres and Valkey

How tests here are isolated from each other:

- **A template database**: migrations run once into it, and every database a test touches is cloned from it. `pgtest` owns the container; pick `Shared` or `Fresh` by its doc.
- **Not a transaction per test**: every store method commits its own transaction, so a test cannot wrap it. **Not a schema per test**: it couples the code under test to `search_path` and re-runs migrations each time.

Valkey is the same: `valkeytest` starts one primary and its Sentinel per test binary, and `Client` gives each test a connection under a prefix of its own; `Outage` gives a test a store of its own to stop.

For an assistant writing a new store test: prove a promise of library-api's `go/store` by adding it to `storetest` in `metacensus/library-api`, not here. Test here only what is Postgres's — a constraint, a SQLSTATE mapping, a migration — and pick `Shared` unless the assertion reads state the test did not write.

## Not yet

- **CORS** is the operator's (see `metacensus/library-api` README, "Open questions").
