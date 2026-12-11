import { useQuery } from '@tanstack/react-query';

export type Row = Record<string, unknown> & { id: number };
export type Role = 'administrator' | 'operator' | 'approver' | 'viewer';
export type User = { ID: number; Username: string; Role: Role; CSRF: string };
export type Session = { Name: string; NeedsSetup: boolean; RequiresSetupToken: boolean; User: User | null };
export type Listing = { Items: Row[]; More: boolean };
export type Diagnostic = { Row: number; Code: string; Message: string };
type StatementBalance = { Statement: number; Status: string; Reason?: string; Currency?: string; Opening?: string; Movement?: string; Closing?: string; Difference?: string };
type ControlTotals = { Count: number; Gross: string; Fee: string; Net: string };
export type StripeControl = {
  Status: 'verified' | 'mismatch' | 'unverified'; Reason: string; AccountID: number; From: string; To: string;
  ItemizedSHA256: string; SummarySHA256: string;
  Groups: { Currency: string; Category: string; Expected: ControlTotals | null; Actual: ControlTotals | null; Match: boolean }[] | null;
};
export type ImportReport = { Digest: string; Rows: number; Accepted: number; Quarantined: number; Errors: number; Diagnostics: Diagnostic[]; Sample: Record<string, unknown>[]; BalanceChecks?: StatementBalance[]; StripeControl?: StripeControl | null };
export type Preview = { Token: string; DuplicateID: number; Report: ImportReport };
export type ConfirmedImport = { ID: number; Duplicate: boolean; Accepted: number; Quarantined: number; ExactDuplicates: number; Conflicts: number; Report: ImportReport };
export type OverviewData = {
  Totals: Record<string, number>;
  Partitions: Row[];
};
export type ReplayComparison = { Total: number; Items: { EvidenceID: number; Baseline: EvidenceOutcome; Alternative: EvidenceOutcome; Reasons: string[] }[] };
export type EvidenceOutcome = { Pass?: string; Units?: string; Findings?: string[] };
export type ReplayResult = { Cutoff: number; Baseline: Outcomes; Alternative?: Outcomes; Comparison?: ReplayComparison };
export type Outcomes = { Matches: { Legs: object[]; Trace: Record<string, unknown> }[]; Findings: { Kind: string; EvidenceID: number }[]; Currency: string; Balances: object[] };

export class ApiError extends Error {
  constructor(public readonly status: number, message: string) { super(message); }
}

export async function api<T>(path: string, options: RequestInit = {}): Promise<T> {
  const response = await fetch('/api/v1/' + path, options);
  const result = await response.json().catch(() => null);
  if (!response.ok) throw new ApiError(response.status, result?.error?.message ?? 'The service could not complete this request.');
  return result as T;
}

export function post<T>(path: string, body: object, user?: User, headers?: Record<string, string>): Promise<T> {
  return api<T>(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', ...(user ? { 'X-CSRF-Token': user.CSRF, 'Idempotency-Key': crypto.randomUUID() } : {}), ...headers },
    body: JSON.stringify(body),
  });
}

export function useList(resource: string, options: Record<string, string> = {}) {
  const query = new URLSearchParams(options).toString();
  return useQuery({ queryKey: ['list', resource, query], queryFn: () => api<Listing>(resource + '?' + query), refetchInterval: resource === 'runs' ? 2000 : false });
}

export function useDetail(resource: string, id: number | null) {
  return useQuery({ queryKey: ['detail', resource, id], queryFn: () => api<Row>(resource + '/' + id), enabled: id !== null, refetchInterval: resource === 'runs' && id !== null ? 2000 : false });
}

export function text(value: unknown): string {
  if (value === undefined || value === null || value === '') return '—';
  if (typeof value === 'boolean') return value ? 'Yes' : 'No';
  if (Array.isArray(value)) return value.map(text).join(', ');
  if (typeof value === 'object') return JSON.stringify(value);
  return String(value);
}

export const label = (value: unknown) => {
  const string = text(value);
  return string.replaceAll('_', ' ').replaceAll('.', ' · ').replace(/^[a-z]/, letter => letter.toUpperCase());
};

export function date(value: unknown, clock = false) {
  if (typeof value !== 'string' || !value) return '—';
  const parsed = new Date(value);
  if (Number.isNaN(parsed.getTime())) return value;
  return new Intl.DateTimeFormat('en-US', {
    month: 'short', day: 'numeric', year: 'numeric', timeZone: 'UTC',
    ...(clock ? { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' } : {}),
  }).format(parsed);
}

const exponent: Record<string, number> = { JPY: 0, KRW: 0, CLP: 0, ISK: 0, KWD: 3, BHD: 3 };
export function amount(value: unknown, currency: unknown): string {
  if (typeof value !== 'string' || !/^-?\d+$/.test(value)) return '—';
  const code = typeof currency === 'string' ? currency : '';
  const decimal = exponent[code] ?? 2;
  const signed = value.startsWith('-') ? '−' : '';
  const digits = value.replace(/^-/, '').padStart(decimal + 1, '0');
  const major = decimal ? digits.slice(0, -decimal) : digits;
  const fraction = decimal ? '.' + digits.slice(-decimal) : '';
  return signed + major.replace(/\B(?=(\d{3})+(?!\d))/g, ',') + fraction + (code ? ' ' + code : '');
}

export function options(rows?: Row[], title = 'label') {
  return (rows ?? []).map(row => ({ value: String(row.id), label: text(row[title]) }));
}

export const get = (data: FormData, key: string) => String(data.get(key) ?? '').trim();
export const number = (data: FormData, key: string) => Number(get(data, key));
export const utc = (data: FormData, key: string) => get(data, key) + 'T00:00:00Z';
export const nested = (value: unknown): Record<string, unknown> => typeof value === 'object' && value !== null ? value as Record<string, unknown> : {};
export const rows = (value: unknown): Row[] => Array.isArray(value) ? value as Row[] : [];
