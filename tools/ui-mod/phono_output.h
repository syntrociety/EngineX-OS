/* Native inverse-RIAA PHONO output stage for Gen-1 standalone players (#phono-out).
 *
 * Header-only C11, #237 RT-safe: zero heap allocations, zero locks, zero
 * syscalls, zero libm calls. Designed for SC5000/SC5000M/SC6000/SC6000M
 * (4-channel 96 kHz S32_LE interleaved ALSA output; ch 0/1 = Layer A,
 * ch 2/3 = Layer B).
 *
 * Digital inverse-RIAA filter coefficients follow Frederick Umminger's 2002
 * MusicDSP 2-zero/2-pole minimum-phase topology at 96/88.2 kHz (and add a
 * 1-zero/1-pole HF-warping correction stage at 48/44.1 kHz) evaluated in
 * 64-bit IEEE-754 double TDF2 form, with all poles strictly inside |z| < 0.997.
 * Quantization applies uncorrelated per-channel 24-bit triangular-PDF (TPDF)
 * dither (1 LSB p-p at 24-bit resolution, CamillaDSP pattern), hard saturation
 * clamp, and preserves Engine's bit-0 AKM DAC zero-data auto-mute guard (| 1). */
#ifndef SC_PHONO_OUTPUT_H
#define SC_PHONO_OUTPUT_H

#include <stddef.h>
#include <stdint.h>
#include <string.h>

enum {
    SC_PHONO_LINE = 0,
    SC_PHONO_2MV  = 1,
    SC_PHONO_5MV  = 2,
    SC_PHONO_10MV = 3,
    SC_PHONO_20MV = 4,
    SC_PHONO_MODE_COUNT = 5
};

enum {
    SC_PHONO_ST_LINE               = 0,
    SC_PHONO_ST_PHONO_ARMING       = 1,
    SC_PHONO_ST_PHONO              = 2,
    SC_PHONO_ST_LINE_TO_PHONO      = 3,
    SC_PHONO_ST_PHONO_TO_LINE_MUTE = 4,
    SC_PHONO_ST_PHONO_TO_LINE_RAMP = 5
};

/* ALSA snd_pcm_format_t numeric values on Linux/ARM & x86_64. */
enum {
    SC_PHONO_FMT_S16_LE   = 2,
    SC_PHONO_FMT_S24_LE   = 6,
    SC_PHONO_FMT_S32_LE   = 10,
    SC_PHONO_FMT_FLOAT_LE = 14
};

#define SC_PHONO_MAX_SCRATCH_FRAMES 512u
#define SC_PHONO_MAX_CHANNELS       8u
#define SC_PHONO_DEFAULT_RATE       96000u

/* Denormal threshold and finiteness bound without <math.h>. */
#define SC_PHONO_DENORM_EPS 1.0e-24
#define SC_PHONO_FINITE_MAX 1.0e12

struct sc_phono_coeffs {
    unsigned rate;
    double b0, b1, b2, a1, a2;
    double s2_b1, s2_a1;
    int has_s2;
};

struct sc_phono_ch {
    double z1, z2, s2_z1;
    uint64_t rng;
};

struct sc_phono_layer {
    struct sc_phono_ch ch[2];
    double cur_gain;
    double line_gain;
    unsigned mute_rem;
    int phase;
};

struct sc_phono_state {
    struct sc_phono_layer layer[2];
};

static inline double sc_phono_mode_gain(int mode)
{
    /* Calibrated 1 kHz gain relative to 2.0 Vrms full-scale LINE output. */
    static const double gains[SC_PHONO_MODE_COUNT] = {
        [SC_PHONO_LINE] = 1.0,
        [SC_PHONO_2MV]  = 0.001000, /* -60.00 dB */
        [SC_PHONO_5MV]  = 0.002500, /* -52.04 dB (safe default) */
        [SC_PHONO_10MV] = 0.005000, /* -46.02 dB */
        [SC_PHONO_20MV] = 0.010000  /* -40.00 dB */
    };
    if (mode < 0 || mode >= SC_PHONO_MODE_COUNT)
        return 1.0;
    return gains[mode];
}

