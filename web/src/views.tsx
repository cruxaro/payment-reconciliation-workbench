import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query';
import { ArrowRight, CheckCircle2, CircleAlert, Clock3, Download, FileCheck2, Landmark, ListChecks, Play, Plus, Radio, Scale, ShieldCheck, X } from 'lucide-react';
import { amount, api, date, get, label, nested, number, type EvidenceOutcome, type Listing, type OverviewData, options, post, type ReplayResult, type Row, rows, text, useDetail, useList, type User, utc } from './api';
import { Busy, type Column, Dialog, Empty, ErrorLine, Field, Form, isOperator, Pages, Pill, Properties, Table, Toolbar } from './ui';

const status = (row: Row) => <Pill value={row.status} />;
const dateColumn = (key: string, title: string, clock = false): Column => ({ key, title, render: row => date(row[key], clock) });
const asLabel = (key: string, title: string): Column => ({ key, title, render: row => label(row[key]) });
const idColumn: Column = { key: 'id', title: 'Record', mono: true, render: row => '#' + row.id };
const stateColumn: Column = { key: 'status', title: 'State', render: status };
const unitsColumn: Column = { key: 'units', title: 'Amount', mono: true, render: row => amount(row.units, row.currency) };
const currencyOptions = ['USD', 'EUR', 'GBP', 'JPY', 'KWD', 'CAD', 'AUD', 'CHF', 'NZD', 'SEK', 'NOK', 'DKK', 'SGD', 'HKD', 'INR', 'BRL', 'MXN', 'PLN', 'CZK', 'HUF', 'KRW', 'CLP', 'ISK', 'IDR', 'AED', 'SAR', 'ZAR', 'CNY', 'TWD', 'BHD'].map(code => ({ value: code, label: code }));

const columns: Record<string, Column[]> = {
  events: [{ key: 'source_id', title: 'Source identifier', mono: true, render: row => row.source_id ? text(row.source_id) : '#' + row.id },
    { key: 'account', title: 'Account' }, asLabel('category', 'Event type'), { key: 'reference', title: 'Reference', mono: true }, unitsColumn, dateColumn('effective', 'Effective date')],
  settlements: [{ key: 'payout', title: 'Payout identifier', mono: true }, { key: 'account', title: 'Processor account' },
    unitsColumn, { key: 'item_count', title: 'Imported items' }, { key: 'item_total', title: 'Item net', mono: true, render: row => amount(row.item_total, row.currency) }, dateColumn('effective', 'Effective date')],
  runs: [idColumn, { key: 'relationship', title: 'Relationship' }, stateColumn, { key: 'progress', title: 'Progress', render: row => text(row.progress) + '%' },
    { key: 'attempt', title: 'Attempt' }, dateColumn('created_at', 'Queued (UTC)', true)],
  matches: [idColumn, { key: 'relationship', title: 'Relationship' }, { key: 'trace', title: 'Matching pass', render: row => label(nested(row.trace).Pass) },
    { key: 'currency', title: 'Currency' }, stateColumn, { key: 'job_id', title: 'Run' }],
  exceptions: [asLabel('kind', 'Finding'), stateColumn, { key: 'severity', title: 'Severity', render: row => <Pill value={row.severity} /> },
    { key: 'owner', title: 'Owner' }, unitsColumn, dateColumn('created_at', 'Opened')],
  approvals: [asLabel('kind', 'Decision'), { key: 'maker_name', title: 'Maker' }, stateColumn,
    { key: 'exception_id', title: 'Exception' }, { key: 'rationale', title: 'Maker rationale', wide: true }],
  journal: [idColumn, { key: 'debit', title: 'Debit account' }, { key: 'credit', title: 'Credit account' }, unitsColumn, { key: 'reversal_of', title: 'Reverses' }],
  periods: [{ key: 'relationship', title: 'Close period' }, dateColumn('date_from', 'Start (UTC)'), dateColumn('date_to', 'End · exclusive'), stateColumn, { key: 'snapshot_id', title: 'Snapshot' }],
  audit: [idColumn, asLabel('action', 'Action'), { key: 'username', title: 'Actor' }, dateColumn('occurred_at', 'Timestamp (UTC)', true), { key: 'hash', title: 'SHA-256', mono: true, render: row => <span title={text(row.hash)}>{text(row.hash).slice(0, 14)}…</span> }],
  users: [{ key: 'username', title: 'Username' }, asLabel('role', 'Role'), { key: 'active', title: 'Access', render: row => <Pill value={row.active ? 'active' : 'inactive'} /> }, dateColumn('created_at', 'Created')],
};

const blank: Record<string, [string, string]> = {
  events: ['No financial events', 'Confirm a source import to inspect individual records here.'],
  settlements: ['No payouts found', 'Import payout movements or payout control evidence to inspect their composition.'],
  runs: ['No reconciliation runs', 'Select a relationship and date range to queue a run.'],
  matches: ['No matches found', 'Completed reconciliation runs and approved manual matches appear here.'],
  exceptions: ['No exceptions found', 'Findings appear after confirmed imports and reconciliation runs.'],
  approvals: ['No financial decisions found', 'Adjustment, manual match, reversal and reopening requests appear here.'],
  journal: ['No journal entries', 'An independently approved adjustment creates a balanced journal entry.'],
  periods: ['No close periods', 'Create a period for a configured relationship to begin close preparation.'],
  audit: ['No audit records', 'Authoritative workspace activity appears here in sequence.'],
  users: ['No users found', 'Create an account to grant workspace access.'],
};

const statusFilters: Record<string, string[]> = {
  exceptions: ['open', 'investigating', 'pending_approval', 'resolved'],
  approvals: ['pending', 'approved', 'rejected'],
  runs: ['queued', 'running', 'failed', 'succeeded', 'cancelled'],
  matches: ['active', 'reversed'],
  periods: ['open', 'prepared', 'closed'],
};

