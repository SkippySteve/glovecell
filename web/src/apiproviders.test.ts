import {describe, expect, it} from 'vitest';
import {draftBody, draftProblem, emptyDraft, grantName, idOfGrant, parseModels, usersOf} from './apiproviders';

const good = {id: 'my-models', baseURL: 'https://api.example.com/v1', models: 'big-70b\nsmall', displayName: 'Mine', apiKey: 'sk-test-xxxxxxxxxxxx'};

describe('API endpoint form', () => {
  it('accepts a public https endpoint', () => {
    expect(draftProblem(good, true)).toBe('');
    expect(draftProblem({...good, apiKey: ''}, false)).toBe('');
  });
  it('refuses what the controller would refuse', () => {
    for (const bad of [
      {...good, id: 'Bad_ID'}, {...good, id: '-x'}, {...good, baseURL: 'http://api.example.com/v1'},
      {...good, baseURL: 'https://10.0.0.1/v1'}, {...good, baseURL: 'https://models.internal/v1'},
      {...good, baseURL: 'https://api.example.com:8443/v1'}, {...good, baseURL: 'https://u:p@api.example.com/v1'},
      {...good, baseURL: 'https://api.example.com/v1?x=1'}, {...good, baseURL: 'https://localhost/v1'},
      {...good, models: ''}, {...good, models: 'bad model!'}, {...good, apiKey: 'short'}, {...good, apiKey: 'has a space in it'},
    ]) expect(draftProblem(bad, true)).not.toBe('');
    expect(draftProblem({...good, apiKey: ''}, true)).toMatch(/required/);
    // Editing: same route keeps the key; a new host or path needs it again.
    expect(draftProblem({...good, apiKey: ''}, false, good.baseURL + '/')).toBe('');
    expect(draftProblem({...good, apiKey: ''}, false, 'https://other.example.com/v1')).toMatch(/enter the key again/);
    expect(draftProblem({...good, apiKey: ''}, false, good.baseURL.replace(/\/v1$/, '/v2'))).toMatch(/enter the key again/);
  });
  it('sends the key only when one is typed', () => {
    expect(draftBody({...good, apiKey: ''})).toEqual({baseURL: good.baseURL, models: ['big-70b', 'small'], displayName: 'Mine'});
    expect(draftBody(good).apiKey).toBe(good.apiKey);
  });
  it('splits models on commas, spaces and lines', () => {
    expect(parseModels(' a, b\nc  a ')).toEqual(['a', 'b', 'c']);
    expect(emptyDraft().id).toBe('');
  });
  it('maps endpoints to project grant names and their users', () => {
    expect(grantName('x')).toBe('api-x');
    expect(idOfGrant('api-x')).toBe('x');
    expect(idOfGrant('grok')).toBe('');
    const projects = [
      {metadata: {name: 'b'}, spec: {providers: [{name: 'api-x'}]}},
      {metadata: {name: 'a'}, spec: {providers: [{name: 'api-x'}, {name: 'grok'}]}},
      {metadata: {name: 'gone'}, spec: {providers: [{name: 'api-x'}], desiredState: 'Removed'}},
    ];
    expect(usersOf(projects, 'api-x')).toEqual(['a', 'b']);
    expect(usersOf(projects, 'grok')).toEqual(['a']);
  });
});