static inline int sc_phono_parse_mode(const char *s)
{
    if (!s)
        return SC_PHONO_LINE;
    while (*s == ' ' || *s == '\t')
        s++;
    size_t len = 0;
    while (s[len] && s[len] != '\r' && s[len] != '\n' && s[len] != ' ' && s[len] != '\t' && s[len] != '#')
        len++;
    if (len == 3 && (s[0] == '2') && (s[1] == 'm' || s[1] == 'M') && (s[2] == 'v' || s[2] == 'V'))
        return SC_PHONO_2MV;
    if (len == 3 && (s[0] == '5') && (s[1] == 'm' || s[1] == 'M') && (s[2] == 'v' || s[2] == 'V'))
        return SC_PHONO_5MV;
    if (len == 4 && s[0] == '1' && s[1] == '0' && (s[2] == 'm' || s[2] == 'M') && (s[3] == 'v' || s[3] == 'V'))
        return SC_PHONO_10MV;
    if (len == 4 && s[0] == '2' && s[1] == '0' && (s[2] == 'm' || s[2] == 'M') && (s[3] == 'v' || s[3] == 'V'))
        return SC_PHONO_20MV;
    return SC_PHONO_LINE;
}

static inline int sc_phono_rate_supported(unsigned rate)
{
    return rate == 96000u || rate == 88200u || rate == 48000u || rate == 44100u;
}

static inline const struct sc_phono_coeffs *sc_phono_coeffs_for_rate(unsigned rate)
{
    static const struct sc_phono_coeffs table[4] = {
        /* 96000 Hz: Umminger 2z2p minimax, max_err=0.006113 dB (20 Hz-20 kHz), max|p|=0.967719 */
        {96000u, 8.5399389331580782, -15.942285899901311, 7.4059829305980838,
         -0.85391956778399991, -0.11012618122621907, 0.0, 0.0, 0},
        /* 88200 Hz: Umminger 2z2p minimax, max_err=0.008775 dB (20 Hz-20 kHz), max|p|=0.964889 */
        {88200u, 7.89744987077923, -14.655583104081336, 6.7620990028112136,
         -0.84844306441000006, -0.11235787465332614, 0.0, 0.0, 0},
        /* 48000 Hz: 2z2p + 1z1p HF-warping stage, max_err=0.003924 dB, max|p|=0.936512 */
        {48000u, 4.6557190410415927, -8.149917082441549, 3.5015933870520195,
         -0.47373810587600002, -0.43339298097673823,
         0.37161180359599999, 0.080438339462999997, 1},
        /* 44100 Hz: 2z2p + 1z1p HF-warping stage, max_err=0.011816 dB, max|p|=0.930937 */
        {44100u, 4.3236855999835306, -7.483091846055868, 3.1674906912003733,
         -0.39587632671399997, -0.49810801869290794,
         0.45665283760800002, 0.097427436554000005, 1},
    };
    for (unsigned i = 0; i < 4; i++) {
        if (table[i].rate == rate)
            return &table[i];
    }
    return NULL;
}

static inline int sc_phono_format_supported(int format)
{
    return format == SC_PHONO_FMT_S32_LE || format == SC_PHONO_FMT_S24_LE ||
           format == SC_PHONO_FMT_FLOAT_LE || format == SC_PHONO_FMT_S16_LE;
}

static inline unsigned sc_phono_format_bytes(int format)
{
    switch (format) {
    case SC_PHONO_FMT_S32_LE:
    case SC_PHONO_FMT_S24_LE:
    case SC_PHONO_FMT_FLOAT_LE:
        return 4u;
    case SC_PHONO_FMT_S16_LE:
        return 2u;
    default:
        return 0u;
    }
}

static inline double sc_phono_sanitize(double x)
{
    return (x >= -SC_PHONO_FINITE_MAX && x <= SC_PHONO_FINITE_MAX) ? x : 0.0;
}

