import {useEffect, useState, type FormEvent} from 'react';
import {api, orchestratorClasses, type OrchestratorClasses} from './api';
import {useProfiles} from './access/AccessLevels';
import {LEVEL_NAMES, levelText} from './access/levels';
import {clientOptions, initialClient} from './clients';
import {useData} from './data';
import {navigate, projectHref} from './router';
import {newRule, RuleList, rulesError, toRule, type RuleDraft} from './Rules';
import {slugFromRepository} from './state';
import {Button, Callout, Card, CardHeader, CheckBoxItem, Input} from './ui';

const REGISTRIES: [string, string, string][] = [['go', 'Go', 'Modules'], ['python', 'Python', 'PyPI'], ['rust', 'Rust', 'crates.io'], ['npm', 'npm', 'Packages']];
const NAME = /^[a-z][a-z0-9-]{0,39}$/;

export function NewSandbox() {
  const {repositories, reload, toast} = useData();
  const [repository, setRepository] = useState('');
  const [name, setName] = useState('');
  const [automatic, setAutomatic] = useState(true);
  const [registries, setRegistries] = useState<string[]>([]);
  const [rules, setRules] = useState<RuleDraft[]>([]);
  const [saving, setSaving] = useState(false);
  // undefined while loading; null when this controller predates the choice.
  // A failed lookup blocks creation: the client is fixed at creation, so
  // silently sending none could strand the sandbox without one.
  const [clients, setClients] = useState<OrchestratorClasses | null | undefined>(undefined);
  const [client, setClient] = useState<string | null>(null);
  const [clientsError, setClientsError] = useState('');
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    let live = true;
    setClientsError('');
    orchestratorClasses().then(list => { if (!live) return; setClients(list); if (list) setClient(initialClient(list)); },
      error => { if (live) { setClients(undefined); setClientsError((error as Error).message || 'agent clients unavailable'); } });
    return () => { live = false; };
  }, [attempt]);
  const profiles = useProfiles();
  const choices = (profiles || []).filter(x => x.projectSupported);
  const [profile, setProfile] = useState('');
  useEffect(() => { if (!profile && profiles) setProfile(profiles.find(x => x.default)?.name || choices[0]?.name || ''); }, [profiles, profile, choices]);
  const chosen = choices.find(x => x.name === profile);
  const custom = !profiles || !chosen || chosen.level === 'custom';
  useEffect(() => { document.title = 'New sandbox · Sandboxes'; }, []);
  useEffect(() => { if (!repository && repositories?.length) setRepository(repositories[0].full_name); }, [repositories, repository]);
  useEffect(() => { if (automatic && NAME.test(slugFromRepository(repository))) setName(slugFromRepository(repository)); }, [automatic, repository]);
  const submit = async (event: FormEvent) => {
    event.preventDefault();
    const problem = rulesError(rules);
    if (problem) { toast(problem, true); return; }
    setSaving(true);
    try {
      await api('workspaces', 'POST', {name, repository, ...(client ? {orchestratorClassName: client} : {}), ...(profile ? {accessProfile: profile} : {}), ...(custom ? {registries, https: rules.map(toRule)} : {})});
      toast(name + ': sandbox requested. Preparation status appears here.');
      await reload(); navigate(projectHref(name));
    } catch (error) { toast((error as Error).message, true); setSaving(false); }
  };
  const available = Boolean(repositories?.length);
  return (
    <>
      <div className="page-head"><div><h1>New sandbox</h1><p className="muted">Pick a repository and decide what the sandbox can reach.</p></div></div>
      <form id="create" onSubmit={submit}>
        <Card variant="sunk" width="full">
          <section className="form-section">
            <CardHeader title="Repository" subtitle="The sandbox checks this repository out and gets project-scoped Git and pull request access." />
            <div className="grid-2">
              <div className="field"><label className="field-label" htmlFor="repositories">Repository</label>
                <select id="repositories" className="select" required disabled={!available} value={repository} onChange={event => setRepository(event.target.value)}>
                  {repositories === null ? <option value="">Loading repositories…</option> : available ? repositories.map(r => <option key={r.full_name} value={r.full_name}>{r.full_name}</option>) : <option value="">No repositories available</option>}
                </select></div>
              <div className="field"><label className="field-label" htmlFor="name">Sandbox name</label>
                <Input id="name" required pattern="[a-z][a-z0-9-]{0,39}" maxLength={40} placeholder="my-project" autoCapitalize="off" spellCheck={false} aria-describedby="name-help" value={name} onChange={event => { setAutomatic(false); setName(event.target.value); }} />
                <small id="name-help" className="inline-hint"><span className="subtle">Lowercase letters, numbers and dashes.</span>{automatic ? null : <Button type="button" variant="tertiary" size="extra-small" onClick={() => setAutomatic(true)}>Use repository name</Button>}</small></div>
            </div>
          </section>
          {clientsError ? <section className="form-section">
            <Callout variant="warning" description={'The agent clients could not be loaded (' + clientsError + '). A sandbox cannot get a client later, so creating is held until they load.'} />
            <div><Button type="button" variant="secondary" size="small" onClick={() => setAttempt(attempt + 1)}>Try again</Button></div>
          </section> : null}
          {clients ? <section className="form-section">
            <CardHeader title="Agent client" subtitle="The app you use to run agents in this sandbox. It is fixed when the sandbox is created; another client needs a new sandbox." />
            <div className="stack" role="radiogroup" aria-label="Agent client">
              {clientOptions(clients).map(o => (
                <label key={o.value || 'none'} className="check"><input type="radio" name="new-client" value={o.value} checked={client === o.value} onChange={() => setClient(o.value)} /> <strong>{o.label}</strong> <span className="subtle">{o.description}</span></label>
              ))}
            </div>
          </section> : null}
          {choices.length ? <section className="form-section">
            <CardHeader title="Access level" subtitle="What the sandbox can reach on the internet. You can change it later from its Internet page." />
            <div className="level-scale is-compact" role="radiogroup" aria-label="Access level">
              {choices.map(x => (
                <label key={x.name} className={'level-tile is-' + x.level + (profile === x.name ? ' is-picked' : '')}>
                  <input type="radio" name="new-level" value={x.name} checked={profile === x.name} onChange={() => setProfile(x.name)} />
                  <span className="level-name">{LEVEL_NAMES[x.level]}{x.default ? <span className="level-now">default</span> : null}</span>
                  <span className="level-sum">{x.description || levelText(x.level, 'project').summary}</span>
                </label>
              ))}
            </div>
            {profiles?.some(x => !x.projectSupported) ? <p className="subtle">Ask and Open need a request log and time-limited windows that project sandboxes do not have yet.</p> : null}
          </section> : null}
          {custom ? <>
          <section className="form-section">
            <CardHeader title="Package registries" subtitle="Allow package downloads (GET and HEAD) from reviewed registry hosts." />
            <div className="chips" role="group" aria-label="Package registries">
              {REGISTRIES.map(([value, label, detail]) => <CheckBoxItem key={value} label={label} description={detail} checked={registries.includes(value)} onChange={checked => setRegistries(checked ? [...registries, value] : registries.filter(r => r !== value))} />)}
            </div>
          </section>
          <section className="form-section">
            <CardHeader title="Outbound access" subtitle="Add HTTPS destinations your tools need. A path of / or /* allows the whole host; *.example.com matches one label below example.com, and * in a path matches within one segment." />
            <Callout variant="neutral" description="Private networks, localhost and cloud metadata are always blocked. Approved gateways provide scoped access to private services." />
            <RuleList rules={rules} onChange={setRules} empty="No additional destinations. Requests beyond repository and registry access are denied." />
            <div><Button type="button" variant="secondary" size="small" onClick={() => setRules([...rules, newRule()])}>+ Add destination</Button></div>
          </section>
          </> : null}
          <div className="card-foot">
            <span className="subtle">Access can be changed later while the sandbox is paused.</span>
            <div className="actions"><Button type="button" variant="tertiary" onClick={() => navigate('#/')}>Cancel</Button><Button type="submit" variant="primary" disabled={!available || saving || clients === undefined || (clients !== null && client === null)}>Create sandbox</Button></div>
          </div>
        </Card>
      </form>
    </>
  );
}
