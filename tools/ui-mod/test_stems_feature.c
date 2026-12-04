// Compile and run with ARMv7 gcc / qemu-arm on IN.
#define ENGINE_UI_HOOK_TEST
int hook_test_engine;
#define OA_LOG "/tmp/test-oa-replay.log"
#define OA_LOADER_MS 0
#define OA_SHADOW "/tmp/test-oa-replay/shadow-v3"
#define OA_ENGINE_COPIES "/tmp/test-oa-replay/copies/"
static char stems_bundle_file[4096], stems_bin_file[4096], stems_enginex_file[4096], stems_enginex_bin_file[4096];
static char test_stage_root[128]; // the rekordbox stage (rekordbox_stage.h) of the dispatch test
#define SC_RBS_ROOT test_stage_root
#define STEMS_BUNDLE_PROCESSOR stems_bundle_file
#define STEMS_BUNDLE_BIN_PROCESSOR stems_bin_file
#define STEMS_ENGINEX_PROCESSOR stems_enginex_file
#define STEMS_ENGINEX_BIN_PROCESSOR stems_enginex_bin_file
#include "engine_ui_hook.c"
#include <assert.h>
#include <sqlite3.h>
#include <sys/wait.h>
#include <math.h>
#include <float.h>

static unsigned dsp_calls, dsp_seen_generation, dsp_seen_sampler_generation;

// Frames left in the ramp of one common tail; -1 if it has no slot yet.
static int32_t chain_ramp(const void *common) {
    for (unsigned i = 0; i < SC_DSP_CHAIN_SLOTS; i++)
        if (sc_dsp_state()->chain[i].self == common) return sc_dsp_state()->chain[i].ramp_remaining;
    return -1;
}
static void *dsp_wanted_owner;
static const void *dsp_wanted_event;

static void mock_dsp_event(void *owner, const void *event) {
    assert(owner == dsp_wanted_owner && event == dsp_wanted_event);
    __atomic_add_fetch(&dsp_calls, 1u, __ATOMIC_RELAXED);
    __atomic_store_n(&dsp_seen_generation,
        __atomic_load_n(&sc_dsp_state()->generation, __ATOMIC_ACQUIRE), __ATOMIC_RELAXED);
    __atomic_store_n(&dsp_seen_sampler_generation,
        __atomic_load_n(&sc_dsp_state()->sampler_generation, __ATOMIC_ACQUIRE), __ATOMIC_RELAXED);
}

struct sampler_thread_args { char *image; void *handler; const void *event; };
static void *sampler_thread(void *arg) {
    const struct sampler_thread_args *a = arg;
    for (unsigned i = 0; i < 1500; i++) {
        unsigned slot = DSP_SAMPLER_IMMEDIATE + i % 3;
        ((dsp_event_fn)(a->image + dsp_hooks[slot].offset))(a->handler, a->event);
    }
    return NULL;
}

static const float sweep_samples[] = {
    NAN, INFINITY, -INFINITY, FLT_MAX, -FLT_MAX, 9.0f, -9.0f,
    8.0f, -8.0f, 0.25f, -0.5f, 0.0f, -0.0f
};
static const float sweep_expected[] = {
    0.0f, 0.0f, 0.0f, 8.0f, -8.0f, 8.0f, -8.0f,
    8.0f, -8.0f, 0.25f, -0.5f, 0.0f, -0.0f
};
static unsigned sweep_calls;
static uintptr_t sweep_owner_adjustment;
static uint32_t sweep_wanted_frames;
static void mock_sweep_process(void *self, float *const *in, float *const *out, uint32_t frames) {
    assert((uintptr_t)self == (uintptr_t)dsp_wanted_owner + sweep_owner_adjustment);
    assert(in == out && frames == sweep_wanted_frames);
    sweep_calls++;
    for (unsigned ch = 0; ch < 2; ch++)
        for (uint32_t i = 0; i < frames; i++)
            in[ch][i] = sweep_samples[(i + ch) % (sizeof sweep_samples / sizeof *sweep_samples)];
}

static unsigned gate_zero_calls, gate_nonzero_calls;
static float gate_seen_phase;
static void mock_gate_nonzero(void *self, float *const *in, float *const *out, uint32_t frames) {
    assert(frames > 0 && in == out); // displaced mov r2,r1 must still execute
    memcpy(&gate_seen_phase, (char *)self + SC_DSP_AUTOGATE_PHASE_OFFSET, sizeof gate_seen_phase);
    gate_nonzero_calls++;
}
static void mock_gate_zero(void *self, float *const *in, float *const *out, uint32_t frames) {
    (void)self;
    assert(frames == 0 && in == out);
    gate_zero_calls++;
}

// Flanger::process stand-in (#54): in place, dips the level like the vendor's 0.7 x dry mix.
static unsigned flanger_calls;
static float flanger_dip;
static void mock_flanger_process(void *self, float *const *in, float *const *out, uint32_t frames) {
    assert(self && in && out && frames);
    flanger_calls++;
    for (int ch = 0; ch < 2; ch++)
        for (uint32_t i = 0; i < frames; i++) in[ch][i] *= flanger_dip;
}

static unsigned master_calls;
static int master_seen_channels;
static uint32_t mock_master_output(void *host, void *context, int in_channels, const float *const *in,
                                   int out_channels, float *const *out, int frames) {
    assert(host == (void *)0x11 && context == (void *)0x22 && in_channels == 2 && in && (out_channels == 4 || out_channels == 8) && frames == 64);
    master_calls++;
    master_seen_channels = out_channels;
    for (int ch = 0; ch < out_channels; ch++)
        for (int i = 0; i < frames; i++) out[ch][i] = i & 1 ? -2.0f : 2.0f;
    return 0x5a;
}

static int common_bad_output;
static void mock_common_process(void *self, float *const *in, float *const *out, uint32_t frames) {
    assert(self == dsp_wanted_owner && in && out);
    for (int ch = 0; ch < 2; ch++)
        for (uint32_t i = 0; i < frames; i++)
            out[ch][i] = common_bad_output == 2 ? FLT_MAX :
                (common_bad_output ? (i & 1 ? INFINITY : NAN) : 1.0f);
}

// Execute the actual ARM entry patches and displaced prologues, followed by
// small ABI-correct native tails into mocks. No vendor DSP needs to be emulated.
static void test_dsp_hooks(void) {
    size_t page = (size_t)sysconf(_SC_PAGESIZE), image_size = 0x1900000;
    char *image = mmap(NULL, image_size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    const uint32_t dispatcher[] = {
        0xe1c021d0, 0xe590c00c, 0xe52db004, 0xe28db000, 0xe3130001, 0xe08c00c3,
        0x179c30c3, 0x17932002, 0xe28bd000, 0xe49db004, 0xe12fff12
    };
    for (unsigned i = 0; i < DSP_AUTOGATE; i++)
        memcpy(image + dsp_hooks[i].offset, dispatcher, sizeof dispatcher);
    memcpy(image + dsp_hooks[DSP_AUTOGATE].offset, dsp_autogate_prefix, sizeof dsp_autogate_prefix);
    uint32_t jump_nonzero[] = {0xe51ff004, (uint32_t)(uintptr_t)mock_gate_nonzero};
    uint32_t jump_zero[] = {0xe51ff004, (uint32_t)(uintptr_t)mock_gate_zero};
    memcpy(image + dsp_hooks[DSP_AUTOGATE].offset + 12, jump_nonzero, sizeof jump_nonzero);
    memcpy(image + dsp_hooks[DSP_AUTOGATE].offset + 0xe4, jump_zero, sizeof jump_zero);
    // Undo the real common-chain strd prologue before tail-calling a C mock.
    const uint32_t common[] = {0xe16d42f4, 0xe1cd60f8, 0xe1cd40d0, 0xe1cd60d8,
                              0xe28dd024, 0xe51ff004, (uint32_t)(uintptr_t)mock_common_process};
    memcpy(image + dsp_hooks[DSP_COMMON].offset, common, sizeof common);
    // Actual SweepFx prefix and native owner adjustment, then restore fp before
    // entering a C mock. r2 must become the original input pointer, not output.
    for (unsigned i = DSP_DUB_ECHO; i <= DSP_WASH; i++) {
        const uint32_t sweep[] = {0xe52db004, 0xe1a02001, 0xe28db000,
            i == DSP_DUB_ECHO ? 0xe2800060 : 0xe2800070,
            0xe28bd000, 0xe49db004, 0xe51ff004, (uint32_t)(uintptr_t)mock_sweep_process};
        memcpy(image + dsp_hooks[i].offset, sweep, sizeof sweep);
    }
    // Actual Flanger prefix (strd sets up a frame, cmp feeds a later beq); undo
    // the strd before entering the C mock.
    const uint32_t flanger[] = {0xe16d42f4, 0xe3530000, 0xe1cd40d0, 0xe28dd024,
                               0xe51ff004, (uint32_t)(uintptr_t)mock_flanger_process};
    memcpy(image + dsp_hooks[DSP_FLANGER].offset, flanger, sizeof flanger);
    // Actual airDeviceCallback prefix of this build (strd; ...), undone before the
    // 7-argument C mock so its three stack arguments are where the caller put them.
    // 5.3.0's second word is strd r10,[sp,#24], a harmless store into the same frame.
    size_t master_size;
    const uint32_t *master_prefix = dsp_expected(DSP_MASTER, &master_size);
    const uint32_t master[] = {master_prefix[0], master_prefix[1], 0xe1cd40d0, 0xe28dd024,
                              0xe51ff004, (uint32_t)(uintptr_t)mock_master_output};
    memcpy(image + dsp_hooks[DSP_MASTER].offset, master, sizeof master);
    // Every checked byte, including byte 12 of a dispatcher, gates the WHOLE group.
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        size_t size;
        dsp_expected(i, &size);
        image[dsp_hooks[i].offset + size - 1] ^= 1;
        assert(!install_dsp_hooks((uintptr_t)image, page));
        image[dsp_hooks[i].offset + size - 1] ^= 1;
        for (unsigned j = 0; j < DSP_HOOK_COUNT; j++) {
            const void *expected = dsp_expected(j, &size);
            assert(!memcmp(image + dsp_hooks[j].offset, expected, size));
            assert(!dsp_originals[j]);
        }
    }
    assert(!mprotect(image, image_size, PROT_READ | PROT_EXEC));
    __builtin___clear_cache(image, image + image_size);
    assert(install_dsp_hooks((uintptr_t)image, page));
    assert(!install_dsp_hooks((uintptr_t)image, page)); // repeat install leaves original stubs intact
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        uint32_t *at = (void *)(image + dsp_hooks[i].offset);
        assert(at[0] == 0xe51ff004 && at[1] == (uint32_t)(uintptr_t)dsp_hooks[i].hook);
        if (i == DSP_AUTOGATE) assert(at[2] == 0xe320f000);
    }
    memset(sc_dsp_state(), 0, sizeof *sc_dsp_state());
    uint32_t owner[8] = {0}, handler[6] = {0};
    unsigned char raw_event[0x40] = {0};
    // Deliberately unaligned payload; guards must use memcpy rather than casts.
    void *event = raw_event + 1;
    handler[3] = (uintptr_t)owner;
    handler[4] = (uintptr_t)mock_dsp_event;
    dsp_wanted_owner = owner;
    dsp_wanted_event = event;
    for (unsigned i = 0; i < DSP_MIX; i++) {
        unsigned before = dsp_calls, gen = sc_dsp_state()->generation;
        ((dsp_event_fn)(image + dsp_hooks[i].offset))(handler, event);
        assert(dsp_calls == before + 1 && dsp_seen_generation == gen + 1);
        assert(chain_ramp(owner) == -1); // a transition only bumps the generation
    }
    // Preserve the dispatcher's virtual target resolution and signed this adjustment.
    uint32_t vtable[] = {(uintptr_t)mock_dsp_event};
    owner[0] = (uintptr_t)vtable; handler[4] = 0; handler[5] = 1;
    ((dsp_event_fn)(image + dsp_hooks[DSP_SWITCH].offset))(handler, event);
    handler[3] = (uintptr_t)(owner + 1); handler[4] = (uintptr_t)mock_dsp_event; handler[5] = (uint32_t)-8;
    ((dsp_event_fn)(image + dsp_hooks[DSP_SWITCH].offset))(handler, event);
    handler[3] = (uintptr_t)owner; handler[5] = 0;

    const double values[] = {NAN, INFINITY, -INFINITY, 0.0, -0.0, -0.5, 0.5};
    for (unsigned i = DSP_MIX; i <= DSP_MOTOR_RAMP_TIME; i++) {
        dsp_event_fn call = (void *)(image + dsp_hooks[i].offset);
        size_t offset = i == DSP_MIX ? 0x0c : (i == DSP_PARAMETER ? 0x20 : 0x08);
        for (size_t j = 0; j < sizeof values / sizeof *values; j++) {
            double value = values[j]; float f = (float)value;
            if (i < DSP_NUDGE) memcpy((char *)event + offset, &f, sizeof f);
            else memcpy((char *)event + offset, &value, sizeof value);
            unsigned before = dsp_calls;
            call(handler, event);
            int accepted = sc_dsp_finite_f64(value) && (i != DSP_TEMPO || value > 0.0);
            if ((i == DSP_RAMP_TIME || i == DSP_MOTOR_RAMP_TIME) && value < 0.0) accepted = 0;
            assert(dsp_calls == before + (unsigned)accepted);
        }
        unsigned before = dsp_calls;
        call(handler, NULL);
        assert(dsp_calls == before);
    }
    assert(DSP_HOOK_COUNT == 21);
    puts("ARM DSP install: all 21 prefix guards, repeat install, event ABI/virtual/adjusted this, finite controls: PASS");

    unsigned fx_generation = sc_dsp_state()->generation;
    // Count before calling the original, without inspecting payloads or arming FX.
    dsp_wanted_event = NULL;
    for (unsigned i = DSP_SAMPLER_IMMEDIATE; i <= DSP_SAMPLER_PLAY; i++) {
        unsigned before = dsp_calls, gen = sc_dsp_state()->sampler_generation;
        ((dsp_event_fn)(image + dsp_hooks[i].offset))(handler, NULL);
        assert(dsp_calls == before + 1 && dsp_seen_sampler_generation == gen + 1);
    }
    dsp_wanted_event = event;
    uint32_t sampler_before = sc_dsp_state()->sampler_generation;
    sc_dsp_sampler_mark_event(owner, 0); sc_dsp_sampler_mark_event(owner, 4);
    assert(sc_dsp_state()->sampler_generation == sampler_before);
    struct sampler_thread_args args = {image, handler, event};
    pthread_t sampler_workers[4];
    unsigned calls_before = dsp_calls;
    for (unsigned i = 0; i < 4; i++) assert(!pthread_create(&sampler_workers[i], NULL, sampler_thread, &args));
    for (unsigned i = 0; i < 4; i++) assert(!pthread_join(sampler_workers[i], NULL));
    assert(sc_dsp_state()->sampler_generation == sampler_before + 6000 && dsp_calls == calls_before + 6000);
    __atomic_store_n(&sc_dsp_state()->sampler_generation, UINT32_MAX, __ATOMIC_RELEASE);
    ((dsp_event_fn)(image + dsp_hooks[DSP_SAMPLER_PLAY].offset))(handler, event);
    assert(sc_dsp_state()->sampler_generation == 0 && dsp_seen_sampler_generation == 0);
    assert(sc_dsp_state()->generation == fx_generation);
    puts("ARM Sampler: all three dispatchers, mark-before-forward, null payload, four producers, wrap and FX isolation: PASS");

    for (unsigned slot = DSP_DUB_ECHO; slot <= DSP_WASH; slot++) {
        float in_l[32], in_r[32], untouched_l[32], untouched_r[32];
        float *in_pair[2] = {in_l, in_r}, *untouched[2] = {untouched_l, untouched_r};
        dsp_process_fn call = (void *)(image + dsp_hooks[slot].offset);
        sweep_owner_adjustment = slot == DSP_DUB_ECHO ? 0x60 : 0x70;
        for (unsigned alias = 0; alias < 2; alias++) {
            for (unsigned i = 0; i < 32; i++) {
                in_l[i] = in_r[i] = 17.0f;
                untouched_l[i] = untouched_r[i] = 23.0f;
            }
            sweep_wanted_frames = 27;
            call(owner, in_pair, alias ? in_pair : untouched, sweep_wanted_frames);
            for (unsigned ch = 0; ch < 2; ch++) for (unsigned i = 0; i < 27; i++) {
                float expected = sweep_expected[(i + ch) % (sizeof sweep_expected / sizeof *sweep_expected)];
                assert(!memcmp(&in_pair[ch][i], &expected, sizeof expected));
            }
            for (unsigned i = 0; i < 32; i++) assert(untouched_l[i] == 23.0f && untouched_r[i] == 23.0f);
            assert(in_l[27] == 17.0f && in_r[31] == 17.0f);
            sweep_wanted_frames = 0;
            call(owner, in_pair, untouched, 0);
            assert(in_l[27] == 17.0f);
        }
    }
    assert(sweep_calls == 8);
    float single_sample = NAN, *partial_buffers[2] = {&single_sample, NULL};
    sc_dsp_sweep_fx_post_process(NULL, NULL, 1);
    sc_dsp_sweep_fx_post_process(NULL, partial_buffers, 0);
    assert(!sc_dsp_finite_f32(single_sample));
    sc_dsp_sweep_fx_post_process(NULL, partial_buffers, 1);
    assert(single_sample == 0.0f);
    // Include signaling NaNs and subnormals, beyond the usual math.h constants.
    const uint32_t raw_bits[] = {0x7f800001, 0xff800001, 0x7fc00123, 0x80000000, 0x00000001};
    const uint32_t wanted_bits[] = {0, 0, 0, 0x80000000, 0x00000001};
    float bit_samples[5]; memcpy(bit_samples, raw_bits, sizeof raw_bits);
    float *bit_buffers[2] = {bit_samples, NULL};
    sc_dsp_sweep_fx_post_process(NULL, bit_buffers, 5);
    assert(!memcmp(bit_samples, wanted_bits, sizeof wanted_bits));
    assert(sc_dsp_state()->generation == fx_generation);
    puts("ARM DubEcho/Wash: prologue/this adjustment, input/output ABI, NaN/Inf/extreme clamp, zeros and bounds: PASS");

    {
        float fl_l[128], fl_r[128], scratch_l[128], scratch_r[128];
        float *fl[2] = {fl_l, fl_r}, *scratch[2] = {scratch_l, scratch_r};
        unsigned char flanger_self[0x220] = {0};
        dsp_process_fn call = (void *)(image + dsp_hooks[DSP_FLANGER].offset);
        flanger_dip = 0.7f;
        for (unsigned block = 0; block < 3000; block++) {
            for (unsigned i = 0; i < 128; i++) fl_l[i] = fl_r[i] = 0.5f * sinf((float)(block * 128 + i) * 0.02f);
            call(flanger_self, fl, scratch, 128);
        }
        float wet = 0.0f, dry = 0.0f;
        for (unsigned i = 0; i < 128; i++) {
            float x = 0.5f * sinf((float)(2999 * 128 + i) * 0.02f);
            dry += x * x; wet += fl_l[i] * fl_l[i];
        }
        assert(fabsf(sqrtf(wet / dry) - 1.0f) < 0.03f);
        // A level the flanger did not lower passes bit-exact on a fresh instance.
        unsigned char plain_self[0x220] = {0};
        flanger_dip = 1.0f;
        for (unsigned i = 0; i < 128; i++) fl_l[i] = fl_r[i] = 0.125f;
        call(plain_self, fl, scratch, 128);
        for (unsigned i = 0; i < 128; i++) assert(fl_l[i] == 0.125f && fl_r[i] == 0.125f);
        assert(flanger_calls == 3001);
        puts("ARM Flanger (#54): displaced strd/cmp prologue, in-place ABI, makeup restores the dry level, unity when no dip: PASS");
    }

    {
        typedef uint32_t (*master_fn)(void *, void *, int, const float *const *, int, float *const *, int);
        master_fn call = (master_fn)(image + dsp_hooks[DSP_MASTER].offset);
        static float buf[4][64], in0[64];
        const float *in[2] = {in0, in0};
        float *out[4] = {buf[0], buf[1], buf[2], buf[3]};
        __atomic_store_n(&lim_enabled, 0, __ATOMIC_RELAXED);
        assert(call((void *)0x11, (void *)0x22, 2, in, 4, out, 64) == 0x5a);
        assert(buf[0][0] == 2.0f && buf[3][1] == -2.0f); // off: untouched
        __atomic_store_n(&lim_enabled, 1, __ATOMIC_RELAXED);
        assert(call((void *)0x11, (void *)0x22, 2, in, 4, out, 64) == 0x5a);
        for (int ch = 0; ch < 4; ch++)
            for (int i = 0; i < 64; i++) assert(fabsf(buf[ch][i]) <= SC_LIM_CEIL && fabsf(buf[ch][i]) > 0.9f);
        __atomic_store_n(&lim_enabled, 0, __ATOMIC_RELAXED);
        __atomic_store_n(&gain_enabled, 1, __ATOMIC_RELAXED); // #64 alone still ends in the limiter
        assert(call((void *)0x11, (void *)0x22, 2, in, 4, out, 64) == 0x5a);
        for (int ch = 0; ch < 4; ch++)
            for (int i = 0; i < 64; i++) assert(fabsf(buf[ch][i]) <= SC_LIM_CEIL && fabsf(buf[ch][i]) > 0.9f);
        __atomic_store_n(&gain_enabled, 0, __ATOMIC_RELAXED);
        assert(master_calls == 3);
        puts("ARM airDeviceCallback (#58): displaced per-build prologue, 7-argument ABI, both stereo pairs limited to -0.1 dBFS only when on: PASS");
        // #49: in the 4-deck layout Engine gets 8 outputs, the card's 4 first.
        four_deck_pad_on = 1;
        memset(buf, 0, sizeof buf);
        assert(call((void *)0x11, (void *)0x22, 2, in, 4, out, 64) == 0x5a);
        // Engine gets 8 scratch outputs; the role picks the deck on each of the card's pairs.
        assert(master_seen_channels == 8 && buf[0][0] == 2.0f && buf[3][1] == -2.0f && four_deck_pad[7][1] == -2.0f);
        four_deck_route[0] = 2, four_deck_route[1] = -1; // role 13 / 1 style: RCA B silent
        memset(buf, 0, sizeof buf);
        four_deck_pad[4][0] = 0; // deck 3, rewritten by the mock to 2.0
        assert(call((void *)0x11, (void *)0x22, 2, in, 4, out, 64) == 0x5a);
        assert(buf[0][0] == 2.0f && buf[2][0] == 0.0f && buf[3][1] == 0.0f);
        four_deck_route[0] = 0, four_deck_route[1] = 1;
        four_deck_pad_on = 0;
        assert(call((void *)0x11, (void *)0x22, 2, in, 4, out, 64) == 0x5a && master_seen_channels == 4);
        puts("ARM airDeviceCallback (#49): all 4 decks render, the role routes them to the card's pairs, only in the 4-deck layout: PASS");
    }

    unsigned char gate[0x200] = {0};
    const float phase = 0.75f;
    memcpy(gate + SC_DSP_AUTOGATE_PHASE_OFFSET, &phase, sizeof phase);
    float *empty[2] = {NULL, NULL};
    dsp_process_fn gate_call = (void *)(image + dsp_hooks[DSP_AUTOGATE].offset);
    gate_call(gate, empty, NULL, 1);
    assert(gate_seen_phase == phase);
    sc_dsp_fx_mark_transition(owner, SC_DSP_FX_TRANSITION_SWITCH);
    gate_call(gate, empty, NULL, 1);
    assert(gate_seen_phase == 0.0f);
    memcpy(gate + SC_DSP_AUTOGATE_PHASE_OFFSET, &phase, sizeof phase);
    gate_call(gate, empty, NULL, 1);
    assert(gate_seen_phase == phase); // only clear once per generation
    gate_call(gate, empty, NULL, 0);
    assert(gate_nonzero_calls == 3 && gate_zero_calls == 1);
    puts("ARM AutoGate: phase reset before original, one clear per generation, relocated zero/nonzero branches: PASS");

    enum { N = 2049 };
    static float left[N], right[N], out_l[N], out_r[N];
    float *in[2] = {left, right}, *out[2] = {out_l, out_r};
    dsp_process_fn process = (void *)(image + dsp_hooks[DSP_COMMON].offset);
    dsp_wanted_owner = owner;
    // Separate, identical pointer arrays, L alias, R-only alias and crossed alias.
    for (unsigned mode = 0; mode < 5; mode++) {
        memset(left, 0, sizeof left); memset(right, 0, sizeof right);
        out[0] = mode == 2 ? left : (mode == 4 ? right : out_l);
        out[1] = mode == 3 ? right : (mode == 4 ? left : out_r);
        sc_dsp_fx_mark_transition(owner, SC_DSP_FX_TRANSITION_TURN_ON);
        float **dest = mode == 1 ? in : out;
        process(owner, in, dest, 160);
        for (unsigned ch = 0; ch < 2; ch++)
            for (unsigned i = 0; i < 160; i++)
                assert(dest[ch][i] == (i < 128 ? (float)i / 128.0f : 1.0f));
        assert(chain_ramp(owner) == 0);
    }
    // Partially overlapping buffers need a snapshot too, including the right channel.
    memset(left, 0, sizeof left); memset(right, 0, sizeof right);
    out[0] = left + 1; out[1] = right + 1;
    sc_dsp_fx_mark_transition(owner, SC_DSP_FX_TRANSITION_CHANGE);
    process(owner, in, out, 128);
    assert(out[0][0] == 0.0f && out[1][127] == 127.0f / 128.0f);
    // A block far beyond the snapshot size still ramps: only its first 128 dry frames
    // are copied, so the stack stays at 1 KB for any block size.
    for (unsigned size = N - 1; size <= N; size++) {
        memset(left, 0, sizeof left); memset(right, 0, sizeof right);
        sc_dsp_fx_mark_transition(owner, SC_DSP_FX_TRANSITION_CHANGE);
        process(owner, in, in, size);
        assert(left[0] == 0.0f && left[127] == 127.0f / 128.0f && left[128] == 1.0f && left[size - 1] == 1.0f);
        assert(right[0] == 0.0f && right[size - 1] == 1.0f && chain_ramp(owner) == 0);
    }
    // A second common has its own ramp: the first one's finished ramp does not
    // swallow it, and it ramps when first seen.
    unsigned char other[8];
    memset(left, 0, sizeof left); memset(right, 0, sizeof right);
    dsp_wanted_owner = other;
    process(other, in, in, 64);
    dsp_wanted_owner = owner;
    assert(chain_ramp(other) == 64 && left[63] == 63.0f / 128.0f && chain_ramp(owner) == 0);
    // A short block resumes the same ramp in the next call.
    memset(left, 0, sizeof left); memset(right, 0, sizeof right);
    out[0] = out_l; out[1] = out_r;
    sc_dsp_fx_mark_transition(owner, SC_DSP_FX_TRANSITION_CHANGE);
    process(owner, in, out, 64);
    assert(out_l[0] == 0.0f && out_r[63] == 63.0f / 128.0f);
    process(owner, in, out, 64);
    assert(out_l[0] == 0.5f && out_r[63] == 127.0f / 128.0f);
    process(owner, in, out, 0);
    assert(chain_ramp(owner) == 0);
    common_bad_output = 1;
    for (unsigned i = 0; i < 160; i++) { left[i] = 0.25f; right[i] = 0.5f; }
    process(owner, in, out, 160);
    assert(out_l[0] == 0.25f && out_r[1] == 0.5f);
    left[0] = NAN; right[1] = INFINITY;
    process(owner, in, out, 160);
    assert(out_l[0] == 0.0f && out_r[1] == 0.0f);
    process(owner, in, in, 160);
    assert(left[0] == 0.0f && right[1] == 0.0f);
    common_bad_output = 0;
    // NaN/Inf sanitation must also cover overflow CREATED by the ramp itself.
    // Opposite finite extremes overflow the helper's (wet - dry) intermediate.
    common_bad_output = 2;
    for (unsigned i = 0; i < 160; i++) left[i] = right[i] = -FLT_MAX;
    sc_dsp_fx_mark_transition(owner, SC_DSP_FX_TRANSITION_TURN_ON);
    process(owner, in, out, 160);
    for (unsigned i = 0; i < 160; i++)
        assert(sc_dsp_finite_f32(out_l[i]) && sc_dsp_finite_f32(out_r[i]));
    common_bad_output = 0;
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        assert(!munmap(dsp_originals[i], page)); dsp_originals[i] = NULL;
    }
    memset(sc_dsp_state(), 0, sizeof *sc_dsp_state());
    assert(!munmap(image, image_size));
    for (unsigned i = 0; i < SC_DSP_CHAIN_SLOTS; i++)
        assert(sc_dsp_state()->chain[i].busy == 0); // every enter was paired with an exit
    puts("ARM FX common tail: ABI/prologue replay, in/out/overlap snapshots, 128-frame ramp, per-common slots, any block size, finite output: PASS");
}

