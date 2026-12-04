#include "../legacy_names.h"
// LD_PRELOAD hook for /usr/Engine/Engine.
//
// Engine registers its QML through qRegisterResourceData. This hook swaps
// individual resource files for the ones in the active UI pack, so the UI can
// be changed without touching the read-only rootfs or the Engine binary.
// Removing the pack, or creating the safe-mode file, gives the stock UI back.
//
// Only libc is used. Static init runs before Qt is usable.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <elf.h>
#include <limits.h>
#include <link.h>
#include <netdb.h>
#include <poll.h>
#include <pthread.h>
#include <sched.h>
#include <signal.h>
#include <spawn.h>
#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/inotify.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/sysmacros.h>
#include <sys/un.h>
#include <sys/vfs.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>
#include <math.h>
#include "settings_copy_profile.h"
#include "sql_match.h"
#define SC_HOOK_HAS_THR_EPOCH 1
#if !defined(__aarch64__)
#include "rekordbox_rows.h"
#include "rekordbox_analysis.h"
#include "rekordbox_stage.h"
#include "shadow_analysis.h"
#endif
#include "dsp_smooth.h"
#include "master_limiter.h"
#include "phono_output.h"
#include "pioneer_ms.h"
#include "live_tap.h"
#include "reverb_time.h"
#include "flac_guard.h"
#include "hook_features.h"
#include "drive_protect.h"
#include "stream_overview.h"
#include "rekordbox_browse.h"
#ifndef SC_TAP_PATH
#define SC_TAP_PATH "/tmp/enginex-broadcast.pcm" // pkg/broadcast DefaultInputPath
#endif
static struct sc_tap live_tap; // #50, every Engine build; .bss (512 KiB ring), fd set by live_tap_drain
#include "pioneer_fx.h"
#if !defined(__aarch64__)
#include "fx_selector.h"
#include "stems_folder_row.h"
#endif
#include "stems_encode.h"

// The A32 trampoline installers: the AArch64 build (AZ04) never calls them.
#if defined(__aarch64__)
#define A32_ONLY __attribute__((unused))
#else
#define A32_ONLY
#endif

#define UI_ROOT "/data/enginex/ui"
#ifndef SHADOW_POSITION_FEED_PATH
#define SHADOW_POSITION_FEED_PATH "/run/enginex/shadow-position"
#endif
#ifndef SHADOW_REGRID_SOCK_PATH
#define SHADOW_REGRID_SOCK_PATH "/run/enginex/shadow-regrid.sock"
#endif
#define FLAG_COMPRESSED 0x01
#define FLAG_DIRECTORY 0x02
#define FLAG_ZSTD 0x04

typedef unsigned char uchar;
typedef int (*register_fn)(int, const uchar *, const uchar *, const uchar *);
static cpu_set_t engine_cpus;
static int engine_cpus_ready;

static void initialize_engine_cpus(void) {
    long online = sysconf(_SC_NPROCESSORS_ONLN);
    if (online > 1) {
        CPU_ZERO(&engine_cpus);
        for (long cpu = 0; cpu < online && cpu < CPU_SETSIZE; cpu++) CPU_SET((int)cpu, &engine_cpus);
        engine_cpus_ready = 1;
    } else {
        engine_cpus_ready = sched_getaffinity(0, sizeof engine_cpus, &engine_cpus) == 0;
    }
}

static void *next_symbol(void **cache, const char *name) {
    void *fn = __atomic_load_n(cache, __ATOMIC_ACQUIRE);
    if (!fn) {
        fn = dlsym(RTLD_NEXT, name);
        if (fn) __atomic_store_n(cache, fn, __ATOMIC_RELEASE);
    }
    return fn;
}

static void *next_symbol_ver(void **cache, const char *name, const char *ver) {
    void *fn = __atomic_load_n(cache, __ATOMIC_ACQUIRE);
    if (!fn) {
#if defined(__GLIBC__)
        if (ver) fn = dlvsym(RTLD_NEXT, name, ver);
#else
        (void)ver;
#endif
        if (!fn) fn = dlsym(RTLD_NEXT, name);
        if (fn) __atomic_store_n(cache, fn, __ATOMIC_RELEASE);
    }
    return fn;
}

static uint32_t be32(const uchar *p) { return (uint32_t)p[0] << 24 | p[1] << 16 | p[2] << 8 | p[3]; }
static uint16_t be16(const uchar *p) { return (uint16_t)(p[0] << 8 | p[1]); }
static void put32(uchar *p, uint32_t v) { p[0] = v >> 24; p[1] = v >> 16; p[2] = v >> 8; p[3] = v; }

struct walk {
    uchar *tree;
    const uchar *names, *data;
    size_t node_size;
    char pack[128];
    int replaced;
    int has_overlay; // mods-overlay exists and mods are not quarantined: decided once per walk
#if defined(__aarch64__)
    int failed; // a file could not be placed: register the stock tree, never half a pack
#endif
};

static int is_engine(void) {
#ifdef ENGINE_UI_HOOK_TEST
    extern int hook_test_engine;
    return hook_test_engine;
#else
    static int cached = -1;
    int value = __atomic_load_n(&cached, __ATOMIC_RELAXED);
    if (value >= 0) return value;
    char exe[64];
    ssize_t n = readlink("/proc/self/exe", exe, sizeof exe - 1);
    if (n <= 0)
        return 0;
    exe[n] = 0;
    const char *base = strrchr(exe, '/');
    base = base ? base + 1 : exe;
    value = strcmp(base, "Engine") == 0;
    __atomic_store_n(&cached, value, __ATOMIC_RELAXED);
    return value;
#endif
}

HF_INTERPOSE(HF_UI_PACKS)
int setenv(const char *name, const char *value, int overwrite) {
    static void *cache;
    int (*real)(const char *, const char *, int) = next_symbol(&cache, "setenv");
    if (!real) { errno = ENOSYS; return -1; }
    // Engine overwrites QML_DISK_CACHE_PATH at startup. Keep its compiled
    // EngineX resources out of the cache a stock reflash will read.
    if (name && !strcmp(name, "QML_DISK_CACHE_PATH") && is_engine() && hf_on(HF_UI_PACKS) && access(UI_ROOT "/safe-mode", F_OK))
        value = UI_ROOT "/qml-cache";
    return real(name, value, overwrite);
}

static void *alsa_sw_cache, *alsa_tstamp_set_cache, *alsa_tstamp_get_cache;
static void *alsa_hw_cache, *alsa_hw_rate_cache, *alsa_stream_cache;
static void *alsa_hw_fmt_cache, *alsa_hw_ch_cache, *alsa_hw_access_cache, *alsa_name_cache, *alsa_fmt_width_cache;
static void *alsa_writei_cache, *alsa_state_cache, *alsa_prepare_cache, *alsa_close_cache;
/* Rate after Engine's own pre-DAC render stage; Gen-1 renders at half its 96 kHz ALSA rate. */
static unsigned master_rate = SC_DSP_DEFAULT_RATE;
static int player_board(void);

static int phono_mode[2];
static int phono_is_player;
static int phono_exit_mute;
static struct sc_phono_state phono_state;
_Alignas(8) static uint8_t phono_scratch[SC_PHONO_MAX_SCRATCH_FRAMES * SC_PHONO_MAX_CHANNELS * 4u];

enum {
    ALSA_META_PLAYBACK_BIT = 22,
    ALSA_META_ACCESS_BIT   = 23,
    ALSA_META_VALID_BIT    = 24
};
#define ALSA_META_PLAYBACK  (UINT32_C(1) << ALSA_META_PLAYBACK_BIT)
#define ALSA_META_ACCESS_OK (UINT32_C(1) << ALSA_META_ACCESS_BIT)
#define ALSA_META_VALID     (UINT32_C(1) << ALSA_META_VALID_BIT)

struct alsa_pcm_info {
    void *pcm;
    unsigned rate;
    unsigned channels;
    unsigned frame_bytes;
    int format;
    int is_playback;
    int access_ok;
};

/* Single primary internal DAC handle slot: packed into native word-sized atomics
 * (32-bit uint32_t metadata, uintptr_t handle, 32-bit int DSP guard) so armhf needs
 * no -latomic and non-primary handles bypass wait-free in a single atomic load. */
static uintptr_t phono_primary_pcm;
static uint32_t phono_primary_meta;
static int phono_dsp_in_use;
static pthread_mutex_t alsa_dac_write_mu = PTHREAD_MUTEX_INITIALIZER;

static inline unsigned alsa_meta_rate_encode(unsigned rate) {
    switch (rate) {
    case 96000u: return 1u;
    case 88200u: return 2u;
    case 48000u: return 3u;
    case 44100u: return 4u;
    default:     return 0u;
    }
}

static inline unsigned alsa_meta_rate_decode(unsigned code) {
    static const unsigned rates[5] = {0u, 96000u, 88200u, 48000u, 44100u};
    return code < 5u ? rates[code] : 0u;
}

static inline unsigned alsa_meta_fmt_encode(int format) {
    switch (format) {
    case SC_PHONO_FMT_S32_LE:   return 1u;
    case SC_PHONO_FMT_S24_LE:   return 2u;
    case SC_PHONO_FMT_FLOAT_LE: return 3u;
    case SC_PHONO_FMT_S16_LE:   return 4u;
    default:                    return 0u;
    }
}

static inline int alsa_meta_fmt_decode(unsigned code) {
    static const int fmts[5] = {-1, SC_PHONO_FMT_S32_LE, SC_PHONO_FMT_S24_LE, SC_PHONO_FMT_FLOAT_LE, SC_PHONO_FMT_S16_LE};
    return code < 5u ? fmts[code] : -1;
}

static inline int alsa_ascii_lower(unsigned char c) {
    return (c >= 'A' && c <= 'Z') ? (int)(c + ('a' - 'A')) : (int)c;
}

static int alsa_ascii_prefix_ci(const char *s, const char *pfx) {
    while (*pfx) {
        if (!*s || alsa_ascii_lower((unsigned char)*s) != alsa_ascii_lower((unsigned char)*pfx)) return 0;
        s++;
        pfx++;
    }
    return 1;
}

static int alsa_ascii_eq_ci(const char *a, const char *b) {
    while (*a && *b) {
        if (alsa_ascii_lower((unsigned char)*a) != alsa_ascii_lower((unsigned char)*b)) return 0;
        a++;
        b++;
    }
    return *a == 0 && *b == 0;
}

static int alsa_ascii_contains_ci(const char *s, const char *needle) {
    if (!*needle) return 1;
    for (; *s; s++) {
        if (alsa_ascii_prefix_ci(s, needle)) return 1;
    }
    return 0;
}

static const char *product_code_path = "/sys/firmware/devicetree/base/inmusic,product-code";
static const char *alsa_sysfs_sound_root = "/sys/class/sound";

static int alsa_read_trimmed_line(const char *path, char *buf, size_t cap) {
    if (!path || !buf || cap < 2u) return 0;
    FILE *f = fopen(path, "r");
    if (!f) return 0;
    size_t n = fread(buf, 1, cap - 1u, f);
    fclose(f);
    buf[n] = '\0';
    for (size_t i = 0; i < n; i++) {
        if (buf[i] == '\0' || buf[i] == '\r' || buf[i] == '\n') {
            buf[i] = '\0';
            break;
        }
    }
    size_t len = strlen(buf);
    while (len > 0u && (buf[len - 1u] == ' ' || buf[len - 1u] == '\t'))
        buf[--len] = '\0';
    return len > 0u;
}

static int alsa_path_ends_with_sound(const char *path) {
    if (!path || !*path) return 0;
    if (alsa_ascii_contains_ci(path, "/usb")) return 0;
    size_t len = strlen(path);
    if (len == 5u && alsa_ascii_eq_ci(path, "sound")) return 1;
    return len >= 6u && path[len - 6u] == '/' && alsa_ascii_eq_ci(path + len - 5u, "sound");
}

static int alsa_card_index_is_internal_dac(const char *card_num, const char *board_code) {
    char id_path[256], id[64];
    int n = snprintf(id_path, sizeof id_path, "%s/card%s/id",
                     alsa_sysfs_sound_root ? alsa_sysfs_sound_root : "/sys/class/sound",
                     card_num);
    if (n > 0 && (size_t)n < sizeof id_path && alsa_read_trimmed_line(id_path, id, sizeof id)) {
        static const char *const deny_ids[] = {
            "display", "controller", "uac2gadget", "loopback", "dummy", "bluealsa", "bluetooth"
        };
        for (size_t i = 0; i < sizeof deny_ids / sizeof *deny_ids; i++) {
            if (alsa_ascii_contains_ci(id, deny_ids[i])) return 0;
        }
        if (board_code && board_code[0]) {
            if (alsa_ascii_eq_ci(id, board_code)) return 1;
            char dev_path[256], dev_link[256];
            int dn = snprintf(dev_path, sizeof dev_path, "%s/card%s/device",
                              alsa_sysfs_sound_root ? alsa_sysfs_sound_root : "/sys/class/sound",
                              card_num);
            if (dn > 0 && (size_t)dn < sizeof dev_path) {
                ssize_t rl = readlink(dev_path, dev_link, sizeof dev_link - 1u);
                if (rl > 0) {
                    dev_link[rl] = '\0';
                    if (alsa_path_ends_with_sound(dev_link)) return 1;
                }
            }
            return 0;
        }
        return strcmp(card_num, "0") == 0;
    }
    /* No sysfs card entry (e.g. unit tests without /sys/class/sound): strict card 0 only. */
    return strcmp(card_num, "0") == 0;
}

/* Accept strictly the primary internal AK4458 DAC playback device (dev 0, subdev 0).
 * On SC5000/SC5000M/SC6000/SC6000M, USB Wheel Display & USB Controller occupy cards 0 & 1
 * while the internal board codec (e.g. JP07) lands on card 2 (/sys/class/sound/card2/id=JP07).
 * Match by sysfs card ID == board product code (or platform /sound device) so the true internal
 * DAC binds regardless of USB probe order while still rejecting Display, Controller, secondary
 * USB audio interfaces, Bluetooth, UAC2, and virtual PCMs. */
static int alsa_pcm_is_dac_name(const char *name) {
    if (!name || !*name) return 0;
    if (alsa_ascii_prefix_ci(name, "bt")) return 0;
    static const char *const deny[] = {
        "uac2gadget", "bluealsa", "bluetooth", "loopback", "null", "dummy", "dmix", "dsnoop",
        "display", "controller"
    };
    for (size_t i = 0; i < sizeof deny / sizeof *deny; i++) {
        if (alsa_ascii_contains_ci(name, deny[i])) return 0;
    }
    const char *p = NULL;
    if (alsa_ascii_prefix_ci(name, "hw:")) p = name + 3;
    else if (alsa_ascii_prefix_ci(name, "plughw:")) p = name + 7;
    else return 0;

    char card[32];
    if (alsa_ascii_prefix_ci(p, "card=")) {
        p += 5;
        size_t len = 0;
        while (p[len] && p[len] != ',') len++;
        if (len == 0u || len >= sizeof card) return 0;
        memcpy(card, p, len);
        card[len] = '\0';
        p += len;
        if (*p != '\0') {
            if (*p != ',') return 0;
            p++;
            if (!alsa_ascii_eq_ci(p, "dev=0")) return 0;
        }
    } else {
        size_t len = 0;
        while (p[len] && p[len] != ',') len++;
        if (len == 0u || len >= sizeof card) return 0;
        memcpy(card, p, len);
        card[len] = '\0';
        p += len;
        if (*p != '\0') {
            if (*p != ',') return 0;
            p++;
            if (!(alsa_ascii_eq_ci(p, "0") || alsa_ascii_eq_ci(p, "0,0"))) return 0;
        }
    }

    char board_code[32] = "";
    (void)alsa_read_trimmed_line(product_code_path, board_code, sizeof board_code);

    int all_digits = 1;
    for (size_t i = 0; card[i]; i++) {
        if (card[i] < '0' || card[i] > '9') {
            all_digits = 0;
            break;
        }
    }
    if (all_digits) {
        if (card[0] == '0' && card[1] != '\0') return 0; /* reject leading zeros like hw:00 / hw:01 */
        unsigned long idx = strtoul(card, NULL, 10);
        if (idx > 31ul) return 0;
        return alsa_card_index_is_internal_dac(card, board_code);
    }
    return board_code[0] != '\0' && alsa_ascii_eq_ci(card, board_code);
}

static int alsa_meta_unpack(const void *pcm, uint32_t m, struct alsa_pcm_info *out) {
    if (!pcm || !out || !(m & ALSA_META_VALID)) return 0;
    out->pcm = (void *)pcm;
    out->rate = alsa_meta_rate_decode(m & 7u);
    out->format = alsa_meta_fmt_decode((m >> 3) & 7u);
    out->channels = (unsigned)((m >> 6) & 0xffu);
    out->frame_bytes = (unsigned)((m >> 14) & 0xffu);
    out->is_playback = (m & ALSA_META_PLAYBACK) ? 1 : 0;
    out->access_ok = (m & ALSA_META_ACCESS_OK) ? 1 : 0;
    return 1;
}

/* Off-RT bounded wait for any in-flight RT PHONO consumer to release phono_dsp_in_use
 * after phono_primary_pcm has been cleared, establishing happens-before across close/rebind. */
static int alsa_pcm_wait_dsp_idle(void) {
    for (int i = 0; i < 64; i++) {
        if (__atomic_load_n(&phono_dsp_in_use, __ATOMIC_ACQUIRE) == 0) return 1;
        sched_yield();
    }
    for (int i = 0; i < 500; i++) {
        if (__atomic_load_n(&phono_dsp_in_use, __ATOMIC_ACQUIRE) == 0) return 1;
        usleep(100);
    }
    return __atomic_load_n(&phono_dsp_in_use, __ATOMIC_ACQUIRE) == 0;
}

static void alsa_pcm_record_dac(void *pcm, const char *name, unsigned rate, unsigned channels,
                                int format, unsigned phys_bits, int access, int is_playback) {
    pthread_mutex_lock(&alsa_dac_write_mu);
    uintptr_t cur = __atomic_load_n(&phono_primary_pcm, __ATOMIC_RELAXED);
    int eligible = pcm && is_playback && alsa_pcm_is_dac_name(name);
    if (!eligible) {
        if (pcm && cur == (uintptr_t)pcm) {
            __atomic_store_n(&phono_primary_pcm, (uintptr_t)0, __ATOMIC_RELEASE);
            if (alsa_pcm_wait_dsp_idle())
                __atomic_store_n(&phono_primary_meta, UINT32_C(0), __ATOMIC_RELEASE);
        }
        pthread_mutex_unlock(&alsa_dac_write_mu);
        return;
    }
    if (cur != (uintptr_t)0 && cur != (uintptr_t)pcm) {
        /* A live primary hardware DAC handle is already active; ignore secondary handles. */
        pthread_mutex_unlock(&alsa_dac_write_mu);
        return;
    }
    unsigned bpers = sc_phono_format_bytes(format);
    if (!bpers && phys_bits >= 8u && (phys_bits % 8u) == 0u) bpers = phys_bits / 8u;
    unsigned fbytes = (channels > 0u && channels <= 32u && bpers > 0u && channels * bpers <= 255u)
                          ? (channels * bpers)
                          : 0u;
    unsigned rate_c = alsa_meta_rate_encode(rate);
    unsigned fmt_c = alsa_meta_fmt_encode(format);
    unsigned ch_c = channels <= 0xffu ? channels : 0xffu;
    uint32_t meta = rate_c |
                    (fmt_c << 3) |
                    (ch_c << 6) |
                    ((fbytes & 0xffu) << 14) |
                    ALSA_META_PLAYBACK |
                    (access == 3 ? ALSA_META_ACCESS_OK : UINT32_C(0)) |
                    ALSA_META_VALID;
    if (cur == (uintptr_t)pcm) {
        __atomic_store_n(&phono_primary_meta, meta, __ATOMIC_RELEASE);
    } else {
        (void)alsa_pcm_wait_dsp_idle();
        __atomic_store_n(&phono_primary_meta, meta, __ATOMIC_RELEASE);
        __atomic_store_n(&phono_primary_pcm, (uintptr_t)pcm, __ATOMIC_RELEASE);
#ifndef ENGINE_UI_HOOK_TEST
        fprintf(stderr, "engine-ui-hook: primary DAC bound (%s, %u Hz, %u ch, fmt=%d, access=%d)\n",
                name ? name : "?", rate, channels, format, access);
#endif
    }
    pthread_mutex_unlock(&alsa_dac_write_mu);
}

static void alsa_pcm_forget(void *pcm) {
    pthread_mutex_lock(&alsa_dac_write_mu);
    uintptr_t cur = __atomic_load_n(&phono_primary_pcm, __ATOMIC_RELAXED);
    if (!pcm || cur == (uintptr_t)pcm) {
        __atomic_store_n(&phono_primary_pcm, (uintptr_t)0, __ATOMIC_RELEASE);
        if (alsa_pcm_wait_dsp_idle())
            __atomic_store_n(&phono_primary_meta, UINT32_C(0), __ATOMIC_RELEASE);
    }
    pthread_mutex_unlock(&alsa_dac_write_mu);
}

/* Wait-free RT lookup for primary hardware DAC handle (zero retries, zero -EAGAIN). */
static int alsa_pcm_lookup_primary(const void *pcm, struct alsa_pcm_info *out) {
    if (!pcm || !out) return 0;
    if (__atomic_load_n(&phono_primary_pcm, __ATOMIC_ACQUIRE) != (uintptr_t)pcm) return 0;
    return alsa_meta_unpack(pcm, __atomic_load_n(&phono_primary_meta, __ATOMIC_ACQUIRE), out);
}

__attribute__((destructor)) static void phono_on_exit(void) {
    __atomic_store_n(&phono_exit_mute, 1, __ATOMIC_RELEASE);
}

typedef long (*alsa_writei_fn)(void *, const void *, unsigned long);
typedef int (*alsa_pcm_int_fn)(void *);

enum { ALSA_RECOV_SLOTS = 4, ALSA_RECOV_MAX_STREAK = 3 };
static struct {
    void *pcm;
    unsigned streak;
} alsa_recov_slots[ALSA_RECOV_SLOTS];

static unsigned alsa_recov_bump(void *pcm) {
    int empty = -1;
    for (int i = 0; i < ALSA_RECOV_SLOTS; i++) {
        void *p = __atomic_load_n(&alsa_recov_slots[i].pcm, __ATOMIC_RELAXED);
        if (p == pcm) return __atomic_add_fetch(&alsa_recov_slots[i].streak, 1u, __ATOMIC_RELAXED);
        if (!p && empty < 0) empty = i;
    }
    int slot = empty >= 0 ? empty : 0;
    __atomic_store_n(&alsa_recov_slots[slot].pcm, pcm, __ATOMIC_RELAXED);
    __atomic_store_n(&alsa_recov_slots[slot].streak, 1u, __ATOMIC_RELAXED);
    return 1u;
}

static void alsa_recov_reset(void *pcm) {
    for (int i = 0; i < ALSA_RECOV_SLOTS; i++) {
        if (__atomic_load_n(&alsa_recov_slots[i].pcm, __ATOMIC_RELAXED) == pcm) {
            __atomic_store_n(&alsa_recov_slots[i].streak, 0u, __ATOMIC_RELAXED);
            return;
        }
    }
}

// #336 S13: stock Engine's ALSA xrun_recovery (0x1655898) only handles -EPIPE
// and -ESTRPIPE. If a transient prepare failure leaves playback in SETUP (st == 1),
// snd_pcm_writei returns -EBADFD (-77) and stock spins silently until reboot.
// Recover SETUP with one non-blocking prepare + retry, capped at 3 consecutive
// recoveries without a normal healthy write so intentionally stopped streams
// (standby/shutdown/device switch) are never revived indefinitely.
// #235: count playback xruns (-EPIPE) and -EBADFD recoveries lock-free on the
// audio thread; lim_poll publishes the snapshot off-RT to alsa_xrun_path.
static uint64_t alsa_xrun_count;
static uint64_t alsa_ebadfd_count;
static const char *alsa_xrun_path = "/run/enginex/audio-xruns";
static int alsa_xrun_published;
static uint64_t alsa_xrun_pub_count, alsa_ebadfd_pub_count;
static uint32_t alsa_xrun_pub_rate;
static long long alsa_last_xrun_at;

__attribute__((unused)) static void alsa_xrun_reset_for_test(void) {
    __atomic_store_n(&alsa_xrun_count, 0, __ATOMIC_RELAXED);
    __atomic_store_n(&alsa_ebadfd_count, 0, __ATOMIC_RELAXED);
    alsa_xrun_published = 0;
    alsa_xrun_pub_count = 0;
    alsa_ebadfd_pub_count = 0;
    alsa_xrun_pub_rate = 0;
    alsa_last_xrun_at = 0;
}

static long alsa_writei_recover(void *pcm, const void *buffer, unsigned long size,
                                alsa_writei_fn real, alsa_pcm_int_fn get_state,
                                alsa_pcm_int_fn do_prepare) {
    long rc = real(pcm, buffer, size);
    if (rc > 0) {
        if (pcm) alsa_recov_reset(pcm);
        return rc;
    }
    if (rc == -EPIPE) {
        __atomic_fetch_add(&alsa_xrun_count, 1, __ATOMIC_RELAXED);
        return rc;
    }
    if (rc != -EBADFD || !pcm || !get_state || !do_prepare) return rc;
    if (get_state(pcm) != 1 /* SND_PCM_STATE_SETUP */) return rc;
    if (alsa_recov_bump(pcm) > ALSA_RECOV_MAX_STREAK) return rc;
    if (do_prepare(pcm) >= 0) {
        __atomic_fetch_add(&alsa_ebadfd_count, 1, __ATOMIC_RELAXED);
        long retry = real(pcm, buffer, size);
        if (retry == -EPIPE) __atomic_fetch_add(&alsa_xrun_count, 1, __ATOMIC_RELAXED);
        return retry;
    }
    return rc;
}

static long phono_writei_primary_owned(void *pcm, const void *buffer, unsigned long size,
                                       const struct alsa_pcm_info *info, int mode_a, int mode_b,
                                       int exit_mute, alsa_writei_fn real, alsa_pcm_int_fn get_state,
                                       alsa_pcm_int_fn do_prepare) {
    int fmt_ok = info->access_ok &&
                 info->channels == 4u &&
                 sc_phono_rate_supported(info->rate) &&
                 sc_phono_format_supported(info->format) &&
                 info->frame_bytes == 4u * sc_phono_format_bytes(info->format);
    if (!fmt_ok) {
        /* Fail-safe mute: never pass unattenuated Line audio if PHONO is armed on an
         * unexpected rate, channel count, access mode, or sample format. */
        if (info->frame_bytes == 0u || info->frame_bytes > sizeof phono_scratch)
            return -EINVAL;
        unsigned long max_chunk = (unsigned long)(sizeof phono_scratch / info->frame_bytes);
        if (max_chunk > SC_PHONO_MAX_SCRATCH_FRAMES) max_chunk = SC_PHONO_MAX_SCRATCH_FRAMES;
        unsigned long done = 0;
        while (done < size) {
            unsigned long chunk = size - done;
            if (chunk > max_chunk) chunk = max_chunk;
            size_t nbytes = (size_t)chunk * info->frame_bytes;
            if (info->format == SC_PHONO_FMT_S32_LE && (nbytes % 4u) == 0u) {
                int32_t *w = (int32_t *)(void *)phono_scratch;
                size_t words = nbytes / 4u;
                for (size_t i = 0; i < words; i++) w[i] = 1;
            } else {
                memset(phono_scratch, 0, nbytes);
            }
            long rc = alsa_writei_recover(pcm, phono_scratch, chunk, real, get_state, do_prepare);
            if (rc <= 0) return done > 0 ? (long)done : rc;
            done += (unsigned long)rc;
            if ((unsigned long)rc < chunk) return (long)done;
        }
        return (long)done;
    }

    unsigned long done = 0;
    while (done < size) {
        unsigned long chunk = size - done;
        if (chunk > SC_PHONO_MAX_SCRATCH_FRAMES) chunk = SC_PHONO_MAX_SCRATCH_FRAMES;
        const void *src_chunk = (const char *)buffer + (size_t)done * info->frame_bytes;
        struct sc_phono_state snap = phono_state;
        sc_phono_process_interleaved(&phono_state, src_chunk, phono_scratch, chunk,
                                     info->channels, info->format, info->rate,
                                     mode_a, mode_b, exit_mute);
        long rc = alsa_writei_recover(pcm, phono_scratch, chunk, real, get_state, do_prepare);
        if (rc <= 0) {
            phono_state = snap;
            return done > 0 ? (long)done : rc;
        }
        if ((unsigned long)rc < chunk) {
            phono_state = snap;
            sc_phono_process_interleaved(&phono_state, src_chunk, NULL, (unsigned long)rc,
                                         info->channels, info->format, info->rate,
                                         mode_a, mode_b, exit_mute);
            return (long)(done + (unsigned long)rc);
        }
        done += (unsigned long)rc;
    }
    return (long)done;
}

static long phono_writei_dispatch(void *pcm, const void *buffer, unsigned long size,
                                  alsa_writei_fn real, alsa_pcm_int_fn get_state,
                                  alsa_pcm_int_fn do_prepare) {
    /* phono_mode[0/1] is already gated on player_board() && hf_on(HF_DSP_GUARDS) && hf_on(HF_PHONO_OUT)
     * off-RT in phono_read_initial_settings() and lim_poll_once(), so never call hf_on() on the RT thread. */
    if (!buffer || !size || !__atomic_load_n(&phono_is_player, __ATOMIC_ACQUIRE))
        return alsa_writei_recover(pcm, buffer, size, real, get_state, do_prepare);

    /* Wait-free fast bypass for ALL non-primary handles (BT, UAC2, secondary HW):
     * 1 atomic load, zero retries, zero -EAGAIN, never touches phono_state or phono_scratch. */
    if (!pcm || __atomic_load_n(&phono_primary_pcm, __ATOMIC_ACQUIRE) != (uintptr_t)pcm)
        return alsa_writei_recover(pcm, buffer, size, real, get_state, do_prepare);

    /* Acquire exclusive DSP-state ownership lock-free before touching phono_state/phono_scratch. */
    int expected = 0;
    if (!__atomic_compare_exchange_n(&phono_dsp_in_use, &expected, 1, 0,
                                     __ATOMIC_ACQUIRE, __ATOMIC_RELAXED))
        return -EAGAIN;

    /* Re-verify primary ownership and metadata AFTER acquiring phono_dsp_in_use. */
    struct alsa_pcm_info info;
    if (!alsa_pcm_lookup_primary(pcm, &info) || !info.is_playback) {
        __atomic_store_n(&phono_dsp_in_use, 0, __ATOMIC_RELEASE);
        return alsa_writei_recover(pcm, buffer, size, real, get_state, do_prepare);
    }

    int mode_a = __atomic_load_n(&phono_mode[0], __ATOMIC_ACQUIRE);
    int mode_b = __atomic_load_n(&phono_mode[1], __ATOMIC_ACQUIRE);
    int exit_mute = __atomic_load_n(&phono_exit_mute, __ATOMIC_ACQUIRE);
    if (sc_phono_is_bypassed(&phono_state, mode_a, mode_b, exit_mute)) {
        __atomic_store_n(&phono_dsp_in_use, 0, __ATOMIC_RELEASE);
        return alsa_writei_recover(pcm, buffer, size, real, get_state, do_prepare);
    }

    long rc = phono_writei_primary_owned(pcm, buffer, size, &info, mode_a, mode_b, exit_mute,
                                         real, get_state, do_prepare);
    __atomic_store_n(&phono_dsp_in_use, 0, __ATOMIC_RELEASE);
    return rc;
}

HF_INTERPOSE(HF_DSP_GUARDS)
int snd_pcm_hw_params(void *pcm, void *params) {
    int (*real)(void *, void *) = next_symbol(&alsa_hw_cache, "snd_pcm_hw_params");
    if (!real) return -ENOSYS;
    int rc = real(pcm, params);
    if (rc >= 0 && is_engine() && hf_on(HF_DSP_GUARDS)) {
        if (pcm) alsa_recov_reset(pcm);
        // Pre-resolve playback recovery & format query symbols off the RT audio write thread.
        (void)next_symbol(&alsa_writei_cache, "snd_pcm_writei");
        (void)next_symbol(&alsa_state_cache, "snd_pcm_state");
        (void)next_symbol(&alsa_prepare_cache, "snd_pcm_prepare");
        (void)next_symbol(&alsa_close_cache, "snd_pcm_close");
        int (*get_rate)(const void *, unsigned *, int *) = next_symbol_ver(&alsa_hw_rate_cache, "snd_pcm_hw_params_get_rate", "ALSA_0.9.0rc4");
        int (*get_fmt)(const void *, int *) = next_symbol_ver(&alsa_hw_fmt_cache, "snd_pcm_hw_params_get_format", "ALSA_0.9.0rc4");
        int (*get_ch)(const void *, unsigned *) = next_symbol_ver(&alsa_hw_ch_cache, "snd_pcm_hw_params_get_channels", "ALSA_0.9.0rc4");
        int (*get_access)(const void *, int *) = next_symbol_ver(&alsa_hw_access_cache, "snd_pcm_hw_params_get_access", "ALSA_0.9.0rc4");
        int (*stream)(void *) = next_symbol(&alsa_stream_cache, "snd_pcm_stream");
        const char *(*pcm_name)(void *) = next_symbol(&alsa_name_cache, "snd_pcm_name");
        int (*fmt_width)(int) = next_symbol(&alsa_fmt_width_cache, "snd_pcm_format_physical_width");
        unsigned rate = 0, ch = 0;
        int direction = 0, fmt = -1, access_mode = -1;
        int is_pb = (stream && pcm && stream(pcm) == 0) ? 1 : 0;
        const char *name = (pcm_name && pcm) ? pcm_name(pcm) : NULL;
        if (get_rate && get_rate(params, &rate, &direction) < 0) rate = 0;
        if (is_pb && alsa_pcm_is_dac_name(name) && rate)
            __atomic_store_n(&master_rate, sc_dsp_rate_from_output(rate, player_board()), __ATOMIC_RELEASE);
        if (get_fmt && get_fmt(params, &fmt) < 0) fmt = -1;
        if (get_ch && get_ch(params, &ch) < 0) ch = 0;
        if (get_access && get_access(params, &access_mode) < 0) access_mode = -1;
        int w = (fmt >= 0 && fmt_width) ? fmt_width(fmt) : 0;
        alsa_pcm_record_dac(pcm, name, rate, ch, fmt, w > 0 ? (unsigned)w : 0u, access_mode, is_pb);
    }
    return rc;
}

HF_INTERPOSE(HF_DSP_GUARDS)
int snd_pcm_close(void *pcm) {
    int (*real)(void *) = (int (*)(void *))__atomic_load_n(&alsa_close_cache, __ATOMIC_ACQUIRE);
    if (!real) real = next_symbol(&alsa_close_cache, "snd_pcm_close");
    if (pcm && is_engine() && hf_on(HF_DSP_GUARDS)) {
        alsa_pcm_forget(pcm);
        alsa_recov_reset(pcm);
    }
    return real ? real(pcm) : -ENOSYS;
}

HF_INTERPOSE(HF_DSP_GUARDS)
long snd_pcm_writei(void *pcm, const void *buffer, unsigned long size) {
    alsa_writei_fn real = (alsa_writei_fn)__atomic_load_n(&alsa_writei_cache, __ATOMIC_ACQUIRE);
    if (!real) real = (alsa_writei_fn)next_symbol(&alsa_writei_cache, "snd_pcm_writei");
    if (!real) return -ENOSYS;
    if (!is_engine() || !hf_on(HF_DSP_GUARDS)) return real(pcm, buffer, size);
    alsa_pcm_int_fn get_state = (alsa_pcm_int_fn)__atomic_load_n(&alsa_state_cache, __ATOMIC_ACQUIRE);
    alsa_pcm_int_fn do_prepare = (alsa_pcm_int_fn)__atomic_load_n(&alsa_prepare_cache, __ATOMIC_ACQUIRE);
    return phono_writei_dispatch(pcm, buffer, size, real, get_state, do_prepare);
}

HF_INTERPOSE(HF_ALSA_TIMESTAMP)
int snd_pcm_sw_params_set_tstamp_type(void *pcm, void *params, int type) {
    int (*real)(void *, void *, int) = next_symbol(&alsa_tstamp_set_cache, "snd_pcm_sw_params_set_tstamp_type");
    if (!real) return -ENOSYS;
    // Engine already requests RAW in ALSADevice; never change an explicit monotonic clock.
    if (is_engine() && type == 0 && hf_on(HF_ALSA_TIMESTAMP)) type = 2; // GETTIMEOFDAY -> MONOTONIC_RAW
    return real(pcm, params, type);
}

HF_INTERPOSE(HF_ALSA_TIMESTAMP)
int snd_pcm_sw_params(void *pcm, void *params) {
    int (*real)(void *, void *) = next_symbol(&alsa_sw_cache, "snd_pcm_sw_params");
    if (!real) return -ENOSYS;
    if (is_engine() && hf_on(HF_ALSA_TIMESTAMP)) {
        int (*get)(const void *, int *) = next_symbol(&alsa_tstamp_get_cache, "snd_pcm_sw_params_get_tstamp_type");
        int type;
        if (get && !get(params, &type) && type == 0) {
            int rc = snd_pcm_sw_params_set_tstamp_type(pcm, params, 2);
            if (rc < 0) return rc;
        }
    }
    return real(pcm, params);
}

// #336 S8: protect stock Engine's FFmpeg 4.4.3 FLAC parser and single-call
// avcodec_decode_audio4 loop against false-sync "Junk frame" splits and the
// compat_decode partial-decode -> AVERROR_BUG silence deadlock.
struct engine_build;
static const struct engine_build *build;
static void *av_parser_init_cache, *av_decode_audio4_cache, *av_flush_buffers_cache;
static void *av_codec_close_cache, *av_codec_free_ctx_cache, *av_codec_ver_cache;

// Guard hardcoded FFmpeg 4.4.x (libavcodec.so.58) AVCodecContext/AVPacket
// struct offsets: fall through cleanly if a future Engine links ABI 59+.
static int avcodec_abi58_ok(void) {
    static int cached; /* 0 = unchecked, 1 = ABI 58, -1 = unsupported */
    int st = __atomic_load_n(&cached, __ATOMIC_ACQUIRE);
    if (st) return st > 0;
    unsigned (*ver)(void) = (unsigned (*)(void))next_symbol(&av_codec_ver_cache, "avcodec_version");
    int ok = (ver && (ver() >> 16) == 58u) ? 1 : -1;
    __atomic_store_n(&cached, ok, __ATOMIC_RELEASE);
    return ok > 0;
}

HF_INTERPOSE(HF_DSP_GUARDS)
void *av_parser_init(int codec_id) {
    void *(*real)(int) = next_symbol(&av_parser_init_cache, "av_parser_init");
    if (!real) return NULL;
    void *ctx = real(codec_id);
    if (ctx && codec_id == FG_AV_CODEC_ID_FLAC && build && is_engine() &&
        hf_on(HF_DSP_GUARDS) && avcodec_abi58_ok())
        fg_wrap_flac_parser(ctx);
    return ctx;
}

HF_INTERPOSE(HF_DSP_GUARDS)
int avcodec_decode_audio4(void *avctx, void *frame, int *got_frame, const void *pkt) {
    fg_decode_audio4_fn real = (fg_decode_audio4_fn)next_symbol(&av_decode_audio4_cache, "avcodec_decode_audio4");
    if (!real) return -ENOSYS;
    if (!build || !is_engine() || !hf_on(HF_DSP_GUARDS) || !avcodec_abi58_ok())
        return real(avctx, frame, got_frame, pkt);
    fg_flush_buffers_fn flush = (fg_flush_buffers_fn)next_symbol(&av_flush_buffers_cache, "avcodec_flush_buffers");
    return fg_decode_audio4_guarded(avctx, frame, got_frame, pkt, real, flush);
}

HF_INTERPOSE(HF_DSP_GUARDS)
int avcodec_close(void *avctx) {
    int (*real)(void *) = next_symbol(&av_codec_close_cache, "avcodec_close");
    if (!real) return -ENOSYS;
    fg_dec_forget(avctx);
    return real(avctx);
}

HF_INTERPOSE(HF_DSP_GUARDS)
void avcodec_free_context(void **avctx) {
    void (*real)(void **) = next_symbol(&av_codec_free_ctx_cache, "avcodec_free_context");
    if (!real) return;
    if (avctx && *avctx) fg_dec_forget(*avctx);
    se_free_context(avctx, (void *)real); /* #197: forgets Engine's stems encoder (stems_encode.h), then frees */
}

// #58: the toggle is master_limiter=1 in settings.conf, polled once a second
// off the audio thread; the limiter itself runs in hook_master_output.
static int lim_enabled, gain_enabled; // gain_enabled: #64 auto_gain=1
static int bt_out_pair;               // bt_out=: output pair sent to Bluetooth (default 0, the first)
static unsigned pfx_time_ms;          // #162: zero OFF, otherwise 10..4000
static const char *four_deck_settings = UI_ROOT "/settings.conf";

static void phono_read_initial_settings(void) {
    int is_p = player_board();
    __atomic_store_n(&phono_is_player, is_p, __ATOMIC_RELEASE);
    int pa = SC_PHONO_LINE, pb = SC_PHONO_LINE;
    if (is_p && hf_on(HF_DSP_GUARDS) && hf_on(HF_PHONO_OUT)) {
        FILE *f = fopen(four_deck_settings, "r");
        if (f) {
            char line[128];
            while (fgets(line, sizeof line, f)) {
                if (!strncmp(line, "phono_a=", 8)) pa = sc_phono_parse_mode(line + 8);
                else if (!strncmp(line, "phono_b=", 8)) pb = sc_phono_parse_mode(line + 8);
            }
            fclose(f);
        }
    }
    sc_phono_arm_startup(&phono_state, 0, pa);
    sc_phono_arm_startup(&phono_state, 1, pb);
    __atomic_store_n(&phono_mode[0], pa, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], pb, __ATOMIC_RELEASE);
}

// Pad LED Brightness: Engine sends every controller LED through snd_seq_event_output_direct
// (RGB LEDs as 14/15-byte SysEx, single-colour keys as NoteOn). Scale the RGB SysEx PWM bytes
// there, after Engine's own gamma, and replay the cached raw SysEx events when led_brightness=
// changes. Single-colour keys only have two lit hardware states in the panel MCU (velocity 1 =
// available/inactive dim, >=2 = active on, 0 = off), so NoteOn/NoteOff pass straight through the
// stock path to keep Off (0), Dim (1) and On (127) distinguishable.
#define SEQ_EV_SIZE 28 // sizeof(snd_seq_event_t) on armhf and aarch64 (ext is packed)
#define SEQ_SYSEX 130
struct sc_seq_ext { uint32_t len; void *ptr; } __attribute__((packed)); // ALSA's snd_seq_ev_ext_t, at event+16

static int led_pct = 100;
static pthread_mutex_t led_mu = PTHREAD_MUTEX_INITIALIZER;
static struct led_slot { uchar len; uchar raw[15]; uchar ev[SEQ_EV_SIZE]; void *handle; } led_slots[16][128];
static void *seq_direct_cache;
// A snd_seq_t is not thread-safe and Engine's own sends do not take led_mu, so the cached LEDs are
// resent on Engine's thread, inside its next snd_seq_event_output_direct on the same handle, never
// from the poll thread (BH-O55-4). led_gen counts brightness changes; each handle remembers the last
// one it replayed.
static unsigned led_gen;
static struct { void *handle; unsigned gen; } led_seen[8];

// RGB LED SysEx? On match fills ch/idx and the offset of the 3 RGB bytes. Screen SysEx (0B/7C) never matches.
static int led_sysex(const uchar *b, uint32_t len, int *ch, int *idx, int *rgb) {
    if (len == 14 && b[0] == 0xF0 && b[1] == 0x00 && b[2] == 0x02 && b[3] == 0x0B && b[6] == 0x03 &&
        b[7] == 0x00 && b[8] == 0x04 && b[13] == 0xF7) {
        *ch = 0; *idx = b[9] & 0x7f; *rgb = 10;
        return 1;
    }
    if (len == 15 && b[0] == 0xF0 && b[1] == 0x00 && ((b[2] == 0x02 && b[3] == 0x0B) || (b[2] == 0x00 && b[3] == 0x17)) &&
        b[6] == 0x03 && b[7] == 0x00 && b[8] == 0x05 && b[14] == 0xF7) {
        *ch = b[9] & 0x0f; *idx = b[10] & 0x7f; *rgb = 11;
        return 1;
    }
    return 0;
}

// Engine already applied gamma 3.5: an unpressed lit hot cue or Layer arrives as m=16 (Qt.darker 1.6..1.8),
// a platter ring, selected mode key or pressed pad as m=127, an unselected mode key or dim pad as m=1..3.
// Scale the triple as a unit so the hue survives, 0 stays off, dim/unselected (m=1..3) stays 1 (never 0),
// and active (m>=4) stays >=2 so Off (0), Dim (1), unpressed lit (2..16) and full (4..127) remain distinct.
static void led_scaled_sysex(const uchar *raw, uint32_t len, int rgb, int pct, uchar *out) {
    memcpy(out, raw, len);
    if (pct >= 100) return;
    unsigned m = raw[rgb] > raw[rgb + 1] ? raw[rgb] : raw[rgb + 1];
    if (raw[rgb + 2] > m) m = raw[rgb + 2];
    if (m == 0) return;
    // Five visibly distinct steps 100/80/60/40/20 %: m=127 -> 127/64/28/12/4, m=16 -> 16/12/8/5/2,
    // dim/unselected (m=1..3) -> m/1/1/1/1 (never 0); active (m>=4) stays >=2.
    static const unsigned p127[4] = {64, 28, 12, 4}, p16[4] = {12, 8, 5, 2};
    int t = pct >= 75 ? 0 : pct >= 55 ? 1 : pct >= 35 ? 2 : 3;
    unsigned target;
    if (m <= 3) {
        target = 1;
    } else {
        if (m <= 16) target = 2 + ((p16[t] - 2) * (m - 4) + 6) / 12;
        else target = p16[t] + ((p127[t] - p16[t]) * (m - 16) + 55) / 111;
        if (target < 2) target = 2;
        if (target >= m) target = m - 1;
    }
    for (int i = 0; i < 3; i++) {
        unsigned c = raw[rgb + i] & 0x7f;
        unsigned s = target ? (c * target + m / 2) / m : 0;
        out[rgb + i] = (uchar)(target && c && !s ? 1 : s > 127 ? 127 : s);
    }
}

// Caller holds led_mu, on Engine's thread: resend handle's cached RGB LEDs at the current level.
static void led_replay_locked(int (*real)(void *, void *), void *handle, int pct) {
    for (int c = 0; c < 16; c++)
        for (int i = 0; i < 128; i++) {
            struct led_slot *s = &led_slots[c][i];
            int ch, idx, rgb;
            if (!s->len || s->handle != handle || !led_sysex(s->raw, s->len, &ch, &idx, &rgb)) continue;
            uchar scaled[16], copy[SEQ_EV_SIZE] __attribute__((aligned(8)));
            struct sc_seq_ext ext = {s->len, scaled};
            led_scaled_sysex(s->raw, s->len, rgb, pct, scaled);
            memcpy(copy, s->ev, SEQ_EV_SIZE);
            memcpy(copy + 16, &ext, sizeof ext);
            real(handle, copy);
        }
}

// A brightness change this handle has not replayed yet: replay it now, before Engine's own event.
static void led_catch_up(int (*real)(void *, void *), void *handle) {
    unsigned gen = __atomic_load_n(&led_gen, __ATOMIC_ACQUIRE);
    if (!gen) return;
    pthread_mutex_lock(&led_mu);
    int k = 0, free_k = -1;
    for (; k < 8 && led_seen[k].handle != handle; k++)
        if (!led_seen[k].handle && free_k < 0) free_k = k;
    if (k == 8) k = free_k;
    if (k >= 0 && led_seen[k].gen != gen) {
        led_seen[k].handle = handle;
        led_seen[k].gen = gen;
        led_replay_locked(real, handle, __atomic_load_n(&led_pct, __ATOMIC_RELAXED));
    }
    pthread_mutex_unlock(&led_mu);
}

HF_INTERPOSE(HF_UI_PACKS)
int snd_seq_event_output_direct(void *handle, void *ev) {
    int (*real)(void *, void *) = next_symbol(&seq_direct_cache, "snd_seq_event_output_direct");
    if (!real) return -ENOSYS;
    if (!ev || !is_engine() || !hf_on(HF_UI_PACKS)) return real(handle, ev);
    led_catch_up(real, handle);
    uchar *e = ev;
    if (e[0] == SEQ_SYSEX && (e[1] & 0x0c) == 0x04) {
        struct sc_seq_ext ext;
        memcpy(&ext, e + 16, sizeof ext);
        int ch, idx, rgb;
        if (ext.ptr && led_sysex(ext.ptr, ext.len, &ch, &idx, &rgb)) {
            uchar scaled[16], copy[SEQ_EV_SIZE] __attribute__((aligned(8)));
            struct led_slot *slot = &led_slots[ch][idx];
            pthread_mutex_lock(&led_mu); // also serialises with the replay on the poll thread
            slot->len = (uchar)ext.len;
            memcpy(slot->raw, ext.ptr, ext.len);
            memcpy(slot->ev, e, SEQ_EV_SIZE);
            slot->handle = handle;
            int pct = __atomic_load_n(&led_pct, __ATOMIC_RELAXED);
            led_scaled_sysex(slot->raw, ext.len, rgb, pct, scaled);
            memcpy(copy, e, SEQ_EV_SIZE);
            ext.ptr = scaled;
            memcpy(copy + 16, &ext, sizeof ext);
            int rc = real(handle, copy);
            pthread_mutex_unlock(&led_mu);
            return rc;
        }
    }
    return real(handle, ev);
}

// led_brightness= changed (poll thread): publish the level; Engine's thread resends the cached RGB
// SysEx LEDs with its next controller event on each handle (led_catch_up), so the deck dims or
// brightens without this thread ever writing to Engine's sequencer handle. On a deck with no other
// LED activity that next event is the resend the controller QML starts when the UI pack tells it the
// new level (/GUI/Scripted/EngineXPadBrightness, #325). The pack publishes it 200 ms after the
// change, so this 80 ms poll holds the level first: a resend that beat it would go out at the old level.
static void led_replay(int pct) {
    pthread_mutex_lock(&led_mu);
    __atomic_store_n(&led_pct, pct, __ATOMIC_RELAXED);
    __atomic_store_n(&led_gen, led_gen + 1 ? led_gen + 1 : 1, __ATOMIC_RELEASE);
    pthread_mutex_unlock(&led_mu);
}

A32_ONLY static int fx_selector_supported;

static int ready_write(const char *path, const char *body) {
    char tmp[PATH_MAX];
    int n = snprintf(tmp, sizeof tmp, "%s.tmp", path);
    if (n < 0 || (size_t)n >= sizeof tmp) return 0;
    FILE *f = fopen(tmp, "w");
    if (!f) return 0;
    int ok = fputs(body, f) >= 0;
    if (fclose(f)) ok = 0;
    /* Go validates the marker body: never expose a truncated heartbeat. */
    if (ok && !rename(tmp, path)) return 1;
    unlink(tmp);
    return 0;
}

static uint64_t mono_ms_now(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) return 0;
    return (uint64_t)ts.tv_sec * 1000ULL + (uint64_t)(ts.tv_nsec / 1000000L);
}

static int ready_touch(const char *path, const char *body, int *written, char *last_path, size_t last_cap) {
    if (!path || !path[0]) return 0;
    if (*written && last_path && !strcmp(last_path, path) && utimensat(AT_FDCWD, path, NULL, 0) == 0)
        return 1;
    if (!ready_write(path, body)) {
        *written = 0;
        return 0;
    }
    *written = 1;
    if (last_path && last_cap) snprintf(last_path, last_cap, "%s", path);
    return 1;
}

#if !defined(__aarch64__)
/* Verified Config.audio.fx: JC11 hasDJFx=true; JP07 has neither selector flag.
 * Other products/builds require their own Config/ABI verification. */
static int px_selector_capable(const char *version, const char *product) {
    return !strcmp(version, "5.4.0") && !strcmp(product, "JC11");
}
static int px_write_ready(const char *path) { return ready_write(path, "armhf-px-v2 JC11\n"); }
#endif

/* Color FX on each channel's own filter knob (all-in-ones on 5.3.0, 5.3.0-sclive4, and 5.3.0-az04).
 * Engine has one SweepFxControl per mixer channel; its setValue (5.3.0 0xd8ba3c, sclive4 0xd9619c,
 * az04 0xe5f04c) stores the knob (0..1, centre 0.5) and drives the two ChannelSweepFx audio nodes
 * (armhf +0x38/+0x3c, az04 +0x60/+0x68: channel strip slot 8 pre-fader and slot 12 post-fader/
 * post-crossfader), whose process is 5.3.0 0xec127c, sclive4 0xecdbd4, az04 0xf868c0. With a style
 * picked and the knob outside stock's centre band, both nodes skip stock and the active node plays
 * the style (primary +0x38/+0x60 for Spiral/Pitch Echo/Slip Roll and post-fader +0x3c/+0x68 for
 * Dub Echo/Space when present, falling back to primary when absent, so tails ring out naturally when
 * dropping a channel fader without touching the master bus). Inside the band, or style Off, stock runs
 * untouched, pre-copying input to output on claimed spare nodes when out != in so inactive stock
 * nodes and post-fader ring-down never inherit an unwritten output buffer.
 *
 * How the knob reaches the hook: SweepFxStateMapAdaptor's Value observer and setType call setValue
 * through a guarded direct call (speculative devirtualization against vtable slot 4 of
 * SweepFxControl), so a jump written over setValue's prologue is never reached on the property path:
 * that was the 5.3.0.5 bug, the knob played the stock filter whatever style was picked.
 * install_cfx_scope therefore writes both the prologue jump (direct callers) and slot 4 itself
 * (5.3.0 0x2b1e488, sclive4 0x2b9e0b0, az04 0x2cba338, inside RELRO: mprotect, store, mprotect back),
 * so the guard misses and the call goes through the slot to hook_cfx_value. Either entry then runs
 * stock's setValue once, after the hook has noted the knob.
 *
 * Cost: audio thread untouched (hook_cfx_process is the same code with or without the slot patch);
 * browsing none; insert none; control thread one extra indirect call per knob or type event
 * (one hook entry and one stock execution per channel per event, counted in the FX sandbox).
 * Why no lighter way: Engine has no per-channel Color FX style and no setting that plays one;
 * QML only changes what the screen shows, not what ChannelSweepFx does on the audio thread; reading
 * the knob from the audio thread instead needs a link from the audio node back to its control that
 * has not been found in the binary, so intercepting setValue is the smallest site that sees every
 * knob and type event. */
#define CFX_READY "/run/enginex-colorfx.ready"
static const char *cfx_ready_path = CFX_READY;
enum { CFX_CHANNELS = 4 };
enum {
    CFX_TYPE_UNKNOWN = 0, /* synthetic unit-test control with NULL/empty std::string */
    CFX_TYPE_NONE    = 1, /* "None" (Sweep FX bypassed) */
    CFX_TYPE_FILTER  = 2, /* "Filter" / "Filter Roll" */
    CFX_TYPE_WASH    = 3, /* "Wash" / "Reverb" */
    CFX_TYPE_ECHO    = 4, /* "Dub Echo" */
    CFX_TYPE_NOISE   = 5, /* "Noise" */
};
enum {
    CFX_SLOT_ECHO   = 0, /* default: only ECHO ("Dub Echo") plays Color FX Style; FILTER/NOISE/WASH stay stock */
    CFX_SLOT_WASH   = 1,
    CFX_SLOT_NOISE  = 2,
    CFX_SLOT_FILTER = 3,
    CFX_SLOT_ALL    = 4,
};
static int cfx_installed, cfx_style, cfx_slot; /* cfx_style: pioneer_fx=, cfx_slot: color_fx_slot= */
static void *cfx_value_original, *cfx_process_original;
static struct cfx_channel {
    void *node, *spare;    /* ChannelSweepFx pair: armhf +0x38/+0x3c, az04 +0x60/+0x68 (pre/post fader) */
    int dsp_post;          /* audio thread only: 1 while dsp is active on spare (post-fader slot 12) */
    float dsp_time;        /* audio thread only: last active knob position [0..1] for Dub Echo / Space ring-down */
    struct sc_pfx_instance dsp;
} cfx_channels[CFX_CHANNELS];
/* Each channel's knob (float bits), written by setValue's thread. It starts at centre (0.5f): hook_cfx_value claims
 * a channel with a CAS on node and stores the knob after it, so a node the audio thread sees claimed for the first
 * time must read centre, which is stock, never full wet. Kept out of cfx_channels on purpose: one non-zero
 * initialiser there would move that whole array, delay banks included, from .bss into the file (+16 MB per .so). */
static unsigned cfx_knobs[CFX_CHANNELS] = {[0 ... CFX_CHANNELS - 1] = 0x3f000000u};
static unsigned cfx_types[CFX_CHANNELS]; /* per-channel active SweepFxControl type (CFX_TYPE_*) */
typedef void (*cfx_value_fn)(void *, float);
typedef void (*cfx_process_fn)(void *, int, float **, int, float **, int, void *, void *);

/* Stock Filter and Dub Echo treat 0.495..0.505 as centre (5.3.0 literals 0xe95ba0/0xe95ba8, az04 0x2cf4568). */
static float cfx_amount(float v) {
    float a = v > 0.505f ? (v - 0.505f) / 0.495f : (v < 0.495f ? (0.495f - v) / 0.495f : 0.0f);
    return a > 1.0f ? 1.0f : a;
}
static int cfx_is_post(int style) { return style == SC_PFX_DUB_ECHO || style == SC_PFX_SPACE; }
static int cfx_uses_knob_time(int style) { return style == SC_PFX_DUB_ECHO || style == SC_PFX_SPACE || style == SC_PFX_FILTER; }
static int cfx_parse_slot(const char *s) {
    if (!s) return CFX_SLOT_ECHO;
    while (*s == ' ' || *s == '\t') ++s;
    size_t n = strcspn(s, " \t\r\n");
    if (n == 4 && !memcmp(s, "wash", 4)) return CFX_SLOT_WASH;
    if (n == 5 && !memcmp(s, "noise", 5)) return CFX_SLOT_NOISE;
    if (n == 6 && !memcmp(s, "filter", 6)) return CFX_SLOT_FILTER;
    if (n == 3 && !memcmp(s, "all", 3)) return CFX_SLOT_ALL;
    return CFX_SLOT_ECHO;
}
/* SweepFxControl stores its active effect name as a libstdc++ std::string at +0x20/+0x24 (armhf)
 * or +0x40/+0x48 (aarch64), updated in SweepFxControl::setType before calling vtable slot 4
 * (setValue -> hook_cfx_value). Verified across 5.3.0, 5.3.0-sclive4, and 5.3.0-az04. */
static int cfx_parse_control_type(const void *control) {
#if defined(__aarch64__)
    const char *p = *(const char *const *)((const char *)control + 0x40);
    size_t n = *(const size_t *)((const char *)control + 0x48);
#else
    const char *p = *(const char *const *)((const char *)control + 0x20);
    size_t n = *(const uint32_t *)((const char *)control + 0x24);
#endif
    if (!p || n == 0 || n > 32) return CFX_TYPE_UNKNOWN;
    if (n == 4 && !memcmp(p, "None", 4)) return CFX_TYPE_NONE;
    if (n == 8 && !memcmp(p, "Dub Echo", 8)) return CFX_TYPE_ECHO;
    if ((n == 6 && !memcmp(p, "Filter", 6)) || (n == 11 && !memcmp(p, "Filter Roll", 11))) return CFX_TYPE_FILTER;
    if ((n == 4 && !memcmp(p, "Wash", 4)) || (n == 6 && !memcmp(p, "Reverb", 6))) return CFX_TYPE_WASH;
    if (n == 5 && !memcmp(p, "Noise", 5)) return CFX_TYPE_NOISE;
    return CFX_TYPE_NONE;
}
static int cfx_slot_matches(int slot, int type) {
    if (type == CFX_TYPE_NONE) return 0;
    if (type == CFX_TYPE_UNKNOWN) return 1;
    switch (slot) {
        case CFX_SLOT_ECHO:   return type == CFX_TYPE_ECHO;
        case CFX_SLOT_WASH:   return type == CFX_TYPE_WASH;
        case CFX_SLOT_NOISE:  return type == CFX_TYPE_NOISE;
        case CFX_SLOT_FILTER: return type == CFX_TYPE_FILTER;
        case CFX_SLOT_ALL:    return 1;
        default:              return type == CFX_TYPE_ECHO;
    }
}
static void hook_cfx_value(void *control, float v) {
#if defined(__aarch64__)
    void *node = *(void **)((char *)control + 0x60), *spare = *(void **)((char *)control + 0x68);
#else
    void *node = *(void **)((char *)control + 0x38), *spare = *(void **)((char *)control + 0x3c);
#endif
    unsigned bits;
    memcpy(&bits, &v, sizeof bits);
    int type = cfx_parse_control_type(control);
    // shortcut: CFX_CHANNELS slots, claimed on a channel's first knob move; a fifth channel stays stock.
    for (unsigned i = 0; node && i < CFX_CHANNELS; ++i) {
        struct cfx_channel *c = &cfx_channels[i];
        void *expected = NULL;
        if (__atomic_load_n(&c->node, __ATOMIC_ACQUIRE) != node &&
            !__atomic_compare_exchange_n(&c->node, &expected, node, 0, __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) continue;
        __atomic_store_n(&c->spare, spare, __ATOMIC_RELEASE);
        __atomic_store_n(&cfx_types[i], (unsigned)type, __ATOMIC_RELEASE);
        __atomic_store_n(&cfx_knobs[i], bits, __ATOMIC_RELEASE);
        break;
    }
    ((cfx_value_fn)cfx_value_original)(control, v);
}
/* Audio thread. No lock, allocation or I/O; banks are cleared by the poll worker. */
static void hook_cfx_process(void *node, int ins, float **in, int outs, float **out, int frames, void *a, void *b) {
    struct cfx_channel *c = NULL;
    unsigned ci = 0;
    int main = 0;
    for (unsigned i = 0; node && i < CFX_CHANNELS && !c; ++i) {
        if (__atomic_load_n(&cfx_channels[i].node, __ATOMIC_ACQUIRE) == node) c = &cfx_channels[i], ci = i, main = 1;
        else if (__atomic_load_n(&cfx_channels[i].spare, __ATOMIC_ACQUIRE) == node) c = &cfx_channels[i], ci = i;
    }
    int style = __atomic_load_n(&cfx_style, __ATOMIC_RELAXED);
    int slot = __atomic_load_n(&cfx_slot, __ATOMIC_RELAXED);
    int stereo = c && ins == 2 && outs == 2 && in && out && in[0] && in[1] && out[0] && out[1] && frames > 0;
    float v = 0.5f, amount = 0.0f;
    int type = CFX_TYPE_NONE;
    if (stereo) {
        unsigned bits = __atomic_load_n(&cfx_knobs[ci], __ATOMIC_ACQUIRE);
        type = (int)__atomic_load_n(&cfx_types[ci], __ATOMIC_ACQUIRE);
        memcpy(&v, &bits, sizeof v);
        amount = cfx_amount(v);
    }
    if (!style || amount == 0.0f || !cfx_slot_matches(slot, type)) {
        if (stereo && !main) {
            for (unsigned ch = 0; ch < 2; ++ch)
                if (out[ch] != in[ch]) memmove(out[ch], in[ch], (size_t)frames * sizeof(float));
        }
        ((cfx_process_fn)cfx_process_original)(node, ins, in, outs, out, frames, a, b);
        int post_owner = c && c->dsp_post && __atomic_load_n(&c->spare, __ATOMIC_ACQUIRE) != NULL;
        int owner = c && (post_owner ? !main : main);
        if (stereo && owner && c->dsp.current) {
            if (!post_owner) c->dsp_post = 0;
            // Let the style ring down over stock's own output, then hand the bank back.
            int rmode = c->dsp.mode ? c->dsp.mode : style;
            float rtime = cfx_uses_knob_time(rmode) ? c->dsp_time : 0.5f;
            (void)sc_pfx_process(&c->dsp, out[0], out[1], (unsigned)frames, rmode, rtime, 0.5f, 0.0f);
            if (c->dsp.wet == 0.0f && !c->dsp.fade) {
                sc_pfx_instance_reset(&c->dsp);
                c->dsp_post = 0;
                c->dsp_time = 0.5f;
            }
        }
        return;
    }
    int want_post = cfx_is_post(style) && __atomic_load_n(&c->spare, __ATOMIC_ACQUIRE) != NULL;
    for (unsigned ch = 0; ch < 2; ++ch)
        if (out[ch] != in[ch]) memmove(out[ch], in[ch], (size_t)frames * sizeof(float));
    if (want_post ? main : !main) return;
    c->dsp_post = want_post;
    float time = cfx_uses_knob_time(style) ? sc_pfx_unit(v) : 0.5f;
    float wet = (style == SC_PFX_FILTER) ? (amount < 0.08f ? amount * (1.0f / 0.08f) : 1.0f) : amount;
    c->dsp_time = time;
    (void)sc_pfx_process(&c->dsp, out[0], out[1], (unsigned)frames, style, time, 0.5f, wet);
}

/* Ordinary worker only: clears the Color FX banks and publishes the marker the UI pack and
 * pkg/webui check before they show Color FX Style. Delay banks in .bss stay unfaulted until
 * a Color FX style is actually enabled. */
static int cfx_ever_armed;
static struct { int written; uint64_t hb_ms; char path[PATH_MAX]; } cfx_ready_state;

static int cfx_any_dirty(void) {
    if (!cfx_installed || !cfx_ever_armed) return 0;
    for (unsigned i = 0; i < CFX_CHANNELS; ++i)
        for (unsigned b = 0; b < 2; ++b)
            if (__atomic_load_n(&cfx_channels[i].dsp.bank_state[b], __ATOMIC_RELAXED) == SC_PFX_DIRTY)
                return 1;
    return 0;
}

static void cfx_poll(void) {
    if (!cfx_installed) return;
    int style = __atomic_load_n(&cfx_style, __ATOMIC_ACQUIRE);
    if (cfx_ever_armed || style != SC_PFX_OFF) {
        cfx_ever_armed = 1;
        for (unsigned i = 0; i < CFX_CHANNELS; ++i) sc_pfx_instance_prepare(&cfx_channels[i].dsp);
    }
    uint64_t now_ms = mono_ms_now();
    if (!cfx_ready_state.written || strcmp(cfx_ready_state.path, cfx_ready_path) != 0 ||
        now_ms - cfx_ready_state.hb_ms >= 850ULL) {
        if (ready_touch(cfx_ready_path, "armhf-cfx-v1\n", &cfx_ready_state.written,
                        cfx_ready_state.path, sizeof cfx_ready_state.path)) {
            cfx_ready_state.hb_ms = now_ms;
        }
    }
}

#if !defined(__aarch64__)
static unsigned char px_unit_ever_armed[SC_PFX_UNITS];
static struct { int written; uint64_t hb_ms; char path[PATH_MAX]; } px_ready_state;

static int px_any_active(void) {
    if (!fx_selector_supported) return 0;
    for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
        if (!px_unit_ever_armed[i] && !(__atomic_load_n(&sc_pfx_routes[i].route, __ATOMIC_RELAXED) & 7))
            continue;
        px_unit_ever_armed[i] = 1;
        if (__atomic_load_n(&sc_pfx_routes[i].route, __ATOMIC_RELAXED) & 7) return 1;
        for (unsigned b = 0; b < 2; ++b)
            if (__atomic_load_n(&sc_pfx_routes[i].dsp.bank_state[b], __ATOMIC_RELAXED) == SC_PFX_DIRTY)
                return 1;
    }
    return 0;
}
#else
static int px_any_active(void) { return 0; }
#endif

/* Ordinary worker only: never poll files, log, or wait in an audio callback. */
static void fx_selector_poll_mode(int check_req) {
#if !defined(__aarch64__)
    if (!fx_selector_supported) return;
    for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
        if (px_unit_ever_armed[i] || (__atomic_load_n(&sc_pfx_routes[i].route, __ATOMIC_RELAXED) & 7)) {
            px_unit_ever_armed[i] = 1;
            sc_pfx_instance_prepare(&sc_pfx_routes[i].dsp);
        }
    }
    static unsigned long long last_request;
    static unsigned last_bound[SC_PFX_UNITS];
    uint64_t now_ms = mono_ms_now();
    if (!px_ready_state.written || now_ms - px_ready_state.hb_ms >= 850ULL) {
        if (ready_touch("/run/enginex-fx-selector.ready", "armhf-px-v2 JC11\n",
                        &px_ready_state.written, px_ready_state.path, sizeof px_ready_state.path)) {
            px_ready_state.hb_ms = now_ms;
        }
    }
    if (check_req) {
        FILE *f = fopen(UI_ROOT "/fx-selector.request", "r");
        unsigned unit, mode, a, b;
        unsigned long long request, expires;
        int n = f ? fscanf(f, "%u %u %llu %u %u %llu", &unit, &mode, &request, &a, &b, &expires) : 0;
        struct timespec wall; clock_gettime(CLOCK_REALTIME, &wall);
        unsigned long long millis = (unsigned long long)wall.tv_sec * 1000 + wall.tv_nsec / 1000000;
        if (f) fclose(f);
        if (n == 6 && millis < expires && expires - millis <= 1000 && unit >= 1 && unit <= SC_PFX_UNITS && mode <= SC_PFX_FLANGER && request != last_request &&
            (a & 0x7f800007u) == (0x35800000u | (unit - 1)) &&
            (b & 0x7f800007u) == (0x36000000u | (unit - 1))) {
            if (mode != 0) {
                px_unit_ever_armed[unit - 1] = 1;
                sc_pfx_instance_prepare(&sc_pfx_routes[unit - 1].dsp);
                if (__atomic_load_n(&pfx_time_ms, __ATOMIC_ACQUIRE) != 0)
                    sc_ms_prepare(&sc_pfx_routes[unit - 1].dsp.ms);
            }
            int reused = sc_pfx_arm(unit - 1, mode, a, b);
            f = fopen(UI_ROOT "/fx-selector.ack.tmp", "w");
            if (f) {
                fprintf(f, "%u %u %llu %u %u %llu %d\n", unit, mode, request, a, b, expires, reused);
                int ok = !fclose(f);
                if (ok && !rename(UI_ROOT "/fx-selector.ack.tmp", UI_ROOT "/fx-selector.ack")) last_request = request;
            }
        }
    }
    for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
        unsigned bound = __atomic_load_n(&sc_pfx_routes[i].bound, __ATOMIC_ACQUIRE);
        if (bound && bound != last_bound[i])
            fprintf(stderr, "engine-ui-hook: PX unit=%u mode=%u owner=%p instance=%p bound\n", i + 1, bound & 7,
                    __atomic_load_n(&sc_pfx_routes[i].owner, __ATOMIC_ACQUIRE),
                    __atomic_load_n(&sc_pfx_routes[i].effect, __ATOMIC_ACQUIRE));
        last_bound[i] = bound;
    }
#else
    (void)check_req;
#endif
}

__attribute__((unused)) static void fx_selector_poll(void) {
    fx_selector_poll_mode(1);
}

static void xrun_publish_once(void) {
    if (!is_engine() || !hf_on(HF_DSP_GUARDS)) return;
    uint64_t xruns = __atomic_load_n(&alsa_xrun_count, __ATOMIC_RELAXED);
    uint64_t ebadfd = __atomic_load_n(&alsa_ebadfd_count, __ATOMIC_RELAXED);
    uint32_t rate = __atomic_load_n(&master_rate, __ATOMIC_ACQUIRE);
    if (alsa_xrun_published && xruns == alsa_xrun_pub_count &&
        ebadfd == alsa_ebadfd_pub_count && rate == alsa_xrun_pub_rate)
        return;
    if (xruns > alsa_xrun_pub_count) {
        uint64_t delta = xruns - alsa_xrun_pub_count;
        struct timespec now;
        if (clock_gettime(CLOCK_REALTIME, &now) == 0) alsa_last_xrun_at = (long long)now.tv_sec;
        char msg[160];
        int mn = snprintf(msg, sizeof msg,
                          "engine-ui-hook: audio xruns=%llu (+%llu, ebadfd=%llu, rate=%u)\n",
                          (unsigned long long)xruns, (unsigned long long)delta,
                          (unsigned long long)ebadfd, (unsigned)rate);
        if (mn > 0 && (size_t)mn < sizeof msg) {
            long unused = syscall(SYS_write, STDERR_FILENO, msg, (size_t)mn);
            (void)unused;
        }
    }
    char text[256], tmp[272], dir[256];
    int n = snprintf(text, sizeof text,
                     "pid=%d\nxruns=%llu\nebadfd_recoveries=%llu\nlast_xrun_at=%lld\nrate=%u\n",
                     (int)getpid(), (unsigned long long)xruns, (unsigned long long)ebadfd,
                     alsa_last_xrun_at, (unsigned)rate);
    if (n < 0 || (size_t)n >= sizeof text) return;
    if ((size_t)snprintf(dir, sizeof dir, "%s", alsa_xrun_path) >= sizeof dir) return;
    char *slash = strrchr(dir, '/');
    if (slash && slash != dir) {
        *slash = 0;
        mkdir(dir, 0755);
    }
    if ((size_t)snprintf(tmp, sizeof tmp, "%s.tmp", alsa_xrun_path) >= sizeof tmp) return;
    long fd = syscall(SYS_openat, AT_FDCWD, tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0644);
    if (fd < 0) return;
    long w = syscall(SYS_write, (int)fd, text, (size_t)n);
    syscall(SYS_close, (int)fd);
    if (w != n || rename(tmp, alsa_xrun_path) != 0) {
        unlink(tmp);
        return;
    }
    alsa_xrun_published = 1;
    alsa_xrun_pub_count = xruns;
    alsa_ebadfd_pub_count = ebadfd;
    alsa_xrun_pub_rate = rate;
}

// Drive Removal Protection (drive_protect.h): the setting, on unless settings.conf says drive_protect=0.
// Read by the constructor of a known Engine build, kept current by lim_poll.
static int drive_protect_enabled;
// Set once by install_drive_protect_hook when all three sites of this build are in place; until then,
// and for good on an unknown build or a site whose code is not as expected, every path stays stock.
static int drive_protect_installed;

// settings.conf line "drive_protect=<v>": 1 off-switch read (0 or false), -1 another key.
static int dp_setting_line(const char *line) {
    if (strncmp(line, "drive_protect=", 14)) return -1;
    return line[14] != '0' && strncmp(line + 14, "false", 5);
}

static void dp_read_initial_setting(void) {
    int on = 1;
    FILE *f = fopen(four_deck_settings, "r");
    if (f) {
        char line[128];
        while (fgets(line, sizeof line, f)) {
            int v = dp_setting_line(line);
            if (v >= 0) on = v;
        }
        fclose(f);
    }
    __atomic_store_n(&drive_protect_enabled, hf_on(HF_DRIVE_PROTECT) ? on : 0, __ATOMIC_RELEASE);
}

// Off, or in any other process than Engine: every Drive Removal Protection path is the stock one.
static int dp_active(void) {
    return is_engine() && __atomic_load_n(&drive_protect_installed, __ATOMIC_ACQUIRE) && hf_on(HF_DRIVE_PROTECT) &&
           __atomic_load_n(&drive_protect_enabled, __ATOMIC_ACQUIRE);
}

static unsigned long long lim_poll_wakeups;

static void lim_poll_step(int fs_event, int inotify_active) {
    fx_selector_poll_mode(fs_event || !inotify_active);
    cfx_poll();
    xrun_publish_once();
    static struct stat previous;
    static int had_settings;
    static char last_settings_path[PATH_MAX];
    static uint64_t last_settings_stat_ms;
    const char *spath = four_deck_settings ? four_deck_settings : "";
    int path_changed = strcmp(last_settings_path, spath) != 0;
    if (path_changed) {
        snprintf(last_settings_path, sizeof last_settings_path, "%s", spath);
        had_settings = 0;
    }
    uint64_t now_ms = mono_ms_now();
    if (!fs_event && inotify_active && had_settings && !path_changed &&
        now_ms - last_settings_stat_ms < 10000ULL)
        return;
    last_settings_stat_ms = now_ms;
    struct stat st;
    int have_settings = stat(spath, &st) == 0;
    // Replacements count even with preserved mtime; inotify notifies immediately on change.
    if (have_settings && had_settings && previous.st_dev == st.st_dev &&
        previous.st_ino == st.st_ino && previous.st_size == st.st_size &&
        previous.st_mtim.tv_sec == st.st_mtim.tv_sec && previous.st_mtim.tv_nsec == st.st_mtim.tv_nsec &&
        previous.st_ctim.tv_sec == st.st_ctim.tv_sec && previous.st_ctim.tv_nsec == st.st_ctim.tv_nsec)
        return;
    had_settings = have_settings;
    if (have_settings) previous = st;
    int on = 0, gain = 0, led = 100, btout = 0, dprot = 1, style = 0, slot = CFX_SLOT_ECHO;
    int phono_a = SC_PHONO_LINE, phono_b = SC_PHONO_LINE;
    struct sc_ms_config timing = {500, 0};
    FILE *f = fopen(spath, "r");
    if (f) {
        char *line = NULL;
        size_t capacity = 0;
        while (getline(&line, &capacity, f) >= 0) {
            if (sc_ms_setting(&timing, line)) continue;
            if (!strncmp(line, "master_limiter=1", 16)) on = 1;
            else if (!strncmp(line, "auto_gain=1", 11)) gain = 1;
            else if (!strncmp(line, "phono_a=", 8)) phono_a = sc_phono_parse_mode(line + 8);
            else if (!strncmp(line, "phono_b=", 8)) phono_b = sc_phono_parse_mode(line + 8);
            else if (dp_setting_line(line) >= 0) dprot = dp_setting_line(line);
            else if (!strncmp(line, "bt_out=", 7)) {
                int n = atoi(line + 7);
                btout = n > 0 ? n : 0;
            }
            else if (!strncmp(line, "led_brightness=", 15)) {
                int n = atoi(line + 15);
                if (n >= 10 && n <= 100) led = n;
            }
            else if (!strncmp(line, "pioneer_fx=", 11)) style = sc_pioneer_fx_parse(line + 11);
            else if (!strncmp(line, "color_fx_slot=", 14)) slot = cfx_parse_slot(line + 14);
        }
        free(line);
        fclose(f);
    }
    int player_bypass = player_board();
    int effective_cfx = player_bypass ? 0 : style;
    if (cfx_installed && effective_cfx != SC_PFX_OFF) {
        cfx_ever_armed = 1;
        for (unsigned i = 0; i < CFX_CHANNELS; ++i) sc_pfx_instance_prepare(&cfx_channels[i].dsp);
    }
    if (timing.enabled) {
#if !defined(__aarch64__)
        if (fx_selector_supported) for (unsigned i = 0; i < SC_PFX_UNITS; ++i)
            if (px_unit_ever_armed[i] || (__atomic_load_n(&sc_pfx_routes[i].route, __ATOMIC_RELAXED) & 7)) {
                px_unit_ever_armed[i] = 1;
                sc_ms_prepare(&sc_pfx_routes[i].dsp.ms);
            }
#endif
    }
    int phono_ok = player_bypass && hf_on(HF_DSP_GUARDS) && hf_on(HF_PHONO_OUT);
    int eff_phono_a = phono_ok ? phono_a : SC_PHONO_LINE;
    int eff_phono_b = phono_ok ? phono_b : SC_PHONO_LINE;
    __atomic_store_n(&lim_enabled, on, __ATOMIC_RELAXED);
    __atomic_store_n(&gain_enabled, gain, __ATOMIC_RELAXED);
    __atomic_store_n(&phono_is_player, player_bypass, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[0], eff_phono_a, __ATOMIC_RELEASE);
    __atomic_store_n(&phono_mode[1], eff_phono_b, __ATOMIC_RELEASE);
#ifndef ENGINE_UI_HOOK_TEST
    static int logged_phono_a = -1, logged_phono_b = -1;
    if (eff_phono_a != logged_phono_a || eff_phono_b != logged_phono_b) {
        int had_prev = (logged_phono_a >= 0);
        logged_phono_a = eff_phono_a;
        logged_phono_b = eff_phono_b;
        if (had_prev || eff_phono_a != SC_PHONO_LINE || eff_phono_b != SC_PHONO_LINE)
            fprintf(stderr, "engine-ui-hook: phono output A=%d B=%d (dac=%s)\n",
                    eff_phono_a, eff_phono_b,
                    __atomic_load_n(&phono_primary_pcm, __ATOMIC_ACQUIRE) ? "bound" : "unbound");
    }
#endif
    __atomic_store_n(&drive_protect_enabled, hf_on(HF_DRIVE_PROTECT) ? dprot : 0, __ATOMIC_RELEASE);
    __atomic_store_n(&bt_out_pair, btout, __ATOMIC_RELAXED);
    __atomic_store_n(&pfx_time_ms, timing.enabled ? timing.ms : 0, __ATOMIC_RELEASE);
    __atomic_store_n(&cfx_slot, slot, __ATOMIC_RELEASE);
    __atomic_store_n(&cfx_style, effective_cfx, __ATOMIC_RELEASE); /* never the master output */
    if (led != __atomic_load_n(&led_pct, __ATOMIC_RELAXED)) led_replay(led);
}

__attribute__((unused)) static void lim_poll_once(void) {
    lim_poll_step(1, 0);
}

static void lim_poll_dir_of(const char *path, char *out, size_t cap) {
    if (!path || !path[0]) {
        snprintf(out, cap, ".");
        return;
    }
    const char *slash = strrchr(path, '/');
    if (!slash) snprintf(out, cap, ".");
    else if (slash == path) snprintf(out, cap, "/");
    else {
        size_t len = (size_t)(slash - path);
        if (len >= cap) len = cap - 1;
        memcpy(out, path, len);
        out[len] = 0;
    }
}

static void lim_poll_sync_watch(int ifd, const char *dir, char *watched_dir, size_t cap, int *wd) {
    if (ifd < 0) return;
    if (*wd >= 0 && !strcmp(watched_dir, dir)) return;
    if (*wd >= 0) {
        inotify_rm_watch(ifd, *wd);
        *wd = -1;
        watched_dir[0] = 0;
    }
    int nwd = inotify_add_watch(ifd, dir,
                                IN_CLOSE_WRITE | IN_MOVED_TO | IN_CREATE | IN_DELETE |
                                IN_ATTRIB | IN_DELETE_SELF | IN_MOVE_SELF);
    if (nwd >= 0) {
        *wd = nwd;
        snprintf(watched_dir, cap, "%s", dir);
    }
}

static void *lim_poll(void *arg) {
    (void)arg;
    struct timespec resolve; // bind clock_gettime here: its first call takes the loader lock, which the audio thread must not
    clock_gettime(CLOCK_MONOTONIC, &resolve);
    int ifd = inotify_init1(IN_NONBLOCK | IN_CLOEXEC);
    int wd_settings = -1, wd_fx = -1;
    char watched_settings[PATH_MAX] = "", watched_fx[PATH_MAX] = "";
    int fs_event = 1;
    for (;;) {
        char sdir[PATH_MAX];
        lim_poll_dir_of(four_deck_settings, sdir, sizeof sdir);
        lim_poll_sync_watch(ifd, sdir, watched_settings, sizeof watched_settings, &wd_settings);
        int need_fx_watch = 0;
#if !defined(__aarch64__)
        need_fx_watch = fx_selector_supported && strcmp(sdir, UI_ROOT) != 0;
#endif
        if (need_fx_watch) {
            lim_poll_sync_watch(ifd, UI_ROOT, watched_fx, sizeof watched_fx, &wd_fx);
        } else if (wd_fx >= 0 && ifd >= 0) {
            inotify_rm_watch(ifd, wd_fx);
            wd_fx = -1;
            watched_fx[0] = 0;
        }
        int inotify_ok = (ifd >= 0 && wd_settings >= 0 && (!need_fx_watch || wd_fx >= 0));
        lim_poll_step(fs_event, inotify_ok);
        __atomic_add_fetch(&lim_poll_wakeups, 1ULL, __ATOMIC_RELAXED);
        int timeout_ms;
        if (!inotify_ok) {
            timeout_ms = 250;
        } else if (cfx_any_dirty() || (cfx_installed && __atomic_load_n(&cfx_style, __ATOMIC_RELAXED) != SC_PFX_OFF) ||
                   px_any_active()) {
            timeout_ms = 80;
        } else if (cfx_installed || fx_selector_supported) {
            timeout_ms = 900;
        } else {
            timeout_ms = 2000;
        }
        const char *spath = four_deck_settings ? four_deck_settings : "";
        const char *sslash = strrchr(spath, '/');
        const char *sbase = sslash ? sslash + 1 : spath;
        fs_event = 0;
        if (ifd >= 0) {
            uint64_t deadline = mono_ms_now() + (uint64_t)timeout_ms;
            for (;;) {
                uint64_t now_ms = mono_ms_now();
                int rem = now_ms < deadline ? (int)(deadline - now_ms) : 0;
                if (rem > timeout_ms) rem = timeout_ms;
                struct pollfd pfd = {.fd = ifd, .events = POLLIN, .revents = 0};
                int pr = poll(&pfd, 1, rem);
                if (pr < 0 && errno == EINTR) continue;
                if (pr <= 0) break;
                if (!(pfd.revents & POLLIN)) break;
                int watch_lost = 0;
                char ebuf[1024] __attribute__((aligned(__alignof__(struct inotify_event))));
                for (;;) {
                    ssize_t nr = read(ifd, ebuf, sizeof ebuf);
                    if (nr <= 0) break;
                    for (char *p = ebuf; p < ebuf + nr;) {
                        const struct inotify_event *ev = (const struct inotify_event *)p;
                        if (ev->mask & (IN_Q_OVERFLOW | IN_IGNORED | IN_DELETE_SELF | IN_MOVE_SELF)) {
                            fs_event = 1;
                            watch_lost = 1;
                            if (ev->wd == wd_settings) {
                                wd_settings = -1;
                                watched_settings[0] = 0;
                            }
                            if (ev->wd == wd_fx) {
                                wd_fx = -1;
                                watched_fx[0] = 0;
                            }
                        } else if (ev->len == 0 ||
                                   (ev->wd == wd_settings && sbase[0] && !strcmp(ev->name, sbase)) ||
                                   !strcmp(ev->name, "fx-selector.request")) {
                            fs_event = 1;
                        }
                        p += sizeof *ev + ev->len;
                    }
                }
                if (fs_event || watch_lost) break;
            }
        } else {
            usleep((useconds_t)timeout_ms * 1000u);
            fs_event = 1;
        }
    }
    return NULL;
}

// #50: drains the live tap off the audio thread. SIGPIPE is blocked here so a
// listener that goes away makes write() fail with EPIPE instead of killing Engine.
static void *live_tap_drain(void *arg) {
    (void)arg;
    sigset_t pipe_set;
    sigemptyset(&pipe_set);
    sigaddset(&pipe_set, SIGPIPE);
    pthread_sigmask(SIG_BLOCK, &pipe_set, NULL);
    live_tap.fd = -1; // zero-initialised in .bss; only this thread uses fd
    for (;;) {
        sc_tap_drain_once(&live_tap, SC_TAP_PATH);
        usleep(live_tap.fd < 0 ? 1000000 : 10000);
    }
    return NULL;
}

static void start_thread(void *(*fn)(void *)) {
    pthread_attr_t attr;
    struct sched_param param = {.sched_priority = 0};
    pthread_t thread;
    if (pthread_attr_init(&attr)) return;
    // Never inherit a real-time policy from whichever thread starts it.
    pthread_attr_setinheritsched(&attr, PTHREAD_EXPLICIT_SCHED);
    pthread_attr_setschedpolicy(&attr, SCHED_OTHER);
    pthread_attr_setschedparam(&attr, &param);
    pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
    pthread_create(&thread, &attr, fn, NULL);
    pthread_attr_destroy(&attr);
}

static void lim_start_poll(void) { start_thread(lim_poll); start_thread(live_tap_drain); }

#if !defined(__aarch64__)
static int shadow_regrid_enabled;
static int stream_ov_replay_enabled;
static int stream_ov_swap_enabled;
static int shadow_regrid_sock_fd = -1;
#ifndef ENGINE_UI_HOOK_TEST
static void *shadow_regrid_listener(void *arg);
#endif
#endif

// LED brightness belongs to the UI pack even when all DSP guards stay stock,
// while audio xrun publishing needs the poller whenever DSP guards are enabled.
static void start_feature_workers(int dsp_ready) {
    if (dsp_ready) lim_start_poll();
    else if (hf_on(HF_UI_PACKS) || hf_on(HF_DSP_GUARDS) || hf_on(HF_DRIVE_PROTECT)) start_thread(lim_poll);
#if !defined(__aarch64__) && !defined(ENGINE_UI_HOOK_TEST)
    if ((shadow_regrid_enabled || stream_ov_replay_enabled) && shadow_regrid_sock_fd >= 0) start_thread(shadow_regrid_listener);
#endif
}

static int official_update_host(const char *node) {
    static const char host[] = "autoupdate.airmusictech.com";
    if (!node) return 0;
    size_t size = strlen(node);
    if (size && node[size - 1] == '.') size--;
    return size == sizeof host - 1 && !strncasecmp(node, host, size);
}

static void *getaddrinfo_cache;

HF_INTERPOSE(HF_VENDOR_UPDATE_BLOCK)
int getaddrinfo(const char *node, const char *service, const struct addrinfo *hints, struct addrinfo **result) {
    // device.inmusicbrands.com also serves OAuth/unlock; only deny the firmware-update host
    // on 32-bit decks (AZ04 uses PrimeUpdates.xml on autoupdate.airmusictech.com to download
    // its signed onboard Stems addon stems-child-process.sqsh.signed).
#if !defined(__aarch64__)
    if (is_engine() && official_update_host(node) && hf_on(HF_VENDOR_UPDATE_BLOCK)) {
        if (result) *result = NULL;
        return EAI_NONAME;
    }
#else
    (void)official_update_host;
#endif
    int (*real)(const char *, const char *, const struct addrinfo *, struct addrinfo **) =
        next_symbol(&getaddrinfo_cache, "getaddrinfo");
    if (real) return real(node, service, hints, result);
    errno = ENOSYS;
    return EAI_SYSTEM;
}

// Edits to Engine in memory, the same as unlock_jp07_features.py makes offline, for
// a deck whose read-only root has the older binary. Each is only made if the bytes
// are as expected, so another Engine build is left alone.
struct engine_edit {
    uint32_t offset;
    const char *expected, *replacement;
    uint32_t size;
    int group; // all sites of a group are applied together or not at all
    int feature; // hook_features.h: HF_ALWAYS, or the switch that can leave this site stock
};
enum { EDIT_ONE, EDIT_STEMS, EDIT_GATEWAY, EDIT_AUX, EDIT_REC_STREAM, EDIT_REVERB, EDIT_MIXSTREAM_FX, EDIT_GROUP_COUNT };

// Everything that differs between Engine builds. The hook only patches a build
// listed here (exact GNU BuildID), and every site is checked byte for byte first.
struct engine_build {
    const char *name;
    uchar id[20];
    uint32_t dsp[21];
    const struct engine_edit *edits;
    unsigned edit_count;
    // getConfig's common return path: site, its two literal-pool words, and the
    // config fields set there (Stems integration, Bluetooth, Bluetooth send to
    // assignment, onboard Stems rendering, disableHfsPlus).
    uint32_t config_site, config_r2, config_r3;
    uint16_t config_field[5];
    // Stems feature registration: site, feature object, native true byte, enabled path, displaced instruction.
    uint32_t feature_site, feature_object, feature_true, feature_enabled, feature_displaced;
    // sqlite3_api_routines and the functions it lists ([55] exec, [70] open,
    // [135] open_v2). opendb != 0: open and open_v2 only tail-call it, hook it once.
    uint32_t sqlite_api, sqlite_exec, sqlite_open, sqlite_open_v2, sqlite_opendb;
    const char *sqlite_prefix[3]; // exec, open (or opendb), open_v2
    // #77 Config.ui.waveform.maximumZoomSecs (int): 30 on players, 10 on all-in-ones.
    // The QML map reads it at config+0x45c+96 (5.0.4) / +0x4c8+100 (5.3.0).
    uint16_t config_zoom;
    // BluetoothSignalSender::audio (Engine's own A2DP source); 0: no sender in this build.
    uint32_t bt_send;
    // #304: TidalProvider's profile-SSO capability slot and its stock true getter.
    uint32_t tidal_sso_slot, tidal_sso_getter;
    // HF_SHADOW_PAUSED_FOLLOW: WaveFormPositionItem::currentPosition (its first bytes, the
    // slot it has in the class's two vtables) and PlanckGUI's vector of the decks' items.
    uint32_t shadow_vtable_a, shadow_vtable_b, shadow_vtable_slot, shadow_position_fn;
    uint32_t shadow_array_offset, shadow_position_prefix_size;
    uchar shadow_position_prefix[16];
    // The waveformPositionItem case of PlanckGUI::qt_static_metacall, where the owner of
    // that vector is learnt. 0: not verified for this Engine, the hook is not installed.
    uint32_t shadow_capture_site;
    uchar shadow_capture_prefix[8];
    // Or, where no code site is verified (AArch64): the slot of PlanckGUI's own vtable
    // that holds its metaObject() and that function. QML asks an object for its meta
    // object before it can call anything on it, so the owner is known by then.
    uint32_t shadow_owner_slot, shadow_owner_fn;
    // S19: Database::resetUuid() updates Information.uuid and m_uuid without
    // updating OverviewData/<uuid> or m_overviewDataDir.
    uint32_t reset_uuid_fn;
    // #336 S20 (t/71377): Deck::updateTrackMetadata HideTitleArtist branch clears
    // /Engine/DeckN/Track/Stemmed to false, disabling physical Acapella/Instrumental
    // Stems override buttons. Patch that site to preserve Track::isStemmed() when
    // StemsPreRenderedPlayback::isEnabled() or Track::isDemoContentTrack().
    uint32_t hide_stemmed_site, hide_stems_feat_slot;
    uint16_t track_is_demo_slot, track_is_stemmed_slot;
    // #336 S12: RecorderDsp::RecorderDsp site that initializes m_bufferSeconds = 4.0f and m_sleepMs = 100.
    uint32_t recorder_buf_site;
    // #336 S9 (t/71431): LoopRegion::isLengthMultipleOf broken zero-rem divide and
    // SyncModifier::onJump entry for integer-beat wrap delta snapping.
    uint32_t loop_mult_div_site, sync_on_jump_site;
    // #336 S5: zoomed waveform builder & tile render guards (HF_DSP_GUARDS).
    // LibrarianTrackData::startWaveformBuilder and RMSNodeCache::populateNode vtable
    // slots, target function offsets, and 8-byte code prefixes.
    uint32_t wf_start_slot, wf_start_fn;
    uchar wf_start_prefix[8];
    uint32_t wf_pop_slot, wf_pop_fn;
    uchar wf_pop_prefix[8];
    // Drive Removal Protection: "Eject anyway" per-deck check, the eject precondition check, cachedFileMap,
    // and the cache factory (airCachedFile set-up: its space check, then a copy in mode 0 or a Link fetch in mode 1).
    uint32_t eject_deck_cb, eject_blocker, cached_file_map_mutex, cached_file_map_header, cache_factory;
    // Background DB import for streaming Stems without loading onto a deck:
    // LibrarianCollectionController::loadTrackToDeck(path, deck, uri, universalId).
    uint32_t load_track_to_deck_fn;
    // #381: Roll pad mode RollEntry[8] table VMA in .bss (for roll_hide_triplets=1).
    uint32_t roll_table;
};
static const struct engine_build *build;

// One record of stream-sync's position feed (pkg/webui/shadow_position_feed.go) per deck
// 1-4: 64 bytes, little-endian; seq is odd while a record is written, 0 before the first.
struct shadow_position_feed_record {
    uint32_t seq, active, deck, reserved;
    uint64_t track_hash;
    double position_samples;                  // below 0: a cue in the lead-in
    double rate_samples_per_sec;              // 0: the source stands; below 0: a scratch backwards
    uint64_t mono_ns;                         // CLOCK_MONOTONIC_RAW of that position
    double loop_in_samples, loop_out_samples; // both 0: no loop
};
_Static_assert(sizeof(struct shadow_position_feed_record) == 64, "the feed record is 64 bytes");

// The writer repeats a record every 250 ms. Up to this age the line is carried on at the
// record's rate, so a busy stream-sync does not make it jump. Older, the writer is gone and
// the deck shows its own line again: a deck that is no longer a shadow must not keep a dead
// feed's position.
#define SHADOW_FEED_MAX_AGE_NS UINT64_C(5000000000)

static const struct shadow_position_feed_record *shadow_feed;
static int (*shadow_position_original)(const void *);
static uintptr_t shadow_planck_owner;

static uint64_t shadow_now_ns(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC_RAW, &ts)) return 0;
    return (uint64_t)ts.tv_sec * UINT64_C(1000000000) + (uint64_t)ts.tv_nsec;
}

// PlanckGUI::waveformPositionItem(deck) ran on planck: the object that owns the items.
__attribute__((used, noinline)) static void shadow_capture_waveform_item(void *planck) {
    if (planck) __atomic_store_n(&shadow_planck_owner, (uintptr_t)planck, __ATOMIC_RELEASE);
}

// The deck (1-4) whose position item self is, by PlanckGUI's own per-deck vector. Read at
// every call, because a layout switch makes the items again. 0: no deck's item, or listed
// twice.
static int shadow_item_deck(const void *self) {
    uintptr_t owner = __atomic_load_n(&shadow_planck_owner, __ATOMIC_ACQUIRE);
    if (!owner || !self) return 0;
    const uintptr_t *vector = (const uintptr_t *)(owner + build->shadow_array_offset);
    const uintptr_t *item = (const uintptr_t *)vector[0], *end = (const uintptr_t *)vector[1];
    if (!item || end < item) return 0;
    size_t count = (size_t)(end - item);
    if (count > 4) count = 4;
    int deck = 0;
    for (size_t d = 0; d < count; d++) {
        if (item[d] != (uintptr_t)self) continue;
        if (deck) return 0;
        deck = (int)d + 1;
    }
    return deck;
}

static const void *(*shadow_owner_original)(const void *);
static const void *shadow_owner_hook(const void *planck) {
    shadow_capture_waveform_item((void *)(uintptr_t)planck);
    hf_proven(HF_SHADOW_PAUSED_FOLLOW); // from here on the decks' items can be told apart
    return shadow_owner_original(planck);
}

#if !defined(__aarch64__)
__attribute__((used)) static uintptr_t shadow_capture_return;

// Replaces the first two instructions of the waveformPositionItem case in
// PlanckGUI::qt_static_metacall (r0 = PlanckGUI, r6 = the call's arguments), runs them
// after the capture and goes back behind them.
__attribute__((naked, noinline)) static void shadow_capture_waveform_item_stub(void) {
    __asm__ volatile(
        "push {r0-r3,r4-r6,lr}\n"
        "bl shadow_capture_waveform_item\n"
        "pop {r0-r3,r4-r6,lr}\n"
        "ldr r3, [r6, #4]\n"
        "ldr r3, [r3]\n"
        "ldr ip, 1f\n"
        "ldr ip, [ip]\n"
        "bx ip\n"
        ".align 2\n"
        "1: .word shadow_capture_return\n");
}
#endif

// The source's position now for deck, from a whole record that is not too old.
static int shadow_feed_read(int deck, double *position) {
    const struct shadow_position_feed_record *r = &shadow_feed[deck - 1];
    for (unsigned tries = 0; tries < 3; tries++) {
        uint32_t seq = __atomic_load_n(&r->seq, __ATOMIC_ACQUIRE);
        if (!seq) return 0;
        if (seq & 1u) continue;
        struct shadow_position_feed_record copy;
        memcpy(&copy, r, sizeof copy);
        if (__atomic_load_n(&r->seq, __ATOMIC_ACQUIRE) != seq) continue;
        if (!copy.active || copy.deck != (uint32_t)deck) return 0;
        uint64_t now = shadow_now_ns();
        if (!now || !copy.mono_ns) return 0;
        uint64_t age = now > copy.mono_ns ? now - copy.mono_ns : 0;
        if (age > SHADOW_FEED_MAX_AGE_NS) return 0;
        double at = copy.position_samples + copy.rate_samples_per_sec * ((double)age / 1e9);
        if (!isfinite(at)) return 0;
        // In the source's loop its line does not run on past the loop out. No libm here:
        // the hook is preloaded into Engine's helper commands too, which do not load it.
        double span = copy.loop_out_samples - copy.loop_in_samples;
        if (span > 0.0 && isfinite(span) && at > copy.loop_out_samples) {
            double laps = (at - copy.loop_in_samples) / span;
            if (!(laps < 9e15)) return 0;
            at -= span * (double)(long long)laps;
        }
        *position = at;
        return 1;
    }
    return 0;
}

// WaveFormPositionItem::currentPosition: about 1300 calls a second on the render thread,
// also for a paused deck. No lock, no allocation, one clock read for a followed deck.
#if defined(__aarch64__)
__attribute__((target("branch-protection=standard")))
#endif
static int shadow_position_hook(const void *self) {
    int stock = shadow_position_original(self);
    const struct shadow_position_feed_record *feed = shadow_feed;
    // Nothing of PlanckGUI is read while no deck is followed.
    if (!(feed[0].active | feed[1].active | feed[2].active | feed[3].active)) return stock;
    int deck = shadow_item_deck(self);
    double position;
    if (!deck || !shadow_feed_read(deck, &position)) return stock;
    if (position >= 2147483647.0) return INT32_MAX;
    if (position <= -2147483648.0) return INT32_MIN;
    return (int)position;
}

static int tidal_profile_sso(void *provider) {
    (void)provider;
    // The local carrier has no inMusic-linked account. Letting profile sync own
    // it makes an empty cloud credential log it out (independently of #159).
    // Real TIDAL retains stock SSO. Read on this UI/account path so a source
    // switch takes effect immediately, without another polling thread.
    FILE *f = fopen(four_deck_settings, "r");
    if (!f) return 0;
    char *line = NULL;
    size_t capacity = 0;
    int real_tidal = 0;
    while (getline(&line, &capacity, f) >= 0)
        if (!strncmp(line, "scope=", 6))
            real_tidal = !strcmp(line, "scope=tidal\n") || !strcmp(line, "scope=tidal");
    free(line);
    fclose(f);
    return real_tidal;
}

// A tagged vtable write restores the original read-only data protection.
static void patch_pointer(int feature, uintptr_t *slot, uintptr_t value, size_t page) {
    if (!hf_on(feature)) return;
    void *start = (void *)((uintptr_t)slot & ~(uintptr_t)(page - 1));
    if (mprotect(start, page, PROT_READ | PROT_WRITE)) _exit(127);
    *slot = value;
    if (mprotect(start, page, PROT_READ)) _exit(127);
}

static int try_patch_bytes(int feature, uintptr_t entry, const void *bytes, size_t size, size_t page);

// The paused shadow deck's waveform line (HF_SHADOW_PAUSED_FOLLOW). 1: installed. 0: off, or
// this Engine has no verified site; then nothing was changed and the feature is reported
// off, so the packs keep the shadow deck playing.
static int install_shadow_position_hooks(uintptr_t base, size_t page) {
    if (!hf_on(HF_SHADOW_PAUSED_FOLLOW) || !build->shadow_position_fn || (!build->shadow_capture_site && !build->shadow_owner_slot)) return 0;
    if (memcmp((const void *)(base + build->shadow_position_fn), build->shadow_position_prefix, build->shadow_position_prefix_size)) return 0;
    if (build->shadow_capture_site &&
        memcmp((const void *)(base + build->shadow_capture_site), build->shadow_capture_prefix, sizeof build->shadow_capture_prefix)) return 0;
    uintptr_t *owner = build->shadow_owner_slot ? (uintptr_t *)(base + build->shadow_owner_slot) : NULL;
    if (owner && *owner != base + build->shadow_owner_fn) return 0;
    uintptr_t *a = (uintptr_t *)(base + build->shadow_vtable_a + build->shadow_vtable_slot);
    uintptr_t *b = (uintptr_t *)(base + build->shadow_vtable_b + build->shadow_vtable_slot);
    if (*a != base + build->shadow_position_fn || *b != base + build->shadow_position_fn) return 0;
    // After a boot Engine can be the first to need the feed's directory. The file is
    // stream-sync's as much as the hook's: whoever comes first makes it, nobody replaces it.
    size_t bytes = sizeof(struct shadow_position_feed_record) * 4;
    char dir[] = SHADOW_POSITION_FEED_PATH;
    char *slash = strrchr(dir, '/');
    if (slash && slash != dir) {
        *slash = 0;
        mkdir(dir, 0755);
    }
    int fd = open(SHADOW_POSITION_FEED_PATH, O_RDWR | O_CREAT | O_CLOEXEC, 0644);
    void *map = fd < 0 || ftruncate(fd, (off_t)bytes) ? MAP_FAILED : mmap(NULL, bytes, PROT_READ, MAP_SHARED, fd, 0);
    if (fd >= 0) close(fd);
    if (map == MAP_FAILED) {
        fprintf(stderr, "engine-ui-hook: paused shadow deck: no position feed at " SHADOW_POSITION_FEED_PATH " (%s); shadow decks play as before\n", strerror(errno));
        return 0;
    }
#if !defined(__aarch64__)
    if (build->shadow_capture_site) {
        const uint32_t jump[] = {0xe51ff004, (uint32_t)(uintptr_t)shadow_capture_waveform_item_stub};
        shadow_capture_return = base + build->shadow_capture_site + sizeof jump;
        if (!try_patch_bytes(HF_SHADOW_PAUSED_FOLLOW, base + build->shadow_capture_site, jump, sizeof jump, page)) {
            munmap(map, bytes);
            return 0;
        }
    }
#endif
    if (owner) {
        // Whether Engine asks PlanckGUI for its meta object has not been seen on this
        // Engine's own screen: the packs are told the line follows (on=) only once it has.
        shadow_owner_original = (const void *(*)(const void *))(base + build->shadow_owner_fn);
        hf_await(HF_SHADOW_PAUSED_FOLLOW);
        patch_pointer(HF_SHADOW_PAUSED_FOLLOW, owner, (uintptr_t)shadow_owner_hook, page);
    }
    shadow_feed = map;
    shadow_position_original = (int (*)(const void *))(base + build->shadow_position_fn);
    patch_pointer(HF_SHADOW_PAUSED_FOLLOW, a, (uintptr_t)shadow_position_hook, page);
    patch_pointer(HF_SHADOW_PAUSED_FOLLOW, b, (uintptr_t)shadow_position_hook, page);
    fprintf(stderr, "engine-ui-hook: paused shadow deck: the waveform line follows the source's position feed\n");
    return 1;
}

static void install_tidal_profile_sso(uintptr_t base, size_t page) {
    if (!build->tidal_sso_slot || !hf_on(HF_GATEWAY)) return;
    uintptr_t *slot = (void *)(base + build->tidal_sso_slot);
    if (*slot != base + build->tidal_sso_getter) return;
    patch_pointer(HF_GATEWAY, slot, (uintptr_t)tidal_profile_sso, page);
    fprintf(stderr, "engine-ui-hook: isolated local TIDAL carrier from profile SSO\n");
}

// #336 S12: stock RecorderDsp::RecorderDsp hardcodes m_bufferSeconds = 4.0f (~1.4 MiB),
// so a single >= 4 s USB flash FTL GC or writeback stall sets m_overrun = 1 in
// RecorderDsp::process and aborts recording with "drive speed is too slow to record".
// Expand to 24.0f (6x stall tolerance; allocated only while recording) while keeping
// m_sleepMs = 100 ms, player boards (no recorder), and dsp-guards-disabled configs stock.
static void install_recorder_buffer_guard(uintptr_t base, size_t page) {
    if (!build || !build->recorder_buf_site || player_board() || !hf_on(HF_DSP_GUARDS)) return;
    uintptr_t site = base + build->recorder_buf_site;
#if defined(__aarch64__)
    static const uchar stock[8]   = {0x00, 0x10, 0xa8, 0xd2, 0x80, 0x0c, 0xc0, 0xf2};
    static const uchar patched[8] = {0x00, 0x38, 0xa8, 0xd2, 0x80, 0x0c, 0xc0, 0xf2};
    if (!memcmp((const void *)site, patched, sizeof patched)) return;
    if (memcmp((const void *)site, stock, sizeof stock)) return;
    if (try_patch_bytes(HF_DSP_GUARDS, site, patched, 4, page))
        fprintf(stderr, "engine-ui-hook: recorder buffer expanded (4s -> 24s)\n");
#else
    static const uchar stock[12]   = {0x64, 0x10, 0xa0, 0xe3, 0x00, 0x20, 0xa0, 0xe3, 0x80, 0x20, 0x44, 0xe3};
    static const uchar patched[12] = {0x64, 0x10, 0xa0, 0xe3, 0x00, 0x20, 0xa0, 0xe3, 0xc0, 0x21, 0x44, 0xe3};
    if (!memcmp((const void *)site, patched, sizeof patched)) return;
    if (memcmp((const void *)site, stock, sizeof stock)) return;
    if (try_patch_bytes(HF_DSP_GUARDS, site + 8, patched + 8, 4, page))
        fprintf(stderr, "engine-ui-hook: recorder buffer expanded (4s -> 24s)\n");
#endif
}

// #336 S5: zoomed waveform builder & tile render guards (HF_DSP_GUARDS).
// Stock Engine has two silent failure modes that leave the scrolling zoomed
// waveform blank while the overview and audio playback stay healthy:
//   1. LibrarianTrackData::startWaveformBuilder sets m_waveformBuilderStarted
//      to 1 unconditionally before checking getAudioDecoder()/cache/metadata,
//      and never clears it when a background WaveformBuilderJob exits early
//      without finishing or writing any blocks (use_count drops back to 1 with
//      state == 0 and an empty RB-tree).
//   2. RMSNodeCache::populateNode returns true (inserting the blank tile into
//      the node cache map) even when QOpenGLContext::currentContext() is NULL
//      (leaving WaveFormRenderer with shaderProgram == NULL) or while the
//      WaveFormItem is hidden (!isVisible(), e.g. inactive layer during layer
//      switch), latching WaveFormRMSNode::m_visible = 0 so beforeRendering
//      skips the tile permanently until zoom or track reload.
#if defined(__aarch64__)
#define WF_CTRL_USE_COUNT_OFF    0x8u
#define WF_BUILDER_STATE_OFF     0x2cu
#define WF_BUILDER_TREE_ROOT_OFF 0x68u
#define WF_LTD_BUILDER_PTR_OFF   0x1d8u
#define WF_LTD_BUILDER_CTRL_OFF  0x1e0u
#define WF_LTD_STARTED_OFF       0x1e8u
#define WF_REND_SHADER_OFF       0x30u
#define WF_RMS_FBO_OFF           0x138u
#define WF_RMS_REND_OFF          0x140u
#define WF_RMS_VIS_OFF           0x151u
#define WF_ENTRY_RMS_OFF         0x8u
#define WF_CACHE_ITEM_OFF        0x90u
#else
#define WF_CTRL_USE_COUNT_OFF    0x4u
#define WF_BUILDER_STATE_OFF     0x28u
#define WF_BUILDER_TREE_ROOT_OFF 0x4cu
#define WF_LTD_BUILDER_PTR_OFF   0x118u
#define WF_LTD_BUILDER_CTRL_OFF  0x11cu
#define WF_LTD_STARTED_OFF       0x120u
#define WF_REND_SHADER_OFF       0x18u
#define WF_RMS_FBO_OFF           0xe8u
#define WF_RMS_REND_OFF          0xecu
#define WF_RMS_VIS_OFF           0xf5u
#define WF_ENTRY_RMS_OFF         0x4u
#define WF_CACHE_ITEM_OFF        0x48u
#endif

typedef void (*wf_start_fn_t)(void *self, int flag);
typedef int (*wf_pop_fn_t)(void *cache, void *tile_idx, void *node_ptr_ptr);

static wf_start_fn_t wf_start_orig;
static wf_pop_fn_t wf_pop_orig;
static void *(*wf_gl_current_context)(void);
static uint8_t (*wf_item_is_visible)(const void *item);
static uint32_t (*wf_fbo_texture)(const void *fbo);
static int wf_qt_syms_resolved;
static pthread_mutex_t wf_qt_mu = PTHREAD_MUTEX_INITIALIZER;

#define WF_RETRY_SLOTS 16u
#define WF_MAX_DEAD_JOB_RETRIES 3u
struct wf_retry_slot {
    const void *track;
    uint32_t count;
};
static pthread_mutex_t wf_retry_mu = PTHREAD_MUTEX_INITIALIZER;
static struct wf_retry_slot wf_retries[WF_RETRY_SLOTS];
static uint32_t wf_retry_next;

static void wf_retry_reset(const void *self) {
    pthread_mutex_lock(&wf_retry_mu);
    for (unsigned i = 0; i < WF_RETRY_SLOTS; i++) {
        if (wf_retries[i].track == self) {
            wf_retries[i].track = NULL;
            wf_retries[i].count = 0;
            break;
        }
    }
    pthread_mutex_unlock(&wf_retry_mu);
}

static int wf_retry_consume(const void *self) {
    int ok = 0;
    pthread_mutex_lock(&wf_retry_mu);
    int found = -1, empty = -1;
    for (unsigned i = 0; i < WF_RETRY_SLOTS; i++) {
        if (wf_retries[i].track == self) { found = (int)i; break; }
        if (!wf_retries[i].track && empty < 0) empty = (int)i;
    }
    if (found >= 0) {
        if (wf_retries[found].count < WF_MAX_DEAD_JOB_RETRIES) {
            wf_retries[found].count++;
            ok = 1;
        }
    } else {
        unsigned idx = empty >= 0 ? (unsigned)empty : (wf_retry_next++ % WF_RETRY_SLOTS);
        wf_retries[idx].track = self;
        wf_retries[idx].count = 1;
        ok = 1;
    }
    pthread_mutex_unlock(&wf_retry_mu);
    return ok;
}

static int wf_builder_is_dead_empty(const void *self) {
    const void *bptr = __atomic_load_n(
        (const void *const *)((const char *)self + WF_LTD_BUILDER_PTR_OFF), __ATOMIC_ACQUIRE);
    if (!bptr) return 1;
    const void *ctrl = __atomic_load_n(
        (const void *const *)((const char *)self + WF_LTD_BUILDER_CTRL_OFF), __ATOMIC_ACQUIRE);
    if (ctrl) {
        // Acquire synchronizes-with the background WaveformBuilderJob's release
        // decrement on exit; never read Builder's RB-tree while another ref is alive.
        int32_t use_count = __atomic_load_n(
            (const int32_t *)((const char *)ctrl + WF_CTRL_USE_COUNT_OFF), __ATOMIC_ACQUIRE);
        if (use_count > 1) return 0;
    }
    int32_t state = __atomic_load_n(
        (const int32_t *)((const char *)bptr + WF_BUILDER_STATE_OFF), __ATOMIC_ACQUIRE);
    if (state != 0) return 0;
    const void *root = __atomic_load_n(
        (const void *const *)((const char *)bptr + WF_BUILDER_TREE_ROOT_OFF), __ATOMIC_ACQUIRE);
    return root == NULL;
}

static void waveform_builder_start_guard(void *self, int flag) {
    if (!wf_start_orig) return;
    if (!self) { wf_start_orig(self, flag); return; }
    uint8_t *started = (uint8_t *)((char *)self + WF_LTD_STARTED_OFF);
    uint8_t was_started = __atomic_load_n(started, __ATOMIC_ACQUIRE);
    const void *old_ptr = __atomic_load_n(
        (const void *const *)((const char *)self + WF_LTD_BUILDER_PTR_OFF), __ATOMIC_ACQUIRE);
    int attempted = 0;
    if (!was_started) {
        wf_retry_reset(self);
        attempted = 1;
    } else if (wf_builder_is_dead_empty(self) && wf_retry_consume(self)) {
        __atomic_store_n(started, 0, __ATOMIC_RELEASE);
        attempted = 1;
    }
    wf_start_orig(self, flag);
    if (attempted) {
        const void *new_ptr = __atomic_load_n(
            (const void *const *)((const char *)self + WF_LTD_BUILDER_PTR_OFF), __ATOMIC_ACQUIRE);
        if (new_ptr == old_ptr && wf_builder_is_dead_empty(self))
            __atomic_store_n(started, 0, __ATOMIC_RELEASE);
    }
}

static void wf_resolve_qt_syms(void) {
    if (__atomic_load_n(&wf_qt_syms_resolved, __ATOMIC_ACQUIRE)) return;
    pthread_mutex_lock(&wf_qt_mu);
    if (!__atomic_load_n(&wf_qt_syms_resolved, __ATOMIC_RELAXED)) {
        wf_gl_current_context = (void *(*)(void))dlsym(
            RTLD_DEFAULT, "_ZN14QOpenGLContext14currentContextEv");
        wf_item_is_visible = (uint8_t (*)(const void *))dlsym(
            RTLD_DEFAULT, "_ZNK10QQuickItem9isVisibleEv");
        wf_fbo_texture = (uint32_t (*)(const void *))dlsym(
            RTLD_DEFAULT, "_ZNK24QOpenGLFramebufferObject7textureEv");
        __atomic_store_n(&wf_qt_syms_resolved, 1, __ATOMIC_RELEASE);
    }
    pthread_mutex_unlock(&wf_qt_mu);
}

static int rms_populate_node_guard(void *cache, void *tile_idx, void *node_ptr_ptr) {
    if (!wf_pop_orig) return 0;
    wf_resolve_qt_syms();
    if (wf_gl_current_context && !wf_gl_current_context()) return 0;
    if (wf_item_is_visible && cache) {
        const void *item = *(const void *const *)((const char *)cache + WF_CACHE_ITEM_OFF);
        if (item && !wf_item_is_visible(item)) return 0;
    }
    int ok = wf_pop_orig(cache, tile_idx, node_ptr_ptr);
    if (!ok) return 0;
    if (node_ptr_ptr) {
        const void *entry = *(const void *const *)node_ptr_ptr;
        const void *rms = entry
            ? *(const void *const *)((const char *)entry + WF_ENTRY_RMS_OFF)
            : NULL;
        if (rms) {
            if (!*(const uint8_t *)((const char *)rms + WF_RMS_VIS_OFF)) return 0;
            const void *fbo = *(const void *const *)((const char *)rms + WF_RMS_FBO_OFF);
            const void *rend = *(const void *const *)((const char *)rms + WF_RMS_REND_OFF);
            if (!fbo || (wf_fbo_texture && wf_fbo_texture(fbo) == 0)) return 0;
            if (!rend || !*(const void *const *)((const char *)rend + WF_REND_SHADER_OFF)) return 0;
        }
    }
    return ok;
}

static void install_waveform_guards(uintptr_t base, size_t page) {
    if (!build || !hf_on(HF_DSP_GUARDS)) return;
    unsigned installed = 0;
    if (build->wf_start_slot && build->wf_start_fn) {
        uintptr_t *slot = (uintptr_t *)(base + build->wf_start_slot);
        uintptr_t fn = base + build->wf_start_fn;
        if (*slot == fn && !memcmp((const void *)fn, build->wf_start_prefix, sizeof build->wf_start_prefix)) {
            wf_start_orig = (wf_start_fn_t)fn;
            patch_pointer(HF_DSP_GUARDS, slot, (uintptr_t)waveform_builder_start_guard, page);
            installed |= 1u;
        }
    }
    if (build->wf_pop_slot && build->wf_pop_fn) {
        uintptr_t *slot = (uintptr_t *)(base + build->wf_pop_slot);
        uintptr_t fn = base + build->wf_pop_fn;
        if (*slot == fn && !memcmp((const void *)fn, build->wf_pop_prefix, sizeof build->wf_pop_prefix)) {
            wf_pop_orig = (wf_pop_fn_t)fn;
            patch_pointer(HF_DSP_GUARDS, slot, (uintptr_t)rms_populate_node_guard, page);
            installed |= 2u;
        }
    }
    if (installed)
        fprintf(stderr, "engine-ui-hook: waveform guards installed (0x%x)\n", installed);
}

static uint32_t stems_feature_jump[2];
static uint32_t config_jump[2];
static uint32_t shadow_sync_play_jump[2];
static uint32_t reverb_time_jump[2]; // #207, see reverb_time.h

static void *rx_code(const void *code, size_t size, size_t page) {
    void *stub = mmap(NULL, page, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (stub == MAP_FAILED) _exit(127);
    memcpy(stub, code, size);
    if (mprotect(stub, page, PROT_READ | PROT_EXEC)) _exit(127);
    __builtin___clear_cache(stub, (char *)stub + size);
    return stub;
}

typedef void (*dsp_event_fn)(void *, const void *);
typedef void (*dsp_process_fn)(void *, float *const *, float *const *, uint32_t);
enum {
    DSP_TURN_OFF, DSP_TURN_ON, DSP_SWITCH, DSP_CHANGE, DSP_ENABLE,
    DSP_MIX, DSP_PARAMETER, DSP_NUDGE, DSP_TEMPO, DSP_JUMP, DSP_RAMP_TIME, DSP_MOTOR_RAMP_TIME,
    DSP_SAMPLER_IMMEDIATE, DSP_SAMPLER_STOP, DSP_SAMPLER_PLAY,
    DSP_AUTOGATE, DSP_COMMON, DSP_DUB_ECHO, DSP_WASH, DSP_FLANGER, DSP_MASTER, DSP_HOOK_COUNT
};
static void *dsp_originals[DSP_HOOK_COUNT];
#if !defined(__aarch64__)
static uintptr_t px_engine_base;
static uintptr_t px_vtable_rva = 0x2b21eec;
static uintptr_t px_flanger_rva = 0xf1ab24;
static void *px_destructor_original;
static void *px_rate_original;
/* Rate can arrive before the Mix binding handshake. Keep the last Flanger
 * value per live owner, including while a stock effect is selected. */
static struct { void *owner; unsigned value; } px_rates[SC_PFX_UNITS];
static float px_rate_value(void *owner) {
    if (!owner) return 0.5f;
    for (unsigned i = 0; i < SC_PFX_UNITS; ++i)
        if (__atomic_load_n(&px_rates[i].owner, __ATOMIC_ACQUIRE) == owner)
            return sc_pfx_float(__atomic_load_n(&px_rates[i].value, __ATOMIC_ACQUIRE));
    return 0.5f; /* No native Rate event yet: neutral PX timing. */
}
static void px_rate_remember(void *owner, float value) {
    if (!owner) return;
    for (unsigned i = 0; i < SC_PFX_UNITS; ++i)
        if (__atomic_load_n(&px_rates[i].owner, __ATOMIC_ACQUIRE) == owner) {
            __atomic_store_n(&px_rates[i].value, sc_pfx_bits(value), __ATOMIC_RELEASE);
            return;
        }
    for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
        void *empty = NULL;
        /* Reserve before publishing the owner so a reader never sees an
         * uninitialized value. Native control events share the DSP thread. */
        if (__atomic_compare_exchange_n(&px_rates[i].owner, &empty, (void *)1, 0,
                                        __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) {
            __atomic_store_n(&px_rates[i].value, sc_pfx_bits(value), __ATOMIC_RELAXED);
            __atomic_store_n(&px_rates[i].owner, owner, __ATOMIC_RELEASE);
            return;
        }
    }
}
static void hook_px_destroy(void *self) {
    if (self) {
        sc_pfx_forget_owner(self);
        for (unsigned i = 0; i < SC_PFX_UNITS; ++i)
            if (__atomic_load_n(&px_rates[i].owner, __ATOMIC_ACQUIRE) == self)
                __atomic_store_n(&px_rates[i].owner, NULL, __ATOMIC_RELEASE);
    }
    ((void (*)(void *))px_destructor_original)(self);
}

static void *px_carrier(void *owner) {
    if (!owner) return NULL;
    uintptr_t vtable;
    memcpy(&vtable, owner, sizeof vtable);
    if (vtable != px_engine_base + px_vtable_rva) return NULL;
    void *collection;
    memcpy(&collection, (char *)owner + 0x28, sizeof collection);
    if (!collection) return NULL;
    uintptr_t begin, end;
    memcpy(&begin, (char *)collection + 4, 4);
    memcpy(&end, (char *)collection + 8, 4);
    if (!begin || end < begin || (begin & 3) || (end & 3) || end - begin > 128 * 4) return NULL;
    void *found = NULL;
    for (uintptr_t at = begin; at < end; at += 4) {
        void *effect; uintptr_t vt, process; const char *name; uint32_t length;
        memcpy(&effect, (void *)at, 4);
        if (!effect) continue;
        memcpy(&vt, effect, 4);
        memcpy(&process, (void *)(vt + 8), 4);
        if (process != px_engine_base + px_flanger_rva) continue;
        memcpy(&name, (char *)effect + 0x28, 4);
        memcpy(&length, (char *)effect + 0x2c, 4);
        if (length != 7 || !name || memcmp(name, "Flanger", 7)) continue;
        if (found) return NULL;
        found = effect;
    }
    return found;
}

static int px_is_carrier(void *owner) {
    if (!owner) return 0;
    const char *name = NULL; uint32_t length;
    memcpy(&name, (char *)owner + 0x294, 4);
    memcpy(&length, (char *)owner + 0x298, 4);
    return length == 7 && name && !memcmp(name, "Flanger", 7);
}

static void px_restore(struct sc_pfx_route *r) {
    if (!__atomic_exchange_n(&r->native_override, 0, __ATOMIC_ACQ_REL)) return;
    void *h = __atomic_load_n(&r->mix_handler, __ATOMIC_ACQUIRE);
    if (!h) return;
    unsigned char event[16] = {0};
    unsigned mix = __atomic_load_n(&r->mix, __ATOMIC_ACQUIRE);
    memcpy(event + 0x0c, &mix, 4);
    ((dsp_event_fn)dsp_originals[DSP_MIX])(h, event);
    __atomic_store_n(&r->restore_mix, 0, __ATOMIC_RELEASE);
}

static void px_restore_owner(void *owner) {
    if (!owner) return;
    for (unsigned i = 0; i < SC_PFX_UNITS; ++i)
        if (__atomic_load_n(&sc_pfx_routes[i].native_owner, __ATOMIC_ACQUIRE) == owner)
            px_restore(&sc_pfx_routes[i]);
}
#endif

static void *dsp_bound_owner(void *handler) {
    if (!handler) return NULL;
    // MemberFunctionHandler owns a bound object and a two-word member pointer.
    // r0 at this entry is the handler, not the bound object. Keep it intact for
    // the original dispatcher, including its virtual-function/this-adjustment path.
#if defined(__aarch64__) || UINTPTR_MAX == UINT64_MAX
    uint64_t owner; // AZ04 / 64-bit host: owner +24, adjustment +40 (x5 + (x3 >> 1) in the thunks)
    int64_t adjustment;
    memcpy(&owner, (char *)handler + 24, sizeof owner);
    memcpy(&adjustment, (char *)handler + 40, sizeof adjustment);
#else
    uint32_t owner;
    int32_t adjustment;
    memcpy(&owner, (char *)handler + 0x0c, sizeof owner);
    memcpy(&adjustment, (char *)handler + 0x14, sizeof adjustment);
#endif
    if (!owner) return NULL;
    return (void *)((uintptr_t)owner + (adjustment >> 1));
}

#if !defined(__aarch64__)
static void hook_px_rate(void *handler, const void *event) {
    /* Preserve every native event, including stock effects and their full
     * Rate range. This dispatcher is installed only in the verified PX scope. */
    ((dsp_event_fn)px_rate_original)(handler, event);
    if (!fx_selector_supported || !event) return;
    const char *name = NULL; uint32_t length, index;
    memcpy(&name, (const char *)event + 8, 4);
    memcpy(&length, (const char *)event + 12, 4);
    memcpy(&index, (const char *)event + 0x24, 4);
    if (length != 7 || !name || memcmp(name, "Flanger", 7) || index > 10) return;
    void *owner = dsp_bound_owner(handler);
    /* The stock Flanger has 11 ascending beat choices. PX uses their relative
     * positions across its existing timing range, without tempo sync. */
    float value = (float)index / 10.0f;
    px_rate_remember(owner, value);
    sc_pfx_control(owner, 2, value);
}
#endif

static void dsp_transition(unsigned slot, uint32_t kind, void *handler, const void *event) {
#if !defined(__aarch64__)
    if (fx_selector_supported && (slot == DSP_SWITCH || slot == DSP_CHANGE)) {
        px_restore_owner(dsp_bound_owner(handler));
        sc_pfx_unbind_owner(dsp_bound_owner(handler));
    }
#endif
#if !defined(__aarch64__)
    if (fx_selector_supported && (slot == DSP_TURN_OFF || slot == DSP_TURN_ON))
        sc_pfx_reset_owner(dsp_bound_owner(handler));
#endif
    sc_dsp_fx_mark_transition(dsp_bound_owner(handler), kind);
    ((dsp_event_fn)dsp_originals[slot])(handler, event);
}

#define DSP_TRANSITION(name, slot, kind) \
    static void name(void *handler, const void *event) { dsp_transition(slot, kind, handler, event); }
DSP_TRANSITION(hook_fx_turn_off, DSP_TURN_OFF, SC_DSP_FX_TRANSITION_TURN_OFF)
DSP_TRANSITION(hook_fx_turn_on, DSP_TURN_ON, SC_DSP_FX_TRANSITION_TURN_ON)
DSP_TRANSITION(hook_fx_switch, DSP_SWITCH, SC_DSP_FX_TRANSITION_SWITCH)
DSP_TRANSITION(hook_fx_change, DSP_CHANGE, SC_DSP_FX_TRANSITION_CHANGE)
DSP_TRANSITION(hook_fx_enable, DSP_ENABLE, SC_DSP_FX_TRANSITION_ENABLE)
#undef DSP_TRANSITION

static void dsp_finite_event(unsigned slot, size_t offset, int is_double,
                             void *handler, const void *event) {
    if (!event) return;
    // Do not use the sanitizing sc_dsp_read_* helpers: NaN must be rejected,
    // rather than turned into a valid zero-valued control event.
    if (is_double) {
        double value;
        memcpy(&value, (const char *)event + offset, sizeof value);
        if (!sc_dsp_finite_f64(value) || (slot == DSP_TEMPO && value <= 0.0)) return;
        if ((slot == DSP_RAMP_TIME || slot == DSP_MOTOR_RAMP_TIME) && value < 0.0) return;
    } else {
        float value;
        memcpy(&value, (const char *)event + offset, sizeof value);
        if (!sc_dsp_finite_f32(value)) return;
#if !defined(__aarch64__)
        if (fx_selector_supported && (slot == DSP_MIX || slot == DSP_PARAMETER)) {
            void *owner = dsp_bound_owner(handler);
            if (slot == DSP_MIX && sc_pfx_challenge(owner, value)) {
                for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
                    struct sc_pfx_route *r = &sc_pfx_routes[i];
                    if (__atomic_load_n(&r->owner, __ATOMIC_ACQUIRE) != owner) continue;
                    void *carrier = px_carrier(owner);
                    if (!carrier) { sc_pfx_unbind_owner(owner); break; }
                    __atomic_store_n(&r->mix_handler, handler, __ATOMIC_RELEASE);
                    __atomic_store_n(&r->native_owner, owner, __ATOMIC_RELEASE);
                    __atomic_store_n(&r->input_a, (char *)owner + 0x30 + 0xf8, __ATOMIC_RELEASE);
                    __atomic_store_n(&r->input_b, (char *)owner + 0x160 + 0xf8, __ATOMIC_RELEASE);
                    __atomic_store_n(&r->time, sc_pfx_bits(px_rate_value(owner)), __ATOMIC_RELEASE);
                    sc_pfx_bind(i, owner, carrier);
                }
                return;
            }
            int target_parameter = 1;
            if (slot == DSP_PARAMETER) {
                const char *name = NULL; uint32_t length;
                memcpy(&name, (const char *)event + 8, 4);
                memcpy(&length, (const char *)event + 12, 4);
                target_parameter = length == 7 && name && !memcmp(name, "Flanger", 7);
            }
            if (target_parameter) sc_pfx_control(owner, slot == DSP_MIX ? 0 : 1, value);
            if (slot == DSP_MIX) for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
                struct sc_pfx_route *r = &sc_pfx_routes[i];
                if (__atomic_load_n(&r->native_owner, __ATOMIC_ACQUIRE) != owner) continue;
                if (!(__atomic_load_n(&r->route, __ATOMIC_ACQUIRE) & 7) ||
                    !__atomic_load_n(&r->bound, __ATOMIC_ACQUIRE)) {
                    __atomic_store_n(&r->mix, sc_pfx_bits(value), __ATOMIC_RELEASE);
                    __atomic_store_n(&r->native_override, 0, __ATOMIC_RELEASE);
                    __atomic_store_n(&r->restore_mix, 0, __ATOMIC_RELEASE);
                }
            }
            if (slot == DSP_MIX) for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
                struct sc_pfx_route *r = &sc_pfx_routes[i];
                if (__atomic_load_n(&r->owner, __ATOMIC_ACQUIRE) != owner) continue;
                unsigned route = __atomic_load_n(&r->route, __ATOMIC_ACQUIRE);
                if (!(route & 7) || !__atomic_load_n(&r->bound, __ATOMIC_ACQUIRE) || !px_is_carrier(owner)) continue;
                unsigned char copy[16];
                const float one = 1.0f;
                memcpy(copy, event, sizeof copy);
                memcpy(copy + 0x0c, &one, 4);
                __atomic_store_n(&r->mix_handler, handler, __ATOMIC_RELEASE);
                __atomic_store_n(&r->native_owner, owner, __ATOMIC_RELEASE);
                sc_pfx_activate(r);
                // Our DSP owns Wet/Dry. Keep the stock carrier's surrounding
                // processor at unity, avoiding a second application of Mix.
                ((dsp_event_fn)dsp_originals[slot])(handler, copy);
                if (!(__atomic_load_n(&r->route, __ATOMIC_ACQUIRE) & 7) ||
                    !__atomic_load_n(&r->bound, __ATOMIC_ACQUIRE))
                    __atomic_store_n(&r->restore_mix, 1, __ATOMIC_RELEASE);
                return;
            }
        }
#endif
    }
    ((dsp_event_fn)dsp_originals[slot])(handler, event);
}

#if defined(__aarch64__)
// Verified against AZ04 5.3.0 Engine (04033591...): Mix 0xf30444 [x1,#24],
// Parameter 0xf303b0 [x3,#48], Nudge 0x17a1ec0 / Tempo 0x17bbcec /
// Jump 0x17adba0 / RampTime 0x17a2a48 / MotorRampTime 0xeace40 [x1,#16].
enum { DSP_MIX_OFF = 0x18, DSP_PARAM_OFF = 0x30, DSP_DOUBLE_OFF = 0x10 };
#else
enum { DSP_MIX_OFF = 0x0c, DSP_PARAM_OFF = 0x20, DSP_DOUBLE_OFF = 0x08 };
#endif
static void hook_fx_mix(void *h, const void *e) { dsp_finite_event(DSP_MIX, DSP_MIX_OFF, 0, h, e); }
static void hook_fx_parameter(void *h, const void *e) { dsp_finite_event(DSP_PARAMETER, DSP_PARAM_OFF, 0, h, e); }
static void hook_playback_nudge(void *h, const void *e) { dsp_finite_event(DSP_NUDGE, DSP_DOUBLE_OFF, 1, h, e); }
static void hook_playback_tempo(void *h, const void *e) { dsp_finite_event(DSP_TEMPO, DSP_DOUBLE_OFF, 1, h, e); }
static void hook_time_stretch_jump(void *h, const void *e) { dsp_finite_event(DSP_JUMP, DSP_DOUBLE_OFF, 1, h, e); }
static void hook_ramp_time(void *h, const void *e) { dsp_finite_event(DSP_RAMP_TIME, DSP_DOUBLE_OFF, 1, h, e); }
static void hook_motor_ramp_time(void *h, const void *e) { dsp_finite_event(DSP_MOTOR_RAMP_TIME, DSP_DOUBLE_OFF, 1, h, e); }

static void dsp_sampler_event(unsigned slot, uint32_t kind, void *handler, const void *event) {
    sc_dsp_sampler_mark_event(dsp_bound_owner(handler), kind);
    ((dsp_event_fn)dsp_originals[slot])(handler, event);
}

static void hook_sampler_immediate(void *h, const void *e) {
    dsp_sampler_event(DSP_SAMPLER_IMMEDIATE, SC_DSP_SAMPLER_STOP_IMMEDIATELY, h, e);
}
static void hook_sampler_stop(void *h, const void *e) {
    dsp_sampler_event(DSP_SAMPLER_STOP, SC_DSP_SAMPLER_STOP, h, e);
}
static void hook_sampler_play(void *h, const void *e) {
    dsp_sampler_event(DSP_SAMPLER_PLAY, SC_DSP_SAMPLER_PLAY, h, e);
}

static void hook_dub_echo(void *self, float *const *in, float *const *out, uint32_t frames) {
    ((dsp_process_fn)dsp_originals[DSP_DUB_ECHO])(self, in, out, frames);
    sc_dsp_sweep_fx_post_process(self, in, frames);
}

static void hook_wash(void *self, float *const *in, float *const *out, uint32_t frames) {
    ((dsp_process_fn)dsp_originals[DSP_WASH])(self, in, out, frames);
    sc_dsp_sweep_fx_post_process(self, in, frames);
}

static void hook_autogate_process(void *self, float *const *input, float *const *output, uint32_t frames) {
    sc_dsp_autogate_pre_process(self, frames);
    ((dsp_process_fn)dsp_originals[DSP_AUTOGATE])(self, input, output, frames);
}

// Effects::Flanger::process, shared by Flanger, FlangerPositive and
// FlangerNegative (their vtables are its only references). It works in place
// on `input` and tail-calls the common chain with (input, input), so `input`
// holds the final block on return (#54).
#if defined(__aarch64__)
// Keep AZ04's existing opaque third-argument ABI until separately verified.
static void hook_flanger(void *self, float *const *input, float *const *output, uint32_t frames) {
    float dry = sc_dsp_block_energy(input, frames);
    ((dsp_process_fn)dsp_originals[DSP_FLANGER])(self, input, output, frames);
    sc_dsp_makeup_apply(self, input, frames, dry);
}
#else
typedef void (*dsp_effect_fn)(void *, float *const *, int, uint32_t);
static void hook_flanger(void *self, float *const *input, float *const *output, uint32_t frames) {
    if (!fx_selector_supported) {
        /* Unverified armhf builds/boards retain the original opaque ABI/body. */
        float dry = sc_dsp_block_energy(input, frames);
        ((dsp_process_fn)dsp_originals[DSP_FLANGER])(self, input, output, frames);
        sc_dsp_makeup_apply(self, input, frames, dry);
        return;
    }
    int channels = (int)(uintptr_t)output; /* verified JP07/JC11 5.3.0 only */
    {
        // A disabled mapping can still have a deferred stock-Mix restoration.
        // This executes on the original DSP thread, never the polling worker.
        for (unsigned i = 0; i < SC_PFX_UNITS; ++i) {
            struct sc_pfx_route *r = &sc_pfx_routes[i];
            if (__atomic_load_n(&r->effect, __ATOMIC_ACQUIRE) == self &&
                __atomic_exchange_n(&r->restore_mix, 0, __ATOMIC_ACQ_REL)) px_restore(r);
        }
        unsigned mode;
        struct sc_pfx_route *r = channels == 2 && input && input[0] && input[1] ? sc_pfx_enter_input(self, (void *)input, &mode) : NULL;
        if (r) {
            if (__atomic_load_n(&r->native_override, __ATOMIC_ACQUIRE)) {
                unsigned reset = __atomic_load_n(&r->reset_epoch, __ATOMIC_ACQUIRE);
                if (r->audio_effect != self || r->audio_epoch != r->render_epoch || r->audio_reset != reset) {
                    sc_pfx_instance_reset(&r->dsp);
                    r->audio_effect = self; r->audio_epoch = r->render_epoch; r->audio_reset = reset;
                }
                float mix = sc_pfx_float(__atomic_load_n(&r->mix, __ATOMIC_ACQUIRE));
                float param = sc_pfx_float(__atomic_load_n(&r->parameter, __ATOMIC_ACQUIRE));
                float time = sc_pfx_float(__atomic_load_n(&r->time, __ATOMIC_ACQUIRE));
                unsigned ms = __atomic_load_n(&pfx_time_ms, __ATOMIC_ACQUIRE);
                if (ms || r->dsp.time_ms) r->dsp.time_ms = ms;
                (void)sc_pfx_process(&r->dsp, input[0], input[1], frames, (int)mode, time, param, mix);
                sc_pfx_leave(r);
                /* No READY bank after rapid resets: reset Wet is zero. The
                 * Mix=1 processor must receive untouched dry input, never a
                 * full-wet native Flanger burst while the worker prepares. */
                return;
            }
            sc_pfx_leave(r);
        }
    }
    float dry = channels == 2 ? sc_dsp_block_energy(input, frames) : 0.0f;
    ((dsp_effect_fn)dsp_originals[DSP_FLANGER])(self, input, channels, frames);
    if (channels == 2) sc_dsp_makeup_apply(self, input, frames, dry);
}
#endif

// airHost's device callback (5.0.4 0x1462a6c, 5.3.0 0xc77934): it zeroes and
// then fills Engine's planar float outputs, before the resampler and the S32_LE
// conversion clip them, so this is the true master bus (#58). Every stereo pair
// gets its own linked limiter. The callback runs on the one audio thread.
typedef uint32_t (*audio_callback_fn)(void *, void *, int, const float *const *, int, float *const *, int);
static struct sc_lim master_lim[8];
static struct sc_gain master_gain[8];
// #49: in the 4-deck layout a player's 4-channel device (two stereo pairs) leaves
// decks 3 and 4 without output buffers, and Engine skips rendering them ("Mixer
// skipped ... unassigned output buffer"): their playheads stand still. All four
// render into scratch pairs (deck n into pair n-1); the deck's role (four_deck_role)
// picks which deck each of the card's pairs (RCA A, RCA B) plays. The other decks
// show and advance but stay silent here: another player or a CDJ plays them.
#define FOUR_DECK_PAD_FRAMES 8192
static float four_deck_pad[8][FOUR_DECK_PAD_FRAMES];
static int four_deck_pad_on;
static signed char four_deck_route[2] = {0, 1}; // deck (0-3) on RCA A and RCA B, -1 silent
// Bluetooth output: Engine's own A2DP source (BluetoothSignalSender, switched on by Config.audio.hasBluetoothOutput) is
// called inside the master callback, on its thread, once per block, with a pair nobody fills. bt_out=<pair> in
// settings.conf picks the output pair that replaces it (default 0: Master, or a player's Layer A; there is no off).
// Nothing is processed unless the encoder runs (one clock read a callback measures the callback's rate meanwhile):
// sbc_encode counts its calls, and with no speaker connected Engine's own feed goes through as it always did. The
// sender is called before rendering; remember it and hand over the finished block before this callback returns.
// The sender does not resample: the SBC stream has the rate BlueZ negotiated (44.1 kHz when the speaker offers both;
// sbc_encode reports it) while the callback runs at its own rate (48 kHz on a Gen-1 player, measured on the wall clock).
// A render of 88.2 kHz or more is halved by an 11-tap half-band, a 29-tap low-pass at 20.5 kHz keeps what a lower stream rate cannot carry from folding down, and a
// Catmull-Rom interpolation brings the result to the stream rate. Every frame is saturated last: the sender converts
// float to s16 without clipping, and the filters overshoot. A new source, render rate or stream rate restarts the
// filters and fades in from the last frame handed over.
#define BT_BLOCK 4096                    // longest render block carried
#define BT_OUT (BT_BLOCK + BT_BLOCK / 8) // its frames at the stream rate; 44.1 -> 48 kHz adds 9%
#define BT_HIST 10                       // half-band: taps +-5 around a sample
#define BT_TAPS 29                       // low-pass
#define BT_FADE 128                      // frames a new source, rate or speaker takes to come in
#define BT_IDLE 64                       // master callbacks without an encoder call: nobody listens
static void (*bt_send_orig)(void *, const float *const *, int);
static void *bt_send_self;
static int bt_send_seen;                       // sender called during this master callback
static void bt_flush(void *self);
static float bt_buf[2][2 * BT_OUT];            // stream-rate frames the sender has not taken yet,
static int bt_pend;                            // and how many
static float bt_x[2][BT_HIST + BT_BLOCK];      // render-rate input behind the last BT_HIST samples
static float bt_h[2][BT_TAPS - 1 + BT_BLOCK];  // half-band output (or the render) behind its last BT_TAPS-1 samples
static float bt_y[2][3 + BT_BLOCK];            // low-passed, behind its last 3
static int bt_phase;                           // 0 or 1: input samples to skip before the next half-band output
static int bt_ip = -2;                         // position of the next stream frame in bt_y, relative to the block
static unsigned bt_rem;                        // its fraction, in 1/stream-rate input samples
static int bt_pair = -1;                       // the pair, input rate and stream rate that state belongs to
static unsigned bt_in, bt_rate;
static float bt_last[2], bt_from[2];           // the last frame produced; the one a fade-in starts from
static int bt_fade;                            // fade-in frames left
static unsigned bt_encodes, bt_seen;           // sbc_encode calls (encoder thread); the count at the last callback
static int bt_idle = BT_IDLE;                  // callbacks since the encoder last ran; BT_IDLE: nobody listens
static unsigned bt_render, bt_cand;            // the callback's rate, measured on the wall clock (0: not yet), and the last window's
static unsigned long long bt_m_ns, bt_m_frames; // that window: its start, and the frames of the callbacks after the first
static unsigned stream_rate;                   // SBC rate of the A2DP stream: 0 until the first encode, then 16, 32, 44.1 or 48 kHz

// libsbc reinitialises bitpool to 32; its A2DP parser sets the format but ignores the negotiated bitpool
// range. Set it before Engine asks for the encoded frame length: the high-quality default a phone stack
// streams (BlueZ's a2dp_default_bitpool: 53 up to 44.1 kHz, 51 at 48 kHz, 31 / 29 in mono and dual channel,
// where the bitpool is per channel), not the sink's maximum, which can be 250 (1.4 Mbit/s at 44.1 kHz).
// A lower sink maximum wins, and so does a minimum above the default.
HF_INTERPOSE(HF_BLUETOOTH)
int sbc_reinit_a2dp(void *sbc, unsigned long flags, const void *config, size_t len) {
    static void *cache;
    int (*real)(void *, unsigned long, const void *, size_t) = next_symbol(&cache, "sbc_reinit_a2dp");
    if (!real) return -ENOSYS;
    int rc = real(sbc, flags, config, len);
    if (!rc && is_engine() && hf_on(HF_BLUETOOTH)) {
        const uint8_t *c = config; // real validates the four-byte SBC format
        unsigned limit = (c[0] & 0x0c ? 16u : 32u) * (c[1] & 0x08 ? 4u : 8u);
        if (c[2] < 2 || c[2] > c[3] || c[3] > 250 || c[2] > limit) return -EINVAL;
        unsigned hq = c[0] & 0x10 ? (c[0] & 0x0c ? 29u : 51u) : (c[0] & 0x20 && c[0] & 0x0c ? 31u : 53u);
        unsigned bitpool = c[3] < hq ? c[3] : hq;
        if (bitpool < c[2]) bitpool = c[2];
        ((uint8_t *)sbc)[sizeof(unsigned long) + 5] = (uint8_t)bitpool;
        fprintf(stderr, "engine-ui-hook: SBC bitpool %u (sink offers %u..%u)\n", bitpool, c[2], c[3]);
    }
    return rc;
}

// libsbc's sbc_t starts with `unsigned long flags; uint8_t frequency;` (0..3 = 16, 32, 44.1, 48 kHz).
static void bt_encoded(const void *sbc) {
    static const unsigned hz[4] = {16000, 32000, 44100, 48000};
    unsigned f = ((const uint8_t *)sbc)[sizeof(unsigned long)];
    if (f >= 4) return; // not a libsbc rate: not a heartbeat, so stream_rate is nonzero whenever the callback sees one
    if (hz[f] != __atomic_exchange_n(&stream_rate, hz[f], __ATOMIC_RELAXED))
        fprintf(stderr, "engine-ui-hook: Bluetooth stream %u Hz\n", hz[f]);
    __atomic_add_fetch(&bt_encodes, 1, __ATOMIC_RELEASE);
}

HF_INTERPOSE(HF_BLUETOOTH)
ssize_t sbc_encode(void *sbc, const void *input, size_t input_len, void *output, size_t output_len, ssize_t *written) {
    static void *real_cache;
    if (sbc && is_engine() && hf_on(HF_BLUETOOTH)) bt_encoded(sbc);
    ssize_t (*real)(void *, const void *, size_t, void *, size_t, ssize_t *) = next_symbol(&real_cache, "sbc_encode");
    if (!real) return -ENOSYS;
    return real(sbc, input, input_len, output, output_len, written);
}

// Saturates to +-1 (the sender wraps what is past full scale); anything that is not a number is silence.
static float bt_sat(float v) { return v > 1.0f ? 1.0f : v < -1.0f ? -1.0f : v == v ? v : 0.0f; }

// Another source, render rate or stream rate: the filters start as if the new block's first frame had always been
// there, and the next frames come in from the last one produced.
static void bt_reset(int pair, unsigned in, unsigned rate, int halve) {
    for (int c = 0; c < 2; c++) {
        float x0 = halve ? bt_x[c][BT_HIST] : bt_h[c][BT_TAPS - 1];
        for (int i = 0; i < BT_HIST; i++) bt_x[c][i] = x0;
        for (int i = 0; i < BT_TAPS - 1; i++) bt_h[c][i] = x0;
        for (int i = 0; i < 3; i++) bt_y[c][i] = x0;
        bt_from[c] = bt_last[c];
    }
    bt_phase = 0; bt_ip = -2; bt_rem = 0; bt_fade = BT_FADE;
    bt_pair = pair; bt_in = in; bt_rate = rate;
}

// Nobody listens: drop what waits, and start the next speaker from silence.
static void bt_off(void) {
    bt_pend = 0; bt_rate = 0;
    bt_last[0] = bt_last[1] = 0.0f;
}

// Halves bt_x (the previous block's last BT_HIST samples, then n new ones) into bt_h: y = x/2 centred on every
// second sample, taps +-1, +-3, +-5. bt_phase carries an odd split across blocks. Returns the outputs.
static int bt_halve(int n) {
    static const float c1 = 0.2918f, c3 = -0.0441f, c5 = 0.0023f;
    int count = 0, p = BT_HIST / 2 + bt_phase;
    for (; p + BT_HIST / 2 < BT_HIST + n; p += 2, count++)
        for (int c = 0; c < 2; c++) {
            const float *x = bt_x[c];
            bt_h[c][BT_TAPS - 1 + count] = 0.5f * x[p] + c1 * (x[p - 1] + x[p + 1]) + c3 * (x[p - 3] + x[p + 3]) + c5 * (x[p - 5] + x[p + 5]);
        }
    bt_phase = p - n - BT_HIST / 2;
    for (int c = 0; c < 2; c++)
        for (int i = 0; i < BT_HIST; i++) bt_x[c][i] = bt_x[c][n + i];
    return count;
}

// The m frames in bt_h into bt_y: through the low-pass (a stream below the input rate), or as they are.
static void bt_lowpass(int m, int lowpass) {
    // Kaiser 4.0, cutoff 20.5 kHz at 48 kHz: flat to 18 kHz, -3.4 dB at 20 kHz, -23 dB at 22.05 kHz, -58 dB from 23 kHz.
    static const float h[BT_TAPS / 2 + 1] = {-0.00026274f, -0.00113703f, 0.00394938f, -0.00782638f, 0.01161028f, -0.01338495f, 0.01083794f,
                                              -0.00188502f, -0.01460163f, 0.03819024f, -0.06663593f, 0.09611627f, -0.12194986f, 0.13963411f, 0.85469065f};
    for (int c = 0; c < 2; c++) {
        float *s = bt_h[c], *y = bt_y[c] + 3;
        for (int k = 0; k < m; k++) {
            if (lowpass) {
                float a = h[BT_TAPS / 2] * s[k + BT_TAPS / 2];
                for (int j = 0; j < BT_TAPS / 2; j++) a += h[j] * (s[k + j] + s[k + BT_TAPS - 1 - j]);
                y[k] = a;
            } else {
                y[k] = s[k + BT_TAPS - 1];
            }
        }
        for (int i = 0; i < BT_TAPS - 1; i++) s[i] = s[m + i];
    }
}

// Catmull-Rom from the m frames in bt_y (at in_rate) to the end of bt_buf at the stream rate; the position and its
// fraction carry across blocks, so the result does not depend on how the render was cut. Equal rates copy, two frames late.
static void bt_resample(int m, unsigned in_rate, unsigned rate) {
    int count = 0, ip = bt_ip;
    unsigned rem = bt_rem;
    for (; ip < m - 2 && count < BT_OUT; count++) {
        float t = (float)rem / (float)rate, w = 1.0f;
        if (bt_fade) w = 1.0f - (float)bt_fade-- / (float)BT_FADE;
        for (int c = 0; c < 2; c++) {
            const float *y = bt_y[c] + 3 + ip;
            float v = y[0] + 0.5f * t * (y[1] - y[-1] + t * (2 * y[-1] - 5 * y[0] + 4 * y[1] - y[2] + t * (3 * (y[0] - y[1]) + y[2] - y[-1])));
            if (w < 1.0f) v = bt_from[c] + (v - bt_from[c]) * w;
            bt_buf[c][bt_pend + count] = bt_sat(v);
        }
        rem += in_rate;
        ip += (int)(rem / rate);
        rem %= rate;
    }
    bt_ip = ip - m; // >= -2: the loop ends at ip >= m - 2, and BT_OUT holds BT_BLOCK frames at the highest ratio
    bt_rem = rem;
    for (int c = 0; c < 2; c++) {
        for (int i = 0; i < 3; i++) bt_y[c][i] = bt_y[c][m + i];
        if (count) bt_last[c] = bt_buf[c][bt_pend + count - 1];
    }
    bt_pend += count;
}

#ifdef ENGINE_UI_HOOK_TEST
unsigned long long (*hook_test_clock)(void); // tests: the clock the callbacks run on
#endif
static unsigned long long bt_now(void) {
#ifdef ENGINE_UI_HOOK_TEST
    if (hook_test_clock) return hook_test_clock();
#endif
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (unsigned long long)t.tv_sec * 1000000000ull + (unsigned long long)t.tv_nsec;
}

// The rate the master callback runs at, from its frames over the wall clock: Engine renders at 48 kHz while ALSA is at
// 96 kHz on a Gen-1 player (225 frames, 213 times a second), so the device says nothing about it. A half-second window is
// snapped to the rates Engine uses, and a new value has to come twice in a row, so a callback that stalled once changes
// nothing. It runs whether or not a speaker listens, so the first one is heard from its first block; 0 until the first answer.
static unsigned bt_measure(int frames) {
    if (frames <= 0) return bt_render;
    static const unsigned rates[] = {44100, 48000, 88200, 96000};
    unsigned long long now = bt_now();
    if (!bt_m_ns) {
        bt_m_ns = now;
        bt_m_frames = 0;
    } else {
        bt_m_frames += (unsigned long long)frames;
        if (now - bt_m_ns >= 500000000ull) {
            unsigned long long hz = bt_m_frames * 1000000000ull / (now - bt_m_ns), snapped = 0;
            for (unsigned i = 0; i < sizeof rates / sizeof *rates; i++)
                if (hz * 100 > (unsigned long long)rates[i] * 98 && hz * 100 < (unsigned long long)rates[i] * 102) snapped = rates[i];
            if (snapped && snapped == bt_cand) bt_render = (unsigned)snapped;
            bt_cand = (unsigned)snapped;
            bt_m_ns = 0;
        }
    }
    return bt_render;
}

// After the master callback: the pair bt_out= picks, brought to the stream rate and appended to bt_buf.
static void bt_capture(int channels, float *const *out, int frames, unsigned render) {
    int pair = __atomic_load_n(&bt_out_pair, __ATOMIC_RELAXED);
    if (pair >= channels / 2) pair = 0; // a pair this output does not have: the first (bt_out= is never negative; pair * 2 would overflow)
    if (channels < 2 || frames <= 0 || frames > BT_BLOCK || !out[pair * 2] || !out[pair * 2 + 1]) {
        bt_rate = 0; // a block is missing: start over, with a fade, at the next one
        return;
    }
    unsigned rate = __atomic_load_n(&stream_rate, __ATOMIC_RELAXED);
    int halve = render >= 88200;
    unsigned in = halve ? render / 2 : render;
    if (bt_pend > BT_OUT) bt_pend = 0; // the sender is not taking them: never grow
    for (int c = 0; c < 2; c++) {
        const float *src = out[pair * 2 + c];
        float *dst = halve ? bt_x[c] + BT_HIST : bt_h[c] + BT_TAPS - 1;
        memcpy(dst, src, (size_t)frames * sizeof(float)); // FIR: a NaN or an overshoot leaves within 43 frames, bt_resample saturates
    }
    if (pair != bt_pair || in != bt_in || rate != bt_rate) bt_reset(pair, in, rate, halve);
    int m = halve ? bt_halve(frames) : frames;
    bt_lowpass(m, in > rate);
    bt_resample(m, in, rate);
}

static uint32_t hook_master_output(void *host, void *context, int in_channels, const float *const *in,
                                   int out_channels, float *const *out, int frames) {
    audio_callback_fn orig = (audio_callback_fn)dsp_originals[DSP_MASTER];
    uint32_t rc;
    bt_send_seen = 0;
    unsigned encodes = __atomic_load_n(&bt_encodes, __ATOMIC_ACQUIRE);
    bt_idle = encodes != bt_seen ? 0 : bt_idle < BT_IDLE ? bt_idle + 1 : BT_IDLE;
    bt_seen = encodes;
    if (bt_idle == BT_IDLE) bt_off();
    if (four_deck_pad_on && out_channels == 4 && out && frames > 0 && frames <= FOUR_DECK_PAD_FRAMES) {
        float *padded[8];
        for (int ch = 0; ch < 8; ch++) padded[ch] = four_deck_pad[ch];
        rc = orig(host, context, in_channels, in, 8, padded, frames);
        for (int ch = 0; ch < 4; ch++) {
            if (!out[ch]) continue;
            int deck = four_deck_route[ch / 2];
            if (deck < 0) memset(out[ch], 0, (size_t)frames * sizeof(float));
            else memcpy(out[ch], four_deck_pad[deck * 2 + ch % 2], (size_t)frames * sizeof(float));
        }
    } else {
        rc = orig(host, context, in_channels, in, out_channels, out, frames);
    }
    // #336 S13: always scrub NaN/Inf on the master bus before Auto-Gain,
    // soft limiter, native 5.4.0 FFmpegResampler, and S32_LE DAC conversion.
    if (out && frames > 0) sc_dsp_sanitize_master_planar(out, out_channels, frames);
    int gain = __atomic_load_n(&gain_enabled, __ATOMIC_RELAXED);
    unsigned rate = __atomic_load_n(&master_rate, __ATOMIC_ACQUIRE);
    // Auto-Gain (#64) always runs into the limiter, so a boost never clips.
    if ((gain || __atomic_load_n(&lim_enabled, __ATOMIC_RELAXED)) && out && frames > 0)
        for (int ch = 0; ch < out_channels && ch < 16; ch += 2) {
            float *r = ch + 1 < out_channels ? out[ch + 1] : NULL;
            if (gain) {
                sc_gain_set_rate(&master_gain[ch / 2], rate);
                sc_gain_planar(&master_gain[ch / 2], out[ch], r, (unsigned)frames);
            }
            sc_lim_set_rate(&master_lim[ch / 2], rate);
            sc_lim_planar(&master_lim[ch / 2], out[ch], r, (unsigned)frames);
        }
    // Final master-bus finiteness barrier before live tap, BT capture, and DAC.
    if (out && frames > 0) sc_dsp_sanitize_master_planar(out, out_channels, frames);
    // #50 Live Stream: the first pair as it goes to the DAC; one relaxed load when nobody listens.
    if (out && frames > 0 && out_channels > 0)
        sc_tap_push(&live_tap, out[0], out_channels > 1 ? out[1] : NULL, (uint32_t)frames);
    // The sender called during orig is still alive here: hand it the finished output now.
    // Calls without outputs (a player also makes those) add nothing and take nothing away.
    if (out && out_channels > 0 && bt_send_orig) {
        unsigned render = bt_measure(frames);
        if (render && bt_idle < BT_IDLE) {
            bt_capture(out_channels, out, frames, render);
            if (bt_send_seen) bt_flush(bt_send_self);
        }
    }
    return rc;
}

// Engine's sender converts a block to s16 and copies it into a ring (1024 frames) in runs. Its loop restarts the source at
// the head of the block for the second run, after the ring's end: a block that wraps repeats its own head there, 0 to 206
// frames in every 1024 (a 43 Hz crackle, worst on bass). Every build has it (armhf 0xf56034 / 0xf629b0, AZ04 0x102eb20), so
// a call never takes more than fits before the ring's end. The ring size and write index are fields of the sender object.
#if defined(__aarch64__)
#define BT_RING_SIZE 0x40
#define BT_RING_WR 0x48
#else
#define BT_RING_SIZE 0x2c
#define BT_RING_WR 0x34
#endif
static int bt_ring_room(const void *self) {
    if (!self) return 0;
    unsigned size = *(const volatile unsigned *)((const char *)self + BT_RING_SIZE);
    unsigned wr = *(const volatile unsigned *)((const char *)self + BT_RING_WR);
    return size >= 64 && size <= 65536 && wr < size ? (int)(size - wr) : 0; // 0: not a ring we know, no split
}

// BluetoothSignalSender::audio(this, float *const in[2], int frames); it takes at most 512 frames a call. With a speaker
// listening it gets what the callbacks kept (nothing yet: nothing), otherwise Engine's own feed.
static void bt_flush(void *self) {
    for (int i = 0; i < bt_pend;) {
        int n = bt_pend - i < 512 ? bt_pend - i : 512, room = bt_ring_room(self);
        if (room && n > room) n = room;
        const float *pair[2] = {bt_buf[0] + i, bt_buf[1] + i};
        bt_send_orig(self, pair, n);
        i += n;
    }
    bt_pend = 0;
}

static void hook_bt_send(void *self, const float *const *in, int frames) {
    if (bt_idle == BT_IDLE) {
        bt_send_orig(self, in, frames);
        return;
    }
    bt_send_self = self;
    bt_send_seen = 1;
    bt_flush(self);
}

static int dsp_buffers_overlap(const float *a, const float *b, uint32_t frames) {
    if (!a || !b) return 0;
    uintptr_t x = (uintptr_t)a, y = (uintptr_t)b;
    return (uint64_t)(x > y ? x - y : y - x) < (uint64_t)frames * sizeof(float);
}

static void hook_fx_common_chain(void *common, float *const *input, float *const *output, uint32_t frames) {
    // This runs on several RR49 render threads, one common per effect. Each has
    // its own ramp slot, owned (try-acquire only, never waiting) from enter to
    // exit; no lock, no allocation, no logging. chain == NULL (table full, or the
    // same common already in flight): the block is only sanitized.
    // The ramp is SC_DSP_RAMP_FRAMES long, so only that many dry frames are ever
    // read back: at most 1 KB of audio-thread stack at any block size.
    float dry_l[SC_DSP_RAMP_FRAMES], dry_r[SC_DSP_RAMP_FRAMES];
    float *dry_pair[2] = {dry_l, dry_r};
    struct sc_dsp_chain *chain = sc_dsp_chain_enter(common);
    int32_t ramp = chain ? __atomic_load_n(&chain->ramp_remaining, __ATOMIC_RELAXED) : 0;
    uint32_t snap = ramp <= 0 ? 0 : ((uint32_t)ramp < frames ? (uint32_t)ramp : frames);
    int aliases = input && output && frames &&
        (input == output || dsp_buffers_overlap(input[0], output[0], frames) ||
         dsp_buffers_overlap(input[0], output[1], frames) ||
         dsp_buffers_overlap(input[1], output[0], frames) ||
         dsp_buffers_overlap(input[1], output[1], frames));
    int saved_dry = 0;
    if (snap && aliases && input[0] && input[1]) {
        memcpy(dry_l, input[0], (size_t)snap * sizeof(float));
        memcpy(dry_r, input[1], (size_t)snap * sizeof(float));
        saved_dry = 1;
    }
    ((dsp_process_fn)dsp_originals[DSP_COMMON])(common, input, output, frames);
    // This is the input to the common tail; upstream FX may already have changed
    // it. An aliased block with nothing saved has no dry source.
    float *const *dry = saved_dry ? dry_pair : (aliases ? NULL : input);
    uint32_t dry_valid_frames = saved_dry ? snap : (aliases ? 0 : frames);
    sc_dsp_fx_common_post_process(chain, dry, output, frames, dry_valid_frames);
    // The helper sanitizes BEFORE interpolation. Opposite finite extremes can
    // still overflow (wet - dry), so check the at-most-128 frames it may remix.
    if (output) for (unsigned ch = 0; ch < 2; ch++) {
        if (!output[ch]) continue;
        for (uint32_t i = 0; i < frames && i < SC_DSP_RAMP_FRAMES; i++) {
            if (!sc_dsp_finite_f32(output[ch][i]))
                output[ch][i] = dry && dry[ch] && i < dry_valid_frames && sc_dsp_finite_f32(dry[ch][i]) ? dry[ch][i] : 0.0f;
        }
    }
    sc_dsp_chain_exit(chain); // NULL-safe; the slot is ours from enter to here
}

#if !defined(__aarch64__)
static const uint32_t dsp_event_prefix[] = {0xe1c021d0, 0xe590c00c, 0xe52db004};
static const uint32_t dsp_autogate_prefix[] = {0xe3530000, 0xe1a02001, 0x0a000035};
static const uint32_t dsp_common_prefix[] = {0xe16d42f4, 0xe1cd60f8};
static const uint32_t dsp_sweep_prefix[] = {0xe52db004, 0xe1a02001, 0xe28db000};
static const uint32_t dsp_flanger_prefix[] = {0xe16d42f4, 0xe3530000}; // strd r4,[sp,#-36]!; cmp r3,#0
// strd r4,[sp,#-36]! then strd r10,[sp,#24]
static const uint32_t dsp_master_prefix[2] = {0xe16d42f4, 0xe1cda1f8};
#endif
struct dsp_hook_site {
    uint32_t offset;
    void *hook;
};
static struct dsp_hook_site dsp_hooks[DSP_HOOK_COUNT] = { // offsets populated by select_build
    {0, hook_fx_turn_off}, {0, hook_fx_turn_on},
    {0, hook_fx_switch}, {0, hook_fx_change}, {0, hook_fx_enable},
    {0, hook_fx_mix}, {0, hook_fx_parameter},
    {0, hook_playback_nudge}, {0, hook_playback_tempo},
    {0, hook_time_stretch_jump}, {0, hook_ramp_time},
    {0, hook_motor_ramp_time}, {0, hook_sampler_immediate},
    {0, hook_sampler_stop}, {0, hook_sampler_play},
    {0, hook_autogate_process}, {0, hook_fx_common_chain},
    {0, hook_dub_echo}, {0, hook_wash}, {0, hook_flanger},
    {0, hook_master_output}
};

static int try_patch_bytes(int feature, uintptr_t entry, const void *bytes, size_t size, size_t page) {
    if (!hf_on(feature)) return 1;
    uintptr_t start = entry - entry % page;
    size_t span = ((entry + size + page - 1) / page * page) - start;
    // Constructor only, before Engine threads start. Never continue with a
    // partially installed group or an executable page left writable.
    if (mprotect((void *)start, span, PROT_READ | PROT_WRITE)) return 0;
    memcpy((void *)entry, bytes, size);
    if (mprotect((void *)start, span, PROT_READ | PROT_EXEC)) _exit(127);
    __builtin___clear_cache((char *)entry, (char *)entry + size);
    return 1;
}

static void patch_bytes(int feature, uintptr_t entry, const void *bytes, size_t size, size_t page) {
    if (!try_patch_bytes(feature, entry, bytes, size, page)) _exit(127);
}

#if !defined(__aarch64__)
static const void *dsp_expected(unsigned slot, size_t *size) {
    *size = slot == DSP_COMMON ? sizeof dsp_common_prefix : sizeof dsp_event_prefix;
    if (slot == DSP_DUB_ECHO || slot == DSP_WASH) return dsp_sweep_prefix;
    if (slot == DSP_FLANGER) { *size = sizeof dsp_flanger_prefix; return dsp_flanger_prefix; }
    if (slot == DSP_MASTER) { *size = sizeof dsp_master_prefix; return dsp_master_prefix; }
    return slot == DSP_COMMON ? dsp_common_prefix :
        (slot == DSP_AUTOGATE ? dsp_autogate_prefix : dsp_event_prefix);
}


#if !defined(__aarch64__)
AZ04_EXEMPT("Batch 3 / hardware N/A: player PX selector; AZ04 consoles have no native PX selector")
static int install_px_scope(uintptr_t base, size_t page, const char *version) {
    if (strcmp(version, "5.4.0")) return 0;
    const uintptr_t destroy_rva = 0xf56328, lit0_rva = 0xf56e00, lit1_rva = 0xf56e04;
    const uintptr_t rate_rva = 0xf31670, vt_rva = 0x2c8cf74, fl_rva = 0xfec9d4;
    char product[8] = {0};
    FILE *f = fopen("/sys/firmware/devicetree/base/inmusic,product-code", "r");
    size_t n = f ? fread(product, 1, sizeof product - 1, f) : 0;
    if (f) fclose(f);
    if (n < 4 || !px_selector_capable(version, product)) return 0;
    static const uint32_t prefix[] = {0xe59f1ad0, 0xe59f2ad0};
    uintptr_t entry = base + destroy_rva;
    if (memcmp((void *)entry, prefix, 8)) return 0;
    uintptr_t rate = base + rate_rva;
    if (memcmp((void *)rate, dsp_event_prefix, 8)) return 0;
    /* Fail back to legacy master/menu if the device cannot publish readiness. */
    if (!px_write_ready("/run/enginex-fx-selector.ready")) return 0;
    // Both displaced instructions are PC-relative loads. Preserve their values
    // in literal words, then resume at the original +8 (including original PC).
    uint32_t literals[2];
    memcpy(&literals[0], (void *)(base + lit0_rva), 4);
    memcpy(&literals[1], (void *)(base + lit1_rva), 4);
    uint32_t code[] = {0xe59f1004, 0xe59f2004, 0xe59ff004, literals[0], literals[1], (uint32_t)(entry + 8)};
    px_destructor_original = rx_code(code, sizeof code, page);
    uint32_t rate_code[] = {dsp_event_prefix[0], dsp_event_prefix[1], 0xe51ff004, (uint32_t)(rate + 8)};
    px_rate_original = rx_code(rate_code, sizeof rate_code, page);
    px_vtable_rva = vt_rva;
    px_flanger_rva = fl_rva;
    uint32_t rate_jump[] = {0xe51ff004, (uint32_t)(uintptr_t)hook_px_rate};
    patch_bytes(HF_DSP_GUARDS, rate, rate_jump, sizeof rate_jump, page);
    uint32_t jump[] = {0xe51ff004, (uint32_t)(uintptr_t)hook_px_destroy};
    patch_bytes(HF_DSP_GUARDS, entry, jump, sizeof jump, page);
    px_engine_base = base;
    fprintf(stderr, "engine-ui-hook: PX product=%s installed\n", product);
    unlink(UI_ROOT "/fx-selector.ready");
    unlink(UI_ROOT "/fx-selector.request");
    unlink(UI_ROOT "/fx-selector.ack");
    return 1;
}
#endif

static int install_dsp_hooks(uintptr_t base, size_t page) {
    // edit_engine has already verified the main ELF BuildID. Treat these hooks
    // as one group: if ANY original prefix differs, leave ALL DSP sites alone.
    if (!base || !page) return 0;
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        size_t size;
        const void *expected = dsp_expected(i, &size);
        if (memcmp((const void *)(base + dsp_hooks[i].offset), expected, size)) return 0;
    }
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        uintptr_t entry = base + dsp_hooks[i].offset;
        if (i == DSP_AUTOGATE) {
            // cmp r3,#0; mov r2,r1; BEQ -> absolute conditional load.
            // Both loads preserve NZCV; +12 is nonzero, +0xe4 is zero frames.
            const uint32_t code[] = {0xe3530000, 0xe1a02001, 0x059ff004, 0xe51ff004,
                                    (uint32_t)(entry + 12), (uint32_t)(entry + 0xe4)};
            dsp_originals[i] = rx_code(code, sizeof code, page);
        } else {
            uint32_t code[4];
            memcpy(code, (const void *)entry, 8); // no PC-relative instructions
            code[2] = 0xe51ff004;
            code[3] = (uint32_t)(entry + 8);
            dsp_originals[i] = rx_code(code, sizeof code, page);
        }
    }
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        uint32_t jump[] = {0xe51ff004, (uint32_t)(uintptr_t)dsp_hooks[i].hook, 0xe320f000};
        patch_bytes(HF_DSP_GUARDS, base + dsp_hooks[i].offset, jump, i == DSP_AUTOGATE ? 12 : 8, page);
    }
    fprintf(stderr, "engine-ui-hook: %u DSP guards/transitions installed (shared FX state)\n", DSP_HOOK_COUNT);
    return 1;
}

#else
// AZ04 (64-bit): every site is a 16-byte prologue of four position-independent
// instructions, so the displaced bytes are copied into a stub that continues at
// entry + 16. The sites that need more than a copy are rewritten below. Every
// landing site (entry + 16, the sweep body, the zero-frames tail) is in a page
// that is hooked, so it has lost PROT_BTI and `br x16` may land there.
static const uint32_t a64_event_thunk[4] = {0xd503245f, 0xa9418805, 0xf9401403, 0x9341fc64};
    // bti c; ldp x5,x2,[x0,#24]; ldr x3,[x0,#40]; asr x4,x3,#1  (MemberFunctionHandler)
static const uint32_t a64_common_prefix[4] = {0xd503233f, 0xa9ba7bfd, 0x910003fd, 0xa90153f3};
static const uint32_t a64_flanger_prefix[4] = {0xd503233f, 0xa9b87bfd, 0x910003fd, 0xa90153f3};

static uintptr_t a64_branch_target(uintptr_t at);
static void *function_trampoline(uintptr_t entry, size_t page);
static void redirect_function(int feature, uintptr_t entry, const void *handler, size_t page);

// All 21 AZ04 DSP guard and transition sites (including the 7 event guards) are verified and active.
static int dsp_site_active(unsigned slot) { return slot < DSP_HOOK_COUNT; }

// Builds the stub that runs the displaced prologue of slot i, or NULL if the
// bytes at its site are not the verified ones.
static void *a64_dsp_original(unsigned i, uintptr_t entry, size_t page) {
    const uint32_t *p = (const uint32_t *)entry;
    uint32_t code[12];
    if (i == DSP_COMMON || i == DSP_FLANGER) {
        if (memcmp(p, i == DSP_COMMON ? a64_common_prefix : a64_flanger_prefix, 16)) return NULL;
        return function_trampoline(entry, page);
    }
    if (i == DSP_AUTOGATE) {
        // bti c; mov x2,x1; cbz x3,<zero frames>; ldp x7,x6,[x1]. The cbz is PC-relative:
        // rebuild it as cbnz over an absolute jump to its original target (in place, past the patch).
        if (p[0] != 0xd503245f || p[1] != 0xaa0103e2 || (p[2] & 0xff00001f) != 0xb4000003 || p[3] != 0xa9401827) return NULL;
        int32_t imm = (int32_t)(p[2] << 8) >> 13;
        uint64_t zero = entry + 8 + (int64_t)imm * 4, back = entry + 16;
        if (zero < entry + 16) return NULL;
        code[0] = p[1];
        code[1] = 0xb5000063; // cbnz x3, +12
        code[2] = 0x580000d0; // ldr x16, [pc, #24]
        code[3] = 0xd61f0200; // br x16
        code[4] = p[3];
        code[5] = 0x580000b0; // ldr x16, [pc, #20]
        code[6] = 0xd61f0200;
        code[7] = 0xd503201f;
        memcpy(&code[8], &zero, 8);
        memcpy(&code[10], &back, 8);
        return rx_code(code, sizeof code, page);
    }
    if (i == DSP_DUB_ECHO || i == DSP_WASH) {
        // bti c; mov x2,x1; add x0,x0,#imm; b <shared sweep body>
        uintptr_t to = p[0] == 0xd503245f && p[1] == 0xaa0103e2 && (p[2] & 0xffc003ff) == 0x91000000 ?
            a64_branch_target(entry + 12) : 0;
        if (!to) return NULL;
        uint64_t jump = to;
        code[0] = p[1];
        code[1] = p[2];
        code[2] = 0x58000050; // ldr x16, [pc, #8]
        code[3] = 0xd61f0200;
        memcpy(&code[4], &jump, 8);
        return rx_code(code, 6 * sizeof *code, page);
    }
    if (i == DSP_MASTER) {
        // paciasp; sub sp,sp,#0x100; adrp x7,<GOT page>; ldr x7,[x7,#imm]: the adrp is
        // PC-relative, so the stub loads that GOT slot's absolute address instead.
        if (p[0] != 0xd503233f || p[1] != 0xd10403ff || (p[2] & 0x9f00001f) != 0x90000007 ||
            (p[3] & 0xffc003ffu) != 0xf94000e7u) return NULL;
        uint64_t lo = ((p[2] >> 5) & 0x7ffff) << 2 | ((p[2] >> 29) & 3);
        int64_t imm = (int64_t)(lo << 43) >> 43;
        uint64_t got_off = (uint64_t)(((p[3] >> 10) & 0xfffu) * 8u);
        uint64_t got = (((entry + 8) & ~(uintptr_t)0xfff) + ((uint64_t)imm << 12)) + got_off, back = entry + 16;
        code[0] = p[0];
        code[1] = p[1];
        code[2] = 0x58000087; // ldr x7, [pc, #16]
        code[3] = 0xf94000e7; // ldr x7, [x7]
        code[4] = 0x58000090; // ldr x16, [pc, #16]
        code[5] = 0xd61f0200;
        memcpy(&code[6], &got, 8);
        memcpy(&code[8], &back, 8);
        return rx_code(code, sizeof code, page);
    }
    if (memcmp(p, a64_event_thunk, 16)) return NULL;
    return function_trampoline(entry, page);
}

static int install_dsp_hooks(uintptr_t base, size_t page) {
    // edit_engine has already verified the main ELF BuildID. As on 32-bit, the hooks are
    // one group: if ANY original prologue differs, leave ALL DSP sites alone.
    if (!base || !page) return 0;
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) {
        if (!dsp_site_active(i)) continue;
        void *original = a64_dsp_original(i, base + dsp_hooks[i].offset, page);
        if (!original) {
            for (unsigned j = 0; j < i; j++) dsp_originals[j] = NULL; // stubs are unreachable: nothing is patched yet
            return 0;
        }
        dsp_originals[i] = original;
    }
    unsigned installed = 0;
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++)
        if (dsp_site_active(i)) {
            redirect_function(HF_DSP_GUARDS, base + dsp_hooks[i].offset, dsp_hooks[i].hook, page);
            installed++;
        }
    fprintf(stderr, "engine-ui-hook: %u DSP guards/transitions installed (shared FX state)\n", installed);
    return 1;
}
#endif

static int install_cfx_scope(uintptr_t base, size_t page, const char *version) {
    uintptr_t value, value_slot, process;
#if defined(__aarch64__)
    if (!strcmp(version, "5.4.0-az04")) value = base + 0xf22fc0, value_slot = base + 0x2e211c8, process = base + 0x10504e0;
    else return 0;
    if (player_board()) return 0; /* players have no Sweep FX */
    static const uint32_t value_prefix[4] = {0xd503233f, 0xa9bd7bfd, 0x910003fd, 0xa90153f3};   // paciasp; stp x29,x30,[sp,#-48]!; mov x29,sp; stp x19,x20,[sp,#16]
    static const uint32_t process_prefix[4] = {0xd503233f, 0xa9bc7bfd, 0x910003fd, 0xa90153f3}; // paciasp; stp x29,x30,[sp,#-64]!; mov x29,sp; stp x19,x20,[sp,#16]
    if (memcmp((void *)value, value_prefix, 16) || memcmp((void *)process, process_prefix, 16)) return 0;
#else
    if (!strcmp(version, "5.4.0")) value = base + 0xe53d64, value_slot = base + 0x2c8921c, process = base + 0xfa87e8;
    else if (!strcmp(version, "5.4.0-sclive4")) value = base + 0xe632dc, value_slot = base + 0x2d0a97c, process = base + 0xfb83a4;
    else return 0;
    if (player_board()) return 0; /* players have no Sweep FX */
    static const uint32_t value_prefix[] = {0xe52d400c, 0xe98d4800};   // str r4,[sp,#-12]!; stmib sp,{fp,lr}
    static const uint32_t process_prefix[] = {0xe16d42f4, 0xe1cd60f8}; // strd r4,[sp,#-36]!; strd r6,[sp,#8]
    if (memcmp((void *)value, value_prefix, 8) || memcmp((void *)process, process_prefix, 8)) return 0;
#endif
    if (*(uintptr_t *)value_slot != value) {
        /* Nothing is patched and no ready marker is written: stock Sweep FX, no Color FX Style row. */
        fprintf(stderr, "engine-ui-hook: Color FX slot 4 mismatch, not installed\n");
        return 0;
    }
    /* Before the UI can ask: on PRIME 4, pkg/webui drops a stored style when PX is ready alone. */
    if (!ready_write(cfx_ready_path, "armhf-cfx-v1\n")) return 0;
#if defined(__aarch64__)
    cfx_value_original = function_trampoline(value, page);
    cfx_process_original = function_trampoline(process, page);
    redirect_function(HF_DSP_GUARDS, value, hook_cfx_value, page);
    /* SweepFxStateMapAdaptor's Value observer (0xe5f3a8) and setType (0xe7c3b8) speculatively
     * devirtualize setValue against vtable slot 4: overwrite slot 4 so the guard misses and calls hook_cfx_value. */
    patch_pointer(HF_DSP_GUARDS, (uintptr_t *)value_slot, (uintptr_t)hook_cfx_value, page);
    redirect_function(HF_DSP_GUARDS, process, hook_cfx_process, page);
#else
    uint32_t value_code[] = {value_prefix[0], value_prefix[1], 0xe51ff004, (uint32_t)(value + 8)};
    uint32_t process_code[] = {process_prefix[0], process_prefix[1], 0xe51ff004, (uint32_t)(process + 8)};
    cfx_value_original = rx_code(value_code, sizeof value_code, page);
    cfx_process_original = rx_code(process_code, sizeof process_code, page);
    uint32_t value_jump[] = {0xe51ff004, (uint32_t)(uintptr_t)hook_cfx_value};
    uint32_t process_jump[] = {0xe51ff004, (uint32_t)(uintptr_t)hook_cfx_process};
    patch_bytes(HF_DSP_GUARDS, value, value_jump, sizeof value_jump, page);
    /* SweepFxStateMapAdaptor's Value observer and setType speculatively devirtualize setValue
     * against vtable slot 4: overwrite that slot so the guard misses and calls hook_cfx_value. */
    patch_pointer(HF_DSP_GUARDS, (uintptr_t *)value_slot, (uintptr_t)hook_cfx_value, page);
    patch_bytes(HF_DSP_GUARDS, process, process_jump, sizeof process_jump, page);
#endif
    fprintf(stderr, "engine-ui-hook: Color FX channel knobs installed\n");
    return 1;
}

// #49: four_deck_waveform=1 in settings.conf unlocks Engine's own 4-deck layout
// (Layout -> Decks / Waveforms) on a player. Engine offers it only to a non-player
// with 4 decks (5.3.0 0x1c44110); 4 decks alone crash a player's layout controller.
// The sound card keeps its 2 deck outputs (PlanckClient caps decks at 12, not at
// outputs), and engine-ui-guard names the hardware's deck group for this layout.

// #171, only b946c3b8 / JP21. This Engine passes pairs of float pointers in
// MixerBuffers, rather than the AudioBuffer stack objects in the older analysis.
// Keep the capture pointers intact until BOTH native LineInChannels have read
// them; only the legacy AUX input receives silence, and only in AUX mode.
// MIC2 retains its native gate and routing. No Qt, allocation,
// lock, I/O or control-property writes run on the audio thread.
static uint32_t aux_process_jump[2], aux_control_jump[2], aux_init_jump[2];
static void (*aux_process_native)(void *, void *);
static void (*aux_control_native)(void *, void *, uintptr_t, uintptr_t);
static void *(*aux_init_native)(void *, void *, void *, void *, uintptr_t);
static int aux_input_select; // native constructor's Mic2 default; published at construction
static int aux_ready;

#ifdef ENGINE_UI_HOOK_AUX_TRACE
// Test build only. The live ALSA fixture reads these counters; it never calls
// the Mixer or its guard. No counters/syscalls are present in shipped builds.
unsigned sclive_aux_trace[16];
extern void sclive_aux_boot_fixture(void *) __attribute__((weak));
#endif

static void *sclive_aux_construct(void *control, void *definition, void *mic2, void *aux, uintptr_t flag) {
    void *result = aux_init_native(control, definition, mic2, aux, flag);
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    if (sclive_aux_boot_fixture) sclive_aux_boot_fixture(control);
#endif
    // Read the completed native state even if initialization/restoration emitted
    // no property notification. Later physical selector events update it below.
    int selected = *(int *)((char *)control + 0x88);
    __atomic_store_n(&aux_input_select, selected == 1 ? 1 : 0, __ATOMIC_RELEASE);
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    __atomic_store_n(&sclive_aux_trace[6], (unsigned)selected, __ATOMIC_RELAXED);
    __atomic_fetch_add(&sclive_aux_trace[7], 1, __ATOMIC_RELAXED);
    __atomic_store_n(&sclive_aux_trace[11], __atomic_load_n(&sclive_aux_trace[10], __ATOMIC_RELAXED), __ATOMIC_RELAXED);
#endif
    return result;
}

static int sclive4_board(void) {
    char code[16] = "";
    FILE *f = fopen(product_code_path, "r");
    if (f) {
        if (!fgets(code, sizeof code, f)) code[0] = 0;
        fclose(f);
    }
    code[strcspn(code, "\r\n")] = 0;
    return !strcmp(code, "JP21"); // JP21X and JP20 are deliberately excluded
}

static float **aux_output(void *channel) {
    if (!channel) return NULL;
    void *graph = *(void **)((char *)channel + 0x2c);
    if (!graph) return NULL;
    void *buffers = *(void **)((char *)graph + 8);
    return buffers ? *(float ***)((char *)buffers + 0x0c) : NULL;
}

static void aux_zero(float **pair, unsigned frames) {
    // Volatile stores prevent GCC from turning the first audio-block clear
    // into a lazily bound memset@plt call (and taking the loader lock).
    volatile float *left = pair[0], *right = pair[1];
    for (unsigned i = 0; i < frames; i++) {
        left[i] = 0;
        if (right != left) right[i] = 0;
    }
}

static void aux_call_native(void *mixer, void *buffers) {
    aux_process_native(mixer, buffers);
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    __atomic_fetch_add(&sclive_aux_trace[5], 1, __ATOMIC_RELAXED);
#endif
}

static void sclive_aux_process(void *mixer, void *buffers) {
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    unsigned tid = (unsigned)syscall(SYS_gettid);
    __atomic_fetch_add(&sclive_aux_trace[0], 1, __ATOMIC_RELAXED);
    __atomic_store_n(&sclive_aux_trace[1], tid, __ATOMIC_RELAXED);
    if (tid == (unsigned)getpid()) __atomic_fetch_add(&sclive_aux_trace[2], 1, __ATOMIC_RELAXED);
    __atomic_store_n(&sclive_aux_trace[3], (unsigned)(uintptr_t)__builtin_return_address(0), __ATOMIC_RELAXED);
    __atomic_store_n(&sclive_aux_trace[4], *(unsigned *)((char *)buffers + 0x140), __ATOMIC_RELAXED);
#endif
    char *m = mixer;
    float **io = buffers;
    void **channels = *(void ***)(m + 0x40);
    unsigned count = *(unsigned *)(m + 0x18);
    if (count < 4 || !channels || !channels[2] || !channels[3] ||
        (!__atomic_load_n((uchar *)channels[2] + 0x7a, __ATOMIC_RELAXED) &&
         !__atomic_load_n((uchar *)channels[3] + 0x7a, __ATOMIC_RELAXED))) {
        aux_call_native(mixer, buffers);
        return;
    }
    unsigned frames = *(unsigned *)((char *)buffers + 0x140);
    // These are Engine's own, correctly sized output buffers. Borrowing them
    // for zero input avoids a fixed-size scratch buffer or an audio allocation.
    float **zero[4];
    for (unsigned i = 0; i < 4; i++) {
        zero[i] = aux_output(*(void **)(m + 0x9c + i * 4));
        if (!zero[i] || !zero[i][0] || !zero[i][1]) {
            aux_call_native(mixer, buffers);
            return;
        }
    }
    float *saved[8];
    memcpy(saved, io + 0x2e, sizeof saved); // Mic2, Aux, LineIn3, LineIn4
    int selected = __atomic_load_n(&aux_input_select, __ATOMIC_ACQUIRE);
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    __atomic_fetch_add(&sclive_aux_trace[selected == 1 ? 8 : 9], 1, __ATOMIC_RELAXED);
#endif
    // Save the raw pre-gate capture pair BEFORE silencing the legacy inputs.
    float *left = io[0x30], *right = io[0x31];
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    float capture_before[4] = {0};
    if (left && right && frames >= 2) {
        capture_before[0] = left[0]; capture_before[1] = left[1];
        capture_before[2] = right[0]; capture_before[3] = right[1];
    }
    if (selected == 1 && left && right) {
        if (__atomic_load_n(&sclive_aux_trace[10], __ATOMIC_RELAXED) ==
            __atomic_load_n(&sclive_aux_trace[11], __ATOMIC_RELAXED))
            __atomic_fetch_add(&sclive_aux_trace[12], 1, __ATOMIC_RELAXED);
        if (frames && (left[0] != 0 || right[0] != 0))
            __atomic_fetch_add(&sclive_aux_trace[13], 1, __ATOMIC_RELAXED);
        for (unsigned i = 1; i < 4; i++)
            if (zero[i][0] == left || zero[i][0] == right || zero[i][1] == left || zero[i][1] == right)
                __atomic_fetch_add(&sclive_aux_trace[15], 1, __ATOMIC_RELAXED);
    }
#endif
    for (unsigned i = 1; i < 4; i++) {
        if (i == 1 && selected != 1) continue; // preserve the stock direct path
        if (i == 1 || selected != 1 || !left || !right) aux_zero(zero[i], frames);
        io[0x2e + i * 2] = i >= 2 && selected == 1 && left && right ? left : zero[i][0];
        io[0x2f + i * 2] = i >= 2 && selected == 1 && left && right ? right : zero[i][1];
    }
    aux_call_native(mixer, buffers);
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    if (selected == 1 && frames && (zero[2][0][0] != 0 || zero[2][1][0] != 0))
        __atomic_fetch_add(&sclive_aux_trace[14], 1, __ATOMIC_RELAXED);
    if (selected == 1 && left && right && frames >= 2 &&
        (capture_before[0] != left[0] || capture_before[1] != left[1] ||
         capture_before[2] != right[0] || capture_before[3] != right[1]))
        __atomic_fetch_add(&sclive_aux_trace[15], 1, __ATOMIC_RELAXED);
#endif
    memcpy(io + 0x2e, saved, sizeof saved);
}

static void sclive_aux_changed(void *control, void *property, uintptr_t a, uintptr_t b) {
    // Only a selector transition revokes the input. The ON button must not
    // interrupt LineIn. -2 also prevents a nested startup event publishing an
    // intermediate selector value before the native transition finishes.
    int selecting = property == *(void **)((char *)control + 0x78);
#ifdef ENGINE_UI_HOOK_AUX_TRACE
    int previous = *(int *)((char *)control + 0x88);
#endif
    if (selecting) __atomic_store_n(&aux_input_select, -2, __ATOMIC_RELEASE);
    aux_control_native(control, property, a, b);
    if (selecting) {
        int selected = *(int *)((char *)control + 0x88);
#ifdef ENGINE_UI_HOOK_AUX_TRACE
        // Native subscriptions may republish the same startup enum. Count real
        // value transitions so the boot test does not require suppressing them.
        if (selected != previous) __atomic_fetch_add(&sclive_aux_trace[10], 1, __ATOMIC_RELAXED);
#endif
        __atomic_store_n(&aux_input_select, selected == 1 ? 1 : 0, __ATOMIC_RELEASE);
    }
}

AZ04_EXEMPT("hardware N/A: JP21 SC LIVE 4 AUX input only")
A32_ONLY static void prepare_aux(uintptr_t base, size_t page) {
    aux_ready = 0;
    aux_process_jump[1] = aux_control_jump[1] = aux_init_jump[1] = 0;
    if (strcmp(build->name, "5.4.0-sclive4")) return;
    const uint32_t proc_ret = 0xd73354u, ctrl_lit = 0xe6e384u, ctrl_ret = 0xe6e094u, init_ret = 0x1cc7568u;
    if (!sclive4_board() || !hf_on(HF_AUX_INPUT)) return;
    // The config and both routing sites are one prerequisite set. A mismatch
    // leaves the feature disabled, including hasSoftwareLineIn / Mixer Menu.
    for (unsigned i = 0; i < build->edit_count; i++) {
        const struct engine_edit *e = &build->edits[i];
        if ((e->group == EDIT_AUX || e->group == EDIT_STEMS) &&
            memcmp((void *)(base + e->offset), e->expected, e->size)) return;
    }
    uint32_t process[] = {0xe16d42f4, 0xe1cd60f8, 0xe51ff004, (uint32_t)(base + proc_ret)};
    aux_process_native = rx_code(process, sizeof process, page);
    // Displaced ldr ip is PC-relative. Replay its literal value, then return
    // before the original add ip,pc,ip so the PIC calculation stays native.
    uint32_t control[] = {0xe16d41f8, 0xe59fc004, 0xe59ff004, 0xe320f000,
                         *(uint32_t *)(base + ctrl_lit), (uint32_t)(base + ctrl_ret)};
    aux_control_native = rx_code(control, sizeof control, page);
    uint32_t init[] = {0xe16d42f4, 0xe1a04000, 0xe51ff004, (uint32_t)(base + init_ret)};
    aux_init_native = rx_code(init, sizeof init, page);
    aux_process_jump[0] = aux_control_jump[0] = aux_init_jump[0] = 0xe51ff004;
    aux_process_jump[1] = (uint32_t)(uintptr_t)sclive_aux_process;
    aux_control_jump[1] = (uint32_t)(uintptr_t)sclive_aux_changed;
    aux_init_jump[1] = (uint32_t)(uintptr_t)sclive_aux_construct;
    aux_ready = 1;
}

// The standalone players (SC5000, SC5000M, SC6000, SC6000M).
static int player_board(void) {
    char code[8] = "";
    FILE *f = fopen(product_code_path, "r");
    if (f) {
        if (!fgets(code, sizeof code, f)) code[0] = 0;
        fclose(f);
    }
    return !strncmp(code, "JP07", 4) || !strncmp(code, "JP08", 4) || !strncmp(code, "JP13", 4) || !strncmp(code, "JP14", 4);
}
static int mixstream_board(void) {
    char code[8] = "";
    FILE *f = fopen(product_code_path, "r");
    if (f) {
        if (!fgets(code, sizeof code, f)) code[0] = 0;
        fclose(f);
    }
    return !strncmp(code, "NH08", 4) || !strncmp(code, "NH10", 4);
}
static int four_deck_layout(void) {
    int v = 0;
    FILE *f = fopen(four_deck_settings, "r");
    if (f) {
        char line[64];
        while (fgets(line, sizeof line, f))
            if (!strncmp(line, "four_deck_waveform=", 19)) v = atoi(line + 19);
        fclose(f);
    }
    return v;
}

// four_deck_role: the decks this player plays on RCA A / RCA B: 13, 24, 12, or a
// single deck 1 / 2 with RCA B silent. auto (default) is what engine-ui-guard resolved
// from the Engine player number before this start; it also maps the hardware.
static const char *four_deck_resolved = "/run/enginex-assignments/role";
static void read_role(const char *path, const char *key, char *role, size_t size) {
    FILE *f = fopen(path, "r");
    if (!f) return;
    char line[64];
    size_t n = strlen(key);
    while (fgets(line, sizeof line, f))
        if (!strncmp(line, key, n)) {
            line[strcspn(line, "\r\n")] = 0;
            snprintf(role, size, "%s", line + n);
        }
    fclose(f);
}

static void four_deck_role(void) {
    char role[8] = "auto";
    read_role(four_deck_settings, "four_deck_role=", role, sizeof role);
    if (!strcmp(role, "auto")) {
        snprintf(role, sizeof role, "13");
        read_role(four_deck_resolved, "", role, sizeof role);
    }
    static const struct { const char *name; signed char a, b; } roles[] = {
        {"12", 0, 1}, {"13", 0, 2}, {"24", 1, 3}, {"34", 2, 3}, {"1", 0, -1}, {"2", 1, -1}};
    four_deck_route[0] = 0, four_deck_route[1] = 2;
    for (size_t i = 0; i < sizeof roles / sizeof *roles; i++)
        if (!strcmp(role, roles[i].name)) four_deck_route[0] = roles[i].a, four_deck_route[1] = roles[i].b;
}

// engineSync's play event makes a deck eligible for MASTER. Keep the native
// stop branch for our silent slots, without changing their audio transport.
static unsigned shadow_sync_play(unsigned play, const uint32_t *event, const uint32_t *controller) {
    if (!play) return 0;
    unsigned deck = event[4]; // DeckID at event+4, zero-based deck at DeckID+12
    if (deck >= 4 || (int)deck == four_deck_route[0] || (int)deck == four_deck_route[1]) return play;
    const uint32_t *host = (const uint32_t *)(uintptr_t)(event[3] & ~3u);
    // Match the same host as the stock controller. A remote player with the
    // same slot must still be eligible. Both strings carry pointer and length.
    if (host && host[0] && controller[18] && host[1] && host[1] <= 64 && host[1] == controller[19] &&
        !memcmp((const void *)(uintptr_t)host[0], (const void *)(uintptr_t)controller[18], host[1])) return 0;
    return play;
}

A32_ONLY static void *shadow_sync_play_code(uintptr_t resume, size_t page) {
    // ContinuousEvent type 0. r3 is the event; r1 points to the controller.
    // The native prologue pushed fp only. Saving five words aligns the C call.
    // r2 is the resulting play flag; the native CMP sets flags before the branch.
    uint32_t code[] = {
        0xe5d02020, 0xe5910000, // displaced LDRB r2,[r0,#32]; LDR r0,[r1]
        0xe92d500b,             // push {r0,r1,r3,ip,lr}
        0xe1a01003, 0xe1a03000, 0xe1a00002, 0xe1a02003, // args: play, event, controller
        0xe59fc010, 0xe12fff3c, // call shadow_sync_play
        0xe1a02000, 0xe8bd500b, 0xe51ff004,
        (uint32_t)resume, (uint32_t)(uintptr_t)shadow_sync_play,
    };
    return rx_code(code, sizeof code, page);
}

AZ04_EXEMPT("Batch 3: player-only shadow sync play")
A32_ONLY static void prepare_shadow_sync_play(uintptr_t base, size_t page) {
    static const uint32_t expected[] = {0xe5d02020, 0xe5910000, 0xe2831004, 0xe3520000};
    if (!four_deck_pad_on || strcmp(build->name, "5.4.0")) return;
    uintptr_t site = base + 0x17e140cu;
    if (memcmp((const void *)site, expected, sizeof expected)) return;
    shadow_sync_play_jump[0] = 0xe51ff004;
    shadow_sync_play_jump[1] = (uint32_t)(uintptr_t)shadow_sync_play_code(site + 8, page);
}

// #207: the build's edit table names the site; a build without one keeps the stock decay.
AZ04_EXEMPT("Batch 2: Reverb tail hook awaiting AZ04 RE")
A32_ONLY static void prepare_reverb_time(uintptr_t base, size_t page) {
    for (unsigned i = 0; i < build->edit_count; i++) {
        if (build->edits[i].replacement != (const char *)reverb_time_jump) continue;
        if (!sc_reverb_time_context((const void *)(base + build->edits[i].offset))) return;
        uint32_t code[SC_REVERB_CODE_WORDS];
        sc_reverb_time_code(code, (uint32_t)(base + build->edits[i].offset + 8));
        reverb_time_jump[0] = 0xe51ff004; // ldr pc, [pc, #-4]
        reverb_time_jump[1] = (uint32_t)(uintptr_t)rx_code(code, sizeof code, page);
        return;
    }
}

AZ04_EXEMPT("stock AZ04: getConfig already provides Stems/SweepFX/StemsEQ (and 4-deck on JP24); Limiter/Zoom30 are in edits_az04")
A32_ONLY static void prepare_config(uintptr_t base, size_t page) {
    // getConfig's common return path runs after every model's constructor.
    uint32_t code[] = {

        HF_CONFIG(HF_ALWAYS, 0xe3a02001), // mov r2, #1
        HF_CONFIG(HF_STEMS, 0xe5c020db), // hasStems integration
        HF_CONFIG(HF_BLUETOOTH, 0xe5c0224c), // hasBluetooth
        HF_CONFIG(HF_BLUETOOTH, 0xe5c0224e), // hasBluetoothSendToAssignment
        HF_CONFIG(HF_STEMS, 0xe5c02276), // remote Stems processor support
        HF_CONFIG(HF_STEMS, 0xe320f000), // gen1 5.3.0 only: hasStemsProcessorFactoryInstalled ([r0, #0x2a7] = 1)
        HF_CONFIG(HF_STEMS_EQ, 0xe320f000), // #152 (5.3.0+): Config.audio.hasStemsLevel ([r0, #0x54] = 1)
        HF_CONFIG(HF_ALWAYS, 0xe3a02000), // mov r2, #0
        HF_CONFIG(HF_FILESYSTEMS, 0xe5c02289), // disableHfsPlus
        HF_CONFIG(HF_FOUR_DECK, 0xe320f000), // #49 when enabled: ldrb r2, [r0, #0x239] (isPlayer)
        HF_CONFIG(HF_FOUR_DECK, 0xe320f000), // cmp r2, #0: all-in-ones (not players) keep their config
        HF_CONFIG(HF_FOUR_DECK, 0xe320f000), // movne r2, #4
        HF_CONFIG(HF_FOUR_DECK, 0xe320f000), // strne r2, [r0, #0x90] (numberOfDecks)
        HF_CONFIG(HF_FOUR_DECK, 0xe320f000), // movne r2, #0
        HF_CONFIG(HF_FOUR_DECK, 0xe320f000), // strbne r2, [r0, #0x239]
        HF_CONFIG(HF_ZOOM30, 0xe320f000), // #77: mov r2, #30
        HF_CONFIG(HF_ZOOM30, 0xe320f000), // #77: str r2, [r0, #maximumZoomSecs]
        HF_CONFIG(HF_SWEEP_FX, 0xe320f000), // #166 (5.3.0+): ldrb r2, [r0, #0x12e] (hasNHFx)
        HF_CONFIG(HF_SWEEP_FX, 0xe320f000), // cmp r2, #0
        HF_CONFIG(HF_SWEEP_FX, 0xe320f000), // movne r2, #1
        HF_CONFIG(HF_SWEEP_FX, 0xe320f000), // strbne r2, [r0, #0xe1] (hasBeatJump)
        HF_CONFIG(HF_SWEEP_FX, 0xe320f000), // strbne r2, [r0, #0x19c] (hasNoiseSweep)
        HF_CONFIG(HF_SWEEP_FX, 0xe320f000), // strbne r2, [r0, #0x19d] (hasFilterRoll)
        HF_CONFIG(HF_SWEEP_FX, 0xe320f000), // strbne r2, [r0, #0x4cd] (hasSweepFxSelectionPopup)
        HF_CONFIG(HF_BLUETOOTH, 0xe3a02001), // mov r2, #1
        HF_CONFIG(HF_BLUETOOTH, 0xe5c02003), // Config.audio.hasBluetoothOutput: Engine's own A2DP source
        HF_CONFIG(HF_ALWAYS, 0xe59f2004), // replay the two displaced literal loads
        HF_CONFIG(HF_ALWAYS, 0xe59f3004),
        HF_CONFIG(HF_ALWAYS, 0xe59ff004),
        HF_CONFIG(HF_ALWAYS, *(const uint32_t *)(base + build->config_r2)),
        HF_CONFIG(HF_ALWAYS, *(const uint32_t *)(base + build->config_r3)),
        HF_CONFIG(HF_ALWAYS, (uint32_t)(base + build->config_site + 8)),
    };
    const unsigned at[] = {1, 2, 3, 4, 8};
    for (unsigned i = 0; i < 5; i++) code[at[i]] = HF_CONFIG(HF_ALWAYS, (code[at[i]] & ~0xfffu) | build->config_field[i]);
    // A switched-off feature keeps the nop in its slot: Engine's own value stays.
    const uint32_t nop = 0xe320f000;
    if (!hf_on(HF_STEMS)) { code[1] = HF_CONFIG(HF_STEMS, nop); code[4] = HF_CONFIG(HF_STEMS, nop); }
    if (!hf_on(HF_BLUETOOTH)) { code[2] = HF_CONFIG(HF_BLUETOOTH, nop); code[3] = HF_CONFIG(HF_BLUETOOTH, nop); }
    if (!hf_on(HF_FILESYSTEMS)) code[8] = HF_CONFIG(HF_FILESYSTEMS, nop);
    if (!build->bt_send || !hf_on(HF_BLUETOOTH)) { code[24] = HF_CONFIG(HF_BLUETOOTH, nop); code[25] = HF_CONFIG(HF_BLUETOOTH, nop); }
    if (!strcmp(build->name, "5.4.0"))
        code[5] = HF_CONFIG(HF_STEMS, 0xe5c022b8u);
    if (build->config_zoom >= 0x52c && hf_on(HF_STEMS_EQ)) {
        // #152: unlock native 3-band Stems Level EQ (ChannelStrip) on all 5.4.0 models.
        code[6] = HF_CONFIG(HF_STEMS_EQ, 0xe5c02054);
    }
    if (build->config_zoom >= 0x52c && hf_on(HF_SWEEP_FX)) {
        // Keep hasNHFx: Mixstream's Main FX switches still need Nh effects.
        // Only its channel Sweep FX collection changes; every non-NH config
        // retains these bytes, including models with Beat Jump disabled.
        // Both return tails execute eors before the next conditional branch,
        // so no incoming CPSR flags are consumed after this cmp.
        const uint32_t mixstream[] = {HF_CONFIG(HF_SWEEP_FX, 0xe5d0212e), HF_CONFIG(HF_SWEEP_FX, 0xe3520000), HF_CONFIG(HF_SWEEP_FX, 0x13a02001), HF_CONFIG(HF_SWEEP_FX, 0x15c020e1), HF_CONFIG(HF_SWEEP_FX, 0x15c0219c), HF_CONFIG(HF_SWEEP_FX, 0x15c0219d), HF_CONFIG(HF_SWEEP_FX, 0x15c024fdu)};
        HF_CONFIG_COPY(HF_SWEEP_FX, code + 17, mixstream, sizeof mixstream);
    }
    if (build->config_zoom && hf_on(HF_ZOOM30)) {
        // #77: the players' 30 s zoom-out limit on every model (same SoC; Engine
        // sets 10 s on the all-in-ones). No flags touched; never above 30 in 32-bit.
        code[15] = HF_CONFIG(HF_ZOOM30, 0xe3a0201e);
        code[16] = HF_CONFIG(HF_ZOOM30, 0xe5802000 | build->config_zoom);
    }
    if (!strcmp(build->name, "5.4.0") && hf_on(HF_FOUR_DECK) && four_deck_layout() > 0) {
        const uint32_t unlock[] = {HF_CONFIG(HF_FOUR_DECK, 0xe5d0223du), HF_CONFIG(HF_FOUR_DECK, 0xe3520000), HF_CONFIG(HF_FOUR_DECK, 0x13a02004), HF_CONFIG(HF_FOUR_DECK, 0x15802090), HF_CONFIG(HF_FOUR_DECK, 0x13a02000), HF_CONFIG(HF_FOUR_DECK, 0x15c0223du)};
        HF_CONFIG_COPY(HF_FOUR_DECK, code + 9, unlock, sizeof unlock);
        four_deck_pad_on = player_board();
        four_deck_role();
        fprintf(stderr, "engine-ui-hook: 4-deck layout unlocked (#49)\n");
    }
    if (aux_ready) {
        // hasMixerMenu is UI +9: root +0x501 on 5.4.0.
        const uint32_t aux[] = {HF_CONFIG(HF_AUX_INPUT, 0xe3a02001), HF_CONFIG(HF_AUX_INPUT, 0xe5c02026), HF_CONFIG(HF_AUX_INPUT, 0xe5c02501u), HF_CONFIG(HF_AUX_INPUT, 0xe3a02000)};
        HF_CONFIG_COPY(HF_AUX_INPUT, code + 9, aux, sizeof aux);
    }
    config_jump[0] = 0xe51ff004;
    config_jump[1] = (uint32_t)(uintptr_t)rx_code(code, sizeof code, page);
}

AZ04_EXEMPT("stock AZ04: onboard Stems Pro; Batch 2 covers rekordbox analysis")
A32_ONLY static void prepare_stems_feature(uintptr_t base, size_t page) {
    // The old 0x8429b0 exit misses models configured False; intercept before that split.
    uint32_t code[] = {
        0xe59f3018, // ldr r3, [pc, #24] (Stems feature object)
        0xe1570003, // cmp r7, r3
        0x059f3014, // ldreq r3, [pc, #20] (native true byte)
        0x05873004, // streq r3, [r7, #4]
        0x059ff010, // ldreq pc, [pc, #16] (native enabled-feature registration)
        build->feature_displaced ? build->feature_displaced : 0xe51b3340, // displaced instruction
        0xe3540000, // cmp r4, #0 (displaced flags)
        0xe59ff008, // ldr pc, [pc, #8] (original store/branch)
        (uint32_t)(base + build->feature_object),
        (uint32_t)(base + build->feature_true),
        (uint32_t)(base + build->feature_enabled),
        (uint32_t)(base + build->feature_site + 8),
    };
    stems_feature_jump[0] = 0xe51ff004; // ldr pc, [pc, #-4]
    stems_feature_jump[1] = (uint32_t)(uintptr_t)rx_code(code, sizeof code, page);
}

#if defined(__aarch64__)
// 5.4.0 AZ04 (PRIME 4 G2 JP24, SYSTEM ONE RMZ2; BuildID aa7f6cc4...): 64-bit Engine.
static const struct engine_edit edits_az04[] = {
    {0x1e57af8u, "aac", "mp3", 4, EDIT_ONE, HF_GATEWAY},
    // TidalAPI base URL -> stream-sync /v1/ (5.4.0 XORs byte i with 0x01 + i)
    {0x1ed9a90u, "\x69\x76\x77\x74\x76\x3c\x28\x27\x68\x7a\x62\x22\x79\x67\x6b\x71",
        "\x69\x76\x77\x74\x3f\x29\x28\x39\x3b\x3d\x25\x3c\x23\x3e\x21\x21", 16, EDIT_GATEWAY, HF_GATEWAY},
    {0x1edaaf8u, "\x7d\x3c\x70\x7b\x78\x39\x61\x29", "\x2b\x2a\x23\x2c\x25\x39\x61\x29", 8, EDIT_GATEWAY, HF_GATEWAY},
    // TidalAPI auth URL -> stream-sync /au// (5.4.0 XORs byte i with 0x49 + i)
    {0x1ed9aa0u, "\x21\x3e\x3f\x3c\x3e\x74\x60\x7f\x30\x27\x27\x3c\x7b\x22\x3e\x3c",
        "\x21\x3e\x3f\x3c\x77\x61\x60\x61\x63\x65\x7d\x64\x7b\x66\x79\x69", 16, EDIT_GATEWAY, HF_GATEWAY},
    {0x1edab00u, "\x38\x36\x75\x3f\x32\x33\x70\x16", "\x63\x62\x6b\x64\x6d\x71\x3e\x15", 8, EDIT_GATEWAY, HF_GATEWAY},
    // TidalAPI auth URL suffix 1/ -> //: mov w0, #0x4d50 -> mov w0, #0x4d4e
    {0x527e00u, "\x00\xaa\x89\x52", "\xc0\xa9\x89\x52", 4, EDIT_GATEWAY, HF_GATEWAY},
    // Native AppleMusicProvider gate: tbz w0, #0 -> nop
    {0x99a338u, "\xe0\x0c\x00\x36", "\x1f\x20\x03\xd5", 4, EDIT_ONE, HF_APPLE_MUSIC},
    // unknown filesystem -> supported (mov w3, #0 -> #4)
    {0x1b23708u, "\x03\x00\x80\x52", "\x83\x00\x80\x52", 4, EDIT_ONE, HF_FILESYSTEMS},
    // isSupportedFilesystem always true
    {0x1b2385cu, "\xf3\x07\x9f\x1a", "\x33\x00\x80\x52", 4, EDIT_ONE, HF_FILESYSTEMS},
    // hfsplus not rewritten to ufsd
    {0x180d80cu, "\x00\x36\x00\x54", "\x1f\x20\x03\xd5", 4, EDIT_ONE, HF_FILESYSTEMS},
    // read-only volume not auto-ejected
    {0x7c63b4u, "\x02\xa0\x4b\x39", "\x02\x00\x80\x52", 4, EDIT_ONE, HF_READONLY_STICKS},
    // DeviceManager::isReadOnly cache -> false
    {0x180a138u, "\x60\xe2\x40\x39", "\x00\x00\x80\x52", 4, EDIT_ONE, HF_READONLY_STICKS},
    // DeviceManager::isReadOnly QFileInfo -> false
    {0x180a0d8u, "\x60\x02\x00\x52", "\x00\x00\x80\x52", 4, EDIT_ONE, HF_READONLY_STICKS},
    // Config.audio.hasLimiter (strb w2, [x19, #48])
    {0x16f4f68u, "\x62\xc2\x00\x39", "\x1f\x20\x03\xd5", 4, EDIT_ONE, HF_LIMITER_MENU},
    // ShowStemsList gate: tbz -> b
    {0x8d753cu, "\x00\x01\x00\x36", "\x08\x00\x00\x14", 4, EDIT_ONE, HF_STEMS},
    // #77 all-in-one maximumZoomSecs 10 -> 30 (mov w1, #10 -> #30)
    {0x16f5028u, "\x41\x01\x80\x52", "\xc1\x03\x80\x52", 4, EDIT_ONE, HF_ZOOM30},
    // #159 StreamingProviderInterface::connectedSSO() -> true, isDisconnectedFromProfile() -> false
    {0xd6f054u, "\x00\xd8\x64\x39", "\x20\x00\x80\x52", 4, EDIT_ONE, HF_SSO},
    {0xd6f0acu, "\xe0\x03\x01\x2a", "\x00\x00\x80\x52", 4, EDIT_ONE, HF_SSO},
    // #336 S17 InstantDoubleControl::doLoad() and doPositionSync()
    {0xe7a9a4u, "\x01\x00\x80\x52", "\x01\x00\x80\x12", 4, EDIT_ONE, HF_INSTANT_DOUBLE},
    {0xe77008u, "\x62\x0d\xf8\x37\x1f\xc0\x22\xeb", "\x5f\x00\x00\x71\x04\xc0\x42\xfa", 8, EDIT_ONE, HF_INSTANT_DOUBLE},
    // #206 Recording with streaming tracks (all-in-ones only). All 8 sites or none.
    {0x86d358u, "\x00\x00\x7b\xb2", "\x1f\x20\x03\xd5", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x90c1acu, "\x76\x06\x47\x39", "\x16\x00\x80\x52", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x90c4dcu, "\x76\x06\x47\x39", "\x16\x00\x80\x52", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x915864u, "\x80\x06\x47\x39", "\x00\x00\x80\x52", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x915ac0u, "\xdb\x06\x47\x39", "\x1b\x00\x80\x52", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x9db8c4u, "\xe0\xda\x07\x36", "\xd7\xfe\xff\x17", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x9ea720u, "\x20\x26\x00\x36", "\x31\x01\x00\x14", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0xe4bdbcu, "\x80\x1e\x00\x37", "\x1f\x20\x03\xd5", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
};

static const int az04_exempt_features[] __attribute__((unused)) = {
    HF_STEMS_EQ, AZ04_EXEMPT("stock AZ04: Config.audio.hasStemsLevel is 1 natively")
    HF_SWEEP_FX, AZ04_EXEMPT("stock AZ04 already enables Sweep FX natively; Color FX knob hooks are active on AZ04")
    HF_AUX_INPUT, AZ04_EXEMPT("hardware N/A: JP21 SC LIVE 4 AUX input only")
    HF_FOUR_DECK, AZ04_EXEMPT("Batch 3: PRIME 4 G2 is 4-deck stock and SYSTEM ONE is 2-deck; shadow browse/regrid awaiting AZ04 RE")
    HF_REVERB_TAIL, AZ04_EXEMPT("Batch 2: Reverb tail hook awaiting AZ04 RE")
};

static const struct engine_build engine_builds[] = {
    {.name = "5.4.0-az04",
     .id = "\xaa\x7f\x6c\xc4\xb0\x63\x96\xd6\x9a\x49\x8e\x5e\x02\x28\x64\x9a\xd5\x8f\x97\x29",
     .dsp = {0xfea9d0, 0xfeaa00, 0xfeaaa8, 0xfeaad0, 0xfeab00, 0xfeaa28, 0xfeaa80, 0x18ba4f0, 0x18bc860,
             0x18bc6e0, 0x18bae68, 0xf737b0, 0xecd3f0, 0xecd420, 0xecd448, 0x10c30a0, 0x1861ce0, 0x109ad90,
             0x10aa02c, 0x10a6c28, 0xddf900},
     .edits = edits_az04, .edit_count = sizeof edits_az04 / sizeof *edits_az04,
     .sqlite_api = 0x2f26a18, .sqlite_exec = 0x1cc7608, .sqlite_open = 0x1c9fe60,
     .sqlite_open_v2 = 0x1cd1c80, .sqlite_opendb = 0x1c9f720,
     .sqlite_prefix = {"", "\x3f\x23\x03\xd5\xff\x43\x02\xd1\xfd\x7b\x03\xa9\xfd\xc3\x00\x91", ""},
     .bt_send = 0x10f9b20,
     .tidal_sso_slot = 0x2ebe858, .tidal_sso_getter = 0x73e9e0,
     .shadow_vtable_a = 0x2e8c458, .shadow_vtable_b = 0x2e8e818,
     .shadow_vtable_slot = 0x178, .shadow_position_fn = 0x69a520,
     .shadow_array_offset = 0x458, .shadow_position_prefix_size = 16,
     .shadow_position_prefix = {0x5f, 0x24, 0x03, 0xd5, 0x00, 0x48, 0x40, 0xbd,
                                0x00, 0x00, 0x38, 0x1e, 0xc0, 0x03, 0x5f, 0xd6},
     .shadow_owner_slot = 0x2e91068, .shadow_owner_fn = 0xb83884,
     .reset_uuid_fn = 0x1487260,
     .hide_stemmed_site = 0xeec0b0, .hide_stems_feat_slot = 0x3059830,
     .track_is_demo_slot = 69, .track_is_stemmed_slot = 66,
     .recorder_buf_site = 0x1abf6b0,
     .loop_mult_div_site = 0x1a25438, .sync_on_jump_site = 0x18d9aec,
     .wf_start_slot = 0x2eed158, .wf_start_fn = 0x100c000,
     .wf_start_prefix = {0x3f, 0x23, 0x03, 0xd5, 0xff, 0xc3, 0x04, 0xd1},
     .wf_pop_slot = 0x2dfc8b0, .wf_pop_fn = 0xbc52c0,
     .wf_pop_prefix = {0x3f, 0x23, 0x03, 0xd5, 0xfd, 0x7b, 0xb7, 0xa9},
     .eject_deck_cb = 0x8129b0, .eject_blocker = 0x7d2388, .cached_file_map_mutex = 0x30597b8, .cached_file_map_header = 0x30597f0,
     .cache_factory = 0x1942f44,
     .load_track_to_deck_fn = 0x85074c,
     .roll_table = 0x3070c30},
};
#else
// 5.4.0 (BuildID cc223c87...): Gen-1 armhf Engine.
static const struct engine_edit edits_540[] = {
    {0x17e140cu, "\x20\x20\xd0\xe5\x00\x00\x91\xe5", (const char *)shadow_sync_play_jump, 8, EDIT_ONE, HF_FOUR_DECK},
    {0x9256d0u, "\xc0\x26\x9f\xe5\xc0\x36\x9f\xe5\xf4\x42\x6d\xe1\xf8\xa1\xcd\xe1\xf8\x60\xcd\xe1\xf0\x81\xcd\xe1\x20\xe0\x8d\xe5\x20\xb0\x8d\xe2\xe4\xd0\x4d\xe2\x02\x20\x8f\xe0\x3c\x10\x91\xe5\x00\x01\x0b\xe5\x98\x46\x9f\xe5\x03\x30\x92\xe7\x00\x00\x51\xe3\x04\x40\x8f",
        // BL re-encoded for QString::fromUtf8(QByteArrayView)@plt at 0x16bb50.
        "\x10\x40\x2d\xe9\x00\x40\xa0\xe1\x1e\x10\xa0\xe3\x0c\x20\x8f\xe2\x1a\x19\xe1\xeb\x04\x00\xa0\xe1\x10\x80\xbd\xe8\x00\xf0\x20\xe3\x2f\x75\x73\x72\x2f\x6c\x6f\x63\x61\x6c\x2f\x62\x69\x6e\x2f\x73\x74\x65\x6d\x73\x2d\x70\x72\x6f\x63\x65\x73\x73\x6f\x72\x00", 63, EDIT_STEMS, HF_STEMS},
    {0x927174u, "\x8c\xc7\x9f\xe5", "\x1e\xff\x2f\xe1", 4, EDIT_STEMS, HF_STEMS},
    {0x164d2d8u, "\xe4\x20\x9f\xe5\xdc\x30\x9f\xe5", (const char *)config_jump, 8, EDIT_STEMS, HF_ALWAYS},
    // #381: Mixstream Pro (NH08, hasDJFx==0) falls through to MainFxCollection (all 26 Beat FX).
    // Strictly board-gated via EDIT_MIXSTREAM_FX so non-Mixstream players/consoles stay untouched.
    {0xe658d8u, "\x52\x00\x00\x0a", "\x00\xf0\x20\xe3", 4, EDIT_MIXSTREAM_FX, HF_SWEEP_FX},
    {0xdfd434u, "\xbb\x03\x00\x0a", "\xbb\x03\x00\xea", 4, EDIT_STEMS, HF_SWEEP_FX},
    {0x2030618u, "aac", "mp3", 4, EDIT_ONE, HF_GATEWAY},
    {0x16588d0u, "\x24\x30\xc4\xe5", "\x00\xf0\x20\xe3", 4, EDIT_ONE, HF_LIMITER_MENU},
    {0x90b4d0u, "\x40\x33\x1b\xe5\x00\x00\x54\xe3", (const char *)stems_feature_jump, 8, EDIT_ONE, HF_STEMS},
    {0x765fc0u, "\x07\x00\x00\x0a", "\x07\x00\x00\xea", 4, EDIT_ONE, HF_STEMS},
    {0x1b45044u, "\x00\x60\xa0\xe3", "\x04\x60\xa0\xe3", 4, EDIT_ONE, HF_FILESYSTEMS},
    {0x1b44fa0u, "\x00\x40\xa0\x03", "\x01\x40\xa0\x03", 4, EDIT_ONE, HF_FILESYSTEMS},
    {0x177bbc8u, "\xfa\x01\x00\x1a", "\x00\xf0\x20\xe3", 4, EDIT_ONE, HF_FILESYSTEMS},
    // TidalAPI base URL -> stream-sync /v1/ (5.4.0 XORs byte i with 0x01 + i)
    {0x345378u, "\x69\x76\x77\x74\x76\x3c\x28\x27\x68\x7a\x62\x22\x79\x67\x6b\x71\x7d\x3c\x70\x7b\x78\x39\x61\x29", "\x69\x76\x77\x74\x3f\x29\x28\x39\x3b\x3d\x25\x3c\x23\x3e\x21\x21\x2b\x2a\x23\x2c\x25\x39\x61\x29", 24, EDIT_GATEWAY, HF_GATEWAY},
    // TidalAPI auth URL -> stream-sync /au// (5.4.0 XORs byte i with 0x49 + i)
    {0x345390u, "\x21\x3e\x3f\x3c\x3e\x74\x60\x7f\x30\x27\x27\x3c\x7b\x22\x3e\x3c\x38\x36\x75\x3f\x32\x33\x70\x16", "\x21\x3e\x3f\x3c\x77\x61\x60\x61\x63\x65\x7d\x64\x7b\x66\x79\x69\x63\x62\x6b\x64\x6d\x71\x3e\x15", 24, EDIT_GATEWAY, HF_GATEWAY},
    // TidalAPI auth URL suffix 1/ -> //
    {0x345150u, "\x50\x3d\x04\xe3", "\x4e\x3d\x04\xe3", 4, EDIT_GATEWAY, HF_GATEWAY},
    // allowReadOnlyMount shifted +4 to +0x23c
    {0x62c7c4u, "\x3c\x32\xd0\xe5", "\x00\x30\xa0\xe3", 4, EDIT_ONE, HF_READONLY_STICKS},
    {0x17981c8u, "\x1c\x00\xd4\xe5", "\x00\x00\xa0\xe3", 4, EDIT_ONE, HF_READONLY_STICKS},
    {0x179812cu, "\x01\x00\x24\xe2", "\x00\x00\xa0\xe3", 4, EDIT_ONE, HF_READONLY_STICKS},
    // #159 StreamingProviderInterface::connectedSSO() -> true, isDisconnectedFromProfile() -> false
    {0xca39e4u, "\xda\x05\xd0\xe5", "\x01\x00\xa0\xe3", 4, EDIT_ONE, HF_SSO},
    {0xca3a40u, "\x01\x00\x20\xe2", "\x00\x00\xa0\xe3", 4, EDIT_ONE, HF_SSO},
    // #49 SamplerOutput non-console fallback keeps Layer A / Layer B when isPlayer (+0x23d) is cleared
    {0x1a4ca28u, "\x4e\x01\x00\x1a", "\x4e\x01\x00\xea", 4, EDIT_ONE, HF_FOUR_DECK},
    // #207 Reverb (Classic) decay formula
    {0x1825ac8u, "\x67\x7a\x37\xee\x5f\x8a\x9f\xed", (const char *)reverb_time_jump, 8, EDIT_REVERB, HF_REVERB_TAIL},
    // #336 S17 InstantDoubleControl
    {0xdd1b78u, "\x00\x10\xa0\xe3", "\x00\x10\xe0\xe3", 4, EDIT_ONE, HF_INSTANT_DOUBLE},
    {0xdc5660u, "\x70\x00\x00\xba", "\x70\x00\x00\xda", 4, EDIT_ONE, HF_INSTANT_DOUBLE},
    // #206 Recording with streaming tracks (all-in-ones only). All 8 sites or none.
    {0x6ee598u, "\x20\x30\x83\xe3", "\x00\xf0\x20\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7ac068u, "\xf1\x70\xd4\x15", "\x00\x70\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7ac514u, "\xf1\x70\xd4\x15", "\x00\x70\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7b5714u, "\xf1\x30\xd6\xe5", "\x00\x30\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7b5a8cu, "\xf1\x30\xd7\xe5", "\x00\x30\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x8a36fcu, "\xa3\xfe\xff\x0a", "\xa3\xfe\xff\xea", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x8b1f9cu, "\x9b\xff\xff\x1a", "\x00\xf0\x20\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0xdab9b0u, "\x9f\x00\x00\x1a", "\x00\xf0\x20\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
};

// 5.4.0-sclive4 (BuildID 1e672e73...): Gen-2 armhf Engine.
static const struct engine_edit edits_540_sclive[] = {
    {0xd7334cu, "\xf4\x42\x6d\xe1\xf8\x60\xcd\xe1", (const char *)aux_process_jump, 8, EDIT_AUX, HF_AUX_INPUT},
    {0xe6e08cu, "\xf8\x41\x6d\xe1\xec\xc2\x9f\xe5", (const char *)aux_control_jump, 8, EDIT_AUX, HF_AUX_INPUT},
    {0x1cc7560u, "\xf4\x42\x6d\xe1\x00\x40\xa0\xe1", (const char *)aux_init_jump, 8, EDIT_AUX, HF_AUX_INPUT},
    {0x952388u, "\xc0\x26\x9f\xe5\xc0\x36\x9f\xe5\xf4\x42\x6d\xe1\xf8\xa1\xcd\xe1\xf8\x60\xcd\xe1\xf0\x81\xcd\xe1\x20\xe0\x8d\xe5\x20\xb0\x8d\xe2\xe4\xd0\x4d\xe2\x02\x20\x8f\xe0\x3c\x10\x91\xe5\x00\x01\x0b\xe5\x98\x46\x9f\xe5\x03\x30\x92\xe7\x00\x00\x51\xe3\x04\x40\x8f",
        // BL re-encoded for QString::fromUtf8(QByteArrayView)@plt at 0x16d1ac.
        "\x10\x40\x2d\xe9\x00\x40\xa0\xe1\x1e\x10\xa0\xe3\x0c\x20\x8f\xe2\x83\x6b\xe0\xeb\x04\x00\xa0\xe1\x10\x80\xbd\xe8\x00\xf0\x20\xe3\x2f\x75\x73\x72\x2f\x6c\x6f\x63\x61\x6c\x2f\x62\x69\x6e\x2f\x73\x74\x65\x6d\x73\x2d\x70\x72\x6f\x63\x65\x73\x73\x6f\x72\x00", 63, EDIT_STEMS, HF_STEMS},
    {0x94fadcu, "\x8c\xc7\x9f\xe5", "\x1e\xff\x2f\xe1", 4, EDIT_STEMS, HF_STEMS},
    {0x16b40dcu, "\xe0\x20\x9f\xe5\xd8\x30\x9f\xe5", (const char *)config_jump, 8, EDIT_STEMS, HF_ALWAYS},
    // #381: Mixstream Pro+ / Pro Go (NH08S/NH10) falls through to MainFxCollection (all 26 Beat FX).
    // Strictly board-gated via EDIT_MIXSTREAM_FX so SC LIVE / PRIME 4+ stay untouched.
    {0xe76364u, "\x54\x00\x00\x0a", "\x00\xf0\x20\xe3", 4, EDIT_MIXSTREAM_FX, HF_SWEEP_FX},
    {0xe0cbf0u, "\xb3\x03\x00\x0a", "\xb3\x03\x00\xea", 4, EDIT_STEMS, HF_SWEEP_FX},
    {0x209efecu, "aac", "mp3", 4, EDIT_ONE, HF_GATEWAY},
    {0x16cbb28u, "\x24\x30\xc4\xe5", "\x00\xf0\x20\xe3", 4, EDIT_ONE, HF_LIMITER_MENU},
    {0x9271d8u, "\x38\x33\x1b\xe5\x00\x00\x54\xe3", (const char *)stems_feature_jump, 8, EDIT_ONE, HF_STEMS},
    {0x77af44u, "\x07\x00\x00\x0a", "\x07\x00\x00\xea", 4, EDIT_ONE, HF_STEMS},
    {0x1ba25acu, "\x00\x60\xa0\xe3", "\x04\x60\xa0\xe3", 4, EDIT_ONE, HF_FILESYSTEMS},
    {0x1ba2508u, "\x00\x40\xa0\x03", "\x01\x40\xa0\x03", 4, EDIT_ONE, HF_FILESYSTEMS},
    {0x17ec9d0u, "\xfa\x01\x00\x1a", "\x00\xf0\x20\xe3", 4, EDIT_ONE, HF_FILESYSTEMS},
    {0x3496f0u, "\x69\x76\x77\x74\x76\x3c\x28\x27\x68\x7a\x62\x22\x79\x67\x6b\x71\x7d\x3c\x70\x7b\x78\x39\x61\x29", "\x69\x76\x77\x74\x3f\x29\x28\x39\x3b\x3d\x25\x3c\x23\x3e\x21\x21\x2b\x2a\x23\x2c\x25\x39\x61\x29", 24, EDIT_GATEWAY, HF_GATEWAY},
    {0x349708u, "\x21\x3e\x3f\x3c\x3e\x74\x60\x7f\x30\x27\x27\x3c\x7b\x22\x3e\x3c\x38\x36\x75\x3f\x32\x33\x70\x16", "\x21\x3e\x3f\x3c\x77\x61\x60\x61\x63\x65\x7d\x64\x7b\x66\x79\x69\x63\x62\x6b\x64\x6d\x71\x3e\x15", 24, EDIT_GATEWAY, HF_GATEWAY},
    {0x3494c8u, "\x50\x3d\x04\xe3", "\x4e\x3d\x04\xe3", 4, EDIT_GATEWAY, HF_GATEWAY},
    {0x63ded8u, "\x3c\x32\xd0\xe5", "\x00\x30\xa0\xe3", 4, EDIT_ONE, HF_READONLY_STICKS},
    {0x17ee604u, "\x1c\x00\xd4\xe5", "\x00\x00\xa0\xe3", 4, EDIT_ONE, HF_READONLY_STICKS},
    {0x17ee568u, "\x01\x00\x24\xe2", "\x00\x00\xa0\xe3", 4, EDIT_ONE, HF_READONLY_STICKS},
    {0x872350u, "\x87\x00\x00\x0a", "\x00\xf0\x20\xe3", 4, EDIT_ONE, HF_APPLE_MUSIC},
    {0xcab194u, "\xda\x05\xd0\xe5", "\x01\x00\xa0\xe3", 4, EDIT_ONE, HF_SSO},
    {0xcab1f0u, "\x01\x00\x20\xe2", "\x00\x00\xa0\xe3", 4, EDIT_ONE, HF_SSO},
    {0x189d4d4u, "\x67\x7a\x37\xee\x60\x8a\x9f\xed", (const char *)reverb_time_jump, 8, EDIT_REVERB, HF_REVERB_TAIL},
    {0xdddb60u, "\x00\x10\xa0\xe3", "\x00\x10\xe0\xe3", 4, EDIT_ONE, HF_INSTANT_DOUBLE},
    {0xdd1648u, "\x70\x00\x00\xba", "\x70\x00\x00\xda", 4, EDIT_ONE, HF_INSTANT_DOUBLE},
    {0x6fea40u, "\x20\x30\x83\xe3", "\x00\xf0\x20\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7bf6c4u, "\xf1\x70\xd4\x15", "\x00\x70\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7bfb70u, "\xf1\x70\xd4\x15", "\x00\x70\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7c8048u, "\xf1\x30\xd6\xe5", "\x00\x30\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x7c83c0u, "\xf1\x30\xd7\xe5", "\x00\x30\xa0\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x8c8b8cu, "\xa3\xfe\xff\x0a", "\xa3\xfe\xff\xea", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0x8c9548u, "\x9b\xff\xff\x1a", "\x00\xf0\x20\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
    {0xdb6da0u, "\x9f\x00\x00\x1a", "\x00\xf0\x20\xe3", 4, EDIT_REC_STREAM, HF_REC_STREAMING},
};

static const struct engine_build engine_builds[] = {
    {"5.4.0", "\xcc\x22\x3c\x87\x41\xb4\x65\xa4\x9a\x98\x36\x19\xba\xe9\xfa\xb0\xbc\x13\x29\x58",
     {0xf315ec, 0xf31618, 0xf316c8, 0xf316f4, 0xf31720, 0xf31644, 0xf3169c, 0x183a454, 0x183c8f0,
      0x183c764, 0x183ae3c, 0xe9ec9c, 0xe08bb4, 0xe08be0, 0xe08c0c, 0xfece54, 0x17d5240, 0xfef4a8, 0xff0518, 0xfec9d4, 0xd2bf98},
     edits_540, sizeof edits_540 / sizeof *edits_540,
     0x164d2d8, 0x164d3c4, 0x164d3c0, {0xe3, 0x264, 0x266, 0x2b7, 0x2ca},
     0x90b4d0, 0x2dfff60, 0x22f52d8, 0x90b840, 0xe51b3340,
     0x2d0bdf8, 0x1ea2fdc, 0x1e77a64, 0x1eae9fc, 0x1e771ac,
     {"\xf4\x42\x6d\xe1\xf8\x60\xcd\xe1", "\xf4\x42\x6d\xe1\x20\xe0\x8d\xe5", ""}, 0x55c, 0x102d830,
     0x2cd5e40, 0x589b98,
     .shadow_vtable_a = 0x2cbe560, .shadow_vtable_b = 0x2cbf740,
     .shadow_vtable_slot = 0xbc, .shadow_position_fn = 0x4f72dc,
     .shadow_array_offset = 0x248, .shadow_position_prefix_size = 8,
     .shadow_position_prefix = {0x0a, 0x7a, 0xd0, 0xed, 0x04, 0xb0, 0x2d, 0xe5},
     .shadow_capture_site = 0xab3574,
     .shadow_capture_prefix = {0x04, 0x30, 0x96, 0xe5, 0x00, 0x30, 0x93, 0xe5},
     .reset_uuid_fn = 0x13da5d0,
     .hide_stemmed_site = 0xe2f254, .hide_stems_feat_slot = 0x2e094fc,
     .track_is_demo_slot = 69, .track_is_stemmed_slot = 66,
     .recorder_buf_site = 0x1a9ab58,
     .loop_mult_div_site = 0x19c5d4c, .sync_on_jump_site = 0x185ecd8,
     .wf_start_slot = 0x2cec5f0, .wf_start_fn = 0xf2fdd4,
     .wf_start_prefix = {0xf4, 0x42, 0x6d, 0xe1, 0xf8, 0x60, 0xcd, 0xe1},
     .wf_pop_slot = 0x2c75fc4, .wf_pop_fn = 0xae9d2c,
     .wf_pop_prefix = {0xf4, 0x42, 0x6d, 0xe1, 0xf0, 0x81, 0xcd, 0xe1},
     .eject_deck_cb = 0x684d84, .eject_blocker = 0x63a124, .cached_file_map_mutex = 0x2e0943c, .cached_file_map_header = 0x2e09458,
     .cache_factory = 0x18d798c,
     .load_track_to_deck_fn = 0x6cdcac,
     .roll_table = 0x2e15850},
    {"5.4.0-sclive4", "\x1e\x67\x2e\x73\x5d\xea\xef\x5f\x96\xf6\x6a\x89\xbd\x0c\x22\xfc\x79\x42\xf4\x7a",
     {0xf410f4, 0xf41120, 0xf411d0, 0xf411fc, 0xf41228, 0xf4114c, 0xf411a4, 0x1883cbc, 0x18861c0,
      0x1886034, 0x18846b8, 0xeb14bc, 0xe1811c, 0xe18148, 0xe18174, 0xffed88, 0x1809d04, 0x10014a8, 0x1002518, 0xffe908, 0xd31b58},
     edits_540_sclive, sizeof edits_540_sclive / sizeof *edits_540_sclive,
     0x16b40dc, 0x16b41c4, 0x16b41c0, {0xe3, 0x264, 0x266, 0x2b7, 0x2ca},
     0x9271d8, 0x2e823e0, 0x2375785, 0x927554, 0xe51b3338,
     0x2d8ddb4, 0x1f1187c, 0x1ee6304, 0x1f1d29c, 0x1ee5a4c,
     {"\xf4\x42\x6d\xe1\xf8\x60\xcd\xe1", "\xf4\x42\x6d\xe1\x20\xe0\x8d\xe5", ""}, 0x55c, 0x103d1d4,
     0x2d579d8, 0x59585c,
     .shadow_vtable_a = 0x2d3fe40, .shadow_vtable_b = 0x2d41020,
     .shadow_vtable_slot = 0xbc, .shadow_position_fn = 0x5004f4,
     .shadow_array_offset = 0x248, .shadow_position_prefix_size = 8,
     .shadow_position_prefix = {0x0a, 0x7a, 0xd0, 0xed, 0x04, 0xb0, 0x2d, 0xe5},
     .shadow_capture_site = 0xab58cc,
     .shadow_capture_prefix = {0x04, 0x30, 0x96, 0xe5, 0x00, 0x30, 0x93, 0xe5},
     .reset_uuid_fn = 0x143ee0c,
     .hide_stemmed_site = 0xe3e7e4, .hide_stems_feat_slot = 0x2e8b9e4,
     .track_is_demo_slot = 69, .track_is_stemmed_slot = 66,
     .recorder_buf_site = 0x1b1f82c,
     .loop_mult_div_site = 0x1a1ca3c, .sync_on_jump_site = 0x18ad510,
     .wf_start_slot = 0x2d6e468, .wf_start_fn = 0xf3e8c8,
     .wf_start_prefix = {0xf4, 0x42, 0x6d, 0xe1, 0xf8, 0x60, 0xcd, 0xe1},
     .wf_pop_slot = 0x2cf7570, .wf_pop_fn = 0xae1390,
     .wf_pop_prefix = {0xf4, 0x42, 0x6d, 0xe1, 0xf0, 0x81, 0xcd, 0xe1},
     .eject_deck_cb = 0x69721c, .eject_blocker = 0x64aff8, .cached_file_map_mutex = 0x2e8b990, .cached_file_map_header = 0x2e8b9ac,
     .cache_factory = 0x192b734,
     .load_track_to_deck_fn = 0x6bac2c,
     .roll_table = 0x2e95a20},
};
#endif

static void select_build(const struct engine_build *b) {
    build = b;
    for (unsigned i = 0; i < DSP_HOOK_COUNT; i++) dsp_hooks[i].offset = b->dsp[i];
}

static int engine_base(struct dl_phdr_info *info, size_t size, void *out) {
    (void)size;
    for (size_t i = 0; i < info->dlpi_phnum; i++) {
        const ElfW(Phdr) *p = &info->dlpi_phdr[i];
        if (p->p_type != PT_NOTE) continue;
        const uchar *at = (const uchar *)(info->dlpi_addr + p->p_vaddr), *end = at + p->p_memsz;
        while ((size_t)(end - at) >= sizeof(ElfW(Nhdr))) {
            const ElfW(Nhdr) *n = (const void *)at;
            size_t names = ((size_t)n->n_namesz + 3) & ~(size_t)3;
            size_t desc = ((size_t)n->n_descsz + 3) & ~(size_t)3;
            at += sizeof *n;
            if (names > (size_t)(end - at) || desc > (size_t)(end - at) - names) break;
            if (n->n_type == NT_GNU_BUILD_ID && n->n_namesz == 4 && n->n_descsz == 20 && !memcmp(at, "GNU", 4))
                for (size_t b = 0; b < sizeof engine_builds / sizeof *engine_builds; b++)
                    if (!memcmp(at + names, engine_builds[b].id, 20)) {
                        select_build(&engine_builds[b]);
                        *(uintptr_t *)out = info->dlpi_addr;
                    }
            at += names + desc;
        }
    }
    return 1; // the first object is the program itself
}

static int edit_state(uintptr_t base, const struct engine_edit *e) {
    const void *at = (const void *)(base + e->offset);
    if (!memcmp(at, e->replacement, e->size)) return 2;
    if (!memcmp(at, e->expected, e->size)) return 1;
    return 0;
}

static void install_sqlite_hooks(uintptr_t base, size_t page);
static void install_uuid_overview_hook(uintptr_t base, size_t page);
static void install_drive_protect_hook(uintptr_t base, size_t page);
static void install_bt_send(uintptr_t base, size_t page);
static void *dp_fdatasync_cache, *dp_statvfs_cache, *dp_statvfs64_cache;
#if !defined(__aarch64__)
static void install_rekordbox_rows(uintptr_t base, size_t page);
static void install_rekordbox_analysis(uintptr_t base, size_t page);
static void install_shadow_analysis(uintptr_t base, size_t page);
static int install_stream_ov_replay(uintptr_t base, size_t page);
static void install_shadow_browse(uintptr_t base, size_t page);
static void install_rekordbox_browse(uintptr_t base, size_t page);
static void install_stems_folder_row(uintptr_t base, size_t page);
#endif

/* #336 S20 (t/71377): Stock Engine's Deck::updateTrackMetadata HideTitleArtist
 * branch unconditionally sets /Engine/DeckN/Track/Stemmed to false, disabling
 * StemsOverrides.qml (PRIME 4 G2 / SYSTEM ONE physical Acapella & Instrumental
 * buttons) and StemsLevel.qml whenever Hide Title/Artist is enabled. Replace
 * only the Stemmed-clear block so Stemmed keeps Track::isStemmed() under the
 * same (StemsPreRenderedPlayback::isEnabled() || Track::isDemoContentTrack())
 * rule as the normal branch while title/artist/album-art stay hidden. */
static uintptr_t hide_stems_feat_addr;
static uint32_t hide_track_demo_slot, hide_track_stemmed_slot;

static void apply_hide_title_stemmed(void *track, void *translator) {
    if (!track || !translator) return;
    int allow = 0;
    uintptr_t fslot = __atomic_load_n(&hide_stems_feat_addr, __ATOMIC_ACQUIRE);
    if (fslot) {
        void *feat = *(void **)fslot;
        if (feat) {
            void **fvt = *(void ***)feat;
            if (fvt && fvt[0]) {
                _Bool (*is_enabled)(void *) = (_Bool (*)(void *))fvt[0];
                if (is_enabled(feat)) allow = 1;
            }
        }
    }
    void **tvt = *(void ***)track;
    if (!allow && tvt) {
        uint32_t demo_slot = __atomic_load_n(&hide_track_demo_slot, __ATOMIC_ACQUIRE);
        if (demo_slot && tvt[demo_slot]) {
            _Bool (*is_demo)(void *) = (_Bool (*)(void *))tvt[demo_slot];
            if (is_demo(track)) allow = 1;
        }
    }
    _Bool stemmed = 0;
    if (allow && tvt) {
        uint32_t stem_slot = __atomic_load_n(&hide_track_stemmed_slot, __ATOMIC_ACQUIRE);
        if (stem_slot && tvt[stem_slot]) {
            _Bool (*is_stemmed)(void *) = (_Bool (*)(void *))tvt[stem_slot];
            if (is_stemmed(track)) stemmed = 1;
        }
    }
    void **trvt = *(void ***)translator;
    if (trvt && trvt[40]) {
        void (*set_state)(void *, _Bool) = (void (*)(void *, _Bool))trvt[40];
        set_state(translator, stemmed);
    }
}

static void install_hide_title_stems_fix(uintptr_t base, size_t page) {
    if (!build || !build->hide_stemmed_site || !hf_on(HF_STEMS)) return;
    uintptr_t site = base + build->hide_stemmed_site;
#if defined(__aarch64__)
    const uint32_t *p = (const uint32_t *)site;
    if ((p[0] & 0xffc003ffu) != 0x910002c0u /* add x0, x22, #imm */ || p[1] != 0xf9400301u /* ldr x1, [x24] */ ||
        p[2] != 0xf940a022u /* ldr x2, [x1, #320] */ || p[3] != 0xeb00005fu /* cmp x2, x0 */ ||
        (p[4] & 0xff00001fu) != 0x54000001u /* b.ne */ || p[5] != 0xaa1803e0u /* mov x0, x24 */ ||
        (p[6] & 0xfc000000u) != 0x94000000u /* bl */)
        return;
    uint32_t stub_code[10] = {
        0xaa1303e0u, /* mov  x0, x19 (Track*) */
        0xaa1803e1u, /* mov  x1, x24 (m_stemmed TwoStateTranslator*) */
        0x58000090u, /* ldr  x16, [pc, #16] */
        0xd63f0200u, /* blr  x16 */
        0x58000090u, /* ldr  x16, [pc, #16] */
        0xd61f0200u, /* br   x16 */
        0, 0, 0, 0
    };
    uint64_t fn64 = (uint64_t)(uintptr_t)&apply_hide_title_stemmed;
    uint64_t back64 = (uint64_t)(site + 0x1cu);
    memcpy(&stub_code[6], &fn64, 8);
    memcpy(&stub_code[8], &back64, 8);
    void *stub = rx_code(stub_code, sizeof stub_code, page);
    uint32_t jump[4] = {0x58000050u, 0xd61f0200u, 0, 0};
    uint64_t to = (uint64_t)(uintptr_t)stub;
    memcpy(&jump[2], &to, 8);
#else
    const uint32_t *p = (const uint32_t *)site;
    if ((p[0] & 0xfffff000u) != 0xe59f2000u || p[1] != 0xe5973000u ||
        p[2] != 0xe08f2002u || p[3] != 0xe59330a0u || p[4] != 0xe1530002u ||
        (p[5] & 0xff000000u) != 0x1a000000u || p[6] != 0xe1a00007u ||
        (p[7] & 0xff000000u) != 0xeb000000u)
        return;
    uint32_t stub_code[7] = {
        0xe1a00004u, /* mov  r0, r4 (Track*) */
        0xe1a01007u, /* mov  r1, r7 (m_stemmed TwoStateTranslator*) */
        0xe59f3004u, /* ldr  r3, [pc, #4] */
        0xe12fff33u, /* blx  r3 */
        0xe59ff000u, /* ldr  pc, [pc, #0] */
        (uint32_t)(uintptr_t)&apply_hide_title_stemmed,
        (uint32_t)(site + 0x20u),
    };
    void *stub = rx_code(stub_code, sizeof stub_code, page);
    uint32_t jump[2] = {0xe51ff004u, (uint32_t)(uintptr_t)stub};
#endif
    uintptr_t prev_feat = __atomic_load_n(&hide_stems_feat_addr, __ATOMIC_RELAXED);
    uint32_t prev_demo = __atomic_load_n(&hide_track_demo_slot, __ATOMIC_RELAXED);
    uint32_t prev_stem = __atomic_load_n(&hide_track_stemmed_slot, __ATOMIC_RELAXED);
    __atomic_store_n(&hide_stems_feat_addr, build->hide_stems_feat_slot ? base + build->hide_stems_feat_slot : 0, __ATOMIC_RELEASE);
    __atomic_store_n(&hide_track_demo_slot, build->track_is_demo_slot, __ATOMIC_RELEASE);
    __atomic_store_n(&hide_track_stemmed_slot, build->track_is_stemmed_slot, __ATOMIC_RELEASE);
    if (try_patch_bytes(HF_STEMS, site, jump, sizeof jump, page)) {
        fprintf(stderr, "engine-ui-hook: Hide Title/Artist Stems preservation installed\n");
    } else {
        __atomic_store_n(&hide_stems_feat_addr, prev_feat, __ATOMIC_RELEASE);
        __atomic_store_n(&hide_track_demo_slot, prev_demo, __ATOMIC_RELEASE);
        __atomic_store_n(&hide_track_stemmed_slot, prev_stem, __ATOMIC_RELEASE);
        munmap(stub, page);
    }
}

/* #336 S9 (t/71431): Auto-loop beat-grid desync on wrap in Bar/Beat Sync.
 *
 * 1. LoopRegion::isLengthMultipleOf checks the lower-wrap remainder with
 *    vdiv/fdiv (0.0 - rem) / rem = -1.0 and compares |-1.0| <= 1e-5, which
 *    always fails for any positive remainder >= DBL_EPSILON. Changing the
 *    divisor register from d0 (rem) to d8 (period, preserved throughout the
 *    function) makes the lower check symmetric with the upper check.
 * 2. SyncModifier::onJump checks fmod(|delta|, 4.0) <= 1e-12 with no upper-wrap
 *    guard, so a 1-ULP-short wrap (-31.99999999999997) produces rem = 3.99999999999997
 *    and fires ResetSyncLeadPhase / RequestSwitchToTempoSync. Snapping nonzero
 *    jump deltas within 1e-4 beats (~2.2 samples @ 120 BPM) of an integer beat
 *    keeps both lead and follower phase-locked while leaving genuine off-grid
 *    and sub-beat jumps untouched.
 */
typedef void (*sync_on_jump_fn)(void *, void *, double);
static sync_on_jump_fn sync_on_jump_original;

static double snap_integer_beat_delta(double delta) {
    if (!isfinite(delta)) return delta;
    double a = fabs(delta);
    if (a < 0.5 || a > 1e9) return delta;
    double nearest = (double)(int32_t)(a + 0.5);
    if (fabs(a - nearest) <= 1e-4) return delta < 0.0 ? -nearest : nearest;
    return delta;
}

static void hook_sync_on_jump(void *self, void *jump_info, double delta) {
    sync_on_jump_fn orig = __atomic_load_n(&sync_on_jump_original, __ATOMIC_ACQUIRE);
    if (orig) orig(self, jump_info, snap_integer_beat_delta(delta));
}

static void install_autoloop_sync_fix(uintptr_t base, size_t page) {
    if (!build || !hf_on(HF_DSP_GUARDS)) return;
    int patched = 0;
    if (build->loop_mult_div_site) {
        uintptr_t div_at = base + build->loop_mult_div_site;
#if defined(__aarch64__)
        const uint32_t *dp = (const uint32_t *)div_at;
        int div_ok = dp[0] == 0x1e601842u /* fdiv d2, d2, d0 */ &&
                     (dp[1] & 0x9f00001fu) == 0x90000001u /* adrp x1, ... */ &&
                     (dp[2] & 0xffc003ffu) == 0xfd400024u /* ldr d4, [x1, #imm] (1e-5) */ &&
                     dp[3] == 0x1e60c042u /* fabs d2, d2 */ &&
                     dp[4] == 0x1e642050u /* fcmpe d2, d4 */;
        uint32_t fixed_div = 0x1e681842u; /* fdiv d2, d2, d8 */
        if (div_ok && try_patch_bytes(HF_DSP_GUARDS, div_at, &fixed_div, sizeof fixed_div, page)) {
            patched = 1;
        }
#else
        static const uint32_t stock_div[5] = {
            0xeec03b80u, /* vdiv.f64 d19, d16, d0 */
            0xeddf4b24u, /* vldr d20, [pc, #144] (1e-5) */
            0xeef03be3u, /* vabs.f64 d19, d19 */
            0xeef43be4u, /* vcmpe.f64 d19, d20 */
            0xeef1fa10u, /* vmrs APSR_nzcv, fpscr */
        };
        uint32_t fixed_div = 0xeec03b88u; /* vdiv.f64 d19, d16, d8 */
        if (!memcmp((const void *)div_at, stock_div, sizeof stock_div) &&
            try_patch_bytes(HF_DSP_GUARDS, div_at, &fixed_div, sizeof fixed_div, page)) {
            patched = 1;
        }
#endif
    }
    if (build->sync_on_jump_site) {
        uintptr_t oj_at = base + build->sync_on_jump_site;
#if defined(__aarch64__)
        const uint32_t *p = (const uint32_t *)oj_at;
        if (p[0] == 0xd503233fu /* paciasp */ && p[1] == 0xd10283ffu /* sub sp, sp, #0xa0 */ &&
            (p[2] & 0x9f00001fu) == 0x90000002u /* adrp x2, GOT */ &&
            (p[3] & 0xffc003ffu) == 0xf9400042u /* ldr x2, [x2, #imm] */) {
            int64_t imm21 = (int64_t)((((p[2] >> 5) & 0x7ffffu) << 2) | ((p[2] >> 29) & 3u));
            if (imm21 & (1LL << 20)) imm21 |= ~((1LL << 21) - 1);
            uintptr_t got_addr = (((oj_at + 8) & ~(uintptr_t)0xfffu) + (uintptr_t)(imm21 << 12)) +
                                 (uintptr_t)(((p[3] >> 10) & 0xfffu) * 8u);
            uint32_t tramp_code[10] = {
                p[0], p[1],
                0x58000082u, /* ldr x2, [pc, #16] */
                0xf9400042u, /* ldr x2, [x2] */
                0x58000090u, /* ldr x16, [pc, #16] */
                0xd61f0200u, /* br x16 */
                0, 0, 0, 0
            };
            uint64_t got64 = (uint64_t)got_addr, back64 = (uint64_t)(oj_at + 16);
            memcpy(&tramp_code[6], &got64, 8);
            memcpy(&tramp_code[8], &back64, 8);
            void *tramp = rx_code(tramp_code, sizeof tramp_code, page);
            sync_on_jump_fn prev = __atomic_load_n(&sync_on_jump_original, __ATOMIC_RELAXED);
            __atomic_store_n(&sync_on_jump_original, (sync_on_jump_fn)tramp, __ATOMIC_RELEASE);
            uint32_t jump[4] = {0x58000050u, 0xd61f0200u, 0, 0};
            uint64_t to = (uint64_t)(uintptr_t)hook_sync_on_jump;
            memcpy(&jump[2], &to, 8);
            if (try_patch_bytes(HF_DSP_GUARDS, oj_at, jump, sizeof jump, page)) {
                patched = 1;
            } else {
                __atomic_store_n(&sync_on_jump_original, prev, __ATOMIC_RELEASE);
                munmap(tramp, page);
            }
        }
#else
        static const uint32_t stock_oj[4] = {
            0xe16d42f0u, /* strd r4, [sp, #-32]! */
            0xe1cd60f8u, /* strd r6, [sp, #8] */
            0xe58db018u, /* str fp, [sp, #24] */
            0xe1cd81f0u, /* strd r8, [sp, #16] */
        };
        if (!memcmp((const void *)oj_at, stock_oj, sizeof stock_oj)) {
            const uint32_t *p = (const uint32_t *)oj_at;
            uint32_t tramp_code[4] = {p[0], p[1], 0xe51ff004u, (uint32_t)(oj_at + 8)};
            void *tramp = rx_code(tramp_code, sizeof tramp_code, page);
            sync_on_jump_fn prev = __atomic_load_n(&sync_on_jump_original, __ATOMIC_RELAXED);
            __atomic_store_n(&sync_on_jump_original, (sync_on_jump_fn)tramp, __ATOMIC_RELEASE);
            uint32_t jump[2] = {0xe51ff004u, (uint32_t)(uintptr_t)hook_sync_on_jump};
            if (try_patch_bytes(HF_DSP_GUARDS, oj_at, jump, sizeof jump, page)) {
                patched = 1;
            } else {
                __atomic_store_n(&sync_on_jump_original, prev, __ATOMIC_RELEASE);
                munmap(tramp, page);
            }
        }
#endif
    }
    if (patched) fprintf(stderr, "engine-ui-hook: auto-loop sync precision fix installed\n");
}

/* Streaming Stems import-only guard (non-RT, runs on EMain):
 * /Client/Librarian/AddToDatabaseAndLoadToDeck1 imports a local file into
 * Engine's internal m.db on Engine's own JobController (obeying #49), then
 * calls LibrarianCollectionController::loadTrackToDeck(this, path, deck, uri, id)
 * with uri = QUrl::fragment() (FUN_00987640). When uri carries the
 * "enginex-import-only" marker, return before touching any deck so Stems
 * imports never load/eject a visible deck or refresh the UI. */
struct qt6_qstring_view {
    void *d;
    const uint16_t *ptr;
    intptr_t size;
};
typedef void (*load_track_to_deck_fn_t)(void *self, const void *path, int deck, const void *uri, int64_t universal_id);
static load_track_to_deck_fn_t load_track_to_deck_original;

static int is_enginex_import_only_uri(const void *uri_qstr) {
    if (!uri_qstr) return 0;
    const struct qt6_qstring_view *s = (const struct qt6_qstring_view *)uri_qstr;
    static const char prefix[] = "enginex-import-only";
    const intptr_t plen = (intptr_t)(sizeof prefix - 1);
    if (!s->ptr || s->size < plen) return 0;
    if (s->size > plen && s->ptr[plen] != (uint16_t)'=') return 0;
    for (intptr_t i = 0; i < plen; i++) {
        if (s->ptr[i] != (uint16_t)(unsigned char)prefix[i]) return 0;
    }
    return 1;
}

static void hook_load_track_to_deck(void *self, const void *path, int deck, const void *uri, int64_t universal_id) {
    if (is_enginex_import_only_uri(uri)) return;
    load_track_to_deck_fn_t orig = __atomic_load_n(&load_track_to_deck_original, __ATOMIC_ACQUIRE);
    if (orig) orig(self, path, deck, uri, universal_id);
}

static void install_stems_import_only_hook(uintptr_t base, size_t page) {
    if (!build || !build->load_track_to_deck_fn || !hf_on(HF_GATEWAY)) return;
    uintptr_t at = base + build->load_track_to_deck_fn;
#if defined(__aarch64__)
    const uint32_t *p = (const uint32_t *)at;
    if (p[0] != 0xd503233fu /* paciasp */ || p[1] != 0xd102c3ffu /* sub sp, sp, #0xb0 */ ||
        (p[2] & 0x9f00001fu) != 0x90000005u /* adrp x5, ... */ ||
        (p[3] & 0xffc003ffu) != 0xf94000a5u /* ldr x5, [x5, #imm] */)
        return;
    int64_t imm21 = (int64_t)((((p[2] >> 5) & 0x7ffffu) << 2) | ((p[2] >> 29) & 3u));
    if (imm21 & (1LL << 20)) imm21 |= ~((1LL << 21) - 1);
    uintptr_t got_addr = (((at + 8) & ~(uintptr_t)0xfffu) + (uintptr_t)(imm21 << 12)) +
                         (uintptr_t)(((p[3] >> 10) & 0xfffu) * 8u);
    uint32_t tramp_code[10] = {
        p[0], p[1],
        0x58000085u, /* ldr x5, [pc, #16] */
        0xf94000a5u, /* ldr x5, [x5] */
        0x58000090u, /* ldr x16, [pc, #16] */
        0xd61f0200u, /* br x16 */
        0, 0, 0, 0
    };
    uint64_t got64 = (uint64_t)got_addr, back64 = (uint64_t)(at + 16);
    memcpy(&tramp_code[6], &got64, 8);
    memcpy(&tramp_code[8], &back64, 8);
    void *tramp = rx_code(tramp_code, sizeof tramp_code, page);
    load_track_to_deck_fn_t prev = __atomic_load_n(&load_track_to_deck_original, __ATOMIC_RELAXED);
    __atomic_store_n(&load_track_to_deck_original, (load_track_to_deck_fn_t)tramp, __ATOMIC_RELEASE);
    uint32_t jump[4] = {0x58000050u, 0xd61f0200u, 0, 0};
    uint64_t to = (uint64_t)(uintptr_t)hook_load_track_to_deck;
    memcpy(&jump[2], &to, 8);
    if (try_patch_bytes(HF_GATEWAY, at, jump, sizeof jump, page)) {
        fprintf(stderr, "engine-ui-hook: stems import-only hook installed\n");
    } else {
        __atomic_store_n(&load_track_to_deck_original, prev, __ATOMIC_RELEASE);
        munmap(tramp, page);
    }
#else
    static const uint32_t stock_load_deck[4] = {
        0xe16d42f4u, /* strd r4, [sp, #-36]! */
        0xe1cd81f0u, /* strd r8, [sp, #16] */
        0xe1a08002u, /* mov r8, r2 */
        0xe59f2308u, /* ldr r2, [pc, #776] */
    };
    if (memcmp((const void *)at, stock_load_deck, sizeof stock_load_deck) != 0) return;
    const uint32_t *p = (const uint32_t *)at;
    uint32_t tramp_code[4] = {p[0], p[1], 0xe51ff004u, (uint32_t)(at + 8)};
    void *tramp = rx_code(tramp_code, sizeof tramp_code, page);
    load_track_to_deck_fn_t prev = __atomic_load_n(&load_track_to_deck_original, __ATOMIC_RELAXED);
    __atomic_store_n(&load_track_to_deck_original, (load_track_to_deck_fn_t)tramp, __ATOMIC_RELEASE);
    uint32_t jump[2] = {0xe51ff004u, (uint32_t)(uintptr_t)hook_load_track_to_deck};
    if (try_patch_bytes(HF_GATEWAY, at, jump, sizeof jump, page)) {
        fprintf(stderr, "engine-ui-hook: stems import-only hook installed\n");
    } else {
        __atomic_store_n(&load_track_to_deck_original, prev, __ATOMIC_RELEASE);
        munmap(tramp, page);
    }
#endif
}

static void apply_engine_edits(uintptr_t base, size_t page) {
    install_tidal_profile_sso(base, page);
    install_hide_title_stems_fix(base, page);
    install_stems_import_only_hook(base, page);
    install_recorder_buffer_guard(base, page);
    install_autoloop_sync_fix(base, page);
    install_waveform_guards(base, page);
    // A group is applied only if every site of it is stock or already patched.
    int ready[EDIT_GROUP_COUNT];
    for (unsigned i = 0; i < EDIT_GROUP_COUNT; i++) ready[i] = 1;
    ready[EDIT_AUX] = aux_ready;
    ready[EDIT_REC_STREAM] = !player_board();
    ready[EDIT_REVERB] = !player_board(); // a player has no FX units
    ready[EDIT_MIXSTREAM_FX] = mixstream_board(); // #381: Mixstream Pro/Pro+/Go only
    for (unsigned i = 0; i < build->edit_count; i++)
        if (!edit_state(base, &build->edits[i])) ready[build->edits[i].group] = 0;
    for (unsigned i = 0; i < build->edit_count; i++) {
        const struct engine_edit *e = &build->edits[i];
        if (e->group != EDIT_ONE && !ready[e->group]) continue;
        // Switched off at build time or in hook-disable.conf: the site stays stock.
        // Every group is either one feature or the getConfig site plus independent
        // features whose config lines prepare_config leaves out with them.
        if (!hf_on(e->feature)) continue;
        // An unprepared trampoline is all zero: never write it.
        if (e->replacement == (const char *)stems_feature_jump && !stems_feature_jump[1]) continue;
        if (e->replacement == (const char *)shadow_sync_play_jump && !shadow_sync_play_jump[1]) continue;
        if (e->replacement == (const char *)reverb_time_jump && !reverb_time_jump[1]) continue;
        char *at = (char *)(base + e->offset);
        if (edit_state(base, e) != 1) continue;
        uintptr_t first = (uintptr_t)at - (uintptr_t)at % page;
        if (e->size > UINTPTR_MAX - (uintptr_t)at) continue;
        uintptr_t end = (uintptr_t)at + e->size;
        uintptr_t tail = end % page;
        if (tail && page - tail > UINTPTR_MAX - end) continue;
        if (tail) end += page - tail;
        char *start = (char *)first;
        size_t span = (size_t)(end - first);
        if (mprotect(start, span, PROT_READ | PROT_WRITE)) {
            // A partial Stems trampoline set must never reach Engine startup.
            _exit(127);
        }
        memcpy(at, e->replacement, e->size);
        if (mprotect(start, span, PROT_READ | PROT_EXEC)) {
            // Do not execute Engine code with an incomplete protection transition.
            static const char error[] = "engine-ui-hook: restoring RX protection failed\n";
            write(STDERR_FILENO, error, sizeof error - 1);
            _exit(127);
        }
        __builtin___clear_cache(at, at + e->size);
        fprintf(stderr, "engine-ui-hook: applied 0x%x (%u bytes)\n", e->offset, e->size);
    }
}

// #381: Roll pad mode Hide Triplets (roll_hide_triplets=1 in settings.conf).
// Engine's static RollEntry[8] table in .bss uses libstdc++ C++11 SSO std::string
// (all 8 stock labels are <= 4 bytes, so _M_p == _M_local_buf) plus 16-byte QColor.
// Intercepting the table's atexit registration rewrites all 8 entries in-place to
// pure straight binary subdivisions (1/32..4) with zero mprotect and zero free().
struct engine_roll_entry {
    uint32_t divider;
    char *str_ptr;
    size_t str_len;
    char local_buf[16];
    unsigned char qcolor[16];
};
#if defined(__aarch64__)
_Static_assert(sizeof(struct engine_roll_entry) == 0x38, "AArch64 RollEntry size");
_Static_assert(offsetof(struct engine_roll_entry, str_ptr) == 0x08, "AArch64 RollEntry _M_p");
_Static_assert(offsetof(struct engine_roll_entry, str_len) == 0x10, "AArch64 RollEntry _M_len");
_Static_assert(offsetof(struct engine_roll_entry, local_buf) == 0x18, "AArch64 RollEntry _M_local_buf");
_Static_assert(offsetof(struct engine_roll_entry, qcolor) == 0x28, "AArch64 RollEntry QColor");
#else
_Static_assert(sizeof(struct engine_roll_entry) == 0x2c, "ARM32 RollEntry size");
_Static_assert(offsetof(struct engine_roll_entry, str_ptr) == 0x04, "ARM32 RollEntry _M_p");
_Static_assert(offsetof(struct engine_roll_entry, str_len) == 0x08, "ARM32 RollEntry _M_len");
_Static_assert(offsetof(struct engine_roll_entry, local_buf) == 0x0c, "ARM32 RollEntry _M_local_buf");
_Static_assert(offsetof(struct engine_roll_entry, qcolor) == 0x1c, "ARM32 RollEntry QColor");
#endif

static uintptr_t hook_engine_base;

// Raw-syscall settings.conf reader so early atexit interposition never recurses
// through interposed open()/fopen() or touches stdio/heap state.
static int roll_hide_triplets_enabled(void) {
    const char *path = four_deck_settings;
    if (!path || !path[0]) return 0;
    int saved_errno = errno;
    long fd = syscall(SYS_openat, AT_FDCWD, path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) {
        errno = saved_errno;
        return 0;
    }
    char buf[512], line[128];
    size_t len = 0;
    int overflow = 0, on = 0;
    for (;;) {
        long n;
        do {
            n = syscall(SYS_read, (int)fd, buf, sizeof buf);
        } while (n < 0 && errno == EINTR);
        if (n <= 0) break;
        for (long i = 0; i < n; i++) {
            char c = buf[i];
            if (c == '\n') {
                while (len > 0 && (line[len - 1] == '\r' || line[len - 1] == ' ' || line[len - 1] == '\t')) len--;
                if (!overflow && len >= 19 && !memcmp(line, "roll_hide_triplets=", 19)) {
                    size_t vlen = len - 19;
                    const char *v = line + 19;
                    on = (vlen == 1 && v[0] == '1') ||
                         (vlen == 4 && (v[0] | 0x20) == 't' && (v[1] | 0x20) == 'r' &&
                          (v[2] | 0x20) == 'u' && (v[3] | 0x20) == 'e');
                }
                len = 0;
                overflow = 0;
            } else if (len < sizeof line) {
                line[len++] = c;
            } else {
                overflow = 1;
            }
        }
    }
    if (len > 0) {
        while (len > 0 && (line[len - 1] == '\r' || line[len - 1] == ' ' || line[len - 1] == '\t')) len--;
        if (!overflow && len >= 19 && !memcmp(line, "roll_hide_triplets=", 19)) {
            size_t vlen = len - 19;
            const char *v = line + 19;
            on = (vlen == 1 && v[0] == '1') ||
                 (vlen == 4 && (v[0] | 0x20) == 't' && (v[1] | 0x20) == 'r' &&
                  (v[2] | 0x20) == 'u' && (v[3] | 0x20) == 'e');
        }
    }
    syscall(SYS_close, (int)fd);
    errno = saved_errno;
    return on;
}

static __attribute__((unused)) int apply_roll_hide_triplets(void *table_ptr) {
    if (!table_ptr) {
        hf_log("engine-ui-hook: roll_hide_triplets: null table pointer, left stock\n");
        return 0;
    }
    struct engine_roll_entry *entries = (struct engine_roll_entry *)table_ptr;
    static const uint32_t stock_dividers[8] = {32u, 24u, 16u, 12u, 8u, 6u, 4u, 2u};
    for (size_t i = 0; i < 8; i++) {
        if (entries[i].divider != stock_dividers[i] ||
            entries[i].str_ptr != entries[i].local_buf ||
            entries[i].str_len >= sizeof entries[i].local_buf ||
            entries[i].local_buf[entries[i].str_len] != '\0') {
            hf_log("engine-ui-hook: roll_hide_triplets: unexpected RollEntry table layout, left stock\n");
            return 0;
        }
    }
    if (entries[1].str_len != 4 || memcmp(entries[1].local_buf, "1/4T", 5) != 0) {
        hf_log("engine-ui-hook: roll_hide_triplets: entry[1] is not \"1/4T\", left stock\n");
        return 0;
    }
    static const struct {
        uint32_t divider;
        const char *label;
    } straight[8] = {
        {128u, "1/32"}, {64u, "1/16"}, {32u, "1/8"}, {16u, "1/4"},
        {8u, "1/2"},    {4u, "1"},     {2u, "2"},    {1u, "4"},
    };
    unsigned char green[16];
    memcpy(green, entries[0].qcolor, sizeof green);
    for (size_t i = 0; i < 8; i++) {
        size_t slen = strlen(straight[i].label);
        entries[i].divider = straight[i].divider;
        entries[i].str_ptr = entries[i].local_buf;
        entries[i].str_len = slen;
        memset(entries[i].local_buf, 0, sizeof entries[i].local_buf);
        memcpy(entries[i].local_buf, straight[i].label, slen);
        memcpy(entries[i].qcolor, green, sizeof green);
    }
    hf_log("engine-ui-hook: roll_hide_triplets applied (1/32..4 straight)\n");
    return 1;
}

static __attribute__((unused)) int roll_maybe_hide_triplets(void *obj) {
    uintptr_t base = __atomic_load_n(&hook_engine_base, __ATOMIC_ACQUIRE);
    const struct engine_build *b = build;
    if (!base || !b || !b->roll_table || obj != (void *)(base + b->roll_table))
        return 0;
    if (!hf_on(HF_UI_PACKS) || !roll_hide_triplets_enabled())
        return 0;
    return apply_roll_hide_triplets(obj);
}

#ifndef ENGINE_UI_HOOK_TEST
#if !defined(__aarch64__)
HF_INTERPOSE(HF_UI_PACKS)
int __aeabi_atexit(void *obj, void (*dtor)(void *), void *dso) {
    static void *cache;
    int (*real)(void *, void (*)(void *), void *) = next_symbol(&cache, "__aeabi_atexit");
    (void)roll_maybe_hide_triplets(obj);
    if (real) return real(obj, dtor, dso);
    static void *cxa_cache;
    int (*cxa)(void (*)(void *), void *, void *) = next_symbol(&cxa_cache, "__cxa_atexit");
    return cxa ? cxa(dtor, obj, dso) : -1;
}
#else
HF_INTERPOSE(HF_UI_PACKS)
int __cxa_atexit(void (*dtor)(void *), void *obj, void *dso) {
    static void *cache;
    int (*real)(void (*)(void *), void *, void *) = next_symbol(&cache, "__cxa_atexit");
    (void)roll_maybe_hide_triplets(obj);
    return real ? real(dtor, obj, dso) : -1;
}
#endif
#endif

int g_hook_initialized = 0;

HF_INTERPOSE(HF_ALWAYS)
__attribute__((constructor)) static void edit_engine(void) {
#ifdef ENGINE_UI_HOOK_TEST
    g_hook_initialized = 1;
#else
    const char *preload = getenv("LD_PRELOAD");
    if (preload && strstr(preload, "libengine-ui-hook.so")) {
        g_hook_initialized = 1;
    }
#endif
    if (!is_engine()) return;
    if (!g_hook_initialized) return;
    initialize_engine_cpus();
    uintptr_t base = 0;
    dl_iterate_phdr(engine_base, &base);
    if (!base) return;
    __atomic_store_n(&hook_engine_base, base, __ATOMIC_RELEASE);
    long page_size = sysconf(_SC_PAGESIZE);
    if (page_size <= 0) return;
    uintptr_t page = (uintptr_t)page_size;
    fprintf(stderr, "engine-ui-hook: Engine %s\n", build->name);
    char off[512];
    hf_describe(off, sizeof off);
    if (off[0]) fprintf(stderr, "engine-ui-hook: features off: %s\n", off);
    if (!install_shadow_position_hooks(base, page)) hf_runtime_off(HF_SHADOW_PAUSED_FOLLOW);
    hf_publish();
    if (hf_on(HF_DSP_GUARDS)) {
        /* Pre-resolve ALSA writei recovery & format query symbols in ctor so RT write never calls dlsym. */
        (void)next_symbol(&alsa_writei_cache, "snd_pcm_writei");
        (void)next_symbol(&alsa_state_cache, "snd_pcm_state");
        (void)next_symbol(&alsa_prepare_cache, "snd_pcm_prepare");
        (void)next_symbol(&alsa_close_cache, "snd_pcm_close");
        (void)next_symbol(&alsa_hw_rate_cache, "snd_pcm_hw_params_get_rate");
        (void)next_symbol(&alsa_hw_fmt_cache, "snd_pcm_hw_params_get_format");
        (void)next_symbol(&alsa_hw_ch_cache, "snd_pcm_hw_params_get_channels");
        (void)next_symbol(&alsa_hw_access_cache, "snd_pcm_hw_params_get_access");
        (void)next_symbol(&alsa_stream_cache, "snd_pcm_stream");
        (void)next_symbol(&alsa_name_cache, "snd_pcm_name");
        (void)next_symbol(&alsa_fmt_width_cache, "snd_pcm_format_physical_width");
    }
    phono_read_initial_settings();
    dp_read_initial_setting();
    if (hf_on(HF_DRIVE_PROTECT)) {
        (void)next_symbol(&dp_fdatasync_cache, "fdatasync");
        (void)next_symbol(&dp_statvfs_cache, "statvfs");
        (void)next_symbol(&dp_statvfs64_cache, "statvfs64");
    }
#if !defined(__aarch64__)
    AZ04_EXEMPT("hardware N/A: JP21 SC LIVE 4 AUX input only")
    prepare_aux(base, page);
    AZ04_EXEMPT("stock AZ04: getConfig already provides Stems/SweepFX/StemsEQ (and 4-deck on JP24); Limiter/Zoom30 are in edits_az04")
    prepare_config(base, page);
    AZ04_EXEMPT("Batch 3: player-only shadow sync play")
    prepare_shadow_sync_play(base, page);
    AZ04_EXEMPT("Batch 2: Reverb tail hook awaiting AZ04 RE")
    prepare_reverb_time(base, page);
    uint32_t expected_feature[2] = {build->feature_displaced ? build->feature_displaced : 0xe51b3340, 0xe3540000};
    if (build->feature_true && hf_on(HF_STEMS) && !memcmp((const void *)(base + build->feature_site), expected_feature, 8))
        AZ04_EXEMPT("stock AZ04: onboard Stems Pro; Batch 2 covers rekordbox analysis") prepare_stems_feature(base, page);
#endif
    apply_engine_edits(base, page);
#if !defined(__aarch64__)
    install_sqlite_hooks(base, page);
    AZ04_EXEMPT("Batch 2: rekordbox BPM/Key row hooks awaiting AZ04 RE") if (hf_on(HF_GATEWAY)) install_rekordbox_rows(base, page);
    AZ04_EXEMPT("Batch 2: rekordbox analysis and armhf-only stream overview stored-row fallback awaiting AZ04 RE")
    install_rekordbox_analysis(base, page);
    AZ04_EXEMPT("Batch 3: peer shadow instant analysis awaiting AZ04 RE")
    install_shadow_analysis(base, page);
    AZ04_EXEMPT("Batch 3: streamed overview live replay awaiting AZ04 RE")
    install_stream_ov_replay(base, page);
    AZ04_EXEMPT("Batch 3: peer shadow browse deferral awaiting AZ04 RE") if (hf_on(HF_FOUR_DECK)) install_shadow_browse(base, page);
    AZ04_EXEMPT("Batch 2: rekordbox USB browse on-demand awaiting AZ04 RE")
    install_rekordbox_browse(base, page);
    AZ04_EXEMPT("Batch 2: Stems rows in the rekordbox folders awaiting AZ04 RE (rb-bridge writes no marker on arm64)")
    install_stems_folder_row(base, page);
#else
    if (hf_on(HF_SQLITE_TUNING) || hf_on(HF_TELEMETRY_BLOCK)) install_sqlite_hooks(base, page);
#endif
    install_uuid_overview_hook(base, page);
    install_drive_protect_hook(base, page);
    int dsp_ready = hf_on(HF_DSP_GUARDS) && install_dsp_hooks(base, page);
    if (dsp_ready) {
        if (hf_on(HF_BLUETOOTH)) install_bt_send(base, page);
#if !defined(__aarch64__)
        AZ04_EXEMPT("Batch 3 / hardware N/A: player PX selector; AZ04 consoles have no native PX selector")
        fx_selector_supported = install_px_scope(base, page, build->name);
#endif
        cfx_installed = install_cfx_scope(base, page, build->name);
    }
    start_feature_workers(dsp_ready);
}

// Unknown or unsafe values fall back to the English pack.
static void pack_dir(char *out, size_t size) {
    char lang[16] = "en";
    FILE *f = fopen(UI_ROOT "/settings.conf", "r");
    if (f) {
        char line[64];
        while (fgets(line, sizeof line, f)) {
            if (strncmp(line, "lang=", 5))
                continue;
            line[strcspn(line, "\r\n")] = 0;
            if (!strcmp(line + 5, "zh-Hans") || !strcmp(line + 5, "zh-Hant") || !strcmp(line + 5, "es"))
                strcpy(lang, line + 5);
        }
        fclose(f);
    }
    snprintf(out, size, UI_ROOT "/packs/%s", lang);
}

// Returns {be32 size, bytes} as rcc lays out an uncompressed file, or NULL.
static uchar *load_blob(const char *path) {
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0)
        return NULL;
    struct stat st;
    uchar *blob = NULL;
    if (fstat(fd, &st) == 0 && S_ISREG(st.st_mode) && st.st_size > 0 && st.st_size < 16 * 1024 * 1024 &&
        (blob = malloc((size_t)st.st_size + 4))) {
        put32(blob, (uint32_t)st.st_size);
        size_t got = 0;
        while (got < (size_t)st.st_size) {
            ssize_t n = read(fd, blob + 4 + got, (size_t)st.st_size - got);
            if (n <= 0) {
                free(blob);
                blob = NULL;
                break;
            }
            got += (size_t)n;
        }
    }
    close(fd);
    return blob;
}

#if defined(__aarch64__)
// Qt finds a file at data + a signed 32-bit offset (sign-extended with sxtw on AArch64).
// On a 64-bit Engine the heap is far from data, so map each blob within 0..0x7fffffff
// (positive signed 32-bit offset) above it; start 512 MiB up, clear of the Engine image
// and its brk heap.
// End of the first mapping overlapping [addr, addr + span), page-aligned minus one page
// (the loop adds it back); addr itself when /proc/self/maps cannot say.
static uintptr_t skip_mapping(uintptr_t addr, size_t span, size_t page) {
    FILE *f = fopen("/proc/self/maps", "re");
    if (!f) return addr;
    unsigned long start, end;
    uintptr_t out = addr;
    while (fscanf(f, "%lx-%lx%*[^\n]", &start, &end) == 2)
        if (start < addr + span && end > addr) { out = ((uintptr_t)end + page - 1) / page * page - page; break; }
    fclose(f);
    return out;
}

static uintptr_t near_next; // next candidate address for a blob

static uchar *near_data(uchar *blob, const uchar *data) {
    uintptr_t next = near_next;
    size_t page = (size_t)sysconf(_SC_PAGESIZE), n = 4 + (size_t)be32(blob), span = (n + page - 1) / page * page;
    uintptr_t lo = ((uintptr_t)data + page - 1) / page * page, hi = (uintptr_t)data + 0x7fffffffu - span;
    if (next < lo || next > hi) next = lo + 0x20000000u;
    for (; next <= hi; next += page) {
        void *p = mmap((void *)next, span, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_FIXED_NOREPLACE, -1, 0);
        if (p == MAP_FAILED) {
            if (errno != EEXIST) break; // ENOMEM/EINVAL: retrying every page cannot help
            next = skip_mapping(next, span, page);
            continue;
        }
        if ((uintptr_t)p != next) { munmap(p, span); continue; } // kernel without NOREPLACE took it as a hint
        memcpy(p, blob, n);
        free(blob);
        near_next = next + span;
        return p;
    }
    free(blob);
    return NULL;
}
#endif

// Node name in ASCII, or 0 for a name a pack could not use.
static int node_name(const struct walk *w, uint32_t offset, char *out, size_t size) {
    const uchar *p = w->names + offset;
    size_t len = be16(p);
    if (len == 0 || len + 1 > size)
        return 0;
    for (size_t i = 0; i < len; i++) {
        if (p[6 + i * 2] || p[7 + i * 2] < 0x20 || p[7 + i * 2] > 0x7e || p[7 + i * 2] == '/')
            return 0;
        out[i] = (char)p[7 + i * 2];
    }
    out[len] = 0;
    return 1;
}

// Engine 5.3.0 forces Qt's QML disk cache (QML_FORCE_DISK_CACHE beats QML_DISABLE_DISK_CACHE)
// into /data, and Qt reuses a .qmlc while the source timestamp is unchanged: a cache compiled
// from stock QML, an older pack or the other language would win over the pack forever.
// A timestamp from the content makes Qt recompile exactly when the text changes.
static uint64_t content_stamp(const uchar *p, size_t n) {
    uint64_t h = 0xcbf29ce484222325ULL; // FNV-1a
    while (n--) h = (h ^ *p++) * 0x100000001b3ULL;
    return 1577836800000ULL + h % 2524608000000ULL; // ms in 2020..2100, a valid QDateTime
}

static uint32_t max_node(const struct walk *w, uint32_t node) {
    const uchar *e = w->tree + node * w->node_size;
    uint32_t top = node;
    if (be16(e + 4) & FLAG_DIRECTORY) {
        uint32_t count = be32(e + 6), first = be32(e + 10);
        for (uint32_t i = 0; i < count; i++) {
            uint32_t m = max_node(w, first + i);
            if (m > top)
                top = m;
        }
    }
    return top;
}

static int dir_exists(const char *path) {
    struct stat st;
    return stat(path, &st) == 0 && S_ISDIR(st.st_mode);
}

static void apply_pruned(struct walk *w, uint32_t node, const char *prefix, int depth, int in_pack, int in_overlay) {
#if defined(__aarch64__)
    if (w->failed) return; // no address left: the whole pack is dropped anyway
#endif
    if (!in_pack && !in_overlay)
        return;
    uchar *e = w->tree + node * w->node_size;
    uint16_t flags = be16(e + 4);
    char name[128], path[512];
    if (node == 0) {
        path[0] = 0;
    } else {
        if (!node_name(w, be32(e), name, sizeof name))
            return;
        if (snprintf(path, sizeof path, "%s/%s", prefix, name) >= (int)sizeof path)
            return;
    }
    if (flags & FLAG_DIRECTORY) {
        if (depth > 32)
            return;
        int child_pack = in_pack;
        int child_overlay = in_overlay;
        if (node != 0) {
            char dir[700];
            child_pack = in_pack && snprintf(dir, sizeof dir, "%s%s", w->pack, path) < (int)sizeof dir && dir_exists(dir);
            child_overlay = in_overlay && snprintf(dir, sizeof dir, UI_ROOT "/mods-overlay%s", path) < (int)sizeof dir && dir_exists(dir);
            if (!child_pack && !child_overlay)
                return;
        }
        uint32_t count = be32(e + 6), first = be32(e + 10);
        for (uint32_t i = 0; i < count; i++)
            apply_pruned(w, first + i, path, depth + 1, child_pack, child_overlay);
        return;
    }
    char file[700];
    uchar *blob = NULL;
    // A QML mod's file wins over the pack, which stays untouched (quarantine switches mods off).
    if (in_overlay && snprintf(file, sizeof file, UI_ROOT "/mods-overlay%s", path) < (int)sizeof file)
        blob = load_blob(file);
    if (!blob && in_pack && snprintf(file, sizeof file, "%s%s", w->pack, path) < (int)sizeof file)
        blob = load_blob(file);
    if (!blob)
        return;
#if defined(__aarch64__)
    if (!(blob = near_data(blob, w->data))) {
        w->failed = 1;
        return;
    }
#endif
    // Qt adds the offset to the data pointer. On a 32-bit target it wraps,
    // so the blob can live anywhere in the address space.
    put32(e + 10, (uint32_t)((uintptr_t)blob - (uintptr_t)w->data));
    e[4] = (uchar)((flags & ~(FLAG_COMPRESSED | FLAG_ZSTD)) >> 8);
    e[5] = (uchar)(flags & ~(FLAG_COMPRESSED | FLAG_ZSTD));
    if (w->node_size >= 22) { // rcc v2+: be64 last-modified ms at +14
        uint64_t stamp = content_stamp(blob + 4, be32(blob));
        put32(e + 14, (uint32_t)(stamp >> 32));
        put32(e + 18, (uint32_t)stamp);
    }
    w->replaced++;
}

#ifdef ENGINE_UI_HOOK_TEST
static __attribute__((unused)) void apply(struct walk *w, uint32_t node, const char *prefix, int depth) {
    apply_pruned(w, node, prefix, depth, dir_exists(w->pack), w->has_overlay);
}
#endif

HF_INTERPOSE(HF_ALWAYS)
int _Z21qRegisterResourceDataiPKhS0_S0_(int version, const uchar *tree, const uchar *names, const uchar *data) {
    static void *cache;
    static int active = -1;
    register_fn real = next_symbol(&cache, "_Z21qRegisterResourceDataiPKhS0_S0_");
    if (!real)
        return 0;
    if (active < 0)
        active = is_engine() && hf_on(HF_UI_PACKS) && access(UI_ROOT "/safe-mode", F_OK) != 0;
    if (!active || version < 1 || version > 3)
        return real(version, tree, names, data);

    struct walk w = {.tree = (uchar *)tree, .names = names, .data = data, .node_size = version >= 2 ? 22 : 14,
                  .has_overlay = access(UI_ROOT "/mods-quarantined", F_OK) != 0 && access(UI_ROOT "/mods-overlay", F_OK) == 0};
    pack_dir(w.pack, sizeof w.pack);
    int has_pack = dir_exists(w.pack);
    if (!has_pack && !w.has_overlay)
        return real(version, tree, names, data);
    size_t bytes = (size_t)(max_node(&w, 0) + 1) * w.node_size;
    uchar *copy = malloc(bytes);
    if (!copy)
        return real(version, tree, names, data);
    memcpy(copy, tree, bytes);
    w.tree = copy;
    apply_pruned(&w, 0, "", 0, has_pack, w.has_overlay);
#if defined(__aarch64__)
    if (w.failed) {
        fprintf(stderr, "engine-ui-hook: %s: no address for a pack file, stock UI\n", w.pack);
        w.replaced = 0;
    }
#endif
    if (!w.replaced) {
        free(copy);
        return real(version, tree, names, data);
    }
    fprintf(stderr, "engine-ui-hook: %s: %d files\n", w.pack, w.replaced);
    return real(version, copy, names, data);
}

static int thread_class(const char *name) {
    // J:* names describe the current job, not a dedicated background thread.
    // 5.3.0's four JobController workers all become J:I:Takingfreez at startup;
    // demoting one here persists when it switches to search/load/history work.
    if (!strncmp(name, "J:", 2)) return 0;
    // These threads can hold locks used by EMain. SCHED_IDLE and idle I/O
    // provide no progress guarantee against ordinary runnable work. Keep
    // background work in the fair scheduler; leave the health monitor alone.
    static const char *background[] = {"Analysis Queue", "OfflineAnalyzer", "Dropbox", "Beatport",
        "sentry", "CrashHandler"};
    for (size_t i = 0; i < sizeof background / sizeof *background; i++)
        if (!strncmp(name, background[i], strlen(background[i]))) return 2;
    // Folder scanning must leave CPU time for playback on the same drive.
    if (!strncmp(name, "FileInfoThread", 14)) return 3;
    return !strncmp(name, "QQuickPixmapRea", 15);
}

static int guard_affinity(pthread_t thread, int kind) {
    (void)kind;
    static void *get_cache, *set_cache;
    int (*get)(pthread_t, size_t, cpu_set_t *) = next_symbol(&get_cache, "pthread_getaffinity_np");
    int (*set)(pthread_t, size_t, const cpu_set_t *) = next_symbol(&set_cache, "pthread_setaffinity_np");
    if (!get || !set) return ENOSYS;
    cpu_set_t allowed;
    if (engine_cpus_ready) allowed = engine_cpus;
    else {
        int rc = get(thread, sizeof allowed, &allowed);
        if (rc) return rc;
    }
    CPU_CLR(1, &allowed); // EMain
    CPU_CLR(2, &allowed); // SceneGraph
    if (!CPU_COUNT(&allowed)) return EINVAL;
    return set(thread, sizeof allowed, &allowed);
}

static void lower_io_nice(pid_t tid, int nice, int background_io) {
    setpriority(PRIO_PROCESS, (id_t)tid, nice);
    if (background_io) syscall(SYS_ioprio_set, 1, tid, (2 << 13) | 7);
}

static void guard_named_thread(pthread_t thread, const char *name) {
    if (!is_engine() || !hf_on(HF_THREAD_TUNING)) return;
    int kind = thread_class(name);
    if (!kind) return;
    int saved_errno = errno;
    struct sched_param param = {.sched_priority = 0};
    if (kind == 2) pthread_setschedparam(thread, SCHED_OTHER, &param);
    guard_affinity(thread, kind);
    // Qt has one global pixmap reader: keep artwork at the caller's priority.
    if (kind == 1) {
        errno = saved_errno;
        return;
    }
    if (pthread_equal(thread, pthread_self())) {
        lower_io_nice((pid_t)syscall(SYS_gettid), 10, kind == 2);
    } else {
        // Naming another pthread must not lower the caller (often Engine's main thread).
        // Equal kernel names have the same policy, so duplicate worker names are safe.
        DIR *tasks = opendir("/proc/self/task");
        struct dirent *entry;
        while (tasks && (entry = readdir(tasks))) {
            char *end;
            long tid = strtol(entry->d_name, &end, 10);
            if (*end || tid <= 0) continue;
            char path[80], comm[32];
            snprintf(path, sizeof path, "/proc/self/task/%ld/comm", tid);
            FILE *f = fopen(path, "r");
            if (!f) continue;
            int match = fgets(comm, sizeof comm, f) &&
                (comm[strcspn(comm, "\n")] = 0, !strncmp(comm, name, 15));
            fclose(f);
            if (match) lower_io_nice((pid_t)tid, 10, kind == 2);
        }
        if (tasks) closedir(tasks);
    }
    errno = saved_errno;
}

// #49 shadow decks: a shadow deck's copy of a track is analysed again by
// OfflineAnalyzer (13-18 s), and the result differs from the source's grid
// and overview. stream-sync writes the source's analysis next to the copy as
// <file>.perf; BeatDetectionRunner::process(path, prefs, overviewSize) then
// emits it as the stock analysis would and skips decoding. Engine stores it in
// its own library, so nothing outside Engine writes m.db.
// 5.3.0 armhf OfflineAnalyzer (sha256 2f328a9c…) and AZ04's 64-bit one (sha256 22333ecb…,
// BuildID f6566956…). Its analyser thread calls process() through a PMF connection, so
// the entry itself is hooked; the staticMetaObject's stringdata and static_metacall
// identify the build.
#if defined(__aarch64__)
static const struct oa_build {
    uint32_t meta, stringdata, metacall, process_fn;
    uint32_t prefix[4];
} oa_builds[] = {
    /* 5.4.0 AZ04 OfflineAnalyzer (sha256 9476bed7…, BuildID 629ebf66…) */
    {0x178b70u, 0x127210u, 0x39860u, 0x4a170u, {0xd503233fu, 0xa9b67bfdu, 0x910003fdu, 0xa9046bf9u}},
};
#define OA_PROGRESS 0xd0 // float member process() keeps in step with detectionProgress
#define OA_STOP 32       // byte stopBeatDetection() sets under the runner's mutex
#define OA_MAKE_BYTES "_ZN10QByteArrayC1EPKcx" // qsizetype is long long here
#else
static const struct oa_build {
    uint32_t meta, stringdata, metacall, process_fn;
    uint32_t prefix[2];
} oa_builds[] = {
    /* 5.4.0 armhf OfflineAnalyzer (sha256 1caf0c54…, BuildID c1b5f0c1…) */
    {0x14a35cu, 0x12f0e0u, 0x28974u, 0x3ac10u, {0xe16d42f4u, 0xe1cda1f8u}},
};
#define OA_PROGRESS 0x90
#define OA_STOP 16
#define OA_MAKE_BYTES "_ZN10QByteArrayC1EPKci"
#endif
#ifndef OA_LOADER_MS
#define OA_LOADER_MS 1500
#endif
#ifndef OA_LOG
#define OA_LOG "/var/log/enginex-uimod-oa.log"
#endif
#ifndef OA_SHADOW
#define OA_SHADOW "/data/enginex/shadow-v3" // pkg/webui shadowDir()
#endif
#ifndef OA_ENGINE_COPIES
#define OA_ENGINE_COPIES "/data/inMusicTempFiles/"
#endif
enum { OA_FINISHED = 0, OA_STARTED = 1, OA_DONE = 2, OA_STOPPED = 5, OA_PROGRESS_SIG = 6, OA_TRACK = 8, OA_BEATS = 9,
       OA_OVERVIEW = 10, OA_OVERVIEW_RGB = 11 };
// Qt 6 QByteArray / QString: qsizetype is ssize_t-wide (int on armhf, long long on AArch64)
struct oa_bytes { int *d; char *ptr; ssize_t size; };
struct oa_string { void *d; const uint16_t *ptr; ssize_t size; };
typedef void (*oa_process_fn)(void *, const struct oa_string *, const uchar *, int);
static oa_process_fn oa_orig;
static const void *oa_meta;
static void (*oa_activate)(void *, const void *, int, void **);
static void (*oa_make_bytes)(struct oa_bytes *, const char *, ssize_t);

// EXPF v1, little-endian: "EXPF", u32 1, f64 bpm, then trackData, beatData and
// overviewWaveFormData uncompressed, each as u32 length + bytes (pkg/webui/shadow.go).
struct oa_perf { double bpm; const char *part[3]; uint32_t len[3]; char *buf; };

static int oa_read_perf(const char *path, struct oa_perf *p) {
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return 0;
    struct stat st;
    char *b = NULL;
    size_t size = 0, got = 0;
    if (!fstat(fd, &st) && S_ISREG(st.st_mode) && st.st_size >= 28 && st.st_size <= (16 << 20)) {
        size = (size_t)st.st_size;
        b = malloc(size);
        for (ssize_t n; b && got < size && (n = read(fd, b + got, size - got)) > 0;) got += (size_t)n;
    }
    close(fd);
    uint32_t v;
    if (!b || got != size || memcmp(b, "EXPF", 4) || (memcpy(&v, b + 4, 4), v != 1)) goto bad;
    memcpy(&p->bpm, b + 8, 8);
    size_t off = 16;
    for (int i = 0; i < 3; i++) {
        if (size - off < 4) goto bad;
        memcpy(&p->len[i], b + off, 4);
        off += 4;
        if (p->len[i] > size - off) goto bad;
        p->part[i] = b + off;
        off += p->len[i];
    }
    // trackData is >d Q i + peaks; an overview has its >q q d header and the 3 maxima.
    if (off != size || p->len[0] < 20 || p->len[2] < 27 || !(p->bpm > 0 && p->bpm < 1000)) goto bad;
    p->buf = b;
    return 1;
bad:
    free(b);
    return 0;
}

static void oa_emit(void *o, int signal, void *arg) {
    void *args[] = {NULL, arg};
    oa_activate(o, oa_meta, signal, arg ? args : NULL);
}

// Queued receivers copy the argument, so a refcounted QByteArray is required.
static void oa_emit_bytes(void *o, int signal, const char *data, uint32_t len) {
    struct oa_bytes b;
    oa_make_bytes(&b, data, (ssize_t)len);
    oa_emit(o, signal, &b);
    if (b.d && __atomic_sub_fetch(b.d, 1, __ATOMIC_ACQ_REL) == 0) free(b.d); // inline ~QByteArray
}

static size_t utf16_to_utf8(const uint16_t *s, int n, char *out, size_t cap) {
    size_t o = 0;
    for (int i = 0; i < n; i++) {
        uint32_t c = s[i];
        if (c >= 0xd800 && c < 0xdc00 && i + 1 < n && s[i + 1] >= 0xdc00 && s[i + 1] < 0xe000)
            c = 0x10000 + ((c - 0xd800) << 10) + (s[++i] - 0xdc00u);
        if (!c || o + 5 > cap) return 0;
        if (c < 0x80) out[o++] = (char)c;
        else if (c < 0x800) out[o++] = (char)(0xc0 | c >> 6), out[o++] = (char)(0x80 | (c & 63));
        else if (c < 0x10000)
            out[o++] = (char)(0xe0 | c >> 12), out[o++] = (char)(0x80 | (c >> 6 & 63)), out[o++] = (char)(0x80 | (c & 63));
        else
            out[o++] = (char)(0xf0 | c >> 18), out[o++] = (char)(0x80 | (c >> 12 & 63)),
            out[o++] = (char)(0x80 | (c >> 6 & 63)), out[o++] = (char)(0x80 | (c & 63));
    }
    out[o] = 0;
    return o;
}

static const char *oa_log_path = OA_LOG;

static void oa_log(const char *what, const char *path, long us) {
    int fd = open(oa_log_path, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0644);
    if (fd < 0) return;
    char line[PATH_MAX + 96];
    int n = snprintf(line, sizeof line, "%ld %s %ldus %s\n", (long)time(NULL), what, us, path);
    if (n > 0) (void)!write(fd, line, (size_t)n < sizeof line ? (size_t)n : sizeof line - 1);
    close(fd);
}

#if defined(__aarch64__)
static const char *sc_shadow_root = OA_SHADOW;
#endif

static int oa_peer_dir_ok(const char *d) {
    if (!d || strncmp(d, "peer-", 5)) return 0;
    size_t hash = strspn(d + 5, "0123456789abcdef");
    return hash > 0 && hash <= 16 && d[5 + hash] == '\0';
}

static int oa_peer_rel_ok(const char *rel) {
    if (!rel || strncmp(rel, "peer-", 5)) return 0;
    size_t hash = strspn(rel + 5, "0123456789abcdef");
    if (!hash || hash > 16 || rel[5 + hash] != '/') return 0;
    const char *name = rel + 6 + hash;
    if (!strncmp(name, "Contents/", 9)) name += 9;
    return *name && strcmp(name, ".") && strcmp(name, "..") && !strchr(name, '/');
}

// Resolve symlinks and collapse '.'/'..' even when the leaf (or parent) does not exist yet.
static int oa_resolve_path(const char *in, char *out, size_t cap) {
    return sc_stream_ov_resolve_path(in, out, cap);
}

static int oa_shadow_perf_in(const char *root, const char *name, off_t size, char *out, size_t cap) {
    char rcanon[PATH_MAX];
    if (!root || !*root || !oa_resolve_path(root, rcanon, sizeof rcanon)) return 0;
    DIR *dir = opendir(rcanon);
    if (!dir) return 0;
    int found = 0;
    for (struct dirent *e; !found && (e = readdir(dir));) {
        if (!oa_peer_dir_ok(e->d_name)) continue;
        for (int sub = 0; !found && sub < 2; sub++) {
            struct stat copy;
            int len = snprintf(out, cap, "%s/%s/%s%s", rcanon, e->d_name, sub ? "Contents/" : "", name);
            found = len > 0 && (size_t)len + 6 <= cap && !stat(out, &copy) &&
                S_ISREG(copy.st_mode) && copy.st_size == size;
        }
    }
    closedir(dir);
    if (found) strcat(out, ".perf");
    return found;
}

// Engine loads a /data file from its own copy, /data/inMusicTempFiles/<id>_<name>,
// and analyses that: the .perf is next to the shadow copy with that name and
// size, in <copy dir>/peer-<hex>/ or .../Contents/ (a rekordbox export's track).
static int oa_shadow_perf(const char *path, char *out, size_t cap) {
    char canon[PATH_MAX], croot[PATH_MAX];
    if (!oa_resolve_path(path, canon, sizeof canon) || !oa_resolve_path(OA_ENGINE_COPIES, croot, sizeof croot)) return 0;
    size_t n = strlen(croot);
    if (n <= 1 || strncmp(canon, croot, n) || canon[n] != '/') return 0;
    const char *base = canon + n + 1;
    if (strchr(base, '/')) return 0;
    const char *name = strchr(base, '_');
    struct stat st;
    if (!name || !name[1] || stat(canon, &st) || !S_ISREG(st.st_mode)) return 0;
    if (oa_shadow_perf_in(OA_SHADOW, name + 1, st.st_size, out, cap)) return 1;
    if (sc_shadow_root && strcmp(sc_shadow_root, OA_SHADOW)) {
        if (oa_shadow_perf_in(sc_shadow_root, name + 1, st.st_size, out, cap)) return 1;
    }
    return 0;
}

// The stock process() emits: detectionStarted; per block beatData (unless
// prefs byte 12 is set), overview and RGB overview, each a whole blob or a
// chunk in the stored format; progress; trackData; detectionFinished(bpm as
// float); finished. One block covering the whole track is the stored result.
// Engine's deck loader decodes the whole file (3 s for 4 min on a JP07) and
// then resets an unfinished analysis: grid, overview and peaks sent before it
// were lost (BPM 120). The stock analysis always ended after the loader, so
// the replay waits it out (idle, honouring stop) and then sends everything.
static int oa_settle(void *o, const char *track, uint32_t len) {
    double rate = 0, seconds = 0;
    uint64_t samples = 0;
    if (len >= 16) {
        uint64_t bits = 0;
        for (int i = 0; i < 8; i++) bits = bits << 8 | (uchar)track[i];
        memcpy(&rate, &bits, 8);
        for (int i = 8; i < 16; i++) samples = samples << 8 | (uchar)track[i];
        if (rate > 0) seconds = (double)samples / rate;
    }
    long wait = OA_LOADER_MS + (long)(seconds * 1000 / 40);
    if (wait > 90000) wait = 90000;
    for (long t = 0; t < wait; t += 50) {
        if (__atomic_load_n((uchar *)o + OA_STOP, __ATOMIC_ACQUIRE)) return 0;
        usleep(50000);
    }
    return !__atomic_load_n((uchar *)o + OA_STOP, __ATOMIC_ACQUIRE);
}

// An uncompressed overview of at most 1 MiB whose header's bin counts match its length.
static char *oa_read_rgb(const char *path, uint32_t *len) {
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return NULL;
    struct stat st;
    char *b = NULL;
    if (!fstat(fd, &st) && S_ISREG(st.st_mode) && st.st_size >= 30 && st.st_size <= (1 << 20)) {
        b = malloc((size_t)st.st_size);
        size_t got = 0;
        for (ssize_t n; b && got < (size_t)st.st_size && (n = read(fd, b + got, (size_t)st.st_size - got)) > 0;) got += (size_t)n;
        uint64_t bins = 0, again = 0;
        for (int i = 0; b && got == (size_t)st.st_size && i < 8; i++) {
            bins = bins << 8 | (uchar)b[i];
            again = again << 8 | (uchar)b[8 + i];
        }
        if (!b || got != (size_t)st.st_size || !bins || bins != again || 24 + 3 * bins + 3 != (uint64_t)st.st_size) {
            free(b);
            b = NULL;
        } else *len = (uint32_t)st.st_size;
    }
    close(fd);
    return b;
}

static int oa_match_shadow_root(const char *canon, const char *root) {
    char rcanon[PATH_MAX];
    if (!canon || !root || !*root || !oa_resolve_path(root, rcanon, sizeof rcanon)) return 0;
    size_t n = strlen(rcanon);
    return n > 1 && !strncmp(canon, rcanon, n) && canon[n] == '/' && oa_peer_rel_ok(canon + n + 1);
}

static int oa_is_shadow_path(const char *path) {
    char canon[PATH_MAX];
    if (!oa_resolve_path(path, canon, sizeof canon)) return 0;
    if (oa_match_shadow_root(canon, OA_SHADOW)) return 1;
    if (sc_shadow_root && strcmp(sc_shadow_root, OA_SHADOW) && oa_match_shadow_root(canon, sc_shadow_root)) return 1;
    for (const char *m = strstr(canon, "/enginex/shadow-v3/"); m; m = strstr(m + 1, "/enginex/shadow-v3/")) {
        if (oa_peer_rel_ok(m + sizeof "/enginex/shadow-v3/" - 1)) return 1;
    }
    return 0;
}

static int oa_skip_shadow(void *o, const char *why, const char *path) {
    oa_emit(o, OA_STARTED, NULL);
    oa_emit(o, OA_STOPPED, NULL);
    oa_emit(o, OA_FINISHED, NULL);
    oa_log(why, path, 0);
    return 1;
}

static int oa_replay(void *o, const struct oa_string *s, const uchar *prefs) {
    char path[PATH_MAX];
    struct timespec t0, t1;
    clock_gettime(CLOCK_MONOTONIC, &t0);
    if (!s || s->size <= 0 || !utf16_to_utf8(s->ptr, s->size, path, sizeof path - 5)) return 0;
    // RGB-only request (prefs[12]): Engine builds the RGB overview from the audio as stock does, so a shadow copy
    // and its source deck draw the same colours (the replayed bytes differed and blanked a Link copy's overview).
    if (prefs[12]) {
        oa_log("rgb-stock", path, 0);
        return 0;
    }
    char canon[PATH_MAX];
    const char *rpath = oa_resolve_path(path, canon, sizeof canon) ? canon : path;
    int is_shadow = oa_is_shadow_path(rpath);
    char perf[PATH_MAX + 8];
    snprintf(perf, sizeof perf, "%s.perf", rpath);
    int rekordbox_stream = 0;
#if !defined(__aarch64__)
    if (!is_shadow && access(perf, F_OK)) rekordbox_stream = sc_rbx_replay_path(path, perf, sizeof perf);
#endif
    if (!is_shadow && !rekordbox_stream && access(perf, F_OK)) {
        if (oa_shadow_perf(path, perf, sizeof perf)) is_shadow = 1;
    }
    // An in-place grid update for an already-loaded shadow copy (.perf.regrid.run,
    // armed by shadow_loaded_on_deck) does not race the initial deck loader, so it
    // skips oa_settle() and replays immediately (~0.1 ms). Consume the one-shot
    // before checking .perf so a missing or corrupt .perf cannot leave it armed.
    char regrid_run[PATH_MAX + 24];
    int regrid = 0;
    if (!rekordbox_stream && (size_t)snprintf(regrid_run, sizeof regrid_run, "%s.regrid.run", perf) < sizeof regrid_run) {
        struct stat rst;
        if (!lstat(regrid_run, &rst) && S_ISREG(rst.st_mode) && !unlink(regrid_run)) regrid = 1;
    }
    if (!rekordbox_stream && access(perf, F_OK)) {
        // Single fail-closed choke point: never hand a shadow copy (or a regrid
        // trigger) to Engine's real OfflineAnalyzer when .perf is missing.
        if (is_shadow || regrid) return oa_skip_shadow(o, "skip-shadow-missing", path);
        int named = 0;
#if !defined(__aarch64__)
        named = sc_rbx_replay_named(path, OA_ENGINE_COPIES, perf, sizeof perf);
#endif
        if (!named) {
            if (!strncmp(path, OA_ENGINE_COPIES, strlen(OA_ENGINE_COPIES))) oa_log("analyse", path, 0);
            return 0;
        }
    }
    struct oa_perf p;
    if (!oa_read_perf(perf, &p)) {
        // Single fail-closed choke point: never hand a shadow copy (or a regrid
        // trigger) to Engine's real OfflineAnalyzer when .perf is damaged.
        if (is_shadow || regrid) return oa_skip_shadow(o, "skip-shadow-bad", perf);
        oa_log("bad", perf, 0);
        return 0;
    }
    oa_emit(o, OA_STARTED, NULL);
    // The streaming request is for Engine's completed download. The shadow
    // copy has its own loader timing and keeps the existing settle check.
    int ready = (rekordbox_stream || regrid) ? !__atomic_load_n((uchar *)o + OA_STOP, __ATOMIC_ACQUIRE) : oa_settle(o, p.part[0], p.len[0]);
    if (!ready) {
        oa_emit(o, OA_STOPPED, NULL);
        oa_emit(o, OA_FINISHED, NULL);
        free(p.buf);
        oa_log("stopped", perf, 0);
        return 1;
    }
    clock_gettime(CLOCK_MONOTONIC, &t1);
    long waited = (t1.tv_sec - t0.tv_sec) * 1000000L + (t1.tv_nsec - t0.tv_nsec) / 1000;
    oa_emit_bytes(o, OA_TRACK, p.part[0], p.len[0]);
    if (!prefs[12]) {
        if (p.len[1]) oa_emit_bytes(o, OA_BEATS, p.part[1], p.len[1]);
        oa_emit_bytes(o, OA_OVERVIEW, p.part[2], p.len[2]);
    }
    // A shadow copy replays the RGB overview the source's Engine built (stream-sync's
    // <copy>.perf.rgb), so both units draw one picture; the stored 3-band overview drew
    // the RGB one in other colours (LEFT, 2026-11-20). Without it, as before.
    char rgb_path[PATH_MAX + 16], *rgb = NULL;
    uint32_t rgb_len = 0;
    snprintf(rgb_path, sizeof rgb_path, "%s.rgb", perf);
    if (!rekordbox_stream) rgb = oa_read_rgb(rgb_path, &rgb_len);
    oa_emit_bytes(o, OA_OVERVIEW_RGB, rgb ? rgb : p.part[2], rgb ? rgb_len : p.len[2]);
    free(rgb);
    double progress = 1.0, bpm = (float)p.bpm;
    *(float *)((char *)o + OA_PROGRESS) = 1.0f;
    oa_emit(o, OA_PROGRESS_SIG, &progress);
    oa_emit_bytes(o, OA_TRACK, p.part[0], p.len[0]);
    oa_emit(o, OA_DONE, &bpm);
    oa_emit(o, OA_FINISHED, NULL);
    free(p.buf);
    struct timespec t2;
    clock_gettime(CLOCK_MONOTONIC, &t2);
    oa_log("waited", perf, waited);
    oa_log("replayed", perf, (t2.tv_sec - t1.tv_sec) * 1000000L + (t2.tv_nsec - t1.tv_nsec) / 1000);
    return 1;
}

// BeatDetectionRunner::process(const QString &path, const AnalysisPreferences &prefs, int overviewSize)
#if defined(__aarch64__)
#define OA_R_SYM(info) ELF64_R_SYM(info)
#else
#define OA_R_SYM(info) ELF32_R_SYM(info)
#endif

static uintptr_t *oa_stream_ov_slot;
static __thread struct {
    int active;
    int passthrough;
    int finalized;
    size_t bins;
    void *obj;
    char path[PATH_MAX];
} oa_stream_ov_ctx;

static uintptr_t oa_dyn_ptr(uintptr_t val, uintptr_t base, uintptr_t map_start, uintptr_t map_end) {
    if (val >= map_start && val < map_end) return val;
    if (base + val >= map_start && base + val < map_end) return base + val;
    return 0;
}

struct oa_got_lookup {
    void *target;
    uintptr_t *slot;
};

static int oa_got_cb(struct dl_phdr_info *info, size_t size, void *data) {
    (void)size;
    struct oa_got_lookup *q = data;
    uintptr_t base = info->dlpi_addr;
    uintptr_t min_v = UINTPTR_MAX, max_v = 0;
    const ElfW(Phdr) *dyn_ph = NULL;
    for (ElfW(Half) i = 0; i < info->dlpi_phnum; i++) {
        const ElfW(Phdr) *ph = &info->dlpi_phdr[i];
        if (ph->p_type == PT_LOAD) {
            if (ph->p_vaddr < min_v) min_v = ph->p_vaddr;
            if (ph->p_vaddr + ph->p_memsz > max_v) max_v = ph->p_vaddr + ph->p_memsz;
        } else if (ph->p_type == PT_DYNAMIC) {
            dyn_ph = ph;
        }
    }
    if (!dyn_ph || min_v >= max_v) return 1;
    uintptr_t map_start = base + min_v, map_end = base + max_v;
    const ElfW(Dyn) *dyn = (const ElfW(Dyn) *)(base + dyn_ph->p_vaddr);
    uintptr_t strtab_raw = 0, symtab_raw = 0, jmprel_raw = 0;
    size_t pltrelsz = 0;
    ElfW(Sxword) pltrel = 0;
    for (; dyn->d_tag != DT_NULL; dyn++) {
        switch (dyn->d_tag) {
        case DT_STRTAB: strtab_raw = (uintptr_t)dyn->d_un.d_ptr; break;
        case DT_SYMTAB: symtab_raw = (uintptr_t)dyn->d_un.d_ptr; break;
        case DT_JMPREL: jmprel_raw = (uintptr_t)dyn->d_un.d_ptr; break;
        case DT_PLTRELSZ: pltrelsz = (size_t)dyn->d_un.d_val; break;
        case DT_PLTREL: pltrel = (ElfW(Sxword))dyn->d_un.d_val; break;
        }
    }
    const char *strtab = (const char *)oa_dyn_ptr(strtab_raw, base, map_start, map_end);
    const ElfW(Sym) *symtab = (const ElfW(Sym) *)oa_dyn_ptr(symtab_raw, base, map_start, map_end);
    uintptr_t jmprel = oa_dyn_ptr(jmprel_raw, base, map_start, map_end);
    if (!strtab || !symtab || !jmprel || !pltrelsz) return 1;

    size_t entsz = (pltrel == DT_RELA) ? sizeof(ElfW(Rela)) : (pltrel == DT_REL) ? sizeof(ElfW(Rel)) : 0;
    if (!entsz) return 1;
    for (size_t off = 0; off + entsz <= pltrelsz; off += entsz) {
        uintptr_t r_off = 0;
        size_t sym_idx = 0;
        if (pltrel == DT_RELA) {
            const ElfW(Rela) *r = (const ElfW(Rela) *)(jmprel + off);
            r_off = (uintptr_t)r->r_offset;
            sym_idx = (size_t)OA_R_SYM(r->r_info);
        } else {
            const ElfW(Rel) *r = (const ElfW(Rel) *)(jmprel + off);
            r_off = (uintptr_t)r->r_offset;
            sym_idx = (size_t)OA_R_SYM(r->r_info);
        }
        const char *name = strtab + symtab[sym_idx].st_name;
        if (!strcmp(name, "_ZN11QMetaObject8activateEP7QObjectPKS_iPPv")) {
            uintptr_t addr = base + r_off;
            if (addr >= map_start && addr + sizeof(uintptr_t) <= map_end) {
                uintptr_t *slot = (uintptr_t *)addr;
                if (*slot == (uintptr_t)q->target) q->slot = slot;
            }
            break;
        }
    }
    return 1; // main executable is always first
}

static uintptr_t *oa_find_activate_got(void *target) {
    struct oa_got_lookup q = {target, NULL};
    dl_iterate_phdr(oa_got_cb, &q);
    return q.slot;
}

static int oa_emit_raw_ov(void *sender, const void *meta, const uchar *data, size_t len) {
    struct oa_bytes b = {0, 0, 0};
    oa_make_bytes(&b, (const char *)data, (ssize_t)len);
    int ok = b.ptr && b.size == (ssize_t)len;
    if (ok) {
        void *ov_args[2] = {NULL, &b};
        oa_activate(sender, meta, OA_OVERVIEW, ov_args);
    }
    if (b.d && __atomic_sub_fetch(b.d, 1, __ATOMIC_ACQ_REL) == 0) free(b.d);
    return ok;
}

static void oa_activate_stream_ov(void *sender, const void *meta, int signal, void **args) {
    if (oa_stream_ov_ctx.active && sender == oa_stream_ov_ctx.obj && meta == oa_meta &&
        oa_activate && oa_make_bytes) {
        if (signal == OA_OVERVIEW && !oa_stream_ov_ctx.passthrough && !oa_stream_ov_ctx.finalized &&
            args && args[1]) {
            const struct oa_bytes *chunk = (const struct oa_bytes *)args[1];
            size_t chunk_n = 0;
            if (sc_stream_ov_chunk_bins((const uchar *)chunk->ptr,
                                        chunk->size > 0 ? (size_t)chunk->size : 0,
                                        oa_stream_ov_ctx.bins, &chunk_n)) {
                oa_stream_ov_ctx.bins += chunk_n;
            } else {
                oa_stream_ov_ctx.passthrough = 1;
                oa_log("stream-ov-passthrough", oa_stream_ov_ctx.path, chunk->size > 0 ? (long)chunk->size : 0);
            }
            // Fall through unconditionally so Engine draws stock chunks progressively during analysis.
        } else if ((signal == OA_DONE || signal == OA_STOPPED || signal == OA_FINISHED) &&
                   !oa_stream_ov_ctx.passthrough && !oa_stream_ov_ctx.finalized &&
                   oa_stream_ov_ctx.bins > 0) {
            oa_stream_ov_ctx.finalized = 1;
            int swapped = 0, status = SC_STREAM_OV_STATUS_MISS;
            int stop = __atomic_load_n((uchar *)sender + OA_STOP, __ATOMIC_ACQUIRE);
            if (signal == OA_DONE && oa_stream_ov_ctx.bins == SC_STREAM_OV_BINS && !stop) {
                uchar raw[SC_STREAM_OV_RAW_LEN];
                if (sc_stream_ov_read_raw(oa_stream_ov_ctx.path, raw, &status) &&
                    oa_emit_raw_ov(sender, meta, raw, sizeof raw)) {
                    swapped = 1;
                    oa_log("stream-ov-swap", oa_stream_ov_ctx.path, 0);
                }
            }
            if (!swapped) {
                const char *tag = (signal != OA_DONE || stop) ? "stream-ov-stopped" :
                                  (oa_stream_ov_ctx.bins != SC_STREAM_OV_BINS) ? "stream-ov-partial" :
                                  (status == SC_STREAM_OV_STATUS_BAD) ? "stream-ov-bad" :
                                  (status == SC_STREAM_OV_STATUS_NO_AUDIO) ? "stream-ov-wait" : "stream-ov-miss";
                oa_log(tag, oa_stream_ov_ctx.path, (long)oa_stream_ov_ctx.bins);
            }
        }
    }
    oa_activate(sender, meta, signal, args);
}

#if !defined(__aarch64__)
// In-place overview replay for a streamed track whose Stage 1 peak sidecar finished
// after Engine's stock analysis (triggered through 5.3.0 AnalysisQueue).
// Consumes the one-shot <fp>.replay.run marker and fails closed if <fp>.replay is bad
// so a damaged file never triggers a second 30 s stock analysis.
static int oa_replay_stream_ov(void *o, const struct oa_string *s, const uchar *prefs) {
    char path[PATH_MAX], rpath[PATH_MAX], replay[PATH_MAX];
    int supported = 0;
    if (!s || s->size <= 0 || !utf16_to_utf8(s->ptr, s->size, path, sizeof path)) return 0;
    if (!sc_stream_ov_match_download(path, rpath, sizeof rpath, &supported) || !supported) return 0;
    if (!sc_stream_ov_replay_consume(rpath, replay, sizeof replay)) return 0;
    if (prefs && prefs[12]) {
        unlink(replay);
        oa_log("stream-ov-replay-rgb", rpath, 0);
        return 0;
    }
    struct timespec t0, t1;
    clock_gettime(CLOCK_MONOTONIC, &t0);
    struct oa_perf p;
    int ok = oa_read_perf(replay, &p);
    unlink(replay);
    if (!ok || p.len[2] != SC_STREAM_OV_RAW_LEN || !sc_stream_ov_validate_raw((const unsigned char *)p.part[2])) {
        if (ok) free(p.buf);
        return oa_skip_shadow(o, "stream-ov-replay-bad", rpath);
    }
    oa_emit(o, OA_STARTED, NULL);
    if (__atomic_load_n((uchar *)o + OA_STOP, __ATOMIC_ACQUIRE)) {
        oa_emit(o, OA_STOPPED, NULL);
        oa_emit(o, OA_FINISHED, NULL);
        free(p.buf);
        oa_log("stream-ov-replay-stopped", rpath, 0);
        return 1;
    }
    oa_emit_bytes(o, OA_TRACK, p.part[0], p.len[0]);
    if (p.len[1]) oa_emit_bytes(o, OA_BEATS, p.part[1], p.len[1]);
    oa_emit_bytes(o, OA_OVERVIEW, p.part[2], p.len[2]);
    oa_emit_bytes(o, OA_OVERVIEW_RGB, p.part[2], p.len[2]);
    double progress = 1.0, bpm = (float)p.bpm;
    *(float *)((char *)o + OA_PROGRESS) = 1.0f;
    oa_emit(o, OA_PROGRESS_SIG, &progress);
    oa_emit_bytes(o, OA_TRACK, p.part[0], p.len[0]);
    oa_emit(o, OA_DONE, &bpm);
    oa_emit(o, OA_FINISHED, NULL);
    free(p.buf);
    clock_gettime(CLOCK_MONOTONIC, &t1);
    oa_log("stream-ov-replayed", rpath, (t1.tv_sec - t0.tv_sec) * 1000000L + (t1.tv_nsec - t0.tv_nsec) / 1000);
    return 1;
}
#endif

static void oa_process(void *o, const struct oa_string *path, const uchar *prefs, int overview_size) {
#if !defined(__aarch64__)
    if (hf_on(HF_GATEWAY) && oa_replay_stream_ov(o, path, prefs)) return;
#endif
    if (hf_on(HF_RB_BRIDGE) && oa_replay(o, path, prefs)) return;
    int armed = 0;
    char utf8[PATH_MAX], rpath[PATH_MAX];
    int supported = 0;
    if (path && path->size > 0 && utf16_to_utf8(path->ptr, path->size, utf8, sizeof utf8) &&
        sc_stream_ov_match_download(utf8, rpath, sizeof rpath, &supported)) {
        int is_rbx = 0;
#if !defined(__aarch64__)
        char rbx_perf[PATH_MAX + 8];
        if (sc_rbx_replay_path(rpath, rbx_perf, sizeof rbx_perf) ||
            sc_rbx_replay_path(utf8, rbx_perf, sizeof rbx_perf)) is_rbx = 1;
#endif
        if (!hf_on(HF_GATEWAY)) {
            oa_log("stream-ov-skip-disabled", rpath, 0);
        } else if (!oa_stream_ov_slot) {
            oa_log("stream-ov-skip-noslot", rpath, 0);
        } else if (!prefs || prefs[12]) {
            oa_log("stream-ov-skip-rgb", rpath, 0);
        } else if (!supported) {
            oa_log("stream-ov-skip-ext", rpath, 0);
        } else if (is_rbx) {
            oa_log("stream-ov-skip-rbx", rpath, 0);
        } else {
            oa_stream_ov_ctx.obj = o;
            oa_stream_ov_ctx.passthrough = 0;
            oa_stream_ov_ctx.finalized = 0;
            oa_stream_ov_ctx.bins = 0;
            snprintf(oa_stream_ov_ctx.path, sizeof oa_stream_ov_ctx.path, "%s", rpath);
            oa_stream_ov_ctx.active = 1;
            armed = 1;
        }
    }
    oa_orig(o, path, prefs, overview_size);
    if (armed) {
        oa_stream_ov_ctx.active = 0;
        if (!oa_stream_ov_ctx.finalized && !oa_stream_ov_ctx.passthrough) {
            int stop = __atomic_load_n((uchar *)o + OA_STOP, __ATOMIC_ACQUIRE);
            if (oa_stream_ov_ctx.bins > 0) {
                oa_stream_ov_ctx.finalized = 1;
                oa_log(stop ? "stream-ov-stopped" : "stream-ov-partial",
                       oa_stream_ov_ctx.path, (long)oa_stream_ov_ctx.bins);
            } else {
                oa_log(stop ? "stream-ov-stopped" : "stream-ov-empty",
                       oa_stream_ov_ctx.path, 0);
            }
        }
    }
}

struct oa_image_info {
    uintptr_t base;
    uintptr_t map_end;
};

static int oa_main_bias(struct dl_phdr_info *info, size_t size, void *out) {
    (void)size;
    struct oa_image_info *img = out;
    img->base = info->dlpi_addr; // the first object is the executable
    uintptr_t max_v = 0;
    for (ElfW(Half) i = 0; i < info->dlpi_phnum; i++) {
        const ElfW(Phdr) *ph = &info->dlpi_phdr[i];
        if (ph->p_type == PT_LOAD && ph->p_vaddr + ph->p_memsz > max_v)
            max_v = ph->p_vaddr + ph->p_memsz;
    }
    img->map_end = max_v;
    return 1;
}

static void oa_install(void) {
    if (!hf_on(HF_RB_BRIDGE) && !hf_on(HF_GATEWAY)) return;
    struct oa_image_info img = {0, 0};
    dl_iterate_phdr(oa_main_bias, &img);
    uintptr_t base = img.base;
    const struct oa_build *ob = NULL;
    for (size_t i = 0; i < sizeof oa_builds / sizeof *oa_builds; i++) {
        const struct oa_build *cand = &oa_builds[i];
        if (cand->meta + 4 * sizeof(uintptr_t) > img.map_end ||
            cand->process_fn + sizeof cand->prefix > img.map_end)
            continue;
        const uintptr_t *m = (const uintptr_t *)(base + cand->meta);
        if (m[1] == base + cand->stringdata && m[3] == base + cand->metacall &&
            !memcmp((const void *)(base + cand->process_fn), cand->prefix, sizeof cand->prefix)) {
            ob = cand;
            break;
        }
    }
    if (!ob) return; // other build
    const uintptr_t *meta = (const uintptr_t *)(base + ob->meta);
    const uintptr_t entry = base + ob->process_fn;
    oa_activate = dlsym(RTLD_DEFAULT, "_ZN11QMetaObject8activateEP7QObjectPKS_iPPv");
    oa_make_bytes = dlsym(RTLD_DEFAULT, OA_MAKE_BYTES);
    if (!oa_activate || !oa_make_bytes) return;
    // Constructor: no other thread runs yet. The displaced instructions are not PC-relative.
    const size_t page = (size_t)sysconf(_SC_PAGESIZE);
#if defined(__aarch64__)
    uint32_t orig[8], jump[4] = {0x58000050, 0xd61f0200}; // ldr x16, #8; br x16
    uint64_t back = entry + sizeof ob->prefix, to = (uintptr_t)oa_process;
    memcpy(orig, ob->prefix, sizeof ob->prefix);
    orig[4] = 0x58000050, orig[5] = 0xd61f0200;
    memcpy(&orig[6], &back, 8);
    memcpy(&jump[2], &to, 8);
#else
    const uint32_t orig[] = {ob->prefix[0], ob->prefix[1], 0xe51ff004, (uint32_t)(entry + 8)};
    const uint32_t jump[] = {0xe51ff004, (uint32_t)(uintptr_t)oa_process}; // ldr pc, [pc, #-4]
#endif
    void *stub = mmap(NULL, page, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (stub == MAP_FAILED) return;
    memcpy(stub, orig, sizeof orig);
    if (mprotect(stub, page, PROT_READ | PROT_EXEC)) return;
    __builtin___clear_cache(stub, (char *)stub + sizeof orig);
    oa_meta = meta;
    oa_orig = (oa_process_fn)stub;
    if (hf_on(HF_RB_BRIDGE)) {
        if (!try_patch_bytes(HF_RB_BRIDGE, entry, jump, sizeof jump, page)) return;
    } else {
        if (!try_patch_bytes(HF_GATEWAY, entry, jump, sizeof jump, page)) return;
    }
    if (hf_on(HF_GATEWAY)) {
        uintptr_t *slot = oa_find_activate_got((void *)oa_activate);
        if (slot) {
            patch_pointer(HF_GATEWAY, slot, (uintptr_t)oa_activate_stream_ov, page);
            oa_stream_ov_slot = slot;
        }
    }
    oa_log("installed", oa_stream_ov_slot ? "stream-ov" : "", 0);
}

// #55: Engine analyses in OfflineAnalyzer child processes, which inherit this
// preload. Analysing a whole drive in the background must never compete with
// playback: fair CPU class, nice 10 and best-effort I/O, off GUI/GL (1/2).
HF_INTERPOSE(HF_ALWAYS)
__attribute__((constructor)) static void lower_offline_analyzer(void) {
    char exe[64];
    ssize_t n = readlink("/proc/self/exe", exe, sizeof exe - 1);
    if (n <= 0) return;
    exe[n] = 0;
    const char *name = strrchr(exe, '/');
    if (strcmp(name ? name + 1 : exe, "OfflineAnalyzer")) return;
    if (hf_on(HF_THREAD_TUNING)) {
        struct sched_param param = {.sched_priority = 0};
        sched_setscheduler(0, SCHED_OTHER, &param);
        lower_io_nice(0, 10, 1);
        // It may inherit only CPU1 from EMain: use the online set, not that mask.
        initialize_engine_cpus();
        cpu_set_t cpus = engine_cpus;
        CPU_CLR(1, &cpus);
        CPU_CLR(2, &cpus);
        if (engine_cpus_ready && CPU_COUNT(&cpus)) {
            sched_setaffinity(0, sizeof cpus, &cpus);
        }
    }
    oa_install();
}

// Overview band maxima. overviewWaveFormData, uncompressed, is >Q length, >Q bins, >d samples
// per bin, bins x 3 bytes (low, mid, high) and then each band's maximum. Denon and 3-Band scale
// a band by its maximum and draw a track whose maxima are zero at about a third of the stock
// height (Half 30 px instead of 54); RGB ignores them. Earlier rb-bridge imports, and the rows
// Engine wrote back from them, end in zeros, and the mount backfill reaches only a few hundred
// rows per mount. So the maxima are filled in where Engine decompresses the blob: every source
// at once (stick, card, peer, internal), with no database write. Returns 1 if it filled them.
static int overview_fill_maxima(uchar *raw, size_t len) {
    if (len < 27 || (len - 27) % 3 || raw[len - 3] | raw[len - 2] | raw[len - 1]) return 0;
    uint64_t length = 0, bins = 0, step_bits = 0;
    for (int i = 0; i < 8; i++)
        length = length << 8 | raw[i], bins = bins << 8 | raw[8 + i], step_bits = step_bits << 8 | raw[16 + i];
    double step;
    memcpy(&step, &step_bits, 8);
    // pkg/enginedb ParseDisplayWave's checks: any other blob is left alone.
    if (bins != (len - 27) / 3 || !bins || length < bins || !(step > 0 && step < 1e12)) return 0;
    uchar top[3] = {0};
    for (size_t i = 24; i < len - 3; i += 3)
        for (int c = 0; c < 3; c++)
            if (raw[i + c] > top[c]) top[c] = raw[i + c];
    if (!(top[0] | top[1] | top[2])) return 0; // a silent track keeps its zeros
    memcpy(raw + len - 3, top, 3);
    return 1;
}

#if defined(__aarch64__)
#define Q_UNCOMPRESS "_Z11qUncompressPKhx"
#else
#define Q_UNCOMPRESS "_Z11qUncompressPKhi"
#endif
static void *q_uncompress_cache;
static int overview_filled;
// QByteArray qUncompress(const uchar *, qsizetype). The class comes back through the address in
// r0 (armhf) / x8 (AArch64), as this struct does: Engine's 17 call sites in each build set it so.
struct oa_bytes q_uncompress(const uchar *data, ssize_t size) __asm__(Q_UNCOMPRESS);
HF_INTERPOSE(HF_RB_BRIDGE)
struct oa_bytes q_uncompress(const uchar *data, ssize_t size) {
    struct oa_bytes (*real)(const uchar *, ssize_t) = next_symbol(&q_uncompress_cache, Q_UNCOMPRESS);
    struct oa_bytes out = {0};
    if (!real) return out;
    out = real(data, size);
    // Only fresh, unshared decompression results on a recognized 5.4.0 Engine build.
    if (hf_on(HF_RB_BRIDGE) && out.size >= 27 && out.d && __atomic_load_n(out.d, __ATOMIC_RELAXED) == 1 && build &&
        overview_fill_maxima((uchar *)out.ptr, (size_t)out.size) &&
        !__atomic_exchange_n(&overview_filled, 1, __ATOMIC_RELAXED)) {
        char thread[16] = "";
        pthread_getname_np(pthread_self(), thread, sizeof thread);
        fprintf(stderr, "engine-ui-hook: filled overview band maxima (%ld bytes, thread %s)\n", (long)out.size, thread);
    }
    return out;
}

// Engine itself raises its analyzers to nice -5 / SCHED_OTHER once they connect
// (seen on 5.3.0): keep them in the fair background class (#55).
static int offline_analyzer(pid_t pid) {
    char path[48], comm[32] = "";
    if (pid <= 0) return 0;
    snprintf(path, sizeof path, "/proc/%d/comm", (int)pid);
    FILE *f = fopen(path, "r");
    if (!f) return 0;
    int match = fgets(comm, sizeof comm, f) && !strncmp(comm, "OfflineAnalyzer", 15);
    fclose(f);
    return match;
}

HF_INTERPOSE(HF_THREAD_TUNING)
int setpriority(__priority_which_t which, id_t who, int prio) {
    static void *cache;
    int (*real)(__priority_which_t, id_t, int) = next_symbol(&cache, "setpriority");
    if (!real) { errno = ENOSYS; return -1; }
    if (which == PRIO_PROCESS && is_engine() && hf_on(HF_THREAD_TUNING) && offline_analyzer((pid_t)who)) prio = 10;
    return real(which, who, prio);
}

HF_INTERPOSE(HF_THREAD_TUNING)
int sched_setscheduler(pid_t pid, int policy, const struct sched_param *param) {
    static void *cache;
    int (*real)(pid_t, int, const struct sched_param *) = next_symbol(&cache, "sched_setscheduler");
    if (!real) { errno = ENOSYS; return -1; }
    static const struct sched_param idle = {.sched_priority = 0};
    if (is_engine() && hf_on(HF_THREAD_TUNING) && offline_analyzer(pid)) policy = SCHED_OTHER, param = &idle;
    int rc = real(pid, policy, param);
    if (!rc) {
        sc_rbb_bump_thr_epoch();
#ifdef SC_REKORDBOX_STAGE_H
        sc_rbs_bump_thr_epoch();
#endif
    }
    return rc;
}

HF_INTERPOSE(HF_ALWAYS)
int pthread_setname_np(pthread_t thread, const char *name) {
    static void *cache;
    int (*real)(pthread_t, const char *) = next_symbol(&cache, "pthread_setname_np");
    if (!real) return ENOSYS;
    int rc = real(thread, name);
    if (!rc) {
        sc_rbb_bump_thr_epoch();
#ifdef SC_REKORDBOX_STAGE_H
        sc_rbs_bump_thr_epoch();
#endif
        guard_named_thread(thread, name);
    }
    return rc;
}

// The stock core handler's own switch (az01-coredump keeps a core only while it exists; off by default).
static int core_dumps_wanted(void) {
    const char *root = getenv("ENGINEX_TEST_DATA_ROOT");
    char path[PATH_MAX];
    snprintf(path, sizeof path, "%s/coredumps.enabled", root && *root ? root : "/data");
    return access(path, F_OK) == 0;
}

static int named_prctl(void **cache, const char *symbol, int option, va_list ap) {
    int (*real)(int, ...) = next_symbol(cache, symbol);
    if (!real) { errno = ENOSYS; return -1; }
    // prctl's libc wrapper forwards four machine-word arguments to the kernel.
    unsigned long a2 = va_arg(ap, unsigned long), a3 = va_arg(ap, unsigned long);
    unsigned long a4 = va_arg(ap, unsigned long), a5 = va_arg(ap, unsigned long);
    // Engine turns its own core dumps off at every start ("Core Dump disabled": its CoreDumpEnabled preference
    // is offered on Radxa boards only), so a crash never leaves a core, whatever the handler's switch says.
    // While that switch is on, Engine stays dumpable (crash-1130).
    if (option == PR_SET_DUMPABLE && a2 == 0 && core_dumps_wanted()) a2 = 1;
    int rc = real(option, a2, a3, a4, a5);
    if (!rc && option == PR_SET_NAME) {
        sc_rbb_bump_thr_epoch();
#ifdef SC_REKORDBOX_STAGE_H
        sc_rbs_bump_thr_epoch();
#endif
        guard_named_thread(pthread_self(), (const char *)a2);
    }
    return rc;
}

int hook_prctl(int, ...) __asm__("prctl");
int hook_prctl_time64(int, ...) __asm__("__prctl_time64");
#define PRCTL_WRAPPER(fn, symbol) \
HF_INTERPOSE(HF_ALWAYS) \
int fn(int option, ...) { \
    static void *cache; va_list ap; va_start(ap, option); \
    int rc = named_prctl(&cache, symbol, option, ap); va_end(ap); return rc; \
}
PRCTL_WRAPPER(hook_prctl, "prctl")
PRCTL_WRAPPER(hook_prctl_time64, "__prctl_time64")

HF_INTERPOSE(HF_THREAD_TUNING)
int pthread_setschedparam(pthread_t thread, int policy, const struct sched_param *param) {
    static void *cache;
    int (*real)(pthread_t, int, const struct sched_param *) = next_symbol(&cache, "pthread_setschedparam");
    if (!real) return ENOSYS;
    char name[16];
    struct sched_param idle = {.sched_priority = 0};
    if (is_engine() && hf_on(HF_THREAD_TUNING) && !pthread_getname_np(thread, name, sizeof name) && thread_class(name) == 2) {
        policy = SCHED_OTHER;
        param = &idle;
    }
    int rc = real(thread, policy, param);
    if (!rc) {
        sc_rbb_bump_thr_epoch();
#ifdef SC_REKORDBOX_STAGE_H
        sc_rbs_bump_thr_epoch();
#endif
    }
    return rc;
}

static int analytics_db(const char *filename) {
    if (!filename || !hf_on(HF_TELEMETRY_BLOCK)) return 0;
    int uri = !strncmp(filename, "file:", 5);
    const char *start = filename + (uri ? 5 : 0), *end = start + strlen(start);
    if (uri) { const char *query = strchr(start, '?'); if (query) end = query; }
    const char *base = start;
    for (const char *p = start; p < end; p++) if (*p == '/') base = p + 1;
    size_t size = (size_t)(end - base);
    return (size == 10 && !memcmp(base, "posthog.db", 10)) ||
           (size == 9 && !memcmp(base, "events.db", 9));
}

typedef int (*sqlite_open_v2_fn)(const char *, void **, int, const char *);
typedef int (*sqlite_open_fn)(const char *, void **);
typedef int (*sqlite_exec_fn)(void *, const char *, int (*)(void *, int, char **, char **), void *, char **);
static sqlite_open_v2_fn sqlite_open_v2_original;
static sqlite_open_fn sqlite_open_original;
static sqlite_exec_fn sqlite_exec_original;

static unsigned sqlite_test_mem_mib;
#ifdef ENGINE_UI_HOOK_TEST
static const char *sqlite_internal_root_override;
static const char *sqlite_sys_root_override;
static int sqlite_test_dev_override_set;
static unsigned sqlite_test_dev_major;
static unsigned sqlite_test_dev_minor;
static int db_prewarm_test_hold;
#endif
static int db_prewarm_test_avail_set;
static unsigned db_prewarm_test_avail_mib;
static unsigned long long db_prewarm_files_warmed;
static unsigned long long db_prewarm_bytes_warmed;
static unsigned long long db_prewarm_skipped_dedup;
static unsigned long long db_prewarm_skipped_mem;
static unsigned long long db_prewarm_dropped_overflow;

static unsigned sqlite_read_meminfo_mib(const char *key) {
    int fd = open("/proc/meminfo", O_RDONLY | O_CLOEXEC);
    if (fd < 0) return 0;
    char buf[2048];
    ssize_t n = read(fd, buf, sizeof buf - 1);
    close(fd);
    if (n <= 0) return 0;
    buf[n] = 0;
    size_t klen = strlen(key);
    for (char *p = buf; *p;) {
        char *nl = strchr(p, '\n');
        if (!strncmp(p, key, klen)) {
            unsigned long kb = strtoul(p + klen, NULL, 10);
            return (unsigned)(kb / 1024UL);
        }
        if (!nl) break;
        p = nl + 1;
    }
    return 0;
}

static unsigned sqlite_mem_total_mib(void) {
    if (sqlite_test_mem_mib) return sqlite_test_mem_mib;
    static unsigned cached;
    unsigned v = __atomic_load_n(&cached, __ATOMIC_RELAXED);
    if (v) return v;
    v = sqlite_read_meminfo_mib("MemTotal:");
    if (!v) v = 2048;
    __atomic_store_n(&cached, v, __ATOMIC_RELAXED);
    return v;
}

static unsigned db_prewarm_avail_mib(void) {
    if (db_prewarm_test_avail_set) return db_prewarm_test_avail_mib;
    unsigned v = sqlite_read_meminfo_mib("MemAvailable:");
    return v ? v : 512;
}

static int sqlite_hex_val(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

static int sqlite_extract_local_path(const char *filename, char *out, size_t cap, int *is_memory, int *is_net) {
    *is_memory = 0;
    *is_net = 0;
    if (out && cap) out[0] = 0;
    if (!filename || !filename[0] || !strcmp(filename, ":memory:") || !strncmp(filename, "file::memory:", 13)) {
        *is_memory = 1;
        return 0;
    }
    if (!strncmp(filename, "net://", 6)) {
        *is_net = 1;
        return 0;
    }
    if (!strncmp(filename, "file:", 5)) {
        const char *q = strchr(filename + 5, '?');
        if (q && strstr(q, "mode=memory")) {
            *is_memory = 1;
            return 0;
        }
        const char *p = filename + 5;
        if (p[0] == '/' && p[1] == '/' && p[2] == '/') p += 2;
        else if (p[0] == '/' && p[1] == '/' && !strncmp(p + 2, "localhost/", 10)) p += 11;
        size_t n = 0;
        while (*p && *p != '?' && *p != '#') {
            if (n + 1 >= cap) return 0;
            if (p[0] == '%' && sqlite_hex_val(p[1]) >= 0 && sqlite_hex_val(p[2]) >= 0) {
                int ch = (sqlite_hex_val(p[1]) << 4) | sqlite_hex_val(p[2]);
                if (ch == 0) return 0;
                out[n++] = (char)ch;
                p += 3;
            } else {
                out[n++] = *p++;
            }
        }
        out[n] = 0;
        return n > 0;
    }
    size_t len = strlen(filename);
    if (len >= cap) return 0;
    memcpy(out, filename, len + 1);
    return len > 0;
}

static const char *sqlite_basename_ptr(const char *path) {
    const char *slash = strrchr(path, '/');
    return slash ? slash + 1 : path;
}

static int sqlite_is_master_db(const char *path) {
    return path && !strcmp(sqlite_basename_ptr(path), "m.db");
}

static void *realpath_cache;

static int sqlite_read_trimmed_sysfs(const char *path, char *buf, size_t cap) {
    if (!path || !buf || cap < 2) return 0;
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return 0;
    ssize_t n = read(fd, buf, cap - 1);
    close(fd);
    if (n <= 0) return 0;
    while (n > 0 && (buf[n - 1] == '\n' || buf[n - 1] == '\r' || buf[n - 1] == ' ' || buf[n - 1] == '\t')) n--;
    buf[n] = '\0';
    return n > 0;
}

static int sqlite_path_has_internal_prefix(const char *resolved) {
    static const char *const pfxs[] = {"/data", "/media/az01-internal", "/media/internal"};
    const char *rel = resolved;
#ifdef ENGINE_UI_HOOK_TEST
    if (sqlite_internal_root_override && sqlite_internal_root_override[0]) {
        size_t rlen = strlen(sqlite_internal_root_override);
        while (rlen > 0 && sqlite_internal_root_override[rlen - 1] == '/') rlen--;
        if (!rlen || strncmp(resolved, sqlite_internal_root_override, rlen) != 0 || resolved[rlen] != '/')
            return 0;
        rel = resolved + rlen;
    }
#endif
    for (size_t i = 0; i < sizeof pfxs / sizeof *pfxs; i++) {
        size_t plen = strlen(pfxs[i]);
        if (!strncmp(rel, pfxs[i], plen) && rel[plen] == '/') return 1;
    }
    return 0;
}

static int sqlite_sysfs_leaf_is_fixed_internal(const char *disk_dir) {
    if (!disk_dir || !disk_dir[0] || strstr(disk_dir, "/usb") != NULL) return 0;
    const char *base = sqlite_basename_ptr(disk_dir);
    if (!strncmp(base, "loop", 4) || !strncmp(base, "ram", 3) || !strncmp(base, "zram", 4) ||
        !strncmp(base, "nbd", 3) || !strncmp(base, "sr", 2) || !strncmp(base, "fd", 2) ||
        !strncmp(base, "dm-", 3))
        return 0;

    char attr_path[PATH_MAX + 32], val[64];
    int n = snprintf(attr_path, sizeof attr_path, "%s/removable", disk_dir);
    if (n < 0 || (size_t)n >= sizeof attr_path) return 0;
    if (!sqlite_read_trimmed_sysfs(attr_path, val, sizeof val) || strcmp(val, "0") != 0) return 0;

    if (!strncmp(base, "mmcblk", 6)) {
        n = snprintf(attr_path, sizeof attr_path, "%s/device/type", disk_dir);
        if (n < 0 || (size_t)n >= sizeof attr_path) return 0;
        if (!sqlite_read_trimmed_sysfs(attr_path, val, sizeof val) || strcmp(val, "MMC") != 0) return 0;
    }
    return 1;
}

static int sqlite_sysfs_strip_partition(char *sys_dir) {
    char part_path[PATH_MAX + 32];
    struct stat pst;
    int n = snprintf(part_path, sizeof part_path, "%s/partition", sys_dir);
    if (n < 0 || (size_t)n >= sizeof part_path) return 0;
    if (lstat(part_path, &pst) == 0) {
        char *slash = strrchr(sys_dir, '/');
        if (!slash || slash == sys_dir) return 0;
        *slash = '\0';
    }
    return 1;
}

static int sqlite_sysfs_dev_is_fixed_internal(unsigned maj, unsigned min) {
    if (maj == 0) return 0;
    char *(*real_rp)(const char *, char *) = next_symbol(&realpath_cache, "realpath");
    if (!real_rp) return 0;

    const char *sys_root = "/sys";
#ifdef ENGINE_UI_HOOK_TEST
    if (sqlite_sys_root_override && sqlite_sys_root_override[0]) sys_root = sqlite_sys_root_override;
#endif
    char sys_link[512], sys_real[PATH_MAX];
    int n = snprintf(sys_link, sizeof sys_link, "%s/dev/block/%u:%u", sys_root, maj, min);
    if (n < 0 || (size_t)n >= sizeof sys_link) return 0;
    if (!real_rp(sys_link, sys_real)) return 0;
    if (strstr(sys_real, "/usb") != NULL) return 0;
    if (!sqlite_sysfs_strip_partition(sys_real)) return 0;

    const char *base = sqlite_basename_ptr(sys_real);
    if (!strncmp(base, "dm-", 3)) {
        char slaves_dir[PATH_MAX + 32];
        n = snprintf(slaves_dir, sizeof slaves_dir, "%s/slaves", sys_real);
        if (n < 0 || (size_t)n >= sizeof slaves_dir) return 0;
        DIR *d = opendir(slaves_dir);
        if (!d) return 0;
        int count = 0, ok = 1;
        struct dirent *e;
        while ((e = readdir(d)) != NULL) {
            if (!strcmp(e->d_name, ".") || !strcmp(e->d_name, "..")) continue;
            count++;
            char slave_link[PATH_MAX + 320], slave_real[PATH_MAX];
            int sn = snprintf(slave_link, sizeof slave_link, "%s/%s", slaves_dir, e->d_name);
            if (sn < 0 || (size_t)sn >= sizeof slave_link || !real_rp(slave_link, slave_real) ||
                !sqlite_sysfs_strip_partition(slave_real) || !sqlite_sysfs_leaf_is_fixed_internal(slave_real)) {
                ok = 0;
                break;
            }
        }
        closedir(d);
        return ok && count > 0;
    }
    return sqlite_sysfs_leaf_is_fixed_internal(sys_real);
}

static int sqlite_is_verified_internal_path(const char *local_path) {
    char *(*real_rp)(const char *, char *) = next_symbol(&realpath_cache, "realpath");
    if (!local_path || !local_path[0] || !real_rp) return 0;
    char resolved[PATH_MAX];
    if (!real_rp(local_path, resolved)) return 0;
    if (!sqlite_path_has_internal_prefix(resolved)) return 0;

    struct stat st;
    if (lstat(resolved, &st) != 0 || !S_ISREG(st.st_mode)) return 0;

    int skip_statfs = 0;
    unsigned maj = (unsigned)major(st.st_dev);
    unsigned min = (unsigned)minor(st.st_dev);
#ifdef ENGINE_UI_HOOK_TEST
    if (sqlite_test_dev_override_set) {
        skip_statfs = 1;
        maj = sqlite_test_dev_major;
        min = sqlite_test_dev_minor;
    }
#endif
    if (!skip_statfs) {
        struct statfs64 sfs;
        if (statfs64(resolved, &sfs) != 0) return 0;
        unsigned long ft = (unsigned long)sfs.f_type;
        if (ft == 0x65735546UL /* FUSE */ || ft == 0x6969UL /* NFS */ ||
            ft == 0x517BUL /* SMB */ || ft == 0xFF534D42UL /* CIFS */ ||
            ft == 0xFE534D42UL /* SMB2 */ || ft == 0x01021994UL /* TMPFS */ ||
            ft == 0x794C7630UL /* OVERLAYFS */)
            return 0;
    }
    return sqlite_sysfs_dev_is_fixed_internal(maj, min);
}

static int sqlite_is_prewarm_db(const char *path) {
    if (!path || !strstr(path, "/Database2/")) return 0;
    const char *base = sqlite_basename_ptr(path);
    return !strcmp(base, "m.db") || !strcmp(base, "p.db") || !strcmp(base, "hm.db") ||
           !strcmp(base, "sm.db") || !strcmp(base, "stm.db");
}

enum { DB_PREWARM_QUEUE_CAP = 16, DB_PREWARM_SEEN_CAP = 32, DB_PREWARM_CHUNK = 262144 };
static pthread_mutex_t db_prewarm_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t db_prewarm_cv = PTHREAD_COND_INITIALIZER;
static pthread_cond_t db_prewarm_idle_cv = PTHREAD_COND_INITIALIZER;
static char db_prewarm_queue[DB_PREWARM_QUEUE_CAP][PATH_MAX];
static unsigned db_prewarm_head, db_prewarm_tail;
static int db_prewarm_started, db_prewarm_busy;
static pid_t db_prewarm_pid;
static struct {
    dev_t dev;
    ino_t ino;
    off_t size;
    time_t mtime_sec;
    long mtime_nsec;
    int valid;
} db_prewarm_seen[DB_PREWARM_SEEN_CAP];
static unsigned db_prewarm_seen_next;

static int db_prewarm_seen_has_locked(const struct stat *st) {
    for (unsigned i = 0; i < DB_PREWARM_SEEN_CAP; ++i) {
        if (!db_prewarm_seen[i].valid) continue;
        if (db_prewarm_seen[i].dev == st->st_dev && db_prewarm_seen[i].ino == st->st_ino &&
            db_prewarm_seen[i].size == st->st_size &&
            db_prewarm_seen[i].mtime_sec == st->st_mtim.tv_sec &&
            db_prewarm_seen[i].mtime_nsec == st->st_mtim.tv_nsec)
            return 1;
    }
    return 0;
}

static void db_prewarm_seen_put_locked(const struct stat *st) {
    for (unsigned i = 0; i < DB_PREWARM_SEEN_CAP; ++i) {
        if (db_prewarm_seen[i].valid && db_prewarm_seen[i].dev == st->st_dev && db_prewarm_seen[i].ino == st->st_ino) {
            db_prewarm_seen[i].size = st->st_size;
            db_prewarm_seen[i].mtime_sec = st->st_mtim.tv_sec;
            db_prewarm_seen[i].mtime_nsec = st->st_mtim.tv_nsec;
            return;
        }
    }
    unsigned idx = db_prewarm_seen_next++ % DB_PREWARM_SEEN_CAP;
    db_prewarm_seen[idx].dev = st->st_dev;
    db_prewarm_seen[idx].ino = st->st_ino;
    db_prewarm_seen[idx].size = st->st_size;
    db_prewarm_seen[idx].mtime_sec = st->st_mtim.tv_sec;
    db_prewarm_seen[idx].mtime_nsec = st->st_mtim.tv_nsec;
    db_prewarm_seen[idx].valid = 1;
}

static void *db_prewarm_worker(void *arg) {
    (void)arg;
    prctl(PR_SET_NAME, "EngineXPrewarm", 0, 0, 0);
    long online = sysconf(_SC_NPROCESSORS_ONLN);
    if (online > 1) {
        cpu_set_t cp;
        CPU_ZERO(&cp);
        CPU_SET((int)(online - 1), &cp);
        (void)sched_setaffinity(0, sizeof cp, &cp);
    }
    struct sched_param sp = {.sched_priority = 0};
#ifdef SCHED_IDLE
    if (sched_setscheduler(0, SCHED_IDLE, &sp) != 0)
#endif
    {
        (void)sp;
        setpriority(PRIO_PROCESS, 0, 19);
    }
    syscall(SYS_ioprio_set, 1, 0, (3 << 13) | 0); /* IOPRIO_CLASS_IDLE */

    unsigned char *buf = NULL;
    for (;;) {
        char path[PATH_MAX];
        pthread_mutex_lock(&db_prewarm_mu);
#ifdef ENGINE_UI_HOOK_TEST
        while (db_prewarm_head == db_prewarm_tail || db_prewarm_test_hold)
#else
        while (db_prewarm_head == db_prewarm_tail)
#endif
        {
            free(buf);
            buf = NULL;
            db_prewarm_busy = 0;
            pthread_cond_broadcast(&db_prewarm_idle_cv);
            pthread_cond_wait(&db_prewarm_cv, &db_prewarm_mu);
        }
        db_prewarm_busy = 1;
        snprintf(path, sizeof path, "%s", db_prewarm_queue[db_prewarm_head % DB_PREWARM_QUEUE_CAP]);
        db_prewarm_head++;
        pthread_mutex_unlock(&db_prewarm_mu);

        int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
        if (fd < 0) continue;
        struct stat st;
        if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_size <= 0) {
            close(fd);
            continue;
        }
        pthread_mutex_lock(&db_prewarm_mu);
        int already = db_prewarm_seen_has_locked(&st);
        pthread_mutex_unlock(&db_prewarm_mu);
        if (already) {
            __atomic_add_fetch(&db_prewarm_skipped_dedup, 1ULL, __ATOMIC_RELAXED);
            close(fd);
            continue;
        }
        unsigned total_mib = sqlite_mem_total_mib();
        unsigned min_avail = total_mib >= 1536 ? 384u : 256u;
        if (db_prewarm_avail_mib() < min_avail) {
            __atomic_add_fetch(&db_prewarm_skipped_mem, 1ULL, __ATOMIC_RELAXED);
            close(fd);
            continue;
        }
        if (!buf) buf = malloc(DB_PREWARM_CHUNK);
        if (!buf) {
            close(fd);
            continue;
        }
        uint64_t cap = (uint64_t)(total_mib >= 3072 ? 192ULL : 96ULL) << 20;
        uint64_t to_read = (uint64_t)st.st_size < cap ? (uint64_t)st.st_size : cap;
        (void)posix_fadvise(fd, 0, (off_t)to_read, POSIX_FADV_SEQUENTIAL);
        (void)posix_fadvise(fd, 0, (off_t)to_read, POSIX_FADV_WILLNEED);

        uint64_t done = 0, next_yield = 4ULL << 20, next_memchk = 16ULL << 20;
        while (done < to_read) {
            size_t want = (size_t)(to_read - done < DB_PREWARM_CHUNK ? to_read - done : DB_PREWARM_CHUNK);
            ssize_t nr = read(fd, buf, want);
            if (nr <= 0) break;
            done += (uint64_t)nr;
            if (done >= next_memchk) {
                next_memchk += 16ULL << 20;
                if (db_prewarm_avail_mib() < min_avail) break;
            }
            if (done >= next_yield) {
                next_yield += 4ULL << 20;
                usleep(1000);
            }
        }
        close(fd);
        if (done > 0) {
            pthread_mutex_lock(&db_prewarm_mu);
            db_prewarm_seen_put_locked(&st);
            pthread_mutex_unlock(&db_prewarm_mu);
            __atomic_add_fetch(&db_prewarm_files_warmed, 1ULL, __ATOMIC_RELAXED);
            __atomic_add_fetch(&db_prewarm_bytes_warmed, done, __ATOMIC_RELAXED);
        }
    }
    return NULL;
}

static void db_prewarm_enqueue(const char *path) {
    if (!path || !path[0] || strlen(path) >= PATH_MAX) return;
    int need_start = 0;
    unsigned long long dropped = 0;
    pid_t pid = getpid();
    pthread_mutex_lock(&db_prewarm_mu);
    if (!db_prewarm_started || db_prewarm_pid != pid) {
        if (db_prewarm_started && db_prewarm_pid != pid) {
            db_prewarm_head = 0;
            db_prewarm_tail = 0;
            db_prewarm_busy = 0;
        }
        db_prewarm_pid = pid;
        db_prewarm_started = 1;
        need_start = 1;
    }
    int dup = 0;
    for (unsigned i = db_prewarm_head; i != db_prewarm_tail; ++i) {
        if (!strcmp(db_prewarm_queue[i % DB_PREWARM_QUEUE_CAP], path)) {
            dup = 1;
            break;
        }
    }
    if (!dup) {
        if ((unsigned)(db_prewarm_tail - db_prewarm_head) >= DB_PREWARM_QUEUE_CAP) {
            db_prewarm_head++;
            dropped = __atomic_add_fetch(&db_prewarm_dropped_overflow, 1ULL, __ATOMIC_RELAXED);
        }
        snprintf(db_prewarm_queue[db_prewarm_tail % DB_PREWARM_QUEUE_CAP], PATH_MAX, "%s", path);
        db_prewarm_tail++;
        pthread_cond_signal(&db_prewarm_cv);
    }
    pthread_mutex_unlock(&db_prewarm_mu);
    if (dropped == 1 || (dropped > 1 && (dropped & (dropped - 1)) == 0))
        fprintf(stderr, "engine-ui-hook: prewarm queue full, evicted oldest entry (total=%llu)\n", dropped);
    if (need_start) start_thread(db_prewarm_worker);
}

__attribute__((unused)) static void db_prewarm_wait_idle_for_test(void) {
    pthread_mutex_lock(&db_prewarm_mu);
    while (db_prewarm_head != db_prewarm_tail || db_prewarm_busy)
        pthread_cond_wait(&db_prewarm_idle_cv, &db_prewarm_mu);
    pthread_mutex_unlock(&db_prewarm_mu);
}

static void tune_database(int rc, const char *filename, void **db) {
    if (rc || !db || !*db || !hf_on(HF_SQLITE_TUNING)) return;
    char local_path[PATH_MAX];
    int is_mem = 0, is_net = 0;
    int local_ok = sqlite_extract_local_path(filename, local_path, sizeof local_path, &is_mem, &is_net);
    if (is_mem) return;
    if (!is_net && local_ok) sc_stream_ov_invalidate_neg_cache();
    if (!is_net && local_ok && sqlite_is_master_db(local_path)) {
        unsigned mem = sqlite_mem_total_mib();
        int cache_kb;
        long long mmap_bytes;
#if defined(__aarch64__)
        if (mem >= 3072) { cache_kb = 32000; mmap_bytes = 67108864LL; }
        else { cache_kb = 24000; mmap_bytes = 33554432LL; }
#else
        if (mem >= 1536) { cache_kb = 24000; mmap_bytes = 33554432LL; }
        else { cache_kb = 16000; mmap_bytes = 16777216LL; }
#endif
        /* Removable USB/SD hot-unplug delivers SIGBUS on active SQLite mmap mappings; restrict mmap_size > 0 strictly to verified internal storage. */
        if (!sqlite_is_verified_internal_path(local_path)) mmap_bytes = 0;
        char sql[256];
        snprintf(sql, sizeof sql,
                 "PRAGMA busy_timeout = 5000; PRAGMA synchronous = NORMAL; PRAGMA temp_store = MEMORY; "
                 "PRAGMA main.cache_size = -%d; PRAGMA main.mmap_size = %lld;",
                 cache_kb, mmap_bytes);
        sqlite_exec_original(*db, sql, NULL, NULL, NULL);
    } else {
        sqlite_exec_original(*db, "PRAGMA busy_timeout = 5000; PRAGMA synchronous = NORMAL; PRAGMA temp_store = MEMORY; PRAGMA cache_size = -8000; PRAGMA main.mmap_size = 0;",
                             NULL, NULL, NULL);
    }
    if (!is_net && local_ok && is_engine() && sqlite_is_prewarm_db(local_path))
        db_prewarm_enqueue(local_path);
}

static int __attribute__((used)) tuned_sqlite_open_v2(const char *filename, void **db, int flags, const char *vfs) {
    const char *target = analytics_db(filename) ? ":memory:" : filename;
    int rc = sqlite_open_v2_original(target, db, flags, vfs);
    tune_database(rc, target, db);
    return rc;
}

static int __attribute__((used)) tuned_sqlite_open(const char *filename, void **db) {
    const char *target = analytics_db(filename) ? ":memory:" : filename;
    int rc = sqlite_open_original(target, db);
    tune_database(rc, target, db);
    return rc;
}

#if defined(__aarch64__)
// Target of an unconditional B at "at", or 0.
static uintptr_t a64_branch_target(uintptr_t at) {
    uint32_t insn = *(const uint32_t *)at;
    if ((insn & 0xfc000000u) != 0x14000000u) return 0;
    return at + (uintptr_t)((int64_t)((int32_t)(insn << 6) >> 6) * 4);
}

// The displaced 16 bytes, then ldr x16, #8; br x16 to entry + 16. The caller has checked
// they are position independent. Hooked pages lose PROT_BTI when made RX again, so
// landing mid-function is allowed.
static void *function_trampoline(uintptr_t entry, size_t page) {
    uint32_t code[8];
    memcpy(code, (const void *)entry, 16);
    code[4] = 0x58000050; code[5] = 0xd61f0200;
    uint64_t back = entry + 16;
    memcpy(&code[6], &back, 8);
    return rx_code(code, sizeof code, page);
}

static void redirect_function(int feature, uintptr_t entry, const void *handler, size_t page) {
    uint32_t jump[4] = {0x58000050, 0xd61f0200};
    uint64_t to = (uintptr_t)handler;
    memcpy(&jump[2], &to, 8);
    patch_bytes(feature, entry, jump, sizeof jump, page);
}

static void install_sqlite_hooks(uintptr_t base, size_t page) {
    const struct engine_build *b = build;
    if (!b->sqlite_opendb) return;
    const uint64_t *api = (const void *)(base + b->sqlite_api);
    if (api[55] != base + b->sqlite_exec || api[70] != base + b->sqlite_open || api[135] != base + b->sqlite_open_v2) return;
    // open = "bti c; mov x3,#0; mov w2,#6; b opendb", open_v2 = "bti c; b opendb"
    const uint32_t *open = (const void *)(base + b->sqlite_open), *v2 = (const void *)(base + b->sqlite_open_v2);
    if (open[0] != 0xd503245f || open[1] != 0xd2800003 || open[2] != 0x528000c2 ||
        a64_branch_target((uintptr_t)&open[3]) != base + b->sqlite_opendb || v2[0] != 0xd503245f ||
        a64_branch_target((uintptr_t)&v2[1]) != base + b->sqlite_opendb ||
        memcmp((const void *)(base + b->sqlite_opendb), b->sqlite_prefix[1], 16)) return;
    sqlite_exec_original = (sqlite_exec_fn)(base + b->sqlite_exec);
    sqlite_open_v2_original = (sqlite_open_v2_fn)function_trampoline(base + b->sqlite_opendb, page);
    redirect_function(HF_ALWAYS, base + b->sqlite_opendb, tuned_sqlite_open_v2, page);
    fprintf(stderr, "engine-ui-hook: SQLite open/open_v2 hooks installed\n");
}
#else
// Target of an unconditional ARM B at "at", or 0.
static uintptr_t arm_branch_target(uintptr_t at) {
    uint32_t insn = *(const uint32_t *)at;
    if ((insn & 0xff000000u) != 0xea000000u) return 0;
    int32_t offset = (int32_t)(insn << 8) >> 6;
    return at + 8 + (uintptr_t)offset;
}

static void *function_trampoline(uintptr_t entry, size_t page) {
    uint32_t code[4];
    memcpy(code, (const void *)entry, 8);
    code[2] = 0xe51ff004;
    code[3] = (uint32_t)(entry + 8);
    return rx_code(code, sizeof code, page);
}

static void redirect_function(int feature, uintptr_t entry, const void *handler, size_t page) {
    uint32_t jump[] = {0xe51ff004, (uint32_t)(uintptr_t)handler};
    patch_bytes(feature, entry, jump, sizeof jump, page);
}

static uintptr_t librarian_track_vtable;
static void (*stock_hide_browser)(void *);
static void hide_browser_for_user_load(void *controller, const uint32_t *track) {
    static const char prefix[] = OA_SHADOW "/";
    int deck = ((const int *)controller)[0x68 / 4];
    if (deck >= 0 && deck < 4 && deck != four_deck_route[0] && deck != four_deck_route[1] &&
        track && track[0] == librarian_track_vtable) {
        const struct oa_string *path = (const void *)(track + 4);
        if (path->ptr && path->size >= (ssize_t)sizeof prefix) {
            size_t i = 0;
            while (i < sizeof prefix - 1 && path->ptr[i] == (uint16_t)prefix[i]) i++;
            if (i == sizeof prefix - 1) return;
        }
    }
    stock_hide_browser(controller);
}

AZ04_EXEMPT("Batch 3: peer shadow browse deferral awaiting AZ04 RE")
static void install_shadow_browse(uintptr_t base, size_t page) {
    if (!four_deck_pad_on) return;
    // Both native load notifications call hideBrowser(controller) after checking
    // hideBrowserOnTrackLoad. Leave every other side effect and caller alone.
    static const struct {
        const char *name;
        uint32_t vtable, hide;
        struct { uint32_t offset, call, track[2]; } sites[2];
    } builds[] = {
        {"5.4.0", 0x2cec548, 0x19c1dac, {
            {0xe24a9c, 0xeb2e74c1, {0xe5951000, 0xe5911010}}, // event = *r5; track = event->track
            {0xe27814, 0xeb2e6963, {0xe1a01007, 0xe320f000}}, // track = r7
        }},
    };
    for (unsigned b = 0; b < sizeof builds / sizeof *builds; b++) {
        if (strcmp(build->name, builds[b].name)) continue;
        for (unsigned i = 0; i < 2; i++) {
            const uint32_t *p = (const void *)(base + builds[b].sites[i].offset);
            if (p[0] != 0xe1a00004 || p[1] != builds[b].sites[i].call) return;
        }
        librarian_track_vtable = base + builds[b].vtable;
        stock_hide_browser = (void *)(base + builds[b].hide);
        for (unsigned i = 0; i < 2; i++) {
            uintptr_t site = base + builds[b].sites[i].offset;
            uint32_t code[] = {builds[b].sites[i].track[0], builds[b].sites[i].track[1], 0xe1a00004, // r0 = controller
                               0xe59fc004, 0xe12fff3c, 0xe59ff000,                                   // call helper; resume after BL
                               (uint32_t)(uintptr_t)hide_browser_for_user_load, (uint32_t)(site + 8)};
            redirect_function(HF_FOUR_DECK, site, rx_code(code, sizeof code, page), page);
        }
        return;
    }
}

static void (*tidal_track_decode)(void *, void *, uintptr_t, uintptr_t);

static void rekordbox_track_decode(void *json, void *track, uintptr_t r2, uintptr_t r3) {
    tidal_track_decode(json, track, r2, r3);
    char *t = track;
    double bpm;
    unsigned wheel;
    char mode;
    if (!sc_rekordbox_row_values(*(const char **)(t + 0x2bc), &bpm, &wheel, &mode)) return;
    // Same Streaming::Track fields as Beatport's native decoder (5.3.0 armhf).
    memcpy(t + 0x348, &bpm, sizeof bpm);
    if (wheel) {
        char *letter = *(char **)(t + 0x360);
        if (letter != t + 0x368) return; // freshly decoded key's std::string SSO
        *(unsigned *)(t + 0x354) = 5;
        t[0x358] = 1;
        *(unsigned *)(t + 0x35c) = wheel;
        letter[0] = mode;
        letter[1] = 0;
        *(unsigned *)(t + 0x364) = 1;
    }
}

AZ04_EXEMPT("Batch 2: rekordbox BPM/Key row hooks awaiting AZ04 RE")
A32_ONLY static void install_rekordbox_rows(uintptr_t base, size_t page) {
    static const struct { const char *name; uint32_t offset, prefix[4]; } sites[] = {
        {"5.4.0", 0x12a6a04, {0xe59f2d04, 0xe59f3d04, 0xe16d42f4, 0xe1cd81f0}},
    };
    for (unsigned i = 0; i < sizeof sites / sizeof *sites; i++) {
        if (strcmp(build->name, sites[i].name)) continue;
        uintptr_t entry = base + sites[i].offset;
        if (memcmp((const void *)entry, sites[i].prefix, sizeof sites[i].prefix)) return;
        // Leave the two PC-relative literal loads in place; pass their r2/r3 through
        // the wrapper. The displaced ARM prologue itself has no PC-relative words.
        tidal_track_decode = function_trampoline(entry + 8, page);
        if (tidal_track_decode) {
            redirect_function(HF_GATEWAY, entry + 8, rekordbox_track_decode, page);
            fprintf(stderr, "engine-ui-hook: rekordbox native row metadata enabled\n");
        }
        return;
    }
}

// Analysis for a streamed Pro DJ Link track. Engine analyses a streamed track unless its
// PerformanceData row already holds the analysis (a second load is not analysed again).
// Just before Engine reads that row, such a track's empty row gets the analysis
// stream-sync left for it, by an UPDATE on Engine's own connection and in its own
// transaction (sc_rbx_fill_track). Engine prepares the read with the id as a parameter and
// binds it at each read, so the fill runs when the id is bound to that statement
// (sqlite3_bind_int64; bind_int is "asr r3,r2,#31; b bind_int64"); a read with the id in the
// text is caught at prepare (sqlite3LockAndPrepare, which prepare_v2/v3 and prepare16 call).
// Any other statement costs a compare and nothing else. A drive's load goes to the stage fill
// (rekordbox_stage.h, feature rb-bridge): a rekordbox stick's row the bridge has staged data for.
typedef int (*sqlite_prepare_fn)(void *, const char *, int, unsigned, void *, void **, const char **);
typedef int (*sqlite_bind_int64_fn)(void *, int, long long);
typedef int (*sqlite_bind_text_fn)(void *, int, const char *, int, void (*)(void *));
static sqlite_prepare_fn rbx_prepare_original;
static sqlite_bind_int64_fn rbx_bind_original;
static sqlite_bind_text_fn rbx_bind_text_original;
static const char *(*rbx_statement_sql)(void *);
static void *(*rbx_statement_db)(void *);
static struct sc_rbx_sqlite rbx_sqlite;
static struct sc_stream_ov_sqlite stream_ov_sqlite;
static int rbx_bind_installed;
static int sc_rbs_enabled; // rb-bridge is on: a drive's load goes to the stage fill
static __thread int analysis_filling;
static int shadow_analysis_enabled;
static void shadow_fill(void *db, long long id);

static void rbx_fill(void *db, long long track, const char *sql, int n) {
    long long id = 0;
    analysis_filling = 1;
    const char *result = sql ? sc_rbx_fill(&rbx_sqlite, db, sql, n, &track, &id) : sc_rbx_fill_track(&rbx_sqlite, db, track, &id);
    analysis_filling = 0;
    if (result) fprintf(stderr, "engine-ui-hook: rekordbox analysis for track %lld (%lld): %s\n", track, id, result);
}

// Engine 5.4.0 reads the jog-wheel cover by AlbumArt id before the analysis row: a streamed
// track's staged cover goes in at that bind, so the very first load shows it.
static void rbx_fill_album_art(void *db, long long id) {
    analysis_filling = 1;
    int changed = sc_rbx_fill_album_art(&rbx_sqlite, db, id);
    analysis_filling = 0;
    if (changed > 0) fprintf(stderr, "engine-ui-hook: streaming cover for album art %lld applied\n", id);
}

static pthread_mutex_t stream_ov_log_mu = PTHREAD_MUTEX_INITIALIZER;
static struct {
    long long track;
    char db[256];
    char tag[32];
    time_t at;
} stream_ov_log_last;

// Suppresses duplicate non-swap lines from Engine's back-to-back PerformanceData
// binds during one load, plus immediate stream-ov-db-current after a swap.
static void stream_ov_db_log(const char *db_path, long long track, const char *tag, const char *audio_path) {
    const char *db_safe = db_path ? db_path : "";
    time_t now = time(NULL);
    int log_it = !strcmp(tag, "stream-ov-db-swap");
    pthread_mutex_lock(&stream_ov_log_mu);
    if (!log_it) {
        int same = stream_ov_log_last.track == track && !strcmp(stream_ov_log_last.db, db_safe) &&
                   now >= stream_ov_log_last.at && (now - stream_ov_log_last.at) < 5;
        int after_swap = same && !strcmp(tag, "stream-ov-db-current") &&
                         !strcmp(stream_ov_log_last.tag, "stream-ov-db-swap");
        int same_tag = same && !strcmp(stream_ov_log_last.tag, tag);
        log_it = !after_swap && !same_tag;
    }
    if (log_it) {
        stream_ov_log_last.track = track;
        snprintf(stream_ov_log_last.db, sizeof stream_ov_log_last.db, "%s", db_safe);
        snprintf(stream_ov_log_last.tag, sizeof stream_ov_log_last.tag, "%s", tag);
        stream_ov_log_last.at = now;
    }
    pthread_mutex_unlock(&stream_ov_log_mu);
    if (!log_it) return;
    char detail[PATH_MAX + 64];
    snprintf(detail, sizeof detail, "%s track=%lld db=%s",
             (audio_path && *audio_path) ? audio_path : "-", track, *db_safe ? db_safe : "-");
    oa_log(tag, detail, 0);
}

// Stage 3 stored-row fallback (armhf only: 5.3.0 / 5.3.0-sclive4). AZ04 uses Stage 2
// OfflineAnalyzer swap only and has no Engine bind hook wired to this helper.
static void stream_ov_fill(void *db, long long track) {
    if (!stream_ov_sqlite.db_config) return;
    char audio[PATH_MAX] = "";
    analysis_filling = 1;
    const char *result = sc_stream_ov_fill_track(&stream_ov_sqlite, db, track, audio, sizeof audio);
    analysis_filling = 0;
    if (!result) return;
    const char *db_path = stream_ov_sqlite.filename ? stream_ov_sqlite.filename(db, "main") : "";
    stream_ov_db_log(db_path, track, result, audio);
    if (!strcmp(result, "stream-ov-db-swap") || !strcmp(result, "stream-ov-db-err"))
        fprintf(stderr, "engine-ui-hook: stream overview for track %lld: %s\n", track, result);
}

static void rbs_fill(void *db, const char *main, long long track, int allow_ondemand) {
    analysis_filling = 1;
    const char *result = allow_ondemand ? sc_rbs_fill_perf(&rbx_sqlite, db, main, track)
                                        : sc_rbs_fill_track(&rbx_sqlite, db, main, track);
    analysis_filling = 0;
    if (result) fprintf(stderr, "engine-ui-hook: rekordbox stage for track %lld: %s\n", track, result);
}

static void rbs_fill_path(void *db, const char *main, const char *path, int n) {
    long long track = 0;
    analysis_filling = 1;
    const char *result = sc_rbs_fill_path(&rbx_sqlite, db, main, path, n, &track);
    analysis_filling = 0;
    if (result) fprintf(stderr, "engine-ui-hook: rekordbox stage for track %lld: %s\n", track, result);
}

static int rbx_prepare(void *db, const char *sql, int n, unsigned flags, void *old, void **stmt, const char **tail) {
    sc_rbb_bump_prep_epoch();
    if (!analysis_filling && sql) {
        int rem = n;
        const char *s = sc_sql_skip_ws_and_comments_n(sql, n, &rem);
        if (s && (rem < 0 || (size_t)rem > sizeof SC_RBX_ANALYSIS_SELECT - 1) &&
            sc_sql_istarts_with_n(s, rem, "SELECT", 6) &&
            (rem < 0 || rem > 6) &&
            (sc_sql_is_ws((unsigned char)s[6]) || s[6] == '/' || s[6] == '-'))
            rbx_fill(db, 0, s, rem);
    }
    return rbx_prepare_original(db, sql, n, flags, old, stmt, tail);
}

static int rbx_bind(void *stmt, int i, long long value) {
    int rc = rbx_bind_original(stmt, i, value);
    if (!rc && i == 1 && value > 0 && !analysis_filling && stmt) {
        const char *sql = rbx_statement_sql(stmt);
        const char *s = sc_sql_skip_ws_and_comments(sql);
        if (s && sc_sql_istarts_with_n(s, -1, "SELECT", 6) &&
            (sc_sql_is_ws((unsigned char)s[6]) || s[6] == '/' || s[6] == '-')) {
            const char *after = sc_sql_skip_ws_and_comments(s + 6);
            const int track_read = (after && sc_sql_istarts_with_n(after, -1, "t.", 2))
                                       ? sc_shadow_analysis_bound(s) : 0;
            const int perf_read = (!track_read && after && sc_sql_istarts_with_n(after, -1, "tr", 2))
                                      ? sc_rbx_analysis_bound(s) : 0;
            const int art_read = (!track_read && !perf_read && rbx_prepare_original && after &&
                                  sc_sql_istarts_with_n(after, -1, "GET_ALBUM_ART_SIZE", 18))
                                     ? sc_rbx_album_art_bound(s) : 0;
            if (art_read) rbx_fill_album_art(rbx_statement_db(stmt), value);
            if (track_read || perf_read) {
                const char *drive = sc_rbs_enabled ? sc_rbs_drive(&rbx_sqlite, rbx_statement_db(stmt)) : NULL;
                if (drive)
                    rbs_fill(rbx_statement_db(stmt), drive, value, 1);
                else if (rbx_prepare_original)
                    rbx_fill(rbx_statement_db(stmt), value, NULL, 0);
                if (rbx_prepare_original && perf_read)
                    stream_ov_fill(rbx_statement_db(stmt), value);
                if (shadow_analysis_enabled && track_read)
                    shadow_fill(rbx_statement_db(stmt), value);
            }
        }
    }
    return rc;
}

static int rbx_bind_text(void *stmt, int i, const char *text, int n, void (*dtor)(void *)) {
    if ((i == 1 || i == 2) && text && n && *text && !analysis_filling && stmt && sc_rbs_enabled) {
        const char *sql = rbx_statement_sql(stmt);
        const char *s = sc_sql_skip_ws_and_comments(sql);
        if (s && sc_sql_istarts_with_n(s, -1, "SELECT", 6) &&
            (sc_sql_is_ws((unsigned char)s[6]) || s[6] == '/' || s[6] == '-')) {
            const char *after = sc_sql_skip_ws_and_comments(s + 6);
            if (after && sc_sql_istarts_with_n(after, -1, "t.", 2)) {
                const int max_i = sc_rbs_path_bound(s);
                if (max_i && i <= max_i) {
                    void *db = rbx_statement_db(stmt);
                    const char *drive = db ? sc_rbs_drive(&rbx_sqlite, db) : NULL;
                    if (drive) rbs_fill_path(db, drive, text, n);
                }
            }
        }
    }
    return rbx_bind_text_original(stmt, i, text, n, dtor);
}

AZ04_EXEMPT("Batch 2: rekordbox analysis and armhf-only stream overview stored-row fallback awaiting AZ04 RE")
A32_ONLY static void install_rekordbox_analysis(uintptr_t base, size_t page) {
    const int gateway = hf_on(HF_GATEWAY);
    const int shadow = hf_on(HF_FOUR_DECK) && !strcmp(build->name, "5.4.0") && player_board();
    const int stage = hf_on(HF_RB_BRIDGE);
    if (!gateway && !shadow && !stage) return;
    // sqlite3LockAndPrepare, which sqlite3_prepare_v2 (api slot 116) calls with "bl" at +0x1c;
    // sqlite3_db_filename is slot 180 (close_v2 at 179 is "mov r1,#1; b sqlite3Close", as
    // close at 16 is "mov r1,#0; b" to the same; db_readonly at 181 returns flags & 1 or -1).
    // bind_int64 is slot 5, bind_int slot 4, bind_text slot 10, db_handle 49, sql 153
    // ("cmp r0,#0; ldrne r0,[r0,#n]; bx lr"), mutex_enter 131, mutex_leave 133,
    // db_config 163, and db_mutex 164.
    static const struct { const char *name; uint32_t lock, prepare_v2, close_v2, filename, bind_int64, bind_int, bind_text, db_handle, sql; } sites[] = {
        {"5.4.0", 0x1e85860, 0x1e85d74, 0x1e52234, 0x1de14d4, 0x1e102d0, 0x1e10368, 0x1e1017c, 0x1dca950, 0x1dca9e0},
        {"5.4.0-sclive4", 0x1ef4100, 0x1ef4614, 0x1ec0ad4, 0x1e4fd74, 0x1e7eb70, 0x1e7ec08, 0x1e7ea1c, 0x1e391f0, 0x1e39280},
    };
    static const struct { const char *name; uint32_t mutex_enter, mutex_leave, db_config, db_mutex; } ov_sites[] = {
        {"5.4.0", 0x1dc801c, 0x1dc803c, 0x1dd6b80, 0x1dcc340},
        {"5.4.0-sclive4", 0x1e368bc, 0x1e368dc, 0x1e45420, 0x1e3abe0},
    };
    static const uint32_t prologue[] = {0xe16d42f4, 0xe1cd60f8}; // strd r4,[sp,#-36]!; strd r6,[sp,#8]
    static const uint32_t bind_prologue[] = {0xe16d41f8, 0xe1a04001}; // strd r4,[sp,#-24]!; mov r4,r1
    static const uint32_t bind_text_prologue[] = {0xe52de004, 0xe24dd014}; // push {lr}; sub sp,sp,#20
    static const uint32_t db_handle[] = {0xe3500000, 0x15900000, 0xe12fff1e}, sql_text[] = {0xe3500000, 0x159000d0, 0xe12fff1e};
    static const uint32_t db_config_prologue[] = {0xe92d000e, 0xe59f21fc}; // push {r1,r2,r3}; ldr r2,[pc,#508]
    static const uint32_t db_mutex_body[] = {0xe590000c, 0xe12fff1e}; // ldr r0,[r0,#12]; bx lr
    static const uint32_t mutex_op_prefix[] = {0xe3500000, 0x0a000003}; // cmp r0,#0; beq +12
    const uint32_t *api = (const void *)(base + build->sqlite_api);
    for (unsigned i = 0; i < sizeof sites / sizeof *sites; i++) {
        if (strcmp(build->name, sites[i].name)) continue;
        const uintptr_t entry = base + sites[i].lock, bind = base + sites[i].bind_int64, bind_text = base + sites[i].bind_text;
        if (!sqlite_exec_original || memcmp((const void *)entry, prologue, sizeof prologue) || api[116] != base + sites[i].prepare_v2 ||
            api[179] != base + sites[i].close_v2 || api[180] != base + sites[i].filename || api[5] != bind || api[4] != base + sites[i].bind_int ||
            api[10] != bind_text || api[49] != base + sites[i].db_handle || api[153] != base + sites[i].sql) return;
        uint32_t bl = *(const uint32_t *)(uintptr_t)(api[116] + 0x1c);
        if ((bl & 0xff000000u) != 0xeb000000u || api[116] + 0x1c + 8 + (uint32_t)((int32_t)(bl << 8) >> 6) != entry) return;
        if (memcmp((const void *)bind, bind_prologue, sizeof bind_prologue) || *(const uint32_t *)(uintptr_t)api[4] != 0xe1a03fc2 ||
            arm_branch_target(api[4] + 4) != bind || memcmp((const void *)bind_text, bind_text_prologue, sizeof bind_text_prologue) ||
            memcmp((const void *)(uintptr_t)api[49], db_handle, sizeof db_handle) ||
            memcmp((const void *)(uintptr_t)api[153], sql_text, sizeof sql_text)) return;
        rbx_sqlite.exec = sqlite_exec_original;
        rbx_sqlite.filename = (const char *(*)(void *, const char *))(uintptr_t)api[180];
        rbx_sqlite.db_readonly = (int (*)(void *, const char *))(uintptr_t)api[181];
        memset(&stream_ov_sqlite, 0, sizeof stream_ov_sqlite);
        if (api[163] == base + ov_sites[i].db_config && api[164] == base + ov_sites[i].db_mutex &&
            api[131] == base + ov_sites[i].mutex_enter && api[133] == base + ov_sites[i].mutex_leave &&
            !memcmp((const void *)(uintptr_t)api[163], db_config_prologue, sizeof db_config_prologue) &&
            !memcmp((const void *)(uintptr_t)api[164], db_mutex_body, sizeof db_mutex_body) &&
            !memcmp((const void *)(uintptr_t)api[131], mutex_op_prefix, sizeof mutex_op_prefix) &&
            !memcmp((const void *)(uintptr_t)api[133], mutex_op_prefix, sizeof mutex_op_prefix)) {
            stream_ov_sqlite.exec = sqlite_exec_original;
            stream_ov_sqlite.filename = rbx_sqlite.filename;
            stream_ov_sqlite.db_readonly = rbx_sqlite.db_readonly;
            stream_ov_sqlite.db_config = (int (*)(void *, int, ...))(uintptr_t)api[163];
            stream_ov_sqlite.db_mutex = (void *(*)(void *))(uintptr_t)api[164];
            stream_ov_sqlite.mutex_enter = (void (*)(void *))(uintptr_t)api[131];
            stream_ov_sqlite.mutex_leave = (void (*)(void *))(uintptr_t)api[133];
        }
        rbx_statement_db = (void *(*)(void *))(uintptr_t)api[49];
        rbx_statement_sql = (const char *(*)(void *))(uintptr_t)api[153];
        rbx_bind_original = (sqlite_bind_int64_fn)function_trampoline(bind, page);
        if (!rbx_bind_original) return;
        sc_rbx_verbose = !access("/run/enginex-rbx-analysis-trace", F_OK); // debug: log why a read was left alone
        if (gateway) {
            rbx_prepare_original = (sqlite_prepare_fn)function_trampoline(entry, page);
            if (!rbx_prepare_original) return;
            sc_rbx_load_track_map();
            redirect_function(HF_GATEWAY, entry, rbx_prepare, page);
            redirect_function(HF_GATEWAY, bind, rbx_bind, page);
            __atomic_store_n(&sc_rbb_use_prep_epoch, 1, __ATOMIC_RELEASE);
            rbx_bind_installed = 1;
            fprintf(stderr, "engine-ui-hook: rekordbox analysis for streamed tracks enabled\n");
        }
        if (stage) {
            rbx_bind_text_original = (sqlite_bind_text_fn)function_trampoline(bind_text, page);
            if (!rbx_bind_text_original) return;
            if (!rbx_bind_installed) redirect_function(HF_RB_BRIDGE, bind, rbx_bind, page);
            redirect_function(HF_RB_BRIDGE, bind_text, rbx_bind_text, page);
            rbx_bind_installed = sc_rbs_enabled = 1;
            fprintf(stderr, "engine-ui-hook: rekordbox stage fill for drive tracks enabled\n");
        }
        return;
    }
}

static int (*shadow_step_original)(void *);
static long long (*shadow_last_insert)(void *);
static struct sc_shadow_sqlite shadow_sqlite;
static uintptr_t shadow_deck_load_return;
static uintptr_t shadow_queue_loaded_return;
static __thread int shadow_regrid_queued;
static unsigned (*shadow_analyze_original)(void *, const void *);

// #346: native 5.3.0-only AnalysisQueue bridge. No injected QML may touch
// /Client/Librarian/Analyzer/; instead stream-sync notifies this root-only
// Unix datagram socket after staging <copy>.perf.regrid, and the hook posts
// a custom QEvent onto AnalysisQueue's own Qt thread to invoke addTracks().
struct sc_qlist_i64 { void *d; const int64_t *ptr; int32_t size; };
static const char *shadow_regrid_sock_path = SHADOW_REGRID_SOCK_PATH;
static pthread_mutex_t shadow_regrid_mu = PTHREAD_MUTEX_INITIALIZER;
static void *shadow_analysis_queue;
static int64_t shadow_regrid_ids[16];
static int shadow_regrid_count;
static int shadow_regrid_posted;
static int shadow_regrid_event_type;
static void (*shadow_queue_add_tracks)(void *, const struct sc_qlist_i64 *, int);
static const void *(*shadow_queue_meta_original)(void *);
static void *(*shadow_queue_dtor_d1_original)(void *);
static void *(*shadow_queue_dtor_d0_original)(void *);
static int (*shadow_queue_event_original)(void *, void *);
static void (*shadow_queue_connect_original)(void *, const void *);
static void (*shadow_post_event)(void *, void *, int);
static void (*shadow_qevent_ctor)(void *, int);
static void (*shadow_qevent_dtor)(void *);
static int (*shadow_qevent_reg)(int);
static void *(*shadow_op_new)(size_t);
static void *shadow_qobj_event_sym;
static void *shadow_qobj_connect_sym;
static int shadow_aq_vtable_installed;
static int shadow_loaded_slot_installed;
static int shadow_analyze_installed;
static int stream_ov_on_overview_installed;
static void (*stream_ov_on_overview_original)(void *, const void *);
static int stream_ov_wov_metacall_installed;
static void (*stream_ov_wov_metacall_original)(void *, int, int, void **);
static int stream_ov_ltd_dtor_installed;
static void *(*stream_ov_ltd_dtor_d1_original)(void *);
static void *(*stream_ov_ltd_dtor_d0_original)(void *);
static int sc_rgb_waveform(void);
static unsigned shadow_analyze(void *obj, const void *prefs);
static unsigned shadow_loaded_on_deck(void *obj);

#define STREAM_OV_RESET_CAP 8
static struct {
    const void *obj;
    int64_t track_id;
} stream_ov_reset_ring[STREAM_OV_RESET_CAP];
static unsigned stream_ov_reset_next;

#define STREAM_OV_ID_CAP 16
static struct {
    char path[512];
    int64_t track_id;
    void *live_obj;
} stream_ov_id_ring[STREAM_OV_ID_CAP];
static unsigned stream_ov_id_next;

static int64_t stream_ov_read_tid(const unsigned char *track) {
    if (!track) return 0;
    int64_t tid = 0;
    memcpy(&tid, track + 0x418, sizeof tid);
    return tid;
}

static void stream_ov_ltd_forget(const void *obj) {
    if (!obj) return;
    pthread_mutex_lock(&shadow_regrid_mu);
    for (unsigned i = 0; i < STREAM_OV_RESET_CAP; i++) {
        if (stream_ov_reset_ring[i].obj == obj) {
            stream_ov_reset_ring[i].obj = NULL;
            stream_ov_reset_ring[i].track_id = 0;
        }
    }
    for (unsigned i = 0; i < STREAM_OV_ID_CAP; i++) {
        if (stream_ov_id_ring[i].live_obj == obj) stream_ov_id_ring[i].live_obj = NULL;
    }
    pthread_mutex_unlock(&shadow_regrid_mu);
}

static void *stream_ov_ltd_dtor_d1(void *self) {
    stream_ov_ltd_forget(self);
    return stream_ov_ltd_dtor_d1_original(self);
}

static void *stream_ov_ltd_dtor_d0(void *self) {
    stream_ov_ltd_forget(self);
    return stream_ov_ltd_dtor_d0_original(self);
}

static void stream_ov_mark_reset(const void *obj) {
    if (!obj) return;
    const unsigned char *self = obj;
    const unsigned char *track = *(const unsigned char *const *)(self + 0x48);
    int64_t tid = stream_ov_read_tid(track);
    pthread_mutex_lock(&shadow_regrid_mu);
    for (unsigned i = 0; i < STREAM_OV_RESET_CAP; i++) {
        if (stream_ov_reset_ring[i].obj == obj) {
            stream_ov_reset_ring[i].track_id = tid;
            pthread_mutex_unlock(&shadow_regrid_mu);
            return;
        }
    }
    unsigned slot = stream_ov_reset_next++ % STREAM_OV_RESET_CAP;
    stream_ov_reset_ring[slot].obj = obj;
    stream_ov_reset_ring[slot].track_id = tid;
    pthread_mutex_unlock(&shadow_regrid_mu);
}

static int stream_ov_consume_reset(const void *obj) {
    if (!obj) return 0;
    const unsigned char *self = obj;
    const unsigned char *track = *(const unsigned char *const *)(self + 0x48);
    int64_t tid = stream_ov_read_tid(track);
    int hit = 0;
    pthread_mutex_lock(&shadow_regrid_mu);
    for (unsigned i = 0; i < STREAM_OV_RESET_CAP; i++) {
        if (stream_ov_reset_ring[i].obj == obj && stream_ov_reset_ring[i].track_id == tid) {
            stream_ov_reset_ring[i].obj = NULL;
            stream_ov_reset_ring[i].track_id = 0;
            hit = 1;
            break;
        }
    }
    pthread_mutex_unlock(&shadow_regrid_mu);
    return hit;
}

static unsigned stream_ov_lookup_live_objs(int64_t tid, const void *exclude, void **out, unsigned cap) {
    unsigned n = 0;
    if (tid <= 0 || !out || !cap) return 0;
    pthread_mutex_lock(&shadow_regrid_mu);
    for (unsigned i = 0; i < STREAM_OV_ID_CAP && n < cap; i++) {
        void *cand = stream_ov_id_ring[i].live_obj;
        if (stream_ov_id_ring[i].track_id != tid || !cand || cand == exclude) continue;
        int dup = 0;
        for (unsigned j = 0; j < n; j++) {
            if (out[j] == cand) { dup = 1; break; }
        }
        if (!dup) out[n++] = cand;
    }
    pthread_mutex_unlock(&shadow_regrid_mu);
    return n;
}

static void stream_ov_reset_vec(void *obj) {
    unsigned char *ov = (unsigned char *)obj + 0x80;
    uintptr_t *vec = (uintptr_t *)(ov + 0x10);
    if (vec[0] && vec[1] > vec[0]) vec[1] = vec[0];
    memset(ov + 0x1c, 0, 3);
}

static int stream_ov_has_bins(const void *obj) {
    const unsigned char *ov = (const unsigned char *)obj + 0x80;
    const uintptr_t *vec = (const uintptr_t *)(ov + 0x10);
    return vec[0] && vec[1] > vec[0];
}

static int stream_ov_is_download_obj(const void *obj) {
    if (!obj) return 0;
    const unsigned char *self = obj;
    const struct oa_string *path = (const void *)(self + 0x10);
    if (!path->ptr || path->size <= 0 || path->size >= 512) return 0;
    char text[512];
    int supported = 0;
    if (!utf16_to_utf8(path->ptr, path->size, text, sizeof text)) return 0;
    return sc_stream_ov_match_download(text, NULL, 0, &supported) && supported;
}

// Engine's OverviewWaveformData::append (0xc3b304 on 5.3.0, 0xc44ad4 on 5.3.0-sclive4,
// called from LibrarianTrackData::onNewOverviewWaveChunk on EMain) refuses to overwrite
// bins already present at self+0x80. Reset the vector end pointer before append in two
// cases, both on EMain with zero per-frame cost:
//  1. Stage 2b replay (armed by shadow_loaded_on_deck): reset the replay object (for
//     Engine's DB save) and forward to any live loaded deck LibrarianTrackData sharing
//     that track ID so signal 15 refreshes the deck in place.
//  2. Stage 2 end-of-analysis swap: progressive stock chunks already populated self+0x80
//     during analysis, and oa_activate_stream_ov emits a full 3099-byte peak overview
//     right before OA_DONE when a sidecar exists.
static void stream_ov_on_overview(void *obj, const void *qba) {
    void *live_objs[4];
    unsigned n_live = 0;
    int64_t replay_tid = 0;
    if (obj && qba && (stream_ov_replay_enabled || stream_ov_swap_enabled)) {
        const struct oa_bytes *b = (const struct oa_bytes *)qba;
        if (b->size == (ssize_t)SC_STREAM_OV_RAW_LEN && b->ptr) {
            int armed_replay = stream_ov_replay_enabled && stream_ov_consume_reset(obj);
            int stage2_swap = !armed_replay && stream_ov_swap_enabled && !sc_rgb_waveform() &&
                              stream_ov_has_bins(obj) &&
                              sc_ov_be64((const unsigned char *)b->ptr) == SC_STREAM_OV_BINS &&
                              sc_ov_be64((const unsigned char *)b->ptr + 8) == SC_STREAM_OV_BINS &&
                              stream_ov_is_download_obj(obj);
            if (armed_replay || stage2_swap) {
                stream_ov_reset_vec(obj);
                if (stream_ov_replay_enabled) {
                    const unsigned char *self = obj;
                    const unsigned char *track = *(const unsigned char *const *)(self + 0x48);
                    replay_tid = stream_ov_read_tid(track);
                    if (replay_tid > 0) n_live = stream_ov_lookup_live_objs(replay_tid, obj, live_objs, 4);
                }
            }
        }
    }
    stream_ov_on_overview_original(obj, qba);
    if (n_live && !sc_rgb_waveform()) {
        static const unsigned char z12[12] = {0};
        const unsigned char *src = obj;
        int have_peaks = memcmp(src + 0x130, z12, sizeof z12) != 0;
        for (unsigned i = 0; i < n_live; i++) {
            unsigned char *dst = live_objs[i];
            const unsigned char *dtrack = *(const unsigned char *const *)(dst + 0x48);
            if (!dst[0xc8] || stream_ov_read_tid(dtrack) != replay_tid) continue;
            if (have_peaks) memcpy(dst + 0x130, src + 0x130, sizeof z12);
            stream_ov_reset_vec(dst);
            stream_ov_on_overview_original(dst, qba);
        }
    }
}

// Stock WaveformOverviewItem::setTrackData connects detectionFinished(double) to
// disconnectFromTrackData(double) (slot 11), detaching overviewWaveUpdated as soon as Engine's
// first analysis finishes; and updatePaintNode only clears its 1024-bin texture cache
// (this+0xac) when m_trackChanged (this+0x14) is set. Keep the connection alive across Stage 2b
// replay (setTrackData and ~QObject still disconnect on track change/unload/destroy) and force
// a full texture re-upload when rmsDataUpdate (slot 12) fires after 1024 bins were already
// uploaded (covering both Stage 2 end-of-analysis swap and Stage 2b live replay).
// Zero per-frame cost: runs only on Qt metaobject signal/slot dispatch on EMain.
static void stream_ov_wov_metacall(void *obj, int call, int id, void **args) {
    if (obj && call == 0 && (stream_ov_replay_enabled || stream_ov_swap_enabled) && !sc_rgb_waveform()) {
        if (id == 11 && stream_ov_replay_enabled) return;
        if (id == 12) {
            unsigned char *item = obj;
            uint32_t uploaded = 0;
            memcpy(&uploaded, item + 0xac, sizeof uploaded);
            if (uploaded >= SC_STREAM_OV_BINS) {
                item[0x14] = 1;
                fprintf(stderr, "engine-ui-hook: stream overview refreshed live deck item\n");
            }
        }
    }
    stream_ov_wov_metacall_original(obj, call, id, args);
}

static void stream_ov_capture_track_id(void *obj) {
    if (!stream_ov_replay_enabled || !obj) return;
    const unsigned char *self = obj;
    const unsigned char *track = *(const unsigned char *const *)(self + 0x48);
    const struct oa_string *path = (const void *)(self + 0x10);
    if (!track || !path->ptr || path->size <= 0 || path->size >= 512) return;
    char text[512], canon[512];
    int supported = 0;
    if (!utf16_to_utf8(path->ptr, path->size, text, sizeof text)) return;
    if (!sc_stream_ov_match_download(text, canon, sizeof canon, &supported) || !supported) return;
    int64_t tid = stream_ov_read_tid(track);
    if (tid <= 0) return;
    void *live = self[0xc8] ? obj : NULL;
    pthread_mutex_lock(&shadow_regrid_mu);
    for (unsigned i = 0; i < STREAM_OV_ID_CAP; i++) {
        if (!strcmp(stream_ov_id_ring[i].path, canon) &&
            (!live || !stream_ov_id_ring[i].live_obj || stream_ov_id_ring[i].live_obj == live)) {
            stream_ov_id_ring[i].track_id = tid;
            if (live) stream_ov_id_ring[i].live_obj = live;
            pthread_mutex_unlock(&shadow_regrid_mu);
            return;
        }
    }
    unsigned slot = stream_ov_id_next++ % STREAM_OV_ID_CAP;
    snprintf(stream_ov_id_ring[slot].path, sizeof stream_ov_id_ring[slot].path, "%s", canon);
    stream_ov_id_ring[slot].track_id = tid;
    stream_ov_id_ring[slot].live_obj = live;
    pthread_mutex_unlock(&shadow_regrid_mu);
}

static int64_t stream_ov_lookup_track_id(const char *canon, int64_t fallback) {
    int64_t found = fallback;
    pthread_mutex_lock(&shadow_regrid_mu);
    for (unsigned i = 0; i < STREAM_OV_ID_CAP; i++) {
        if (stream_ov_id_ring[i].track_id > 0 && !strcmp(stream_ov_id_ring[i].path, canon)) {
            found = stream_ov_id_ring[i].track_id;
            break;
        }
    }
    pthread_mutex_unlock(&shadow_regrid_mu);
    return found;
}

static void shadow_analysis_queue_capture(void *self) {
    if (!self || __atomic_load_n(&shadow_analysis_queue, __ATOMIC_ACQUIRE) == self) return;
    pthread_mutex_lock(&shadow_regrid_mu);
    if (!shadow_analysis_queue) {
        __atomic_store_n(&shadow_analysis_queue, self, __ATOMIC_RELEASE);
        fprintf(stderr, "engine-ui-hook: shadow regrid captured AnalysisQueue\n");
    }
    pthread_mutex_unlock(&shadow_regrid_mu);
}

static void shadow_analysis_queue_clear(void *self) {
    pthread_mutex_lock(&shadow_regrid_mu);
    if (shadow_analysis_queue == self) {
        __atomic_store_n(&shadow_analysis_queue, NULL, __ATOMIC_RELEASE);
        shadow_regrid_count = 0;
        shadow_regrid_posted = 0;
    }
    pthread_mutex_unlock(&shadow_regrid_mu);
}

static const void *shadow_analysis_queue_meta(void *self) {
    shadow_analysis_queue_capture(self);
    return shadow_queue_meta_original(self);
}

static void shadow_analysis_queue_connect(void *self, const void *sig) {
    shadow_analysis_queue_capture(self);
    shadow_queue_connect_original(self, sig);
}

static void *shadow_analysis_queue_dtor_d1(void *self) {
    shadow_analysis_queue_clear(self);
    return shadow_queue_dtor_d1_original(self);
}

static void *shadow_analysis_queue_dtor_d0(void *self) {
    shadow_analysis_queue_clear(self);
    return shadow_queue_dtor_d0_original(self);
}

static int shadow_analysis_queue_event(void *self, void *ev) {
    shadow_analysis_queue_capture(self);
    if (ev && shadow_regrid_event_type > 0) {
        uint16_t ev_type = 0;
        memcpy(&ev_type, (const unsigned char *)ev + 4, sizeof ev_type);
        if (ev_type == (uint16_t)shadow_regrid_event_type) {
            int64_t ids[16];
            int n = 0;
            pthread_mutex_lock(&shadow_regrid_mu);
            n = shadow_regrid_count;
            if (n > 16) n = 16;
            if (n > 0) memcpy(ids, shadow_regrid_ids, (size_t)n * sizeof ids[0]);
            shadow_regrid_count = 0;
            shadow_regrid_posted = 0;
            pthread_mutex_unlock(&shadow_regrid_mu);
            if (n > 0 && shadow_queue_add_tracks) {
                struct sc_qlist_i64 list = {NULL, ids, (int32_t)n};
                shadow_queue_add_tracks(self, &list, 0);
            }
            return 1;
        }
    }
    return shadow_queue_event_original(self, ev);
}

__attribute__((unused)) static int shadow_regrid_handle_dgram(const char *buf, size_t len) {
    if ((!shadow_regrid_enabled && !stream_ov_replay_enabled) || !shadow_queue_add_tracks || !shadow_post_event ||
        !shadow_qevent_ctor || !shadow_op_new || shadow_regrid_event_type <= 0) return 0;
    long long track_id = 0;
    char path[PATH_MAX];
    if (shadow_regrid_enabled && sc_shadow_regrid_parse(buf, len, &track_id, path, sizeof path)) {
        if (!sc_shadow_regrid_ready(path)) return 0;
    } else if (stream_ov_replay_enabled && !sc_rgb_waveform() &&
               sc_stream_ov_replay_parse(buf, len, &track_id, path, sizeof path)) {
        if (!sc_stream_ov_replay_ready(path)) return 0;
        track_id = (long long)stream_ov_lookup_track_id(path, (int64_t)track_id);
    } else {
        return 0;
    }
    int queued = 0;
    pthread_mutex_lock(&shadow_regrid_mu);
    void *q = shadow_analysis_queue;
    if (q) {
        int dup = 0;
        for (int i = 0; i < shadow_regrid_count; i++) {
            if (shadow_regrid_ids[i] == (int64_t)track_id) { dup = 1; break; }
        }
        if (!dup && shadow_regrid_count < 16) shadow_regrid_ids[shadow_regrid_count++] = (int64_t)track_id;
        if (!shadow_regrid_posted) {
            void *ev = shadow_op_new(32);
            if (ev) {
                memset(ev, 0, 32);
                shadow_qevent_ctor(ev, shadow_regrid_event_type);
                shadow_regrid_posted = 1;
                shadow_post_event(q, ev, 0);
                queued = 1;
            }
        } else {
            queued = 1;
        }
    }
    pthread_mutex_unlock(&shadow_regrid_mu);
    return queued;
}

#ifndef ENGINE_UI_HOOK_TEST
static void *shadow_regrid_listener(void *arg) {
    (void)arg;
    prctl(PR_SET_NAME, "sc-sh-regrid", 0, 0, 0);
    char buf[768];
    for (;;) {
        ssize_t n = recv(shadow_regrid_sock_fd, buf, sizeof buf, 0);
        if (n > 0) {
            shadow_regrid_handle_dgram(buf, (size_t)n);
        } else if (n < 0 && errno != EINTR) {
            break;
        }
    }
    return NULL;
}
#endif

static int bind_shadow_regrid_sock(const char *path) {
    if (!path || !*path) return -1;
    struct sockaddr_un addr;
    memset(&addr, 0, sizeof addr);
    if (strlen(path) >= sizeof addr.sun_path) return -1;
    char dir[sizeof addr.sun_path];
    strncpy(dir, path, sizeof dir - 1);
    dir[sizeof dir - 1] = '\0';
    char *slash = strrchr(dir, '/');
    if (slash && slash != dir) {
        *slash = '\0';
        mkdir(dir, 0755);
    }
    int fd = socket(AF_UNIX, SOCK_DGRAM | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    addr.sun_family = AF_UNIX;
    strcpy(addr.sun_path, path);
    unlink(path);
    mode_t old_mask = umask(0177);
    int rc = bind(fd, (struct sockaddr *)&addr, sizeof addr);
    umask(old_mask);
    if (rc || chmod(path, 0600)) {
        close(fd);
        unlink(path);
        return -1;
    }
    return fd;
}

struct shadow_gen1_sites {
    const char *name;
    uint32_t add_tracks;
    uint32_t aq_meta_slot, aq_meta_fn, aq_d1_slot, aq_d1_fn, aq_d0_slot, aq_d0_fn;
    uint32_t aq_ev_slot, aq_ev_plt, aq_conn_slot, aq_conn_plt;
    uint32_t queue_loaded_call, loaded_slot, loaded_fn;
    uint32_t ltd_d1_slot, ltd_d1_fn, ltd_d0_slot, ltd_d0_fn;
    uint32_t analyze_fn, step_fn, last_insert_fn, load_call;
    uint32_t load_analysis[4];
};
static const struct shadow_gen1_sites *shadow_gen1_for(const char *name) {
    static const struct shadow_gen1_sites table[] = {
        {"5.4.0", 0xb568a4,
         0x2cdb3d4, 0x9737a8, 0x2cdb3e0, 0x97cfac, 0x2cdb3e4, 0x97d290,
         0x2cdb3e8, 0x16c84c, 0x2cdb3fc, 0x16c888,
         0xb652d0, 0x2cec620, 0xefdfcc,
         0x2cec554, 0xf1fa88, 0x2cec558, 0xf20088,
         0xf15130, 0x1ea0638, 0x1dcc348, 0xe268c0,
         {0xebffbd5f, 0xe1a01005, 0xe1a00007, 0xe12fff36}},
    };
    for (unsigned i = 0; i < sizeof table / sizeof *table; i++)
        if (!strcmp(name, table[i].name)) return &table[i];
    return NULL;
}

AZ04_EXEMPT("Batch 3: shadow live regrid awaiting AZ04 RE")
A32_ONLY static int install_shadow_regrid(uintptr_t base, size_t page) {
    // Strictly Gen-1 5.3.0 / 5.4.0 (exact BuildID) with both shadow and OA replay enabled.
    const struct shadow_gen1_sites *sg = shadow_gen1_for(build->name);
    if (!sg || !player_board() || !hf_on(HF_FOUR_DECK) || !hf_on(HF_RB_BRIDGE)) return 0;
    const uintptr_t add_tracks = base + sg->add_tracks;
    const uint32_t add_prefix[] = {0xe16d42f4, 0xe1cd81f0};
    if (memcmp((const void *)add_tracks, add_prefix, sizeof add_prefix)) return 0;
    if (!shadow_post_event) shadow_post_event = dlsym(RTLD_DEFAULT, "_ZN16QCoreApplication9postEventEP7QObjectP6QEventi");
    if (!shadow_qevent_ctor) shadow_qevent_ctor = dlsym(RTLD_DEFAULT, "_ZN6QEventC1ENS_4TypeE");
    if (!shadow_qevent_ctor) shadow_qevent_ctor = dlsym(RTLD_DEFAULT, "_ZN6QEventC2ENS_4TypeE");
    if (!shadow_qevent_dtor) shadow_qevent_dtor = dlsym(RTLD_DEFAULT, "_ZN6QEventD1Ev");
    if (!shadow_qevent_dtor) shadow_qevent_dtor = dlsym(RTLD_DEFAULT, "_ZN6QEventD2Ev");
    if (!shadow_qevent_reg) shadow_qevent_reg = dlsym(RTLD_DEFAULT, "_ZN6QEvent17registerEventTypeEi");
    if (!shadow_op_new) shadow_op_new = dlsym(RTLD_DEFAULT, "_Znwj");
    if (!shadow_qobj_event_sym) shadow_qobj_event_sym = dlsym(RTLD_DEFAULT, "_ZN7QObject5eventEP6QEvent");
    if (!shadow_qobj_connect_sym) shadow_qobj_connect_sym = dlsym(RTLD_DEFAULT, "_ZN7QObject13connectNotifyERK11QMetaMethod");
    if (!shadow_post_event || !shadow_qevent_ctor || !shadow_qevent_dtor || !shadow_qevent_reg ||
        !shadow_op_new || !shadow_qobj_event_sym || !shadow_qobj_connect_sym) return 0;
    uintptr_t *meta_slot = (uintptr_t *)(base + sg->aq_meta_slot);
    uintptr_t *dtor_d1_slot = (uintptr_t *)(base + sg->aq_d1_slot);
    uintptr_t *dtor_d0_slot = (uintptr_t *)(base + sg->aq_d0_slot);
    uintptr_t *event_slot = (uintptr_t *)(base + sg->aq_ev_slot);
    uintptr_t *connect_slot = (uintptr_t *)(base + sg->aq_conn_slot);
    if (*meta_slot != base + sg->aq_meta_fn ||
        *dtor_d1_slot != base + sg->aq_d1_fn ||
        *dtor_d0_slot != base + sg->aq_d0_fn ||
        (*event_slot != (uintptr_t)shadow_qobj_event_sym && *event_slot != base + sg->aq_ev_plt) ||
        (*connect_slot != (uintptr_t)shadow_qobj_connect_sym && *connect_slot != base + sg->aq_conn_plt)) return 0;
    int ev_type = shadow_qevent_reg(-1);
    if (ev_type < 1000 || ev_type > 65535) return 0;
    // Runtime Qt6 QEvent ABI self-check: verify QEvent::t sits at +4 and fits within 32 bytes.
    unsigned char probe[64];
    memset(probe, 0, sizeof probe);
    shadow_qevent_ctor(probe, ev_type);
    uint16_t probe_t = 0;
    memcpy(&probe_t, probe + 4, sizeof probe_t);
    shadow_qevent_dtor(probe);
    for (size_t i = 32; i < sizeof probe; i++) {
        if (probe[i]) return 0;
    }
    if (probe_t != (uint16_t)ev_type) return 0;
    int fd = -1;
    if (shadow_regrid_sock_path && *shadow_regrid_sock_path) {
        fd = bind_shadow_regrid_sock(shadow_regrid_sock_path);
        if (fd < 0) return 0;
    }
    shadow_queue_add_tracks = (void (*)(void *, const struct sc_qlist_i64 *, int))add_tracks;
    shadow_queue_meta_original = (const void *(*)(void *))*meta_slot;
    shadow_queue_dtor_d1_original = (void *(*)(void *))*dtor_d1_slot;
    shadow_queue_dtor_d0_original = (void *(*)(void *))*dtor_d0_slot;
    shadow_queue_event_original = (int (*)(void *, void *))*event_slot;
    shadow_queue_connect_original = (void (*)(void *, const void *))*connect_slot;
    shadow_regrid_event_type = ev_type;
    shadow_regrid_sock_fd = fd;
    patch_pointer(HF_FOUR_DECK, meta_slot, (uintptr_t)shadow_analysis_queue_meta, page);
    patch_pointer(HF_FOUR_DECK, dtor_d1_slot, (uintptr_t)shadow_analysis_queue_dtor_d1, page);
    patch_pointer(HF_FOUR_DECK, dtor_d0_slot, (uintptr_t)shadow_analysis_queue_dtor_d0, page);
    patch_pointer(HF_FOUR_DECK, event_slot, (uintptr_t)shadow_analysis_queue_event, page);
    patch_pointer(HF_FOUR_DECK, connect_slot, (uintptr_t)shadow_analysis_queue_connect, page);
    shadow_aq_vtable_installed = 1;
    shadow_regrid_enabled = 1;
    fprintf(stderr, "engine-ui-hook: shadow regrid native queue enabled (%s)\n",
            shadow_regrid_sock_path ? shadow_regrid_sock_path : "none");
    return 1;
}

static int stream_ov_attach_swap_hooks(uintptr_t base, size_t page) {
    uintptr_t ov_fn = 0, wov_mc_slot_off = 0, wov_mc_fn = 0;
    uint32_t ov_append_bl = 0;
    if (!strcmp(build->name, "5.4.0")) {
        ov_fn = base + 0xf10200;
        ov_append_bl = 0xebf806a8u;
        wov_mc_slot_off = 0x2cb8980;
        wov_mc_fn = base + 0xa2d72c;
    } else if (!strcmp(build->name, "5.4.0-sclive4")) {
        ov_fn = base + 0xf20fe8;
        ov_append_bl = 0xebf7df3cu;
        wov_mc_slot_off = 0x2d3a2d4;
        wov_mc_fn = base + 0xa2a2c4;
    } else {
        return 0;
    }
    if (!stream_ov_on_overview_installed) {
        const uint32_t ov_prefix[] = {0xe59f2098u, 0xe59f3098u};
        if (memcmp((const void *)ov_fn, ov_prefix, sizeof ov_prefix) ||
            *(const uint32_t *)(ov_fn + 0x28) != 0xe2800080u ||
            *(const uint32_t *)(ov_fn + 0x3c) != ov_append_bl)
            return 0;
        const uint32_t ov_stub[] = {
            0xe59f2008u, 0xe59f3008u, 0xe51ff004u,
            (uint32_t)(ov_fn + 8),
            *(const uint32_t *)(ov_fn + 8 + 0x98),
            *(const uint32_t *)(ov_fn + 12 + 0x98),
        };
        stream_ov_on_overview_original = rx_code(ov_stub, sizeof ov_stub, page);
        if (!stream_ov_on_overview_original) return 0;
        redirect_function(HF_GATEWAY, ov_fn, stream_ov_on_overview, page);
        stream_ov_on_overview_installed = 1;
    }
    if (!stream_ov_wov_metacall_installed) {
        uintptr_t *wov_mc_slot = (uintptr_t *)(base + wov_mc_slot_off);
        const uint32_t *wp = (const uint32_t *)wov_mc_fn;
        if (*wov_mc_slot != wov_mc_fn ||
            (wp[0] & 0xfffff000u) != 0xe59fc000u || wp[1] != 0xe16d41f4u ||
            *(const uint32_t *)(wov_mc_fn + 0xe8) != 0xea0001d1u ||
            *(const uint32_t *)(wov_mc_fn + 0xec) != 0xea0001ccu)
            return 0;
        // Redirect qt_static_metacall itself (not only QMetaObject::d.static_metacall) because
        // QML subclasses (WaveformOverviewItem_QML_*) dispatch via qt_metacall -> bl wov_mc_fn.
        const uint32_t wov_stub[] = {
            0xe59fc008u, wp[1], 0xe51ff004u,
            (uint32_t)(wov_mc_fn + 8),
            *(const uint32_t *)(wov_mc_fn + 8 + (wp[0] & 0xfffu)),
        };
        stream_ov_wov_metacall_original = rx_code(wov_stub, sizeof wov_stub, page);
        if (!stream_ov_wov_metacall_original) return 0;
        redirect_function(HF_GATEWAY, wov_mc_fn, stream_ov_wov_metacall, page);
        stream_ov_wov_metacall_installed = 1;
    }
    stream_ov_swap_enabled = 1;
    return 1;
}

AZ04_EXEMPT("Batch 3: streamed overview live replay awaiting AZ04 RE")
A32_ONLY static int install_stream_ov_replay(uintptr_t base, size_t page) {
    if (!hf_on(HF_GATEWAY)) return 0;
    if (!strcmp(build->name, "5.4.0-sclive4")) {
        if (stream_ov_attach_swap_hooks(base, page))
            fprintf(stderr, "engine-ui-hook: stream overview progressive swap enabled\n");
        return 0;
    }
    const struct shadow_gen1_sites *sg = shadow_gen1_for(build->name);
    if (!sg) return 0;
    if (!shadow_loaded_slot_installed) {
        const uintptr_t queue_loaded_call = base + sg->queue_loaded_call;
        const uint32_t queue_loaded_code[] = {0xe59330d8, 0xe12fff33};
        uintptr_t *loaded_slot = (uintptr_t *)(base + sg->loaded_slot);
        if (memcmp((const void *)queue_loaded_call, queue_loaded_code, sizeof queue_loaded_code) ||
            *loaded_slot != base + sg->loaded_fn) return 0;
        shadow_queue_loaded_return = queue_loaded_call + sizeof queue_loaded_code;
        patch_pointer(HF_GATEWAY, loaded_slot, (uintptr_t)shadow_loaded_on_deck, page);
        shadow_loaded_slot_installed = 1;
    }
    if (!shadow_aq_vtable_installed) {
        const uintptr_t add_tracks = base + sg->add_tracks;
        const uint32_t add_prefix[] = {0xe16d42f4, 0xe1cd81f0};
        if (memcmp((const void *)add_tracks, add_prefix, sizeof add_prefix)) return 0;
        if (!shadow_post_event) shadow_post_event = dlsym(RTLD_DEFAULT, "_ZN16QCoreApplication9postEventEP7QObjectP6QEventi");
        if (!shadow_qevent_ctor) shadow_qevent_ctor = dlsym(RTLD_DEFAULT, "_ZN6QEventC1ENS_4TypeE");
        if (!shadow_qevent_ctor) shadow_qevent_ctor = dlsym(RTLD_DEFAULT, "_ZN6QEventC2ENS_4TypeE");
        if (!shadow_qevent_dtor) shadow_qevent_dtor = dlsym(RTLD_DEFAULT, "_ZN6QEventD1Ev");
        if (!shadow_qevent_dtor) shadow_qevent_dtor = dlsym(RTLD_DEFAULT, "_ZN6QEventD2Ev");
        if (!shadow_qevent_reg) shadow_qevent_reg = dlsym(RTLD_DEFAULT, "_ZN6QEvent17registerEventTypeEi");
        if (!shadow_op_new) shadow_op_new = dlsym(RTLD_DEFAULT, "_Znwj");
        if (!shadow_qobj_event_sym) shadow_qobj_event_sym = dlsym(RTLD_DEFAULT, "_ZN7QObject5eventEP6QEvent");
        if (!shadow_qobj_connect_sym) shadow_qobj_connect_sym = dlsym(RTLD_DEFAULT, "_ZN7QObject13connectNotifyERK11QMetaMethod");
        if (!shadow_post_event || !shadow_qevent_ctor || !shadow_qevent_dtor || !shadow_qevent_reg ||
            !shadow_op_new || !shadow_qobj_event_sym || !shadow_qobj_connect_sym) return 0;
        uintptr_t *meta_slot = (uintptr_t *)(base + sg->aq_meta_slot);
        uintptr_t *dtor_d1_slot = (uintptr_t *)(base + sg->aq_d1_slot);
        uintptr_t *dtor_d0_slot = (uintptr_t *)(base + sg->aq_d0_slot);
        uintptr_t *event_slot = (uintptr_t *)(base + sg->aq_ev_slot);
        uintptr_t *connect_slot = (uintptr_t *)(base + sg->aq_conn_slot);
        if (*meta_slot != base + sg->aq_meta_fn ||
            *dtor_d1_slot != base + sg->aq_d1_fn ||
            *dtor_d0_slot != base + sg->aq_d0_fn ||
            (*event_slot != (uintptr_t)shadow_qobj_event_sym && *event_slot != base + sg->aq_ev_plt) ||
            (*connect_slot != (uintptr_t)shadow_qobj_connect_sym && *connect_slot != base + sg->aq_conn_plt)) return 0;
        int ev_type = shadow_qevent_reg(-1);
        if (ev_type < 1000 || ev_type > 65535) return 0;
        unsigned char probe[64];
        memset(probe, 0, sizeof probe);
        shadow_qevent_ctor(probe, ev_type);
        uint16_t probe_t = 0;
        memcpy(&probe_t, probe + 4, sizeof probe_t);
        shadow_qevent_dtor(probe);
        for (size_t i = 32; i < sizeof probe; i++) {
            if (probe[i]) return 0;
        }
        if (probe_t != (uint16_t)ev_type) return 0;
        int fd = -1;
        if (shadow_regrid_sock_path && *shadow_regrid_sock_path) {
            fd = bind_shadow_regrid_sock(shadow_regrid_sock_path);
            if (fd < 0) return 0;
        }
        shadow_queue_add_tracks = (void (*)(void *, const struct sc_qlist_i64 *, int))add_tracks;
        shadow_queue_meta_original = (const void *(*)(void *))*meta_slot;
        shadow_queue_dtor_d1_original = (void *(*)(void *))*dtor_d1_slot;
        shadow_queue_dtor_d0_original = (void *(*)(void *))*dtor_d0_slot;
        shadow_queue_event_original = (int (*)(void *, void *))*event_slot;
        shadow_queue_connect_original = (void (*)(void *, const void *))*connect_slot;
        shadow_regrid_event_type = ev_type;
        shadow_regrid_sock_fd = fd;
        patch_pointer(HF_GATEWAY, meta_slot, (uintptr_t)shadow_analysis_queue_meta, page);
        patch_pointer(HF_GATEWAY, dtor_d1_slot, (uintptr_t)shadow_analysis_queue_dtor_d1, page);
        patch_pointer(HF_GATEWAY, dtor_d0_slot, (uintptr_t)shadow_analysis_queue_dtor_d0, page);
        patch_pointer(HF_GATEWAY, event_slot, (uintptr_t)shadow_analysis_queue_event, page);
        patch_pointer(HF_GATEWAY, connect_slot, (uintptr_t)shadow_analysis_queue_connect, page);
        shadow_aq_vtable_installed = 1;
    }
    if (!stream_ov_attach_swap_hooks(base, page)) return 0;
    if (!stream_ov_ltd_dtor_installed) {
        uintptr_t *ltd_d1_slot = (uintptr_t *)(base + sg->ltd_d1_slot);
        uintptr_t *ltd_d0_slot = (uintptr_t *)(base + sg->ltd_d0_slot);
        if (*ltd_d1_slot != base + sg->ltd_d1_fn || *ltd_d0_slot != base + sg->ltd_d0_fn) return 0;
        stream_ov_ltd_dtor_d1_original = (void *(*)(void *))*ltd_d1_slot;
        stream_ov_ltd_dtor_d0_original = (void *(*)(void *))*ltd_d0_slot;
        patch_pointer(HF_GATEWAY, ltd_d1_slot, (uintptr_t)stream_ov_ltd_dtor_d1, page);
        patch_pointer(HF_GATEWAY, ltd_d0_slot, (uintptr_t)stream_ov_ltd_dtor_d0, page);
        stream_ov_ltd_dtor_installed = 1;
    }
    if (!shadow_analyze_installed) {
        uintptr_t analyze = base + sg->analyze_fn;
        const uint32_t analyze_prefix[] = {0xe16d42f4, 0xe1cd60f8};
        if (!memcmp((const void *)analyze, analyze_prefix, sizeof analyze_prefix)) {
            unsigned (*orig)(void *, const void *) = function_trampoline(analyze, page);
            if (orig) {
                shadow_analyze_original = orig;
                redirect_function(HF_GATEWAY, analyze, shadow_analyze, page);
                shadow_analyze_installed = 1;
            }
        }
    }
    stream_ov_replay_enabled = 1;
    fprintf(stderr, "engine-ui-hook: stream overview live replay enabled (%s)\n",
            shadow_regrid_sock_path ? shadow_regrid_sock_path : "none");
    return 1;
}

// Deck loads can request analysis on EMain even when the library Track is
// marked analysed. Leave the loaded native data in place for our peer copies.
// Not under the RGB waveform type: for a copy without an RGB overview this request is
// Engine's RGB-only analysis (no grid, no 3-band overview), and skipping it left the copy's
// mini overview empty (LEFT, 2026-11-20: black, no request in the log; let through, Engine
// built a file byte-identical to the source's). prefs byte 12 is set only later, in the job.
#ifndef SC_UI_SETTINGS
#define SC_UI_SETTINGS "/data/enginex/ui/settings.conf"
#endif
static const char *sc_ui_settings = SC_UI_SETTINGS;
static int sc_rgb_waveform(void) {
    FILE *f = fopen(sc_ui_settings, "re");
    if (!f) return 0;
    char line[128];
    int rgb = 0;
    while (!rgb && fgets(line, sizeof line, f)) rgb = !strcmp(line, "waveform=rgb\n") || !strcmp(line, "waveform=rgb");
    fclose(f);
    return rgb;
}

static int shadow_analysis_skipped(const void *obj, const unsigned char *prefs) {
    const unsigned char *self = obj, *track = *(const unsigned char *const *)(self + 0x48);
    const struct oa_string *path = (const void *)(self + 0x10);
    (void)prefs;
    if (sc_rgb_waveform()) return 0;
    if (track && track[0x31d] && path->ptr && path->size > 0 && path->size < 512) {
        char text[512];
        return utf16_to_utf8(path->ptr, path->size, text, sizeof text) && sc_shadow_analysis_staged(text);
    }
    return 0;
}

static unsigned shadow_analyze(void *obj, const void *prefs) {
    stream_ov_capture_track_id(obj);
    if (shadow_analysis_enabled && (uintptr_t)__builtin_return_address(0) == shadow_deck_load_return && shadow_analysis_skipped(obj, prefs)) return 0;
    return shadow_analyze_original(obj, prefs);
}

// #346: AnalysisQueue skips any track currently loaded on a deck via
// LibrarianTrackData::isLoadedOnDeck() (vtable +0xd8, caller 0xac6870).
// For a peer shadow copy with a staged .perf.regrid marker (or a streamed track
// with a staged .replay.arm overview marker), arm the one-shot .run marker,
// clear in-memory analysisStatus/isAnalyzed and return 0 so AnalysisQueue runs
// OfflineAnalyzer replay in-place on its own thread with its own refcounted
// ITrackData (no deck reload, no audio-thread work).
static unsigned shadow_loaded_on_deck(void *obj) {
    unsigned char *self = obj;
    unsigned loaded = self[0xc8];
    if ((uintptr_t)__builtin_return_address(0) == shadow_queue_loaded_return) {
        const struct oa_string *path = (const void *)(self + 0x10);
        if (path->ptr && path->size > 0 && path->size < 512) {
            char text[512];
            if (utf16_to_utf8(path->ptr, path->size, text, sizeof text)) {
                if (loaded && shadow_regrid_enabled && sc_shadow_regrid_arm(text)) {
                    __atomic_store_n((uint32_t *)(self + 0x3c), 0u, __ATOMIC_RELEASE);
                    unsigned char *track = *(unsigned char **)(self + 0x48);
                    if (track) track[0x31d] = 0;
                    shadow_regrid_queued = 1;
                    return 0;
                }
                if (stream_ov_replay_enabled && !sc_rgb_waveform() && sc_stream_ov_replay_arm(text)) {
                    stream_ov_mark_reset(self);
                    __atomic_store_n((uint32_t *)(self + 0x3c), 0u, __ATOMIC_RELEASE);
                    unsigned char *track = *(unsigned char **)(self + 0x48);
                    if (track) track[0x31d] = 0;
                    return 0;
                }
            }
        }
    }
    return loaded;
}

static void shadow_fill(void *db, long long id) {
    int regrid = shadow_regrid_queued;
    shadow_regrid_queued = 0;
    analysis_filling = 1;
    int filled = sc_shadow_analysis_fill_ex(&shadow_sqlite, db, id, regrid);
    analysis_filling = 0;
    if (filled) fprintf(stderr, "engine-ui-hook: shadow analysis %s track %lld\n", regrid ? "regrid" : "filled", id);
}

static int shadow_step(void *stmt) {
    int rc = shadow_step_original(stmt);
    if (rc == 101 /* SQLITE_DONE */ && stmt && !analysis_filling) {
        const char *sql = rbx_statement_sql(stmt);
        if (sql && !strcmp(sql, SC_SHADOW_INSERT)) {
            // Engine creates the row before this import step; trackId aliases
            // the PerformanceData rowid. Fill before the importer hands it off.
            void *db = rbx_statement_db(stmt);
            if (db) shadow_fill(db, shadow_last_insert(db));
        }
    }
    return rc;
}

AZ04_EXEMPT("Batch 3: peer shadow instant analysis awaiting AZ04 RE")
A32_ONLY static void install_shadow_analysis(uintptr_t base, size_t page) {
    // Same Gen-1 SQLite bind site as the rekordbox analysis hook. bind_int
    // sign-extends r2 into r3 then branches to bind_int64. Peer shadow copies are
    // players with four-deck only; Offline Library copies (gateway) fill on every board.
    const struct shadow_gen1_sites *sg = shadow_gen1_for(build->name);
    const int peer = hf_on(HF_FOUR_DECK) && player_board();
    if ((!peer && !hf_on(HF_GATEWAY)) || !sg || !rbx_bind_original) return;
    const uint32_t *api = (const void *)(base + build->sqlite_api);
    uintptr_t step = base + sg->step_fn, analyze = base + sg->analyze_fn;
    const uintptr_t load_call = base + sg->load_call;
    const uint32_t step_prefix[] = {0xe59f3d88, 0xe16d42f4};
    const uint32_t analyze_prefix[] = {0xe16d42f4, 0xe1cd60f8};
    if (api[65] != base + sg->last_insert_fn || api[94] != step ||
        memcmp((const void *)step, step_prefix, sizeof step_prefix) ||
        (peer && (memcmp((const void *)analyze, analyze_prefix, sizeof analyze_prefix) ||
                  memcmp((const void *)load_call, sg->load_analysis, sizeof sg->load_analysis)))) return;
    // Relocate step's entry literal load. The original body still adds its PC.
    const uint32_t step_stub[] = {0xe59f3008, step_prefix[1], 0xe51ff004,
        (uint32_t)(step + 8), *(const uint32_t *)(step + 8 + 0xd88)};
    shadow_step_original = rx_code(step_stub, sizeof step_stub, page);
    if (peer) shadow_analyze_original = function_trampoline(analyze, page);
    if (!shadow_step_original || (peer && !shadow_analyze_original)) return;
    shadow_last_insert = (long long (*)(void *))(uintptr_t)api[65];
    shadow_sqlite.exec = sqlite_exec_original;
    shadow_sqlite.filename = (const char *(*)(void *, const char *))(uintptr_t)api[180];
    sc_shadow_peers_enabled = peer;
    if (peer) {
        shadow_deck_load_return = load_call + sizeof sg->load_analysis;
        redirect_function(HF_FOUR_DECK, step, shadow_step, page);
        redirect_function(HF_FOUR_DECK, analyze, shadow_analyze, page);
        shadow_analyze_installed = 1;
        const uintptr_t queue_loaded_call = base + sg->queue_loaded_call;
        const uint32_t queue_loaded_code[] = {0xe59330d8, 0xe12fff33};
        uintptr_t *loaded_slot = (uintptr_t *)(base + sg->loaded_slot);
        if (!memcmp((const void *)queue_loaded_call, queue_loaded_code, sizeof queue_loaded_code) &&
            *loaded_slot == base + sg->loaded_fn) {
            shadow_queue_loaded_return = queue_loaded_call + sizeof queue_loaded_code;
            patch_pointer(HF_FOUR_DECK, loaded_slot, (uintptr_t)shadow_loaded_on_deck, page);
            shadow_loaded_slot_installed = 1;
            install_shadow_regrid(base, page);
        }
    } else {
        redirect_function(HF_GATEWAY, step, shadow_step, page);
    }
    shadow_analysis_enabled = 1;
    // The gateway or the stage fill already installed the dispatcher when enabled. Shadow alone owns it otherwise.
    if (!rbx_bind_installed) {
        if (peer) redirect_function(HF_FOUR_DECK, (uintptr_t)api[5], rbx_bind, page);
        else redirect_function(HF_GATEWAY, (uintptr_t)api[5], rbx_bind, page);
    }
    rbx_bind_installed = 1;
    fprintf(stderr, "engine-ui-hook: shadow analysis hooks installed (%s)\n", peer ? "peer copies + Offline Library" : "Offline Library");
}

A32_ONLY static void install_sqlite_hooks(uintptr_t base, size_t page) {
    // Identified through sqlite3_api_routines slots 55/70/135 and ARM disassembly.
    const struct engine_build *b = build;
    const uint32_t *api = (const void *)(base + b->sqlite_api);
    if (api[55] != base + b->sqlite_exec || api[70] != base + b->sqlite_open || api[135] != base + b->sqlite_open_v2) return;
    if (memcmp((const void *)(base + b->sqlite_exec), b->sqlite_prefix[0], 8)) return;
    sqlite_exec_original = (sqlite_exec_fn)(base + b->sqlite_exec);
    // Analysis uses the stock exec even if neither feature needs the open wrappers.
    if (!hf_on(HF_SQLITE_TUNING) && !hf_on(HF_TELEMETRY_BLOCK)) return;
    if (b->sqlite_opendb) {
        // open = "mov r3,#0; mov r2,#6; b opendb", open_v2 = "b opendb": opendb has
        // open_v2's signature and is the only way in, so hooking it covers both.
        const uint32_t *open = (const void *)(base + b->sqlite_open), *v2 = (const void *)(base + b->sqlite_open_v2);
        if (open[0] != 0xe3a03000 || open[1] != 0xe3a02006 || arm_branch_target((uintptr_t)&open[2]) != base + b->sqlite_opendb ||
            arm_branch_target((uintptr_t)v2) != base + b->sqlite_opendb ||
            memcmp((const void *)(base + b->sqlite_opendb), b->sqlite_prefix[1], 8)) return;
        sqlite_open_v2_original = (sqlite_open_v2_fn)function_trampoline(base + b->sqlite_opendb, page);
        redirect_function(HF_ALWAYS, base + b->sqlite_opendb, tuned_sqlite_open_v2, page);
    } else {
        if (memcmp((const void *)(base + b->sqlite_open), b->sqlite_prefix[1], 8) ||
            memcmp((const void *)(base + b->sqlite_open_v2), b->sqlite_prefix[2], 8)) return;
        sqlite_open_original = (sqlite_open_fn)function_trampoline(base + b->sqlite_open, page);
        sqlite_open_v2_original = (sqlite_open_v2_fn)function_trampoline(base + b->sqlite_open_v2, page);
        redirect_function(HF_ALWAYS, base + b->sqlite_open, tuned_sqlite_open, page);
        redirect_function(HF_ALWAYS, base + b->sqlite_open_v2, tuned_sqlite_open_v2, page);
    }
    fprintf(stderr, "engine-ui-hook: SQLite open/open_v2 hooks installed\n");
}

AZ04_EXEMPT("Batch 2: rekordbox USB browse on-demand awaiting AZ04 RE")
A32_ONLY static void install_rekordbox_browse(uintptr_t base, size_t page) {
    // Verified across Engine 5.3.0 (JP07) and 5.3.0-sclive4 (JP21): sqlite3_api_routines
    // slots [19]=column_blob, [20]=column_bytes, [28]=column_int, [29]=column_int64,
    // [38]=column_type share the identical position-independent 8-byte ARM prologue.
    if (!hf_on(HF_RB_BRIDGE) || !build->sqlite_api) return;
    const uint32_t *api = (const void *)(base + build->sqlite_api);
    if (api[55] != base + build->sqlite_exec) return;
    static const uint32_t col_prologue[] = {0xe16d41f0, 0xe1a04000}; // strd r4,[sp,#-16]!; mov r4,r0
    static const uint32_t count_body[] = {0xe3500000, 0x11d009b0, 0xe12fff1e};
    static const uint32_t name_prefix[] = {0xe3a03000, 0xe1a02003};
    static const uint32_t db_body[] = {0xe3500000, 0x15900000, 0xe12fff1e};
    static const uint32_t sql_body[] = {0xe3500000, 0x159000d0, 0xe12fff1e};
    const int hooks[] = {19, 20, 28, 29, 38};
    for (unsigned i = 0; i < sizeof hooks / sizeof *hooks; i++) {
        uintptr_t fn = (uintptr_t)api[hooks[i]];
        if (!fn || memcmp((const void *)fn, col_prologue, sizeof col_prologue)) return;
    }
    if (!api[22] || !api[30] || !api[49] || !api[153] || !api[180] ||
        memcmp((const void *)(uintptr_t)api[22], count_body, sizeof count_body) ||
        memcmp((const void *)(uintptr_t)api[30], name_prefix, sizeof name_prefix) ||
        memcmp((const void *)(uintptr_t)api[49], db_body, sizeof db_body) ||
        memcmp((const void *)(uintptr_t)api[153], sql_body, sizeof sql_body))
        return;

    void *tr_blob = function_trampoline((uintptr_t)api[19], page);
    void *tr_bytes = function_trampoline((uintptr_t)api[20], page);
    void *tr_int = function_trampoline((uintptr_t)api[28], page);
    void *tr_int64 = function_trampoline((uintptr_t)api[29], page);
    void *tr_type = function_trampoline((uintptr_t)api[38], page);
    if (!tr_blob || !tr_bytes || !tr_int || !tr_int64 || !tr_type) return;

    sc_rbb_sq.col_blob = (const void *(*)(void *, int))tr_blob;
    sc_rbb_sq.col_bytes = (int (*)(void *, int))tr_bytes;
    sc_rbb_sq.col_int = (int (*)(void *, int))tr_int;
    sc_rbb_sq.col_int64 = (long long (*)(void *, int))tr_int64;
    sc_rbb_sq.col_type = (int (*)(void *, int))tr_type;
    sc_rbb_sq.col_count = (int (*)(void *))(uintptr_t)api[22];
    sc_rbb_sq.col_name = (const char *(*)(void *, int))(uintptr_t)api[30];
    sc_rbb_sq.db_handle = (void *(*)(void *))(uintptr_t)api[49];
    sc_rbb_sq.sql = (const char *(*)(void *))(uintptr_t)api[153];
    sc_rbb_sq.db_filename = (const char *(*)(void *, const char *))(uintptr_t)api[180];

    redirect_function(HF_RB_BRIDGE, (uintptr_t)api[19], sc_rbb_column_blob_hook, page);
    redirect_function(HF_RB_BRIDGE, (uintptr_t)api[20], sc_rbb_column_bytes_hook, page);
    redirect_function(HF_RB_BRIDGE, (uintptr_t)api[28], sc_rbb_column_int_hook, page);
    redirect_function(HF_RB_BRIDGE, (uintptr_t)api[29], sc_rbb_column_int64_hook, page);
    redirect_function(HF_RB_BRIDGE, (uintptr_t)api[38], sc_rbb_column_type_hook, page);
    fprintf(stderr, "engine-ui-hook: rekordbox browse SQLite hooks installed\n");
}

// Engine's own Stems row at the top of each rekordbox folder (stems_folder_row.h): the sidebar
// item constructor and role setter are wrapped, the getter only called.
static struct sfr_qt sfr_qt;
static void *(*sfr_ctor_original)(void *item, void *roles, void *parent);

static void *sfr_ctor_hook(void *item, void *roles, void *parent) {
    void *made = sfr_ctor_original(item, roles, parent);
    if (sfr_after_make(&sfr_qt, item) && __atomic_load_n(&sfr_rows_made, __ATOMIC_RELAXED) == 1)
        fprintf(stderr, "engine-ui-hook: a rekordbox folder shows Engine's Stems row\n");
    return made;
}

static void sfr_set_hook(void *item, int role, const sfr_variant *value) {
    sfr_qt.set(item, role, sfr_before_set(&sfr_qt, item, role, value));
}

// The 8 displaced bytes when the first is a literal-pool load (sfr_pc_literal_stub).
static void *function_trampoline_pc_literal(uintptr_t entry, size_t page) {
    uint32_t code[5];
    return sfr_pc_literal_stub(code, entry) ? rx_code(code, sizeof code, page) : NULL;
}

AZ04_EXEMPT("Batch 2: Stems rows in the rekordbox folders awaiting AZ04 RE (rb-bridge writes no marker on arm64)")
A32_ONLY static void install_stems_folder_row(uintptr_t base, size_t page) {
    if (!hf_on(HF_RB_BRIDGE)) return;
    for (unsigned i = 0; i < sizeof sfr_sites / sizeof *sfr_sites; i++) {
        const struct sfr_site *s = &sfr_sites[i];
        if (strcmp(build->name, s->engine)) continue;
        const uintptr_t ctor = base + s->ctor, set = base + s->set, get = base + s->get;
        if (memcmp((const void *)ctor, s->ctor_prefix, sizeof s->ctor_prefix) ||
            memcmp((const void *)set, sfr_set_prefix, sizeof sfr_set_prefix) ||
            memcmp((const void *)get, sfr_get_prefix, sizeof sfr_get_prefix)) {
            fprintf(stderr, "engine-ui-hook: Stems rows in the rekordbox folders left stock: Engine code differs\n");
            return;
        }
        sfr_qt.get = (void (*)(sfr_variant *, const void *, int))get;
        sfr_qt.v_int = (void (*)(sfr_variant *, int))dlsym(RTLD_DEFAULT, "_ZN8QVariantC1Ei");
        sfr_qt.v_uint = (void (*)(sfr_variant *, unsigned))dlsym(RTLD_DEFAULT, "_ZN8QVariantC1Ej");
        sfr_qt.v_string = (void (*)(sfr_variant *, const struct sfr_qstring *))dlsym(RTLD_DEFAULT, "_ZN8QVariantC1ERK7QString");
        sfr_qt.v_free = (void (*)(sfr_variant *))dlsym(RTLD_DEFAULT, "_ZN8QVariantD1Ev");
        sfr_qt.v_type = (const void *(*)(const sfr_variant *))dlsym(RTLD_DEFAULT, "_ZNK8QVariant8metaTypeEv");
        sfr_qt.string_type = dlsym(RTLD_DEFAULT, "_ZN9QtPrivate25QMetaTypeInterfaceWrapperI7QStringE8metaTypeE");
        sfr_qt.hash = (unsigned (*)(intptr_t, const uint16_t *, unsigned))dlsym(RTLD_DEFAULT, "_Z5qHash11QStringViewj");
        sfr_qt.set = (void (*)(void *, int, const sfr_variant *))set; // until the trampoline below: sfr_prepare never calls it
        if (!sfr_prepare(&sfr_qt)) {
            fprintf(stderr, "engine-ui-hook: Stems rows in the rekordbox folders left stock: Qt differs\n");
            return;
        }
        const int literal = sfr_is_pc_literal(s->ctor_prefix[0]);
        sfr_ctor_original = (void *(*)(void *, void *, void *))(literal ? function_trampoline_pc_literal(ctor, page) : function_trampoline(ctor, page));
        sfr_qt.set = (void (*)(void *, int, const sfr_variant *))function_trampoline(set, page);
        if (!sfr_ctor_original || !sfr_qt.set) return;
        redirect_function(HF_RB_BRIDGE, set, sfr_set_hook, page);
        redirect_function(HF_RB_BRIDGE, ctor, sfr_ctor_hook, page);
        fprintf(stderr, "engine-ui-hook: Stems rows in the rekordbox folders enabled\n");
        return;
    }
}
#endif

// The sender's prologue: its first instructions do not depend on the PC, so the trampoline copies them.
static void install_bt_send(uintptr_t base, size_t page) {
#if defined(__aarch64__)
    static const uint32_t prefix[] = {0xd503233f, 0xd10203ff, 0xa9037bfd, 0x9100c3fd}; // paciasp; sub sp,sp,#0x80; stp x29,x30,[sp,#48]; add x29,sp,#48
#else
    static const uint32_t prefix[] = {0xe16d42f4, 0xe1a04001}; // strd r4,[sp,#-36]!; mov r4,r1
#endif
    uintptr_t entry = base + build->bt_send;
    if (!build->bt_send || memcmp((const void *)entry, prefix, sizeof prefix)) return;
    bt_send_orig = function_trampoline(entry, page);
    redirect_function(HF_BLUETOOTH, entry, hook_bt_send, page);
    fprintf(stderr, "engine-ui-hook: Bluetooth output sender hooked\n");
}

#if defined(__aarch64__)
#define S19_DB_OVERVIEW_DIR_OFF 0xa8u
#define S19_DB_UUID_OFF         0xc8u
#else
#define S19_DB_OVERVIEW_DIR_OFF 0x6cu
#define S19_DB_UUID_OFF         0x84u
#endif

static void (*reset_uuid_orig)(void *);

static int s19_valid_uuid_part(const char *s, size_t len) {
    if (!s || !len || len >= 128) return 0;
    if (len == 1 && s[0] == '.') return 0;
    if (len == 2 && s[0] == '.' && s[1] == '.') return 0;
    for (size_t i = 0; i < len; i++) {
        if (!s[i] || s[i] == '/' || s[i] == '\\') return 0;
    }
    return 1;
}

static int s19_cxx_string(const void *field, char *out, size_t cap, char **raw_ptr_out, size_t *len_out) {
    if (!field || !out || !cap) return 0;
    char *ptr = NULL;
    size_t len = 0;
    memcpy(&ptr, field, sizeof ptr);
    memcpy(&len, (const char *)field + sizeof ptr, sizeof len);
    if ((uintptr_t)ptr < 4096 || !len || len >= cap) return 0;
    memcpy(out, ptr, len);
    out[len] = 0;
    if (raw_ptr_out) *raw_ptr_out = ptr;
    if (len_out) *len_out = len;
    return 1;
}

static int s19_join_path(char *dst, size_t cap, const char *dir, const char *name) {
    size_t dlen = strlen(dir), nlen = strlen(name);
    if (dlen + 1 + nlen >= cap) return 0;
    memcpy(dst, dir, dlen);
    dst[dlen] = '/';
    memcpy(dst + dlen + 1, name, nlen + 1);
    return 1;
}

static int s19_dir_is_empty(const char *path) {
    DIR *d = opendir(path);
    if (!d) return -1;
    int empty = 1;
    struct dirent *e;
    errno = 0;
    while ((e = readdir(d)) != NULL) {
        if (strcmp(e->d_name, ".") && strcmp(e->d_name, "..")) {
            empty = 0;
            break;
        }
    }
    int err = errno;
    closedir(d);
    return err ? -1 : empty;
}

static int s19_migrate_overview_dir(const char *old_dir, const char *new_dir) {
    struct stat ost;
    if (lstat(old_dir, &ost) != 0) return errno == ENOENT ? 0 : -1;
    if (!S_ISDIR(ost.st_mode)) return -1;

    struct stat nst;
    if (lstat(new_dir, &nst) != 0) {
        if (errno != ENOENT) return -1;
        return rename(old_dir, new_dir) == 0 ? 1 : -1;
    }
    if (!S_ISDIR(nst.st_mode)) return -1;

    int empty = s19_dir_is_empty(new_dir);
    if (empty < 0) return -1;
    if (empty == 1) {
        if (rmdir(new_dir) == 0 && rename(old_dir, new_dir) == 0) return 1;
    }

    DIR *d = opendir(old_dir);
    if (!d) return -1;
    int moved = 0, failed = 0;
    struct dirent *e;
    while ((e = readdir(d)) != NULL) {
        if (!strcmp(e->d_name, ".") || !strcmp(e->d_name, "..")) continue;
        char src[PATH_MAX], dst[PATH_MAX];
        if (!s19_join_path(src, sizeof src, old_dir, e->d_name) ||
            !s19_join_path(dst, sizeof dst, new_dir, e->d_name)) {
            failed = 1;
            continue;
        }
        struct stat sst;
        if (lstat(src, &sst) != 0 || !S_ISREG(sst.st_mode)) continue;
        struct stat dst_st;
        if (lstat(dst, &dst_st) == 0 || errno != ENOENT) continue;
        if (rename(src, dst) != 0) {
            failed = 1;
            continue;
        }
        moved++;
    }
    closedir(d);
    if (rmdir(old_dir) != 0) {
        // Non-fatal if existing files remained in old_dir during merge.
    }
    return failed && !moved ? -1 : moved;
}

static void hook_database_reset_uuid(void *db) {
    if (!db || !reset_uuid_orig) return;
    if (!hf_on(HF_SQLITE_TUNING)) {
        reset_uuid_orig(db);
        return;
    }
    char old_uuid[128], old_dir[PATH_MAX];
    size_t old_len = 0, dir_len = 0;
    int valid_pre = s19_cxx_string((const char *)db + S19_DB_UUID_OFF, old_uuid, sizeof old_uuid, NULL, &old_len) &&
                    s19_valid_uuid_part(old_uuid, old_len) &&
                    s19_cxx_string((const char *)db + S19_DB_OVERVIEW_DIR_OFF, old_dir, sizeof old_dir, NULL, &dir_len) &&
                    dir_len >= 14 + old_len &&
                    !memcmp(old_dir + dir_len - 14 - old_len, "/OverviewData/", 14) &&
                    !memcmp(old_dir + dir_len - old_len, old_uuid, old_len);

    reset_uuid_orig(db);
    if (!valid_pre) return;

    char new_uuid[128];
    size_t new_len = 0;
    if (!s19_cxx_string((const char *)db + S19_DB_UUID_OFF, new_uuid, sizeof new_uuid, NULL, &new_len) ||
        !s19_valid_uuid_part(new_uuid, new_len))
        return;
    if (new_len == old_len && !memcmp(old_uuid, new_uuid, old_len)) return;

    size_t prefix_len = dir_len - old_len;
    if (prefix_len + new_len >= PATH_MAX) return;
    char new_dir[PATH_MAX];
    memcpy(new_dir, old_dir, prefix_len);
    memcpy(new_dir + prefix_len, new_uuid, new_len + 1);

    int rc = s19_migrate_overview_dir(old_dir, new_dir);
    if (rc >= 0 && new_len == old_len) {
        char check_dir[PATH_MAX], *dir_ptr = NULL;
        size_t cur_len = 0;
        if (s19_cxx_string((const char *)db + S19_DB_OVERVIEW_DIR_OFF, check_dir, sizeof check_dir, &dir_ptr, &cur_len) &&
            cur_len == dir_len && !memcmp(check_dir, old_dir, dir_len)) {
            memcpy(dir_ptr + prefix_len, new_uuid, new_len);
        }
    }
    fprintf(stderr, "engine-ui-hook: resetUuid overview %s -> %s (rc=%d)\n", old_uuid, new_uuid, rc);
}

static void install_uuid_overview_hook(uintptr_t base, size_t page) {
    if (!build || !build->reset_uuid_fn || !hf_on(HF_SQLITE_TUNING)) return;
    uintptr_t entry = base + build->reset_uuid_fn;
#if defined(__aarch64__)
    static const uint32_t prefix[] = {0xd503233f, 0xa9ba7bfd, 0x52800003, 0x910003fd};
    if (memcmp((const void *)entry, prefix, sizeof prefix)) return;
    reset_uuid_orig = (void (*)(void *))function_trampoline(entry, page);
#else
    static const uint32_t prefix[] = {0xe59fc4a4, 0xe16d42f4};
    if (memcmp((const void *)entry, prefix, sizeof prefix)) return;
    // Relocate the entry PC-relative GOT literal load at +8+0x4a4; the body still adds its original PC.
    const uint32_t stub[] = {
        0xe59fc008u, prefix[1], 0xe51ff004u, (uint32_t)(entry + 8), *(const uint32_t *)(entry + 8 + 0x4a4)
    };
    reset_uuid_orig = (void (*)(void *))rx_code(stub, sizeof stub, page);
#endif
    if (!reset_uuid_orig) return;
    redirect_function(HF_SQLITE_TUNING, entry, hook_database_reset_uuid, page);
    fprintf(stderr, "engine-ui-hook: Database::resetUuid overview hook installed\n");
}

typedef _Bool (*dp_eject_cb_fn)(void *capture, const uint32_t *deck_idx, const void *track_str);
typedef uint32_t (*dp_eject_blocker_fn)(void *devices, const void *drive_path);
#ifdef ENGINE_UI_HOOK_TEST
extern void *hook_test_rb_increment(void *node) __attribute__((weak)); // C tests have no libstdc++
#endif
static dp_eject_cb_fn dp_eject_cb_orig;
static dp_eject_blocker_fn dp_eject_blocker_orig;
static pthread_mutex_t *dp_map_mutex;
static void *dp_map_header;
static sc_dp_rb_inc_fn dp_rb_increment;

static uint64_t dp_now_ns(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000000000u + (uint64_t)ts.tv_nsec;
}

// EjectDriveJob::forceStop::checkTrackOnDeckCallback (std::function<bool(unsigned, const std::string &)>
// invoker): true = unload. "Eject anyway" calls it per deck (index 0-3) and per sampler slot (index 4
// and up, unloadTrackFromSampler); capture[1] is the job. Only a deck is ever kept.
#define DP_DECKS 4u
#ifndef DP_FD_DIR
#define DP_FD_DIR "/proc/self/fd"
#endif
static _Bool hook_eject_check_track_on_deck(void *capture, const uint32_t *deck_idx, const void *track_str) {
    _Bool unload = dp_eject_cb_orig(capture, deck_idx, track_str);
    if (!unload || !dp_active() || !capture) return unload;
    const void *job = ((void *const *)capture)[1];
    int keep = 0;
    const char *path = track_str ? *(const char *const *)track_str : NULL;
    size_t len = track_str ? *(const size_t *)((const char *)track_str + sizeof(void *)) : 0;
    if (deck_idx && *deck_idx < DP_DECKS && path && len && len < PATH_MAX && path[0] == '/') {
        char buf[PATH_MAX];
        memcpy(buf, path, len);
        buf[len] = 0;
        struct stat st;
        keep = !stat(buf, &st) && S_ISREG(st.st_mode) && st.st_size > 0 && sc_dp_copy_open(DP_FD_DIR, buf) &&
               sc_dp_release_if_fully_cached(dp_map_mutex, dp_map_header, dp_rb_increment, buf, len, (uint64_t)st.st_size);
    }
    sc_dp_note_deck(job, keep, dp_now_ns());
    if (!keep) return 1;
    fprintf(stderr, "engine-ui-hook: drive-protect: deck %u keeps playing its local copy after Eject anyway\n",
            deck_idx ? (unsigned)(*deck_idx + 1u) : 0u);
    return 0;
}

// The eject precondition check (EjectDriveJob::run and ::forceStop): bit 0 = a deck still has a
// track from the drive. When every deck forceStop's last pass for this job found on the drive was
// kept above, the drive no longer waits for them: the job releases and unmounts it as stock does
// once decks are unloaded. Every other bit and every other caller stays stock.
static uint32_t hook_eject_blocker(void *devices, const void *drive_path) {
    uint32_t blocked = dp_eject_blocker_orig(devices, drive_path);
    if (!drive_path || !dp_active()) return blocked;
    const void *job = (const char *)drive_path - DP_JOB_PATH_OFF;
    if (sc_dp_take_pass(job, dp_now_ns()) && (blocked & 1u)) {
        blocked &= ~1u;
        fprintf(stderr, "engine-ui-hook: drive-protect: only decks playing their local copy use the drive, "
                        "Eject continues\n");
    }
    return blocked;
}

#if defined(__aarch64__)
// "paciasp; sub sp, sp, #imm; adrp xR, GOT; ldr xR, [xR, #imm]": the GOT load is PC-relative, so the
// trampoline loads the slot's address from a literal. 0 when the prologue is not that.
static void *dp_a64_trampoline(uintptr_t entry, uint32_t sub, unsigned reg, size_t page) {
    const uint32_t *p = (const uint32_t *)entry;
    if (p[0] != 0xd503233fu || p[1] != sub || (p[2] & 0x9f00001fu) != (0x90000000u | reg) ||
        (p[3] & 0xffc003ffu) != (0xf9400000u | (reg << 5) | reg))
        return NULL;
    uint64_t lo = ((p[2] >> 5) & 0x7ffffu) << 2 | ((p[2] >> 29) & 3u);
    int64_t imm = (int64_t)(lo << 43) >> 43;
    uint64_t got_off = (uint64_t)(((p[3] >> 10) & 0xfffu) * 8u);
    uint64_t got = (((entry + 8) & ~(uintptr_t)0xfffu) + ((uint64_t)imm << 12)) + got_off, back = entry + 16;
    uint32_t code[10] = {p[0], p[1], 0x58000080u | reg /* ldr xR, [pc, #16] */,
                         0xf9400000u | reg << 5 | reg /* ldr xR, [xR] */,
                         0x58000090u /* ldr x16, [pc, #16] */, 0xd61f0200u /* br x16 */};
    memcpy(&code[6], &got, 8);
    memcpy(&code[8], &back, 8);
    return rx_code(code, sizeof code, page);
}

// The cache factory's entry, "paciasp; stp x29, x30, [sp, #-96]!; mov x3, x0; mov x29, sp": the thunk
// notes the mode (w2) for this thread with x0-x8 (x8: the result's address), x29 and x30 kept, then runs
// the four displaced instructions with the entry's sp and lr, and goes on at entry + 16. Stock's own code
// then runs unchanged; only the space check of a copy reads the note. NULL when the prologue is not that.
static void *dp_a64_note_thunk(uintptr_t entry, void (*note)(int), size_t page) {
    static const uint32_t prologue[4] = {0xd503233fu, 0xa9ba7bfdu, 0xaa0003e3u, 0x910003fdu};
    if (memcmp((const void *)entry, prologue, sizeof prologue)) return NULL;
    uint32_t code[26] = {
        0xa9ba7bfdu, /* stp x29, x30, [sp, #-96]! */
        0xa90107e0u, /* stp x0, x1, [sp, #16] */
        0xa9020fe2u, /* stp x2, x3, [sp, #32] */
        0xa90317e4u, /* stp x4, x5, [sp, #48] */
        0xa9041fe6u, /* stp x6, x7, [sp, #64] */
        0xf9002be8u, /* str x8, [sp, #80] */
        0x2a0203e0u, /* mov w0, w2 */
        0x580001f0u, /* ldr x16, [pc, #60]: words 22-23 */
        0xd63f0200u, /* blr x16 */
        0xf9402be8u, /* ldr x8, [sp, #80] */
        0xa9441fe6u, /* ldp x6, x7, [sp, #64] */
        0xa94317e4u, /* ldp x4, x5, [sp, #48] */
        0xa9420fe2u, /* ldp x2, x3, [sp, #32] */
        0xa94107e0u, /* ldp x0, x1, [sp, #16] */
        0xa8c67bfdu, /* ldp x29, x30, [sp], #96 */
        0, 0, 0, 0,  /* words 15-18: the displaced prologue */
        0x580000b0u, /* ldr x16, [pc, #20]: words 24-25 */
        0xd61f0200u, /* br x16 */
        0xd503201fu, /* nop, so the literals are 8-aligned */
    };
    memcpy(&code[15], (const void *)entry, 16);
    uint64_t to = (uintptr_t)note, back = entry + 16;
    memcpy(&code[22], &to, 8);
    memcpy(&code[24], &back, 8);
    return rx_code(code, sizeof code, page);
}
#else
// "ldr r3, [pc, #imm]; strd r4, [sp, #-36]!": the trampoline loads the same literal value.
static void *dp_a32_blocker_trampoline(uintptr_t entry, size_t page) {
    const uint32_t *p = (const uint32_t *)entry;
    if ((p[0] & 0xfffff000u) != 0xe59f3000u || p[1] != 0xe16d42f4u) return NULL;
    uint32_t code[5] = {0xe59f3008u /* ldr r3, [pc, #8] */, p[1], 0xe51ff004u /* ldr pc, [pc, #-4] */,
                        (uint32_t)(entry + 8), *(const uint32_t *)(entry + 8 + (p[0] & 0xfffu))};
    return rx_code(code, sizeof code, page);
}

// The cache factory's entry, "strd r4, r5, [sp, #-36]!; mov r4, r2": the thunk notes the mode (r3) for
// this thread with r0-r3, ip and lr kept, runs the two displaced instructions and goes on at entry + 8.
// Stock's own code then runs unchanged; only the space check of a copy reads the note. NULL when the
// prologue is not that.
static void *dp_a32_note_thunk(uintptr_t entry, void (*note)(int), size_t page) {
    static const uint32_t prologue[2] = {0xe16d42f4u, 0xe1a04002u};
    if (memcmp((const void *)entry, prologue, sizeof prologue)) return NULL;
    uint32_t code[10] = {
        0xe92d500fu, /* push {r0, r1, r2, r3, ip, lr} */
        0xe1a00003u, /* mov r0, r3 */
        0xe59fc014u, /* ldr ip, [pc, #20]: word 9 */
        0xe12fff3cu, /* blx ip */
        0xe8bd500fu, /* pop {r0, r1, r2, r3, ip, lr} */
        0, 0,        /* words 5-6: the displaced prologue */
        0xe51ff004u, /* ldr pc, [pc, #-4]: word 8 */
        (uint32_t)(entry + 8), (uint32_t)(uintptr_t)note,
    };
    memcpy(&code[5], (const void *)entry, 8);
    return rx_code(code, sizeof code, page);
}
#endif

// All three sites or none: keeping a deck without the precondition hook would leave the Eject waiting,
// and without the factory's note the space check could not tell a copy from a Link track's fetch.
static void install_drive_protect_hook(uintptr_t base, size_t page) {
    if (!build || !build->eject_deck_cb || !build->eject_blocker || !build->cached_file_map_mutex ||
        !build->cached_file_map_header || !build->cache_factory || !hf_on(HF_DRIVE_PROTECT))
        return;
    // The same libstdc++ function the stock walk of cachedFileMap calls.
    sc_dp_rb_inc_fn rb_inc = (sc_dp_rb_inc_fn)dlsym(RTLD_DEFAULT, "_ZSt18_Rb_tree_incrementPSt18_Rb_tree_node_base");
#ifdef ENGINE_UI_HOOK_TEST
    if (!rb_inc && hook_test_rb_increment) rb_inc = hook_test_rb_increment;
#endif
    if (!rb_inc) return;
    uintptr_t cb = base + build->eject_deck_cb, blocker = base + build->eject_blocker, factory = base + build->cache_factory;
#if defined(__aarch64__)
    // checkTrackOnDeckCallback: sub sp, sp, #0xa0 with x3; precondition check: #0x150 with x2.
    static const uint32_t cb_prefix[2] = {0xd503233fu, 0xd10283ffu};
    static const uint32_t blocker_prefix[2] = {0xd503233fu, 0xd10543ffu};
    if (memcmp((const void *)cb, cb_prefix, 8) || memcmp((const void *)blocker, blocker_prefix, 8)) return;
    dp_eject_cb_fn cb_orig = (dp_eject_cb_fn)dp_a64_trampoline(cb, cb_prefix[1], 3, page);
    dp_eject_blocker_fn blocker_orig = (dp_eject_blocker_fn)dp_a64_trampoline(blocker, 0xd10543ffu, 2, page);
    void *factory_thunk = cb_orig && blocker_orig ? dp_a64_note_thunk(factory, sc_dp_note_cache_mode, page) : NULL;
#else
    static const uint32_t cb_prefix[2] = {0xe16d42f0u, 0xe1a05000u};
    if (memcmp((const void *)cb, cb_prefix, sizeof cb_prefix)) return;
    dp_eject_blocker_fn blocker_orig = (dp_eject_blocker_fn)dp_a32_blocker_trampoline(blocker, page);
    dp_eject_cb_fn cb_orig = blocker_orig ? (dp_eject_cb_fn)function_trampoline(cb, page) : NULL;
    void *factory_thunk = cb_orig ? dp_a32_note_thunk(factory, sc_dp_note_cache_mode, page) : NULL;
#endif
    if (!cb_orig || !blocker_orig || !factory_thunk) return;
    dp_eject_cb_orig = cb_orig;
    dp_eject_blocker_orig = blocker_orig;
    dp_map_mutex = (pthread_mutex_t *)(base + build->cached_file_map_mutex);
    dp_map_header = (void *)(base + build->cached_file_map_header);
    dp_rb_increment = rb_inc;
    redirect_function(HF_DRIVE_PROTECT, factory, factory_thunk, page);
    redirect_function(HF_DRIVE_PROTECT, blocker, hook_eject_blocker, page);
    redirect_function(HF_DRIVE_PROTECT, cb, hook_eject_check_track_on_deck, page);
    __atomic_store_n(&drive_protect_installed, 1, __ATOMIC_RELEASE);
    fprintf(stderr, "engine-ui-hook: drive-protect hooks installed (copy space check, Eject anyway)\n");
}

static const char *volatile_path(int dirfd, const char *path, char out[PATH_MAX]) {
    if (!path || !is_engine()) return path;
    if (*path == '/' && !strstr(path, "/analytics/posthog.db") && !strstr(path, "/analytics/events.db") &&
        !strstr(path, "/CrashReportDB/")) return path; // fast path: the common open
    if (!hf_on(HF_TELEMETRY_BLOCK)) return path;
    char full[PATH_MAX];
    if (*path == '/') {
        if (strlen(path) >= sizeof full) { errno = ENAMETOOLONG; return NULL; }
        strcpy(full, path);
    } else {
        char dir[PATH_MAX];
        if (dirfd == AT_FDCWD) {
            if (!getcwd(dir, sizeof dir)) return path;
        } else {
            char fdpath[64];
            snprintf(fdpath, sizeof fdpath, "/proc/self/fd/%d", dirfd);
            ssize_t n = readlink(fdpath, dir, sizeof dir - 1);
            if (n < 0) return path;
            dir[n] = 0;
        }
        if (snprintf(full, sizeof full, "%s/%s", dir, path) >= (int)sizeof full) {
            errno = ENAMETOOLONG; return NULL;
        }
    }
    if (!strstr(full, "/analytics/posthog.db") && !strstr(full, "/analytics/events.db") &&
        !strstr(full, "/CrashReportDB/")) return path;
    if (strstr(full, "/../") || !strcmp(full + strlen(full) - 3, "/..")) {
        errno = EINVAL; return NULL;
    }
    char root[80];
    snprintf(root, sizeof root, "/tmp/enginex-engine-volatile-%u", (unsigned)geteuid());
    if (!strncmp(full, root, strlen(root)) && full[strlen(root)] == '/') return path;
    if (mkdir(root, 0700) && errno != EEXIST) return NULL;
    struct stat st;
    if (lstat(root, &st) || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077)) {
        errno = EACCES; return NULL;
    }
    if (snprintf(out, PATH_MAX, "%s%s", root, full) >= PATH_MAX) {
        errno = ENAMETOOLONG; return NULL;
    }
    for (char *p = out + strlen(root) + 1; *p; p++) {
        if (*p != '/') continue;
        *p = 0;
        int failed = mkdir(out, 0700) && errno != EEXIST;
        *p = '/';
        if (failed) return NULL;
    }
    return out;
}

static const char *stems_processor_path(const char *path);

static void *openat_cache;
static int rbb_real_openat(int dirfd, const char *path, int flags, ...) {
    va_list ap;
    va_start(ap, flags);
    mode_t mode = ((flags & O_CREAT) || (flags & O_TMPFILE) == O_TMPFILE) ? va_arg(ap, mode_t) : 0;
    va_end(ap);
    int (*real)(int, const char *, int, ...) = next_symbol(&openat_cache, "openat");
    return real ? real(dirfd, path, flags, mode) : (int)syscall(SYS_openat, dirfd, path, flags, mode);
}

// A stick's file the rekordbox browse hook answers (sc_rbb_kind: letters only). 1 with *fd set when answered.
__attribute__((noinline))
static int rbb_try_open(int dirfd, const char *path, int flags, mode_t mode, int *fd) {
    switch (sc_rbb_kind(path)) {
    case SC_RBB_K_MDB:
        sc_rbb_note_path(path);
        return 0;
    case SC_RBB_K_RGB:
        if (!sc_rbb_is_active()) return 0;
        *fd = sc_rbb_open_rgb(path, flags);
        return *fd >= 0;
    case SC_RBB_K_ART:
        if (!sc_rbb_is_active()) return 0;
        *fd = sc_rbb_cover_open(rbb_real_openat, dirfd, path, flags, mode);
        return 1;
    default:
        return 0;
    }
}

static int redirected_open(int dirfd, const char *path, int flags, mode_t mode) {
    static void *cache;
    int (*real)(int, const char *, int, ...) = next_symbol(&cache, "openat");
    char mapped[PATH_MAX];
    if (is_engine()) {
        path = stems_processor_path(path);
        int rbb_fd = -1;
        if (hf_on(HF_RB_BRIDGE) && sc_rbb_path_has_media_prefix(path) && rbb_try_open(dirfd, path, flags, mode, &rbb_fd))
            return rbb_fd;
        int copied = sc_copy_profile_read(path, flags, UI_ROOT "/../settings-copy/usb-read",
                                         UI_ROOT "/../settings-copy/usb.profile", mapped, sizeof mapped);
        if (copied < 0) { errno = ESTALE; return -1; }
        if (copied && access(UI_ROOT "/safe-mode", F_OK)) path = mapped;
    }
    const char *target = volatile_path(dirfd, path, mapped);
    if (!target) return -1;
    if (target == mapped) dirfd = AT_FDCWD;
    return real ? real(dirfd, target, flags, mode) : (int)syscall(SYS_openat, dirfd, target, flags, mode);
}

#define OPEN_MODE(flags, ap) (((flags) & O_CREAT) || (((flags) & O_TMPFILE) == O_TMPFILE) ? va_arg(ap, mode_t) : 0)
#define OPEN_WRAPPER(fn, large) \
HF_INTERPOSE(HF_ALWAYS) \
int fn(const char *path, int flags, ...) { \
    va_list ap; va_start(ap, flags); mode_t mode = OPEN_MODE(flags, ap); va_end(ap); \
    return redirected_open(AT_FDCWD, path, flags | (large), mode); \
}
#define OPENAT_WRAPPER(fn, large) \
HF_INTERPOSE(HF_ALWAYS) \
int fn(int dirfd, const char *path, int flags, ...) { \
    va_list ap; va_start(ap, flags); mode_t mode = OPEN_MODE(flags, ap); va_end(ap); \
    return redirected_open(dirfd, path, flags | (large), mode); \
}
// Explicit assembler names also export both variants on Debian's default time64 ABI.
int hook_open(const char *, int, ...) __asm__("open");
int hook_open64(const char *, int, ...) __asm__("open64");
int hook_openat(int, const char *, int, ...) __asm__("openat");
int hook_openat64(int, const char *, int, ...) __asm__("openat64");
OPEN_WRAPPER(hook_open, 0)
OPEN_WRAPPER(hook_open64, O_LARGEFILE)
OPENAT_WRAPPER(hook_openat, 0)
OPENAT_WRAPPER(hook_openat64, O_LARGEFILE)

// Drive Removal Protection (drive_protect.h). Off, or in any other process: the real call, untouched.
// FileCachingThread's fdatasync every 2 MiB on its throw-away copy returns at once.
HF_INTERPOSE(HF_DRIVE_PROTECT)
int fdatasync(int fd) {
    if (dp_active() && sc_dp_is_temp_copy_fd(fd)) return 0;
    int (*real)(int) = next_symbol(&dp_fdatasync_cache, "fdatasync");
    return real ? real(fd) : (int)syscall(SYS_fdatasync, fd);
}

// The cache factory's space check on SC_DP_TEMP_DIR, in a call that makes a copy (the factory's note),
// sees available - headroom; a Link track's fetch and every other statvfs get the stock answer.
// "statvfs" is the native layout (32-bit counts on armhf), "statvfs64" always 64-bit.
struct dp_statvfs_native { unsigned long bsize, frsize, blocks, bfree, bavail; };
struct dp_statvfs_64 { unsigned long bsize, frsize; uint64_t blocks, bfree, bavail; };
static void dp_statvfs_note(uint64_t from, uint64_t to, uint64_t frsize) {
    static int noted;
    if (to < from && !__atomic_exchange_n(&noted, 1, __ATOMIC_RELAXED))
        fprintf(stderr, "engine-ui-hook: drive-protect: cache space check sees %llu of %llu MiB\n",
                (unsigned long long)(to * frsize >> 20), (unsigned long long)(from * frsize >> 20));
}
int hook_statvfs(const char *path, void *buf) __asm__("statvfs");
int hook_statvfs64(const char *path, void *buf) __asm__("statvfs64");
HF_INTERPOSE(HF_DRIVE_PROTECT)
int hook_statvfs(const char *path, void *buf) {
    int (*real)(const char *, void *) = next_symbol(&dp_statvfs_cache, "statvfs");
    int rc = real ? real(path, buf) : (errno = ENOSYS, -1);
    if (sc_dp_is_temp_dir(path) && sc_dp_take_copy_check() && !rc && buf && dp_active()) {
        struct dp_statvfs_native *s = buf;
        uint64_t from = s->bavail;
        s->bavail = (unsigned long)sc_dp_cache_bavail(s->blocks, s->bavail, s->frsize);
        dp_statvfs_note(from, s->bavail, s->frsize);
    }
    return rc;
}
HF_INTERPOSE(HF_DRIVE_PROTECT)
int hook_statvfs64(const char *path, void *buf) {
    int (*real)(const char *, void *) = next_symbol(&dp_statvfs64_cache, "statvfs64");
    int rc = real ? real(path, buf) : (errno = ENOSYS, -1);
    if (sc_dp_is_temp_dir(path) && sc_dp_take_copy_check() && !rc && buf && dp_active()) {
        struct dp_statvfs_64 *s = buf;
        uint64_t from = s->bavail;
        s->bavail = sc_dp_cache_bavail(s->blocks, s->bavail, s->frsize);
        dp_statvfs_note(from, s->bavail, s->frsize);
    }
    return rc;
}

static int crashpad(const char *file) {
    const char *base = file ? strrchr(file, '/') : NULL;
    return file && !strcmp(base ? base + 1 : file, "crashpad_handler") && hf_on(HF_TELEMETRY_BLOCK);
}

static void *access_cache;
static int raw_access(const char *path, int mode) {
    int (*real)(const char *, int) = next_symbol(&access_cache, "access");
    return real ? real(path, mode) : -1;
}

// The bundle lives in /data/enginex; a real pre-5.3.0.5 directory is read only
// before the first boot completes its one-time migration (BH-GF4-4).
#ifndef STEMS_ENGINEX_PROCESSOR
#define STEMS_ENGINEX_PROCESSOR "/data/enginex/bundle/stems-processor"
#endif
#ifndef STEMS_ENGINEX_BIN_PROCESSOR
#define STEMS_ENGINEX_BIN_PROCESSOR "/data/enginex/bundle/bin/stems-processor"
#endif
#ifndef STEMS_BUNDLE_PROCESSOR
#define STEMS_BUNDLE_PROCESSOR LEGACY_BUNDLE_PROCESSOR
#endif
#ifndef STEMS_BUNDLE_BIN_PROCESSOR
#define STEMS_BUNDLE_BIN_PROCESSOR LEGACY_BUNDLE_BIN_PROCESSOR
#endif

static const char *stems_processor_path(const char *path) {
    // AZ04 looks in the official add-on mount and /usr/Engine; redirect only while the stock binary is absent.
    if (path && (!strcmp(path, "/usr/local/bin/stems-processor") ||
                 !strcmp(path, "/usr/Engine/stems-processor") ||
                 !strcmp(path, "/secure-media/stems-processor/bin/stems-processor"))) {
        if (raw_access(path, X_OK) != 0 && hf_on(HF_STEMS)) {
            const char *const bundled[] = {STEMS_ENGINEX_PROCESSOR, STEMS_ENGINEX_BIN_PROCESSOR,
                                           STEMS_BUNDLE_PROCESSOR, STEMS_BUNDLE_BIN_PROCESSOR};
            for (size_t i = 0; i < sizeof bundled / sizeof *bundled; i++)
                if (raw_access(bundled[i], X_OK) == 0) return bundled[i];
        }
    }
    return path;
}

// Engine's own file first; a cover the stick does not have is there to read when the table maps it.
__attribute__((noinline))
static int rbb_try_access(const char *path, int mode, int (*real)(const char *, int)) {
    int kind = sc_rbb_kind(path);
    if (kind == SC_RBB_K_RGB && sc_rbb_is_active() && sc_rbb_access_rgb(path, mode)) return 0;
    return kind == SC_RBB_K_ART ? sc_rbb_cover_access(real, path, mode) : real(path, mode);
}

HF_INTERPOSE(HF_ALWAYS)
int access(const char *path, int mode) {
    int (*real)(const char *, int) = next_symbol(&access_cache, "access");
    if (!real) { errno = ENOSYS; return -1; }
    if (is_engine()) {
        path = stems_processor_path(path);
        if (hf_on(HF_RB_BRIDGE) && sc_rbb_path_has_media_prefix(path)) {
            return rbb_try_access(path, mode, real);
        }
    }
    return real(path, mode);
}

// Engine's own file first; for a cover the stick does not have, the picture's stat (its last component no symlink,
// a stock cover's size) when the table maps it.
__attribute__((noinline))
static int rbb_try_statx(int dirfd, const char *path, int flags, unsigned int mask, struct statx *buf,
                         int (*real)(int, const char *, int, unsigned int, struct statx *)) {
    int kind = sc_rbb_kind(path);
#ifdef STATX_BASIC_STATS
    if (kind == SC_RBB_K_RGB && sc_rbb_is_active() && sc_rbb_statx_rgb(path, buf)) return 0;
    if (kind == SC_RBB_K_ART) return sc_rbb_cover_statx(real, dirfd, path, flags, mask, buf);
#endif
    return real(dirfd, path, flags, mask, buf);
}

static void *statx_cache;
HF_INTERPOSE(HF_ALWAYS)
int statx(int dirfd, const char *path, int flags, unsigned int mask, struct statx *buf) {
    int (*real)(int, const char *, int, unsigned int, struct statx *) = next_symbol(&statx_cache, "statx");
    if (!real) { errno = ENOSYS; return -1; }
    if (is_engine()) {
        path = stems_processor_path(path);
        if (hf_on(HF_RB_BRIDGE) && sc_rbb_path_has_media_prefix(path)) {
            return rbb_try_statx(dirfd, path, flags, mask, buf, real);
        }
    }
    return real(dirfd, path, flags, mask, buf);
}

// A rekordbox cover's canonical name, after the real realpath failed with ENOENT (sc_rbb_canonical_artwork): Engine's
// library thread canonicalises a cover through Qt (__realpath_chk) before it serves it over Link. glibc's realpath
// reads links through its internal readlink, so only the entry points can answer it. resolved NULL: malloc'd, as glibc.
__attribute__((noinline))
static char *rbb_realpath_artwork(const char *path, char *resolved, size_t cap) {
    if (!is_engine() || !hf_on(HF_RB_BRIDGE) || sc_rbb_kind(path) != SC_RBB_K_ART || !sc_rbb_is_active()) return NULL;
    size_t n = sc_rbb_canonical_artwork(path);
    if (!n || (resolved && cap <= n)) return NULL;
    char *out = resolved ? resolved : malloc(n + 1);
    if (!out) return NULL;
    memcpy(out, path, n + 1);
    return out;
}

static char *rbb_realpath_after(int saved, char *got, const char *path, char *resolved, size_t cap) {
    if (got || errno != ENOENT) return got;
    char *art = rbb_realpath_artwork(path, resolved, cap);
    errno = art ? saved : ENOENT;
    return art;
}

HF_INTERPOSE(HF_ALWAYS)
char *realpath(const char *restrict path, char *restrict resolved) {
    char *(*real)(const char *, char *) = next_symbol(&realpath_cache, "realpath");
    if (!real) { errno = ENOSYS; return NULL; }
    int saved = errno;
    return rbb_realpath_after(saved, real(path, resolved), path, resolved, PATH_MAX);
}

static void *realpath_chk_cache;
HF_INTERPOSE(HF_ALWAYS)
char *__realpath_chk(const char *path, char *resolved, size_t resolvedlen) {
    char *(*real)(const char *, char *, size_t) = next_symbol(&realpath_chk_cache, "__realpath_chk");
    if (!real) { errno = ENOSYS; return NULL; }
    int saved = errno;
    return rbb_realpath_after(saved, real(path, resolved, resolvedlen), path, resolved, resolvedlen);
}

static void *canonicalize_cache;
HF_INTERPOSE(HF_ALWAYS)
char *canonicalize_file_name(const char *path) {
    char *(*real)(const char *) = next_symbol(&canonicalize_cache, "canonicalize_file_name");
    if (!real) { errno = ENOSYS; return NULL; }
    int saved = errno;
    return rbb_realpath_after(saved, real(path), path, NULL, 0);
}

// As rbb_try_statx. The buffer's layout is the caller's (stat, stat64 or the time64 one), so the picture is checked
// with fstatat and Engine's own stat call then fills it.
__attribute__((noinline))
static int rbb_try_stems_stat(const char *name, const char *path, struct stat *buf,
                              int (*real)(const char *, struct stat *)) {
    int kind = sc_rbb_kind(path);
    if (kind == SC_RBB_K_RGB && sc_rbb_is_active() && (sizeof(void *) == 8 || !strcmp(name, "__stat64_time64")) &&
        sc_rbb_stat_rgb(path, buf))
        return 0;
    return kind == SC_RBB_K_ART ? sc_rbb_cover_stat(real, path, buf) : real(path, buf);
}

// Engine's Stems launcher (5.3.0-sclive4 0xc1ffe0) looks the processor up with
// std::filesystem::status() before it spawns it, and prints "could not find ... in
// path" and starts nothing when that fails. libstdc++ runs status() through stat:
// __stat64_time64 on the deck's armhf time64 ABI, stat on AArch64.
static int stems_stat(void **cache, const char *name, const char *path, struct stat *buf) {
    int (*real)(const char *, struct stat *) = next_symbol(cache, name);
    if (!real) { errno = ENOSYS; return -1; }
    if (is_engine()) {
        path = stems_processor_path(path);
        if (hf_on(HF_RB_BRIDGE) && sc_rbb_path_has_media_prefix(path)) {
            return rbb_try_stems_stat(name, path, buf, real);
        }
    }
    return real(path, buf);
}
#define STAT_WRAPPER(fn, name) \
HF_INTERPOSE(HF_ALWAYS) \
int fn(const char *path, struct stat *buf) { static void *cache; return stems_stat(&cache, name, path, buf); }
int hook_stat(const char *, struct stat *) __asm__("stat");
int hook_stat64(const char *, struct stat *) __asm__("stat64");
int hook_stat64_time64(const char *, struct stat *) __asm__("__stat64_time64");
STAT_WRAPPER(hook_stat, "stat")
STAT_WRAPPER(hook_stat64, "stat64")
STAT_WRAPPER(hook_stat64_time64, "__stat64_time64")

HF_INTERPOSE(HF_ALWAYS)
int posix_spawn(pid_t *pid, const char *path, const posix_spawn_file_actions_t *actions,
                const posix_spawnattr_t *attr, char *const argv[], char *const envp[]) {
    static void *cache;
    if (is_engine()) {
        if (crashpad(path)) return ENOENT; // Never return success with a fabricated PID.
        path = stems_processor_path(path);
    }
    int (*real)(pid_t *, const char *, const posix_spawn_file_actions_t *,
                const posix_spawnattr_t *, char *const [], char *const []) = next_symbol(&cache, "posix_spawn");
    return real ? real(pid, path, actions, attr, argv, envp) : ENOSYS;
}

HF_INTERPOSE(HF_ALWAYS)
int execve(const char *path, char *const argv[], char *const envp[]) {
    static void *cache;
    if (is_engine()) {
        if (crashpad(path)) { errno = ENOENT; return -1; }
        path = stems_processor_path(path);
    }
    int (*real)(const char *, char *const [], char *const []) = next_symbol(&cache, "execve");
    if (real) return real(path, argv, envp);
    errno = ENOSYS; return -1;
}

HF_INTERPOSE(HF_ALWAYS)
int execv(const char *path, char *const argv[]) {
    extern char **environ;
    return execve(path, argv, environ);
}

// Engine's RenderStemsJob sets thread affinity to CPU cores that exist on 6/8-core models
// (e.g. CPU 4/5), but on the 4-core SC5000 (cores 0..3) pthread_setaffinity_np fails with
// EINVAL, causing Engine to call QMessageLogger::fatal("Failed setting CPU Affinity") and abort.
HF_INTERPOSE(HF_THREAD_TUNING)
int pthread_setaffinity_np(pthread_t thread, size_t cpusetsize, const cpu_set_t *cpuset) {
    static void *cache;
    int (*real_fn)(pthread_t, size_t, const cpu_set_t *) = next_symbol(&cache, "pthread_setaffinity_np");
    if (!real_fn) return ENOSYS;
    int res = real_fn(thread, cpusetsize, cpuset);
    if (!is_engine()) return res;
    if (res == EINVAL) {
        cpu_set_t fallback;
        if (engine_cpus_ready) fallback = engine_cpus;
        else if (sched_getaffinity(0, sizeof fallback, &fallback)) return res;
        res = real_fn(thread, sizeof fallback, &fallback);
    }
    char name[16];
    // The EINVAL fallback above keeps Engine alive on 4-core decks: never switchable.
    if (!res && hf_on(HF_THREAD_TUNING) && !pthread_getname_np(thread, name, sizeof name)) {
        int kind = thread_class(name);
        if (kind) res = guard_affinity(thread, kind);
    }
    return res;
}

HF_INTERPOSE(HF_THREAD_TUNING)
int pthread_getaffinity_np(pthread_t thread, size_t cpusetsize, cpu_set_t *cpuset) {
    static void *cache;
    int (*real_fn)(pthread_t, size_t, cpu_set_t *) = next_symbol(&cache, "pthread_getaffinity_np");
    if (!real_fn) return ENOSYS;
    int res = real_fn(thread, cpusetsize, cpuset);
    return res;
}

// #197: Engine's stems writer (RenderStemsJob, thread StemRender) takes a LAN renderer's finished AAC packets
// instead of encoding the 8 stem planes itself (stems_encode.h). Engine still muxes, encrypts and places the file.
// Every other encoder, decoder and process is passed straight through.
static int se_allowed(void) { return is_engine() && hf_on(HF_STEMS_ENCODE); }

HF_INTERPOSE(HF_STEMS_ENCODE)
int avcodec_open2(void *ctx, const void *codec, void **options) {
    static void *ro, *rs, *rr, *rf;
    void *real = next_symbol(&ro, "avcodec_open2");
    if (!real) return -ENOSYS;
    return se_open2(ctx, codec, options, real, next_symbol(&rs, "avcodec_send_frame"),
                    next_symbol(&rr, "avcodec_receive_packet"), next_symbol(&rf, "avcodec_free_context"));
}

HF_INTERPOSE(HF_STEMS_ENCODE)
int avcodec_send_frame(void *ctx, const void *frame) {
    static void *cache;
    void *real = next_symbol(&cache, "avcodec_send_frame");
    return real ? se_send_frame(ctx, frame, real) : -ENOSYS;
}

HF_INTERPOSE(HF_STEMS_ENCODE)
int avcodec_receive_packet(void *ctx, void *pkt) {
    static void *cache;
    void *real = next_symbol(&cache, "avcodec_receive_packet");
    return real ? se_receive_packet(ctx, pkt, real) : -ENOSYS;
}

// #61 / #67: One-shot ALSA boot loader for SC LIVE 4 (inmusic,jp21) and devices
// with read-only root filesystems where LD_PRELOAD cannot be placed in rootfs.
HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int enginex_alsa_boot_hook(void *root, void *config, void **dst, void *private_data) {
    (void)root;
    (void)config;
    (void)private_data;
    if (dst) *dst = NULL;
    if (g_hook_initialized) return 0;
    if (!is_engine()) return 0;
    if (access("/run/enginex-alsa-reexec.once", F_OK) == 0) return 0;

    int fd = open("/run/enginex-alsa-reexec.once", O_CREAT | O_WRONLY | O_TRUNC, 0644);
    if (fd >= 0) close(fd);

    fprintf(stderr, "engine-ui-hook: ALSA one-shot boot hook triggered; activating EngineX OS\n");
    pid_t pid = fork();
    if (pid == 0) {
        setsid();
        int devnull = open("/dev/null", O_RDWR);
        if (devnull >= 0) {
            dup2(devnull, 0);
            dup2(devnull, 1);
            dup2(devnull, 2);
            if (devnull > 2) close(devnull);
        }
        unsetenv("LD_PRELOAD");
        // An installed pre-5.3.0.5 ALSA configuration can enter the one-time
        // activator before its real data directory has moved to the current path.
        const char *activate = "/data/enginex/bundle/boot-activate.sh";
        if (access(activate, R_OK) != 0) activate = LEGACY_BOOT_ACTIVATE;
        char *const argv[] = {"/bin/sh", (char *)activate, NULL};
        execv("/bin/sh", argv);
        _exit(1);
    }
    return 0;
}

HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int snd_config_hook_enginex_alsa_boot_hook(void *root, void *config, void **dst, void *private_data) {
    return enginex_alsa_boot_hook(root, config, dst, private_data);
}

__attribute__((used, visibility("default")))
const char _enginex_alsa_boot_hook_dlsym_config_hook_001[] = "ALSA_0.9";
__attribute__((used, visibility("default")))
const char _snd_config_hook_enginex_alsa_boot_hook_dlsym_config_hook_001[] = "ALSA_0.9";

// ---- #119: second-generation *-Update.img (EngineX data bundle in an image-shaped file) ----
//
// <PREFIX>-<VERSION>-EngineX-OS-<Model>-Update.img is a 128-byte header
// ("ENGINEX_DATA_BUNDLE_IMG_V1\n<sha256 hex>\n<prefix>\n<version>\n", NUL padded) plus the
// Data-Bundle .tar.gz. These decks check the AZ0x signature in software, so the stock updater
// would refuse it. The hooks below make az01-update / planck-remote-screen accept such a file
// after checking its SHA-256 (integrity only, not a signature), and only ever write /data/enginex.
// The child processes of Scripts/engine inherit this LD_PRELOAD, so the updater and the
// Factory Reset path (az01-update --erase-data) see the hooks.
#define ENGINEX_IMG_MAGIC "ENGINEX_DATA_BUNDLE_IMG_V1\n"
#define ENGINEX_IMG_MAGIC_LEN 27
#define ENGINEX_IMG_HEADER 128
#define ENGINEX_DATA_DIR "/data/enginex"
#define ENGINEX_ERR_BAD_IMAGE (-13)

enum { IMG_NONE = 0, IMG_OK = 1, IMG_BAD = -1 };

typedef struct {
    uint32_t h[8];
    uint64_t len;
    uint8_t buf[64];
    size_t n;
} sha256_ctx;

static const uint32_t sha256_k[64] = {
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2};

#define ROR32(x, n) (((x) >> (n)) | ((x) << (32 - (n))))

static void sha256_block(sha256_ctx *c, const uint8_t *p) {
    uint32_t w[64], a, b, cc, d, e, f, g, h;
    for (int i = 0; i < 16; i++) w[i] = be32(p + 4 * i);
    for (int i = 16; i < 64; i++) {
        uint32_t s0 = ROR32(w[i - 15], 7) ^ ROR32(w[i - 15], 18) ^ (w[i - 15] >> 3);
        uint32_t s1 = ROR32(w[i - 2], 17) ^ ROR32(w[i - 2], 19) ^ (w[i - 2] >> 10);
        w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    a = c->h[0]; b = c->h[1]; cc = c->h[2]; d = c->h[3]; e = c->h[4]; f = c->h[5]; g = c->h[6]; h = c->h[7];
    for (int i = 0; i < 64; i++) {
        uint32_t t1 = h + (ROR32(e, 6) ^ ROR32(e, 11) ^ ROR32(e, 25)) + ((e & f) ^ (~e & g)) + sha256_k[i] + w[i];
        uint32_t t2 = (ROR32(a, 2) ^ ROR32(a, 13) ^ ROR32(a, 22)) + ((a & b) ^ (a & cc) ^ (b & cc));
        h = g; g = f; f = e; e = d + t1; d = cc; cc = b; b = a; a = t1 + t2;
    }
    c->h[0] += a; c->h[1] += b; c->h[2] += cc; c->h[3] += d; c->h[4] += e; c->h[5] += f; c->h[6] += g; c->h[7] += h;
}

static void sha256_init(sha256_ctx *c) {
    static const uint32_t iv[8] = {0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19};
    memcpy(c->h, iv, sizeof iv);
    c->len = 0;
    c->n = 0;
}

static void sha256_update(sha256_ctx *c, const uint8_t *p, size_t len) {
    c->len += len;
    while (len) {
        size_t k = 64 - c->n < len ? 64 - c->n : len;
        memcpy(c->buf + c->n, p, k);
        c->n += k; p += k; len -= k;
        if (c->n == 64) { sha256_block(c, c->buf); c->n = 0; }
    }
}

static void sha256_final(sha256_ctx *c, char hex[65]) {
    uint64_t bits = c->len * 8;
    uint8_t pad = 0x80, zero = 0, lenbe[8];
    sha256_update(c, &pad, 1);
    while (c->n != 56) sha256_update(c, &zero, 1);
    for (int i = 0; i < 8; i++) lenbe[i] = (uint8_t)(bits >> (56 - 8 * i));
    sha256_update(c, lenbe, 8);
    for (int i = 0; i < 8; i++) snprintf(hex + 8 * i, 9, "%08x", c->h[i]);
}

static ssize_t read_retry(int fd, void *buf, size_t count) {
    ssize_t n;
    do {
        n = read(fd, buf, count);
    } while (n < 0 && errno == EINTR);
    return n;
}

static size_t read_full(int fd, uint8_t *buf, size_t count) {
    size_t total = 0;
    while (total < count) {
        ssize_t n = read_retry(fd, buf + total, count - total);
        if (n <= 0) break;
        total += (size_t)n;
    }
    return total;
}

// The model prefix this deck's images carry (SC5000, SCLIVE4, ...), from the device tree, or ""
// when the board is not one of ours. BH-G2-1: the check below compared only the payload digest, so
// a SYSTEM ONE (arm64) image installed on an SC LIVE 4 (armhf) and the reverse.
static const char *enginex_compatible_path = "/sys/firmware/devicetree/base/compatible";
static void enginex_device_prefix(char out[32]) {
    static const char *const boards[][2] = {
        {"inmusic,jp07", "SC5000"}, {"inmusic,jp08", "SC5000M"}, {"inmusic,jp11", "PRIMEGO"},
        {"inmusic,jp13", "SC6000"}, {"inmusic,jp14", "SC6000M"}, {"inmusic,jc11", "PRIME4"},
        {"inmusic,jc16", "PRIME2"}, {"inmusic,nh08", "MIXSTREAMPRO"}, {"inmusic,jp21", "SCLIVE4"},
        {"inmusic,jp20", "SCLIVE2"}, {"inmusic,jc11s", "PRIME4PLUS"}, {"inmusic,jp11s", "PRIMEGOPLUS"},
        {"inmusic,nh08s", "MIXSTREAMPROPLUS"}, {"inmusic,nh10", "MIXSTREAMPROGO"},
        {"inmusic,jp24", "PRIME4G2"}, {"inmusic,rmz2", "SYSTEMONE"}};
    char buf[512];
    out[0] = 0;
    int fd = open(enginex_compatible_path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return;
    size_t n = read_full(fd, (uint8_t *)buf, sizeof buf - 1);
    close(fd);
    buf[n] = 0;
    for (size_t off = 0; off < n; off += strlen(buf + off) + 1)
        for (size_t i = 0; i < sizeof boards / sizeof *boards; i++)
            if (!strcmp(buf + off, boards[i][0])) { snprintf(out, 32, "%s", boards[i][1]); return; }
}

// The header's prefix line (after the digest) names this deck's model.
static int enginex_img_for_this_deck(const uint8_t head[ENGINEX_IMG_HEADER]) {
    char device[32], want[32] = "";
    const char *p = (const char *)head + ENGINEX_IMG_MAGIC_LEN + 65;
    const char *nl = memchr(p, '\n', (size_t)((const char *)head + ENGINEX_IMG_HEADER - p)); // bounded: the header need not hold a NUL
    size_t len = nl ? (size_t)(nl - p) : 0;
    if (len == 0 || len >= sizeof want || memchr(p, 0, len)) return 0;
    memcpy(want, p, len);
    enginex_device_prefix(device);
    if (!*device || strcmp(device, want)) {
        fprintf(stderr, "engine-ui-hook: refusing an EngineX image for %s on %s\n", want, *device ? device : "an unknown board");
        return 0;
    }
    return 1;
}

// IMG_NONE: not an EngineX data bundle at all. IMG_BAD: it claims to be one but has no V1 header,
// is truncated, its payload SHA-256 differs from the header's, or it is for another model.
// IMG_OK: header and payload agree and the image is for this deck.
static int enginex_img_check(const char *path) {
    uint8_t head[ENGINEX_IMG_HEADER];
    int fd = path ? open(path, O_RDONLY | O_CLOEXEC) : -1;
    if (fd < 0) return IMG_NONE;
    size_t n = read_full(fd, head, sizeof head);
    if (n < 19 || memcmp(head, "ENGINEX_DATA_BUNDLE", 19) != 0) { close(fd); return IMG_NONE; }
    int ok = n == ENGINEX_IMG_HEADER && memcmp(head, ENGINEX_IMG_MAGIC, ENGINEX_IMG_MAGIC_LEN) == 0 &&
             head[ENGINEX_IMG_MAGIC_LEN + 64] == '\n';
    sha256_ctx c;
    char hex[65];
    uint8_t buf[16384];
    size_t payload = 0;
    if (ok) {
        sha256_init(&c);
        ssize_t r;
        while ((r = read_retry(fd, buf, sizeof buf)) > 0) {
            sha256_update(&c, buf, (size_t)r);
            payload += (size_t)r;
        }
        if (r < 0 || payload == 0) ok = 0;
    }
    close(fd);
    if (!ok) return IMG_BAD;
    sha256_final(&c, hex);
    if (strncasecmp(hex, (const char *)head + ENGINEX_IMG_MAGIC_LEN, 64) != 0) return IMG_BAD;
    return enginex_img_for_this_deck(head) ? IMG_OK : IMG_BAD;
}

static int enginex_gen2_locked(void) {
    const char *root = getenv("ENGINEX_TEST_DATA_ROOT");
    if (root && *root) {
        char path[PATH_MAX];
        snprintf(path, sizeof path, "%s/enginex/gen2-locked", root);
        return access(path, F_OK) == 0;
    }
    return access(ENGINEX_DATA_DIR "/gen2-locked", F_OK) == 0;
}

static uint64_t enginex_dummy_img[16];
static int enginex_img_state = IMG_NONE;  // result of the last az01_open_image on an EngineX image

// az01_download_image / az01-update --file: open -> set_onboard_key_lookup -> verify -> close -> apply.
// The stand-in handle is never given to the real library.
HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int az01_open_image(const char *path, void **img_out) {
    int state = enginex_img_check(path);
    if (state != IMG_NONE) {
        if (!img_out) return ENGINEX_ERR_BAD_IMAGE;
        __atomic_store_n(&enginex_img_state, state, __ATOMIC_RELEASE);
        *img_out = enginex_dummy_img;
        return 0;
    }
    static void *orig_fn = NULL;
    int (*fn)(const char *, void **) = next_symbol(&orig_fn, "az01_open_image");
    return fn ? fn(path, img_out) : -1;
}

HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int az01_image_set_onboard_key_lookup(void *img) {
    if (img == (void *)enginex_dummy_img) return 0;
    static void *orig_fn = NULL;
    int (*fn)(void *) = next_symbol(&orig_fn, "az01_image_set_onboard_key_lookup");
    return fn ? fn(img) : -1;
}

HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int az01_verify_image(void *img, int flags) {
    if (img == (void *)enginex_dummy_img) {
        int state = __atomic_load_n(&enginex_img_state, __ATOMIC_ACQUIRE);
        return state == IMG_OK && !enginex_gen2_locked() ? 0 : ENGINEX_ERR_BAD_IMAGE;
    }
    static void *orig_fn = NULL;
    int (*fn)(void *, int) = next_symbol(&orig_fn, "az01_verify_image");
    return fn ? fn(img, flags) : -1;
}

HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int az01_close_image(void *img) {
    if (img == (void *)enginex_dummy_img) {
        __atomic_store_n(&enginex_img_state, IMG_NONE, __ATOMIC_RELEASE);
        return 0;
    }
    static void *orig_fn = NULL;
    int (*fn)(void *) = next_symbol(&orig_fn, "az01_close_image");
    return fn ? fn(img) : -1;
}

static int run_wait(const char *prog, char *const argv[]) {
    pid_t pid = fork();
    if (pid == 0) {
        unsetenv("LD_PRELOAD");
        execv(prog, argv);
        _exit(127);
    }
    if (pid < 0) return -1;
    int status = 0;
    pid_t rc;
    do {
        rc = waitpid(pid, &status, 0);
    } while (rc < 0 && errno == EINTR);
    return rc == pid && WIFEXITED(status) ? WEXITSTATUS(status) : -1;
}

static void enginex_reboot(void) {
    sync();
    char *const argv[] = {"systemctl", "reboot", NULL};
    if (run_wait("/bin/systemctl", argv) != 0)
        run_wait("/usr/bin/systemctl", argv);
}

// Intercepts az01_apply_image for EngineX data bundles; everything else goes to the stock updater.
HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int az01_apply_image(const char *path, int flags) {
    int state = enginex_img_check(path);
    if (state == IMG_BAD) return ENGINEX_ERR_BAD_IMAGE;
    if (state == IMG_OK) {
        if (enginex_gen2_locked()) return ENGINEX_ERR_BAD_IMAGE;
        fprintf(stderr, "engine-ui-hook: intercepted az01_apply_image with an EngineX data bundle image (%s)\n", path);
        const char *test_root = getenv("ENGINEX_TEST_DATA_ROOT");
        int testing = test_root && *test_root;
        char custom_dir[PATH_MAX] = "";
        if (testing) {
            snprintf(custom_dir, sizeof custom_dir, "%s/enginex", test_root);
        }
        // Unpack beside the install (the /tmp tmpfs is small). The installed suite holds
        // the upgrade lock and refuses older bundles before their installer can run.
        static const char script[] =
            "set -e; d=\"${2:-" ENGINEX_DATA_DIR "}\"; "
            "[ -z \"$2\" ] || export ENGINEX_CUSTOM=\"$d\" ENGINEX_ALSA_OVERLAY=\"$d/alsa-conf.d\"; "
            "mkdir -p \"$d\"; w=$(mktemp -d \"$d/.ota-img.XXXXXX\"); trap 'rm -rf \"$w\"' 0; "
            "tail -c +129 \"$1\" | tar -xzf - -C \"$w\"; t=$(echo \"$w\"/*); "
            "\"$d/bundle/bin/enginex-suite\" leave install \"$t\"";
        char *const argv[] = {"sh", "-c", (char *)script, "sh", (char *)path, custom_dir, NULL};
        if (run_wait("/bin/sh", argv) != 0) return -1;
        if (flags & 1) unlink(path);
        if (!testing) enginex_reboot();
        return 0;
    }
    typedef int (*az01_apply_fn)(const char *, int);
    static void *orig_fn = NULL;
    az01_apply_fn fn = (az01_apply_fn)next_symbol(&orig_fn, "az01_apply_image");
    if (fn) {
        return fn(path, flags);
    }
    return -1;
}

// Removes path (a file, a symlink itself, or a directory tree on root_dev) without following symlinks
// or crossing a mount point (a mount point is left alone, not a failure). -1 when something could not
// be removed: the name is logged, never the contents (BH-G2-6).
static int rm_tree(int parent, const char *name, dev_t root_dev) {
    if (unlinkat(parent, name, 0) == 0 || errno == ENOENT) return 0;
    int unlink_err = errno;
    struct stat st;
    if (fstatat(parent, name, &st, AT_SYMLINK_NOFOLLOW) != 0) return errno == ENOENT ? 0 : -1;
    if (st.st_dev != root_dev) return 0;
    if (!S_ISDIR(st.st_mode)) {
        fprintf(stderr, "engine-ui-hook: Factory Reset could not remove %s: %s\n", name, strerror(unlink_err));
        return -1;
    }
    int failed = 0;
    int fd = openat(parent, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd >= 0) {
        if (fstat(fd, &st) == 0 && st.st_dev == root_dev) {
            DIR *d = fdopendir(fd);
            if (d) {
                struct dirent *e;
                errno = 0;
                while ((e = readdir(d)) != NULL) {
                    if (strcmp(e->d_name, ".") && strcmp(e->d_name, "..")) failed |= rm_tree(dirfd(d), e->d_name, root_dev);
                    errno = 0;
                }
                if (errno) failed = -1;
                closedir(d);
            } else {
                close(fd);
                failed = -1;
            }
        } else {
            close(fd);
            return 0;  // became a mount point
        }
    }
    if (unlinkat(parent, name, AT_REMOVEDIR) != 0 && errno != ENOENT) {
        if (!failed) fprintf(stderr, "engine-ui-hook: Factory Reset could not remove %s: %s\n", name, strerror(errno));
        return -1;
    }
    return failed ? -1 : 0;
}

// Factory Reset on a /data-bundle deck: wipes the user's data and EngineX's own settings but keeps
// the installed bundle, UI packs, version, unlock flag, SSH keys and /data/system, so EngineX OS
// survives. Current data and a not-yet-migrated real data directory are preserved.
// ENGINEX_TEST_DATA_ROOT redirects /data (and skips the reboot) for the unit test.
HF_INTERPOSE(HF_ALWAYS)
__attribute__((visibility("default")))
int az01_erase_data_partition(void) {
    const char *root = getenv("ENGINEX_TEST_DATA_ROOT");
    int testing = root && *root;
    if (!testing) root = "/data";
    char probe_boot[PATH_MAX], probe_inst[PATH_MAX];
    snprintf(probe_boot, sizeof probe_boot, "%s/enginex/bundle/boot-activate.sh", root);
    snprintf(probe_inst, sizeof probe_inst, "%s/enginex/bundle/install.sh", root);
    if (getenv("ENGINEX_TEST_PASSTHROUGH_ERASE") ||
        (access(probe_boot, F_OK) != 0 && access(probe_inst, F_OK) != 0) ||
        access("/usr/share/enginex/enginex-suite.xz", F_OK) == 0) {
        // 1st-gen: EngineX lives in the rootfs and enginex-prepare restores it after the stock erase.
        static void *orig_fn = NULL;
        int (*fn)(void) = next_symbol(&orig_fn, "az01_erase_data_partition");
        return fn ? fn() : -1;
    }
    int rootfd = open(root, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (rootfd < 0) return -1;
    struct stat root_st;
    if (fstat(rootfd, &root_st) != 0) { close(rootfd); return -1; }
    DIR *d = fdopendir(rootfd);
    if (!d) { close(rootfd); return -1; }
    static const char *const keep[] = {"enginex", "system", LEGACY_DATA_NAME, "lost+found"};
    int failed = 0;
    struct dirent *e;
    while ((e = readdir(d)) != NULL) {
        int skip = !strcmp(e->d_name, ".") || !strcmp(e->d_name, "..");
        for (size_t i = 0; i < sizeof keep / sizeof *keep; i++) skip |= !strcmp(e->d_name, keep[i]);
        if (!skip && rm_tree(rootfd, e->d_name, root_st.st_dev)) failed = -1;
    }
    int ef = openat(rootfd, "enginex", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (ef >= 0) {
        static const char *const gone[] = {
            "state", "mods", "Stream", "shadow-v3", "ui-scale.env", "ssh-config.json", "mounts.json", "automix.json",
            "ui/settings.conf", "ui/views.json", "ui/mods-overlay", "ui/mods-quarantined",
            "ui/safe-mode", "ui/boot-count", "ui/boot-token", "ui/last-crash", "ui/running-sentinel"};
        for (size_t i = 0; i < sizeof gone / sizeof *gone; i++)
            if (rm_tree(ef, gone[i], root_st.st_dev)) failed = -1;
        static const char *const fresh[] = {"state", "mods"};
        for (size_t i = 0; i < sizeof fresh / sizeof *fresh; i++)
            if (mkdirat(ef, fresh[i], 0755) != 0 && errno != EEXIST) failed = -1;
        close(ef);
    }
    closedir(d);
    // BH-G2-6: a reset that left user data behind (read-only or failing /data) is reported as failed,
    // not as success with a reboot; Engine shows the error and the deck keeps running.
    if (failed) {
        fprintf(stderr, "engine-ui-hook: Factory Reset failed: user data is still on %s\n", root);
        sync();
        return -1;
    }
    if (!testing) enginex_reboot();
    else sync();
    return 0;
}

#define ENGINEX_EXPORT_LEGACY_ALSA
#include "../legacy_names.h"