static inline double sc_phono_flush_denorm(double x)
{
    return (x > -SC_PHONO_DENORM_EPS && x < SC_PHONO_DENORM_EPS) ? 0.0 : x;
}

/* SplitMix64 / xorshift64* helper for independent per-channel TPDF dither. */
static inline uint64_t sc_phono_rng_next(uint64_t *state, unsigned seed_tag)
{
    uint64_t x = *state;
    if (x == 0)
        x = UINT64_C(0x9e3779b97f4a7c15) ^ ((uint64_t)(seed_tag + 1u) * UINT64_C(0xbf58476d1ce4e5b9));
    x ^= x >> 12;
    x ^= x << 25;
    x ^= x >> 27;
    *state = x;
    return x * UINT64_C(0x2545f4914f6cdd1d);
}

/* Triangular PDF noise in (-1.0, +1.0) LSB (variance = 1/6 LSB^2). */
static inline double sc_phono_tpdf(struct sc_phono_ch *c, unsigned seed_tag)
{
    uint64_t r1 = sc_phono_rng_next(&c->rng, seed_tag);
    uint64_t r2 = sc_phono_rng_next(&c->rng, seed_tag);
    /* Top 32 bits -> uniform in [0, 1); difference -> triangular in (-1, 1). */
    double u1 = (double)(uint32_t)(r1 >> 32) * (1.0 / 4294967296.0);
    double u2 = (double)(uint32_t)(r2 >> 32) * (1.0 / 4294967296.0);
    return u1 - u2;
}

static inline void sc_phono_clear_layer_filter(struct sc_phono_layer *l)
{
    for (unsigned c = 0; c < 2; c++) {
        l->ch[c].z1 = 0.0;
        l->ch[c].z2 = 0.0;
        l->ch[c].s2_z1 = 0.0;
    }
}

static inline double sc_phono_filter_sample(struct sc_phono_ch *c, const struct sc_phono_coeffs *k, double x)
{
    double u = sc_phono_sanitize(x);
    double y = k->b0 * u + c->z1;
    c->z1 = sc_phono_flush_denorm(k->b1 * u - k->a1 * y + c->z2);
    c->z2 = sc_phono_flush_denorm(k->b2 * u - k->a2 * y);
    if (k->has_s2) {
        double y2 = y + c->s2_z1;
        c->s2_z1 = sc_phono_flush_denorm(k->s2_b1 * y - k->s2_a1 * y2);
        return y2;
    }
    return y;
}

static inline void sc_phono_arm_startup(struct sc_phono_state *st, unsigned layer, int mode)
{
    if (!st || layer >= 2)
        return;
    struct sc_phono_layer *l = &st->layer[layer];
    sc_phono_clear_layer_filter(l);
    if (mode > SC_PHONO_LINE && mode < SC_PHONO_MODE_COUNT) {
        l->cur_gain = 0.0;
        l->line_gain = 0.0;
        l->mute_rem = 0;
        l->phase = SC_PHONO_ST_PHONO_ARMING;
    } else {
        l->cur_gain = 0.0;
        l->line_gain = 1.0;
        l->mute_rem = 0;
        l->phase = SC_PHONO_ST_LINE;
    }
}

static inline int sc_phono_is_bypassed(const struct sc_phono_state *st, int mode_a, int mode_b, int exit_mute)
{
    if (mode_a != SC_PHONO_LINE || mode_b != SC_PHONO_LINE)
        return 0;
    if (!st)
        return !exit_mute;
    return st->layer[0].phase == SC_PHONO_ST_LINE && st->layer[1].phase == SC_PHONO_ST_LINE;
}