__attribute__((naked)) static void invoke_stub(void *feature __attribute__((unused)),
    void *frame __attribute__((unused)), void *stub __attribute__((unused)),
    uint32_t *out __attribute__((unused))) {
    __asm__("push {r4, r5, r7, r8, fp, lr}\n"
            "mov r7, r0\nmov fp, r1\nmov r8, r2\nmov r5, r3\n"
            "mov r0, #17\nmov r1, #23\nmov r2, #29\nmov r4, #0\nblx r8\nstm r5, {r0, r1, r2, r3}\n"
            "pop {r4, r5, r7, r8, fp, pc}");
}

static void test_stems(void) {
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, 0x2f00000, PROT_READ | PROT_WRITE,
                       MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    int is_sclive = build->feature_displaced == 0xe51b3338;
    int fp_displaced = is_sclive ? 824 : 832;
    int fp_enabled1 = is_sclive ? 800 : 808;
    int fp_enabled2 = is_sclive ? 796 : 804;
    uint32_t enabled[] = {
        is_sclive ? 0xe51b2320 : 0xe51b2328,
        is_sclive ? 0xe51b331c : 0xe51b3324,
        0xe12fff1e
    };
    uint32_t ordinary[] = {0x05873004, 0xe12fff1e}; // streq r3,[r7,#4]; bx lr
    memcpy(image + build->feature_enabled, enabled, sizeof enabled);
    memcpy(image + (build->feature_site + 8), ordinary, sizeof ordinary);
    char *code_page = image + (build->feature_site + 8) / page * page;
    assert(mprotect(code_page, page, PROT_READ | PROT_EXEC) == 0);
    __builtin___clear_cache(code_page, code_page + page);
    code_page = image + build->feature_enabled / page * page;
    assert(mprotect(code_page, page, PROT_READ | PROT_EXEC) == 0);
    __builtin___clear_cache(code_page, code_page + page);
    image[build->feature_true] = 1;
    prepare_stems_feature((uintptr_t)image, page);
    uint32_t *feature = (void *)(image + build->feature_object);
    uint32_t *other = feature + 8;
    uint32_t false_ptr = (uint32_t)(uintptr_t)(image + (build->feature_true + 1));
    feature[1] = other[1] = false_ptr;
    uint32_t frame[0x100] = {0}, out[4];
    char *fp = (char *)frame + 0x350;
    *(uint32_t *)(fp - fp_enabled1) = 1234;
    *(uint32_t *)(fp - fp_enabled2) = 5678;
    *(uint32_t *)(fp - fp_displaced) = false_ptr;
    void *stub = (void *)(uintptr_t)stems_feature_jump[1];
    invoke_stub(feature, fp, stub, out);
    assert(feature[1] == (uint32_t)(uintptr_t)(image + build->feature_true));
    assert(*(char *)(uintptr_t)feature[1] == 1);
    assert(out[0] == 17 && out[1] == 23 && out[2] == 1234 && out[3] == 5678);
    invoke_stub(other, fp, stub, out);
    assert(other[1] == false_ptr);
    assert(out[0] == 17 && out[1] == 23 && out[2] == 29 && out[3] == false_ptr);
    puts("ARM Stems binding, other-feature isolation and register replay: PASS");
    munmap(image, 0x2f00000);
}

__attribute__((naked)) static void invoke_config(void *config __attribute__((unused)),
    void *stub __attribute__((unused)), uint32_t *out __attribute__((unused))) {
    __asm__("push {r4, lr}\nmov r4, r2\nblx r1\nstm r4, {r0, r2, r3}\npop {r4, pc}");
}

static void test_config(void) {
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, 0x1700000, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    uint32_t resume = 0xe12fff1e;
    memcpy(image + (build->config_site + 8), &resume, 4);
    *(uint32_t *)(image + build->config_r2) = 123;
    *(uint32_t *)(image + build->config_r3) = 456;
    assert(!mprotect(image + build->config_site / page * page, page, PROT_READ | PROT_EXEC));
    __builtin___clear_cache(image + build->config_site / page * page, image + (build->config_site / page + 1) * page);
    prepare_config((uintptr_t)image, page);
    const uint16_t *fields = build->config_field;
    for (int model = 0; model < 6; model++) {
        uchar config[0x600], expected[0x600];
        memset(config, 0xa0 + model, sizeof config);
        config[0x12e] = model & 1; // #166: NH and non-NH
        memcpy(expected, config, sizeof expected);
        for (size_t i = 0; i < 5; i++) expected[fields[i]] = i == 4 ? 0 : 1;
        if (!strcmp(build->name, "5.4.0"))
            expected[0x2b8] = 1; // gen1 only: hasStemsProcessorFactoryInstalled
        expected[0x54] = 1; // #152: Config.audio.hasStemsLevel
        expected[3] = 1; // Config.audio.hasBluetoothOutput: Engine's own A2DP source
        if (config[0x12e])
            expected[0xe1] = expected[0x19c] = expected[0x19d] = expected[0x4fd] = 1; // #166; retain hasNHFx
        *(uint32_t *)(expected + build->config_zoom) = 30; // #77
        uint32_t out[3];
        invoke_config(config, (void *)(uintptr_t)config_jump[1], out);
        assert(!memcmp(config, expected, sizeof config));
        assert(out[0] == (uintptr_t)config && out[1] == 123 && out[2] == 456);
    }
    // #49: four_deck_waveform=1 turns a 5.4.0 player into a 4-deck non-player and
    // leaves an all-in-one (already not a player) alone.
    if (!strcmp(build->name, "5.4.0")) {
        const size_t player_off = 0x23du;
        char path[] = "/tmp/four-deck-XXXXXX";
        int fd = mkstemp(path);
        const char flag[] = "lang=en\nfour_deck_waveform=1\n";
        assert(fd >= 0 && write(fd, flag, sizeof flag - 1) == (ssize_t)(sizeof flag - 1));
        close(fd);
        four_deck_settings = path;
        prepare_config((uintptr_t)image, page);
        for (int player = 0; player < 2; player++) {
            uchar config[0x600];
            memset(config, 0, sizeof config);
            config[player_off] = (uchar)player;
            *(uint32_t *)(config + 0x90) = 2;
            *(uint32_t *)(config + build->config_zoom) = player ? 30 : 10;
            uint32_t out[3];
            invoke_config(config, (void *)(uintptr_t)config_jump[1], out);
            assert(config[player_off] == 0 && *(uint32_t *)(config + 0x90) == (player ? 4u : 2u));
            assert(*(uint32_t *)(config + build->config_zoom) == 30); // #77, also in 4-deck mode
            assert(config[fields[0]] == 1 && config[fields[3] + 1] == 1 && config[fields[4]] == 0);
            assert(out[0] == (uintptr_t)config && out[1] == 123 && out[2] == 456);
        }
        // Only a player's 4-channel device gets the scratch outputs for decks 3/4.
        char code_path[] = "/tmp/product-code-XXXXXX";
        int cfd = mkstemp(code_path);
        assert(cfd >= 0);
        close(cfd);
        product_code_path = code_path;
        const char *boards[][2] = {{"JP07", "1"}, {"JP14", "1"}, {"JC11", "0"}, {"JP21", "0"}};
        for (size_t i = 0; i < 4; i++) {
            FILE *f = fopen(code_path, "w");
            assert(f && fputs(boards[i][0], f) >= 0 && !fclose(f));
            prepare_config((uintptr_t)image, page);
            assert(four_deck_pad_on == (boards[i][1][0] == '1'));
        }
        unlink(code_path);
        four_deck_pad_on = 0;
        // four_deck_role picks the decks on RCA A / RCA B; auto takes engine-ui-guard's
        // answer (none here: 13), anything unknown is 13.
        four_deck_resolved = "/nonexistent/role";
        const struct { const char *role; signed char a, b; } roles[] = {
            {"24", 1, 3}, {"13", 0, 2}, {"34", 2, 3}, {"2", 1, -1}, {"1", 0, -1}, {"12", 0, 1}, {"auto", 0, 2}, {"9;rm", 0, 2}};
        for (size_t i = 0; i < sizeof roles / sizeof *roles; i++) {
            FILE *f = fopen(path, "w");
            assert(f && fprintf(f, "four_deck_waveform=1\nfour_deck_role=%s\n", roles[i].role) > 0 && !fclose(f));
            prepare_config((uintptr_t)image, page);
            assert(four_deck_route[0] == roles[i].a && four_deck_route[1] == roles[i].b);
        }
        char resolved[] = "/tmp/four-deck-role-XXXXXX";
        int rfd = mkstemp(resolved);
        assert(rfd >= 0 && write(rfd, "24\n", 3) == 3);
        close(rfd);
        four_deck_resolved = resolved;
        FILE *af = fopen(path, "w");
        assert(af && fputs("four_deck_waveform=1\nfour_deck_role=auto\n", af) >= 0 && !fclose(af));
        prepare_config((uintptr_t)image, page);
        assert(four_deck_route[0] == 1 && four_deck_route[1] == 3); // auto followed the guard
        unlink(resolved);
        unlink(path);
        four_deck_settings = UI_ROOT "/settings.conf";
        prepare_config((uintptr_t)image, page);
        puts("4-deck layout unlock: players only: PASS");
    }
    munmap(image, 0x1700000);
    puts("Common config hook, six input layouts, literal/register replay: PASS");
}

static int exec_count;
static int real_sqlite_exec(void *db, const char *sql, int (*cb)(void *, int, char **, char **), void *arg, char **err) {
    exec_count++;
    return sqlite3_exec(db, sql, cb, arg, err);
}

static void emit_tail(char *at, const uint32_t *prefix, size_t count, const void *fn) {
    memcpy(at, prefix, count * 4);
    uint32_t jump[] = {0xe51ff004, (uint32_t)(uintptr_t)fn};
    memcpy(at + count * 4, jump, sizeof jump);
}

