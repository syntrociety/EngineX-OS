"""#197: the computer's half of Engine's stems encode (engine_aac.py) and the worker's records."""
import contextlib
import io
import os
import struct
import sys
import threading
import types
import unittest
from unittest import mock

import numpy as np

import engine_aac
from engine_aac import EngineEncoder, deck_planes, pce_elements
import worker
from worker import Input, header_read, serve

try:
    import av  # noqa: F401
    HAVE_AV = True
except ImportError:
    HAVE_AV = False

# Engine's own extradata at 44.1 kHz (FFmpeg 4.4) and FFmpeg 8's for the same layout (PyAV 19), comments cut.
ENGINE44 = bytes.fromhex('1200050848002008c8200e')
FFMPEG8 = bytes.fromhex('120005080c000108c8200c')


def request(x, block=1024):
    req = b'numChannels=%d\nsampleRate=44100\nmaxBlockSize=%d\n\n' % (x.shape[0], block)
    for i in range(0, x.shape[1], block):
        b = np.ascontiguousarray(x[:, i:i + block])
        req += b'action=block\nnumSamples=%d\n\n' % b.shape[1] + b.tobytes()
    return req + b'action=done\n\n'


def split(out):
    """The worker's output: Engine's stream without aac records, and the records."""
    src, engine, records = io.BytesIO(out), b'', []
    while True:
        at = src.tell()
        f = header_read(src)
        if f is None:
            return engine, records
        raw = out[at:src.tell()]
        if b'aac' in f:
            records.append(src.read(int(f[b'aac'])))
            continue
        engine += raw
        if b'returnFrames' in f:
            engine += src.read(int(f[b'returnFrames']) * 8 * 4)


