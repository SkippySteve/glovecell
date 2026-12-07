#!/usr/bin/env python3
"""OpenCode for the project's API-key providers (docs/api-providers.md).

The worker's /run/model/api-providers lists each endpoint the operator granted
this project: base URL, models and the cell's stand-in token. The real API key
stays at the project proxy, which swaps the stand-in for it on the way out.
This writes an OpenCode config with those endpoints and starts the pinned
OpenCode with no updater, no model-catalog download and no free tier.
"""
import json
import os
from pathlib import Path
import re
import sys
import tempfile

DOCUMENT = Path('/run/model/api-providers')
BINARY = '/opt/opencode/opencode'
CONFIG = Path('/workspace/.apc/opencode/opencode.json')
PACKAGE = '@opencode/ai/providers/openai-compatible'
TOKEN_PREFIX = 'apc-api-'
ID = re.compile(r'[a-z0-9]([-a-z0-9]{0,28}[a-z0-9])?')
MODEL = re.compile(r'[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}')
# Variables that would send OpenCode around the proxy's key swap, load another
# config over this one, or turn the updater and catalog download back on.
ENV_DENIED = ('OPENCODE_CONFIG', 'OPENCODE_CONFIG_CONTENT', 'OPENCODE_CONFIG_DIR', 'OPENCODE_MODELS_URL',
              'OPENCODE_MODELS_PATH', 'OPENCODE_API_KEY', 'OPENAI_API_KEY', 'OPENAI_BASE_URL',
              'ANTHROPIC_API_KEY', 'OPENROUTER_API_KEY', 'NO_PROXY', 'no_proxy')


def printable(value, limit):
    return isinstance(value, str) and 0 < len(value) <= limit and all(32 < ord(c) < 127 for c in value)


def endpoints(raw):
    """Checks the worker document the controller wrote; anything unexpected is refused."""
    if len(raw) > 65536:
        raise ValueError('API provider document too large')
    document = json.loads(raw)
    if not isinstance(document, dict) or len(document) > 8:
        raise ValueError('invalid API provider document')
    for provider, entry in document.items():
        if not ID.fullmatch(provider) or not isinstance(entry, dict):
            raise ValueError('invalid API provider document')
        if set(entry) - {'baseURL', 'models', 'displayName', 'token'} or not {'baseURL', 'models', 'token'} <= set(entry):
            raise ValueError('invalid API provider entry')
        url = entry['baseURL']
        if not printable(url, 512) or not url.startswith('https://'):
            raise ValueError('API provider base URL must be https')
        models = entry['models']
        if not isinstance(models, list) or not 0 < len(models) <= 32 or not all(isinstance(m, str) and MODEL.fullmatch(m) for m in models):
            raise ValueError('invalid API provider models')
        name = entry.get('displayName', provider)
        if not isinstance(name, str) or not 0 < len(name) <= 64 or any(ord(c) < 32 for c in name):
            raise ValueError('invalid API provider name')
        token = entry['token']
        if not printable(token, 128) or not token.startswith(TOKEN_PREFIX):
            raise ValueError('API provider documents carry only cell stand-in tokens')
    return document


def config(document):
    providers = {}
    for provider in sorted(document):
        entry = document[provider]
        providers[provider] = {
            'name': entry.get('displayName', provider),
            'package': PACKAGE,
            # The stand-in only works through this cell's proxy, which replaces it.
            'settings': {'baseURL': entry['baseURL'], 'apiKey': entry['token']},
            'models': {model: {'name': model} for model in entry['models']},
        }
    first = sorted(document)[0]
    return {'$schema': 'https://opencode.ai/config.json', 'update': 'disable',
            'model': f'{first}/{document[first]["models"][0]}', 'providers': providers}


def environment(env, path):
    for key in ENV_DENIED:
        env.pop(key, None)
    env.update({'OPENCODE_CONFIG': str(path), 'OPENCODE_DISABLE_AUTOUPDATE': '1',
                'OPENCODE_DISABLE_MODELS_FETCH': '1', 'OPENCODE_DISABLE_FREE_MODELS': '1'})
    return env


def write(path, value):
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    # A unique temporary file, so two launchers starting at once never write
    # into each other's half-finished config.
    descriptor, temporary = tempfile.mkstemp(prefix='.' + path.name + '.', dir=path.parent)
    try:
        with os.fdopen(descriptor, 'w') as handle:
            json.dump(value, handle, indent=2)
            handle.write('\n')
        os.replace(temporary, path)
    except BaseException:
        Path(temporary).unlink(missing_ok=True)
        raise


def main():
    os.umask(0o077)
    arguments = sys.argv[1:]
    if not Path(BINARY).is_file():
        raise ValueError('OpenCode is not installed in this image')
    if arguments in [['--version'], ['-v'], ['--help'], ['-h']]:
        os.execv(BINARY, [BINARY, *arguments])
    if arguments[:1] in (['upgrade'], ['uninstall'], ['auth']):
        raise ValueError('OpenCode updates and accounts belong to the image and the operator, not the cell')
    try:
        raw = DOCUMENT.read_bytes()
    except FileNotFoundError:
        raw = b'{}'
    document = endpoints(raw)
    if not document:
        raise ValueError('no API provider is granted to this project: an operator adds one in the Glovecell '
                         'console (API providers) and grants it to the project as api-<id>')
    write(CONFIG, config(document))
    os.execve(BINARY, [BINARY, *arguments], environment(dict(os.environ), CONFIG))


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError) as error:
        print(f'opencode: {error}', file=sys.stderr)
        sys.exit(1)
