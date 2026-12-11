import { useEffect, useState, type FormEvent } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider, useQuery, useQueryClient } from '@tanstack/react-query';
import { Activity, ArrowDownUp, ArrowRight, ArrowUpRight, BookOpen, CheckCheck, ChevronDown, CircleHelp, FileCheck2, Fingerprint, GitCompareArrows, History, Landmark, ListFilter, LogOut, Menu, PanelTop, Radio, Scale, Settings2, ShieldCheck, Upload, Workflow, X } from 'lucide-react';
import { api, type Session, type User, post, get } from './api';
import { Busy, ErrorLine, Field, isOperator } from './ui';
import { ImportView } from './import-view';
import { ConfigView, DataView, Operations, Overview, ReplayView } from './views';
import { version } from '../package.json';
import './style.css';

const navigation = [
  { label: 'Workbench', items: [
    { page: 'overview', title: 'Close overview', icon: PanelTop },
    { page: 'imports', title: 'Import workbench', icon: Upload },
    { page: 'events', title: 'Transactions', icon: ArrowDownUp },
    { page: 'settlements', title: 'Settlements', icon: Landmark },
  ] },
  { label: 'Reconciliation', items: [
    { page: 'runs', title: 'Reconciliation runs', icon: Workflow },
    { page: 'matches', title: 'Matches', icon: GitCompareArrows },
    { page: 'exceptions', title: 'Exception queue', icon: ListFilter },
    { page: 'approvals', title: 'Approvals', icon: CheckCheck },
    { page: 'journal', title: 'Adjustment journal', icon: BookOpen },
  ] },
  { label: 'Controls', items: [
    { page: 'periods', title: 'Close management', icon: FileCheck2 },
    { page: 'replay', title: 'Historical replay', icon: History },
    { page: 'audit', title: 'Audit explorer', icon: Fingerprint },
    { page: 'operations', title: 'Operations', icon: Activity },
    { page: 'accounts', title: 'Accounts & rules', icon: Settings2 },
    { page: 'users', title: 'Access management', icon: ShieldCheck },
  ] },
];
const titles = Object.fromEntries(navigation.flatMap(group => group.items.map(item => [item.page, item.title])));
const summaries: Record<string, string> = {
  overview: 'Trace processor activity to ledger postings and settled bank cash.',
  imports: 'Validate source reports before adding them to the evidence store.',
  events: 'Inspect immutable processor, bank and accounting evidence.',
  settlements: 'Trace payout composition and its allocated bank movements.',
  runs: 'Run versioned rules against a fixed evidence cutoff.',
  matches: 'Review amounts, account relationships, and matching predicates.',
  exceptions: 'Investigate discrepancies and review the evidence behind each finding.',
  approvals: 'Review financial decisions that require an independent checker.',
  journal: 'Review internal debit and credit entries and their compensating reversals.',
  periods: 'Prepare close periods, review blockers, and retain verifiable snapshots.',
  replay: 'Compare rule configurations against an isolated historical evidence cutoff.',
  audit: 'Inspect sequenced decisions and verify the audit chain.',
  operations: 'Monitor job leases, retries, and source processing.',
  accounts: 'Configure legal entities, accounts, rules, and fee contracts.',
  users: 'Manage local roles and invalidate access when responsibilities change.',
};

function Brand() {
  return <div className="brand"><img src="/favicon.svg" alt="" width="33" height="33" /><span>Recon Workbench<small>PAYMENT OPERATIONS</small></span></div>;
}

function AuthView({ session }: { session: Session }) {
  const client = useQueryClient();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>();
  const setup = session.NeedsSetup;
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const data = new FormData(event.currentTarget);
    setPending(true); setError(null);
    try {
      const credentials = { Username: get(data, 'Username'), Password: String(data.get('Password') ?? '') };
      if (setup) await post('bootstrap', { ...credentials, Name: get(data, 'Name') }, undefined,
        session.RequiresSetupToken ? { 'X-Bootstrap-Token': get(data, 'Token') } : undefined);
      await post('login', credentials);
      await client.invalidateQueries({ queryKey: ['session'] });
    } catch (problem) { setError(problem); }
    finally { setPending(false); }
  }
  return <main className="auth-shell">
    <aside className="auth-rail">
      <Brand />
      <div>
        <p className="auth-eyebrow"><span /> LOCAL FINANCIAL OPERATIONS</p>
        <h1>Payment<br />reconciliation<br />workbench<span>.</span></h1>
        <p>Review the evidence behind ledger activity, processor payouts, and cash movements.</p>
      </div>
      <div className="auth-sources"><Scale size={18} /><span>Ledger</span><ArrowRight size={14} /><span>Processor</span><ArrowRight size={14} /><span>Bank</span></div>
    </aside>
    <section className="auth-content">
      <div className="auth-card">
        <span className="tag"><Radio size={13} /> Self-hosted workspace</span>
        <h2>{setup ? 'Set up your workspace' : 'Sign in'}</h2>
        <p>{setup ? 'Create the first administrator account.' : session.Name}</p>
        <form className="form" onSubmit={submit}>
          {setup && <Field title="Workspace name" name="Name" placeholder="e.g. Acme Finance" />}
          <Field title="Username" name="Username" placeholder="e.g. finance.admin" />
          <Field title="Password" name="Password" type="password" note={setup ? 'Use at least 14 characters.' : undefined} />
          {setup && session.RequiresSetupToken && <Field title="Workspace setup token" name="Token" type="password" />}
          <ErrorLine error={error} />
          <button type="submit" className="button primary auth-submit" disabled={pending}>{pending ? 'Working…' : setup ? 'Create workspace' : 'Sign in'}<ArrowRight size={17} /></button>
        </form>
      </div>
      <div className="auth-footer"><ShieldCheck size={14} /> Local access control <span>•</span> Audit history</div>
    </section>
  </main>;
}

