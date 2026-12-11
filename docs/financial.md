# Financial model and limitations

## Amounts and source evidence

The domain stores signed minor units in `int64` and exposes these amounts as JSON strings. Decimal parsing checks precision and range before accepting input. Addition and subtraction check overflow. Aggregate calculations in the solver and database use wider exact integers. Fee schedules use a rational rate, fixed minor units, optional bounds, and explicit half-even, half-up, or down rounding. Check fees against the merchant's configured contract.

Ledger-to-activity runs and their replays check fees against the effective processor-account and currency policy visible at the audit cutoff. Captures require a schedule. Refunds and failed-refund reversals use configured event-specific schedules. Separate dispute fee movements support a flat fee or credit compared against the signed balance movement. An omitted optional schedule leaves that event unchecked. A fee posted as a debit is positive in a fee comparison, and a fee credit is negative. Variance findings record the policy version and both signed amounts. The older Stripe partial-capture reversal category is excluded from refund fee schedules. [Stripe reporting categories](https://docs.stripe.com/reports/reporting-categories)

Imports retain a digest, source scope, identifiers, original financial category, source dates, row position, fingerprint and sanitized canonical amounts. File deduplication applies within a source account. Record identity applies within a source namespace and source account. A conflicting record is quarantined with its own evidence row and diagnostic, and the original remains readable. Corrections require further investigation.

## Reconciliation decisions

Each relationship pins a legal entity, two source sides, and a currency. Separate capacities account for the same evidence at different stages. The database shares capacity across eligible account pairs at the same stage. Ledger-to-activity uses gross amounts for the supported payment-level events. Processor activity uses net amounts when compared with payout control evidence. The payout-to-bank relationship uses expected payout cash direction.

Date windows use UTC calendar days by default. An immutable rule version can count business days and exclude up to 128 weekday holidays supplied by the operator. The distance from one date to a later date counts business days after the first date, including the later date when it is open. For example, Friday to the following Tuesday spans one business day when Monday is a holiday. The matching trace records the day basis. Choose the dates for your settlement service. [Federal Reserve clearing-day guidance](https://www.federalreserve.gov/aboutthefed/chapter-6-reporting-requirements.htm)

The engine evaluates exact references, normalized references within a date window, source-attributed payout rollups, and bounded signed subset search. A reference pass can block ambiguous candidates. Amount-only matching sends equal-amount candidates with competing explicit references to review. A subset component has limits on candidate count, total legs, retained subsets, and deterministic operations. Lookups use exact aggregates and do not assume signed values are ordered by amount. Overlapping candidates and incomplete searches are recorded as findings. Solver traces record the pass, rule, predicates, signed sums, window, solver work, ambiguity, and provenance.

Completed runs and replays report evidence balances for eligible, in-period records. Each side and sign has its own row so a debit and a credit cannot hide each other's unresolved amounts. The signed source total equals allocations already present in the stage at the audit cutoff, plus allocations made by the run, plus unresolved units. A match can include supporting evidence dated outside the report range. Those legs are included in the match trace. Quarantined records appear in the source exception queue.

PostgreSQL compares signed capacity and locks guard rows. Deferred balance checks require both sides and equal signed totals. A reversal appends a decision, releases the corresponding match's capacity, and leaves the old allocation rows intact. An independently approved manual match can split a record while remaining capacity exists.

## Approvals, history, and close

Operators and administrators can propose financial decisions. An active user with the approver role checks the decision. The maker and checker must be different users. The proposal and decision are immutable. A journal entry stores one debit and one credit with the same positive exact amount and currency. Reversal posts a second entry with exchanged accounts. Posting, approval, and exception state changes commit together.

All authority-changing application transactions share a short writer lock for sequence ordering. Replays can read the remaining capacity at a fixed audit cutoff and compare the results of two rule configurations. To simulate a historical run, use its rule and input cutoff rather than a cutoff after it committed its allocations. Replay does not write allocations, approvals, or journal entries.

A close needs evidence, a covering run at a current cutoff, and no open findings in the period's evidence scope. The close check recomputes active allocations on the eligible in-period records. An independently approved, unreversed journal entry for the exact remaining amount and currency can document a reviewed variance for that record. The snapshot preserves its signed unallocated amount and review entry separately from the match allocations. Closed snapshots preserve their original evidence when new reports arrive. Resetting a close requires an approved reopening request. The ZIP includes the audit checkpoint, snapshot, report, and SHA-256 manifest. The CLI checks file identities, digests, the audit chain, the snapshot commitment, and signed allocation conservation. Retain the checkpoint outside the database if you need to detect rewriting by a database administrator.

A recognized payout failure or reversal is linked by processor account, currency, and payout identifier. Settlement runs consider terminal records known at their cutoff, including records dated beyond the matching window. The record raises a review finding on eligible in-period settlement evidence, including allocations already in place. Ledger-to-activity runs continue to recognize the underlying processor activity. A later terminal record makes earlier settlement runs stale for open periods. A terminal record linked to a closed settlement period appears as late evidence while the original snapshot and its allocations remain available for audit.

## Known limitations

- Opening and closing booked balances are checked for supported full camt.053 statements. Bank CSV statement controls and cross-statement continuity remain unavailable. Stripe paired export controls are documented in [report controls](report-controls.md). Settlement cutoffs and holiday retrieval are outside the calendar model. Close verification does not certify external report coverage.
- Fee schedules cover the normalized categories and amount bases described above. Tiered schedules and dedicated payment lifecycle progression remain unavailable. FX reconciliation is outside the supported automatic scope.
- Exception history includes investigation notes and immutable run findings. There is no complete projection-rebuild tool, supersession workflow for source corrections, or approval threshold configuration.
- Replay compares baseline and alternative decisions at a shared cutoff. It counts all changed evidence and includes the first 2,000 differences in the JSON report. A complete historical workspace projection and cross-period restatement remain outside the replay interface.
- The audit verifier checks bundle integrity relationships and match conservation. It does not independently certify a provider export or author identity.
- Large imports use a bounded in-memory sanitized preview and a single confirmation transaction. A run accepts up to 200,000 evidence records in the expanded scope. The million-row measurements exercise only the in-memory parsers and solver. Large end-to-end performance targets remain unverified.


## Journal admission and reviewed periods

Within an incoming source journal and currency, remove equal posting identities and detect conflicts before summing newly admissible postings. If the new postings fail to balance, quarantine them together. An already accepted posting cannot fund a second posting. Old evidence is immutable. Review existing balances imported with earlier versions before relying on them.

A proposed journal must identify a concrete exception and match its underlying currency and exposure. The checker revalidates the current finding before recording a decision. A fee variance and unmatched principal are separate exposures. Manual matches require valid legs and sufficient remaining capacity. Protected closed-period evidence cannot be changed through another relationship sharing that allocation stage. Compensating entries remain immutable.

A re-export can link to previously imported postings. A statement control failure on that new file can block the original period, even when it introduced no new postings. Earlier versions did not store complete membership for historical duplicates. When membership cannot be established, an open import-wide finding from such a file is treated conservatively for that account. The upgrade does not recalculate old closed snapshots. New close bundles include related repeated imports, shared-stage contributing matches and attached report controls known at that close.

New parsed reports retain a normalization version and a SHA-256 digest of the supplied parser profile. This distinguishes the source file hash from the settings used to interpret it. Version 2 includes explicit handling for local Stripe creation timestamps. Old rows are not relabeled. Keep the original mapping settings in your controlled import procedures if you need to reproduce them.

Before upgrading an existing database, run the [historical journal preflight](legacy-journals.md). Migration 009 preserves historical snapshots and blocks new closes that include an affected posting.