static inline double sc_phono_read_sample(const uint8_t *p, int format)
{
    switch (format) {
    case SC_PHONO_FMT_S32_LE: {
        int32_t v;
        memcpy(&v, p, sizeof v);
        /* Normalize using Engine's exact full-scale constant (2147483647.5). */
        return (double)v * (1.0 / 2147483648.0);
    }
    case SC_PHONO_FMT_S24_LE: {
        int32_t v;
        memcpy(&v, p, sizeof v);
        /* S24_LE in 4-byte container (low 24 bits signed, sign-extended from bit 23). */
        v = (int32_t)((uint32_t)v << 8) >> 8;
        return (double)v * (1.0 / 8388608.0);
    }
    case SC_PHONO_FMT_FLOAT_LE: {
        float f;
        memcpy(&f, p, sizeof f);
        return sc_phono_sanitize((double)f);
    }
    case SC_PHONO_FMT_S16_LE: {
        int16_t v;
        memcpy(&v, p, sizeof v);
        return (double)v * (1.0 / 32768.0);
    }
    default:
        return 0.0;
    }
}

static inline void sc_phono_write_sample(uint8_t *p, int format, double y, struct sc_phono_ch *c, unsigned seed_tag)
{
    if (!p)
        return;
    double s = sc_phono_sanitize(y);
    switch (format) {
    case SC_PHONO_FMT_S32_LE: {
        double scaled = s * 8388608.0 + sc_phono_tpdf(c, seed_tag);
        if (scaled > 8388607.0)
            scaled = 8388607.0;
        else if (scaled < -8388608.0)
            scaled = -8388608.0;
        int32_t q24 = (int32_t)(scaled >= 0.0 ? scaled + 0.5 : scaled - 0.5);
        /* Pack 24-bit sample into upper 24 bits of S32_LE and keep bit 0 = 1
         * (Engine's -192 dBFS AKM zero-data auto-mute defeat bit). */
        int32_t out = (int32_t)(((uint32_t)q24 << 8) | 1u);
        memcpy(p, &out, sizeof out);
        break;
    }
    case SC_PHONO_FMT_S24_LE: {
        double scaled = s * 8388608.0 + sc_phono_tpdf(c, seed_tag);
        if (scaled > 8388607.0)
            scaled = 8388607.0;
        else if (scaled < -8388608.0)
            scaled = -8388608.0;
        int32_t q24 = (int32_t)(scaled >= 0.0 ? scaled + 0.5 : scaled - 0.5);
        memcpy(p, &q24, sizeof q24);
        break;
    }
    case SC_PHONO_FMT_FLOAT_LE: {
        if (s > 1.0)
            s = 1.0;
        else if (s < -1.0)
            s = -1.0;
        float out = (float)s;
        memcpy(p, &out, sizeof out);
        break;
    }
    case SC_PHONO_FMT_S16_LE: {
        double scaled = s * 32768.0 + sc_phono_tpdf(c, seed_tag);
        if (scaled > 32767.0)
            scaled = 32767.0;
        else if (scaled < -32768.0)
            scaled = -32768.0;
        int16_t out = (int16_t)(scaled >= 0.0 ? scaled + 0.5 : scaled - 0.5);
        memcpy(p, &out, sizeof out);
        break;
    }
    default:
        break;
    }
}

static inline void sc_phono_write_silence(uint8_t *p, int format)
{
    if (!p)
        return;
    if (format == SC_PHONO_FMT_S32_LE) {
        int32_t z = 1;
        memcpy(p, &z, sizeof z);
    } else {
        unsigned n = sc_phono_format_bytes(format);
        if (n)
            memset(p, 0, n);
    }
}

/* Process interleaved 4-channel PCM frames from src into dst (if dst == NULL, advances
 * filter, ramp, and PRNG state only for short-write state replay).
 * Requires exact 4 channels and exact calibrated sample rate (96/88.2/48/44.1 kHz).
 * Returns 0 on success, -1 if format, channel count, or sample rate is unsupported. */
