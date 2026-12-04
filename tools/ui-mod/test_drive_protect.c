/* Drive Removal Protection (drive_protect.h and its hook paths in engine_ui_hook.c).
 * Native on an ARM build host; the Engine images are optional and checked when given:
 *   armhf:   arm-linux-gnueabihf-gcc -O2 -Wall -Wextra -Werror tools/ui-mod/test_drive_protect.c -ldl -lpthread -lm \
 *              -o /tmp/test_drive_protect32 && /tmp/test_drive_protect32 <5.4.0 Engine> <5.4.0-sclive4 Engine>
 *   aarch64: gcc -O2 -Wall -Wextra -Werror tools/ui-mod/test_drive_protect.c -ldl -lpthread -lm \
 *              -o /tmp/test_drive_protect64 && /tmp/test_drive_protect64 <5.4.0-az04 Engine>
 * Engine images: <firmware lab>/re-library/inputs/engine-5.4.0-{gen1,sclive4,az04}. */
#define ENGINE_UI_HOOK_TEST
int hook_test_engine = 1;
#define SC_DP_TEST_ROOT "/tmp/enginex-test-drive-protect"
#define SC_DP_TEMP_DIR SC_DP_TEST_ROOT "/inMusicTempFiles"
static char stems_bundle_file[4096], stems_bin_file[4096];
#define STEMS_BUNDLE_PROCESSOR stems_bundle_file
#define STEMS_BUNDLE_BIN_PROCESSOR stems_bin_file
static char stems_no_enginex[1];
#define STEMS_ENGINEX_PROCESSOR stems_no_enginex
#define STEMS_ENGINEX_BIN_PROCESSOR stems_no_enginex
#include "engine_ui_hook.c"
#include <assert.h>
#include <sys/mman.h>

#define MiB (1ULL << 20)

__attribute__((unused)) static uint64_t quad(const void *p) { uint64_t v; memcpy(&v, p, 8); return v; }

/* ------------------------------------------------------------------ policy */
static void test_policy(void) {
    assert(sc_dp_headroom(8192 * MiB) == 256 * MiB);  /* big /data: 256 MiB */
    assert(sc_dp_headroom(1024 * MiB) == 256 * MiB);  /* a quarter is exactly 256 MiB */
    assert(sc_dp_headroom(200 * MiB) == 50 * MiB);    /* unexpanded AZ04 /data: a quarter */

    /* What the stock check of a copy sees; stock copies when this >= the track size. */
    assert(sc_dp_cache_avail(8192 * MiB, 4096 * MiB) == 3840 * MiB);          /* plenty: only the headroom */
    assert(sc_dp_cache_avail(8192 * MiB, (256 + 100) * MiB) == 100 * MiB);    /* the headroom bites */
    assert(sc_dp_cache_avail(8192 * MiB, 256 * MiB) == 0);                    /* exactly the headroom */
    assert(sc_dp_cache_avail(8192 * MiB, 10 * MiB) == 0);                     /* below the headroom */
    assert(sc_dp_cache_avail(200 * MiB, 120 * MiB) == 70 * MiB);              /* small /data, quarter headroom */
    /* No limit on the copy itself: a track above 150 MiB copies when the room is there, as in stock. */
    uint64_t seen = sc_dp_cache_avail(8192 * MiB, 4096 * MiB);
    assert(seen >= 150 * MiB + 1 && seen >= 1024 * MiB);
    /* A track whose copy leaves exactly the headroom copies; one byte bigger does not. */
    seen = sc_dp_cache_avail(8192 * MiB, (256 + 40) * MiB);
    assert(seen >= 40 * MiB && !(seen >= 40 * MiB + 1));

    /* In 4 KiB blocks, rounded down, never above the real value. */
    assert(sc_dp_cache_bavail(8192 * 256, 4096 * 256, 4096) == 3840 * 256);
    assert(sc_dp_cache_bavail(8192 * 256, 1, 4096) == 0);
    assert(sc_dp_cache_bavail(10, 7, 0) == 7);
    assert(sc_dp_cache_bavail(8192 * 256, 300 * 256 + 3, 4096) == 44 * 256 + 3);

    /* The factory's note: a copy (mode 0) once, taken by one space check; a Link track's fetch never. */
    sc_dp_note_cache_mode(0);
    assert(sc_dp_take_copy_check() == 1 && sc_dp_take_copy_check() == 0);
    sc_dp_note_cache_mode(1);
    assert(sc_dp_take_copy_check() == 0);
    sc_dp_note_cache_mode(0);
    sc_dp_note_cache_mode(1); /* a later call on this thread overwrites an untaken note */
    assert(sc_dp_take_copy_check() == 0);
#if defined(__aarch64__)
    sc_dp_note_cache_mode(0x100); /* az04 keeps the low byte and tests bit 0 */
    assert(sc_dp_take_copy_check() == 1);
    sc_dp_note_cache_mode(3);
    assert(sc_dp_take_copy_check() == 0);
#else
    sc_dp_note_cache_mode(2); /* gen1 and sclive4 compare the whole word with 0 */
    assert(sc_dp_take_copy_check() == 0);
#endif

    assert(sc_dp_is_temp_dir(SC_DP_TEMP_DIR) && sc_dp_is_temp_dir(SC_DP_TEMP_DIR "/") &&
           sc_dp_is_temp_dir(SC_DP_TEMP_DIR "//"));
    assert(!sc_dp_is_temp_dir(SC_DP_TEMP_DIR "/x") && !sc_dp_is_temp_dir(SC_DP_TEMP_DIR "x") &&
           !sc_dp_is_temp_dir(SC_DP_TEST_ROOT) && !sc_dp_is_temp_dir(NULL) && !sc_dp_is_temp_dir("/"));

    assert(dp_setting_line("drive_protect=0\n") == 0 && dp_setting_line("drive_protect=false\n") == 0);
    assert(dp_setting_line("drive_protect=1\n") == 1 && dp_setting_line("cue_countdown=0\n") == -1);
    puts("drive-protect policy: min(256 MiB, /data/4) headroom, no copy limit, factory note, temp dir match, setting line: PASS");
}