static int pragma(sqlite3 *db, const char *sql) {
    sqlite3_stmt *stmt = NULL;
    assert(sqlite3_prepare_v2(db, sql, -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW);
    int value = sqlite3_column_int(stmt, 0);
    assert(sqlite3_finalize(stmt) == SQLITE_OK);
    return value;
}

static void test_sqlite(void) {
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, 0x2e00000, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    // Replay each build's actual prologues before tail-calling real SQLite.
    uint32_t open_code[] = {0xe52db004, 0xe3a03000, 0xe28db000, 0xe28bd000, 0xe49db004};
    uint32_t v2_code[] = {0xe52db004, 0xe28db000, 0xe28bd000, 0xe49db004};
    uint32_t exec_code[] = {0xe16d42f4, 0xe1a05002, 0xe1cd40d0, 0xe28dd024};
    if (build->sqlite_opendb) {
        uint32_t shared_code[] = {0xe16d42f4, 0xe58de020, 0xe59de020, 0xe1cd40d0, 0xe28dd024};
        uint32_t exec_shared[] = {0xe16d42f4, 0xe1cd60f8, 0xe1cd60d8, 0xe1cd40d0, 0xe28dd024};
        emit_tail(image + build->sqlite_opendb, shared_code, 5, sqlite3_open_v2);
        emit_tail(image + build->sqlite_exec, exec_shared, 5, real_sqlite_exec);
        uint32_t open_shared[] = {0xe3a03000, 0xe3a02006,
            0xea000000u | (((build->sqlite_opendb - build->sqlite_open - 16) >> 2) & 0xffffffu)};
        uint32_t v2_shared = 0xea000000u | (((build->sqlite_opendb - build->sqlite_open_v2 - 8) >> 2) & 0xffffffu);
        memcpy(image + build->sqlite_open, open_shared, sizeof open_shared);
        memcpy(image + build->sqlite_open_v2, &v2_shared, sizeof v2_shared);
    } else {
        emit_tail(image + build->sqlite_open, open_code, 5, sqlite3_open);
        emit_tail(image + build->sqlite_open_v2, v2_code, 4, sqlite3_open_v2);
        emit_tail(image + build->sqlite_exec, exec_code, 4, real_sqlite_exec);
    }
    uint32_t entry = build->sqlite_opendb ? build->sqlite_opendb : build->sqlite_open;
    uint32_t original = *(uint32_t *)(image + entry);
    uint32_t *api = (void *)(image + build->sqlite_api);
    api[70] = (uintptr_t)image + build->sqlite_open;
    api[135] = (uintptr_t)image + build->sqlite_open_v2;
    api[55] = (uintptr_t)image + build->sqlite_exec;
    image[build->sqlite_exec] ^= 1;
    install_sqlite_hooks((uintptr_t)image, page);
    assert(*(uint32_t *)(image + entry) == original);
    image[build->sqlite_exec] ^= 1;
    assert(!mprotect(image, 0x2e00000, PROT_READ | PROT_EXEC));
    __builtin___clear_cache(image, image + 0x2e00000);
    assert(!mprotect(image + build->sqlite_api / page * page, page, PROT_READ | PROT_WRITE));
    api[55] = 0;
    install_sqlite_hooks((uintptr_t)image, page);
    assert(*(uint32_t *)(image + entry) == original);
    api[55] = (uintptr_t)image + build->sqlite_exec;
    install_sqlite_hooks((uintptr_t)image, page);
    sqlite_open_fn open_fn = (void *)(image + build->sqlite_open);
    sqlite_open_v2_fn v2_fn = (void *)(image + build->sqlite_open_v2);
    void *db = NULL;
    char path[128];
    snprintf(path, sizeof path, "/tmp/enginex-hook-test-%ld.db", (long)getpid());
    unlink(path);
    assert(v2_fn(path, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, "unix") == SQLITE_OK);
    assert(exec_count == 1);
    assert(pragma(db, "PRAGMA busy_timeout") == 5000);
    assert(pragma(db, "PRAGMA synchronous") == 1);
    assert(pragma(db, "PRAGMA temp_store") == 2);
    assert(pragma(db, "PRAGMA cache_size") == -8000);
    assert(sqlite3_exec(db, "CREATE TABLE t(v); INSERT INTO t VALUES(42);", NULL, NULL, NULL) == SQLITE_OK);
    assert(sqlite3_close(db) == SQLITE_OK);
    assert(open_fn(path, &db) == SQLITE_OK && exec_count == 2);
    assert(pragma(db, "SELECT v FROM t") == 42);
    assert(sqlite3_close(db) == SQLITE_OK);
    assert(v2_fn(path, &db, SQLITE_OPEN_READONLY, NULL) == SQLITE_OK && exec_count == 3);
    assert(pragma(db, "PRAGMA busy_timeout") == 5000);
    assert(pragma(db, "PRAGMA cache_size") == -8000);
    assert(sqlite3_close(db) == SQLITE_OK);
    unlink(path);
    const char *memory[] = {"/nonexistent/analytics/posthog.db", "/nonexistent/analytics/events.db", ":memory:"};
    for (size_t i = 0; i < sizeof memory / sizeof *memory; i++) {
        assert(v2_fn(memory[i], &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, NULL) == SQLITE_OK);
        assert(!strcmp(sqlite3_db_filename(db, "main"), ""));
        assert(sqlite3_close(db) == SQLITE_OK);
    }
    assert(exec_count == 3);
    assert(open_fn(memory[0], &db) == SQLITE_OK && exec_count == 3);
    assert(sqlite3_close(db) == SQLITE_OK);
    assert(v2_fn("/nonexistent/hook-test/m.db", &db, SQLITE_OPEN_READONLY, NULL) != SQLITE_OK);
    assert(exec_count == 3);
    if (db) sqlite3_close(db);
    db = NULL;
    assert(v2_fn(path, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, "nonexistent-vfs") != SQLITE_OK);
    if (db) sqlite3_close(db);
    tune_database(SQLITE_OK, path, NULL);
    assert(exec_count == 3);

    /* file::memory:?cache=shared and empty filename must skip PRAGMA tuning */
    const char *extra_mem[] = {"file::memory:?cache=shared", ""};
    for (size_t i = 0; i < sizeof extra_mem / sizeof *extra_mem; i++) {
        assert(v2_fn(extra_mem[i], &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_URI, NULL) == SQLITE_OK);
        assert(sqlite3_close(db) == SQLITE_OK);
    }
    assert(exec_count == 3);

    /* Non-internal /tmp/.../m.db MUST keep PRAGMA main.mmap_size == 0 while still tuning main.cache_size */
    char mdir[160], msub[192], mpath[224], d2path[224];
    snprintf(mdir, sizeof mdir, "/tmp/enginex-mdb-test-%ld", (long)getpid());
    snprintf(msub, sizeof msub, "%s/Database2", mdir);
    snprintf(mpath, sizeof mpath, "%s/m.db", msub);
    snprintf(d2path, sizeof d2path, "%s/drv2.db", mdir);
    mkdir(mdir, 0700);
    mkdir(msub, 0700);
    unlink(mpath);
    unlink(d2path);
    assert(v2_fn(mpath, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, NULL) == SQLITE_OK);
    assert(exec_count == 4);
    int want_cache = sqlite_mem_total_mib() >= 1536 ? -24000 : -16000;
    long long want_mmap = sqlite_mem_total_mib() >= 1536 ? 33554432LL : 16777216LL;
    assert(pragma(db, "PRAGMA main.cache_size") == want_cache);
    assert(pragma(db, "PRAGMA main.mmap_size") == 0);
    assert(sqlite3_close(db) == SQLITE_OK);
    unlink(mpath);
    rmdir(msub);

    /* Verified internal storage m.db gets adaptive cache_size + bounded PRAGMA main.mmap_size without bleeding to ATTACHed DBs */
    char idata[192], ilib[224], isub[256], impath[288];
    char isys[192], isdev[256], imd[256], imp7[288], idev[288], ifile[320];
    snprintf(idata, sizeof idata, "%s/data", mdir);
    snprintf(ilib, sizeof ilib, "%s/Engine Library", idata);
    snprintf(isub, sizeof isub, "%s/Database2", ilib);
    snprintf(impath, sizeof impath, "%s/m.db", isub);
    mkdir(idata, 0700);
    mkdir(ilib, 0700);
    mkdir(isub, 0700);

    snprintf(isys, sizeof isys, "%s/sys", mdir);
    snprintf(isdev, sizeof isdev, "%s/dev", isys);
    mkdir(isys, 0700);
    mkdir(isdev, 0700);
    snprintf(isdev, sizeof isdev, "%s/dev/block", isys);
    mkdir(isdev, 0700);
    snprintf(isdev, sizeof isdev, "%s/devices", isys);
    mkdir(isdev, 0700);
    snprintf(isdev, sizeof isdev, "%s/devices/platform", isys);
    mkdir(isdev, 0700);
    snprintf(isdev, sizeof isdev, "%s/devices/platform/mmc0", isys);
    mkdir(isdev, 0700);
    snprintf(isdev, sizeof isdev, "%s/devices/platform/mmc0/block", isys);
    mkdir(isdev, 0700);
    snprintf(imd, sizeof imd, "%s/devices/platform/mmc0/block/mmcblk0", isys);
    mkdir(imd, 0700);
    snprintf(idev, sizeof idev, "%s/device", imd);
    mkdir(idev, 0700);
    snprintf(imp7, sizeof imp7, "%s/mmcblk0p7", imd);
    mkdir(imp7, 0700);
    snprintf(ifile, sizeof ifile, "%s/removable", imd);
    FILE *sf = fopen(ifile, "w"); assert(sf && fputs("0\n", sf) >= 0 && fclose(sf) == 0);
    snprintf(ifile, sizeof ifile, "%s/type", idev);
    sf = fopen(ifile, "w"); assert(sf && fputs("MMC\n", sf) >= 0 && fclose(sf) == 0);
    snprintf(ifile, sizeof ifile, "%s/partition", imp7);
    sf = fopen(ifile, "w"); assert(sf && fputs("7\n", sf) >= 0 && fclose(sf) == 0);
    snprintf(ifile, sizeof ifile, "%s/dev/block/179:7", isys);
    assert(symlink("../../devices/platform/mmc0/block/mmcblk0/mmcblk0p7", ifile) == 0);

    sqlite_internal_root_override = mdir;
    sqlite_sys_root_override = isys;
    sqlite_test_dev_override_set = 1;
    sqlite_test_dev_major = 179;
    sqlite_test_dev_minor = 7;

    assert(v2_fn(impath, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE, NULL) == SQLITE_OK);
    assert(exec_count == 5);
    assert(pragma(db, "PRAGMA main.cache_size") == want_cache);
    assert(pragma(db, "PRAGMA main.mmap_size") == want_mmap);
    assert(sqlite3_exec(db, "CREATE TABLE t(x); INSERT INTO t VALUES(1);", NULL, NULL, NULL) == SQLITE_OK);
    char attach_sql[300];
    snprintf(attach_sql, sizeof attach_sql, "ATTACH DATABASE '%s' AS drv2;", d2path);
    assert(sqlite3_exec(db, attach_sql, NULL, NULL, NULL) == SQLITE_OK);
    assert(pragma(db, "PRAGMA drv2.mmap_size") == 0);
    assert(sqlite3_close(db) == SQLITE_OK);

    sqlite_internal_root_override = NULL;
    sqlite_sys_root_override = NULL;
    sqlite_test_dev_override_set = 0;
    unlink(d2path);
    unlink(impath);
    char rm_cmd[256];
    snprintf(rm_cmd, sizeof rm_cmd, "rm -rf '%s'", mdir);
    assert(system(rm_cmd) == 0);

    munmap(image, 0x2e00000);
    puts("Installed ARM SQLite hooks, real PRAGMA readback, memory telemetry, errors/readonly: PASS");
}

static void test_files(void) {
    char path[PATH_MAX], target[PATH_MAX], mapped[PATH_MAX];
    snprintf(path, sizeof path, "/tmp/enginex-hook-%ld/CrashReportDB/report.lock", (long)getpid());
    hook_test_engine = 1;
    const char *p = volatile_path(AT_FDCWD, path, mapped);
    assert(p == mapped && strstr(p, "/tmp/enginex-engine-volatile-") == p);
    strcpy(target, mapped);
    assert(volatile_path(AT_FDCWD, target, mapped) == target);
    int (*openers[])(const char *, int, ...) = {hook_open, hook_open64};
    int fd;
    for (size_t i = 0; i < sizeof openers / sizeof *openers; i++) {
        fd = openers[i](path, O_CREAT | O_RDWR | O_TRUNC, 0600);
        assert(fd >= 0 && write(fd, "ok", 2) == 2);
        close(fd);
    }
    struct stat st;
    assert(stat(path, &st) == -1 && stat(target, &st) == 0 && st.st_size == 2);
    char *slash = strrchr(path, '/'); *slash = 0;
    // Resolve relative openat through an existing directory without bypassing redirection.
    char *dest_slash = strrchr(target, '/'); *dest_slash = 0;
    int dirfd = open(target, O_RDONLY | O_DIRECTORY);
    assert(dirfd >= 0);
    // An analytics directory used as dirfd must retain filename/flags/mode.
    char analytics[PATH_MAX];
    snprintf(analytics, sizeof analytics, "/tmp/enginex-hook-%ld/analytics", (long)getpid());
    mkdir(path, 0700); // Missing original parents are intentional; do not create them.
    char root[128]; snprintf(root, sizeof root, "/tmp/enginex-hook-%ld", (long)getpid());
    assert(!mkdir(root, 0700) || errno == EEXIST);
    assert(!mkdir(analytics, 0700));
    int ad = open(analytics, O_RDONLY | O_DIRECTORY);
    assert(ad >= 0);
    int (*at_openers[])(int, const char *, int, ...) = {hook_openat, hook_openat64};
    for (size_t i = 0; i < sizeof at_openers / sizeof *at_openers; i++) {
        fd = at_openers[i](ad, "events.db-journal", O_CREAT | O_WRONLY, 0640);
        assert(fd >= 0 && !fstat(fd, &st) && (st.st_mode & 0777) == 0640);
        close(fd);
    }
    assert(faccessat(ad, "events.db-journal", F_OK, 0) == -1);
    close(ad); close(dirfd);
    assert(volatile_path(AT_FDCWD, "/tmp/ordinary.db", mapped) != mapped);
    pid_t pid = 12345;
    char *argv[] = {"crashpad_handler", NULL};
    assert(posix_spawn(&pid, "/usr/bin/crashpad_handler", NULL, NULL, argv, environ) == ENOENT && pid == 12345);
    assert(execv("/usr/bin/crashpad_handler", argv) == -1 && errno == ENOENT);
    argv[0] = "true";
    assert(posix_spawn(&pid, "/bin/true", NULL, NULL, argv, environ) == 0);
    int status; assert(waitpid(pid, &status, 0) == pid && WIFEXITED(status) && !WEXITSTATUS(status));
    hook_test_engine = 0;
    assert(volatile_path(AT_FDCWD, "/data/analytics/posthog.db", mapped) != mapped);
    assert(hook_openat(-99, "events.db", O_RDONLY) == -1 && errno == EBADF);
    puts("File/openat64 isolation, mode/flags, Crashpad rejection and ordinary spawn: PASS");
}

static void *named_worker(void *unused) {
    (void)unused;
    assert(pthread_setname_np(pthread_self(), "Analysis Queue") == 0);
    cpu_set_t cpus; assert(pthread_getaffinity_np(pthread_self(), sizeof cpus, &cpus) == 0);
    assert(!CPU_ISSET(1, &cpus) && !CPU_ISSET(2, &cpus) && CPU_COUNT(&cpus) == CPU_COUNT(&engine_cpus) - 2);
    int policy; struct sched_param p = {.sched_priority = 0};
    // A later Qt priority request must never reintroduce the starvation class.
    assert(!pthread_setschedparam(pthread_self(), SCHED_IDLE, &p));
    assert(!pthread_getschedparam(pthread_self(), &policy, &p) && policy == SCHED_OTHER);
    assert(getpriority(PRIO_PROCESS, 0) == 10);
    assert(syscall(SYS_ioprio_get, 1, 0) == ((2 << 13) | 7));
    return NULL;
}

struct foreign_thread_case { int fd, kind, nice; long io; };

static void *foreign_named_worker(void *arg) {
    const struct foreign_thread_case *test = arg;
    char c;
    assert(read(test->fd, &c, 1) == 1);
    cpu_set_t cpus; assert(!pthread_getaffinity_np(pthread_self(), sizeof cpus, &cpus));
    assert(CPU_ISSET(0, &cpus) && !CPU_ISSET(1, &cpus) && !CPU_ISSET(2, &cpus));
    assert(getpriority(PRIO_PROCESS, 0) == (test->kind == 1 ? test->nice : 10));
    assert(syscall(SYS_ioprio_get, 1, 0) == (test->kind == 2 ? ((2 << 13) | 7) : test->io));
    return NULL;
}

struct qt_thread_case { const char *name; int time64, kind; };

static void *qt_named_worker(void *arg) {
    const struct qt_thread_case *test = arg;
    int before = getpriority(PRIO_PROCESS, 0);
    long io_before = syscall(SYS_ioprio_get, 1, 0);
    int (*name_fn)(int, ...) = test->time64 ? hook_prctl_time64 : hook_prctl;
    assert(!name_fn(PR_SET_NAME, (unsigned long)test->name));
    char name[16];
    assert(!name_fn(PR_GET_NAME, (unsigned long)name));
    assert(!strcmp(name, test->name));
    struct sched_param normal = {.sched_priority = 0}, actual;
    // Qt applies its requested scheduling policy after setting the name.
    assert(!pthread_setschedparam(pthread_self(), SCHED_OTHER, &normal));
    int policy;
    assert(!pthread_getschedparam(pthread_self(), &policy, &actual));
    assert(policy == SCHED_OTHER);
    assert(actual.sched_priority == 0);
    assert(getpriority(PRIO_PROCESS, 0) == (test->kind == 1 ? before : 10));
    cpu_set_t wanted = engine_cpus, got, cpu1;
    CPU_CLR(1, &wanted); // EMain
    CPU_CLR(2, &wanted); // SceneGraph
    if (test->kind == 2) {
        assert(syscall(SYS_ioprio_get, 1, 0) == ((2 << 13) | 7));
    } else {
        assert(syscall(SYS_ioprio_get, 1, 0) == io_before);
    }
    assert(!pthread_getaffinity_np(pthread_self(), sizeof got, &got));
    assert(CPU_EQUAL(&got, &wanted));
    CPU_ZERO(&cpu1); CPU_SET(1, &cpu1);
    assert(!pthread_setaffinity_np(pthread_self(), sizeof cpu1, &cpu1));
    assert(!pthread_getaffinity_np(pthread_self(), sizeof got, &got));
    assert(CPU_EQUAL(&got, &wanted));
    assert(name_fn(PR_SET_NAME, 0UL, 0UL, 0UL, 0UL) == -1 && errno == EFAULT);
    return NULL;
}

static void test_threads(void) {
    hook_test_engine = 1;
    cpu_set_t saved, cpu1;
    assert(!sched_getaffinity(0, sizeof saved, &saved) && CPU_ISSET(1, &saved));
    CPU_ZERO(&cpu1); CPU_SET(1, &cpu1);
    assert(!sched_setaffinity(0, sizeof cpu1, &cpu1));
    initialize_engine_cpus();
    long online = sysconf(_SC_NPROCESSORS_ONLN);
    assert(online > 1 && online <= CPU_SETSIZE);
    assert(CPU_COUNT(&engine_cpus) == online && CPU_ISSET((int)online - 1, &engine_cpus));
    int before = getpriority(PRIO_PROCESS, 0);
    pthread_t thread;
    assert(!pthread_create(&thread, NULL, named_worker, NULL));
    assert(!pthread_join(thread, NULL));
    assert(getpriority(PRIO_PROCESS, 0) == before);
    const char *foreign_names[] = {"QQuickPixmapRea", "Analysis Queue", "FileInfoThread"};
    for (int kind = 1; kind <= 3; kind++) {
        int fds[2]; assert(!pipe(fds));
        struct foreign_thread_case test = {fds[0], kind, before, syscall(SYS_ioprio_get, 1, 0)};
        assert(!pthread_create(&thread, NULL, foreign_named_worker, &test));
        assert(!pthread_setname_np(thread, foreign_names[kind - 1]));
        assert(getpriority(PRIO_PROCESS, 0) == before);
        assert(write(fds[1], "x", 1) == 1);
        assert(!pthread_join(thread, NULL));
        close(fds[0]); close(fds[1]);
    }
    const struct qt_thread_case cases[] = {
        {"Analysis Queue ", 0, 2}, {"Dropbox", 1, 2},
        {"QQuickPixmapRea", 0, 1}, {"FileInfoThread", 1, 3},
    };
    for (size_t i = 0; i < sizeof cases / sizeof *cases; i++) {
        assert(!pthread_create(&thread, NULL, qt_named_worker, (void *)&cases[i]));
        assert(!pthread_join(thread, NULL));
    }
    cpu_set_t main_cpus;
    assert(!sched_getaffinity(0, sizeof main_cpus, &main_cpus) && CPU_EQUAL(&main_cpus, &cpu1));
    assert(getpriority(PRIO_PROCESS, 0) == before);
    assert(hook_prctl_time64(PR_GET_DUMPABLE, 0UL, 0UL, 0UL, 0UL) >= 0);
    assert(thread_class("AudioOut") == 0 && thread_class("AudioRenderer") == 0);
    assert(thread_class("QQuickPixmapRea") == 1 && thread_class("Freeze Checker") == 0);
    assert(thread_class("FileInfoThread") == 3);
    hook_test_engine = 0;
    struct sched_param normal = {.sched_priority = 0};
    assert(!pthread_setschedparam(pthread_self(), SCHED_OTHER, &normal));
    assert(!sched_setaffinity(0, sizeof saved, &saved));
    engine_cpus_ready = 0;
    puts("pthread/prctl/time64 naming, Qt policy override, online CPUs and caller isolation: PASS");
}

struct mock_sw_params { int type; unsigned long start, stop, silence_threshold, silence_size; };
static int mock_get_rc, mock_set_rc, mock_apply_rc, mock_seen_type;
static char alsa_order[16];
static unsigned alsa_count;
static void *mock_pcm;

static int mock_tstamp_get(const void *params, int *type) {
    alsa_order[alsa_count++] = 'g';
    if (!mock_get_rc) *type = ((const struct mock_sw_params *)params)->type;
    return mock_get_rc;
}

static int mock_tstamp_set(void *pcm, void *params, int type) {
    assert(pcm == mock_pcm);
    alsa_order[alsa_count++] = 's';
    mock_seen_type = type;
    if (!mock_set_rc) ((struct mock_sw_params *)params)->type = type;
    return mock_set_rc;
}

static int mock_sw_apply(void *pcm, void *params) {
    assert(pcm == mock_pcm && params);
    alsa_order[alsa_count++] = 'a';
    return mock_apply_rc;
}

static void test_alsa(void) {
    void *old_sw = alsa_sw_cache, *old_set = alsa_tstamp_set_cache, *old_get = alsa_tstamp_get_cache;
    alsa_sw_cache = mock_sw_apply;
    alsa_tstamp_set_cache = mock_tstamp_set;
    alsa_tstamp_get_cache = mock_tstamp_get;
    char pcm; mock_pcm = &pcm;
    hook_test_engine = 1;
    for (int type = 0; type <= 2; type++) {
        struct mock_sw_params params, wanted;
        memset(&params, 0x5a, sizeof params);
        params.type = type; params.silence_threshold = 0;
        memcpy(&wanted, &params, sizeof wanted);
        wanted.type = type == 0 ? 2 : type;
        alsa_count = 0; memset(alsa_order, 0, sizeof alsa_order);
        assert(snd_pcm_sw_params(&pcm, &params) == 0);
        assert(!strcmp(alsa_order, type == 0 ? "gsa" : "ga"));
        assert(!memcmp(&params, &wanted, sizeof params));
    }
    struct mock_sw_params params = {.type = 0, .silence_threshold = 0};
    alsa_count = 0; mock_set_rc = -EINVAL;
    assert(snd_pcm_sw_params(&pcm, &params) == -EINVAL && alsa_count == 2 && params.type == 0);
    mock_set_rc = 0; mock_get_rc = -EINVAL; mock_apply_rc = -EBUSY; alsa_count = 0;
    assert(snd_pcm_sw_params(&pcm, &params) == -EBUSY && alsa_count == 2 && params.type == 0);
    mock_get_rc = 0; mock_apply_rc = 0;
    for (int type = -1; type <= 3; type++) {
        alsa_count = 0;
        assert(!snd_pcm_sw_params_set_tstamp_type(&pcm, &params, type));
        assert(mock_seen_type == (type == 0 ? 2 : type));
    }
    hook_test_engine = 0; params.type = 0; alsa_count = 0;
    assert(!snd_pcm_sw_params(&pcm, &params) && alsa_count == 1 && params.type == 0);
    alsa_count = 0;
    assert(!snd_pcm_sw_params_set_tstamp_type(&pcm, &params, 0) && mock_seen_type == 0);
    alsa_sw_cache = old_sw; alsa_tstamp_set_cache = old_set; alsa_tstamp_get_cache = old_get;
    puts("ALSA setup: realtime -> RAW, preserve explicit clocks/silence, call order and errors: PASS");
}

static int dns_calls;
static const char *dns_node, *dns_service;
static const struct addrinfo *dns_hints;

static int mock_dns(const char *node, const char *service, const struct addrinfo *hints, struct addrinfo **result) {
    assert(node == dns_node && service == dns_service && hints == dns_hints);
    dns_calls++;
    *result = NULL;
    return EAI_AGAIN;
}

static void test_update_dns(void) {
    void *old = getaddrinfo_cache; getaddrinfo_cache = mock_dns;
    hook_test_engine = 1;
    const char *blocked[] = {"autoupdate.airmusictech.com", "AUTOUPDATE.AIRMUSICTECH.COM", "autoupdate.airmusictech.com."};
    struct addrinfo hints = {.ai_family = AF_UNSPEC}, *result;
    for (size_t i = 0; i < sizeof blocked / sizeof *blocked; i++) {
        result = &hints;
        assert(getaddrinfo(blocked[i], "443", &hints, &result) == EAI_NONAME && !result);
    }
    assert(!dns_calls);
    const char *allowed[] = {"device.inmusicbrands.com", "auth.profile.inmusicbrands.com",
        "ipv4.connman.inmusicbrands.com", "api.github.com", "notautoupdate.airmusictech.com",
        "autoupdate.airmusictech.com.example", NULL};
    dns_service = "443"; dns_hints = &hints;
    for (size_t i = 0; i < sizeof allowed / sizeof *allowed; i++) {
        dns_node = allowed[i];
        assert(getaddrinfo(dns_node, dns_service, dns_hints, &result) == EAI_AGAIN);
    }
    hook_test_engine = 0; dns_node = blocked[0];
    assert(getaddrinfo(dns_node, dns_service, dns_hints, &result) == EAI_AGAIN);
    assert(dns_calls == (int)(sizeof allowed / sizeof *allowed) + 1);
    getaddrinfo_cache = old;
    puts("Update DNS: exact official updater host blocked; auth/GitHub/connman/other processes preserved: PASS");
}

// A pack file replaces its qrc node: data, flags and a content timestamp (the QML disk cache key).
static void test_resources(void) {
    char dir[] = "/tmp/hook-qrc-XXXXXX", path[64];
    assert(mkdtemp(dir));
    snprintf(path, sizeof path, "%s/a.qml", dir);
    FILE *f = fopen(path, "w"); assert(f && fputs("Item {}", f) >= 0 && !fclose(f));
    static const uchar names[] = {0, 5, 0, 0, 0, 0, 0, 'a', 0, '.', 0, 'q', 0, 'm', 0, 'l'};
    static const uchar data[] = {0, 0, 0, 4, 's', 't', 'o', 'k'};
    uchar tree[44] = {0}; // rcc v3: node 0 = root dir (1 child, node 1), node 1 = zlib "a.qml" stamped 1
    tree[5] = FLAG_DIRECTORY; tree[9] = 1; tree[13] = 1;
    tree[27] = FLAG_COMPRESSED; tree[43] = 1;
    struct walk w = {.tree = tree, .names = names, .data = data, .node_size = 22};
    snprintf(w.pack, sizeof w.pack, "%s", dir);
    apply(&w, 0, "", 0);
    const uchar *e = tree + 22, *blob = data + be32(e + 10); // the offset wraps on 32-bit, as in Qt
    assert(w.replaced == 1 && !(be16(e + 4) & (FLAG_COMPRESSED | FLAG_ZSTD)));
    assert(be32(blob) == 7 && !memcmp(blob + 4, "Item {}", 7));
    uint64_t stamp = (uint64_t)be32(e + 14) << 32 | be32(e + 18);
    assert(stamp == content_stamp((const uchar *)"Item {}", 7) && stamp != 1);
    assert(stamp >= 1577836800000ULL && stamp < 4102444800000ULL);
    assert(content_stamp((const uchar *)"Item { }", 8) != stamp); // new text, new stamp
    unlink(path); rmdir(dir);
    puts("qrc: pack file replaces data, drops compression, stamps content for the QML cache: PASS");
}

static void test_patch_files(const char *filename) {
    FILE *f = fopen(filename, "rb"); assert(f);
    assert(!fseek(f, 0, SEEK_END)); long size = ftell(f); assert(size > 0);
    rewind(f); char *image = malloc((size_t)size); assert(image);
    assert(fread(image, 1, (size_t)size, f) == (size_t)size); fclose(f);
    ElfW(Ehdr) *header = (void *)image;
    struct dl_phdr_info info = {.dlpi_addr = (uintptr_t)image,
        .dlpi_phdr = (void *)(image + header->e_phoff), .dlpi_phnum = header->e_phnum};
    uintptr_t found = 0;
    engine_base(&info, sizeof info, &found);
    assert(found == (uintptr_t)image);
    const uchar *id = build->id;
    char *at = memmem(image, (size_t)size, id, 20); assert(at);
    *at ^= 1; found = 0;
    engine_base(&info, sizeof info, &found);
    assert(found == 0);
    *at ^= 1;
    for (size_t i = 0; i < build->edit_count; i++) {
        const struct engine_edit *e = &build->edits[i];
        assert(e->offset + e->size <= (size_t)size);
        int state = edit_state((uintptr_t)image, e);
        assert(state == 1 || state == 2);
        memcpy(image + e->offset, e->replacement, e->size);
        assert(edit_state((uintptr_t)image, e) == 2);
        image[e->offset] ^= 0xff;
        assert(edit_state((uintptr_t)image, e) == 0);
    }
    unsigned reverb_sites = 0; // #207: one site per build, in the function the trampoline expects
    for (size_t i = 0; i < build->edit_count; i++)
        if (build->edits[i].replacement == (const char *)reverb_time_jump) {
            assert(build->edits[i].group == EDIT_REVERB && build->edits[i].size == 8);
            assert(sc_reverb_time_context(image + build->edits[i].offset));
            uint32_t vldr; // the displaced vldr s16, [pc, #imm] loads 0.65
            memcpy(&vldr, build->edits[i].expected + 4, 4);
            assert((vldr & 0xffffff00u) == 0xed9f8a00u);
            float value;
            memcpy(&value, image + build->edits[i].offset + 4 + 8 + (vldr & 0xffu) * 4u, 4);
            assert(value == 0.65f);
            reverb_sites++;
        }
    assert(reverb_sites == 1);
    // Engine's A2DP sender is where install_bt_send looks for it
    assert(build->bt_send != 0);
    if (build->bt_send) {
        static const uint32_t sender_prologue[] = {0xe16d42f4, 0xe1a04001}; // strd r4,[sp,#-36]!; mov r4,r1
        assert((size_t)size >= build->bt_send + sizeof sender_prologue && !memcmp(image + build->bt_send, sender_prologue, sizeof sender_prologue));
        // bt_ring_room reads the ring's write index and size from the sender object: here are the two loads, in both armhf builds
        const uint32_t ring_loads[] = {0xe5970000u | 5u << 12 | BT_RING_WR, 0xe5970000u | 10u << 12 | BT_RING_SIZE}; // ldr r5, [r7, #0x34]; ldr sl, [r7, #0x2c]
        assert(!memcmp(image + build->bt_send + 0xa8, ring_loads, sizeof ring_loads));
    }
    if (!strcmp(build->name, "5.4.0")) {
        assert(build->edit_count == 33);
        // #49: consoles (isConsole +0x23e != 0) skip SamplerOutput fallback; players have
        // isConsole == 0, and when four_deck_waveform=1 clears isPlayer (+0x23d),
        // the branch must still target Layer A / Layer B unconditionally.
        const uint32_t sampler_br = 0x1a4ca28u;
        uint32_t is_console_load, console_beq, is_player_load;
        memcpy(&is_console_load, image + (sampler_br - 0x1d8u), 4);
        memcpy(&console_beq, image + (sampler_br - 0x1a4u), 4);
        memcpy(&is_player_load, image + (sampler_br - 0xcu), 4);
        assert(is_console_load == 0xe5d0323eu &&
               console_beq == 0x0a000064u &&
               is_player_load == 0xe5d0323du);
        int sampler_patched = 0;
        for (size_t i = 0; i < build->edit_count; i++) {
            const struct engine_edit *e = &build->edits[i];
            if (e->offset == sampler_br) {
                uint32_t branch;
                assert(e->size == 4 && e->group == EDIT_ONE);
                memcpy(&branch, e->replacement, 4);
                assert(branch == 0xea00014eu); // unconditional b Layer A / Layer B
                sampler_patched = 1;
            }
        }
        assert(sampler_patched);
    }
    if (!strcmp(build->name, "5.4.0-sclive4")) assert(build->edit_count == 35);
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        size_t bytes;
        const void *expected = dsp_expected(i, &bytes);
        assert(dsp_hooks[i].offset + bytes <= (size_t)size);
        assert(!memcmp(image + dsp_hooks[i].offset, expected, bytes));
    }
    // #77: a model constructor stores the all-in-ones' 10 s zoom-out limit at config_zoom
    // (mov rX, #10 ... str rX, [r4, #config_zoom]).
    int zoom10 = 0;
    for (size_t a = 0; a + 36 <= (size_t)size && !zoom10; a += 4) {
        uint32_t x;
        memcpy(&x, image + a, 4);
        if ((x & 0xffff0fff) != 0xe3a0000a) continue;
        for (int k = 1; k <= 8 && !zoom10; k++) {
            uint32_t y;
            memcpy(&y, image + a + 4 * k, 4);
            zoom10 = y == (0xe5840000 | (x & 0xf000) | build->config_zoom);
        }
    }
    assert(zoom10);
    const uint32_t *api = NULL;
    // The data LOAD segment's file offset differs from its runtime address.
    for (unsigned i = 0; i < info.dlpi_phnum; i++) {
        const ElfW(Phdr) *p = &info.dlpi_phdr[i];
        if (p->p_type != PT_LOAD || build->sqlite_api < p->p_vaddr ||
            build->sqlite_api + 136 * sizeof *api > p->p_vaddr + p->p_filesz) continue;
        size_t offset = p->p_offset + build->sqlite_api - p->p_vaddr;
        assert(offset + 136 * sizeof *api <= (size_t)size);
        api = (const void *)(image + offset);
    }
    assert(api);
    assert(api[55] == build->sqlite_exec && api[70] == build->sqlite_open && api[135] == build->sqlite_open_v2);
    assert(!memcmp(image + build->sqlite_exec, build->sqlite_prefix[0], 8));
    if (build->sqlite_opendb) {
        const uint32_t *open = (const void *)(image + build->sqlite_open);
        assert(open[0] == 0xe3a03000 && open[1] == 0xe3a02006);
        assert(arm_branch_target((uintptr_t)&open[2]) == (uintptr_t)image + build->sqlite_opendb);
        assert(arm_branch_target((uintptr_t)image + build->sqlite_open_v2) == (uintptr_t)image + build->sqlite_opendb);
        assert(!memcmp(image + build->sqlite_opendb, build->sqlite_prefix[1], 8));
    } else {
        assert(!memcmp(image + build->sqlite_open, build->sqlite_prefix[1], 8));
        assert(!memcmp(image + build->sqlite_open_v2, build->sqlite_prefix[2], 8));
    }
    // HF_SHADOW_PAUSED_FOLLOW: WaveFormPositionItem::currentPosition, its slot in both
    // vtables, and the waveformPositionItem case of PlanckGUI::qt_static_metacall, whose
    // next instructions read the vector the hook reads (begin and end, from r0 = PlanckGUI).
    if (build->shadow_position_fn) {
        assert(!memcmp(image + build->shadow_position_fn, build->shadow_position_prefix, build->shadow_position_prefix_size));
        const uint32_t vtables[] = {build->shadow_vtable_a, build->shadow_vtable_b};
        for (unsigned v = 0; v < 2; v++) {
            uint32_t slot = vtables[v] + build->shadow_vtable_slot, held = 0;
            for (unsigned i = 0; i < info.dlpi_phnum; i++) {
                const ElfW(Phdr) *p = &info.dlpi_phdr[i];
                if (p->p_type == PT_LOAD && slot >= p->p_vaddr && slot + 4 <= p->p_vaddr + p->p_filesz)
                    memcpy(&held, image + p->p_offset + slot - p->p_vaddr, 4);
            }
            assert(held == build->shadow_position_fn);
        }
    }
    if (build->shadow_capture_site) {
        uint32_t site[6];
        memcpy(site, image + build->shadow_capture_site, sizeof site);
        assert(build->shadow_position_fn && !memcmp(site, build->shadow_capture_prefix, 8));
        assert(site[2] == 0xe3530000 && site[3] >> 24 == 0xda); // cmp r3, #0; ble
        assert(site[4] == (0xe5901000 | build->shadow_array_offset));     // ldr r1, [r0, #vector]
        assert(site[5] == (0xe5902000 | (build->shadow_array_offset + 4))); // ldr r2, [r0, #vector + 4]
    }
    // Color FX channel knobs (install_cfx_scope): on the real Engine the two prologues are the ones the
    // hook checks, and slot 4 of SweepFxControl's vtable holds setValue, so the slot patch has something to replace.
    {
        uint32_t value = 0, slot = 0, process = 0;
        if (!strcmp(build->name, "5.4.0")) value = 0xe53d64, slot = 0x2c8921c, process = 0xfa87e8;
        else if (!strcmp(build->name, "5.4.0-sclive4")) value = 0xe632dc, slot = 0x2d0a97c, process = 0xfb83a4;
        assert(value && slot && process);
        static const uint32_t value_prefix[] = {0xe52d400c, 0xe98d4800}, process_prefix[] = {0xe16d42f4, 0xe1cd60f8};
        uint32_t held = 0;
        for (unsigned i = 0; i < info.dlpi_phnum; i++) {
            const ElfW(Phdr) *p = &info.dlpi_phdr[i];
            if (p->p_type == PT_LOAD && slot >= p->p_vaddr && slot + 4 <= p->p_vaddr + p->p_filesz)
                memcpy(&held, image + p->p_offset + slot - p->p_vaddr, 4);
        }
        assert(held == value);
        assert(!memcmp(image + value, value_prefix, 8) && !memcmp(image + process, process_prefix, 8));
    }
    // #256: verify build->feature_object points to a real Feature object whose vtable[0]
    // is Feature::isEnabled(), and on 5.3.0-sclive4 matches the StemsPreRenderedPlayback
    // global read by PlanckScriptRoot::hasStemsPreRenderedPlayback().
    const ElfW(Phdr) *feat_seg = NULL;
    size_t feat_off = 0;
    for (unsigned i = 0; i < info.dlpi_phnum; i++) {
        const ElfW(Phdr) *p = &info.dlpi_phdr[i];
        if (p->p_type != PT_LOAD || build->feature_object < p->p_vaddr ||
            build->feature_object + 16 > p->p_vaddr + p->p_filesz) continue;
        feat_seg = p;
        feat_off = p->p_offset + build->feature_object - p->p_vaddr;
        break;
    }
    assert(feat_seg && (feat_seg->p_flags & PF_W) && feat_off + 16 <= (size_t)size);
    uint32_t feat_words[4];
    memcpy(feat_words, image + feat_off, sizeof feat_words);
    assert(feat_words[1] == 0);
    assert(feat_words[2] == feat_words[0] + 0x10 && feat_words[3] == feat_words[0] + 0x1c);
    uint32_t vt0 = 0;
    for (unsigned i = 0; i < info.dlpi_phnum; i++) {
        const ElfW(Phdr) *p = &info.dlpi_phdr[i];
        if (p->p_type != PT_LOAD || feat_words[0] < p->p_vaddr ||
            feat_words[0] + 4 > p->p_vaddr + p->p_filesz) continue;
        size_t off = p->p_offset + feat_words[0] - p->p_vaddr;
        assert(off + 4 <= (size_t)size);
        memcpy(&vt0, image + off, 4);
        break;
    }
    assert(vt0 != 0);
    const ElfW(Phdr) *fn_seg = NULL;
    size_t fn_off = 0;
    for (unsigned i = 0; i < info.dlpi_phnum; i++) {
        const ElfW(Phdr) *p = &info.dlpi_phdr[i];
        if (p->p_type != PT_LOAD || vt0 < p->p_vaddr ||
            vt0 + 16 > p->p_vaddr + p->p_filesz) continue;
        fn_seg = p;
        fn_off = p->p_offset + vt0 - p->p_vaddr;
        break;
    }
    assert(fn_seg && (fn_seg->p_flags & PF_X) && fn_off + 16 <= (size_t)size);
    uint32_t fn[4];
    memcpy(fn, image + fn_off, sizeof fn);
    assert(fn[0] == 0xe5903004 && fn[1] == 0xe52db004 && fn[2] == 0xe28db000 && fn[3] == 0xe5d30000);
    free(image);
    printf("Stock/patched/mismatched edit classification: %s PASS\n", filename);
}

