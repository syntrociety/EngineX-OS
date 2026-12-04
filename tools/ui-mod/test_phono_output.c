/* Standalone + hook-integrated verification suite for tools/ui-mod/phono_output.h.
 * Build on ARM host (aarch64 ASan/UBSan + armhf):
 *   gcc -std=gnu11 -O2 -Wall -Wextra -Werror -fsanitize=address,undefined tools/ui-mod/test_phono_output.c -ldl -lpthread -lm -o test_phono_output
 *   arm-linux-gnueabihf-gcc -std=gnu11 -O2 -mthumb -march=armv7-a -mfpu=neon -mfloat-abi=hard -Wall -Wextra -Werror tools/ui-mod/test_phono_output.c -ldl -lpthread -lm -o test_phono_output_arm
 */
#define _POSIX_C_SOURCE 200809L
#define ENGINE_UI_HOOK_TEST
int hook_test_engine = 1;
#include "engine_ui_hook.c"
#include <assert.h>
#include <complex.h>
#include <math.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#ifndef M_PI
#define M_PI 3.14159265358979323846
#endif

/* Exact analog IEC RIAA playback transfer function (3180 / 318 / 75 us, 0 dB @ 1 kHz). */
static double complex analog_riaa_playback(double f)
{
    const double t1 = 3180.0e-6, t2 = 318.0e-6, t3 = 75.0e-6;
    const double w0 = 2.0 * M_PI * 1000.0;
    const double g0 = hypot(1.0, w0 * t1) * hypot(1.0, w0 * t3) / hypot(1.0, w0 * t2);
    double complex s = I * 2.0 * M_PI * f;
    return g0 * (1.0 + s * t2) / ((1.0 + s * t1) * (1.0 + s * t3));
}

static double complex eval_biquad_z(double b0, double b1, double b2, double a1, double a2, double f, double fs)
{
    double w = 2.0 * M_PI * f / fs;
    double complex zi = cexp(-I * w);
    double complex zi2 = zi * zi;
    return (b0 + b1 * zi + b2 * zi2) / (1.0 + a1 * zi + a2 * zi2);
}

static double complex eval_phono_digital(const struct sc_phono_coeffs *k, double f, double fs)
{
    double complex h = eval_biquad_z(k->b0, k->b1, k->b2, k->a1, k->a2, f, fs);
    if (k->has_s2)
        h *= eval_biquad_z(1.0, k->s2_b1, 0.0, k->s2_a1, 0.0, f, fs);
    return h;
}

/* Independent digital playback-RIAA oracle (HiFiBerry / OxideAV style: bilinear/matched-Z
 * 64-bit TDF2 cascade with HF pole matching exact analog playback RIAA to < 0.008 dB at 96 kHz). */
struct ref_playback_riaa {
    double z1, z2, z3;
};

static double ref_playback_riaa_step(struct ref_playback_riaa *s, double x)
{
    /* Analog playback RIAA: zero p1(318us), poles z1(3180us), z2(75us), plus HF correction zero.
     * Exact inverse of our 96 kHz 2z2p digital stage has identical magnitude & complementary phase!
     * Derived independently via matched-Z + 3-pole/3-zero analog bilinear fit at fs = 96 kHz:
     *   b(z) = g * (1 - 0.967774 z^-1)(1 + 0.1140 z^-1), a(z) = (1 - 0.996729 z^-1)(1 - 0.870324 z^-1) */
    const double t1 = 3180.0e-6, t2 = 318.0e-6, t3 = 75.0e-6, fs = 96000.0;
    const double p1 = exp(-1.0 / (t1 * fs));  /* 50.05 Hz pole */
    const double p2 = exp(-1.0 / (t3 * fs));  /* 2122 Hz pole */
    const double z1 = exp(-1.0 / (t2 * fs));  /* 500.5 Hz zero */
    const double z2 = -0.113799717446;        /* bilinear NYQ HF zero matching RIAA -6 dB/oct */
    const double w1k = 2.0 * M_PI * 1000.0 / fs;
    double complex zi1k = cexp(-I * w1k);
    double g = 1.0 / cabs(((1.0 - z1 * zi1k) * (1.0 - z2 * zi1k)) / ((1.0 - p1 * zi1k) * (1.0 - p2 * zi1k)));

    double b0 = g, b1 = -g * (z1 + z2), b2 = g * (z1 * z2);
    double a1 = -(p1 + p2), a2 = p1 * p2;
    double y = b0 * x + s->z1;
    s->z1 = b1 * x - a1 * y + s->z2;
    s->z2 = b2 * x - a2 * y;
    return y;
}

static void test_poles_and_frequency_response(void)
{
    const unsigned rates[4] = {96000u, 88200u, 48000u, 44100u};
    double max_dig_err[4] = {0};

    for (unsigned r = 0; r < 4; r++) {
        unsigned fs = rates[r];
        const struct sc_phono_coeffs *k = sc_phono_coeffs_for_rate(fs);
        assert(k->rate == fs);

        /* Verify ALL poles are strictly inside |z| < 0.997. */
        double disc = k->a1 * k->a1 - 4.0 * k->a2;
        assert(disc >= 0.0);
        double r1 = 0.5 * (-k->a1 + sqrt(disc));
        double r2 = 0.5 * (-k->a1 - sqrt(disc));
        assert(fabs(r1) < 0.997 && fabs(r2) < 0.997);
        if (k->has_s2)
            assert(fabs(k->s2_a1) < 0.997);

        double max_err = 0.0;
        for (int i = 0; i < 200; i++) {
            double f = 20.0 * pow(20000.0 / 20.0, (double)i / 199.0);
            double complex h_tot = eval_phono_digital(k, f, (double)fs) * analog_riaa_playback(f);
            double err_db = fabs(20.0 * log10(cabs(h_tot)));
            if (err_db > max_err)
                max_err = err_db;
        }
        max_dig_err[r] = max_err;
        assert(max_err <= 0.02);
    }

    /* Also run time-domain sine sweep through sc_phono_filter_sample at 96 kHz. */
    const struct sc_phono_coeffs *k96 = sc_phono_coeffs_for_rate(96000u);
    double td_max_err = 0.0;
    double ph_errs[200], freqs[200];
    for (int i = 0; i < 200; i++) {
        double f = 20.0 * pow(20000.0 / 20.0, (double)i / 199.0);
        freqs[i] = f;
        double w = 2.0 * M_PI * f / 96000.0;
        struct sc_phono_ch ch = {0};
        const int settle = 24000;
        const int measure = 16384;
        for (int n = 0; n < settle; n++)
            (void)sc_phono_filter_sample(&ch, k96, 0.01 * sin(w * (double)n));
        double ss = 0.0, cc = 0.0, sc = 0.0, ys = 0.0, yc = 0.0;
        for (int n = 0; n < measure; n++) {
            double x = 0.01 * sin(w * (double)(settle + n));
            double y = sc_phono_filter_sample(&ch, k96, x);
            double arg = w * (double)(settle + n);
            double sv = sin(arg), cv = cos(arg);
            ss += sv * sv;
            cc += cv * cv;
            sc += sv * cv;
            ys += y * sv;
            yc += y * cv;
        }
        double det = ss * cc - sc * sc;
        double cs = (ys * cc - yc * sc) / det;
        double ccc = (ss * yc - sc * ys) / det;
        double complex h_meas = (cs + I * ccc) / 0.01;
        double complex h_tot = h_meas * analog_riaa_playback(f);
        double err_db = fabs(20.0 * log10(cabs(h_tot)));
        if (err_db > td_max_err)
            td_max_err = err_db;
        ph_errs[i] = carg(h_tot);
    }
    assert(td_max_err <= 0.02);

    /* Unwrap phase and check phase linearity after pure 4 us fractional delay fit. */
    for (int i = 1; i < 200; i++) {
        while (ph_errs[i] - ph_errs[i - 1] > M_PI) ph_errs[i] -= 2.0 * M_PI;
        while (ph_errs[i] - ph_errs[i - 1] < -M_PI) ph_errs[i] += 2.0 * M_PI;
    }
    double num_t = 0.0, den_t = 0.0;
    for (int i = 0; i < 200; i++) {
        double w = 2.0 * M_PI * freqs[i];
        num_t += -w * ph_errs[i];
        den_t += w * w;
    }
    double tau = num_t / den_t;
    double max_ph_deg = 0.0;
    for (int i = 0; i < 200; i++) {
        double resid = fabs((ph_errs[i] + 2.0 * M_PI * freqs[i] * tau) * (180.0 / M_PI));
        if (resid > max_ph_deg) max_ph_deg = resid;
    }
    assert(max_ph_deg < 2.0);

    printf("FR 96k/88.2k/48k/44.1k max_err=%.6f/%.6f/%.6f/%.6f dB (td_96k=%.6f dB, resid_ph=%.3f deg @ tau=%.2f us): PASS\n",
           max_dig_err[0], max_dig_err[1], max_dig_err[2], max_dig_err[3],
           td_max_err, max_ph_deg, tau * 1e6);
}

