# Import formats

The workbench accepts one report for one configured source account per upload. It stores the SHA-256 of the exact file and sanitized canonical evidence. CSV row numbers start at the first data record. Optional fields can be omitted unless noted. IDs and references use ASCII letters or digits plus period, underscore, slash, colon and hyphen. Use stable external payment or settlement identifiers in reference fields. Configurable CSV mapping uses header names and Go time layouts such as `01/02/2006`. Use an explicit report time zone for local timestamps.

| Format | Supported data | Scope |
| --- | --- | --- |
| Stripe payout reconciliation | Itemized automatic payout activity, exact gross/fee/net, source and payout identifiers, available date | Stripe CSV decimal values, no live API uploads |
| Stripe balance | Itemized transactions, including documented payout debits, without a required automatic payout ID | Stripe decimal values and known financial reporting categories |
| Payout control | Independently obtained payout amount, arrival date, bank reference, and optional item count | Workbench CSV format |
| Bank CSV | Posting/value date, currency, signed amount or separate debit/credit, stable ID, remittance reference | Configurable column mapping and date format |
| Ledger CSV | Journal ID, posting ID, account, timestamp, external payment reference, currency, amount, debit/credit | Workbench CSV format, balanced journals within a single file |
| Adyen Settlement Details CSV | Single configured merchant, one settlement currency per event, gross/net debit and credit, known journal types | Standard Settlement Details headings plus Batch Number. Reports with FX activity are quarantined |
| ISO 20022 camt.053.001.08 | Booked entries, account servicing reference, booking/value dates, credit/debit indicator, end-to-end reference | Document namespace and one configured receiving account per upload. Entries are booked-level amounts |

## Stripe itemized payout reconciliation

Choose an itemized report with these headings. The adapter uses `source_id` as a verified reference when supplied. A charge ID can link refunds and disputes, and the automatic payout ID remains nullable. Balance exports omit the automatic payout column. A balance payout debit translates into the opposite cash direction, while its original gross remains signed as a processor balance movement.

```csv
balance_transaction_id,source_id,charge_id,reporting_category,currency,gross,fee,net,created_utc,available_on_utc,automatic_payout_id
txn_sample,ch_sample,,charge,USD,100.00,3.20,96.80,2026-01-04,2026-01-06,po_sample
```

Manual and instant payouts can have bank allocations. The workbench needs first-party item attribution and independent control evidence before it can confirm payout composition.

For a balance row classified as a payout failure or reversal, supply the original payout identifier as `source_id`. The workbench uses that identifier to connect the status to earlier payout evidence in the same account and currency.

## Payout control

Use this normalized export when the processor transaction file does not have an authoritative payout movement with all necessary control fields. Use independently obtained counts and a reference to their source. Avoid also importing the same payout debit for this account as a separate authoritative movement because two payout records for the same batch are reviewed for ambiguity.

```csv
payout_id,bank_reference,arrival_date,currency,amount,item_count,control_reference
po_sample,bank_trace_a,2026-01-06,USD,96.80,1,report_control_01
```

## Bank statement

```csv
transaction_id,reference,posting_date,value_date,amount,currency
bank_a,bank_trace_a,2026-01-06,2026-01-06,96.80,USD
```

Omit the transaction ID when the source has none. File hashing still prevents a repeated upload of the exact same file. With overlapping re-exports and no reliable stable row identifiers, ordinal provenance preserves individual rows and the operator must investigate possible repeated evidence. Free-text descriptions are excluded from retained evidence. To check opening and closing balances, use a supported camt.053 statement.

Set the optional `entry_type` column to `fee` for a separately booked bank fee debit or credit. These amounts appear in payout-to-bank balances and the exception queue for independent adjustment review. They are excluded from automatic payout allocations.

## Internal ledger

```csv
journal_id,posting_id,account,timestamp,external_reference,amount,currency,side
j_sample,p_sample_debit,receivables,2026-01-04,ch_sample,100.00,USD,debit
j_sample,p_sample_credit,sales,2026-01-04,,100.00,USD,credit
```

Every source journal and currency in the file must balance. Set a ledger source account identifier such as `receivables` to restrict matching to that account code. When the setting is empty, reconciliation considers postings with external references.

## Adyen and camt.053

Match the Adyen report merchant account to the configured source identifier. Set the report's named time zone and include `Merchant Account`, `Creation Date`, `Type`, `Net Currency`, `Net Debit (NC)`, `Net Credit (NC)`, `Batch Number`, and `Modification Reference`. Payment-level rows also require gross debit or gross credit in the settlement currency. A `MerchantPayout` row uses its embedded `TX…XT` payout reference to relate bank evidence and requires a debit.

For camt.053, configure the bank's IBAN or its `Othr/Id` identifier. Import XML in the camt.053.001.08 namespace. The adapter reads booked entries and records the account servicer reference if supplied. This implementation uses entry-level amounts and a bounded XML depth. A file may contain up to 250 statements for the configured account and needs at least one entry.

A full statement with one opening booked balance (`OPBD`) and one closing booked balance (`CLBD`) can be checked in its statement currency. The difference is reported closing minus opening minus signed booked movement. Partial pages, incomplete balance pairs and incompatible records are reported for review. Statements without either control show a missing check. A verified check establishes arithmetic agreement within the file. Cross-statement continuity and external coverage require separate evidence. [CGI bank reporting best practices](https://www.swift.com/swift-resource/252088/download)

## Optional payout summary

Use the summary.2 CSV with reporting_category, currency, count, gross, fee and net for the same interval and account. The itemized report and optional summary are separate multipart files. See the [worked report comparison](report-controls.md) for scope, bounds and outcomes.
