import io
import os
import threading
import unittest
from unittest import mock

import numpy as np
import worker
from worker import DemucsSeparator, Input, ReadAhead, header_read, serve


class ReadAheadTests(unittest.TestCase):
    def test_the_pipe_keeps_draining_while_a_window_is_separated(self):
        # #197: the upload used to stall behind every window, because stdin was read only between windows.
        entered, release = threading.Event(), threading.Event()
        orig = worker.DemucsSeparator

        def separate(x, rate):
            entered.set()
            self.assertTrue(release.wait(30))
            return np.stack([x, x, x, x]).astype(np.float32)

        r, w = os.pipe()
        out = io.BytesIO()
        env = {'STEMS_DEMUCS_CHUNK': '1.0', 'STEMS_DEMUCS_CROSSFADE': '0.25'}
        blocks = 8 + 200
        block = b'action=block\nnumSamples=1024\n\n' + np.zeros(1024, '<f4').tobytes()
        with mock.patch.dict(os.environ, env), \
                mock.patch.object(worker, 'DemucsSeparator', lambda ch, rate: orig(ch, rate, separate=separate)):
            src = os.fdopen(r, 'rb', buffering=0)
            self.addCleanup(src.close)
            session = threading.Thread(target=lambda: serve(ReadAhead(src), out, 'htdemucs'), daemon=True)
            session.start()
            os.write(w, b'numChannels=1\nsampleRate=8000\nmaxBlockSize=1024\n\n')
            for _ in range(8):  # one second: the first window
                os.write(w, block)
            self.assertTrue(entered.wait(10), 'the first window was never separated')

            def rest():  # 800 KB while the window is still being separated: far more than the pipe holds
                for _ in range(blocks - 8):
                    os.write(w, block)

            writer = threading.Thread(target=rest, daemon=True)
            writer.start()
            writer.join(10)
            stalled = writer.is_alive()
            release.set()
            os.write(w, b'action=done\n\n')
            os.close(w)
            session.join(30)
        self.assertFalse(stalled, 'the sender was held up while a window was separated')
        self.assertFalse(session.is_alive())
        src, frames, last = io.BytesIO(out.getvalue()), 0, None
        while (f := header_read(src)) is not None:
            if b'returnFrames' in f:
                last = int(f[b'returnFrames'])
                frames += last
                src.read(last * 4 * 4)
        self.assertEqual((frames, last), (blocks * 1024, 0))

    def test_same_replies_as_the_plain_input(self):
        x = np.random.default_rng(3).normal(0, .05, (2, 9000)).astype('f4')
        req = b'numChannels=2\nsampleRate=44100\nmaxBlockSize=1024\n\n'
        for i in range(0, x.shape[1], 1024):
            b = x[:, i:i + 1024]
            req += b'action=block\nnumSamples=%d\n\n' % b.shape[1] + np.ascontiguousarray(b).tobytes()
        req += b'action=done\n\n'
        plain, ahead = io.BytesIO(), io.BytesIO()
        serve(Input(io.BytesIO(req)), plain)
        serve(ReadAhead(io.BytesIO(req)), ahead)
        self.assertEqual(plain.getvalue(), ahead.getvalue())

    def test_what_it_holds_in_memory_is_bounded(self):
        r, w = os.pipe()
        src = os.fdopen(r, 'rb', buffering=0)
        self.addCleanup(src.close)
        ahead = ReadAhead(src, limit=128 << 10)
        sent = threading.Event()

        def send():
            for _ in range(40):  # 2.5 MB into a 128 KB allowance
                os.write(w, b'x' * 65536)
            sent.set()

        threading.Thread(target=send, daemon=True).start()
        self.assertFalse(sent.wait(0.5), 'the reader took everything, so memory is not bounded')
        got = 0
        while got < 40 * 65536:
            got += len(ahead.read(1 << 20))
        self.assertTrue(sent.wait(10))
        os.close(w)
        self.assertEqual(ahead.read(1), b'')


if __name__ == '__main__':
    unittest.main()