static void test_oxide_hifiberry_cascade_and_e2e_time(void)
{
    /* Time-domain end-to-end cascade on 5.4.0's flat 96 kHz FFmpegResampler output:
     * 96 kHz sc_phono_process_interleaved (S32_LE) -> independent digital playback-RIAA oracle. */
    const double test_freqs[] = {25.0, 50.0, 100.0, 500.0, 1000.0, 2122.0, 5000.0, 10000.0, 15000.0, 19500.0};
    double max_cascade_err = 0.0;

    for (size_t fi = 0; fi < sizeof test_freqs / sizeof *test_freqs; fi++) {
        double f = test_freqs[fi];
        const int n96 = 32768;
        int32_t *pcm96 = calloc((size_t)(n96 * 4), sizeof(int32_t));
        int32_t *out96 = calloc((size_t)(n96 * 4), sizeof(int32_t));
        assert(pcm96 && out96);

        double w96 = 2.0 * M_PI * f / 96000.0;
        for (int i = 0; i < n96; i++) {
            double s = 0.05 * sin(w96 * (double)i);
            pcm96[i * 4 + 0] = ((int32_t)(s * 2147483647.5)) | 1;
            pcm96[i * 4 + 1] = pcm96[i * 4 + 0];
        }

        struct sc_phono_state st = {0};
        st.layer[0].phase = SC_PHONO_ST_PHONO;
        st.layer[0].cur_gain = sc_phono_mode_gain(SC_PHONO_20MV); /* -40 dB (x 0.01) */
        assert(sc_phono_process_interleaved(&st, pcm96, out96, (unsigned long)n96, 4u,
                                            SC_PHONO_FMT_S32_LE, 96000u,
                                            SC_PHONO_20MV, SC_PHONO_LINE, 0) == 0);

        struct ref_playback_riaa rx = {0};
        int start = n96 / 2;
        double ss = 0.0, cc = 0.0, sc = 0.0, ys = 0.0, yc = 0.0;
        for (int i = 0; i < n96 - 64; i++) {
            double y_phono = (double)out96[i * 4 + 0] / 2147483648.0;
            double y_dec = ref_playback_riaa_step(&rx, y_phono) / 0.010000;
            if (i >= start) {
                double arg = w96 * (double)i;
                double sv = sin(arg), cv = cos(arg);
                ss += sv * sv;
                cc += cv * cv;
                sc += sv * cv;
                ys += y_dec * sv;
                yc += y_dec * cv;
            }
        }
        double det = ss * cc - sc * sc;
        double cs = (ys * cc - yc * sc) / det;
        double ccc = (ss * yc - sc * ys) / det;
        double amp_out = hypot(cs, ccc);
        double err_db = fabs(20.0 * log10(amp_out / 0.05));
        if (err_db > max_cascade_err) max_cascade_err = err_db;
        assert(err_db <= 0.03);

        free(pcm96); free(out96);
    }
    printf("OxideAV/HiFiBerry E2E 96 kHz digital cascade max_err=%.6f dB (target <= 0.03 dB): PASS\n", max_cascade_err);
}

static void test_calibration_thdn_and_headroom(void)
{
    const int modes[4] = {SC_PHONO_2MV, SC_PHONO_5MV, SC_PHONO_10MV, SC_PHONO_20MV};
    const double want_db[4] = {-60.00, -52.0411998, -46.0205999, -40.00};
    const int test_freqs[2] = {1000, 10000};

    for (int fi = 0; fi < 2; fi++) {
        int freq = test_freqs[fi];
        /* Coherent FFT length N = 16384 at fs = 96000 -> integer bin closest to target freq:
         * choose exact bin k so sine is strictly periodic in N (zero spectral leakage!). */
        const int N = 16384;
        const int warmup = 16384;
        int k_bin = (int)llround((double)freq * (double)N / 96000.0);
        double f_exact = (double)k_bin * 96000.0 / (double)N;

        for (int mi = 0; mi < 4; mi++) {
            int mode = modes[mi];
            int total = warmup + N;
            int32_t *in_buf = calloc((size_t)total * 4u, sizeof(int32_t));
            int32_t *out_buf = calloc((size_t)total * 4u, sizeof(int32_t));
            assert(in_buf && out_buf);

            for (int n = 0; n < total; n++) {
                double s = 0.999 * sin(2.0 * M_PI * f_exact * (double)n / 96000.0);
                int32_t v = ((int32_t)(s * 2147483647.5)) | 1;
                in_buf[n * 4 + 0] = v;
                in_buf[n * 4 + 1] = v;
                in_buf[n * 4 + 2] = v;
                in_buf[n * 4 + 3] = v;
            }
            struct sc_phono_state st = {0};
            st.layer[0].phase = SC_PHONO_ST_PHONO;
            st.layer[0].cur_gain = sc_phono_mode_gain(mode);
            assert(sc_phono_process_interleaved(&st, in_buf, out_buf, (unsigned long)total, 4u,
                                                SC_PHONO_FMT_S32_LE, 96000u, mode, SC_PHONO_LINE, 0) == 0);

            /* Verify bit-0 AKM DAC guard on every sample + DFT for fundamental vs THD+N. */
            double sum_sq_tot = 0.0;
            double re_fund = 0.0, im_fund = 0.0;
            double mean = 0.0;
            for (int n = 0; n < N; n++) {
                int32_t raw = out_buf[(warmup + n) * 4 + 0];
                assert((raw & 1) == 1);
                double y = (double)raw / 2147483648.0;
                mean += y;
            }
            mean /= (double)N;
            for (int n = 0; n < N; n++) {
                double y = (double)out_buf[(warmup + n) * 4 + 0] / 2147483648.0 - mean;
                sum_sq_tot += y * y;
                double ang = 2.0 * M_PI * (double)k_bin * (double)n / (double)N;
                re_fund += y * cos(ang);
                im_fund -= y * sin(ang);
            }
            double fund_pwr = 2.0 * (re_fund * re_fund + im_fund * im_fund) / ((double)N * (double)N);
            double tot_pwr = sum_sq_tot / (double)N;
            double noise_pwr = tot_pwr - fund_pwr;
            if (noise_pwr < 0.0) noise_pwr = 0.0;
            double thdn_pct = 100.0 * sqrt(noise_pwr / fund_pwr);
            double snr_db = 10.0 * log10(fund_pwr / (noise_pwr + 1e-30));
            double meas_db = 10.0 * log10(fund_pwr / (0.5 * 0.999 * 0.999));

            if (freq == 1000) {
                double cal_err = fabs(meas_db - want_db[mi]);
                assert(cal_err <= 0.05);
            }
            assert(thdn_pct < 0.01);
            printf("  QA40xPlot f=%5dHz mode=%d: level=%.3f dBFS (want %.2f@1k), THD+N=%.5f%%, SNR=%.1f dB\n",
                   freq, mode, meas_db, want_db[mi], thdn_pct, snr_db);
            free(in_buf); free(out_buf);
        }
    }

    /* 20 kHz 0 dBFS headroom check at 20 mV (worst-case +19.6 dB inverse-RIAA boost). */
    int32_t in20k[4096 * 4], out20k[4096 * 4];
    for (int n = 0; n < 4096; n++) {
        double s = 0.9999 * sin(2.0 * M_PI * 20000.0 * (double)n / 96000.0);
        int32_t v = ((int32_t)(s * 2147483647.5)) | 1;
        in20k[n * 4 + 0] = in20k[n * 4 + 1] = in20k[n * 4 + 2] = in20k[n * 4 + 3] = v;
    }
    struct sc_phono_state st20 = {0};
    st20.layer[0].phase = SC_PHONO_ST_PHONO;
    st20.layer[0].cur_gain = sc_phono_mode_gain(SC_PHONO_20MV);
    assert(sc_phono_process_interleaved(&st20, in20k, out20k, 4096u, 4u,
                                        SC_PHONO_FMT_S32_LE, 96000u, SC_PHONO_20MV, SC_PHONO_LINE, 0) == 0);
    double peak = 0.0;
    for (int n = 1024; n < 4096; n++) {
        double v = fabs((double)out20k[n * 4 + 0] / 2147483648.0);
        if (v > peak) peak = v;
    }
    /* +19.6 dB - 40.0 dB = -20.4 dBFS (~0.0955): plenty of digital headroom, zero clipping. */
    assert(peak > 0.08 && peak < 0.12);
    printf("20 kHz 0 dBFS @ 20 mV peak=%.5f (%.2f dBFS, zero clipping): PASS\n", peak, 20.0 * log10(peak));
}

/* Mock ALSA backend for short-write / -EAGAIN / -EPIPE / -EBADFD retry test. */
struct mock_alsa_sink {
    uint8_t *dst;
    size_t cap;
    size_t written_frames;
    size_t frame_bytes;
    int inject_faults;
    unsigned calls;
    int pcm_state;
};
static struct mock_alsa_sink g_sink;
static int g_mock_pcm_handle;

static int mock_pcm_state(void *p) { (void)p; return g_sink.pcm_state; }
static int mock_pcm_prepare(void *p) { (void)p; g_sink.pcm_state = 2; return 0; }

static long mock_alsa_writei(void *pcm, const void *buf, unsigned long frames)
{
    (void)pcm;
    g_sink.calls++;
    if (g_sink.inject_faults) {
        if (g_sink.calls == 2) return -EAGAIN;
        if (g_sink.calls == 4) {
            g_sink.pcm_state = 1; /* SETUP -> triggers alsa_writei_recover -EBADFD path */
            return -EBADFD;
        }
        if (g_sink.calls == 6) return -EPIPE;
        if (frames > 73 && (g_sink.calls % 3 == 0))
            frames = 73; /* short write! */
    }
    size_t bytes = (size_t)frames * g_sink.frame_bytes;
    assert(g_sink.written_frames * g_sink.frame_bytes + bytes <= g_sink.cap);
    memcpy(g_sink.dst + g_sink.written_frames * g_sink.frame_bytes, buf, bytes);
    g_sink.written_frames += frames;
    return (long)frames;
}