/* ------------------------------------------------------------------ statvfs */
/* Free space on the host moves while the test runs, so the checks need a volume with far more room
 * than the headroom and compare with a fresh stock answer within a small slack. */
static int near(uint64_t a, uint64_t b, uint64_t slack) { return a > b ? a - b <= slack : b - a <= slack; }

static void test_statvfs(void) {
    int (*real64)(const char *, void *) = dlsym(RTLD_NEXT, "statvfs64");
    assert(real64);
    union { struct dp_statvfs_native s; unsigned char raw[512]; } n;
    union { struct dp_statvfs_64 s; unsigned char raw[512]; } b, stock;
    assert(!real64(SC_DP_TEMP_DIR, &stock));
    uint64_t frsize = stock.s.frsize, room = SC_DP_MAX_HEADROOM_BYTES / frsize, slack = (16 * MiB) / frsize;
    if (stock.s.bavail * frsize < (256 + 1024) * MiB || stock.s.blocks * frsize / 4 < 256 * MiB) {
        puts("drive-protect statvfs: SKIP (test volume needs 1.25 GiB free and 1 GiB in all)");
        return;
    }
    __atomic_store_n(&drive_protect_enabled, 1, __ATOMIC_RELEASE);
    /* No note: a Link track's fetch (mode 1) or any other caller of the temp dir's space: stock.
     * 348f8303 lowered this answer for every caller, so a Link track over 150 MiB was not fetched. */
    assert(!hook_statvfs64(SC_DP_TEMP_DIR, &b) && !real64(SC_DP_TEMP_DIR, &stock) && near(b.s.bavail, stock.s.bavail, slack));
    sc_dp_note_cache_mode(1);
    assert(!hook_statvfs64(SC_DP_TEMP_DIR, &b) && !real64(SC_DP_TEMP_DIR, &stock) && near(b.s.bavail, stock.s.bavail, slack));
    assert(b.s.bavail * frsize > 150 * MiB + 256 * MiB);
    /* A copy (mode 0): available - headroom, once; the next check without a note is stock again. */
    sc_dp_note_cache_mode(0);
    assert(!hook_statvfs64(SC_DP_TEMP_DIR "/", &b) && !real64(SC_DP_TEMP_DIR, &stock));
    assert(near(b.s.bavail + room, stock.s.bavail, slack) && b.s.bavail * frsize > 150 * MiB);
    assert(!hook_statvfs64(SC_DP_TEMP_DIR, &b) && !real64(SC_DP_TEMP_DIR, &stock) && near(b.s.bavail, stock.s.bavail, slack));
    sc_dp_note_cache_mode(0);
    assert(!hook_statvfs(SC_DP_TEMP_DIR, &n) && n.s.frsize == frsize && !real64(SC_DP_TEMP_DIR, &stock));
    assert(near((uint64_t)n.s.bavail + room, stock.s.bavail, slack) && n.s.blocks > room); /* only bavail changes */

    /* Another path keeps a pending note for the temp dir; the setting off and another process: stock. */
    sc_dp_note_cache_mode(0);
    assert(!hook_statvfs64(SC_DP_TEST_ROOT, &b) && !real64(SC_DP_TEST_ROOT, &stock) && near(b.s.bavail, stock.s.bavail, slack));
    assert(sc_dp_take_copy_check() == 1);
    __atomic_store_n(&drive_protect_enabled, 0, __ATOMIC_RELEASE);
    sc_dp_note_cache_mode(0);
    assert(!hook_statvfs64(SC_DP_TEMP_DIR, &b) && !real64(SC_DP_TEMP_DIR, &stock) && near(b.s.bavail, stock.s.bavail, slack));
    assert(sc_dp_take_copy_check() == 0); /* taken by that check, though it changed nothing */
    __atomic_store_n(&drive_protect_enabled, 1, __ATOMIC_RELEASE);
    hook_test_engine = 0;
    sc_dp_note_cache_mode(0);
    assert(!hook_statvfs64(SC_DP_TEMP_DIR, &b) && !real64(SC_DP_TEMP_DIR, &stock) && near(b.s.bavail, stock.s.bavail, slack));
    hook_test_engine = 1;
    /* Not installed (unknown build, a site not as expected): stock. */
    __atomic_store_n(&drive_protect_installed, 0, __ATOMIC_RELEASE);
    sc_dp_note_cache_mode(0);
    assert(!hook_statvfs64(SC_DP_TEMP_DIR, &b) && !real64(SC_DP_TEMP_DIR, &stock) && near(b.s.bavail, stock.s.bavail, slack));
    __atomic_store_n(&drive_protect_installed, 1, __ATOMIC_RELEASE);
    /* Errors pass through. */
    errno = 0;
    sc_dp_note_cache_mode(0);
    assert(hook_statvfs64(SC_DP_TEMP_DIR "/missing/x", &b) == -1 && errno == ENOENT);
    (void)sc_dp_take_copy_check();
    printf("drive-protect statvfs: a copy sees available - %llu blocks of %llu; Link fetch, no note, other path, off, "
           "other process, not installed: stock: PASS\n", (unsigned long long)room, (unsigned long long)frsize);
}