export function Overview({ user }: { user: User }) {
  const overview = useQuery({ queryKey: ['overview'], queryFn: () => api<OverviewData>('overview'), refetchInterval: 8000 });
  const recent = useList('audit', { limit: '5' });
  const jobs = useList('runs', { limit: '5' });
  if (overview.isPending) return <Busy />;
  if (overview.error || !overview.data) return <ErrorLine error={overview.error} />;
  const { Totals, Partitions } = overview.data;
  const metrics = [
    { title: 'Source evidence', value: Totals.evidence, icon: Landmark, link: 'events', note: 'Imported canonical events' },
    { title: 'Open exceptions', value: Totals.exceptions, icon: CircleAlert, link: 'exceptions', note: 'Open, investigating or in review' },
    { title: 'Pending approvals', value: Totals.pending_approvals, icon: ShieldCheck, link: 'approvals', note: 'Awaiting an independent decision' },
    { title: 'Active runs', value: Totals.active_jobs, icon: Radio, link: 'runs', note: 'Queued or running' },
  ];
  return <div className="stack">
    <div className="metrics">{metrics.map(({ title, value, icon: Icon, link, note }) => <a href={'#/' + link} className="metric" key={title}>
      <div className="metric-label"><Icon size={17} strokeWidth={1.65} />{title}</div><strong>{new Intl.NumberFormat().format(value ?? 0)}</strong><p>{note}</p>
    </a>)}</div>
    <section className="panel">
      <div className="panel-heading"><div><h2>Account partitions</h2><p>Committed allocations per relationship and currency</p></div>
        <a href="#/accounts" className="button quiet">View accounts <ArrowRight size={15} /></a></div>
      {Partitions.length ? <Table columns={[{ key: 'label', title: 'Relationship' }, { key: 'currency', title: 'Currency' },
        asLabel('kind', 'Reconciliation stage'), { key: 'verified_units', title: 'Net allocated', render: row => amount(row.verified_units, row.currency), mono: true },
        { key: 'open_exceptions', title: 'Open exceptions', render: row => <span className={Number(row.open_exceptions) > 0 ? 'variance' : ''}>{text(row.open_exceptions)}</span> },
        dateColumn('last_run', 'Last completed run')]} data={Partitions} caption="Reconciliation partitions" />
        : <Empty title="No account partitions configured" action={user.Role === 'administrator' && <a className="button" href="#/accounts"><Plus size={15} /> Configure accounts</a>}>
          Set up a legal entity, source accounts and the relationships that can be reconciled.</Empty>}
      <div className="panel-foot"><span className="subtle-dot" /> Net allocated sums active right-side allocation legs within each partition. Signed legs can offset one another.</div>
    </section>
    <div className="overview-lower">
      <section className="panel"><div className="panel-heading"><div><h2>Close readiness</h2><p>Close and review workload</p></div><FileCheck2 size={18} /></div>
        <div className="readiness"><div><span><CheckCircle2 size={16} /> Closed periods</span><strong>{Totals.closed_periods}</strong></div>
          <div><span><ListChecks size={16} /> Confirmed imports</span><strong>{Totals.imports}</strong></div>
          <div><span><Scale size={16} /> Configured source accounts</span><strong>{Totals.accounts}</strong></div></div>
        <footer className="panel-foot"><a href="#/periods">Review close periods <ArrowRight size={14} /></a></footer>
      </section>
      <section className="panel"><div className="panel-heading"><div><h2>Recent decisions</h2><p>Latest workspace audit activity</p></div><Clock3 size={18} /></div>
        {recent.isPending ? <Busy /> : recent.data?.Items.length ? <ul className="activity-list">{recent.data.Items.map(row => <li key={row.id}>
          <span className="activity-dot" /><div><strong>{label(row.action)}</strong><small>{text(row.username)}</small></div><time>{date(row.occurred_at, true)}</time></li>)}</ul>
          : <Empty title="No recent decisions" />}
        <footer className="panel-foot"><a href="#/audit">Open audit explorer <ArrowRight size={14} /></a></footer>
      </section>
    </div>
    {jobs.data?.Items.length ? <section className="panel"><div className="panel-heading"><h2>Recent runs</h2><a className="button quiet" href="#/runs">All runs <ArrowRight size={15} /></a></div><Table data={jobs.data.Items} columns={columns.runs} caption="Recent reconciliation runs" /></section> : null}
  </div>;
}

