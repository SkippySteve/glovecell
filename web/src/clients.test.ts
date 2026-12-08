import {describe, expect, it} from 'vitest';
import {clientOptions, initialClient} from './clients';

const orca = {name: 'orca', controllerName: 'projects.agentwork.dev/orca'};
const custom = {name: 'custom', controllerName: 'example.com/custom'};

describe('agent client choice', () => {
  it('labels known clients and says what no client means', () => {
    const options = clientOptions({classes: [custom, orca], default: 'orca', empty: 'none'});
    expect(options.map(o => o.value)).toEqual(['custom', 'orca', '']);
    expect(options[1].label).toBe('Orca');
    expect(options[0].description).toContain('example.com/custom');
    expect(options[2].label).toBe('No client');
    expect(clientOptions({classes: [], default: '', empty: 't3'})[0].label).toBe('Default (T3 Code)');
  });
  it('preselects Orca when offered, else the first client, else none', () => {
    expect(initialClient({classes: [custom, orca], default: 'orca', empty: 'none'})).toBe('orca');
    expect(initialClient({classes: [custom], default: '', empty: 'none'})).toBe('custom');
    expect(initialClient({classes: [], default: '', empty: 'none'})).toBe('');
    expect(initialClient({classes: [custom], default: 'orca', empty: 'none'})).toBe('custom');
  });
});
