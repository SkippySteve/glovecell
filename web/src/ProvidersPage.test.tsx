// @vitest-environment jsdom
import {click, flush, render} from './test/dom';
import {act} from 'react';
import {afterEach, beforeEach, describe, expect, it, vi} from 'vitest';
import {ProvidersPage} from './ProvidersPage';

const toast = vi.fn();
const projects = [{metadata: {name: 'alpha'}, spec: {repository: 'o/r', desiredState: 'Running', providers: [{name: 'api-mine'}]}}];
vi.mock('./data', () => ({useData: () => ({session: {oidc: true, providers: ['grok', 'codex'], providerLogins: false}, projects, toast})}));

const KEY = 'sk-test-xxxxxxxxxxxx';
let stored: {id: string; baseURL: string; models: string[]; displayName?: string; hasKey: boolean}[];
let calls: {path: string; method: string; body?: unknown}[];

beforeEach(() => {
  stored = [];
  calls = [];
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => {
    const path = url.replace('/api/v1/', ''), method = init.method || 'GET';
    const body = init.body ? JSON.parse(init.body as string) : undefined;
    calls.push({path, method, body});
    if (path === 'provider-leases') return Response.json({leases: {grok: true}});
    if (path === 'api-providers') return Response.json({providers: stored});
    if (path.startsWith('api-providers/') && method === 'PUT') {
      const id = path.split('/')[1];
      const rec = {id, baseURL: body.baseURL, models: body.models, displayName: body.displayName, hasKey: true};
      stored = [rec];
      return Response.json(rec);
    }
    return new Response('not found', {status: 404});
  }));
});
afterEach(() => vi.unstubAllGlobals());

const button = (name: string) => [...document.querySelectorAll('button')].find(b => b.textContent?.trim() === name);
const field = (id: string) => document.getElementById(id) as HTMLInputElement | HTMLTextAreaElement;
async function fill(id: string, value: string) {
  const el = field(id);
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  act(() => { Object.getOwnPropertyDescriptor(proto, 'value')!.set!.call(el, value); el.dispatchEvent(new Event('input', {bubbles: true})); });
  await flush();
}
const settled = async () => { for (let i = 0; i < 5; i++) await act(async () => { await Promise.resolve(); }); };

describe('Providers page', () => {
  it('shows subscription status and how to connect the rest', async () => {
    render(<ProvidersPage />);
    await settled();
    const text = document.body.textContent || '';
    expect(text).toContain('Grok');
    expect(text).toContain('Ready');
    expect(text).toContain('Needs sign-in');
    expect(text).toContain('provider import codex');
  });

  it('adds an endpoint without ever showing the key again', async () => {
    render(<ProvidersPage />);
    await settled();
    expect(document.body.textContent).toContain('No endpoints yet.');
    await click(button('Add endpoint')!);
    const submit = () => [...document.querySelectorAll('button[type="submit"]')][0] as HTMLButtonElement;
    expect(submit().disabled).toBe(true);
    await fill('ep-id', 'mine');
    await fill('ep-url', 'https://api.example.com/v1');
    await fill('ep-models', 'big-70b, small');
    await fill('ep-key', KEY);
    expect(submit().disabled).toBe(false);
    await click(submit());
    await settled();
    const put = calls.find(c => c.method === 'PUT')!;
    expect(put.path).toBe('api-providers/mine');
    expect(put.body).toEqual({baseURL: 'https://api.example.com/v1', models: ['big-70b', 'small'], displayName: '', apiKey: KEY});
    const text = document.body.textContent || '';
    expect(text).toContain('Key stored');
    expect(text).toContain('api-mine');
    expect(text).toContain('alpha');
    expect(document.body.innerHTML).not.toContain(KEY);
  });

  it('keeps the stored key when editing without a new one', async () => {
    stored = [{id: 'mine', baseURL: 'https://api.example.com/v1', models: ['m'], hasKey: true}];
    render(<ProvidersPage />);
    await settled();
    await click(button('Edit')!);
    expect((field('ep-id') as HTMLInputElement).disabled).toBe(true);
    await fill('ep-models', 'm, n');
    await click([...document.querySelectorAll('button[type="submit"]')][0]);
    await settled();
    const put = calls.find(c => c.method === 'PUT')!;
    expect(put.body).toEqual({baseURL: 'https://api.example.com/v1', models: ['m', 'n'], displayName: ''});
  });
});
