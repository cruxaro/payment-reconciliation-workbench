# Deployment, security and recovery

## Local operation

Run `make configure` once. It generates unique PostgreSQL passwords in a private local `.env` file. Compose starts a database, a migration command that runs as the schema owner, a restricted application service, and a separate job worker. The database port is private to the Compose network. The application publishes `127.0.0.1:8074`. Upgrade by backing up the database, building the new image, and running Compose again. Migration checksums are verified at readiness. Migrations are forward-only.

For native development, set `DATABASE_URL` using a private local environment file or shell configuration. Run the migration with the owner connection. To grant a provisioned `reconcile_runtime` role, set `RECONCILE_GRANT_RUNTIME=1` for the migration command and use its own credential to run the application and worker. The migration grants access in the default `public` schema. Use `bin/reconcile doctor` to verify the active configuration and schema.

## Deployment boundary

A network installation requires a TLS reverse proxy, a configured `RECONCILE_ORIGIN`, and a unique `RECONCILE_SETUP_TOKEN` of at least 24 characters for initial setup. Forward the browser's `Origin` and never share the database service directly. Authenticate and authorize clients upstream where appropriate. The backend uses a Secure cookie for an HTTPS origin. Login throttling is in memory per process and source IP and username. A proxy with a single backend address shares the IP quota across its clients.

Passwords use Argon2id with 19 MiB memory, two iterations, one lane, and random salts. The server generates 256-bit session and CSRF tokens, hashes session identifiers before persistence, expires sessions after 12 hours, and deletes them after sign-out or access changes. Mutations check origin, CSRF, role, and current session. There are no built-in production credentials. Use this only with people who should see all organization evidence. The deployment has a single access boundary across the organization rather than per-account user grants.

Imported files are restricted by request bytes, rows, and processing time. The application retains a digest and selected financial fields. It excludes free-text descriptions, cardholder and personal contact columns, and raw archives. The file is not stored. The allowlist does not detect every possible misuse of custom identifier columns. Review source header mappings and identifier conventions before importing real records.

Slog diagnostics include request and job identifiers, durations and operation classes. They omit request bodies, credentials, and source filenames. Keep application logs, the database, backups, and exports on access-controlled storage. Access administrators and the database operator are trusted. A database administrator who controls all records can rewrite an unanchored chain. Retain external audit checkpoints for periods requiring independent verification.

An evidence bundle contains the selected period snapshot and the entire workspace audit chain up to the close checkpoint. Treat it as workspace-wide financial evidence when sharing it. The chain includes historical investigation notes and decision rationale. A close is rejected if its evidence would exceed 80 MiB in the ZIP or in its expanded files. Reducing the period's range can help when the snapshot drives the limit. Audit history contributes to the same limit across all periods in the workspace.

## Backup and restore

Create an encrypted or otherwise protected custom-format dump under a restricted local directory.

```sh
umask 077
docker compose exec -T db pg_dump -U workbench_owner -Fc workbench > workbench-backup.dump
```

Restore into a new database rather than overwriting a running workbench. Create it with the schema owner, restore the dump with `pg_restore --exit-on-error`, point an isolated workbench at the restored database, run its migration command, and verify readiness and the audit checkpoint. Provision the same runtime role separately on a new PostgreSQL cluster before restoring ACLs. A custom format dump does not include cluster roles. To validate close evidence independently, run `reconcile verify --checkpoint HASH bundle.zip`.

If the last administrator needs a new password, run `reconcile recover-admin --username USER` with a trusted database connection. Provide the password on standard input using a secure prompt or secret store, then clear the temporary environment and verify that prior sessions are invalidated.

## Worker behavior

A run claims a 20-second lease and increments its attempt token. A worker renews the lease periodically while it is active. Computation and financial writes are separate. The financial transaction checks the attempt and lease before writing while leaving the job row available to the heartbeat. Its final status update checks the lease, attempt, running state, and cancellation atomically. Losing ownership rolls back the financial writes and the audit append. A worker that died before commit can be recovered after lease expiry. A worker that died after commit leaves an already succeeded job. A concurrent change to scope evidence or allocations rejects the job and requires a fresh run.

## Upgrade from v0.1.0

Take and verify a private backup. Stop the application and workers before migration. Restore the backup into a separate database first. Run the new binary's migrate command under the schema owner, then doctor using the runtime connection. Check existing audit and close evidence against externally retained checkpoints. Test the new source-file and approval boundaries in this separate database. A previously pending proposal outside the supported scope can require rejection and resubmission. Start the upgraded application and worker only after the real migration completes.

Forward migrations retain evidence, prior decisions and historical close snapshots. Migration 007 preserves user-creation idempotency responses but clears their obsolete password-bearing request fingerprints. Older backups or WAL may still contain those values. Restrict access and rotate affected credentials if those copies were exposed. New user creation relies on a unique username. A repeated request for the same username cannot create a second account. New session issuance rechecks the verified credential and active role inside the transaction.

Applications with pre-upgrade journals should review affected source batches. The new post-deduplication balance checks govern new confirmations and do not rewrite historical postings. Expired previews are not authoritative. Each new preview can reclaim up to 32 expired previews; there is no background purge while the application is idle. Audit verification streams a fixed chain prefix. Two concurrent expensive investigations are available per server process, shared among replay, bundle download and audit verification.

Rollback requires a separate restore of the pre-upgrade backup with its matching binary. Reverting the executable against a migrated database can bypass new application checks. Do not discard post-cutover work. Quiesce, inventory newer imports and decisions, and reconcile pending work before switching.

Before upgrading an existing database, run the [historical journal preflight](legacy-journals.md). Migration 009 preserves historical snapshots and blocks new closes that include an affected posting.
