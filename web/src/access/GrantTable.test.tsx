// @vitest-environment jsdom
import {useState} from 'react';
import {afterEach, describe, expect, it} from 'vitest';
import {click, render} from '../test/dom';
import {GrantTable} from './GrantTable';

type Row = {key: string; host: string};
const rows: Row[] = [{key: '1', host: 'a.example.com'}, {key: '2', host: 'b.example.com'}];

// The pattern OwnRules uses: the caller keeps which row is being edited and
// shows its editor as the row's detail.
function Editable() {
  const [editing, setEditing] = useState<string | null>(null);
  return <GrantTable<Row> title="Rules" label="Rules" now={0} rows={rows} rowKey={r => r.key}
    columns={[{key: 'host', label: 'Host', cell: r => r.host}]}
    actions={r => <button onClick={() => setEditing(editing === r.key ? null : r.key)}>{editing === r.key ? 'Done' : 'Edit ' + r.host}</button>}
    detail={r => editing === r.key ? <div data-testid="editor">editing {r.host}</div> : null}
    openRow={editing ?? ''}
    empty={{title: 'none', hint: ''}} />;
}

const button = (text: string) => [...document.querySelectorAll('button')].find(b => b.textContent === text)!;
const editors = () => [...document.querySelectorAll('[data-testid="editor"]')].map(e => e.textContent);

describe('GrantTable openRow', () => {
  afterEach(() => { document.body.innerHTML = ''; });
  it('shows the detail of the row the caller opened', async () => {
    render(<Editable />);
    expect(editors()).toEqual([]);
    await click(button('Edit b.example.com'));
    expect(editors()).toEqual(['editing b.example.com']);
    await click(button('Edit a.example.com'));
    expect(editors()).toEqual(['editing a.example.com']);
    await click(button('Done'));
    expect(editors()).toEqual([]);
  });
});