/* ------------------------------------------------------------------ fdatasync */
static void test_fdatasync(void) {
    /* A FIFO in the temp dir: the real fdatasync fails on it (EINVAL), so 0 proves it was skipped. */
    char fifo[] = SC_DP_TEMP_DIR "/abcd-1234_fifo.wav", other[] = SC_DP_TEST_ROOT "/other-fifo";
    char sub[] = SC_DP_TEMP_DIR "/sub/abcd_fifo.wav";
    unlink(fifo); unlink(other); unlink(sub);
    assert(!mkfifo(fifo, 0600) && !mkfifo(other, 0600));
    mkdir(SC_DP_TEMP_DIR "/sub", 0700);
    assert(!mkfifo(sub, 0600));
    int in = open(fifo, O_RDWR), out = open(other, O_RDWR), deep = open(sub, O_RDWR);
    assert(in >= 0 && out >= 0 && deep >= 0);
    assert(sc_dp_is_temp_copy_fd(in) && !sc_dp_is_temp_copy_fd(out) && !sc_dp_is_temp_copy_fd(deep));
    assert(!sc_dp_is_temp_copy_fd(-1) && !sc_dp_is_temp_copy_fd(9999));

    __atomic_store_n(&drive_protect_enabled, 1, __ATOMIC_RELEASE);
    assert(fdatasync(in) == 0);
    errno = 0;
    assert(fdatasync(out) == -1 && errno == EINVAL);
    errno = 0;
    assert(fdatasync(deep) == -1 && errno == EINVAL);
    /* Still a copy after the cleanup unlinked it ("... (deleted)"). */
    assert(!unlink(fifo) && sc_dp_is_temp_copy_fd(in) && fdatasync(in) == 0);
    /* Off: the real call. */
    __atomic_store_n(&drive_protect_enabled, 0, __ATOMIC_RELEASE);
    errno = 0;
    assert(fdatasync(in) == -1 && errno == EINVAL);
    close(in); close(out); close(deep);
    unlink(other); unlink(sub); rmdir(SC_DP_TEMP_DIR "/sub");
    puts("drive-protect fdatasync: skipped only for an fd directly in the temp dir and only when on: PASS");
}

/* ------------------------------------------------------------------ the open copy */
static void test_copy_open(void) {
    static const char track[] = "/media/STICK/Contents/My Track_01.mp3";
    char a[] = SC_DP_TEMP_DIR "/0a1b-2c3d-4e5f-6a7b_My Track_01.mp3";
    char other[] = SC_DP_TEMP_DIR "/0a1b-2c3d-4e5f-6a7b_My Track_01.mp3.bak";
    char sub[] = SC_DP_TEMP_DIR "/sub2/0a1b-2c3d-4e5f-6a7b_My Track_01.mp3";
    char outside[] = SC_DP_TEST_ROOT "/0a1b-2c3d-4e5f-6a7b_My Track_01.mp3";
    mkdir(SC_DP_TEMP_DIR "/sub2", 0700);
    int fo = open(other, O_RDWR | O_CREAT, 0600), fs = open(sub, O_RDWR | O_CREAT, 0600);
    int fx = open(outside, O_RDWR | O_CREAT, 0600);
    assert(fo >= 0 && fs >= 0 && fx >= 0);
    assert(!sc_dp_copy_open(DP_FD_DIR, track));                    /* only look-alikes are open */
    int fa = open(a, O_RDWR | O_CREAT, 0600);
    assert(fa >= 0 && sc_dp_copy_open(DP_FD_DIR, track));
    assert(!sc_dp_copy_open(DP_FD_DIR, "/media/STICK/Contents/Track_01.mp3")); /* a shorter name */
    assert(!sc_dp_copy_open(DP_FD_DIR, "/media/STICK/Contents/") && !sc_dp_copy_open(DP_FD_DIR, NULL));
    assert(!sc_dp_copy_open("/nonexistent-fd-dir", track));
    assert(!unlink(a) && sc_dp_copy_open(DP_FD_DIR, track));        /* "... (deleted)": still open */
    close(fa);
    assert(!sc_dp_copy_open(DP_FD_DIR, track));
    close(fo); close(fs); close(fx);
    unlink(other); unlink(sub); unlink(outside); rmdir(SC_DP_TEMP_DIR "/sub2");
    puts("drive-protect open copy: <unique>_<file name> directly in the temp dir, also unlinked; look-alikes not: PASS");
}

/* ------------------------------------------------------------------ cachedFileMap */
/* A fake std::multimap laid out at the offsets of drive_protect.h: header node + nodes in a list. */
struct fake_task { unsigned char pad[DP_TASK_STATE_OFF]; int state; };
struct fake_cf { unsigned char pad[DP_CF_TASK_OFF]; struct fake_task *task; int released; };
struct fake_node { unsigned char raw[DP_RB_INV_OFF + sizeof(void *)]; void *next; };
static pthread_mutex_t fake_mtx = PTHREAD_MUTEX_INITIALIZER;
static int invoked, invoked_unlocked;
static unsigned char fake_header[64];

void *hook_test_rb_increment(void *node) { return ((struct fake_node *)node)->next; }

static void fake_invoker(void *functor) { /* stock: if (cf->task->state == 4) releaseOriginalFile(cf) */
    struct fake_cf *cf = *(struct fake_cf **)functor;
    invoked++;
    if (pthread_mutex_trylock(&fake_mtx) == 0) { invoked_unlocked++; pthread_mutex_unlock(&fake_mtx); }
    if (cf->task->state == 4) cf->released++;
}

