import importlib.util
import json
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('opencode', Path(__file__).with_name('apc-opencode.py'))
opencode = importlib.util.module_from_spec(spec)
spec.loader.exec_module(opencode)

TOKEN = 'apc-api-' + 'A' * 43


def document(**entries):
    return json.dumps(entries).encode()


class OpenCodeLauncher(unittest.TestCase):
    def test_config_from_worker_document(self):
        raw = document(zeta={'baseURL': 'https://z.example.com/v1', 'models': ['m1'], 'token': TOKEN},
                       abl={'baseURL': 'https://llm.example.com/v1', 'models': ['big-70b', 'small'],
                            'displayName': 'Abliterated', 'token': TOKEN})
        value = opencode.config(opencode.endpoints(raw))
        self.assertEqual(value['model'], 'abl/big-70b')
        self.assertEqual(value['update'], 'disable')
        abl = value['providers']['abl']
        self.assertEqual(abl['name'], 'Abliterated')
        self.assertEqual(abl['package'], '@opencode/ai/providers/openai-compatible')
        self.assertEqual(abl['settings'], {'baseURL': 'https://llm.example.com/v1', 'apiKey': TOKEN})
        self.assertEqual(sorted(abl['models']), ['big-70b', 'small'])
        self.assertEqual(value['providers']['zeta']['name'], 'zeta')

    def test_only_cell_tokens_and_https(self):
        good = {'baseURL': 'https://llm.example.com/v1', 'models': ['m'], 'token': TOKEN}
        bad = [
            dict(good, token='sk-real-provider-key'),        # a real key never belongs here
            dict(good, baseURL='http://llm.example.com/v1'),
            dict(good, models=[]),
            dict(good, models=['bad model']),
            dict(good, extra='x'),
            {k: v for k, v in good.items() if k != 'token'},
            dict(good, displayName='a\nb'),
        ]
        for entry in bad:
            with self.assertRaises(ValueError):
                opencode.endpoints(document(abl=entry))
        for raw in [document(**{'Bad_ID': good}), b'[]', document(**{f'p{i}': good for i in range(9)})]:
            with self.assertRaises(ValueError):
                opencode.endpoints(raw)
        with self.assertRaises(ValueError):
            opencode.endpoints(b' ' * 70000)
        self.assertEqual(opencode.endpoints(b'{}'), {})

    def test_environment_points_at_generated_config_only(self):
        env = {'OPENCODE_CONFIG': '/elsewhere.json', 'OPENCODE_CONFIG_CONTENT': '{}', 'OPENAI_API_KEY': 'k',
               'OPENAI_BASE_URL': 'https://other.example', 'NO_PROXY': 'llm.example.com',
               'OPENCODE_MODELS_URL': 'https://catalog.example', 'HTTPS_PROXY': 'http://proxy:3128', 'PATH': '/usr/bin'}
        result = opencode.environment(env, Path('/workspace/.apc/opencode/opencode.json'))
        self.assertEqual(result['OPENCODE_CONFIG'], '/workspace/.apc/opencode/opencode.json')
        for key in ['OPENCODE_CONFIG_CONTENT', 'OPENAI_API_KEY', 'OPENAI_BASE_URL', 'NO_PROXY', 'OPENCODE_MODELS_URL']:
            self.assertNotIn(key, result)
        for key in ['OPENCODE_DISABLE_AUTOUPDATE', 'OPENCODE_DISABLE_MODELS_FETCH', 'OPENCODE_DISABLE_FREE_MODELS']:
            self.assertEqual(result[key], '1')
        self.assertEqual(result['HTTPS_PROXY'], 'http://proxy:3128')

    def test_write_is_private_and_atomic(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'opencode' / 'opencode.json'
            opencode.write(path, {'a': 1})
            opencode.write(path, {'a': 2})
            self.assertEqual(json.loads(path.read_text()), {'a': 2})
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            self.assertFalse(path.with_name('opencode.json.tmp').exists())


if __name__ == '__main__':
    unittest.main()