class EngineAACTests(unittest.TestCase):
    def test_pce_layouts(self):
        self.assertEqual(engine_aac.PCE_ORDERS[pce_elements(ENGINE44)], (0, 1, 2, 3, 4, 5, 6, 7))
        self.assertEqual(engine_aac.PCE_ORDERS[pce_elements(FFMPEG8)], (0, 1, 2, 5, 6, 7, 3, 4))
        self.assertIsNone(pce_elements(bytes.fromhex('1210')))  # plain stereo AAC-LC, no PCE
        self.assertIsNone(pce_elements(b'\x12'))

    def test_deck_planes_match_what_the_deck_gives_engine(self):
        rng = np.random.default_rng(3)
        stems = rng.normal(0, 0.3, (4, 2, 5000)).astype(np.float32)
        stems[0, 0, :4] = [0.5 / 16384, -0.5 / 16384, 2.5, -2.5]  # ties round away from zero; beyond +-2 clamps
        planes = deck_planes(stems)
        q = planes[:6].reshape(3, 2, -1)
        # vocals, bass and drums are the deck's int16 at 16384 (internal/stems/pack.go: packSamples)
        self.assertTrue(np.all(q * 16384 == np.round(q * 16384)))
        self.assertEqual(list(q[0, 0, :4] * 16384), [1, -1, 32767, -32768])
        # melody is rebuilt from the input as the deck does: the four planes still sum to the input
        np.testing.assert_allclose(planes.reshape(4, 2, -1).sum(axis=0), stems.sum(axis=0), atol=2e-6)

    def test_session_and_end_messages(self):
        enc = EngineEncoder.__new__(EngineEncoder)
        enc.rate, enc.frames = 48000, 1234
        s = enc.session()
        self.assertEqual(len(s), 40)
        self.assertEqual(struct.unpack('<cBH6I', s[:28]), (b'S', 1, 0, 48000, 8, 0x737, 640000, 1024, 1024))
        self.assertEqual(s[28:37], b'ff44-oct8')

    def test_mono_and_missing_pyav_leave_engine_encoding(self):
        with self.assertRaises(RuntimeError):
            EngineEncoder(44100, 1)
        with mock.patch.dict('sys.modules', {'av': None}):
            with self.assertRaises(RuntimeError):
                EngineEncoder(44100, 2)

    def test_worker_without_an_encoder_sends_no_records(self):
        x = np.random.default_rng(4).normal(0, .05, (2, 9000)).astype('f4')
        plain, asked = io.BytesIO(), io.BytesIO()
        serve(Input(io.BytesIO(request(x))), plain)
        with mock.patch.dict(os.environ, {'ENGINEX_STEMS_AAC': '1'}), \
                mock.patch.object(engine_aac, 'EngineEncoder', side_effect=RuntimeError('no PyAV')):
            serve(Input(io.BytesIO(request(x))), asked)
        self.assertEqual(asked.getvalue(), plain.getvalue())

    @unittest.skipUnless(HAVE_AV, 'PyAV is not installed')
    def test_worker_adds_records_and_leaves_engine_stream_alone(self):
        x = np.random.default_rng(5).normal(0, .05, (2, 30000)).astype('f4')
        plain, asked = io.BytesIO(), io.BytesIO()
        serve(Input(io.BytesIO(request(x))), plain)
        with mock.patch.dict(os.environ, {'ENGINEX_STEMS_AAC': '1'}):
            serve(Input(io.BytesIO(request(x))), asked)
        engine, records = split(asked.getvalue())
        self.assertEqual(engine, plain.getvalue())  # Engine's stream is byte-identical
        self.assertEqual(records[0][:1], b'S')
        packets = [r for r in records if r[:1] == b'P']
        self.assertEqual(records[-1][:1], b'E')
        self.assertEqual(struct.unpack('<Q', records[-1][8:16])[0], x.shape[1])
        pts = [struct.unpack('<qq', p[8:24]) for p in packets]
        self.assertEqual(pts[0][0], -1024)
        for (a, da), (b, _) in zip(pts, pts[1:]):
            self.assertEqual(b, a + da)  # contiguous, as the hook requires
        self.assertEqual(pts[-1][0] + pts[-1][1], x.shape[1])  # the last packet ends on the last frame
        self.assertEqual(len(packets), -(-x.shape[1] // 1024) + 1)  # one per frame, plus the encoder's priming


class GatedEncoder:
    """An encoder that can only finish once the worker has sent every stem frame: inline, it would block them."""

    def __init__(self, gate):
        self.gate, self.frames = gate, 0

    def session(self):
        return b'S' + bytes(39)

    def encode(self, stems):
        if not self.gate.wait(5):
            raise RuntimeError('the encode held the stems back')
        self.frames += stems.shape[-1]
        return [b'P' + bytes(23) + b'x']

    def finish(self, ok=True):
        return [struct.pack('<cBHIQ', b'E', 1 if ok else 0, 0, 0, self.frames)]


class Counting(io.BytesIO):
    """dst that opens gate once the stems of `total` frames are written."""

    def __init__(self, gate, total):
        super().__init__()
        self.gate, self.total, self.sent = gate, total, 0

    def write(self, b):
        if b.startswith(b'returnFrames='):
            self.sent += int(b.split(b'\n', 1)[0].split(b'=', 1)[1])
            if self.sent >= self.total:
                self.gate.set()
        return super().write(b)


class Round3Tests(unittest.TestCase):
    """#197 round 3: the encode beside the separation, one timing line per render, cached weights offline."""

    def test_encode_thread_runs_beside_the_stems(self):
        """STEMS_ENCODE_THREAD=1 (an opt-in A/B on the renderer): the encode no longer holds the stems back."""
        x = np.random.default_rng(6).normal(0, .05, (2, 20000)).astype('f4')
        gate = threading.Event()
        out = Counting(gate, x.shape[1])
        with mock.patch.dict(os.environ, {'ENGINEX_STEMS_AAC': '1', 'STEMS_ENCODE_THREAD': '1'}), \
                mock.patch.object(engine_aac, 'EngineEncoder', lambda rate, channels: GatedEncoder(gate)):
            serve(Input(io.BytesIO(request(x))), out)
        engine, records = split(out.getvalue())
        self.assertEqual(records[0][:1], b'S')
        self.assertEqual(records[-1][:1], b'E')
        self.assertEqual(records[-1][1], 1, 'the encoder gave up: it ran inline and held the stems back')
        self.assertEqual(struct.unpack('<Q', records[-1][8:16])[0], x.shape[1])
        self.assertTrue(out.getvalue().endswith(b'returnFrames=0\n\n'), 'the end record comes before the final reply')

    def test_writes_like_round_2(self):
        # #197 round 4: by default the worker writes like round 2, whose renders the decks took to the end: a flush
        # after each header line (header_write) and one at the end of each reply, so a reply's stems go out with its
        # packets. Round 3 also flushed the stems on their own and every packet's bytes.
        x = np.random.default_rng(8).normal(0, .05, (2, 20000)).astype('f4')
        gate = threading.Event()
        gate.set()

        class Flushes(io.BytesIO):
            def __init__(self):
                super().__init__()
                self.cuts = []

            def flush(self):
                self.cuts.append(len(self.getvalue()))

        out = Flushes()
        with mock.patch.dict(os.environ, {'ENGINEX_STEMS_AAC': '1'}), \
                mock.patch.object(engine_aac, 'EngineEncoder', lambda rate, channels: GatedEncoder(gate)):
            serve(Input(io.BytesIO(request(x))), out)
        data = out.getvalue()
        self.assertGreater(data.count(b'aac='), 2)
        for at in out.cuts:  # no flush between a reply's stems and the header of its packet
            rest = data[at:]
            packet_next = rest.startswith(b'aac=') and rest[rest.index(b'\n\n') + 2:][:1] == b'P'
            self.assertFalse(packet_next and not data[:at].endswith(b'\n\n'),
                             'the stems were flushed on their own before their packet at %d' % at)

    def test_one_timing_line_per_render(self):
        x = np.random.default_rng(7).normal(0, .05, (2, 9000)).astype('f4')
        err = io.StringIO()
        with mock.patch.object(sys, 'stderr', err):
            serve(Input(io.BytesIO(request(x))), io.BytesIO())
        lines = [l for l in err.getvalue().splitlines() if l.startswith('render: ')]
        self.assertEqual(len(lines), 1, err.getvalue())
        for part in ('0.2 s of audio', 'waiting for the deck', 'model', 'separate', 'encode', 'send', '(hpss)',
                     'peak memory'):
            self.assertIn(part, lines[0])

    def test_device_follows_the_memory_free(self):
        def torch(cuda_free=None, mps=False):
            cuda = types.SimpleNamespace(is_available=lambda: cuda_free is not None,
                                         mem_get_info=lambda: (cuda_free, 8 << 30))
            return types.SimpleNamespace(cuda=cuda, backends=types.SimpleNamespace(
                mps=types.SimpleNamespace(is_available=lambda: mps)))
        with mock.patch.object(sys, 'stderr', io.StringIO()):
            self.assertEqual(worker.pick_device(torch(cuda_free=4 << 30)), 'cuda')
            self.assertEqual(worker.pick_device(torch(cuda_free=1 << 30)), 'cpu')  # a card short of memory
            self.assertEqual(worker.pick_device(torch(mps=True)), 'mps')
            self.assertEqual(worker.pick_device(torch()), 'cpu')

    def test_apple_gpu_keeps_its_cache_between_chunks(self):
        # #197 round 4: emptying Metal's cache after every chunk (round 3) stopped the 8 GB Mac mini for over 30 s a
        # few chunks into a render; the chunks keep the cache again, and STEMS_MPS_EMPTY_CACHE=1 repeats the old way.
        emptied = []

        class T:  # a tensor on numpy
            def __init__(self, a):
                self.a = a

            def __getitem__(self, i):
                return T(self.a[i])

            def cpu(self):
                return self

            def numpy(self):
                return self.a

        model = types.SimpleNamespace(sources=['drums', 'bass', 'other', 'vocals'], samplerate=44100)
        model.to = lambda device: model
        model.eval = lambda: model
        torch = types.ModuleType('torch')
        torch.cuda = types.SimpleNamespace(is_available=lambda: False)
        torch.backends = types.SimpleNamespace(mps=types.SimpleNamespace(is_available=lambda: True))
        torch.mps = types.SimpleNamespace(empty_cache=lambda: emptied.append(1), driver_allocated_memory=lambda: 3 << 30)
        torch.from_numpy = T
        torch.no_grad = contextlib.nullcontext
        torch.set_num_threads = torch.set_num_interop_threads = lambda n: None
        apply = types.ModuleType('demucs.apply')
        apply.apply_model = lambda m, mix, **kw: T(np.zeros((1, 4) + mix.a.shape[1:], np.float32))
        pretrained = types.ModuleType('demucs.pretrained')
        pretrained.get_model = lambda name: model
        julius = types.ModuleType('julius')
        julius.resample_frac = lambda x, a, b: x
        fakes = {'torch': torch, 'demucs': types.ModuleType('demucs'), 'demucs.apply': apply,
                 'demucs.pretrained': pretrained, 'julius': julius}
        x = np.zeros((2, 4410), np.float32)
        had = getattr(worker.load_demucs, 'device', None)
        try:
            for env, want in (({}, 0), ({'STEMS_MPS_EMPTY_CACHE': '1'}, 3)):
                emptied.clear()
                with mock.patch.dict(sys.modules, fakes), mock.patch.dict(os.environ, env), \
                        mock.patch.object(worker, '_model', None):
                    separate = worker.load_demucs()
                    for _ in range(3):
                        self.assertEqual(separate(x, 44100).shape, (4, 2, 4410))
                    self.assertEqual(len(emptied), want, env)
                    self.assertIn('mps 3.0 GB', worker.peak_memory())
        finally:
            if had is None:
                worker.load_demucs.__dict__.pop('device', None)
            else:
                worker.load_demucs.device = had

    def test_cached_weights_load_offline_and_fall_back_online(self):
        hub = types.ModuleType('huggingface_hub')
        hub.constants = types.SimpleNamespace(HF_HUB_OFFLINE=False)
        seen = []

        def get_model(name, fail_offline):
            seen.append(hub.constants.HF_HUB_OFFLINE)
            if hub.constants.HF_HUB_OFFLINE and fail_offline:
                raise OSError('not in the cache')
            return name

        with mock.patch.dict(sys.modules, {'huggingface_hub': hub}):
            self.assertEqual(worker.cached_htdemucs(lambda n: get_model(n, False)), 'htdemucs')
            self.assertEqual(seen, [True])  # cached: no hub round trip
            self.assertFalse(hub.constants.HF_HUB_OFFLINE)
            seen.clear()
            self.assertEqual(worker.cached_htdemucs(lambda n: get_model(n, True)), 'htdemucs')
            self.assertEqual(seen, [True, False])  # not cached: fetched online, as before
            self.assertFalse(hub.constants.HF_HUB_OFFLINE)
        with mock.patch.dict(sys.modules, {'huggingface_hub': None}):  # an older demucs without the hub
            self.assertEqual(worker.cached_htdemucs(lambda n: n), 'htdemucs')


if __name__ == '__main__':
    unittest.main()