function currentPage() {
  const page = window.location.hash.replace(/^#\/?/, '').split('/')[0];
  return Object.hasOwn(titles, page) ? page : 'overview';
}

function App() {
  const [page, setPage] = useState(currentPage);
  const [menu, setMenu] = useState(false);
  const [accountMenu, setAccountMenu] = useState(false);
  const [logoutError, setLogoutError] = useState<unknown>();
  const client = useQueryClient();
  const session = useQuery({ queryKey: ['session'], queryFn: () => api<Session>('session'), retry: false });
  useEffect(() => {
    function update() { setPage(currentPage()); setMenu(false); window.scrollTo(0, 0); }
    window.addEventListener('hashchange', update);
    return () => window.removeEventListener('hashchange', update);
  }, []);
  if (session.isPending) return <main className="app-loading"><Busy /></main>;
  if (session.error || !session.data) return <main className="app-loading"><ErrorLine error={session.error} /><button className="button" onClick={() => session.refetch()}>Retry connection</button></main>;
  const user = session.data.User;
  if (!user) return <AuthView session={session.data} />;
  const shownPage = page === 'users' && user.Role !== 'administrator' ? 'overview' : page;
  async function signOut(user: User) {
    try { await post('logout', {}, user); setAccountMenu(false); client.clear(); }
    catch (error) { setLogoutError(error); }
  }
  const content = (key: string) => {
    switch (key) {
      case 'overview': return <Overview user={user} />;
      case 'imports': return <ImportView user={user} />;
      case 'accounts': return <ConfigView user={user} />;
      case 'replay': return <ReplayView user={user} />;
      case 'operations': return <Operations />;
      default: return <DataView resource={key} user={user} />;
    }
  };
  return <div className="workspace">
    <a href="#main" className="skip" onClick={event => { event.preventDefault(); document.getElementById('main')?.focus(); }}>Skip to content</a>
    {menu && <button className="nav-shade" onClick={() => setMenu(false)} aria-label="Close navigation" />}
    <aside className={'sidebar ' + (menu ? 'visible' : '')}>
      <a href="#/overview" className="brand-link"><Brand /></a>
      <div className="workspace-switch"><div className="workspace-icon"><Landmark size={17} /></div><div><strong>{session.data.Name}</strong><small>Workspace</small></div></div>
      <nav aria-label="Workspace navigation">{navigation.map(group => <div className="nav-group" key={group.label}>
        <p>{group.label}</p>{group.items.filter(item => item.page !== 'users' || user.Role === 'administrator').map(item =>
          <a key={item.page} href={'#/' + item.page} aria-current={shownPage === item.page ? 'page' : undefined}>
            <item.icon size={16} strokeWidth={1.65} /><span>{item.title}</span>
          </a>)}
      </div>)}</nav>
      <div className="sidebar-foot"><span className="online" /> Local workspace <span className="version">v{version}</span></div>
    </aside>
    <div className="app-body">
      <header className="topbar">
        <button className="icon-button menu-toggle" type="button" onClick={() => setMenu(!menu)} aria-label="Toggle navigation" aria-expanded={menu}>{menu ? <X size={20} /> : <Menu size={20} />}</button>
        <div className="breadcrumbs"><span>Workbench</span><span className="slash">/</span><strong>{titles[shownPage]}</strong></div>
        <div className="topbar-right">
          <a className="icon-button help" href="#/operations" aria-label="Operational status"><CircleHelp size={18} /></a>
          <button className="user-menu" type="button" onClick={() => setAccountMenu(!accountMenu)} aria-expanded={accountMenu}>
            <span className="avatar">{user.Username.slice(0, 2).toUpperCase()}</span><span className="username">{user.Username}</span><ChevronDown size={14} />
          </button>
          {accountMenu && <div className="account-popover"><span className="role">{user.Role}</span><ErrorLine error={logoutError} /><button className="button" onClick={() => signOut(user)}><LogOut size={15} /> Sign out</button></div>}
        </div>
      </header>
      <main className="content" id="main" tabIndex={-1}>
        <div className="page-heading">
          <div><p className="eyebrow">{shownPage === 'overview' ? 'FINANCIAL OPERATIONS' : navigation.find(group => group.items.some(item => item.page === shownPage))?.label.toUpperCase()}</p>
            <h1>{titles[shownPage]}</h1><p>{summaries[shownPage]}</p></div>
          {shownPage === 'overview' && isOperator(user) && <a className="button primary" href="#/imports"><Upload size={15} /> Import evidence <ArrowUpRight size={14} /></a>}
        </div>
        <div className="page-content" key={shownPage}>{content(shownPage)}</div>
      </main>
    </div>
  </div>;
}

const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 400, refetchOnWindowFocus: false } } });
createRoot(document.getElementById('root')!).render(<QueryClientProvider client={client}><App /></QueryClientProvider>);
