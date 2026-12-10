import {useEffect, useState} from 'react';
import {api, type Project} from './api';
import {useData} from './data';
import {Button, Card, CardHeader, Tag} from './ui';
import {type APIProvider, grantName, idOfGrant, isAPIGrant} from './apiproviders';
import {providersHref} from './router';

const LABELS: Record<string, string> = {grok: 'Grok', cursor: 'Cursor', codex: 'Codex', claude: 'Claude'};
const COMMANDS: Record<string, string> = {grok: 'grok', cursor: 'cursor-agent', codex: 'codex', claude: 'claude'};
const label = (name: string, endpoints: APIProvider[]) => {
  const id = idOfGrant(name), ep = endpoints.find(e => e.id === id);
  return id ? (ep?.displayName || id) : LABELS[name] || name;
};
const when = (iso?: string) => iso ? new Date(iso).toLocaleString([], {dateStyle: 'medium', timeStyle: 'short'}) : '';

// Brokered subscription providers for one project sandbox. Each switch is a
// per-project opt-in: the sandbox gets a short-lived access lease for that
// provider only, and Revoke withdraws it while the sandbox keeps running.
export function Providers({p}: {p: Project}) {
  const {session, reload, toast} = useData();
  const name = p.metadata.name, removed = p.spec.desiredState === 'Removed';
  const enabled = new Map((p.spec.providers || []).map(item => [item.name, item]));
  const offered = session.providers || [];
  const [working, setWorking] = useState('');
  const [leases, setLeases] = useState<Record<string, boolean> | null>(null);
  const [endpoints, setEndpoints] = useState<APIProvider[]>([]);
  useEffect(() => {
    let live = true;
    api<{providers?: APIProvider[]}>('api-providers').then(r => { if (live) setEndpoints(r.providers || []); }, () => undefined);
    return () => { live = false; };
  }, []);
  useEffect(() => {
    if (!offered.length) return;
    let live = true;
    const load = () => api<{leases?: Record<string, boolean>}>('provider-leases').then(r => { if (live) setLeases(r.leases || {}); }, () => { if (live) setLeases({}); });
    void load();
    const timer = setInterval(load, 30000);
    return () => { live = false; clearInterval(timer); };
  }, [offered.length]);
  const names = Array.from(new Set([...offered, ...endpoints.filter(e => e.hasKey).map(e => grantName(e.id)), ...enabled.keys()]));
  if (!names.length) return <p className="subtle">No model providers are set up yet. Sign in to a subscription or add an API endpoint on the <a href={providersHref()}>Providers</a> page, then enable it here.</p>;
  const change = async (provider: string, on: boolean) => {
    const title = label(provider, endpoints), command = isAPIGrant(provider) ? 'opencode' : COMMANDS[provider];
    if (!on && !confirm('Revoke ' + title + ' for ' + name + '? Running ' + command + ' sessions in this sandbox stop.')) return;
    setWorking(provider);
    try {
      if (on) await api('workspaces/' + encodeURIComponent(name) + '/providers', 'POST', {resourceVersion: p.metadata.resourceVersion, name: provider});
      else await api('workspaces/' + encodeURIComponent(name) + '/providers/' + encodeURIComponent(provider), 'DELETE', {resourceVersion: p.metadata.resourceVersion});
      toast(name + ': ' + title + (on ? ' enabled. It is usable within about a minute.' : ' revoked.'));
      await reload();
    } catch (error) { toast((error as Error).message, true); }
    finally { setWorking(''); }
  };
  return (
    <Card variant="sunk" width="full">
      <CardHeader title="Model providers" subtitle="Lets this sandbox use your subscriptions and API endpoints. The sandbox gets only a short-lived pass or a stand-in token; your logins and keys stay outside every sandbox. Off by default, per sandbox, and changes apply while it runs." />
      <ul className="items" aria-label="Model providers">
        {names.map(provider => {
          const grant = enabled.get(provider);
          const lease = leases?.[provider];
          const isApi = isAPIGrant(provider), title = label(provider, endpoints);
          return <li key={provider}>
            <div className="item-main">
              <strong>{title}</strong>
              <span>Run <code>{isApi ? 'opencode' : COMMANDS[provider] || provider}</code> in the sandbox terminal.</span>
              {grant?.addedBy ? <small className="subtle">Enabled by {grant.addedBy}{grant.addedAt ? ' · ' + when(grant.addedAt) : ''}</small> : null}
              {grant && !isApi && leases && !lease ? <small className="subtle">No current pass from the provider broker: its login may need renewing. The sandbox gets access as soon as one is issued.</small> : null}
            </div>
            {grant ? <Tag size="sm" variant="info" text="On" /> : <Tag size="sm" text="Off" />}
            {removed ? null : grant
              ? <Button type="button" size="small" variant="tertiary" buttonType="destructive" disabled={working === provider} aria-label={'Revoke ' + title} onClick={() => change(provider, false)}>Revoke</Button>
              : offered.includes(provider) || isApi ? <Button type="button" size="small" variant="secondary" disabled={working === provider} aria-label={'Enable ' + title} onClick={() => change(provider, true)}>Enable</Button> : null}
          </li>;
        })}
      </ul>
      <p className="subtle">Sign in to subscriptions and add API endpoints on the <a href={providersHref()}>Providers</a> page.</p>
    </Card>
  );
}