// #55: Engine's analyzer policy overrides retain fair scheduling.
static void test_offline_analyzer(void) {
    int ready[2];
    assert(!pipe(ready));
    pid_t child = fork(); assert(child >= 0);
    if (!child) {
        prctl(PR_SET_NAME, "OfflineAnalyzer");
        char c = 1; assert(write(ready[1], &c, 1) == 1);
        pause();
        _exit(0);
    }
    char c; assert(read(ready[0], &c, 1) == 1);
    hook_test_engine = 1;
    struct sched_param other = {.sched_priority = 0};
    assert(!setpriority(PRIO_PROCESS, (id_t)child, 5) && getpriority(PRIO_PROCESS, (id_t)child) == 10);
    assert(!sched_setscheduler(child, SCHED_OTHER, &other) && sched_getscheduler(child) == SCHED_OTHER);
    // Anything else, and anything outside Engine, is left alone.
    assert(!setpriority(PRIO_PROCESS, 0, 3) && getpriority(PRIO_PROCESS, 0) == 3);
    hook_test_engine = 0;
    assert(!sched_setscheduler(child, SCHED_OTHER, &other) && sched_getscheduler(child) == SCHED_OTHER);
    kill(child, SIGKILL);
    assert(waitpid(child, NULL, 0) == child);
    setpriority(PRIO_PROCESS, 0, 0); // only effective as root; harmless otherwise
    puts("OfflineAnalyzer (#55): Engine's priority/policy changes on an analyzer stay fair, others untouched: PASS");
}

