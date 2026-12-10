import {useCallback, useEffect, useState, type FormEvent} from 'react';
import {api} from './api';
import {type APIProvider, type APIProviderDraft, draftBody, draftOf, draftProblem, emptyDraft, grantName, parseModels, usersOf} from './apiproviders';
import {useData} from './data';
import {ProviderLogins} from './ProviderLogins';
import {projectHref} from './router';
import {Button, Callout, Card, CardHeader, Input, Tag, TextArea} from './ui';
import {useConfirm} from './workspace/Confirm';

const LABELS: Record<string, string> = {grok: 'Grok', cursor: 'Cursor', codex: 'Codex', claude: 'Claude'};
// Subscriptions the console can sign in itself today. The others still use the
// documented import or setup steps until their console path lands.
const CONNECT = ['grok', 'cursor'];
const SETUP: Record<string, string> = {
  codex: 'Copy a signed-in Codex login from your machine with agent-project-controller provider import codex. Console sign-in comes next.',
  claude: 'Run claude setup-token on your machine and install it as docs/brokered-providers.md describes. Pasting it here comes next.',
};
const when = (iso?: string) => iso ? new Date(iso).toLocaleString([], {dateStyle: 'medium', timeStyle: 'short'}) : '';

function UsedBy({names}: {names: string[]}) {
  if (!names.length) return <small className="subtle">Not used by any project yet. Enable it in a project's Credentials.</small>;
  return <small className="subtle">Used by {names.map((n, i) => <span key={n}>{i ? ', ' : ''}<a href={projectHref(n, 'credentials')}>{n}</a></span>)}</small>;
}

// Every provider credential in one place (decision PV): subscription sign-ins
// and operator-added API endpoints. Sandboxes keep their own Enable/Revoke.
export function ProvidersPage() {
  const {session, projects} = useData();
  const offered = session.providers || [];
  return (
    <div className="stack">
      <Card>
        <CardHeader title="Providers" subtitle="The model accounts and API keys your sandboxes can use. Credentials stay with Glovecell: a sandbox only ever gets a short-lived pass or a stand-in token, and only after you enable the provider for it." />
        {session.oidc === false ? <Callout variant="neutral" description="Changes here need a signed-in operator (OIDC). This controller has no OIDC sign-in configured, so the page is read-only." /> : null}
      </Card>
      <Subscriptions offered={offered} projects={projects} logins={!!session.providerLogins} />
      <Endpoints projects={projects} />
    </div>
  );
}

function Subscriptions({offered, projects, logins}: {offered: string[]; projects: ReturnType<typeof useData>['projects']; logins: boolean}) {
  const [leases, setLeases] = useState<Record<string, boolean> | null>(null);
  useEffect(() => {
    if (!offered.length) return;
    let live = true;
    const load = () => api<{leases?: Record<string, boolean>}>('provider-leases').then(r => { if (live) setLeases(r.leases || {}); }, () => { if (live) setLeases({}); });
    void load();
    const timer = setInterval(load, 30000);
    return () => { live = false; clearInterval(timer); };
  }, [offered.length]);
  const connectable = offered.filter(p => CONNECT.includes(p));
  return (
    <Card variant="sunk" width="full">
      <CardHeader title="Subscriptions" subtitle="Your own Grok, Cursor, Codex or Claude plan. Sign in once; Glovecell renews the login and hands each enabled sandbox a pass of at most five minutes." />
      {!offered.length ? <Callout variant="neutral" description="Subscription providers are off on this controller. Install the chart with providerBroker.enabled to sign in here." /> : (
        <ul className="items" aria-label="Subscriptions">
          {offered.map(provider => {
            const ready = leases?.[provider];
            return <li key={provider}>
              <div className="item-main">
                <strong>{LABELS[provider] || provider}</strong>
                {leases && !ready ? <span>{CONNECT.includes(provider) && logins ? 'Not signed in, or the login needs renewing: use Connect below.' : SETUP[provider] || 'Not signed in.'}</span> : null}
                <UsedBy names={usersOf(projects, provider)} />
              </div>
              {leases === null ? null : ready ? <Tag size="sm" variant="success" text="Ready" /> : <Tag size="sm" variant="warning" text="Needs sign-in" />}
            </li>;
          })}
        </ul>
      )}
      {logins && connectable.length ? <ProviderLogins providers={connectable} /> : null}
    </Card>
  );
}

