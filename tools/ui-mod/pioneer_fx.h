/* Pioneer DJ Beat FX & Sound Color FX DSP emulations (#88).
 *
 * Header-only C11 for Engine's audio device callback: no allocation, no locks, no libm.
 * Real-time emulations of signature Pioneer DJ effects:
 *  - Spiral: pitch-shifting recirculation delay with soft saturation
 *  - Pitch Echo: dual harmonic octave/fifth pitch-shifted delay with 1st-order low-pass
 *  - Slip Roll: beat-slice circular loop repeater with 64-frame crossfade & background timeline
 *  - Dub Echo: Sound Color FX resonant bandpass + analog tape saturation echo
 *  - Space: Sound Color FX multi-tap delay + 3-stage allpass diffuser reverb
 *  - Jet Flanger (#195): swept comb with regeneration, see SC_PFX_FLANGER below
 *  - Filter: Sound Color FX bipolar 24 dB/oct resonant LPF/HPF (TPT-SVF)
 */
#ifndef SC_PIONEER_FX_H
#define SC_PIONEER_FX_H

#include <stdint.h>
#include <stddef.h>
#include <string.h>
#include "pioneer_ms.h"

enum sc_pioneer_fx_mode {
    SC_PFX_OFF = 0,
    SC_PFX_SPIRAL = 1,     /* Pioneer DJM Spiral: pitch-shifting feedback delay */
    SC_PFX_PITCH_ECHO = 2, /* Pioneer Pitch Echo: harmonic pitch-shifted recirculation delay */
    SC_PFX_SLIP_ROLL = 3,  /* Pioneer Slip Roll: beat-slice circular loop repeater */
    SC_PFX_DUB_ECHO = 4,   /* Pioneer Sound Color FX Dub Echo: resonant band-pass + tape saturation echo */
    SC_PFX_SPACE = 5,      /* Pioneer Sound Color FX Space: lush multi-tap allpass reverb + delay */
    SC_PFX_FLANGER = 6,    /* #195 Jet Flanger: selector only, the master menu and its parser do not list it */
    SC_PFX_FILTER = 7      /* Pioneer Sound Color FX Filter: bipolar 24 dB/oct resonant LPF/HPF */
};

#define SC_PFX_RING_SIZE 48000u
#define SC_PFX_ROLL_FRAMES 12000u
#define SC_PFX_ROLL_XFADE 64u

struct sc_pioneer_fx {
    float buf_l[SC_PFX_RING_SIZE];
    float buf_r[SC_PFX_RING_SIZE];
    uint32_t write_pos;
    int active_mode;
    /* Zero preserves the legacy AZ04 master effect exactly. */
    int controlled;
    float time, parameter;

    /* Spiral: variable fractional delay pitch-shifting feedback delay */
    float spiral_head_a;   /* fractional head offset [0, W) */
    float spiral_lp_l;
    float spiral_lp_r;

    /* Pitch Echo: dual harmonic pitch-shifted taps (octave + fifth) with lowpass */
    float pe_head_fifth;   /* fractional head offset for 3:2 ratio */
    float pe_head_octave;  /* fractional head offset for 2:1 ratio */
    float pe_lp_l;
    float pe_lp_r;

    /* Slip Roll: 12000-frame slice repeater with 64-frame crossfade */
    float roll_buf_l[SC_PFX_ROLL_FRAMES];
    float roll_buf_r[SC_PFX_ROLL_FRAMES];
    uint32_t roll_captured; /* number of frames captured, up to SC_PFX_ROLL_FRAMES */
    uint32_t roll_play_pos; /* playback index [0, SC_PFX_ROLL_FRAMES) */
    int roll_active;        /* 1 once slice is fully captured */

    /* Dub Echo: resonant bandpass (HPF + LPF) + tape saturation */
    float dub_hp_l, dub_hp_r;
    float dub_lp_l, dub_lp_r;

    /* Space: multi-tap delay + decorrelated L/R allpass diffusers */
    float ap1_l[149], ap1_r[173];
    uint32_t ap1_pos_l, ap1_pos_r;
    float ap2_l[373], ap2_r[409];
    uint32_t ap2_pos_l, ap2_pos_r;
    float ap3_l[541], ap3_r[587];
    uint32_t ap3_pos_l, ap3_pos_r;
    float space_lp_l, space_lp_r;

    /* Jet Flanger: sweep phase 0..1 and the low-pass that keeps bass out of the comb */
    float fl_phase;
    float fl_lp_l, fl_lp_r;

    /* Filter: 2 cascaded 2-pole TPT-SVF stages (24 dB/oct) per channel */
    float flt_ic1_l[2], flt_ic2_l[2];
    float flt_ic1_r[2], flt_ic2_r[2];
};

