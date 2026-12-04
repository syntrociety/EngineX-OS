"""Engine's stems encode, done on the computer (#197).

Engine's stems writer (RenderStemsJob on the deck) AAC-encodes the 8 planes the deck hands it with FFmpeg 4.4's
native "aac" encoder: octagonal layout, 640 kb/s, FFmpeg 4.4's default options. On a deck that encode is most of
each block's time. When the deck asks for it (enginex-stemsd sets ENGINEX_STEMS_AAC=1), the worker encodes the
same planes itself and sends the packets; the deck's hook hands them to Engine's writer only after Engine's own
decoder has checked them, and Engine still muxes, encrypts and stores the file. Anything this module cannot do
exactly (no PyAV, an encoder whose channel layout it does not know, a mono track) leaves the deck on its own encoder.

Messages (little-endian), one per record; the deck child forwards them unchanged (tools/ui-mod/stems_encode.h):
  'S' version 1: rate, channels 8, layout 0x737, 640000 b/s, frame 1024, padding 1024, contract "ff44-oct8"
  'P': size, pts (first frame 0, first packet -1024), duration, packet bytes
  'E': ok, frames encoded
A custom worker can use EngineEncoder the same way serve() in worker.py does.
"""
import struct

import numpy as np

LAYOUT = 0x737
BIT_RATE = 640000
FRAME = 1024
CONTRACT = b'ff44-oct8\0\0\0'
# FFmpeg 4.4's defaults, set explicitly: FFmpeg 7.1 and later default aac_coder to twoloop.
ENGINE_OPTIONS = {'aac_coder': 'fast', 'aac_ms': 'auto', 'aac_is': '1', 'aac_pns': '1', 'aac_tns': '1',
                  'aac_ltp': '0', 'aac_pred': '0', 'aac_pce': '0'}
# Encoder input order for each octagonal PCE FFmpeg writes, so that Engine's 4.4 decoder, which reads the packets
# with Engine's own PCE, gets the planes back in Engine's order (measured with tones through Engine's decoder).
# Key: the PCE's elements as (position F/S/B, is_cpe, tag).
PCE_ORDERS = {
    (('F', 1, 0), ('F', 0, 0), ('S', 1, 1), ('B', 1, 2), ('B', 0, 1)): (0, 1, 2, 3, 4, 5, 6, 7),  # FFmpeg 4.4 (Engine)
    (('F', 0, 0), ('F', 1, 0), ('B', 1, 1), ('B', 1, 2), ('B', 0, 1)): (0, 1, 2, 5, 6, 7, 3, 4),  # FFmpeg 8.0 (PyAV 19)
}
PACK_SCALE = 16384  # the deck's int16 scale for the three stems it receives (internal/stems/pack.go)


def pce_elements(extradata):
    """The program config element of an AAC-LC AudioSpecificConfig with channel configuration 0, as
    ((position, is_cpe, tag), ...) for front, side and back elements; None for anything else."""
    bits = ''.join(f'{b:08b}' for b in extradata)
    at = 0

    def get(n):
        nonlocal at
        if at + n > len(bits):
            raise ValueError
        v = int(bits[at:at + n], 2)
        at += n
        return v
    try:
        if get(5) != 2:
            return None
        sfi = get(4)
        if get(4) != 0 or get(3) != 0:
            return None
        get(4)  # element instance tag
        if get(2) != 1 or get(4) != sfi:
            return None
        nf, ns, nb, nl, na, nc = get(4), get(4), get(4), get(2), get(3), get(4)
        if nl or na or nc or get(1) or get(1) or get(1):
            return None
        out = []
        for pos, n in (('F', nf), ('S', ns), ('B', nb)):
            for _ in range(n):
                cpe = get(1)
                out.append((pos, cpe, get(4)))
        return tuple(out)
    except ValueError:
        return None


