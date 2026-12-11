# Contributing

Read [AGENTS.md](AGENTS.md) and the [financial invariants](docs/financial.md) before changing ingestion, matching or close behavior. Keep fixtures synthetic and describe supported provider columns and semantics in the import matrix.

Run `make checks` and `make race`. Set `WORKBENCH_TEST_DATABASE` to an authorized PostgreSQL owner connection for the integration suite. Tests create uniquely named schemas and clean them up. Run `make e2e` against a new empty workspace, with the built verifier at `bin/reconcile`. Override `WORKBENCH_URL` to use an isolated Compose deployment. Do not point browser tests at a populated finance workspace.

Regenerate sqlc output with sqlc 1.31.1 and commit generated changes with their queries and migrations. Keep applied migration files unchanged. Add a migration for a new constraint or schema change.