static void put(void *at, const void *v) { memcpy(at, &v, sizeof v); }
static void fake_node_init(struct fake_node *n, struct fake_cf *cf, const char *path) {
    memset(n, 0, sizeof *n);
    put(n->raw + DP_RB_KEY_OFF, cf);
    put(n->raw + DP_RB_PATH_OFF, path);
    size_t len = strlen(path);
    memcpy(n->raw + DP_RB_PATH_OFF + sizeof(void *), &len, sizeof len);
    put(n->raw + DP_RB_FUN_OFF, cf);
    put(n->raw + DP_RB_MGR_OFF, (void *)fake_invoker); /* any non-null manager */
    void (*inv)(void *) = fake_invoker;
    memcpy(n->raw + DP_RB_INV_OFF, &inv, sizeof inv);
}

static void fake_map(struct fake_node *nodes, unsigned count) {
    memset(fake_header, 0, sizeof fake_header);
    put(fake_header + DP_RB_LEFT_OFF, count ? (void *)&nodes[0] : (void *)fake_header);
    for (unsigned i = 0; i < count; i++) nodes[i].next = i + 1 < count ? (void *)&nodes[i + 1] : (void *)fake_header;
}

static _Bool fake_stock_answer = 1;
static uint32_t fake_blocked = 1;
static uint32_t fake_blocker(void *devices, const void *path) { (void)devices; (void)path; return fake_blocked; }
static _Bool fake_stock_cb(void *capture, const uint32_t *deck, const void *track) {
    (void)capture; (void)deck; (void)track;
    return fake_stock_answer;
}

