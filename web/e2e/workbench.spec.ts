import { test, expect, type Page } from '@playwright/test';
import AxeBuilder from '@axe-core/playwright';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdirSync, readFileSync } from 'node:fs';

const credentials = (name: string) => ({
  username: name,
  password: 'test-only-' + name + '-fixture',
});

const reports = {
  activity: 'balance_transaction_id,source_id,charge_id,reporting_category,currency,gross,fee,net,created_utc,available_on_utc,automatic_payout_id\n' +
    'txn_oc_1,ch_oc_1,,charge,USD,100.00,3.20,96.80,2026-01-04,2026-01-06,po_oc_1\n' +
    'txn_oc_refund,re_oc_1,ch_oc_1,refund,USD,-25.00,0.00,-25.00,2026-01-05,2026-01-06,po_oc_1\n' +
    'txn_oc_2,ch_oc_2,,charge,USD,200.00,6.10,193.90,2026-01-16,2026-01-20,po_oc_2\n',
  payouts: 'payout_id,bank_reference,arrival_date,currency,amount,item_count,control_reference\n' +
    'po_oc_1,settle_oc_1,2026-01-06,USD,71.80,2,c_oc_1\npo_oc_2,settle_oc_2,2026-01-20,USD,193.90,1,c_oc_2\n',
  ledger: 'journal_id,posting_id,account,timestamp,external_reference,amount,currency,side\n' +
    'j_oc_1,posting_oc_1,receivables,2026-01-04,ch_oc_1,100.00,USD,debit\n' +
    'j_oc_1,offset_oc_1,sales,2026-01-04,,100.00,USD,credit\n' +
    'j_oc_refund,posting_oc_refund,receivables,2026-01-05,re_oc_1,25.00,USD,credit\n' +
    'j_oc_refund,offset_oc_refund,returns,2026-01-05,,25.00,USD,debit\n' +
    'j_oc_2,posting_oc_2,receivables,2026-01-16,ch_oc_2,200.00,USD,debit\n' +
    'j_oc_2,offset_oc_2,sales,2026-01-16,,200.00,USD,credit\n',
  bank: `<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.053.001.08"><BkToCstmrStmt><Stmt>
    <Id>bank_fixture_statement</Id><Acct><Id><Othr><Id>northline-bank-fixture</Id></Othr></Id></Acct>
    <Bal><Tp><CdOrPrtry><Cd>OPBD</Cd></CdOrPrtry></Tp><Amt Ccy="USD">100.00</Amt><CdtDbtInd>CRDT</CdtDbtInd><Dt><Dt>2026-01-06</Dt></Dt></Bal>
    <Bal><Tp><CdOrPrtry><Cd>CLBD</Cd></CdOrPrtry></Tp><Amt Ccy="USD">171.80</Amt><CdtDbtInd>CRDT</CdtDbtInd><Dt><Dt>2026-01-07</Dt></Dt></Bal>
    <Ntry><Amt Ccy="USD">71.80</Amt><CdtDbtInd>CRDT</CdtDbtInd><Sts><Cd>BOOK</Cd></Sts>
      <BookgDt><Dt>2026-01-07</Dt></BookgDt><ValDt><Dt>2026-01-06</Dt></ValDt><AcctSvcrRef>deposit_oc_1</AcctSvcrRef>
      <NtryDtls><TxDtls><Refs><EndToEndId>settle_oc_1</EndToEndId></Refs></TxDtls></NtryDtls>
    </Ntry></Stmt></BkToCstmrStmt></Document>`,
};

const admin = credentials('finance.admin');
const checker = credentials('close.approver');
const nav = async (page: Page, title: string) => {
  await page.getByRole('navigation', { name: 'Workspace navigation' }).getByRole('link', { name: title, exact: true }).click();
  await expect(page.getByRole('heading', { name: title, exact: true, level: 1 })).toBeVisible();
};