static inline int sc_pioneer_fx_parse(const char *val)
{
    if (!val)
        return SC_PFX_OFF;
    while (*val == ' ' || *val == '\t')
        val++;
    if (!*val)
        return SC_PFX_OFF;

    char buf[32];
    size_t i = 0;
    while (val[i] && val[i] != ' ' && val[i] != '\t' && val[i] != '\r' && val[i] != '\n' && i < sizeof(buf) - 1) {
        buf[i] = val[i];
        i++;
    }
    buf[i] = '\0';

    if (!strcmp(buf, "spiral") || !strcmp(buf, "1"))
        return SC_PFX_SPIRAL;
    if (!strcmp(buf, "pitch_echo") || !strcmp(buf, "2"))
        return SC_PFX_PITCH_ECHO;
    if (!strcmp(buf, "slip_roll") || !strcmp(buf, "3"))
        return SC_PFX_SLIP_ROLL;
    if (!strcmp(buf, "dub_echo") || !strcmp(buf, "4"))
        return SC_PFX_DUB_ECHO;
    if (!strcmp(buf, "space") || !strcmp(buf, "5"))
        return SC_PFX_SPACE;
    if (!strcmp(buf, "filter") || !strcmp(buf, "7"))
        return SC_PFX_FILTER;
    return SC_PFX_OFF;
}

static inline float sc_pfx_sanitize(float x)
{
    return (x <= 3.0e38f && x >= -3.0e38f) ? x : 0.0f;
}

/* Recursive state: flush subnormals (denormal arithmetic stalls ARM FPUs) as well as inf/NaN. */
static inline float sc_pfx_state(float x)
{
    return (x > -1.0e-20f && x < 1.0e-20f) ? 0.0f : sc_pfx_sanitize(x);
}

static inline float sc_pfx_clamp_out(float x)
{
    if (!(x <= 3.0e38f && x >= -3.0e38f))
        return 0.0f;
    if (x > 4.0f)
        return 4.0f;
    if (x < -4.0f)
        return -4.0f;
    return x;
}

/* Mild soft saturation: |x| / (1 + |x|) curve preserving sign */
static inline float sc_pfx_soft_sat(float x)
{
    float a = x < 0.0f ? -x : x;
    return x / (1.0f + a);
}

/* Unity-gain below 0.80, C1 soft knee asymptotically approaching +-1.0 (no libm). */
static inline float sc_pfx_soft_clip(float x)
{
    float a = x < 0.0f ? -x : x;
    if (a <= 0.80f)
        return x;
    float excess = a - 0.80f;
    float y = 0.80f + 0.20f * (excess / (0.20f + excess));
    return x < 0.0f ? -y : y;
}

/* 2^x for 0 <= x < 16 without libm; the polynomial is within 0.01% on the fraction. */
static inline float sc_pfx_exp2(float x)
{
    if (!(x > 0.0f)) return 1.0f;
    if (x > 15.0f) x = 15.0f;
    unsigned whole = (unsigned)x;
    float f = x - (float)whole;
    return (float)(1u << whole) * (1.0f + f * (0.6931472f + f * (0.2402265f + f * (0.0555041f + f * 0.0096181f + f * f * 0.0014444f))));
}

/* Padé [5/4] tan(x) approximation for 0 < x <= 1.26 (error < 0.03% across 15 Hz..19.2 kHz @ 48 kHz, no libm). */
static inline float sc_pfx_tan(float x)
{
    if (x < 0.0005f) x = 0.0005f;
    if (x > 1.26f) x = 1.26f;
    float x2 = x * x;
    float x4 = x2 * x2;
    float num = x * (945.0f - 105.0f * x2 + x4);
    float den = 945.0f - 420.0f * x2 + 15.0f * x4;
    return den > 1.0f ? (num / den) : 3.2f;
}

/* #195 Jet Flanger. What the request asks of a flanger, and how each part is met:
 *  - resonance: the delayed signal is fed back (0.30 at Parameter 0 to 0.93 at 1) through the
 *    soft saturation, so the comb's peaks are sharp and a held note cannot run away;
 *  - an exponential sweep: the delay is 2 samples * 2^(7 * triangle), so the comb moves the
 *    same number of octaves each second instead of crowding the top;
 *  - "it does not suck the tone out": the comb sees nothing below about 120 Hz, and the wet
 *    level falls as the feedback rises (sqrt(1 - g^2)), so loudness stays near the dry level.
 * Time is the sweep period, 0.25 s at 0 to 16 s at 1 (the Rate steps are positions, not beats).
 * Rates assume Engine's 48 kHz mixer (the master callback measured on a deck runs at 48 kHz);
 * at another rate the sweep and the low cut move in proportion, nothing else changes.
 * The shortest delay is 2 samples: the first notch leaves the audio band there. A true
 * through-zero flanger delays the dry signal as well, which would comb against the unit's
 * own dry path at any Wet below full, so it is not done. */
#define SC_PFX_FLANGER_MIN 2.0f
#define SC_PFX_FLANGER_OCTAVES 7.0f
static inline float sc_pfx_flanger_feedback(float param) { return 0.30f + 0.63f * param; }
static inline float sc_pfx_flanger_step(float time) { return 8.3333e-5f / sc_pfx_exp2(6.0f * time); } /* 1 / (0.25 s * 48000) */
static inline float sc_pfx_flanger_delay(float phase)
{
    float tri = phase < 0.5f ? phase * 2.0f : 2.0f - phase * 2.0f;
    return SC_PFX_FLANGER_MIN * sc_pfx_exp2(SC_PFX_FLANGER_OCTAVES * tri);
}
/* sqrt(1 - g^2) for g in 0.30..0.93, from two Newton steps (no libm). */
static inline float sc_pfx_flanger_level(float g)
{
    float x = 1.0f - g * g, y = 0.5f + 0.5f * x;
    y = 0.5f * (y + x / y);
    return 0.5f * (y + x / y);
}

