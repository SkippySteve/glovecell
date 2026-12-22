import {useEffect, useState} from 'react';
import {failure, type OrcaPairingOffer, type Project} from './api';
import {useData} from './data';
import {projectHref} from './router';
import {projectState} from './state';
import {Button, Callout, Card, CardHeader, Input} from './ui';

// The controller's pairing handler refuses any other OrchestratorClass.
const orcaClass = 'orca';

// Turns the controller's refusal into a sentence an operator can act on.
async function mintError(response: Response): Promise<string> {
  if (response.status === 404) return 'Desktop pairing is not configured on this controller.';
  if (response.status === 403) return 'Desktop pairing needs a signed-in operator session.';
  if (response.status === 409) {
    try {
      const body = await response.clone().json();
      if (body && typeof body.reason === 'string') return body.reason;
    } catch { /* plain-text refusal */ }
    const text = (await response.text()).trim();
    if (/not an orca/.test(text)) return 'This sandbox is not an Orca sandbox, so there is nothing to pair.';
    return 'This sandbox is not Ready yet. Resume it and wait for Ready, then try again.';
  }
  return (await failure(response)).message;
}

// Mints a one-time desktop pairing offer. The link lives only in component state:
// never stored, never put in the URL, and dropped when the sandbox changes or this page unmounts.
export function DesktopOrcaPairing({p}: {p: Project}) {
  const {session, toast} = useData();
  const name = p.metadata.name;
  const [offer, setOffer] = useState<OrcaPairingOffer | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState(false);
  useEffect(() => { setOffer(null); setError(''); setCopied(false); }, [name]);
  if (!session.orcaSpokePairing || p.spec.orchestratorClassName !== orcaClass || p.spec.desiredState === 'Removed') return null;
  const ready = p.status?.phase === 'Ready';

  const mint = async () => {
    setBusy(true); setError(''); setOffer(null); setCopied(false);
    try {
      const response = await fetch('/api/v1/workspaces/' + encodeURIComponent(name) + '/orca-pairing', {method: 'POST', credentials: 'same-origin', headers: {'Content-Type': 'application/json'}, cache: 'no-store'});
      if (!response.ok) { setError(await mintError(response)); return; }
      const result = await response.json() as OrcaPairingOffer;
      if (!result.available || !result.pairingUrl) { setError(result.reason || 'No pairing offer is available yet.'); return; }
      setOffer(result);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Pairing is unavailable.');
    } finally { setBusy(false); }
  };
  const expires = offer?.expiresAt ? new Date(offer.expiresAt).toLocaleString() : '';
  const host = offer ? offer.endpoint.replace(/^wss?:\/\//, '') : '';

  return <Card variant="sunk" width="full">
    <CardHeader title="Pair desktop Orca" subtitle="Add this sandbox's Orca environment to Orca on your computer with a one-time link." />
    {!ready ? <p className="muted">Available once the sandbox is Ready.</p> : null}
    <div className="row"><Button variant="secondary" disabled={busy || !ready} onClick={mint}>Pair desktop Orca</Button></div>
    {error ? <Callout variant="danger" description={error} /> : null}
    {offer?.pairingUrl ? <div className="stack" data-testid="orca-pairing-offer">
      <p className="muted">Destination <strong>{host}</strong>{expires ? <>. Expires {expires}</> : null}.</p>
      <div className="copy-field">
        <Input readOnly aria-label="Pairing link" value={offer.pairingUrl} onFocus={event => event.currentTarget.select()} />
        <Button size="small" variant="secondary" onClick={async () => { try { await navigator.clipboard.writeText(offer.pairingUrl || ''); setCopied(true); } catch { toast('Copy failed; select the link instead.', true); } }}>{copied ? 'Copied' : 'Copy'}</Button>
      </div>
      <p className="muted">In Orca on your computer: Add server, paste this link. It works once{expires ? ' and expires at ' + expires : ' and expires when used or when the sandbox restarts'}.</p>
    </div> : null}
  </Card>;
}

// Lists the Orca sandboxes that can pair a desktop, each linking to its own page,
// where the pairing card above mints the offer. Holds no offer itself.
export function DesktopPairingCells() {
  const {session, projects} = useData();
  if (!session.orcaSpokePairing) return null;
  const cells = projects.filter(p => p.spec.orchestratorClassName === orcaClass && p.spec.desiredState !== 'Removed');
  return (
    <Card>
      <CardHeader title="Pair a desktop" subtitle="Desktop Orca pairs with one Orca sandbox at a time. Open a sandbox and use Pair desktop Orca below Connect." />
      {!cells.length ? <p className="subtle">No Orca sandboxes. Create one with the Orca orchestrator to pair a desktop.</p> : (
        <ul className="stack" data-testid="desktop-pairing-cells">
          {cells.map(p => (
            <li key={p.metadata.name} className="row">
              <a href={projectHref(p.metadata.name)}>{p.metadata.name}</a>
              <span className="subtle">{p.status?.phase === 'Ready' ? 'Ready to pair' : projectState(p).label + ', pairing opens once Ready'}</span>
            </li>
          ))}
        </ul>
      )}
    </Card>
  );
}
