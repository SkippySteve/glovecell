// @vitest-environment jsdom
import {click, render} from './test/dom';
import {act} from 'react';
import {afterEach, beforeEach, describe, expect, it, vi} from 'vitest';
import {DesktopOrcaPairing, DesktopPairingCells} from './DesktopPairing';
import type {Project} from './api';

const toast = vi.fn();
let session: {orcaSpokePairing?: boolean};
let projects: Project[] = [];
vi.mock('./data', () => ({useData: () => ({session, toast, projects})}));

const cell = (cls: string | undefined, phase = 'Ready'): Project => ({metadata: {name: 'alpha'}, spec: {repository: 'o/r', desiredState: 'Running', orchestratorClassName: cls}, status: {phase}});
const SECRET = 'orca://pair/fixture-secret';
let respond: () => Response;
let calls: {url: string; method?: string}[];
const settled = async () => { for (let i = 0; i < 5; i++) await act(async () => { await Promise.resolve(); }); };
const button = (name: string) => [...document.querySelectorAll('button')].find(b => b.textContent?.trim() === name);

beforeEach(() => {
  session = {orcaSpokePairing: true};
  calls = [];
  respond = () => Response.json({available: true, endpoint: 'wss://alpha.spokes.example.invalid', pairingUrl: SECRET, expiresAt: Date.UTC(2030, 0, 2, 3, 4)});
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => { calls.push({url, method: init.method}); return respond(); }));
});
afterEach(() => vi.unstubAllGlobals());

describe('Pair desktop Orca', () => {
  it('is hidden for a sandbox that is not Orca class or when pairing is off', () => {
    render(<DesktopOrcaPairing p={cell('t3')} />);
    expect(document.body.textContent).not.toContain('Pair desktop Orca');
    render(<DesktopOrcaPairing p={cell(undefined)} />);
    expect(document.body.textContent).not.toContain('Pair desktop Orca');
    session = {};
    render(<DesktopOrcaPairing p={cell('orca')} />);
    expect(document.body.textContent).not.toContain('Pair desktop Orca');
  });

  it('shows no link until clicked, then the link, destination and expiry', async () => {
    render(<DesktopOrcaPairing p={cell('orca')} />);
    expect(document.body.innerHTML).not.toContain(SECRET);
    expect(calls).toHaveLength(0);
    await click(button('Pair desktop Orca')!);
    await settled();
    expect(calls).toEqual([{url: '/api/v1/workspaces/alpha/orca-pairing', method: 'POST'}]);
    const field = document.querySelector('input[aria-label="Pairing link"]') as HTMLInputElement;
    expect(field.value).toBe(SECRET);
    expect(field.readOnly).toBe(true);
    const text = document.body.textContent || '';
    expect(text).toContain('alpha.spokes.example.invalid');
    expect(text).toContain('Expires');
    expect(text).toContain('Add server, paste this link');
    expect(button('Copy')).toBeTruthy();
    expect(localStorage.length).toBe(0);
  });

  it('says why when the sandbox is not Ready or pairing is not configured', async () => {
    render(<DesktopOrcaPairing p={cell('orca', 'Pending')} />);
    expect(document.body.textContent).toContain('Available once the sandbox is Ready');
    expect((button('Pair desktop Orca') as HTMLButtonElement).disabled).toBe(true);
  });

  it('shows a readable error and no link', async () => {
    respond = () => new Response('spoke desktop pairing is not configured', {status: 404});
    render(<DesktopOrcaPairing p={cell('orca')} />);
    await click(button('Pair desktop Orca')!);
    await settled();
    expect(document.body.textContent).toContain('not configured on this controller');
    expect(document.querySelector('input[aria-label="Pairing link"]')).toBeNull();
    respond = () => Response.json({available: false, reason: 'pairing offer not in worker logs'}, {status: 409});
    await click(button('Pair desktop Orca')!);
    await settled();
    expect(document.body.textContent).toContain('pairing offer not in worker logs');
  });
});

describe('Pair a desktop (Hub)', () => {
  it('lists only live Orca sandboxes, linking to their pages, and never mints', () => {
    const removed = {...cell('orca'), metadata: {name: 'gone'}, spec: {...cell('orca').spec, desiredState: 'Removed'}};
    const pending = {...cell('orca', 'Pending'), metadata: {name: 'beta'}};
    const t3 = {...cell('t3'), metadata: {name: 'gamma'}};
    projects = [cell('orca'), pending, t3, removed];
    render(<DesktopPairingCells />);
    const links = [...document.querySelectorAll('[data-testid="desktop-pairing-cells"] a')].map(a => a.getAttribute('href'));
    expect(links).toEqual(['#/projects/alpha', '#/projects/beta']);
    expect(document.body.textContent).toContain('Ready to pair');
    expect(document.body.textContent).toContain('pairing opens once Ready');
    expect(calls).toEqual([]);
  });

  it('is hidden when desktop pairing is off', () => {
    session = {};
    projects = [cell('orca')];
    render(<DesktopPairingCells />);
    expect(document.body.textContent).not.toContain('Pair a desktop');
  });
});