function Endpoints({projects}: {projects: ReturnType<typeof useData>['projects']}) {
  const {toast} = useData();
  const ask = useConfirm();
  const [list, setList] = useState<APIProvider[] | null>(null);
  const [error, setError] = useState('');
  const [editing, setEditing] = useState<{draft: APIProviderDraft; isNew: boolean; original?: string} | null>(null);
  const [busy, setBusy] = useState(false);
  const load = useCallback(async () => {
    try { setList((await api<{providers?: APIProvider[]}>('api-providers')).providers || []); setError(''); }
    catch (e) { setError((e as Error).message); setList([]); }
  }, []);
  useEffect(() => { void load(); }, [load]);
  const problem = editing ? draftProblem(editing.draft, editing.isNew, editing.original) : '';
  const save = async (event: FormEvent) => {
    event.preventDefault();
    if (!editing || problem) return;
    setBusy(true);
    try {
      await api('api-providers/' + encodeURIComponent(editing.draft.id), 'PUT', draftBody(editing.draft));
      toast(editing.draft.id + ' saved.' + (editing.draft.apiKey && !editing.isNew ? ' Projects switch to the new key within a minute or two.' : ''));
      setEditing(null);
      await load();
    } catch (e) { toast((e as Error).message, true); }
    finally { setBusy(false); }
  };
  const remove = async (p: APIProvider) => {
    const users = usersOf(projects, grantName(p.id));
    if (!await ask('Delete ' + (p.displayName || p.id) + '?', <p>Glovecell deletes the endpoint and its API key. {users.length ? 'It is revoked from ' + users.join(', ') + ' first; they lose access on their next request.' : 'No project uses it.'}</p>, 'Delete')) return;
    setBusy(true);
    try {
      const out = await api<{revokedFrom?: string[]}>('api-providers/' + encodeURIComponent(p.id), 'DELETE');
      toast(p.id + ' deleted.' + (out.revokedFrom?.length ? ' Revoked from ' + out.revokedFrom.join(', ') + '.' : ''));
      await load();
    }
    catch (e) { toast((e as Error).message, true); }
    finally { setBusy(false); }
  };
  const set = (field: keyof APIProviderDraft) => (event: {target: {value: string}}) => setEditing(e => e && ({...e, draft: {...e.draft, [field]: event.target.value}}));
  return (
    <Card variant="sunk" width="full">
      <CardHeader title="API endpoints" subtitle="Hosted models with an OpenAI-compatible API and an API key. Sandboxes use them through OpenCode (run opencode). The key stays with Glovecell's proxy; the sandbox gets a stand-in that only works through it." />
      {error ? <Callout variant="danger" description={error} /> : null}
      {list === null ? <p className="empty">Loading…</p> : !list.length && !editing ? <p className="empty">No endpoints yet.</p> : (
        <ul className="items" aria-label="API endpoints">
          {list.map(p => <li key={p.id}>
            <div className="item-main">
              <strong>{p.displayName || p.id}</strong>
              <span><code>{p.baseURL}</code> · {p.models.length === 1 ? p.models[0] : p.models.length + ' models'}</span>
              <small className="subtle">Project name <code>{grantName(p.id)}</code>{p.updatedBy ? ' · changed by ' + p.updatedBy + (p.updatedAt ? ' · ' + when(p.updatedAt) : '') : ''}</small>
              <UsedBy names={usersOf(projects, grantName(p.id))} />
            </div>
            {p.hasKey ? <Tag size="sm" variant="success" text="Key stored" /> : <Tag size="sm" variant="warning" text="No key" />}
            <Button type="button" size="small" variant="secondary" disabled={busy} aria-label={'Edit ' + p.id} onClick={() => setEditing({draft: draftOf(p), isNew: false, original: p.baseURL})}>Edit</Button>
            <Button type="button" size="small" variant="tertiary" buttonType="destructive" disabled={busy} aria-label={'Delete ' + p.id} onClick={() => remove(p)}>Delete</Button>
          </li>)}
        </ul>
      )}
      {editing ? (
        <form onSubmit={save} aria-label={editing.isNew ? 'Add API endpoint' : 'Edit ' + editing.draft.id}>
          <section className="form-section">
            <div className="field"><label className="field-label" htmlFor="ep-id">Name</label>
              <Input id="ep-id" required disabled={!editing.isNew} maxLength={30} placeholder="my-models" autoCapitalize="off" spellCheck={false} value={editing.draft.id} onChange={set('id')} aria-describedby="ep-id-help" />
              <small id="ep-id-help" className="subtle">Projects enable it as <code>{grantName(editing.draft.id || 'name')}</code>.</small></div>
            <div className="field"><label className="field-label" htmlFor="ep-display">Display name (optional)</label>
              <Input id="ep-display" maxLength={64} placeholder="My models" value={editing.draft.displayName} onChange={set('displayName')} /></div>
            <div className="field"><label className="field-label" htmlFor="ep-url">Base URL</label>
              <Input id="ep-url" required type="url" placeholder="https://api.example.com/v1" autoCapitalize="off" spellCheck={false} value={editing.draft.baseURL} onChange={set('baseURL')} /></div>
            <div className="field"><label className="field-label" htmlFor="ep-models">Models</label>
              <TextArea id="ep-models" rows={3} required placeholder="model-id, one per line" value={editing.draft.models} onChange={set('models')} aria-describedby="ep-models-help" />
              <small id="ep-models-help" className="subtle">{parseModels(editing.draft.models).length} model ids, as the endpoint names them. The first one is OpenCode's default.</small></div>
            <div className="field"><label className="field-label" htmlFor="ep-key">API key{editing.isNew ? '' : ' (leave empty to keep the stored key)'}</label>
              <Input id="ep-key" type="password" autoComplete="off" required={editing.isNew} spellCheck={false} value={editing.draft.apiKey} onChange={set('apiKey')} aria-describedby="ep-key-help" />
              <small id="ep-key-help" className="subtle">Write-only: Glovecell never shows it again.</small></div>
          </section>
          {problem && (editing.draft.id || editing.draft.baseURL) ? <Callout variant="neutral" description={problem} /> : null}
          <div className="row">
            <Button type="submit" variant="primary" disabled={busy || !!problem}>{editing.isNew ? 'Add endpoint' : 'Save'}</Button>
            <Button type="button" variant="tertiary" disabled={busy} onClick={() => setEditing(null)}>Cancel</Button>
          </div>
        </form>
      ) : <div className="row"><Button type="button" variant="secondary" disabled={busy} onClick={() => setEditing({draft: emptyDraft(), isNew: true})}>Add endpoint</Button></div>}
    </Card>
  );
}