/* Linear interpolation read from ring buffer */
static inline float sc_pfx_read_ring(const float *buf, float fpos)
{
    while (fpos < 0.0f)
        fpos += (float)SC_PFX_RING_SIZE;
    while (fpos >= (float)SC_PFX_RING_SIZE)
        fpos -= (float)SC_PFX_RING_SIZE;

    uint32_t i0 = (uint32_t)fpos;
    uint32_t i1 = (i0 + 1 == SC_PFX_RING_SIZE) ? 0 : i0 + 1;
    float frac = fpos - (float)i0;
    float s0 = buf[i0];
    float s1 = buf[i1];
    return s0 + frac * (s1 - s0);
}

/* Canonical Schroeder allpass filter stage */
static inline float sc_pfx_allpass(float *buf, uint32_t *pos, uint32_t len, float in, float g)
{
    uint32_t p = *pos;
    if (p >= len)
        p = 0;
    float buf_out = buf[p];
    float out = -g * in + buf_out;
    buf[p] = sc_pfx_state(in + g * out);
    if (++p == len)
        p = 0;
    *pos = p;
    return out;
}

static inline void sc_pioneer_fx_planar(struct sc_pioneer_fx *s, float *l, float *r, unsigned frames, int mode)
{
    if (!s || !l || frames == 0)
        return;

    if (mode == SC_PFX_OFF) {
        s->active_mode = SC_PFX_OFF;
        s->roll_active = 0;
        s->roll_captured = 0;
        return;
    }

    if (mode != s->active_mode) {
        s->active_mode = mode;
        s->spiral_head_a = 0.0f;
        s->spiral_lp_l = s->spiral_lp_r = 0.0f;
        s->pe_head_fifth = s->pe_head_octave = 0.0f;
        s->pe_lp_l = s->pe_lp_r = 0.0f;
        s->roll_captured = 0;
        s->roll_play_pos = 0;
        s->roll_active = 0;
        s->dub_hp_l = s->dub_hp_r = 0.0f;
        s->dub_lp_l = s->dub_lp_r = 0.0f;
        s->space_lp_l = s->space_lp_r = 0.0f;
        s->fl_phase = s->fl_lp_l = s->fl_lp_r = 0.0f;
        s->flt_ic1_l[0] = s->flt_ic1_l[1] = s->flt_ic2_l[0] = s->flt_ic2_l[1] = 0.0f;
        s->flt_ic1_r[0] = s->flt_ic1_r[1] = s->flt_ic2_r[0] = s->flt_ic2_r[1] = 0.0f;
        s->ap1_pos_l = s->ap1_pos_r = 0;
        s->ap2_pos_l = s->ap2_pos_r = 0;
        s->ap3_pos_l = s->ap3_pos_r = 0;
        memset(s->buf_l, 0, sizeof(s->buf_l));
        memset(s->buf_r, 0, sizeof(s->buf_r));
        memset(s->roll_buf_l, 0, sizeof(s->roll_buf_l));
        memset(s->roll_buf_r, 0, sizeof(s->roll_buf_r));
        memset(s->ap1_l, 0, sizeof(s->ap1_l));
        memset(s->ap1_r, 0, sizeof(s->ap1_r));
        memset(s->ap2_l, 0, sizeof(s->ap2_l));
        memset(s->ap2_r, 0, sizeof(s->ap2_r));
        memset(s->ap3_l, 0, sizeof(s->ap3_l));
        memset(s->ap3_r, 0, sizeof(s->ap3_r));
    }

    const float time = s->controlled ? s->time : 0.5f;
    const float param = s->controlled ? s->parameter : 0.5f;
    const float delay = s->controlled ? 4800.0f + time * 38400.0f : 24000.0f;
    const float feedback = s->controlled ? 0.15f + param * 0.70f : 0.68f;
    const uint32_t roll_frames = s->controlled ? 512u + (uint32_t)(time * (SC_PFX_ROLL_FRAMES - 512u)) : SC_PFX_ROLL_FRAMES;
    uint32_t wpos = s->write_pos;

    for (unsigned i = 0; i < frames; i++) {
        float in_l = sc_pfx_sanitize(l[i]);
        float in_r = r ? sc_pfx_sanitize(r[i]) : 0.0f;
        float out_l = in_l, out_r = in_r;

        switch (mode) {
        case SC_PFX_SPIRAL: {
            /* Spiral: variable fractional delay pitch-shifting recirculation delay */
            const float D = delay;
            const float W = 4096.0f;
            const float speed = s->controlled ? 0.005f + param * 0.15f : 0.05f; /* pitch upward shift increment per sample */

            float pA = s->spiral_head_a / W;
            float pB = pA + 0.5f;
            if (pB >= 1.0f) pB -= 1.0f;

            float wA = 1.0f - 2.0f * (pA < 0.5f ? (0.5f - pA) : (pA - 0.5f));
            float wB = 1.0f - wA;

            float posA = (float)wpos - D + pA * W;
            float posB = (float)wpos - D + pB * W;

            float dlA = sc_pfx_read_ring(s->buf_l, posA);
            float dlB = sc_pfx_read_ring(s->buf_l, posB);
            float dl = wA * dlA + wB * dlB;

            float drA = sc_pfx_read_ring(s->buf_r, posA);
            float drB = sc_pfx_read_ring(s->buf_r, posB);
            float dr = wA * drA + wB * drB;

            s->spiral_head_a += speed;
            if (s->spiral_head_a >= W)
                s->spiral_head_a -= W;

            float fb_l = sc_pfx_soft_sat(dl * feedback);
            float fb_r = sc_pfx_soft_sat(dr * feedback);

            s->buf_l[wpos] = sc_pfx_state(in_l + fb_l);
            s->buf_r[wpos] = sc_pfx_state(in_r + fb_r);

            out_l = in_l + dl * 0.70f;
            out_r = in_r + dr * 0.70f;
            break;
        }

        case SC_PFX_PITCH_ECHO: {
            /* Pitch Echo: dual harmonic octave/fifth pitch-shifted delay with 1st-order low-pass */
            const float D = delay;
            const float W1 = 3072.0f; /* Fifth window */
            const float W2 = 2048.0f; /* Octave window */

            /* Tap 1: Fifth (pitch ratio 1.5) */
            float p1A = s->pe_head_fifth / W1;
            float p1B = p1A + 0.5f;
            if (p1B >= 1.0f) p1B -= 1.0f;
            float w1A = 1.0f - 2.0f * (p1A < 0.5f ? (0.5f - p1A) : (p1A - 0.5f));
            float w1B = 1.0f - w1A;
            float pos1A = (float)wpos - D + p1A * W1;
            float pos1B = (float)wpos - D + p1B * W1;
            float t1_l = w1A * sc_pfx_read_ring(s->buf_l, pos1A) + w1B * sc_pfx_read_ring(s->buf_l, pos1B);
            float t1_r = w1A * sc_pfx_read_ring(s->buf_r, pos1A) + w1B * sc_pfx_read_ring(s->buf_r, pos1B);

            s->pe_head_fifth += 0.5f;
            if (s->pe_head_fifth >= W1)
                s->pe_head_fifth -= W1;

            /* Tap 2: Octave (pitch ratio 2.0) */
            float p2A = s->pe_head_octave / W2;
            float p2B = p2A + 0.5f;
            if (p2B >= 1.0f) p2B -= 1.0f;
            float w2A = 1.0f - 2.0f * (p2A < 0.5f ? (0.5f - p2A) : (p2A - 0.5f));
            float w2B = 1.0f - w2A;
            float pos2A = (float)wpos - D + p2A * W2;
            float pos2B = (float)wpos - D + p2B * W2;
            float t2_l = w2A * sc_pfx_read_ring(s->buf_l, pos2A) + w2B * sc_pfx_read_ring(s->buf_l, pos2B);
            float t2_r = w2A * sc_pfx_read_ring(s->buf_r, pos2A) + w2B * sc_pfx_read_ring(s->buf_r, pos2B);

            s->pe_head_octave += 1.0f;
            if (s->pe_head_octave >= W2)
                s->pe_head_octave -= W2;

            float mix_l = 0.5f * t1_l + 0.5f * t2_l;
            float mix_r = 0.5f * t1_r + 0.5f * t2_r;

            s->pe_lp_l = sc_pfx_state(s->pe_lp_l + 0.40f * (mix_l - s->pe_lp_l));
            s->pe_lp_r = sc_pfx_state(s->pe_lp_r + 0.40f * (mix_r - s->pe_lp_r));

            float fb_l = sc_pfx_soft_sat(s->pe_lp_l * (s->controlled ? feedback : 0.65f));
            float fb_r = sc_pfx_soft_sat(s->pe_lp_r * (s->controlled ? feedback : 0.65f));

            s->buf_l[wpos] = sc_pfx_state(in_l + fb_l);
            s->buf_r[wpos] = sc_pfx_state(in_r + fb_r);

            out_l = in_l + s->pe_lp_l * 0.65f;
            out_r = in_r + s->pe_lp_r * 0.65f;
            break;
        }

        case SC_PFX_SLIP_ROLL: {
            /* Slip Roll: 12000-frame slice repeater with 64-frame crossfade & background timeline */
            float mag = (in_l < 0.0f ? -in_l : in_l) + (in_r < 0.0f ? -in_r : in_r);
            if (s->controlled && s->roll_active) {
                if (roll_frames > s->roll_captured + SC_PFX_ROLL_XFADE) {
                    // A longer slice must capture live audio, rather than play
                    // the zero-filled, never-captured part of the buffer.
                    s->roll_active = 0; s->roll_captured = 0; s->roll_play_pos = 0;
                } else if (s->roll_captured < roll_frames) {
                    s->roll_buf_l[s->roll_captured] = in_l;
                    s->roll_buf_r[s->roll_captured++] = in_r;
                }
            }
            if (!s->roll_active) {
                if (s->roll_captured > 0 || mag > 1.0e-4f) {
                    if (s->roll_captured >= roll_frames) s->roll_captured = 0;
                    s->roll_buf_l[s->roll_captured] = in_l;
                    s->roll_buf_r[s->roll_captured] = in_r;
                    s->roll_captured++;
                    if (s->roll_captured >= roll_frames) {
                        s->roll_active = 1;
                        s->roll_play_pos = 0;
                    }
                }
                out_l = in_l;
                out_r = in_r;
            } else {
                uint32_t p = s->roll_play_pos;
                if (p >= roll_frames - SC_PFX_ROLL_XFADE) p = 0;
                float rl = s->roll_buf_l[p];
                float rr = s->roll_buf_r[p];
                if (p < SC_PFX_ROLL_XFADE) {
                    float fade_in = (float)p / (float)SC_PFX_ROLL_XFADE;
                    float fade_out = 1.0f - fade_in;
                    uint32_t tail_idx = roll_frames - SC_PFX_ROLL_XFADE + p;
                    rl = fade_in * rl + fade_out * s->roll_buf_l[tail_idx];
                    rr = fade_in * rr + fade_out * s->roll_buf_r[tail_idx];
                }
                /* Wrap before the tail: its last XFADE frames are only blended into the start,
                 * so the loop stays continuous (wrapping at FRAMES jumped back XFADE-1 samples). */
                if (++p >= roll_frames - SC_PFX_ROLL_XFADE)
                    p = 0;
                s->roll_play_pos = p;
                out_l = rl;
                out_r = rr;
            }
            /* Underlying timeline advances without interruption */
            s->buf_l[wpos] = in_l;
            s->buf_r[wpos] = in_r;
            break;
        }

        case SC_PFX_DUB_ECHO: {
            /* Dub Echo: 119.3 ms (5726 samples @ 48kHz, ~135 ms CCW) resonant bandpass + tape saturation */
            float ccw = time < 0.5f ? (0.5f - time) * 2.0f : 0.0f;
            float cw = time > 0.5f ? (time - 0.5f) * 2.0f : 0.0f;
            float amt = ccw + cw;
            float d_samp = (ccw > 0.0f) ? (5726.0f + ccw * 768.0f) : 5726.0f;
            float dl = sc_pfx_read_ring(s->buf_l, (float)wpos - d_samp);
            float dr = sc_pfx_read_ring(s->buf_r, (float)wpos - (d_samp + 24.0f));

            /* Spectral tilt bandpass: warm CCW, bright/tight CW */
            float hc = 0.014f + cw * 0.16f;
            float lc = 0.62f - ccw * 0.44f + cw * 0.14f;
            s->dub_hp_l = sc_pfx_state(s->dub_hp_l + hc * (dl - s->dub_hp_l));
            s->dub_hp_r = sc_pfx_state(s->dub_hp_r + hc * (dr - s->dub_hp_r));
            float bpl = dl - s->dub_hp_l;
            float bpr = dr - s->dub_hp_r;
            s->dub_lp_l = sc_pfx_state(s->dub_lp_l + lc * (bpl - s->dub_lp_l));
            s->dub_lp_r = sc_pfx_state(s->dub_lp_r + lc * (bpr - s->dub_lp_r));

            /* Calibrated -1.25 dB/repeat decay at param=0.5 (fb=0.866 max throw), modulated by param */
            float fb = 0.78f + amt * 0.086f + (param - 0.5f) * 0.16f;
            if (fb < 0.25f) fb = 0.25f;
            if (fb > 0.90f) fb = 0.90f;
            s->buf_l[wpos] = sc_pfx_state(in_l * 0.85f + sc_pfx_soft_sat(s->dub_lp_l * 0.98f) * fb);
            s->buf_r[wpos] = sc_pfx_state(in_r * 0.85f + sc_pfx_soft_sat(s->dub_lp_r * 0.98f) * fb);

            /* Constant-loudness dry/wet throw (whole signal; see sc_pfx_replaces_dry) */
            float wet_g = (0.36f + amt * 0.26f) * (1.0f - 0.06f * amt * amt);
            float dub_dry = 1.0f - 0.24f * amt;
            out_l = sc_pfx_soft_clip(in_l * dub_dry + sc_pfx_soft_sat(s->dub_lp_l * 1.15f) * wet_g);
            out_r = sc_pfx_soft_clip(in_r * dub_dry + sc_pfx_soft_sat(s->dub_lp_r * 1.15f) * wet_g);
            break;
        }

        case SC_PFX_SPACE: {
            /* Space: 3-stage decorrelated allpass diffuser + 6-tap LFO-modulated hall reverb */
            float ccw = time < 0.5f ? (0.5f - time) * 2.0f : 0.0f;
            float cw = time > 0.5f ? (time - 0.5f) * 2.0f : 0.0f;
            float amt = ccw + cw;

            s->fl_phase += 0.00010f;
            if (s->fl_phase >= 1.0f) s->fl_phase -= 1.0f;
            float tri = (s->fl_phase < 0.5f ? s->fl_phase * 2.0f : (1.0f - s->fl_phase) * 2.0f) - 0.5f;

            float ap_g = 0.68f + amt * 0.04f;
            float dl = sc_pfx_allpass(s->ap1_l, &s->ap1_pos_l, 149, in_l, ap_g);
            dl = sc_pfx_allpass(s->ap2_l, &s->ap2_pos_l, 373, dl, ap_g - 0.03f);
            dl = sc_pfx_allpass(s->ap3_l, &s->ap3_pos_l, 541, dl, ap_g - 0.06f);
            float dr = sc_pfx_allpass(s->ap1_r, &s->ap1_pos_r, 173, in_r, ap_g);
            dr = sc_pfx_allpass(s->ap2_r, &s->ap2_pos_r, 409, dr, ap_g - 0.03f);
            dr = sc_pfx_allpass(s->ap3_r, &s->ap3_pos_r, 587, dr, ap_g - 0.06f);

            static const uint32_t tap_l[6] = { 2160, 4800, 8160, 11760, 15600, 19680 };
            static const uint32_t tap_r[6] = { 2640, 5520, 8880, 12480, 16320, 20400 };
            float sl = 0.0f, sr = 0.0f;
            for (int t = 0; t < 6; ++t) {
                float mod = tri * (float)(8 + t * 4);
                float g = (t == 1 || t == 2) ? 0.25f : 0.17f;
                sl += g * sc_pfx_read_ring(s->buf_l, (float)wpos - ((float)tap_l[t] + mod));
                sr += g * sc_pfx_read_ring(s->buf_r, (float)wpos - ((float)tap_r[t] - mod));
            }

            /* Spectral tilt: warm low-mid tail CCW, airy/bright CW */
            float hc = 0.010f + cw * 0.20f;
            float lc = 0.62f - ccw * 0.46f + cw * 0.14f;
            s->dub_hp_l = sc_pfx_state(s->dub_hp_l + hc * (sl - s->dub_hp_l));
            s->dub_hp_r = sc_pfx_state(s->dub_hp_r + hc * (sr - s->dub_hp_r));
            float hpl = sl - s->dub_hp_l, hpr = sr - s->dub_hp_r;
            s->space_lp_l = sc_pfx_state(s->space_lp_l + lc * (hpl - s->space_lp_l));
            s->space_lp_r = sc_pfx_state(s->space_lp_r + lc * (hpr - s->space_lp_r));

            float fb = 0.74f + amt * 0.09f + (param - 0.5f) * 0.16f;
            if (fb < 0.25f) fb = 0.25f;
            if (fb > 0.87f) fb = 0.87f;
            s->buf_l[wpos] = sc_pfx_state(dl * 0.74f + sc_pfx_soft_sat(s->space_lp_l * 0.96f) * fb);
            s->buf_r[wpos] = sc_pfx_state(dr * 0.74f + sc_pfx_soft_sat(s->space_lp_r * 0.96f) * fb);

            /* Cross-coupled stereo width + constant-loudness dry ducking (whole signal; see sc_pfx_replaces_dry) */
            float wet_l = 0.78f * s->space_lp_l + 0.36f * s->space_lp_r;
            float wet_r = 0.78f * s->space_lp_r + 0.36f * s->space_lp_l;
            float sp_out = (0.76f + ccw * 0.32f + cw * 0.44f) * (1.0f - 0.05f * amt * amt);
            float sp_dry = 1.0f - 0.30f * amt;
            out_l = sc_pfx_soft_clip(in_l * sp_dry + sc_pfx_soft_sat(wet_l * 1.25f) * sp_out);
            out_r = sc_pfx_soft_clip(in_r * sp_dry + sc_pfx_soft_sat(wet_r * 1.25f) * sp_out);
            break;
        }

        case SC_PFX_FLANGER: {
            const float g = sc_pfx_flanger_feedback(param);
            const float level = sc_pfx_flanger_level(g);
            const float at = (float)wpos - sc_pfx_flanger_delay(s->fl_phase);
            float dl = sc_pfx_read_ring(s->buf_l, at);
            float dr = sc_pfx_read_ring(s->buf_r, at);
            s->fl_phase += sc_pfx_flanger_step(time);
            if (s->fl_phase >= 1.0f) s->fl_phase -= 1.0f;

            /* one pole at about 120 Hz at 48 kHz: what is below it stays out of the comb */
            s->fl_lp_l = sc_pfx_state(s->fl_lp_l + 0.0156f * (dl - s->fl_lp_l));
            s->fl_lp_r = sc_pfx_state(s->fl_lp_r + 0.0156f * (dr - s->fl_lp_r));
            dl -= s->fl_lp_l;
            dr -= s->fl_lp_r;

            s->buf_l[wpos] = sc_pfx_state(in_l + sc_pfx_soft_sat(dl * g));
            s->buf_r[wpos] = sc_pfx_state(in_r + sc_pfx_soft_sat(dr * g));

            /* The whole flanged signal, not a part to add: see sc_pfx_replaces_dry. */
            out_l = 0.75f * (in_l + dl * level);
            out_r = 0.75f * (in_r + dr * level);
            break;
        }

        case SC_PFX_FILTER: {
            /* Pioneer DJM Sound Color FX Filter: bipolar 24 dB/oct resonant LPF (CCW) / HPF (CW)
             * built from two cascaded TPT-SVF stages (Stage 1 Butterworth, Stage 2 resonant Q). */
            int is_hp = time > 0.5f;
            float amt = is_hp ? (time - 0.5f) * 2.0f : (0.5f - time) * 2.0f;
            if (amt > 1.0f) amt = 1.0f;
            float fc = is_hp
                ? 30.0f * sc_pfx_exp2(8.228819f * amt)       /* 30 Hz -> 9000 Hz */
                : 18000.0f / sc_pfx_exp2(8.643856f * amt);   /* 18000 Hz -> 45 Hz */
            float g = sc_pfx_tan(3.14159265f * fc * (1.0f / 48000.0f));
            float res_ramp = amt < 0.12f ? (amt * (1.0f / 0.12f)) : 1.0f;
            float q2 = 0.7071068f + res_ramp * (0.40f + param * 3.40f);
            float k1 = 1.4142136f;
            float k2 = 1.0f / q2;

            float a1_1 = 1.0f / (1.0f + g * (g + k1));
            float a2_1 = g * a1_1, a3_1 = g * a2_1;
            float a1_2 = 1.0f / (1.0f + g * (g + k2));
            float a2_2 = g * a1_2, a3_2 = g * a2_2;

            /* Left channel: Stage 1 (12 dB/oct) -> soft clip -> Stage 2 (resonant 12 dB/oct) */
            float v3 = in_l - s->flt_ic2_l[0];
            float v1 = a1_1 * s->flt_ic1_l[0] + a2_1 * v3;
            float v2 = s->flt_ic2_l[0] + a2_1 * s->flt_ic1_l[0] + a3_1 * v3;
            s->flt_ic1_l[0] = sc_pfx_state(2.0f * v1 - s->flt_ic1_l[0]);
            s->flt_ic2_l[0] = sc_pfx_state(2.0f * v2 - s->flt_ic2_l[0]);
            float s1_l = sc_pfx_soft_clip(is_hp ? (in_l - k1 * v1 - v2) : v2);

            v3 = s1_l - s->flt_ic2_l[1];
            v1 = a1_2 * s->flt_ic1_l[1] + a2_2 * v3;
            v2 = s->flt_ic2_l[1] + a2_2 * s->flt_ic1_l[1] + a3_2 * v3;
            s->flt_ic1_l[1] = sc_pfx_state(2.0f * v1 - s->flt_ic1_l[1]);
            s->flt_ic2_l[1] = sc_pfx_state(2.0f * v2 - s->flt_ic2_l[1]);
            out_l = sc_pfx_soft_clip(is_hp ? (s1_l - k2 * v1 - v2) : v2);

            /* Right channel: Stage 1 (12 dB/oct) -> soft clip -> Stage 2 (resonant 12 dB/oct) */
            v3 = in_r - s->flt_ic2_r[0];
            v1 = a1_1 * s->flt_ic1_r[0] + a2_1 * v3;
            v2 = s->flt_ic2_r[0] + a2_1 * s->flt_ic1_r[0] + a3_1 * v3;
            s->flt_ic1_r[0] = sc_pfx_state(2.0f * v1 - s->flt_ic1_r[0]);
            s->flt_ic2_r[0] = sc_pfx_state(2.0f * v2 - s->flt_ic2_r[0]);
            float s1_r = sc_pfx_soft_clip(is_hp ? (in_r - k1 * v1 - v2) : v2);

            v3 = s1_r - s->flt_ic2_r[1];
            v1 = a1_2 * s->flt_ic1_r[1] + a2_2 * v3;
            v2 = s->flt_ic2_r[1] + a2_2 * s->flt_ic1_r[1] + a3_2 * v3;
            s->flt_ic1_r[1] = sc_pfx_state(2.0f * v1 - s->flt_ic1_r[1]);
            s->flt_ic2_r[1] = sc_pfx_state(2.0f * v2 - s->flt_ic2_r[1]);
            out_r = sc_pfx_soft_clip(is_hp ? (s1_r - k2 * v1 - v2) : v2);
            break;
        }

        default:
            break;
        }

        if (++wpos == SC_PFX_RING_SIZE)
            wpos = 0;

        l[i] = sc_pfx_clamp_out(out_l);
        if (r)
            r[i] = sc_pfx_clamp_out(out_r);
    }

    s->write_pos = wpos;
}