// #49: OfflineAnalyzer replays <file>.perf instead of analysing the copy.
static int oa_seen[16], oa_count;
static float oa_self[64]; // the runner: process() keeps its progress at +0x90
static char oa_payload[16][64];
static double oa_double[16];
static void mock_activate(void *o, const void *meta, int signal, void **args) {
    assert(o == (void *)oa_self && meta == oa_meta && oa_count < 16);
    if (args && (signal == OA_PROGRESS_SIG || signal == OA_DONE)) oa_double[oa_count] = *(double *)args[1];
    else if (args) {
        const struct oa_bytes *b = args[1];
        assert(b->size < 64 && *b->d >= 1);
        memcpy(oa_payload[oa_count], b->ptr, (size_t)b->size);
    } else assert(signal == OA_STARTED || signal == OA_STOPPED || signal == OA_FINISHED);
    oa_seen[oa_count++] = signal;
}
static void mock_make_bytes(struct oa_bytes *b, const char *data, int len) {
    b->d = malloc(16 + (size_t)len);
    b->d[0] = 1;
    b->ptr = (char *)b->d + 16;
    b->size = len;
    memcpy(b->ptr, data, (size_t)len);
}
static void test_shadow_replay(void) {
    oa_activate = mock_activate;
    oa_make_bytes = mock_make_bytes;
    oa_meta = (void *)&oa_seen;
    static const char dir[] = "/tmp/test-oa-replay";
    mkdir(dir, 0755);
    // "é" exercises the UTF-16 -> UTF-8 path conversion.
    static const uint16_t name[] = {'/','t','m','p','/','t','e','s','t','-','o','a','-','r','e','p','l','a','y','/',0xe9,'.','f','l','a','c'};
    struct oa_string qs = {NULL, name, sizeof name / sizeof *name};
    char track[44] = "TRACK", beats[5] = "BEATS", overview[27] = "OVERVIEW";
    double bpm = 123.456;
    uint32_t one = 1, lt = sizeof track, lb = sizeof beats, lo = sizeof overview;
    FILE *f = fopen("/tmp/test-oa-replay/\xc3\xa9.flac.perf", "wb");
    assert(f);
    fwrite("EXPF", 1, 4, f); fwrite(&one, 4, 1, f); fwrite(&bpm, 8, 1, f);
    fwrite(&lt, 4, 1, f); fwrite(track, 1, lt, f);
    fwrite(&lb, 4, 1, f); fwrite(beats, 1, lb, f);
    fwrite(&lo, 4, 1, f); fwrite(overview, 1, lo, f);
    fclose(f);
    uchar prefs[13] = {0};
    assert(oa_replay(oa_self, &qs, prefs));
    static const int want[] = {OA_STARTED, OA_TRACK, OA_BEATS, OA_OVERVIEW, OA_OVERVIEW_RGB, OA_PROGRESS_SIG, OA_TRACK, OA_DONE, OA_FINISHED};
    assert(oa_count == 9 && !memcmp(oa_seen, want, sizeof want));
    assert(!strcmp(oa_payload[1], "TRACK") && !strcmp(oa_payload[2], "BEATS") && !strcmp(oa_payload[4], "OVERVIEW"));
    assert(oa_double[5] == 1.0 && oa_self[OA_PROGRESS / 4] == 1.0f && oa_double[7] == (double)(float)bpm);
    // The source's RGB overview next to the copy's .perf is the replayed RGB overview,
    // not the stored 3-band one (other colours on the deck); a malformed one is not.
    {
        unsigned char rgbov[30] = {0};
        rgbov[7] = 1; rgbov[15] = 1; // 1 bin
        memcpy(rgbov + 24, "RGBRGB", 6);
        f = fopen("/tmp/test-oa-replay/\xc3\xa9.flac.perf.rgb", "wb"); assert(f); fwrite(rgbov, 1, sizeof rgbov, f); fclose(f);
        oa_count = 0;
        assert(oa_replay(oa_self, &qs, prefs) && oa_count == 9 && oa_seen[4] == OA_OVERVIEW_RGB);
        assert(!memcmp(oa_payload[4], rgbov, sizeof rgbov) && !strcmp(oa_payload[3], "OVERVIEW"));
        f = fopen("/tmp/test-oa-replay/\xc3\xa9.flac.perf.rgb", "ab"); assert(f); fputc('x', f); fclose(f);
        oa_count = 0;
        assert(oa_replay(oa_self, &qs, prefs) && !strcmp(oa_payload[4], "OVERVIEW"));
        assert(!unlink("/tmp/test-oa-replay/\xc3\xa9.flac.perf.rgb"));
        oa_count = 0;
        assert(oa_replay(oa_self, &qs, prefs) && oa_count == 9);
    }
    // #346: an armed .perf.regrid.run marker is consumed and skips oa_settle().
    f = fopen("/tmp/test-oa-replay/\xc3\xa9.flac.perf.regrid.run", "wb"); assert(f); fputs("g2", f); fclose(f);
    oa_count = 0;
    assert(oa_replay(oa_self, &qs, prefs) && oa_count == 9 && oa_seen[2] == OA_BEATS);
    assert(access("/tmp/test-oa-replay/\xc3\xa9.flac.perf.regrid.run", F_OK) != 0);
    // A completed streaming download uses the analysis registered by the
    // rekordbox row fill; the analyzer delivers the imported grid without decoding.
    const char *old_rbx_dir = sc_rbx_dir;
    sc_rbx_dir = dir;
    static const uint16_t streamed[] = u"/data/downloads/TIDAL/0123456789012345678901234567890123456789.flac";
    const struct oa_string download = {NULL, streamed, sizeof streamed / sizeof *streamed - 1};
    oa_count = 0;
    assert(!oa_replay(oa_self, &download, prefs) && oa_count == 0);
    const char *registered = "/tmp/test-oa-replay/0123456789012345678901234567890123456789.perf";
    assert(!link("/tmp/test-oa-replay/\xc3\xa9.flac.perf", registered));
    assert(oa_replay(oa_self, &download, prefs) && oa_count == 9 && oa_seen[2] == OA_BEATS);
    assert(!strcmp(oa_payload[2], "BEATS"));
    static const uint16_t m4a[] = u"/data/downloads/TIDAL/0123456789012345678901234567890123456789.m4a";
    const struct oa_string aac = {NULL, m4a, sizeof m4a / sizeof *m4a - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &aac, prefs) && oa_count == 9 && oa_seen[2] == OA_BEATS);
    prefs[12] = 1; // a rekordbox Link track's RGB overview is Engine's own as well
    oa_count = 0;
    assert(!oa_replay(oa_self, &download, prefs) && oa_count == 0);
    prefs[12] = 0;
    assert(!unlink(registered));
    sc_rbx_dir = old_rbx_dir;
    // stopBeatDetection while the replay waits for Engine's loader: stopped, finished.
    oa_count = 0;
    ((uchar *)oa_self)[OA_STOP] = 1;
    assert(oa_replay(oa_self, &qs, prefs) && oa_count == 3 && oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    ((uchar *)oa_self)[OA_STOP] = 0;
    // prefs byte 12 set (RGB-only request, RGB waveform type): never replayed, Engine
    // builds the RGB overview itself, so a shadow copy and its source draw the same
    // colours (the replayed bytes differed and blanked a Link copy's overview, 11-19).
    oa_count = 0;
    prefs[12] = 1;
    assert(!oa_replay(oa_self, &qs, prefs) && oa_count == 0);
    prefs[12] = 0;
    // With .perf.regrid.run staged, corrupt .perf consumes .perf.regrid.run and
    // skips analysis (STARTED -> STOPPED -> FINISHED) rather than calling OfflineAnalyzer.
    f = fopen("/tmp/test-oa-replay/\xc3\xa9.flac.perf", "r+b"); assert(f); fwrite("XXXX", 1, 4, f); fclose(f);
    f = fopen("/tmp/test-oa-replay/\xc3\xa9.flac.perf.regrid.run", "wb"); assert(f); fputs("g3", f); fclose(f);
    oa_count = 0;
    assert(oa_replay(oa_self, &qs, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    assert(access("/tmp/test-oa-replay/\xc3\xa9.flac.perf.regrid.run", F_OK) != 0);
    // Without .perf.regrid.run on a non-shadow path, corrupt or missing .perf still falls through to stock analysis.
    oa_count = 0;
    assert(!oa_replay(oa_self, &qs, prefs) && oa_count == 0);
    unlink("/tmp/test-oa-replay/\xc3\xa9.flac.perf");
    oa_count = 0;
    assert(!oa_replay(oa_self, &qs, prefs) && oa_count == 0);
    // Engine analyses its own copy of a /data file: the shadow copy's .perf
    // with that name and size is used; another size is a different file.
    static const uint16_t copy[] = {'/','t','m','p','/','t','e','s','t','-','o','a','-','r','e','p','l','a','y','/',
        'c','o','p','i','e','s','/','a','b','-','c','d','_','x','_','y','.','m','p','3'};
    struct oa_string cs = {NULL, copy, sizeof copy / sizeof *copy};
    mkdir("/tmp/test-oa-replay/copies", 0755);
    mkdir("/tmp/test-oa-replay/shadow-v3", 0755);
    mkdir("/tmp/test-oa-replay/shadow-v3/peer-1", 0755);
    mkdir("/tmp/test-oa-replay/shadow-v3/peer-1/Contents", 0755);
    f = fopen("/tmp/test-oa-replay/copies/ab-cd_x_y.mp3", "wb"); assert(f); fputs("AUDIO", f); fclose(f);
    f = fopen("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3", "wb"); assert(f); fputs("AUDIOX", f); fclose(f);
    f = fopen("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3.perf", "wb"); assert(f);
    fwrite("EXPF", 1, 4, f); fwrite(&one, 4, 1, f); fwrite(&bpm, 8, 1, f);
    fwrite(&lt, 4, 1, f); fwrite(track, 1, lt, f);
    fwrite(&lb, 4, 1, f); fwrite(beats, 1, lb, f);
    fwrite(&lo, 4, 1, f); fwrite(overview, 1, lo, f);
    fclose(f);
    oa_count = 0;
    assert(!oa_replay(oa_self, &cs, prefs) && oa_count == 0);
    f = fopen("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3", "wb"); assert(f); fputs("AUDIO", f); fclose(f);
    prefs[12] = 0;
    assert(oa_replay(oa_self, &cs, prefs) && oa_count == 9 && oa_seen[2] == OA_BEATS);
    // RGB-only request on a shadow copy (Engine's copy or the copy itself): no replay.
    static const uint16_t direct[] = u"/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3";
    const struct oa_string ds = {NULL, direct, sizeof direct / sizeof *direct - 1};
    prefs[12] = 1;
    oa_count = 0;
    assert(!oa_replay(oa_self, &cs, prefs) && oa_count == 0);
    assert(!oa_replay(oa_self, &ds, prefs) && oa_count == 0);
    prefs[12] = 0;
    assert(oa_replay(oa_self, &ds, prefs) && oa_count == 9 && oa_seen[2] == OA_BEATS);
    // Shadow-copy choke point: corrupt or missing .perf on a shadow copy (direct
    // OA_SHADOW/peer-* or Engine's inMusicTempFiles copy of it) skips analysis
    // (STARTED -> STOPPED -> FINISHED) and NEVER falls through to OfflineAnalyzer.
    f = fopen("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3.perf", "wb"); assert(f); fputs("BAD!", f); fclose(f);
    oa_count = 0;
    assert(oa_replay(oa_self, &ds, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    oa_count = 0;
    assert(oa_replay(oa_self, &cs, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    assert(!unlink("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3.perf"));
    oa_count = 0;
    assert(oa_replay(oa_self, &ds, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    oa_count = 0;
    assert(oa_replay(oa_self, &cs, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    // Restore valid .perf for the late-Link alias test below.
    f = fopen("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3.perf", "wb"); assert(f);
    fwrite("EXPF", 1, 4, f); fwrite(&one, 4, 1, f); fwrite(&bpm, 8, 1, f);
    fwrite(&lt, 4, 1, f); fwrite(track, 1, lt, f);
    fwrite(&lb, 4, 1, f); fwrite(beats, 1, lb, f);
    fwrite(&lo, 4, 1, f); fwrite(overview, 1, lo, f);
    fclose(f);
    // A late Link analysis arrives after the named copy, without an alias or
    // the Engine SQLite install. A same-name copy of another size is not a hit.
    const char *named_audio = OA_ENGINE_COPIES "ab-cd_link.m4a";
    static const uint16_t named_path[] = u"/tmp/test-oa-replay/copies/ab-cd_link.m4a";
    const struct oa_string named = {NULL, named_path, sizeof named_path / sizeof *named_path - 1};
    const char *entry = "/tmp/test-oa-replay/names/5/link.m4a";
    const char *late = "/tmp/test-oa-replay/855.bin.perf";
    sc_rbx_dir = dir;
    assert(!mkdir("/tmp/test-oa-replay/names", 0755));
    assert(!mkdir("/tmp/test-oa-replay/names/5", 0755));
    f = fopen(entry, "wb"); assert(f); fputs("855\n", f); fclose(f);
    f = fopen(named_audio, "wb"); assert(f); fputs("AUDIO", f); fclose(f);
    oa_count = 0;
    assert(!oa_replay(oa_self, &named, prefs) && oa_count == 0);
    assert(!link("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3.perf", late));
    assert(oa_replay(oa_self, &named, prefs) && oa_count == 9 && oa_seen[2] == OA_BEATS);
    f = fopen(named_audio, "ab"); assert(f); fputs("X", f); fclose(f);
    oa_count = 0;
    assert(!oa_replay(oa_self, &named, prefs) && oa_count == 0);
    assert(!truncate(named_audio, 5));
    f = fopen(entry, "wb"); assert(f); fputs("0\n", f); fclose(f);
    assert(!oa_replay(oa_self, &named, prefs) && oa_count == 0);
    assert(!unlink(late) && !unlink(entry) && !unlink(named_audio));
    assert(!rmdir("/tmp/test-oa-replay/names/5") && !rmdir("/tmp/test-oa-replay/names"));
    sc_rbx_dir = old_rbx_dir;
    unlink("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3.perf");
    unlink("/tmp/test-oa-replay/shadow-v3/peer-1/Contents/x_y.mp3");
    unlink("/tmp/test-oa-replay/copies/ab-cd_x_y.mp3");
    rmdir("/tmp/test-oa-replay/shadow-v3/peer-1/Contents");
    rmdir("/tmp/test-oa-replay/shadow-v3/peer-1");
    rmdir("/tmp/test-oa-replay/shadow-v3");
    rmdir("/tmp/test-oa-replay/copies");
    rmdir(dir);
    unlink(OA_LOG);
    puts("OfflineAnalyzer (#49): <file>.perf is replayed as the stock signals, bad or missing ones fall through: PASS");
}

// BH-GF4-4: the bundle is in /data/enginex; the processor there is found without
// the legacy data compat link, and wins over a legacy copy.
static void test_stems_processor_prefers_enginex(void) {
    char dir[] = "/tmp/stems-enginex-XXXXXX", p[PATH_MAX];
    assert(mkdtemp(dir));
    assert(snprintf(p, sizeof p, "%s/enginex", dir) > 0 && !mkdir(p, 0700));
    assert(snprintf(p, sizeof p, "%s/enginex/bin", dir) > 0 && !mkdir(p, 0700));
    assert(snprintf(p, sizeof p, "%s/legacy", dir) > 0 && !mkdir(p, 0700));
    snprintf(stems_enginex_file, sizeof stems_enginex_file, "%s/enginex/stems-processor", dir);
    snprintf(stems_enginex_bin_file, sizeof stems_enginex_bin_file, "%s/enginex/bin/stems-processor", dir);
    snprintf(stems_bundle_file, sizeof stems_bundle_file, "%s/legacy/stems-processor", dir);
    snprintf(stems_bin_file, sizeof stems_bin_file, "%s/legacy/bin-stems-processor", dir);
    const char *stock = "/usr/local/bin/stems-processor";
    assert(raw_access(stock, F_OK) != 0); // Run on the build host, never a deck.
    hook_test_engine = 1;
    FILE *f = fopen(stems_enginex_bin_file, "w");
    assert(f && fputs("#!/bin/sh\nexit 0\n", f) >= 0 && !fclose(f) && !chmod(stems_enginex_bin_file, 0755));
    assert(!strcmp(stems_processor_path(stock), stems_enginex_bin_file)); // no compat link needed
    f = fopen(stems_bundle_file, "w");
    assert(f && fputs("#!/bin/sh\nexit 1\n", f) >= 0 && !fclose(f) && !chmod(stems_bundle_file, 0755));
    assert(!strcmp(stems_processor_path(stock), stems_enginex_bin_file)); // and it wins over a legacy copy
    assert(!unlink(stems_enginex_bin_file));
    assert(!strcmp(stems_processor_path(stock), stems_bundle_file)); // a deck not migrated yet
    assert(!unlink(stems_bundle_file));
    hook_test_engine = 0;
    stems_enginex_file[0] = stems_enginex_bin_file[0] = stems_bundle_file[0] = stems_bin_file[0] = 0;
    assert(snprintf(p, sizeof p, "%s/enginex/bin", dir) > 0 && !rmdir(p));
    assert(snprintf(p, sizeof p, "%s/enginex", dir) > 0 && !rmdir(p));
    assert(snprintf(p, sizeof p, "%s/legacy", dir) > 0 && !rmdir(p) && !rmdir(dir));
    puts("stems-processor (BH-GF4-4): /data/enginex first, then the legacy data directory: PASS");
}

static void test_stems_processor_fallback(void) {
    char dir[] = "/tmp/stems-fallback-XXXXXX", bin[PATH_MAX];
    assert(mkdtemp(dir));
    assert(snprintf(stems_bundle_file, sizeof stems_bundle_file, "%s/stems-processor", dir) > 0);
    assert(snprintf(bin, sizeof bin, "%s/bin", dir) > 0);
    assert(!mkdir(bin, 0700));
    assert(snprintf(stems_bin_file, sizeof stems_bin_file, "%s/bin/stems-processor", dir) > 0);
    const char *stock = "/usr/local/bin/stems-processor";
    assert(raw_access(stock, F_OK) != 0); // Run on the build host, never a deck.
    hook_test_engine = 1;
    assert(!strcmp(stems_processor_path(stock), stock));
    struct statx stx;
    struct stat st;
    assert(statx(AT_FDCWD, stock, 0, 0xfffu, &stx) == -1);
    assert(open(stock, O_RDONLY) == -1);
    assert(stat(stock, &st) == -1);
    const char *paths[] = {stems_bundle_file, stems_bin_file};
    for (unsigned i = 0; i < sizeof paths / sizeof *paths; i++) {
        FILE *f = fopen(paths[i], "w");
        assert(f && fputs("#!/bin/sh\nexit 0\n", f) >= 0 && !fclose(f));
        assert(!chmod(paths[i], 0644));
        assert(!strcmp(stems_processor_path(stock), stock));
        assert(statx(AT_FDCWD, stock, 0, 0xfffu, &stx) == -1);
        assert(open(stock, O_RDONLY) == -1);
        assert(stat(stock, &st) == -1);
        assert(!chmod(paths[i], 0755));
        // Other processes must still see the missing original path.
        hook_test_engine = 0;
        assert(access(stock, X_OK) == -1);
        assert(statx(AT_FDCWD, stock, 0, 0xfffu, &stx) == -1);
        assert(open(stock, O_RDONLY) == -1);
        assert(stat(stock, &st) == -1);
        hook_test_engine = 1;
        assert(!strcmp(stems_processor_path(stock), paths[i]));
        assert(access(stock, X_OK) == 0);
        memset(&stx, 0, sizeof stx);
        assert(statx(AT_FDCWD, stock, AT_NO_AUTOMOUNT, 0xfffu, &stx) == 0);
        assert(S_ISREG(stx.stx_mode) && stx.stx_size > 0);
        // Engine's Stems launcher checks the processor with std::filesystem::status() (stat).
        memset(&st, 0, sizeof st);
        assert(stat(stock, &st) == 0 && S_ISREG(st.st_mode) && st.st_size > 0);
        int fd = open(stock, O_RDONLY);
        assert(fd >= 0);
        char bytes[2];
        assert(read(fd, bytes, sizeof bytes) == sizeof bytes && !memcmp(bytes, "#!", sizeof bytes));
        assert(!close(fd) && !unlink(paths[i]));
    }
    assert(!strcmp(stems_processor_path("/bin/sh"), "/bin/sh"));
    hook_test_engine = 0;
    assert(!rmdir(bin) && !rmdir(dir));
    puts("stems-processor fallback: isolated access/statx/stat/open, missing/non-executable and non-Engine paths: PASS");
}

static void test_alsa_boot_hook(void) {
    hook_test_engine = 1;
    g_hook_initialized = 1;
    void *dst = (void *)0x1234;
    assert(enginex_alsa_boot_hook(NULL, NULL, &dst, NULL) == 0);
    assert(dst == NULL);
    dst = (void *)0x1234;
    assert(snd_config_hook_enginex_alsa_boot_hook(NULL, NULL, &dst, NULL) == 0);
    assert(dst == NULL);

    g_hook_initialized = 0;
    system("mkdir -p /run 2>/dev/null; touch /run/enginex-alsa-reexec.once");
    assert(enginex_alsa_boot_hook(NULL, NULL, &dst, NULL) == 0);
    unlink("/run/enginex-alsa-reexec.once");

    g_hook_initialized = 1;
    hook_test_engine = 0;
    puts("enginex_alsa_boot_hook: no-op when initialized or reexec marker exists, resets dst: PASS");
}


// #206: map a fresh private copy of an Engine binary as the loader would see it.
static char *rec_stream_image(const char *filename, size_t *len) {
    FILE *f = fopen(filename, "rb"); assert(f);
    assert(!fseek(f, 0, SEEK_END)); long size = ftell(f); assert(size > 0);
    rewind(f);
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    *len = ((size_t)size + page - 1) / page * page;
    char *image = mmap(NULL, *len, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED && fread(image, 1, (size_t)size, f) == (size_t)size);
    fclose(f);
    ElfW(Ehdr) *header = (void *)image;
    struct dl_phdr_info info = {.dlpi_addr = (uintptr_t)image,
        .dlpi_phdr = (void *)(image + header->e_phoff), .dlpi_phnum = header->e_phnum};
    uintptr_t found = 0;
    engine_base(&info, sizeof info, &found);
    assert(found == (uintptr_t)image);
    return image;
}

// #206: recording with streaming tracks. The 8 sites of a build are applied all
// together on all-in-ones, never on the players (no recorder; Engine stays as before),
// and none of them if any one site differs from stock.
static void test_rec_stream(const char *filename) {
    size_t len, page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = rec_stream_image(filename, &len);
    size_t first = build->edit_count, count = 0;
    for (size_t i = 0; i < build->edit_count; i++)
        if (build->edits[i].group == EDIT_REC_STREAM) { if (first > i) first = i; count++; }
    assert(count == 8 && first + 8 == build->edit_count);
    // Exact replacement instructions (A32): nop / mov rX, #0 / branch to the loop tail.
    const uint32_t want[8] = {0xe320f000, 0xe3a07000, 0xe3a07000, 0xe3a03000, 0xe3a03000, 0, 0xe320f000, 0xe320f000};
    for (size_t k = 0; k < 8; k++) {
        const struct engine_edit *e = &build->edits[first + k];
        assert(edit_state((uintptr_t)image, e) == 1); // stock bytes on the real binary
        uint32_t ins; memcpy(&ins, e->replacement, 4);
        if (k != 5) assert(ins == want[k]);
    }
    // Recorder guard: the conditional branch becomes unconditional, same target.
    uint32_t cond, uncond;
    memcpy(&cond, build->edits[first + 5].expected, 4); memcpy(&uncond, build->edits[first + 5].replacement, 4);
    assert((cond & 0xf0000000) == 0x00000000 && (uncond & 0xf0000000) == 0xe0000000 && (cond & 0x0fffffff) == (uncond & 0x0fffffff));
    // The adjacent PlaylistDeck/PlayState read (+0xf2) stays stock.
    uint32_t pdeck; memcpy(&pdeck, image + build->edits[first + 4].offset - 4, 4);
    assert(pdeck == 0xe5d720f2);
    munmap(image, len);

    char code_path[] = "/tmp/product-code-XXXXXX";
    int cfd = mkstemp(code_path); assert(cfd >= 0); close(cfd);
    const char *saved = product_code_path;
    product_code_path = code_path;
    const struct { const char *board; int corrupt, patched; } cases[] = {
        {"JP07", 0, 0}, {"JP08", 0, 0}, {"JP13", 0, 0}, {"JP14", 0, 0},
        {"JC11", 0, 1}, {"JC16", 0, 1}, {"NH08", 0, 1}, {"JP11", 0, 1}, {"JP21", 0, 1}, {"JC11", 1, 0}};
    for (size_t c = 0; c < sizeof cases / sizeof *cases; c++) {
        FILE *f = fopen(code_path, "w");
        assert(f && fputs(cases[c].board, f) >= 0 && !fclose(f));
        image = rec_stream_image(filename, &len);
        if (cases[c].corrupt) image[build->edits[first + 7].offset] ^= 0xff;
        const char *board = cases[c].board;
        int gate = !cases[c].corrupt && !strcmp(build->name, "5.4.0") &&
            (!strcmp(board, "JP07") || !strcmp(board, "JP13") || !strcmp(board, "JC11") || !strcmp(board, "NH08"));
        if (gate) {
            prepare_aux((uintptr_t)image, page);
            prepare_config((uintptr_t)image, page);
            prepare_reverb_time((uintptr_t)image, page);
            prepare_stems_feature((uintptr_t)image, page);
        }
        apply_engine_edits((uintptr_t)image, page);
        if (gate) {
            unsigned applied = 0;
            for (size_t i = 0; i < build->edit_count; i++)
                applied += edit_state((uintptr_t)image, &build->edits[i]) == 2;
            unsigned want = !strcmp(board, "NH08") ? 32 : (!strcmp(board, "JC11") ? 31 : 22);
            assert(applied == want);
            assert(DSP_HOOK_COUNT == 21);
            printf("Default gate compatibility (%s): %u edits, %u DSP sites: PASS\n", board, applied, (unsigned)DSP_HOOK_COUNT);
        }
        apply_engine_edits((uintptr_t)image, page); // idempotent
        for (size_t k = 0; k < 8; k++) {
            int st = edit_state((uintptr_t)image, &build->edits[first + k]);
            if (cases[c].corrupt && k == 7) assert(st == 0);
            else assert(st == (cases[c].patched ? 2 : 1));
        }
        // The rest of the table is unaffected by the board: the gateway edit still applies.
        for (size_t i = 0; i < first; i++)
            if (build->edits[i].group == EDIT_GATEWAY) assert(edit_state((uintptr_t)image, &build->edits[i]) == 2);
        munmap(image, len);
    }
    product_code_path = saved;
    unlink(code_path);
    printf("#206 recording with streaming tracks (%s): 8 sites stock->patched on all-in-ones, untouched on JP07/JP08/JP13/JP14, none on a 1-site mismatch: PASS\n", build->name);
}

// #336 S17: multi-unit Instant Double remote TrackLength handling.
// Stock doLoad() passes defaultValue=0 to QJsonValue::toInt(int), and doPositionSync() only
// skips < 0 (5.3.0/5.3.0-sclive4) or == -1 (5.0.4), so empty/missing JSON or uninitialized 0
// triggers a false StreamingQualityMismatch even on local USB/SSD tracks.
static int eval_arm_toint_default(const char *image, uint32_t off, size_t page) {
    uint32_t ins;
    memcpy(&ins, image + off, 4);
    uint32_t code[] = {ins, 0xe1a00001u, 0xe12fff1eu}; // <mov/mvn r1, #0>; mov r0, r1; bx lr
    int (*fn)(void) = rx_code(code, sizeof code, page);
    int rc = fn();
    assert(!munmap((void *)fn, page));
    return rc;
}

static int eval_arm_sync_guard(const char *image, uint32_t cmp_off, unsigned reg,
                               int32_t remote_len, uint32_t local_lo, uint32_t local_hi, size_t page) {
    uint32_t cmp_ins, br_ins;
    memcpy(&cmp_ins, image + cmp_off, 4);
    memcpy(&br_ins, image + cmp_off + 4, 4);
    uint32_t code[] = {
        0xe52d0004u | (reg << 12),          // str r<reg>, [sp, #-4]!
        0xe1a00000u | (reg << 12),          // mov r<reg>, r0
        cmp_ins,                            // cmp sl/r9, #0  OR  cmn r6, #1 / cmp r6, #0
        (br_ins & 0xff000000u) | 5u,        // b<cc> skip (index 10)
        0xe1a03fc0u | reg,                  // asr r3, r<reg>, #31
        0xe1520003u,                        // cmp r2, r3
        0x01510000u | reg,                  // cmpeq r1, r<reg>
        0x03a00000u,                        // moveq r0, #0 (match)
        0x13a00001u,                        // movne r0, #1 (StreamingQualityMismatch)
        0xea000000u,                        // b epilogue (index 11)
        0xe3a00000u,                        // skip: mov r0, #0
        0xe49d0004u | (reg << 12),          // ldr r<reg>, [sp], #4
        0xe12fff1eu,                        // bx lr
    };
    int (*fn)(int32_t, uint32_t, uint32_t) = rx_code(code, sizeof code, page);
    int rc = fn(remote_len, local_lo, local_hi);
    assert(!munmap((void *)fn, page));
    return rc;
}

static void test_instant_double_track_length(const char *filename) {
    size_t len, page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = rec_stream_image(filename, &len);
    const int is_sclive = !strcmp(build->name, "5.4.0-sclive4");
    const uint32_t toint_off = is_sclive ? 0xdddb60u : 0xdd1b78u;
    const uint32_t cmp_off = is_sclive ? 0xdd1644u : 0xdc565cu;
    const uint32_t want_br_imm = 0x00000070u;
    const unsigned reg = 9u;

    // Context pins on the real stock binary:
    // doLoad(): mov r1, #0; mov r0, r5; bl QJsonValue::toInt; str r0, [r4, #220]
    uint32_t load_ctx[4];
    memcpy(load_ctx, image + toint_off, sizeof load_ctx);
    assert(load_ctx[0] == 0xe3a01000u && load_ctx[1] == 0xe1a00005u && (load_ctx[2] >> 24) == 0xebu);
    assert(load_ctx[3] == 0xe58400dcu);
    // doPositionSync(): cmp + blt right after TrackData::getLengthInSamples() / ldr m_remoteTrackLength
    uint32_t sync_ctx[2];
    memcpy(sync_ctx, image + cmp_off, sizeof sync_ctx);
    assert((sync_ctx[1] & 0x00ffffffu) == want_br_imm);
    assert(sync_ctx[0] == (0xe3500000u | (reg << 16)) && (sync_ctx[1] >> 28) == 0xbu);

    // Stock behavior executes the bug: default=0 and remoteLen=0 triggers false mismatch!
    assert(eval_arm_toint_default(image, toint_off, page) == 0);
    assert(eval_arm_sync_guard(image, cmp_off, reg, 0, 10584000u, 0u, page) == 1);
    assert(eval_arm_sync_guard(image, cmp_off, reg, -1, 10584000u, 0u, page) == 0);

    apply_engine_edits((uintptr_t)image, page);

    // Patched behavior: missing JSON returns -1, and remoteLen <= 0 skips mismatch while
    // preserving genuine positive streaming quality mismatches.
    uint32_t patched_br;
    memcpy(&patched_br, image + cmp_off + 4, 4);
    assert((patched_br & 0x00ffffffu) == want_br_imm);
    assert(eval_arm_toint_default(image, toint_off, page) == -1);
    assert(eval_arm_sync_guard(image, cmp_off, reg, -1, 10584000u, 0u, page) == 0);
    assert(eval_arm_sync_guard(image, cmp_off, reg, 0, 10584000u, 0u, page) == 0);
    assert(eval_arm_sync_guard(image, cmp_off, reg, 10584000, 10584000u, 0u, page) == 0);
    assert(eval_arm_sync_guard(image, cmp_off, reg, 10583000, 10584000u, 0u, page) == 1);
    munmap(image, len);

    // Switching instant-double off in hook-disable.conf leaves both sites stock.
    char off_path[] = "/tmp/id-off-XXXXXX";
    int ofd = mkstemp(off_path); assert(ofd >= 0);
    assert(write(ofd, "instant-double\n", 15) == 15);
    close(ofd);
    const char *saved_hf = hf_path;
    hf_path = off_path;
    hf_reload();
    image = rec_stream_image(filename, &len);
    apply_engine_edits((uintptr_t)image, page);
    assert(eval_arm_toint_default(image, toint_off, page) == 0);
    assert(eval_arm_sync_guard(image, cmp_off, reg, 0, 10584000u, 0u, page) == 1);
    munmap(image, len);
    hf_path = saved_hf;
    hf_reload();
    unlink(off_path);
    printf("#336 S17 InstantDouble remote TrackLength (%s): toInt(-1) and <=0 guard skip missing/zero, keep positive mismatch, switchable: PASS\n", build->name);
}

static const char *analysis_filename(void *db, const char *name) {
    return sqlite3_db_filename(db, name);
}

static const char *analysis_sql(void *stmt) { return sqlite3_sql(stmt); }
static void *analysis_db(void *stmt) { return sqlite3_db_handle(stmt); }

static void analysis_file(const char *path, const void *data, size_t size) {
    FILE *file = fopen(path, "wb");
    assert(file && fwrite(data, 1, size, file) == size && !fclose(file));
}

typedef int (*test_bind_text_fn)(void *, int, const char *, int, void (*)(void *));

static void analysis_bind_text(test_bind_text_fn bind, sqlite3 *db, const char *sql, const char *p1, const char *p2) {
    sqlite3_stmt *stmt = NULL;
    assert(sqlite3_prepare_v2(db, sql, -1, &stmt, NULL) == SQLITE_OK);
    assert(bind(stmt, 1, p1, -1, SQLITE_STATIC) == SQLITE_OK);
    if (p2) assert(bind(stmt, 2, p2, -1, SQLITE_STATIC) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW);
    assert(sqlite3_finalize(stmt) == SQLITE_OK);
}

static void analysis_bind(sqlite_bind_int64_fn bind, sqlite3 *db, const char *sql, int id) {
    sqlite3_stmt *stmt = NULL;
    assert(sqlite3_prepare_v2(db, sql, -1, &stmt, NULL) == SQLITE_OK);
    assert(bind(stmt, 1, id) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW);
    assert(sqlite3_finalize(stmt) == SQLITE_OK);
}

// A deck load's analysis of a peer copy that was given the source's analysis is skipped,
// but not under the RGB waveform type: there it is Engine's RGB-only analysis of a copy
// without an RGB overview, and without it the copy's mini overview stayed empty.
static void test_shadow_rgb_request(void) {
    char dir[] = "/tmp/enginex-rgbreq-XXXXXX", peer[128], sidecar[160], audio[160];
    assert(mkdtemp(dir));
    snprintf(peer, sizeof peer, "%s/peer-a", dir);
    snprintf(sidecar, sizeof sidecar, "%s/track.wav.analysis", peer);
    snprintf(audio, sizeof audio, "%s/track.wav", peer);
    assert(!mkdir(peer, 0700));
    FILE *f = fopen(sidecar, "wb"); assert(f); fputs("RBXA1", f); fclose(f);
    const char *old_root = sc_shadow_root;
    sc_shadow_root = dir;
    uint16_t wide[160];
    size_t n = strlen(audio);
    for (size_t i = 0; i < n; i++) wide[i] = (uchar)audio[i];
    static unsigned char track[0x400];
    unsigned char obj[0x60] = {0}, prefs[16] = {0};
    const struct oa_string path = {NULL, wide, (ssize_t)n};
    const unsigned char *held = track;
    memcpy(obj + 0x10, &path, sizeof path);
    memcpy(obj + 0x48, &held, sizeof held);
    char settings[160];
    snprintf(settings, sizeof settings, "%s/settings.conf", dir);
    const char *old_settings = sc_ui_settings;
    sc_ui_settings = settings;
    track[0x31d] = 1;
    assert(shadow_analysis_skipped(obj, prefs)); // no settings: as before
    f = fopen(settings, "w"); assert(f); fputs("scope=deezer\nwaveform=3band\n", f); fclose(f);
    assert(shadow_analysis_skipped(obj, prefs));
    f = fopen(settings, "w"); assert(f); fputs("scope=deezer\nwaveform=rgb\nremote_load=0\n", f); fclose(f);
    assert(!shadow_analysis_skipped(obj, prefs));
    f = fopen(settings, "w"); assert(f); fputs("waveform=3band\n", f); fclose(f);
    track[0x31d] = 0;
    assert(!shadow_analysis_skipped(obj, prefs));
    sc_shadow_root = old_root;
    sc_ui_settings = old_settings;
    assert(!unlink(settings) && !unlink(sidecar) && !rmdir(peer) && !rmdir(dir));
    puts("Shadow copy: Engine's analysis request goes through under the RGB waveform type: PASS");
}

// A rekordbox stick (a drive's library under sc_rbx_drives) whose track 1 the bridge's job has
// staged and whose row is as the insert left it (the export's cue rows, the import mark). 1 when
// a load (Track read, then PerformanceData read, both bound) left the row with the staged data.
static int drive_load_kind(sqlite_bind_int64_fn id_entry, test_bind_text_fn text_entry, const char *dir, int slot2) {
    char media[128], lib[192], path[512], line[512];
    snprintf(media, sizeof media, "%s/media/", dir);
    sc_rbx_drives = media;
    snprintf(lib, sizeof lib, "%s/media/STICK/Engine Library/Database2", dir);
    snprintf(path, sizeof path, "mkdir -p '%s' '%s/lib-x'", lib, test_stage_root);
    assert(!system(path));
    snprintf(path, sizeof path, "%s/.rb-bridge-snapshot", lib);
    snprintf(line, sizeof line, "RBS2 {\"format\":1,\"rules\":%d,\"uuid\":\"lib-x\",\"stamp\":\"s\"}\nE 0 0\n", SC_RBS_RULES);
    analysis_file(path, line, strlen(line));
    snprintf(path, sizeof path, "%s/lib-x/index.jsonl", test_stage_root);
    snprintf(line, sizeof line, "{\"k\":\"contents/staged.mp3\",\"sig\":{\"v\":%d,\"w\":\"h\"},\"rel\":\"Contents/Staged.mp3\","
                                "\"wr\":\"AAEC\",\"perf\":true,\"active\":2}\n", SC_RBS_RULES);
    analysis_file(path, line, strlen(line));
    // RBXA1: trackData, overviewWaveFormData, beatData, quickCues, loops, Complete; named by
    // the SHA-1 of the key.
    static const char bin[] = "RBXA1" "\2\0\0\0" "td" "\2\0\0\0" "ov" "\2\0\0\0" "bt" "\2\0\0\0" "qc" "\2\0\0\0" "lp" "\1";
    snprintf(path, sizeof path, "%s/lib-x/cabe66f46f8c5b47f433bd6f150275333eb4d2ba.bin", test_stage_root);
    analysis_file(path, bin, sizeof bin - 1);
    snprintf(path, sizeof path, "%s/m.db", lib);
    sqlite3 *db = NULL;
    assert(sqlite3_open(path, &db) == SQLITE_OK);
    assert(sqlite3_exec(db,
        "CREATE TABLE Information(id INTEGER PRIMARY KEY,uuid TEXT);INSERT INTO Information(uuid) VALUES('lib-x');"
        "CREATE TABLE Track(id INTEGER PRIMARY KEY,path TEXT,pdbImportKey INTEGER,isAnalyzed INTEGER DEFAULT 0,"
        "isBeatGridLocked INTEGER DEFAULT 0,playOrder INTEGER,length INTEGER,bpm REAL,bpmAnalyzed REAL,key INTEGER,year INTEGER);"
        "CREATE TABLE PerformanceData(trackId INTEGER PRIMARY KEY,trackData BLOB,overviewWaveFormData BLOB,"
        "beatData BLOB,quickCues BLOB,loops BLOB,thirdPartySourceId INTEGER,activeOnLoadLoops INTEGER);"
        "INSERT INTO Track(id,path,pdbImportKey) VALUES(1,'../Contents/Staged.mp3',9);"
        "INSERT INTO PerformanceData(trackId,quickCues,loops,activeOnLoadLoops,thirdPartySourceId) VALUES(1,X'c0',X'10',0,1);",
        NULL, NULL, NULL) == SQLITE_OK);
    if (text_entry) {
        analysis_bind_text(text_entry, db,
            SC_SHADOW_TRACK_READ "t.isAnalyzed FROM Track AS t WHERE t.path = ? OR t.path = ?",
            slot2 ? "../Contents/OtherSpelling.mp3" : "../Contents/Staged.mp3",
            slot2 ? "../Contents/Staged.mp3" : "../Contents/OtherSpelling.mp3");
    } else {
        analysis_bind(id_entry, db, SC_SHADOW_TRACK_READ "t.isAnalyzed FROM Track AS t WHERE t.id = ?", 1);
        analysis_bind(id_entry, db, SC_RBX_ANALYSIS_SELECT "?", 1);
    }
    sqlite3_stmt *st = NULL;
    assert(sqlite3_prepare_v2(db, "SELECT hex(trackData)||'/'||hex(overviewWaveFormData)||'/'||hex(beatData)||'/'||hex(quickCues)||'/'||hex(loops)||'/'||"
                                  "activeOnLoadLoops||'/'||ifnull(thirdPartySourceId,'n')||'/'||isAnalyzed FROM PerformanceData JOIN Track ON id=trackId", -1, &st, NULL) == SQLITE_OK);
    assert(sqlite3_step(st) == SQLITE_ROW);
    const char *row = (const char *)sqlite3_column_text(st, 0);
    const int filled = !strcmp(row, "7464/6F76/6274/7163/6C70/2/n/1"); // td ov bt qc lp, active 2, no mark, analysed
    assert(filled || !strcmp(row, "///C0/10/0/1/0"));                  // else as the insert wrote it
    sqlite3_finalize(st);
    assert(sqlite3_close(db) == SQLITE_OK);
    snprintf(path, sizeof path, "rm -rf '%s/media' '%s'", dir, test_stage_root);
    assert(!system(path));
    return filled;
}

static int drive_load(sqlite_bind_int64_fn entry, const char *dir) {
    return drive_load_kind(entry, NULL, dir, 0);
}

static void test_analysis_dispatch(const char *off, int gateway, int shadow, int stage) {
    enum { lock = 0x1e85860, prepare = 0x1e85d74, close_v2 = 0x1e52234, filename = 0x1de14d4,
           bind = 0x1e102d0, bind_int = 0x1e10368, bind_text = 0x1e1017c, db_handle = 0x1dca950, sql_text = 0x1dca9e0,
           step = 0x1ea0638, last_insert = 0x1dcc348, analyze = 0xf15130, load = 0xe268c0,
           queue_loaded = 0xb652d0, loaded_slot = 0x2cec620, loaded_fn = 0xefdfcc, size = 0x2e00000 };
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    uintptr_t base = (uintptr_t)image;
    for (size_t i = 0; i < sizeof engine_builds / sizeof *engine_builds; i++)
        if (!strcmp(engine_builds[i].name, "5.4.0")) select_build(&engine_builds[i]);
    assert(!strcmp(build->name, "5.4.0"));
    uint32_t *api = (void *)(base + build->sqlite_api);
    api[116] = base + prepare; api[179] = base + close_v2; api[180] = base + filename;
    api[5] = base + bind; api[4] = base + bind_int; api[10] = base + bind_text; api[49] = base + db_handle; api[153] = base + sql_text;
    api[65] = base + last_insert; api[94] = base + step;
    const uint32_t lock_code[] = {0xe16d42f4, 0xe1cd60f8};
    const uint32_t db_code[] = {0xe3500000, 0x15900000, 0xe12fff1e};
    const uint32_t sql_code[] = {0xe3500000, 0x159000d0, 0xe12fff1e};
    const uint32_t step_code[] = {0xe59f3d88, 0xe16d42f4};
    const uint32_t load_code[] = {0xebffbd5f, 0xe1a01005, 0xe1a00007, 0xe12fff36};
    const uint32_t queue_loaded_code[] = {0xe59330d8, 0xe12fff33};
    memcpy(image + lock, lock_code, sizeof lock_code);
    memcpy(image + analyze, lock_code, sizeof lock_code);
    memcpy(image + db_handle, db_code, sizeof db_code);
    memcpy(image + sql_text, sql_code, sizeof sql_code);
    memcpy(image + step, step_code, sizeof step_code);
    memcpy(image + load, load_code, sizeof load_code);
    memcpy(image + queue_loaded, queue_loaded_code, sizeof queue_loaded_code);
    *(uintptr_t *)(image + loaded_slot) = base + loaded_fn;
    *(uint32_t *)(image + prepare + 0x1c) = 0xeb000000u | (((uint32_t)(lock - prepare - 0x1c - 8) >> 2) & 0xffffffu);
    uint32_t *short_bind = (void *)(image + bind_int);
    short_bind[0] = 0xe1a03fc2;
    short_bind[1] = 0xea000000u | (((uint32_t)(bind - bind_int - 12) >> 2) & 0xffffffu);
    // The production trampoline replays the first two instructions. The test
    // tail restores registers/sp and continues into real SQLite.
    const uint32_t bind_code[] = {0xe16d41f8, 0xe1a04001, 0xe49d4018};
    const uint32_t bind_text_code[] = {0xe52de004, 0xe24dd014, 0xe28dd014, 0xe49de004};
    emit_tail(image + bind, bind_code, 3, sqlite3_bind_int64);
    emit_tail(image + bind_text, bind_text_code, 4, sqlite3_bind_text);
    assert(!mprotect((void *)((base + bind_text) & ~(page - 1)), page, PROT_READ | PROT_EXEC));
    __builtin___clear_cache(image + bind_text, image + bind + sizeof bind_code + 8);

    char dir[] = "/tmp/enginex-dispatch-XXXXXX", board[128], loading[128], rbx[128], peer[128], sidecar[128], library[128], conf[128], history[64];
    char offline[128], offline_album[128], offline_sidecar[160];
    assert(mkdtemp(dir));
    snprintf(test_stage_root, sizeof test_stage_root, "%s/stage", dir);
    snprintf(board, sizeof board, "%s/board", dir);
    snprintf(loading, sizeof loading, "%s/.loading", dir);
    snprintf(rbx, sizeof rbx, "%s/712.bin", dir);
    snprintf(peer, sizeof peer, "%s/peer-a", dir);
    snprintf(sidecar, sizeof sidecar, "%s/peer-a/track.wav.analysis", dir);
    snprintf(library, sizeof library, "%s/m.db", dir);
    snprintf(conf, sizeof conf, "%s/hook-disable.conf", dir);
    snprintf(history, sizeof history, "%s/history", dir);
    assert(!mkdir(peer, 0700));
    snprintf(offline, sizeof offline, "%s/Offline", dir);
    snprintf(offline_album, sizeof offline_album, "%s/Offline/spotify-x", dir);
    snprintf(offline_sidecar, sizeof offline_sidecar, "%s/Offline/spotify-x/t.flac.analysis", dir);
    assert(!mkdir(offline, 0700) && !mkdir(offline_album, 0700));
    sc_offline_root = offline;
    static const char data[] = "RBXA1" "\5\0\0\0" "track" "\5\0\0\0" "waves" "\5\0\0\0" "beats" "\1\0\0\0" "c" "\0\0\0\0";
    analysis_file(board, "JP07", 4);
    analysis_file(loading, "", 0);
    analysis_file(rbx, data, sizeof data - 1);
    analysis_file(sidecar, data, sizeof data - 1);
    analysis_file(offline_sidecar, data, sizeof data - 1);
    if (*off) analysis_file(conf, off, strlen(off));
    hf_path = conf;
    hf_reload();
    product_code_path = board;
    sc_rbx_dir = sc_shadow_root = dir;
    sc_rbx_history = history;
    sc_shadow_library = library;
    sqlite_exec_original = real_sqlite_exec;

    install_rekordbox_analysis(base, page);
    assert(!!rbx_prepare_original == gateway);
    assert(!!rbx_bind_original == (gateway || shadow || stage));
    assert(!!rbx_bind_text_original == stage);
    assert((memcmp(image + lock, lock_code, sizeof lock_code) != 0) == gateway);
    install_shadow_analysis(base, page);
    // Offline Library copies fill with the gateway alone; peer copies need four-deck.
    assert(shadow_analysis_enabled == (shadow || gateway));
    assert((memcmp(image + step, step_code, sizeof step_code) != 0) == (shadow || gateway));
    assert((memcmp(image + analyze, lock_code, sizeof lock_code) != 0) == shadow);
    assert((*(uintptr_t *)(image + loaded_slot) == (uintptr_t)shadow_loaded_on_deck) == shadow);
    assert((*(uintptr_t *)(image + loaded_slot) == base + loaded_fn) == !shadow);
    if (gateway || shadow || stage) assert(((const uint32_t *)(base + bind))[1] == (uintptr_t)rbx_bind);
    else assert(!memcmp(image + bind, bind_code, sizeof bind_code));
    if (stage) assert(((const uint32_t *)(base + bind_text))[1] == (uintptr_t)rbx_bind_text);
    else assert(!memcmp(image + bind_text, bind_text_code, sizeof bind_text_code));
    // The stock consumers use the prepared statement's SQLite handle and SQL.
    // Use libsqlite adapters for the test statements while keeping the patched
    // entry and its original bind trampoline in the path.
    rbx_statement_sql = analysis_sql;
    rbx_statement_db = analysis_db;
    rbx_sqlite.filename = shadow_sqlite.filename = analysis_filename;
    sqlite3 *db = NULL;
    assert(sqlite3_open(library, &db) == SQLITE_OK);
    assert(sqlite3_exec(db,
        "CREATE TABLE Track(id INTEGER PRIMARY KEY,uri TEXT,label TEXT,path TEXT,isAnalyzed INTEGER DEFAULT 0,"
        "isBeatGridLocked INTEGER DEFAULT 0,playOrder INTEGER,length INTEGER,bpm REAL,year INTEGER);"
        "CREATE TABLE PerformanceData(trackId INTEGER PRIMARY KEY,trackData BLOB,overviewWaveFormData BLOB,"
        "beatData BLOB,quickCues BLOB,loops BLOB,thirdPartySourceId INTEGER,activeOnLoadLoops INTEGER);"
        "INSERT INTO Track(id,uri,label,path) VALUES(1,'streaming://TIDAL/Track/712','rekordbox [Test]',''),"
        "(2,'','','" SC_SHADOW_REL "peer-a/track.wav'),(3,'','','" SC_OFFLINE_REL "spotify-x/t.flac');"
        "INSERT INTO PerformanceData(trackId) VALUES(1),(2),(3);", NULL, NULL, NULL) == SQLITE_OK);
    sqlite_bind_int64_fn entry = (void *)(base + bind);
    const char *shadow_read = SC_SHADOW_TRACK_READ "t.isAnalyzed FROM Track AS t WHERE t.id = ?";
    analysis_bind(entry, db, SC_RBX_ANALYSIS_SELECT "?", 2);
    assert(pragma(db, "SELECT count(*) FROM PerformanceData WHERE trackData IS NOT NULL") == 0);
    // Engine can snapshot isAnalyzed on the Track read before it binds the
    // PerformanceData statement. The late rekordbox payload must be usable here.
    analysis_bind(entry, db, shadow_read, 1);
    assert(pragma(db, "SELECT isAnalyzed FROM Track WHERE id = 1") == gateway);
    assert(pragma(db, "SELECT count(*) FROM PerformanceData WHERE trackData IS NOT NULL") == gateway);
    analysis_bind(entry, db, shadow_read, 2);
    assert(pragma(db, "SELECT isAnalyzed FROM Track WHERE id = 2") == shadow);
    assert(pragma(db, "SELECT count(*) FROM PerformanceData WHERE trackData IS NOT NULL") == gateway + shadow);
    analysis_bind(entry, db, shadow_read, 3);
    assert(pragma(db, "SELECT isAnalyzed FROM Track WHERE id = 3") == (gateway || shadow));
    if (shadow) {
        char regrid_marker[160], regrid_run[160], perf_file[160];
        snprintf(regrid_marker, sizeof regrid_marker, "%s/peer-a/track.wav.perf.regrid", dir);
        snprintf(regrid_run, sizeof regrid_run, "%s/peer-a/track.wav.perf.regrid.run", dir);
        snprintf(perf_file, sizeof perf_file, "%s/peer-a/track.wav.perf", dir);
        analysis_file(regrid_marker, "g2", 2);
        unsigned char fake_ltd[0xd0] = {0};
        fake_ltd[0xc8] = 1;
        // Non-AnalysisQueue callers see the real loaded state and leave .perf.regrid untouched.
        assert(shadow_loaded_on_deck(fake_ltd) == 1);
        assert(access(regrid_marker, F_OK) == 0 && !unlink(regrid_marker));
        // Armed regrid without a valid .perf refuses to clear isAnalyzed (fail-closed).
        analysis_file(regrid_run, "g2", 2);
        shadow_regrid_queued = 1;
        analysis_bind(entry, db, shadow_read, 2);
        assert(shadow_regrid_queued == 0);
        assert(pragma(db, "SELECT isAnalyzed FROM Track WHERE id = 2") == 1);
        // With a valid EXPF v1 .perf present, armed regrid clears isAnalyzed so AnalysisQueue replays the new grid.
        {
            FILE *pf = fopen(perf_file, "wb");
            assert(pf);
            uint32_t ver = 1, lt = 20, lb = 4, lo = 27;
            double bpm = 128.0;
            unsigned char z[32] = {0};
            assert(fwrite("EXPF", 1, 4, pf) == 4 && fwrite(&ver, 4, 1, pf) == 1 && fwrite(&bpm, 8, 1, pf) == 1);
            assert(fwrite(&lt, 4, 1, pf) == 1 && fwrite(z, 1, lt, pf) == lt);
            assert(fwrite(&lb, 4, 1, pf) == 1 && fwrite(z, 1, lb, pf) == lb);
            assert(fwrite(&lo, 4, 1, pf) == 1 && fwrite(z, 1, lo, pf) == lo);
            fclose(pf);
        }
        shadow_regrid_queued = 1;
        analysis_bind(entry, db, shadow_read, 2);
        assert(shadow_regrid_queued == 0);
        assert(pragma(db, "SELECT isAnalyzed FROM Track WHERE id = 2") == 0);
        assert(!unlink(perf_file) && !unlink(regrid_run));
    }
    assert(sqlite3_close(db) == SQLITE_OK);
    // A staged rekordbox stick row is filled at its load (by id or by path, slot 1 or 2) only with rb-bridge on.
    assert(drive_load(entry, dir) == stage);
    assert(drive_load_kind(NULL, (test_bind_text_fn)(base + bind_text), dir, 0) == stage);
    assert(drive_load_kind(NULL, (test_bind_text_fn)(base + bind_text), dir, 1) == stage);
    if (gateway) {
        char saved[128];
        snprintf(saved, sizeof saved, "%s/712-1-beatData", history);
        assert(!unlink(saved));
        snprintf(saved, sizeof saved, "%s/712-1-quickCues", history);
        assert(!unlink(saved));
        snprintf(saved, sizeof saved, "%s/712-1-unmarked", history); // the fill's own record
        assert(!unlink(saved) && !rmdir(history));
    }
    if (*off) assert(!unlink(conf));
    char rowmap[PATH_MAX];
    snprintf(rowmap, sizeof rowmap, "%s/rowmap", dir);
    unlink(rowmap);
    assert(!unlink(offline_sidecar) && !rmdir(offline_album) && !rmdir(offline));
    assert(!unlink(library) && !unlink(sidecar) && !rmdir(peer) && !unlink(rbx) && !unlink(loading) && !unlink(board) && !rmdir(dir));
    assert(!munmap(image, size));
    printf("Installed SQLite bind dispatcher isolates rekordbox, the stage fill and shadow (off: %s): PASS\n", *off ? off : "none");
}

static void *mock_aq_posted_obj;
static void *mock_aq_posted_ev;
static int mock_aq_post_count;
static void *mock_aq_added_obj;
static int64_t mock_aq_added_ids[16];
static int mock_aq_added_count;
static int mock_aq_added_action;
static int mock_aq_orig_events;
static int mock_aq_orig_connects;
static int mock_aq_orig_dtors;
static int mock_aq_reg_type = 1042;

static void mock_post_event(void *obj, void *ev, int prio) {
    (void)prio;
    mock_aq_posted_obj = obj;
    mock_aq_posted_ev = ev;
    mock_aq_post_count++;
}
static void mock_qevent_ctor(void *ev, int type) {
    uint16_t t = (uint16_t)type;
    memcpy((unsigned char *)ev + 4, &t, sizeof t);
}
static void mock_qevent_dtor(void *ev) { (void)ev; }
static int mock_qevent_reg(int hint) { (void)hint; return mock_aq_reg_type; }
static void *mock_op_new(size_t n) { return malloc(n); }
static const void *mock_aq_meta_orig(void *self) { (void)self; return NULL; }
static void *mock_aq_dtor_orig(void *self) { mock_aq_orig_dtors++; return self; }
static int mock_aq_event_orig(void *self, void *ev) { (void)self; (void)ev; mock_aq_orig_events++; return 0; }
static void mock_aq_connect_orig(void *self, const void *sig) { (void)self; (void)sig; mock_aq_orig_connects++; }
static void mock_aq_add_tracks(void *self, const struct sc_qlist_i64 *ids, int action) {
    mock_aq_added_obj = self;
    mock_aq_added_action = action;
    mock_aq_added_count = ids ? ids->size : 0;
    for (int i = 0; i < mock_aq_added_count && i < 16; i++) mock_aq_added_ids[i] = ids->ptr[i];
}

// #346: verify 5.4.0-only fail-closed gating and native AnalysisQueue event dispatch.
static void test_shadow_regrid_native(const char *build_name, const char *off, int expect_enabled) {
    enum { add_tracks = 0xb568a4, vtable = 0x2cdb3d4,
           meta_fn = 0x9737a8, dtor_d1 = 0x97cfac, dtor_d0 = 0x97d290,
           event_plt = 0x16c84c, connect_plt = 0x16c888, size = 0x2e00000 };
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    uintptr_t base = (uintptr_t)image;
    const struct engine_build *selected = NULL;
    for (size_t i = 0; i < sizeof engine_builds / sizeof *engine_builds; i++) {
        if (!strcmp(engine_builds[i].name, build_name)) { selected = &engine_builds[i]; break; }
    }
    assert(selected != NULL);
    select_build(selected);
    char dir[] = "/tmp/regrid-XXXXXX";
    assert(mkdtemp(dir));
    char board[128], conf[128], peer[128], sock[128];
    snprintf(board, sizeof board, "%s/compatible", dir);
    snprintf(conf, sizeof conf, "%s/hook-disable.conf", dir);
    snprintf(peer, sizeof peer, "%s/peer-a", dir);
    snprintf(sock, sizeof sock, "%s/regrid.sock", dir);
    assert(!mkdir(peer, 0755));
    analysis_file(board, "JP07", 4);
    if (*off) analysis_file(conf, off, strlen(off));
    hf_path = conf;
    hf_reload();
    product_code_path = board;
    sc_shadow_root = dir;
    shadow_regrid_sock_path = sock;
    const uint32_t add_prefix[] = {0xe16d42f4, 0xe1cd81f0};
    memcpy(image + add_tracks, add_prefix, sizeof add_prefix);
    *(uintptr_t *)(image + vtable + 0x00) = base + meta_fn;
    *(uintptr_t *)(image + vtable + 0x0c) = base + dtor_d1;
    *(uintptr_t *)(image + vtable + 0x10) = base + dtor_d0;
    *(uintptr_t *)(image + vtable + 0x14) = base + event_plt;
    *(uintptr_t *)(image + vtable + 0x28) = base + connect_plt;
    shadow_post_event = mock_post_event;
    shadow_qevent_ctor = mock_qevent_ctor;
    shadow_qevent_dtor = mock_qevent_dtor;
    shadow_qevent_reg = mock_qevent_reg;
    shadow_op_new = mock_op_new;
    shadow_qobj_event_sym = (void *)(uintptr_t)mock_aq_event_orig;
    shadow_qobj_connect_sym = (void *)(uintptr_t)mock_aq_connect_orig;
    int installed = install_shadow_regrid(base, page);
    assert(installed == expect_enabled);
    assert(shadow_regrid_enabled == expect_enabled);
    if (!expect_enabled) {
        assert(*(uintptr_t *)(image + vtable + 0x00) == base + meta_fn);
        assert(*(uintptr_t *)(image + vtable + 0x14) == base + event_plt);
        assert(access(sock, F_OK) != 0);
    } else {
        assert(*(uintptr_t *)(image + vtable + 0x00) == (uintptr_t)shadow_analysis_queue_meta);
        assert(*(uintptr_t *)(image + vtable + 0x0c) == (uintptr_t)shadow_analysis_queue_dtor_d1);
        assert(*(uintptr_t *)(image + vtable + 0x10) == (uintptr_t)shadow_analysis_queue_dtor_d0);
        assert(*(uintptr_t *)(image + vtable + 0x14) == (uintptr_t)shadow_analysis_queue_event);
        assert(*(uintptr_t *)(image + vtable + 0x28) == (uintptr_t)shadow_analysis_queue_connect);
        assert(shadow_queue_add_tracks == (void (*)(void *, const struct sc_qlist_i64 *, int))(base + add_tracks));
        struct stat st;
        assert(!stat(sock, &st) && S_ISSOCK(st.st_mode) && (st.st_mode & 0777) == 0600);
        // Route originals to mock C functions for behavioral verification.
        shadow_queue_add_tracks = mock_aq_add_tracks;
        shadow_queue_meta_original = mock_aq_meta_orig;
        shadow_queue_dtor_d1_original = mock_aq_dtor_orig;
        shadow_queue_dtor_d0_original = mock_aq_dtor_orig;
        shadow_queue_event_original = mock_aq_event_orig;
        shadow_queue_connect_original = mock_aq_connect_orig;
        char fake_aq[16] = {0};
        char audio[160], perf[180], marker[180], dgram[220];
        snprintf(audio, sizeof audio, "%s/peer-a/track.wav", dir);
        snprintf(perf, sizeof perf, "%s.perf", audio);
        snprintf(marker, sizeof marker, "%s.perf.regrid", audio);
        snprintf(dgram, sizeof dgram, "42\t%s", audio);
        // Valid minimal EXPF v1 sidecar for regrid readiness checks.
        unsigned char valid_expf[16 + 4 + 20 + 4 + 4 + 4 + 27];
        memset(valid_expf, 0, sizeof valid_expf);
        memcpy(valid_expf, "EXPF", 4);
        uint32_t ver = 1, lt = 20, lb = 4, lo = 27;
        double bpm = 128.0;
        memcpy(valid_expf + 4, &ver, 4);
        memcpy(valid_expf + 8, &bpm, 8);
        memcpy(valid_expf + 16, &lt, 4);
        memcpy(valid_expf + 16 + 4 + 20, &lb, 4);
        memcpy(valid_expf + 16 + 4 + 20 + 4, "GRID", 4);
        memcpy(valid_expf + 16 + 4 + 20 + 4 + 4, &lo, 4);
        analysis_file(perf, valid_expf, sizeof valid_expf);
        // Before AnalysisQueue is captured, datagrams do nothing.
        analysis_file(marker, "g2", 2);
        assert(!shadow_regrid_handle_dgram(dgram, strlen(dgram)));
        assert(mock_aq_post_count == 0);
        // Capture AnalysisQueue via connectNotify (runs at Engine startup).
        shadow_analysis_queue_connect(fake_aq, NULL);
        assert(mock_aq_orig_connects == 1 && shadow_analysis_queue == fake_aq);
        // Missing .perf.regrid marker is rejected fail-closed.
        assert(!unlink(marker));
        assert(!shadow_regrid_handle_dgram(dgram, strlen(dgram)));
        assert(mock_aq_post_count == 0);
        // Missing .perf beside .perf.regrid is rejected fail-closed.
        analysis_file(marker, "g2", 2);
        assert(!unlink(perf));
        assert(!shadow_regrid_handle_dgram(dgram, strlen(dgram)));
        assert(mock_aq_post_count == 0);
        // Valid .perf + staged .perf.regrid marker posts one custom QEvent to AnalysisQueue.
        analysis_file(perf, valid_expf, sizeof valid_expf);
        assert(shadow_regrid_handle_dgram(dgram, strlen(dgram)));
        assert(mock_aq_post_count == 1 && mock_aq_posted_obj == fake_aq && mock_aq_posted_ev != NULL);
        // Unrelated Qt event passes through to stock QObject::event.
        unsigned char other_ev[32] = {0};
        uint16_t other_t = 99;
        memcpy(other_ev + 4, &other_t, sizeof other_t);
        assert(shadow_analysis_queue_event(fake_aq, other_ev) == 0 && mock_aq_orig_events == 1);
        // Delivering our custom QEvent invokes AnalysisQueue::addTracks([42], 0).
        assert(shadow_analysis_queue_event(fake_aq, mock_aq_posted_ev) == 1);
        free(mock_aq_posted_ev);
        mock_aq_posted_ev = NULL;
        assert(mock_aq_added_obj == fake_aq && mock_aq_added_count == 1 && mock_aq_added_ids[0] == 42 && mock_aq_added_action == 0);
        // Destructor clears shadow_analysis_queue safely (no UAF on late datagram).
        assert(shadow_analysis_queue_dtor_d1(fake_aq) == fake_aq && mock_aq_orig_dtors == 1);
        assert(shadow_analysis_queue == NULL);
        assert(!shadow_regrid_handle_dgram(dgram, strlen(dgram)));
        assert(mock_aq_post_count == 1);
        assert(!unlink(marker) && !unlink(perf));
        if (shadow_regrid_sock_fd >= 0) { close(shadow_regrid_sock_fd); shadow_regrid_sock_fd = -1; }
        assert(!unlink(sock));
    }
    if (*off) assert(!unlink(conf));
    assert(!rmdir(peer) && !unlink(board) && !rmdir(dir));
    assert(!munmap(image, size));
    printf("Native AnalysisQueue regrid (%s, off: %s, enabled: %d): PASS\n", build_name, *off ? off : "none", expect_enabled);
}

static void mock_qevent_ctor_bad_offset(void *ev, int type) {
    uint16_t t = (uint16_t)type;
    memcpy((unsigned char *)ev + 8, &t, sizeof t);
}

static void mock_qevent_ctor_too_big(void *ev, int type) {
    mock_qevent_ctor(ev, type);
    ((unsigned char *)ev)[36] = 1;
}

// #346 review proof (Check 4): wrong vtable, addTracks prologue, QEvent ABI or board leaves no socket and no hook change.
static int mock_ov_orig_calls;
static void *mock_ov_orig_objs[8];
static void mock_ov_orig(void *obj, const void *qba) {
    (void)qba;
    if (mock_ov_orig_calls < 8) mock_ov_orig_objs[mock_ov_orig_calls] = obj;
    mock_ov_orig_calls++;
}
static int mock_ltd_dtor_calls;
static void *mock_ltd_dtor_orig(void *obj) { mock_ltd_dtor_calls++; return obj; }
static int mock_wov_mc_calls;
static int mock_wov_mc_last_id;
static void mock_wov_mc_orig(void *obj, int call, int id, void **args) {
    (void)obj; (void)call; (void)args;
    mock_wov_mc_calls++;
    mock_wov_mc_last_id = id;
}

static void test_stream_ov_live_replay_native(const char *build_name, const char *off, int expect_enabled) {
    enum { add_tracks = 0xb568a4, vtable = 0x2cdb3d4,
           meta_fn = 0x9737a8, dtor_d1 = 0x97cfac, dtor_d0 = 0x97d290,
           event_plt = 0x16c84c, connect_plt = 0x16c888,
           queue_loaded_call = 0xb652d0, loaded_slot = 0x2cec620, loaded_orig = 0xefdfcc,
           ltd_d1_slot = 0x2cec554, ltd_d0_slot = 0x2cec558, ltd_d1_orig = 0xf1fa88, ltd_d0_orig = 0xf20088,
           ov_fn = 0xf10200, wov_mc_slot = 0x2cb8980, wov_mc_fn = 0xa2d72c,
           analyze_fn = 0xf15130, size = 0x2e00000 };
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    uintptr_t base = (uintptr_t)image;
    const struct engine_build *selected = NULL;
    for (size_t i = 0; i < sizeof engine_builds / sizeof *engine_builds; i++) {
        if (!strcmp(engine_builds[i].name, build_name)) { selected = &engine_builds[i]; break; }
    }
    assert(selected != NULL);
    select_build(selected);
    char dir[] = "/tmp/stov-regrid-XXXXXX";
    assert(mkdtemp(dir));
    char board[160], conf[160], dldir[160], ovdir[160], sock[160], settings[160];
    snprintf(board, sizeof board, "%s/compatible", dir);
    snprintf(conf, sizeof conf, "%s/hook-disable.conf", dir);
    snprintf(dldir, sizeof dldir, "%s/TIDAL/", dir);
    snprintf(ovdir, sizeof ovdir, "%s/ov", dir);
    snprintf(sock, sizeof sock, "%s/regrid.sock", dir);
    snprintf(settings, sizeof settings, "%s/settings.conf", dir);
    assert(!mkdir(dldir, 0755) && !mkdir(ovdir, 0755));
    // Non-player board (PRIME 4) + disabled four-deck/rb-bridge still enables stream overview live replay on 5.3.0.
    analysis_file(board, "JP11", 4);
    if (*off) analysis_file(conf, off, strlen(off));
    hf_path = conf;
    hf_reload();
    product_code_path = board;
    sc_stream_ov_downloads = dldir;
    sc_stream_ov_dir = ovdir;
    sc_ui_settings = settings;
    shadow_regrid_sock_path = sock;
    const uint32_t add_prefix[] = {0xe16d42f4, 0xe1cd81f0};
    const uint32_t loaded_code[] = {0xe59330d8, 0xe12fff33};
    const uint32_t ov_prefix[] = {0xe59f2098, 0xe59f3098};
    const uint32_t analyze_prefix[] = {0xe16d42f4, 0xe1cd60f8};
    memcpy(image + add_tracks, add_prefix, sizeof add_prefix);
    memcpy(image + queue_loaded_call, loaded_code, sizeof loaded_code);
    memcpy(image + ov_fn, ov_prefix, sizeof ov_prefix);
    *(uint32_t *)(image + ov_fn + 0x28) = 0xe2800080;
    *(uint32_t *)(image + ov_fn + 0x3c) = 0xebf806a8;
    *(uintptr_t *)(image + wov_mc_slot) = base + wov_mc_fn;
    *(uint32_t *)(image + wov_mc_fn + 0x00) = 0xe59fcc84;
    *(uint32_t *)(image + wov_mc_fn + 0x04) = 0xe16d41f4;
    *(uint32_t *)(image + wov_mc_fn + 0xe8) = 0xea0001d1;
    *(uint32_t *)(image + wov_mc_fn + 0xec) = 0xea0001cc;
    memcpy(image + analyze_fn, analyze_prefix, sizeof analyze_prefix);
    *(uintptr_t *)(image + loaded_slot) = base + loaded_orig;
    *(uintptr_t *)(image + ltd_d1_slot) = base + ltd_d1_orig;
    *(uintptr_t *)(image + ltd_d0_slot) = base + ltd_d0_orig;
    *(uintptr_t *)(image + vtable + 0x00) = base + meta_fn;
    *(uintptr_t *)(image + vtable + 0x0c) = base + dtor_d1;
    *(uintptr_t *)(image + vtable + 0x10) = base + dtor_d0;
    *(uintptr_t *)(image + vtable + 0x14) = base + event_plt;
    *(uintptr_t *)(image + vtable + 0x28) = base + connect_plt;
    shadow_post_event = mock_post_event;
    shadow_qevent_ctor = mock_qevent_ctor;
    shadow_qevent_dtor = mock_qevent_dtor;
    shadow_qevent_reg = mock_qevent_reg;
    shadow_op_new = mock_op_new;
    shadow_qobj_event_sym = (void *)(uintptr_t)mock_aq_event_orig;
    shadow_qobj_connect_sym = (void *)(uintptr_t)mock_aq_connect_orig;
    int installed = install_stream_ov_replay(base, page);
    assert(installed == expect_enabled);
    assert(stream_ov_replay_enabled == expect_enabled);
    assert(shadow_regrid_enabled == 0);
    if (expect_enabled) {
        assert(*(uintptr_t *)(image + loaded_slot) == (uintptr_t)shadow_loaded_on_deck);
        assert(*(uintptr_t *)(image + vtable + 0x14) == (uintptr_t)shadow_analysis_queue_event);
        shadow_queue_add_tracks = mock_aq_add_tracks;
        shadow_queue_meta_original = mock_aq_meta_orig;
        shadow_queue_dtor_d1_original = mock_aq_dtor_orig;
        shadow_queue_dtor_d0_original = mock_aq_dtor_orig;
        shadow_queue_event_original = mock_aq_event_orig;
        shadow_queue_connect_original = mock_aq_connect_orig;

        char fake_aq[16] = {0};
        shadow_analysis_queue_connect(fake_aq, NULL);
        const char *sha = "7e5595e4d16838776a7143b800e1e6c51ee22046";
        char audio[256], fp[65], replay[256], arm[256], run[256], dgram[320];
        snprintf(audio, sizeof audio, "%s%s.mp3", dldir, sha);
        analysis_file(audio, "fake-mp3-audio-payload", 22);
        assert(sc_stream_ov_fingerprint(audio, fp));
        snprintf(replay, sizeof replay, "%s/%s.replay", ovdir, fp);
        snprintf(arm, sizeof arm, "%s/%s.replay.arm", ovdir, fp);
        snprintf(run, sizeof run, "%s/%s.replay.run", ovdir, fp);

        // Build valid EXPF v1 with a valid 3099-byte peak overview.
        unsigned char raw[SC_STREAM_OV_RAW_LEN];
        memset(raw, 0, sizeof raw);
        uint64_t nbins = SC_STREAM_OV_BINS;
        uint64_t step_bits = 0x4080000000000000ULL; // 512.0
        for (int i = 0; i < 8; i++) {
            raw[i] = (unsigned char)(nbins >> (56 - 8 * i));
            raw[8 + i] = (unsigned char)(nbins >> (56 - 8 * i));
            raw[16 + i] = (unsigned char)(step_bits >> (56 - 8 * i));
        }
        raw[24] = 80; raw[25] = 90; raw[26] = 70;
        raw[SC_STREAM_OV_RAW_LEN - 3] = 80;
        raw[SC_STREAM_OV_RAW_LEN - 2] = 90;
        raw[SC_STREAM_OV_RAW_LEN - 1] = 70;
        size_t expf_len = 16 + 4 + 20 + 4 + 4 + 4 + SC_STREAM_OV_RAW_LEN;
        unsigned char *expf = calloc(1, expf_len);
        assert(expf != NULL);
        memcpy(expf, "EXPF", 4);
        uint32_t ver = 1, lt = 20, lb = 4, lo = SC_STREAM_OV_RAW_LEN;
        double bpm = 128.0;
        memcpy(expf + 4, &ver, 4);
        memcpy(expf + 8, &bpm, 8);
        size_t offp = 16;
        memcpy(expf + offp, &lt, 4); offp += 4 + lt;
        memcpy(expf + offp, &lb, 4); offp += 4;
        memcpy(expf + offp, "GRID", 4); offp += lb;
        memcpy(expf + offp, &lo, 4); offp += 4;
        memcpy(expf + offp, raw, SC_STREAM_OV_RAW_LEN);
        analysis_file(replay, expf, expf_len);
        analysis_file(arm, fp, strlen(fp));

        // Capture live Engine runtime track ID (7777) from LibrarianTrackData; overrides stale datagram id (1).
        _Alignas(8) unsigned char fake_track[0x440];
        memset(fake_track, 0, sizeof fake_track);
        int64_t runtime_id = 7777;
        memcpy(fake_track + 0x418, &runtime_id, sizeof runtime_id);
        fake_track[0x31d] = 1;
        uint16_t u16[256];
        size_t ulen = strlen(audio);
        for (size_t i = 0; i < ulen; i++) u16[i] = (unsigned char)audio[i];
        _Alignas(8) unsigned char fake_ltd[0x150];
        memset(fake_ltd, 0, sizeof fake_ltd);
        struct oa_string qs = {NULL, u16, (ssize_t)ulen};
        memcpy(fake_ltd + 0x10, &qs, sizeof qs);
        *(unsigned char **)(fake_ltd + 0x48) = fake_track;
        fake_ltd[0xc8] = 1;
        stream_ov_capture_track_id(fake_ltd);

        // RGB mode must skip streamed overview replay cleanly.
        snprintf(dgram, sizeof dgram, "1\t%s", audio);
        analysis_file(settings, "waveform=rgb\n", 13);
        assert(!shadow_regrid_handle_dgram(dgram, strlen(dgram)));
        assert(mock_aq_post_count == 0);
        assert(!unlink(settings));

        // Non-RGB mode queues runtime_id (7777) onto AnalysisQueue.
        assert(shadow_regrid_handle_dgram(dgram, strlen(dgram)));
        assert(mock_aq_post_count == 1);
        assert(shadow_analysis_queue_event(fake_aq, mock_aq_posted_ev) == 1);
        free(mock_aq_posted_ev);
        mock_aq_posted_ev = NULL;
        assert(mock_aq_added_count == 1 && mock_aq_added_ids[0] == 7777);

        // Verify stream_ov_on_overview clears self+0x80 vector end pointer on both armed Stage 2b
        // 3099-byte replay and unarmed Stage 2 end-of-analysis swap after progressive chunks,
        // while leaving partial chunks, local non-download tracks, and RGB mode untouched.
        unsigned char dummy_bins[64];
        uintptr_t *vec = (uintptr_t *)(fake_ltd + 0x80 + 0x10);
        vec[0] = (uintptr_t)dummy_bins;
        vec[1] = (uintptr_t)(dummy_bins + 48);
        vec[2] = (uintptr_t)(dummy_bins + 64);
        fake_ltd[0x80 + 0x1c] = 99;
        fake_ltd[0x80 + 0x1d] = 88;
        fake_ltd[0x80 + 0x1e] = 77;
        stream_ov_mark_reset(fake_ltd);
        stream_ov_on_overview_original = mock_ov_orig;
        mock_ov_orig_calls = 0;
        struct oa_bytes partial_qba = {NULL, (char *)raw, 256};
        stream_ov_on_overview(fake_ltd, &partial_qba);
        assert(mock_ov_orig_calls == 1 && vec[1] == (uintptr_t)(dummy_bins + 48));
        struct oa_bytes full_qba = {NULL, (char *)raw, SC_STREAM_OV_RAW_LEN};
        stream_ov_on_overview(fake_ltd, &full_qba);
        assert(mock_ov_orig_calls == 2 && vec[1] == vec[0] && vec[2] == (uintptr_t)(dummy_bins + 64));
        assert(fake_ltd[0x80 + 0x1c] == 0 && fake_ltd[0x80 + 0x1d] == 0 && fake_ltd[0x80 + 0x1e] == 0);
        // Unarmed Stage 2 end-of-analysis swap on a streamed download with progressive bins resets vec[1].
        vec[1] = (uintptr_t)(dummy_bins + 32);
        fake_ltd[0x80 + 0x1c] = 44;
        stream_ov_on_overview(fake_ltd, &full_qba);
        assert(mock_ov_orig_calls == 3 && vec[1] == vec[0] && fake_ltd[0x80 + 0x1c] == 0);
        // RGB mode leaves Stage 2 vector untouched.
        analysis_file(settings, "waveform=rgb\n", 13);
        vec[1] = (uintptr_t)(dummy_bins + 32);
        stream_ov_on_overview(fake_ltd, &full_qba);
        assert(mock_ov_orig_calls == 4 && vec[1] == (uintptr_t)(dummy_bins + 32));
        assert(!unlink(settings));
        // Local non-download track leaves Stage 2 vector untouched.
        _Alignas(8) unsigned char fake_local[0x150];
        memset(fake_local, 0, sizeof fake_local);
        static const uint16_t local_u16[] = u"/media/usb/song.flac";
        struct oa_string lqs = {NULL, local_u16, (ssize_t)(sizeof local_u16 / sizeof *local_u16 - 1)};
        memcpy(fake_local + 0x10, &lqs, sizeof lqs);
        uintptr_t *lvec = (uintptr_t *)(fake_local + 0x80 + 0x10);
        lvec[0] = (uintptr_t)dummy_bins; lvec[1] = (uintptr_t)(dummy_bins + 32); lvec[2] = (uintptr_t)(dummy_bins + 64);
        stream_ov_on_overview(fake_local, &full_qba);
        assert(mock_ov_orig_calls == 5 && lvec[1] == (uintptr_t)(dummy_bins + 32));

        // Verify replay into a separate AnalysisQueue LibrarianTrackData (loaded=0) forwards
        // peaks (+0x130), vector reset (+0x80), and overview signal to the live deck LibrarianTrackData (loaded=1),
        // and that LibrarianTrackData's destructor unregisters the live pointer cleanly.
        assert(*(uintptr_t *)(image + ltd_d1_slot) == (uintptr_t)stream_ov_ltd_dtor_d1);
        assert(*(uintptr_t *)(image + ltd_d0_slot) == (uintptr_t)stream_ov_ltd_dtor_d0);
        _Alignas(8) unsigned char fake_aq_ltd[0x150];
        memset(fake_aq_ltd, 0, sizeof fake_aq_ltd);
        memcpy(fake_aq_ltd + 0x10, &qs, sizeof qs);
        *(unsigned char **)(fake_aq_ltd + 0x48) = fake_track;
        fake_aq_ltd[0xc8] = 0;
        float replay_peaks[3] = {0.75f, 0.50f, 0.25f};
        memcpy(fake_aq_ltd + 0x130, replay_peaks, sizeof replay_peaks);
        unsigned char aq_bins[64];
        uintptr_t *aq_vec = (uintptr_t *)(fake_aq_ltd + 0x80 + 0x10);
        aq_vec[0] = (uintptr_t)aq_bins; aq_vec[1] = (uintptr_t)(aq_bins + 48); aq_vec[2] = (uintptr_t)(aq_bins + 64);
        vec[1] = (uintptr_t)(dummy_bins + 48);
        fake_ltd[0x80 + 0x1c] = 55;
        stream_ov_mark_reset(fake_aq_ltd);
        mock_ov_orig_calls = 0;
        stream_ov_on_overview(fake_aq_ltd, &full_qba);
        assert(mock_ov_orig_calls == 2);
        assert(mock_ov_orig_objs[0] == fake_aq_ltd && mock_ov_orig_objs[1] == fake_ltd);
        assert(aq_vec[1] == aq_vec[0] && vec[1] == vec[0] && fake_ltd[0x80 + 0x1c] == 0);
        assert(!memcmp(fake_ltd + 0x130, replay_peaks, sizeof replay_peaks));
        // After destructor runs on live_obj, replay must NOT touch it again.
        stream_ov_ltd_dtor_d1_original = mock_ltd_dtor_orig;
        mock_ltd_dtor_calls = 0;
        stream_ov_ltd_dtor_d1(fake_ltd);
        assert(mock_ltd_dtor_calls == 1);
        stream_ov_mark_reset(fake_aq_ltd);
        mock_ov_orig_calls = 0;
        stream_ov_on_overview(fake_aq_ltd, &full_qba);
        assert(mock_ov_orig_calls == 1 && mock_ov_orig_objs[0] == fake_aq_ltd);

        // Verify WaveformOverviewItem metacall hook redirects 0x98bf5c, keeps overviewWaveUpdated
        // connected (skips slot 11 disconnectFromTrackData), and sets m_trackChanged (+0x14) when
        // slot 12 rmsDataUpdate arrives after 1024 bins were already uploaded (+0xac).
        assert(*(uint32_t *)(image + wov_mc_fn) == 0xe51ff004u);
        assert(*(uintptr_t *)(image + wov_mc_fn + 4) == (uintptr_t)stream_ov_wov_metacall);
        stream_ov_wov_metacall_original = mock_wov_mc_orig;
        mock_wov_mc_calls = 0;
        mock_wov_mc_last_id = -1;
        _Alignas(8) unsigned char fake_wov[0xc0];
        memset(fake_wov, 0, sizeof fake_wov);
        stream_ov_wov_metacall(fake_wov, 0, 11, NULL);
        assert(mock_wov_mc_calls == 0);
        uint32_t uploaded = 512;
        memcpy(fake_wov + 0xac, &uploaded, sizeof uploaded);
        stream_ov_wov_metacall(fake_wov, 0, 12, NULL);
        assert(mock_wov_mc_calls == 1 && mock_wov_mc_last_id == 12 && fake_wov[0x14] == 0);
        uploaded = SC_STREAM_OV_BINS;
        memcpy(fake_wov + 0xac, &uploaded, sizeof uploaded);
        stream_ov_wov_metacall(fake_wov, 0, 12, NULL);
        assert(mock_wov_mc_calls == 2 && mock_wov_mc_last_id == 12 && fake_wov[0x14] == 1);
        // RGB mode passes slot 11 through untouched.
        analysis_file(settings, "waveform=rgb\n", 13);
        stream_ov_wov_metacall(fake_wov, 0, 11, NULL);
        assert(mock_wov_mc_calls == 3 && mock_wov_mc_last_id == 11);
        assert(!unlink(settings));

        free(expf);
        unlink(arm); unlink(run); unlink(replay); unlink(audio);
        if (shadow_regrid_sock_fd >= 0) { close(shadow_regrid_sock_fd); shadow_regrid_sock_fd = -1; }
        unlink(sock);
    }
    if (*off) unlink(conf);
    rmdir(ovdir); rmdir(dldir); unlink(board); rmdir(dir);
    assert(!munmap(image, size));
    printf("Native stream overview live replay (%s, off: %s, enabled: %d): PASS\n", build_name, *off ? off : "none", expect_enabled);
}

static void test_stream_ov_swap_sclive4(void) {
    enum { ov_fn = 0xf20fe8, wov_mc_slot = 0x2d3a2d4, wov_mc_fn = 0xa2a2c4, size = 0x2e00000 };
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    uintptr_t base = (uintptr_t)image;
    const struct engine_build *selected = NULL;
    for (size_t i = 0; i < sizeof engine_builds / sizeof *engine_builds; i++) {
        if (!strcmp(engine_builds[i].name, "5.4.0-sclive4")) { selected = &engine_builds[i]; break; }
    }
    assert(selected != NULL);
    select_build(selected);
    char dir[] = "/tmp/stov-scl4-XXXXXX";
    assert(mkdtemp(dir));
    char conf[160], dldir[160], settings[160];
    snprintf(conf, sizeof conf, "%s/hook-disable.conf", dir);
    snprintf(dldir, sizeof dldir, "%s/TIDAL/", dir);
    snprintf(settings, sizeof settings, "%s/settings.conf", dir);
    assert(!mkdir(dldir, 0755));
    hf_path = conf;
    hf_reload();
    sc_stream_ov_downloads = dldir;
    sc_ui_settings = settings;
    const uint32_t ov_prefix[] = {0xe59f2098u, 0xe59f3098u};
    memcpy(image + ov_fn, ov_prefix, sizeof ov_prefix);
    *(uint32_t *)(image + ov_fn + 0x28) = 0xe2800080u;
    *(uint32_t *)(image + ov_fn + 0x3c) = 0xebf7df3cu;
    *(uintptr_t *)(image + wov_mc_slot) = base + wov_mc_fn;
    *(uint32_t *)(image + wov_mc_fn + 0x00) = 0xe59fcc84u;
    *(uint32_t *)(image + wov_mc_fn + 0x04) = 0xe16d41f4u;
    *(uint32_t *)(image + wov_mc_fn + 0xe8) = 0xea0001d1u;
    *(uint32_t *)(image + wov_mc_fn + 0xec) = 0xea0001ccu;
    assert(install_stream_ov_replay(base, page) == 0);
    assert(stream_ov_swap_enabled == 1 && stream_ov_replay_enabled == 0);
    // Stage 2 end-of-analysis 3099-byte swap resets progressive vector on 5.3.0-sclive4.
    const char *sha = "7e5595e4d16838776a7143b800e1e6c51ee22046";
    char audio[256];
    snprintf(audio, sizeof audio, "%s%s.mp3", dldir, sha);
    uint16_t u16[256];
    size_t ulen = strlen(audio);
    for (size_t i = 0; i < ulen; i++) u16[i] = (unsigned char)audio[i];
    _Alignas(8) unsigned char fake_ltd[0x150];
    memset(fake_ltd, 0, sizeof fake_ltd);
    struct oa_string qs = {NULL, u16, (ssize_t)ulen};
    memcpy(fake_ltd + 0x10, &qs, sizeof qs);
    unsigned char dummy_bins[64], raw[SC_STREAM_OV_RAW_LEN];
    memset(raw, 0, sizeof raw);
    uint64_t nbins = SC_STREAM_OV_BINS;
    for (int i = 0; i < 8; i++) {
        raw[i] = (unsigned char)(nbins >> (56 - 8 * i));
        raw[8 + i] = (unsigned char)(nbins >> (56 - 8 * i));
    }
    uintptr_t *vec = (uintptr_t *)(fake_ltd + 0x80 + 0x10);
    vec[0] = (uintptr_t)dummy_bins; vec[1] = (uintptr_t)(dummy_bins + 48); vec[2] = (uintptr_t)(dummy_bins + 64);
    fake_ltd[0x80 + 0x1c] = 77;
    stream_ov_on_overview_original = mock_ov_orig;
    mock_ov_orig_calls = 0;
    struct oa_bytes full_qba = {NULL, (char *)raw, SC_STREAM_OV_RAW_LEN};
    stream_ov_on_overview(fake_ltd, &full_qba);
    assert(mock_ov_orig_calls == 1 && vec[1] == vec[0] && fake_ltd[0x80 + 0x1c] == 0);
    // WaveformOverviewItem slot 12 sets m_trackChanged (+0x14) after 1024 bins uploaded, while slot 11 passes through.
    stream_ov_wov_metacall_original = mock_wov_mc_orig;
    mock_wov_mc_calls = 0;
    mock_wov_mc_last_id = -1;
    _Alignas(8) unsigned char fake_wov[0xc0];
    memset(fake_wov, 0, sizeof fake_wov);
    uint32_t uploaded = SC_STREAM_OV_BINS;
    memcpy(fake_wov + 0xac, &uploaded, sizeof uploaded);
    stream_ov_wov_metacall(fake_wov, 0, 11, NULL);
    assert(mock_wov_mc_calls == 1 && mock_wov_mc_last_id == 11);
    stream_ov_wov_metacall(fake_wov, 0, 12, NULL);
    assert(mock_wov_mc_calls == 2 && mock_wov_mc_last_id == 12 && fake_wov[0x14] == 1);
    rmdir(dldir); rmdir(dir);
    assert(!munmap(image, size));
    printf("Native stream overview progressive swap (5.4.0-sclive4): PASS\n");
}

static void test_shadow_regrid_fail_closed_gates(int fault) {
    enum { add_tracks = 0xb568a4, vtable = 0x2cdb3d4,
           meta_fn = 0x9737a8, dtor_d1 = 0x97cfac, dtor_d0 = 0x97d290,
           event_plt = 0x16c84c, connect_plt = 0x16c888, size = 0x2e00000 };
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    char *image = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED);
    uintptr_t base = (uintptr_t)image;
    const struct engine_build *selected = NULL;
    for (size_t i = 0; i < sizeof engine_builds / sizeof *engine_builds; i++) {
        if (!strcmp(engine_builds[i].name, "5.4.0")) { selected = &engine_builds[i]; break; }
    }
    assert(selected != NULL);
    select_build(selected);
    char dir[] = "/tmp/regrid-gate-XXXXXX";
    assert(mkdtemp(dir));
    char board[128], conf[128], sock[128];
    snprintf(board, sizeof board, "%s/compatible", dir);
    snprintf(conf, sizeof conf, "%s/hook-disable.conf", dir);
    snprintf(sock, sizeof sock, "%s/regrid.sock", dir);
    analysis_file(board, fault == 5 ? "AZ01" : "JP07", 4);
    hf_path = conf;
    hf_reload();
    product_code_path = board;
    shadow_regrid_sock_path = sock;
    const uint32_t add_prefix[] = {0xe16d42f4, 0xe1cd81f0};
    memcpy(image + add_tracks, add_prefix, sizeof add_prefix);
    *(uintptr_t *)(image + vtable + 0x00) = base + meta_fn;
    *(uintptr_t *)(image + vtable + 0x0c) = base + dtor_d1;
    *(uintptr_t *)(image + vtable + 0x10) = base + dtor_d0;
    *(uintptr_t *)(image + vtable + 0x14) = base + event_plt;
    *(uintptr_t *)(image + vtable + 0x28) = base + connect_plt;
    shadow_post_event = mock_post_event;
    shadow_qevent_ctor = fault == 3 ? mock_qevent_ctor_bad_offset
                       : fault == 4 ? mock_qevent_ctor_too_big : mock_qevent_ctor;
    shadow_qevent_dtor = mock_qevent_dtor;
    shadow_qevent_reg = mock_qevent_reg;
    shadow_op_new = mock_op_new;
    shadow_qobj_event_sym = (void *)(uintptr_t)mock_aq_event_orig;
    shadow_qobj_connect_sym = (void *)(uintptr_t)mock_aq_connect_orig;
    if (fault == 1) *(uintptr_t *)(image + vtable + 0x00) ^= 4;
    if (fault == 2) memset(image + add_tracks, 0, sizeof add_prefix);
    assert(install_shadow_regrid(base, page) == 0);
    assert(shadow_regrid_enabled == 0);
    assert(access(sock, F_OK) != 0);
    if (fault != 1) assert(*(uintptr_t *)(image + vtable + 0x00) == base + meta_fn);
    assert(*(uintptr_t *)(image + vtable + 0x0c) == base + dtor_d1);
    assert(*(uintptr_t *)(image + vtable + 0x10) == base + dtor_d0);
    assert(*(uintptr_t *)(image + vtable + 0x14) == base + event_plt);
    assert(*(uintptr_t *)(image + vtable + 0x28) == base + connect_plt);
    assert(!unlink(board) && !rmdir(dir));
    assert(!munmap(image, size));
    printf("Native AnalysisQueue regrid fail-closed gate (fault %d): PASS\n", fault);
}

// #346 review proof (Finding 1) + oa_replay choke point: missing or corrupt .perf
// beside .perf.regrid neither arms regrid nor falls through to stock OfflineAnalyzer.
static void test_shadow_regrid_missing_perf_fallback(void) {
    static const char root[] = "/tmp/test-oa-regrid";
    static const char peer[] = "/tmp/test-oa-regrid/peer-f012";
    static const char audio[] = "/tmp/test-oa-regrid/peer-f012/track.wav";
    static const char perf[] = "/tmp/test-oa-regrid/peer-f012/track.wav.perf";
    static const char regrid[] = "/tmp/test-oa-regrid/peer-f012/track.wav.perf.regrid";
    static const char regrid_run[] = "/tmp/test-oa-regrid/peer-f012/track.wav.perf.regrid.run";
    static const uint16_t u16[] = u"/tmp/test-oa-regrid/peer-f012/track.wav";
    struct oa_string qs = {NULL, u16, sizeof u16 / sizeof *u16 - 1};
    uchar prefs[13] = {0};
    mkdir(root, 0755);
    mkdir(peer, 0755);
    analysis_file(audio, "WAV", 3);
    analysis_file(regrid, "g2", 2);
    oa_activate = mock_activate;
    oa_make_bytes = mock_make_bytes;
    oa_meta = (void *)&oa_seen;
    oa_count = 0;
    const char *old_root = sc_shadow_root;
    sc_shadow_root = root;
    // 1. Missing .perf: regrid refuses ready/arm, AND oa_replay skips (never returns 0).
    int ready = sc_shadow_regrid_ready(audio);
    int armed = sc_shadow_regrid_arm(audio);
    int replayed = oa_replay(oa_self, &qs, prefs);
    assert(!ready && !armed);
    assert(replayed == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    // 2. Corrupt .perf + pre-armed .perf.regrid.run: refuses ready/arm, and oa_replay
    // unlinks .perf.regrid.run and skips cleanly (never hands copy to OfflineAnalyzer).
    analysis_file(perf, "BAD!CORRUPT", 11);
    analysis_file(regrid_run, "g2", 2);
    assert(!sc_shadow_regrid_ready(audio) && !sc_shadow_regrid_arm(audio));
    oa_count = 0;
    assert(oa_replay(oa_self, &qs, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    assert(access(regrid_run, F_OK) != 0);
    sc_shadow_root = old_root;
    unlink(perf);
    unlink(regrid);
    unlink(regrid_run);
    unlink(audio);
    rmdir(peer);
    rmdir(root);
    unlink(OA_LOG);
    printf("Shadow regrid missing/corrupt .perf fail-closed + oa_replay choke point: PASS\n");
}

// #346/ondemand Check 2 regression: oa_is_shadow_path / oa_shadow_perf decide on the
// resolved real path and exact peer-<hex>/[Contents/]<file> layout (.., symlinks,
// cross-mount / non-default copy dirs, and never false-skipping normal tracks).
static void test_oa_is_shadow_path_edge_cases(void) {
    oa_activate = mock_activate;
    oa_make_bytes = mock_make_bytes;
    oa_meta = (void *)&oa_seen;
    uchar prefs[13] = {0};

    // 1. '..' entering OA_SHADOW skips via oa_skip_shadow (never reaches OfflineAnalyzer).
    static const uint16_t dotdot_in[] = u"/tmp/test-oa-replay/sub/../shadow-v3/peer-1/Contents/missing.mp3";
    struct oa_string ddin = {NULL, dotdot_in, sizeof dotdot_in / sizeof *dotdot_in - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &ddin, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);

    // 2. '..' escaping OA_SHADOW/peer-* does NOT skip a normal track outside shadow-v3.
    static const uint16_t dotdot_out[] = u"/tmp/test-oa-replay/shadow-v3/peer-1/../../music/normal.wav";
    struct oa_string ddout = {NULL, dotdot_out, sizeof dotdot_out / sizeof *dotdot_out - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &ddout, prefs) == 0 && oa_count == 0);

    // 3. Canonicalized symlink target of OA_SHADOW skips via oa_skip_shadow.
    mkdir("/tmp/test-oa-replay", 0755);
    mkdir("/tmp/test-oa-replay/shadow-real", 0755);
    mkdir("/tmp/test-oa-replay/shadow-real/peer-1", 0755);
    unlink(OA_SHADOW);
    assert(!symlink("/tmp/test-oa-replay/shadow-real", OA_SHADOW));
    static const uint16_t sym_canon[] = u"/tmp/test-oa-replay/shadow-real/peer-1/track.wav";
    struct oa_string sc = {NULL, sym_canon, sizeof sym_canon / sizeof *sym_canon - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &sc, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    unlink(OA_SHADOW);
    rmdir("/tmp/test-oa-replay/shadow-real/peer-1");
    rmdir("/tmp/test-oa-replay/shadow-real");

    // 4. Relocated / non-default copy dir (sc_shadow_root) catches both direct paths
    //    and Engine's inMusicTempFiles copy, while non-peer subdirs are not skipped.
    const char *old_root = sc_shadow_root;
    mkdir("/tmp/test-oa-replay/alt-root", 0755);
    mkdir("/tmp/test-oa-replay/alt-root/peer-ab12", 0755);
    mkdir("/tmp/test-oa-replay/alt-root/notpeer", 0755);
    mkdir("/tmp/test-oa-replay/copies", 0755);
    analysis_file("/tmp/test-oa-replay/alt-root/peer-ab12/alt.mp3", "ALT55", 5);
    analysis_file("/tmp/test-oa-replay/alt-root/notpeer/norm.mp3", "NRM55", 5);
    analysis_file("/tmp/test-oa-replay/copies/id1_alt.mp3", "ALT55", 5);
    analysis_file("/tmp/test-oa-replay/copies/id2_norm.mp3", "NRM55", 5);
    sc_shadow_root = "/tmp/test-oa-replay/alt-root";
    static const uint16_t alt_direct[] = u"/tmp/test-oa-replay/alt-root/peer-ab12/alt.mp3";
    struct oa_string ad = {NULL, alt_direct, sizeof alt_direct / sizeof *alt_direct - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &ad, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    static const uint16_t alt_copy[] = u"/tmp/test-oa-replay/copies/id1_alt.mp3";
    struct oa_string ac = {NULL, alt_copy, sizeof alt_copy / sizeof *alt_copy - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &ac, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    static const uint16_t non_peer_copy[] = u"/tmp/test-oa-replay/copies/id2_norm.mp3";
    struct oa_string npc = {NULL, non_peer_copy, sizeof non_peer_copy / sizeof *non_peer_copy - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &npc, prefs) == 0 && oa_count == 0);
    // 5. Cross-mount /media/<vol>/enginex/shadow-v3/peer-<hex>/ layout is skipped.
    static const uint16_t cross_mount[] = u"/media/SSD/enginex/shadow-v3/peer-cafe01/Contents/song.flac";
    struct oa_string cm = {NULL, cross_mount, sizeof cross_mount / sizeof *cross_mount - 1};
    oa_count = 0;
    assert(oa_replay(oa_self, &cm, prefs) == 1 && oa_count == 3 &&
           oa_seen[0] == OA_STARTED && oa_seen[1] == OA_STOPPED && oa_seen[2] == OA_FINISHED);
    sc_shadow_root = old_root;
    unlink("/tmp/test-oa-replay/alt-root/peer-ab12/alt.mp3");
    unlink("/tmp/test-oa-replay/alt-root/notpeer/norm.mp3");
    unlink("/tmp/test-oa-replay/copies/id1_alt.mp3");
    unlink("/tmp/test-oa-replay/copies/id2_norm.mp3");
    rmdir("/tmp/test-oa-replay/alt-root/peer-ab12");
    rmdir("/tmp/test-oa-replay/alt-root/notpeer");
    rmdir("/tmp/test-oa-replay/alt-root");
    rmdir("/tmp/test-oa-replay/copies");
    rmdir("/tmp/test-oa-replay");
    unlink(OA_LOG);
    printf("Shadow path choke-point edge cases (.., symlink, alt-root, cross-mount): PASS\n");
}

int main(int argc, char **argv) {
    for (size_t b = 0; b < sizeof engine_builds / sizeof *engine_builds; b++) {
        // Hooks and counters are process-global; each build starts pristine.
        fflush(NULL);
        pid_t child = fork(); assert(child >= 0);
        if (!child) {
            select_build(&engine_builds[b]);
            printf("Engine %s\n", build->name);
            test_dsp_hooks();
            test_stems();
            test_config();
            test_sqlite();
            exit(0);
        }
        int status;
        assert(waitpid(child, &status, 0) == child);
        assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    test_files();
    test_threads();
    test_alsa();
    test_update_dns();
    test_resources();
    test_offline_analyzer();
    test_shadow_replay();
    test_shadow_rgb_request();
    test_stems_processor_fallback();
    test_stems_processor_prefers_enginex();
    test_alsa_boot_hook();
    for (int i = 1; i < argc; i++) { test_patch_files(argv[i]); test_rec_stream(argv[i]); test_instant_double_track_length(argv[i]); }
    // rb-bridge also owns the bind site (the stage fill for a drive's rows): with all three off
    // it is left as Engine has it.
    static const struct { const char *off; int gateway, shadow, stage; } cases[] = {
        {"", 1, 1, 1}, {"gateway", 0, 1, 1}, {"four-deck", 1, 0, 1}, {"gateway,four-deck", 0, 0, 1},
        {"rb-bridge", 1, 1, 0}, {"gateway,rb-bridge", 0, 1, 0}, {"four-deck,rb-bridge", 1, 0, 0},
        {"gateway,four-deck,rb-bridge", 0, 0, 0},
    };
    for (size_t i = 0; i < sizeof cases / sizeof *cases; i++) {
        fflush(NULL);
        pid_t child = fork(); assert(child >= 0);
        if (!child) {
            test_analysis_dispatch(cases[i].off, cases[i].gateway, cases[i].shadow, cases[i].stage);
            exit(0);
        }
        int status;
        assert(waitpid(child, &status, 0) == child);
        assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    static const struct { const char *build_name; const char *off; int enabled; } regrid_cases[] = {
        {"5.4.0", "", 1},
        {"5.4.0", "four-deck", 0},
        {"5.4.0", "rb-bridge", 0},
        {"5.4.0-sclive4", "", 0},
    };
    for (size_t i = 0; i < sizeof regrid_cases / sizeof *regrid_cases; i++) {
        fflush(NULL);
        pid_t child = fork(); assert(child >= 0);
        if (!child) {
            test_shadow_regrid_native(regrid_cases[i].build_name, regrid_cases[i].off, regrid_cases[i].enabled);
            exit(0);
        }
        int status;
        assert(waitpid(child, &status, 0) == child);
        assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    for (int fault = 1; fault <= 5; fault++) {
        fflush(NULL);
        pid_t child = fork(); assert(child >= 0);
        if (!child) {
            test_shadow_regrid_fail_closed_gates(fault);
            exit(0);
        }
        int status;
        assert(waitpid(child, &status, 0) == child);
        assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    test_shadow_regrid_missing_perf_fallback();
    const struct { const char *build_name; const char *off; int enabled; } stov_cases[] = {
        {"5.4.0", "", 1},
        {"5.4.0", "four-deck\nrb-bridge\n", 1},
        {"5.4.0", "gateway", 0},
        {"5.4.0-sclive4", "", 0},
    };
    for (size_t i = 0; i < sizeof stov_cases / sizeof *stov_cases; i++) {
        fflush(NULL);
        pid_t child = fork(); assert(child >= 0);
        if (!child) {
            test_stream_ov_live_replay_native(stov_cases[i].build_name, stov_cases[i].off, stov_cases[i].enabled);
            exit(0);
        }
        int status;
        assert(waitpid(child, &status, 0) == child);
        assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    {
        fflush(NULL);
        pid_t child = fork(); assert(child >= 0);
        if (!child) {
            test_stream_ov_swap_sclive4();
            exit(0);
        }
        int status;
        assert(waitpid(child, &status, 0) == child);
        assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    test_oa_is_shadow_path_edge_cases();
    return 0;
}