static void test_eject(void) {
    static char track[] = SC_DP_TEST_ROOT "/media/STICK/Contents/a.mp3";
    static char other[] = SC_DP_TEST_ROOT "/media/STICK/Contents/b.mp3";
    static char bigger[] = SC_DP_TEST_ROOT "/media/STICK/Contents/a.mp3.extra";
    struct fake_task t_deck = {{0}, 4}, t_wave = {{0}, 4}, t_other = {{0}, 3};
    struct fake_cf cf_deck = {{0}, &t_deck, 0}, cf_wave = {{0}, &t_wave, 0}, cf_other = {{0}, &t_other, 0};
    struct fake_node n[4];
    fake_node_init(&n[0], &cf_other, other);
    fake_node_init(&n[1], &cf_deck, track);   /* the deck's copy */
    fake_node_init(&n[2], &cf_wave, track);   /* the analysis copy of the same file */
    fake_node_init(&n[3], &cf_other, bigger); /* a longer path with the same prefix */
    fake_map(n, 4);
    size_t len = strlen(track);

    /* Both copies complete: both entries released through their own invoker, under the map mutex. */
    invoked = invoked_unlocked = 0;
    assert(sc_dp_release_if_fully_cached(&fake_mtx, fake_header, hook_test_rb_increment, track, len, 7 * MiB) == 1);
    assert(invoked == 2 && !invoked_unlocked && cf_deck.released == 1 && cf_wave.released == 1 && !cf_other.released);
    assert(pthread_mutex_trylock(&fake_mtx) == 0);
    pthread_mutex_unlock(&fake_mtx);

    /* One copy not complete: nothing touched, stock unload. */
    t_wave.state = 3;
    invoked = 0;
    assert(sc_dp_release_if_fully_cached(&fake_mtx, fake_header, hook_test_rb_increment, track, len, 7 * MiB) == 0);
    assert(invoked == 0 && cf_deck.released == 1 && cf_wave.released == 1);
    t_wave.state = 4;
    /* Above 150 MiB, no copy at all, a different track, a broken entry: stock unload. */
    assert(!sc_dp_release_if_fully_cached(&fake_mtx, fake_header, hook_test_rb_increment, track, len, 150 * MiB + 1));
    assert(!sc_dp_release_if_fully_cached(&fake_mtx, fake_header, hook_test_rb_increment, "/nope", 5, 7 * MiB));
    fake_map(n, 0);
    assert(!sc_dp_release_if_fully_cached(&fake_mtx, fake_header, hook_test_rb_increment, track, len, 7 * MiB));
    fake_map(n, 4);
    put(n[2].raw + DP_RB_FUN_OFF, &cf_other);
    assert(!sc_dp_release_if_fully_cached(&fake_mtx, fake_header, hook_test_rb_increment, track, len, 7 * MiB));
    put(n[2].raw + DP_RB_FUN_OFF, &cf_wave);
    assert(invoked == 0);

    /* The hook around the stock callback: a real file stands in for the track on the stick. */
    mkdir(SC_DP_TEST_ROOT "/media", 0700); mkdir(SC_DP_TEST_ROOT "/media/STICK", 0700);
    mkdir(SC_DP_TEST_ROOT "/media/STICK/Contents", 0700);
    FILE *f = fopen(track, "wb"); assert(f && fwrite("ID3", 1, 3, f) == 3); fclose(f);
    struct { const char *ptr; size_t len; char sso[16]; } s = {track, len, {0}};
    static char job[0x200];                     /* the EjectDriveJob: capture[1], drive path at +off */
    void *capture[2] = {NULL, job};
    const void *drive = job + DP_JOB_PATH_OFF;
    uint32_t deck = 0;
    dp_eject_cb_orig = fake_stock_cb;
    dp_eject_blocker_orig = fake_blocker;
    dp_map_mutex = &fake_mtx;
    dp_map_header = fake_header;
    dp_rb_increment = hook_test_rb_increment;
    cf_deck.released = cf_wave.released = 0;

    /* Engine opens a complete copy at the deck's first read after it completes. A deck cued before
     * that and not played since has it closed: stock unload, nothing released. */
    static const char copy_name[] = SC_DP_TEMP_DIR "/abcd-1234-abcd-1234_a.mp3";
    f = fopen(copy_name, "wb"); assert(f && fwrite("ID3", 1, 3, f) == 3); fclose(f);
    assert(!sc_dp_copy_open(DP_FD_DIR, track));
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 1 && !cf_deck.released && !cf_wave.released);
    assert(hook_eject_blocker(NULL, drive) == 1);                  /* that deck was not kept: still waiting */
    int copy_fd = open(copy_name, O_RDONLY);                       /* the deck read from its copy */
    assert(copy_fd >= 0 && sc_dp_copy_open(DP_FD_DIR, track));

    __atomic_store_n(&drive_protect_enabled, 0, __ATOMIC_RELEASE); /* off: stock answer, nothing released */
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 1 && !cf_deck.released);
    assert(hook_eject_blocker(NULL, drive) == 1);                  /* off: the job keeps waiting */
    __atomic_store_n(&drive_protect_enabled, 1, __ATOMIC_RELEASE);
    fake_stock_answer = 0;                                         /* stock keeps the deck: unchanged */
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 0 && !cf_deck.released);
    assert(hook_eject_blocker(NULL, drive) == 1);                  /* no deck on the drive in that pass */
    fake_stock_answer = 1;

    /* Pass 1: the copied deck is kept, another deck on the drive is unloaded: still waiting. */
    assert(hook_eject_blocker(NULL, drive) == 1);                  /* forceStop's own check starts the pass */
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 0);  /* fully copied: keep the deck */
    assert(cf_deck.released == 1 && cf_wave.released == 1);
    t_deck.state = 2;                                              /* copy failed: unload */
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 1 && cf_deck.released == 1);
    t_deck.state = 4;
    fake_blocked = 1 | 4;                                          /* loaded + analysis */
    assert(hook_eject_blocker(NULL, drive) == (1 | 4));
    /* Pass 2: only the kept deck is left on the drive: the loaded bit goes, the rest stays. */
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 0);
    assert(hook_eject_blocker(NULL, drive) == 4);
    assert(hook_eject_blocker(NULL, drive) == (1 | 4));           /* the pass was taken: a new one starts */
    fake_blocked = 1;
    /* Another job, a stale pass, a job that never had one: untouched. */
    static char job2[0x200];
    void *capture2[2] = {NULL, job2};
    assert(hook_eject_check_track_on_deck(capture2, &deck, &s) == 0);
    assert(hook_eject_blocker(NULL, job + DP_JOB_PATH_OFF) == 1 && hook_eject_blocker(NULL, job2 + DP_JOB_PATH_OFF) == 0);
    sc_dp_note_deck(job, 1, dp_now_ns() - SC_DP_PASS_WINDOW_NS - 1);
    assert(hook_eject_blocker(NULL, drive) == 1);
    /* Not Engine, a missing track: stock. */
    s.ptr = other; s.len = strlen(other);
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 1);
    hook_test_engine = 0;
    s.ptr = track; s.len = len;
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 1);
    hook_test_engine = 1;
    /* A sampler slot (forceStop's unloadTrackFromSampler pass, index 4 and up) is never kept: stock
     * unloads it and nothing is released. A pass that kept a deck but unloaded a slot waits once more. */
    uint32_t slot = 4;
    (void)hook_eject_blocker(NULL, drive);                         /* a new pass */
    cf_deck.released = cf_wave.released = 0;
    assert(hook_eject_check_track_on_deck(capture, &slot, &s) == 1 && !cf_deck.released && !cf_wave.released);
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 0 && cf_deck.released == 1);
    assert(hook_eject_blocker(NULL, drive) == 1);
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 0);
    assert(hook_eject_blocker(NULL, drive) == 0);
    deck = 3;                                                      /* deck 4 is a deck */
    (void)hook_eject_blocker(NULL, drive);
    assert(hook_eject_check_track_on_deck(capture, &deck, &s) == 0);
    deck = 0;
    close(copy_fd);
    unlink(copy_name);
    unlink(track);
    dp_eject_cb_orig = NULL; dp_eject_blocker_orig = NULL; dp_map_mutex = NULL; dp_map_header = NULL; dp_rb_increment = NULL;
    puts("drive-protect Eject anyway: a deck kept only when every copy is complete, never a sampler slot; the Eject goes on once only kept decks use the drive: PASS");
}

/* ------------------------------------------------------------------ the note thunk, run */
/* A stand-in cache factory with the real prologue records what its body receives; redirected through
 * the note thunk and called for real, every argument (and on AArch64 x8, the result's address) must
 * arrive unchanged, the call must return normally and the mode must be noted for this thread. */
static struct { uint64_t self, file, mode, result; } fake_seen;

#if defined(__aarch64__)
static uint64_t call_fake_factory(uintptr_t fn, uint64_t self, uint64_t file, uint64_t mode, uint64_t result) {
    register uint64_t x0 __asm__("x0") = self, x1 __asm__("x1") = file, x2 __asm__("x2") = mode;
    register uint64_t x8 __asm__("x8") = result, x16 __asm__("x16") = fn;
    __asm__ volatile("blr x16"
                     : "+r"(x0), "+r"(x1), "+r"(x2), "+r"(x8), "+r"(x16)
                     :
                     : "x3", "x4", "x5", "x6", "x7", "x9", "x10", "x11", "x12", "x13", "x14", "x15", "x17", "x30",
                       "v0", "v1", "v2", "v3", "v4", "v5", "v6", "v7", "v16", "v17", "v18", "v19", "v20", "v21",
                       "v22", "v23", "v24", "v25", "v26", "v27", "v28", "v29", "v30", "v31", "memory", "cc");
    return x8;
}
#endif