/* Worker clears only DIRTY banks. READY -> LIVE is an acquire transfer to
 * the audio thread; LIVE -> DIRTY releases it after the last crossfade read.
 * A rapid selection waits for a prepared spare, retaining the current effect.
 * Legacy master DSP above deliberately keeps its original reset behavior. */
enum { SC_PFX_DIRTY, SC_PFX_PREPARING, SC_PFX_READY, SC_PFX_LIVE };
struct sc_pfx_instance {
    struct sc_pioneer_fx bank[2];
    unsigned bank_state[2];
    int mode, current; /* current is bank index + 1; zero means no live bank */
    unsigned fade;
    float last_l, last_r, from_l, from_r;
    float wet, time, parameter;
    unsigned time_ms;
    struct sc_pfx_ms ms;
};

static inline float sc_pfx_unit(float x) {
    return !(x >= 0.0f) ? 0.0f : (x > 1.0f ? 1.0f : x);
}

/* Ordinary polling worker only. This also faults in every delay-buffer page. */
static inline void sc_pfx_instance_prepare(struct sc_pfx_instance *s) {
    for (unsigned i = 0; i < 2; ++i) {
        unsigned expected = SC_PFX_DIRTY;
        if (!__atomic_compare_exchange_n(&s->bank_state[i], &expected, SC_PFX_PREPARING,
                                         0, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)) continue;
        memset(&s->bank[i], 0, sizeof s->bank[i]);
        __atomic_store_n(&s->bank_state[i], SC_PFX_READY, __ATOMIC_RELEASE);
    }
}

