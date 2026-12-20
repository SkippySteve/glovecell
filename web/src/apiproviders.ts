// Operator-added OpenAI-compatible endpoints (docs/api-providers.md). The
// console never receives a key back: `hasKey` says whether one is stored.
export interface APIProvider { id: string; baseURL: string; models: string[]; displayName?: string; hasKey: boolean; updatedBy?: string; updatedAt?: string }
export interface APIProviderDraft { id: string; baseURL: string; models: string; displayName: string; apiKey: string }

// The provider name a project lists in spec.providers.
export const grantName = (id: string) => 'api-' + id;
export const isAPIGrant = (name: string) => name.startsWith('api-');
export const idOfGrant = (name: string) => isAPIGrant(name) ? name.slice(4) : '';

// Mirrors the controller's checks so most mistakes show before saving; the
// controller remains the authority and its message is shown if it refuses.
const ID = /^[a-z0-9]([-a-z0-9]{0,28}[a-z0-9])?$/;
const MODEL = /^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$/;
const LOCAL = ['.local', '.localhost', '.internal', '.lan', '.home', '.arpa', '.svc', '.cluster.local', '.localdomain'];

export function parseModels(text: string): string[] {
  return Array.from(new Set(text.split(/[\s,]+/).map(m => m.trim()).filter(Boolean))).sort();
}

// Where a base URL sends the key: host and path, as the controller compares them.
function routeOf(baseURL: string): string {
  try { const u = new URL(baseURL.trim()); return u.hostname.toLowerCase() + u.pathname.replace(/\/+$/, ''); } catch { return ''; }
}

// original is the stored base URL when editing an endpoint.
export function draftProblem(d: APIProviderDraft, isNew: boolean, original = ''): string {
  if (!ID.test(d.id)) return 'Name: lowercase letters, digits and dashes, at most 30, starting and ending with a letter or digit.';
  let url: URL;
  try { url = new URL(d.baseURL.trim()); } catch { return 'Base URL: enter a full address such as https://api.example.com/v1.'; }
  const host = url.hostname.toLowerCase();
  if (url.protocol !== 'https:') return 'Base URL must start with https://.';
  if (url.port && url.port !== '443') return 'Base URL must use the standard HTTPS port.';
  if (url.username || url.password || url.search || url.hash) return 'Base URL may not contain a user name, query or fragment.';
  if (!host.includes('.') || /^[\d.]+$/.test(host) || host.startsWith('[') || host === 'localhost' || LOCAL.some(s => host.endsWith(s))) return 'Base URL needs a public host name, not an IP address or a local name.';
  const models = parseModels(d.models);
  if (!models.length) return 'Models: list at least one model id.';
  if (models.length > 32) return 'Models: at most 32.';
  const bad = models.find(m => !MODEL.test(m));
  if (bad) return 'Model "' + bad + '" has characters the endpoint would not accept.';
  if (d.displayName.length > 64) return 'Display name: at most 64 characters.';
  if (isNew && !d.apiKey) return 'API key: required for a new endpoint.';
  if (!isNew && !d.apiKey && original && routeOf(original) !== routeOf(d.baseURL)) return 'API key: the base URL moved to another host or path, so enter the key again. Glovecell never sends a key somewhere it was not entered for.';
  if (d.apiKey && (d.apiKey.length < 8 || d.apiKey.length > 4096 || /[^\x21-\x7e]/.test(d.apiKey))) return 'API key: 8 to 4096 visible characters, no spaces.';
  return '';
}

// The request body; apiKey is left out when blank so the stored key stays.
export function draftBody(d: APIProviderDraft) {
  return {baseURL: d.baseURL.trim(), models: parseModels(d.models), displayName: d.displayName.trim(), ...(d.apiKey ? {apiKey: d.apiKey} : {})};
}

export const emptyDraft = (): APIProviderDraft => ({id: '', baseURL: '', models: '', displayName: '', apiKey: ''});
export const draftOf = (p: APIProvider): APIProviderDraft => ({id: p.id, baseURL: p.baseURL, models: p.models.join('\n'), displayName: p.displayName || '', apiKey: ''});

// Project names that list a provider, for "used by".
export function usersOf(projects: {metadata: {name: string}; spec: {providers?: {name: string}[]; desiredState?: string}}[], name: string): string[] {
  return projects.filter(p => p.spec.desiredState !== 'Removed' && (p.spec.providers || []).some(g => g.name === name)).map(p => p.metadata.name).sort();
}
