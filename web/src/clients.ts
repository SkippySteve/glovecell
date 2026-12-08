// Display rules for the agent client a new sandbox runs, kept free of React so they are testable.
import type {OrchestratorClasses} from './api';

export interface ClientOption { value: string; label: string; description: string }

const KNOWN: Record<string, [string, string]> = {
  orca: ['Orca', 'Orca on your desktop and phone connects to this sandbox; agents and terminals run inside it.'],
  t3: ['T3 Code', 'T3 Code connects to this sandbox through T3 Connect.'],
  ao: ['Agent Orchestrator', 'The Agent Orchestrator apps pair with this sandbox.'],
  herdr: ['Herdr', 'Herdr reaches this sandbox through the glove hub.'],
};

// The options the form offers: every class the controller accepted, then the
// empty choice, labelled with what it really means on this installation.
export function clientOptions(list: OrchestratorClasses): ClientOption[] {
  const named = list.classes.map(c => {
    const [label, description] = KNOWN[c.name] || [c.name, 'Agent client ' + c.controllerName + '.'];
    return {value: c.name, label, description};
  });
  const empty = list.empty === 't3'
    ? {value: '', label: 'Default (T3 Code)', description: 'No client named; T3 Connect is this installation\'s default.'}
    : {value: '', label: 'No client', description: 'A shell only: no agent app can connect to it.'};
  return [...named, empty];
}

// The option to preselect: the installation's default (Orca when offered),
// otherwise the first named client, otherwise none.
export function initialClient(list: OrchestratorClasses): string {
  if (list.default && list.classes.some(c => c.name === list.default)) return list.default;
  return list.classes[0]?.name || '';
}