/* Audio owner only: invalidate live banks without touching their buffers. */
static inline void sc_pfx_instance_reset(struct sc_pfx_instance *s) {
    for (unsigned i = 0; i < 2; ++i)
        if (__atomic_load_n(&s->bank_state[i], __ATOMIC_RELAXED) == SC_PFX_LIVE)
            __atomic_store_n(&s->bank_state[i], SC_PFX_DIRTY, __ATOMIC_RELEASE);
    if (__atomic_load_n(&s->ms.ready, __ATOMIC_ACQUIRE) == 2 && s->ms.blend > 0) s->ms.blend = 0;
    s->mode = SC_PFX_OFF; s->current = 0; s->fade = 0;
    s->last_l = s->last_r = s->from_l = s->from_r = 0;
    s->wet = s->time = s->parameter = 0;
}

/* Slip Roll, Jet Flanger, Dub Echo, Space and Filter put out the whole signal (dry+wet);
 * Spiral and Pitch Echo return dry + wet, so sc_pfx_process strips dry before mixing. */
static inline int sc_pfx_replaces_dry(int mode) {
    return mode == SC_PFX_SLIP_ROLL || mode == SC_PFX_FLANGER ||
           mode == SC_PFX_DUB_ECHO || mode == SC_PFX_SPACE ||
           mode == SC_PFX_FILTER;
}

