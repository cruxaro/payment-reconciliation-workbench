import { useId, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react';
import { flexRender, getCoreRowModel, getSortedRowModel, type SortingState, useReactTable } from '@tanstack/react-table';
import { ArrowDown, ArrowDownUp, ArrowLeft, ArrowRight, ArrowUpRight, CircleAlert, Inbox, LoaderCircle, Search, X } from 'lucide-react';
import { type Row, type User, text, label } from './api';

export const isOperator = (user: User) => user.Role === 'administrator' || user.Role === 'operator';
export const errorMessage = (error: unknown) => error instanceof Error ? error.message : 'The request failed.';

export function Busy() { return <div className="busy" role="status"><LoaderCircle size={16} /> Loading…</div>; }
export function ErrorLine({ error }: { error: unknown }) { return error ? <div role="alert" className="notice danger"><CircleAlert size={16} /><span>{errorMessage(error)}</span></div> : null; }
export function Empty({ title, children, action }: { title: string; children?: ReactNode; action?: ReactNode }) {
  return <div className="empty"><div className="empty-icon"><Inbox size={21} strokeWidth={1.55} /></div><strong>{title}</strong>{children && <p>{children}</p>}{action}</div>;
}
export function Pill({ value }: { value: unknown }) {
  const state = String(value ?? '');
  const color = /^(approved|resolved|succeeded|closed|active|verified|ready)$/.test(state)
    ? 'good' : /failed|error|rejected|quarantined|mismatch/.test(state) ? 'bad'
      : /pending|open|warning|investigating|running|prepared|queued|unverified/.test(state) ? 'warn' : 'plain';
  return <span className={'pill ' + color}><i aria-hidden="true" />{label(value)}</span>;
}
export type Column = { key: string; title: string; render?: (row: Row) => ReactNode; mono?: boolean; wide?: boolean };
export function Table({ data, columns, select, selected, caption }: { data: Row[]; columns: Column[]; select?: (id: number, trigger: HTMLButtonElement | null) => void; selected?: number | null; caption: string }) {
  const [sorting, setSorting] = useState<SortingState>([]);
  const definitions = useMemo(() => columns.map(column => ({
    id: column.key, accessorFn: (row: Row) => row[column.key], header: column.title,
  })), [columns]);
  // TanStack Table's instance manages its sorting state through this hook.
  const table = useReactTable({ data, columns: definitions, state: { sorting }, onSortingChange: setSorting,
    getCoreRowModel: getCoreRowModel(), getSortedRowModel: getSortedRowModel() });
  return <div className="table-scroll"><table><caption className="sr">{caption}</caption>
    <thead>{table.getHeaderGroups().map(group => <tr key={group.id}>{group.headers.map(header => <th key={header.id}
      aria-sort={header.column.getIsSorted() === 'asc' ? 'ascending' : header.column.getIsSorted() === 'desc' ? 'descending' : 'none'}>
      <button type="button" onClick={header.column.getToggleSortingHandler()}>{flexRender(header.column.columnDef.header, header.getContext())}
        {header.column.getIsSorted() ? <ArrowDown size={12} className={header.column.getIsSorted() === 'asc' ? 'flipped' : ''} /> : <ArrowDownUp size={12} />}</button>
    </th>)}{select && <th className="arrow"><span className="sr">Open details</span></th>}</tr>)}</thead>
    <tbody>{table.getRowModel().rows.map(item => {
      const row = item.original;
      return <tr key={row.id} className={row.id === selected ? 'selected' : ''} onClick={select ? event => select(row.id, event.currentTarget.querySelector('button.row-link')) : undefined}>
        {columns.map((column, index) => <td key={column.key} className={(column.mono ? 'mono' : '') + (column.wide ? ' col-wide' : '')}>
          {index === 0 && select
            ? <button className="row-link" type="button" onClick={event => { event.stopPropagation(); select(row.id, event.currentTarget); }}>
                {column.render?.(row) ?? text(row[column.key])}</button>
            : column.render?.(row) ?? text(row[column.key])}
        </td>)}
        {select && <td className="arrow" aria-hidden="true"><ArrowUpRight size={15} /></td>}
      </tr>;
    })}</tbody></table></div>;
}

export function Toolbar({ query, update, children }: { query: string; update: (value: string) => void; children?: ReactNode }) {
  return <div className="toolbar"><label className="search"><Search size={16} /><input type="search" value={query} onChange={event => update(event.target.value)} placeholder="Search records" aria-label="Search records" /></label>{children}</div>;
}

export function Pages({ depth, more, next, previous }: { depth: number; more: boolean; next: () => void; previous: () => void }) {
  return <div className="pagination"><span>Page {depth + 1}</span><button className="icon-button" type="button" disabled={depth === 0} onClick={previous} aria-label="Previous page"><ArrowLeft size={15} /></button>
    <button className="icon-button" type="button" disabled={!more} onClick={next} aria-label="Next page"><ArrowRight size={15} /></button></div>;
}

export function Field({ title, name, type = 'text', required = true, placeholder, value, min, max, options, note }:
    { title: string; name: string; type?: string; required?: boolean; placeholder?: string; value?: string | number; min?: number; max?: number; options?: { value: string; label: string }[]; note?: string }) {
  const id = useId();
  const accessibility = { 'aria-labelledby': id + '-label', 'aria-describedby': note ? id + '-note' : undefined };
  return <label className="field"><span id={id + '-label'}>{title}</span>{options
    ? <select {...accessibility} name={name} required={required} defaultValue={value ?? ''}><option value="">{required ? 'Select…' : 'None'}</option>{options.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</select>
    : type === 'textarea' ? <textarea {...accessibility} name={name} required={required} placeholder={placeholder} defaultValue={value} />
      : <input {...accessibility} name={name} type={type} required={required} placeholder={placeholder} defaultValue={value} min={min} max={max} autoComplete={name === 'Username' ? 'username' : name === 'Password' ? 'current-password' : undefined} />}
    {note && <small id={id + '-note'}>{note}</small>}
  </label>;
}

export function Form({ children, label: title, submit }: { children: ReactNode; label: string; submit: (data: FormData) => Promise<unknown> }) {
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [saved, setSaved] = useState(false);
  async function handle(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (pending) return;
    setPending(true); setError(null); setSaved(false);
    try { await submit(new FormData(event.currentTarget)); setSaved(true); }
    catch (problem) { setError(problem); }
    finally { setPending(false); }
  }
  return <form onSubmit={handle} className="form">
    {children}
    <ErrorLine error={error} />
    {saved && <div className="notice success" role="status">Saved.</div>}
    <div className="form-actions"><button className="button primary" type="submit" disabled={pending}>{pending ? 'Working…' : title}</button></div>
  </form>;
}

export function Dialog({ title, close, children }: { title: string; close: () => void; children: ReactNode }) {
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const trigger = document.activeElement;
    const node = dialog.current;
    node?.showModal();
    return () => { node?.close(); if (trigger instanceof HTMLElement && trigger.isConnected) trigger.focus(); };
  }, []);
  return <dialog className="modal" ref={dialog} onCancel={event => { event.preventDefault(); close(); }} aria-label={title}>
    <div className="panel-heading"><h2>{title}</h2><button type="button" className="icon-button" onClick={close} aria-label="Close dialog"><X size={18} /></button></div>
    <div className="modal-body">{children}</div>
  </dialog>;
}

export function Properties({ data, filter }: { data: Record<string, unknown>; filter?: string[] }) {
  const keys = filter ?? Object.keys(data);
  return <dl className="properties">{keys.filter(key => data[key] !== undefined).map(key => <div key={key}>
    <dt>{label(key.replace(/(?!^)([A-Z])/g, ' $1').trim())}</dt>
    <dd>{typeof data[key] === 'object' && data[key] !== null
      ? <details><summary>Expand</summary><pre>{JSON.stringify(data[key], null, 2)}</pre></details>
      : text(data[key])}</dd>
  </div>)}</dl>;
}
