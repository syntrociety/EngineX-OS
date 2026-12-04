#!/usr/bin/env python3
"""Engine 5.0.4 child protocol + bounded, causal spectral approximation.

The default backend (hpss) is NOT a neural/semantic vocal separator. A
center-panned harmonic mask approximates vocals; HPSS estimates drums, a
low-band mask estimates bass, and the remainder is melody. Masks sum to one;
the stems sum back to the input.

--backend demucs (or auto, when torch + demucs are installed) runs the
htdemucs neural model instead on CUDA, Apple mps or CPU, in overlapping
chunks; melody is the remainder there too, so the wire protocol is unchanged.
"""
import importlib.util
import argparse
import ctypes
import io
import math
import os
import queue
import select
import struct
import sys
import threading
import time
from collections import deque

os.environ.setdefault('OPENBLAS_NUM_THREADS', '4')
os.environ.setdefault('OMP_NUM_THREADS', '4')
import numpy as np
from numpy.lib.stride_tricks import sliding_window_view
from scipy.fft import rfft, irfft
from scipy.ndimage import median_filter

MAX_HEADER = 8192
MAX_BLOCK = 65536
MAX_RATE = 192000
BATCH = 64  # blocks separated together when they are already waiting
HISTORY = 17


def _fd_waiting(fd):
    if os.name == 'nt':
        try:
            import msvcrt
            handle = msvcrt.get_osfhandle(fd)
            avail = ctypes.c_ulong(0)
            if ctypes.windll.kernel32.PeekNamedPipe(
                ctypes.c_void_p(handle), None, 0, None, ctypes.byref(avail), None
            ):
                return avail.value > 0
        except (ImportError, AttributeError, OSError, ValueError):
            pass
    try:
        return bool(select.select([fd], [], [], 0)[0])
    except (OSError, ValueError):
        return False


class Input:
    """Buffered input that can tell whether more bytes are already waiting."""

    def __init__(self, stream):
        self.stream, self.buf, self.pos = stream, bytearray(), 0
        try:
            self.fd = stream.fileno()
        except (AttributeError, OSError, io.UnsupportedOperation):
            self.fd = None

    def _fill(self):
        if self.pos:
            del self.buf[:self.pos]
            self.pos = 0
        chunk = os.read(self.fd, 1 << 20) if self.fd is not None else self.stream.read(1 << 20)
        self.buf += chunk
        return bool(chunk)

    def waiting(self):
        if self.pos < len(self.buf) or self.fd is None:
            return True
        return _fd_waiting(self.fd)

    def readline(self, limit):
        while True:
            end = self.buf.find(b'\n', self.pos, self.pos + limit)
            if end >= 0 or len(self.buf) - self.pos >= limit or not self._fill():
                break
        n = end + 1 - self.pos if end >= 0 else min(len(self.buf) - self.pos, limit)
        line = bytes(self.buf[self.pos:self.pos + n])
        self.pos += n
        return line

    def read(self, count):
        if self.pos == len(self.buf):
            self._fill()
        chunk = bytes(self.buf[self.pos:self.pos + count])
        self.pos += len(chunk)
        return chunk


class ReadAhead(Input):
    """Input that a thread of its own keeps reading while the worker separates.

    The deck uploads faster than a window is separated, and a plain Input reads only when the worker asks,
    so the pipe (64 KB, about 0.2 s of audio) filled up while a window was separated and the sender stalled
    behind every window (#197). The thread takes what arrives into memory, up to `limit` bytes (about 90 s
    of stereo audio at the default); beyond that it waits, so a slow renderer still pushes back.
    """

    def __init__(self, stream, limit=32 << 20):
        super().__init__(stream)
        self._cond = threading.Condition()
        self._chunks, self._queued, self._eof, self._limit = deque(), 0, False, limit
        threading.Thread(target=self._pump, daemon=True).start()

    def _pump(self):
        try:
            while True:
                chunk = os.read(self.fd, 1 << 20) if self.fd is not None else self.stream.read(1 << 20)
                with self._cond:
                    if not chunk:
                        break
                    self._chunks.append(chunk)
                    self._queued += len(chunk)
                    self._cond.notify_all()
                    while self._queued >= self._limit:
                        self._cond.wait()
        except (OSError, ValueError):
            pass
        with self._cond:
            self._eof = True
            self._cond.notify_all()

    def _fill(self):
        if self.pos:
            del self.buf[:self.pos]
            self.pos = 0
        with self._cond:
            while not self._chunks and not self._eof:
                self._cond.wait()
            if not self._chunks:
                return False
            while self._chunks:
                self.buf += self._chunks.popleft()
            self._queued = 0
            self._cond.notify_all()
        return True

    def waiting(self):
        with self._cond:
            return self.pos < len(self.buf) or bool(self._chunks)