async function newAccount(page: Page, name: string, kind: string, source?: string) {
  await page.getByRole('button', { name: 'Add account', exact: true }).click();
  const d = page.getByRole('dialog');
  await d.getByLabel('Name', { exact: true }).fill(name);
  await d.getByLabel('Legal entity').selectOption({ label: 'Northline Commerce' });
  await d.getByLabel('Source type').selectOption(kind);
  if (source) await d.getByLabel('Source account identifier').fill(source);
  await d.getByRole('button', { name: 'Save configuration' }).click();
  await expect(d).toHaveCount(0);
}

async function relationship(page: Page, name: string, kind: string, left: string, right?: string) {
  await page.getByRole('button', { name: 'Add relationship' }).click();
  const d = page.getByRole('dialog');
  await d.getByLabel('Name', { exact: true }).fill(name);
  await d.getByLabel('Legal entity').selectOption({ label: 'Northline Commerce' });
  await d.getByLabel('Reconciliation stage').selectOption(kind);
  await d.getByLabel('Left account').selectOption({ label: left });
  if (right) await d.getByLabel('Right account').selectOption({ label: right });
  await d.getByRole('button', { name: 'Save configuration' }).click();
  await expect(d).toHaveCount(0);
}

async function upload(page: Page, format: string, account: string, name: string, data: string) {
  await page.getByLabel('Report format').selectOption(format);
  await page.getByLabel('Source account', { exact: true }).selectOption({ label: account });
  await page.getByLabel('Source report').setInputFiles({ name, mimeType: format === 'camt053' ? 'application/xml' : 'text/csv', buffer: Buffer.from(data) });
  await page.getByRole('button', { name: 'Preview import' }).click();
  await expect(page.getByRole('heading', { name: 'Import preview' })).toBeVisible();
  await page.getByRole('button', { name: 'Confirm import' }).click();
  await expect(page.getByRole('status').filter({ hasText: /Batch #\d+ .* accepted/ })).toBeVisible();
}

async function compareStripeReports(page: Page) {
  const header = 'reporting_category,currency,count,gross,fee,net\n';
  const summary = header + 'charge,USD,2,300.00,9.30,290.70\nrefund,USD,1,-25.00,0.00,-25.00\n';
  const input = page.getByLabel('Stripe payout summary CSV (optional)');
  const comparison = page.getByRole('region', { name: 'Stripe summary comparison' });
  const digest = (data: string) => createHash('sha256').update(data).digest('hex');
  await page.getByLabel('Source report').setInputFiles({ name: 'stripe.csv', mimeType: 'text/csv', buffer: Buffer.from(reports.activity) });
  await input.setInputFiles({ name: 'summary.csv', mimeType: 'text/csv', buffer: Buffer.from(summary.replace('charge,USD,2', 'charge,USD,1')) });
  await page.getByLabel('Reporting start (UTC, inclusive)').fill('2026-01-01');
  await page.getByLabel('Reporting end (UTC, exclusive)').fill('2026-02-01');
  await page.getByRole('button', { name: 'Preview import' }).click();
  await expect(comparison.getByText('Mismatch', { exact: true })).toBeVisible();
  const charge = comparison.getByRole('rowgroup').filter({ hasText: 'USD · Charge' });
  await expect(charge.getByRole('row', { name: /Summary/ })).toContainText('Difference');
  await expect(charge.getByRole('row', { name: /Summary/ }).getByRole('cell').nth(1)).toHaveText('1');
  await expect(charge.getByRole('row', { name: /Itemized/ }).getByRole('cell').first()).toHaveText('2');
  await expect(page.getByRole('button', { name: 'Confirm import' })).toBeDisabled();
  await comparison.scrollIntoViewIfNeeded();
  await record(page, 'stripe-summary-mismatch', 'Payment Reconciliation Workbench');
  const audit = await new AxeBuilder({page}).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(audit.violations).toEqual([]);
  await page.getByRole('button', { name: 'Discard preview' }).click();
  await input.setInputFiles({ name: 'partial-summary.csv', mimeType: 'text/csv', buffer: Buffer.from(summary.replace('9.30,290.70', '9.30,290.71')) });
  await page.getByRole('button', { name: 'Preview import' }).click();
  await expect(comparison.getByText('Unverified', { exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Confirm import' })).toBeDisabled();
  await page.getByRole('button', { name: 'Discard preview' }).click();
  await input.setInputFiles({ name: 'summary.csv', mimeType: 'text/csv', buffer: Buffer.from(summary) });
  await page.getByRole('button', { name: 'Preview import' }).click();
  await expect(comparison.getByText('Verified', { exact: true })).toBeVisible();
  await expect(comparison.getByRole('table')).toContainText('290.70 USD');
  await expect(comparison.getByRole('table')).toContainText('−25.00 USD');
  await comparison.getByText('Report SHA-256 digests').click();
  await expect(comparison.getByText(digest(summary))).toBeVisible();
  await expect(comparison.getByText(digest(reports.activity))).toBeVisible();
  await page.getByRole('button', { name: 'Attach verified summary' }).click();
  await expect(page.getByRole('status').filter({ hasText: /Verified summary attached to batch #/ })).toBeVisible();
  await page.reload();
  await page.getByRole('button', { name: 'View 1 verified' }).click();
  const dialog = page.getByRole('dialog', { name: /Verified summaries for batch/ });
  await expect(dialog.getByRole('table')).toContainText('290.70 USD');
  await expect(dialog.getByText(/2026-01-01 inclusive to 2026-02-01 exclusive/)).toBeVisible();
  await dialog.getByRole('button', { name: 'Close dialog' }).click();
}

async function run(page: Page, name: string) {
  await page.getByRole('button', { name: 'Start reconciliation' }).click();
  const d = page.getByRole('dialog');
  await d.getByLabel('Relationship').selectOption({ label: name });
  await d.getByLabel('Start date (UTC)', { exact: true }).fill('2026-01-01');
  await d.getByLabel('End date (UTC, exclusive)').fill('2026-02-01');
  await d.getByRole('button', { name: 'Start reconciliation' }).click();
  await expect(d).toHaveCount(0);
  const row = page.getByRole('row').filter({ hasText: name }).first();
  await expect(row).toContainText('Succeeded');
}

async function signIn(page: Page, person: { username: string; password: string }) {
  await page.goto('/');
  await page.getByLabel('Username', { exact: true }).fill(person.username);
  await page.getByLabel(/^Password/).fill(person.password);
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Close overview' })).toBeVisible();
}

async function record(page: Page, source: string, title: string) {
  const directory = process.env.WORKBENCH_SCREENSHOTS;
  if (!directory) return;
  mkdirSync(directory, { recursive: true });
  await page.screenshot({ path: directory + '/' + source + '.png', animations: 'disabled', fullPage: false });
  await expect(page).toHaveTitle(title);
}

test('real import, match, approval, reversal, replay and close workflow', async ({ page, browser }, info) => {
  await page.goto('/');
  await expect(page.getByRole('heading', { name: 'Set up your workspace' })).toBeVisible();
  await page.getByLabel('Workspace name').fill('Northline Finance');
  await page.getByLabel('Username', { exact: true }).fill(admin.username);
  await page.getByLabel(/^Password/).fill(admin.password);
  await page.getByRole('button', { name: 'Create workspace' }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Close overview' })).toBeVisible();
  await expect(page.getByText('No account partitions configured')).toBeVisible();
  const { version } = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
  await expect(page.locator('.sidebar-foot .version')).toHaveText(`v${version}`);

  await nav(page, 'Access management');
  await page.getByRole('button', { name: 'Add user' }).click();
  let d = page.getByRole('dialog');
  await d.getByLabel('Username').fill(checker.username);
  await d.getByLabel('Temporary password').fill(checker.password);
  await d.getByLabel('Role').selectOption('approver');
  await d.getByRole('button', { name: 'Add user' }).click();
  await expect(d).toHaveCount(0);

  await nav(page, 'Accounts & rules');
  await page.getByRole('button', { name: 'Add entity' }).click();
  await d.getByLabel('Name', { exact: true }).fill('Northline Commerce');
  await d.getByRole('button', { name: 'Save configuration' }).click();
  await expect(d).toHaveCount(0);
  await page.getByRole('button', { name: 'Source accounts', exact: true }).click();
  await newAccount(page, 'USD clearing ledger', 'ledger', 'receivables');
  await newAccount(page, 'Northline Stripe', 'processor');
  await newAccount(page, 'Operations bank', 'bank', 'northline-bank-fixture');
  await page.getByRole('button', { name: 'Relationships', exact: true }).click();
  await relationship(page, 'USD ledger to Stripe', 'ledger_activity', 'USD clearing ledger', 'Northline Stripe');
  await relationship(page, 'USD activity to payout', 'activity_payout', 'Northline Stripe');
  await relationship(page, 'USD payout to bank', 'payout_bank', 'Northline Stripe', 'Operations bank');
  await page.getByRole('button', { name: 'Fee schedules', exact: true }).click();
  await page.getByRole('button', { name: 'Add fee schedule' }).click();
  await d.getByLabel('Processor account').selectOption({ label: 'Northline Stripe' });
  await d.getByLabel('Effective from (UTC)').fill('2026-01-01');
  await d.getByRole('button', { name: 'Save configuration' }).click();
  await expect(d).toHaveCount(0);

  await nav(page, 'Import workbench');
  await upload(page, 'stripe_itemized', 'Northline Stripe', 'stripe.csv', reports.activity);
  await compareStripeReports(page);
  await upload(page, 'payout_control', 'Northline Stripe', 'payout.csv', reports.payouts);
  await upload(page, 'camt053', 'Operations bank', 'bank.xml', reports.bank);
  await expect(page.getByRole('table', { name: 'Statement balance checks' })).toContainText('Verified');
  await expect(page.getByRole('table', { name: 'Statement balance checks' })).toContainText('171.80 USD');
  await upload(page, 'ledger_csv', 'USD clearing ledger', 'ledger.csv', reports.ledger);
  await page.getByLabel('Source report').setInputFiles({ name: 'ledger-again.csv', mimeType: 'text/csv', buffer: Buffer.from(reports.ledger) });
  await page.getByRole('button', { name: 'Preview import' }).click();
  await expect(page.getByText(/This exact file was already imported/)).toBeVisible();
  await expect(page.getByRole('button', { name: 'Confirm import' })).toBeDisabled();
  await page.getByRole('button', { name: 'Discard preview' }).click();

  await nav(page, 'Reconciliation runs');
  await run(page, 'USD ledger to Stripe');
  await run(page, 'USD activity to payout');
  await run(page, 'USD payout to bank');
  await page.getByRole('row').filter({ hasText: 'USD payout to bank' }).getByRole('button').click();
  const leftBalance = page.getByRole('table', { name: 'Evidence balances' }).getByRole('row', { name: /Left positive/ });
  await expect(leftBalance.getByRole('cell').nth(4)).toHaveText('193.90 USD');

  await nav(page, 'Settlements');
  await page.getByRole('button', { name: 'po_oc_1', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'Payout composition' })).toBeVisible();
  await expect(page.getByText('−25.00 USD', { exact: true })).toBeVisible();
  await expect(page.getByRole('table', { name: 'Bank allocations' })).toContainText('settle_oc_1');
  await expect(page.getByRole('table', { name: 'Bank allocations' })).toContainText('71.80 USD');
  await record(page, 'settlement-inspector', 'Payment Reconciliation Workbench');

  await nav(page, 'Exception queue');
  await page.getByRole('link', { name: 'Skip to content' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('main')).toBeFocused();
  await expect(page).toHaveURL(/#\/exceptions$/);
  await page.getByLabel('Filter by currency').selectOption('JPY');
  await expect(page.getByText('No records match these filters')).toBeVisible();
  await page.getByLabel('Filter by currency').selectOption('USD');
  await page.getByLabel('Filter by relationship').selectOption({ label: 'USD ledger to Stripe' });
  await expect(page.getByText('No records match these filters')).toBeVisible();
  await page.getByLabel('Filter by relationship').selectOption({ label: 'USD payout to bank' });
  const finding = page.getByRole('button', { name: 'Missing in bank' });
  await finding.press('Enter');
  await expect(page.getByRole('heading', { name: 'Investigation', exact: true })).toBeFocused();
  const sourceButton = page.getByRole('button', { name: /Inspect transaction #/ });
  await sourceButton.press('Enter');
  const source = page.getByRole('dialog', { name: /Source transaction #/ });
  await expect(source).toContainText('193.90 USD');
  await expect(source).toContainText('Northline Stripe');
  await expect(source).toContainText('po_oc_2');
  await expect(source.getByText('Source row')).toBeVisible();
  await source.press('Escape');
  await expect(sourceButton).toBeFocused();
  await page.getByRole('button', { name: 'Close details' }).press('Enter');
  await expect(finding).toBeFocused();
  await finding.press('Enter');
  const investigationAudit = await new AxeBuilder({page}).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(investigationAudit.violations).toEqual([]);
  await page.getByRole('button', { name: 'Add note or assign' }).click();
  await d.getByLabel('Investigation note').fill('Processor payout is absent from the imported bank statement.');
  await d.getByRole('button', { name: 'Save investigation' }).click();
  await expect(d).toHaveCount(0);
  await record(page, 'exception-investigation', 'Payment Reconciliation Workbench');
  await page.getByRole('button', { name: 'Propose adjustment' }).click();
  await d.getByLabel('Rationale').fill('Book the approved synthetic cash variance in the internal journal.');
  await d.getByLabel('Amount', { exact: true }).fill('193.90');
  await d.getByLabel('Debit account code').fill('settlement_variance');
  await d.getByLabel('Credit account code').fill('processor_receivable');
  await d.getByRole('button', { name: 'Propose adjustment' }).click();
  await expect(d).toHaveCount(0);

  const checkerContext = await browser.newContext({ baseURL: process.env.WORKBENCH_URL ?? 'http://127.0.0.1:8074' });
  const approval = await checkerContext.newPage();
  await signIn(approval, checker);
  await nav(approval, 'Approvals');
  await approval.getByRole('button', { name: 'Journal', exact: true }).click();
  await approval.getByRole('button', { name: 'Approve', exact: true }).click();
  let approvalDialog = approval.getByRole('dialog');
  await approvalDialog.getByLabel('Rationale').fill('Reviewed the synthetic shortfall and both journal accounts.');
  await approvalDialog.getByRole('button', { name: 'Approve decision' }).click();
  await expect(approvalDialog).toHaveCount(0);
  await expect(approval.getByRole('row').filter({ hasText: admin.username }).first()).toContainText('Approved');
  await nav(page, 'Adjustment journal');
  await page.getByRole('row').filter({ hasText: 'settlement_variance' }).getByRole('button', { name: /^#\d+$/ }).click();
  await expect(page.getByRole('heading', { name: 'Balanced posting' })).toBeVisible();
  await page.getByRole('button', { name: 'Request reversal' }).click();
  await d.getByLabel('Rationale').fill('Confirm an auditable compensating entry for the synthetic adjustment.');
  await d.getByRole('button', { name: 'Request journal reversal' }).click();
  await expect(d).toHaveCount(0);
  await approval.reload();
  await approval.getByRole('button', { name: 'Journal reversal', exact: true }).click();
  await approval.getByRole('button', { name: 'Approve', exact: true }).click();
  approvalDialog = approval.getByRole('dialog');
  await approvalDialog.getByLabel('Rationale').fill('Verified the reversal offsets the original posting.');
  await approvalDialog.getByRole('button', { name: 'Approve decision' }).click();
  await expect(approvalDialog).toHaveCount(0);
  await page.reload();
  await expect(page.getByRole('row').filter({ hasText: 'settlement_variance' })).toHaveCount(2);

  await nav(page, 'Historical replay');
  await page.getByLabel('Relationship').selectOption({ label: 'USD payout to bank' });
  await page.getByLabel('Start date (UTC)', { exact: true }).fill('2026-01-01');
  await page.getByLabel('End date (UTC, exclusive)').fill('2026-02-01');
  await page.getByRole('checkbox', { name: 'Compare an alternative rule' }).check();
  await page.getByRole('button', { name: 'Run isolated replay' }).click();
  await expect(page.getByRole('heading', { name: 'Replay outcomes' })).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Alternative rule', exact: true })).toBeVisible();
  await expect(page.getByText('Both rules reached the same decisions.')).toBeVisible();

  await nav(page, 'Close management');
  await page.getByRole('button', { name: 'Create close period' }).click();
  await d.getByLabel('Relationship').selectOption({ label: 'USD payout to bank' });
  await d.getByLabel('Start date (UTC)', { exact: true }).fill('2026-01-01');
  await d.getByLabel('End date (UTC, exclusive)').fill('2026-01-15');
  await d.getByRole('button', { name: 'Create close period' }).click();
  await expect(d).toHaveCount(0);
  await page.getByRole('button', { name: 'USD payout to bank' }).click();
  await page.getByRole('button', { name: 'Prepare period' }).click();
  await expect(page.getByRole('row').filter({ hasText: 'USD payout to bank' })).toContainText('Prepared');
  await nav(approval, 'Close management');
  await approval.getByRole('button', { name: 'USD payout to bank' }).click();
  await approval.getByRole('button', { name: 'Verify close readiness' }).click();
  await expect(approval.getByText('No close blockers found.')).toBeVisible();
  await approval.getByRole('region', { name: 'Record details' }).getByRole('button', { name: 'Close period', exact: true }).click();
  const downloadPromise = approval.waitForEvent('download');
  await approval.getByRole('link', { name: 'Export evidence bundle' }).click();
  const file = await downloadPromise;
  const destination = info.outputPath('close-evidence.zip');
  await file.saveAs(destination);
  const verifier = process.env.RECONCILE_BIN ?? '../bin/reconcile';
  const verified = JSON.parse(execFileSync(verifier, ['verify', destination], { encoding: 'utf8' }));
  expect(verified.Sequence).toBeGreaterThan(0);
  expect(verified.Hash).toMatch(/^[a-f0-9]{64}$/);
  await nav(page, 'Import workbench');
  await upload(page, 'bank_csv', 'Operations bank', 'late-bank.csv',
    'transaction_id,reference,posting_date,value_date,amount,currency\nlate_bd_1,unexplained,2026-01-08,2026-01-08,4.00,USD\n');
  await upload(page, 'stripe_balance', 'Northline Stripe', 'late-payout.csv',
    'balance_transaction_id,source_id,reporting_category,currency,gross,fee,net,created_utc\n' +
    'txn_late_status,po_oc_1,payout_failure,USD,71.80,0.00,71.80,2026-02-09\n');
  await nav(page, 'Exception queue');
  await expect(page.getByRole('button', { name: 'Late arriving evidence' })).toHaveCount(2);
  const repeatDownload = approval.waitForEvent('download');
  await approval.getByRole('link', { name: 'Export evidence bundle' }).click();
  const again = info.outputPath('close-evidence-after-late-import.zip');
  await (await repeatDownload).saveAs(again);
  expect(readFileSync(again)).toEqual(readFileSync(destination));
  await checkerContext.close();

  await nav(page, 'Close overview');
  await expect(page.getByRole('table', { name: 'Reconciliation partitions' })).toContainText('USD payout to bank');
  await record(page, 'close-overview', 'Payment Reconciliation Workbench');
  const desktop = await new AxeBuilder({page}).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(desktop.violations).toEqual([]);
  await page.setViewportSize({width: 390, height: 844});
  await expect(page.getByRole('heading', {name: 'Close overview', exact: true})).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
  await page.getByRole('button', { name: 'Toggle navigation' }).press('Enter');
  await nav(page, 'Transactions');
  await page.getByRole('searchbox').fill('txn_oc_1');
  await page.getByRole('button', { name: 'txn_oc_1' }).press('Enter');
  await expect(page.getByRole('heading', { name: 'Record details' })).toBeVisible();
  await record(page, 'transactions-mobile', 'Payment Reconciliation Workbench');
  const narrow = await new AxeBuilder({page}).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']).analyze();
  expect(narrow.violations).toEqual([]);
});