/* Zero means no prepared bank: input is unchanged; override callers keep it dry. */
static inline int sc_pfx_process(struct sc_pfx_instance *s, float *l, float *r,
                                unsigned frames, int mode, float time, float param, float wet) {
    if (!s || !l || !r) return 0;
    time = sc_pfx_unit(time); param = sc_pfx_unit(param); wet = sc_pfx_unit(wet);
    if (mode < SC_PFX_OFF || mode > SC_PFX_FILTER) mode = SC_PFX_OFF;
    if (mode == SC_PFX_OFF) wet = 0.0f;
    if ((mode != s->mode || !s->current) && !s->fade) {
        int fresh = !s->current;
        for (unsigned i = 0; i < 2; ++i) {
            unsigned expected = SC_PFX_READY;
            if (!__atomic_compare_exchange_n(&s->bank_state[i], &expected, SC_PFX_LIVE,
                                             0, __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)) continue;
            s->bank[i].active_mode = mode; /* all other state was cleared by worker */
            s->bank[i].controlled = 1;
            s->current = (int)i + 1; s->mode = mode; s->fade = 256;
            if (fresh) { s->time = time; s->parameter = param; }
            s->from_l = s->last_l; s->from_r = s->last_r;
            break;
        }
    }
    if (!s->current) return 0;
    /* A pending selection must not reset the current bank in planar(). */
    mode = s->mode;
    for (unsigned i = 0; i < frames; ++i) {
        float dl = l[i], dr = r[i], nl = dl, nr = dr, ol = dl, or_ = dr;
        s->time = sc_pfx_state(s->time + (time - s->time) * (1.0f / 256.0f));
        s->parameter = sc_pfx_state(s->parameter + (param - s->parameter) * (1.0f / 256.0f));
        s->wet = sc_pfx_state(s->wet + (wet - s->wet) * (1.0f / 256.0f));
        unsigned current = (unsigned)s->current - 1, previous = current ^ 1;
        struct sc_pioneer_fx *n = &s->bank[current], *o = &s->bank[previous];
        n->time = s->time; n->parameter = s->parameter;
        sc_pioneer_fx_planar(n, &nl, &nr, 1, mode);
        if (!sc_pfx_replaces_dry(mode)) { nl -= dl; nr -= dr; }
        if (!mode) nl = nr = 0.0f;
        if (sc_pfx_replaces_dry(mode)) {
            if (__atomic_load_n(&s->ms.ready, __ATOMIC_ACQUIRE) == 2 &&
                ((s->time_ms && sc_ms_effect(mode)) || s->ms.blend > 0.0f)) {
                float sdl = sc_ms_clean(dl), sdr = sc_ms_clean(dr);
                float wl = nl - sdl, wr = nr - sdr;
                sc_ms_mix(&s->ms, sdl, sdr, &wl, &wr, mode, s->time_ms, s->parameter, 0);
                nl = sdl + wl; nr = sdr + wr;
            }
        } else {
            sc_ms_mix(&s->ms, dl, dr, &nl, &nr, mode, s->time_ms, s->parameter, 0);
        }
        if (s->fade) {
            int old_mode = __atomic_load_n(&s->bank_state[previous], __ATOMIC_RELAXED) == SC_PFX_LIVE ? o->active_mode : 0;
            if (old_mode) {
                sc_pioneer_fx_planar(o, &ol, &or_, 1, old_mode);
                if (!sc_pfx_replaces_dry(old_mode)) { ol -= dl; or_ -= dr; }
            } else ol = or_ = 0.0f;
            float a = (float)(256 - s->fade) / 256.0f;
            float old_l = old_mode ? s->from_l + a * (ol - s->from_l) : dl;
            float old_r = old_mode ? s->from_r + a * (or_ - s->from_r) : dr;
            nl = old_l + a * (nl - old_l); nr = old_r + a * (nr - old_r);
            if (!--s->fade && __atomic_load_n(&s->bank_state[previous], __ATOMIC_RELAXED) == SC_PFX_LIVE)
                __atomic_store_n(&s->bank_state[previous], SC_PFX_DIRTY, __ATOMIC_RELEASE);
        }
        s->last_l = sc_pfx_clamp_out(nl); s->last_r = sc_pfx_clamp_out(nr);
        if (wet == 0.0f && s->wet < 1.0e-6f) { s->wet = 0.0f; continue; }
        l[i] = sc_pfx_clamp_out(dl * (1.0f - s->wet) + s->last_l * s->wet);
        r[i] = sc_pfx_clamp_out(dr * (1.0f - s->wet) + s->last_r * s->wet);
    }
    return 1;
}

#endif
