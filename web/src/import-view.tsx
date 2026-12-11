import { useRef, useState, type FormEvent } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { CheckCircle2, FileText, UploadCloud, X } from 'lucide-react';
import { api, type ConfirmedImport, type Preview, type Row, type User, options, post, useList, get, number, amount, text, label } from './api';
import { Busy, Empty, ErrorLine, Field, isOperator, Table, type Column } from './ui';

const formats = [
  { value: 'stripe_itemized', label: 'Stripe · Itemized payout reconciliation', kind: 'processor' },
  { value: 'stripe_balance', label: 'Stripe · Itemized balance', kind: 'processor' },
  { value: 'payout_control', label: 'Payout control CSV', kind: 'processor' },
  { value: 'adyen_settlement', label: 'Adyen Settlement Details CSV', kind: 'processor' },
  { value: 'bank_csv', label: 'Bank statement CSV', kind: 'bank' },
  { value: 'camt053', label: 'ISO 20022 camt.053 V08', kind: 'bank' },
  { value: 'ledger_csv', label: 'Internal ledger CSV', kind: 'ledger' },
];
const mapFields = ['posting_date', 'value_date', 'amount', 'debit', 'credit', 'currency', 'transaction_id', 'reference'];

export function ImportView({ user }: { user: User }) {
  const client = useQueryClient();
  const accountList = useList('accounts');
  const history = useList('imports');
  const profiles = useList('mapping-profiles');
  const [format, setFormat] = useState('stripe_itemized');
  const [file, setFile] = useState<File | null>(null);
  const [preview, setPreview] = useState<Preview | null>(null);
  const [result, setResult] = useState<ConfirmedImport | null>(null);
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const cancellation = useRef<AbortController | null>(null);
  const [dragging, setDragging] = useState(false);
  const selected = formats.find(item => item.value === format)!;
  const accounts = accountList.data?.Items.filter(item => item.kind === selected.kind);

  async function inspect(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!file) { setError(new Error('Choose a source file first.')); return; }
    const fields = new FormData(event.currentTarget);
    const options: { Format: string; DateLayout: string; TimeZone: string; Columns: Record<string, string> } = {
      Format: format, DateLayout: get(fields, 'layout'), TimeZone: get(fields, 'timezone'), Columns: {},
    };
    for (const field of mapFields) {
      const value = get(fields, 'map_' + field);
      if (value) options.Columns[field] = value;
    }
    const profile = profiles.data?.Items.find(row => row.id === number(fields, 'profile') && row.account_id === number(fields, 'account'));
    if (number(fields, 'profile') > 0 && !profile) { setError(new Error('Select a profile for this account.')); return; }
    if (profile) {
      const saved = profile.options as typeof options;
      if (saved.Format !== format) { setError(new Error('The profile uses a different report format.')); return; }
      Object.assign(options, saved);
    }
    const q = new URLSearchParams({ format, account: get(fields, 'account'), options: JSON.stringify(options) });
    const data = new FormData(); data.append('file', file);
    const controller = new AbortController();
    cancellation.current = controller;
    setBusy(true); setError(null); setPreview(null); setResult(null);
    try {
      const next = await api<Preview>('imports/preview?' + q, { method: 'POST', body: data, signal: controller.signal, headers: { 'X-CSRF-Token': user.CSRF } });
      setPreview(next);
    } catch (problem) { if (!controller.signal.aborted) setError(problem); }
    finally { setBusy(false); cancellation.current = null; }
  }

  async function confirm() {
    if (!preview) return;
    setBusy(true); setError(null);
    try {
      const outcome = await post<ConfirmedImport>('imports', { Token: preview.Token }, user);
      setResult(outcome); setPreview(null); setFile(null);
      await client.invalidateQueries();
    } catch (problem) { setError(problem); }
    finally { setBusy(false); }
  }

  async function discard() {
    if (!preview) return;
    setBusy(true); setError(null);
    try {
      await api('imports/preview/' + preview.Token, { method: 'DELETE', headers: { 'X-CSRF-Token': user.CSRF } });
      setPreview(null);
    } catch (problem) { setError(problem); }
    finally { setBusy(false); }
  }

  const report = result?.Report ?? preview?.Report;
  const sampleColumns: Column[] = [
    { key: 'Row', title: 'Row' }, { key: 'SourceID', title: 'Source identifier', mono: true },
    { key: 'Category', title: 'Category', render: row => text(row.Category).replaceAll('_', ' ') },
    { key: 'Net', title: 'Net', render: row => amount(row.Net, row.Currency), mono: true },
  ];
  const balanceColumns: Column[] = [
    { key: 'Statement', title: 'Statement' },
    { key: 'Status', title: 'Status', render: row => label(row.Status) },
    ...['Opening', 'Movement', 'Closing', 'Difference'].map(key => ({
      key, title: key === 'Movement' ? 'Booked movement' : key, mono: true,
      render: (row: Row) => amount(row[key], row.Currency),
    })),
    { key: 'Reason', title: 'Review detail', wide: true },
  ];
  return <div className="stack">
    {isOperator(user) && <section className="panel">
      <div className="panel-heading"><div><h2>New import</h2><p>Select a source account and inspect the report before confirming.</p></div><span className="tag"><FileText size={14} /> CSV / XML</span></div>
      <form className="panel-body form" onSubmit={inspect}>
        <div className="form-grid">
          <label className="field"><span>Report format</span><select value={format} onChange={event => { setFormat(event.target.value);setFile(null); }}>
            {formats.map(item => <option key={item.value} value={item.value}>{item.label}</option>)}</select></label>
          <Field key={selected.kind} title="Source account" name="account" options={options(accounts)} />
        </div>
        {isOperator(user) && accounts?.length === 0 && <div className="notice">Create a {selected.kind} account in <a href="#/accounts">Accounts &amp; rules</a> to import this format.</div>}
        <details className="mapping"><summary>Column mapping and report options</summary><div className="form-grid">
          <Field title="Saved mapping profile" name="profile" options={options(profiles.data?.Items)} required={false} />
          <Field title="Report time zone" name="timezone" required={false} placeholder="America/Chicago" />
          <Field title="Go date layout" name="layout" required={false} placeholder="2006-01-02" note="Leave blank to detect ISO dates and timestamps." />
          {format === 'bank_csv' && mapFields.map(key => <Field key={key} title={key.replaceAll('_', ' ')} name={'map_' + key} placeholder={key} required={false} />)}
        </div></details>
        <label className={'dropzone ' + (dragging ? 'dragging' : '')}
          onDragOver={event => { event.preventDefault(); setDragging(true); }}
          onDragLeave={() => setDragging(false)}
          onDrop={event => { event.preventDefault(); setDragging(false); setFile(event.dataTransfer.files[0] ?? null); }}>
          <UploadCloud size={25} /><strong>{file?.name ?? 'Drop a report here or browse files'}</strong>
          <span>{file ? new Intl.NumberFormat().format(file.size) + ' bytes selected' : 'Choose a CSV report or camt.053 XML statement.'}</span>
          <input aria-label="Source report" type="file" accept={format === 'camt053' ? '.xml,text/xml,application/xml' : '.csv,text/csv'} onChange={event => setFile(event.target.files?.[0] ?? null)} />
        </label>
        <ErrorLine error={error} />
        <div className="form-actions"><button className="button primary" type="submit" disabled={busy || !accounts?.length}>Preview import</button>
          {busy && cancellation.current && <button className="button" type="button" onClick={() => cancellation.current?.abort()}>Cancel upload</button>}
        </div>
      </form>
    </section>}
    {preview && report && <section className="panel">
      <div className="panel-heading"><div><h2>Import preview</h2><p>{report.Rows} rows · {report.Accepted} parsed · {report.Quarantined} quarantined · {report.Errors} invalid</p></div>
        <button className="icon-button" aria-label="Discard preview" onClick={discard} disabled={busy}><X size={18} /></button></div>
      {preview.DuplicateID > 0 && <div className="panel-body"><div className="notice">This exact file was already imported as batch #{preview.DuplicateID}.</div></div>}
      {report.Sample.length > 0 && <Table data={report.Sample.map((item, index) => ({ ...item, id: index + 1 }))} columns={sampleColumns} caption="Sanitized evidence preview" />}
      <div className="panel-body form-actions"><button className="button primary" onClick={confirm} disabled={busy || preview.DuplicateID > 0 || (report.Accepted + report.Quarantined === 0)}>Confirm import</button></div>
    </section>}
    {result && <div className="notice success" role="status"><CheckCircle2 size={18} /><span>Batch #{result.ID} · {result.Accepted} accepted · {result.Quarantined} quarantined · {result.ExactDuplicates} exact duplicates · {result.Conflicts} conflicts</span></div>}
    {Boolean(report?.BalanceChecks?.length) && <section className="panel"><div className="panel-heading"><h2>Statement balance checks</h2></div>
      <Table data={report?.BalanceChecks?.map(check => ({ ...check, id: check.Statement })) ?? []} columns={balanceColumns} caption="Statement balance checks" /></section>}
    {report && report.Diagnostics.length > 0 && <section className="panel"><div className="panel-heading"><h2>Row diagnostics</h2></div>
      <Table data={report.Diagnostics.map((item, index) => ({ ...item, id: index + 1 }))} columns={[{ key: 'Row', title: 'Row' }, { key: 'Code', title: 'Code', mono: true }, { key: 'Message', title: 'Finding' }]} caption="Import row diagnostics" /></section>}
    <section className="panel"><div className="panel-heading"><div><h2>Import history</h2><p>Confirmed uploads and their file digests</p></div></div>
      {history.isPending ? <Busy /> : history.error ? <ErrorLine error={history.error} /> : history.data?.Items.length
        ? <Table data={history.data.Items} columns={[{ key: 'id', title: 'Batch', render: row => '#' + row.id }, { key: 'account', title: 'Account' }, { key: 'format', title: 'Format' }, { key: 'digest', title: 'SHA-256', render: row => <span title={String(row.digest)}>{String(row.digest).slice(0, 16)}…</span>, mono: true }, { key: 'created_at', title: 'Imported (UTC)', render: row => String(row.created_at).slice(0, 16).replace('T', ' ') }]} caption="Import history" />
        : <Empty title="No confirmed imports">Confirmed files appear here with their source and digest.</Empty>}
    </section>
  </div>;
}
