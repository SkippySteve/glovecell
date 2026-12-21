import {describe, expect, it} from 'vitest';
import {clientOptions, initialClient} from './clients';

const orca = {name: 'orca', controllerName: 'projects.agentwork.dev/orca'};
const custom = {name: 'custom', controllerName: 'example.com/custom'};
const fakeOrca = {name: 'orca', controllerName: 'example.com/not-orca'};
const proto = {name: 'constructor', controllerName: 'constructor'};

describe('agent client choice', () => {
  it('labels known clients and says what no client means', () => {
    const options = clientOptions({classes: [custom, orca], default: 'orca', empty: 'none'});
    expect(options.map(o => o.value)).toEqual(['custom', 'orca', '']);
    expect(options[1].label).toBe('Orca');
    expect(options[0].description).toContain('example.com/custom');
    expect(options[2].label).toBe('No client');
    expect(clientOptions({classes: [], default: '', empty: 't3'})[0].label).toBe('Default (T3 Code)');
    expect(clientOptions({classes: [fakeOrca, proto], default: '', empty: 'none'}).map(o => o.label)).toEqual(['orca', 'constructor', 'No client']);
  });
  it('preselects Orca when offered, else nothing', () => {
    expect(initialClient({classes: [custom, orca], default: 'orca', empty: 'none'})).toBe('orca');
    expect(initialClient({classes: [custom], default: '', empty: 'none'})).toBeNull();
    expect(initialClient({classes: [], default: '', empty: 't3'})).toBeNull();
    expect(initialClient({classes: [custom], default: 'orca', empty: 'none'})).toBeNull();
  });
});