static void test_note_thunk_runs(void) {
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    uint64_t rec = (uintptr_t)&fake_seen;
#if defined(__aarch64__)
    uint32_t code[14] = {
        0xd503233fu, 0xa9ba7bfdu, 0xaa0003e3u, 0x910003fdu, /* the factory's own prologue */
        0x58000109u,                                        /* ldr x9, [pc, #32]: words 12-13 */
        0xf9000123u,                                        /* str x3, [x9]: this, moved by the prologue */
        0xf9000521u,                                        /* str x1, [x9, #8] */
        0xb9001122u,                                        /* str w2, [x9, #16] */
        0xf9000d28u,                                        /* str x8, [x9, #24] */
        0xa8c67bfdu, 0xd50323bfu, 0xd65f03c0u,              /* ldp x29, x30, [sp], #96; autiasp; ret */
    };
    memcpy(&code[12], &rec, 8);
#else
    uint32_t code[10] = {
        0xe16d42f4u, 0xe1a04002u, /* the factory's own prologue */
        0xe59fc014u,              /* ldr ip, [pc, #20]: word 9 */
        0xe58c0000u,              /* str r0, [ip]: the result slot */
        0xe58c1004u,              /* str r1, [ip, #4] */
        0xe58c4008u,              /* str r4, [ip, #8]: the file, moved by the prologue */
        0xe58c300cu,              /* str r3, [ip, #12] */
        0xe0cd42d4u, 0xe12fff1eu, /* ldrd r4, r5, [sp], #36; bx lr */
        (uint32_t)rec,
    };
#endif
    uintptr_t fake = (uintptr_t)rx_code(code, sizeof code, page);
#if defined(__aarch64__)
    void *thunk = dp_a64_note_thunk(fake, sc_dp_note_cache_mode, page);
#else
    void *thunk = dp_a32_note_thunk(fake, sc_dp_note_cache_mode, page);
#endif
    assert(thunk);
    redirect_function(HF_DRIVE_PROTECT, fake, thunk, page);
    for (unsigned mode = 0; mode < 2; mode++) {
        (void)sc_dp_take_copy_check();
        memset(&fake_seen, 0, sizeof fake_seen);
#if defined(__aarch64__)
        uint64_t result_slot = 0;
        uint64_t x8 = call_fake_factory(fake, 0x1111222233334444u, 0x5555666677778888u, mode, (uintptr_t)&result_slot);
        assert(x8 == (uintptr_t)&result_slot && fake_seen.self == 0x1111222233334444u &&
               fake_seen.file == 0x5555666677778888u && (uint32_t)fake_seen.mode == mode &&
               fake_seen.result == (uintptr_t)&result_slot);
#else
        void *(*f)(void *, void *, void *, int) = (void *(*)(void *, void *, void *, int))fake;
        char slot[8];
        void *r = f(slot, (void *)0x11112222u, (void *)0x33334444u, (int)mode);
        uint32_t *seen = (uint32_t *)&fake_seen;
        assert(r == slot && seen[0] == (uint32_t)(uintptr_t)slot && seen[1] == 0x11112222u && seen[2] == 0x33334444u &&
               seen[3] == mode);
#endif
        assert(sc_dp_take_copy_check() == (mode == 0)); /* noted for this thread, once */
    }
    puts("drive-protect note thunk: runs the stock body with every argument and the result address unchanged, notes the mode: PASS");
}

