# Check historical ledger balances before upgrading

In v0.1.0, the importer summed the raw postings before it removed repeated identities. A file could pass that check even when its accepted postings left a signed difference. To inspect a restored v0.1.0 database before cutover, run the following read-only query with the application schema on the search path.

```sql
SELECT account_id, currency, body->>'Journal' AS journal,
       sum(net) AS net_minor_units, count(*) AS accepted_postings,
       min(effective) AS first_posting, max(effective) AS last_posting
FROM evidence
WHERE source_namespace = 'ledger'
  AND category = 'ledger_posting'
  AND NOT quarantined
GROUP BY account_id, currency, body->>'Journal'
HAVING sum(net) <> 0
ORDER BY account_id, currency, journal;
```

Each result identifies a recorded journal whose accepted postings fail to balance. The signed total uses the currency's minor units. An empty result means the recorded totals balance at this grouping. Keep the result with the cutover record. Compare any affected journal with its source ledger and inspect the associated import batches and previously closed periods.

Migration 009 records these groups in `historical_ledger_imbalance`. A new ledger-to-activity close is blocked if its account, currency and date range include an accepted legacy posting from an affected group. The same check applies after a period is reopened. Dates between two postings are affected only if they contain a member of the group. Later postings under the same journal identifier are outside this historical record. Existing closed periods and their snapshots retain their original state.

An affected period requires independently reviewed restatement before it can close again. This version has no restatement workflow. Keep the period open and retain the source reports and findings. The difference alone cannot identify the missing posting. Adjustment proposals, re-imports and changes to the historical finding are unsuitable substitutes for restatement.
