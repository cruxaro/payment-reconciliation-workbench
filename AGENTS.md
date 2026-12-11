# Workbench conventions

- Keep money, ingestion, and the matcher independent of database and transport.
- Use signed integer minor units, exact intermediate sums, and explicit currency checks. JSON amounts are strings.
- Preserve imported evidence and authoritative decisions. Corrections and reversals require additional records.
- Separate ledger-to-activity, activity-to-payout, and payout-to-bank capacities. A balanced total alone cannot attest source completeness.
- Scope every operation to a configured relationship or account and currency. Serialize changes to financial state, verify the current lease inside a worker commit, and enforce allocation capacity in PostgreSQL.
- Treat ambiguous and incomplete searches as unresolved. Keep simulations read-only.
- Use migration checks, real PostgreSQL tests, exhaustive small solver oracles, and browser tests against the real server. Run formatting and build checks before committing.
- Never seed production with credentials or sample financial records. Keep logs free of imported payloads.