/* ------------------------------------------------------------------ real Engine images */
static uchar *map_engine(const char *filename, size_t *len_out) {
    FILE *f = fopen(filename, "rb"); assert(f);
    assert(!fseek(f, 0, SEEK_END)); size_t size = (size_t)ftell(f); rewind(f);
    size_t page = (size_t)sysconf(_SC_PAGESIZE), len = (size + page - 1) / page * page;
    uchar *image = mmap(NULL, len, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(image != MAP_FAILED && fread(image, 1, size, f) == size); fclose(f);
    *len_out = len;
    return image;
}

/* Where each build calls the cache factory, with which mode, and where the factory calls the space
 * check (RE library and objdump, 2026-11-30). */
struct dp_site_facts {
    const char *name;
    uint32_t link_call, link_mode_at, link_mode_insn, copy_call, copy_mode_at, copy_mode_insn, space_off;
};
static const struct dp_site_facts dp_facts[] = {
#if defined(__aarch64__)
    {"5.4.0-az04", 0x1840544, 0x1840540, 0x52800022u /* mov w2, #1 */, 0x1953e5c, 0x1953e58,
     0x52800002u /* mov w2, #0 */, 0xd8},
#else
    {"5.4.0", 0x17dc494, 0x17dc48c, 0xe3a03001u /* mov r3, #1 */, 0x18d8498, 0x18d8488, 0xe1a0300au /* mov r3, sl */,
     0x104},
    {"5.4.0-sclive4", 0x1835728, 0x1835720, 0xe3a03001u, 0x192c240, 0x192c230, 0xe1a0300au, 0x104},
#endif
};

/* Target of the BL at base + off, or 0. */
static uintptr_t bl_target(uintptr_t base, uint32_t off) {
    uint32_t insn = *(const uint32_t *)(base + off);
#if defined(__aarch64__)
    if ((insn & 0xfc000000u) != 0x94000000u) return 0;
    return base + off + (uintptr_t)((int64_t)((int32_t)(insn << 6) >> 6) * 4);
#else
    if ((insn & 0xff000000u) != 0xeb000000u) return 0;
    return base + off + 8 + (uintptr_t)(((int32_t)(insn << 8) >> 8) * 4);
#endif
}

static void test_engine_site(const char *filename) {
    size_t len, page = (size_t)sysconf(_SC_PAGESIZE);
    uchar *image = map_engine(filename, &len);
    const ElfW(Ehdr) *eh = (const void *)image;
    struct dl_phdr_info info = {0};
    info.dlpi_addr = (uintptr_t)image;
    info.dlpi_phdr = (const void *)(image + eh->e_phoff);
    info.dlpi_phnum = eh->e_phnum;
    uintptr_t base = 0;
    build = NULL;
    engine_base(&info, sizeof info, &base);
    assert(base == (uintptr_t)image && build);
    assert(build->eject_deck_cb && build->eject_blocker && build->cached_file_map_mutex && build->cached_file_map_header);
    /* The mutex and the map live in the writable segment (.data/.bss), past the code. */
    uintptr_t rw = 0;
    const ElfW(Phdr) *ph = info.dlpi_phdr;
    for (unsigned i = 0; i < eh->e_phnum; i++)
        if (ph[i].p_type == PT_LOAD && (ph[i].p_flags & PF_W)) rw = ph[i].p_vaddr;
    assert(rw && build->cached_file_map_mutex > rw && build->cached_file_map_header > build->cached_file_map_mutex);
    assert(build->cached_file_map_header - build->cached_file_map_mutex ==
           sizeof(pthread_mutex_t) + sizeof(void *)); /* mutex, empty compare, then the header node */

    /* The cache factory: Link's fetch passes mode 1, the copy its mode word, and the space check is
     * a call into the PLT (boost::filesystem::detail::space) before the factory branches on the mode. */
    const struct dp_site_facts *facts = NULL;
    for (unsigned i = 0; i < sizeof dp_facts / sizeof *dp_facts; i++)
        if (!strcmp(dp_facts[i].name, build->name)) facts = &dp_facts[i];
    assert(facts && build->cache_factory);
    assert(bl_target(base, facts->link_call) == base + build->cache_factory &&
           *(const uint32_t *)(base + facts->link_mode_at) == facts->link_mode_insn);
    assert(bl_target(base, facts->copy_call) == base + build->cache_factory &&
           *(const uint32_t *)(base + facts->copy_mode_at) == facts->copy_mode_insn);
    uintptr_t space = bl_target(base, build->cache_factory + facts->space_off);
    assert(space && space < base + 0x400000u);

    uintptr_t entry = base + build->eject_deck_cb, gate = base + build->eject_blocker, factory = base + build->cache_factory;
    uchar saved[16], saved_gate[16], saved_factory[16];
    memcpy(saved, (const void *)entry, sizeof saved);
    memcpy(saved_gate, (const void *)gate, sizeof saved_gate);
    memcpy(saved_factory, (const void *)factory, sizeof saved_factory);
    __atomic_store_n(&drive_protect_installed, 0, __ATOMIC_RELEASE);
    /* A changed prologue at any of the three sites is refused, and no site is touched. */
    image[build->eject_deck_cb + 4] ^= 1u;
    install_drive_protect_hook(base, page);
    assert(!dp_eject_cb_orig && !dp_eject_blocker_orig && !memcmp((const void *)gate, saved_gate, sizeof saved_gate) &&
           !memcmp((const void *)factory, saved_factory, sizeof saved_factory));
    image[build->eject_deck_cb + 4] ^= 1u;
    image[build->eject_blocker + 4] ^= 1u;
    install_drive_protect_hook(base, page);
    assert(!dp_eject_cb_orig && !dp_eject_blocker_orig && !memcmp((const void *)entry, saved, sizeof saved) &&
           !memcmp((const void *)factory, saved_factory, sizeof saved_factory));
    image[build->eject_blocker + 4] ^= 1u;
    image[build->cache_factory + 4] ^= 1u;
    install_drive_protect_hook(base, page);
    assert(!dp_eject_cb_orig && !dp_eject_blocker_orig && !memcmp((const void *)entry, saved, sizeof saved) &&
           !memcmp((const void *)gate, saved_gate, sizeof saved_gate));
    image[build->cache_factory + 4] ^= 1u;
    assert(!__atomic_load_n(&drive_protect_installed, __ATOMIC_ACQUIRE));
    /* Installed: entry jumps to the hook, the trampoline replays the displaced prologue. */
    install_drive_protect_hook(base, page);
    assert(__atomic_load_n(&drive_protect_installed, __ATOMIC_ACQUIRE));
    assert(dp_eject_cb_orig && dp_map_mutex == (void *)(base + build->cached_file_map_mutex) &&
           dp_map_header == (void *)(base + build->cached_file_map_header) && dp_rb_increment);
    const uint32_t *fat = (const uint32_t *)factory;
    const uint32_t *at = (const uint32_t *)entry, *tramp = (const uint32_t *)(uintptr_t)dp_eject_cb_orig;
    const uint32_t *gat = (const uint32_t *)gate, *gtramp = (const uint32_t *)(uintptr_t)dp_eject_blocker_orig;
#if defined(__aarch64__)
    const uint32_t want_cb_sub = 0xd10283ffu;
    const uintptr_t want_got = base + 0x2f28710u;
    assert(at[0] == 0x58000050u && at[1] == 0xd61f0200u && quad(&at[2]) == (uintptr_t)hook_eject_check_track_on_deck);
    assert(tramp[0] == 0xd503233fu && tramp[1] == want_cb_sub && tramp[2] == 0x58000083u && tramp[3] == 0xf9400063u);
    assert(quad(&tramp[6]) == want_got && quad(&tramp[8]) == entry + 16);
    assert(gat[0] == 0x58000050u && gat[1] == 0xd61f0200u && quad(&gat[2]) == (uintptr_t)hook_eject_blocker);
    assert(gtramp[0] == 0xd503233fu && gtramp[1] == 0xd10543ffu && gtramp[2] == 0x58000082u && gtramp[3] == 0xf9400042u);
    assert(quad(&gtramp[6]) == want_got && quad(&gtramp[8]) == gate + 16);
    /* The factory: a jump to the note thunk, which keeps x0-x8, x29, x30 around the note, then runs the
     * four displaced instructions and goes on at entry + 16. */
    assert(fat[0] == 0x58000050u && fat[1] == 0xd61f0200u);
    const uint32_t *th = (const uint32_t *)(uintptr_t)quad(&fat[2]);
    static const uint32_t note_code[15] = {0xa9ba7bfdu, 0xa90107e0u, 0xa9020fe2u, 0xa90317e4u, 0xa9041fe6u,
                                           0xf9002be8u, 0x2a0203e0u, 0x580001f0u, 0xd63f0200u, 0xf9402be8u,
                                           0xa9441fe6u, 0xa94317e4u, 0xa9420fe2u, 0xa94107e0u, 0xa8c67bfdu};
    assert(!memcmp(th, note_code, sizeof note_code) && !memcmp(&th[15], saved_factory, 16));
    assert(th[19] == 0x580000b0u && th[20] == 0xd61f0200u);
    assert(quad(&th[22]) == (uintptr_t)sc_dp_note_cache_mode && quad(&th[24]) == factory + 16);
    /* The job's drive path offset in both callers of the check and in the callback. */
    assert(*(const uint32_t *)(base + 0x81485c) == 0x910522e1u && *(const uint32_t *)(base + 0x810d48) == 0x910522bau);
    assert(*(const uint32_t *)(base + 0x812a00) == 0x91052000u);
#else
    assert(at[0] == 0xe51ff004u && at[1] == (uint32_t)(uintptr_t)hook_eject_check_track_on_deck);
    assert(tramp[0] == 0xe16d42f0u && tramp[1] == 0xe1a05000u && tramp[2] == 0xe51ff004u && tramp[3] == entry + 8);
    assert(gat[0] == 0xe51ff004u && gat[1] == (uint32_t)(uintptr_t)hook_eject_blocker);
    assert(gtramp[0] == 0xe59f3008u && gtramp[1] == 0xe16d42f4u && gtramp[2] == 0xe51ff004u && gtramp[3] == gate + 8);
    uint32_t gate_w0; memcpy(&gate_w0, saved_gate, 4);
    assert(gtramp[4] == *(const uint32_t *)(gate + 8 + (gate_w0 & 0xfffu))); /* the literal the displaced ldr read */
    /* The callback reads the job's drive path at capture[1] + 0xb4. */
    assert(*(const uint32_t *)(entry + 0x50) == 0xe28110b4u);
    /* The factory: a jump to the note thunk, which keeps r0-r3, ip, lr around the note, then runs the
     * two displaced instructions and goes on at entry + 8. */
    assert(fat[0] == 0xe51ff004u);
    const uint32_t *th = (const uint32_t *)(uintptr_t)fat[1];
    static const uint32_t note_code[5] = {0xe92d500fu, 0xe1a00003u, 0xe59fc014u, 0xe12fff3cu, 0xe8bd500fu};
    assert(!memcmp(th, note_code, sizeof note_code) && !memcmp(&th[5], saved_factory, 8));
    assert(th[7] == 0xe51ff004u && th[8] == factory + 8 && th[9] == (uint32_t)(uintptr_t)sc_dp_note_cache_mode);
#endif
    printf("drive-protect site %s (%s): callback 0x%x, precondition check 0x%x, map mutex 0x%x, header 0x%x, "
           "cache factory 0x%x (Link mode 1 at 0x%x, copy at 0x%x): PASS\n",
           filename, build->name, build->eject_deck_cb, build->eject_blocker, build->cached_file_map_mutex,
           build->cached_file_map_header, build->cache_factory, facts->link_call, facts->copy_call);
    __atomic_store_n(&drive_protect_installed, 1, __ATOMIC_RELEASE);
    dp_eject_blocker_orig = NULL;
    dp_eject_cb_orig = NULL; dp_map_mutex = NULL; dp_map_header = NULL; dp_rb_increment = NULL;
    munmap(image, len);
}

int main(int argc, char **argv) {
    mkdir(SC_DP_TEST_ROOT, 0700);
    mkdir(SC_DP_TEMP_DIR, 0700);
    __atomic_store_n(&drive_protect_installed, 1, __ATOMIC_RELEASE); /* the sites stand in: tests below */
    test_policy();
    test_statvfs();
    test_fdatasync();
    test_copy_open();
    test_eject();
    test_note_thunk_runs();
    for (int i = 1; i < argc; i++) test_engine_site(argv[i]);
    if (argc == 1) puts("drive-protect: no Engine image given, site checks skipped");
    return 0;
}