def header_read(stream):
    fields = {}
    used = 0
    while True:
        line = stream.readline(MAX_HEADER + 1)
        if not line:
            if not fields:
                return None
            raise ValueError('truncated header')
        used += len(line)
        if used > MAX_HEADER or not line.endswith(b'\n'):
            raise ValueError('header too large or unterminated')
        line = line.rstrip(b'\r\n')
        if not line:
            return fields
        key, sep, value = line.partition(b'=')
        if not sep or not key or key in fields:
            raise ValueError('invalid or duplicate header field')
        fields[key] = value


def header_write(stream, **fields):
    stream.write(b''.join(str(k).encode() + b'=' + str(v).encode() + b'\n'
                          for k, v in fields.items()) + b'\n')
    stream.flush()


def read_exact(stream, count):
    result = bytearray()
    while len(result) < count:
        chunk = stream.read(count - len(result))
        if not chunk:
            raise ValueError('truncated PCM payload')
        result.extend(chunk)
    return result


class Separator:
    """Streaming WOLA, 2048-point Hann/512 hop; at most 2047 frames latency."""
    size, hop = 2048, 512

    def __init__(self, channels, sample_rate):
        self.channels = channels
        n, h = self.size, self.hop
        self.window = np.hanning(n).astype(np.float32)
        self.pending = np.zeros((channels, n-h), np.float32)
        self.ola = np.zeros((4, channels, n), np.float32)
        self.norm = np.zeros(n, np.float32)
        self.history = np.empty((0, n//2+1), np.float32)
        self.skip = n-h
        self.received = self.returned = 0
        self.finished = False
        self.workers = int(os.environ.get('STEMS_WORKERS', '4'))
        f = np.fft.rfftfreq(n, 1/sample_rate)
        self.low = (1 / (1 + (f/220)**6)).astype(np.float32)
        self.vocal_band = ((1/(1+(180/np.maximum(f, 1))**6)) *
                           (1/(1+(f/5000)**6))).astype(np.float32)

    def _harmonic(self, mag):
        """Median over each frame's last HISTORY magnitudes, as one streaming deque would."""
        hist = np.concatenate((self.history, mag))
        start = len(self.history)
        out = np.empty_like(mag)
        early = max(0, min(len(mag), HISTORY - 1 - start))
        for i in range(early):  # only the first frames of a session
            out[i] = np.median(hist[max(0, start+i+1-HISTORY):start+i+1], axis=0)
        if early < len(mag):
            # One 1-D median over every bin's history laid end to end: scipy's 1-D
            # path is far faster than np.median over windows or an n-D filter.
            # origin ends each window at its own frame; the outputs kept never
            # reach into the neighbouring bin.
            seg = np.ascontiguousarray(hist[start+early+1-HISTORY:].T)
            flat = median_filter(seg.ravel(), size=HISTORY, origin=HISTORY//2, mode='nearest')
            out[early:] = flat.reshape(seg.shape)[:, HISTORY-1:].T
        self.history = hist[-HISTORY:]
        return out

    def _process(self, x):
        self.pending = np.concatenate((self.pending, x), axis=1)
        n, h = self.size, self.hop
        count = (self.pending.shape[1] - n) // h + 1 if self.pending.shape[1] >= n else 0
        if not count:
            return np.empty((4, self.channels, 0), np.float32)
        # Every complete window at once: (channels, frames, n).
        frames = sliding_window_view(self.pending, n, axis=1)[:, :count*h:h]
        z = rfft(frames*self.window, workers=self.workers)
        mag = np.mean(abs(z), axis=0)
        harmonic = self._harmonic(mag)
        # Each frame's median across frequency, as one 1-D pass: 15 edge copies on
        # both sides of every row are exactly mode='nearest' for a 31-bin window.
        padded = np.pad(mag, ((0, 0), (15, 15)), mode='edge')
        percussive = median_filter(padded.ravel(), size=31, mode='nearest').reshape(padded.shape)[:, 15:-15]
        p_mask = percussive**2 / (harmonic**2 + percussive**2 + 1e-20)
        h_mask = 1-p_mask
        bass_mask = h_mask*self.low
        if self.channels == 2:
            # Mid/side coherence favors centered material; this also leaks
            # centered instruments and cannot identify a singer semantically.
            mid = abs((z[0]+z[1])*0.5)
            side = abs((z[0]-z[1])*0.5)
            center = np.clip((mid-side)/(mid+side+1e-10), 0, 1)
        else:
            center = np.ones_like(mag)
        vocal_mask = h_mask*(1-self.low)*self.vocal_band*center*0.8
        melody_mask = 1-p_mask-bass_mask-vocal_mask
        # Canonical worker order; native output mapping is documented in PROTOCOL.md.
        masks = np.stack((vocal_mask, bass_mask, p_mask, melody_mask))
        waves = irfft(masks[:, None]*z[None], n=n, workers=self.workers)*self.window
        pieces = []
        for i in range(count):
            self.ola += waves[:, :, i]
            self.norm += self.window**2
            out = self.ola[:, :, :h] / np.maximum(self.norm[:h], 1e-12)
            self.ola[:, :, :-h] = self.ola[:, :, h:]
            self.ola[:, :, -h:] = 0
            self.norm[:-h] = self.norm[h:]
            self.norm[-h:] = 0
            if self.skip:
                take = min(self.skip, h)
                out = out[:, :, take:]
                self.skip -= take
            if out.shape[-1]:
                pieces.append(out.copy())
        self.pending = self.pending[:, count*h:]
        if not pieces:
            return np.empty((4, self.channels, 0), np.float32)
        return np.concatenate(pieces, axis=2).astype(np.float32)

    def feed(self, x):
        if self.finished:
            raise ValueError('PCM after drain')
        if not np.isfinite(x).all():
            raise ValueError('non-finite PCM')
        self.received += x.shape[1]
        out = self._process(x)
        self.returned += out.shape[-1]
        return out

    def drain(self):
        if self.finished:
            return np.empty((4, self.channels, 0), np.float32)
        left = self.received-self.returned
        out = self._process(np.zeros((self.channels, self.size+self.hop), np.float32))
        out = out[:, :, :left]
        self.returned += out.shape[-1]
        self.finished = True
        if self.returned != self.received:
            raise ValueError('drain frame accounting mismatch')
        return out


# Aligned to htdemucs's native 7.8 s segment so single-segment chunks avoid
# apply_model(split=True) double-splitting (1.73x wasted compute on 10 s chunks).
CHUNK, OVERLAP = 7.8, 0.75  # seconds: htdemucs window and crossfade


def demucs_mlx_available():
    return sys.platform == 'darwin' and all(importlib.util.find_spec(m) for m in ('demucs_mlx', 'mlx'))


def torch_demucs_available():
    return all(importlib.util.find_spec(m) for m in ('torch', 'demucs', 'julius'))


def demucs_available():
    return demucs_mlx_available() or torch_demucs_available()


def torch_cuda_indexes(compute_caps):
    """PyTorch wheel indexes to try, in order, for this machine's NVIDIA GPUs, from
    `nvidia-smi --query-gpu=compute_cap --format=csv,noheader` ("12.0" per GPU).
    Blackwell and newer (10.0 and up, an RTX 50 series is 12.0) run only on CUDA
    12.8 builds; older cards keep the 12.6 build, then 12.4. A driver too old to
    report the capability belongs to an older card."""
    majors = []
    for word in str(compute_caps or '').replace(',', ' ').split():
        try:
            majors.append(int(float(word)))
        except ValueError:
            pass
    return ['cu128'] if majors and max(majors) >= 10 else ['cu126', 'cu124']


def cuda_check():
    """'ok' when PyTorch runs a CUDA op here, else why not, in one line. A build
    for an older CUDA can report the device and still have no kernel for it."""
    try:
        import torch
    except ImportError:
        return 'PyTorch is not installed'
    if not torch.version.cuda:
        return 'PyTorch %s is a CPU-only build' % torch.__version__
    if not torch.cuda.is_available():
        return 'PyTorch %s (CUDA %s) finds no usable CUDA device' % (torch.__version__, torch.version.cuda)
    try:
        (torch.ones(1, device='cuda') + 1).item()
    except Exception as exc:
        # The GPU's capability, when a broken CUDA context still answers.
        try:
            gpu = ' (sm_%d%d)' % torch.cuda.get_device_capability(0)
        except Exception:
            gpu = ''
        return 'PyTorch %s (CUDA %s) cannot run on this GPU%s: %s' % (
            torch.__version__, torch.version.cuda, gpu, (str(exc).splitlines() or [''])[0])
    return 'ok'


def resolve_backend(name):
    """auto|hpss|demucs|htdemucs -> hpss or htdemucs."""
    if name == 'hpss' or (name == 'auto' and not demucs_available()):
        return 'hpss'
    if not demucs_available():
        raise ValueError('the demucs backend needs: pip install demucs')
    return 'htdemucs'


_model = None


def _env_float(name, default, minimum, maximum):
    try:
        value = float(os.environ.get(name, default))
    except (TypeError, ValueError):
        value = default
    return min(maximum, max(minimum, value))


def _env_int(name, default, minimum, maximum):
    try:
        value = int(os.environ.get(name, default))
    except (TypeError, ValueError):
        value = default
    return min(maximum, max(minimum, value))


def _cpu_thread_default():
    try:
        available = len(os.sched_getaffinity(0))
    except (AttributeError, OSError):
        available = os.cpu_count() or 1
    return min(8, max(1, available))


def _omp_thread_default():
    raw = os.environ.get('OMP_NUM_THREADS', '')
    try:
        return int(raw.split(',', 1)[0].strip())
    except (TypeError, ValueError):
        return _cpu_thread_default()


def configure_torch_threads(torch):
    stems_threads = os.environ.get('STEMS_TORCH_THREADS')
    if stems_threads is not None and stems_threads.strip():
        default = _omp_thread_default() if 'OMP_NUM_THREADS' in os.environ else _cpu_thread_default()
        torch.set_num_threads(_env_int('STEMS_TORCH_THREADS', default, 1, 128))
    elif 'OMP_NUM_THREADS' in os.environ:
        threads = min(128, max(1, _omp_thread_default()))
        torch.set_num_threads(threads)
    interop = _env_int('STEMS_TORCH_INTEROP_THREADS', 0, 0, 128)
    if interop:
        try:
            torch.set_num_interop_threads(interop)
        except RuntimeError:
            pass


def pick_device(torch, need=2 << 30):
    """#197 round 3: a CUDA card only when it has the memory for htdemucs (it has its own); Apple's GPU shares the
    computer's memory, which enginex-stemsd checked before the render started; else the CPU."""
    if torch.cuda.is_available():
        try:
            free = torch.cuda.mem_get_info()[0]
        except Exception:
            free = need
        if free >= need:
            return 'cuda'
        print('htdemucs on the CPU: the GPU has %.1f GB free' % (free / 2**30), file=sys.stderr)
    if torch.backends.mps.is_available():
        return 'mps'
    return 'cpu'


def peak_memory():
    """The worker's peak memory for the timing line: resident, and Metal's on Apple's GPU."""
    try:
        import resource
    except ImportError:  # Windows
        return ''
    rss = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss * (1 if sys.platform == 'darwin' else 1024)
    mps = 0
    if getattr(load_demucs, 'device', '') == 'mps':
        try:  # Metal keeps its cache for the whole render, so at the end this is its peak
            import torch
            mps = torch.mps.driver_allocated_memory()
        except Exception:
            mps = 0
    return ', peak memory %.1f GB%s' % (rss / 2**30, ', mps %.1f GB' % (mps / 2**30) if mps else '')


def cached_htdemucs(get_model):
    """#197 round 3: htdemucs from the local Hugging Face cache without asking the hub (demucs 4.1 fetches its
    weights there; every render used to ask online and log an unauthenticated-request warning). A missing or
    partial cache, or an older demucs without the hub, loads as before."""
    try:
        from huggingface_hub import constants
    except ImportError:
        return get_model('htdemucs')
    online = constants.HF_HUB_OFFLINE
    constants.HF_HUB_OFFLINE = True
    try:
        return get_model('htdemucs')
    except Exception:
        pass
    finally:
        constants.HF_HUB_OFFLINE = online
    return get_model('htdemucs')


def model_segment(model):
    """Native segment length in seconds for an htdemucs model or BagOfModels."""
    seg = getattr(model, 'segment', None)
    if seg is None:
        models = getattr(model, 'models', None)
        if models:
            seg = getattr(models[0], 'segment', None)
    try:
        seg = float(seg)
    except (TypeError, ValueError):
        return CHUNK
    return seg if seg > 0 else CHUNK


def _resample_np(x, src_rate, dst_rate):
    """Resample (..., n) float32 NumPy audio without requiring PyTorch."""
    src_rate, dst_rate = int(round(src_rate)), int(round(dst_rate))
    if src_rate == dst_rate:
        return x
    from scipy.signal import resample_poly
    g = math.gcd(src_rate, dst_rate)
    return resample_poly(x, dst_rate // g, src_rate // g, axis=-1).astype(np.float32, copy=False)


def load_demucs_mlx():
    """Pure open-source Apple Silicon MLX htdemucs separator (demucs-mlx)."""
    global _model
    from demucs_mlx.api import Separator as MLXSeparator
    demucs_overlap = _env_float('STEMS_DEMUCS_OVERLAP', 0.25, 0.0, 0.5)
    demucs_shifts = _env_int('STEMS_DEMUCS_SHIFTS', 1, 1, 5)
    if _model is None or not isinstance(_model, MLXSeparator):
        _model = MLXSeparator(model='htdemucs', shifts=demucs_shifts,
                              overlap=demucs_overlap, split=False, progress=False)
    sep = _model
    load_demucs.device = 'mlx'
    seg_samples = int(round(model_segment(sep.model) * sep.samplerate))

    def separate(x, rate):
        channels, n = x.shape
        mix = np.ascontiguousarray(x, dtype=np.float32)
        if channels == 1:
            mix = np.repeat(mix, 2, axis=0)
        rate = int(round(rate))
        if rate != sep.samplerate:
            mix = _resample_np(mix, rate, sep.samplerate)
        use_split = mix.shape[-1] > seg_samples
        if sep.split != use_split:
            sep.update_parameter(split=use_split)
        _, stems = sep.separate_tensor(mix)
        y = np.stack([np.asarray(stems[s], dtype=np.float32) for s in ('vocals', 'bass', 'drums')])
        if rate != sep.samplerate:
            y = _resample_np(y, sep.samplerate, rate)
        y = y[..., :n]
        if y.shape[-1] < n:
            y = np.pad(y, ((0, 0), (0, 0), (0, n - y.shape[-1])))
        if channels == 1:
            y = y.mean(axis=1, keepdims=True)
        return np.concatenate((y, (x - y.sum(axis=0))[None]))

    return separate


def _use_cuda_fp16(torch, device):
    if device != 'cuda':
        return False
    mode = os.environ.get('STEMS_FP16', 'auto').strip().lower()
    if mode in ('0', 'false', 'no', 'off'):
        return False
    if mode in ('1', 'true', 'yes', 'on'):
        return True
    try:
        return torch.cuda.get_device_capability(0)[0] >= 7
    except Exception:
        return False


def load_demucs():
    """Returns separate(x (channels, n) float32, rate) -> (4, channels, n)."""
    global _model
    engine = os.environ.get('STEMS_DEMUCS_ENGINE', 'auto').strip().lower()
    if engine in ('auto', 'mlx') and demucs_mlx_available():
        try:
            return load_demucs_mlx()
        except Exception as exc:
            if engine == 'mlx' or not torch_demucs_available():
                raise
            print('demucs-mlx unavailable, falling back to PyTorch: %s' % exc, file=sys.stderr)
    os.environ.setdefault('PYTORCH_ENABLE_MPS_FALLBACK', '1')
    import torch
    from demucs.apply import apply_model
    from demucs.pretrained import get_model
    from julius import resample_frac
    device = pick_device(torch)
    configure_torch_threads(torch)
    if _model is None:
        _model = cached_htdemucs(get_model).to(device).eval()
    use_fp16 = _use_cuda_fp16(torch, device)
    load_demucs.device = 'cuda-fp16' if use_fp16 else device
    model = _model
    order = [model.sources.index(s) for s in ('vocals', 'bass', 'drums')]
    seg_samples = int(round(model_segment(model) * model.samplerate))
    default_overlap = 0.1 if device == 'cpu' else 0.25
    demucs_overlap = _env_float('STEMS_DEMUCS_OVERLAP', default_overlap, 0.0, 0.5)
    demucs_shifts = _env_int('STEMS_DEMUCS_SHIFTS', 1, 1, 5)

    def separate(x, rate):
        channels, n = x.shape
        mix = torch.from_numpy(np.ascontiguousarray(x))
        if channels == 1:
            mix = mix.repeat(2, 1)
        rate = int(round(rate))
        if rate != model.samplerate:
            mix = resample_frac(mix, rate, model.samplerate)
        mix_len = mix.shape[-1] if hasattr(mix, 'shape') else int(round(n * model.samplerate / rate))
        use_split = mix_len > seg_samples
        with torch.no_grad():
            if use_fp16:
                with torch.amp.autocast('cuda', dtype=torch.float16):
                    y = apply_model(model, mix[None], device=device, split=use_split,
                                    overlap=demucs_overlap, shifts=demucs_shifts,
                                    progress=False)[0][order]
                y = y.float()
            else:
                y = apply_model(model, mix[None], device=device, split=use_split,
                                overlap=demucs_overlap, shifts=demucs_shifts,
                                progress=False)[0][order]
        if rate != model.samplerate:
            y = resample_frac(y, model.samplerate, rate)
        y = y.cpu().numpy().astype(np.float32)[..., :n]
        if device == 'mps' and os.environ.get('STEMS_MPS_EMPTY_CACHE') == '1':
            # #197 round 4: off. Round 3 emptied Metal's cache after every chunk; with it the 8 GB Mac mini stopped
            # for over 30 s a few chunks into two renders in a row, and the deck gave up. Kept only to repeat that test.
            torch.mps.empty_cache()
        y = np.pad(y, ((0, 0), (0, 0), (0, n - y.shape[-1])))
        if channels == 1:
            y = y.mean(axis=1, keepdims=True)
        # Canonical order; melody is the remainder so the stems sum to the input.
        return np.concatenate((y, (x - y.sum(axis=0))[None]))
    return separate


class DemucsSeparator:
    """Chunked neural separation: windows of CHUNK seconds overlap by OVERLAP
    seconds and are crossfaded linearly. Output frame k is always input frame
    k's stems (latency is one window), as the deck's melody rebuild needs."""

    def __init__(self, channels, sample_rate, separate=None, chunk=CHUNK, overlap=OVERLAP):
        self.channels, self.rate = channels, sample_rate
        self.separate = separate or load_demucs()
        chunk = _env_float('STEMS_DEMUCS_CHUNK', chunk, 1.0, 60.0)
        overlap = _env_float('STEMS_DEMUCS_CROSSFADE', overlap, 0.0, chunk / 2)
        self.size = max(2, int(chunk*sample_rate))
        self.overlap = min(int(overlap*sample_rate), self.size//2)
        self.fade = ((np.arange(self.overlap)+0.5)/max(self.overlap, 1)).astype(np.float32)
        self.pending = np.zeros((channels, 0), np.float32)
        self.tail = None
        self.received = self.returned = 0
        self.finished = False

    def _run(self, x):
        y = self.separate(x, self.rate)
        if self.tail is not None:
            o = self.overlap
            y[:, :, :o] = self.tail*(1-self.fade) + y[:, :, :o]*self.fade
        return y

    def feed(self, x):
        if self.finished:
            raise ValueError('PCM after drain')
        if not np.isfinite(x).all():
            raise ValueError('non-finite PCM')
        self.received += x.shape[1]
        self.pending = np.concatenate((self.pending, x), axis=1)
        hop, pieces = self.size - self.overlap, []
        while self.pending.shape[1] >= self.size:
            y = self._run(self.pending[:, :self.size])
            pieces.append(y[:, :, :hop])
            self.tail = y[:, :, hop:]
            self.pending = self.pending[:, hop:]
        out = np.concatenate(pieces, axis=2) if pieces else np.empty((4, self.channels, 0), np.float32)
        self.returned += out.shape[-1]
        return out

    def drain(self):
        if self.finished:
            return np.empty((4, self.channels, 0), np.float32)
        self.finished = True
        left = self.pending.shape[1]
        out = np.empty((4, self.channels, 0), np.float32)
        if left:
            out = self._run(np.pad(self.pending, ((0, 0), (0, self.size-left))))[:, :, :left]
        self.returned += left
        if self.returned != self.received:
            raise ValueError('drain frame accounting mismatch')
        return out


AAC_WINDOW_LEN = 2
AAC_WINDOW_MAX = 15
AAC_ACTIVE_POWER = 3e-5  # 50% safety margin above deck aac.go's 2e-5 threshold


class _ActiveWindowTracker:
    """Tracks the first active 2 s window within [0, 15 s) for aac2 pcm=0 switching.

    Matches internal/stems/aac.go's active() rule with a 1.5x power margin and a 1 s
    post-window safety tail so the deck is guaranteed to find and verify the check window
    before PCM bytes stop. Quiet intros with no active 2 s window in the first 15 s keep
    sending full PCM for the whole track.
    """

    def __init__(self, sample_rate, channels):
        self.rate = max(1, int(round(sample_rate)))
        self.nplanes = 4 * channels
        self.max_frames = AAC_WINDOW_MAX * self.rate
        self.buckets = np.zeros((AAC_WINDOW_MAX, self.nplanes), dtype=np.float64)
        self.frames = 0
        self.checked_sec = 0
        self.win_end = None
        self.pcm_stop = None

    def feed(self, chunk):
        if self.win_end is not None or self.frames >= self.max_frames or chunk.shape[-1] == 0:
            return
        flat = chunk.reshape(self.nplanes, -1)
        pos, total = 0, flat.shape[1]
        while pos < total and self.frames < self.max_frames:
            sec = self.frames // self.rate
            rem = self.rate - (self.frames % self.rate)
            take = min(total - pos, rem, self.max_frames - self.frames)
            seg = flat[:, pos:pos + take]
            self.buckets[sec] += np.sum(seg.astype(np.float64) ** 2, axis=1)
            pos += take
            self.frames += take
            while self.checked_sec + AAC_WINDOW_LEN <= self.frames // self.rate:
                w = self.checked_sec
                power = self.buckets[w:w + AAC_WINDOW_LEN].sum(axis=0)
                if int(np.sum(power > AAC_ACTIVE_POWER * AAC_WINDOW_LEN * self.rate)) >= 2:
                    self.win_end = (w + AAC_WINDOW_LEN) * self.rate
                    self.pcm_stop = (w + AAC_WINDOW_LEN + 1) * self.rate
                    return
                self.checked_sec += 1

    def can_omit_pcm(self, sent_frames, encoder_last_end):
        return (self.pcm_stop is not None and sent_frames >= self.pcm_stop
                and encoder_last_end >= self.win_end)


def _aac_mode():
    val = os.environ.get('ENGINEX_STEMS_AAC', '').strip()
    if val == '2':
        return 2
    if val == '1':
        return 1
    return 0


def engine_encoder(rate, channels):
    """#197: Engine's stems encode on this computer when the deck asked for it (ENGINEX_STEMS_AAC=1|2), else None."""
    if _aac_mode() == 0:
        return None
    try:
        sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
        from engine_aac import EngineEncoder
        encoder = EngineEncoder(rate, channels)
    except Exception as e:  # no PyAV, a mono track, an unknown FFmpeg layout: the deck encodes as before
        print('AAC packets for the deck: off (%s)' % e, file=sys.stderr)
        return None
    print('AAC packets for the deck: on (aac%d)' % _aac_mode(), file=sys.stderr)
    return encoder


def serve(src, dst, backend='hpss'):
    # The original parent treats initReply/ack/feedback/reply as log labels;
    # they are not required keys on the wire.
    header_write(dst, session='FFFFFFFFFFFFFFFF')
    init = header_read(src)
    while init == {}:  # stray blank lines before the init header (#38)
        init = header_read(src)
    if init is None:
        return
    missing = [k.decode() for k in (b'numChannels', b'sampleRate', b'maxBlockSize') if k not in init]
    if missing:
        raise ValueError('init header lacks ' + ', '.join(missing))
    channels = int(init[b'numChannels'])
    sample_rate = float(init[b'sampleRate'])
    max_block = int(init[b'maxBlockSize'])
    if channels not in (1, 2) or not 8000 <= sample_rate <= MAX_RATE:
        raise ValueError('unsupported channel count or sample rate')
    if not 1 <= max_block <= MAX_BLOCK:
        raise ValueError('unsupported block size')
    # #197 round 3: one timing line per render (where the time goes: the deck, the model, separation, encode, send)
    clock = dict.fromkeys(('wait', 'model', 'separate', 'encode', 'send'), 0.0)
    started, received = time.monotonic(), 0

    def timed(part, fn, *args):
        t = time.monotonic()
        try:
            return fn(*args)
        finally:
            clock[part] += time.monotonic() - t

    if backend == 'htdemucs':
        separator = timed('model', DemucsSeparator, channels, sample_rate)
        device = getattr(load_demucs, 'device', '?')
    else:
        separator, device = Separator(channels, sample_rate), 'hpss'
    queued = np.empty((4, channels, 0), np.float32)
    aac_mode = _aac_mode()
    encoder = engine_encoder(sample_rate, channels)
    header_write(dst, preparing='ready')
    header_write(dst, preparing='ready', numReturnChannels=channels*4)
    lock = threading.Lock()  # the stems replies and the encoder's records share dst

    flushing = [True]  # the encoder thread flushes its own records; inline, reply() flushes once per reply
    encoder_last_end = [-1024]

    def record(message):
        # #197: one Engine-encoder message for the deck (engine_aac.py); enginex-stemsd passes it on beside the stems
        with lock:
            if len(message) >= 24 and message[0] == ord('P'):
                pts, dur = struct.unpack_from('<qq', message, 8)
                encoder_last_end[0] = pts + dur
            header_write(dst, aac=len(message))
            dst.write(message)
            if flushing[0]:
                dst.flush()

    if encoder:
        record(encoder.session())  # before the first stems: the deck knows at once that packets will come

    def encode(chunk):
        """Engine's encode of one reply's stems (chunk None: the tail and the end message)."""
        nonlocal encoder
        if encoder is None:
            return
        t = time.monotonic()
        try:
            for m in (encoder.finish() if chunk is None else encoder.encode(chunk)):
                record(m)
        except Exception as e:  # the deck then encodes the rest itself
            print('AAC packets for the deck stopped: %s' % e, file=sys.stderr)
            record(struct.pack('<cBHIQ', b'E', 0, 0, 0, 0))
            encoder = None
        clock['encode'] += time.monotonic() - t

    def write_reply_bytes(chunk, omit_pcm):
        t = time.monotonic()
        with lock:
            if omit_pcm:
                header_write(dst, returnFrames=chunk.shape[-1], pcm=0)
            else:
                header_write(dst, returnFrames=chunk.shape[-1])
                dst.write(chunk.astype('<f4', copy=False).tobytes(order='C'))
            if flushing[0]:
                dst.flush()
        clock['send'] += time.monotonic() - t

    # On GPUs (cuda/mps/mlx), GPU inference and C PyAV encoding overlap across threads;
    # on CPU-only hosts inline stays the default unless STEMS_ENCODE_THREAD is set explicitly.
    jobs = queue.Queue(maxsize=256)

    def encoding():
        while True:
            item = jobs.get()
            try:
                if item is None:
                    encode(None)
                    return
                mode, chunk = item
                if mode == 'zero':
                    write_reply_bytes(chunk, False)
                    continue
                encode(chunk)
                if mode == 'nopcm':
                    write_reply_bytes(chunk, encoder is not None)
            finally:
                jobs.task_done()

    env_thread = os.environ.get('STEMS_ENCODE_THREAD')
    if env_thread is not None and env_thread.strip():
        threaded = encoder is not None and env_thread.strip() == '1'
    else:
        threaded = encoder is not None and backend == 'htdemucs' and device not in ('cpu', 'hpss')
    encoder_thread = threading.Thread(target=encoding, daemon=True) if threaded else None
    if encoder_thread:
        encoder_thread.start()
    flushing[0] = threaded

    win_tracker = _ActiveWindowTracker(sample_rate, channels) if (aac_mode == 2 and encoder is not None) else None
    sent_frames = 0
    pcm_omitted = False
    pcm_omitted_at = None

    def reply(frames):
        nonlocal queued, sent_frames, pcm_omitted, pcm_omitted_at
        chunk = queued[:, :, :frames]
        queued = queued[:, :, frames:]
        n = chunk.shape[-1]
        if n == 0:
            if pcm_omitted and encoder_thread and encoder_thread.is_alive():
                jobs.put(('zero', chunk))
                return
            write_reply_bytes(chunk, False)
            if not encoder_thread:
                t = time.monotonic()
                dst.flush()
                clock['send'] += time.monotonic() - t
            return
        if win_tracker is not None and not pcm_omitted and win_tracker.pcm_stop is not None and sent_frames >= win_tracker.pcm_stop:
            if encoder_thread:
                jobs.join()  # flush check-window AAC packets before switching to pcm=0
            with lock:
                last_end = encoder_last_end[0]
            if encoder is not None and win_tracker.can_omit_pcm(sent_frames, last_end):
                pcm_omitted = True
                pcm_omitted_at = sent_frames / sample_rate
        if pcm_omitted:
            if encoder_thread:
                jobs.put(('nopcm', chunk))
            else:
                encode(chunk)
                write_reply_bytes(chunk, encoder is not None)
                t = time.monotonic()
                dst.flush()
                clock['send'] += time.monotonic() - t
            sent_frames += n
            return
        if win_tracker is not None and not pcm_omitted:
            win_tracker.feed(chunk)
        write_reply_bytes(chunk, False)
        if encoder:
            if encoder_thread:
                jobs.put(('pcm', chunk))
            else:
                encode(chunk)
        if not encoder_thread:
            # #197 round 4: as in round 2, the stems and their packets leave together, in one flush per reply (round
            # 3 flushed the stems first and then every packet on its own)
            t = time.monotonic()
            dst.flush()
            clock['send'] += time.monotonic() - t
        sent_frames += n

    fields = timed('wait', header_read, src)
    while fields is not None:
        # Blocks already waiting (a pipelining client sends ahead) are separated
        # together; each still gets its own reply. A client that waits for every
        # reply leaves nothing waiting, so it is served block by block.
        blocks, pcm = 0, []
        while True:
            action = fields.get(b'action')
            if action == b'done':
                break
            if action != b'block':
                raise ValueError('unsupported action')
            count = int(fields[b'numSamples'])
            if not 0 <= count <= max_block:
                raise ValueError('invalid PCM frame count')
            if count:
                raw = timed('wait', read_exact, src, count*channels*4)
                pcm.append(np.frombuffer(raw, dtype='<f4').reshape(channels, count))
                received += count
            blocks += 1
            if blocks >= BATCH or not src.waiting():
                fields = {}
                break
            fields = timed('wait', header_read, src)
            if fields is None:
                break
        if pcm:
            queued = np.concatenate((queued, timed('separate', separator.feed, np.concatenate(pcm, axis=1))), axis=2)
        for _ in range(blocks):
            reply(max_block)
        if fields is not None and fields.get(b'action') == b'done':
            queued = np.concatenate((queued, timed('separate', separator.drain)), axis=2)
            while queued.shape[-1]:
                reply(max_block)
            if encoder_thread:
                jobs.put(None)  # the tail and the end message, after every packet
                encoder_thread.join()
            else:
                encode(None)
            reply(0)
            pcm_note = ', aac2 pcm=off after %.1fs' % pcm_omitted_at if pcm_omitted_at is not None else ''
            print('render: %.1f s of audio in %.1f s: waiting for the deck %.1f s, model %.1f s, separate %.1f s, '
                  'encode %.1f s%s, send %.1f s (%s%s)%s'
                  % (received / sample_rate, time.monotonic() - started, clock['wait'], clock['model'],
                     clock['separate'], clock['encode'], ' (beside the separation)' if encoder_thread else '',
                     clock['send'], device, pcm_note, peak_memory()), file=sys.stderr)
            return
        if fields is not None:
            fields = timed('wait', header_read, src)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('-s', action='store_true')
    parser.add_argument('-hv')
    parser.add_argument('-pv')
    parser.add_argument('--backend', default=os.environ.get('ENGINEX_STEMS_BACKEND', 'hpss'),
                        choices=('auto', 'hpss', 'demucs', 'htdemucs'))
    parser.add_argument('--print-backend', action='store_true', help='print hpss or htdemucs and exit')
    parser.add_argument('--torch-index', metavar='CAPS',
                        help="print the PyTorch CUDA wheel indexes for nvidia-smi's compute_cap output and exit")
    parser.add_argument('--cuda-check', action='store_true',
                        help="print 'ok' or, in one line, why PyTorch cannot use CUDA; exit 0")
    args = parser.parse_args()
    if args.torch_index is not None:
        print(' '.join(torch_cuda_indexes(args.torch_index)))
        return 0
    if args.cuda_check:
        try:
            print(cuda_check())
        except Exception as exc:
            print('the CUDA check failed: %s' % (str(exc).splitlines() or [''])[0])
        return 0
    try:
        backend = resolve_backend(args.backend)
        if args.print_backend:
            print(backend)
            return 0
        serve(ReadAhead(sys.stdin.buffer), sys.stdout.buffer, backend)
    except (ValueError, KeyError, BrokenPipeError, OSError) as exc:
        print('stems worker:', str(exc), file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