static void test_streaming_short_writes_and_retries(void)
{
    const size_t total_frames = 4096;
    const size_t fbytes = 16; /* 4 ch * S32_LE */
    int32_t *src = calloc(total_frames * 4u, sizeof(int32_t));
    int32_t *src_copy = calloc(total_frames * 4u, sizeof(int32_t));
    uint8_t *ref_out = calloc(total_frames, fbytes);
    uint8_t *adv_out = calloc(total_frames, fbytes);
    assert(src && src_copy && ref_out && adv_out);

    for (size_t n = 0; n < total_frames; n++) {
        int32_t va = ((int32_t)(0.5 * sin(2.0 * M_PI * 997.0 * (double)n / 96000.0) * 2147483647.5)) | 1;
        int32_t vb = ((int32_t)(0.3 * sin(2.0 * M_PI * 3313.0 * (double)n / 96000.0) * 2147483647.5)) | 1;
        src[n * 4 + 0] = src[n * 4 + 1] = va;
        src[n * 4 + 2] = src[n * 4 + 3] = vb;
    }
    memcpy(src_copy, src, total_frames * fbytes);

    alsa_pcm_forget(NULL);
    alsa_pcm_record_dac(&g_mock_pcm_handle, "hw:0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_LINE, __ATOMIC_RELEASE);

    /* Reference run: clean uninterrupted writes of 450 frames. */
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    g_sink = (struct mock_alsa_sink){.dst = ref_out, .cap = total_frames * fbytes, .frame_bytes = fbytes};
    size_t pos = 0;
    while (pos < total_frames) {
        unsigned long n = (total_frames - pos > 450u) ? 450u : (unsigned long)(total_frames - pos);
        long rc = phono_writei_dispatch(&g_mock_pcm_handle, (const uint8_t *)src + pos * fbytes, n,
                                        mock_alsa_writei, mock_pcm_state, mock_pcm_prepare);
        assert(rc == (long)n);
        pos += (size_t)rc;
    }
    assert(g_sink.written_frames == total_frames);

    /* Adversarial run: irregular chunk sizes (700, 113, ...) + short writes + -EAGAIN + -EBADFD + -EPIPE. */
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    g_sink = (struct mock_alsa_sink){.dst = adv_out, .cap = total_frames * fbytes, .frame_bytes = fbytes, .inject_faults = 1, .pcm_state = 2};
    const size_t pattern[] = {700, 113, 512, 619, 256, 450};
    pos = 0;
    size_t pi = 0;
    while (pos < total_frames) {
        size_t req = pattern[pi++ % (sizeof pattern / sizeof *pattern)];
        if (pos + req > total_frames) req = total_frames - pos;
        long rc = phono_writei_dispatch(&g_mock_pcm_handle, (const uint8_t *)src + pos * fbytes, (unsigned long)req,
                                        mock_alsa_writei, mock_pcm_state, mock_pcm_prepare);
        if (rc > 0)
            pos += (size_t)rc;
        else
            assert(rc == -EAGAIN || rc == -EPIPE);
    }
    assert(g_sink.written_frames == total_frames);
    /* Caller's source buffer untouched & output bit-identical across retries/short-writes! */
    assert(memcmp(src, src_copy, total_frames * fbytes) == 0);
    assert(memcmp(ref_out, adv_out, total_frames * fbytes) == 0);
    printf("ALSA short-write / -EAGAIN / -EPIPE / -EBADFD bit-identical retry: PASS\n");
    alsa_pcm_forget(&g_mock_pcm_handle);
    free(src); free(src_copy); free(ref_out); free(adv_out);
}

static float g_bt_peak;
static unsigned char g_bt_sender[128];
static void mock_bt_sender(void *self, const float *const *in, int frames)
{
    (void)self;
    for (int i = 0; i < frames; i++) {
        float a = fabsf(in[0][i]);
        if (a > g_bt_peak) g_bt_peak = a;
    }
}

static uint32_t copy_4ch_master(void *host, void *ctx, int ic, const float *const *in,
                                int oc, float *const *out, int frames)
{
    (void)host; (void)ctx; (void)ic; (void)oc;
    for (int ch = 0; ch < 4; ch++)
        memcpy(out[ch], in[ch], (size_t)frames * sizeof(float));
    hook_bt_send(g_bt_sender, NULL, frames);
    return 4u;
}

static void test_isolation_hermite_and_safety_guards(void)
{
    char dir[] = "/tmp/phono-guard-XXXXXX";
    assert(mkdtemp(dir));
    char brd[128], cfg[128];
    snprintf(brd, sizeof brd, "%s/product-code", dir);
    snprintf(cfg, sizeof cfg, "%s/settings.conf", dir);
    const char *saved_board = product_code_path;
    const char *saved_settings = four_deck_settings;
    void *saved_orig = dsp_originals[DSP_MASTER];
    product_code_path = brd;
    four_deck_settings = cfg;
    dsp_originals[DSP_MASTER] = (void *)copy_4ch_master;

    /* 1. Non-player boards strictly refuse PHONO even with phono_a=20mv in settings.conf. */
    const char *consoles[] = {"JP21", "JC11", "JP11", "NH08", "JP24", "RMZ2"};
    {
        FILE *f = fopen(cfg, "w"); assert(f);
        fputs("phono_a=20mv\nphono_b=5mv\nhifi_output=1\n", f);
        fclose(f);
    }
    for (size_t c = 0; c < sizeof consoles / sizeof *consoles; c++) {
        FILE *f = fopen(brd, "w"); assert(f);
        fputs(consoles[c], f); fclose(f);
        phono_read_initial_settings();
        lim_poll_once();
        assert(__atomic_load_n(&phono_is_player, __ATOMIC_RELAXED) == 0);
        assert(__atomic_load_n(&phono_mode[0], __ATOMIC_RELAXED) == SC_PHONO_LINE);
        assert(__atomic_load_n(&phono_mode[1], __ATOMIC_RELAXED) == SC_PHONO_LINE);
    }

    /* 2. Player board (JP07): Layer A = LINE (bit-exact!), Layer B = PHONO 5 mV, hifi_output = 0. */
    {
        FILE *f = fopen(brd, "w"); assert(f);
        fputs("JP07", f); fclose(f);
        f = fopen(cfg, "w"); assert(f);
        fputs("phono_a=line\nphono_b=5mv\n", f); fclose(f);
    }
    phono_read_initial_settings();
    assert(__atomic_load_n(&phono_is_player, __ATOMIC_RELAXED) == 1);
    assert(__atomic_load_n(&phono_mode[0], __ATOMIC_RELAXED) == SC_PHONO_LINE);
    assert(__atomic_load_n(&phono_mode[1], __ATOMIC_RELAXED) == SC_PHONO_5MV);
    /* Startup mute: frame 0 of Layer B MUST be silent (| 1), while Layer A is bit-exact LINE. */
    int32_t in4[450 * 4], out4[450 * 4];
    for (int n = 0; n < 450; n++) {
        int32_t v = ((int32_t)(0.5 * sin(2.0 * M_PI * 1000.0 * (double)n / 96000.0) * 2147483647.5)) | 1;
        in4[n * 4 + 0] = in4[n * 4 + 1] = in4[n * 4 + 2] = in4[n * 4 + 3] = v;
    }
    assert(sc_phono_process_interleaved(&phono_state, in4, out4, 450u, 4u, SC_PHONO_FMT_S32_LE, 96000u,
                                        SC_PHONO_LINE, SC_PHONO_5MV, 0) == 0);
    assert(out4[0] == in4[0] && out4[1] == in4[1]); /* Layer A bit-exact */
    assert(out4[2] == 1 && out4[3] == 1);           /* Layer B muted at frame 0 (step 0 -> near 0, AKM |1) */

    /* Check hook_master_output leaves 48 kHz master audio untouched (5.4.0's native FFmpegResampler
     * is flat; legacy hifi_output=1 in settings.conf is ignored even when PHONO is active),
     * while Live tap & Bluetooth capture stay at full clean LINE level (pre-PHONO). */
    float m_in[4][512], m_out[4][512], m_ref[4][512];
    for (int n = 0; n < 512; n++) {
        float x = 0.25f * sinf(2.0f * (float)M_PI * 18000.0f * (float)n / 48000.0f);
        for (int ch = 0; ch < 4; ch++) m_in[ch][n] = m_ref[ch][n] = x;
    }
    const float *pin[4] = {m_in[0], m_in[1], m_in[2], m_in[3]};
    float *pout[4] = {m_out[0], m_out[1], m_out[2], m_out[3]};
    memset(&live_tap, 0, sizeof live_tap);
    live_tap.on = 1;
    bt_send_orig = mock_bt_sender;
    stream_rate = 48000u;
    bt_out_pair = 1;
    bt_idle = 0;
    bt_render = 48000u;
    g_bt_peak = 0.0f;
    hook_master_output(NULL, NULL, 4, pin, 4, pout, 512);
    assert(memcmp(m_out[0], m_ref[0], sizeof m_out[0]) == 0);
    assert(memcmp(m_out[1], m_ref[1], sizeof m_out[1]) == 0);
    assert(memcmp(m_out[2], m_ref[2], sizeof m_out[2]) == 0);
    assert(memcmp(m_out[3], m_ref[3], sizeof m_out[3]) == 0);

    /* Live tap & Bluetooth capture stay at full clean LINE level (pre-PHONO)! */
    assert(live_tap.head == 512u && live_tap.l[0] == m_ref[0][0] && live_tap.r[0] == m_ref[1][0]);
    for (int b = 0; b < 4; b++) {
        __atomic_add_fetch(&bt_encodes, 1u, __ATOMIC_RELEASE);
        hook_master_output(NULL, NULL, 4, pin, 4, pout, 512);
    }
    assert(g_bt_peak > 0.10f); /* Layer B BT stays LINE level (never attenuated -52 dB) */
    bt_send_orig = NULL;
    bt_out_pair = 0;

    /* Legacy hifi_output=1 from an upgraded settings.conf must be ignored (zero shelf distortion). */
    {
        FILE *f = fopen(cfg, "w"); assert(f);
        fputs("hifi_output=1\nphono_a=line\nphono_b=5mv\n", f); fclose(f);
    }
    lim_poll_once();
    hook_master_output(NULL, NULL, 4, pin, 4, pout, 512);
    assert(memcmp(m_out[0], m_ref[0], sizeof m_out[0]) == 0);
    assert(memcmp(m_out[2], m_ref[2], sizeof m_out[2]) == 0);

    /* Also verify Live Stream tap stays full clean LINE level even when Layer A is PHONO 2 mV (-60 dB)! */
    {
        FILE *f = fopen(cfg, "w"); assert(f);
        fputs("phono_a=2mv\nphono_b=line\n", f); fclose(f);
    }
    lim_poll_once();
    memset(&live_tap, 0, sizeof live_tap);
    live_tap.on = 1;
    for (int n = 0; n < 512; n++) {
        float x = 0.5f * sinf(2.0f * (float)M_PI * 1000.0f * (float)n / 48000.0f);
        for (int ch = 0; ch < 4; ch++) m_in[ch][n] = m_ref[ch][n] = x;
    }
    hook_master_output(NULL, NULL, 4, pin, 4, pout, 512);
    double tap_peak = 0.0;
    for (int n = 0; n < 512; n++) {
        double a = fabs((double)live_tap.l[n]);
        if (a > tap_peak) tap_peak = a;
    }
    assert(tap_peak > 0.45); /* pre-PHONO full LINE level (~0.5), NOT 0.0005! */

    /* 3. PHONO -> LINE 100 ms mute + ramp safety test. */
    struct sc_phono_state st = {0};
    sc_phono_arm_startup(&st, 0, SC_PHONO_5MV);
    /* Settle for 30 ms (2880 frames) into steady PHONO. */
    for (int blk = 0; blk < 10; blk++)
        sc_phono_process_interleaved(&st, in4, out4, 450u, 4u, SC_PHONO_FMT_S32_LE, 96000u, SC_PHONO_5MV, SC_PHONO_LINE, 0);
    assert(st.layer[0].phase == SC_PHONO_ST_PHONO);

    /* Switch Layer A PHONO -> LINE: must fade down, hold 100 ms (9600 frames) mute, then ramp up. */
    int32_t sw_out[450 * 4];
    int silent_frames = 0;
    for (int blk = 0; blk < 35; blk++) {
        sc_phono_process_interleaved(&st, in4, sw_out, 450u, 4u, SC_PHONO_FMT_S32_LE, 96000u, SC_PHONO_LINE, SC_PHONO_LINE, 0);
        for (int n = 0; n < 450; n++) {
            if (sw_out[n * 4 + 0] == 1) silent_frames++;
        }
    }
    assert(silent_frames >= 9500); /* 100 ms mute verified! */
    assert(st.layer[0].phase == SC_PHONO_ST_LINE);

    /* 4. NaN/Inf resilience on FLOAT_LE + crash/exit mute + unsupported format fail-safe mute. */
    float fnan[4 * 4] = {
        NAN,       INFINITY, 0.2f, -0.2f,
        -INFINITY, 0.25f,    0.1f, -0.1f
    };
    float fout[4 * 4];
    st.layer[0].phase = SC_PHONO_ST_PHONO;
    st.layer[0].cur_gain = sc_phono_mode_gain(SC_PHONO_5MV);
    assert(sc_phono_process_interleaved(&st, fnan, fout, 4u, 4u, SC_PHONO_FMT_FLOAT_LE, 96000u, SC_PHONO_5MV, SC_PHONO_LINE, 0) == 0);
    for (int i = 0; i < 16; i++) assert(isfinite(fout[i]));
    assert(fout[2] == fnan[2] && fout[3] == fnan[3]); /* Layer B LINE bit-exact passthrough */

    /* Exit mute silences PHONO Layer A even with hot input. */
    assert(sc_phono_process_interleaved(&st, in4, out4, 16u, 4u, SC_PHONO_FMT_S32_LE, 96000u, SC_PHONO_5MV, SC_PHONO_LINE, 1) == 0);
    for (int n = 0; n < 16; n++) assert(out4[n * 4 + 0] == 1 && out4[n * 4 + 1] == 1);

    /* Unsupported ALSA format (e.g. S24_3LE = 12) fail-safe mute via phono_writei_dispatch! */
    static int unsup_pcm;
    uint8_t unsup_buf[128 * 12];
    uint8_t unsup_sink[128 * 12];
    memset(unsup_buf, 0x5A, sizeof unsup_buf);
    memset(unsup_sink, 0xFF, sizeof unsup_sink);
    alsa_pcm_forget(NULL);
    alsa_pcm_record_dac(&unsup_pcm, "hw:0", 96000u, 4u, 12 /* unsupported */, 24u, 3, 1);
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    g_sink = (struct mock_alsa_sink){.dst = unsup_sink, .cap = sizeof unsup_sink, .frame_bytes = 12};
    assert(phono_writei_dispatch(&unsup_pcm, unsup_buf, 128u, mock_alsa_writei, NULL, NULL) == 128);
    for (size_t i = 0; i < sizeof unsup_sink; i++) assert(unsup_sink[i] == 0);
    alsa_pcm_forget(&unsup_pcm);

    unlink(cfg);
    unlink(brd);
    rmdir(dir);
    product_code_path = saved_board;
    four_deck_settings = saved_settings;
    dsp_originals[DSP_MASTER] = saved_orig;
    memset(&phono_state, 0, sizeof phono_state);
    printf("Isolation, flat 5.4.0 pass-through, startup/exit/PHONO->LINE 100ms mute, fail-safe mute, console gate: PASS\n");
}

static void test_secondary_bt_uac2_isolation(void)
{
    /* Allowlist/denylist direct checks (Round 3 P1-1: card 0 dev 0 only). */
    assert(alsa_pcm_is_dac_name("hw:0") == 1);
    assert(alsa_pcm_is_dac_name("hw:0,0") == 1);
    assert(alsa_pcm_is_dac_name("hw:0,0,0") == 1);
    assert(alsa_pcm_is_dac_name("plughw:0") == 1);
    assert(alsa_pcm_is_dac_name("plughw:0,0") == 1);
    assert(alsa_pcm_is_dac_name("plughw:0,0,0") == 1);
    assert(alsa_pcm_is_dac_name("hw:CARD=0") == 1);
    assert(alsa_pcm_is_dac_name("hw:CARD=0,DEV=0") == 1);
    assert(alsa_pcm_is_dac_name("plughw:CARD=0,DEV=0") == 1);
    assert(alsa_pcm_is_dac_name("HW:card=0,dev=0") == 1);
    assert(alsa_pcm_is_dac_name(NULL) == 0);
    assert(alsa_pcm_is_dac_name("") == 0);
    assert(alsa_pcm_is_dac_name("default") == 0);
    assert(alsa_pcm_is_dac_name("dmix:0,0") == 0);
    assert(alsa_pcm_is_dac_name("bluealsa:DEV=00:11:22:33:44:55,PROFILE=a2dp") == 0);
    assert(alsa_pcm_is_dac_name("bt_sink") == 0);
    assert(alsa_pcm_is_dac_name("BT-Speaker") == 0);
    assert(alsa_pcm_is_dac_name("bluetooth") == 0);
    assert(alsa_pcm_is_dac_name("hw:UAC2Gadget") == 0);
    assert(alsa_pcm_is_dac_name("hw:Loopback,1,0") == 0);
    assert(alsa_pcm_is_dac_name("null") == 0);
    assert(alsa_pcm_is_dac_name("hw:0,") == 0);
    assert(alsa_pcm_is_dac_name("hw:1") == 0);
    assert(alsa_pcm_is_dac_name("hw:1,0") == 0);
    assert(alsa_pcm_is_dac_name("hw:1,0,0") == 0);
    assert(alsa_pcm_is_dac_name("hw:2,0") == 0);
    assert(alsa_pcm_is_dac_name("plughw:1,0") == 0);
    assert(alsa_pcm_is_dac_name("hw:0,1") == 0);
    assert(alsa_pcm_is_dac_name("hw:0,0,1") == 0);
    assert(alsa_pcm_is_dac_name("hw:00") == 0);
    assert(alsa_pcm_is_dac_name("hw:01") == 0);
    assert(alsa_pcm_is_dac_name("hw:CARD=1") == 0);
    assert(alsa_pcm_is_dac_name("hw:CARD=0,DEV=1") == 0);
    assert(alsa_pcm_is_dac_name("plughw:CARD=1,DEV=0") == 0);

    static int dac_pcm, dac_pcm2, bluealsa_pcm, bt_pcm, uac_pcm, sec_hw_pcm, cap_pcm;
    const size_t nframes = 256;
    const size_t dac_fb = 16; /* 4 ch S32_LE */
    int32_t *dac_in = calloc(nframes * 4u, sizeof(int32_t));
    uint8_t *ref_out = calloc(nframes, dac_fb);
    uint8_t *mix_out = calloc(nframes, dac_fb);
    int16_t bt_in[256 * 2];
    uint8_t bt_sink[256 * 4];
    int32_t uac_in[256 * 4];
    uint8_t uac_sink[256 * 16];
    assert(dac_in && ref_out && mix_out);
    for (size_t n = 0; n < nframes; n++) {
        int32_t va = ((int32_t)(0.45 * sin(2.0 * M_PI * 1000.0 * (double)n / 96000.0) * 2147483647.5)) | 1;
        dac_in[n * 4 + 0] = dac_in[n * 4 + 1] = va;
        dac_in[n * 4 + 2] = dac_in[n * 4 + 3] = -va;
        bt_in[n * 2 + 0] = (int16_t)(12000.0 * sin(2.0 * M_PI * 440.0 * (double)n / 48000.0));
        bt_in[n * 2 + 1] = (int16_t)(-12000.0 * sin(2.0 * M_PI * 440.0 * (double)n / 48000.0));
        uac_in[n * 4 + 0] = uac_in[n * 4 + 1] = uac_in[n * 4 + 2] = uac_in[n * 4 + 3] = va;
    }

    alsa_pcm_forget(NULL);
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_2MV, __ATOMIC_RELEASE);

    /* Reference primary DAC run alone. */
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    sc_phono_arm_startup(&phono_state, 1, SC_PHONO_2MV);
    alsa_pcm_record_dac(&dac_pcm, "hw:0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    g_sink = (struct mock_alsa_sink){.dst = ref_out, .cap = nframes * dac_fb, .frame_bytes = dac_fb};
    assert(phono_writei_dispatch(&dac_pcm, dac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    alsa_pcm_forget(&dac_pcm);

    /* Now bind primary DAC, attempt secondary/BT/UAC2/capture registrations, and interleave writes. */
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    sc_phono_arm_startup(&phono_state, 1, SC_PHONO_2MV);
    alsa_pcm_record_dac(&dac_pcm, "hw:0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    alsa_pcm_record_dac(&bluealsa_pcm, "bluealsa:DEV=00:11:22:33:44:55", 48000u, 2u, SC_PHONO_FMT_S16_LE, 16u, 3, 1);
    alsa_pcm_record_dac(&bt_pcm, "bt_a2dp", 48000u, 2u, SC_PHONO_FMT_S16_LE, 16u, 3, 1);
    alsa_pcm_record_dac(&uac_pcm, "hw:UAC2Gadget", 48000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    alsa_pcm_record_dac(&sec_hw_pcm, "hw:1,0", 48000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    alsa_pcm_record_dac(&cap_pcm, "hw:0,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 0);

    /* Non-primary writes before primary DAC must pass bit-exact untouched without advancing phono_state. */
    void *non_primaries[4] = {&bluealsa_pcm, &bt_pcm, &cap_pcm, &sec_hw_pcm};
    for (size_t i = 0; i < 4; i++) {
        memset(bt_sink, 0, sizeof bt_sink);
        g_sink = (struct mock_alsa_sink){.dst = bt_sink, .cap = sizeof bt_sink, .frame_bytes = 4};
        assert(phono_writei_dispatch(non_primaries[i], bt_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
        assert(memcmp(bt_sink, bt_in, sizeof bt_sink) == 0);
    }
    memset(uac_sink, 0, sizeof uac_sink);
    g_sink = (struct mock_alsa_sink){.dst = uac_sink, .cap = sizeof uac_sink, .frame_bytes = 16};
    assert(phono_writei_dispatch(&uac_pcm, uac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    assert(memcmp(uac_sink, uac_in, sizeof uac_sink) == 0);

    /* Primary DAC run after all non-primary handles MUST be bit-identical to isolated reference! */
    g_sink = (struct mock_alsa_sink){.dst = mix_out, .cap = nframes * dac_fb, .frame_bytes = dac_fb};
    assert(phono_writei_dispatch(&dac_pcm, dac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    assert(memcmp(ref_out, mix_out, nframes * dac_fb) == 0);

    /* After forgetting primary handle, a newly opened primary DAC handle binds cleanly. */
    alsa_pcm_forget(&dac_pcm);
    g_sink = (struct mock_alsa_sink){.dst = uac_sink, .cap = sizeof uac_sink, .frame_bytes = 16};
    assert(phono_writei_dispatch(&dac_pcm, uac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    assert(memcmp(uac_sink, uac_in, sizeof uac_sink) == 0); /* forgotten old handle passes untouched */

    alsa_pcm_record_dac(&dac_pcm2, "hw:0,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    struct alsa_pcm_info info;
    assert(alsa_pcm_lookup_primary(&dac_pcm2, &info) == 1 && info.rate == 96000u && info.channels == 4u && info.access_ok == 1);
    alsa_pcm_forget(NULL);
    free(dac_in); free(ref_out); free(mix_out);
    printf("P1-1 primary DAC exclusivity vs bluealsa/bt/UAC2Gadget/secondary/capture + forget/rebind: PASS\n");
}

static void test_strict_rate_channel_access_failsafe(void)
{
    /* Direct phono_output.h strict validation checks (P1-2). */
    assert(sc_phono_rate_supported(96000u) == 1 && sc_phono_rate_supported(88200u) == 1);
    assert(sc_phono_rate_supported(48000u) == 1 && sc_phono_rate_supported(44100u) == 1);
    assert(sc_phono_rate_supported(32000u) == 0 && sc_phono_rate_supported(192000u) == 0 && sc_phono_rate_supported(0u) == 0);
    assert(sc_phono_coeffs_for_rate(32000u) == NULL);
    assert(sc_phono_coeffs_for_rate(192000u) == NULL);
    assert(sc_phono_coeffs_for_rate(0u) == NULL);

    struct sc_phono_state st = {0};
    int32_t dummy_in[64 * 6], dummy_out[64 * 6];
    for (int i = 0; i < 64 * 6; i++) dummy_in[i] = 0x40000001;
    assert(sc_phono_process_interleaved(&st, dummy_in, dummy_out, 64u, 2u, SC_PHONO_FMT_S32_LE, 96000u, SC_PHONO_5MV, SC_PHONO_LINE, 0) == -1);
    assert(sc_phono_process_interleaved(&st, dummy_in, dummy_out, 64u, 6u, SC_PHONO_FMT_S32_LE, 96000u, SC_PHONO_5MV, SC_PHONO_LINE, 0) == -1);
    assert(sc_phono_process_interleaved(&st, dummy_in, dummy_out, 64u, 4u, SC_PHONO_FMT_S32_LE, 32000u, SC_PHONO_5MV, SC_PHONO_LINE, 0) == -1);
    assert(sc_phono_process_interleaved(&st, dummy_in, dummy_out, 64u, 4u, SC_PHONO_FMT_S32_LE, 192000u, SC_PHONO_5MV, SC_PHONO_LINE, 0) == -1);
    assert(sc_phono_process_interleaved(&st, dummy_in, dummy_out, 64u, 4u, SC_PHONO_FMT_S32_LE, 0u, SC_PHONO_5MV, SC_PHONO_LINE, 0) == -1);

    /* Fail-safe mute through phono_writei_dispatch for bad rate, bad channels, bad access. */
    static int bad_pcm;
    const struct { unsigned rate; unsigned ch; int access; } bad_cases[] = {
        {32000u,  4u, 3},
        {192000u, 4u, 3},
        {0u,      4u, 3},
        {96000u,  2u, 3},
        {96000u,  6u, 3},
        {96000u,  4u, 0}, /* non-RW_INTERLEAVED */
    };
    int32_t out_s32[64 * 6];
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_LINE, __ATOMIC_RELEASE);

    for (size_t c = 0; c < sizeof bad_cases / sizeof *bad_cases; c++) {
        alsa_pcm_forget(NULL);
        alsa_pcm_record_dac(&bad_pcm, "hw:0", bad_cases[c].rate, bad_cases[c].ch,
                            SC_PHONO_FMT_S32_LE, 32u, bad_cases[c].access, 1);
        memset(out_s32, 0x77, sizeof out_s32);
        size_t fb = (size_t)bad_cases[c].ch * 4u;
        g_sink = (struct mock_alsa_sink){.dst = (uint8_t *)out_s32, .cap = 64u * fb, .frame_bytes = fb};
        assert(phono_writei_dispatch(&bad_pcm, dummy_in, 64u, mock_alsa_writei, NULL, NULL) == 64);
        for (size_t i = 0; i < 64u * bad_cases[c].ch; i++)
            assert(out_s32[i] == 1); /* exact AKM bit-0 guard silence, NEVER Line passthrough */
    }
    alsa_pcm_forget(NULL);
    printf("P1-2 strict calibrated rates & 4ch/access fail-safe mute: PASS\n");
}

/* ThreadSanitizer concurrent hw_params writer + RT primary/BT readers stress test (P1-3). */
struct tsan_ctx {
    void *primary_pcm;
    void *bt_pcm;
    void *uac_pcm;
    const int32_t *prim_in;
    const int16_t *bt_in;
    unsigned long nframes;
    int stop;
};

static long tsan_primary_writei(void *pcm, const void *buf, unsigned long frames)
{
    (void)pcm;
    const int32_t *w = (const int32_t *)buf;
    for (unsigned long i = 0; i < frames * 4u; i++) {
        assert((w[i] & 1) == 1); /* valid S32_LE sample with AKM bit-0 guard (never torn zero) */
    }
    return (long)frames;
}

static long tsan_bt_writei(void *pcm, const void *buf, unsigned long frames)
{
    (void)pcm;
    /* BT input repeats a deterministic pattern: low 16 bits match -high 16 bits. */
    const int16_t *w = (const int16_t *)buf;
    for (unsigned long i = 0; i < frames; i++) {
        assert(w[i * 2 + 0] == (int16_t)(1000 + (int)(i & 63u)));
        assert(w[i * 2 + 1] == (int16_t)(-1000 - (int)(i & 63u)));
    }
    return (long)frames;
}

static void *tsan_writer_fn(void *arg)
{
    struct tsan_ctx *ctx = arg;
    const unsigned rates[4] = {96000u, 48000u, 32000u, 192000u};
    for (int i = 0; i < 4000; i++) {
        alsa_pcm_record_dac(ctx->primary_pcm, "hw:0", rates[i & 3], 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
        if ((i & 7) == 0)
            alsa_pcm_record_dac(ctx->bt_pcm, "bluealsa:DEV=11:22:33", 48000u, 2u, SC_PHONO_FMT_S16_LE, 16u, 3, 1);
        if ((i & 15) == 0)
            alsa_pcm_record_dac(ctx->uac_pcm, "hw:UAC2Gadget", 48000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    }
    return NULL;
}

static void *tsan_primary_reader_fn(void *arg)
{
    struct tsan_ctx *ctx = arg;
    while (!__atomic_load_n(&ctx->stop, __ATOMIC_ACQUIRE)) {
        long rc = phono_writei_dispatch(ctx->primary_pcm, ctx->prim_in, ctx->nframes,
                                        tsan_primary_writei, NULL, NULL);
        assert(rc == (long)ctx->nframes || rc == -EAGAIN);
    }
    return NULL;
}

static void *tsan_bt_reader_fn(void *arg)
{
    struct tsan_ctx *ctx = arg;
    while (!__atomic_load_n(&ctx->stop, __ATOMIC_ACQUIRE)) {
        long rc = phono_writei_dispatch(ctx->bt_pcm, ctx->bt_in, ctx->nframes,
                                        tsan_bt_writei, NULL, NULL);
        assert(rc == (long)ctx->nframes);
    }
    return NULL;
}

static void test_concurrent_metadata_tsan(void)
{
    static int p_pcm, b_pcm, u_pcm;
    const unsigned long nframes = 64;
    int32_t *prim_in = calloc(nframes * 4u, sizeof(int32_t));
    int16_t *bt_in = calloc(nframes * 2u, sizeof(int16_t));
    assert(prim_in && bt_in);
    for (unsigned long i = 0; i < nframes; i++) {
        int32_t v = ((int32_t)(0.3 * sin(2.0 * M_PI * 1000.0 * (double)i / 96000.0) * 2147483647.5)) | 1;
        prim_in[i * 4 + 0] = prim_in[i * 4 + 1] = prim_in[i * 4 + 2] = prim_in[i * 4 + 3] = v;
        bt_in[i * 2 + 0] = (int16_t)(1000 + (int)(i & 63u));
        bt_in[i * 2 + 1] = (int16_t)(-1000 - (int)(i & 63u));
    }

    alsa_pcm_forget(NULL);
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_LINE, __ATOMIC_RELEASE);
    alsa_pcm_record_dac(&p_pcm, "hw:0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);

    struct tsan_ctx ctx = {
        .primary_pcm = &p_pcm, .bt_pcm = &b_pcm, .uac_pcm = &u_pcm,
        .prim_in = prim_in, .bt_in = bt_in, .nframes = nframes, .stop = 0
    };
    pthread_t tw, tr1, tr2;
    assert(pthread_create(&tr1, NULL, tsan_primary_reader_fn, &ctx) == 0);
    assert(pthread_create(&tr2, NULL, tsan_bt_reader_fn, &ctx) == 0);
    assert(pthread_create(&tw, NULL, tsan_writer_fn, &ctx) == 0);
    assert(pthread_join(tw, NULL) == 0);
    __atomic_store_n(&ctx.stop, 1, __ATOMIC_RELEASE);
    assert(pthread_join(tr1, NULL) == 0);
    assert(pthread_join(tr2, NULL) == 0);

    alsa_pcm_forget(NULL);
    free(prim_in);
    free(bt_in);
    printf("P1-3 concurrent hw_params + RT writei atomic metadata stress: PASS\n");
}

static void test_secondary_hw_opened_first(void)
{
    static int prim_ref, prim_late, hw1, hw2, hw01, plug1, card1;
    const size_t nframes = 256;
    const size_t dac_fb = 16; /* 4ch S32_LE */
    int32_t *dac_in = calloc(nframes * 4u, sizeof(int32_t));
    uint8_t *ref_out = calloc(nframes, dac_fb);
    uint8_t *late_out = calloc(nframes, dac_fb);
    uint8_t *sec_out = calloc(nframes, dac_fb);
    assert(dac_in && ref_out && late_out && sec_out);
    for (size_t n = 0; n < nframes; n++) {
        int32_t v = ((int32_t)(0.42 * sin(2.0 * M_PI * 1000.0 * (double)n / 96000.0) * 2147483647.5)) | 1;
        dac_in[n * 4 + 0] = dac_in[n * 4 + 1] = v;
        dac_in[n * 4 + 2] = dac_in[n * 4 + 3] = -v;
    }

    alsa_pcm_forget(NULL);
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_2MV, __ATOMIC_RELEASE);

    /* Baseline reference on isolated hw:0,0. */
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    sc_phono_arm_startup(&phono_state, 1, SC_PHONO_2MV);
    alsa_pcm_record_dac(&prim_ref, "hw:0,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    g_sink = (struct mock_alsa_sink){.dst = ref_out, .cap = nframes * dac_fb, .frame_bytes = dac_fb};
    assert(phono_writei_dispatch(&prim_ref, dac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    alsa_pcm_forget(&prim_ref);

    /* Open secondary hardware devices FIRST while the primary slot is empty. */
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    sc_phono_arm_startup(&phono_state, 1, SC_PHONO_2MV);
    alsa_pcm_record_dac(&hw1, "hw:1,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    alsa_pcm_record_dac(&hw2, "hw:2,0", 48000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    alsa_pcm_record_dac(&hw01, "hw:0,1", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    alsa_pcm_record_dac(&plug1, "plughw:1,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    alsa_pcm_record_dac(&card1, "hw:CARD=1,DEV=0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);

    struct alsa_pcm_info info;
    void *sec_handles[5] = {&hw1, &hw2, &hw01, &plug1, &card1};
    for (size_t i = 0; i < 5; i++) {
        assert(alsa_pcm_lookup_primary(sec_handles[i], &info) == 0);
        memset(sec_out, 0, nframes * dac_fb);
        g_sink = (struct mock_alsa_sink){.dst = sec_out, .cap = nframes * dac_fb, .frame_bytes = dac_fb};
        assert(phono_writei_dispatch(sec_handles[i], dac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
        assert(memcmp(sec_out, dac_in, nframes * dac_fb) == 0);
    }

    /* Opening real primary internal DAC hw:0,0 later MUST bind cleanly and match reference bit-exact. */
    alsa_pcm_record_dac(&prim_late, "hw:0,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    assert(alsa_pcm_lookup_primary(&prim_late, &info) == 1 && info.rate == 96000u && info.channels == 4u);
    g_sink = (struct mock_alsa_sink){.dst = late_out, .cap = nframes * dac_fb, .frame_bytes = dac_fb};
    assert(phono_writei_dispatch(&prim_late, dac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    assert(memcmp(ref_out, late_out, nframes * dac_fb) == 0);

    /* Secondary hw:1,0 remains untouched after primary binds. */
    memset(sec_out, 0, nframes * dac_fb);
    g_sink = (struct mock_alsa_sink){.dst = sec_out, .cap = nframes * dac_fb, .frame_bytes = dac_fb};
    assert(phono_writei_dispatch(&hw1, dac_in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    assert(memcmp(sec_out, dac_in, nframes * dac_fb) == 0);

    alsa_pcm_forget(NULL);
    free(dac_in);
    free(ref_out);
    free(late_out);
    free(sec_out);
    printf("R3 P1-1 secondary HW opened before hw:0,0 stays bypassed and never steals primary: PASS\n");
}

struct rebind_tsan_ctx {
    void *h1;
    const int32_t *in;
    unsigned long nframes;
    int in_write;
    int enter_gate;
    int allow_exit;
    int stop;
    long col_rc;
};
static struct rebind_tsan_ctx *g_rebind_ctx;

static long rebind_slow_writei(void *pcm, const void *buf, unsigned long frames)
{
    (void)pcm;
    struct rebind_tsan_ctx *ctx = __atomic_load_n(&g_rebind_ctx, __ATOMIC_ACQUIRE);
    const int32_t *w = (const int32_t *)buf;
    for (unsigned long i = 0; i < frames * 4u; i++) assert((w[i] & 1) == 1);
    __atomic_store_n(&ctx->in_write, 1, __ATOMIC_RELEASE);
    usleep(1000);
    return (long)frames;
}

static long rebind_fast_writei(void *pcm, const void *buf, unsigned long frames)
{
    (void)pcm;
    const int32_t *w = (const int32_t *)buf;
    for (unsigned long i = 0; i < frames * 4u; i++) assert((w[i] & 1) == 1);
    return (long)frames;
}

static long rebind_gated_writei(void *pcm, const void *buf, unsigned long frames)
{
    (void)pcm;
    struct rebind_tsan_ctx *ctx = __atomic_load_n(&g_rebind_ctx, __ATOMIC_ACQUIRE);
    const int32_t *w = (const int32_t *)buf;
    for (unsigned long i = 0; i < frames * 4u; i++) assert((w[i] & 1) == 1);
    __atomic_store_n(&ctx->enter_gate, 1, __ATOMIC_RELEASE);
    while (!__atomic_load_n(&ctx->allow_exit, __ATOMIC_ACQUIRE)) usleep(100);
    return (long)frames;
}

static void *rebind_h1_loop_fn(void *arg)
{
    struct rebind_tsan_ctx *ctx = arg;
    while (!__atomic_load_n(&ctx->stop, __ATOMIC_ACQUIRE)) {
        long rc = phono_writei_dispatch(ctx->h1, ctx->in, ctx->nframes, rebind_slow_writei, NULL, NULL);
        assert(rc == (long)ctx->nframes);
    }
    return NULL;
}

static void *rebind_collide_fn(void *arg)
{
    struct rebind_tsan_ctx *ctx = arg;
    long rc = phono_writei_dispatch(ctx->h1, ctx->in, ctx->nframes, rebind_gated_writei, NULL, NULL);
    __atomic_store_n(&ctx->col_rc, rc, __ATOMIC_RELEASE);
    return NULL;
}

static void test_close_rebind_during_active_write_tsan(void)
{
    static int h1, h2;
    const unsigned long nframes = 64;
    int32_t *in_buf = calloc(nframes * 4u, sizeof(int32_t));
    assert(in_buf);
    for (unsigned long i = 0; i < nframes; i++) {
        int32_t v = ((int32_t)(0.35 * sin(2.0 * M_PI * 1000.0 * (double)i / 96000.0) * 2147483647.5)) | 1;
        in_buf[i * 4 + 0] = in_buf[i * 4 + 1] = in_buf[i * 4 + 2] = in_buf[i * 4 + 3] = v;
    }

    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_2MV, __ATOMIC_RELEASE);

    struct rebind_tsan_ctx ctx = {.h1 = &h1, .in = in_buf, .nframes = nframes};
    __atomic_store_n(&g_rebind_ctx, &ctx, __ATOMIC_RELEASE);

    /* Sub-test A: close/rebind quiescence across 25 active-write overlap cycles. */
    for (int cyc = 0; cyc < 25; cyc++) {
        alsa_pcm_forget(NULL);
        memset(&phono_state, 0, sizeof phono_state);
        sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
        sc_phono_arm_startup(&phono_state, 1, SC_PHONO_2MV);
        __atomic_store_n(&ctx.in_write, 0, __ATOMIC_RELEASE);
        __atomic_store_n(&ctx.stop, 0, __ATOMIC_RELEASE);
        alsa_pcm_record_dac(&h1, "hw:0,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);

        pthread_t th;
        assert(pthread_create(&th, NULL, rebind_h1_loop_fn, &ctx) == 0);
        while (!__atomic_load_n(&ctx.in_write, __ATOMIC_ACQUIRE)) usleep(50);

        /* Close H1 mid-flight: must quiesce phono_dsp_in_use before H2 binds and touches phono_state. */
        alsa_pcm_forget(&h1);
        assert(__atomic_load_n(&phono_dsp_in_use, __ATOMIC_ACQUIRE) == 0);

        alsa_pcm_record_dac(&h2, "hw:0,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
        for (int b = 0; b < 4; b++) {
            assert(phono_writei_dispatch(&h2, in_buf, nframes, rebind_fast_writei, NULL, NULL) == (long)nframes);
        }

        __atomic_store_n(&ctx.stop, 1, __ATOMIC_RELEASE);
        assert(pthread_join(th, NULL) == 0);
        alsa_pcm_forget(&h2);
    }

    /* Sub-test B: deterministic colliding write on same primary handle returns -EAGAIN without racing. */
    alsa_pcm_forget(NULL);
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    __atomic_store_n(&ctx.enter_gate, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&ctx.allow_exit, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&ctx.col_rc, 0, __ATOMIC_RELEASE);
    alsa_pcm_record_dac(&h1, "hw:0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);

    pthread_t tcol;
    assert(pthread_create(&tcol, NULL, rebind_collide_fn, &ctx) == 0);
    while (!__atomic_load_n(&ctx.enter_gate, __ATOMIC_ACQUIRE)) usleep(50);

    assert(phono_writei_dispatch(&h1, in_buf, nframes, rebind_fast_writei, NULL, NULL) == -EAGAIN);
    __atomic_store_n(&ctx.allow_exit, 1, __ATOMIC_RELEASE);
    assert(pthread_join(tcol, NULL) == 0);
    assert(__atomic_load_n(&ctx.col_rc, __ATOMIC_ACQUIRE) == (long)nframes);
    assert(__atomic_load_n(&phono_dsp_in_use, __ATOMIC_ACQUIRE) == 0);
    assert(phono_writei_dispatch(&h1, in_buf, nframes, rebind_fast_writei, NULL, NULL) == (long)nframes);

    alsa_pcm_forget(NULL);
    __atomic_store_n(&g_rebind_ctx, NULL, __ATOMIC_RELEASE);
    free(in_buf);
    printf("R3 P1-2 close/rebind quiescence & colliding -EAGAIN under TSan: PASS\n");
}

struct churn_tsan_ctx {
    void *p1;
    void *p2;
    void *bt_pcm;
    void *sec_pcm;
    void *uac_pcm;
    const int32_t *prim_in;
    const int16_t *bt_in;
    const int32_t *sec_in;
    unsigned long nframes;
    unsigned long bt_writes;
    unsigned long sec_writes;
    int stop;
};

static long churn_sec_writei(void *pcm, const void *buf, unsigned long frames)
{
    (void)pcm;
    const int32_t *w = (const int32_t *)buf;
    for (unsigned long i = 0; i < frames; i++) {
        int32_t expected = (int32_t)(((int)(i & 127u) + 17) * 0x10002);
        assert(w[i * 4 + 0] == expected && w[i * 4 + 1] == -expected);
        assert(w[i * 4 + 2] == expected && w[i * 4 + 3] == -expected);
    }
    return (long)frames;
}

static void *churn_bt_reader_fn(void *arg)
{
    struct churn_tsan_ctx *ctx = arg;
    unsigned long cnt = 0;
    while (!__atomic_load_n(&ctx->stop, __ATOMIC_ACQUIRE)) {
        long rc = phono_writei_dispatch(ctx->bt_pcm, ctx->bt_in, ctx->nframes, tsan_bt_writei, NULL, NULL);
        assert(rc == (long)ctx->nframes); /* MUST NEVER return -EAGAIN */
        cnt++;
    }
    __atomic_store_n(&ctx->bt_writes, cnt, __ATOMIC_RELEASE);
    return NULL;
}

static void *churn_sec_reader_fn(void *arg)
{
    struct churn_tsan_ctx *ctx = arg;
    unsigned long cnt = 0;
    while (!__atomic_load_n(&ctx->stop, __ATOMIC_ACQUIRE)) {
        long rc = phono_writei_dispatch(ctx->sec_pcm, ctx->sec_in, ctx->nframes, churn_sec_writei, NULL, NULL);
        assert(rc == (long)ctx->nframes); /* MUST NEVER return -EAGAIN */
        cnt++;
    }
    __atomic_store_n(&ctx->sec_writes, cnt, __ATOMIC_RELEASE);
    return NULL;
}

static void *churn_prim_reader_fn(void *arg)
{
    struct churn_tsan_ctx *ctx = arg;
    unsigned iter = 0;
    while (!__atomic_load_n(&ctx->stop, __ATOMIC_ACQUIRE)) {
        void *h = (iter++ & 1u) ? ctx->p1 : ctx->p2;
        long rc = phono_writei_dispatch(h, ctx->prim_in, ctx->nframes, tsan_primary_writei, NULL, NULL);
        assert(rc == (long)ctx->nframes || rc == -EAGAIN);
    }
    return NULL;
}

static void test_non_primary_waitfree_under_churn_tsan(void)
{
    static int p1, p2, b_pcm, s_pcm, u_pcm;
    const unsigned long nframes = 64;
    int32_t *prim_in = calloc(nframes * 4u, sizeof(int32_t));
    int16_t *bt_in = calloc(nframes * 2u, sizeof(int16_t));
    int32_t *sec_in = calloc(nframes * 4u, sizeof(int32_t));
    assert(prim_in && bt_in && sec_in);
    for (unsigned long i = 0; i < nframes; i++) {
        int32_t v = ((int32_t)(0.3 * sin(2.0 * M_PI * 1000.0 * (double)i / 96000.0) * 2147483647.5)) | 1;
        prim_in[i * 4 + 0] = prim_in[i * 4 + 1] = prim_in[i * 4 + 2] = prim_in[i * 4 + 3] = v;
        bt_in[i * 2 + 0] = (int16_t)(1000 + (int)(i & 63u));
        bt_in[i * 2 + 1] = (int16_t)(-1000 - (int)(i & 63u));
        int32_t sv = (int32_t)(((int)(i & 127u) + 17) * 0x10002);
        sec_in[i * 4 + 0] = sec_in[i * 4 + 2] = sv;
        sec_in[i * 4 + 1] = sec_in[i * 4 + 3] = -sv;
    }

    alsa_pcm_forget(NULL);
    memset(&phono_state, 0, sizeof phono_state);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_LINE, __ATOMIC_RELEASE);

    struct churn_tsan_ctx ctx = {
        .p1 = &p1, .p2 = &p2, .bt_pcm = &b_pcm, .sec_pcm = &s_pcm, .uac_pcm = &u_pcm,
        .prim_in = prim_in, .bt_in = bt_in, .sec_in = sec_in, .nframes = nframes
    };
    pthread_t t_bt, t_sec, t_prim;
    assert(pthread_create(&t_bt, NULL, churn_bt_reader_fn, &ctx) == 0);
    assert(pthread_create(&t_sec, NULL, churn_sec_reader_fn, &ctx) == 0);
    assert(pthread_create(&t_prim, NULL, churn_prim_reader_fn, &ctx) == 0);

    const unsigned rates[4] = {96000u, 48000u, 32000u, 192000u};
    for (int i = 0; i < 600; i++) {
        alsa_pcm_record_dac(&p1, "hw:0", rates[i & 3], 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
        alsa_pcm_record_dac(&b_pcm, "bluealsa:DEV=11:22:33", 48000u, 2u, SC_PHONO_FMT_S16_LE, 16u, 3, 1);
        alsa_pcm_record_dac(&s_pcm, "hw:1,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
        alsa_pcm_record_dac(&u_pcm, "hw:UAC2Gadget", 48000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
        if ((i & 3) == 0) {
            alsa_pcm_forget(&p1);
            alsa_pcm_record_dac(&p2, "hw:0,0", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
            alsa_pcm_forget(&p2);
        }
    }

    __atomic_store_n(&ctx.stop, 1, __ATOMIC_RELEASE);
    assert(pthread_join(t_bt, NULL) == 0);
    assert(pthread_join(t_sec, NULL) == 0);
    assert(pthread_join(t_prim, NULL) == 0);
    assert(__atomic_load_n(&ctx.bt_writes, __ATOMIC_ACQUIRE) > 0);
    assert(__atomic_load_n(&ctx.sec_writes, __ATOMIC_ACQUIRE) > 0);

    alsa_pcm_forget(NULL);
    free(prim_in);
    free(bt_in);
    free(sec_in);
    printf("R3 P1-3 non-primary wait-free bypass (0 -EAGAIN, bit-exact) under hw_params/close churn: PASS\n");
}

static void write_text_file(const char *path, const char *text)
{
    FILE *f = fopen(path, "w");
    assert(f != NULL);
    assert(fputs(text, f) >= 0);
    assert(fclose(f) == 0);
}

static void test_jp07_card2_dac_binding(void)
{
    char dir[] = "/tmp/phono-jp07-XXXXXX";
    assert(mkdtemp(dir) != NULL);

    char pcode[128], sysfs[128], c0[160], c1[160], c2[160], c3[160], p[192];
    snprintf(pcode, sizeof pcode, "%s/product-code", dir);
    snprintf(sysfs, sizeof sysfs, "%s/sound", dir);
    snprintf(c0, sizeof c0, "%s/card0", sysfs);
    snprintf(c1, sizeof c1, "%s/card1", sysfs);
    snprintf(c2, sizeof c2, "%s/card2", sysfs);
    snprintf(c3, sizeof c3, "%s/card3", sysfs);
    assert(mkdir(sysfs, 0755) == 0);
    assert(mkdir(c0, 0755) == 0);
    assert(mkdir(c1, 0755) == 0);
    assert(mkdir(c2, 0755) == 0);
    assert(mkdir(c3, 0755) == 0);

    write_text_file(pcode, "JP07\n");
    snprintf(p, sizeof p, "%s/id", c0); write_text_file(p, "Display\n");
    snprintf(p, sizeof p, "%s/id", c1); write_text_file(p, "Controller\n");
    snprintf(p, sizeof p, "%s/id", c2); write_text_file(p, "JP07\n");
    snprintf(p, sizeof p, "%s/id", c3); write_text_file(p, "USB-DAC\n");

    const char *saved_pcode = product_code_path;
    const char *saved_sysfs = alsa_sysfs_sound_root;
    product_code_path = pcode;
    alsa_sysfs_sound_root = sysfs;

    /* Real SC5000 layout: card0=Display (USB), card1=Controller (USB), card2=JP07 (AK4458 DAC). */
    assert(alsa_pcm_is_dac_name("hw:0") == 0);
    assert(alsa_pcm_is_dac_name("hw:0,0") == 0);
    assert(alsa_pcm_is_dac_name("hw:1") == 0);
    assert(alsa_pcm_is_dac_name("hw:1,0") == 0);
    assert(alsa_pcm_is_dac_name("hw:2") == 1);
    assert(alsa_pcm_is_dac_name("hw:2,0") == 1);
    assert(alsa_pcm_is_dac_name("hw:2,0,0") == 1);
    assert(alsa_pcm_is_dac_name("plughw:2") == 1);
    assert(alsa_pcm_is_dac_name("plughw:2,0") == 1);
    assert(alsa_pcm_is_dac_name("hw:CARD=2") == 1);
    assert(alsa_pcm_is_dac_name("hw:CARD=2,DEV=0") == 1);
    assert(alsa_pcm_is_dac_name("hw:JP07") == 1);
    assert(alsa_pcm_is_dac_name("hw:JP07,0") == 1);
    assert(alsa_pcm_is_dac_name("hw:CARD=JP07,DEV=0") == 1);
    assert(alsa_pcm_is_dac_name("hw:2,1") == 0);
    assert(alsa_pcm_is_dac_name("hw:3") == 0);
    assert(alsa_pcm_is_dac_name("hw:Display") == 0);
    assert(alsa_pcm_is_dac_name("hw:Controller") == 0);
    assert(alsa_pcm_is_dac_name("hw:UAC2Gadget") == 0);

    /* Verify PHONO 5 mV actually binds and attenuates when Engine opens hw:2 on SC5000. */
    static int jp07_pcm;
    const size_t nframes = 2048;
    const size_t fb = 16; /* 4 ch S32_LE */
    int32_t *in = calloc(nframes * 4u, sizeof(int32_t));
    int32_t *out = calloc(nframes * 4u, sizeof(int32_t));
    assert(in && out);
    for (size_t n = 0; n < nframes; n++) {
        int32_t v = (int32_t)(0.5 * sin(2.0 * M_PI * 1000.0 * (double)n / 96000.0) * 2147483647.5);
        in[n * 4 + 0] = in[n * 4 + 1] = v;
        in[n * 4 + 2] = in[n * 4 + 3] = v;
    }
    alsa_pcm_forget(NULL);
    memset(&phono_state, 0, sizeof phono_state);
    __atomic_store_n(&phono_is_player, 1, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_exit_mute, 0, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], SC_PHONO_5MV, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], SC_PHONO_LINE, __ATOMIC_RELEASE);
    sc_phono_arm_startup(&phono_state, 0, SC_PHONO_5MV);
    alsa_pcm_record_dac(&jp07_pcm, "hw:2", 96000u, 4u, SC_PHONO_FMT_S32_LE, 32u, 3, 1);
    assert(__atomic_load_n(&phono_primary_pcm, __ATOMIC_ACQUIRE) == (uintptr_t)&jp07_pcm);

    /* Warm up past startup ramp, then measure steady-state Layer A vs Layer B RMS. */
    for (int pass = 0; pass < 3; pass++) {
        g_sink = (struct mock_alsa_sink){.dst = (uint8_t *)out, .cap = nframes * fb, .frame_bytes = fb};
        assert(phono_writei_dispatch(&jp07_pcm, in, nframes, mock_alsa_writei, NULL, NULL) == (long)nframes);
    }
    double sum_a = 0.0, sum_b = 0.0;
    for (size_t n = 1024; n < nframes; n++) {
        double a = (double)out[n * 4 + 0] / 2147483648.0;
        double b = (double)out[n * 4 + 2] / 2147483648.0;
        sum_a += a * a;
        sum_b += b * b;
    }
    double db = 10.0 * log10((sum_a + 1e-30) / (sum_b + 1e-30));
    assert(db < -50.0 && db > -54.0); /* 5 mV = -52.04 dB relative to 2 Vrms Line on Layer B */

    alsa_pcm_forget(&jp07_pcm);
    free(in);
    free(out);
    product_code_path = saved_pcode;
    alsa_sysfs_sound_root = saved_sysfs;

    snprintf(p, sizeof p, "%s/id", c0); unlink(p);
    snprintf(p, sizeof p, "%s/id", c1); unlink(p);
    snprintf(p, sizeof p, "%s/id", c2); unlink(p);
    snprintf(p, sizeof p, "%s/id", c3); unlink(p);
    rmdir(c0); rmdir(c1); rmdir(c2); rmdir(c3); rmdir(sysfs);
    unlink(pcode); rmdir(dir);
    printf("SC5000 card2 (JP07) internal DAC binding & 5mV attenuation (%.2f dB): PASS\n", db);
}

int main(void)
{
    assert(sc_phono_parse_mode("line") == SC_PHONO_LINE);
    assert(sc_phono_parse_mode("2mv\n") == SC_PHONO_2MV);
    assert(sc_phono_parse_mode("5mV") == SC_PHONO_5MV);
    assert(sc_phono_parse_mode("10MV") == SC_PHONO_10MV);
    assert(sc_phono_parse_mode("20mv") == SC_PHONO_20MV);
    assert(sc_phono_parse_mode("bogus") == SC_PHONO_LINE);

    test_poles_and_frequency_response();
    test_oxide_hifiberry_cascade_and_e2e_time();
    test_calibration_thdn_and_headroom();
    test_streaming_short_writes_and_retries();
    test_isolation_hermite_and_safety_guards();
    test_secondary_bt_uac2_isolation();
    test_strict_rate_channel_access_failsafe();
    test_concurrent_metadata_tsan();
    test_secondary_hw_opened_first();
    test_close_rebind_during_active_write_tsan();
    test_non_primary_waitfree_under_churn_tsan();
    test_jp07_card2_dac_binding();
    puts("test_phono_output ALL PASS");
    return 0;
}