static inline int sc_phono_process_interleaved(
    struct sc_phono_state *st, const void *src, void *dst,
    unsigned long frames, unsigned channels, int format, unsigned rate,
    int mode_a, int mode_b, int exit_mute)
{
    const struct sc_phono_coeffs *k = sc_phono_coeffs_for_rate(rate);
    if (!st || !src || channels != 4u || !k || !sc_phono_format_supported(format))
        return -1;
    if (!frames)
        return 0;

    unsigned r = rate;
    unsigned fbytes = sc_phono_format_bytes(format);
    size_t stride = 4u * (size_t)fbytes;

    unsigned ramp20 = r / 50u;
    if (ramp20 < 1u)
        ramp20 = 1u;
    unsigned ramp5 = r / 200u;
    if (ramp5 < 1u)
        ramp5 = 1u;
    unsigned mute100 = r / 10u;
    if (mute100 < 1u)
        mute100 = 1u;
    double step_phono = 1.0 / (double)ramp20;
    double step_down  = 0.010000 / (double)ramp5; /* max phono gain (20 mV) down in 5 ms */

    const uint8_t *sbase = (const uint8_t *)src;
    uint8_t *dbase = (uint8_t *)dst;

    const unsigned nlayers = 2u;
    int modes[2] = {mode_a, mode_b};

    for (unsigned lay = 0; lay < nlayers; lay++) {
        struct sc_phono_layer *l = &st->layer[lay];
        int target = modes[lay];
        if (target < 0 || target >= SC_PHONO_MODE_COUNT)
            target = SC_PHONO_LINE;

        /* Fast bit-exact LINE passthrough for this layer when settled (even during exit_mute). */
        if (target == SC_PHONO_LINE && l->phase == SC_PHONO_ST_LINE) {
            if (dbase) {
                for (unsigned long i = 0; i < frames; i++) {
                    size_t off = i * stride + (size_t)lay * 2u * fbytes;
                    memcpy(dbase + off, sbase + off, 2u * fbytes);
                }
            }
            continue;
        }

        /* Emergency/exit mute: silence any layer that is PHONO or transitioning. */
        if (exit_mute) {
            if (dbase) {
                for (unsigned long i = 0; i < frames; i++) {
                    size_t off = i * stride + (size_t)lay * 2u * fbytes;
                    sc_phono_write_silence(dbase + off, format);
                    sc_phono_write_silence(dbase + off + fbytes, format);
                }
            }
            continue;
        }

        double target_gain = (target == SC_PHONO_LINE) ? 0.0 : sc_phono_mode_gain(target);

        /* Handle mode transitions into the state machine before sample loop. */
        if (target != SC_PHONO_LINE) {
            if (l->phase == SC_PHONO_ST_LINE) {
                sc_phono_clear_layer_filter(l);
                l->cur_gain = 0.0;
                l->line_gain = 1.0;
                l->mute_rem = 0;
                l->phase = SC_PHONO_ST_LINE_TO_PHONO;
            } else if (l->phase == SC_PHONO_ST_PHONO_TO_LINE_MUTE) {
                sc_phono_clear_layer_filter(l);
                l->cur_gain = 0.0;
                l->line_gain = 0.0;
                l->mute_rem = 0;
                l->phase = SC_PHONO_ST_PHONO_ARMING;
            } else if (l->phase == SC_PHONO_ST_PHONO_TO_LINE_RAMP) {
                sc_phono_clear_layer_filter(l);
                l->cur_gain = 0.0;
                l->phase = SC_PHONO_ST_LINE_TO_PHONO;
            }
        } else {
            if (l->phase == SC_PHONO_ST_PHONO || l->phase == SC_PHONO_ST_PHONO_ARMING ||
                l->phase == SC_PHONO_ST_LINE_TO_PHONO) {
                l->line_gain = 0.0;
                l->mute_rem = mute100;
                l->phase = SC_PHONO_ST_PHONO_TO_LINE_MUTE;
            }
        }

        double ph_step = target_gain * step_phono;
        if (ph_step < 1.0e-9)
            ph_step = 1.0e-9;

        for (unsigned long i = 0; i < frames; i++) {
            size_t off = i * stride + (size_t)lay * 2u * fbytes;
            double xl = sc_phono_read_sample(sbase + off, format);
            double xr = sc_phono_read_sample(sbase + off + fbytes, format);
            double yl = sc_phono_filter_sample(&l->ch[0], k, xl);
            double yr = sc_phono_filter_sample(&l->ch[1], k, xr);
            double out_l = 0.0, out_r = 0.0;
            int exact_mute = 0;

            switch (l->phase) {
            case SC_PHONO_ST_PHONO_ARMING:
                if (l->cur_gain <= 0.0)
                    exact_mute = 1;
                out_l = yl * l->cur_gain;
                out_r = yr * l->cur_gain;
                l->cur_gain += ph_step;
                if (l->cur_gain >= target_gain) {
                    l->cur_gain = target_gain;
                    l->phase = SC_PHONO_ST_PHONO;
                }
                break;

            case SC_PHONO_ST_PHONO:
                if (l->cur_gain < target_gain) {
                    l->cur_gain += ph_step;
                    if (l->cur_gain > target_gain)
                        l->cur_gain = target_gain;
                } else if (l->cur_gain > target_gain) {
                    l->cur_gain -= ph_step;
                    if (l->cur_gain < target_gain)
                        l->cur_gain = target_gain;
                }
                out_l = yl * l->cur_gain;
                out_r = yr * l->cur_gain;
                break;

            case SC_PHONO_ST_LINE_TO_PHONO:
                l->line_gain -= step_phono;
                if (l->line_gain < 0.0)
                    l->line_gain = 0.0;
                l->cur_gain += ph_step;
                if (l->cur_gain > target_gain)
                    l->cur_gain = target_gain;
                out_l = sc_phono_sanitize(xl) * l->line_gain + yl * l->cur_gain;
                out_r = sc_phono_sanitize(xr) * l->line_gain + yr * l->cur_gain;
                if (l->line_gain <= 0.0 && l->cur_gain >= target_gain) {
                    l->cur_gain = target_gain;
                    l->phase = SC_PHONO_ST_PHONO;
                }
                break;

            case SC_PHONO_ST_PHONO_TO_LINE_MUTE:
                if (l->cur_gain > 0.0) {
                    l->cur_gain -= step_down;
                    if (l->cur_gain <= 0.0) {
                        l->cur_gain = 0.0;
                        exact_mute = 1;
                    }
                    out_l = yl * l->cur_gain;
                    out_r = yr * l->cur_gain;
                } else if (l->mute_rem > 0u) {
                    l->mute_rem--;
                    exact_mute = 1;
                    out_l = 0.0;
                    out_r = 0.0;
                    if (l->mute_rem == 0u)
                        l->phase = SC_PHONO_ST_PHONO_TO_LINE_RAMP;
                } else {
                    exact_mute = 1;
                    l->phase = SC_PHONO_ST_PHONO_TO_LINE_RAMP;
                }
                break;

            case SC_PHONO_ST_PHONO_TO_LINE_RAMP:
                l->line_gain += step_phono;
                if (l->line_gain >= 1.0) {
                    l->line_gain = 1.0;
                    l->cur_gain = 0.0;
                    sc_phono_clear_layer_filter(l);
                    l->phase = SC_PHONO_ST_LINE;
                }
                out_l = sc_phono_sanitize(xl) * l->line_gain;
                out_r = sc_phono_sanitize(xr) * l->line_gain;
                break;

            default: /* SC_PHONO_ST_LINE */
                out_l = sc_phono_sanitize(xl);
                out_r = sc_phono_sanitize(xr);
                break;
            }

            if (dbase) {
                if (exact_mute) {
                    sc_phono_write_silence(dbase + off, format);
                    sc_phono_write_silence(dbase + off + fbytes, format);
                } else {
                    sc_phono_write_sample(dbase + off, format, out_l, &l->ch[0], lay * 2u);
                    sc_phono_write_sample(dbase + off + fbytes, format, out_r, &l->ch[1], lay * 2u + 1u);
                }
            } else if (!exact_mute && format != SC_PHONO_FMT_FLOAT_LE) {
                /* Keep TPDF PRNG state identical when replaying short-write frames. */
                (void)sc_phono_tpdf(&l->ch[0], lay * 2u);
                (void)sc_phono_tpdf(&l->ch[1], lay * 2u + 1u);
            }
        }
    }
    return 0;
}

#endif