def deck_planes(stems):
    """The 8 planes the deck will hand Engine for these stems (4, 2, n): vocals, bass and drums travel as int16 at
    PACK_SCALE (half away from zero, clamped) and melody is rebuilt as the input minus those three. Frame-major is
    not needed here: returns (8, n) float32."""
    s = np.asarray(stems, np.float32)
    q = np.clip(np.where(s[:3] >= 0, np.floor(s[:3] * PACK_SCALE + 0.5), np.ceil(s[:3] * PACK_SCALE - 0.5)),
                -32768, 32767).astype(np.float32) / PACK_SCALE
    melody = s[3] + (s[:3] - q).sum(axis=0)
    return np.concatenate((q, melody[None])).reshape(8, -1).astype(np.float32)


class EngineEncoder:
    """Encodes stereo stems exactly as Engine's stems writer would. Raises RuntimeError when it cannot."""

    def __init__(self, rate, channels):
        if channels != 2:
            raise RuntimeError('only stereo tracks')
        try:
            import av
        except ImportError as e:
            raise RuntimeError('PyAV (pip install av) is not installed') from e
        from fractions import Fraction
        self.av, self.rate = av, int(rate)
        if self.rate != rate:
            raise RuntimeError('fractional sample rate')
        ctx = av.CodecContext.create('aac', 'w')
        ctx.sample_rate = self.rate
        ctx.layout = 'octagonal'
        ctx.format = 'fltp'
        ctx.bit_rate = BIT_RATE
        ctx.time_base = Fraction(1, self.rate)
        ctx.flags |= av.codec.context.Flags.global_header
        ctx.options = dict(ENGINE_OPTIONS)
        ctx.open()
        if ctx.frame_size != FRAME:
            raise RuntimeError('encoder frame size %d' % ctx.frame_size)
        order = PCE_ORDERS.get(pce_elements(bytes(ctx.extradata)))
        if order is None:
            raise RuntimeError('unknown AAC channel layout from FFmpeg %s' % (av.library_versions.get('libavcodec'),))
        self.ctx, self.order = ctx, list(order)
        # PyAV's AudioFrame.planes cannot hold 8 planar channels: packed frames go through its resampler, which
        # here only converts the sample format (same rate and layout).
        self.resampler = av.AudioResampler(format='fltp', layout='octagonal', rate=self.rate)
        self.fraction = Fraction(1, self.rate)
        self.pending = np.zeros((8, 0), np.float32)
        self.frames = 0

    def session(self):
        return struct.pack('<cBH6I12s', b'S', 1, 0, self.rate, 8, LAYOUT, BIT_RATE, FRAME, FRAME, CONTRACT)

    def _packets(self, frame):
        out = []
        for p in self.ctx.encode(frame):
            data = bytes(p)
            out.append(struct.pack('<cBHIqq', b'P', 0, 0, len(data), p.pts, p.duration) + data)
        return out

    def _encode(self, planes):
        f = self.av.AudioFrame.from_ndarray(np.ascontiguousarray(planes[self.order].T).reshape(1, -1), format='flt',
                                            layout='octagonal')
        f.sample_rate = self.rate
        out = []
        for g in self.resampler.resample(f):
            g.pts = self.frames
            g.time_base = self.fraction
            self.frames += g.samples
            out += self._packets(g)
        return out

    def encode(self, stems):
        """Packets for the next frames of stems (4, 2, n) as the deck returns them to Engine, in order. Engine's
        writer cuts its input into 1024-frame frames from the first frame on; so does this."""
        self.pending = np.concatenate((self.pending, deck_planes(stems)), axis=1)
        out = []
        while self.pending.shape[1] >= FRAME:
            out += self._encode(self.pending[:, :FRAME])
            self.pending = self.pending[:, FRAME:]
        return out

    def finish(self, ok=True):
        """The last (short) frame, the encoder's tail, and the end message."""
        out = self._encode(self.pending) if self.pending.shape[1] else []
        self.pending = self.pending[:, :0]
        out += self._packets(None)
        out.append(struct.pack('<cBHIQ', b'E', 1 if ok else 0, 0, 0, self.frames))
        return out
