"""Independent Python oracle for tools/ui-mod/phono_output.h (IEC RIAA + HiFiBerry/OxideAV/QA40xPlot checks)."""
import cmath
import math
import random
import re
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
HEADER = (ROOT / "tools" / "ui-mod" / "phono_output.h").read_text(encoding="utf-8")


def parse_coeffs():
    rows = {}
    pat = re.compile(
        r"\{(\d+)u,\s*([+-]?[0-9.eE+-]+),\s*([+-]?[0-9.eE+-]+),\s*([+-]?[0-9.eE+-]+),\s*"
        r"([+-]?[0-9.eE+-]+),\s*([+-]?[0-9.eE+-]+),\s*([+-]?[0-9.eE+-]+),\s*([+-]?[0-9.eE+-]+),\s*([01])\}"
    )
    for m in pat.finditer(HEADER):
        fs = int(m.group(1))
        rows[fs] = tuple(float(m.group(i)) for i in range(2, 9)) + (int(m.group(9)),)
    return rows


def h_riaa_iec(f):
    t1, t2, t3 = 3180e-6, 318e-6, 75e-6
    w0 = 2.0 * math.pi * 1000.0
    g0 = abs((1 + 1j * w0 * t1) * (1 + 1j * w0 * t3) / (1 + 1j * w0 * t2))
    s = 1j * 2.0 * math.pi * f
    return g0 * (1.0 + s * t2) / ((1.0 + s * t1) * (1.0 + s * t3))


def h_biquad(b0, b1, b2, a1, a2, f, fs):
    zi = cmath.exp(-1j * 2.0 * math.pi * f / fs)
    return (b0 + b1 * zi + b2 * zi * zi) / (1.0 + a1 * zi + a2 * zi * zi)


class PhonoResponseOracleTest(unittest.TestCase):
    def test_poles_strictly_stable_and_inverse_riaa_accuracy(self):
        rows = parse_coeffs()
        self.assertEqual(set(rows.keys()), {96000, 88200, 48000, 44100})
        freqs = [20.0 * (20000.0 / 20.0) ** (i / 199.0) for i in range(200)]

        for fs, (b0, b1, b2, a1, a2, s2_b1, s2_a1, has_s2) in rows.items():
            disc = a1 * a1 - 4.0 * a2
            self.assertGreaterEqual(disc, 0.0, fs)
            r1 = 0.5 * (-a1 + math.sqrt(disc))
            r2 = 0.5 * (-a1 - math.sqrt(disc))
            self.assertLess(abs(r1), 0.997, (fs, r1))
            self.assertLess(abs(r2), 0.997, (fs, r2))
            if has_s2:
                self.assertLess(abs(s2_a1), 0.997, (fs, s2_a1))

            errs = []
            for f in freqs:
                h_dig = h_biquad(b0, b1, b2, a1, a2, f, fs)
                if has_s2:
                    h_dig *= h_biquad(1.0, s2_b1, 0.0, s2_a1, 0.0, f, fs)
                h_tot = h_dig * h_riaa_iec(f)
                errs.append(abs(20.0 * math.log10(abs(h_tot))))
            self.assertLessEqual(max(errs), 0.02, (fs, max(errs)))

    def test_hifiberry_decode_oracle(self):
        b0, b1, b2, a1, a2, s2_b1, s2_a1, has_s2 = parse_coeffs()[96000]
        self.assertEqual(has_s2, 0)
        freqs = [20.0 * (20000.0 / 20.0) ** (i / 199.0) for i in range(200)]

        # Independent HiFiBerry-style digital playback RIAA at 96 kHz
        t1, t2, t3 = 3180e-6, 318e-6, 75e-6
        p1, p2 = math.exp(-1.0 / (t1 * 96000.0)), math.exp(-1.0 / (t3 * 96000.0))
        z1, z2 = math.exp(-1.0 / (t2 * 96000.0)), -0.113799717446
        g_dec = 1.0 / abs(h_biquad(1.0, -(z1 + z2), z1 * z2, -(p1 + p2), p1 * p2, 1000.0, 96000.0))

        max_oxide_cascade = 0.0
        for f in freqs:
            h_inv = h_biquad(b0, b1, b2, a1, a2, f, 96000.0)
            h_dec = g_dec * h_biquad(1.0, -(z1 + z2), z1 * z2, -(p1 + p2), p1 * p2, f, 96000.0)
            max_oxide_cascade = max(max_oxide_cascade, abs(20.0 * math.log10(abs(h_inv * h_dec))))
        self.assertLessEqual(max_oxide_cascade, 0.02)

    def test_qa40xplot_tpdf_thdn_and_calibration(self):
        b0, b1, b2, a1, a2, _, _, _ = parse_coeffs()[96000]
        rng = random.Random(12345)
        n_fft = 4096
        warmup = 4096
        k_bin = 43  # ~1007.8 Hz at 96 kHz
        w = 2.0 * math.pi * k_bin / n_fft

        for gain, want_db in [(0.0010, -60.0), (0.0025, -52.0412), (0.0050, -46.0206), (0.0100, -40.0)]:
            z1 = z2 = 0.0
            samples = []
            for n in range(warmup + n_fft):
                x = 0.999 * math.sin(w * n)
                y = b0 * x + z1
                z1 = b1 * x - a1 * y + z2
                z2 = b2 * x - a2 * y
                tpdf = rng.random() - rng.random()
                scaled = max(-8388608.0, min(8388607.0, y * gain * 8388608.0 + tpdf))
                q24 = int(math.floor(scaled + 0.5)) if scaled >= 0 else -int(math.floor(-scaled + 0.5))
                s32 = ((q24 & 0xFFFFFF) << 8) | 1
                if s32 >= 0x80000000:
                    s32 -= 0x100000000
                if n >= warmup:
                    samples.append(s32 / 2147483648.0)
            mean = sum(samples) / n_fft
            samples = [s - mean for s in samples]
            tot_p = sum(s * s for s in samples) / n_fft
            re = sum(s * math.cos(w * i) for i, s in enumerate(samples))
            im = sum(-s * math.sin(w * i) for i, s in enumerate(samples))
            fund_p = 2.0 * (re * re + im * im) / (n_fft * n_fft)
            noise_p = max(0.0, tot_p - fund_p)
            thdn_pct = 100.0 * math.sqrt(noise_p / fund_p)
            level_db = 10.0 * math.log10(fund_p / (0.5 * 0.999 * 0.999))
            self.assertLess(thdn_pct, 0.01, (gain, thdn_pct))
            self.assertLessEqual(abs(level_db - want_db), 0.05, (gain, level_db, want_db))


if __name__ == "__main__":
    unittest.main()
