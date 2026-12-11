# Payment Reconciliation Workbench

Recon Workbench is a self-hosted application for comparing accounting postings, payment activity, processor payouts, and bank movements. It records imported evidence and financial decisions with provenance, signed allocation legs, versioned rules, and an audit checkpoint. It can run in an empty workspace and uses local authentication.

## Verify an import

Supply an itemized Stripe payout CSV and its optional summary to compare transaction counts and signed gross, fee and net amounts by category and currency. Preview every difference before confirming. Investigate source rows from the exception queue and preserve the original files and report digests for audit. The [report-control guide](docs/report-controls.md) explains the scope of this check.

## Run locally

The latest published version is v0.1.0. To run that release with Docker Compose and OpenSSL, use the following commands.

```sh
git clone --branch v0.1.0 https://github.com/orivstelq/payment-reconciliation-workbench.git
cd payment-reconciliation-workbench
make configure
docker compose up --build --wait
```

Open [the workbench on port 8074](http://127.0.0.1:8074). Create the first administrator. In **Accounts & rules**, add a legal entity, a processor account, a bank account, and a ledger account. Configure the eligible relationships for each currency. Create a separate approver in **Access management** to test financial decisions. The container stack stores records in a PostgreSQL volume and publishes the application on loopback.

For the v0.2.0 candidate, follow [native installation](docs/native-install.md) or build a checkout containing the upgrade. For local builds, use Go 1.27.5, Node 24, npm, and PostgreSQL 18. Set `DATABASE_URL` to a development database URL, run `go run ./cmd/reconcile migrate`, then run `make build` and `bin/reconcile serve`. For a restricted runtime role, follow the deployment guide.

## Workflows

- Preview and confirm supported source reports. Review row diagnostics and quarantined evidence in the import and exception views.
- Reconcile ledger postings to activity, activity to payouts, and payouts to bank movements. Inspect monetary calculations, rule versions, source references, and unresolved candidates.
- Propose a manual allocation, adjustment, or reversal. An independent approver decides before the workbench writes financial state. Adjustment exports contain accounting instructions and require separate external posting.
- Compare rules using a historical evidence cutoff. Prepare and verify a close period, close it as an approver, and export an evidence ZIP. It contains the period snapshot and the audit history for the whole workspace through its close checkpoint. Save the hash independently if the checkpoint will be used for later tamper detection.

Use the standalone CLI for scenario generation and verification:

```sh
go run ./cmd/reconcile generate --seed 42 --days 30 --transactions-per-day 500 --output ./scenario
go run ./cmd/reconcile verify --checkpoint CHECKPOINT_SHA256 close-evidence-1.zip
```

Scenario files are synthetic. Import them explicitly and configure percentage and fixed fees for the relevant currencies. The standalone verifier also accepts a bundle without an external checkpoint and then checks its internal consistency.

The generator supports up to 20,000 captures per currency so each fixture fits within the default import row limit.

## Documentation

- [Supported import formats and CSV schemas](docs/formats.md)
- [Architecture and sources](docs/design.md)
- [Invariants, matching, decisions, and replay](docs/financial.md)
- [Deployment, security, backup, and recovery](docs/operations.md)
- [API reference](docs/openapi.yaml)
- [Verification and benchmark results](docs/verification.md)
- [Contributing](CONTRIBUTING.md)
- [Acceptance checklist](docs/checklist.md)

See [known limitations](docs/financial.md#known-limitations) before using the workbench with real financial evidence.

License [Apache 2.0](LICENSE).

Before upgrading an existing database, run the [historical journal preflight](docs/legacy-journals.md). Migration 009 preserves historical snapshots and blocks new closes that include an affected posting.