const roles = ['administrator', 'operator', 'approver', 'viewer'].map(value => ({ value, label: label(value) }));
function RangeFields({ rules = false }: { rules?: boolean }) {
  const relationships = useList('relationships');
  const versions = useList('rules');
  const [rel, setRel] = useState('');
  return <>
    <label className="field"><span>Relationship</span><select name="RelationshipID" required value={rel} onChange={event => setRel(event.target.value)}>
      <option value="">Select…</option>{options(relationships.data?.Items).map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</select></label>
    {rules && <Field title="Rule version" name="RuleID" required={false} options={versions.data?.Items.filter(row => String(row.relationship_id) === rel).map(row => ({ value: String(row.id), label: 'Version #' + row.id }))} note="Leave blank to use the current rule." />}
    <div className="form-grid"><Field title="Start date (UTC)" name="From" type="date" /><Field title="End date (UTC, exclusive)" name="To" type="date" /></div>
  </>;
}
function readRange(data: FormData) { return { RelationshipID: number(data, 'RelationshipID'), RuleID: number(data, 'RuleID'), From: utc(data, 'From'), To: utc(data, 'To') }; }

function ExceptionScope({ currency, relationship, change }: { currency: string; relationship: string; change: (currency: string, relationship: string) => void }) {
  const relationships = useInfiniteQuery({
    queryKey: ['exception-relationships'],
    initialPageParam: 0,
    queryFn: ({ pageParam }) => api<Listing>('relationships?limit=100' + (pageParam ? '&after=' + pageParam : '')),
    getNextPageParam: page => page.More ? page.Items.at(-1)?.id : undefined,
  });
  return <>
    <select aria-label="Filter by currency" value={currency} onChange={event => change(event.target.value, relationship)}>
      <option value="">All currencies</option>{currencyOptions.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}
    </select>
    <select aria-label="Filter by relationship" value={relationship} onChange={event => change(currency, event.target.value)}>
      <option value="">All relationships</option>{relationships.data?.pages.flatMap(page => options(page.Items)).map(option =>
        <option key={option.value} value={option.value}>{option.label}</option>)}
    </select>
    {relationships.hasNextPage && <button type="button" className="button" disabled={relationships.isFetchingNextPage} onClick={() => relationships.fetchNextPage()}>Load more relationships</button>}
    <ErrorLine error={relationships.error} />
  </>;
}

export function DataView({ resource, user }: { resource: string; user: User }) {
  const client = useQueryClient();
  const [query, setQuery] = useState('');
  const [filter, setFilter] = useState('');
  const [currency, setCurrency] = useState('');
  const [relationship, setRelationship] = useState('');
  const [cursor, setCursor] = useState<number[]>([]);
  const [selected, setSelected] = useState<number | null>(null);
  const trigger = useRef<HTMLButtonElement | null>(null);
  const heading = useRef<HTMLHeadingElement | null>(null);
  useEffect(() => { if (selected !== null) heading.current?.focus(); }, [selected]);
  const [dialog, setDialog] = useState(false);
  const [notice, setNotice] = useState('');
  const [error, setError] = useState<unknown>();
  const params = { ...(query ? { q: query } : {}), ...(filter ? { status: filter } : {}),
    ...(currency ? { currency } : {}), ...(relationship ? { relationship } : {}),
    ...(cursor.length ? { after: String(cursor.at(-1)) } : {}), limit: '30' };
  const list = useList(resource, params);
  const detail = useDetail(resource, selected);
  const work = isOperator(user);
  const action = resource === 'runs' && work ? 'Start reconciliation' : resource === 'periods' && work ? 'Create close period' : resource === 'users' ? 'Add user' : '';
  const items = list.data?.Items ?? [];
  const [title, note] = blank[resource];
  const filtered = Boolean(query || filter || currency || relationship);
  function changeFilters() { setSelected(null); setCursor([]); }
  const refresh = useCallback(async (path: string, input: object) => {
    await post(path, input, user);
    await client.invalidateQueries();
  }, [client, user]);
  return <div className="stack">
    <div className="screen-actions">
      {action && <button type="button" className="button primary" onClick={() => setDialog(true)}>{resource === 'runs' ? <Play size={15} /> : <Plus size={16} />}{action}</button>}
      {resource === 'journal' && <a className="button" href="/api/v1/journal/export"><Download size={16} /> Export journal CSV</a>}
      {resource === 'audit' && <button type="button" className="button" onClick={async () => {
        setError(null); setNotice('');
        try { const result = await api<{ checkpoint: { Sequence: number; Hash: string } }>('audit/verify'); setNotice('Verified through sequence ' + result.checkpoint.Sequence + '. Checkpoint ' + result.checkpoint.Hash); }
        catch (problem) { setError(problem); }
      }}><ShieldCheck size={16} /> Verify audit chain</button>}
      {notice && <div className="notice success" role="status">{notice}</div>}
      <ErrorLine error={error} />
    </div>
    <div className={'data-layout ' + (selected !== null ? 'with-details' : '')}>
      <section className="panel">
        <Toolbar query={query} update={value => { setQuery(value); changeFilters(); }}>
          {statusFilters[resource] && <select aria-label="Filter by status" value={filter} onChange={event => { setFilter(event.target.value); changeFilters(); }}>
            <option value="">All statuses</option>{statusFilters[resource].map(state => <option key={state} value={state}>{label(state)}</option>)}</select>}
          {resource === 'exceptions' && <ExceptionScope currency={currency} relationship={relationship} change={(code, id) => {
            setCurrency(code); setRelationship(id); changeFilters();
          }} />}
        </Toolbar>
        {list.isPending ? <Busy /> : list.error ? <ErrorLine error={list.error} /> : items.length
          ? <Table data={items} columns={columns[resource]} select={(id, button) => { trigger.current = button; setSelected(id); }} selected={selected} caption={resource} />
          : <Empty title={filtered ? 'No records match these filters' : title}>{filtered ? 'Adjust the search or filters.' : note}</Empty>}
        {(cursor.length > 0 || list.data?.More) && <Pages depth={cursor.length} more={Boolean(list.data?.More)} previous={() => { setSelected(null); setCursor(cursor.slice(0, -1)); }}
          next={() => { if (items.length) { setSelected(null); setCursor([...cursor, items.at(-1)!.id]); } }} />}
      </section>
      {selected !== null && <section className="panel inspector" aria-label="Record details" key={selected}>
        <div className="panel-heading"><div><h2 ref={heading} tabIndex={-1}>{resource === 'exceptions' ? 'Investigation' : 'Record details'}</h2><p>Record #{selected}</p></div>
          <button className="icon-button" type="button" aria-label="Close details" onClick={() => { setSelected(null); trigger.current?.focus(); }}><X size={18} /></button></div>
        {detail.isPending ? <Busy /> : detail.error || !detail.data ? <ErrorLine error={detail.error} />
          : <Inspector resource={resource} row={detail.data} user={user} save={refresh} />}
      </section>}
    </div>
    {dialog && <Dialog title={action} close={() => setDialog(false)}><Form label={action} submit={async data => {
      if (resource === 'users') await refresh('users', { Username: get(data, 'Username'), Password: String(data.get('Password')), Role: get(data, 'Role') });
      else await refresh(resource, readRange(data));
      setDialog(false);
    }}>
      {resource === 'users' ? <><Field title="Username" name="Username" /><Field title="Temporary password" name="Password" type="password" note="Use at least 14 characters." />
        <Field title="Role" name="Role" options={roles} /></> : <RangeFields rules={resource === 'runs'} />}
    </Form></Dialog>}
  </div>;
}

function SettlementComposition({ row }: { row: Row }) {
  const activity = rows(row.items).filter(item => !String(item.category).startsWith('payout_') && !item.quarantined && /^-?\d+$/.test(String(item.net)));
  const byCategory = new Map<string, bigint>();
  for (const item of activity) byCategory.set(String(item.category), (byCategory.get(String(item.category)) ?? 0n) + BigInt(String(item.net)));
  const values = [...byCategory];
  const abs = (n: bigint) => n < 0n ? -n : n;
  const biggest = values.reduce((highest, [, n]) => abs(n) > highest ? abs(n) : highest, 1n);
  return <><div className="inset"><h3>Payout composition</h3>
    <p>{rows(row.items).length >= 250 ? 'Partial display of the first 250 source items.' : 'Net amounts from itemized source evidence, grouped by event category.'}</p>
    {values.length ? <div className="settlement-chart">{values.map(([category, n]) => <div key={category}>
      <span>{label(category)}</span><svg viewBox="0 0 200 12" preserveAspectRatio="none" aria-hidden="true"><rect width="200" height="12" rx="2" fill="var(--canvas)" />
      <rect x={n < 0n ? 100 - Number(abs(n) * 100n / biggest) : 100} width={Number(abs(n) * 100n / biggest)} height="12" rx="2" fill={n < 0n ? '#965536' : '#397464'} /></svg>
      <strong>{amount(String(n), row.currency)}</strong></div>)}</div> : <p>No attributed activity for this payout.</p>}
    <Properties data={{ 'Payout amount': amount(row.units, row.currency), 'Imported item net': amount(row.item_total, row.currency),
      'Unexplained difference': typeof row.units === 'string' && typeof row.item_total === 'string' ? amount(String(BigInt(row.units) - BigInt(row.item_total)), row.currency) : '—',
      'Imported items': row.item_count }} />
  </div><MiniTable title="Bank allocations" value={row.bank_allocations} columns={[{ key: 'reference', title: 'Reference' }, dateColumn('effective', 'Posting date'),
    { key: 'units', title: 'Allocated', render: item => amount(item.units, row.currency) }]} /></>;
}

function MiniTable({ title, value, columns }: { title: string; value: unknown; columns: Column[] }) {
  const items = rows(value);
  return <section className="detail-section"><h3>{title}</h3>{items.length ? <Table data={items} columns={columns} caption={title} /> : <p className="muted">No records.</p>}</section>;
}

function RunBalances({ value, currency, title }: { value: unknown; currency: unknown; title: string }) {
  const entries = rows(value).map((row, i) => ({ ...row, id: i + 1 }));
  if (!entries.length) return null;
  return <MiniTable title={title} value={entries} columns={[
    { key: 'Side', title: 'Side and sign', render: row => `${label(row.Side)} ${String(row.Sign)}` },
    { key: 'SourceUnits', title: 'Evidence', render: row => amount(row.SourceUnits, currency), mono: true },
    { key: 'PriorUnits', title: 'Allocated at cutoff', render: row => amount(row.PriorUnits, currency), mono: true },
    { key: 'NewUnits', title: 'Allocated by run', render: row => amount(row.NewUnits, currency), mono: true },
    { key: 'UnresolvedUnits', title: 'Unresolved', render: row => amount(row.UnresolvedUnits, currency), mono: true },
    { key: 'UnresolvedEvidence', title: 'Unresolved records' },
  ]} />;
}

function ExceptionFinding({ row }: { row: Row }) {
  const [sourceOpen, setSourceOpen] = useState(false);
  const evidenceID = typeof row.evidence_id === 'number' ? row.evidence_id : null;
  const evidence = useDetail('events', sourceOpen ? evidenceID : null);
  const trace = { ...nested(row.detail) };
  for (const key of ['LeftAmount', 'RightAmount', 'Tolerance']) {
    if (typeof row.currency === 'string' && typeof trace[key] === 'string' && /^-?\d+$/.test(trace[key])) trace[key] = amount(trace[key], row.currency);
  }
  const source = evidence.data;
  return <>
    <section className="inset"><h3>Source evidence</h3>
      {evidenceID !== null ? <>
        <Properties data={{ 'Source identifier': row.source_id, 'Event type': label(row.category), 'Net amount': amount(row.units, row.currency) }} />
        <button className="button" onClick={() => setSourceOpen(true)}>Inspect transaction #{evidenceID}</button>
      </> : <p>{row.import_id ? 'Linked to import batch #' + row.import_id + '. No individual transaction is linked.' : 'No source transaction or import batch is linked.'}</p>}
    </section>
    <details className="record-properties"><summary>Finding details</summary><Properties data={trace} /></details>
    {sourceOpen && <Dialog title={'Source transaction #' + evidenceID} close={() => setSourceOpen(false)}>
      {evidence.isPending ? <Busy /> : evidence.error ? <ErrorLine error={evidence.error} /> : source && <Properties data={{
        'Source identifier': source.source_id, 'Account': source.account, 'Event type': label(source.category),
        'Effective date (UTC)': date(source.effective), 'Net amount': amount(source.units, source.currency),
        'Reference': source.reference, 'Payout': source.payout, 'Import batch': source.import_id, 'Source row': source.row_number,
      }} />}
    </Dialog>}
  </>;
}

function Inspector({ resource, row, user, save }: { resource: string; row: Row; user: User; save: (path: string, input: object) => Promise<void> }) {
  const [action, setAction] = useState('');
  const [message, setMessage] = useState('');
  const [error, setError] = useState<unknown>();
  const [working, setWorking] = useState(false);
  const operators = isOperator(user);
  const approver = user.Role === 'approver';
  const trace = nested(row.trace);
  const details = nested(row.details);
  const run = nested(row.result);
  const id = row.id;
  const call = async (path: string, body: object = {}) => {
    setWorking(true); setMessage(''); setError(null);
    try { await save(path, body); setMessage('Saved.'); }
    catch (problem) { setError(problem); }
    finally { setWorking(false); }
  };
  const heading = columns[resource][0].render?.(row) ?? text(row[columns[resource][0].key]);
  return <div className="inspector-body">
    <div className="record-title"><strong>{heading}</strong>{typeof row.status === 'string' && <Pill value={row.status} />}</div>
    {resource === 'settlements' && <SettlementComposition row={row} />}
    {resource === 'runs' && <RunBalances value={run.balances} currency={run.currency} title="Evidence balances" />}
    {resource === 'matches' && <><MiniTable title="Allocated evidence" value={rows(row.legs).map((leg, i) => ({ ...leg, id: i + 1 }))}
      columns={[asLabel('side', 'Side'), { key: 'source_id', title: 'Source', mono: true }, { key: 'account', title: 'Account' },
        { key: 'units', title: 'Allocated', render: leg => amount(leg.units, row.currency), mono: true }]} />
      <div className="inset"><h3>Decision trace</h3><Properties data={trace} /></div></>}
    {resource === 'exceptions' && <><ExceptionFinding row={row} />
      <section className="inset"><h3>Investigation history</h3>{rows(row.notes).length ? <ul className="investigation-notes">
        {rows(row.notes).map((entry, i) => <li key={i}><p>{text(entry.note)}</p><small>{text(entry.actor)} · {date(entry.occurred_at, true)} UTC</small></li>)}
      </ul> : <p>No investigation notes.</p>}</section></>}
    {resource === 'events' && <MiniTable title="Lifecycle evidence" value={row.related_events}
      columns={[{ key: 'source_id', title: 'Source identifier' }, asLabel('category', 'Category'), dateColumn('effective', 'Effective date'),
        { key: 'units', title: 'Amount', render: leg => amount(leg.units, row.currency) }]} />}
    {resource === 'approvals' && <div className="inset"><h3>Proposed decision</h3><p>{text(row.rationale)}</p><Properties data={details} /></div>}
    {resource === 'journal' && <div className="inset"><h3>Balanced posting</h3><Properties data={{ Debit: row.debit, Credit: row.credit, Amount: amount(row.units, row.currency), Reversal: row.reversal_of }} /></div>}
    <details className="record-properties" open={resource === 'events' || resource === 'audit' || resource === 'runs'}>
      <summary>Record fields</summary>
      <Properties data={row} filter={Object.keys(row).filter(key => !['items', 'legs', 'notes', 'trace', 'bank_allocations', 'related_events', 'snapshot'].includes(key))} />
    </details>
    {resource === 'runs' && row.error ? <div className="notice danger">{text(row.error)}</div> : null}
    <ErrorLine error={error} />{message && <div className="notice success" role="status">{message}</div>}
    <div className="detail-actions">
      {resource === 'runs' && operators && ['queued', 'running'].includes(String(row.status)) && <button className="button" disabled={working} onClick={() => call('runs/' + id + '/cancel')}>Cancel run</button>}
      {resource === 'exceptions' && operators && <><button className="button" onClick={() => setAction('investigate')}>Add note or assign</button>
        {['open', 'investigating'].includes(String(row.status)) && <><button className="button primary" onClick={() => setAction('journal')}>Propose adjustment</button>
        {Boolean(row.relationship_id) && <button className="button" onClick={() => setAction('manual_match')}>Propose manual match</button>}</>}</>}
      {resource === 'approvals' && approver && row.status === 'pending' && row.maker !== user.ID && <><button className="button primary" onClick={() => setAction('approve')}>Approve</button>
        <button className="button" onClick={() => setAction('reject')}>Reject</button></>}
      {resource === 'journal' && operators && !row.reversal_of && <button className="button" onClick={() => setAction('journal_reversal')}>Request reversal</button>}
      {resource === 'matches' && operators && row.status === 'active' && <button className="button" onClick={() => setAction('match_reversal')}>Request reversal</button>}
      {resource === 'periods' && <>
        {operators && row.status === 'open' && <button className="button primary" disabled={working} onClick={() => call('periods/' + id + '/prepare')}>Prepare period</button>}
        {row.status !== 'closed' && <button className="button" disabled={working} onClick={async () => {
          setWorking(true); setError(null); setMessage('');
          try { const check = await api<{ Blockers: string[] }>('periods/' + id + '/verify'); setMessage(check.Blockers.length ? check.Blockers.join(' • ') : 'No close blockers found.'); }
          catch (problem) { setError(problem); } finally { setWorking(false); }
        }}>Verify close readiness</button>}
        {approver && row.status === 'prepared' && <button className="button primary" disabled={working} onClick={() => call('periods/' + id + '/close')}>Close period</button>}
        {Boolean(row.snapshot_id) && <a className="button" href={'/api/v1/evidence-bundles/' + row.snapshot_id} aria-describedby={'export-scope-' + id}><Download size={15} /> Export evidence bundle</a>}
        {operators && row.status === 'closed' && <button className="button" onClick={() => setAction('reopen')}>Request reopening</button>}
      </>}
      {resource === 'users' && row.id !== user.ID && <button className="button" onClick={() => setAction('access')}>Change access</button>}
    </div>
    {resource === 'periods' && Boolean(row.snapshot_id) && <p className="muted" id={'export-scope-' + id}>The bundle includes this period’s snapshot and the workspace audit history through its close checkpoint.</p>}
    {action && <DecisionDialog kind={action} row={row} close={() => setAction('')} save={save} />}
  </div>;
}

const actions: Record<string, string> = { investigate: 'Save investigation', journal: 'Propose adjustment', manual_match: 'Propose manual match', journal_reversal: 'Request journal reversal',
  match_reversal: 'Request match reversal', reopen: 'Request reopening', approve: 'Approve decision', reject: 'Reject decision', access: 'Update access' };

function DecisionDialog({ kind, row, close, save }: { kind: string; row: Row; close: () => void; save: (path: string, input: object) => Promise<void> }) {
  const action = actions[kind];
  return <Dialog title={action} close={close}><Form label={action} submit={async data => {
    const Rationale = get(data, 'Rationale');
    if (kind === 'access') await save('users/' + row.id + '/update', { Role: get(data, 'Role'), Active: get(data, 'Active') === 'active' });
    else if (kind === 'investigate') await save('exceptions/' + row.id + '/investigate', { Note: Rationale, OwnerID: get(data, 'OwnerID') ? number(data, 'OwnerID') : null });
    else if (kind === 'approve' || kind === 'reject') await save('approvals/' + row.id + '/decide', { Approve: kind === 'approve', Rationale });
    else if (kind === 'journal') await save('approvals', { Kind: kind, ExceptionID: row.id, Rationale, Currency: get(data, 'Currency'), Debit: get(data, 'Debit'), Credit: get(data, 'Credit'), Amount: get(data, 'Amount') });
    else if (kind === 'manual_match') {
      const Legs = get(data, 'Legs').split('\n').filter(Boolean).map(line => {
        const [id, side, units] = line.trim().split(/\s*,\s*/);
        if (!/^\d+$/.test(id) || !['left', 'right'].includes(side) || !/^-?\d+$/.test(units)) throw new Error('Enter each leg as evidence ID, side, signed minor units.');
        return { EvidenceID: Number(id), Side: side, Units: units };
      });
      await save('approvals', { Kind: kind, ExceptionID: row.id, RelationshipID: row.relationship_id, Rationale, Legs });
    } else await save('approvals', { Kind: kind, OriginalID: row.id, Rationale });
    close();
  }}>
    {kind === 'access' ? <><Field title="Role" name="Role" options={roles} value={String(row.role)} /><Field title="Access state" name="Active"
      options={[{ value: 'active', label: 'Active' }, { value: 'inactive', label: 'Disabled' }]} value={row.active ? 'active' : 'inactive'} /></>
      : <Field title={kind === 'investigate' ? 'Investigation note' : 'Rationale'} name="Rationale" type="textarea" />}
    {kind === 'investigate' && <Field title="Assignee user ID" name="OwnerID" type="number" min={0} required={false} note="Leave blank to keep the current owner. Use 0 to clear ownership." />}
    {kind === 'journal' && <><div className="form-grid"><Field title="Currency" name="Currency" options={currencyOptions} value={String(row.currency ?? '')} />
      <Field title="Amount" name="Amount" placeholder="12.34" /></div><div className="form-grid"><Field title="Debit account code" name="Debit" /><Field title="Credit account code" name="Credit" /></div></>}
    {kind === 'manual_match' && <Field title="Allocation legs" name="Legs" type="textarea" placeholder={'21,left,1000\n22,right,1000'} note="Enter one evidence ID, side and signed minor-unit amount per line." />}
  </Form></Dialog>;
}

const configGroups = [
  { key: 'entities', title: 'Legal entities', columns: [{ key: 'label', title: 'Entity name' }] },
  { key: 'accounts', title: 'Source accounts', columns: [{ key: 'label', title: 'Account name' }, asLabel('kind', 'Source type'), { key: 'entity', title: 'Legal entity' }] },
  { key: 'relationships', title: 'Relationships', columns: [{ key: 'label', title: 'Relationship' }, asLabel('kind', 'Stage'), { key: 'currency', title: 'Currency' }, { key: 'left_account', title: 'Left account' }, { key: 'right_account', title: 'Right account' }] },
  { key: 'rules', title: 'Rule versions', columns: [idColumn, { key: 'relationship_id', title: 'Relationship' },
    { key: 'window_days', title: 'Window', render: (row: Row) => `${text(row.window_days)} ${row.business_days ? 'business days' : 'calendar days'}` },
    { key: 'max_pool', title: 'Pool maximum' }, { key: 'max_subset', title: 'Subset maximum' }, { key: 'budget', title: 'Operations' }] },
  { key: 'fee-schedules', title: 'Fee schedules', columns: [idColumn, { key: 'account_id', title: 'Account' }, asLabel('category', 'Event type'), { key: 'currency', title: 'Currency' }, dateColumn('effective_from', 'Effective from')] },
  { key: 'mapping-profiles', title: 'Import mappings', columns: [{ key: 'label', title: 'Profile' }, { key: 'account_id', title: 'Account' }, { key: 'options', title: 'Format', render: (row: Row) => text(nested(row.options).Format) }] },
];

export function ConfigView({ user }: { user: User }) {
  const [tab, setTab] = useState('entities');
  const [dialog, setDialog] = useState(false);
  const list = useList(tab);
  const client = useQueryClient();
  const config = configGroups.find(group => group.key === tab)!;
  return <div className="stack"><nav className="tabs" aria-label="Configuration sections">
    {configGroups.map(item => <button type="button" key={item.key} aria-current={item.key === tab ? 'page' : undefined} onClick={() => setTab(item.key)}>{item.title}</button>)}</nav>
    <section className="panel"><div className="panel-heading"><h2>{config.title}</h2>{user.Role === 'administrator' &&
      <button className="button primary" onClick={() => setDialog(true)}><Plus size={15} /> Add {({ entities: 'entity', accounts: 'account', relationships: 'relationship', rules: 'rule version', 'fee-schedules': 'fee schedule', 'mapping-profiles': 'mapping' })[tab]}</button>}</div>
      {list.isPending ? <Busy /> : list.error ? <ErrorLine error={list.error} /> : list.data?.Items.length
        ? <Table data={list.data.Items} columns={config.columns} caption={config.title} /> : <Empty title={'No ' + config.title.toLowerCase() + ' configured'} />}
    </section>
    {dialog && <Dialog title={'Configure ' + config.title.toLowerCase()} close={() => setDialog(false)}>
      <Configuration type={tab} save={async data => { await post(tab, data, user); await client.invalidateQueries(); setDialog(false); }} />
    </Dialog>}
  </div>;
}

function Configuration({ type, save }: { type: string; save: (input: object) => Promise<void> }) {
  const entities = useList('entities');
  const accounts = useList('accounts');
  const relationships = useList('relationships');
  const [kind, setKind] = useState('');
  const [entity, setEntity] = useState('');
  const [feeCategory, setFeeCategory] = useState('charge_captured');
  const selected = accounts.data?.Items.filter(row => String(row.entity_id) === entity);
  const sideA = selected?.filter(row => row.kind === (kind === 'ledger_activity' ? 'ledger' : 'processor'));
  const sideB = selected?.filter(row => row.kind === (kind === 'ledger_activity' ? 'processor' : 'bank'));
  const relationshipKinds = [{ value: 'ledger_activity', label: 'Ledger to processor activity' }, { value: 'activity_payout', label: 'Processor activity to payout' }, { value: 'payout_bank', label: 'Payout to bank' }];
  return <Form label="Save configuration" submit={async data => {
    const base = { Label: get(data, 'Label'), EntityID: number(data, 'EntityID'), Kind: get(data, 'Kind'), SourceRef: get(data, 'SourceRef'),
      Currency: get(data, 'Currency'), LeftID: number(data, 'LeftID'), RightID: kind === 'activity_payout' ? number(data, 'LeftID') : number(data, 'RightID'),
      AccountID: number(data, 'AccountID'), RelationshipID: number(data, 'RelationshipID') };
    if (type === 'rules') await save({ ...base, Rule: ruleFrom(data) });
    else if (type === 'fee-schedules') await save({ ...base, Category: feeCategory, Effective: utc(data, 'Effective'), Fee: {
      Numerator: get(data, 'Numerator'), Denominator: get(data, 'Denominator'), Fixed: get(data, 'Fixed'), Min: get(data, 'Min') || null, Max: get(data, 'Max') || null, Rounding: get(data, 'Rounding'), Credit: get(data, 'FeeDirection') === 'credit',
    } });
    else if (type === 'mapping-profiles') await save({ ...base, Profile: { Format: 'bank_csv', Columns: JSON.parse(get(data, 'Columns') || '{}'), DateLayout: get(data, 'DateLayout'), TimeZone: get(data, 'TimeZone') } });
    else await save(base);
  }}>
    {['entities', 'accounts', 'relationships', 'mapping-profiles'].includes(type) && <Field title="Name" name="Label" />}
    {['accounts', 'relationships'].includes(type) &&
      <label className="field"><span>Legal entity</span><select name="EntityID" value={entity} required onChange={event => setEntity(event.target.value)}>
        <option value="">Select…</option>{options(entities.data?.Items).map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</select></label>}
    {type === 'accounts' && <><Field title="Source type" name="Kind" options={['ledger', 'processor', 'bank'].map(value => ({ value, label: label(value) }))} />
      <Field title="Source account identifier" name="SourceRef" required={false} note="Required for Adyen merchant and camt.053 account validation." /></>}
    {type === 'relationships' && <>
      <label className="field"><span>Reconciliation stage</span><select name="Kind" value={kind} onChange={event => setKind(event.target.value)} required>
        <option value="">Select…</option>{relationshipKinds.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</select></label>
      <Field title="Currency" name="Currency" options={currencyOptions} value="USD" />
      <div className="form-grid"><Field key={kind + '-left'} title="Left account" name="LeftID" options={options(sideA)} />
        {kind !== 'activity_payout' && <Field key={kind + '-right'} title="Right account" name="RightID" options={options(sideB)} />}</div></>}
    {type === 'rules' && <><Field title="Relationship" name="RelationshipID" options={options(relationships.data?.Items)} /><RuleFields /></>}
    {type === 'fee-schedules' && <><Field title="Processor account" name="AccountID" options={options(accounts.data?.Items.filter(row => row.kind === 'processor'))} />
      <div className="form-grid"><Field title="Currency" name="Currency" options={currencyOptions} value="USD" /><Field title="Effective from (UTC)" name="Effective" type="date" /></div>
      <div className="form-grid"><label className="field"><span>Fee event</span><select value={feeCategory} onChange={event => setFeeCategory(event.target.value)}>
        {['charge_captured', 'refund_issued', 'refund_reversed', 'dispute_fee'].map(value => <option value={value} key={value}>{label(value)}</option>)}
      </select></label><Field title="Fee direction" name="FeeDirection" options={[{ value: 'debit', label: 'Charge' }, { value: 'credit', label: 'Credit' }]} value="debit" /></div>
      <div className="form-grid" key={feeCategory}><Field title="Rate numerator" name="Numerator" type="number" min={0} max={feeCategory === 'dispute_fee' ? 0 : undefined} value={feeCategory === 'charge_captured' ? '29' : '0'} /><Field title="Rate denominator" name="Denominator" type="number" min={1} value="1000" />
      <Field title="Fixed fee in minor units" name="Fixed" type="number" min={0} value={feeCategory === 'charge_captured' ? '30' : '0'} /><Field title="Rounding" name="Rounding" options={['half_up', 'half_even', 'down'].map(value => ({ value, label: label(value) }))} value="half_up" />
      <Field title="Minimum in minor units" name="Min" type="number" min={0} required={false} /><Field title="Maximum in minor units" name="Max" type="number" min={0} required={false} /></div></>}
    {type === 'mapping-profiles' && <><Field title="Bank account" name="AccountID" options={options(accounts.data?.Items.filter(row => row.kind === 'bank'))} />
      <Field title="Bank column mapping (JSON)" name="Columns" type="textarea" placeholder={'{"posting_date":"Date","amount":"Net"}'} />
      <Field title="Go date layout" name="DateLayout" placeholder="2006-01-02" required={false} /><Field title="Report time zone" name="TimeZone" placeholder="UTC" required={false} /></>}
  </Form>;
}

function ruleFrom(data: FormData) {
  return { WindowDays: number(data, 'WindowDays'), MaxPool: number(data, 'MaxPool'), MaxSubset: number(data, 'MaxSubset'), Budget: number(data, 'Budget'),
    BusinessDays: data.has('BusinessDays'), Holidays: get(data, 'Holidays').split(/[,\s]+/).filter(Boolean) };
}
function RuleFields() {
  const [businessDays, setBusinessDays] = useState(false);
  return <div className="form-grid">
    <Field title="Date window (days)" name="WindowDays" type="number" value={5} min={0} max={60} />
    <Field title="Candidate pool limit" name="MaxPool" type="number" value={60} min={2} max={60} />
    <Field title="Maximum legs per subset" name="MaxSubset" type="number" value={8} min={2} max={8} />
    <Field title="Solver operation budget" name="Budget" type="number" value={40000} min={10} max={200000} />
    <label className="checkbox"><input type="checkbox" name="BusinessDays" checked={businessDays} onChange={event => setBusinessDays(event.target.checked)} /> Count business days</label>
    {businessDays && <Field title="Weekday holidays (UTC)" name="Holidays" type="textarea" required={false} note="Enter YYYY-MM-DD dates separated by commas or new lines." />}
  </div>;
}

function replayOutcome(value: EvidenceOutcome, currency: string) {
  const details = value.Units === undefined ? [] : [amount(value.Units, currency), label(value.Pass)];
  details.push(...(value.Findings ?? []).map(label));
  return details.length ? details.join(' · ') : '—';
}

export function ReplayView({ user }: { user: User }) {
  const [result, setResult] = useState<ReplayResult>();
  const [compare, setCompare] = useState(false);
  const panels: { title: string; value: ReplayResult['Baseline'] }[] = useMemo(() => !result ? [] :
    [{ title: 'Baseline rule', value: result.Baseline }, ...(result.Alternative ? [{ title: 'Alternative rule', value: result.Alternative }] : [])], [result]);
  return <div className="stack"><section className="panel replay-form">
    <div className="panel-heading"><div><h2>Replay configuration</h2><p>Reads historical evidence and allocations at the selected audit sequence.</p></div><HistoryBadge /></div>
    <div className="panel-body"><Form label="Run isolated replay" submit={async data => {
      setResult(await post<ReplayResult>('replay', { ...readRange(data), Cutoff: number(data, 'Cutoff'), Alternative: compare ? ruleFrom(data) : null }, user));
    }}>
      <RangeFields rules /><Field title="Evidence cutoff sequence" name="Cutoff" type="number" min={0} required={false} note="Leave blank to capture the current checkpoint." />
      <label className="checkbox"><input type="checkbox" checked={compare} onChange={event => setCompare(event.target.checked)} /> Compare an alternative rule</label>
      {compare && <RuleFields />}
    </Form></div>
  </section>
    {result && <section className="panel"><div className="panel-heading"><div><h2>Replay outcomes</h2><p>Evidence cutoff #{result.Cutoff}</p></div>
      <a className="button" download={'replay-' + result.Cutoff + '.json'} href={'data:application/json,' + encodeURIComponent(JSON.stringify(result, null, 2))}><Download size={15} /> Export replay</a></div>
      <div className="replay-results">{panels.map(({ title, value }) => <div className="panel-body" key={title}><h3>{title}</h3><Properties data={{ Matches: value.Matches.length, Findings: value.Findings.length }} />
        <RunBalances value={value.Balances} currency={value.Currency} title={title + ' evidence balances'} />
        {value.Findings.length > 0 && <Table data={value.Findings.map((finding, index) => ({ ...finding, id: index + 1 }))} columns={[asLabel('Kind', 'Finding'), { key: 'EvidenceID', title: 'Evidence' }]} caption={title + ' findings'} />}</div>)}</div>
      {result.Comparison && <div className="panel-body"><h3>Evidence differences</h3>
        {result.Comparison.Total ? <><p>{result.Comparison.Total} changed evidence records{result.Comparison.Total > 100 ? ' · Showing the first 100' : ''}.</p>
          <Table data={result.Comparison.Items.slice(0, 100).map(item => ({ ...item, id: item.EvidenceID }))}
            columns={[{ key: 'EvidenceID', title: 'Evidence' },
              { key: 'Baseline', title: 'Baseline', render: item => replayOutcome(item.Baseline as EvidenceOutcome, result.Baseline.Currency) },
              { key: 'Alternative', title: 'Alternative', render: item => replayOutcome(item.Alternative as EvidenceOutcome, result.Baseline.Currency) },
              { key: 'Reasons', title: 'Change', render: item => (item.Reasons as string[]).map(label).join(' · ') }]}
            caption="Evidence differences" /></> : <p>Both rules reached the same decisions.</p>}
      </div>}
    </section>}
  </div>;
}

function HistoryBadge() { return <span className="tag"><ShieldCheck size={14} /> Read-only</span>; }

export function Operations() {
  const metrics = useQuery({ queryKey: ['operations'], queryFn: () => api<Record<string, unknown>>('operations'), refetchInterval: 3000 });
  const failed = useList('runs', { status: 'failed', limit: '10' });
  let body: ReactNode = <Busy />;
  if (metrics.error) body = <ErrorLine error={metrics.error} />;
  else if (metrics.data) body = <div className="panel-body"><Properties data={metrics.data} /></div>;
  return <div className="stack">
    <section className="panel"><div className="panel-heading"><div><h2>Database and job queue</h2><p>Counts from PostgreSQL and current worker job leases</p></div>{metrics.data && <Pill value={metrics.data.database} />}</div>{body}</section>
    <section className="panel"><div className="panel-heading"><h2>Recent failed jobs</h2><a href="#/runs" className="button quiet">All runs <ArrowRight size={15} /></a></div>
      {failed.error ? <ErrorLine error={failed.error} /> : failed.data?.Items.length
        ? <Table data={failed.data.Items} columns={columns.runs} caption="Failed reconciliation runs" /> : <Empty title="No failed jobs" />}</section>
  </div>;
}
